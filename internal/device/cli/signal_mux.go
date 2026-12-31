package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

const (
	// defaultSignalPingThreshold is how long an in-flight signal RPC may wait
	// with no frame received on the stream before sending a SignalOpPing
	// liveness probe.
	defaultSignalPingThreshold = 2500 * time.Millisecond
	// defaultSignalIdlePingThreshold is how long a warm upstream signal stream
	// may sit idle before reusing it triggers an immediate SignalOpPing probe.
	defaultSignalIdlePingThreshold = 5 * time.Second
	// defaultSignalPingTimeout bounds how long a SignalOpPing probe may wait
	// for OK: true before declaring the upstream signal stream dead.
	defaultSignalPingTimeout = 2500 * time.Millisecond
	// defaultSignalClientWriteTimeout bounds how long a local caller connection's
	// writer goroutine may block writing one SignalResp before evicting that
	// stalled local client.
	defaultSignalClientWriteTimeout = 2 * time.Second
	// defaultSignalClientQueueCap bounds the per-client outbound response queue
	// so a stalled/SIGSTOP'd local caller cannot grow memory unboundedly or
	// head-of-line block signalMux.readLoop for sibling callers.
	defaultSignalClientQueueCap = 64
	// defaultSignalClientCloseDrain bounds how long graceful shutdown waits for
	// local clients to drain already-enqueued final responses before aborting
	// any stalled sockets.
	defaultSignalClientCloseDrain = 250 * time.Millisecond
)

// signalClientConn wraps one accepted caller connection with a bounded outbound
// queue and dedicated writer goroutine so a slow or stalled local caller can
// never head-of-line block readLoop, sibling callers, upstream pings,
// dropUpstream, or stop.
type signalClientConn struct {
	net.Conn

	writeTimeout time.Duration
	queueCap     int
	closeDrain   time.Duration

	mu        sync.Mutex
	queue     []proto.SignalResp
	closing   bool
	closed    bool
	notify    chan struct{}
	writeDone chan struct{}
	closeOnce sync.Once
}

func newSignalClientConn(conn net.Conn, writeTimeout time.Duration, queueCap int, closeDrain time.Duration) *signalClientConn {
	if writeTimeout <= 0 {
		writeTimeout = defaultSignalClientWriteTimeout
	}
	if queueCap <= 0 {
		queueCap = defaultSignalClientQueueCap
	}
	if closeDrain <= 0 {
		closeDrain = defaultSignalClientCloseDrain
		if writeTimeout < closeDrain {
			closeDrain = writeTimeout
		}
	}
	c := &signalClientConn{
		Conn:         conn,
		writeTimeout: writeTimeout,
		queueCap:     queueCap,
		closeDrain:   closeDrain,
		notify:       make(chan struct{}, 1),
		writeDone:    make(chan struct{}),
	}
	go c.writeLoop()
	return c
}

func (c *signalClientConn) wake() {
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

func (c *signalClientConn) closeConn() {
	c.closeOnce.Do(func() {
		_ = c.Conn.Close()
	})
}

func (c *signalClientConn) writeLoop() {
	defer func() {
		c.mu.Lock()
		c.closed = true
		c.queue = nil
		c.mu.Unlock()
		c.closeConn()
		close(c.writeDone)
	}()
	for {
		c.mu.Lock()
		for len(c.queue) == 0 && !c.closed && !c.closing {
			c.mu.Unlock()
			<-c.notify
			c.mu.Lock()
		}
		if c.closed || (len(c.queue) == 0 && c.closing) {
			c.mu.Unlock()
			return
		}
		resp := c.queue[0]
		c.queue[0] = proto.SignalResp{}
		c.queue = c.queue[1:]
		if len(c.queue) == 0 {
			c.queue = nil
		}
		c.mu.Unlock()

		_ = c.Conn.SetWriteDeadline(time.Now().Add(c.writeTimeout))
		if err := proto.WriteSignalResp(c.Conn, resp); err != nil {
			return
		}
	}
}

// enqueue appends resp to the client's bounded outbound queue without blocking.
// If the connection is already closed/closing or the queue is full, it aborts
// the slow client immediately and returns false.
func (c *signalClientConn) enqueue(resp proto.SignalResp) bool {
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return false
	}
	if len(c.queue) >= c.queueCap {
		c.closed = true
		c.queue = nil
		c.mu.Unlock()
		c.closeConn()
		c.wake()
		return false
	}
	c.queue = append(c.queue, resp)
	c.mu.Unlock()
	c.wake()
	return true
}

