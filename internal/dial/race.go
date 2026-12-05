package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
)

// race dials the candidates in parallel and, after each stage's window with no
// winner, escalates: LAN head start → WAN punch window → in-room peer-relay
// window → relay fallback. The first path to become ready wins and every other
// attempt is closed.
func (r *runner) race(ctx context.Context, p peer) (*winner, error) {
	return r.raceMode(ctx, p, true, true)
}

// raceMode is race with an explicit policy: allowRelay false omits the central
// relay fallback (the background upgrade races only direct and peer-relay
// paths, since the session already rides the relay) and lets the caller's
// bounded context end the race instead of a relay-start signal; allowPeerRelay
// false omits the peer-relay stage too, so an upgrade from an existing
// peer relay races only direct paths.
func (r *runner) raceMode(ctx context.Context, p peer, allowRelay, allowPeerRelay bool) (*winner, error) {
	ctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()
	ch := make(chan *winner, 8)
	// Clear the relay fallback's error from any previous race, so this race's
	// "no path" report only ever reflects its own relay attempt.
	r.recordRelayErr(nil)

	// Snapshot the per-race material once, so a reconnect's later mutation of
	// r.token / r.tlsx cannot race a probe goroutine still winding down from
	// this race.
	token := r.token
	tlsx := r.tlsx

	lan := candidatesOfType(p.cands, "host")
	// Whether any LAN candidate is one the caller can actually reach on its own
	// link (same subnet, or loopback for a same-host node). A node on another
	// network still advertises its private host interfaces, so `lan` is almost
	// always non-empty; only a local match justifies the head start below.
	lanLocal := hasLocalLan(netiface.List(), lan)
	for _, c := range orderCandidates(lan) {
		r.launchProbe(ctx, c, "direct", ch, token, tlsx)
	}

	// The caller's own candidates for the peer-relay signaling, snapshotted on
	// the race's goroutine before any attempt starts, so the stage-3 goroutine
	// never reads runner state a later reconnect might mutate. Computed only
	// when the stage can run; a direct win never touches the relay for it.
	var prCands []proto.Candidate
	peerRelay := allowPeerRelay && r.peerRelayEnabled()
	wan := candidatesOfType(p.cands, "srflx")
	wanUsable := p.wan && len(wan) > 0
	if peerRelay {
		prCands = r.callerCandidates(r.srflx)
	}

	// Fire the peer-relay signaling NOW, before the LAN head start and the WAN
	// window, so its round trip overlaps them instead of adding to the path's
	// critical time: when the direct stages lose, the signaling answer is
	// already in hand (PRD #351 P3). The response channel is buffered so the
	// signaling goroutine never blocks even if the race ends first.
	var prCh chan peerRelayResp
	if peerRelay {
		prCh = make(chan peerRelayResp, 1)
		go r.signalPeerRelay(ctx, prCh, prCands)
	}

	go func() {
		// Give the LAN candidates a head start only when one of them is on the
		// caller's own link (see lanLocal). The probes were launched above
		// either way, so a routed VLAN/VPN candidate can still win the race;
		// waiting on a private address we cannot reach would just tax every
		// remote dial before WAN punching / the relay can begin.
		if lanLocal {
			if !sleepCtx(ctx, r.headStart()) {
				return
			}
			if r.chosen.Load() != nil {
				return
			}
		}
		if wanUsable {
			r.launchSpray(ctx, wan, token, r.wanWindow())
			for _, c := range orderCandidates(wan) {
				r.launchProbe(ctx, c, "direct-wan", ch, token, tlsx)
			}
			if !sleepCtx(ctx, r.wanWindow()) {
				return
			}
			if r.chosen.Load() != nil {
				return
			}
		}
		if peerRelay {
			// The signaling was fired above; hold the stage open for the rest
			// of the window so a peer relay gets its chance before the central
			// relay starts.
			r.peerRelayStage(ctx, prCh, ch)
			if r.chosen.Load() != nil {
				return
			}
		}
		if allowRelay {
			r.startRelay(ctx, ch)
		}
	}()

	select {
	case w := <-ch:
		r.chosen.Store(w)
		if allowRelay {
			r.reportRoute(w)
		}
		r.abortLosers(w)
		return w, nil
	case <-r.count.done:
		// A winner may have claimed at the same instant every attempt
		// finished; prefer it over reporting no path.
		select {
		case w := <-ch:
			r.chosen.Store(w)
			if allowRelay {
				r.reportRoute(w)
			}
			r.abortLosers(w)
			return w, nil
		default:
		}
		r.abortLosers(nil)
		// Surface the relay's own message (an unknown/offline/denied target)
		// when it has one, instead of hiding it behind the generic line.
		if rerr := r.relayFailure(); rerr != nil {
			return nil, rerr
		}
		return nil, fmt.Errorf("tunn.sh: no path to %s (no candidate answered and the relay failed)", r.cfg.Target)
	case <-ctx.Done():
		r.abortLosers(nil)
		return nil, ctx.Err()
	}
}

