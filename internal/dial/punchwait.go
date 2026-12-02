package dial

import (
	"net"
	"sync"
)

// punchWaiter tracks the routes waiting for a direct punch probe from a peer,
// keyed by the one-time punch token. The caller's raw UDP socket is owned by
// quic.Transport, so the non-QUIC reader (readNonQUIC) is the only place a peer's
// PunchPing/PunchPong can be seen; it signals the watcher registered for that
// token with the probe's source address, so a route can start dialing on the
// direct-path proof (and know which candidate actually answered) instead of
// waiting for the relay's PunchResp to travel all the way back. It is safe for
// concurrent use, and its zero value is ready.
type punchWaiter struct {
	mu    sync.Mutex
	watch map[string]chan net.Addr
}

// watchPunch registers tok and returns a channel that is signaled (once,
// non-blocking) with the source address when a punch probe carrying tok
// arrives. Registering a token that is already watched replaces the previous
// channel.
func (w *punchWaiter) watchPunch(tok string) <-chan net.Addr {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.watch == nil {
		w.watch = make(map[string]chan net.Addr)
	}
	ch := make(chan net.Addr, 1)
	w.watch[tok] = ch
	return ch
}

// unwatchPunch removes tok's watcher (a no-op when none is registered).
func (w *punchWaiter) unwatchPunch(tok string) {
	w.mu.Lock()
	delete(w.watch, tok)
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

// watchPunch / unwatchPunch expose the shared waiter on the pinger and the
// runner, so one helper serves both ends' non-QUIC readers.
func (p *pinger) watchPunch(tok string) <-chan net.Addr { return p.waiter.watchPunch(tok) }
func (p *pinger) unwatchPunch(tok string)               { p.waiter.unwatchPunch(tok) }
func (r *runner) watchPunch(tok string) <-chan net.Addr { return r.waiter.watchPunch(tok) }
func (r *runner) unwatchPunch(tok string)               { r.waiter.unwatchPunch(tok) }