// abort forcefully closes the client connection and discards unsent frames.
func (c *signalClientConn) abort() {
	c.mu.Lock()
	c.closed = true
	c.queue = nil
	c.mu.Unlock()
	c.closeConn()
	c.wake()
}

// Close forcefully aborts the writer and closes the underlying connection.
func (c *signalClientConn) Close() error {
	c.abort()
	return nil
}

// beginDrain stops accepting new responses so writeLoop flushes already-queued
// frames and then closes the underlying connection.
func (c *signalClientConn) beginDrain() {
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	c.wake()
}

// flushAndClose drains queued frames up to c.closeDrain, then aborts if the
// client is still blocked, waiting for writeLoop to exit before returning.
func (c *signalClientConn) flushAndClose() {
	c.beginDrain()
	select {
	case <-c.writeDone:
		return
	default:
	}
	timer := time.NewTimer(c.closeDrain)
	defer timer.Stop()
	select {
	case <-c.writeDone:
	case <-timer.C:
		c.abort()
		<-c.writeDone
	}
}

// pendingSignal is one in-flight request: the caller connection to answer,
// the caller's local id to rewrite the response to, and whether at least one
// frame has already been received for it.
type pendingSignal struct {
	conn      *signalClientConn
	id        uint64
	gotFrame  bool
	startedAt time.Time
}

// signalUpstreamOpener lazily opens an upstream signal stream on the first
// caller request. The returned cleanup func (if non-nil) is invoked once when
// the mux tears down that upstream.
type signalUpstreamOpener func(ctx context.Context) (signalUpstream, func(), error)

type signalMuxOptions struct {
	persistent         bool
	pingThreshold      time.Duration // 0 = defaultSignalPingThreshold; < 0 disables
	idlePingThreshold  time.Duration // 0 = defaultSignalIdlePingThreshold; < 0 disables
	pingTimeout        time.Duration // 0 = defaultSignalPingTimeout
	clientWriteTimeout time.Duration // 0 = defaultSignalClientWriteTimeout
	clientQueueCap     int           // 0 = defaultSignalClientQueueCap
	clientCloseDrain   time.Duration // 0 = min(defaultSignalClientCloseDrain, clientWriteTimeout)
	now                func() time.Time
	onRetireWake       func()
}

// signalMux multiplexes local caller connections onto one upstream stream.
type signalMux struct {
	ln                 net.Listener
	openUp             signalUpstreamOpener
	idle               time.Duration
	started            time.Time
	muxCtx             context.Context
	muxCancel          context.CancelFunc
	persistent         bool
	pingThreshold      time.Duration
	idlePingThreshold  time.Duration
	pingTimeout        time.Duration
	clientWriteTimeout time.Duration
	clientQueueCap     int
	clientCloseDrain   time.Duration
	nowFn              func() time.Time
	onRetireWake       func()

	mu            sync.Mutex
	stopped       bool
	retiring      bool
	up            signalUpstream
	upCtx         context.Context
	upCancel      context.CancelFunc
	onUpClose     func()
	upStarted     time.Time
	openCancel    context.CancelFunc
	openStarted   time.Time
	openGen       uint64
	lastRecv      time.Time
	conns         map[*signalClientConn]struct{}
	pending       map[uint64]*pendingSignal
	internalPings map[uint64]chan bool
	pingWaiters   []chan bool
	pinging       bool
	silenceTimer  *time.Timer
	nextID        uint64
	idleTimer     *time.Timer

	upOpenMu  sync.Mutex
	upWriteMu sync.Mutex
	once      sync.Once
	stopErr   error
	done      chan struct{}
}

func (p *signalMux) clockNow() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

func (p *signalMux) effectivePingThreshold() time.Duration {
	if p.pingThreshold < 0 {
		return 0
	}
	if p.pingThreshold > 0 {
		return p.pingThreshold
	}
	return defaultSignalPingThreshold
}

func (p *signalMux) effectiveIdlePingThreshold() time.Duration {
	if p.idlePingThreshold < 0 {
		return 0
	}
	if p.idlePingThreshold > 0 {
		return p.idlePingThreshold
	}
	return defaultSignalIdlePingThreshold
}

func (p *signalMux) effectivePingTimeout() time.Duration {
	if p.pingTimeout > 0 {
		return p.pingTimeout
	}
	return defaultSignalPingTimeout
}

func (p *signalMux) effectiveClientWriteTimeout() time.Duration {
	if p.clientWriteTimeout > 0 {
		return p.clientWriteTimeout
	}
	return defaultSignalClientWriteTimeout
}