func (r *runner) headStart() time.Duration {
	if r.cfg.HeadStart > 0 {
		return r.cfg.HeadStart
	}
	return DefaultHeadStart
}

// reportRoute hands a chosen path to Config.OnRoute. It is called for the
// initial race and a resume reattach (both race with allowRelay set), and by
// the upgrade loop once a background swap lands. The background upgrade probe
// races with allowRelay=false and is deliberately not reported here: its winner
// is only a candidate until SwapTransport succeeds, so surfacing it would show
// a route the session is not actually riding yet.
func (r *runner) reportRoute(w *winner) {
	r.setRouteKind(w.kind)
	if r.cfg.OnRoute == nil || w.rttPending {
		return
	}
	r.cfg.OnRoute(Route{Kind: w.kind, RTT: w.rtt})
}

func (r *runner) setRouteKind(kind string) {
	r.routeMu.Lock()
	r.routeKind = kind
	r.routeMu.Unlock()
}

func (r *runner) currentRouteKind() string {
	r.routeMu.Lock()
	kind := r.routeKind
	r.routeMu.Unlock()
	return kind
}

// reportLiveRTT forwards a fresh end-to-end RTT sample from the resume engine
// (OPEN/OK, reconnect REATTACH/CHALLENGE, or keepalive PING/PONG) through
// Config.OnRoute alongside the live session's current route kind.
func (r *runner) reportLiveRTT(d time.Duration) {
	if r.cfg.OnRoute == nil || d <= 0 {
		return
	}
	kind := r.currentRouteKind()
	if kind == "" {
		return
	}
	r.cfg.OnRoute(Route{Kind: kind, RTT: d})
}

func (r *runner) wanWindow() time.Duration {
	if r.cfg.WanWindow > 0 {
		return r.cfg.WanWindow
	}
	return DefaultWanWindow
}

func (r *runner) peerRelayWindow() time.Duration {
	if r.cfg.PeerRelayWindow > 0 {
		return r.cfg.PeerRelayWindow
	}
	return DefaultPeerRelayWindow
}

// peerRelayEnabled reports whether the in-room peer-relay stage runs: it needs
// a direct UDP path (r.tr) and is off when TUNN_PEER_RELAY=false.
func (r *runner) peerRelayEnabled() bool {
	return env.Bool("TUNN_PEER_RELAY", true) && r.tr != nil
}

// peerRelayResp is the in-room relay signaling result, delivered on a buffered
// channel so the signaling goroutine never blocks when the stage has already
// moved on to the central relay.
type peerRelayResp struct {
	resp proto.RelayResp
	err  error
}

// signalPeerRelay runs the in-room peer-relay signaling over the transport and
// delivers the answer on out. It offers the caller's own candidates so the
// server can rank relays by proximity and R can spray its probes back.
func (r *runner) signalPeerRelay(ctx context.Context, out chan<- peerRelayResp, cands []proto.Candidate) {
	req := proto.RelayReq{Version: 1, Candidates: cands}
	resp, err := r.transport.Relay(ctx, req)
	out <- peerRelayResp{resp: resp, err: err}
}

// peerRelayStage runs the in-room peer-relay stage: it waits for the signaling
// answer (fired in parallel with the LAN/WAN stages), dials the top relays it
// named, and holds the stage open for the rest of the window so a peer relay
// gets its chance before the central relay starts. A room with no eligible
// relay — an error, !OK, or no offers — returns at once, so the caller falls
// straight back to the central relay with no extra wait.
func (r *runner) peerRelayStage(ctx context.Context, prCh <-chan peerRelayResp, ch chan<- *winner) {
	offers, deadline, ok := r.resolvePeerRelay(ctx, prCh)
	if !ok {
		return
	}
	r.dialPeerRelays(ctx, offers, ch)
	r.holdPeerRelay(ctx, deadline)
}

// resolvePeerRelay waits (bounded by peerRelayWindow) for the in-room peer-relay
// signaling answer and reports the offers to dial. ok=false means the room
// offers no relay — an error, !OK, or no offers — or the answer did not arrive
// in the window, so the caller falls back to the central relay at once.
// deadline is when the peer relay's hold ends (the window measured from this
// call), so a caller that launches other tracks between the answer and the dial
// still holds the peer relay for the same total budget.
func (r *runner) resolvePeerRelay(ctx context.Context, prCh <-chan peerRelayResp) (offers []proto.RelayOffer, deadline time.Time, ok bool) {
	deadline = time.Now().Add(r.peerRelayWindow())
	timer := time.NewTimer(r.peerRelayWindow())
	defer timer.Stop()
	select {
	case pr := <-prCh:
		if pr.err != nil || !pr.resp.OK || len(pr.resp.Relays) == 0 {
			if pr.err != nil {
				r.dbg("peer-relay: signaling: %v (using the relay)", pr.err)
			} else {
				r.dbg("peer-relay: no relay offered (using the relay)")
			}
			return nil, deadline, false
		}
		offers = pr.resp.Relays
		if len(offers) > maxPeerRelays {
			offers = offers[:maxPeerRelays]
		}
		return offers, deadline, true
	case <-timer.C:
		r.dbg("peer-relay: no signaling answer within %s (using the relay)", r.peerRelayWindow())
		return nil, deadline, false
	case <-ctx.Done():
		return nil, deadline, false
	}
}

