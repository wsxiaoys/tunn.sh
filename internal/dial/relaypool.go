package dial

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

// This file adds the process-wide relay connection pool and the multiplexed
// `signal` stream that rides it. The desktop `tunn dial` reuses a warm
// ControlMaster (ControlPersist=300) plus one persistent `ssh <relay> signal`
// stream; the embedded (Flutter) app has neither, so every terminal open, SOCKS
// node dial and room-info refresh paid a full cold TCP + SSH KEX + pubkey auth
// handshake — and every signaling call paid two extra RTTs (NewSession + exec).
//
// RelayPool shares one *ssh.Client per (relay, user, caller key, host-key pin)
// across every RelayClient in the process, and each pooled connection carries a
// single lazily-opened `signal` session that multiplexes resolve/punch/relay by
// ID (the same NDJSON protocol internal/server/signal.go serves). A relay that
// does not speak `signal` is remembered per connection and the caller
// transparently falls back to the legacy single-shot sessions.

// defaultRelayPoolIdle is how long a pooled connection may sit unused before
// the reaper closes it. It matches the desktop ControlMaster's ControlPersist=300.
const defaultRelayPoolIdle = 5 * time.Minute

// relayPoolSweep is how often the reaper checks for idle connections.
const relayPoolSweep = 30 * time.Second

// RelayPool shares warm relay SSH connections across RelayClient instances.
//
// The zero value is a usable, empty pool. The process-wide DefaultRelayPool is
// what NewRelayClient uses unless a config names a private pool.
type RelayPool struct {
	mu       sync.Mutex
	entries  map[string]*relayConn
	inflight map[string]*dialCall
	gen      uint64
	closed   bool

	stopReaper chan struct{}
	reaperDone chan struct{}

	// Test seams (zero values fall back to production defaults).
	idleTimeout       time.Duration
	sweepInterval     time.Duration
	watchSetupTimeout time.Duration
	muxSetupTimeout   time.Duration
	now               func() time.Time
	onReaperSweep     func()
	onExecStdout      func(n int)
}

func (p *RelayPool) effectiveIdleTimeout() time.Duration {
	if p != nil && p.idleTimeout > 0 {
		return p.idleTimeout
	}
	return defaultRelayPoolIdle
}

func (p *RelayPool) effectiveSweepInterval() time.Duration {
	if p != nil && p.sweepInterval > 0 {
		return p.sweepInterval
	}
	return relayPoolSweep
}

func (p *RelayPool) effectiveWatchSetupTimeout() time.Duration {
	if p != nil && p.watchSetupTimeout > 0 {
		return p.watchSetupTimeout
	}
	return relaySetupTimeout
}

func (p *RelayPool) effectiveMuxSetupTimeout() time.Duration {
	if p == nil {
		return relaySetupTimeout
	}
	p.mu.Lock()
	d := p.muxSetupTimeout
	p.mu.Unlock()
	if d > 0 {
		return d
	}
	return relaySetupTimeout
}

func (p *RelayPool) setMuxSetupTimeout(d time.Duration) {
	p.mu.Lock()
	p.muxSetupTimeout = d
	p.mu.Unlock()
}

func (p *RelayPool) clockNow() time.Time {
	if p != nil && p.now != nil {
		return p.now()
	}
	return time.Now()
}

// dialCall tracks one in-flight dialRelayClient for a single pool key so
// concurrent callers for the same key share one handshake without holding
// RelayPool.mu across the network.
type dialCall struct {
	done   chan struct{}
	cancel context.CancelFunc
	reset  atomic.Bool
	rc     *relayConn
	err    error
}

var (
	errRelayPoolClosed = errors.New("tunn.sh: relay pool closed")
	errRelayPoolReset  = errors.New("tunn.sh: relay pool reset during dial")
)

// DefaultRelayPool returns the process-wide shared pool.
func DefaultRelayPool() *RelayPool { return &defaultRelayPool }

var defaultRelayPool RelayPool

var unkeyedHostKeySeq atomic.Uint64

// hasUnkeyedHostKey reports whether cfg supplies a custom HostKey callback
// without a canonical HostKeyPin. Such callers cannot safely share a pooled
// connection because distinct closures (such as ssh.FixedHostKey for different
// keys) share the same function code pointer.
func hasUnkeyedHostKey(cfg RelayClientConfig) bool {
	return cfg.HostKeyPin == "" && cfg.HostKey != nil
}

