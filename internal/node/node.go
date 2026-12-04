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
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/netwin"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// Config configures a node.
type Config struct {
	Server   string   // tunn.sh address: "host" or "host:port"
	SSH      []string // ssh command prefix, e.g. ["ssh", "-i", "key"]
	CacheDir string   // ~/.cache/tunn.sh — regenerable (the self-updated binary)
	StateDir string   // ~/.local/state/tunn.sh — runtime state (daemon pid/log/status); deletable
	DataDir  string   // ~/.local/share/tunn.sh — durable user data (host key, uploads); "" = unset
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
	// picks it as R. Set by `tunn connect --peer-relay=false` / TUNN_PEER_RELAY=0.
	NoRelay bool
}

// FatalError is a server-side refusal — revoked, replaced, room closed — so
// retrying will not help. `tunn daemon` exits 0 for it (see
// cmd/tunn.runDaemon), which is how a supervisor is told to leave the node
// down: there is nothing left for it to try.
type FatalError struct{ Msg string }

func (e *FatalError) Error() string { return "tunn.sh: " + e.Msg }

// DaemonRunningError reports that another daemon already holds this state
// dir's single-instance lock ($state/daemon.pid). Run returns it before doing
// any work, so the caller must exit without a restart — the same treatment as
// FatalError, and for the same reason: the node is either already running or
// not wanted, so a supervisor that restarts on failure must not restart this.
// `tunn daemon` therefore exits 0 for it and prints the message; the exit code
// says "nothing left to do", not "failed". That is the one rule systemd
// (Restart=on-failure) and launchd (KeepAlive{SuccessfulExit:false}) share, and
// launchd has no exit-code allowlist to express it with anyway.
type DaemonRunningError struct{ PID int }

func (e *DaemonRunningError) Error() string {
	if e.PID > 0 {
		return fmt.Sprintf("tunn.sh: another node is already running (pid %d); exiting", e.PID)
	}
	return "tunn.sh: another node is already running; exiting"
}