// dialPeerRelays dials every offered in-room relay in parallel (each on its own
// leg), so the first one to answer wins the race.
func (r *runner) dialPeerRelays(ctx context.Context, offers []proto.RelayOffer, ch chan<- *winner) {
	for _, off := range offers {
		r.launchPeerRelay(ctx, off, ch)
	}
}

// holdPeerRelay keeps the peer-relay stage open until deadline (its window),
// giving the relays the rest of the window to answer before the central relay
// starts, so a working peer relay keeps the relay data-plane empty.
func (r *runner) holdPeerRelay(ctx context.Context, deadline time.Time) {
	wait := time.Until(deadline)
	if wait <= 0 {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// launchPeerRelay dials one in-room relay R in parallel: it sprays punch probes
// at R's srflx candidates (so R's NAT opens toward the caller) and dials R's
// candidates over rung-3 QUIC pinned to R's host key, presenting the one-time
// token and the caller's flags in the TLS handshake (no stream preface, 0-RTT
// when a cached ticket exists). The first candidate whose leg pairs (R answers
// the DirectAck) wins. A host candidate is bounded by lanDialTimeout, and a
// blind srflx dial that cannot plausibly land is skipped (see
// peerRelayTargetTimeout) so an unreachable relay fails fast.
func (r *runner) launchPeerRelay(ctx context.Context, off proto.RelayOffer, ch chan<- *winner) {
	pub, err := parseHostKey(off.HostKey)
	if err != nil || off.Token == "" {
		r.dbg("peer-relay %s: bad offer: %v", off.Name, err)
		return
	}
	r.dbg("peer-relay: dialing %s (%d candidate(s))", off.Name, len(off.Candidates))
	cache := r.ticketCacheFor(pub)
	tlsx := pinTLSDirectCached(pub, off.Token, r.directFlags(), cache)
	// Only attempt 0-RTT when a cached ticket actually exists: DialEarly with an
	// empty cache still returns before the handshake completes, so a cold leg
	// would report an unsettled latency sample and pay an extra RTT recovering
	// the un-resumable stream. A warm leg resumes in 0-RTT.
	allow0RTT := cache.hasTicket()
	r.launchSpray(ctx, candidatesOfType(off.Candidates, "srflx"), off.Token, r.peerRelayWindow())
	for _, c := range orderCandidates(off.Candidates) {
		timeout, ok := peerRelayTargetTimeout(r.srflx, off.Candidates, c)
		if !ok {
			r.dbg("peer-relay %s: skipping unreachable %s candidate %s", off.Name, c.Type, c.Host)
			continue
		}
		r.launchProbeOpts(ctx, c, "peer-relay", ch, off.Token, tlsx, timeout, allow0RTT)
	}
}

// peerRelayTargetTimeout bounds one peer-relay (R) candidate dial and reports
// whether it is worth attempting at all. A host candidate uses the short LAN
// timeout: a same-LAN R answers in milliseconds, so waiting the full 4s WAN
// timeout per candidate only stalls the route. A blind srflx dial is skipped
// (ok=false) when it cannot plausibly land: the caller has no srflx of its own,
// is not on R's subnet, and R advertises no public IP (its host IP is not one of
// its srflx IPs) — an unreachable cone-NAT relay then fails fast instead of
// stalling ~4.4s. Everything else keeps the standard candidate timeout.
func peerRelayTargetTimeout(callerSrflx *proto.Candidate, offerCands []proto.Candidate, c proto.Candidate) (time.Duration, bool) {
	switch c.Type {
	case "host":
		return lanDialTimeout, true
	case "srflx":
		if callerSrflx == nil && !isLocalCandidate(netiface.List(), c) && !relayHasPublicIP(offerCands) {
			return 0, false
		}
	}
	return candidateDialTimeout, true
}

// relayHasPublicIP reports whether R advertises a public mapping: a srflx
// candidate whose IP also appears as one of R's host candidates, so R sits on a
// public address rather than behind a NAT and a blind srflx dial toward it can
// still land.
func relayHasPublicIP(cands []proto.Candidate) bool {
	hosts := map[string]bool{}
	for _, h := range cands {
		if h.Type == "host" {
			hosts[h.Host] = true
		}
	}
	for _, s := range cands {
		if s.Type == "srflx" && hosts[s.Host] {
			return true
		}
	}
	return false
}

func (r *runner) launchProbe(ctx context.Context, c proto.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config) {
	r.launchProbeOpts(ctx, c, kind, ch, token, tlsx, candidateDialTimeout, false)
}

// launchProbeOpts is launchProbe with an explicit per-candidate dial timeout and
// 0-RTT policy. A peer-relay host candidate uses lanDialTimeout (a same-LAN R
// answers in milliseconds); a peer-relay leg may use allow0RTT so a cached
// session ticket resumes.
func (r *runner) launchProbeOpts(ctx context.Context, c proto.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config, timeout time.Duration, allow0RTT bool) {
	actx, acancel := context.WithTimeout(ctx, timeout)
	a := r.register(acancel)
	r.count.launch()
	go r.probeQUIC(actx, a, c, kind, ch, token, tlsx, allow0RTT)
}

// dialQUIC opens a QUIC connection to one candidate, using the runner's
// transport unless a test injected dialFn. When allow0RTT is true AND tlsx
// carries a client session cache (see pinTLSDirectCached) it uses DialEarly,
// so a cached ticket resumes in 0-RTT. Unverified candidates (e.g. LAN host
// addresses raced in r.race) pass allow0RTT=false: DialEarly returns before
// any packet arrives from the peer, so a blackhole IP would otherwise falsely
// "win" the race and cancel working WAN/relay legs. Plain Dial still mints and
// saves the session ticket via ClientSessionCache when the handshake succeeds.
func (r *runner) dialQUIC(ctx context.Context, addr net.Addr, tlsx *tls.Config, qc *quic.Config, allow0RTT bool) (*quic.Conn, error) {
	if r.dialFn != nil {
		return r.dialFn(ctx, addr, tlsx, qc)
	}
	if allow0RTT && tlsx.ClientSessionCache != nil {
		return r.tr.DialEarly(ctx, addr, tlsx, qc)
	}
	return r.tr.Dial(ctx, addr, tlsx, qc)
}

// probeQUIC opens a QUIC connection to one candidate, pins the node's host key,
// exchanges the rung-2 preface (which carries the punch token), and offers the
// stream as a winner.
func (r *runner) probeQUIC(ctx context.Context, a *attempt, c proto.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config, allow0RTT bool) {
	defer r.count.finish()
	w, err := r.dialWinner(ctx, c, kind, token, tlsx, func(qc *quic.Conn) { a.quic.Store(qc) }, allow0RTT)
	if err != nil {
		r.dbg("probe %s: %v", c.Host, err)
		return
	}
	if r.chosen.Load() != nil {
		_ = w.rw.Close()
		return
	}
	r.mu.Lock()
	if r.aborted || !r.chosen.CompareAndSwap(nil, w) {
		r.mu.Unlock()
		_ = w.rw.Close()
		return
	}
	a.w.Store(w)
	r.mu.Unlock()
	ch <- w
}

// dialWinner dials one candidate over QUIC, pins the node's host key, exchanges
// the direct-link preface, and returns the ready winner. On a rung-3 leg the
// handshake IS the connect (the token and flags ride the TLS ClientHello), so its
// duration is the path's direct RTT sample; on rung 2 the preface round trip is.
// onConn, when non-nil, receives the raw QUIC connection as soon as the handshake
// completes, so a caller racing many candidates can tear down a loser still
// blocked in the preface. Callers own the returned winner and must close it on a
// loss.
func (r *runner) dialWinner(ctx context.Context, c proto.Candidate, kind, token string, tlsx *tls.Config, onConn func(*quic.Conn), allow0RTT bool) (*winner, error) {
	if r.tr == nil || tlsx == nil {
		return nil, errors.New("no transport")
	}
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return nil, err
	}
	// dialStart marks the start of the QUIC handshake. On a rung-3 direct leg
	// the handshake IS the connect — the token and flags ride it — so its
	// duration is the path's direct RTT sample (≈1 RTT), directly comparable to
	// the live relay's 1-RTT resume PING/PONG.
	dialStart := time.Now()
	qconn, err := r.dialQUIC(ctx, addr, tlsx, quicConfig(), allow0RTT)
	if err != nil {
		return nil, err
	}
	if onConn != nil {
		onConn(qconn)
	}
	if directRung3(qconn, tlsx) {
		// Rung 3: the node already authenticated the token during the TLS
		// handshake, so there is no preface to write. Open the stream (local,
		// 0-RTT) and return it; rtt is the bare handshake.
		rtt := time.Since(dialStart)
		qconn, pipe, err := openDirectRung3(ctx, qconn, allow0RTT && tlsx.ClientSessionCache != nil)
		if err != nil {
			_ = qconn.CloseWithError(0, "")
			return nil, err
		}
		if kind == "peer-relay" {
			// A rung-3 peer-relay leg: write the one-byte leg-open marker so R
			// accepts the stream (QUIC sends nothing for an opened-but-unwritten
			// stream), then read the partner's DirectAck, which R writes once
			// both legs attach to the pairing slot. Reading the ack proves the
			// pairing end-to-end and clears it off the session stream, but its
			// timing is NOT an end-to-end RTT sample: when the target attached
			// to R first, DirectAck only traverses caller ↔ R and omits the
			// R ↔ target hop completely. Leave rtt at 0 so neither the UI nor
			// upgrade selection mistakes caller ↔ R latency for end-to-end RTT;
			// the resume engine measures true end-to-end RTT on OPEN/OK,
			// REATTACH/CHALLENGE, and keepalive PING/PONG.
			_ = pipe.SetDeadline(time.Now().Add(prefaceTimeout))
			if err := proto.WriteRelayLegOpen(pipe); err != nil {
				_ = pipe.Close()
				return nil, err
			}
			if _, err := proto.ReadDirectAck(pipe); err != nil {
				_ = pipe.Close()
				return nil, err
			}
			_ = pipe.SetDeadline(time.Time{})
			return &winner{kind: kind, rw: pipe}, nil
		}
		w := &winner{kind: kind, rw: pipe, rtt: rtt}
		if !qconn.ConnectionState().TLS.HandshakeComplete {
			// A 0-RTT dial returns as soon as early data can be sent, so elapsed
			// time is not a latency sample. The connect is already done — the
			// caller's first byte went out in 0-RTT — so report the route's real
			// RTT once the handshake settles instead of an instantaneous 0.
			w.rttPending = true
			w.handshakeDone = qconn.HandshakeComplete()
			if pipe.early != nil {
				w.earlySettled = pipe.early.settledCh()
			}
			go func() {
				tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rttReportTimeout)
				defer cancel()
				select {
				case <-qconn.HandshakeComplete():
					r.reportRoute(&winner{kind: kind, rtt: time.Since(dialStart)})
				case <-tctx.Done():
				}
			}()
		}
		return w, nil
	}
	sctx, cancel := context.WithTimeout(ctx, prefaceTimeout)
	st, err := qconn.OpenStreamSync(sctx)
	cancel()
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	_ = st.SetDeadline(time.Now().Add(prefaceTimeout))
	// Time only the preface exchange, not the handshake before it. On a direct
	// or direct-wan candidate this is an exact 1-RTT end-to-end sample on the
	// already-established QUIC connection (WriteDirectHello → ReadDirectAck);
	// on a peer-relay leg it waits out R's rendezvous with B, so it measures
	// the true caller → B path once B is waiting, and at worst over-counts a
	// not-yet-arrived B's signaling rather than adding a spurious handshake
	// RTT. Either way it is comparable to the relay's 1-RTT resume PING/PONG.
	start := time.Now()
	if err := proto.WriteDirectHello(st, token, r.directFlags()); err != nil {
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	if _, err := proto.ReadDirectAck(st); err != nil {
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	_ = st.SetDeadline(time.Time{})
	var rtt time.Duration
	if kind != "peer-relay" {
		rtt = time.Since(start)
	}
	return &winner{kind: kind, rw: &quicPipe{st: st, conn: qconn}, rtt: rtt}, nil
}

// directRung3 reports whether a freshly dialed QUIC connection must be served
// as tunn-direct/3 (no stream preface). A 0-RTT dial returns the connection as
// soon as early data can be sent, BEFORE the ALPN is negotiated, so
// NegotiatedProtocol is still empty on it; a cached session ticket exists only
// because a previous tunn-direct/3 handshake minted it, so an early connection
// carrying the token SNI is rung 3. A connection whose handshake is already
// complete is decided from the negotiated ALPN.
func directRung3(qconn *quic.Conn, tlsx *tls.Config) bool {
	st := qconn.ConnectionState()
	if st.TLS.NegotiatedProtocol == proto.DirectALPN3 {
		return true
	}
	return !st.TLS.HandshakeComplete && tlsx.ServerName != ""
}

// openDirectRung3 opens the caller's first stream on a rung-3 direct
// connection. When the dial attempted 0-RTT and the node rejected it before the
// stream opened (quic.Err0RTTRejected), it falls back to the connection's 1-RTT
// side via quic.Conn.NextConnection — the same *Conn, handshake now complete —
// and opens the stream there, so a node that rotated its ticket key costs one
// extra RTT and never a failed dial. early reports whether the returned pipe
// must keep recovering rejections while it runs (a 0-RTT attempt that opened
// its stream before the rejection was known); see earlylink.go.
func openDirectRung3(ctx context.Context, qconn *quic.Conn, early bool) (*quic.Conn, *quicPipe, error) {
	open := func(c *quic.Conn) (*quic.Stream, error) {
		sctx, cancel := context.WithTimeout(ctx, prefaceTimeout)
		defer cancel()
		return c.OpenStreamSync(sctx)
	}
	st, err := open(qconn)
	if errors.Is(err, quic.Err0RTTRejected) {
		nc, nerr := qconn.NextConnection(ctx)
		if nerr != nil {
			return qconn, nil, nerr
		}
		qconn = nc
		st, err = open(qconn)
	}
	if err != nil {
		return qconn, nil, err
	}
	pipe := &quicPipe{st: st, conn: qconn}
	if early {
		pipe.early = newEarlyLink(st, qconn)
	}
	return qconn, pipe, nil
}

// dialTicketWinner opens a warm (ticket-only) direct link to one candidate: a
// 0-RTT dial that resumes the cached TLS session. It fails — never falling back
// to 1-RTT — when the node rejects the 0-RTT data (a stale or rotated ticket) or
// the handshake did not resume, so a warm miss falls through to the cold start
// instead of handing run() a dead stream.
//
// The handshake is allowed to settle before the stream is opened: a DialEarly
// connection is returned as soon as early data *can* be sent — before the
// handshake completes — and opening a stream then races quic-go's stream map
// against the transport parameters it is still processing. Waiting for
// HandshakeComplete keeps a warm LAN connect at one LAN RTT while removing that
// race, and gives the DidResume check below a settled state to read.
func (r *runner) dialTicketWinner(ctx context.Context, c proto.Candidate, tlsx *tls.Config, allow0RTT bool) (*winner, error) {
	if r.tr == nil || tlsx == nil {
		return nil, errors.New("no transport")
	}
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return nil, err
	}
	dialStart := time.Now()
	qconn, err := r.dialQUIC(ctx, addr, tlsx, quicConfig(), allow0RTT)
	if err != nil {
		return nil, err
	}
	select {
	case <-qconn.HandshakeComplete():
	case <-ctx.Done():
		_ = qconn.CloseWithError(0, "")
		return nil, ctx.Err()
	}
	if !qconn.ConnectionState().TLS.DidResume {
		_ = qconn.CloseWithError(0, "")
		return nil, errors.New("warm: session did not resume")
	}
	sctx, cancel := context.WithTimeout(ctx, prefaceTimeout)
	st, err := qconn.OpenStreamSync(sctx)
	cancel()
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	_ = st.SetDeadline(time.Time{})
	return &winner{kind: "direct", rw: &quicPipe{st: st, conn: qconn}, rtt: time.Since(dialStart)}, nil
}

// ticketDirectRace dials the given host candidates with a ticket-only SNI (no
// punch token) and allow0RTT, resuming a cached TLS session in 0-RTT. It returns
// the first winner, closing the losers, or nil when every candidate fails. It is
// the warm LAN start for `tunn dial`: a hit beats the relay punch entirely, and
// a miss (no ticket, rotated key, old node, moved port) returns nil so the caller
// falls through to the cold start. It is isolated from the runner's main race
// state because it may complete before run() decides whether to race at all.
func (r *runner) ticketDirectRace(ctx context.Context, cands []proto.Candidate, tlsx *tls.Config) *winner {
	if len(cands) == 0 {
		return nil
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan *winner, len(cands))
	allow0RTT := !r.no0RTT.Load()
	for _, c := range cands {
		go func(c proto.Candidate) {
			w, err := r.dialTicketWinner(rctx, c, tlsx, allow0RTT)
			if err != nil {
				ch <- nil
				return
			}
			ch <- w
		}(c)
	}
	var first *winner
	for i := 0; i < len(cands); i++ {
		w := <-ch
		if w == nil {
			continue
		}
		if first == nil {
			first = w
			cancel() // stop the remaining candidates once one wins
			continue
		}
		_ = w.rw.Close()
	}
	return first
}

// earlyDirectRace races the cached candidates for one punch token, gated on
// seen (the node's direct PunchPing, proof both pinholes are open) so the dial
// starts with no QUIC Initial PTO loss. Only the candidate matching the
// PunchPing's source address (or that source address itself when the cached
// port drifted) is eligible for 0-RTT DialEarly: DialEarly returns before any
// peer packet arrives, so enabling it on unverified candidates (such as a
// remote node's unreachable private LAN IPs) would let a blackhole false-win
// and cancel the live WAN dial. Unverified candidates still race in 1-RTT.
// It returns the first winner, closing the losers; losers and losing
// candidates are torn down on return. It is isolated from the runner's main
// race state (chosen/attempts/count) because it may complete before run()
// decides whether to race at all.
func (r *runner) earlyDirectRace(ctx context.Context, cands []proto.Candidate, pub ed25519.PublicKey, tok string, seen <-chan net.Addr) *winner {
	return r.earlyDirectRaceFlags(ctx, cands, pub, tok, r.directFlags(), seen)
}

func (r *runner) earlyDirectRaceFlags(ctx context.Context, cands []proto.Candidate, pub ed25519.PublicKey, tok string, flags byte, seen <-chan net.Addr) *winner {
	var from net.Addr
	select {
	case from = <-seen:
	case <-ctx.Done():
		return nil
	}
	allow0RTT := !r.no0RTT.Load()
	targets := earlyDirectTargets(cands, from, allow0RTT)
	if len(targets) == 0 {
		return nil
	}
	r.dbg("early punch from %v -> %d target(s) (0rtt=%v)", from, len(targets), allow0RTT)
	tlsx := r.directTLS(pub, tok, flags)
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan *winner, len(targets))
	for _, tg := range targets {
		go func(tg earlyTarget) {
			w, err := r.dialWinner(rctx, tg.cand, tg.kind, tok, tlsx, nil, tg.allow0RTT)
			if err != nil {
				ch <- nil
				return
			}
			ch <- w
		}(tg)
	}
	var first *winner
	for i := 0; i < len(targets); i++ {
		w := <-ch
		if w == nil {
			continue
		}
		if first == nil {
			first = w
			cancel() // stop the remaining candidates once one wins
			continue
		}
		_ = w.rw.Close()
	}
	return first
}