// relayPoolKey identifies a pooled connection. Two clients that would
// authenticate to the same relay as the same principal and pin the same host key
// share one connection; anything else (a second relay, a second caller key, a
// different host-key pin, or an unkeyed custom HostKey callback) gets its own.
//
// The relay address and username are normalized to the SAME form RelayClient
// actually dials and authenticates with (see RelayClient.addr / user): a default
// port is `22` and a default user is `tunn`. Without that, a room-info call that
// names the relay as "host:22" and a terminal open that names it "host" (the
// production pair on the default port) would key to two different entries and
// miss the pool, paying a second cold handshake.
func relayPoolKey(cfg RelayClientConfig) string {
	host, port := splitRelay(cfg.Relay)
	if port == "" {
		port = "22"
	}
	user := cfg.User
	if user == "" {
		user = "tunn"
	}
	var pin string
	switch {
	case cfg.HostKeyPin != "":
		pin = "pin:" + cfg.HostKeyPin
	case cfg.HostKey != nil:
		// No canonical pin was provided for this custom HostKey callback:
		// mint a unique key so this caller never collides with another caller's
		// callback (e.g. two ssh.FixedHostKey closures for different keys).
		pin = "unkeyed:" + strconv.FormatUint(unkeyedHostKeySeq.Add(1), 10)
	default:
		pin = "any"
	}
	return strings.Join([]string{
		net.JoinHostPort(host, port),
		user,
		signerFingerprint(cfg.Signer),
		pin,
	}, "\x00")
}

// signerFingerprint is a short stable digest of the caller's public key, so two
// different callers never share one authenticated connection.
func signerFingerprint(s ssh.Signer) string {
	if s == nil {
		return ""
	}
	sum := sha256.Sum256(s.PublicKey().Marshal())
	return hex.EncodeToString(sum[:8])
}

// errRelayConnStalled marks a relay connection whose setup or signaling RPC
// timed out (e.g. a half-open TCP socket after a network change). Unlike
// errSessionAbandoned (caller cancellation), this is treated as a dead
// connection so withRelay retires the poisoned entry and retries on a fresh dial.
var errRelayConnStalled = errors.New("tunn.sh: relay connection stalled")

// muxCall tracks one in-flight newRelaySignalMux for a relayConn so concurrent
// callers coalesce without holding rc.mu across the network.
type muxCall struct {
	done chan struct{}
	mux  *relaySignalMux
	err  error
}

// relayConn is one pooled relay connection plus its lazily-opened signal mux.
type relayConn struct {
	pool      *RelayPool
	key       string
	client    *ssh.Client
	hostKey   string
	createdAt time.Time

	mu         sync.Mutex
	mux        *relaySignalMux
	muxOpening *muxCall
	closed     bool
	lastUsed   time.Time
	activeRefs int
	retired    bool
	closeOnce  sync.Once
}

// touch marks the connection as recently used.
func (rc *relayConn) touch() {
	rc.mu.Lock()
	rc.lastUsed = rc.pool.clockNow()
	rc.mu.Unlock()
}

// acquire pins the connection as in use by an active long-lived stream
// (DialRelay, DialDiag, RoomWatch), so the idle reaper never closes it while
// the stream is live.
func (rc *relayConn) acquire() {
	rc.mu.Lock()
	rc.activeRefs++
	rc.lastUsed = rc.pool.clockNow()
	rc.mu.Unlock()
}

// release drops a pin from acquire and refreshes lastUsed so the idle window
// starts after the stream closes. If the connection was retired by Reset while
// active, dropping the last pin closes it cleanly.
func (rc *relayConn) release() {
	rc.mu.Lock()
	if rc.activeRefs > 0 {
		rc.activeRefs--
	}
	rc.lastUsed = rc.pool.clockNow()
	shouldClose := rc.retired && rc.activeRefs == 0
	rc.mu.Unlock()
	if shouldClose {
		rc.close()
	}
}

// retire marks rc as removed from the pool without interrupting active
// long-lived streams (activeRefs > 0). Idle connections (activeRefs == 0) close
// immediately; active ones close automatically when their last stream calls
// release().
func (rc *relayConn) retire() {
	rc.mu.Lock()
	rc.retired = true
	shouldClose := rc.activeRefs == 0
	rc.mu.Unlock()
	if shouldClose {
		rc.close()
	}
}

