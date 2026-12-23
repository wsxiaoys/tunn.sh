package dial

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/netiface"
)

// peerRelayResp is the in-room relay signaling result, delivered on a buffered
// channel so the signaling goroutine never blocks when the stage has already
// moved on to the central relay.
type peerRelayResp struct {
	resp link.RelayResp
	err  error
}

func (r *runner) reportPeerEndpoint(ip netip.Addr) {
	if r.cfg.OnPeerEndpoint != nil && ip.IsValid() {
		r.cfg.OnPeerEndpoint(ip.Unmap())
	}
}

func (r *runner) reportPeerEndpointHost(host string) {
	if r.cfg.OnPeerEndpoint == nil {
		return
	}
	h := strings.Trim(strings.TrimSpace(host), "[]")
	if ip, err := netip.ParseAddr(h); err == nil {
		r.reportPeerEndpoint(ip)
	}
}

const (
	// exitPeerRelayMaxResignals bounds retries on transient signaling failures
	// in exit mode (initial attempt + up to 2 re-signals = 3 total attempts).
	exitPeerRelayMaxResignals = 2
	// exitPeerRelayRetryBackoff is the pause between a failed signaling reply
	// and a re-signal attempt in exit mode.
	exitPeerRelayRetryBackoff = 250 * time.Millisecond
)

// relaySignal runs one peer-relay signaling RPC over the transport and reports
// any amp relay candidate IPs via OnPeerEndpoint.
func (r *runner) relaySignal(ctx context.Context, cands []link.Candidate, exclude []string) peerRelayResp {
	if r.transport == nil {
		return peerRelayResp{err: errors.New("no relay transport")}
	}
	req := link.RelayReq{
		Version:    1,
		Candidates: cands,
		Exit:       r.exitMode,
		Exclude:    exclude,
	}
	resp, err := r.transport.Relay(ctx, req)
	if err == nil && resp.OK {
		for _, off := range resp.Relays {
			if off.Amp {
				for _, c := range off.Candidates {
					r.reportPeerEndpointHost(c.Host)
				}
			}
		}
	}
	return peerRelayResp{resp: resp, err: err}
}

// signalPeerRelay runs the in-room peer-relay signaling over the transport and
// delivers the answer on out. It offers the caller's own candidates so the
// server can rank relays by proximity and R can spray its probes back.
func (r *runner) signalPeerRelay(ctx context.Context, out chan<- peerRelayResp, cands []link.Candidate, exclude []string) {
	out <- r.relaySignal(ctx, cands, exclude)
}

// peerRelayStage runs the in-room peer-relay stage: it waits for the signaling
// answer (fired in parallel with the LAN/WAN stages), dials the top relays it
// named, and holds the stage open for the rest of the window so a peer relay
// gets its chance before the central relay starts. A room with no eligible
// relay — an error, !OK, or no offers — returns at once, so the caller falls
// straight back to the central relay with no extra wait.
func (r *runner) peerRelayStage(ctx context.Context, prCh <-chan peerRelayResp, resignal func(context.Context) <-chan peerRelayResp, ch chan<- *winner, cnt *counter, run *raceRun) {
	offers, deadline, ok := r.resolvePeerRelay(ctx, prCh, resignal, run)
	if !ok {
		return
	}
	if r.dialPeerRelays(ctx, offers, ch, cnt, run) == 0 {
		return
	}
	r.holdPeerRelay(ctx, deadline)
}

func relayRespErrText(resp link.RelayResp) string {
	switch {
	case resp.Code != "" && resp.Error != "":
		return resp.Code + ": " + resp.Error
	case resp.Code != "":
		return resp.Code
	case resp.Error != "":
		return resp.Error
	default:
		return "not ok"
	}
}

// selectPeerRelayOffers keeps up to maxPeerRelays in-room offers AND up to
// maxPeerRelays amp offers (preserving each group's relative order), so
// in-room offers never crowd out amp offers.
func selectPeerRelayOffers(offers []link.RelayOffer, filter func(link.RelayOffer) bool) []link.RelayOffer {
	var (
		inRoom []link.RelayOffer
		amp    []link.RelayOffer
	)
	for _, off := range offers {
		if filter != nil && !filter(off) {
			continue
		}
		if off.Amp {
			if len(amp) < maxPeerRelays {
				amp = append(amp, off)
			}
		} else {
			if len(inRoom) < maxPeerRelays {
				inRoom = append(inRoom, off)
			}
		}
	}
	out := make([]link.RelayOffer, 0, len(inRoom)+len(amp))
	out = append(out, inRoom...)
	out = append(out, amp...)
	return out
}