func (p *signalMux) effectiveClientQueueCap() int {
	if p.clientQueueCap > 0 {
		return p.clientQueueCap
	}
	return defaultSignalClientQueueCap
}

func (p *signalMux) effectiveClientCloseDrain() time.Duration {
	if p.clientCloseDrain > 0 {
		return p.clientCloseDrain
	}
	drain := defaultSignalClientCloseDrain
	if wt := p.effectiveClientWriteTimeout(); wt < drain {
		drain = wt
	}
	return drain
}

func (p *signalMux) newClientConn(c net.Conn) *signalClientConn {
	return newSignalClientConn(c, p.effectiveClientWriteTimeout(), p.effectiveClientQueueCap(), p.effectiveClientCloseDrain())
}

// serveSignalMux serves ln, multiplexing each accepted connection's requests
// onto up, until the upstream ends, ctx is done, the idle timer fires, or a
// netmon event arrives on changes (a host wake or an interface switch). A nil
// changes disables the network-change teardown. It does not remove any socket
// file.
func serveSignalMux(ctx context.Context, ln net.Listener, up signalUpstream, idle time.Duration, changes <-chan netmon.Change) error {
	return serveSignalMuxWithOpts(ctx, ln, up, idle, changes, signalMuxOptions{})
}

func newSignalMux(ctx context.Context, ln net.Listener, up signalUpstream, openUp signalUpstreamOpener, idle time.Duration, opts signalMuxOptions) *signalMux {
	if idle == 0 {
		idle = SignalIdleDefault
	}
	muxCtx, muxCancel := context.WithCancel(ctx)
	p := &signalMux{
		ln:                 ln,
		openUp:             openUp,
		idle:               idle,
		muxCtx:             muxCtx,
		muxCancel:          muxCancel,
		persistent:         opts.persistent,
		pingThreshold:      opts.pingThreshold,
		idlePingThreshold:  opts.idlePingThreshold,
		pingTimeout:        opts.pingTimeout,
		clientWriteTimeout: opts.clientWriteTimeout,
		clientQueueCap:     opts.clientQueueCap,
		clientCloseDrain:   opts.clientCloseDrain,
		nowFn:              opts.now,
		onRetireWake:       opts.onRetireWake,
		conns:              map[*signalClientConn]struct{}{},
		pending:            map[uint64]*pendingSignal{},
		internalPings:      map[uint64]chan bool{},
		done:               make(chan struct{}),
	}
	p.started = p.clockNow()
	if idle > 0 {
		p.armIdle()
	}
	if up != nil {
		p.setUpstream(up, nil)
	}
	go p.acceptLoop()
	return p
}

func serveSignalMuxWithOpts(ctx context.Context, ln net.Listener, up signalUpstream, idle time.Duration, changes <-chan netmon.Change, opts signalMuxOptions) error {
	p := newSignalMux(ctx, ln, up, nil, idle, opts)
	select {
	case <-p.done:
	case <-ctx.Done():
		p.stop(ctx.Err())
	case <-changes:
		// A wake or interface switch means the upstream stream is stale:
		// tear down now so in-flight callers fail fast and the next call
		// respawns a fresh proxy.
		p.stop(ErrSignalNetChanged)
	}
	return p.stopErr
}

func (p *signalMux) installUpstreamLocked(up signalUpstream, onClose func()) context.Context {
	now := p.clockNow()
	upCtx, upCancel := context.WithCancel(p.muxCtx)
	p.up = up
	p.upCtx = upCtx
	p.upCancel = upCancel
	p.onUpClose = onClose
	p.upStarted = now
	p.lastRecv = now
	p.pinging = false
	p.pingWaiters = nil
	return upCtx
}

// setUpstream attaches up as the active upstream stream and starts its
// readLoop. Returns false (closing up and calling onClose) if the mux is
// already stopped.
func (p *signalMux) setUpstream(up signalUpstream, onClose func()) bool {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		_ = up.Close()
		if onClose != nil {
			onClose()
		}
		return false
	}
	upCtx := p.installUpstreamLocked(up, onClose)
	p.mu.Unlock()
	go p.readLoop(up, upCtx)
	return true
}