// ensureMux returns the connection's signal mux, opening it on first use
// without holding rc.mu across the network. Concurrent callers coalesce onto
// one in-flight open, so rc.retire(), rc.close(), and RelayPool.Reset() never
// deadlock on a stalled NewSession or Start("signal").
//
// If the caller's ctx ends (whether Canceled or DeadlineExceeded, e.g.
// probeUpgrade's short upgradeWindow), ensureMux returns errSessionAbandoned
// without touching rc so any live streams sharing rc survive. Only
// muxSetupTimeout expiring while ctx is still live retires rc and reports
// errRelayConnStalled.
func (rc *relayConn) ensureMux(ctx context.Context) (*relaySignalMux, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", errSessionAbandoned, err)
	}
	rc.mu.Lock()
	if rc.closed {
		rc.mu.Unlock()
		return nil, net.ErrClosed
	}
	if rc.mux != nil {
		m := rc.mux
		rc.mu.Unlock()
		return m, nil
	}
	call := rc.muxOpening
	if call == nil {
		call = &muxCall{done: make(chan struct{})}
		rc.muxOpening = call
		go rc.openMux(call)
	}
	rc.mu.Unlock()

	sctx, cancel := context.WithTimeout(ctx, rc.pool.effectiveMuxSetupTimeout())
	defer cancel()

	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return call.mux, nil
	case <-sctx.Done():
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w", errSessionAbandoned, err)
		}
		// muxSetupTimeout expired while caller ctx is still live: retire rc
		// (closing immediately if idle, or keeping active streams alive if
		// activeRefs > 0) so withRelay retries on a fresh connection.
		if rc.pool != nil {
			rc.pool.retire(rc)
		} else {
			rc.retire()
		}
		return nil, fmt.Errorf("%w: %w", errRelayConnStalled, sctx.Err())
	}
}

func (rc *relayConn) openMux(call *muxCall) {
	m, err := newRelaySignalMux(rc.client)
	var lateMux *relaySignalMux
	rc.mu.Lock()
	if err == nil {
		if rc.closed {
			lateMux = m
			m = nil
			err = net.ErrClosed
		} else {
			rc.mux = m
		}
	}
	if rc.muxOpening == call {
		rc.muxOpening = nil
	}
	rc.mu.Unlock()
	if lateMux != nil {
		lateMux.close()
	}
	call.mux = m
	call.err = err
	close(call.done)
}

// close tears down the connection and its mux. It is idempotent.
func (rc *relayConn) close() {
	rc.closeOnce.Do(func() {
		rc.mu.Lock()
		rc.closed = true
		m := rc.mux
		rc.mux = nil
		rc.mu.Unlock()
		if m != nil {
			m.close()
		}
		if rc.client != nil {
			_ = rc.client.Close()
		}
	})
}

// conns lazily initializes the entry map. The caller holds p.mu.
func (p *RelayPool) conns() map[string]*relayConn {
	if p.entries == nil {
		p.entries = map[string]*relayConn{}
	}
	return p.entries
}

// inflights lazily initializes the in-flight dial map. The caller holds p.mu.
func (p *RelayPool) inflights() map[string]*dialCall {
	if p.inflight == nil {
		p.inflight = map[string]*dialCall{}
	}
	return p.inflight
}

// startReaperLocked arms the idle reaper once. The caller holds p.mu.
func (p *RelayPool) startReaperLocked() {
	if p.closed || p.stopReaper != nil {
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	p.stopReaper = stop
	p.reaperDone = done
	interval := p.effectiveSweepInterval()
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				p.sweep()
				if p.onReaperSweep != nil {
					p.onReaperSweep()
				}
			case <-stop:
				return
			}
		}
	}()
}

// sweep closes every connection idle longer than effectiveIdleTimeout that has
// no active long-lived streams.
func (p *RelayPool) sweep() {
	cutoff := p.clockNow().Add(-p.effectiveIdleTimeout())
	p.mu.Lock()
	var dead []*relayConn
	for key, rc := range p.entries {
		rc.mu.Lock()
		idle := rc.activeRefs == 0 && rc.lastUsed.Before(cutoff)
		rc.mu.Unlock()
		if idle {
			dead = append(dead, rc)
			delete(p.entries, key)
		}
	}
	p.mu.Unlock()
	for _, rc := range dead {
		rc.close()
	}
}

// get returns the pooled connection for cfg, dialing it on first use.
// Concurrent callers for the same key coalesce onto one in-flight dial without
// holding the pool mutex across the network, so dials for other keys, Reset,
// drop, and sweep never block on a slow handshake.
func (p *RelayPool) get(ctx context.Context, cfg RelayClientConfig, key string) (*relayConn, error) {
	const maxAttempts = 2
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, errRelayPoolClosed
		}
		p.startReaperLocked()
		if rc := p.conns()[key]; rc != nil {
			rc.touch()
			p.mu.Unlock()
			return rc, nil
		}
		call := p.inflights()[key]
		if call == nil {
			dialCtx, dialCancel := context.WithCancel(context.Background())
			call = &dialCall{
				done:   make(chan struct{}),
				cancel: dialCancel,
			}
			p.inflight[key] = call
			gen := p.gen
			go p.runDial(dialCtx, cfg, key, gen, call)
		}
		p.mu.Unlock()

		select {
		case <-call.done:
			if call.err == nil {
				call.rc.touch()
				return call.rc, nil
			}
			if (call.reset.Load() || errors.Is(call.err, errRelayPoolReset)) &&
				!errors.Is(call.err, errRelayPoolClosed) &&
				ctx.Err() == nil &&
				attempt+1 < maxAttempts {
				continue
			}
			return nil, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, errRelayPoolReset
}

