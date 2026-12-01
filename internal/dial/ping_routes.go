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
func (p *pinger) routeLAN(ctx context.Context, info proto.ResolveInfo) routeAttempt {
	r := RouteResult{Route: RouteLAN}
	// The node already told us its candidates: no host candidate means no LAN
	// path, so skip without burning a punch round and a dial timeout on it.
	if info.Candidates != nil && !hasCandidateType(info.Candidates, "host") {
		return skippedAttempt(r, "no host candidates")
	}
	start := time.Now()
	// A LAN probe is host-only: offering the caller's srflx here would make the
	// node spray WAN UDP probes for a route that never leaves the LAN.
	pr, err := p.punch(ctx, nil)
	if err != nil {
		return failedAttempt(r, "punch: "+err.Error(), start)
	}
	host := candidatesOfType(pr.cands, "host")
	if len(host) == 0 {
		return skippedAttempt(r, "no host candidates")
	}
	live, err := p.openDirect(ctx, orderCandidates(host), pr.token, pr.tlsx, lanDialTimeout)
	if err != nil {
		return failedAttempt(r, failureText(err), start)
	}
	return connectedAttempt(r, live, live.cand, start)
}

// routeWAN connects the node's srflx candidates through a UDP hole punch, but only
// when punching can work at all: a symmetric NAT on either side (or a missing
// mapping) makes the path unpunchable, and it reports why rather than burning a
// window on it.
//
// When Resolve already named the node's srflx candidates and host key, the punch
// is opened with a caller-minted token and the known srflx candidates are dialed
// as soon as the node's direct PunchPing arrives — which precedes the relay's
// PunchResp by the relay's round trip (see routeWANReady). Otherwise it falls
// back to the classic punch-then-dial order.
func (p *pinger) routeWAN(ctx context.Context, srflx *proto.Candidate, callerClass string, info proto.ResolveInfo) routeAttempt {
	r := RouteResult{Route: RouteWAN}
	switch {
	case callerClass == stun.NATSymmetric:
		return skippedAttempt(r, "caller symmetric NAT")
	case srflx == nil:
		return skippedAttempt(r, "no caller srflx")
	case info.NAT == stun.NATSymmetric:
		return skippedAttempt(r, "node symmetric NAT")
	}
	// The node already told us its candidates: no srflx means no WAN path, so
	// skip without burning a punch round and a dial timeout on it.
	if info.Candidates != nil && !hasCandidateType(info.Candidates, "srflx") {
		return skippedAttempt(r, "no node srflx")
	}
	start := time.Now()
	knownWAN := candidatesOfType(info.Candidates, "srflx")
	if pub, err := parseHostKey(info.HostKey); err == nil && len(knownWAN) > 0 {
		return p.routeWANReady(ctx, r, srflx, knownWAN, pub, start)
	}
	pr, err := p.punch(ctx, srflx)
	if err != nil {
		return failedAttempt(r, "punch: "+err.Error(), start)
	}
	wan := candidatesOfType(pr.cands, "srflx")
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
// provably open. It opens the punch with a caller-minted token, sprays the known
// srflx candidates at once (opening the caller's own NAT pinhole), then waits for
// the earliest of two signals: the node's direct PunchPing — proof both pinholes
// are open, so the dial starts with no QUIC Initial PTO loss — or the relay's
// PunchResp, the status-quo trigger. The PunchResp is still observed while the
// early dial runs: a failure or refusal aborts it, and fresh candidates it names
// are raced alongside the known ones, so a stale known candidate degrades to the
// fresh one with no failure.
func (p *pinger) routeWANReady(ctx context.Context, r RouteResult, srflx *proto.Candidate, knownWAN []proto.Candidate, knownPub ed25519.PublicKey, start time.Time) routeAttempt {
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
	p.spray(ctx, knownWAN, tok, wanSprayWindow)

	ch := make(chan wanDial, 64)
	inflight := 0
	launch := func(cands []proto.Candidate, tlsx *tls.Config, allow0RTT bool) {
		for _, c := range orderCandidates(cands) {
			inflight++
			go func(c proto.Candidate) {
				live, err := p.dialCandidate(ctx, c, tok, tlsx, candidateDialTimeout, allow0RTT)
				ch <- wanDial{live: live, detail: net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), err: err}
			}(c)
		}
	}

	// Gate the first dial on a direct signal: the node's PunchPing (best — both
	// pinholes are open) or, failing that, the relay's PunchResp.
	woke := false
	select {
	case <-seen:
		woke = true
		p.dbg("direct-wan: punch ping seen; dialing known srflx early")
		launch(knownWAN, p.directTLS(knownPub, tok, proto.DirectFlagDiag), true)
	case res := <-respCh:
		a, done := p.applyWANResp(r, res, launch, start)
		if done {
			return a
		}
	case <-ctx.Done():
		return failedAttempt(r, failureText(ctx.Err()), start)
	}

	// At least one wave is dialing now. Keep observing the relay response in
	// parallel: it may still add fresh candidates or abort the early dial.
	respDone := !woke
	var lastErr error
	for {
		select {
		case res := <-respCh:
			respDone = true
			a, done := p.applyWANResp(r, res, launch, start)
			if done {
				cancel()
				go drainWan(ch, inflight)
				return a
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
			lastErr = d.err
			if inflight == 0 && respDone {
				if lastErr == nil {
					lastErr = errors.New("no candidates")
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

// applyWANResp folds one punch outcome into an early WAN race: a failed or
// refused punch ends the race with its error, and fresh srflx candidates are
// launched alongside the known ones. It returns done=true when the race must end
// now.
func (p *pinger) applyWANResp(r RouteResult, res wanOutcome, launch func([]proto.Candidate, *tls.Config, bool), start time.Time) (routeAttempt, bool) {
	if res.err != nil {
		return failedAttempt(r, "punch: "+res.err.Error(), start), true
	}
	wan := candidatesOfType(res.pr.cands, "srflx")
	if len(wan) == 0 {
		return skippedAttempt(r, "no node srflx"), true
	}
	launch(wan, res.pr.tlsx, false)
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
	resp, err := p.transport.Relay(ctx, proto.RelayReq{Version: 1, Candidates: p.callerCandidates(srflx)})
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
		pub, err := parseHostKey(off.HostKey)
		if err != nil || off.Token == "" {
			continue
		}
		tlsx := pinTLS(pub)
		p.spray(ctx, candidatesOfType(off.Candidates, "srflx"), off.Token, wanSprayWindow)
		for _, c := range orderCandidates(off.Candidates) {
			targets = append(targets, dialTarget{
				cand: c, token: off.Token, tlsx: tlsx,
				detail: "via " + off.Name, timeout: candidateDialTimeout,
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
