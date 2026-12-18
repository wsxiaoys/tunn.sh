package dial

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

func (r *runner) dial(ctx context.Context) (net.Conn, error) {
	r.sessCtx, r.sessCancel = context.WithCancel(context.Background())
	cleanup := func() {
		r.sessCancel()
		r.shutdownUDP()
	}

	r.pathCtrl.initFP(r.snapshotFP())
	if err := r.initUDP(r.sessCtx, &r.waiter); err != nil {
		// No local UDP socket: the relay is the only path.
		w, rerr := r.race(ctx, peer{})
		if rerr != nil {
			cleanup()
			return nil, rerr
		}
		if r.resumeMode {
			return r.openResume(ctx, w, nil)
		}
		return r.openDirect(w), nil
	}
	r.pathCtrl.syncUDPBoundEpoch()

	var (
		w     *winner
		carry <-chan *winner
	)
	for attempt := 0; ; attempt++ {
		var err error
		w, carry, err = r.acquire(ctx)
		if err == nil {
			break
		}
		delay, ok := r.coldStartRetry(err, attempt)
		if !ok {
			cleanup()
			return nil, err
		}
		r.dbg("cold start: %v (retrying in %s)", err, delay)
		if !sleepCtx(ctx, delay) {
			cleanup()
			return nil, ctx.Err()
		}
	}
	if r.resumeMode {
		return r.openResume(ctx, w, carry)
	}
	return r.openDirect(w), nil
}

