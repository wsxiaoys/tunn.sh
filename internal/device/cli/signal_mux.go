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
)

// signalClientConn is one accepted caller connection plus its write lock, so
// concurrent responses for different requests on the same connection never
// interleave bytes.
type signalClientConn struct {
	net.Conn
	wmu sync.Mutex
}

func (c *signalClientConn) writeResp(resp proto.SignalResp) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return proto.WriteSignalResp(c.Conn, resp)
}

// pendingSignal is one in-flight request: the caller connection to answer and
// the caller's local id to rewrite the response to.
type pendingSignal struct {
	conn *signalClientConn
	id   uint64
}

// signalUpstreamOpener lazily opens an upstream signal stream on the first
// caller request. The returned cleanup func (if non-nil) is invoked once when
// the mux tears down that upstream.
type signalUpstreamOpener func(ctx context.Context) (signalUpstream, func(), error)

// signalMux multiplexes local caller connections onto one upstream stream.
type signalMux struct {
	ln        net.Listener
	openUp    signalUpstreamOpener
	idle      time.Duration
	started   time.Time
	muxCtx    context.Context
	muxCancel context.CancelFunc

	mu        sync.Mutex
	stopped   bool
	up        signalUpstream
	onUpClose func()
	conns     map[*signalClientConn]struct{}
	pending   map[uint64]pendingSignal
	nextID    uint64
	idleTimer *time.Timer

	upOpenMu  sync.Mutex
	upWriteMu sync.Mutex
	once      sync.Once
	stopErr   error
	done      chan struct{}
}

// serveSignalMux serves ln, multiplexing each accepted connection's requests
// onto up, until the upstream ends, ctx is done, the idle timer fires, or a
// netmon event arrives on changes (a host wake or an interface switch). A nil
// changes disables the network-change teardown. It does not remove any socket
// file.
func serveSignalMux(ctx context.Context, ln net.Listener, up signalUpstream, idle time.Duration, changes <-chan netmon.Change) error {
	return serveSignalMuxCore(ctx, ln, up, nil, idle, changes)
}

// serveSignalMuxLazy serves ln without opening an upstream stream until the
// first caller request arrives (zero idle streams and zero idle read goroutines).
func serveSignalMuxLazy(ctx context.Context, ln net.Listener, openUp signalUpstreamOpener, idle time.Duration, changes <-chan netmon.Change) error {
	return serveSignalMuxCore(ctx, ln, nil, openUp, idle, changes)
}

func serveSignalMuxCore(ctx context.Context, ln net.Listener, up signalUpstream, openUp signalUpstreamOpener, idle time.Duration, changes <-chan netmon.Change) error {
	if idle == 0 {
		idle = SignalIdleDefault
	}
	muxCtx, muxCancel := context.WithCancel(ctx)
	p := &signalMux{
		ln:        ln,
		up:        up,
		openUp:    openUp,
		idle:      idle,
		started:   time.Now(),
		muxCtx:    muxCtx,
		muxCancel: muxCancel,
		conns:     map[*signalClientConn]struct{}{},
		pending:   map[uint64]pendingSignal{},
		done:      make(chan struct{}),
	}
	if idle > 0 {
		p.armIdle()
	}
	if up != nil {
		go p.readLoop(up)
	}
	go p.acceptLoop()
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

// stop tears the mux down once: it fails in-flight requests, closes every
// connection and the listener and the upstream, and records why.
func (p *signalMux) stop(err error) error {
	p.once.Do(func() {
		p.stopErr = err
		if p.muxCancel != nil {
			p.muxCancel()
		}
		p.mu.Lock()
		p.stopped = true
		up := p.up
		onUpClose := p.onUpClose
		if p.idleTimer != nil {
			p.idleTimer.Stop()
			p.idleTimer = nil
		}
		pend := make([]pendingSignal, 0, len(p.pending))
		for _, pr := range p.pending {
			pend = append(pend, pr)
		}
		p.pending = map[uint64]pendingSignal{}
		conns := make([]*signalClientConn, 0, len(p.conns))
		for c := range p.conns {
			conns = append(conns, c)
		}
		p.conns = map[*signalClientConn]struct{}{}
		p.mu.Unlock()

		if up != nil {
			_ = up.Close()
		}
		if onUpClose != nil {
			onUpClose()
		}
		_ = p.ln.Close()
		for _, pr := range pend {
			_ = pr.conn.writeResp(proto.SignalResp{ID: pr.id, Error: proto.SignalUnavailable})
		}
		for _, c := range conns {
			_ = c.Close()
		}
		close(p.done)
	})
	return p.stopErr
}

// ensureUpstream returns the active upstream stream, opening it lazily on first
// use when the mux was started with serveSignalMuxLazy.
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
	p.mu.Unlock()

	if p.openUp == nil {
		return nil, ErrSignalNoUpstream
	}
	up, onClose, err := p.openUp(p.muxCtx)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		_ = up.Close()
		if onClose != nil {
			onClose()
		}
		return nil, errors.New("signal: mux stopped")
	}
	p.up = up
	p.onUpClose = onClose
	p.mu.Unlock()
	go p.readLoop(up)
	return up, nil
}