// Run connects to tunn.sh and serves until ctx is cancelled or the server
// refuses the node. Disconnects — and a transient failure before the first
// successful handshake — are retried with backoff.
//
// It first takes the single-instance lock on $state/daemon.pid (lockDaemon) and
// holds it for the whole process lifetime, so a supervised or detached node is
// protected against a second start even though only `connect` used to hold a
// lock (and only during install). A second instance exits with
// DaemonRunningError instead of fighting the first over the room key.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Log == nil {
		cfg.Log = os.Stderr
	}
	// launchd (StandardOutPath / StandardErrorPath) and the detached launcher
	// (`>> $state/daemon.log`) hand the node a log file to write into for the
	// process's whole life. This is the one place that sees both the config and
	// the process's own stderr, so it is where that file is bounded: when
	// stderr IS $state/daemon.log, log through a rotating writer instead. A
	// systemd --user node (stderr is journald's socket) and an interactive
	// `tunn daemon` (stderr is the terminal) are not files we own, so they are
	// left exactly as they were.
	if rl := daemonRotatingLog(cfg); rl != nil {
		defer rl.Close()
		cfg.Log = rl
	}
	lock, err := lockDaemon(cfg.StateDir)
	if err != nil {
		return err
	}
	defer lock.release()
	// Live runtime state: once we hold the lock we own $state/daemon.json and
	// remove it on a clean exit, so a stopped daemon leaves no stale file for
	// Status to misread (it reads the file only while the flock is held).
	status := newStatusWriter(cfg.StateDir)
	defer status.remove()
	// The host key is the node's long-lived identity — callers pin it in
	// known_hosts — so it lives in the durable data dir, not the
	// state dir: wiping $state (logs, pid, live status) must never destroy
	// identity. There is no fallback to the state dir: a node with no
	// resolvable data dir cannot keep an identity, so it refuses to start.
	if cfg.DataDir == "" {
		return errors.New("host key: no data dir ($TUNN_DATA, $XDG_DATA_HOME and $HOME all unset)")
	}
	hostKey, err := loadOrCreateHostKey(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("host key: %w", err)
	}
	srv := newInnerServer(hostKey, cfg.Shell)
	srv.log = cfg.Log
	srv.status = status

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
		direct.status = status
		srv.direct = direct
		defer direct.Close()
		go direct.serve(ctx)
	}

	// Start the muxer agent observer for the process lifetime so per-tab since
	// timestamps survive a relay reconnect.
	agents := newAgentObserver(cfg.Shell, cfg.Log)
	srv.agents = agents
	go agents.serve(ctx)

	// Watch local network changes and host sleep/wake for the whole process, so
	// a laptop that wakes or switches Wi-Fi recovers at once: the backoff sleeps
	// below wake on an event, and a live tunnel is probed for liveness instead
	// of waiting out OpenSSH's ServerAlive (up to 45s). A nil change stream (a
	// test that disables the seam) leaves both paths at their plain ctx/timeout.
	changes, unsubNetmon := netmonSubscribe()(ctx)
	if unsubNetmon != nil {
		defer unsubNetmon()
	}
	srv.watch = changes

	connected := false
	backoff := initialBackoff
	// useFallback starts set when the policy forces :443; in auto mode the
	// first direct :22 failure flips it on and the node retries over :443.
	// Once chosen it stays on across reconnects, so a blocked :22 is not
	// re-probed on every drop.
	useFallback := ssh443Mode() == "always" && ssh443Applies(cfg)
	triedFallback := useFallback
	for {
		start := time.Now()
		err := connectOnce(ctx, cfg, srv, direct, &connected, useFallback)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errTunnelNetChanged) {
			// watchTunnel tore the relay tunnel down because a netmon event
			// (a wake or an interface switch) left it half-open. It is a
			// deliberate teardown, not a relay outage: reset the backoff and
			// reconnect at once instead of sleeping out the disconnect timer.
			fmt.Fprintf(cfg.Log, "tunn.sh: relay tunnel torn down after a network change; reconnecting now\n")
			backoff = initialBackoff
			continue
		}
		var fatal *FatalError
		if errors.As(err, &fatal) {
			return err
		}
		if !connected {
			// First direct :22 failure in auto mode: retry over :443 at
			// once, without sleeping.
			if mode := ssh443Mode(); mode == "auto" && !triedFallback && ssh443Applies(cfg) {
				triedFallback = true
				useFallback = true
				fmt.Fprintf(cfg.Log, "tunn.sh: could not reach %s over :22 (%v); retrying over :443\n",
					cfg.Server, errOr(err, "closed"))
				continue
			}
			if err == nil {
				err = errors.New("connection closed")
			}
			// A transient failure before the first successful handshake is
			// not fatal: in detached/container mode there is no supervisor to
			// restart us, so a startup DNS/network blip would otherwise kill
			// the node until a human re-runs `connect`. Retry with backoff
			// instead (a genuine refusal already returned above).
			fmt.Fprintf(cfg.Log, "tunn.sh: could not connect to %s (%v); retrying in %s\n",
				cfg.Server, err, backoff)
			status.reconnecting(liveStatus{
				Relay:     cfg.Server,
				Transport: transportLabel(useFallback),
				LastError: err.Error(),
				RetryIn:   backoff.String(),
			})
			select {
			case <-ctx.Done():
				return nil
			case ch := <-watchChanges(changes):
				// The network came back (a wake from sleep, a Wi-Fi
				// switch): retry at once with a fresh backoff rather
				// than waiting out the rest of the timer.
				fmt.Fprintf(cfg.Log, "tunn.sh: network changed (%s); reconnecting now\n", ch.Reason)
				backoff = initialBackoff
			case <-time.After(jitterBackoff(backoff)):
				backoff = min(backoff*2, 30*time.Second)
			}
			// In auto mode re-arm the :22 → :443 probe on every retry, so both
			// endpoints get a chance once the network comes back (the :443
			// choice sticks for a live connection, not for the whole loop).
			if ssh443Mode() == "auto" && ssh443Applies(cfg) {
				triedFallback = false
				useFallback = false
			}
			continue
		}
		if time.Since(start) > time.Minute {
			backoff = initialBackoff
		}
		fmt.Fprintf(cfg.Log, "tunn.sh: disconnected (%v); reconnecting in %s\n", errOr(err, "closed"), backoff)
		status.reconnecting(liveStatus{
			Relay:     cfg.Server,
			Transport: transportLabel(useFallback),
			LastError: errOr(err, "closed"),
			RetryIn:   backoff.String(),
		})
		select {
		case <-ctx.Done():
			return nil
		case ch := <-watchChanges(changes):
			fmt.Fprintf(cfg.Log, "tunn.sh: network changed (%s); reconnecting now\n", ch.Reason)
			backoff = initialBackoff
		case <-time.After(jitterBackoff(backoff)):
			backoff = min(backoff*2, 30*time.Second)
		}
	}
}