// runDial performs the network handshake outside p.mu and publishes the result
// to call. If Reset or Close ran while the dial was in flight, the newly dialed
// client is closed immediately instead of being inserted into the pool.
func (p *RelayPool) runDial(ctx context.Context, cfg RelayClientConfig, key string, gen uint64, call *dialCall) {
	defer call.cancel()
	client, hostKey, err := dialRelayClient(ctx, cfg)
	var rc *relayConn
	if err == nil {
		p.mu.Lock()
		closed := p.closed
		stale := closed || p.gen != gen
		if !stale {
			now := p.clockNow()
			rc = &relayConn{pool: p, key: key, client: client, hostKey: hostKey, createdAt: now, lastUsed: now}
			p.conns()[key] = rc
		}
		if p.inflight[key] == call {
			delete(p.inflight, key)
		}
		p.mu.Unlock()
		if stale {
			_ = client.Close()
			if closed {
				err = errRelayPoolClosed
			} else {
				err = errRelayPoolReset
			}
		}
	} else {
		p.mu.Lock()
		closed := p.closed
		if p.inflight[key] == call {
			delete(p.inflight, key)
		}
		p.mu.Unlock()
		if closed {
			err = errRelayPoolClosed
		}
	}
	call.rc = rc
	call.err = err
	close(call.done)
}

// dialUnpooled opens a dedicated relay connection outside p.entries/p.inflight
// for one-shot calls with an unkeyed custom HostKey callback (HostKey != nil,
// HostKeyPin == ""). The caller owns rc and must call rc.close() when done so
// no idle connection or pool entry is left behind.
func (p *RelayPool) dialUnpooled(ctx context.Context, cfg RelayClientConfig) (*relayConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p != nil {
		p.mu.Lock()
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return nil, errRelayPoolClosed
		}
	}
	client, hostKey, err := dialRelayClient(ctx, cfg)
	if err != nil {
		return nil, err
	}
	now := p.clockNow()
	return &relayConn{
		pool:      p,
		client:    client,
		hostKey:   hostKey,
		createdAt: now,
		lastUsed:  now,
	}, nil
}

// cached returns the pooled connection for key without dialing, or nil.
func (p *RelayPool) cached(key string) *relayConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.entries[key]
}

// drop closes rc and removes it from the pool if it is still the pooled
// connection (a concurrent re-dial may already have replaced it).
func (p *RelayPool) drop(rc *relayConn) {
	if rc == nil {
		return
	}
	p.mu.Lock()
	if p.entries[rc.key] == rc {
		delete(p.entries, rc.key)
	}
	p.mu.Unlock()
	rc.close()
}

// retire removes rc from the pool if it is still the pooled connection and
// calls rc.retire(): idle connections (activeRefs == 0) close immediately,
// while connections carrying active long-lived streams (DialRelay, DialDiag,
// RoomWatch) stay open until their last pin releases, and subsequent callers
// dial a fresh connection.
func (p *RelayPool) retire(rc *relayConn) {
	if rc == nil {
		return
	}
	p.mu.Lock()
	if p.entries[rc.key] == rc {
		delete(p.entries, rc.key)
	}
	p.mu.Unlock()
	rc.retire()
}

// retireStale retires the cached connection for key if it was created before
// before (or unconditionally when before is zero). Unlike Reset, it is scoped
// to one key and never cancels in-flight dials or bumps p.gen, so concurrent
// sessions reconnecting after a network switch coalesce onto one fresh dial,
// repeated backoff retries against an offline node keep reusing a freshly
// dialed relay connection, and other pool keys stay untouched.
func (p *RelayPool) retireStale(key string, before time.Time) {
	p.mu.Lock()
	rc := p.entries[key]
	if rc != nil && (before.IsZero() || rc.createdAt.Before(before)) {
		delete(p.entries, key)
	} else {
		rc = nil
	}
	p.mu.Unlock()
	if rc != nil {
		rc.retire()
	}
}

// Reset retires every pooled connection and invalidates any in-flight dials. An
// app calls it on foreground resume or a network switch, when idle cached
// sockets are likely half-open: idle connections close immediately while active
// long-lived streams (e.g. Eternal Terminal relay streams) keep running until
// they close or detach on their own, and new callers dial fresh connections.
func (p *RelayPool) Reset() {
	p.mu.Lock()
	p.gen++
	conns := p.entries
	p.entries = map[string]*relayConn{}
	inflight := p.inflight
	p.inflight = map[string]*dialCall{}
	for _, call := range inflight {
		call.reset.Store(true)
	}
	p.mu.Unlock()
	for _, call := range inflight {
		call.cancel()
	}
	for _, rc := range conns {
		rc.retire()
	}
}

