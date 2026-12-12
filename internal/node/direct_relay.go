package node

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/proto"
)

const (
	// relaySlotTTL bounds how long a pairing slot on R waits for its second leg
	// before it is abandoned; it matches the server's relay setup window.
	relaySlotTTL = 15 * time.Second
	// relayMaxPairs bounds concurrently armed and active spliced pairs, so a
	// busy or hostile room cannot make a node splice unbounded streams.
	relayMaxPairs = 32
	// maxRelayWaiters bounds concurrent TLS ClientHellos waiting in
	// relayTable.await for a racing armRelaySlot, so spoofed/unknown SNIs
	// cannot pin unbounded goroutines.
	maxRelayWaiters = 16
	// relayIdleTimeout closes a spliced pair that has carried no bytes for this
	// long, reclaiming a half-dead pair even if neither leg ever sends FIN.
	relayIdleTimeout = 10 * time.Minute
	// relayDialTimeout bounds the target B's race to dial the relay R.
	relayDialTimeout = 15 * time.Second
	// relayDrainTimeout is how long a splice waits, once one direction has
	// ended, for the other to finish (mirroring the central relay's drain), so
	// the survivor's pending bytes — a resume CLOSE frame included — reach the
	// peer before the leg is torn down.
	relayDrainTimeout = 5 * time.Second
)

// relaySide names which leg of a pairing a token identifies.
type relaySide uint8

const (
	sideA relaySide = iota
	sideB
)

// relayLeg is one dialed-in leg of a relayed pair: its QUIC connection and the
// stream that carries the (end-to-end encrypted) session through R.
type relayLeg struct {
	c    *quicStreamConn
	conn *quic.Conn
	// flags is the leg's declared intent (proto.DirectFlagResume /
	// DirectFlagDiag): how this side will speak the first inner-stream bytes.
	// It is copied into the partner's ack, so the serving side (the target B)
	// routes the session without sniffing — a resumed SSH session to the resume
	// engine, a diagnostic session to the diagnostic handler.
	flags byte
}

// relaySlot is one pairing armed by R for a caller ↔ target pair: the two
// one-time tokens, both peers' candidates (for the punch spray), and the two
// legs as they arrive. Whichever leg arrives second splices the pair; the first
// waits for the pair to resolve.
type relaySlot struct {
	tokenA, tokenB string
	peerACands     []proto.Candidate
	peerBCands     []proto.Candidate

	mu      sync.Mutex
	a, b    *relayLeg // legs as they arrive
	started bool      // pairing resolved (both legs present): rejects a duplicate leg
	expired bool      // the TTL elapsed before the partner arrived
	done    chan struct{}
	once    sync.Once
	timer   *time.Timer
}

// attach records a leg for side. ok is false for a duplicate leg, or a slot
// that already paired/expired. second reports that this leg completed the
// pairing and must run the splice; partner is the other leg when second is true.
func (s *relaySlot) attach(side relaySide, leg *relayLeg) (partner *relayLeg, second, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.expired {
		return nil, false, false
	}
	if side == sideA {
		if s.a != nil {
			return nil, false, false
		}
		s.a = leg
	} else {
		if s.b != nil {
			return nil, false, false
		}
		s.b = leg
	}
	if s.a != nil && s.b != nil {
		s.started = true
		if side == sideA {
			return s.b, true, true
		}
		return s.a, true, true
	}
	return nil, false, true
}

// closeDone wakes the first leg exactly once (pairing finished or TTL elapsed).
func (s *relaySlot) closeDone() { s.once.Do(func() { close(s.done) }) }

// relayTable maps the one-time pairing tokens of armed slots to their slot and
// side, bounded by max live pairs (armed + actively spliced). A slot leaves
// active when it pairs (converting to an activeSplices count until the splice
// ends) or when its TTL timer fires.
type relayTable struct {
	mu            sync.Mutex
	entries       map[string]relayEntry
	active        map[*relaySlot]struct{}
	activeSplices int
	waiters       map[string][]chan struct{}
	waiterCount   int
	ttl           time.Duration
	max           int
}