func errOr(err error, s string) string {
	if err == nil {
		return s
	}
	return err.Error()
}

// initialBackoff is the delay before the first retry, doubled on each
// consecutive failure up to 30s. A variable so tests can shrink it — or grow
// it to prove cancellation interrupts the sleep — without real seconds.
var initialBackoff = time.Second

// connectOnce makes one connection attempt against the relay; Run's loop calls
// it (production: runOnce). A variable so a test can drive the retry loop
// without a live relay.
var connectOnce = runOnce

// subscribeNetmon returns this process's shared netmon change stream
// (internal/netmon), which reports a local interface change (a Wi-Fi↔5G roam, a
// link coming up) or a host wake from sleep within one ~2s poll. Every consumer
// in the process shares one poll loop through netmon.Subscribe; a test replaces
// this seam to drive a controllable source of events — or a nil channel, which
// keeps the plain ctx/timeout behaviour.
var subscribeNetmon = netmon.Subscribe

// netmonSeamMu orders every read of the subscribeNetmon seam against a test's
// swap of it. In production the seam is set once at init and only read; but a
// test swaps it, and a goroutine that test already spawned (a listener's
// keepaliveLoop, Run's own watch) can still be reading the seam after the
// test — and its t.Cleanup — have finished, racing the next test's swap. Every
// reader goes through netmonSubscribe and every test swap takes netmonSeamMu,
// so a swap and a read can never interleave.
var netmonSeamMu sync.RWMutex

// netmonSubscribe returns the current netmon subscribe seam under netmonSeamMu.
// Reading it through this accessor is what orders a reader that outlives its
// test against the next test's swap of the seam.
func netmonSubscribe() func(context.Context) (<-chan netmon.Change, func()) {
	netmonSeamMu.RLock()
	defer netmonSeamMu.RUnlock()
	return subscribeNetmon
}

// netmonPingTimeout bounds the liveness probe a network change triggers on the
// live relay tunnel. A package var so tests can shrink it.
var netmonPingTimeout = 2 * time.Second

// jitterBackoff applies ±20% random jitter to a reconnect delay, so the many
// nodes that lost an edge at the same instant (its restart) do not reconnect in
// lockstep and stampede it as it comes back.
func jitterBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

// watchChanges returns the change channel, or a nil channel — which blocks
// forever in a select — when there is none, so a test that disables the seam
// keeps the plain ctx/timeout select.
func watchChanges(changes <-chan netmon.Change) <-chan netmon.Change {
	return changes
}

// errTunnelNetChanged is returned by runOnce when watchTunnel tore the live
// relay tunnel down because a netmon event (a host wake or an interface switch)
// left it half-open. Run treats it like a deliberate teardown — reset the
// backoff and reconnect at once — rather than a relay outage to back off from.
var errTunnelNetChanged = errors.New("relay tunnel torn down after a network change")

// probeSession reports whether the yamux session answers a Ping within
// netmonPingTimeout. A half-open SSH pipe — a laptop that slept, or a Wi-Fi
// switch the relay leg did not ride out — never answers, which is exactly the
// dead link OpenSSH's ServerAlive would otherwise take up to 45s to notice.
func probeSession(sess *yamux.Session) bool {
	done := make(chan error, 1)
	go func() { _, err := sess.Ping(); done <- err }()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(netmonPingTimeout):
		return false
	}
}

