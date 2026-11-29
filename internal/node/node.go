// Package node is the `tunn` client (the node side of tunn.sh): it dials out
// to tunn.sh with stock `ssh` (subsystem `tunn.sh`), runs a yamux stream mux
// on that channel, and serves each relayed stream with an embedded SSH
// server, so callers' `ssh tunn.sh+<name>` sessions are end-to-end
// encrypted.
package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/proto"
)

// Config configures a node.
type Config struct {
	Server   string   // tunn.sh address: "host" or "host:port"
	SSH      []string // ssh command prefix, e.g. ["ssh", "-i", "key"]
	CacheDir string   // ~/.cache/tunn.sh
	Shell    string   // command for plain interactive logins ("" = login shell)
	Log      io.Writer

	// StunPrimary and StunSecondary configure the rung-2 STUN gather (the
	// node's srflx mapping and symmetric-NAT check). Empty derives defaults:
	// primary = the relay host at :3478 (or "off" for a loopback relay),
	// secondary = stun.cloudflare.com:3478. "off" disables WAN STUN. The
	// env vars TUNN_STUN / TUNN_STUN_SECONDARY override them.
	StunPrimary   string
	StunSecondary string

	// NoRelay opts a node out of serving as an in-room peer relay (rung 3):
	// it does not advertise the StreamRelay capability, so the server never
	// picks it as R. Set by `tunn connect --no-relay` / TUNN_NO_RELAY=1.
	NoRelay bool
}

// FatalError is a server-side refusal; retrying will not help.
type FatalError struct{ Msg string }

func (e *FatalError) Error() string { return "tunn.sh: " + e.Msg }

