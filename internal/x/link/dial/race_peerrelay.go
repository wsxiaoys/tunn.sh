package dial

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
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

// peerRelayStream carries trickle peer-relay/AMP offers as the server arms
// them, followed by the terminal signaling response once the stream ends.
//
// Invariant: streamPeerRelay writes the terminal peerRelayResp to done BEFORE
// closing offers, so once a consumer observes offers closed (!ok), reading from
// done is immediately ready with all previously emitted offers already drained.
type peerRelayStream struct {
	offers chan link.RelayOffer
	done   chan peerRelayResp
}

// startPeerRelayStream fires peer-relay/AMP signaling in the background and
// returns a stream that yields offers incrementally as they arrive. It offers
// the caller's own candidates so the server can rank relays by proximity and R
// can spray its probes back.
func (r *runner) startPeerRelayStream(ctx context.Context, cands []link.Candidate, exclude []string) *peerRelayStream {
	s := &peerRelayStream{
		offers: make(chan link.RelayOffer, 32),
		done:   make(chan peerRelayResp, 1),
	}
	go r.streamPeerRelay(ctx, s, cands, exclude)
	return s
}

func (r *runner) streamPeerRelay(ctx context.Context, s *peerRelayStream, cands []link.Candidate, exclude []string) {
	if r.transport == nil {
		s.done <- peerRelayResp{err: errors.New("no relay transport")}
		close(s.offers)
		return
	}
	req := link.RelayReq{
		Version:    1,
		Candidates: cands,
		Exit:       r.exitMode,
		Exclude:    exclude,
	}
	emitOffer := func(off link.RelayOffer) bool {
		if off.Amp {
			for _, c := range off.Candidates {
				r.reportPeerEndpointHost(c.Host)
			}
		}
		select {
		case s.offers <- off:
			return true
		case <-ctx.Done():
			return false
		}
	}
	var (
		resp link.RelayResp
		err  error
	)
	if st, ok := r.transport.(link.RelayStreamTransport); ok {
		resp, err = st.RelayStream(ctx, req, emitOffer)
	} else {
		resp, err = r.transport.Relay(ctx, req)
		if err == nil && resp.OK {
			for _, off := range resp.Relays {
				if !emitOffer(off) {
					break
				}
			}
		}
	}
	s.done <- peerRelayResp{resp: resp, err: err}
	close(s.offers)
}

// peerRelayOfferGate enforces independent per-group caps (maxPeerRelays
// in-room offers AND maxPeerRelays AMP offers) incrementally across streamed
// frames so early in-room offers never crowd out later-arriving AMP offers.
type peerRelayOfferGate struct {
	inRoom int
	amp    int
}

func (g *peerRelayOfferGate) canAccept(off link.RelayOffer, run *raceRun, dbg func(string, ...any)) bool {
	if run != nil && run.shouldSkipPeerRelay(off.Name) {
		if dbg != nil {
			dbg("peer-relay: skipping relay %s", off.Name)
		}
		return false
	}
	if off.Amp {
		return g.amp < maxPeerRelays
	}
	return g.inRoom < maxPeerRelays
}

func (g *peerRelayOfferGate) accept(off link.RelayOffer) {
	if off.Amp {
		g.amp++
		return
	}
	g.inRoom++
}

