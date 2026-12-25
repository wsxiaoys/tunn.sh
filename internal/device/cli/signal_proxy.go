package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/winconsole"
)

// Proxy half (`tunn _signal`) of the persistent multiplexed signaling path:
// binds the Unix socket immediately, keeps one `ssh -T <relay> signal` child
// open, and hands it to serveSignalMux. On upstream EOF, per-request failure,
// netmon change, retire, or idle timeout it removes the socket and exits so the
// next call transparently respawns a fresh stream (or RunSignalProxyPersistent
// rebuilds it under `tunn _daemon`).

const (
	// SignalIdleDefault is how long an idle signal proxy stays up before it
	// exits and removes its socket. TUNN_SIGNAL_IDLE overrides it.
	SignalIdleDefault = 4 * time.Hour
	// defaultSignalReconnectDelay is the backoff between upstream reconnect
	// attempts of a persistent proxy. It is deliberately unhurried: a
	// persistent upstream that cannot authenticate would otherwise respawn ssh
	// in a tight loop.
	defaultSignalReconnectDelay = 5 * time.Second
	// PersistentSignalIdle is the Idle value a long-lived supervisor (the `tunn
	// _daemon` supervisor) passes: the proxy never idles out, so it stays bound
	// until the process exits or its context is cancelled. A plain `tunn
	// _signal` keeps SignalIdleDefault.
	PersistentSignalIdle = time.Duration(-1)
)

// SignalProxyConfig configures the `tunn _signal` proxy.
type SignalProxyConfig struct {
	Relay string        // relay ssh host (or host:port)
	Sock  string        // Unix socket path ("" = derived from identity)
	Idle  time.Duration // idle timeout before the proxy exits (0 = SignalIdleDefault; negative = never idle out)
	SSH   []string      // ssh command prefix (default $TUNN_SSH or ["ssh"])
	Log   io.Writer     // diagnostics (nil = discard)

	// Optional pluggable uplink stream opener (e.g. node.SignalOpener).
	// When OpenUplink is nil, RunSignalProxy unconditionally spawns the
	// standalone `ssh -T <relay> signal` child (preserving `tunn _signal`).
	// When OpenUplink is non-nil:
	// - If UplinkReady == nil || UplinkReady(), the proxy binds its Unix socket
	//   and lazily opens an uplink stream via OpenUplink(ctx) on the first
	//   signal request (zero extra SSH connections, zero idle goroutines).
	// - If OpenUplink fails or UplinkReady() is false, it falls back to
	//   `ssh -T <relay> signal` only when AllowSSHFallback is true.
	// - If neither uplink is ready nor AllowSSHFallback is true, RunSignalProxy
	//   returns ErrSignalNoUpstream without binding the Unix socket.
	OpenUplink       func(ctx context.Context) (io.ReadWriteCloser, error)
	UplinkReady      func() bool
	AllowSSHFallback bool

	// Test seams (zero values fall back to production defaults).
	reconnectDelay  time.Duration
	subscribeNetmon func(context.Context) (<-chan netmon.Change, func())
	runtimeDir      string
	disableSSH443   bool
	socketIDFn      func(string) (socketIdentity, error)
}

func (cfg SignalProxyConfig) dir() string {
	if cfg.runtimeDir != "" {
		return cfg.runtimeDir
	}
	return runtimeDir()
}