// extractPeerRelayOffers validates a signaling reply and logs a distinguishable
// peer-relay: line on any failure branch. Non-exit mode appends " (using the relay)"
// because it falls back to the central relay and keeps up to maxPeerRelays
// in-room offers AND up to maxPeerRelays amp offers (after filtering out
// skipped relays) so in-room offers never crowd out amp offers. Exit mode has
// no central-relay fallback and filters offers to Amp == true.
func (r *runner) extractPeerRelayOffers(pr peerRelayResp, run *raceRun) ([]link.RelayOffer, bool) {
	suffix := ""
	if !r.exitMode && (run == nil || run.allowRelay) {
		suffix = " (using the relay)"
	}
	if pr.err != nil {
		r.dbg("peer-relay: signaling error: %v%s", pr.err, suffix)
		return nil, false
	}
	if !pr.resp.OK {
		r.dbg("peer-relay: signaling rejected: %s%s", relayRespErrText(pr.resp), suffix)
		return nil, false
	}
	if len(pr.resp.Relays) == 0 {
		r.dbg("peer-relay: no relay offered%s", suffix)
		return nil, false
	}
	offers := selectPeerRelayOffers(pr.resp.Relays, func(off link.RelayOffer) bool {
		if r.exitMode && !off.Amp {
			return false
		}
		if run != nil && run.shouldSkipPeerRelay(off.Name) {
			r.dbg("peer-relay: skipping relay %s", off.Name)
			return false
		}
		return true
	})
	if len(offers) == 0 {
		if r.exitMode {
			r.dbg("peer-relay: no amp relay offered for exit")
		} else {
			r.dbg("peer-relay: no eligible relay offered%s", suffix)
		}
		return nil, false
	}
	return offers, true
}

// resolveExitPeerRelay waits for a peer-relay signaling answer in exit mode
// until ctx is done (without cutting the wait at peerRelayWindow, since exit
// mode has no central-relay fallback). On transient signaling failures (error,
// !OK, or no external offers), it re-fires signaling via resignal up to
// exitPeerRelayMaxResignals times with exitPeerRelayRetryBackoff between
// attempts.
func (r *runner) resolveExitPeerRelay(ctx context.Context, prCh <-chan peerRelayResp, resignal func(context.Context) <-chan peerRelayResp, run *raceRun, window time.Duration) ([]link.RelayOffer, time.Time, bool) {
	ch := prCh
	for attempt := 0; ; attempt++ {
		select {
		case pr := <-ch:
			if offers, ok := r.extractPeerRelayOffers(pr, run); ok {
				return offers, time.Now().Add(window), true
			}
			if resignal == nil || attempt >= exitPeerRelayMaxResignals || ctx.Err() != nil {
				return nil, time.Time{}, false
			}
			if !sleepCtx(ctx, exitPeerRelayRetryBackoff) {
				r.dbg("peer-relay: no signaling answer before dial context ended")
				return nil, time.Time{}, false
			}
			ch = resignal(ctx)
		case <-ctx.Done():
			r.dbg("peer-relay: no signaling answer before dial context ended")
			return nil, time.Time{}, false
		}
	}
}

// resolvePeerRelay waits (bounded by peerRelayWindow in non-exit mode, or until
// ctx is done in exit mode) for the peer-relay signaling answer and reports the
// offers to dial. ok=false means no eligible relay was offered or the wait
// timed out / ended. deadline is computed once the signaling answer arrives
// with offers (a full peerRelayWindow from that point), so holdPeerRelay gives
// dialPeerRelays the full peerRelayWindow instead of peerRelayWindow minus the
// signaling RTT.
func (r *runner) resolvePeerRelay(ctx context.Context, prCh <-chan peerRelayResp, resignal func(context.Context) <-chan peerRelayResp, run *raceRun) (offers []link.RelayOffer, deadline time.Time, ok bool) {
	window := r.peerRelayWindow()
	if r.exitMode {
		return r.resolveExitPeerRelay(ctx, prCh, resignal, run, window)
	}
	timer := time.NewTimer(window)
	defer timer.Stop()
	select {
	case pr := <-prCh:
		offers, ok = r.extractPeerRelayOffers(pr, run)
		if !ok {
			return nil, time.Time{}, false
		}
		return offers, time.Now().Add(window), true
	case <-timer.C:
		suffix := ""
		if run == nil || run.allowRelay {
			suffix = " (using the relay)"
		}
		r.dbg("peer-relay: no signaling answer within %s%s", window, suffix)
		return nil, time.Time{}, false
	case <-ctx.Done():
		return nil, time.Time{}, false
	}
}