// relayEntry is the table's mapping for one token: the slot it belongs to and
// which leg it names.
type relayEntry struct {
	slot *relaySlot
	side relaySide
}

func newRelayTable(ttl time.Duration, max int) *relayTable {
	return &relayTable{
		entries: map[string]relayEntry{},
		active:  map[*relaySlot]struct{}{},
		waiters: map[string][]chan struct{}{},
		ttl:     ttl,
		max:     max,
	}
}

// install arms a pairing slot for the token pair (tokA, tokB). It returns false
// when a token is empty, duplicated, or already armed, or when the live-pair cap
// (armed + actively spliced) is reached — the caller answers the server "relay
// busy".
func (t *relayTable) install(tokA, tokB string, aC, bC []proto.Candidate) (*relaySlot, bool) {
	if tokA == "" || tokB == "" || tokA == tokB ||
		len(tokA) > proto.MaxDirectSNIToken || len(tokB) > proto.MaxDirectSNIToken {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.active)+t.activeSplices >= t.max {
		return nil, false
	}
	if _, ok := t.entries[tokA]; ok {
		return nil, false
	}
	if _, ok := t.entries[tokB]; ok {
		return nil, false
	}
	s := &relaySlot{tokenA: tokA, tokenB: tokB, peerACands: aC, peerBCands: bC, done: make(chan struct{})}
	t.active[s] = struct{}{}
	t.entries[tokA] = relayEntry{s, sideA}
	t.entries[tokB] = relayEntry{s, sideB}
	s.timer = time.AfterFunc(t.ttl, func() { t.expire(s) })
	for _, tok := range []string{tokA, tokB} {
		for _, ch := range t.waiters[tok] {
			close(ch)
		}
		delete(t.waiters, tok)
	}
	return s, true
}

// match returns the slot and side a leg carrying tok belongs to.
func (t *relayTable) match(tok string) (*relaySlot, relaySide, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[tok]
	if !ok {
		return nil, 0, false
	}
	return e.slot, e.side, true
}

// valid reports whether tok belongs to an armed slot (for a punch probe, which
// must not consume it before the splice leg uses it).
func (t *relayTable) valid(tok string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.entries[tok]
	return ok
}

// await reports whether tok belongs to an armed slot, or becomes one within
// grace (or until ctx is done). It uses an event-driven channel wakeup notified
// by install and caps concurrent waiters at maxRelayWaiters so unknown/spoofed
// SNIs cannot pin unbounded goroutines.
func (t *relayTable) await(ctx context.Context, tok string, grace time.Duration) bool {
	if tok == "" {
		return false
	}
	t.mu.Lock()
	if _, ok := t.entries[tok]; ok {
		t.mu.Unlock()
		return true
	}
	if grace <= 0 || t.waiterCount >= maxRelayWaiters {
		t.mu.Unlock()
		return false
	}
	ch := make(chan struct{})
	t.waiters[tok] = append(t.waiters[tok], ch)
	t.waiterCount++
	t.mu.Unlock()

	defer func() {
		t.mu.Lock()
		t.waiterCount--
		if ws := t.waiters[tok]; len(ws) > 0 {
			for i, w := range ws {
				if w == ch {
					copy(ws[i:], ws[i+1:])
					ws[len(ws)-1] = nil
					ws = ws[:len(ws)-1]
					break
				}
			}
			if len(ws) == 0 {
				delete(t.waiters, tok)
			} else {
				t.waiters[tok] = ws
			}
		}
		t.mu.Unlock()
	}()

	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return t.valid(tok)
	case <-done:
		return false
	}
}

// activeCount is the number of armed slots plus actively spliced pairs.
func (t *relayTable) activeCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.active) + t.activeSplices
}

