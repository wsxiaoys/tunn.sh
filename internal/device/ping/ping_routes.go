package ping

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/stun"
)

// Route probes: the four independent routes `tunn ping` measures — LAN
// direct, WAN hole punch, in-room Peer Relay, and the Relay — plus the
// early-dial race the WAN route uses once its punch path is open.
// ── routes ───────────────────────────────────────────────────────────────────

// maxDynamicPrflxProbes caps how many peer-reflexive (prflx) addresses observed
// via incoming PunchPing probes a single route race will dynamically dial.
const maxDynamicPrflxProbes = 8

// launchedSet deduplicates candidate dial targets (by normalized AddrPort)
// across static stages and dynamic prflx PunchPing discoveries within one race.
type launchedSet struct {
	mu   sync.Mutex
	seen map[netip.AddrPort]struct{}
}

func newLaunchedSet() *launchedSet {
	return &launchedSet{seen: make(map[netip.AddrPort]struct{})}
}

func (s *launchedSet) mark(ap netip.AddrPort) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.seen[ap]; exists {
		return false
	}
	s.seen[ap] = struct{}{}
	return true
}

func (s *launchedSet) markCandidate(c link.Candidate) bool {
	if c.Port > 0 && c.Port <= 65535 {
		if ip, err := netip.ParseAddr(c.Host); err == nil {
			ap := netip.AddrPortFrom(ip.Unmap(), uint16(c.Port))
			return s.mark(ap)
		}
	}
	return true
}

func (s *launchedSet) filter(cands []link.Candidate) []link.Candidate {
	out := make([]link.Candidate, 0, len(cands))
	for _, c := range cands {
		if !s.markCandidate(c) {
			continue
		}
		out = append(out, c)
	}
	return out
}

func (p *pinger) watchPunch(tok string) <-chan net.Addr {
	if p.watchPunchFn != nil {
		return p.watchPunchFn(tok)
	}
	return p.prober.WatchPunch(tok)
}

func (p *pinger) unwatchPunch(tok string) {
	if p.unwatchPunchFn != nil {
		p.unwatchPunchFn(tok)
		return
	}
	p.prober.UnwatchPunch(tok)
}

func (p *pinger) hasCachedTicket(hostKey string) bool {
	if p.hasCachedTicketFn != nil {
		return p.hasCachedTicketFn(hostKey)
	}
	return p.prober.HasCachedTicket(hostKey)
}

