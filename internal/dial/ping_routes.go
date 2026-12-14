package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"net"
	"strconv"
	"time"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// Route probes: the four independent routes `tunn ping` measures — LAN
// direct, WAN hole punch, in-room Peer Relay, and the Relay — plus the
// early-dial race the WAN route uses once its punch path is open.
// ── routes ───────────────────────────────────────────────────────────────────

// routeLAN connects the node's host candidates: a direct QUIC link that needs no
// punching (both ends are on the same LAN), authorized by a fresh punch token.
//
// It tries two fast paths in order, both avoiding the relay's PunchResp round
// trip:
//
//  1. Warm (ticket-only): when the caller has cached host candidates, a pinned
//     host key and a cached TLS session ticket, it dials the candidates with a
//     ticket-only SNI (no punch) in 0-RTT. A miss fails fast.
//  2. Cold (early punch): it mints a token, watches for the node's direct
//     PunchPing — which the node sprays at the caller's candidates the moment it
//     gets the punch — and dials the known host candidates the instant it
//     arrives, before the relay's PunchResp returns.
//
// Only when neither applies (an old node that reports no candidates) does it
// fall back to the classic punch-then-dial order.
func (p *pinger) routeLAN(ctx context.Context, info proto.ResolveInfo) routeAttempt {
	r := RouteResult{Route: RouteLAN}
	// The node already told us its candidates: no non-public host candidate
	// means no LAN path, so skip without burning a punch round and a dial
	// timeout on it. Public unicast host candidates (global IPv6 / public IPv4)
	// are probed under direct-wan instead.
	selectLAN := p.prepareLANCandidates
	knownHost := selectLAN(info.Candidates)
	if info.Candidates != nil && len(knownHost) == 0 {
		return skippedAttempt(r, "no host candidates")
	}
	start := time.Now()
	pub, pubErr := parseHostKey(info.HostKey)
	if pubErr == nil && len(knownHost) > 0 {
		// Warm start: cached LAN host candidates + a cached session ticket → dial
		// ticket-only in 0-RTT, no relay punch.
		if cache := p.ticketCacheFor(pub); cache.hasTicket() {
			p.dbg("direct-lan: warm ticket-only dial (cached session)")
			if live, detail, err := p.openTicketDirect(ctx, knownHost, pinTLSTicketCached(pub, proto.DirectFlagDiag, cache), warmLanTimeout); err == nil {
				return connectedAttempt(r, live, detail, start)
			} else {
				p.dbg("direct-lan: warm ticket dial failed: %v (cold start)", err)
			}
		}
		// Cold start: early punch on the known LAN host candidates.
		return p.routeDirectReady(ctx, r, false, false, selectLAN, knownHost, pub, nil, lanDialTimeout, start)
	}
	// No usable resolve info: classic punch-then-dial.
	pr, err := p.punch(ctx, nil)
	if err != nil {
		return failedAttempt(r, "punch: "+err.Error(), start)
	}
	host := selectLAN(pr.cands)
	if len(host) == 0 {
		return skippedAttempt(r, "no host candidates")
	}
	live, err := p.openDirect(ctx, orderCandidates(host), pr.token, pr.tlsx, lanDialTimeout)
	if err != nil {
		return failedAttempt(r, failureText(err), start)
	}
	return connectedAttempt(r, live, live.cand, start)
}