// Close stops the idle reaper goroutine, cancels any in-flight dials, and
// closes all pooled connections. It is idempotent.
func (p *RelayPool) Close() error {
	p.mu.Lock()
	if p.closed {
		done := p.reaperDone
		p.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	p.closed = true
	p.gen++
	conns := p.entries
	p.entries = nil
	inflight := p.inflight
	p.inflight = nil
	stop := p.stopReaper
	done := p.reaperDone
	p.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	if done != nil {
		<-done
	}
	for _, call := range inflight {
		call.cancel()
	}
	for _, rc := range conns {
		rc.close()
	}
	return nil
}

// ── room info over the shared relay pool ────────────────────────────────────

// RoomInfo runs `info --json` on the pooled relay connection for cfg and
// returns the relay's raw JSON output. It warms the shared pool on the first
// call, so a later dial / terminal open — and the next room refresh — reuses the
// same warm relay *ssh.Client instead of paying a fresh TCP + SSH handshake.
// A connection-level failure drops the cached connection and retries once.
func RoomInfo(ctx context.Context, cfg RelayClientConfig) ([]byte, error) {
	out, _, err := RoomInfoWithHostKey(ctx, cfg)
	return out, err
}

// RoomInfoWithHostKey runs `info --json` on the pooled relay connection for cfg
// and returns both the relay's raw JSON output and the server's observed (or
// verified) host key in OpenSSH authorized_keys form.
func RoomInfoWithHostKey(ctx context.Context, cfg RelayClientConfig) ([]byte, string, error) {
	return relayExecWithHostKey(ctx, cfg, "info --json")
}

// RelayExec runs a single command (e.g. `push register ...` or
// `push unregister`) on the pooled relay connection for cfg and returns its
// stdout. It reuses DefaultRelayPool() when cfg.Pool is nil and retries once on
// a connection-level failure, matching RoomInfoWithHostKey.
func RelayExec(ctx context.Context, cfg RelayClientConfig, cmd string) ([]byte, error) {
	if strings.TrimSpace(cmd) == "" {
		return nil, errors.New("relay: empty command")
	}
	out, _, err := relayExecWithHostKey(ctx, cfg, cmd)
	return out, err
}

func preparePooledCfg(cfg RelayClientConfig) (RelayClientConfig, string, bool, error) {
	if cfg.Pool == nil {
		cfg.Pool = DefaultRelayPool()
	}
	if cfg.Signer == nil {
		return cfg, "", false, errors.New("relay: no caller key")
	}
	if hasUnkeyedHostKey(cfg) {
		return cfg, "", true, nil
	}
	return cfg, relayPoolKey(cfg), false, nil
}

func execSessionErr(errb *syncBuffer, err error) error {
	if msg := strings.TrimSpace(errb.String()); msg != "" {
		return errors.New(msg)
	}
	return err
}

type notifyReader struct {
	r      io.Reader
	onRead func(int)
}

func (n notifyReader) Read(p []byte) (int, error) {
	k, err := n.r.Read(p)
	if k > 0 && n.onRead != nil {
		n.onRead(k)
	}
	return k, err
}

func relayExecWithHostKey(ctx context.Context, cfg RelayClientConfig, cmd string) ([]byte, string, error) {
	cfg, key, unkeyed, err := preparePooledCfg(cfg)
	if err != nil {
		return nil, "", err
	}
	run := func() (rc *relayConn, out []byte, hostKey string, err error) {
		if unkeyed {
			rc, err = cfg.Pool.dialUnpooled(ctx, cfg)
		} else {
			rc, err = cfg.Pool.get(ctx, cfg, key)
		}
		if err != nil {
			return nil, nil, "", err
		}
		if unkeyed {
			defer rc.close()
		}
		rc.acquire()
		defer rc.release()

		sess, err := openPooledSession(ctx, cfg.Pool, rc)
		if err != nil {
			return rc, nil, "", err
		}

		stdout, err := sess.StdoutPipe()
		if err != nil {
			_ = sess.Close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return rc, nil, "", ctxErr
			}
			return rc, nil, "", err
		}
		errb := &syncBuffer{}
		sess.Stderr = errb
		if err := startPooledSession(ctx, cfg.Pool, rc, sess, cmd); err != nil {
			if ctx.Err() != nil {
				go func() { _ = sess.Close() }()
			} else {
				_ = sess.Close()
			}
			return rc, nil, "", err
		}

		// Read stdout and wait off the caller goroutine so cancelling ctx over a
		// half-open socket returns immediately and drops rc.release() instead
		// of stalling on SSH_MSG_CHANNEL_CLOSE / ch.pending.
		type execOutcome struct {
			out     []byte
			readErr error
			waitErr error
		}
		done := make(chan execOutcome, 1)
		stdoutR := stdout
		if cfg.Pool.onExecStdout != nil {
			stdoutR = notifyReader{r: stdout, onRead: cfg.Pool.onExecStdout}
		}
		go func() {
			out, readErr := io.ReadAll(stdoutR)
			waitErr := sess.Wait()
			done <- execOutcome{out: out, readErr: readErr, waitErr: waitErr}
		}()

		var res execOutcome
		select {
		case res = <-done:
			_ = sess.Close()
		case <-ctx.Done():
			go func() { _ = sess.Close() }()
			return rc, nil, "", ctx.Err()
		}

		if ctxErr := ctx.Err(); ctxErr != nil {
			return rc, nil, "", ctxErr
		}
		if res.readErr != nil {
			return rc, nil, "", execSessionErr(errb, res.readErr)
		}
		if res.waitErr != nil {
			// A reason on stderr is the relay's own answer (e.g. an unknown
			// room): surface it rather than the bare exit error.
			return rc, nil, "", execSessionErr(errb, res.waitErr)
		}
		return rc, res.out, rc.hostKey, nil
	}
	rc, out, hostKey, err := run()
	if err != nil && ctx.Err() == nil && relayConnDead(err) {
		if errors.Is(err, context.DeadlineExceeded) {
			cfg.Pool.retire(rc)
		} else {
			cfg.Pool.drop(rc)
		}
		rc, out, hostKey, err = run()
		if err != nil && ctx.Err() == nil && relayConnDead(err) {
			if errors.Is(err, context.DeadlineExceeded) {
				cfg.Pool.retire(rc)
			} else {
				cfg.Pool.drop(rc)
			}
		}
	}
	return out, hostKey, err
}