func (p *pinger) spray(ctx context.Context, cands []link.Candidate, token string, window time.Duration) {
	if p.sprayFn != nil {
		p.sprayFn(ctx, cands, token, window)
		return
	}
	p.prober.Spray(ctx, cands, token, window)
}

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
	selectLAN := p.prober.SelectLANCandidates
	knownHost := selectLAN(info.Candidates)
	if info.Candidates != nil && len(knownHost) == 0 {
		return skippedAttempt(r, "no host candidates")
	}
	start := time.Now()
	if dial.ValidHostKey(info.HostKey) == nil && len(knownHost) > 0 {
		// Warm start: cached local LAN host candidates + a cached session ticket →
		// dial ticket-only in 0-RTT, no relay punch. Skip when no cached host
		// candidate matches a local interface/subnet (parity with tunn dial) so an
		// off-LAN caller goes straight to the cold path without burning
		// WarmLANTimeout.
		if p.hasCachedTicket(info.HostKey) && dial.HasLocalLAN(knownHost) {
			p.dbg("direct-lan: warm ticket-only dial (cached session)")
			if live, detail, err := p.openTicketDirect(ctx, knownHost, info.HostKey, dial.WarmLANTimeout); err == nil {
				return connectedAttempt(r, live, detail, start)
			} else {
				p.dbg("direct-lan: warm ticket dial failed: %v (cold start)", err)
			}
		}
		// Cold start: early punch on the known LAN host candidates.
		return p.routeDirectReady(ctx, r, false, false, selectLAN, knownHost, info.HostKey, nil, dial.LANDialTimeout, start)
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
	live, err := p.openDirect(ctx, dial.OrderCandidates(host), pr.token, pr.hostKey, dial.LANDialTimeout)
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
// reverse punch is attempted (see dial.CanReversePunch). A symmetric caller can
// still reach a cone node: it omits its per-destination srflx, sprays probes at
// the node's srflx, and relies on the node's handleProbe pong to the observed
// source to open the path and trigger the dial. That works only when the node's
// NAT does not filter by source port: the node's servePunch can open a pinhole
// only for the (ip,port) the caller advertised, but a symmetric caller's real
// mapping toward the node is a different port, so a port-restricted-cone node
// still drops the caller's first punch. STUN's "cone" verdict proves
// endpoint-independent mapping (EIM) only — it does not reveal filtering — so
// this route stays best-effort on the caller-symmetric side.
//
// When Resolve already named the node's srflx candidates and host key, the punch
// is opened with a caller-minted token and the known srflx candidates are dialed
// as soon as the node's direct PunchPing arrives — which precedes the relay's
// PunchResp by the relay's round trip (see routeWANReady). Otherwise it falls
// back to the classic punch-then-dial order.
func (p *pinger) routeWAN(ctx context.Context, srflx *link.Candidate, callerClass string, info proto.ResolveInfo) routeAttempt {
	r := RouteResult{Route: RouteWAN}
	ipv4PunchUsable := info.NAT != stun.NATSymmetric && (srflx != nil || callerClass == stun.NATSymmetric)
	reversePunchUsable := info.NAT == stun.NATSymmetric && dial.CanReversePunch(callerClass, srflx, p.srflx6)
	selectWAN := func(cands []link.Candidate) []link.Candidate {
		return p.prober.SelectWANCandidates(ctx, cands, ipv4PunchUsable, srflx)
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
	if dial.ValidHostKey(info.HostKey) == nil && (len(knownWAN) > 0 || reversePunchUsable) {
		return p.routeWANReady(ctx, r, reversePunchUsable, selectWAN, srflx, knownWAN, info.HostKey, start)
	}
	pr, err := p.punch(ctx, srflx)
	if err != nil {
		return failedAttempt(r, "punch: "+err.Error(), start)
	}
	wan := selectWAN(pr.cands)
	if len(wan) == 0 {
		return skippedAttempt(r, "no node srflx")
	}
	p.spray(ctx, wan, pr.token, dial.DefaultWanWindow)
	live, err := p.openDirect(ctx, dial.OrderCandidates(wan), pr.token, pr.hostKey, dial.WANDialTimeout)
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
func (p *pinger) routeWANReady(ctx context.Context, r RouteResult, allowReversePrflx bool, selectWAN func([]link.Candidate) []link.Candidate, srflx *link.Candidate, knownWAN []link.Candidate, knownHostKey string, start time.Time) routeAttempt {
	return p.routeDirectReady(ctx, r, true, allowReversePrflx, selectWAN, knownWAN, knownHostKey, srflx, dial.WANDialTimeout, start)
}

// routeDirectReady dials the node's already-known candidates (non-public host
// candidates for LAN, or srflx + public-unicast host candidates for WAN) as
// soon as the punch path is provably open. It opens the punch with a
// caller-minted token and waits for the earliest of two signals: the node's
// direct PunchPing — proof the node reached us, so the dial starts with no QUIC
// Initial PTO loss — or the relay's PunchResp, the status-quo trigger. On the
// first PunchPing, dial.EarlyDirectTargets selects the early wave: only the
// candidate matching the observed source (or that unmatched source itself when
// valid) gets 0-RTT, matching live dial's earlyDirectRace. When
// allowReversePrflx is true (a cone caller against a symmetric node), the race
// also keeps listening for subsequent dynamic prflx PunchPings and waits out
// dial.DefaultCarryoverTimeout when PunchResp has no srflx candidates. srflx is
// the caller's own mapping to offer the node (nil for a LAN/host route, which
// needs no NAT pinhole). The PunchResp is still observed while the early dial
// runs: a failure or refusal aborts it, and fresh candidates it names are raced
// alongside the known ones, so a stale known candidate degrades to the fresh
// one with no failure.
func (p *pinger) routeDirectReady(ctx context.Context, r RouteResult, isWAN, allowReversePrflx bool, selectCands func([]link.Candidate) []link.Candidate, known []link.Candidate, knownHostKey string, srflx *link.Candidate, dialTimeout time.Duration, start time.Time) routeAttempt {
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
		p.spray(ctx, known, tok, dial.DefaultWanWindow)
	}

	// Parallel warm WAN dial: when we already have known WAN candidates and a
	// cached TLS session ticket, race a ticket-only 0-RTT direct dial in parallel
	// with the cold punch path (no head-start wait, no punch token). A hit avoids
	// the relay signaling hop; a miss or silent NAT drop costs zero added latency.
	var warmCh <-chan wanDial
	if isWAN && len(known) > 0 && dial.ValidHostKey(knownHostKey) == nil && p.hasCachedTicket(knownHostKey) {
		p.dbg("%s: starting parallel warm ticket-only dial (cached session)", r.Route)
		wch := make(chan wanDial, 1)
		warmCh = wch
		warmCands := dial.OrderCandidates(known)
		go func() {
			live, detail, err := p.openTicketDirect(ctx, warmCands, knownHostKey, dial.WANDialTimeout)
			wch <- wanDial{live: live, detail: detail, err: err}
		}()
	}
	defer func() {
		if warmCh != nil {
			go drainWan(warmCh, 1)
		}
	}()

	ch := make(chan wanDial, 64)
	inflight := 0
	launched := newLaunchedSet()
	spawn := func(c link.Candidate, hostKey string, allow0RTT bool) {
		inflight++
		go func() {
			live, err := p.dialCandidate(ctx, c, tok, hostKey, dialTimeout, allow0RTT)
			ch <- wanDial{live: live, detail: net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), err: err}
		}()
	}
	launch := func(cands []link.Candidate, hostKey string, allow0RTT bool) {
		for _, c := range launched.filter(dial.OrderCandidates(cands)) {
			spawn(c, hostKey, allow0RTT)
		}
	}
	prflxCount := 0
	launchPrflx := func(from net.Addr) {
		if !allowReversePrflx || prflxCount >= maxDynamicPrflxProbes {
			return
		}
		ap, ok := dial.ValidPrflxAddr(from)
		if !ok || !launched.mark(ap) {
			return
		}
		prflxCount++
		cand := link.Candidate{Type: "prflx", Host: ap.Addr().String(), Port: int(ap.Port())}
		p.dbg("%s: prflx punch from %s -> dialing", r.Route, ap)
		spawn(cand, knownHostKey, true)
	}

	// Gate the first cold dial on a direct signal: the node's PunchPing (best —
	// the path is proven) or, failing that, the relay's PunchResp. The parallel
	// warm WAN dial (if started) can also win here without waiting for either.
	woke := false
	for gated := false; !gated; {
		select {
		case d := <-warmCh:
			warmCh = nil
			if d.err == nil {
				cancel()
				go drainWan(ch, inflight)
				return connectedAttempt(r, d.live, d.detail, start)
			}
			if d.live != nil {
				_ = d.live.close()
			}
			p.dbg("%s: warm ticket dial failed: %v (continuing cold punch)", r.Route, d.err)
		case from := <-seen:
			woke = true
			gated = true
			targets := dial.EarlyDirectTargets(dial.OrderCandidates(known), from, true)
			scoped := targets[:0]
			for _, tg := range targets {
				if earlyTargetInRouteScope(tg, isWAN) {
					scoped = append(scoped, tg)
				}
			}
			if len(scoped) > 0 {
				p.dbg("%s: punch ping from %v; dialing %d early target(s)", r.Route, from, len(scoped))
				for _, tg := range scoped {
					if launched.markCandidate(tg.Candidate) {
						spawn(tg.Candidate, knownHostKey, tg.Allow0RTT)
					}
				}
			}
		case res := <-respCh:
			respCh = nil
			gated = true
			a, done := p.applyDirectResp(r, isWAN, allowReversePrflx, selectCands, res, launch, start)
			if done {
				return a
			}
		case <-ctx.Done():
			return failedAttempt(r, failureText(ctx.Err()), start)
		}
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
			reverseTimer = time.NewTimer(dial.DefaultCarryoverTimeout)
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
		case d := <-warmCh:
			warmCh = nil
			if d.err == nil {
				cancel()
				go drainWan(ch, inflight)
				return connectedAttempt(r, d.live, d.detail, start)
			}
			if d.live != nil {
				_ = d.live.close()
			}
			p.dbg("%s: warm ticket dial failed: %v (continuing cold punch)", r.Route, d.err)
			if inflight == 0 && respDone {
				if allowReversePrflx && reverseTimeout != nil {
					continue
				}
				if lastErr == nil {
					lastErr = errors.New("no candidates")
				}
				return failedAttempt(r, failureText(lastErr), start)
			}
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
				} else if warmCh == nil {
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
			lastErr = dial.BetterProbeError(lastErr, d.err)
			if inflight == 0 && respDone && warmCh == nil {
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
			if inflight == 0 && respDone && warmCh == nil {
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

// earlyTargetInRouteScope restricts dial.EarlyDirectTargets to the current ping
// route's scope. Live dial intentionally races LAN ("direct") and WAN
// ("direct-wan") targets together, so EarlyDirectTargets appends any valid
// unmatched PunchPing source regardless of scope; ping measures routeLAN and
// routeWAN independently and must not cross-dial a WAN source on routeLAN or a
// non-loopback LAN source on routeWAN. Loopback "direct" targets stay allowed
// on routeWAN for same-host test fixtures.
func earlyTargetInRouteScope(tg dial.EarlyDirectTarget, isWAN bool) bool {
	if !isWAN {
		return tg.Kind == "direct"
	}
	if tg.Kind != "direct" {
		return true
	}
	ip, err := netip.ParseAddr(tg.Candidate.Host)
	return err == nil && ip.Unmap().IsLoopback()
}

// applyDirectResp folds one punch outcome into an early direct race: a failed or
// refused punch ends the race with its error, and fresh candidates selected by
// selectCands are launched alongside the known ones. It returns done=true when
// the race must end now.
func (p *pinger) applyDirectResp(r RouteResult, isWAN, allowReversePrflx bool, selectCands func([]link.Candidate) []link.Candidate, res wanOutcome, launch func([]link.Candidate, string, bool), start time.Time) (routeAttempt, bool) {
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
	launch(cands, res.pr.hostKey, false)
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
func (p *pinger) routePeer(ctx context.Context, srflx *link.Candidate) routeAttempt {
	r := RouteResult{Route: RoutePeer}
	if p.cfg.DisablePeerRelay {
		return skippedAttempt(r, "peer relay disabled")
	}
	start := time.Now()
	resp, err := p.transport.Relay(ctx, link.RelayReq{Version: 1, Candidates: p.prober.CallerCandidates(srflx, p.srflx6)})
	if err != nil {
		return failedAttempt(r, "relay: "+err.Error(), start)
	}
	if !resp.OK || len(resp.Relays) == 0 {
		return skippedAttempt(r, "no peer relay available")
	}
	targets := p.prober.PeerRelayTargets(ctx, srflx, resp.Relays, link.DirectFlagDiag, p.dbg)
	if len(targets) == 0 {
		return failedAttempt(r, "peer relay: bad offer", start)
	}
	live, detail, err := p.raceCandidates(ctx, targets)
	if err != nil {
		return failedAttempt(r, failureText(err), start)
	}
	if live != nil {
		r.Amp = live.amp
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