// routeWAN connects the node's WAN side through a UDP hole punch. A node behind
// a symmetric NAT advertises no srflx candidates, so there is nothing to punch
// toward directly and the route reports why rather than burning a window on it —
// EXCEPT when the caller is non-symmetric and presented its own srflx (IPv4 or
// IPv6): the node can reach that srflx and open the path from its side, so the
// reverse punch is attempted (see reversePunchUsable). A symmetric caller can still
// reach a cone node: it omits its per-destination srflx, sprays probes at the
// node's srflx, and relies on the node's handleProbe pong to the observed source
// to open the path and trigger the dial. That works only when the node's NAT does
// not filter by source port: the node's servePunch can open a pinhole only for
// the (ip,port) the caller advertised, but a symmetric caller's real mapping
// toward the node is a different port, so a port-restricted-cone node still drops
// the caller's first punch. STUN's "cone" verdict proves endpoint-independent
// mapping (EIM) only — it does not reveal filtering — so this route stays
// best-effort on the caller-symmetric side.
//
// When Resolve already named the node's srflx candidates and host key, the punch
// is opened with a caller-minted token and the known srflx candidates are dialed
// as soon as the node's direct PunchPing arrives — which precedes the relay's
// PunchResp by the relay's round trip (see routeWANReady). Otherwise it falls
// back to the classic punch-then-dial order.
func (p *pinger) routeWAN(ctx context.Context, srflx *proto.Candidate, callerClass string, info proto.ResolveInfo) routeAttempt {
	r := RouteResult{Route: RouteWAN}
	ipv4PunchUsable := info.NAT != stun.NATSymmetric && (srflx != nil || callerClass == stun.NATSymmetric)
	reversePunchUsable := info.NAT == stun.NATSymmetric && canReversePunch(callerClass, srflx, p.srflx6)
	selectWAN := func(cands []proto.Candidate) []proto.Candidate {
		return p.prepareWANCandidates(ctx, cands, ipv4PunchUsable, srflx, false)
	}
	knownWAN := selectWAN(info.Candidates)
	if len(knownWAN) == 0 && !reversePunchUsable {
		switch {
		case info.NAT == stun.NATSymmetric:
			return skippedAttempt(r, "node symmetric NAT")
		case srflx == nil && callerClass != stun.NATSymmetric:
			return skippedAttempt(r, "no caller srflx")
		case info.Candidates != nil:
			return skippedAttempt(r, "no node srflx")
		}
	}
	start := time.Now()
	if pub, err := parseHostKey(info.HostKey); err == nil && (len(knownWAN) > 0 || reversePunchUsable) {
		return p.routeWANReady(ctx, r, reversePunchUsable, selectWAN, srflx, knownWAN, pub, start)
	}
	pr, err := p.punch(ctx, srflx)
	if err != nil {
		return failedAttempt(r, "punch: "+err.Error(), start)
	}
	wan := selectWAN(pr.cands)
	if len(wan) == 0 {
		return skippedAttempt(r, "no node srflx")
	}
	p.spray(ctx, wan, pr.token, wanSprayWindow)
	live, err := p.openDirect(ctx, orderCandidates(wan), pr.token, pr.tlsx, candidateDialTimeout)
	if err != nil {
		return failedAttempt(r, failureText(err), start)
	}
	return connectedAttempt(r, live, live.cand, start)
}

// wanOutcome is one punch exchange's result, delivered asynchronously so the
// relay round trip overlaps the early dial.
type wanOutcome struct {
	pr  punched
	err error
}

// wanDial is one early WAN candidate dial's outcome.
type wanDial struct {
	live   *liveDiag
	detail string
	err    error
}

// routeWANReady dials the node's WAN candidates as soon as the punch path is
// provably open (see routeDirectReady).
func (p *pinger) routeWANReady(ctx context.Context, r RouteResult, allowReversePrflx bool, selectWAN func([]proto.Candidate) []proto.Candidate, srflx *proto.Candidate, knownWAN []proto.Candidate, knownPub ed25519.PublicKey, start time.Time) routeAttempt {
	return p.routeDirectReady(ctx, r, true, allowReversePrflx, selectWAN, knownWAN, knownPub, srflx, candidateDialTimeout, start)
}