// acquire runs one cold-start transport acquisition (peer discovery + early
// winner check + race/relay-first). It resets per-attempt runner state on entry
// so a cold-start retry never reuses a stale early winner, punch token, or TLS
// config.
func (r *runner) acquire(ctx context.Context) (*winner, <-chan *winner, error) {
	r.earlyW = nil
	r.token = newToken()
	r.tlsx = nil
	r.resumeMode = false
	defer r.clearPendingPunch()

	p, perr := r.learn(ctx)
	if perr == nil {
		r.lastPeer = p
		// The punch succeeded, so the relay master is warm: allow the caller
		// (e.g. desktop CLI) to trigger a best-effort background refresh.
		if r.cfg.OnSync != nil {
			r.cfg.OnSync()
		}
	} else if definitiveRefusal(perr) {
		// The server refused the target outright (unknown/offline/denied): the
		// relay fallback (`ssh -W` to the same relay) would reject it
		// identically, so surface the server's own message at once instead of
		// spending a second relay round trip on a path that cannot work.
		return nil, nil, perr
	} else {
		r.dbg("punch: %v (using the relay)", perr)
	}
	// Resume mode is opt-in per node (its punch names the capability) and per
	// run (TUNN_RESUME=false forces the legacy raw pipe). A punch failure is not a
	// resume-capable peer, so it keeps the exact previous behavior.
	r.resumeMode = p.resume && !r.cfg.DisableResume
	if p.token != "" {
		r.token = p.token
	}
	if p.hostPub != nil {
		// The direct dial carries the token and the hello flags in the QUIC
		// handshake (rung 3) when the node supports it, so the TLS config must
		// know the resume flag: build it after resumeMode.
		r.tlsx = r.directTLS(p.hostPub, r.token, r.directFlags())
	}

	// A peer-cache hit may have established the direct link already, from the
	// node's PunchPing rather than the relay's PunchResp; use it and skip the
	// race entirely. On an unsettled 0-RTT winner, bound the handshake wait by
	// wanWindow so a QUIC-blackholed path (where small PunchPings pass but
	// handshake datagrams drop) falls back to the relay instead of hanging.
	if w := r.takeEarlyWinner(); w != nil {
		if r.resumeMode {
			r.dbg("%s link (early punch)", w.kind)
			r.reportRoute(w)
			r.guardEarly0RTT(r.sessionCtx(ctx), w)
			return w, nil, nil
		}
		if r.awaitEarly0RTT(ctx, w) {
			if w.rttPending && !w.dialStart.IsZero() {
				w.rtt = clampRTT(time.Since(w.dialStart))
				w.rttPending = false
			}
			r.dbg("%s link (early punch)", w.kind)
			r.reportRoute(w)
			return w, nil, nil
		}
	}

	if r.relayFirstEnabled() {
		w, carry, err := r.relayFirstRace(ctx, p)
		if err != nil {
			return nil, nil, err
		}
		r.dbg("%s link (relay-first)", w.kind)
		return w, carry, nil
	}
	w, err := r.race(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	r.dbg("%s link", w.kind)
	return w, nil, nil
}

// learn resolves the peer for one transport acquisition, honoring the test
// seam. It is called on the first dial and on every resume reconnect.
func (r *runner) learn(ctx context.Context) (peer, error) {
	if r.cfg.learnPeer != nil {
		return r.cfg.learnPeer(ctx)
	}
	return r.learnPeerOpts(ctx, true)
}

// learnNoEarly resolves the peer via a fresh relay punch without launching the
// warm ticket-only or cold early-punch fast paths. Used by probeUpgrade, which
// never consumes r.earlyW and needs the fresh r.token registered on the node
// for a true 1-RTT handshake measurement.
func (r *runner) learnNoEarly(ctx context.Context) (peer, error) {
	if r.cfg.learnPeer != nil {
		return r.cfg.learnPeer(ctx)
	}
	return r.learnPeerOpts(ctx, false)
}

// definitiveRefusal reports whether err is a server refusal the relay fallback
// (`ssh -W` to the same relay) would reject identically, so the dial can surface
// it at once instead of spending a second relay round trip. A transport
// failure, a timeout, a canceled context, or an old server without `punch` is
// NOT a refusal: those still fall back to the relay.
func definitiveRefusal(err error) bool {
	return link.IsDefinitiveRefusalCode(link.ErrorCode(err))
}

// rebind replaces the runner's UDP socket and QUIC transport so a defunct
// socket (after mobile suspend, Wi-Fi↔5G handoff, or ENOTCONN) does not wedge
// resume redials. Caller holds r.raceMu (only called from redial while
// detached, or from probeUpgrade while on pathRelay). If bind fails, UDP fields
// stay nil and rebindNeeded remains set so redial safely falls back to the
// relay and retries binding next time.
func (r *runner) rebind(ctx context.Context) {
	if err := r.rebindUDP(ctx, &r.waiter); err != nil {
		if !errors.Is(err, errUDPShutdown) {
			r.dbg("resume: UDP rebind failed (%v); falling back to relay", err)
			r.rebindNeeded.Store(true)
		}
		return
	}
	r.pathCtrl.syncUDPBoundEpoch()
}

// ── peer discovery (punch) ──────────────────────────────────────────────────

// wanDirectUsable reports whether the caller may race the node's WAN (srflx)
// candidates in the session race. It mirrors routeWAN (ping_routes.go): a node
// behind a symmetric NAT advertises no srflx candidate, so requiring a node
// srflx already excludes symmetric nodes — there is nothing to spray at. A
// caller may attempt direct-wan with its own srflx mapping, or, when it is
// itself behind a symmetric NAT (srflx == nil, symmetric == true), by spraying
// probes at the node's endpoint-independent mapping and relying on the node's
// pong to the caller's observed source. A caller with no srflx that is NOT
// symmetric (STUN disabled, failed, or NATUnknown) still skips, as before.
//
// The allowance is bounded by the node's NAT *filtering*: STUN's "cone" verdict
// proves endpoint-independent mapping only, so a port-restricted-cone node
// still drops the caller's first punch (no port prediction is attempted).
func wanDirectUsable(nodeCands []link.Candidate, srflx *link.Candidate, symmetric bool) bool {
	return len(wanPunchCandidates(nodeCands)) > 0 && (srflx != nil || symmetric)
}

// learnPeer runs the punch signaling over the relay and gathers the caller's
// own srflx in parallel, returning the node's endpoint. Any failure means "no
// direct link" and the race falls back to the relay.
//
// Two relay-free fast paths can win before the relay's PunchResp returns:
//
//   - warm (ticket-only): cached host candidates + a cached TLS session ticket
//     let the caller dial ticket-only in 0-RTT with no relay punch at all;
//   - cold (early punch): cached candidates dial the moment the node's direct
//     PunchPing arrives (proof the path is live).
//
// A winner is handed to run() through r.earlyW. The PunchResp is still read (in
// the background once an early winner lands) to refresh the cache, and a stale
// cached candidate or rotated host key degrades harmlessly to the fresh
// PunchResp.
func (r *runner) learnPeer(ctx context.Context) (peer, error) {
	return r.learnPeerOpts(ctx, true)
}

func (r *runner) learnPeerOpts(ctx context.Context, allowEarly bool) (peer, error) {
	cache := r.peerCache()
	key := r.peerCacheKey()

	// Gather the caller's own NAT mappings (IPv4 + optional IPv6) up front so
	// they overlap the warm race and the relay punch below. Cancel it when
	// learnPeerOpts exits early (e.g. warm-LAN hit or error) so no orphan STUN
	// gather lingers or races with a subsequent rebind/retry.
	stunCtx, stunCancel := context.WithCancel(ctx)
	defer stunCancel()
	natCh := make(chan natRes, 1)
	go func() {
		s4, s6, sym := r.gatherStunDual(stunCtx)
		natCh <- natRes{srflx: s4, srflx6: s6, symmetric: sym}
	}()

	// Warm direct start (ticket-only): cached LAN host and srflx-independent
	// WAN-direct candidates + a pinned host key + a cached TLS session ticket
	// → dial ticket-only in 0-RTT with NO relay punch token. Local LAN warms
	// get a short head start ahead of StartPunch; WAN-only warms skip the head
	// start and race in parallel with StartPunch. A miss (node restarted, port
	// changed, ticket rotated, restricted NAT) falls through to the cold start.
	var warm warmStart
	if allowEarly && cache != nil {
		warm = r.startWarmLAN(ctx, cache, key)
		if warm.cancel != nil {
			defer warm.cancel()
		}
	}
	if warm.ch != nil && warm.local {
		w, done, err := waitWarmHeadStart(ctx, warm.ch)
		if err != nil {
			return peer{}, err
		}
		if done {
			if w != nil {
				r.earlyW = w
				return warm.peer, nil
			}
			// A definitive miss: fall through to the cold start.
			warm.ch = nil
		}
	}

	// Start passive mDNS LAN discovery independently of the relay so a dead or
	// unreachable relay never blocks local direct discovery.
	var mdnsCh <-chan mdnsResult
	var mdnsCancel context.CancelFunc
	if allowEarly {
		var mdnsCtx context.Context
		mdnsCtx, mdnsCancel = context.WithCancel(ctx)
		defer mdnsCancel()
		mdnsCh = r.startMDNSDiscovery(mdnsCtx)
	}

	// Start ssh (ControlMaster + punch stream). When mDNS discovery is active,
	// run StartPunch concurrently so a hanging dead relay never stalls a LAN
	// discovery win.
	ps, err := r.startPunchWithMDNS(ctx, mdnsCh, mdnsCancel, warm.ch)
	if err != nil {
		return peer{}, err
	}
	if ps.hasEarly {
		return ps.earlyPeer, nil
	}
	pch, pcancel, mdnsCh := ps.pch, ps.cancel, ps.mdnsCh

	// closePunch closes the relay punch and releases the context its Exchange
	// runs on. Safe to call more than once / from the background refresh.
	closePunch := func() {
		if pch != nil {
			_ = pch.Close()
		}
		if pcancel != nil {
			pcancel() // idempotent; do NOT nil pcancel (races with closePunch callers)
		}
	}

	nat := <-natCh
	srflx, srflx6, symmetric := nat.srflx, nat.srflx6, nat.symmetric
	r.srflx = srflx
	r.srflx6 = srflx6

	// Cold early-punch hint from the local peer cache.
	var cached peer
	var hit bool
	if allowEarly {
		cached, hit = r.lookupColdEarlyPeer(ctx, cache, key, srflx, symmetric)
	}

	// Register a punch watcher before pch.Exchange on EVERY path (cold, warm,
	// or upgrade/learnNoEarly) so incoming node PunchPings arriving while
	// PunchResp is still in flight are immediately answered with PunchPong in
	// readNonQUIC and buffered for earlyDirectRace or the subsequent race to
	// consume as dynamic prflx candidates.
	var (
		punchCh        <-chan net.Addr
		punchUnwatch   func()
		punchHandedOff bool
	)
	if r.token != "" {
		punchCh, punchUnwatch = r.watchPunchCleanup(r.token)
		defer func() {
			if !punchHandedOff && punchUnwatch != nil {
				punchUnwatch()
			}
		}()
	}

	var earlyCh chan *winner
	if hit {
		var ecancel context.CancelFunc
		earlyCh, ecancel = r.startColdEarlyRace(ctx, cached, punchCh)
		defer ecancel()
	}

	// The punch exchange runs in its own goroutine so a cached-candidate win can
	// pre-empt the relay round trip.
	ech := make(chan punchResult, 1)
	go func() {
		resp, err := pch.Exchange(link.PunchReq{Token: r.token, Candidates: r.callerCandidates(srflx, srflx6)})
		ech <- punchResult{resp: resp, err: err}
	}()

	earlyPeer, wonEarly, res := r.racePunchAndEarly(ctx, punchRace{
		ech:        ech,
		earlyCh:    earlyCh,
		earlyPeer:  cached,
		warmCh:     warm.ch,
		warmPeer:   warm.peer,
		mdnsCh:     mdnsCh,
		mdnsCancel: mdnsCancel,
		cache:      cache,
		cacheKey:   key,
		closePunch: closePunch,
	})
	if wonEarly {
		return earlyPeer, nil
	}

	closePunch()
	p, err := r.finishPunchResp(res, srflx, symmetric, cache, key)
	if err != nil {
		return peer{}, err
	}
	if punchCh != nil {
		r.setPendingPunch(r.token, punchCh, punchUnwatch)
		punchHandedOff = true
	}
	return p, nil
}

type natRes struct {
	srflx     *link.Candidate
	srflx6    *link.Candidate
	symmetric bool
}

type warmStart struct {
	ch     chan *winner
	peer   peer
	local  bool
	cancel context.CancelFunc
}

type punchStart struct {
	pch       link.RelayPunch
	cancel    context.CancelFunc
	mdnsCh    <-chan mdnsResult
	earlyPeer peer
	hasEarly  bool
}

type startPunchRes struct {
	pch link.RelayPunch
	err error
}

type punchRace struct {
	ech        <-chan punchResult
	earlyCh    <-chan *winner
	earlyPeer  peer
	warmCh     <-chan *winner
	warmPeer   peer
	mdnsCh     <-chan mdnsResult
	mdnsCancel context.CancelFunc
	cache      *peerCache
	cacheKey   string
	closePunch func()
}

// startWarmDirect prepares cached LAN host and srflx-independent WAN-direct
// candidates for a warm ticket-only 0-RTT race and launches ticketDirectRace
// when at least one candidate and a cached TLS session ticket exist.
//
// When timeout > 0, the race context is bounded by context.WithTimeout(ctx,
// timeout); otherwise it inherits ctx via context.WithCancel(ctx).
//
// warmStart.local is true only when at least one prepared LAN host candidate is
// on the caller's own link, so WAN-only warm starts never take the LAN head
// start. The caller owns the returned cancel func and must defer it for the
// lifetime of the race.
func (r *runner) startWarmDirect(ctx context.Context, cands []link.Candidate, pub ed25519.PublicKey, resume bool, timeout time.Duration) warmStart {
	if len(pub) == 0 || len(cands) == 0 || r.quicTransport() == nil {
		return warmStart{}
	}
	lan := r.prepareLANCandidates(cands)
	wan := r.prepareWANCandidates(ctx, cands, false, nil, false)
	all := make([]link.Candidate, 0, len(lan)+len(wan))
	all = append(all, lan...)
	all = append(all, wan...)
	all = dedupeCandidates(all)
	if len(all) == 0 {
		return warmStart{}
	}
	tc := r.ticketCacheFor(pub)
	if !tc.hasTicket() {
		return warmStart{}
	}
	if resume && !r.cfg.DisableResume {
		r.resumeMode = true
	}
	flags := r.directFlags()
	var (
		wctx    context.Context
		wcancel context.CancelFunc
	)
	if timeout > 0 {
		wctx, wcancel = context.WithTimeout(ctx, timeout)
	} else {
		wctx, wcancel = context.WithCancel(ctx)
	}
	ch := make(chan *winner, 1)
	go func() { ch <- r.ticketDirectRace(wctx, all, pub, flags, tc) }()
	return warmStart{
		ch:     ch,
		peer:   peer{cands: all, hostPub: pub, resume: resume},
		local:  hasLocalLan(netiface.List(), lan),
		cancel: wcancel,
	}
}

// startWarmLAN launches a ticket-only 0-RTT direct dial against cached LAN host
// and srflx-independent WAN-direct candidates when a usable cache entry and TLS
// session ticket exist. The caller owns the returned cancel func and must defer
// it for the lifetime of the race.
func (r *runner) startWarmLAN(ctx context.Context, cache *peerCache, key string) warmStart {
	e, ok := cache.get(key, time.Now())
	if !ok || !usablePeerCacheEntry(e) {
		return warmStart{}
	}
	pub, err := parseHostKey(e.HostKey)
	if err != nil {
		return warmStart{}
	}
	return r.startWarmDirect(ctx, e.Candidates, pub, e.Resume, 0)
}

// waitWarmHeadStart gives an on-LAN warm ticket-only dial a short head start
// before starting the relay punch: an on-LAN warm hit lands in ~10–20ms, while
// an off-LAN caller skips this wait and starts the relay punch immediately
// (warmCh still races alongside).
func waitWarmHeadStart(ctx context.Context, warmCh <-chan *winner) (w *winner, done bool, err error) {
	t := time.NewTimer(warmHeadStart)
	defer t.Stop()
	select {
	case w = <-warmCh:
		return w, true, nil
	case <-t.C:
		// Still pending: keep it racing against the relay punch below.
		return nil, false, nil
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}

func drainStartPunch(sch <-chan startPunchRes) {
	if sr := <-sch; sr.pch != nil {
		_ = sr.pch.Close()
	}
}

// waitMDNSFallback waits up to r.mdnsTimeout() for an in-flight mDNS discovery
// to find a LAN peer after a non-definitive relay failure.
func (r *runner) waitMDNSFallback(ctx context.Context, mdnsCh <-chan mdnsResult) (mr mdnsResult, received bool, ctxErr error) {
	t := time.NewTimer(r.mdnsTimeout())
	defer t.Stop()
	select {
	case mr = <-mdnsCh:
		return mr, true, nil
	case <-t.C:
		return mdnsResult{}, false, nil
	case <-ctx.Done():
		return mdnsResult{}, false, ctx.Err()
	}
}

// startPunchWithMDNS opens the relay punch stream, racing it against passive
// mDNS LAN discovery when active so a dead or hanging relay never stalls a LAN
// discovery win. On a non-definitive relay failure, it grants mDNS a bounded
// fallback window before surfacing the relay error.
func (r *runner) startPunchWithMDNS(ctx context.Context, mdnsCh <-chan mdnsResult, mdnsCancel context.CancelFunc, warmCh <-chan *winner) (punchStart, error) {
	if mdnsCh == nil {
		pch, err := r.transport.StartPunch(ctx)
		if err != nil {
			go drainEarlyWinner(warmCh)
			return punchStart{}, err
		}
		return punchStart{pch: pch}, nil
	}

	pctx, pcancel := context.WithCancel(ctx)
	sch := make(chan startPunchRes, 1)
	go func() {
		p, e := r.transport.StartPunch(pctx)
		sch <- startPunchRes{pch: p, err: e}
	}()

	var pch link.RelayPunch
	var err error
	select {
	case mr := <-mdnsCh:
		mdnsCh = nil
		if mr.win != nil {
			pcancel()
			go drainStartPunch(sch)
			go drainEarlyWinner(warmCh)
			r.earlyW = mr.win
			return punchStart{earlyPeer: mr.peer, hasEarly: true}, nil
		}
		// mDNS finished without a winner; wait for StartPunch.
		sr := <-sch
		pch, err = sr.pch, sr.err
	case sr := <-sch:
		pch, err = sr.pch, sr.err
	case <-ctx.Done():
		pcancel()
		go drainStartPunch(sch)
		mdnsCancel()
		go drainEarlyWinner(warmCh)
		go drainMDNSResult(mdnsCh)
		return punchStart{}, ctx.Err()
	}

	if err != nil {
		pcancel()
		if definitiveRefusal(err) || mdnsCh == nil {
			mdnsCancel()
			go drainEarlyWinner(warmCh)
			go drainMDNSResult(mdnsCh)
			return punchStart{}, err
		}
		// Relay failed (possibly offline): give mDNS discovery its bounded
		// window to find the peer on the LAN.
		mr, got, ctxErr := r.waitMDNSFallback(ctx, mdnsCh)
		if got {
			mdnsCh = nil
			if mr.win != nil {
				go drainEarlyWinner(warmCh)
				r.earlyW = mr.win
				return punchStart{earlyPeer: mr.peer, hasEarly: true}, nil
			}
			if len(mr.peer.cands) > 0 {
				go drainEarlyWinner(warmCh)
				return punchStart{earlyPeer: mr.peer, hasEarly: true}, nil
			}
			go drainEarlyWinner(warmCh)
			return punchStart{}, err
		}
		mdnsCancel()
		go drainEarlyWinner(warmCh)
		go drainMDNSResult(mdnsCh)
		if ctxErr != nil {
			return punchStart{}, ctxErr
		}
		return punchStart{}, err
	}

	return punchStart{pch: pch, cancel: pcancel, mdnsCh: mdnsCh}, nil
}

// lookupColdEarlyPeer builds a dialable peer hint from the local peer cache:
// host candidates (reachable on our own link regardless of our own srflx) or,
// when the caller has a srflx mapping or is behind a symmetric NAT, srflx
// candidates (mirroring routeWAN: a symmetric caller sprays at the node's
// endpoint-independent mapping and relies on the node's pong to the observed
// source; STUN's "cone" proves EIM only, so a port-restricted-cone node
// still drops the caller's first punch).
func (r *runner) lookupColdEarlyPeer(ctx context.Context, cache *peerCache, key string, srflx *link.Candidate, symmetric bool) (peer, bool) {
	if cache == nil {
		return peer{}, false
	}
	e, ok := cache.get(key, time.Now())
	if !ok || !usablePeerCacheEntry(e) {
		return peer{}, false
	}
	pub, err := parseHostKey(e.HostKey)
	if err != nil {
		return peer{}, false
	}
	dc := r.prepareDirectCandidates(ctx, e.Candidates, srflx, r.noHairpin.Load())
	wanUsable := srflx != nil || symmetric
	all := append(append([]link.Candidate(nil), dc.LAN...), dc.WANDirect...)
	if wanUsable {
		all = append(all, dc.WANPunch...)
	}
	all = dedupeCandidates(all)
	if len(all) == 0 {
		return peer{}, false
	}
	return peer{cands: all, hostPub: pub, wan: wanUsable, resume: e.Resume}, true
}

// startColdEarlyRace opens WAN pinholes for cached candidates and launches the
// early direct race gated on the node's PunchPing. The caller owns the returned
// cancel func and must defer it until the race concludes.
func (r *runner) startColdEarlyRace(ctx context.Context, cached peer, punchCh <-chan net.Addr) (chan *winner, context.CancelFunc) {
	// Only WAN candidates (srflx and public-unicast host) need a spray to
	// open the caller's NAT pinhole / IPv6 stateful firewall; non-public
	// LAN host candidates are reachable without one.
	r.spray(ctx, r.prepareWANCandidates(ctx, cached.cands, cached.wan, r.srflx, r.noHairpin.Load()), r.token, r.wanWindow())
	if !r.resumeMode {
		r.resumeMode = cached.resume && !r.cfg.DisableResume
	}
	earlyCh := make(chan *winner, 1)
	ectx, ecancel := context.WithCancel(ctx)
	earlyFlags := r.directFlags()
	go func() {
		earlyCh <- r.earlyDirectRaceFlags(ectx, cached.cands, cached.hostPub, r.token, earlyFlags, punchCh)
	}()
	return earlyCh, ecancel
}

// racePunchAndEarly races the relay's PunchResp against whichever early paths
// are running (cold early-punch, warm ticket-only dial, and/or passive mDNS LAN
// discovery). If an early path wins, it sets r.earlyW (when a winner exists),
// drains losing paths, refreshes the cache in the background (or folds the
// already-received PunchResp), and returns wonEarly=true.
func (r *runner) racePunchAndEarly(ctx context.Context, pr punchRace) (earlyPeer peer, wonEarly bool, res punchResult) {
	if pr.earlyCh == nil && pr.warmCh == nil && pr.mdnsCh == nil {
		return peer{}, false, <-pr.ech
	}

	putCache := func(res punchResult) {
		if res.err == nil && res.resp.OK && pr.cache != nil {
			pr.cache.put(pr.cacheKey, peerCacheEntry{
				Candidates: res.resp.Candidates,
				HostKey:    res.resp.HostKey,
				Resume:     res.resp.Resume,
			})
		}
	}
	// refresh consumes the relay's PunchResp in the background after an early
	// winner already won, refreshing the peer cache and closing the punch.
	refresh := func() {
		putCache(<-pr.ech)
		pr.closePunch()
	}

	// Race the relay's PunchResp against whichever early path is running: a nil
	// channel never fires in the select.
	for {
		select {
		case w := <-pr.earlyCh:
			pr.earlyCh = nil
			if w == nil {
				continue
			}
			// The direct path was proven before the relay answered: hand the
			// winner to run() and let the punch finish in the background to
			// refresh the cache.
			r.earlyW = w
			if pr.mdnsCancel != nil {
				pr.mdnsCancel()
			}
			go drainEarlyWinner(pr.warmCh)
			go drainMDNSResult(pr.mdnsCh)
			go refresh()
			return pr.earlyPeer, true, punchResult{}
		case w := <-pr.warmCh:
			pr.warmCh = nil
			if w == nil {
				continue
			}
			// The warm ticket-only dial won before the relay answered.
			r.earlyW = w
			if pr.mdnsCancel != nil {
				pr.mdnsCancel()
			}
			go drainEarlyWinner(pr.earlyCh)
			go drainMDNSResult(pr.mdnsCh)
			go refresh()
			return pr.warmPeer, true, punchResult{}
		case mr := <-pr.mdnsCh:
			pr.mdnsCh = nil
			if mr.win == nil {
				continue
			}
			r.earlyW = mr.win
			go drainEarlyWinner(pr.earlyCh)
			go drainEarlyWinner(pr.warmCh)
			go refresh()
			return mr.peer, true, punchResult{}
		case res = <-pr.ech:
			// The relay answered. Prefer an early winner that landed at the
			// same instant (it already consumed the node's token) over the
			// relay result; otherwise drain the still-pending early paths in
			// the background — neither can win any more.
			if p, ok := r.claimSimultaneousEarly(&pr, res, putCache); ok {
				return p, true, punchResult{}
			}
			// If the relay failed (not a definitive refusal) and mDNS is still
			// listening, give mDNS its bounded window to discover the peer on
			// the LAN before giving up.
			if pr.mdnsCh != nil && res.err != nil && !definitiveRefusal(res.err) {
				if mr, got, _ := r.waitMDNSFallback(ctx, pr.mdnsCh); got {
					pr.mdnsCh = nil
					if mr.win != nil || len(mr.peer.cands) > 0 {
						if mr.win != nil {
							r.earlyW = mr.win
						}
						go drainEarlyWinner(pr.earlyCh)
						go drainEarlyWinner(pr.warmCh)
						pr.closePunch()
						return mr.peer, true, punchResult{}
					}
				}
			}
			if pr.mdnsCancel != nil {
				pr.mdnsCancel()
			}
			go drainEarlyWinner(pr.earlyCh)
			go drainEarlyWinner(pr.warmCh)
			go drainMDNSResult(pr.mdnsCh)
			return peer{}, false, res
		}
	}
}

// claimSimultaneousEarly checks non-blockingly whether any early path landed at
// the same instant as the relay's PunchResp, preferring the early winner since
// it already consumed the node's token.
func (r *runner) claimSimultaneousEarly(pr *punchRace, res punchResult, putCache func(punchResult)) (peer, bool) {
	select {
	case w := <-pr.earlyCh:
		pr.earlyCh = nil
		if w != nil {
			putCache(res)
			r.earlyW = w
			if pr.mdnsCancel != nil {
				pr.mdnsCancel()
			}
			go drainEarlyWinner(pr.warmCh)
			go drainMDNSResult(pr.mdnsCh)
			pr.closePunch()
			return pr.earlyPeer, true
		}
	case w := <-pr.warmCh:
		pr.warmCh = nil
		if w != nil {
			putCache(res)
			r.earlyW = w
			if pr.mdnsCancel != nil {
				pr.mdnsCancel()
			}
			go drainEarlyWinner(pr.earlyCh)
			go drainMDNSResult(pr.mdnsCh)
			pr.closePunch()
			return pr.warmPeer, true
		}
	case mr := <-pr.mdnsCh:
		pr.mdnsCh = nil
		if mr.win != nil {
			putCache(res)
			r.earlyW = mr.win
			go drainEarlyWinner(pr.earlyCh)
			go drainEarlyWinner(pr.warmCh)
			pr.closePunch()
			return mr.peer, true
		}
	default:
	}
	return peer{}, false
}

// finishPunchResp validates and parses the relay's PunchResp, surfaces
// punch-denied warnings, computes WAN direct usability, and updates the peer
// cache.
func (r *runner) finishPunchResp(res punchResult, srflx *link.Candidate, symmetric bool, cache *peerCache, key string) (peer, error) {
	if res.err != nil {
		r.warnPunchDenied(res.err)
		return peer{}, res.err
	}
	if !res.resp.OK {
		msg := res.resp.Error
		if msg == "" {
			msg = "punch refused"
		}
		err := link.NewSignalError(res.resp.Code, msg)
		r.warnPunchDenied(err)
		return peer{}, err
	}
	pub, err := parseHostKey(res.resp.HostKey)
	if err != nil {
		return peer{}, fmt.Errorf("punch host key: %w", err)
	}
	p := peer{cands: res.resp.Candidates, hostPub: pub, resume: res.resp.Resume}
	// Mirror routeWAN: a node behind a symmetric NAT advertises no srflx
	// candidate, so hasCandidateType(..., "srflx") already excludes symmetric
	// nodes. A symmetric caller (srflx == nil, symmetric == true) may still
	// attempt direct-wan: it omits its per-destination srflx, sprays probes at
	// the node's endpoint-independent mapping, and relies on the node's pong to
	// the caller's observed source. STUN's "cone" verdict proves EIM only (not
	// filtering), so a port-restricted-cone node still drops the caller's first
	// punch.
	p.wan = wanDirectUsable(filterHairpinCandidates(res.resp.Candidates, srflx, r.noHairpin.Load()), srflx, symmetric)
	if cache != nil {
		cache.put(key, peerCacheEntry{Candidates: res.resp.Candidates, HostKey: res.resp.HostKey, Resume: res.resp.Resume})
	}
	return p, nil
}

// punchResult is one PunchResp (or its transport error), delivered on a channel
// so the exchange can overlap the early dial.
type punchResult struct {
	resp link.PunchResp
	err  error
}

// gatherStun learns the caller's IPv4 server-reflexive mapping and whether its
// IPv4 NAT is symmetric. Kept as a convenience wrapper over gatherStunDual for
// tests that only inspect IPv4 classification.
func (r *runner) gatherStun(ctx context.Context) (*link.Candidate, bool) {
	s4, _, sym := r.gatherStunDual(ctx)
	return s4, sym
}

// gatherStunDual learns the caller's IPv4 server-reflexive mapping, IPv6
// server-reflexive mapping (when the host has a local global IPv6 address),
// and whether its IPv4 NAT is symmetric. A disabled or failing STUN returns
// (nil, nil, false): the caller still punches for a LAN link.
//
// It consults the interface-fingerprinted short-TTL NAT cache first (see
// natcache.go): a repeat dial on the same network skips the dual-STUN wait that
// a blocked or throttled secondary server would otherwise cost every time.
func (r *runner) gatherStunDual(ctx context.Context) (*link.Candidate, *link.Candidate, bool) {
	if r.onStunGather != nil {
		r.onStunGather(ctx)
	}
	relayHost, _ := splitRelay(r.cfg.Relay)
	primary, secondaries := stun.ResolveLegs(stun.LegsConfig{
		Primary:   r.cfg.StunPrimary,
		Secondary: r.cfg.StunSecondary,
		RelayHost: relayHost,
	})
	if disabledStun(primary) {
		return nil, nil, false
	}

	// Consult the cache *before* any DNS resolution, keyed on the normalized
	// raw server strings. Keying on the resolved addresses (as this once did)
	// forced a lookup for all servers on every dial and broke the hit on a
	// round-robin/Anycast secondary whose resolved IP changes between dials.
	// With the raw key, a warm cache decides the probe's shape — or skips it
	// entirely — with zero resolver work, so a slow or poisoned secondary
	// resolver never costs a dial.
	normPrimary := strings.ToLower(strings.TrimSpace(primary))
	normSecParts := make([]string, 0, len(secondaries))
	for _, s := range secondaries {
		if t := strings.ToLower(strings.TrimSpace(s)); t != "" {
			normSecParts = append(normSecParts, t)
		}
	}
	normSecondary := strings.Join(normSecParts, ",")
	cache := r.natCache()
	var key string
	var cached natCacheEntry
	var hit bool
	if cache != nil {
		key = natCacheKey(r.natFingerprint(), normPrimary, normSecondary)
		cached, hit = cache.get(key, time.Now())
	}

	probeSecondaries := secondaries
	r.noHairpin.Store(false)
	if hit {
		r.noHairpin.Store(cached.NoHairpin)
		switch cached.Class {
		case natCacheSymmetric:
			// Keep probing all STUN servers: a symmetric caller's port-stride
			// pair (p1, p2) is a property of the current socket's mapping, so a
			// repeat dial must re-learn the fresh pair the node predicts the
			// caller's next NAT port from. Skipping STUN would leave the caller
			// with no srflx and force the relay fallback.
		case natCacheBlocked:
			return nil, r.detectSTUNV6(ctx, primary, secondaries, v6CacheStunTimeout), false
		case natCacheCone, natCachePrimaryOnly:
			// Query the primary only, which still yields the new socket's fresh
			// srflx port, while the secondaries — which may stall or time out —
			// are skipped instead of stalling the gather. Resolve only the
			// primary: the secondaries' DNS is never consulted.
			probeSecondaries = nil
		case natCacheSplit:
			// Keep probing all servers so a split-tunnel routing-rule change is
			// noticed, while retaining the primary mapping and never treating
			// the NAT as symmetric.
		default:
			// An unknown class (never served by get) is treated as a miss.
			r.noHairpin.Store(false)
			hit = false
		}
	}
	res, srflx, srflx6, err := r.detectSTUNDual(ctx, primary, probeSecondaries, stunGatherTimeout, v6StunGrace)
	if err != nil {
		// Only a canceled, expired, or unresolved probe reaches here: no verdict to cache.
		return nil, nil, false
	}
	if cache != nil && res.V4.Class != "" {
		// A cone without a valid primary mapping was inferred from secondary legs,
		// not the primary, so caching "cone => probe the primary only" would lock
		// every later dial onto a silent primary and lose the srflx. Every other
		// class caches as before.
		canCache := res.V4.Mapped.IsValid() || res.V4.Class != stun.NATCone
		if canCache {
			cacheClass(cache, key, res.V4.Class, hit, cached)
		}
		// On a fresh (non-hairpin) IPv4 srflx mapping, asynchronously test
		// whether the NAT supports hairpinning. Best-effort and never blocks
		// the dial; a non-reply records NoHairpin for subsequent dials.
		// Gate on canCache so a silent-primary cone neither sends a wasted
		// probe nor risks touching a stale cache entry.
		if canCache && srflx != nil && res.V4.Class != stun.NATSymmetric && (!hit || !cached.NoHairpin) {
			probeCtx := r.udpContext()
			if probeCtx == nil {
				probeCtx = ctx
			}
			go r.probeAndCacheHairpin(probeCtx, cache, key, srflx)
		}
	}
	return srflx, srflx6, res.V4.Class == stun.NATSymmetric
}

// cacheClass records the classification of a fresh dual-STUN probe under key.
// It never overwrites a "cone" entry with the weaker "primary_only" one while
// the primary is still answering: a primary-only hit re-probes with the same
// single-server shape and comes back NATUnknown, which must not erase the fact
// that the mapping was proven endpoint-independent. It also preserves NoHairpin
// when refreshing a valid entry for the same key.
func cacheClass(cache *natCache, key, class string, hit bool, cached natCacheEntry) {
	noHairpin := hit && cached.NoHairpin
	switch class {
	case stun.NATCone:
		cache.putEntry(key, natCacheEntry{Class: natCacheCone, NoHairpin: noHairpin})
	case stun.NATSplitExit:
		cache.putEntry(key, natCacheEntry{Class: natCacheSplit, NoHairpin: noHairpin})
	case stun.NATSymmetric:
		cache.putEntry(key, natCacheEntry{Class: natCacheSymmetric, NoHairpin: noHairpin})
	case stun.NATUDPBlocked:
		cache.putEntry(key, natCacheEntry{Class: natCacheBlocked, NoHairpin: noHairpin})
	case stun.NATStunTimeout:
		// Transient STUN timeout (e.g. during an interface roam): do not cache
		// as natCacheBlocked (which would lock out IPv4 STUN for 60s), and
		// leave any existing non-blocked entry intact.
		return
	case stun.NATUnknown:
		if hit && cached.Class == natCacheCone {
			cache.putEntry(key, natCacheEntry{Class: natCacheCone, NoHairpin: noHairpin})
			return
		}
		cache.putEntry(key, natCacheEntry{Class: natCachePrimaryOnly, NoHairpin: noHairpin})
	}
}

// ── race ────────────────────────────────────────────────────────────────────