// Run connects to tunn.sh and serves until ctx is cancelled or the server
// refuses the node. Disconnects are retried with backoff once the node has
// connected successfully at least once.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Log == nil {
		cfg.Log = os.Stderr
	}
	hostKey, err := loadOrCreateHostKey(cfg.CacheDir)
	if err != nil {
		return fmt.Errorf("host key: %w", err)
	}
	srv := newInnerServer(hostKey, cfg.Shell)

	// Session resume lives for the whole process (not one relay connection), so
	// a resumed session survives a relay reconnect. Start it before dialing.
	srv.enableResume()
	defer srv.closeResume()

	// Bind the direct listener once for the process lifetime, before dialing
	// the relay, so the candidate port is known at hello time and a caller's
	// direct session survives a relay reconnect. The rung-2 UDP/QUIC socket
	// and the rung-1 TCP shim share one port. A missing listener just means no
	// direct candidates (relay still works).
	direct := listenDirect(srv, cfg.Log, stunConfigFor(cfg))
	if direct != nil {
		srv.direct = direct
		defer direct.Close()
		go direct.serve(ctx)
	}

	connected := false
	backoff := time.Second
	for {
		start := time.Now()
		err := runOnce(ctx, cfg, srv, direct, &connected)
		if ctx.Err() != nil {
			return nil
		}
		var fatal *FatalError
		if errors.As(err, &fatal) {
			return err
		}
		if !connected {
			if err == nil {
				err = errors.New("connection closed")
			}
			return fmt.Errorf("could not connect to %s: %w", cfg.Server, err)
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		fmt.Fprintf(cfg.Log, "tunn.sh: disconnected (%v); reconnecting in %s\n", errOr(err, "closed"), backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func errOr(err error, s string) string {
	if err == nil {
		return s
	}
	return err.Error()
}

// sshArgs builds the stock ssh invocation opening the node subsystem.
func sshArgs(cfg Config) []string {
	host, port := splitServer(cfg.Server)
	args := append([]string(nil), cfg.SSH[1:]...)
	args = append(args, "-T", "-s",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3")
	if port != "" {
		args = append(args, "-p", port)
	}
	return append(args, host, proto.Subsystem)
}

// RelayHost is the relay's ssh host (no port) from a "host[:port]" server
// address, for the `ssh <relay>+<name>` target.
func RelayHost(server string) string {
	host, _ := splitServer(server)
	return host
}

// splitServer splits a "host[:port]" server address into its host and port.
func splitServer(server string) (host, port string) {
	host = server
	if i := strings.LastIndex(server, ":"); i > 0 && !strings.HasSuffix(server, "]") {
		host, port = server[:i], server[i+1:]
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), port
}

// stunConfigFor derives the node's STUN configuration from Config and the
// environment. A loopback relay (a test or a local run) disables WAN STUN: the
// relay host is not a STUN server and no public mapping exists.
func stunConfigFor(cfg Config) StunConfig {
	primary := cfg.StunPrimary
	if primary == "" {
		primary = os.Getenv("TUNN_STUN")
	}
	secondary := cfg.StunSecondary
	if secondary == "" {
		secondary = os.Getenv("TUNN_STUN_SECONDARY")
	}
	if primary == "" {
		if host := RelayHost(cfg.Server); host != "" && !isLoopbackHost(host) {
			primary = host + ":3478"
		} else {
			primary = "off"
		}
	}
	if secondary == "" {
		secondary = "stun.cloudflare.com:3478"
	}
	return StunConfig{Primary: primary, Secondary: secondary}
}

// isLoopbackHost reports whether host names the local machine.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsLoopback()
	}
	return false
}

// pipeConn joins an ssh subprocess's stdout/stdin into one stream.
type pipeConn struct {
	io.Reader
	io.WriteCloser
	cmd *exec.Cmd
}

func (p *pipeConn) Close() error {
	_ = p.WriteCloser.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	return nil
}

func runOnce(ctx context.Context, cfg Config, srv *innerServer, direct *directLink, connected *bool) error {
	cmd := exec.CommandContext(ctx, cfg.SSH[0], sshArgs(cfg)...)
	cmd.Stderr = cfg.Log
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ssh: %w", err)
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	conn := &pipeConn{Reader: stdout, WriteCloser: stdin, cmd: cmd}

	ycfg := yamux.DefaultConfig()
	ycfg.LogOutput = io.Discard
	ycfg.KeepAliveInterval = 20 * time.Second
	sess, err := yamux.Client(conn, ycfg)
	if err != nil {
		conn.Close()
		return err
	}
	defer sess.Close()

	result := make(chan error, 1)
	go func() {
		result <- handshake(sess, cfg, srv, direct, connected)
	}()

	select {
	case err := <-result:
		return err
	case err := <-waitErr:
		// ssh exited (network / auth failure, or the server hung up).
		sess.Close()
		select {
		case herr := <-result:
			if herr != nil {
				var fatal *FatalError
				if errors.As(herr, &fatal) {
					return herr
				}
			}
		case <-time.After(100 * time.Millisecond):
		}
		if err == nil {
			return errors.New("ssh exited")
		}
		return fmt.Errorf("ssh: %w", err)
	}
}

// handshake runs the control stream and the accept loop.
func handshake(sess *yamux.Session, cfg Config, srv *innerServer, direct *directLink, connected *bool) error {
	st, err := sess.OpenStream()
	if err != nil {
		return err
	}
	ctrl := proto.NewConn(st)
	if err := ctrl.Send(proto.Msg{
		Type:       proto.TypeHello,
		Version:    proto.Version,
		HostKey:    srv.hostKeyString(),
		Platform:   runtime.GOOS + "/" + runtime.GOARCH,
		Shell:      cfg.Shell,
		Streams:    advertisedStreams(direct, cfg.NoRelay, srv.resume != nil),
		Candidates: direct.candidates(),
		NAT:        direct.natClass(),
	}); err != nil {
		return err
	}
	w, err := ctrl.Recv()
	if err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	switch w.Type {
	case proto.TypeError:
		return &FatalError{w.Error}
	case proto.TypeWelcome:
	default:
		return fmt.Errorf("handshake: unexpected %q", w.Type)
	}
	// From here a STUN-driven srflx change can push a live candidates refresh
	// on this stream; clear it when the connection ends.
	direct.setControl(ctrl)
	defer direct.setControl(nil)
	srv.setKeys(w.AuthorizedKeys)
	// The agent skill comes from the server in the welcome and is refreshed
	// on every connect, so it always matches the room (M12).
	if err := installSkill(w.Skill); err != nil {
		fmt.Fprintf(cfg.Log, "tunn.sh: skill: %v\n", err)
	}

	verb := "connected to"
	if *connected {
		verb = "reconnected to"
	}
	*connected = true
	reach := "(admins only)"
	if w.Reachable {
		reach = "(reachable)"
	}
	detail := strings.Join(labels(), ", ")
	if cfg.Shell != "" {
		detail += "  shell: " + cfg.Shell
	}
	fmt.Fprintf(cfg.Log, "✔ %s %s as %s  %s  %s\n", verb, w.Room, w.Name, reach, detail)

	if upgradeAvailable(w.Build) {
		fmt.Fprintf(cfg.Log, "tunn.sh: the server serves a newer client (%s…); upgrading\n", sumPrefix(w.Build))
		reinstall(cfg)
	}

	fatal := make(chan error, 1)
	go func() {
		for {
			m, err := ctrl.Recv()
			if err != nil {
				return
			}
			switch m.Type {
			case proto.TypeKeys:
				srv.setKeys(m.AuthorizedKeys)
			case proto.TypeError:
				fatal <- &FatalError{m.Error}
				sess.Close()
				return
			}
		}
	}()

	for {
		st, err := sess.AcceptStream()
		if err != nil {
			select {
			case f := <-fatal:
				return f
			case <-time.After(50 * time.Millisecond):
			}
			return err
		}
		go srv.serveStream(st)
	}
}

// daemonEnv is set by the autostart unit (InstallDaemon). Only a process the
// service manager started replaces itself; a foreground `tunn connect` — a
// debug or ephemeral run — is left alone.
const daemonEnv = "TUNN_DAEMON"

// selfBuild is the sha256 of the running tunn binary. The server puts the
// sha256 of the client it serves in the welcome; when they differ this node
// re-runs the bootstrapper. A variable so a test can substitute it.
var selfBuild = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	f, err := os.Open(exe)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
})