type earlyTarget struct {
	cand      proto.Candidate
	kind      string
	allow0RTT bool
}

func directKindFor(c proto.Candidate) string {
	if c.Type == "host" {
		return "direct"
	}
	return "direct-wan"
}

func udpAddrPort(a net.Addr) (netip.AddrPort, bool) {
	ua, ok := a.(*net.UDPAddr)
	if !ok || ua == nil || ua.Port <= 0 {
		return netip.AddrPort{}, false
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port)), true
}

func candidateAddrPort(c proto.Candidate) (netip.AddrPort, bool) {
	if c.Port <= 0 || c.Port > 65535 {
		return netip.AddrPort{}, false
	}
	ip, err := netip.ParseAddr(c.Host)
	if err != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(c.Port)), true
}

// earlyDirectTargets turns the cached candidates and the observed PunchPing
// source address into dial targets. Only the proven source address is allowed
// to use 0-RTT DialEarly; any other cached candidate stays on 1-RTT so an
// unreachable private LAN IP can never false-win over a live WAN srflx path.
func earlyDirectTargets(cands []proto.Candidate, from net.Addr, allow0RTT bool) []earlyTarget {
	ap, hasFrom := udpAddrPort(from)
	if !hasFrom {
		// Synthetic unit tests may signal nil; allow 0-RTT only when a single
		// candidate is present (no multi-candidate Happy-Eyeballs trap).
		use0RTT := allow0RTT && len(cands) == 1
		out := make([]earlyTarget, 0, len(cands))
		for _, c := range cands {
			out = append(out, earlyTarget{cand: c, kind: directKindFor(c), allow0RTT: use0RTT})
		}
		return out
	}
	var out []earlyTarget
	matched := false
	for _, c := range cands {
		cap, ok := candidateAddrPort(c)
		isProven := ok && cap == ap
		if isProven {
			matched = true
		}
		out = append(out, earlyTarget{
			cand:      c,
			kind:      directKindFor(c),
			allow0RTT: allow0RTT && isProven,
		})
	}
	if !matched {
		// The node's PunchPing came from a live address/port not in the peer
		// cache (e.g. its NAT mapping rotated): dial that proven source in
		// 0-RTT alongside the cached 1-RTT candidates.
		proven := proto.Candidate{Type: "srflx", Host: ap.Addr().String(), Port: int(ap.Port())}
		if isLocalCandidate(netiface.List(), proven) {
			proven.Type = "host"
		}
		out = append(out, earlyTarget{cand: proven, kind: directKindFor(proven), allow0RTT: allow0RTT})
	}
	return out
}