// selectPeerRelayOffers keeps up to maxPeerRelays in-room offers AND up to
// maxPeerRelays amp offers (preserving each group's relative order), so
// in-room offers never crowd out amp offers.
func selectPeerRelayOffers(offers []link.RelayOffer, filter func(link.RelayOffer) bool) []link.RelayOffer {
	var (
		inRoom []link.RelayOffer
		amp    []link.RelayOffer
		gate   peerRelayOfferGate
	)
	for _, off := range offers {
		if filter != nil && !filter(off) {
			continue
		}
		if !gate.canAccept(off, nil, nil) {
			continue
		}
		gate.accept(off)
		if off.Amp {
			amp = append(amp, off)
		} else {
			inRoom = append(inRoom, off)
		}
	}
	out := make([]link.RelayOffer, 0, len(inRoom)+len(amp))
	out = append(out, inRoom...)
	out = append(out, amp...)
	return out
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

// shouldResignalExitPeerRelay reports whether a zero-offer exit peer-relay
// signaling result is a transient/transport error worth retrying. Deterministic
// no_relay responses, definitive server refusals, and OK responses with no
// eligible offers stop immediately without retrying.
func shouldResignalExitPeerRelay(pr peerRelayResp) bool {
	if pr.err != nil {
		code := link.ErrorCode(pr.err)
		if code == link.ErrCodeNoRelay || link.IsDefinitiveRefusalCode(code) {
			return false
		}
		return true
	}
	if !pr.resp.OK {
		if pr.resp.Code == link.ErrCodeNoRelay || link.IsDefinitiveRefusalCode(pr.resp.Code) {
			return false
		}
		return true
	}
	return false
}

// consumePeerRelayStream drains one trickle signaling stream, dialing each
// eligible offer immediately as it arrives while enforcing independent in-room
// and AMP caps.
//
// signalTimeout bounds the wait for the first eligible offer (0 = follow ctx).
// holdWindow, when true (sequential race() before starting central relay),
// holds the stage open for a full r.peerRelayWindow() starting when the first
// eligible offer is launched.
func (r *runner) consumePeerRelayStream(
	ctx context.Context,
	s *peerRelayStream,
	signalTimeout time.Duration,
	holdWindow bool,
	ch chan<- *winner,
	cnt *counter,
	run *raceRun,
	deliver func(*attempt, *winner),
) (launched int, received int, pr peerRelayResp, timedOut bool) {
	if s == nil {
		return 0, 0, peerRelayResp{}, false
	}
	var (
		gate         peerRelayOfferGate
		prStage      = newStageTracker()
		sigTimer     *time.Timer
		sigC         <-chan time.Time
		holdTimer    *time.Timer
		holdC        <-chan time.Time
		holdDeadline time.Time
		window       = r.peerRelayWindow()
	)
	if signalTimeout > 0 {
		sigTimer = time.NewTimer(signalTimeout)
		defer sigTimer.Stop()
		sigC = sigTimer.C
	}
	defer func() {
		if holdTimer != nil {
			holdTimer.Stop()
		}
	}()

	for {
		select {
		case off, ok := <-s.offers:
			if !ok {
				pr = <-s.done
				prStage.seal()
				if launched > 0 && holdWindow && !holdDeadline.IsZero() {
					r.holdPeerRelay(ctx, holdDeadline, prStage.done)
				}
				return launched, received, pr, false
			}
			received++
			if !gate.canAccept(off, run, r.dbg) {
				continue
			}
			if r.launchPeerRelayOpts(ctx, off, ch, cnt, run, prStage, deliver) {
				gate.accept(off)
				launched++
				if launched == 1 {
					if sigTimer != nil {
						sigTimer.Stop()
						sigC = nil
					}
					if holdWindow && window > 0 {
						holdDeadline = time.Now().Add(window)
						holdTimer = time.NewTimer(window)
						holdC = holdTimer.C
					}
				}
			}
		case <-sigC:
			return launched, received, peerRelayResp{}, true
		case <-holdC:
			return launched, received, peerRelayResp{}, false
		case <-ctx.Done():
			return launched, received, peerRelayResp{}, false
		}
	}
}

// peerRelayStage consumes streamed peer-relay and AMP offers from prStream and
// dials each eligible offer immediately upon arrival.
//
// In legacy sequential mode (holdWindow=true, signalTimeout=r.peerRelayWindow()),
// signaling before the first eligible offer is bounded by signalTimeout and a
// successful offer holds the stage open for a full peerRelayWindow before the
// central relay starts. In relayFirst, upgradeLoop, downgrade, and exit modes,
// signalTimeout=0 follows ctx and holdWindow=false lets races finish as soon as
// a winner settles or all streamed attempts fail via cnt.done.
//
// In exit mode, deterministic no_relay replies stop immediately while transient
// or transport signaling errors retry up to exitPeerRelayMaxResignals times via
// resignal.
func (r *runner) peerRelayStage(
	ctx context.Context,
	prStream *peerRelayStream,
	resignal func(context.Context) *peerRelayStream,
	signalTimeout time.Duration,
	holdWindow bool,
	ch chan<- *winner,
	cnt *counter,
	run *raceRun,
) {
	r.peerRelayStageDeliver(ctx, prStream, resignal, signalTimeout, holdWindow, ch, cnt, run, nil)
}

func (r *runner) peerRelayStageDeliver(
	ctx context.Context,
	prStream *peerRelayStream,
	resignal func(context.Context) *peerRelayStream,
	signalTimeout time.Duration,
	holdWindow bool,
	ch chan<- *winner,
	cnt *counter,
	run *raceRun,
	deliver func(*attempt, *winner),
) {
	if prStream == nil {
		return
	}
	suffix := ""
	if !r.exitMode && (run == nil || run.allowRelay) {
		suffix = " (using the relay)"
	}
	stream := prStream
	for attempt := 0; ; attempt++ {
		launched, received, pr, timedOut := r.consumePeerRelayStream(ctx, stream, signalTimeout, holdWindow, ch, cnt, run, deliver)
		if launched > 0 {
			return
		}
		if ctx.Err() != nil {
			if r.exitMode && (run == nil || run.chosen.Load() == nil) {
				r.dbg("peer-relay: no signaling answer before dial context ended")
			}
			return
		}
		if timedOut {
			r.dbg("peer-relay: no signaling answer within %s%s", signalTimeout, suffix)
			return
		}
		switch {
		case pr.err != nil:
			r.dbg("peer-relay: signaling error: %v%s", pr.err, suffix)
		case !pr.resp.OK:
			r.dbg("peer-relay: signaling rejected: %s%s", relayRespErrText(pr.resp), suffix)
		case received == 0:
			r.dbg("peer-relay: no relay offered%s", suffix)
		default:
			r.dbg("peer-relay: no eligible relay offered%s", suffix)
		}
		if !r.exitMode || resignal == nil || attempt >= exitPeerRelayMaxResignals || !shouldResignalExitPeerRelay(pr) {
			return
		}
		if !sleepCtx(ctx, exitPeerRelayRetryBackoff) {
			r.dbg("peer-relay: no signaling answer before dial context ended")
			return
		}
		stream = resignal(ctx)
	}
}

// holdPeerRelay keeps the peer-relay stage open until deadline (its window),
// exiting immediately if all launched peer-relay probes fail (stageDone closes)
// or ctx cancels, so a working peer relay keeps the relay data-plane empty
// without stalling when every offered relay already failed.
func (r *runner) holdPeerRelay(ctx context.Context, deadline time.Time, stageDone <-chan struct{}) {
	if stageDone != nil {
		select {
		case <-stageDone:
			return
		default:
		}
	}
	wait := time.Until(deadline)
	if wait <= 0 {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-stageDone:
	case <-ctx.Done():
	}
}

// launchPeerRelayOpts dials one peer-relay or AMP relay R in parallel: for each
// usable candidate of R it completes the 3-way anti-amplification Geneve bind
// (BindReq → BindChallenge → BindAnswer) and immediately pipelines an
// end-to-end rung-3 QUIC handshake to target B over the virtual Geneve
// transport (pinning B's host key, presenting B's one-time PunchToken, and
// reusing B's 0-RTT session ticket when cached). A host candidate is bounded
// by lanDialTimeout, and a blind srflx dial that cannot plausibly land is
// skipped (see peerRelayTargetTimeout) so an unreachable relay fails fast.
// It returns true if at least one candidate dial was launched.
func (r *runner) launchPeerRelayOpts(ctx context.Context, off link.RelayOffer, ch chan<- *winner, cnt *counter, run *raceRun, stage *stageTracker, deliver func(*attempt, *winner)) bool {
	pub, err := link.ParseEd25519HostKey(off.TargetHostKey)
	if err != nil || off.VNI == 0 || off.VNI > link.GeneveMaxVNI || off.Token == "" || off.PunchToken == "" {
		r.dbg("peer-relay %s: bad offer: %v", off.Name, err)
		return false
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
	guard := newPeerRelayUnbindGuard(&r.udpTransport, off.VNI, off.Token)
	defer guard.doneAttempt()
	launched := false
	allowBlindSRFLX := off.Amp || (run != nil && run.allowBlindPeerRelaySRFLX)
	var callerSrflx *link.Candidate
	if run != nil {
		callerSrflx = run.callerSrflx
	} else {
		callerSrflx = r.srflx
	}
	for _, c := range orderCandidates(offerCands) {
		timeout, ok := peerRelayTargetTimeoutOpts(callerSrflx, offerCands, c, allowBlindSRFLX, r.lanDialTimeout())
		if !ok {
			r.dbg("peer-relay %s: skipping unreachable %s candidate %s", off.Name, c.Type, c.Host)
			continue
		}
		r.launchPeerRelayCandidate(ctx, off.Name, off.Amp, c, off.VNI, off.Token, tlsx, timeout, allow0RTT, ch, cnt, run, guard, stage, deliver)
		launched = true
	}
	return launched
}

type peerRelayUnbindTarget struct {
	bundle *udpBundle
	addr   *net.UDPAddr
}

// peerRelayBindFallbackDelay bounds how long sibling candidates of the same
// RelayOffer (same relay R and VNI slot) wait before attempting a fallback
// Geneve bind when the first bound candidate stalls in QUIC. Keeping only one
// candidate actively binding/handshaking per (R, VNI) prevents a sibling
// candidate on another local interface/IP family from issuing a fresh BindReq
// and overwriting R's single addrA forwarding slot mid-handshake or post-win.
const peerRelayBindFallbackDelay = 300 * time.Millisecond

// peerRelayUnbindGuard coordinates GeneveUnbind and active Geneve bind
// ownership across parallel candidate dials belonging to one RelayOffer (one
// shared VNI/Token on one relay). Because all candidates target the same VNI
// slot on the relay, an individual candidate that fails, times out, or is
// canceled when a sibling wins must not emit GeneveUnbind while any sibling
// attempt is still in flight or any winning connection for the offer is still
// open. GeneveUnbind is emitted once when both inFlight == 0 and owners == 0.
type peerRelayUnbindGuard struct {
	udp       *udpTransport
	vni       uint32
	bindToken string
	sendFn    func(target peerRelayUnbindTarget, vni uint32, token string) // optional override for tests

	mu          sync.Mutex
	inFlight    int
	owners      int
	targets     []peerRelayUnbindTarget
	seen        map[netip.AddrPort]struct{}
	won         bool
	active      bool
	activeDone  chan struct{}
	activeSeq   uint64
	nextBindID  uint64
	bindCancels map[uint64]context.CancelFunc
}

func newPeerRelayUnbindGuard(u *udpTransport, vni uint32, bindToken string) *peerRelayUnbindGuard {
	return &peerRelayUnbindGuard{
		udp:       u,
		vni:       vni,
		bindToken: bindToken,
		// Sentinel count held while launchPeerRelay iterates candidates so a
		// fast-failing first candidate cannot trigger unbind before siblings
		// are registered.
		inFlight: 1,
	}
}

// newProbePeerRelayUnbindGuard constructs a guard with inFlight == 0 for
// Prober.PeerRelayTargets, where callers may inspect targets without dialing
// them or dial a single target directly. Concurrent multi-target racers hold a
// batch sentinel via BeginProbeRace.
func newProbePeerRelayUnbindGuard(u *udpTransport, vni uint32, bindToken string) *peerRelayUnbindGuard {
	return &peerRelayUnbindGuard{
		udp:       u,
		vni:       vni,
		bindToken: bindToken,
	}
}

func (g *peerRelayUnbindGuard) addAttempt() {
	g.mu.Lock()
	g.inFlight++
	g.mu.Unlock()
}

func (g *peerRelayUnbindGuard) recordBoundLocked(bundle *udpBundle, addr *net.UDPAddr, ap netip.AddrPort) {
	key := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	if g.seen == nil {
		g.seen = make(map[netip.AddrPort]struct{}, 2)
	}
	if _, dup := g.seen[key]; !dup {
		g.seen[key] = struct{}{}
		g.targets = append(g.targets, peerRelayUnbindTarget{bundle: bundle, addr: addr})
	}
}

func (g *peerRelayUnbindGuard) recordBound(bundle *udpBundle, addr *net.UDPAddr, ap netip.AddrPort) {
	g.mu.Lock()
	g.recordBoundLocked(bundle, addr, ap)
	g.mu.Unlock()
}

func (g *peerRelayUnbindGuard) registerBind(cancel context.CancelFunc) (id uint64, ok bool, waitCh <-chan struct{}, seq uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.won {
		return 0, false, nil, 0
	}
	if g.active {
		return 0, false, g.activeDone, g.activeSeq
	}
	g.nextBindID++
	id = g.nextBindID
	if g.bindCancels == nil {
		g.bindCancels = make(map[uint64]context.CancelFunc, 4)
	}
	g.bindCancels[id] = cancel
	return id, true, nil, 0
}

func (g *peerRelayUnbindGuard) unregisterBind(id uint64) {
	g.mu.Lock()
	delete(g.bindCancels, id)
	g.mu.Unlock()
}

func (g *peerRelayUnbindGuard) drainBindCancelsLocked() []context.CancelFunc {
	if len(g.bindCancels) == 0 {
		return nil
	}
	cancels := make([]context.CancelFunc, 0, len(g.bindCancels))
	for id, fn := range g.bindCancels {
		cancels = append(cancels, fn)
		delete(g.bindCancels, id)
	}
	return cancels
}

func (g *peerRelayUnbindGuard) claimActive(id uint64, bundle *udpBundle, addr *net.UDPAddr, ap netip.AddrPort) (release func(), ok bool, waitCh <-chan struct{}, seq uint64) {
	g.mu.Lock()
	delete(g.bindCancels, id)
	if g.won {
		g.mu.Unlock()
		return nil, false, nil, 0
	}
	if g.active {
		ch, s := g.activeDone, g.activeSeq
		g.mu.Unlock()
		return nil, false, ch, s
	}
	g.active = true
	g.activeSeq++
	mySeq := g.activeSeq
	ch := make(chan struct{})
	g.activeDone = ch
	g.recordBoundLocked(bundle, addr, ap)
	cancels := g.drainBindCancelsLocked()
	g.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			g.releaseActiveIf(mySeq)
		})
	}
	return release, true, nil, mySeq
}