// setUpstreamForOpen installs up from an in-flight ensureUpstream open only if
// the mux is still live and the open generation has not been canceled or
// superseded. Otherwise it closes up and invokes onClose.
func (p *signalMux) setUpstreamForOpen(up signalUpstream, onClose func(), gen uint64, openCtx context.Context) bool {
	p.mu.Lock()
	if p.openGen == gen {
		p.openCancel = nil
		p.openStarted = time.Time{}
	}
	if p.stopped || p.openGen != gen || openCtx.Err() != nil {
		p.mu.Unlock()
		_ = up.Close()
		if onClose != nil {
			onClose()
		}
		return false
	}
	upCtx := p.installUpstreamLocked(up, onClose)
	p.mu.Unlock()
	go p.readLoop(up, upCtx)
	return true
}

type detachedUpstream struct {
	up        signalUpstream
	upCancel  context.CancelFunc
	onUpClose func()
	pings     map[uint64]chan bool
	waiters   []chan bool
	pend      []*pendingSignal
}

func (p *signalMux) detachUpstreamLocked() detachedUpstream {
	d := detachedUpstream{
		up:        p.up,
		upCancel:  p.upCancel,
		onUpClose: p.onUpClose,
		pings:     p.internalPings,
		waiters:   p.pingWaiters,
		pend:      make([]*pendingSignal, 0, len(p.pending)),
	}
	for _, pr := range p.pending {
		d.pend = append(d.pend, pr)
	}
	p.up = nil
	p.upCtx = nil
	p.upCancel = nil
	p.onUpClose = nil
	p.upStarted = time.Time{}
	p.pinging = false
	p.stopSilenceLocked()
	p.internalPings = map[uint64]chan bool{}
	p.pingWaiters = nil
	p.pending = map[uint64]*pendingSignal{}
	return d
}

func finishDetachedUpstream(d detachedUpstream) {
	if d.upCancel != nil {
		d.upCancel()
	}
	for _, ch := range d.pings {
		select {
		case ch <- false:
		default:
		}
	}
	for _, w := range d.waiters {
		w <- false
	}
	if d.up != nil {
		_ = d.up.Close()
	}
	if d.onUpClose != nil {
		d.onUpClose()
	}
	for _, pr := range d.pend {
		pr.conn.enqueue(proto.SignalResp{ID: pr.id, Error: proto.SignalUnavailable})
	}
}

// cancelInFlightOpen cancels any in-flight openUp call (bumping openGen so a
// racing completion is discarded) without touching an already-live p.up.
// Locks only p.mu (preserving strict upOpenMu -> mu lock ordering).
func (p *signalMux) cancelInFlightOpen() bool {
	p.mu.Lock()
	cancel := p.openCancel
	if cancel == nil {
		p.mu.Unlock()
		return false
	}
	p.openGen++
	p.openCancel = nil
	p.openStarted = time.Time{}
	p.mu.Unlock()
	cancel()
	return true
}

// dropUpstream detaches and closes the active upstream stream (matching target,
// or unconditionally when target == nil, in which case any in-flight openUp is
// also canceled and fenced via openGen), failing in-flight requests with
// SignalUnavailable without closing the listener ln. Used by persistent mode to
// keep the Unix socket persistently bound across upstream reconnects.
func (p *signalMux) dropUpstream(target signalUpstream) bool {
	p.mu.Lock()
	if target != nil {
		if p.up == nil || p.up != target {
			p.mu.Unlock()
			return false
		}
		d := p.detachUpstreamLocked()
		p.mu.Unlock()
		finishDetachedUpstream(d)
		return true
	}
	var (
		hasUp      bool
		d          detachedUpstream
		openCancel context.CancelFunc
	)
	if p.up != nil {
		hasUp = true
		d = p.detachUpstreamLocked()
	}
	if p.openCancel != nil {
		openCancel = p.openCancel
		p.openCancel = nil
		p.openStarted = time.Time{}
	}
	if !hasUp && openCancel == nil {
		p.mu.Unlock()
		return false
	}
	p.openGen++
	p.mu.Unlock()

	if openCancel != nil {
		openCancel()
	}
	if hasUp {
		finishDetachedUpstream(d)
	}
	return true
}