// drainEarlyWinner reads one still-pending early-race result (see learnPeer)
// after the relay has already answered, and closes the winner — it lost the
// race and can no longer be used. It reads exactly one result: every early-race
// goroutine sends its one outcome on a buffered channel, so this never blocks
// past that send. A nil channel is a no-op.
func drainEarlyWinner(ch <-chan *winner) {
	if ch == nil {
		return
	}
	if w := <-ch; w != nil {
		_ = w.rw.Close()
	}
}

func (r *runner) early0RTTTimeout() time.Duration {
	return 2 * r.wanWindow()
}

// guardEarly0RTT bounds how long an unsettled 0-RTT early winner may remain
// unconfirmed while the caller is already using it (resume mode, where the
// resume OPEN frame rides 0-RTT Flight 1). If neither the QUIC handshake nor
// earlyLink's 1-RTT rejection recovery completes within 2*wanWindow (enough for
// one PTO retransmit on a ~250ms transpacific link, while still catching a
// VPN/MTU blackhole that passes small PunchPings but drops QUIC handshake
// datagrams), it closes w.rw and disables 0-RTT for subsequent dials in this
// runner so resume redials cleanly instead of hanging for the full
// HandshakeTimeout / directPrefaceTimeout.
func (r *runner) guardEarly0RTT(ctx context.Context, w *winner) {
	if w == nil || w.handshakeDone == nil {
		return
	}
	win := r.early0RTTTimeout()
	go func() {
		t := time.NewTimer(win)
		defer t.Stop()
		select {
		case <-w.handshakeDone:
		case <-w.earlySettled:
		case <-ctx.Done():
		case <-t.C:
			r.no0RTT.Store(true)
			r.dbg("%s 0-RTT handshake did not settle within %s; falling back", w.kind, win)
			_ = w.rw.Close()
		}
	}()
}