// roomWatchMaxLine bounds a single `info --json --watch` snapshot line.
const roomWatchMaxLine = 4 * 1024 * 1024

// openPooledSession runs rc.client.NewSession under pool.effectiveWatchSetupTimeout()
// without touching the shared pooled connection on a caller cancel (matching
// RelayClient's setup invariant). If ctx ends while NewSession is in flight, it
// returns ctx.Err() immediately and closes the session if it arrives later;
// only a connection-level failure or the setup timeout expiring with a live ctx
// retires rc via pool.retire (idle connections close immediately; connections
// with activeRefs > 0 drain until their last pin releases).
func openPooledSession(ctx context.Context, pool *RelayPool, rc *relayConn) (*ssh.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sctx, cancel := context.WithTimeout(ctx, pool.effectiveWatchSetupTimeout())
	defer cancel()
	type outcome struct {
		sess *ssh.Session
		err  error
	}
	ch := make(chan outcome)
	abandoned := make(chan struct{})
	go func() {
		sess, err := rc.client.NewSession()
		select {
		case ch <- outcome{sess, err}:
		case <-abandoned:
			if sess != nil {
				_ = sess.Close()
			}
		}
	}()
	select {
	case o := <-ch:
		if err := ctx.Err(); err != nil {
			if o.sess != nil {
				_ = o.sess.Close()
			}
			return nil, err
		}
		if o.err != nil {
			if relayConnDead(o.err) {
				pool.retire(rc)
			}
			return nil, o.err
		}
		return o.sess, nil
	case <-sctx.Done():
		close(abandoned)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pool.retire(rc)
		return nil, sctx.Err()
	}
}

// startPooledSession runs sess.Start under pool.effectiveWatchSetupTimeout()
// with the same shared-connection invariant as openPooledSession: a caller
// cancel maps to ctx.Err() without touching rc, while a connection-level
// failure or the setup timeout expiring with a live ctx retires rc via
// pool.retire (idle connections close immediately; activeRefs > 0 drains).
func startPooledSession(ctx context.Context, pool *RelayPool, rc *relayConn, sess *ssh.Session, cmd string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, pool.effectiveWatchSetupTimeout())
	defer cancel()
	ch := make(chan error, 1)
	go func() {
		ch <- sess.Start(cmd)
	}()
	select {
	case err := <-ch:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil && relayConnDead(err) {
			pool.retire(rc)
		}
		return err
	case <-sctx.Done():
		if err := ctx.Err(); err != nil {
			return err
		}
		pool.retire(rc)
		return sctx.Err()
	}
}

