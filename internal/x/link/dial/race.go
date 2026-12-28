package dial

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
)

// stageTracker counts active probes launched within one race stage so a
// head-start or hold window exits immediately once every launched probe in
// that stage finishes.
type stageTracker struct {
	mu     sync.Mutex
	active int
	sealed bool
	closed bool
	done   chan struct{}
}

func newStageTracker() *stageTracker {
	return &stageTracker{done: make(chan struct{})}
}

func (s *stageTracker) add() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.active++
	s.mu.Unlock()
}

func (s *stageTracker) tryAdd() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.active++
	return true
}

func (s *stageTracker) finish() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.active--
	if s.sealed && s.active <= 0 && !s.closed {
		s.closed = true
		close(s.done)
	}
	s.mu.Unlock()
}

func (s *stageTracker) seal() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.sealed = true
	if s.active <= 0 && !s.closed {
		s.closed = true
		close(s.done)
	}
	s.mu.Unlock()
}

// sleepStage waits up to d, returning true early if stageDone closes (all
// probes in the stage finished) and false if ctx is canceled first.
func sleepStage(ctx context.Context, d time.Duration, stageDone <-chan struct{}) bool {
	if ctx.Err() != nil {
		return false
	}
	if stageDone != nil {
		select {
		case <-stageDone:
			return true
		default:
		}
	}
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-stageDone:
		return true
	case <-ctx.Done():
		return false
	}
}

// race dials the candidates in parallel and, after each stage's window with no
// winner, escalates: LAN head start → WAN punch window → in-room peer-relay
// window → relay fallback. The first path to become ready wins and every other
// attempt is closed.
func (r *runner) race(ctx context.Context, p peer) (*winner, error) {
	w, _, err := r.runRace(ctx, p, raceOpts{
		allowRelay:             true,
		allowPeerRelay:         true,
		peerRelaySignalTimeout: r.peerRelayWindow(),
	})
	return w, err
}

// raceRedial is race() for a resume redial: it skips peer-relay signaling and
// WAN-window delays so the central relay starts immediately after any local
// LAN head start, and parks the settled winner's route (deferRoute) until the
// transport is attached. See runner.parkRoute.
func (r *runner) raceRedial(ctx context.Context, p peer) (*winner, error) {
	rctx, cancel := context.WithTimeout(ctx, raceRedialTimeout)
	defer cancel()
	w, _, err := r.runRace(rctx, p, raceOpts{
		allowRelay:     true,
		allowPeerRelay: false,
		fastRelay:      true,
		deferRoute:     true,
	})
	return w, err
}

// maxDynamicPrflxProbes caps how many peer-reflexive (prflx) addresses observed
// via incoming PunchPing probes a single race will dynamically dial.
const maxDynamicPrflxProbes = 8

func validPrflxAddr(from net.Addr) (netip.AddrPort, bool) {
	ap, ok := udpAddrPort(from)
	if !ok || !ap.IsValid() || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() {
		return netip.AddrPort{}, false
	}
	return ap, true
}