// removeLocked detaches a slot: it leaves the table and its timer stops.
// It reports whether s was present in t.active.
func (t *relayTable) removeLocked(s *relaySlot) bool {
	if _, ok := t.active[s]; !ok {
		return false
	}
	delete(t.active, s)
	delete(t.entries, s.tokenA)
	delete(t.entries, s.tokenB)
	if s.timer != nil {
		s.timer.Stop()
	}
	return true
}

// complete resolves a slot whose two legs have paired: it removes the slot's
// tokens and stops its expiry timer while holding its capacity in activeSplices
// until the returned release function is called when the splice exits.
func (t *relayTable) complete(s *relaySlot) func() {
	t.mu.Lock()
	removed := t.removeLocked(s)
	if removed {
		t.activeSplices++
	}
	t.mu.Unlock()
	if !removed {
		return func() {}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			t.activeSplices--
			t.mu.Unlock()
		})
	}
}

// expire abandons a slot whose TTL elapsed before its partner arrived. It is
// the time.AfterFunc callback (its own goroutine), so it is written to be safe
// against a pairing that races the timer.
func (t *relayTable) expire(s *relaySlot) {
	s.mu.Lock()
	if s.started || s.expired {
		s.mu.Unlock()
		return
	}
	s.expired = true
	s.mu.Unlock()
	t.mu.Lock()
	t.removeLocked(s)
	t.mu.Unlock()
	s.closeDone()
}

// serveRelayLeg runs one dialed-in leg of a relayed pair on R: it rendezvouses
// with the partner leg and, once both are present, writes DirectAck2 to both and
// splices them. The first leg blocks until the pair resolves (splice done or TTL
// expiry); the second writes both acks and runs the splice. R never inspects the
// bytes, so the inner session stays end to end between the two peers.
func (d *directLink) serveRelayLeg(slot *relaySlot, side relaySide, st *quic.Stream, conn *quic.Conn, flags byte) {
	// Consume the leg-open marker: it is what put the stream on the wire (QUIC
	// sends nothing for an opened-but-unwritten stream), and it must not reach
	// the spliced session.
	_ = st.SetDeadline(time.Now().Add(d.prefaceTimeout))
	if err := proto.ReadRelayLegOpen(st); err != nil {
		_ = st.Close()
		return
	}
	_ = st.SetDeadline(time.Time{})
	leg := &relayLeg{c: &quicStreamConn{Stream: st, conn: conn}, conn: conn, flags: flags}
	partner, second, ok := slot.attach(side, leg)
	if !ok {
		_ = leg.c.Close()
		return
	}
	if !second {
		// First leg: it does not own closure. The splice (second leg) closes
		// both legs before it closes done; on a TTL expiry, closing here is
		// still safe (the leg is not part of any splice).
		select {
		case <-slot.done:
		case <-d.closed:
		}
		_ = leg.c.Close()
		return
	}
	// Second leg: the pair is complete and owns both legs now. Each ack
	// carries the OTHER leg's flags, so the target B (whichever leg it is)
	// learns how the caller will speak the inner stream — resume magic or a
	// diagnostic session — and routes it straight to the right handler, with
	// no timer and no sniff, at any RTT.
	release := d.relays.complete(slot)
	defer release()
	if err := proto.WriteDirectAck(leg.c, partner.flags); err != nil {
		_ = leg.c.Close()
		_ = partner.c.Close()
		slot.closeDone()
		return
	}
	if err := proto.WriteDirectAck(partner.c, leg.flags); err != nil {
		_ = leg.c.Close()
		_ = partner.c.Close()
		slot.closeDone()
		return
	}
	d.spliceRelay(leg, partner)
	slot.closeDone()
}

