package dial

import (
	"context"
	"net"
	"net/netip"
	"os"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
)

// race dials the candidates in parallel and, after each stage's window with no
// winner, escalates: LAN head start → WAN punch window → in-room peer-relay
// window → relay fallback. The first path to become ready wins and every other
// attempt is closed.
func (r *runner) race(ctx context.Context, p peer) (*winner, error) {
	w, _, err := r.runRace(ctx, p, raceOpts{allowRelay: true, allowPeerRelay: true})
	return w, err
}

// raceRedial is race() for a resume redial: it skips peer-relay signaling and
// WAN-window delays so the central relay starts immediately after any local
// LAN head start, and parks the settled winner's route (deferRoute) until the
// transport is attached. See runner.parkRoute.
func (r *runner) raceRedial(ctx context.Context, p peer) (*winner, error) {
	w, _, err := r.runRace(ctx, p, raceOpts{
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
	launched *launchedSet,
	canDial bool,
	reserve func() (release func(), ok bool),
	dial func(ap netip.AddrPort, cand proto.Candidate, kind string) bool,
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
			var release func()
			if reserve != nil {
				var ok bool
				release, ok = reserve()
				if !ok {
					return
				}
			}
			if !launched.mark(ap) {
				if release != nil {
					release()
				}
				continue
			}
			cand := proto.Candidate{Type: "prflx", Host: ap.Addr().String(), Port: int(ap.Port())}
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

	dc := r.prepareDirectCandidates(ctx, p.cands, r.srflx, r.noHairpin.Load())

	// Keep watchPunch(token) active for the race (reusing any watcher already
	// armed in learnPeerOpts so PunchPings arriving before the race starts are
	// answered with PunchPong and buffered for prflx dialing).
	punchCh, unwatchPunch := r.acquirePunchWatch(token)

	lan := dc.LAN
	// Whether any LAN candidate is one the caller can actually reach on its own
	// link (same subnet, or loopback for a same-host node). A node on another
	// network still advertises its private host interfaces, so `lan` is almost
	// always non-empty; only a local match justifies the head start below.
	lanLocal := hasLocalLan(netiface.List(), lan)
	wanDirect := dc.WANDirect
	wanPunch := dc.WANPunch
	wanUsable := p.wan && len(wanPunch) > 0
	wantWan := wanUsable || len(wanDirect) > 0
	wantReversePunch := (r.srflx != nil || r.srflx6 != nil) && punchCh != nil && tlsx != nil
	wantCarry := wantWan || wantReversePunch

	var (
		dt      *directTracker
		handoff bool
	)
	if opts.relayFirst {
		dt = newDirectTracker(ctx, r.carryoverTimeout(), wantCarry)
		defer func() {
			if !handoff {
				dt.cancel()
			}
		}()
	}

	ch := make(chan *winner, 8)
	cnt := newCounter()
	run := r.newRace()
	run.acceptDirect = opts.acceptDirect
	run.skipPeerRelay = opts.skipPeerRelay
	launched := newLaunchedSet()

	for _, c := range launched.filter(orderCandidates(lan)) {
		r.launchProbeOpts(raceCtx, c, "direct", ch, token, tlsx, lanDialTimeout, false, cnt, run)
	}

	if dt != nil && wantWan {
		// Hold one count until the escalation goroutine has either launched
		// Track B (wanPunch) or exited without launching it, so dt.done and
		// dt.carry close strictly after every active direct track finishes.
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
		fresh := launched.filter(orderCandidates(wanDirect))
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
				r.launchWANDirect(raceCtx, fresh, ch, token, tlsx, cnt, run)
			}
		}
	}

	// Dynamically dial peer-reflexive (prflx) addresses observed from incoming
	// node PunchPings that were not already launched as static candidates. In
	// Relay-First mode with wantCarry (either static WAN candidates or a caller
	// srflx that can draw a reverse punch from a symmetric node), watchPunch
	// stays active for directCtx (including carryover) until directCtx or
	// dt.done closes.
	if dt != nil && wantCarry && punchCh != nil {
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
			r.watchPrflx(dt.ctx, dt.done, punchCh, unwatchPunch, launched, tlsx != nil, reserve, func(ap netip.AddrPort, cand proto.Candidate, kind string) bool {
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
			dialPrflx := func(ap netip.AddrPort, cand proto.Candidate, kind string) bool {
				if run.chosen.Load() != nil {
					return false
				}
				r.dbg("prflx punch from %s -> dialing (%s)", ap, kind)
				r.launchProbeOpts(raceCtx, cand, kind, ch, token, tlsx, candidateDialTimeout, false, cnt, run)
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
					if !ok || !launched.mark(ap) {
						continue
					}
					cand := proto.Candidate{Type: "prflx", Host: ap.Addr().String(), Port: int(ap.Port())}
					if !dialPrflx(ap, cand, directKindFor(cand)) {
						drained = maxDynamicPrflxProbes
						break
					}
					drained++
				default:
					drained = maxDynamicPrflxProbes
				}
			}
			go r.watchPrflx(raceCtx, nil, punchCh, nil, launched, true, nil, dialPrflx)
		}
	}

	// Fire the peer-relay signaling NOW, before the LAN head start and the WAN
	// window, so its round trip overlaps them instead of adding to the path's
	// critical time: when the direct stages lose, the signaling answer is
	// already in hand (PRD #351 P3). Snapshot the caller's candidates on the
	// race goroutine so the signaling never reads runner state a later
	// reconnect might mutate.
	peerRelay := opts.allowPeerRelay && r.peerRelayEnabled()
	var prCh chan peerRelayResp
	if peerRelay {
		prCh = make(chan peerRelayResp, 1)
		go r.signalPeerRelay(raceCtx, prCh, r.callerCandidates(r.srflx, r.srflx6))
		if opts.eagerPeerRelay {
			// Central-relay background upgrade probe: the session already rides
			// the central relay, so start the peer-relay stage alongside direct
			// instead of holding it behind wanWindow. Otherwise a slow-but-
			// reachable direct-wan leg wins inside wanWindow, is rejected by
			// acceptUpgrade, and starves a fast peer relay indefinitely.
			cnt.launch()
			go func() {
				defer cnt.finish()
				r.peerRelayStage(raceCtx, prCh, ch, cnt, run)
			}()
		}
	}

	go func() {
		if dt != nil && wantWan {
			defer dt.finish()
		}
		// Give the LAN candidates a head start only when one of them is on the
		// caller's own link (see lanLocal). The probes were launched above
		// either way, so a routed VLAN/VPN candidate can still win the race;
		// waiting on a private address we cannot reach would just tax every
		// remote dial before WAN punching / the relay can begin.
		if lanLocal {
			if !sleepCtx(raceCtx, r.headStart()) {
				return
			}
			if run.chosen.Load() != nil {
				return
			}
		}
		if opts.relayFirst {
			r.escalateRelayFirst(raceCtx, dt, wanUsable, wanPunch, launched, peerRelay, prCh, ch, token, tlsx, cnt, run)
			return
		}
		if wanUsable {
			fresh := launched.filter(orderCandidates(wanPunch))
			r.spray(raceCtx, wanPunch, token, r.wanWindow())
			for _, c := range fresh {
				r.launchProbe(raceCtx, c, "direct-wan", ch, token, tlsx, cnt, run)
			}
		}
		if !opts.fastRelay {
			if wantWan {
				if !sleepCtx(raceCtx, r.wanWindow()) {
					return
				}
				if run.chosen.Load() != nil {
					return
				}
			}
			if peerRelay && !opts.eagerPeerRelay {
				// The signaling was fired above; hold the stage open for the rest
				// of the window so a peer relay gets its chance after LAN/WAN (and
				// before the central relay starts when allowRelay is true).
				r.peerRelayStage(raceCtx, prCh, ch, cnt, run)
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
		if dt != nil && wantCarry && (w.kind == "relay" || w.kind == "peer-relay") {
			// Keep the in-flight direct track (and/or reverse-punch prflx
			// watcher) alive for the carryover swap: a peer relay can be
			// upgraded straight to a settled direct-wan path without waiting
			// out the upgrade loop, exactly like the relay.
			handoff = true
			return w, dt.carry, nil
		}
		return w, nil, nil
	}

	select {
	case w := <-ch:
		return settleWinner(w)
	case <-cnt.done:
		if dt != nil && wantCarry {
			// All LAN + relay attempts finished without winning. While Track B
			// (direct-wan) is still running, wait for it to either win on ch or
			// finish on dt.done before declaring no path.
			select {
			case w := <-ch:
				return settleWinner(w)
			case <-dt.done:
				select {
				case w := <-ch:
					return settleWinner(w)
				default:
				}
			case <-ctx.Done():
				run.abortLosers(nil)
				return nil, nil, ctx.Err()
			}
		} else {
			// A winner may have claimed at the same instant every attempt
			// finished; prefer it over reporting no path.
			select {
			case w := <-ch:
				return settleWinner(w)
			default:
			}
		}
		run.abortLosers(nil)
		// Surface the relay's own message (an unknown/offline/denied target)
		// when it has one, instead of hiding it behind the generic line.
		if rerr := run.relayFailure(); rerr != nil {
			return nil, nil, rerr
		}
		return nil, nil, &noPathError{target: r.cfg.Target}
	case <-ctx.Done():
		run.abortLosers(nil)
		return nil, nil, ctx.Err()
	}
}

// headStart returns the LAN head start duration before escalating to WAN or
// relay: Config.HeadStart takes precedence, then the TUNN_HEAD_START test/CI
// env seam (positive Go duration), then DefaultHeadStart.
func (r *runner) headStart() time.Duration {
	if r.cfg.HeadStart > 0 {
		return r.cfg.HeadStart
	}
	if raw := os.Getenv("TUNN_HEAD_START"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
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
	r.cfg.OnRoute(Route{Kind: w.kind, RTT: w.rtt})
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
	kind, down := r.pathCtrl.liveRouteState()
	if kind == "" || down {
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
	return env.Bool("TUNN_PEER_RELAY", true) && r.quicTransport() != nil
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
		if rt, ok := r.transport.(resumeFallbackTransport); ok {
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
		run.mu.Lock()
		if run.aborted || !run.chosen.CompareAndSwap(nil, w) {
			run.mu.Unlock()
			_ = rw.Close()
			return
		}
		a.w.Store(w)
		run.mu.Unlock()
		ch <- w
	}()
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
	for _, a := range run.attempts {
		if w := a.w.Load(); w != nil && w == chosen {
			continue
		}
		a.cancel()
		if c := a.quic.Load(); c != nil {
			_ = c.CloseWithError(0, "")
		}
		if w := a.w.Load(); w != nil {
			w.close()
		}
	}
}
