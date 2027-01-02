package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/env"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443/sshresolve"
)

// Proxy half (`tunn _signal`) of the persistent multiplexed signaling path:
// binds the Unix socket immediately, keeps one `ssh -T <relay> signal` child
// open, and hands it to serveSignalMuxWithOpts. On upstream EOF, per-request failure,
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

	// Pluggable uplink stream opener (e.g. node.SignalOpener) used by
	// RunSignalProxyPersistent (required there; unused by standalone
	// RunSignalProxy):
	// - If UplinkReady == nil || UplinkReady(), the proxy binds its Unix socket
	//   and lazily opens an uplink stream via OpenUplink(ctx) on the first
	//   signal request (zero extra SSH connections, zero idle goroutines).
	// - If OpenUplink fails or UplinkReady() is false, it falls back to
	//   `ssh -T <relay> signal` only when AllowSSHFallback is true.
	// - If neither uplink is ready nor AllowSSHFallback is true,
	//   RunSignalProxyPersistent waits before binding the Unix socket (or fails
	//   lazy opens with ErrSignalNoUpstream once bound).
	OpenUplink       func(ctx context.Context) (io.ReadWriteCloser, error)
	UplinkReady      func() bool
	AllowSSHFallback bool

	// Wake, when non-nil, signals RunSignalProxyPersistent that a preferred
	// uplink (such as node.SignalOpener) just became available so any active
	// reconnect backoff wakes up immediately and resets.
	Wake <-chan struct{}

	// Test seams (zero values fall back to production defaults).
	reconnectDelay      time.Duration
	subscribeNetmon     func(context.Context) (<-chan netmon.Change, func())
	runtimeDir          string
	disableSSH443       bool
	openUpstream        func(context.Context) (signalUpstream, error)
	dialRelay           func(context.Context, sshresolve.RelayDialOptions) (*ssh.Client, bool, error)
	socketIDFn          func(string) (socketIdentity, error)
	pingThreshold       time.Duration
	idlePingThreshold   time.Duration
	pingTimeout         time.Duration
	sessionSetupTimeout time.Duration
	now                 func() time.Time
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

func (cfg SignalProxyConfig) effectiveSessionSetupTimeout() time.Duration {
	if cfg.sessionSetupTimeout > 0 {
		return cfg.sessionSetupTimeout
	}
	return signalSessionSetupTimeout
}