// dialPeerRelays dials every offered in-room relay in parallel (each on its own
// leg), so the first one to answer wins the race. It returns the number of
// offers launched after applying any skipPeerRelay filter.
func (r *runner) dialPeerRelays(ctx context.Context, offers []link.RelayOffer, ch chan<- *winner, cnt *counter, run *raceRun) int {
	launched := 0
	for _, off := range offers {
		if r.exitMode && !off.Amp {
			r.dbg("peer-relay: skipping non-amp relay %s in exit mode", off.Name)
			continue
		}
		if run != nil && run.shouldSkipPeerRelay(off.Name) {
			r.dbg("peer-relay: skipping relay %s", off.Name)
			continue
		}
		r.launchPeerRelay(ctx, off, ch, cnt, run)
		launched++
	}
	return launched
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

// launchPeerRelay dials one in-room relay R in parallel: for each usable
// candidate of R it completes the 3-way anti-amplification Geneve bind
// (BindReq → BindChallenge → BindAnswer) and immediately pipelines an
// end-to-end rung-3 QUIC handshake to target B over the virtual Geneve
// transport (pinning B's host key, presenting B's one-time PunchToken, and
// reusing B's 0-RTT session ticket when cached). A host candidate is bounded
// by lanDialTimeout, and a blind srflx dial that cannot plausibly land is
// skipped (see peerRelayTargetTimeout) so an unreachable relay fails fast.
func (r *runner) launchPeerRelay(ctx context.Context, off link.RelayOffer, ch chan<- *winner, cnt *counter, run *raceRun) {
	if r.exitMode && !off.Amp {
		r.dbg("peer-relay %s: skipping non-amp offer in exit mode", off.Name)
		return
	}
	pub, err := parseHostKey(off.TargetHostKey)
	if err != nil || off.VNI == 0 || off.VNI > link.GeneveMaxVNI || off.Token == "" || off.PunchToken == "" {
		r.dbg("peer-relay %s: bad offer: %v", off.Name, err)
		return
	}
	r.dbg("peer-relay: dialing %s (vni=%d, %d candidate(s))", off.Name, off.VNI, len(off.Candidates))
	var tlsx *tls.Config
	if r.exitMode {
		tlsx = pinTLSExit(pub, off.PunchToken)
	} else {
		cache := r.ticketCacheFor(pub)
		tlsx = pinTLSDirectCached(pub, off.PunchToken, r.directFlags(), cache)
	}
	// Keep allow0RTT=false during runRace (matching all other unverified
	// candidates): bindGeneve only proves A ↔ R reachability, not R ↔ B. Using
	// DialEarly here would return before any packet arrives from B, letting a
	// dead R1 → B path false-win the race over a live R2 or central relay.
	// Keeping cache attached on tlsx still performs TLS 1.3 session resumption
	// and refreshes B's tickets while verifying A→R→B→R→A end-to-end.
	const allow0RTT = false
	offerCands := r.preparePeerRelayCandidates(ctx, off.Candidates)
	for _, c := range orderCandidates(offerCands) {
		timeout, ok := peerRelayTargetTimeout(r.srflx, offerCands, c)
		if !ok {
			r.dbg("peer-relay %s: skipping unreachable %s candidate %s", off.Name, c.Type, c.Host)
			continue
		}
		r.launchPeerRelayCandidate(ctx, off.Name, off.Amp, c, off.VNI, off.Token, tlsx, timeout, allow0RTT, ch, cnt, run)
	}
}

func (r *runner) launchPeerRelayCandidate(ctx context.Context, relayName string, isAmp bool, c link.Candidate, vni uint32, bindToken string, tlsx *tls.Config, timeout time.Duration, allow0RTT bool, ch chan<- *winner, cnt *counter, run *raceRun) {
	actx, acancel := context.WithTimeout(ctx, timeout)
	a := run.register(acancel)
	if cnt != nil {
		cnt.launch()
	}
	go r.probePeerRelay(actx, a, relayName, isAmp, c, vni, bindToken, tlsx, allow0RTT, ch, cnt, run)
}

func (r *runner) probePeerRelay(ctx context.Context, a *attempt, relayName string, isAmp bool, c link.Candidate, vni uint32, bindToken string, tlsx *tls.Config, allow0RTT bool, ch chan<- *winner, cnt *counter, run *raceRun) {
	if cnt != nil {
		defer cnt.finish()
	}
	w, err := r.dialPeerRelayWinner(ctx, relayName, isAmp, c, vni, bindToken, tlsx, func(qc *quic.Conn) { a.quic.Store(qc) }, allow0RTT)
	if err != nil {
		if !(errors.Is(err, context.Canceled) && (ctx.Err() != nil || (run != nil && run.chosen.Load() != nil))) {
			r.dbg("probe peer-relay %s: %v", c.Host, err)
		}
		return
	}
	if run != nil && run.acceptDirect != nil && w.handshakeLost > 0 {
		run.rejected.Add(1)
		r.dbg("upgrade: rejected lossy peer-relay %s (%s, lost=%d)", relayName, c.Host, w.handshakeLost)
		w.close()
		return
	}
	if run.chosen.Load() != nil {
		w.close()
		return
	}
	if !run.claimWinner(a, w, ch) {
		w.close()
		return
	}
}

func (r *runner) dialPeerRelayWinner(ctx context.Context, relayName string, isAmp bool, c link.Candidate, vni uint32, bindToken string, tlsx *tls.Config, onConn func(*quic.Conn), allow0RTT bool) (*winner, error) {
	if (r.relayQUICTransport() == nil && r.dialFn == nil) || tlsx == nil {
		return nil, errors.New("no transport")
	}
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return nil, err
	}
	ap, ok := geneve.UDPAddrPort(addr)
	if !ok {
		return nil, errors.New("invalid relay address")
	}
	r.reportPeerEndpoint(ap.Addr())
	if r.dialFn == nil {
		cancelBind, err := r.bindGeneve(ctx, addr, vni, bindToken)
		if err != nil {
			return nil, err
		}
		defer cancelBind()
		stopBindCancel := context.AfterFunc(ctx, cancelBind)
		defer stopBindCancel()
	}
	gaddr := geneve.NewAddr(ap, vni)
	var qconn *quic.Conn
	if r.dialFn != nil {
		qconn, err = r.dialFn(ctx, gaddr, tlsx, relayQUICConfig())
	} else {
		qconn, err = r.dialRelayQUIC(ctx, gaddr, tlsx, relayQUICConfig(), allow0RTT)
	}
	if err != nil {
		return nil, err
	}
	if onConn != nil {
		onConn(qconn)
	}
	if r.exitMode {
		var hsLost uint64
		if qconn != nil && qconn.ConnectionState().TLS.HandshakeComplete {
			hsLost = qconn.ConnectionStats().PacketsLost
		}
		return &winner{kind: "peer-relay", relayName: relayName, amp: isAmp, qconn: qconn, peerIP: ap.Addr(), handshakeLost: hsLost}, nil
	}
	qc := qconn
	qconn, pipe, err := openDirectRung3(ctx, qconn, allow0RTT && tlsx.ClientSessionCache != nil)
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		if qc != qconn {
			_ = qc.CloseWithError(0, "")
		}
		return nil, err
	}
	var hsLost uint64
	if qconn != nil && qconn.ConnectionState().TLS.HandshakeComplete {
		hsLost = qconn.ConnectionStats().PacketsLost
	}
	// The elapsed time around the QUIC dial is the TLS handshake plus the
	// relay-side pairing — the Geneve bind/pair for this VNI — not one steady
	// path round trip (~4x the path RTT), so it is not a 1-RTT sample. Report no
	// sample at dial, exactly like the central-relay winner: the first value
	// published for the path is the live session's own end-to-end sample
	// (resume Config.OnRTT → reportLiveRTT), the same 1-RTT sample the
	// peer-relay acceptance path uses at upgrade.go:500-505.
	return &winner{kind: "peer-relay", relayName: relayName, amp: isAmp, rw: pipe, peerIP: ap.Addr(), handshakeLost: hsLost}, nil
}

// peerRelayTargetTimeout bounds one peer-relay (R) candidate dial and reports
// whether it is worth attempting at all. A host candidate uses the short LAN
// timeout: a same-LAN R answers in milliseconds, so waiting the full 4s WAN
// timeout per candidate only stalls the route. A blind srflx dial is skipped
// (ok=false) when it cannot plausibly land: the caller has no srflx of its own,
// is not on R's subnet, and R advertises no public IP (its host IP is not one of
// its srflx IPs) — an unreachable cone-NAT relay then fails fast instead of
// stalling ~4.4s. Everything else keeps the standard candidate timeout.
func peerRelayTargetTimeout(callerSrflx *link.Candidate, offerCands []link.Candidate, c link.Candidate) (time.Duration, bool) {
	switch c.Type {
	case "host":
		if isPublicCandidate(c) {
			return candidateDialTimeout, true
		}
		return lanDialTimeout, true
	case "srflx":
		if isIPv6Candidate(c) {
			return candidateDialTimeout, true
		}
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
func relayHasPublicIP(cands []link.Candidate) bool {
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