// spliceRelay copies bytes between the two legs in both directions until both
// end (EOF) or the pair is idle for relayIdle, then tears both down. Each
// direction is HALF-closed when it ends (a QUIC stream Close is a FIN, not a
// reset), so the peer reads the survivor's remaining bytes — the resume
// engine's CLOSE frame included — before its side finishes. A hard close the
// instant one direction ended would reset the survivor leg and make an ended
// session look like a dropped transport, sending a resume client into a
// reconnect loop. Closing either side ends both — R holds no session state
// across the copy.
func (d *directLink) spliceRelay(x, y *relayLeg) {
	xa, ya := newActivityConn(x.c), newActivityConn(y.c)
	idle := d.relayIdle
	if idle <= 0 {
		idle = relayIdleTimeout
	}
	tick := idle / 4
	if tick < 10*time.Millisecond {
		tick = 10 * time.Millisecond
	}
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-d.closed:
				return
			case <-t.C:
				if time.Since(xa.lastActive()) > idle || time.Since(ya.lastActive()) > idle {
					_ = x.c.Close()
					_ = y.c.Close()
					return
				}
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(ya, xa) // x → y
		_ = y.c.CloseWrite()   // FIN to y's peer, so it reads the last bytes
		close(done)
	}()
	_, _ = io.Copy(xa, ya) // y → x
	_ = x.c.CloseWrite()   // FIN to x's peer
	// Give the other direction a bounded window to finish (mirroring the
	// central relay's drain) before tearing both legs down.
	select {
	case <-done:
	case <-time.After(relayDrainTimeout):
	case <-d.closed:
	}
	_ = x.c.Close()
	_ = y.c.Close()
	close(stop)
}

// dialRelay runs the target node's side of a relayed pairing (B): it races R's
// candidates (host and srflx, so a co-located sandbox or VM reaches R over host
// routing even behind a symmetric NAT) with a rung-3 QUIC dial pinned to R's
// host key, presenting the pairing token and B's flags in the TLS handshake
// (no stream preface), and hands the winning leg to the inner SSH server after
// reading R's DirectAck (which carries the caller's flags) — so a relayed
// session inherits ET resume and setKeys revocation. A per-R session-ticket
// cache resumes a repeat pairing in 0-RTT; losing dials are cancelled and
// closed.
func (d *directLink) dialRelay(ctrl proto.RelayControl) {
	hostPub, err := parseEd25519HostKey(ctrl.RelayHostKey)
	if err != nil || ctrl.Token == "" {
		return
	}
	cands := usableCandidates(ctrl.RelayCands)
	if len(cands) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), relayDialTimeout)
	defer cancel()
	// Cancel in-flight candidate dials promptly when the node shuts down, not
	// only at relayDialTimeout: the watcher is stopped on normal return so no
	// goroutine outlives dialRelay.
	stopClosed := make(chan struct{})
	defer close(stopClosed)
	go func() {
		select {
		case <-d.closed:
			cancel()
		case <-stopClosed:
		}
	}()

	// Keep the leg alive across idle stretches of an interactive session: R's
	// listener uses the same idle/keepalive, so neither side drops a quiet
	// splice at the QUIC idle timeout.
	qconf := quicConfig()

	// B's leg is rung 3 (tunn-direct/3): the token and B's direct flags ride the
	// TLS handshake, so there is no WriteDirectHello. A per-R session-ticket
	// cache lets a repeat pairing resume in 0-RTT; only attempt DialEarly when
	// a ticket is already cached (matching the caller side).
	cache := d.relayTicketCache(hostPub)
	tlsx := directClientTLS3(hostPub, ctrl.Token, proto.DirectFlagDiag, cache)
	early := cache.hasTicket()

	// Spray the token at R's srflx candidates so R's NAT pinhole opens toward
	// this node; best effort and bounded, stopped as soon as a leg wins or
	// dialRelay returns.
	var stopSpray func()
	if srflx := filterSrflx(cands); len(srflx) > 0 {
		stopSpray = d.startSpray(ctrl.Token, srflx)
		defer stopSpray()
	}

	type winner struct {
		st    *quic.Stream
		conn  *quic.Conn
		flags byte
	}
	win := make(chan winner, 1)
	var once sync.Once
	for _, cand := range cands {
		go func(cand proto.Candidate) {
			addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(cand.Host, strconv.Itoa(cand.Port)))
			if err != nil {
				return
			}
			conn, err := d.dialRelayQUIC(ctx, addr, tlsx, qconf, early)
			if err != nil {
				return
			}
			// If another candidate wins and cancels ctx (or the node shuts
			// down) while this one is blocked opening the stream or reading
			// R's ack, close the connection the leg is actually running on so
			// a loser is not leaked for relayDialTimeout. pairRelayLeg arms
			// the abort per-connection and recovers quic.Err0RTTRejected both
			// on OpenStreamSync and during WriteRelayLegOpen/ReadDirectAck.
			st, conn, peerFlags, stopCancel, err := d.pairRelayLeg(ctx, conn, func(c *quic.Conn) func() bool {
				return context.AfterFunc(ctx, func() { _ = c.CloseWithError(0, "") })
			})
			if err != nil {
				stopCancel()
				if st != nil {
					_ = st.Close()
				}
				_ = conn.CloseWithError(0, "")
				return
			}
			_ = st.SetDeadline(time.Time{})
			won := false
			once.Do(func() {
				// Claim the win only if ctx was not cancelled at the same
				// instant: stopCancel() returns false when the AfterFunc
				// already fired and is closing conn, so never hand a closing
				// conn to the session handler.
				if !stopCancel() {
					return
				}
				won = true
				win <- winner{st: st, conn: conn, flags: peerFlags}
			})
			if !won {
				_ = st.Close()
				_ = conn.CloseWithError(0, "")
			}
		}(cand)
	}

	var w winner
	select {
	case w = <-win:
	case <-ctx.Done():
		return
	}
	cancel() // abort the losing dials (their AfterFunc closes each conn)
	if stopSpray != nil {
		stopSpray()
	}
	// The relay ack carried the caller's flags (R copies them from the caller's
	// leg), so route straight to the right handler without a sniff: a diagnostic
	// session to the diagnostic handler, a resumed session to the resume engine,
	// else the raw inner sshd.
	qc := &quicStreamConn{Stream: w.st, conn: w.conn}
	switch {
	case w.flags&proto.DirectFlagDiag != 0:
		d.srv.serveDiag(qc)
	case w.flags&proto.DirectFlagResume != 0:
		d.srv.serveResume(qc, d.srv.resume)
	default:
		d.srv.serveConn(qc)
	}
	_ = w.conn.CloseWithError(0, "")
}

