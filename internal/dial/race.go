package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/env"
	"tunn.sh/internal/geneve"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
)

// raceOpts selects the escalation and carryover policy for runRace.
type raceOpts struct {
	allowRelay     bool
	allowPeerRelay bool
	eagerPeerRelay bool
	relayFirst     bool
}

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

func (s *launchedSet) filter(cands []proto.Candidate) []proto.Candidate {
	out := make([]proto.Candidate, 0, len(cands))
	for _, c := range cands {
		if ap, ok := candidateAddrPort(c); ok && !s.mark(ap) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// race dials the candidates in parallel and, after each stage's window with no
// winner, escalates: LAN head start → WAN punch window → in-room peer-relay
// window → relay fallback. The first path to become ready wins and every other
// attempt is closed.
func (r *runner) race(ctx context.Context, p peer) (*winner, error) {
	w, _, err := r.runRace(ctx, p, raceOpts{allowRelay: true, allowPeerRelay: true})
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

	cands := r.filterRoutableCandidates(synthesizeNAT64Candidates(ctx, p.cands))

	// Keep watchPunch(token) active for the race (reusing any watcher already
	// armed in learnPeerOpts so PunchPings arriving before the race starts are
	// answered with PunchPong and buffered for prflx dialing).
	punchCh, unwatchPunch := r.acquirePunchWatch(token)

	lan := lanHostCandidates(cands)
	// Whether any LAN candidate is one the caller can actually reach on its own
	// link (same subnet, or loopback for a same-host node). A node on another
	// network still advertises its private host interfaces, so `lan` is almost
	// always non-empty; only a local match justifies the head start below.
	lanLocal := hasLocalLan(netiface.List(), lan)
	wanDirect := wanDirectCandidates(cands)
	wanPunch := filterHairpinCandidates(wanPunchCandidates(cands), r.srflx, r.noHairpin.Load())
	wanUsable := p.wan && len(wanPunch) > 0
	wantWan := wanUsable || len(wanDirect) > 0

	var (
		dt      *directTracker
		handoff bool
	)
	if opts.relayFirst {
		dt = newDirectTracker(ctx, r.carryoverTimeout(), wantWan)
		defer func() {
			if !handoff {
				dt.cancel()
			}
		}()
	}

	ch := make(chan *winner, 8)
	cnt := newCounter()
	run := r.newRace()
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
					r.directTrack(dt.ctx, fresh, token, tlsx, run, ch, dt.carry, &dt.carrySent)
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
	// Relay-First mode with wantWan, watchPunch stays active for directCtx
	// (including carryover) until directCtx or dt.done closes.
	if dt != nil && wantWan && punchCh != nil {
		reserve := func() (func(), bool) {
			if !dt.tryAdd() {
				return nil, false
			}
			return dt.finish, true
		}
		go r.watchPrflx(dt.ctx, dt.done, punchCh, unwatchPunch, launched, tlsx != nil, reserve, func(ap netip.AddrPort, cand proto.Candidate, kind string) bool {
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
				r.deliverDirectWinner(dt.ctx, w, run, ch, dt.carry, &dt.carrySent)
			}()
			return true
		})
	} else {
		defer unwatchPunch()
		if punchCh != nil && tlsx != nil {
			go r.watchPrflx(raceCtx, nil, punchCh, nil, launched, true, nil, func(ap netip.AddrPort, cand proto.Candidate, kind string) bool {
				if run.chosen.Load() != nil {
					return false
				}
				r.dbg("prflx punch from %s -> dialing (%s)", ap, kind)
				r.launchProbeOpts(raceCtx, cand, kind, ch, token, tlsx, candidateDialTimeout, false, cnt, run)
				return true
			})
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
			go r.peerRelayStage(raceCtx, prCh, ch, cnt, run)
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
		if opts.allowRelay {
			r.startRelay(raceCtx, ch, cnt, run)
		}
	}()

	settleWinner := func(w *winner) (*winner, <-chan *winner, error) {
		run.chosen.Store(w)
		if opts.allowRelay {
			r.reportRoute(w)
		}
		run.abortLosers(w)
		if dt != nil && wantWan && (w.kind == "relay" || w.kind == "peer-relay") {
			// Keep the in-flight direct track alive for the carryover swap: a
			// peer relay can be upgraded straight to a settled direct-wan path
			// without waiting out the upgrade loop, exactly like the relay.
			handoff = true
			return w, dt.carry, nil
		}
		return w, nil, nil
	}

	select {
	case w := <-ch:
		return settleWinner(w)
	case <-cnt.done:
		if dt != nil && wantWan {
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
	r.routeKind.Store(&kind)
}

func (r *runner) currentRouteKind() string {
	if p := r.routeKind.Load(); p != nil {
		return *p
	}
	return ""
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
	return env.Bool("TUNN_PEER_RELAY", true) && r.quicTransport() != nil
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
	if r.transport == nil {
		out <- peerRelayResp{err: errors.New("no relay transport")}
		return
	}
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
func (r *runner) peerRelayStage(ctx context.Context, prCh <-chan peerRelayResp, ch chan<- *winner, cnt *counter, run *raceRun) {
	offers, deadline, ok := r.resolvePeerRelay(ctx, prCh)
	if !ok {
		return
	}
	r.dialPeerRelays(ctx, offers, ch, cnt, run)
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
func (r *runner) dialPeerRelays(ctx context.Context, offers []proto.RelayOffer, ch chan<- *winner, cnt *counter, run *raceRun) {
	for _, off := range offers {
		r.launchPeerRelay(ctx, off, ch, cnt, run)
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

// launchPeerRelay dials one in-room relay R in parallel: for each usable
// candidate of R it completes the 3-way anti-amplification Geneve bind
// (BindReq → BindChallenge → BindAnswer) and immediately pipelines an
// end-to-end rung-3 QUIC handshake to target B over the virtual Geneve
// transport (pinning B's host key, presenting B's one-time PunchToken, and
// reusing B's 0-RTT session ticket when cached). A host candidate is bounded
// by lanDialTimeout, and a blind srflx dial that cannot plausibly land is
// skipped (see peerRelayTargetTimeout) so an unreachable relay fails fast.
func (r *runner) launchPeerRelay(ctx context.Context, off proto.RelayOffer, ch chan<- *winner, cnt *counter, run *raceRun) {
	pub, err := parseHostKey(off.TargetHostKey)
	if err != nil || off.VNI == 0 || off.VNI > proto.GeneveMaxVNI || off.Token == "" || off.PunchToken == "" {
		r.dbg("peer-relay %s: bad offer: %v", off.Name, err)
		return
	}
	r.dbg("peer-relay: dialing %s (vni=%d, %d candidate(s))", off.Name, off.VNI, len(off.Candidates))
	cache := r.ticketCacheFor(pub)
	tlsx := pinTLSDirectCached(pub, off.PunchToken, r.directFlags(), cache)
	// Only attempt 0-RTT when a cached ticket for target B actually exists and
	// 0-RTT has not been disabled for this runner.
	allow0RTT := cache.hasTicket() && !r.no0RTT.Load()
	offerCands := r.filterRoutableCandidates(synthesizeNAT64Candidates(ctx, off.Candidates))
	for _, c := range orderCandidates(offerCands) {
		timeout, ok := peerRelayTargetTimeout(r.srflx, offerCands, c)
		if !ok {
			r.dbg("peer-relay %s: skipping unreachable %s candidate %s", off.Name, c.Type, c.Host)
			continue
		}
		r.launchPeerRelayCandidate(ctx, c, off.VNI, off.Token, tlsx, timeout, allow0RTT, ch, cnt, run)
	}
}

func (r *runner) launchPeerRelayCandidate(ctx context.Context, c proto.Candidate, vni uint32, bindToken string, tlsx *tls.Config, timeout time.Duration, allow0RTT bool, ch chan<- *winner, cnt *counter, run *raceRun) {
	actx, acancel := context.WithTimeout(ctx, timeout)
	a := run.register(acancel)
	if cnt != nil {
		cnt.launch()
	}
	go r.probePeerRelay(actx, a, c, vni, bindToken, tlsx, allow0RTT, ch, cnt, run)
}

func (r *runner) probePeerRelay(ctx context.Context, a *attempt, c proto.Candidate, vni uint32, bindToken string, tlsx *tls.Config, allow0RTT bool, ch chan<- *winner, cnt *counter, run *raceRun) {
	if cnt != nil {
		defer cnt.finish()
	}
	w, err := r.dialPeerRelayWinner(ctx, c, vni, bindToken, tlsx, func(qc *quic.Conn) { a.quic.Store(qc) }, allow0RTT)
	if err != nil {
		r.dbg("probe peer-relay %s: %v", c.Host, err)
		return
	}
	if run.chosen.Load() != nil {
		_ = w.rw.Close()
		return
	}
	run.mu.Lock()
	if run.aborted || !run.chosen.CompareAndSwap(nil, w) {
		run.mu.Unlock()
		_ = w.rw.Close()
		return
	}
	a.w.Store(w)
	run.mu.Unlock()
	ch <- w
}

func (r *runner) dialPeerRelayWinner(ctx context.Context, c proto.Candidate, vni uint32, bindToken string, tlsx *tls.Config, onConn func(*quic.Conn), allow0RTT bool) (*winner, error) {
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
	if r.dialFn == nil {
		if err := r.bindGeneve(ctx, addr, vni, bindToken); err != nil {
			return nil, err
		}
	}
	gaddr := geneve.NewAddr(ap, vni)
	dialStart := time.Now()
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
	rtt := time.Since(dialStart)
	qconn, pipe, err := openDirectRung3(ctx, qconn, allow0RTT && tlsx.ClientSessionCache != nil)
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	w := &winner{kind: "peer-relay", rw: pipe, rtt: rtt}
	if !qconn.ConnectionState().TLS.HandshakeComplete {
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
				r.reportRoute(&winner{kind: "peer-relay", rtt: time.Since(dialStart)})
			case <-tctx.Done():
			}
		}()
	}
	return w, nil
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

func (r *runner) launchProbe(ctx context.Context, c proto.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config, cnt *counter, run *raceRun) {
	r.launchProbeOpts(ctx, c, kind, ch, token, tlsx, candidateDialTimeout, false, cnt, run)
}

// launchHappyEyeballs launches cands with an RFC 8305-style IPv6 head start:
// when cands contains both IPv6 and IPv4 addresses, IPv6 starts immediately and
// IPv4 waits up to happyEyeballsDelay, canceling the stagger immediately if all
// IPv6 probes finish early or ctx cancels. Single-family lists have zero
// stagger.
//
// launch is called for each candidate; when done is non-nil (IPv6 in a mixed
// list), launch must invoke done() when the probe finishes. onV4Cancel, if
// non-nil, runs when ctx cancels before IPv4 launches. When cnt is non-nil, the
// stagger goroutine is accounted for in cnt.
func launchHappyEyeballs(
	ctx context.Context,
	cands []proto.Candidate,
	cnt *counter,
	launch func(c proto.Candidate, done func()),
	onV4Cancel func(v4 []proto.Candidate),
) {
	v6, v4 := splitByIPFamily(cands)
	if len(v6) == 0 || len(v4) == 0 {
		for _, c := range cands {
			launch(c, nil)
		}
		return
	}
	var v6WG sync.WaitGroup
	v6Done := make(chan struct{})
	for _, c := range v6 {
		v6WG.Add(1)
		launch(c, v6WG.Done)
	}
	go func() {
		v6WG.Wait()
		close(v6Done)
	}()
	if cnt != nil {
		cnt.launch()
	}
	go func() {
		if cnt != nil {
			defer cnt.finish()
		}
		if !waitHappyEyeballs(ctx, v6Done, happyEyeballsDelay) {
			if onV4Cancel != nil {
				onV4Cancel(v4)
			}
			return
		}
		for _, c := range v4 {
			launch(c, nil)
		}
	}()
}

// launchWANDirect launches direct-wan probes for cands. When cands contains
// both IPv6 and IPv4 addresses, IPv6 starts immediately and IPv4 waits up to
// happyEyeballsDelay, canceling the stagger immediately if all IPv6 probes
// finish early or ctx cancels. Single-family lists have zero stagger.
func (r *runner) launchWANDirect(ctx context.Context, cands []proto.Candidate, ch chan<- *winner, token string, tlsx *tls.Config, cnt *counter, run *raceRun) {
	launchHappyEyeballs(ctx, cands, cnt, func(c proto.Candidate, done func()) {
		if done == nil && run.chosen.Load() != nil {
			return
		}
		actx, acancel := context.WithTimeout(ctx, candidateDialTimeout)
		a := run.register(acancel)
		if cnt != nil {
			cnt.launch()
		}
		go func() {
			if done != nil {
				defer done()
			}
			r.probeQUIC(actx, a, c, "direct-wan", ch, token, tlsx, false, cnt, run)
		}()
	}, nil)
}

// launchProbeOpts is launchProbe with an explicit per-candidate dial timeout and
// 0-RTT policy. A peer-relay host candidate uses lanDialTimeout (a same-LAN R
// answers in milliseconds); a peer-relay leg may use allow0RTT so a cached
// session ticket resumes.
func (r *runner) launchProbeOpts(ctx context.Context, c proto.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config, timeout time.Duration, allow0RTT bool, cnt *counter, run *raceRun) {
	actx, acancel := context.WithTimeout(ctx, timeout)
	a := run.register(acancel)
	if cnt != nil {
		cnt.launch()
	}
	go r.probeQUIC(actx, a, c, kind, ch, token, tlsx, allow0RTT, cnt, run)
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
	return r.udpTransport.dialQUIC(ctx, addr, tlsx, qc, allow0RTT)
}

// probeQUIC opens a QUIC connection to one candidate, pins the node's host key,
// exchanges the rung-2 preface (which carries the punch token), and offers the
// stream as a winner.
func (r *runner) probeQUIC(ctx context.Context, a *attempt, c proto.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config, allow0RTT bool, cnt *counter, run *raceRun) {
	if cnt != nil {
		defer cnt.finish()
	}
	w, err := r.dialWinner(ctx, c, kind, token, tlsx, func(qc *quic.Conn) { a.quic.Store(qc) }, allow0RTT)
	if err != nil {
		r.dbg("probe %s: %v", c.Host, err)
		return
	}
	if run.chosen.Load() != nil {
		_ = w.rw.Close()
		return
	}
	run.mu.Lock()
	if run.aborted || !run.chosen.CompareAndSwap(nil, w) {
		run.mu.Unlock()
		_ = w.rw.Close()
		return
	}
	a.w.Store(w)
	run.mu.Unlock()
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
	if r.quicTransport() == nil || tlsx == nil {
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
	// Rung 3: the node already authenticated the token during the TLS
	// handshake, so there is no preface to write. Open the stream (local,
	// 0-RTT) and return it; rtt is the bare handshake.
	rtt := time.Since(dialStart)
	qconn, pipe, err := openDirectRung3(ctx, qconn, allow0RTT && tlsx.ClientSessionCache != nil)
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		return nil, err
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
// Waiting on HandshakeComplete before opening the stream (verified on quic-go
// v0.66.0) is required by the warm-start contract, not just a stream-map race
// workaround: DialEarly returns before any packet arrives from the peer, so
// returning a winner early would let a blackholed/off-LAN cached IP or a
// rotated-ticket node false-win ticketDirectRace and skip the cold-start relay
// punch (ticket-only SNI carries no punch token, so earlyLink cannot recover a
// rejected 0-RTT connection onto 1-RTT). Waiting for HandshakeComplete keeps a
// warm LAN connect at one LAN RTT, guarantees DidResume is settled before
// claiming the race, and avoids creating/tearing down early streams on misses.
func (r *runner) dialTicketWinner(ctx context.Context, c proto.Candidate, tlsx *tls.Config, allow0RTT bool) (*winner, error) {
	if r.quicTransport() == nil || tlsx == nil {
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
	return &winner{kind: directKindFor(c), rw: &quicPipe{st: st, conn: qconn}, rtt: time.Since(dialStart)}, nil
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
// race state (chosen/attempts) because it may complete before run()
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
	if from != nil {
		// Preserve from on the shared punchWaiter channel so a subsequent race
		// can still learn it as a prflx candidate if this early race does not
		// win before PunchResp arrives.
		r.waiter.signalPunch(tok, from)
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
	if isLANHost(netiface.List(), c) {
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
		if run := r.curRun.Load(); run != nil {
			run.chosen.Store(nil)
		}
		return false
	case <-t.C:
		r.no0RTT.Store(true)
		r.dbg("%s 0-RTT handshake did not settle within %s; falling back", w.kind, win)
		_ = w.rw.Close()
		if run := r.curRun.Load(); run != nil {
			run.chosen.Store(nil)
		}
		return false
	}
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
			_ = w.rw.Close()
		}
	}
}
