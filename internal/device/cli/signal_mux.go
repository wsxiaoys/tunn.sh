package cli

import (
	"bufio"
	"context"
	"encoding/json"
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

// signalMux multiplexes local caller connections onto one upstream stream.
type signalMux struct {
	ln      net.Listener
	up      signalUpstream
	idle    time.Duration
	started time.Time

	mu        sync.Mutex
	stopped   bool
	conns     map[*signalClientConn]struct{}
	pending   map[uint64]pendingSignal
	nextID    uint64
	idleTimer *time.Timer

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
	if idle == 0 {
		idle = SignalIdleDefault
	}
	p := &signalMux{
		ln:      ln,
		up:      up,
		idle:    idle,
		started: time.Now(),
		conns:   map[*signalClientConn]struct{}{},
		pending: map[uint64]pendingSignal{},
		done:    make(chan struct{}),
	}
	if idle > 0 {
		p.armIdle()
	}
	go p.readLoop()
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
		p.mu.Lock()
		p.stopped = true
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

		_ = p.up.Close()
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

// readLoop reads upstream responses and routes them to their callers until the
// upstream ends.
func (p *signalMux) readLoop() {
	br := bufio.NewReader(p.up)
	for {
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(br, &resp); err != nil {
			p.stop(fmt.Errorf("signal: upstream ended: %w", err))
			return
		}
		p.dispatch(resp)
	}
}

// dispatch routes one upstream response to its caller, rewriting the id back to
// the caller's local id.
func (p *signalMux) dispatch(resp proto.SignalResp) {
	p.mu.Lock()
	pr, ok := p.pending[resp.ID]
	if ok {
		delete(p.pending, resp.ID)
	}
	p.mu.Unlock()
	if !ok {
		return // response for a request we already failed or never tracked
	}
	resp.ID = pr.id
	_ = pr.conn.writeResp(resp)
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
		if err := p.writeUpstream(req); err != nil {
			p.stop(fmt.Errorf("signal: write upstream: %w", err))
			return
		}
		p.touch()
	}
}

// writeUpstream serializes writes to the shared upstream stdin.
func (p *signalMux) writeUpstream(req proto.SignalReq) error {
	p.upWriteMu.Lock()
	defer p.upWriteMu.Unlock()
	return proto.WriteSignalReq(p.up, req)
}