// routeDirectReady dials the node's already-known candidates (non-public host
// candidates for LAN, or srflx + public-unicast host candidates for WAN) as
// soon as the punch path is provably open. It opens the punch with a
// caller-minted token and waits for the earliest of two signals: the node's
// direct PunchPing — proof the node reached us, so the dial starts with no QUIC
// Initial PTO loss — or the relay's PunchResp, the status-quo trigger. When
// allowReversePrflx is true (a cone caller against a symmetric node), the
// source address carried by each arriving PunchPing is also dialed as a dynamic
// prflx candidate. srflx is the caller's own mapping to offer the node (nil for
// a LAN/host route, which needs no NAT pinhole). The PunchResp is still
// observed while the early dial runs: a failure or refusal aborts it, and fresh
// candidates it names are raced alongside the known ones, so a stale known
// candidate degrades to the fresh one with no failure.
func (p *pinger) routeDirectReady(ctx context.Context, r RouteResult, isWAN, allowReversePrflx bool, selectCands func([]proto.Candidate) []proto.Candidate, known []proto.Candidate, knownPub ed25519.PublicKey, srflx *proto.Candidate, dialTimeout time.Duration, start time.Time) routeAttempt {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	tok := newToken()
	seen := p.watchPunch(tok)
	defer p.unwatchPunch(tok)

	respCh := make(chan wanOutcome, 1)
	go func() {
		pr, err := p.punchWithToken(ctx, tok, srflx)
		respCh <- wanOutcome{pr: pr, err: err}
	}()
	// A host (LAN) route needs no spray: the node reaches the caller's host
	// candidates directly once it gets the punch. A WAN route sprays to open the
	// caller's own NAT pinhole / IPv6 stateful firewall toward the node.
	if isWAN && len(known) > 0 {
		p.spray(ctx, known, tok, wanSprayWindow)
	}

	ch := make(chan wanDial, 64)
	inflight := 0
	launched := newLaunchedSet()
	spawn := func(c proto.Candidate, tlsx *tls.Config, allow0RTT bool) {
		inflight++
		go func() {
			live, err := p.dialCandidate(ctx, c, tok, tlsx, dialTimeout, allow0RTT, false)
			ch <- wanDial{live: live, detail: net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), err: err}
		}()
	}
	launch := func(cands []proto.Candidate, tlsx *tls.Config, allow0RTT bool) {
		for _, c := range launched.filter(orderCandidates(cands)) {
			spawn(c, tlsx, allow0RTT)
		}
	}
	prflxCount := 0
	launchPrflx := func(from net.Addr) {
		if !allowReversePrflx || prflxCount >= maxDynamicPrflxProbes {
			return
		}
		ap, ok := validPrflxAddr(from)
		if !ok || !launched.mark(ap) {
			return
		}
		prflxCount++
		cand := proto.Candidate{Type: "prflx", Host: ap.Addr().String(), Port: int(ap.Port())}
		p.dbg("%s: prflx punch from %s -> dialing", r.Route, ap)
		spawn(cand, p.directTLS(knownPub, tok, proto.DirectFlagDiag), true)
	}

	// Gate the first dial on a direct signal: the node's PunchPing (best — the
	// path is proven) or, failing that, the relay's PunchResp.
	woke := false
	select {
	case from := <-seen:
		woke = true
		if len(known) > 0 {
			p.dbg("%s: punch ping seen; dialing known candidates early", r.Route)
			launch(known, p.directTLS(knownPub, tok, proto.DirectFlagDiag), true)
		}
		launchPrflx(from)
	case res := <-respCh:
		respCh = nil
		a, done := p.applyDirectResp(r, isWAN, allowReversePrflx, selectCands, res, launch, start)
		if done {
			return a
		}
	case <-ctx.Done():
		return failedAttempt(r, failureText(ctx.Err()), start)
	}

	// At least one wave is dialing (or, for allowReversePrflx, we are waiting
	// for a reverse PunchPing). Keep observing the relay response in parallel:
	// it may still add fresh candidates or abort the early dial.
	respDone := !woke
	var seenCh <-chan net.Addr
	if allowReversePrflx {
		seenCh = seen
	}
	var reverseTimer *time.Timer
	var reverseTimeout <-chan time.Time
	armReverseTimeout := func() {
		if allowReversePrflx && reverseTimer == nil {
			reverseTimer = time.NewTimer(DefaultCarryoverTimeout)
			reverseTimeout = reverseTimer.C
		}
	}
	defer func() {
		if reverseTimer != nil {
			reverseTimer.Stop()
		}
	}()
	if respDone && inflight == 0 {
		armReverseTimeout()
	}

	var lastErr error
	for {
		select {
		case from := <-seenCh:
			launchPrflx(from)
			if prflxCount >= maxDynamicPrflxProbes {
				seenCh = nil
			}
		case res := <-respCh:
			respCh = nil
			respDone = true
			a, done := p.applyDirectResp(r, isWAN, allowReversePrflx, selectCands, res, launch, start)
			if done {
				cancel()
				go drainWan(ch, inflight)
				return a
			}
			if inflight == 0 {
				if allowReversePrflx {
					armReverseTimeout()
				} else {
					if lastErr == nil {
						lastErr = errors.New("no candidates")
					}
					return failedAttempt(r, failureText(lastErr), start)
				}
			}
		case d := <-ch:
			inflight--
			if d.err == nil {
				cancel()
				go drainWan(ch, inflight)
				return connectedAttempt(r, d.live, d.detail, start)
			}
			if errors.Is(d.err, errUnsupported) {
				cancel()
				go drainWan(ch, inflight)
				return failedAttempt(r, failureText(d.err), start)
			}
			lastErr = betterRaceError(lastErr, d.err)
			if inflight == 0 && respDone {
				if allowReversePrflx && reverseTimeout != nil {
					continue
				}
				if lastErr == nil {
					lastErr = errors.New("no candidates")
				}
				return failedAttempt(r, failureText(lastErr), start)
			}
		case <-reverseTimeout:
			reverseTimeout = nil
			if inflight == 0 && respDone {
				if lastErr == nil {
					return failedAttempt(r, "connect timeout", start)
				}
				return failedAttempt(r, failureText(lastErr), start)
			}
		case <-ctx.Done():
			cancel()
			go drainWan(ch, inflight)
			return failedAttempt(r, failureText(ctx.Err()), start)
		}
	}
}

