package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/winconsole"
)

// Proxy half (`tunn _signal`) of the persistent multiplexed signaling path:
// binds the Unix socket immediately, keeps one `ssh -T <relay> signal` child
// open, and hands it to serveSignalMux. On upstream EOF, per-request failure,
// netmon change, retire, or idle timeout a plain `tunn _signal` removes its
// socket and exits so the next call transparently respawns a fresh stream,
// while RunSignalProxyPersistent keeps the socket persistently bound across
// upstream reconnects.

const (
	// SignalIdleDefault is how long an idle signal proxy stays up before it
	// exits and removes its socket. TUNN_SIGNAL_IDLE overrides it.
	SignalIdleDefault = 4 * time.Hour
	// PersistentSignalIdle is the Idle value a long-lived supervisor (the `tunn
	// _daemon` supervisor) passes: the proxy never idles out, so it stays bound
	// until the process exits or its context is cancelled. A plain `tunn
	// _signal` keeps SignalIdleDefault.
	PersistentSignalIdle = time.Duration(-1)
	// healthyUpstreamWindow is how long an upstream must stay alive before a
	// subsequent failure resets the reconnect backoff schedule.
	healthyUpstreamWindow = 10 * time.Second
)

// defaultSignalReconnectBackoff is the bounded exponential backoff schedule
// between upstream reconnect attempts of RunSignalProxyPersistent.
var defaultSignalReconnectBackoff = []time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
	5 * time.Second,
}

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

	// Wake, when non-nil, signals RunSignalProxyPersistent that a preferred
	// uplink (such as node.SignalOpener) just became available so any active
	// reconnect backoff wakes up immediately and resets.
	Wake <-chan struct{}

	// Test seams (zero values fall back to production defaults).
	reconnectDelay    time.Duration
	subscribeNetmon   func(context.Context) (<-chan netmon.Change, func())
	runtimeDir        string
	disableSSH443     bool
	socketIDFn        func(string) (socketIdentity, error)
	pingThreshold     time.Duration
	idlePingThreshold time.Duration
	pingTimeout       time.Duration
	now               func() time.Time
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

func (cfg SignalProxyConfig) backoffFor(attempt int) time.Duration {
	if cfg.reconnectDelay > 0 {
		return cfg.reconnectDelay
	}
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= len(defaultSignalReconnectBackoff) {
		attempt = len(defaultSignalReconnectBackoff) - 1
	}
	return defaultSignalReconnectBackoff[attempt]
}

func (cfg SignalProxyConfig) socketIdentityFn() func(string) (socketIdentity, error) {
	if cfg.socketIDFn != nil {
		return cfg.socketIDFn
	}
	return statSocketIdentity
}

