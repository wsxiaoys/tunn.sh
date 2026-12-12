package dial

import (
	"net"
	"sync"
)

// punchWatchBuf is the buffer size of a punch watcher channel so multiple
// PunchPing probes / reflexive source addresses arriving before a race consumes
// them are preserved instead of dropped.
const punchWatchBuf = 16

// punchWaiter tracks the routes waiting for a direct punch probe from a peer,
// keyed by the one-time punch token. The caller's raw UDP socket is owned by
// quic.Transport, so the non-QUIC reader (readNonQUIC) is the only place a peer's
// PunchPing/PunchPong can be seen; it signals the watcher registered for that
// token with the probe's source address, so a route can start dialing on the
// direct-path proof (and know which candidate actually answered) instead of
// waiting for the relay's PunchResp to travel all the way back. It is safe for
// concurrent use, and its zero value is ready.
type punchWaiter struct {
	mu      sync.Mutex
	watch   map[string]chan net.Addr
	pending *activePunchWatch
}

// watchPunchCleanup registers tok and returns both a buffered channel signaled
// with the source address of each arriving punch probe and an idempotent
// cleanup function that only deletes the registration if it still matches this
// channel (so a late deferred cleanup from one stage never deletes a newer
// watcher for the same token).
func (w *punchWaiter) watchPunchCleanup(tok string) (<-chan net.Addr, func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.watch == nil {
		w.watch = make(map[string]chan net.Addr)
	}
	ch := make(chan net.Addr, punchWatchBuf)
	w.watch[tok] = ch
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			w.unwatchPunchCh(tok, ch)
		})
	}
}

// watchPunch registers tok and returns a buffered channel that is signaled
// (non-blocking) with the source address when a punch probe carrying tok
// arrives. Registering a token that is already watched replaces the previous
// channel.
func (w *punchWaiter) watchPunch(tok string) <-chan net.Addr {
	ch, _ := w.watchPunchCleanup(tok)
	return ch
}

// unwatchPunch removes tok's watcher (a no-op when none is registered).
func (w *punchWaiter) unwatchPunch(tok string) {
	w.mu.Lock()
	delete(w.watch, tok)
	w.mu.Unlock()
}

// unwatchPunchCh removes tok's watcher only if it still refers to ch.
func (w *punchWaiter) unwatchPunchCh(tok string, ch <-chan net.Addr) {
	w.mu.Lock()
	if cur, ok := w.watch[tok]; ok && (<-chan net.Addr)(cur) == ch {
		delete(w.watch, tok)
	}
	w.mu.Unlock()
}

// signalPunch wakes the watcher registered for tok with the probe's source
// address, non-blocking, and reports whether tok was being watched. Only a
// watched token is answered: an unregistered probe (a scanner, or a stale peer)
// is ignored.
func (w *punchWaiter) signalPunch(tok string, from net.Addr) bool {
	w.mu.Lock()
	ch := w.watch[tok]
	w.mu.Unlock()
	if ch == nil {
		return false
	}
	select {
	case ch <- from:
	default:
	}
	return true
}

// activePunchWatch holds a punch watcher armed during peer discovery so the
// subsequent race can reuse it without a gap where incoming PunchPings would be
// dropped.
type activePunchWatch struct {
	token   string
	ch      <-chan net.Addr
	unwatch func()
}

// watchPunch / unwatchPunch expose the shared waiter on the pinger and the
// runner, so one helper serves both ends' non-QUIC readers.
func (p *pinger) watchPunch(tok string) <-chan net.Addr { return p.waiter.watchPunch(tok) }
func (p *pinger) unwatchPunch(tok string)               { p.waiter.unwatchPunch(tok) }
func (r *runner) watchPunch(tok string) <-chan net.Addr { return r.waiter.watchPunch(tok) }
func (r *runner) unwatchPunch(tok string)               { r.waiter.unwatchPunch(tok) }
func (r *runner) watchPunchCleanup(tok string) (<-chan net.Addr, func()) {
	return r.waiter.watchPunchCleanup(tok)
}

func (w *punchWaiter) setPending(tok string, ch <-chan net.Addr, unwatch func()) {
	w.mu.Lock()
	prev := w.pending
	w.pending = &activePunchWatch{token: tok, ch: ch, unwatch: unwatch}
	w.mu.Unlock()
	if prev != nil && prev.unwatch != nil {
		prev.unwatch()
	}
}

func (w *punchWaiter) clearPending() {
	w.mu.Lock()
	prev := w.pending
	w.pending = nil
	w.mu.Unlock()
	if prev != nil && prev.unwatch != nil {
		prev.unwatch()
	}
}

// acquire returns an active watcher channel and idempotent cleanup function for
// token, reusing any pending watcher armed during peer discovery when its token
// matches, or registering a fresh watcher otherwise.
func (w *punchWaiter) acquire(token string) (<-chan net.Addr, func()) {
	w.mu.Lock()
	pending := w.pending
	w.pending = nil
	w.mu.Unlock()
	if pending != nil {
		if pending.token == token && token != "" {
			return pending.ch, pending.unwatch
		}
		if pending.unwatch != nil {
			pending.unwatch()
		}
	}
	if token == "" {
		return nil, func() {}
	}
	return w.watchPunchCleanup(token)
}

func (r *runner) setPendingPunch(tok string, ch <-chan net.Addr, unwatch func()) {
	r.waiter.setPending(tok, ch, unwatch)
}

func (r *runner) clearPendingPunch() {
	r.waiter.clearPending()
}

// acquirePunchWatch returns an active watcher channel and idempotent cleanup
// function for token, reusing any watcher handed off by learnPeerOpts when its
// token matches, or registering a fresh watcher otherwise.
func (r *runner) acquirePunchWatch(token string) (<-chan net.Addr, func()) {
	return r.waiter.acquire(token)
}