func (cfg SignalProxyConfig) muxOptions(persistent bool, onRetireWake func()) signalMuxOptions {
	return signalMuxOptions{
		persistent:        persistent,
		pingThreshold:     cfg.pingThreshold,
		idlePingThreshold: cfg.idlePingThreshold,
		pingTimeout:       cfg.pingTimeout,
		now:               cfg.now,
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

// ErrSignalNoUpstream indicates that no upstream stream is currently usable
// (e.g. UplinkReady reports false with AllowSSHFallback disabled, or reconnect
// backoff is active in RunSignalProxyPersistent).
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
	origID, err := statSocketIdentity(sock)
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
	waitForSocketRetired(rctx, sock, origID)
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

// RunSignalProxy runs the standalone `tunn _signal` SSH proxy: it binds the
// Unix socket immediately (so a caller can connect within milliseconds), starts
// one persistent `ssh -T <relay> signal` child, and multiplexes local callers'
// requests onto it until the child ends, a network change/retire occurs, or the
// proxy goes idle. Either way it removes its socket and returns, so the next
// call respawns a fresh stream.
func RunSignalProxy(ctx context.Context, cfg SignalProxyConfig) error {
	if err := normalizeSignalProxyConfig(&cfg, SignalIdleDefault); err != nil {
		return err
	}
	ln, cleanup, err := bindSignalListener(ctx, cfg, false)
	if err != nil {
		return err
	}
	var cleanupOnce sync.Once
	doCleanup := func() { cleanupOnce.Do(cleanup) }
	defer doCleanup()

	sub := cfg.subscribeNetmon
	if sub == nil {
		sub = netmon.Subscribe
	}
	changes, unsubNetmon := sub(ctx)
	if unsubNetmon != nil {
		defer unsubNetmon()
	}

	// Watch netmon changes while startSignalUpstream is in flight via a single
	// reader goroutine that is stopped and joined before serveSignalMuxWithOpts
	// starts reading from changes.
	startCtx, cancelStart := context.WithCancel(ctx)
	var netChanged atomic.Bool
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		if changes == nil {
			return
		}
		select {
		case <-changes:
			netChanged.Store(true)
			cancelStart()
		case <-watchStop:
		case <-ctx.Done():
		}
	}()
	up, err := startSignalUpstream(startCtx, cfg)
	close(watchStop)
	<-watchDone
	cancelStart()
	if netChanged.Load() {
		if up != nil {
			_ = up.Close()
		}
		doCleanup()
		done := retireControlMaster(cfg.dir(), cfg.resolvedSSH(), cfg.Relay)
		select {
		case <-done:
		case <-ctx.Done():
		}
		return ErrSignalNetChanged
	}
	if err != nil {
		return err
	}
	err = serveSignalMuxWithOpts(ctx, ln, up, cfg.Idle, changes, cfg.muxOptions(false, nil))
	if errors.Is(err, ErrSignalNetChanged) {
		doCleanup()
		done := retireControlMaster(cfg.dir(), cfg.resolvedSSH(), cfg.Relay)
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	return err
}

// RunSignalProxyPersistent binds cfg.Sock once under cfg.lockPath() (retiring
// any pre-existing proxy cleanly) and keeps the listener persistently bound
// across lazy upstream reconnects for the process lifetime until ctx is done.
// It is what the long-lived `tunn _daemon` supervisor hosts: `tunn dial` keeps
// finding a warm `_signal` socket without on-demand respawns or orphaned
// `tunn _signal` processes during reconnect gaps.
//
// cfg.OpenUplink is required; when AllowSSHFallback is true, RunSignalProxyPersistent
// lazily falls back to `ssh -T <relay> signal` if OpenUplink fails or
// UplinkReady reports false. Deliberate teardowns (ErrSignalNetChanged,
// ErrSignalRetired) and Wake notifications reset backoff immediately; genuine
// upstream open failures use bounded exponential backoff (100ms -> 250ms ->
// 500ms -> 1s -> 5s). The socket is removed only when ctx is cancelled (or a
// takeover Shutdown retire arrives).
func RunSignalProxyPersistent(ctx context.Context, cfg SignalProxyConfig) error {
	if cfg.OpenUplink == nil {
		return errors.New("signal: RunSignalProxyPersistent requires OpenUplink")
	}
	if err := normalizeSignalProxyConfig(&cfg, PersistentSignalIdle); err != nil {
		return err
	}

	// Without SSH fallback, wait for UplinkReady before binding so an on-demand
	// `tunn _signal` is not blocked by a socket with no usable upstream.
	if cfg.UplinkReady != nil && !cfg.AllowSSHFallback {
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
		if err := openCtx.Err(); err != nil {
			return nil, nil, err
		}
		backoffMu.Lock()
		blocked := !blockedUntil.IsZero() && time.Now().Before(blockedUntil)
		backoffMu.Unlock()
		if blocked {
			return nil, nil, ErrSignalNoUpstream
		}
		if cfg.UplinkReady == nil || cfg.UplinkReady() {
			st, err := cfg.OpenUplink(openCtx)
			if err == nil {
				if cerr := openCtx.Err(); cerr != nil {
					_ = st.Close()
					return nil, nil, cerr
				}
				resetBackoff()
				return st, nil, nil
			}
			if cerr := openCtx.Err(); cerr != nil {
				return nil, nil, cerr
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
		up, err := startSignalUpstream(openCtx, cfg)
		if err != nil {
			if cerr := openCtx.Err(); cerr != nil {
				return nil, nil, cerr
			}
			noteFailure()
			return nil, nil, err
		}
		if cerr := openCtx.Err(); cerr != nil {
			_ = up.Close()
			return nil, nil, cerr
		}
		resetBackoff()
		return up, nil, nil
	}
	p := newSignalMux(ctx, ln, nil, openUpstream, cfg.Idle, cfg.muxOptions(true, resetBackoff))
	for {
		select {
		case <-p.done:
			return p.stopErr
		case <-ctx.Done():
			return p.stop(ctx.Err())
		case <-changes:
			fmt.Fprintf(cfg.Log, "signal: network changed; resetting upstream now\n")
			resetBackoff()
			p.dropUpstream(nil)
			retireControlMaster(cfg.dir(), cfg.resolvedSSH(), cfg.Relay)
		case <-cfg.Wake:
			resetBackoff()
			p.cancelInFlightOpen()
		}
	}
}

const (
	signalKeepAliveInterval   = 15 * time.Second
	signalKeepAliveMaxMisses  = 3
	signalSessionSetupTimeout = 10 * time.Second
)

var closedRetireDone = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// retireControlMaster proactively retires any zombie OpenSSH ControlMaster in
// dir via `ssh -O stop` (never `-O exit`) in a bounded non-blocking goroutine.
// It first scans dir for an existing 40-char lowercase hex Unix socket (%C)
// and spawns zero goroutines or subprocesses when none is present.
func retireControlMaster(dir string, sshCmd []string, relay string) <-chan struct{} {
	return retireControlMasterFor(runtime.GOOS, dir, sshCmd, relay)
}

func retireControlMasterFor(goos, dir string, sshCmd []string, relay string) <-chan struct{} {
	if goos == "windows" || dir == "" || len(sshCmd) == 0 || relay == "" || !hasControlMasterSocket(dir) {
		return closedRetireDone
	}
	cmdCopy := append([]string(nil), sshCmd...)
	ctrlPath := filepath.Join(dir, "%C")
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), controlMasterProbeTimeout)
		defer cancel()
		_ = runControlMasterOpWith(goos, ctx, cmdCopy, ctrlPath, relay, "stop")
	}()
	return done
}

// hasControlMasterSocket reports whether dir contains at least one Unix domain
// socket whose filename is OpenSSH's 40-char lowercase hex %C digest.
func hasControlMasterSocket(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !isControlMasterSocketName(e.Name()) {
			continue
		}
		if e.Type()&os.ModeSocket != 0 {
			return true
		}
		// Filesystems that report DT_UNKNOWN return 0 for e.Type(); fall back
		// to Lstat without following symlinks.
		if e.Type() == 0 {
			if fi, err := os.Lstat(filepath.Join(dir, e.Name())); err == nil && fi.Mode()&os.ModeSocket != 0 {
				return true
			}
		}
	}
	return false
}