func (g *peerRelayUnbindGuard) releaseActiveIf(seq uint64) {
	g.mu.Lock()
	if !g.won && g.active && g.activeSeq == seq {
		g.active = false
		close(g.activeDone)
		g.activeDone = nil
	}
	g.mu.Unlock()
}

func (g *peerRelayUnbindGuard) waitFallback(ctx context.Context, waitCh <-chan struct{}, seq uint64) error {
	if waitCh == nil {
		return context.Canceled
	}
	timer := time.NewTimer(peerRelayBindFallbackDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-waitCh:
		return nil
	case <-timer.C:
		g.releaseActiveIf(seq)
		return nil
	}
}

func (g *peerRelayUnbindGuard) acquireOwner() func() {
	g.mu.Lock()
	g.owners++
	g.won = true
	if g.active && g.activeDone != nil {
		g.active = false
		close(g.activeDone)
		g.activeDone = nil
	}
	cancels := g.drainBindCancelsLocked()
	g.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			g.release(false)
		})
	}
}

func (g *peerRelayUnbindGuard) doneAttempt() {
	g.release(true)
}

func (g *peerRelayUnbindGuard) release(attempt bool) {
	var targets []peerRelayUnbindTarget
	g.mu.Lock()
	if attempt {
		g.inFlight--
	} else {
		g.owners--
	}
	if g.inFlight == 0 && g.owners == 0 && len(g.targets) > 0 {
		targets = g.targets
		g.targets = nil
		g.seen = nil
	}
	g.mu.Unlock()

	for _, tg := range targets {
		if g.sendFn != nil {
			g.sendFn(tg, g.vni, g.bindToken)
			continue
		}
		if tg.bundle != nil && tg.bundle.geneveBinder != nil {
			tg.bundle.geneveBinder.Unbind(tg.addr, g.vni, g.bindToken)
		} else if g.udp != nil {
			g.udp.unbindGeneve(tg.addr, g.vni, g.bindToken)
		}
	}
}