// retirePersistent retires a stale live upstream or stale in-flight openUp
// according to before (unconditional when before.IsZero()). Locks only p.mu
// (never upOpenMu) and invokes onRetireWake before canceling/closing.
func (p *signalMux) retirePersistent(before time.Time) bool {
	var (
		hadUp      bool
		stale      bool
		d          detachedUpstream
		openCancel context.CancelFunc
	)
	p.mu.Lock()
	if p.up != nil {
		hadUp = true
		stale = p.upStarted.IsZero() || before.IsZero() || p.upStarted.Before(before)
		if stale {
			d = p.detachUpstreamLocked()
			p.openGen++
			if p.openCancel != nil {
				openCancel = p.openCancel
				p.openCancel = nil
				p.openStarted = time.Time{}
			}
		}
	} else if p.openCancel != nil {
		stale = p.openStarted.IsZero() || before.IsZero() || p.openStarted.Before(before)
		if stale {
			p.openGen++
			openCancel = p.openCancel
			p.openCancel = nil
			p.openStarted = time.Time{}
		}
	}
	p.mu.Unlock()

	if (stale || (!hadUp && before.IsZero())) && p.onRetireWake != nil {
		p.onRetireWake()
	}
	if openCancel != nil {
		openCancel()
	}
	if hadUp && stale {
		finishDetachedUpstream(d)
	}
	return stale
}

func (p *signalMux) failUpstream(up signalUpstream, err error) {
	if p.persistent {
		p.dropUpstream(up)
		return
	}
	p.stop(err)
}

// armIdle starts the idle timer; the first fire stops the mux.
func (p *signalMux) armIdle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.idleTimer = time.AfterFunc(p.idle, func() { p.stop(ErrSignalIdle) })
}

// touch resets the idle timer on activity.
func (p *signalMux) touch() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.idleTimer == nil {
		return
	}
	p.idleTimer.Reset(p.idle)
}

// armSilenceLocked arms or resets the per-upstream silence watchdog. Caller
// holds p.mu.
func (p *signalMux) armSilenceLocked(up signalUpstream) {
	thresh := p.effectivePingThreshold()
	if thresh <= 0 || p.stopped || p.up != up {
		return
	}
	if p.silenceTimer != nil {
		p.silenceTimer.Stop()
	}
	p.silenceTimer = time.AfterFunc(thresh, func() {
		p.mu.Lock()
		shouldProbe := !p.stopped && p.up == up && len(p.pending) > 0
		p.mu.Unlock()
		if shouldProbe {
			p.probeUpstream(up)
		}
	})
}

func (p *signalMux) stopSilenceLocked() {
	if p.silenceTimer != nil {
		p.silenceTimer.Stop()
		p.silenceTimer = nil
	}
}

// probeUpstream sends a coalesced, bounded SignalOpPing on up. If the ping
// fails or times out, it fails/drops up so in-flight callers fail fast and
// reconnect on a fresh upstream instead of hanging for signalRequestTimeout.
func (p *signalMux) probeUpstream(up signalUpstream) {
	if up == nil || p.pingThreshold < 0 {
		return
	}
	_ = p.startProbe(up, false)
}

// probeUpstreamWait joins any in-flight SignalOpPing probe on up (or starts
// one if none is active) and waits for its result. Coalescing client-sent
// SignalOpPing requests onto the mux's own probe avoids duplicate upstream
// pings during slow cold wakes while preserving full end-to-end liveness checks.
func (p *signalMux) probeUpstreamWait(up signalUpstream) bool {
	if up == nil {
		return false
	}
	w := p.startProbe(up, true)
	if w == nil {
		return false
	}
	return <-w
}

func (p *signalMux) startProbe(up signalUpstream, wait bool) <-chan bool {
	pingTimeout := p.effectivePingTimeout()
	p.mu.Lock()
	if p.stopped || p.up != up || p.upCtx == nil {
		p.mu.Unlock()
		return nil
	}
	var waiter chan bool
	if wait {
		waiter = make(chan bool, 1)
		p.pingWaiters = append(p.pingWaiters, waiter)
	}
	if p.pinging {
		p.mu.Unlock()
		return waiter
	}
	p.pinging = true
	p.nextID++
	pingID := p.nextID
	ch := make(chan bool, 1)
	if p.internalPings == nil {
		p.internalPings = map[uint64]chan bool{}
	}
	p.internalPings[pingID] = ch
	upCtx := p.upCtx
	p.mu.Unlock()

	go func() {
		ok := false
		defer func() {
			p.mu.Lock()
			delete(p.internalPings, pingID)
			var waiters []chan bool
			if p.up == up {
				p.pinging = false
				waiters = p.pingWaiters
				p.pingWaiters = nil
				if ok && len(p.pending) > 0 {
					p.armSilenceLocked(up)
				}
			}
			p.mu.Unlock()
			for _, w := range waiters {
				w <- ok
			}
		}()
		writeDone := make(chan error, 1)
		go func() {
			writeDone <- p.writeUpstream(up, proto.SignalReq{ID: pingID, Op: proto.SignalOpPing})
		}()
		timer := time.NewTimer(pingTimeout)
		defer timer.Stop()
		select {
		case err := <-writeDone:
			if err != nil {
				p.failUpstream(up, fmt.Errorf("signal: upstream ping write: %w", err))
				return
			}
		case <-timer.C:
			p.failUpstream(up, errors.New("signal: upstream ping timeout"))
			return
		case <-upCtx.Done():
			return
		}
		select {
		case got := <-ch:
			ok = got
			if !ok {
				p.failUpstream(up, errors.New("signal: upstream ping failed"))
			}
		case <-timer.C:
			p.failUpstream(up, errors.New("signal: upstream ping timeout"))
		case <-upCtx.Done():
		}
	}()
	return waiter
}