func (cfg SignalProxyConfig) ensureDir() (string, error) {
	dir := cfg.dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func (cfg SignalProxyConfig) resolvedSSH() []string {
	if len(cfg.SSH) > 0 {
		return cfg.SSH
	}
	return signalSSHCmd()
}

func (cfg SignalProxyConfig) client() signalClient {
	return signalClient{
		runtimeDir: cfg.runtimeDir,
		sshCmd:     cfg.resolvedSSH(),
	}
}

func (cfg SignalProxyConfig) socketPath() string {
	return cfg.client().socketPath(cfg.Relay)
}

func (cfg SignalProxyConfig) lockPath() string {
	return cfg.client().lockPath(cfg.Relay)
}

func (cfg SignalProxyConfig) effectiveReconnectDelay() time.Duration {
	if cfg.reconnectDelay > 0 {
		return cfg.reconnectDelay
	}
	return defaultSignalReconnectDelay
}

func (cfg SignalProxyConfig) socketIdentityFn() func(string) (socketIdentity, error) {
	if cfg.socketIDFn != nil {
		return cfg.socketIDFn
	}
	return statSocketIdentity
}

// ErrSignalIdle is the reason RunSignalProxy returns when its idle timer fires:
// a clean shutdown, not an error.
var ErrSignalIdle = errors.New("signal: idle timeout")

// ErrSignalNetChanged is the reason RunSignalProxy returns when netmon reports a
// host wake or a network-interface change: the persistent upstream `ssh signal`
// stream is then almost certainly half-open (the laptop slept or moved to a new
// network), so the proxy tears itself down at once instead of handing the next
// request to a dead stream and stalling for signalRequestTimeout. It is a clean
// shutdown, like ErrSignalIdle: callers immediately fall back and the next call
// transparently respawns a fresh proxy.
var ErrSignalNetChanged = errors.New("signal: network changed")

// ErrSignalRetired is the reason RunSignalProxy returns when a local caller
// retires the proxy via signalOpRetire (e.g. after a transport drop or network
// roam). Like ErrSignalNetChanged, it is a clean teardown so the next call
// spawns a fresh proxy and RunSignalProxyPersistent rebuilds immediately.
var ErrSignalRetired = errors.New("signal: retired")

// ErrSignalNoUpstream is returned by RunSignalProxy when OpenUplink is
// configured, UplinkReady reports false, and AllowSSHFallback is false. The
// Unix socket is not bound so on-demand `tunn _signal` can take over cleanly.
var ErrSignalNoUpstream = errors.New("signal: no upstream available")

// RunSignalProxy runs the `tunn _signal` proxy: it binds the Unix socket
// immediately (so a caller can connect within milliseconds), starts one
// persistent `ssh -T <relay> signal` child, and multiplexes local callers'
// requests onto it until the child ends or the proxy goes idle. Either way it
// removes its socket and returns, so the next call respawns a fresh stream.
func RunSignalProxy(ctx context.Context, cfg SignalProxyConfig) error {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	wantSock := cfg.socketPath()
	if cfg.Sock == "" {
		cfg.Sock = wantSock
	} else if cfg.Sock != wantSock {
		// The socket name must encode the identity this proxy acts as; a name
		// that does not would key one principal's authenticated stream to
		// another's name. The caller always passes the name it computed from its
		// own identity, so this only trips on a mismatched --sock. It is the
		// connect-time guard that lets naming be the only line of defence
		// without adding an identity frame to the wire.
		return fmt.Errorf("signal: sock %q is not this identity's socket (%q)", cfg.Sock, wantSock)
	}
	if cfg.Idle == 0 {
		cfg.Idle = SignalIdleDefault
	}
	if cfg.OpenUplink != nil && cfg.UplinkReady != nil && !cfg.UplinkReady() && !cfg.AllowSSHFallback {
		return ErrSignalNoUpstream
	}
	if _, err := cfg.ensureDir(); err != nil {
		return err
	}
	_ = os.Remove(cfg.Sock)
	ln, err := net.Listen("unix", cfg.Sock)
	if err != nil {
		return err
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	statID := cfg.socketIdentityFn()
	sockID, sockIDErr := statID(cfg.Sock)
	if sockIDErr != nil || !sockID.valid() {
		if sockIDErr == nil {
			sockIDErr = errors.New("invalid socket identity")
		}
		sockID = socketIdentity{}
		fmt.Fprintf(cfg.Log, "signal: cannot record identity of socket %s (%v); it will not be removed on teardown\n", cfg.Sock, sockIDErr)
	}
	defer func() {
		guard, err := flock.TryLock(cfg.lockPath(), 0o644)
		if err != nil {
			// Another spawner holds the lock and is replacing the socket.
			return
		}
		defer guard.Release()
		if !sockID.valid() {
			fmt.Fprintf(cfg.Log, "signal: skipping socket removal for %s: unknown bound identity (%v)\n", cfg.Sock, sockIDErr)
			return
		}
		curID, err := statID(cfg.Sock)
		if err != nil {
			return
		}
		if !sockID.same(curID) {
			fmt.Fprintf(cfg.Log, "signal: skipping socket removal for %s: replaced (bound=%s current=%s)\n", cfg.Sock, sockID, curID)
			return
		}
		_ = os.Remove(cfg.Sock)
	}()
	if err := os.Chmod(cfg.Sock, 0o600); err != nil {
		ln.Close()
		return err
	}
	sub := cfg.subscribeNetmon
	if sub == nil {
		sub = netmon.Subscribe
	}
	changes, unsubNetmon := sub(ctx)
	if unsubNetmon != nil {
		defer unsubNetmon()
	}
	if cfg.OpenUplink == nil {
		cmd, up, err := startSignalUpstream(ctx, cfg)
		if err != nil {
			ln.Close()
			return err
		}
		err = serveSignalMux(ctx, ln, up, cfg.Idle, changes)
		// The upstream ssh is our child: reap it (killing it via up.Close if it is
		// still running) so the proxy process exits promptly.
		go func() { _ = cmd.Wait() }()
		return err
	}
	openUpstream := func(openCtx context.Context) (signalUpstream, func(), error) {
		if cfg.UplinkReady == nil || cfg.UplinkReady() {
			st, err := cfg.OpenUplink(openCtx)
			if err == nil {
				return st, nil, nil
			}
			if !cfg.AllowSSHFallback {
				return nil, nil, err
			}
			fmt.Fprintf(cfg.Log, "signal: uplink stream failed (%v); falling back to ssh\n", err)
		} else if !cfg.AllowSSHFallback {
			return nil, nil, ErrSignalNoUpstream
		}
		cmd, up, err := startSignalUpstream(openCtx, cfg)
		if err != nil {
			return nil, nil, err
		}
		return up, func() { go func() { _ = cmd.Wait() }() }, nil
	}
	return serveSignalMuxLazy(ctx, ln, openUpstream, cfg.Idle, changes)
}

// RunSignalProxyPersistent runs RunSignalProxy for the process lifetime,
// reconnecting the upstream `ssh <relay> signal` stream after each failure
// until ctx is done. It is what the long-lived `tunn _daemon` supervisor hosts:
// the socket stays bound across upstream reconnects, so `tunn dial` keeps
// finding a warm `_signal` without the on-demand respawn a plain `tunn _signal`
// relies on. A netmon teardown (ErrSignalNetChanged) rebuilds the upstream
// immediately — it is a deliberate teardown on a host wake or an interface
// switch, and the caller wants a warm socket again at once — while every other
// failure waits reconnectDelay so an unreachable relay cannot spin-loop
// ssh. It never returns a nil error except when ctx is cancelled (the socket is
// then removed by RunSignalProxy's defer).
func RunSignalProxyPersistent(ctx context.Context, cfg SignalProxyConfig) error {
	if cfg.Idle == 0 {
		cfg.Idle = PersistentSignalIdle
	}
	delay := cfg.effectiveReconnectDelay()
	for {
		err := RunSignalProxy(ctx, cfg)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrSignalNetChanged) || errors.Is(err, ErrSignalRetired) {
			// The upstream was torn down on purpose: a host wake, interface
			// switch, or local retire left the persistent stream stale, so the
			// callers want a fresh one right away. Rebuild with no delay
			// instead of leaving the socket cold for reconnectDelay
			// just as the user resumes working. Loop back and let the
			// top-of-loop ctx.Err() check end a cancelled context cleanly.
			if cfg.Log != nil {
				if errors.Is(err, ErrSignalRetired) {
					fmt.Fprintf(cfg.Log, "signal: retired; rebuilding upstream now\n")
				} else {
					fmt.Fprintf(cfg.Log, "signal: network changed; rebuilding upstream now\n")
				}
			}
			continue
		}
		if errors.Is(err, ErrSignalNoUpstream) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			continue
		}
		// Any other failure may be a genuinely unreachable relay, so keep the
		// unhurried reconnect delay to avoid respawning ssh in a tight loop.
		if cfg.Log != nil {
			fmt.Fprintf(cfg.Log, "signal: upstream ended (%v); reconnecting in %s\n", err, delay)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// signalUpstream is the read/write half of the persistent `ssh <relay> signal`
// child: the proxy writes SignalReq lines to it and reads SignalResp lines.
type signalUpstream interface {
	io.Reader
	io.Writer
	io.Closer
}

// startSignalUpstream starts the persistent `ssh -T <relay> signal` child and
// returns it with its stdio as the upstream.
func startSignalUpstream(ctx context.Context, cfg SignalProxyConfig) (*exec.Cmd, signalUpstream, error) {
	sshCmd := cfg.resolvedSSH()
	proxyCmd := ""
	if !cfg.disableSSH443 {
		if pc, ok := ssh443Proxy(ctx, cfg.Relay, sshCmd); ok {
			proxyCmd = pc
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	args := signalUpstreamArgs(cfg.Relay, proxyCmd)
	cmd := exec.Command(sshCmd[0], append(append([]string(nil), sshCmd[1:]...), args...)...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	// Leave cmd.Stderr nil so os/exec attaches fd 2 directly to os.DevNull
	// without allocating an extra os.Pipe or io.Copy goroutine (which could
	// also block cmd.Wait if a ProxyCommand grandchild inherits stderr).
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	up := &pipeUpstream{r: stdout, w: stdin, kill: func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}}
	return cmd, up, nil
}

// signalUpstreamArgs builds `ssh [opts] <host> signal`. It keeps the connection
// alive with ssh's own keepalives so a dead path surfaces as an upstream EOF
// instead of a silently half-open stream.
func signalUpstreamArgs(relay, proxyCmd string) []string {
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=2",
	}
	if proxyCmd != "" {
		args = append(args, "-o", "ProxyCommand="+proxyCmd)
	} else {
		args = append(args, "-o", "ProxyCommand=none")
	}
	host, port := ssh443.SplitRelay(relay)
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	return append(args, host, "signal")
}

// pipeUpstream is the ssh child's stdin/stdout as a signalUpstream. Close kills
// the child (the socket teardown is the caller's job).
type pipeUpstream struct {
	r    io.ReadCloser
	w    io.WriteCloser
	kill func()
}

func (u *pipeUpstream) Read(b []byte) (int, error)  { return u.r.Read(b) }
func (u *pipeUpstream) Write(b []byte) (int, error) { return u.w.Write(b) }
func (u *pipeUpstream) Close() error {
	_ = u.w.Close()
	_ = u.r.Close()
	if u.kill != nil {
		u.kill()
	}
	return nil
}