// RoomWatch opens `info --json --watch` on the pooled relay connection for cfg
// and delivers each newline-delimited JSON snapshot line to onLine until ctx is
// cancelled or the stream ends. It reuses DefaultRelayPool() when cfg.Pool is
// nil, and retries once if the pooled connection was already dead before any
// line arrived.
func RoomWatch(ctx context.Context, cfg RelayClientConfig, onLine func(line []byte)) error {
	cfg, key, unkeyed, err := preparePooledCfg(cfg)
	if err != nil {
		return err
	}
	run := func() (rc *relayConn, gotLine bool, err error) {
		if unkeyed {
			rc, err = cfg.Pool.dialUnpooled(ctx, cfg)
		} else {
			rc, err = cfg.Pool.get(ctx, cfg, key)
		}
		if err != nil {
			return nil, false, err
		}
		if unkeyed {
			defer rc.close()
		}
		rc.acquire()
		defer rc.release()

		sess, err := openPooledSession(ctx, cfg.Pool, rc)
		if err != nil {
			return rc, false, err
		}
		defer sess.Close()
		stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
		defer stop()

		// Claim StdinPipe so x/crypto/ssh does not immediately send
		// SSH_MSG_CHANNEL_EOF when Start runs with a nil Stdin. A server that
		// holds the watch stream open until client EOF would otherwise close
		// the channel prematurely before ctx is cancelled.
		if _, err := sess.StdinPipe(); err != nil {
			if ctx.Err() != nil {
				return rc, false, ctx.Err()
			}
			return rc, false, err
		}

		stdout, err := sess.StdoutPipe()
		if err != nil {
			if ctx.Err() != nil {
				return rc, false, ctx.Err()
			}
			return rc, false, err
		}
		errb := &syncBuffer{}
		sess.Stderr = errb
		if err := startPooledSession(ctx, cfg.Pool, rc, sess, "info --json --watch"); err != nil {
			return rc, false, err
		}

		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), roomWatchMaxLine)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			gotLine = true
			rc.touch()
			if onLine != nil {
				cp := make([]byte, len(line))
				copy(cp, line)
				onLine(cp)
			}
		}
		scanErr := sc.Err()
		if err := ctx.Err(); err != nil {
			return rc, gotLine, err
		}
		waitErr := sess.Wait()
		if err := ctx.Err(); err != nil {
			return rc, gotLine, err
		}
		if scanErr != nil {
			return rc, gotLine, scanErr
		}
		if waitErr != nil {
			return rc, gotLine, execSessionErr(errb, waitErr)
		}
		return rc, gotLine, io.ErrUnexpectedEOF
	}
	rc, gotLine, err := run()
	if err != nil && !gotLine && ctx.Err() == nil && relayConnDead(err) {
		if errors.Is(err, context.DeadlineExceeded) {
			cfg.Pool.retire(rc)
		} else {
			cfg.Pool.drop(rc)
		}
		_, _, err = run()
	}
	return err
}

// ── multiplexed signal stream on a pooled connection ────────────────────────

// relaySignalMux is one live `signal` session on a pooled relay connection. It
// writes SignalReq lines and routes the out-of-order SignalResp lines back to
// their callers by ID.
type relaySignalMux struct {
	sess   *ssh.Session
	stdin  io.WriteCloser
	stdout *bufio.Reader
	errb   *syncBuffer

	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]chan signalResult
	dead    error

	writeMu  sync.Mutex
	closeOne sync.Once
}

// signalResult is one response (or the mux's death) delivered to a caller.
type signalResult struct {
	resp proto.SignalResp
	err  error
}

