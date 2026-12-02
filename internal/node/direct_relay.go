package node

import (
	"context"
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
	// relayMaxPairs bounds concurrently armed (and active) relayed pairs, so a
	// busy or hostile room cannot make a node splice unbounded streams.
	relayMaxPairs = 32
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
// side, bounded by max live pairs. A slot leaves the table when it pairs (its
// splice owns the legs) or when its TTL timer fires.
type relayTable struct {
	mu      sync.Mutex
	entries map[string]relayEntry
	active  map[*relaySlot]struct{}
	ttl     time.Duration
	max     int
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
		ttl:     ttl,
		max:     max,
	}
}

// install arms a pairing slot for the token pair (tokA, tokB). It returns false
// when a token is empty, duplicated, or already armed, or when the live-pair cap
// is reached — the caller answers the server "relay busy".
func (t *relayTable) install(tokA, tokB string, aC, bC []proto.Candidate) (*relaySlot, bool) {
	if tokA == "" || tokB == "" || tokA == tokB ||
		len(tokA) > proto.MaxDirectToken || len(tokB) > proto.MaxDirectToken {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.active) >= t.max {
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

// activeCount is the number of armed slots (a test aid).
func (t *relayTable) activeCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.active)
}

// removeLocked detaches a slot: it leaves the table and its timer stops.
func (t *relayTable) removeLocked(s *relaySlot) {
	if _, ok := t.active[s]; !ok {
		return
	}
	delete(t.active, s)
	delete(t.entries, s.tokenA)
	delete(t.entries, s.tokenB)
	if s.timer != nil {
		s.timer.Stop()
	}
}

// complete resolves a slot whose two legs have paired: it leaves the table and
// stops its expiry timer, so the splice owns both legs from here.
func (t *relayTable) complete(s *relaySlot) {
	t.mu.Lock()
	t.removeLocked(s)
	t.mu.Unlock()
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
	d.relays.complete(slot)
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
// routing even behind a symmetric NAT) with a QUIC dial pinned to R's host key,
// presents the pairing token, and hands the first leg that completes the preface
// to the inner SSH server — so a relayed session inherits ET resume and setKeys
// revocation. Losing dials are cancelled and closed.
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

	// Spray the token at R's srflx candidates so R's NAT pinhole opens toward
	// this node; best effort and bounded.
	if srflx := filterSrflx(cands); len(srflx) > 0 {
		d.startSpray(ctrl.Token, srflx)
	}

	type winner struct {
		c     *quicStreamConn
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
			conn, err := d.quicTr.Dial(ctx, addr, directClientTLS(hostPub), qconf)
			if err != nil {
				return
			}
			// If another candidate wins and cancels ctx (or the node shuts
			// down) while this one is blocked in the preface
			// (OpenStreamSync / WriteDirectHello / ReadDirectAck), close conn
			// immediately so a loser is not leaked for relayDialTimeout.
			stopCancel := context.AfterFunc(ctx, func() { _ = conn.CloseWithError(0, "") })
			st, err := conn.OpenStreamSync(ctx)
			if err != nil {
				stopCancel()
				_ = conn.CloseWithError(0, "")
				return
			}
			_ = st.SetDeadline(time.Now().Add(relayDialTimeout))
			// B declares to R that it serves the diagnostic protocol (its own
			// hello flags are copied into A's ack by R, so the caller learns
			// the path supports diagnostics); it requests nothing itself, and
			// learns the caller's intent from R's ack.
			if err := proto.WriteDirectHello(st, ctrl.Token, proto.DirectFlagDiag); err != nil {
				stopCancel()
				_ = conn.CloseWithError(0, "")
				return
			}
			peerFlags, err := proto.ReadDirectAck(st)
			if err != nil {
				stopCancel()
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
				win <- winner{c: &quicStreamConn{Stream: st, conn: conn}, conn: conn, flags: peerFlags}
			})
			if !won {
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
	// The relay ack carried the caller's flags (R copies them from the
	// caller's leg), so route straight to the right handler without a sniff: a
	// diagnostic session to the diagnostic handler, a resumed session to the
	// resume engine, else the raw inner sshd.
	switch {
	case w.flags&proto.DirectFlagDiag != 0:
		d.srv.serveDiag(w.c)
	case w.flags&proto.DirectFlagResume != 0:
		d.srv.serveResume(w.c, d.srv.resume)
	default:
		d.srv.serveConn(w.c)
	}
	_ = w.conn.CloseWithError(0, "")
}