// stop tears the mux down once: it fails in-flight requests, closes every
// connection and the listener and the upstream, and records why.
func (p *signalMux) stop(err error) error {
	p.once.Do(func() {
		p.stopErr = err
		p.mu.Lock()
		p.stopped = true
		p.openGen++
		openCancel := p.openCancel
		p.openCancel = nil
		p.openStarted = time.Time{}
		up := p.up
		upCancel := p.upCancel
		onUpClose := p.onUpClose
		p.up = nil
		p.upCtx = nil
		p.upCancel = nil
		p.onUpClose = nil
		p.upStarted = time.Time{}
		p.pinging = false
		if p.idleTimer != nil {
			p.idleTimer.Stop()
			p.idleTimer = nil
		}
		p.stopSilenceLocked()
		pings := p.internalPings
		p.internalPings = map[uint64]chan bool{}
		waiters := p.pingWaiters
		p.pingWaiters = nil
		pend := make([]*pendingSignal, 0, len(p.pending))
		for _, pr := range p.pending {
			pend = append(pend, pr)
		}
		p.pending = map[uint64]*pendingSignal{}
		conns := make([]*signalClientConn, 0, len(p.conns))
		for c := range p.conns {
			conns = append(conns, c)
		}
		p.conns = map[*signalClientConn]struct{}{}
		// Close the listener before releasing p.mu and before canceling muxCtx,
		// waking ping waiters, or failing pending callers so any caller that
		// retries immediately observes !signalDialable(sock) and spawns a fresh
		// proxy rather than dialing into this dying listener's backlog.
		_ = p.ln.Close()
		p.mu.Unlock()

		if openCancel != nil {
			openCancel()
		}
		if p.muxCancel != nil {
			p.muxCancel()
		}
		if upCancel != nil {
			upCancel()
		}
		for _, ch := range pings {
			select {
			case ch <- false:
			default:
			}
		}
		for _, w := range waiters {
			w <- false
		}
		if up != nil {
			_ = up.Close()
		}
		if onUpClose != nil {
			onUpClose()
		}
		for _, pr := range pend {
			pr.conn.enqueue(proto.SignalResp{ID: pr.id, Error: proto.SignalUnavailable})
		}
		for _, c := range conns {
			c.beginDrain()
		}
		if len(conns) > 0 {
			drainTimer := time.NewTimer(p.effectiveClientCloseDrain())
			timedOut := false
			for _, c := range conns {
				if timedOut {
					c.abort()
					<-c.writeDone
					continue
				}
				select {
				case <-c.writeDone:
				case <-drainTimer.C:
					timedOut = true
					c.abort()
					<-c.writeDone
				}
			}
			drainTimer.Stop()
		}
		close(p.done)
	})
	return p.stopErr
}

// ensureUpstream returns the active upstream stream, opening it lazily on first
// use when the mux was started with an openUp callback.
func (p *signalMux) ensureUpstream() (signalUpstream, error) {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return nil, errors.New("signal: mux stopped")
	}
	if p.up != nil {
		up := p.up
		p.mu.Unlock()
		return up, nil
	}
	if p.openUp == nil {
		p.mu.Unlock()
		return nil, ErrSignalNoUpstream
	}
	p.mu.Unlock()

	p.upOpenMu.Lock()
	defer p.upOpenMu.Unlock()

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return nil, errors.New("signal: mux stopped")
	}
	if p.up != nil {
		up := p.up
		p.mu.Unlock()
		return up, nil
	}
	openCtx, openCancel := context.WithCancel(p.muxCtx)
	gen := p.openGen
	p.openCancel = openCancel
	p.openStarted = p.clockNow()
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		if p.openGen == gen {
			p.openCancel = nil
			p.openStarted = time.Time{}
		}
		p.mu.Unlock()
		openCancel()
	}()

	up, onClose, err := p.openUp(openCtx)
	if err != nil {
		return nil, err
	}
	if !p.setUpstreamForOpen(up, onClose, gen, openCtx) {
		return nil, errors.New("signal: upstream open canceled")
	}
	return up, nil
}