// dialRelayQUIC opens one QUIC connection from B to R. When early is true (a
// session-ticket cache is attached) it uses DialEarly so a cached ticket
// resumes in 0-RTT; otherwise a plain 1-RTT dial.
func (d *directLink) dialRelayQUIC(ctx context.Context, addr net.Addr, tlsx *tls.Config, qconf *quic.Config, early bool) (*quic.Conn, error) {
	if early {
		return d.quicTr.DialEarly(ctx, addr, tlsx, qconf)
	}
	return d.quicTr.Dial(ctx, addr, tlsx, qconf)
}

// pairRelayLeg opens B's bidirectional stream on conn, writes the one-byte
// leg-open marker so R accepts the stream, and reads R's DirectAck carrying
// the caller's flags. When R rejects a 0-RTT attempt (a rotated/expired ticket)
// after OpenStreamSync already succeeded in the 0-RTT window, WriteRelayLegOpen
// or ReadDirectAck reports quic.Err0RTTRejected; pairRelayLeg falls back once
// to conn.NextConnection(ctx), re-arms the cancel-abort on the 1-RTT
// connection, opens a fresh stream, and replays the leg-open + ack exchange so
// B still attaches instead of stranding R's slot and the caller.
func (d *directLink) pairRelayLeg(ctx context.Context, conn *quic.Conn, arm func(*quic.Conn) func() bool) (*quic.Stream, *quic.Conn, byte, func() bool, error) {
	st, conn, stopCancel, err := d.openRelayLeg(ctx, conn, arm)
	if err != nil {
		return nil, conn, 0, stopCancel, err
	}
	exchange := func(s *quic.Stream) (byte, error) {
		_ = s.SetDeadline(time.Now().Add(relayDialTimeout))
		if err := proto.WriteRelayLegOpen(s); err != nil {
			return 0, err
		}
		return proto.ReadDirectAck(s)
	}
	peerFlags, err := exchange(st)
	if errors.Is(err, quic.Err0RTTRejected) {
		stopCancel()
		_ = st.Close()
		nc, nerr := conn.NextConnection(ctx)
		if nerr != nil {
			return nil, conn, 0, func() bool { return true }, nerr
		}
		conn = nc
		st, conn, stopCancel, err = d.openRelayLeg(ctx, conn, arm)
		if err != nil {
			return nil, conn, 0, stopCancel, err
		}
		peerFlags, err = exchange(st)
	}
	if err != nil {
		return st, conn, 0, stopCancel, err
	}
	return st, conn, peerFlags, stopCancel, nil
}

