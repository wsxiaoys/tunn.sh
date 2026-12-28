package relayssh

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// dialCall tracks one in-flight dialRelayClient for a single pool key so
// concurrent callers for the same key share one handshake without holding
// RelayPool.mu across the network.
type dialCall struct {
	done      chan struct{}
	aborted   chan struct{}
	abortOnce sync.Once
	cancel    context.CancelFunc
	startedAt time.Time
	reset     atomic.Bool
	closed    atomic.Bool
	rc        *relayConn
	err       error
}

// abort wakes callers blocked in RelayPool.get immediately upon Reset,
// retireStale, or Close without waiting for a stalled dialRelayClient to finish
// unwinding.
func (c *dialCall) abort(poolClosed bool) {
	if poolClosed {
		c.closed.Store(true)
	} else {
		c.reset.Store(true)
	}
	c.abortOnce.Do(func() {
		if c.aborted != nil {
			close(c.aborted)
		}
	})
}

var (
	errRelayPoolClosed = errors.New("tunn.sh: relay pool closed")
	errRelayPoolReset  = errors.New("tunn.sh: relay pool reset during dial")
)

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
				done:      make(chan struct{}),
				aborted:   make(chan struct{}),
				cancel:    dialCancel,
				startedAt: p.clockNow(),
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
		case <-call.aborted:
			if call.closed.Load() {
				return nil, errRelayPoolClosed
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt+1 < maxAttempts {
				continue
			}
			return nil, errRelayPoolReset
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
		stale := closed || p.gen != gen || call.reset.Load()
		if !stale {
			now := p.clockNow()
			rc = &relayConn{pool: p, key: key, client: client, hostKey: hostKey, createdAt: call.startedAt, lastUsed: now}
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
		} else if rc != nil {
			rc.startKeepAlive()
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
	startedAt := p.clockNow()
	client, hostKey, err := dialRelayClient(ctx, cfg)
	if err != nil {
		return nil, err
	}
	now := p.clockNow()
	rc := &relayConn{
		pool:      p,
		client:    client,
		hostKey:   hostKey,
		createdAt: startedAt,
		lastUsed:  now,
	}
	rc.startKeepAlive()
	return rc, nil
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

// retireStale retires the cached connection and cancels any in-flight dial for
// key that started before before (or unconditionally when before is zero).
// Unlike Reset, it is scoped to one key and never bumps p.gen, so concurrent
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
	call := p.inflight[key]
	if call != nil && (before.IsZero() || call.startedAt.Before(before)) {
		delete(p.inflight, key)
		call.abort(false)
	} else {
		call = nil
	}
	p.mu.Unlock()
	if call != nil {
		call.cancel()
	}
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
		call.abort(false)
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
	for _, call := range inflight {
		call.abort(true)
	}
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