func (cfg SignalProxyConfig) muxOptions(persistent bool, onUpEnded func(error), onRetireWake func()) signalMuxOptions {
	return signalMuxOptions{
		persistent:        persistent,
		pingThreshold:     cfg.pingThreshold,
		idlePingThreshold: cfg.idlePingThreshold,
		pingTimeout:       cfg.pingTimeout,
		now:               cfg.now,
		onUpstreamEnded:   onUpEnded,
		onRetireWake:      onRetireWake,
	}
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

// ErrSignalDenied is the reason RunSignalProxy returns (or
// RunSignalProxyPersistent drops its upstream) when the relay answers a signal
// RPC with link.ErrCodeDenied: the upstream `ssh signal` stream may have
// authenticated with a stale, rotated, or unintended fallback key, so the proxy
// retires that upstream after delivering the denial instead of staying
// poisoned indefinitely.
var ErrSignalDenied = errors.New("signal: permission denied")

// ErrSignalNoUpstream is returned by RunSignalProxy when OpenUplink is
// configured, UplinkReady reports false, and AllowSSHFallback is false. The
// Unix socket is not bound so on-demand `tunn _signal` can take over cleanly.
var ErrSignalNoUpstream = errors.New("signal: no upstream available")

// acquireSignalLock acquires cfg.lockPath() exclusively, polling briefly so
// context cancellation is honored cleanly.
func acquireSignalLock(ctx context.Context, lockPath string) (*flock.Guard, error) {
	for {
		guard, err := flock.TryLock(lockPath, 0o644)
		if err == nil {
			return guard, nil
		}
		if !errors.Is(err, flock.ErrWouldBlock) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// retireExistingForTakeover asks any existing proxy owning sock to shut down
// cleanly via signalOpRetire{Shutdown: true} before the caller replaces sock,
// preventing a displaced standalone `tunn _signal` from lingering as an orphan
// holding an open SSH connection.
func retireExistingForTakeover(ctx context.Context, sock string) {
	fi, err := os.Stat(sock)
	if err != nil {
		return
	}
	if !signalDialable(sock) {
		return
	}
	raw, err := signalPayload(signalRetireReq{Shutdown: true})
	if err != nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, signalRetireTimeout)
	defer cancel()
	resp, err := signalRoundTrip(rctx, sock, proto.SignalReq{ID: 1, Op: signalOpRetire, Payload: raw})
	if err != nil || !resp.OK {
		return
	}
	for {
		cur, err := os.Stat(sock)
		if err != nil || !os.SameFile(fi, cur) || !signalDialable(sock) {
			return
		}
		select {
		case <-rctx.Done():
			return
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func normalizeSignalProxyConfig(cfg *SignalProxyConfig, defaultIdle time.Duration) error {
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
		cfg.Idle = defaultIdle
	}
	return nil
}

// bindSignalListener binds cfg.Sock under cfg.lockPath() (retiring any existing
// proxy via signalOpRetire before replacing the socket file) and returns the
// listener alongside a cleanup func that removes cfg.Sock only if our recorded
// socket identity still owns it.
//
// When requireLock is true (RunSignalProxyPersistent), it waits for
// cfg.lockPath() to serialize with any concurrent signalClient.spawn. When
// requireLock is false (standalone RunSignalProxy), it uses TryLock so a child
// spawned by signalClient.spawn (which already holds cfg.lockPath() during
// waitForSignal) never deadlocks with its spawner.
func bindSignalListener(ctx context.Context, cfg SignalProxyConfig, requireLock bool) (net.Listener, func(), error) {
	if _, err := cfg.ensureDir(); err != nil {
		return nil, nil, err
	}
	var (
		guard *flock.Guard
		err   error
	)
	if requireLock {
		guard, err = acquireSignalLock(ctx, cfg.lockPath())
		if err != nil {
			return nil, nil, err
		}
	} else {
		guard, err = flock.TryLock(cfg.lockPath(), 0o644)
		if err != nil && !errors.Is(err, flock.ErrWouldBlock) {
			return nil, nil, err
		}
	}
	releaseGuard := func() {
		if guard != nil {
			_ = guard.Release()
			guard = nil
		}
	}
	if guard != nil {
		retireExistingForTakeover(ctx, cfg.Sock)
	}
	ln, err := listenAndPlaceSignalSocket(cfg.Sock)
	if err != nil {
		releaseGuard()
		return nil, nil, err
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
	releaseGuard()

	cleanup := func() {
		_ = ln.Close()
		g, err := flock.TryLock(cfg.lockPath(), 0o644)
		if err != nil {
			// Another spawner holds the lock and is replacing the socket.
			return
		}
		defer g.Release()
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
	}
	return ln, cleanup, nil
}

// RunSignalProxy runs the `tunn _signal` proxy: it binds the Unix socket
// immediately (so a caller can connect within milliseconds), starts one
// persistent `ssh -T <relay> signal` child, and multiplexes local callers'
// requests onto it until the child ends or the proxy goes idle. Either way it
// removes its socket and returns, so the next call respawns a fresh stream.
func RunSignalProxy(ctx context.Context, cfg SignalProxyConfig) error {
	if err := normalizeSignalProxyConfig(&cfg, SignalIdleDefault); err != nil {
		return err
	}
	if cfg.OpenUplink != nil && cfg.UplinkReady != nil && !cfg.UplinkReady() && !cfg.AllowSSHFallback {
		return ErrSignalNoUpstream
	}
	ln, cleanup, err := bindSignalListener(ctx, cfg, false)
	if err != nil {
		return err
	}
	defer cleanup()

	sub := cfg.subscribeNetmon
	if sub == nil {
		sub = netmon.Subscribe
	}
	changes, unsubNetmon := sub(ctx)
	if unsubNetmon != nil {
		defer unsubNetmon()
	}
	opts := cfg.muxOptions(false, nil, nil)
	if cfg.OpenUplink == nil {
		cmd, up, err := startSignalUpstream(ctx, cfg)
		if err != nil {
			return err
		}
		err = serveSignalMuxWithOpts(ctx, ln, up, nil, cfg.Idle, changes, opts)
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
	return serveSignalMuxWithOpts(ctx, ln, nil, openUpstream, cfg.Idle, changes, opts)
}

// RunSignalProxyPersistent binds cfg.Sock once under cfg.lockPath() (retiring
// any pre-existing proxy cleanly) and keeps the listener persistently bound
// across upstream reconnects for the process lifetime until ctx is done. It is
// what the long-lived `tunn _daemon` supervisor hosts: `tunn dial` keeps
// finding a warm `_signal` socket without on-demand respawns or orphaned
// `tunn _signal` processes during reconnect gaps.
//
// Deliberate teardowns (ErrSignalNetChanged, ErrSignalRetired) and Wake
// notifications reset backoff and rebuild immediately; genuine upstream
// failures use bounded exponential backoff (100ms -> 250ms -> 500ms -> 1s ->
// 5s). The socket is removed only when ctx is cancelled (or a takeover
// Shutdown retire arrives).
func RunSignalProxyPersistent(ctx context.Context, cfg SignalProxyConfig) error {
	if err := normalizeSignalProxyConfig(&cfg, PersistentSignalIdle); err != nil {
		return err
	}

	// If OpenUplink is configured without SSH fallback and the uplink is not
	// yet ready, wait before binding so an on-demand `tunn _signal` is not
	// blocked by a socket with no usable upstream.
	if cfg.OpenUplink != nil && cfg.UplinkReady != nil && !cfg.AllowSSHFallback {
		attempt := 0
		for !cfg.UplinkReady() {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			timer := time.NewTimer(cfg.backoffFor(attempt))
			attempt++
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-cfg.Wake:
				timer.Stop()
				attempt = 0
			case <-timer.C:
			}
		}
	}

	ln, cleanup, err := bindSignalListener(ctx, cfg, true)
	if err != nil {
		return err
	}
	defer cleanup()

	sub := cfg.subscribeNetmon
	if sub == nil {
		sub = netmon.Subscribe
	}
	changes, unsubNetmon := sub(ctx)
	if unsubNetmon != nil {
		defer unsubNetmon()
	}

	if cfg.OpenUplink != nil {
		var (
			backoffMu    sync.Mutex
			failCount    int
			blockedUntil time.Time
		)
		resetBackoff := func() {
			backoffMu.Lock()
			failCount = 0
			blockedUntil = time.Time{}
			backoffMu.Unlock()
		}
		noteFailure := func() {
			backoffMu.Lock()
			delay := cfg.backoffFor(failCount)
			failCount++
			blockedUntil = time.Now().Add(delay)
			backoffMu.Unlock()
		}
		openUpstream := func(openCtx context.Context) (signalUpstream, func(), error) {
			backoffMu.Lock()
			blocked := !blockedUntil.IsZero() && time.Now().Before(blockedUntil)
			backoffMu.Unlock()
			if blocked {
				return nil, nil, ErrSignalNoUpstream
			}
			if cfg.UplinkReady == nil || cfg.UplinkReady() {
				st, err := cfg.OpenUplink(openCtx)
				if err == nil {
					resetBackoff()
					return st, nil, nil
				}
				if !cfg.AllowSSHFallback {
					noteFailure()
					return nil, nil, err
				}
				fmt.Fprintf(cfg.Log, "signal: uplink stream failed (%v); falling back to ssh\n", err)
			} else if !cfg.AllowSSHFallback {
				noteFailure()
				return nil, nil, ErrSignalNoUpstream
			}
			cmd, up, err := startSignalUpstream(openCtx, cfg)
			if err != nil {
				noteFailure()
				return nil, nil, err
			}
			resetBackoff()
			return up, func() { go func() { _ = cmd.Wait() }() }, nil
		}
		p := newSignalMux(ctx, ln, nil, openUpstream, cfg.Idle, cfg.muxOptions(true, nil, resetBackoff))
		for {
			select {
			case <-p.done:
				return p.stopErr
			case <-ctx.Done():
				return p.stop(ctx.Err())
			case <-changes:
				fmt.Fprintf(cfg.Log, "signal: network changed; resetting upstream now\n")
				resetBackoff()
				p.dropUpstream(nil, ErrSignalNetChanged)
			case <-cfg.Wake:
				resetBackoff()
			}
		}
	}

	// Eager SSH mode: keep ln persistently bound while supervising and
	// reconnecting the upstream `ssh -T <relay> signal` stream.
	upEnded := make(chan error, 1)
	retireWake := make(chan struct{}, 1)
	onUpEnded := func(err error) {
		select {
		case upEnded <- err:
		default:
		}
	}
	onRetireWake := func() {
		select {
		case retireWake <- struct{}{}:
		default:
		}
	}
	p := newSignalMux(ctx, ln, nil, nil, cfg.Idle, cfg.muxOptions(true, onUpEnded, onRetireWake))
	backoffAttempt := 0
	for {
		if ctx.Err() != nil {
			return p.stop(ctx.Err())
		}
		select {
		case <-p.done:
			return p.stopErr
		default:
		}

		select {
		case <-retireWake:
		default:
		}
		startedAt := time.Now()
		cmd, up, err := startSignalUpstream(p.muxCtx, cfg)
		if err == nil {
			select {
			case <-upEnded:
			default:
			}
			select {
			case <-retireWake:
			default:
			}
			reap := func() { go func() { _ = cmd.Wait() }() }
			if !p.setUpstream(up, reap) {
				return p.stopErr
			}
			var endErr error
			select {
			case endErr = <-upEnded:
			case <-changes:
				fmt.Fprintf(cfg.Log, "signal: network changed; rebuilding upstream now\n")
				p.dropUpstream(up, ErrSignalNetChanged)
				backoffAttempt = 0
				continue
			case <-p.done:
				return p.stopErr
			case <-ctx.Done():
				return p.stop(ctx.Err())
			}
			if ctx.Err() != nil {
				return p.stop(ctx.Err())
			}
			if errors.Is(endErr, ErrSignalNetChanged) || errors.Is(endErr, ErrSignalRetired) {
				if errors.Is(endErr, ErrSignalRetired) {
					fmt.Fprintf(cfg.Log, "signal: retired; rebuilding upstream now\n")
				} else {
					fmt.Fprintf(cfg.Log, "signal: network changed; rebuilding upstream now\n")
				}
				backoffAttempt = 0
				continue
			}
			if time.Since(startedAt) >= healthyUpstreamWindow {
				backoffAttempt = 0
			}
			err = endErr
		}
		if ctx.Err() != nil {
			return p.stop(ctx.Err())
		}
		delay := cfg.backoffFor(backoffAttempt)
		backoffAttempt++
		fmt.Fprintf(cfg.Log, "signal: upstream ended (%v); reconnecting in %s\n", err, delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return p.stop(ctx.Err())
		case <-p.done:
			timer.Stop()
			return p.stopErr
		case <-changes:
			timer.Stop()
			backoffAttempt = 0
		case <-cfg.Wake:
			timer.Stop()
			backoffAttempt = 0
		case <-retireWake:
			timer.Stop()
			backoffAttempt = 0
		case <-timer.C:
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
		if pc, ok := ssh443ProxyForHost(ctx, cfg.Relay, sshresolve.DefaultTargetProbeHost, sshCmd); ok {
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