// watchTunnel supervises a live relay session against local network changes. On
// each netmon event it pings the session: a tunnel that answers is left
// undisturbed (a roam the relay leg already rode out), one that does not is
// torn down via teardown, so runOnce returns at once and Run reconnects
// immediately instead of waiting out ServerAlive. changes is the shared netmon
// change stream (nil disables the watcher); done ends the watcher when runOnce
// returns for any other reason.
func watchTunnel(ctx context.Context, sess *yamux.Session, changes <-chan netmon.Change, log io.Writer, teardown func(), done <-chan struct{}) {
	if changes == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case ch := <-changes:
			if probeSession(sess) {
				continue
			}
			fmt.Fprintf(log, "tunn.sh: relay tunnel unresponsive after network change (%s); reconnecting\n", ch.Reason)
			teardown()
			return
		}
	}
}

// sshArgs builds the stock ssh invocation opening the node subsystem. When
// fallback is set, ssh reaches the relay through the :443 WebSocket bridge
// (a ProxyCommand) instead of a direct TCP :22 connection.
func sshArgs(cfg Config, fallback bool) []string {
	host, port := splitServer(cfg.Server)
	args := append([]string(nil), cfg.SSH[1:]...)
	args = append(args, "-T", "-s",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3")
	if fallback {
		args = append(args, "-o", "ProxyCommand="+ssh443ProxyCommand(cfg))
	}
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
// environment via internal/stun, the one derivation the node, `tunn dial` and
// `tunn netcheck` share. A loopback relay (a test or a local run) disables WAN
// STUN: the relay host is not a STUN server and no public mapping exists.
func stunConfigFor(cfg Config) StunConfig {
	primary, secondary := stun.ResolvePair(stun.PairConfig{
		Primary:   cfg.StunPrimary,
		Secondary: cfg.StunSecondary,
		RelayHost: RelayHost(cfg.Server),
	})
	return StunConfig{Primary: primary, Secondary: secondary}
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

// yamuxConfig is the node's dial-out yamux session configuration: the defaults
// plus the raised stream window, so the node<->edge tunnel is not throttled to
// window/RTT on a high-BDP link (see netwin). The edge's Mesh.Serve uses the
// same window.
func yamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.KeepAliveInterval = netwin.SessionKeepAlive
	cfg.MaxStreamWindowSize = netwin.SessionStreamWindow
	return cfg
}

func runOnce(ctx context.Context, cfg Config, srv *innerServer, direct *directLink, connected *bool, fallback bool) error {
	cmd := exec.CommandContext(ctx, cfg.SSH[0], sshArgs(cfg, fallback)...)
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
	trackChild(cmd)
	waitErr := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		untrackChild(cmd)
		waitErr <- err
	}()
	conn := &pipeConn{Reader: stdout, WriteCloser: stdin, cmd: cmd}

	sess, err := yamux.Client(conn, yamuxConfig())
	if err != nil {
		conn.Close()
		return err
	}
	defer sess.Close()

	// Probe the live tunnel on every local network change: a session that
	// stops answering is torn down at once — the yamux session closed and the
	// ssh child killed — so this function returns and Run reconnects
	// immediately, instead of the node serving nothing on a half-open socket
	// until OpenSSH's ServerAlive fires 45s later. netChanged marks that the
	// teardown was this watcher's doing, so the sentinel below lets Run skip
	// the reconnect backoff.
	tunnelDone := make(chan struct{})
	defer close(tunnelDone)
	var netChanged atomic.Bool
	go watchTunnel(ctx, sess, srv.watch, cfg.Log, func() {
		netChanged.Store(true)
		_ = conn.Close()
		_ = sess.Close()
	}, tunnelDone)

	result := make(chan error, 1)
	go func() {
		result <- handshake(sess, cfg, srv, direct, connected, fallback)
	}()

	select {
	case err := <-result:
		if netChanged.Load() {
			return errTunnelNetChanged
		}
		return err
	case err := <-waitErr:
		// ssh exited (network / auth failure, or the server hung up).
		sess.Close()
		if netChanged.Load() {
			return errTunnelNetChanged
		}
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

// uploadsRoot is the absolute uploads root a node advertises in its hello:
// <dataDir>/uploads, with dated subdirs written beneath it by clients. It is ""
// when no data dir resolved (the home directory is unresolvable), so the field
// is omitted rather than advertised as a relative path. The client cannot
// compute this itself — it is an SFTP client with no channel to the node's
// environment — so the node resolves it and the client consumes it.
func uploadsRoot(cfg Config) string {
	if cfg.DataDir == "" {
		return ""
	}
	return filepath.Join(cfg.DataDir, "uploads")
}

// handshake runs the control stream and the accept loop.
func handshake(sess *yamux.Session, cfg Config, srv *innerServer, direct *directLink, connected *bool, fallback bool) error {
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
		Uploads:    uploadsRoot(cfg),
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
	srv.agents.setControl(ctrl)
	defer srv.agents.setControl(nil)
	srv.setKeys(w.AuthorizedKeys)

	// Record the live connection for `tunn status` (best-effort; the writer
	// drops any error). The direct fields are re-refreshed later by the STUN
	// keepalive via statusWriter.updateDirect, so a not-yet-complete first
	// gather here just shows the port with no NAT class yet.
	if srv.status != nil {
		nat, port, cands := "", 0, 0
		if direct != nil {
			nat, port = direct.natClass(), direct.port
			cands = len(direct.candidates())
		}
		srv.status.connected(liveStatus{
			Room:       w.Room,
			Node:       w.Name,
			Relay:      cfg.Server,
			Transport:  transportLabel(fallback),
			NAT:        nat,
			DirectPort: port,
			Candidates: cands,
			Shell:      cfg.Shell,
			Since:      time.Now(),
		})
	}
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
	detail := strings.Join(labels(), ", ")
	if cfg.Shell != "" {
		detail += "  shell: " + cfg.Shell
	}
	fmt.Fprintf(cfg.Log, "✔ %s %s as %s  %s\n", verb, w.Room, w.Name, detail)

	if upgradeAvailable(cfg, w.Build) {
		srv.upgradeOnWelcome(cfg, w.Build)
	} else if isUpgradeLeft(cfg, w.Build) {
		fmt.Fprintf(cfg.Log, "tunn.sh: server advertises (%s…), the build this node just left; keeping the current build\n", sumPrefix(w.Build))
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

// selfBuild is the sha256 of the running tunn binary. The server puts the
// sha256 of the client it serves in the welcome; when they differ this node
// replaces itself. A variable so a test can substitute it.
var selfBuild = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	sum, err := fileSHA256(exe)
	if err != nil {
		return ""
	}
	return sum
})

// execPath is os.Executable, a seam so tests can stand in an eligible binary.
var execPath = os.Executable

// execSelf replaces the current process image, a seam for tests.
var execSelf = syscall.Exec

// eligible reports whether the running executable is the update-managed binary
// at <cache>/tunn (the install path `connect` links to): the resolved executable
// path equals it and the entry is not a symlink. A dev, test or package-managed
// binary is therefore never clobbered. TUNN_SYNC=false (as `tunn _sync` uses)
// disables self-upgrade entirely. Mirrors internal/dial.sync's eligibility
// check so both ends agree on who may replace the cached client.
func eligible(cache string) bool {
	if !env.Bool("TUNN_SYNC", true) {
		return false
	}
	exe, err := execPath()
	if err != nil {
		return false
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return false
	}
	bin := filepath.Join(cache, "tunn")
	fi, err := os.Lstat(bin)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return exe == bin
}

// upgradeAvailable reports whether this process should replace itself with the
// client the server serves: only when we are the update-managed $cache/tunn
// binary — so any official install (systemd, launchd, the detached fallback,
// Docker CMD, --foreground) upgrades uniformly, while dev/test/package binaries
// are left alone — only when the server names a different build, and never when
// it names the build this node just left (isUpgradeLeft).
func upgradeAvailable(cfg Config, build string) bool {
	return build != "" && build != selfBuild() && eligible(cfg.CacheDir) && !isUpgradeLeft(cfg, build)
}

// upgradeLeftPath records the build this node last upgraded away from, so it
// can refuse an advert that names it again. It lives in the state dir, not in
// memory: the record has to outlive the exec it describes, because the new
// process image has no memory of the build it just left.
func upgradeLeftPath(state string) string { return filepath.Join(state, "upgrade.left") }

// recordUpgradeLeft records build as the build this node is leaving. Best
// effort: a failed write only costs the guard on the next connect, never the
// upgrade itself.
func recordUpgradeLeft(state, build string) {
	if state == "" || build == "" {
		return
	}
	tmp := upgradeLeftPath(state) + ".tmp"
	if err := os.WriteFile(tmp, []byte(build+"\n"), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, upgradeLeftPath(state))
}

// upgradeLeft returns the build this node last left, or "" when none is
// recorded (a fresh install, or a state dir that was cleared).
func upgradeLeft(state string) string {
	if state == "" {
		return ""
	}
	b, err := os.ReadFile(upgradeLeftPath(state))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// isUpgradeLeft reports whether build is the build this node just left. With
// only shas and no version order, a fleet that advertises two builds at once —
// a rolling deploy running under the node, or a node bouncing between edges on
// different images — would otherwise make it re-exec on every connect, dropping
// the relay and every live session each time. Refusing the build it just left
// ends that ping-pong: the node settles on the newer build instead of following
// the fleet back to the older one. A deliberate roll-back therefore needs an
// explicit `connect` re-run (or clearing $state/upgrade.left); that is the cost
// of not letting an advert drop the relay in a loop.
func isUpgradeLeft(cfg Config, build string) bool {
	return build != "" && build != selfBuild() && upgradeLeft(cfg.StateDir) == build
}

// upgradeOnWelcome acts on a welcome advertising a newer client build. When the
// node is idle it installs the build at once, as before; when it is busy — a
// live inner SSH session or a resumable one — it remembers the
// build and installs it the moment the last session ends (upgradeIfIdle). The
// remembered build is what makes an upgrade skipped at welcome happen at the end
// of that session instead of waiting for the next relay disconnect, which may be
// weeks away.
//
// The build is armed BEFORE the idle check, so a session that opens between the
// check and the re-exec still leaves it pending for that session's own teardown
// (the abort inside upgrade() skips the re-exec rather than dropping a live
// session mid-flight).
func (s *innerServer) upgradeOnWelcome(cfg Config, build string) {
	s.mu.Lock()
	s.pendingBuild, s.pendingCfg = build, cfg
	if s.upgrading {
		s.mu.Unlock()
		return
	}
	s.upgrading = true
	s.mu.Unlock()

	if !s.idle() {
		s.mu.Lock()
		s.upgrading = false
		s.mu.Unlock()
		s.logf("newer client (%s…) available; will upgrade once active sessions end", sumPrefix(build))
		// If the last session ended while s.upgrading was temporarily held,
		// untrackConn's upgradeIfIdle skipped; re-check now.
		s.upgradeIfIdle()
		return
	}
	s.logf("the server serves a newer client (%s…); upgrading", sumPrefix(build))
	err := upgrade(cfg, build, func() bool { return !s.idle() })
	s.mu.Lock()
	s.upgrading = false
	s.mu.Unlock()
	if err != nil {
		s.logf("upgrade: %v; will retry on the next connect", err)
	}
	// Reaching here means the exec did not replace this process: the build is
	// still armed, so the next session teardown or connect retries it.
}

// downloadClient fetches the served client and atomically replaces $cache/tunn,
// verifying its sha256 against want. A seam for tests.
var downloadClient = downloadSelf

// children is the daemon's table of started-but-not-yet-reaped child processes.
//
// It exists for one reason: selfUpgrade re-execs this process image in place
// (same pid). A child still running at that moment would lose the only
// *exec.Cmd that could ever wait on it — the new image has no handle for it —
// so when it exits it stays a zombie child of this pid for the rest of the
// daemon's life. That is the `[ssh] <defunct>` the supervised node accumulates,
// one per upgrade. reapChildren drains this table right before the exec.
var children struct {
	mu   sync.Mutex
	list []*trackedChild
}

// trackedChild is a started child process whose Wait has not yet reaped it.
// done is closed once it has been, releasing a reapChildren waiting on it.
type trackedChild struct {
	cmd  *exec.Cmd
	done chan struct{}
}

// trackChild records a started cmd so reapChildren can reap it before a
// self-upgrade re-exec. Every spawn site must pair it with untrackChild once it
// has Wait()ed the child.
func trackChild(cmd *exec.Cmd) {
	tc := &trackedChild{cmd: cmd, done: make(chan struct{})}
	children.mu.Lock()
	children.list = append(children.list, tc)
	children.mu.Unlock()
}

// untrackChild marks a tracked child reaped: it is removed from the table and
// any reapChildren blocked on it is released. It is a no-op for an untracked
// cmd, so a spawn site that may or may not wait (a cancelled web command) can
// call it unconditionally.
func untrackChild(cmd *exec.Cmd) {
	children.mu.Lock()
	for i, tc := range children.list {
		if tc.cmd == cmd {
			children.list = append(children.list[:i], children.list[i+1:]...)
			children.mu.Unlock()
			close(tc.done)
			return
		}
	}
	children.mu.Unlock()
}

// reapChildren kills every outstanding child and waits for its reaper, so none
// of them survives the self-upgrade re-exec as an unreaped zombie of the new
// image. Killing is the right call: the upgrade runs only when the node is idle
// (innerServer.idle), so there is no live session to preserve, and a child that
// outlived the exec would die of its closed descriptors anyway — it just would
// never be waited on.
func reapChildren(timeout time.Duration) {
	children.mu.Lock()
	live := append([]*trackedChild(nil), children.list...)
	children.mu.Unlock()
	for _, tc := range live {
		if p := tc.cmd.Process; p != nil {
			_ = p.Kill()
		}
		select {
		case <-tc.done:
		case <-time.After(timeout):
		}
	}
}

// errUpgradeAborted reports that an upgrade was cancelled after the download
// because the node stopped being idle — a session opened while the download was
// in flight — so the re-exec was skipped and the live session is not replaced
// mid-flight. $cache/tunn has already been updated by then; only the running
// process keeps its old image.
var errUpgradeAborted = errors.New("upgrade aborted: node became busy")

// selfUpgrade downloads the client the server serves, verifies and atomically
// replaces $cache/tunn, then re-execs the new binary in place (same PID). Unlike
// a service-manager restart, syscall.Exec works under systemd, launchd, a
// detached Setsid launcher, and as container PID 1 alike. On success it never
// returns; any return is a failure to replace, and the node keeps running on the
// old build until its next connect.
func selfUpgrade(cfg Config, build string) error {
	return upgrade(cfg, build, nil)
}

// upgrade downloads the client the server serves, verifies and atomically
// replaces $cache/tunn, then re-execs the new binary in place (same PID). It is
// selfUpgrade with an optional abort check: when abort is non-nil and reports
// true after the download and right before the re-exec, upgrade returns
// errUpgradeAborted instead of replacing the process image, so a session that
// opened during the download is not dropped. The download is not repeated — only
// the re-exec is skipped.
func upgrade(cfg Config, build string, abort func() bool) error {
	if err := downloadClient(context.Background(), cfg, build); err != nil {
		return err
	}
	if abort != nil && abort() {
		return errUpgradeAborted
	}
	// Record the build being left before the exec: the new image cannot know
	// it, and upgradeAvailable uses it to refuse a return to it.
	recordUpgradeLeft(cfg.StateDir, selfBuild())
	// Reap the daemon's children before replacing the image: none of them
	// survives the exec (it closes their descriptors), and a child the new image
	// has no *exec.Cmd for would stay an unreaped zombie of this pid forever.
	reapChildren(5 * time.Second)
	return execSelf(filepath.Join(cfg.CacheDir, "tunn"), os.Args, os.Environ())
}

// preflightTimeout bounds the `tmp version` smoke check.
const preflightTimeout = 5 * time.Second

// preflightCheck runs the freshly downloaded binary with `version` and requires
// a zero exit within preflightTimeout, so a corrupt or foreign binary never
// replaces a working $cache/tunn. A seam for tests.
var preflightCheck = func(ctx context.Context, path string) error {
	cctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, path, "version")
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pre-flight check failed: %w", err)
	}
	return nil
}

// renameFile is os.Rename, a seam so tests can inject rename errors.
var renameFile = os.Rename

// replaceClientFile atomically renames src over dst. On macOS, renaming over
// the running client binary can fail with EPERM (and on some systems
// EBUSY/ETXTBSY); in that case it moves dst aside, renames src into place and
// drops the moved-aside file. src is already fully written, checksum-verified,
// chmod'd and pre-flight checked, so a half-written dst is never observable.
// dst always ends up holding a complete binary: if the retry rename fails the
// old file is restored, so the node never loses its only client. Any other
// error is returned unchanged without touching dst.
func replaceClientFile(src, dst string) error {
	err := renameFile(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EBUSY) && !errors.Is(err, syscall.ETXTBSY) {
		return err
	}
	// Move the existing binary aside, install the new one, then drop the old.
	// If the move-aside fails (e.g. dst does not exist) there is nothing to
	// restore, so surface the original rename error.
	bak := dst + ".old"
	if rerr := renameFile(dst, bak); rerr != nil {
		return err
	}
	if rerr := renameFile(src, dst); rerr != nil {
		if restoreErr := renameFile(bak, dst); restoreErr != nil {
			return fmt.Errorf("%w (restoring old client failed: %v)", err, restoreErr)
		}
		return err
	}
	os.Remove(bak)
	return nil
}

// downloadSelf fetches `ssh <server> download <platform>` into a unique temp
// file in cfg.CacheDir, verifies its sha256 equals want, chmods it 0755, runs
// the `tmp version` pre-flight check, and only then replaces <cache>/tunn. On
// any failure it removes the temp file and leaves the existing binary
// untouched.
func downloadSelf(ctx context.Context, cfg Config, want string) error {
	host, port := splitServer(cfg.Server)
	args := append([]string(nil), cfg.SSH[1:]...)
	args = append(args, "-T", "-o", "ConnectTimeout=10", "-o", "BatchMode=yes")
	if port != "" {
		args = append(args, "-p", port)
	}
	args = append(args, host, "download", runtime.GOOS+"/"+runtime.GOARCH)
	cmd := exec.CommandContext(ctx, cfg.SSH[0], args...)
	f, err := os.CreateTemp(cfg.CacheDir, "tunn.dl.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	var stderr strings.Builder
	cmd.Stdout, cmd.Stderr = f, &stderr
	runErr := cmd.Run()
	if cerr := f.Close(); runErr == nil {
		runErr = cerr
	}
	if runErr != nil {
		os.Remove(tmp)
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%v: %s", runErr, msg)
		}
		return runErr
	}
	got, err := fileSHA256(tmp)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if got != want {
		os.Remove(tmp)
		return errors.New("checksum mismatch for tunn client")
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := preflightCheck(ctx, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := replaceClientFile(tmp, filepath.Join(cfg.CacheDir, "tunn")); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// fileSHA256 is the hex sha256 of the file at path.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// advertisedStreams is the stream-kind set a node puts in its hello: the base
// kinds it always serves (StreamSSHResume only when resume is enabled; the
// diagnostic stream always), plus the in-room peer-relay capability when its
// direct listener is up and it has not opted out (--peer-relay=false). A node
// without the capability is never picked as R. Resume is advertised exactly when
// enableResume ran, so the punch's PunchResp.Resume and this set agree.
func advertisedStreams(direct *directLink, noRelay, resume bool) []string {
	streams := []string{proto.StreamSSH}
	if resume {
		streams = append(streams, proto.StreamSSHResume)
	}
	streams = append(streams, proto.StreamPunch, proto.StreamDiag)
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