// readLoop reads upstream responses and routes them to their callers until the
// upstream ends.
func (p *signalMux) readLoop(up signalUpstream) {
	br := bufio.NewReader(up)
	for {
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(br, &resp); err != nil {
			p.stop(fmt.Errorf("signal: upstream ended: %w", err))
			return
		}
		p.dispatch(resp)
	}
}

// dispatch routes one upstream response frame to its caller, rewriting the id
// back to the caller's local id. Intermediate streaming frames (resp.More)
// leave the pending entry active until the terminal frame arrives or the caller
// disconnects.
func (p *signalMux) dispatch(resp proto.SignalResp) {
	upID := resp.ID
	p.mu.Lock()
	pr, ok := p.pending[upID]
	if ok && !resp.More {
		delete(p.pending, upID)
	}
	p.mu.Unlock()
	if !ok {
		return // response for a request we already failed or never tracked
	}
	resp.ID = pr.id
	if err := pr.conn.writeResp(resp); err != nil {
		if resp.More {
			p.mu.Lock()
			delete(p.pending, upID)
			p.mu.Unlock()
		}
		_ = pr.conn.Close()
		return
	}
	p.touch()
}

// acceptLoop accepts caller connections until the listener closes.
func (p *signalMux) acceptLoop() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			p.stop(fmt.Errorf("signal: accept: %w", err))
			return
		}
		sc := &signalClientConn{Conn: c}
		p.mu.Lock()
		if p.stopped {
			p.mu.Unlock()
			_ = c.Close()
			return
		}
		p.conns[sc] = struct{}{}
		p.mu.Unlock()
		go p.serveConn(sc)
	}
}

// serveConn reads a caller's requests and forwards them upstream, remapping and
// recording each so the response can be routed back.
func (p *signalMux) serveConn(c *signalClientConn) {
	defer func() {
		p.mu.Lock()
		for id, pr := range p.pending {
			if pr.conn == c {
				delete(p.pending, id)
			}
		}
		delete(p.conns, c)
		p.mu.Unlock()
		_ = c.Close()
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
			stale := p.started.IsZero() || rreq.Before.IsZero() || p.started.Before(rreq.Before)
			payload, _ := json.Marshal(signalRetireResp{Retired: stale})
			_ = c.writeResp(proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
			if stale {
				p.stop(ErrSignalRetired)
				return
			}
			continue
		}
		local := req.ID
		up, err := p.ensureUpstream()
		if err != nil {
			_ = c.writeResp(proto.SignalResp{ID: local, Error: proto.SignalUnavailable})
			p.stop(fmt.Errorf("signal: open upstream: %w", err))
			return
		}
		p.mu.Lock()
		if p.stopped {
			p.mu.Unlock()
			_ = c.writeResp(proto.SignalResp{ID: local, Error: proto.SignalUnavailable})
			return
		}
		p.nextID++
		req.ID = p.nextID
		p.pending[req.ID] = pendingSignal{conn: c, id: local}
		p.mu.Unlock()
		if err := p.writeUpstream(up, req); err != nil {
			p.stop(fmt.Errorf("signal: write upstream: %w", err))
			return
		}
		p.touch()
	}
}

// writeUpstream serializes writes to the shared upstream stdin.
func (p *signalMux) writeUpstream(up signalUpstream, req proto.SignalReq) error {
	p.upWriteMu.Lock()
	defer p.upWriteMu.Unlock()
	return proto.WriteSignalReq(up, req)
}