// awaitEarly0RTT waits up to 2*wanWindow for an unsettled 0-RTT early winner to
// complete its QUIC handshake (or recover via 1-RTT) before handing it to a
// non-resume raw pipe, which cannot redial once OpenSSH starts reading/writing.
// On timeout it closes the dead link, disables 0-RTT for this runner, clears
// chosen, and returns false so run() falls straight through to race().
func (r *runner) awaitEarly0RTT(ctx context.Context, w *winner) bool {
	if w == nil || w.handshakeDone == nil {
		return true
	}
	win := r.early0RTTTimeout()
	t := time.NewTimer(win)
	defer t.Stop()
	select {
	case <-w.handshakeDone:
		return true
	case <-w.earlySettled:
		return true
	case <-ctx.Done():
		_ = w.rw.Close()
		r.chosen.Store(nil)
		return false
	case <-t.C:
		r.no0RTT.Store(true)
		r.dbg("%s 0-RTT handshake did not settle within %s; falling back", w.kind, win)
		_ = w.rw.Close()
		r.chosen.Store(nil)
		return false
	}
}

// launchSpray sends punch probes at cands for dur, so the caller's own NAT
// pinhole opens while the peer does the same. It is used for the WAN stage (the
// target's WAN candidates) and for each in-room relay (R's srflx candidates).
func (r *runner) launchSpray(ctx context.Context, cands []proto.Candidate, token string, dur time.Duration) {
	if r.pc == nil {
		return
	}
	var addrs []*net.UDPAddr
	for _, c := range cands {
		if a, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port))); err == nil {
			addrs = append(addrs, a)
		}
	}
	if len(addrs) == 0 {
		return
	}
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, token)
	go func() {
		fire := func() {
			for _, a := range addrs {
				_, _ = r.tr.WriteTo(pkt, a)
			}
		}
		fire()
		t := time.NewTicker(punchSprayInterval)
		defer t.Stop()
		deadline := time.NewTimer(dur)
		defer deadline.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-deadline.C:
				return
			case <-t.C:
				fire()
			}
		}
	}()
}