// newRelaySignalMux opens the `signal` session on cl. A relay that rejects the
// exec (an ssh request failure) returns an error, which the caller records as
// "this relay does not support signal".
func newRelaySignalMux(cl *ssh.Client) (*relaySignalMux, error) {
	if cl == nil {
		return nil, net.ErrClosed
	}
	sess, err := cl.NewSession()
	if err != nil {
		return nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	errb := &syncBuffer{}
	sess.Stderr = errb
	if err := sess.Start("signal"); err != nil {
		_ = sess.Close()
		return nil, err
	}
	m := &relaySignalMux{
		sess:    sess,
		stdin:   stdin,
		stdout:  bufio.NewReader(stdout),
		errb:    errb,
		pending: map[uint64]chan signalResult{},
	}
	go m.readLoop()
	return m, nil
}

// do issues one signaling op over the mux and waits for its response.
//
// parentCtx is the caller's context and opCtx is the per-op timeout derived
// from parentCtx. If parentCtx ends (whether Canceled or DeadlineExceeded, e.g.
// probeUpgrade's short upgradeWindow), do returns errSessionAbandoned and
// removes its pending entry without touching the shared mux or connection. Only
// when opCtx expires while parentCtx is still live does do close the mux and
// report errRelayConnStalled so withRelay retires the stalled connection and
// retries once on a fresh dial.
// signalPayload marshals an op payload to raw JSON; a nil payload is empty.
func signalPayload(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func (m *relaySignalMux) do(parentCtx, opCtx context.Context, op, target string, payload any) (proto.SignalResp, error) {
	if err := parentCtx.Err(); err != nil {
		return proto.SignalResp{}, fmt.Errorf("%w: %w", errSessionAbandoned, err)
	}
	if err := opCtx.Err(); err != nil {
		return proto.SignalResp{}, fmt.Errorf("%w: %w", errRelayConnStalled, err)
	}
	raw, err := signalPayload(payload)
	if err != nil {
		return proto.SignalResp{}, err
	}
	ch := make(chan signalResult, 1)
	m.mu.Lock()
	if m.dead != nil {
		err := m.dead
		m.mu.Unlock()
		return proto.SignalResp{}, err
	}
	m.nextID++
	id := m.nextID
	m.pending[id] = ch
	m.mu.Unlock()

	req := proto.SignalReq{ID: id, Op: op, Target: target, Payload: raw}
	writeDone := make(chan error, 1)
	go func() {
		m.writeMu.Lock()
		defer m.writeMu.Unlock()
		if opCtx.Err() != nil {
			writeDone <- opCtx.Err()
			return
		}
		writeDone <- proto.WriteSignalReq(m.stdin, req)
	}()
	select {
	case err = <-writeDone:
		if err != nil {
			m.remove(id)
			if perr := parentCtx.Err(); perr != nil {
				return proto.SignalResp{}, fmt.Errorf("%w: %w", errSessionAbandoned, perr)
			}
			if oerr := opCtx.Err(); oerr != nil {
				serr := fmt.Errorf("%w: %w", errRelayConnStalled, oerr)
				m.stall(serr)
				return proto.SignalResp{}, serr
			}
			m.mu.Lock()
			derr := m.dead
			m.mu.Unlock()
			if derr != nil {
				return proto.SignalResp{}, derr
			}
			return proto.SignalResp{}, err
		}
	case <-opCtx.Done():
		m.remove(id)
		if perr := parentCtx.Err(); perr != nil {
			return proto.SignalResp{}, fmt.Errorf("%w: %w", errSessionAbandoned, perr)
		}
		serr := fmt.Errorf("%w: %w", errRelayConnStalled, opCtx.Err())
		m.stall(serr)
		return proto.SignalResp{}, serr
	}

	select {
	case r := <-ch:
		if r.err != nil {
			return proto.SignalResp{}, r.err
		}
		if r.resp.Error == proto.SignalUnavailable {
			return proto.SignalResp{}, errors.New(proto.SignalUnavailable)
		}
		return r.resp, nil
	case <-opCtx.Done():
		m.remove(id)
		if perr := parentCtx.Err(); perr != nil {
			return proto.SignalResp{}, fmt.Errorf("%w: %w", errSessionAbandoned, perr)
		}
		serr := fmt.Errorf("%w: %w", errRelayConnStalled, opCtx.Err())
		m.stall(serr)
		return proto.SignalResp{}, serr
	}
}

// remove forgets a pending request.
func (m *relaySignalMux) remove(id uint64) {
	m.mu.Lock()
	delete(m.pending, id)
	m.mu.Unlock()
}

// readLoop routes upstream responses to their callers until the stream ends.
func (m *relaySignalMux) readLoop() {
	for {
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(m.stdout, &resp); err != nil {
			m.fail(fmt.Errorf("signal: upstream ended: %w", err))
			return
		}
		m.dispatch(resp)
	}
}

// dispatch delivers one response to its caller.
func (m *relaySignalMux) dispatch(resp proto.SignalResp) {
	m.mu.Lock()
	ch, ok := m.pending[resp.ID]
	if ok {
		delete(m.pending, resp.ID)
	}
	m.mu.Unlock()
	if ok {
		ch <- signalResult{resp: resp}
	}
}

// fail records the mux's death and fails every in-flight request.
func (m *relaySignalMux) fail(err error) {
	m.mu.Lock()
	if m.dead == nil {
		m.dead = err
	}
	pend := m.pending
	m.pending = map[uint64]chan signalResult{}
	m.mu.Unlock()
	for _, ch := range pend {
		ch <- signalResult{err: err}
	}
}

// stall records a stalled-mux error for every pending and future caller before
// closing the underlying session, so concurrent waiters see errRelayConnStalled
// (retiring rc) instead of a readLoop EOF (which would drop rc and kill active
// streams sharing it).
func (m *relaySignalMux) stall(err error) {
	m.fail(err)
	m.close()
}

// close tears down the session once.
func (m *relaySignalMux) close() {
	m.closeOne.Do(func() {
		// Close the SSH session channel directly instead of calling
		// m.stdin.Close(): sessionStdin.Close mutates ssh.channel.sentEOF
		// without synchronization against concurrent WriteSignalReq, and taking
		// writeMu here could deadlock if a write is stalled on SSH flow control
		// (remoteWin only unblocks once rc.client.Close() runs after m.close()).
		if m.sess != nil {
			_ = m.sess.Close()
		}
	})
}