// readLoop reads upstream responses and routes them to their callers until the
// upstream ends.
func (p *signalMux) readLoop(up signalUpstream, upCtx context.Context) {
	br := bufio.NewReader(up)
	for {
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(br, &resp); err != nil {
			if upCtx.Err() != nil {
				return
			}
			p.failUpstream(up, fmt.Errorf("signal: upstream ended: %w", err))
			return
		}
		p.dispatch(up, resp)
	}
}

// dispatch routes one upstream response frame to its caller, rewriting the id
// back to the caller's local id. Intermediate streaming frames (resp.More)
// leave the pending entry active until the terminal frame arrives or the caller
// disconnects.
func (p *signalMux) dispatch(up signalUpstream, resp proto.SignalResp) {
	upID := resp.ID
	p.mu.Lock()
	if p.up == up {
		p.lastRecv = p.clockNow()
	}
	if ch, ok := p.internalPings[upID]; ok {
		delete(p.internalPings, upID)
		p.mu.Unlock()
		select {
		case ch <- resp.OK:
		default:
		}
		return
	}
	denied := !resp.OK && resp.Code == link.ErrCodeDenied
	pr, ok := p.pending[upID]
	if ok {
		pr.gotFrame = true
		if !resp.More || denied {
			delete(p.pending, upID)
		}
		if p.up == up {
			if len(p.pending) == 0 {
				p.stopSilenceLocked()
			} else {
				p.armSilenceLocked(up)
			}
		}
	}
	p.mu.Unlock()
	if !ok {
		return // response for a request we already failed or never tracked
	}
	resp.ID = pr.id
	if denied {
		// Retire the poisoned upstream before delivering ErrCodeDenied so any
		// subsequent request immediately after the caller reads this response
		// cannot reuse the denied upstream (and in standalone mode, the
		// listener is already closed so the next call respawns cleanly).
		p.dropUpstream(up)
		if !p.persistent {
			p.mu.Lock()
			p.retiring = true
			p.mu.Unlock()
			_ = p.ln.Close()
		}
		pr.conn.enqueue(resp)
		if !p.persistent {
			p.stop(ErrSignalDenied)
		}
		return
	}
	if !pr.conn.enqueue(resp) {
		if resp.More {
			p.mu.Lock()
			delete(p.pending, upID)
			if p.up == up && len(p.pending) == 0 {
				p.stopSilenceLocked()
			}
			p.mu.Unlock()
			go p.sendCancelUpstream(up, upID)
		}
		return
	}
	p.touch()
}

// acceptLoop accepts caller connections until the listener closes.
func (p *signalMux) acceptLoop() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			p.mu.Lock()
			done := p.retiring || p.stopped
			p.mu.Unlock()
			if done {
				return
			}
			p.stop(fmt.Errorf("signal: accept: %w", err))
			return
		}
		p.mu.Lock()
		if p.stopped {
			p.mu.Unlock()
			_ = c.Close()
			return
		}
		sc := p.newClientConn(c)
		p.conns[sc] = struct{}{}
		p.mu.Unlock()
		go p.serveConn(sc)
	}
}