// applyDirectResp folds one punch outcome into an early direct race: a failed or
// refused punch ends the race with its error, and fresh candidates selected by
// selectCands are launched alongside the known ones. It returns done=true when
// the race must end now.
func (p *pinger) applyDirectResp(r RouteResult, isWAN, allowReversePrflx bool, selectCands func([]proto.Candidate) []proto.Candidate, res wanOutcome, launch func([]proto.Candidate, *tls.Config, bool), start time.Time) (routeAttempt, bool) {
	if res.err != nil {
		return failedAttempt(r, "punch: "+res.err.Error(), start), true
	}
	cands := selectCands(res.pr.cands)
	if len(cands) == 0 {
		if allowReversePrflx {
			return routeAttempt{}, false
		}
		msg := "no host candidates"
		if isWAN {
			msg = "no node srflx"
		}
		return skippedAttempt(r, msg), true
	}
	launch(cands, res.pr.tlsx, false)
	return routeAttempt{}, false
}

// drainWan reads the n still-in-flight early-dial results after the race is
// decided, closing any session that arrived too late to win so nothing leaks.
func drainWan(ch <-chan wanDial, n int) {
	for i := 0; i < n; i++ {
		if d := <-ch; d.live != nil {
			_ = d.live.close()
		}
	}
}

// routePeer connects the in-room Peer Relay: the relay offers the R nodes it
// picked (their candidates, host keys and one-time tokens), and the caller dials
// them with DirectFlagDiag, which R forwards to the target B so B routes the
// session to its diagnostic handler. The relay's data plane is never used for
// the session — it only spliced the two QUIC legs. Up to maxPeerRelays offers
// are raced together with every candidate of each, so an offer whose private
// host candidates are unreachable cannot delay the one whose srflx answers.
func (p *pinger) routePeer(ctx context.Context, srflx *proto.Candidate) routeAttempt {
	r := RouteResult{Route: RoutePeer}
	start := time.Now()
	resp, err := p.transport.Relay(ctx, proto.RelayReq{Version: 1, Candidates: p.callerCandidates(srflx, p.srflx6)})
	if err != nil {
		return failedAttempt(r, "relay: "+err.Error(), start)
	}
	if !resp.OK || len(resp.Relays) == 0 {
		return skippedAttempt(r, "no peer relay available")
	}
	offers := resp.Relays
	if len(offers) > maxPeerRelays {
		offers = offers[:maxPeerRelays]
	}
	var targets []dialTarget
	for _, off := range offers {
		pub, err := parseHostKey(off.TargetHostKey)
		if err != nil || off.VNI == 0 || off.VNI > proto.GeneveMaxVNI || off.Token == "" || off.PunchToken == "" {
			continue
		}
		cache := p.ticketCacheFor(pub)
		tlsx := pinTLSDirectCached(pub, off.PunchToken, proto.DirectFlagDiag, cache)
		offerCands := p.preparePeerRelayCandidates(ctx, off.Candidates)
		for _, c := range orderCandidates(offerCands) {
			timeout, ok := peerRelayTargetTimeout(srflx, offerCands, c)
			if !ok {
				p.dbg("peer-relay %s: skipping unreachable %s candidate %s", off.Name, c.Type, c.Host)
				continue
			}
			targets = append(targets, dialTarget{
				cand: c, token: off.PunchToken, bindToken: off.Token, vni: off.VNI,
				tlsx: tlsx, detail: "via " + off.Name, timeout: timeout,
				relay: true, allow0RTT: cache.hasTicket(),
			})
		}
	}
	if len(targets) == 0 {
		return failedAttempt(r, "peer relay: bad offer", start)
	}
	live, detail, err := p.raceCandidates(ctx, targets)
	if err != nil {
		return failedAttempt(r, failureText(err), start)
	}
	return connectedAttempt(r, live, detail, start)
}

// routeRelay connects the Relay: `ssh <relay> diag <target>` opens a
// StreamDiag to the node through the relay's data plane, and the caller runs
// the same diagnostic protocol on it. A node too old for StreamDiag is refused
// by the relay with a reason on stderr, reported here as unsupported.
func (p *pinger) routeRelay(ctx context.Context) routeAttempt {
	r := RouteResult{Route: RouteRelay}
	start := time.Now()
	ds, err := p.diagTrans.DialDiag(ctx)
	if err != nil {
		return failedAttempt(r, err.Error(), start)
	}
	// The relay's stderr carries the reason a stalled session ends (an old
	// node, a relay refusal), so keep it reachable for measurement to surface.
	live := &liveDiag{c: diag.NewConn(ds), close: ds.Close, reason: ds.Reason}
	return connectedAttempt(r, live, "relay", start)
}