func isControlMasterSocketName(name string) bool {
	if len(name) != 40 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// signalUpstream is the read/write half of the persistent relay `signal`
// stream: the proxy writes SignalReq lines to it and reads SignalResp lines.
type signalUpstream interface {
	io.Reader
	io.Writer
	io.Closer
}

// startSignalUpstream dials the relay in-process via DialRelaySSH and starts
// a `signal` exec session, returning its stdin/stdout as a signalUpstream.
func startSignalUpstream(ctx context.Context, cfg SignalProxyConfig) (signalUpstream, error) {
	if cfg.openUpstream != nil {
		return cfg.openUpstream(ctx)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mode := ""
	if cfg.disableSSH443 {
		mode = "off"
	}
	dialFn := cfg.dialRelay
	if dialFn == nil {
		dialFn = sshresolve.DialRelaySSH
	}
	client, _, err := dialFn(ctx, sshresolve.RelayDialOptions{
		Relay:              cfg.Relay,
		User:               "tunn",
		SSH:                cfg.resolvedSSH(),
		ConfigHost:         sshresolve.DefaultTargetProbeHost,
		DataDir:            env.DataDir(),
		Mode:               mode,
		KeepAliveInterval:  signalKeepAliveInterval,
		KeepAliveMaxMisses: signalKeepAliveMaxMisses,
	})
	if err != nil {
		return nil, err
	}

	setupCtx, setupCancel := context.WithTimeout(ctx, cfg.effectiveSessionSetupTimeout())
	stop := context.AfterFunc(setupCtx, func() {
		_ = client.Close()
	})
	failSetup := func(sess *ssh.Session, err error) (signalUpstream, error) {
		stop()
		setupErr := setupCtx.Err()
		setupCancel()
		_ = client.Close()
		if sess != nil {
			_ = sess.Close()
		}
		if setupErr != nil {
			return nil, setupErr
		}
		return nil, err
	}
	sess, err := client.NewSession()
	if err != nil {
		return failSetup(nil, err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		return failSetup(sess, err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		return failSetup(sess, err)
	}
	// Leave sess.Stderr nil so remote stderr is discarded without allocating
	// extra pipes or copy goroutines.
	sess.Stderr = nil
	if err := sess.Start("signal"); err != nil {
		return failSetup(sess, err)
	}
	// Call stop() BEFORE setupCancel() so setupCancel() cannot fire AfterFunc
	// and close the live *ssh.Client.
	if !stop() {
		setupErr := setupCtx.Err()
		setupCancel()
		_ = client.Close()
		_ = sess.Close()
		if setupErr != nil {
			return nil, setupErr
		}
		return nil, context.Canceled
	}
	setupCancel()
	return &sshSignalUpstream{
		r:      stdout,
		w:      stdin,
		sess:   sess,
		client: client,
	}, nil
}

// sshSignalUpstream wraps an in-process SSH `signal` session as a
// signalUpstream. Close tears down *ssh.Client before *ssh.Session (so a
// blackholed socket never blocks sess.Close waiting on x/crypto/ssh's
// handshakeTransport.mu) and never calls stdin.Close(): in x/crypto/ssh,
// sessionStdin.Close mutates channel.sentEOF without synchronization against
// concurrent Write calls from signalMux.writeUpstream.
type sshSignalUpstream struct {
	r      io.Reader
	w      io.Writer
	sess   *ssh.Session
	client *ssh.Client
	once   sync.Once
}

func (u *sshSignalUpstream) Read(b []byte) (int, error)  { return u.r.Read(b) }
func (u *sshSignalUpstream) Write(b []byte) (int, error) { return u.w.Write(b) }
func (u *sshSignalUpstream) Close() error {
	u.once.Do(func() {
		_ = u.client.Close()
		_ = u.sess.Close()
	})
	return nil
}