// serveConn reads a caller's requests and forwards them upstream, remapping and
// recording each so the response can be routed back.
func (p *signalMux) serveConn(c *signalClientConn) {
	defer func() {
		var (
			up          signalUpstream
			canceledIDs []uint64
			unanswered  bool
		)
		p.mu.Lock()
		up = p.up
		for id, pr := range p.pending {
			if pr.conn == c {
				canceledIDs = append(canceledIDs, id)
				if !pr.gotFrame {
					unanswered = true
				}
				delete(p.pending, id)
			}
		}
		if p.up != nil && len(p.pending) == 0 {
			p.stopSilenceLocked()
		}
		delete(p.conns, c)
		p.mu.Unlock()
		for _, id := range canceledIDs {
			p.sendCancelUpstream(up, id)
		}
		if unanswered && up != nil {
			p.probeUpstream(up)
		}
		c.flushAndClose()
	}()
	br := bufio.NewReader(c)
	for {
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			return
		}
		if req.Op == signalOpRetire {
			var rreq signalRetireReq
			if len(req.Payload) > 0 {
				_ = json.Unmarshal(req.Payload, &rreq)
			}
			if rreq.Shutdown {
				payload, _ := json.Marshal(signalRetireResp{Retired: true})
				c.enqueue(proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
				p.stop(ErrSignalRetired)
				return
			}
			if p.persistent {
				retired := p.retirePersistent(rreq.Before)
				payload, _ := json.Marshal(signalRetireResp{Retired: retired, Persistent: true})
				if !c.enqueue(proto.SignalResp{ID: req.ID, OK: true, Payload: payload}) {
					return
				}
				continue
			}
			stale := p.started.IsZero() || rreq.Before.IsZero() || p.started.Before(rreq.Before)
			payload, _ := json.Marshal(signalRetireResp{Retired: stale})
			c.enqueue(proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
			if stale {
				p.stop(ErrSignalRetired)
				return
			}
			continue
		}
		if req.Op == proto.SignalOpCancel {
			var (
				up         signalUpstream
				cancelID   uint64
				unanswered bool
			)
			p.mu.Lock()
			up = p.up
			for upID, pr := range p.pending {
				if pr.conn == c && pr.id == req.ID {
					cancelID = upID
					unanswered = !pr.gotFrame
					delete(p.pending, upID)
					break
				}
			}
			if p.up != nil && len(p.pending) == 0 {
				p.stopSilenceLocked()
			}
			p.mu.Unlock()
			if cancelID != 0 && up != nil {
				p.sendCancelUpstream(up, cancelID)
				if unanswered {
					p.probeUpstream(up)
				}
			}
			continue
		}
		if req.Op == proto.SignalOpPing {
			local := req.ID
			up, err := p.ensureUpstream()
			if err != nil {
				c.enqueue(proto.SignalResp{ID: local, Error: proto.SignalUnavailable})
				if !p.persistent {
					p.stop(fmt.Errorf("signal: open upstream: %w", err))
				}
				return
			}
			// Coalesce client-sent SignalOpPing onto any in-flight upstream probe
			// and answer asynchronously so serveConn stays responsive to
			// SignalOpCancel while the upstream probe is in flight.
			go func(local uint64, up signalUpstream) {
				if p.probeUpstreamWait(up) {
					c.enqueue(proto.SignalResp{ID: local, OK: true})
					p.touch()
					return
				}
				c.enqueue(proto.SignalResp{ID: local, Error: proto.SignalUnavailable})
			}(local, up)
			continue
		}
		local := req.ID
		up, err := p.ensureUpstream()
		if err != nil {
			c.enqueue(proto.SignalResp{ID: local, Error: proto.SignalUnavailable})
			if !p.persistent {
				p.stop(fmt.Errorf("signal: open upstream: %w", err))
			}
			return
		}
		p.mu.Lock()
		if p.stopped || p.up != up {
			p.mu.Unlock()
			c.enqueue(proto.SignalResp{ID: local, Error: proto.SignalUnavailable})
			return
		}
		now := p.clockNow()
		idleThresh := p.effectiveIdlePingThreshold()
		needIdlePing := req.Op != proto.SignalOpPing && idleThresh > 0 && !p.lastRecv.IsZero() && now.Sub(p.lastRecv) > idleThresh
		p.nextID++
		req.ID = p.nextID
		p.pending[req.ID] = &pendingSignal{conn: c, id: local, startedAt: now}
		if req.Op != proto.SignalOpPing && p.silenceTimer == nil {
			p.armSilenceLocked(up)
		}
		p.mu.Unlock()
		if err := p.writeUpstream(up, req); err != nil {
			p.failUpstream(up, fmt.Errorf("signal: write upstream: %w", err))
			return
		}
		if needIdlePing {
			p.probeUpstream(up)
		}
		p.touch()
	}
}

func (p *signalMux) sendCancelUpstream(up signalUpstream, upID uint64) {
	if up == nil || upID == 0 {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = p.writeUpstream(up, proto.SignalReq{ID: upID, Op: proto.SignalOpCancel})
	}()
	muxDone := (<-chan struct{})(nil)
	if p.muxCtx != nil {
		muxDone = p.muxCtx.Done()
	}
	select {
	case <-done:
	case <-time.After(50 * time.Millisecond):
	case <-muxDone:
	}
}

// writeUpstream serializes writes to the shared upstream stdin.
func (p *signalMux) writeUpstream(up signalUpstream, req proto.SignalReq) error {
	p.upWriteMu.Lock()
	defer p.upWriteMu.Unlock()
	return proto.WriteSignalReq(up, req)
}