func (r *runner) launchPeerRelayCandidate(ctx context.Context, relayName string, isAmp bool, c link.Candidate, vni uint32, bindToken string, tlsx *tls.Config, timeout time.Duration, allow0RTT bool, ch chan<- *winner, cnt *counter, run *raceRun, guard *peerRelayUnbindGuard, stage *stageTracker, deliver func(*attempt, *winner)) {
	actx, acancel := context.WithTimeout(ctx, timeout)
	a := run.register(acancel)
	if cnt != nil {
		cnt.launch()
	}
	if guard != nil {
		guard.addAttempt()
	}
	stage.add()
	go r.probePeerRelay(actx, a, relayName, isAmp, c, vni, bindToken, tlsx, allow0RTT, ch, cnt, run, guard, stage, deliver)
}

func (r *runner) probePeerRelay(ctx context.Context, a *attempt, relayName string, isAmp bool, c link.Candidate, vni uint32, bindToken string, tlsx *tls.Config, allow0RTT bool, ch chan<- *winner, cnt *counter, run *raceRun, guard *peerRelayUnbindGuard, stage *stageTracker, deliver func(*attempt, *winner)) {
	defer stage.finish()
	if guard != nil {
		defer guard.doneAttempt()
	}
	if cnt != nil {
		defer cnt.finish()
	}
	w, err := r.dialPeerRelayWinner(ctx, relayName, isAmp, c, vni, bindToken, tlsx, func(qc *quic.Conn) { a.quic.Store(qc) }, allow0RTT, guard)
	if err != nil {
		if !(errors.Is(err, context.Canceled) && (ctx.Err() != nil || (run != nil && run.chosen.Load() != nil))) {
			r.dbg("probe peer-relay %s: %v", c.Host, err)
		}
		return
	}
	if run != nil && run.acceptDirect != nil && !run.acceptDirect(w) {
		run.rejected.Add(1)
		if run.onPeerRelayRejected != nil && relayName != "" {
			run.onPeerRelayRejected(relayName)
		}
		r.dbg("upgrade: rejected peer-relay %s (%s, cand=%s lost=%d)", relayName, c.Host, w.rtt, w.handshakeLost)
		w.close()
		return
	}
	if deliver != nil {
		deliver(a, w)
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

// bindGeneveGuarded runs the caller-side 3-way Geneve bind against addr for
// (vni, bindToken), coordinating through guard when non-nil so only one sibling
// candidate per RelayOffer actively binds and handshakes at a time. Callers
// must defer the returned cleanup function to stop background BindAnswer
// retries and release active bind ownership. When guard is nil, unbind is
// non-nil and callers must invoke it on error or attach it to pipe.onClose;
// when guard is non-nil, unbind is nil and callers acquire unbind ownership via
// guard.acquireOwner() once the session is established.
func (u *udpTransport) bindGeneveGuarded(ctx context.Context, addr *net.UDPAddr, ap netip.AddrPort, vni uint32, bindToken string, guard *peerRelayUnbindGuard) (cleanup func(), unbind func(), err error) {
	var (
		bundle        *udpBundle
		cancelBind    func()
		releaseActive func()
	)
	if guard != nil {
		for {
			bindCtx, cancelBindCtx := context.WithCancel(ctx)
			bindID, ok, waitCh, seq := guard.registerBind(cancelBindCtx)
			if !ok {
				cancelBindCtx()
				if err := guard.waitFallback(ctx, waitCh, seq); err != nil {
					return nil, nil, err
				}
				continue
			}
			bundle = u.currentBundle()
			cb, berr := u.bindGeneve(bindCtx, addr, vni, bindToken)
			cancelBindCtx()
			if berr != nil {
				guard.unregisterBind(bindID)
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				// If a sibling canceled our bindCtx upon winning bind,
				// loop and wait on guard instead of failing immediately.
				if errors.Is(berr, context.Canceled) {
					continue
				}
				return nil, nil, berr
			}
			rel, claimed, waitCh, seq := guard.claimActive(bindID, bundle, addr, ap)
			if !claimed {
				cb()
				if err := guard.waitFallback(ctx, waitCh, seq); err != nil {
					return nil, nil, err
				}
				continue
			}
			cancelBind = cb
			releaseActive = rel
			break
		}
	} else {
		bundle = u.currentBundle()
		cancelBind, err = u.bindGeneve(ctx, addr, vni, bindToken)
		if err != nil {
			return nil, nil, err
		}
		var unbindOnce sync.Once
		unbind = func() {
			unbindOnce.Do(func() {
				if bundle != nil && bundle.geneveBinder != nil {
					bundle.geneveBinder.Unbind(addr, vni, bindToken)
				} else {
					u.unbindGeneve(addr, vni, bindToken)
				}
			})
		}
	}
	stopBindCancel := context.AfterFunc(ctx, cancelBind)
	cleanup = func() {
		stopBindCancel()
		cancelBind()
		if releaseActive != nil {
			releaseActive()
		}
	}
	return cleanup, unbind, nil
}

func (r *runner) dialPeerRelayWinner(ctx context.Context, relayName string, isAmp bool, c link.Candidate, vni uint32, bindToken string, tlsx *tls.Config, onConn func(*quic.Conn), allow0RTT bool, guard *peerRelayUnbindGuard) (*winner, error) {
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
	var (
		bound  bool
		unbind func()
	)
	if r.dialFn == nil {
		bindCleanup, u, berr := r.bindGeneveGuarded(ctx, addr, ap, vni, bindToken, guard)
		if berr != nil {
			return nil, berr
		}
		defer bindCleanup()
		unbind = u
		bound = true
	}
	gaddr := geneve.NewAddr(ap, vni)
	dialStart := time.Now()
	var qconn *quic.Conn
	if r.dialFn != nil {
		qconn, err = r.dialFn(ctx, gaddr, tlsx, relayQUICConfig())
	} else {
		qconn, err = r.dialRelayQUIC(ctx, gaddr, tlsx, relayQUICConfig(), allow0RTT)
	}
	dialElapsed := time.Since(dialStart)
	if err != nil {
		if unbind != nil {
			unbind()
		}
		return nil, err
	}
	if onConn != nil {
		onConn(qconn)
	}
	rtt := quicHandshakeRTT(qconn, dialElapsed)
	if r.exitMode {
		onClose := unbind
		if bound && guard != nil {
			onClose = guard.acquireOwner()
		}
		var hsLost uint64
		if qconn != nil && qconn.ConnectionState().TLS.HandshakeComplete {
			hsLost = qconn.ConnectionStats().PacketsLost
		}
		return &winner{kind: "peer-relay", relayName: relayName, amp: isAmp, qconn: qconn, rtt: rtt, peerIP: ap.Addr(), handshakeLost: hsLost, onClose: onClose}, nil
	}
	qc := qconn
	qconn, pipe, err := openDirectRung3(ctx, qconn, allow0RTT && tlsx.ClientSessionCache != nil)
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		if qc != qconn {
			_ = qc.CloseWithError(0, "")
		}
		if unbind != nil {
			unbind()
		}
		return nil, err
	}
	if bound && guard != nil {
		pipe.onClose = guard.acquireOwner()
	} else {
		pipe.onClose = unbind
	}
	var hsLost uint64
	if qconn != nil && qconn.ConnectionState().TLS.HandshakeComplete {
		hsLost = qconn.ConnectionStats().PacketsLost
	}
	return &winner{kind: "peer-relay", relayName: relayName, amp: isAmp, rw: pipe, rtt: rtt, peerIP: ap.Addr(), handshakeLost: hsLost}, nil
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
	return peerRelayTargetTimeoutOpts(callerSrflx, offerCands, c, false, lanDialTimeout)
}

func peerRelayTargetTimeoutOpts(callerSrflx *link.Candidate, offerCands []link.Candidate, c link.Candidate, allowBlindSRFLX bool, lanTimeout time.Duration) (time.Duration, bool) {
	switch c.Type {
	case "host":
		if isPublicCandidate(c) {
			return candidateDialTimeout, true
		}
		if lanTimeout <= 0 {
			lanTimeout = lanDialTimeout
		}
		return lanTimeout, true
	case "srflx":
		if allowBlindSRFLX || isIPv6Candidate(c) {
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