// watchPrflx listens for peer-reflexive (prflx) addresses arriving on punchCh
// and invokes dial for up to maxDynamicPrflxProbes newly observed addresses.
// When unwatch is non-nil, watchPrflx owns the punch watcher lifetime and holds
// it open until ctx or stop closes before calling unwatch (even if canDial is
// false or the probe cap is reached). When reserve is non-nil, it is called
// before launched.mark so a carryover tracker cannot close between marking an
// address and launching its dial goroutine; release is called if the address
// was already launched. Returning false from dial stops watching immediately.
func (r *runner) watchPrflx(
	ctx context.Context,
	stop <-chan struct{},
	punchCh <-chan net.Addr,
	unwatch func(),
	launched *link.LaunchedSet,
	skipIPs map[netip.Addr]struct{},
	canDial bool,
	reserve func() (release func(), ok bool),
	dial func(ap netip.AddrPort, cand link.Candidate, kind string) bool,
) {
	if unwatch != nil {
		defer unwatch()
	}
	if !canDial {
		select {
		case <-ctx.Done():
		case <-stop:
		}
		return
	}
	prflxCount := 0
	for {
		if prflxCount >= maxDynamicPrflxProbes {
			if unwatch == nil {
				return
			}
			select {
			case <-ctx.Done():
			case <-stop:
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case from := <-punchCh:
			ap, ok := validPrflxAddr(from)
			if !ok {
				continue
			}
			if len(skipIPs) > 0 {
				if _, excluded := skipIPs[ap.Addr().Unmap()]; excluded {
					continue
				}
			}
			var release func()
			if reserve != nil {
				var ok bool
				release, ok = reserve()
				if !ok {
					return
				}
			}
			if !launched.Mark(ap) {
				if release != nil {
					release()
				}
				continue
			}
			cand := link.Candidate{Type: "prflx", Host: ap.Addr().String(), Port: int(ap.Port())}
			kind := directKindFor(cand)
			if !dial(ap, cand, kind) {
				if release != nil {
					release()
				}
				return
			}
			prflxCount++
		}
	}
}

// raceMode is race with an explicit policy: allowRelay false omits the central
// relay fallback (the background upgrade races only direct and peer-relay
// paths, since the session already rides a relay) and lets the caller's
// bounded context end the race instead of a relay-start signal; allowPeerRelay
// false omits the peer-relay stage too; eagerPeerRelay starts the peer-relay
// stage concurrently with direct at t=0 instead of holding it behind the LAN
// head start and WAN window. Only upgrades from the central relay (pathRelay)
// set eagerPeerRelay: on pathPeerRelay it stays false so a fast in-room peer
// relay that fails lateral hysteresis cannot win at t=0 and starve a slower
// reachable direct upgrade.
func (r *runner) raceMode(ctx context.Context, p peer, allowRelay, allowPeerRelay, eagerPeerRelay bool) (*winner, error) {
	w, _, err := r.runRace(ctx, p, raceOpts{
		allowRelay:     allowRelay,
		allowPeerRelay: allowPeerRelay,
		eagerPeerRelay: eagerPeerRelay,
	})
	return w, err
}

// runRace is the unified multi-stage transport race serving both sequential
// escalation (race / raceMode) and Relay-First carryover (relayFirstRace).
func (r *runner) runRace(ctx context.Context, p peer, opts raceOpts) (*winner, <-chan *winner, error) {
	raceCtx, cancelRace := context.WithCancel(ctx)
	defer cancelRace()

	// Snapshot the per-race material once, so a reconnect's later mutation of
	// r.token / r.tlsx cannot race a probe goroutine still winding down from
	// this race.
	token := r.token
	tlsx := r.tlsx

	var skipDirect netip.AddrPort
	if opts.skipDirectAddr.IsValid() {
		skipDirect = netip.AddrPortFrom(opts.skipDirectAddr.Addr().Unmap(), opts.skipDirectAddr.Port())
	}
	skipIPs := buildSkipIPSet(opts.skipDirectIPs)

	var dc directCandidates
	if !opts.peerRelayOnly {
		dc = r.prepareDirectCandidates(ctx, p.cands, r.srflx, r.noHairpin.Load())
		if skipDirect.IsValid() {
			dc.LAN = filterSkipDirectAddr(dc.LAN, skipDirect)
			dc.WANDirect = filterSkipDirectAddr(dc.WANDirect, skipDirect)
			dc.WANPunch = filterSkipDirectAddr(dc.WANPunch, skipDirect)
		}
		if len(skipIPs) > 0 {
			dc.LAN = filterSkipDirectIPs(dc.LAN, skipIPs)
			dc.WANDirect = filterSkipDirectIPs(dc.WANDirect, skipIPs)
			dc.WANPunch = filterSkipDirectIPs(dc.WANPunch, skipIPs)
		}
	}

	// Keep watchPunch(token) active for the race (reusing any watcher already
	// armed in learnPeerOpts so PunchPings arriving before the race starts are
	// answered with PunchPong and buffered for prflx dialing).
	var (
		punchCh      <-chan net.Addr
		unwatchPunch func()
	)
	if opts.peerRelayOnly {
		unwatchPunch = func() {}
	} else {
		punchCh, unwatchPunch = r.acquirePunchWatch(token)
	}

	lan := dc.LAN
	// Whether any LAN candidate is one the caller can actually reach on its own
	// link (same subnet, or loopback for a same-host node). A node on another
	// network still advertises its private host interfaces, so `lan` is almost
	// always non-empty; only a local match justifies the head start below.
	lanLocal := !opts.peerRelayOnly && hasLocalLan(netiface.List(), lan)
	wanDirect := dc.WANDirect
	wanPunch := dc.WANPunch
	wanUsable := !opts.peerRelayOnly && p.wan && len(wanPunch) > 0
	wantWan := !opts.peerRelayOnly && (wanUsable || len(wanDirect) > 0)
	wantReversePunch := !opts.peerRelayOnly && (r.srflx != nil || r.srflx6 != nil) && punchCh != nil && tlsx != nil
	peerRelay := opts.allowPeerRelay && r.peerRelayEnabled()
	wantDirectCarry := wantWan || wantReversePunch
	wantCarry := wantDirectCarry || peerRelay

	var (
		dt       *directTracker
		prCtx    context.Context
		prCancel context.CancelFunc
		handoff  bool
	)
	if opts.relayFirst {
		dt = newDirectTracker(r.sessionCtx(ctx), r.carryoverTimeout(), wantCarry)
		defer func() {
			if !handoff {
				dt.cancel()
			}
		}()
		if peerRelay {
			prCtx, prCancel = context.WithCancel(dt.ctx)
		}
	}

	ch := make(chan *winner, 8)
	cnt := newCounter()
	run := r.newRace()
	if opts.relayFirst {
		run.carryBundle = r.currentBundle()
	}
	run.allowRelay = opts.allowRelay
	run.acceptDirect = opts.acceptDirect
	run.onPeerRelayRejected = opts.onPeerRelayRejected
	run.skipPeerRelays = normalizePeerRelaySet(opts.skipPeerRelays)
	run.allowBlindPeerRelaySRFLX = opts.peerRelayOnly
	run.lossyNotify = make(chan struct{}, 1)

	lanStage := newStageTracker()
	wanStage := newStageTracker()
	var directStage *stageTracker
	if opts.deferPeerRelayForDirect {
		directStage = newStageTracker()
		run.deferPeerRelay = true
		run.directStageDone = directStage.done
		run.peerRelayNotify = make(chan struct{}, 1)
	}

	launched := link.NewLaunchedSet()
	if skipDirect.IsValid() {
		launched.Mark(skipDirect)
	}

	for _, c := range launched.Filter(orderCandidates(lan)) {
		r.launchProbeOpts(raceCtx, c, "direct", ch, token, tlsx, r.lanDialTimeout(), false, cnt, run, lanStage, directStage)
	}
	lanStage.seal()

	if dt != nil && (wantWan || peerRelay) {
		// Hold one count until the escalation goroutine has either launched
		// Track B (wanPunch) / Track C (peer-relay carryover) or exited without
		// launching them, so dt.done and dt.carry close strictly after every
		// active carryover track finishes.
		dt.tryAdd()
	}

	// Public-unicast host candidates (global IPv6 / public IPv4) and IPv6 srflx
	// are directly WAN-routable without IPv4 NAT punching: launch them
	// immediately alongside LAN probes with WAN kind and WAN timeout, without
	// waiting on the lanLocal head start or IPv4 symmetric-NAT gates. When both
	// IPv6 and IPv4 candidates are present, give IPv6 a lightweight Happy
	// Eyeballs head start (RFC 8305 style) that cancels immediately if all IPv6
	// probes fail early.
	if len(wanDirect) > 0 {
		fresh := launched.Filter(orderCandidates(wanDirect))
		if dt != nil {
			r.spray(dt.ctx, wanDirect, token, r.wanWindow())
			if len(fresh) > 0 && dt.tryAdd() {
				go func() {
					defer dt.finish()
					if r.directTrack(dt.ctx, fresh, token, tlsx, run, ch, dt.carry, &dt.carrySent) {
						dt.cancel()
					}
				}()
			}
		} else {
			r.spray(raceCtx, wanDirect, token, r.wanWindow())
			if len(fresh) > 0 {
				r.launchWANDirect(raceCtx, fresh, ch, token, tlsx, cnt, run, wanStage, directStage)
			}
		}
	}

	// Dynamically dial peer-reflexive (prflx) addresses observed from incoming
	// node PunchPings that were not already launched as static candidates. In
	// Relay-First mode with wantDirectCarry (either static WAN candidates or a
	// caller srflx that can draw a reverse punch from a symmetric node),
	// watchPunch stays active for directCtx (including carryover) until
	// directCtx or dt.done closes.
	if dt != nil && wantDirectCarry && punchCh != nil {
		reserve := func() (func(), bool) {
			if !dt.tryAdd() {
				return nil, false
			}
			return dt.finish, true
		}
		holdReverse := wantReversePunch && dt.tryAdd()
		go func() {
			if holdReverse {
				defer dt.finish()
			}
			r.watchPrflx(dt.ctx, dt.done, punchCh, unwatchPunch, launched, skipIPs, tlsx != nil, reserve, func(ap netip.AddrPort, cand link.Candidate, kind string) bool {
				r.dbg("prflx punch from %s -> dialing (%s, relay-first)", ap, kind)
				go func() {
					defer dt.finish()
					actx, acancel := context.WithTimeout(dt.ctx, candidateDialTimeout)
					defer acancel()
					w, err := r.dialWinner(actx, cand, kind, token, tlsx, nil, false)
					if err != nil {
						r.dbg("probe prflx %s: %v", cand.Host, err)
						return
					}
					if r.deliverDirectWinner(dt.ctx, w, run, ch, dt.carry, &dt.carrySent) {
						dt.cancel()
					}
				}()
				return true
			})
		}()
	} else {
		defer unwatchPunch()
		if punchCh != nil && tlsx != nil {
			dialPrflx := func(ap netip.AddrPort, cand link.Candidate, kind string) bool {
				if run.chosen.Load() != nil {
					return false
				}
				r.dbg("prflx punch from %s -> dialing (%s)", ap, kind)
				var prflxStages []*stageTracker
				if wanStage.tryAdd() {
					prflxStages = append(prflxStages, wanStage)
				}
				if directStage.tryAdd() {
					prflxStages = append(prflxStages, directStage)
				}
				// launchProbeOpts calls add() on each stage; release our reservation
				// right after launchProbeOpts records its own count.
				r.launchProbeOpts(raceCtx, cand, kind, ch, token, tlsx, candidateDialTimeout, false, cnt, run, prflxStages...)
				for _, st := range prflxStages {
					st.finish()
				}
				return true
			}
			// Drain any prflx PunchPings already buffered during learnNoEarly
			// synchronously BEFORE starting the escalation goroutine, so their
			// cnt.launch() is recorded before cnt.relayStarted() can close cnt.done.
			drained := 0
			for drained < maxDynamicPrflxProbes {
				select {
				case from := <-punchCh:
					ap, ok := validPrflxAddr(from)
					if !ok {
						continue
					}
					if len(skipIPs) > 0 {
						if _, excluded := skipIPs[ap.Addr().Unmap()]; excluded {
							continue
						}
					}
					if !launched.Mark(ap) {
						continue
					}
					cand := link.Candidate{Type: "prflx", Host: ap.Addr().String(), Port: int(ap.Port())}
					if !dialPrflx(ap, cand, directKindFor(cand)) {
						drained = maxDynamicPrflxProbes
						break
					}
					drained++
				default:
					drained = maxDynamicPrflxProbes
				}
			}
			go r.watchPrflx(raceCtx, nil, punchCh, nil, launched, skipIPs, true, nil, dialPrflx)
		}
	}

	// Fire the peer-relay signaling NOW, before the LAN head start and the WAN
	// window, so its round trip overlaps them instead of adding to the path's
	// critical time: when the direct stages lose, the signaling answer is
	// already in hand (PRD #351 P3). Snapshot the caller's candidates on the
	// race goroutine so the signaling never reads runner state a later
	// reconnect might mutate.
	var (
		prStream   *peerRelayStream
		prResignal func(context.Context) *peerRelayStream
	)
	if peerRelay {
		prCands := r.callerCandidates(r.srflx, r.srflx6)
		prExclude := run.excludedPeerRelays()
		streamCtx := raceCtx
		if opts.relayFirst && prCtx != nil {
			streamCtx = prCtx
		}
		prStream = r.startPeerRelayStream(streamCtx, prCands, prExclude)
		if r.exitMode {
			prResignal = func(c context.Context) *peerRelayStream {
				return r.startPeerRelayStream(c, prCands, prExclude)
			}
		}
		if opts.eagerPeerRelay {
			// Central-relay background upgrade probe and DialExitQUIC:
			// start consuming streamed peer-relay/AMP offers immediately at t=0
			// instead of holding Geneve bind + QUIC behind headStart + wanWindow.
			cnt.launch()
			go func() {
				defer cnt.finish()
				r.peerRelayStage(raceCtx, prStream, prResignal, opts.peerRelaySignalTimeout, false, ch, cnt, run)
			}()
		}
	}

	go func() {
		if dt != nil && (wantWan || peerRelay) {
			defer dt.finish()
		}
		// Give the LAN candidates a head start only when one of them is on the
		// caller's own link (see lanLocal). Exit immediately if all launched LAN
		// probes fail before headStart elapses.
		if lanLocal {
			if !sleepStage(raceCtx, r.headStart(), lanStage.done) {
				wanStage.seal()
				directStage.seal()
				return
			}
			if run.chosen.Load() != nil {
				wanStage.seal()
				directStage.seal()
				return
			}
		}
		if opts.relayFirst {
			wanStage.seal()
			directStage.seal()
			r.escalateRelayFirst(raceCtx, dt, wanUsable, wanPunch, launched, peerRelay, prCtx, prCancel, prStream, opts.peerRelaySignalTimeout, ch, token, tlsx, cnt, run)
			return
		}
		if wanUsable {
			fresh := launched.Filter(orderCandidates(wanPunch))
			r.spray(raceCtx, wanPunch, token, r.wanWindow())
			for _, c := range fresh {
				r.launchProbeStages(raceCtx, c, "direct-wan", ch, token, tlsx, cnt, run, wanStage, directStage)
			}
		}
		wanStage.seal()
		directStage.seal()
		if !opts.fastRelay {
			if wantWan {
				if !sleepStage(raceCtx, r.wanWindow(), wanStage.done) {
					return
				}
				if run.chosen.Load() != nil {
					return
				}
			}
			if peerRelay && !opts.eagerPeerRelay {
				// The signaling stream was fired above; dial offers as they arrive
				// and (when allowRelay is true) hold the peer-relay window before
				// starting the central relay.
				r.peerRelayStage(raceCtx, prStream, prResignal, opts.peerRelaySignalTimeout, opts.allowRelay, ch, cnt, run)
				if run.chosen.Load() != nil {
					return
				}
			}
		}
		if opts.allowRelay {
			r.startRelay(raceCtx, ch, cnt, run)
		} else {
			cnt.relayStarted()
		}
	}()

	settleWinner := func(w *winner) (*winner, <-chan *winner, error) {
		run.chosen.Store(w)
		if opts.allowRelay {
			if opts.deferRoute {
				r.parkRoute(w)
			} else {
				r.reportRoute(w)
			}
		}
		run.abortLosers(w)
		if dt != nil && (w.kind == "relay" || w.kind == "peer-relay") {
			if w.kind == "peer-relay" && prCancel != nil {
				prCancel()
			}
			keepCarry := (w.kind == "relay" && wantCarry) || (w.kind == "peer-relay" && wantDirectCarry)
			if keepCarry {
				// Keep the in-flight carryover tracks alive: on central relay,
				// both Track B (direct-wan / reverse punch) and Track C
				// (peer-relay/AMP) can carry over; on peer-relay, Track B
				// continues so direct-wan can still upgrade seamlessly.
				b := run.carryBundle
				if qp, ok := w.rw.(*quicPipe); ok {
					qp.ownBundle(b.retain())
				}
				if b != nil {
					b.retain()
					dt.setOnDone(func() {
						r.detachBundleIf(b).close()
						b.close()
					})
				}
				handoff = true
				return w, dt.carry, nil
			}
			// No carryover needed, but retain carryBundle on a winning
			// peer-relay quicPipe before dt cancels.
			if qp, ok := w.rw.(*quicPipe); ok && run.carryBundle != nil {
				qp.ownBundle(run.carryBundle.retain())
			}
		}
		return w, nil, nil
	}

	var (
		lossyTimerC    <-chan time.Time
		stopLossyTimer func() bool
		lossyNotify    <-chan struct{} = run.lossyNotify

		prHoldTimerC    <-chan time.Time
		stopPRHoldTimer func() bool
		prNotify        <-chan struct{} = run.peerRelayNotify
		prDirectDone    <-chan struct{}
	)
	defer func() {
		if stopLossyTimer != nil {
			stopLossyTimer()
		}
		if stopPRHoldTimer != nil {
			stopPRHoldTimer()
		}
	}()

	promoteDeferredPR := func() (*winner, <-chan *winner, error, bool) {
		select {
		case w := <-ch:
			w, carry, err := settleWinner(w)
			return w, carry, err, true
		default:
		}
		if w := run.takeDeferredPeerRelay(); w != nil {
			w, carry, err := settleWinner(w)
			return w, carry, err, true
		}
		return nil, nil, nil, false
	}

	adoptFallbackOrErr := func() (*winner, <-chan *winner, error) {
		select {
		case w := <-ch:
			return settleWinner(w)
		default:
		}
		if w := run.takeDeferredPeerRelay(); w != nil {
			return settleWinner(w)
		}
		if w := run.takeLossyFallback(); w != nil {
			r.dbg("race: adopting lossy %s fallback (lost=%d)", w.kind, w.handshakeLost)
			return settleWinner(w)
		}
		select {
		case w := <-ch:
			return settleWinner(w)
		default:
		}
		run.abortLosers(nil)
		// Surface the relay's own message (an unknown/offline/denied target)
		// when it has one, instead of hiding it behind the generic line.
		if rerr := run.relayFailure(); rerr != nil {
			return nil, nil, rerr
		}
		return nil, nil, &noPathError{target: r.cfg.Target, rejected: run.rejected.Load() > 0}
	}

	for {
		select {
		case w := <-ch:
			return settleWinner(w)
		case <-prNotify:
			// A completed peer-relay/AMP winner arrived while direct candidates
			// are still actively in flight: hold it briefly so a fast direct
			// candidate can win, but promote immediately when all direct probes
			// finish or the brief hold expires.
			prNotify = nil
			prDirectDone = run.directStageDone
			hold := min(max(r.headStart(), r.wanWindow()), defaultExitPeerRelayDirectHold)
			prHoldTimerC, stopPRHoldTimer = r.clockTimer(hold)
		case <-prDirectDone:
			prDirectDone = nil
			prHoldTimerC = nil
			if stopPRHoldTimer != nil {
				stopPRHoldTimer()
			}
			if w, carry, err, ok := promoteDeferredPR(); ok {
				return w, carry, err
			}
		case <-prHoldTimerC:
			prDirectDone = nil
			prHoldTimerC = nil
			if w, carry, err, ok := promoteDeferredPR(); ok {
				return w, carry, err
			}
		case <-lossyNotify:
			// First lossy QUIC winner arrived: hold it as a fallback and arm a
			// bounded grace window so clean in-flight candidates and/or relay
			// escalation can beat it.
			lossyNotify = nil
			lossyTimerC, stopLossyTimer = r.clockTimer(r.lossyGraceWindow())
		case <-lossyTimerC:
			lossyTimerC = nil
			select {
			case w := <-ch:
				return settleWinner(w)
			default:
			}
			if w := run.takeDeferredPeerRelay(); w != nil {
				return settleWinner(w)
			}
			if w := run.takeLossyFallback(); w != nil {
				r.dbg("race: adopting lossy %s fallback after grace window (lost=%d)", w.kind, w.handshakeLost)
				return settleWinner(w)
			}
		case <-cnt.done:
			if dt != nil && wantCarry {
				// All LAN + relay attempts finished without a clean winner.
				// While carryover tracks (direct-wan / peer-relay) are still
				// running, wait for them to either win on ch, finish on
				// dt.done, or expire the lossy grace window before declaring no path.
				for {
					select {
					case w := <-ch:
						return settleWinner(w)
					case <-lossyNotify:
						lossyNotify = nil
						lossyTimerC, stopLossyTimer = r.clockTimer(r.lossyGraceWindow())
					case <-lossyTimerC:
						lossyTimerC = nil
						select {
						case w := <-ch:
							return settleWinner(w)
						default:
						}
						if w := run.takeLossyFallback(); w != nil {
							r.dbg("race: adopting lossy %s fallback after grace window (lost=%d)", w.kind, w.handshakeLost)
							return settleWinner(w)
						}
					case <-dt.done:
						return adoptFallbackOrErr()
					case <-ctx.Done():
						run.abortLosers(nil)
						return nil, nil, ctx.Err()
					}
				}
			}
			return adoptFallbackOrErr()
		case <-ctx.Done():
			run.abortLosers(nil)
			return nil, nil, ctx.Err()
		}
	}
}

func (r *runner) lossyGraceWindow() time.Duration {
	if r.cfg.LossyGraceWindow > 0 {
		return r.cfg.LossyGraceWindow
	}
	return DefaultLossyGraceWindow
}

func (r *runner) headStart() time.Duration {
	if r.cfg.HeadStart > 0 {
		return r.cfg.HeadStart
	}
	return DefaultHeadStart
}

// reportRoute hands a chosen path to Config.OnRoute through pathController.
// It is called for the initial race and by the upgrade loop once a background
// swap lands. The resume redial does NOT call it directly: its race runs with
// deferRoute set, so the settled winner goes through parkRoute and publication
// is flushed from emitLink(true) before onLink(true).
func (r *runner) reportRoute(w *winner) {
	if p := r.pathCtrl.publishRoute(w); p != nil {
		r.emitRoute(p)
	}
}

// emitRoute delivers a winner to Config.OnRoute without acquiring pathController.mu.
func (r *runner) emitRoute(w *winner) {
	if w == nil || r.cfg.OnRoute == nil || w.rttPending {
		return
	}
	r.cfg.OnRoute(link.Route{Kind: w.kind, RTT: w.rtt, Amp: w.amp})
}

// parkRoute records a resume-redial winner's route KIND immediately — engine
// logic reads currentRouteKind back — but defers the Config.OnRoute publication
// until the transport is attached, so a consumer never sees the route change
// while the link is still down.
func (r *runner) parkRoute(w *winner) {
	r.pathCtrl.parkRoute(w)
}

// reportOrPark publishes a settled route immediately when the link is up, or
// parks it (deferring Config.OnRoute) while the link is down.
func (r *runner) reportOrPark(w *winner) {
	if p := r.pathCtrl.reportOrPark(w); p != nil {
		r.emitRoute(p)
	}
}

// flushParkedRoute publishes any route parked by a resume redial or hedge
// fallback. A no-op when nothing is parked.
func (r *runner) flushParkedRoute() {
	if p := r.pathCtrl.flushParkedRoute(); p != nil {
		r.emitRoute(p)
	}
}

func (r *runner) setRouteKind(kind string) {
	r.pathCtrl.setRouteKind(kind)
}

func (r *runner) setRoute(kind string, amp bool) {
	r.pathCtrl.setRoute(kind, amp)
}

func (r *runner) currentRouteKind() string {
	return r.pathCtrl.currentRouteKind()
}

// reportLiveRTT forwards a fresh end-to-end RTT sample from the resume engine
// (OPEN/OK, reconnect REATTACH/CHALLENGE, or keepalive PING/PONG) through
// Config.OnRoute alongside the live session's current route kind, and feeds
// direct soft-degradation tracking even when OnRoute is nil (CLI tunn dial).
func (r *runner) reportLiveRTT(d time.Duration) {
	if d <= 0 {
		return
	}
	r.observeDirectRTT(d)
	if r.cfg.OnRoute == nil {
		return
	}
	kind, amp, down := r.pathCtrl.liveRouteState()
	if kind == "" || down {
		return
	}
	r.cfg.OnRoute(link.Route{Kind: kind, RTT: d, Amp: amp})
}

func (r *runner) wanWindow() time.Duration {
	if r.cfg.WanWindow > 0 {
		return r.cfg.WanWindow
	}
	return DefaultWanWindow
}

func (r *runner) lanDialTimeout() time.Duration {
	if r.cfg.LANDialTimeout > 0 {
		return r.cfg.LANDialTimeout
	}
	return lanDialTimeout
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
	return !r.cfg.DisablePeerRelay && r.quicTransport() != nil
}

func (r *runner) startRelay(ctx context.Context, ch chan<- *winner, cnt *counter, run *raceRun) {
	if ctx.Err() != nil || run.chosen.Load() != nil {
		return
	}
	if start := r.cfg.startRelayFn; start != nil {
		start(ctx, ch)
		return
	}
	r.startRelayTransport(ch, cnt, run)
}

// startRelayTransport opens the relay fallback through the RelayTransport and
// offers it as a winner once the stream is ready. The dial runs on a detached
// context: the winner must outlive the race (which is canceled the moment a
// path is chosen), so a loser is torn down explicitly by abortLosers.
func (r *runner) startRelayTransport(ch chan<- *winner, cnt *counter, run *raceRun) {
	dctx, dcancel := context.WithCancel(context.Background())
	a := run.register(dcancel)
	if cnt != nil {
		cnt.launch()
		cnt.relayStarted()
	}
	if dctx.Err() != nil || run.chosen.Load() != nil {
		dcancel()
		if cnt != nil {
			cnt.finish()
		}
		return
	}
	go func() {
		if cnt != nil {
			defer cnt.finish()
		}
		// A resume node speaks second: the caller writes the resume magic first,
		// so tell a banner-gating transport to offer its stream without waiting
		// for the node's sshd banner (else the node falls through to legacy).
		if rt, ok := r.transport.(link.ResumeFallbackTransport); ok {
			rt.SetResumeFallback(r.resumeMode)
		}
		rw, err := r.transport.DialRelay(dctx)
		if err != nil {
			run.mu.Lock()
			run.relayErr = err
			run.mu.Unlock()
			r.dbg("relay: %v", err)
			return
		}
		w := &winner{kind: "relay", rw: rw}
		if !run.claimWinner(a, w, ch) {
			_ = rw.Close()
			return
		}
	}()
}

// claimWinner offers a completed winner w to the race.
//
// A non-lossy winner (!w.isHandshakeLossy(), i.e. w.handshakeLost < minHandshakeLossDegraded)
// atomically claims run.chosen and is pushed onto ch immediately with zero added latency.
//
// A lossy QUIC winner (w.isHandshakeLossy(), i.e. w.handshakeLost >= minHandshakeLossDegraded)
// does NOT claim run.chosen so that
// clean in-flight candidates and relay escalation continue unobstructed; when
// run.lossyNotify is non-nil and no fallback is held yet, w is stored as
// run.lossyFallback and lossyNotify is signaled. Returns true iff run now owns
// w (caller must close w on false).
func (run *raceRun) claimWinner(a *attempt, w *winner, ch chan<- *winner) bool {
	if w.isHandshakeLossy() {
		run.mu.Lock()
		if run.aborted || run.chosen.Load() != nil || run.lossyNotify == nil || run.lossyFallback != nil {
			run.mu.Unlock()
			return false
		}
		run.lossyFallback = w
		if a != nil {
			a.w.Store(w)
		}
		run.mu.Unlock()
		select {
		case run.lossyNotify <- struct{}{}:
		default:
		}
		return true
	}
	if run.deferPeerRelay && w.kind == "peer-relay" {
		directStillActive := false
		if run.directStageDone != nil {
			select {
			case <-run.directStageDone:
			default:
				directStillActive = true
			}
		}
		if directStillActive {
			run.mu.Lock()
			if run.aborted || run.chosen.Load() != nil || run.peerRelayNotify == nil || run.deferredPeerRelay != nil {
				run.mu.Unlock()
				return false
			}
			run.deferredPeerRelay = w
			if a != nil {
				a.w.Store(w)
			}
			run.mu.Unlock()
			select {
			case run.peerRelayNotify <- struct{}{}:
			default:
			}
			return true
		}
	}
	run.mu.Lock()
	if run.aborted || !run.chosen.CompareAndSwap(nil, w) {
		run.mu.Unlock()
		return false
	}
	if a != nil {
		a.w.Store(w)
	}
	select {
	case ch <- w:
	default:
	}
	run.mu.Unlock()
	return true
}

// takeDeferredPeerRelay atomically promotes a held peer-relay winner to
// run.chosen when no direct winner claimed the race.
func (run *raceRun) takeDeferredPeerRelay() *winner {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.deferredPeerRelay == nil || run.aborted {
		return nil
	}
	if !run.chosen.CompareAndSwap(nil, run.deferredPeerRelay) {
		return nil
	}
	w := run.deferredPeerRelay
	run.deferredPeerRelay = nil
	return w
}

// takeLossyFallback atomically promotes run.lossyFallback to run.chosen when
// no clean winner has already claimed the race.
func (run *raceRun) takeLossyFallback() *winner {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.lossyFallback == nil || run.aborted {
		return nil
	}
	if !run.chosen.CompareAndSwap(nil, run.lossyFallback) {
		return nil
	}
	w := run.lossyFallback
	run.lossyFallback = nil
	return w
}

func (run *raceRun) register(cancel context.CancelFunc) *attempt {
	a := &attempt{cancel: cancel}
	run.mu.Lock()
	aborted := run.aborted
	if !aborted {
		run.attempts = append(run.attempts, a)
	}
	run.mu.Unlock()
	if aborted {
		cancel()
	}
	return a
}

// abortLosers closes every attempt except the chosen winner.
func (run *raceRun) abortLosers(chosen *winner) {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.aborted = true
	prevLossy := run.lossyFallback
	if prevLossy != nil && prevLossy != chosen {
		prevLossy.close()
	}
	run.lossyFallback = nil
	prevDeferred := run.deferredPeerRelay
	if prevDeferred != nil && prevDeferred != chosen {
		prevDeferred.close()
	}
	run.deferredPeerRelay = nil
	for _, a := range run.attempts {
		if w := a.w.Load(); w != nil && w == chosen {
			continue
		}
		a.cancel()
		if c := a.quic.Load(); c != nil {
			_ = c.CloseWithError(0, "")
		}
		if w := a.w.Load(); w != nil && w != prevLossy && w != prevDeferred {
			w.close()
		}
	}
}