// upgradeAvailable reports whether this process should replace itself with the
// client the server serves: only a service-installed daemon, and only when the
// server names a build that differs from ours.
func upgradeAvailable(build string) bool {
	return os.Getenv(daemonEnv) == "1" && build != "" && build != selfBuild()
}

// reinstallOnce runs the upgrade at most once per process: on success the
// bootstrapper replaces us, so there is no later call.
var reinstallOnce sync.Once

// reinstall re-runs the server's bootstrapper (`ssh <server> connect
// | sh`), which fetches the client the server now serves, replaces the cached
// binary and rewrites the unit. It runs in its own session: the service restart it
// triggers would otherwise kill the very process running it.
//
// On success the bootstrapper restarts us and this process dies, so the
// goroutine never returns. Any return therefore means we were not replaced —
// the bootstrapper exited cleanly without restarting us, or it failed — and
// reinstallLoop retries with backoff rather than leave the node on the old
// build until its next reconnect (the check only runs on connect).
func reinstall(cfg Config) {
	reinstallOnce.Do(func() {
		// nil done: the loop runs for the life of the process, which a
		// successful replacement ends by killing it.
		go reinstallLoop(nil, func() error {
			cmd := exec.Command("/bin/sh", "-c", reinstallCommand(cfg))
			cmd.Env = os.Environ()
			cmd.Stdout = cfg.Log
			cmd.Stderr = cfg.Log
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				return err
			}
			return cmd.Wait() // blocks while the fresh client runs
		}, func(err error, backoff time.Duration) {
			reason := "not replaced"
			if err != nil {
				reason = err.Error()
			}
			fmt.Fprintf(cfg.Log, "tunn.sh: upgrade: %s; retrying in %s\n", reason, backoff)
		}, time.Sleep)
	})
}

// reinstallLoop retries run until this process is replaced. run returns only if
// the bootstrapper exited without restarting us; a real success kills this
// process, so every return — nil or error — is a retry. done, when non-nil,
// stops the loop (tests); onRetry reports each attempt and sleep paces them.
func reinstallLoop(done <-chan struct{}, run func() error, onRetry func(error, time.Duration), sleep func(time.Duration)) {
	backoff := 2 * time.Second
	for {
		err := run()
		select {
		case <-done:
			return
		default:
		}
		onRetry(err, backoff)
		sleep(backoff)
		backoff = min(backoff*2, 30*time.Second)
	}
}

// reinstallCommand is the bootstrapper re-run: `ssh <server> connect
// | sh`, every word shell-quoted so a path with spaces survives.
func reinstallCommand(cfg Config) string {
	words := append(append([]string(nil), cfg.SSH...), cfg.Server, "connect")
	if cfg.Shell != "" {
		words = append(words, "--shell", cfg.Shell)
	}
	if cfg.NoRelay {
		words = append(words, "--no-relay")
	}
	var line strings.Builder
	for i, w := range words {
		if i > 0 {
			line.WriteByte(' ')
		}
		line.WriteString(shQuote(w))
	}
	line.WriteString(" | sh")
	return line.String()
}

// advertisedStreams is the stream-kind set a node puts in its hello: the base
// kinds it always serves (StreamSSHResume only when resume is enabled; the
// diagnostic stream always), plus the in-room peer-relay capability when its
// direct listener is up and it has not opted out (--no-relay). A node without
// the capability is never picked as R. Resume is advertised exactly when
// enableResume ran, so the punch's PunchResp.Resume and this set agree.
func advertisedStreams(direct *directLink, noRelay, resume bool) []string {
	streams := []string{proto.StreamSSH}
	if resume {
		streams = append(streams, proto.StreamSSHResume)
	}
	streams = append(streams, proto.StreamWeb, proto.StreamPunch, proto.StreamDiag)
	if direct != nil && !noRelay {
		streams = append(streams, proto.StreamRelay)
	}
	return streams
}

// sumPrefix shortens a sha256 for a log line.
func sumPrefix(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}

// shQuote single-quotes s for /bin/sh.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