// openRelayLeg opens B's first bidirectional stream on a rung-3 peer-relay
// connection. A 0-RTT dial returns before the handshake settles; if R rejected
// the 0-RTT data (quic.Err0RTTRejected, a rotated/expired ticket) it falls back
// to the connection's 1-RTT side via quic.Conn.NextConnection and opens the
// stream there, so a stale ticket costs one extra RTT and never a failed
// pairing.
//
// arm registers the cancel-abort for the connection the leg will actually use:
// it is called with the pre-0-RTT conn before the first open, and with the
// NextConnection fallback conn before the retry, and returns the stop function
// for that connection (a nil arm disables the abort). openRelayLeg returns the
// live stop function so the caller stops the arm that is in use: because the
// abort is armed against the conn the leg runs on, a cancellation closes the
// fallback conn, never the pre-fallback conn the leg has left behind.
func (d *directLink) openRelayLeg(ctx context.Context, conn *quic.Conn, arm func(*quic.Conn) func() bool) (*quic.Stream, *quic.Conn, func() bool, error) {
	noop := func() bool { return true }
	if arm == nil {
		arm = func(*quic.Conn) func() bool { return noop }
	}
	open := func(c *quic.Conn) (*quic.Stream, error) {
		sctx, cancel := context.WithTimeout(ctx, d.prefaceTimeout)
		defer cancel()
		return c.OpenStreamSync(sctx)
	}
	stop := arm(conn)
	st, err := open(conn)
	if errors.Is(err, quic.Err0RTTRejected) {
		// The pre-0-RTT conn is superseded by the fallback: unregister its
		// abort so a cancellation closes the conn the leg moves to.
		stop()
		nc, nerr := conn.NextConnection(ctx)
		if nerr != nil {
			return nil, conn, noop, nerr
		}
		conn = nc
		stop = arm(conn)
		st, err = open(conn)
	}
	if err != nil {
		return nil, conn, stop, err
	}
	return st, conn, stop, nil
}

// relaySessionCache is a tls.ClientSessionCache bound to one relay R: it keeps
// a single ClientSessionState and ignores the session key. The stdlib derives
// that key from the ServerName, which carries a fresh one-time token every
// pairing, so a stock keyed cache would never resume; binding the cache to R
// (one per host key, see relayTicketCache) lets a repeat peer-relay leg resume
// in 0-RTT. Put(nil) is ignored so a racing losing candidate cannot wipe the
// ticket.
type relaySessionCache struct {
	mu sync.Mutex
	cs *tls.ClientSessionState
}

func (c *relaySessionCache) hasTicket() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cs != nil
}

func (c *relaySessionCache) Get(string) (*tls.ClientSessionState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cs, c.cs != nil
}

func (c *relaySessionCache) Put(_ string, cs *tls.ClientSessionState) {
	if cs == nil {
		return
	}
	c.mu.Lock()
	c.cs = cs
	c.mu.Unlock()
}