func (r *runner) startRelay(ctx context.Context, ch chan<- *winner) {
	if ctx.Err() != nil || r.chosen.Load() != nil {
		return
	}
	if start := r.cfg.startRelayFn; start != nil {
		start(ctx, ch)
		return
	}
	r.startRelayTransport(ch)
}

// startRelayTransport opens the relay fallback through the RelayTransport and
// offers it as a winner once the stream is ready. The dial runs on a detached
// context: the winner must outlive the race (which is canceled the moment a
// path is chosen), so a loser is torn down explicitly by abortLosers.
func (r *runner) startRelayTransport(ch chan<- *winner) {
	dctx, dcancel := context.WithCancel(context.Background())
	a := r.register(dcancel)
	r.count.launch()
	r.count.relayStarted()
	if dctx.Err() != nil || r.chosen.Load() != nil {
		dcancel()
		r.count.finish()
		return
	}
	go func() {
		defer r.count.finish()
		// A resume node speaks second: the caller writes the resume magic first,
		// so tell a banner-gating transport to offer its stream without waiting
		// for the node's sshd banner (else the node falls through to legacy).
		if rt, ok := r.transport.(resumeFallbackTransport); ok {
			rt.SetResumeFallback(r.resumeMode)
		}
		rw, err := r.transport.DialRelay(dctx)
		if err != nil {
			r.recordRelayErr(err)
			r.dbg("relay: %v", err)
			return
		}
		w := &winner{kind: "relay", rw: rw}
		r.mu.Lock()
		if r.aborted || !r.chosen.CompareAndSwap(nil, w) {
			r.mu.Unlock()
			_ = rw.Close()
			return
		}
		a.w.Store(w)
		r.mu.Unlock()
		ch <- w
	}()
}

func (r *runner) register(cancel context.CancelFunc) *attempt {
	a := &attempt{cancel: cancel}
	r.mu.Lock()
	aborted := r.aborted
	if !aborted {
		r.attempts = append(r.attempts, a)
	}
	r.mu.Unlock()
	if aborted {
		cancel()
	}
	return a
}

// abortLosers closes every attempt except the chosen winner.
func (r *runner) abortLosers(chosen *winner) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.aborted = true
	for _, a := range r.attempts {
		if w := a.w.Load(); w != nil && w == chosen {
			continue
		}
		a.cancel()
		if c := a.quic.Load(); c != nil {
			_ = c.CloseWithError(0, "")
		}
		if w := a.w.Load(); w != nil {
			_ = w.rw.Close()
		}
	}
}
