package dial

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

func (r *runner) run(ctx context.Context) error {
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		// No local UDP socket: the relay is the only path.
		_, rerr := r.race(ctx, peer{})
		return rerr
	}
	r.udpBoundEpoch.Store(r.roamEpoch.Load())
	defer r.shutdownUDP()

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
			return err
		}
		r.dbg("cold start: %v (retrying in %s)", err, delay)
		if !sleepCtx(ctx, delay) {
			return ctx.Err()
		}
	}
	if r.resumeMode {
		return r.pipeResume(ctx, w, carry)
	}
	return r.pipe(ctx, w)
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
	r.resumeMode = p.resume && env.Bool("TUNN_RESUME", true)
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
			r.guardEarly0RTT(ctx, w)
			return w, nil, nil
		}
		if r.awaitEarly0RTT(ctx, w) {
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
	return proto.IsDefinitiveRefusalCode(proto.ErrorCode(err))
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
	r.udpBoundEpoch.Store(r.roamEpoch.Load())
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
func wanDirectUsable(nodeCands []proto.Candidate, srflx *proto.Candidate, symmetric bool) bool {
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
	// they overlap the warm race and the relay punch below.
	type natRes struct {
		srflx     *proto.Candidate
		srflx6    *proto.Candidate
		symmetric bool
	}
	natCh := make(chan natRes, 1)
	go func() {
		s4, s6, sym := r.gatherStunDual(ctx)
		natCh <- natRes{srflx: s4, srflx6: s6, symmetric: sym}
	}()

	// Warm LAN start (ticket-only): cached host candidates + a pinned host key +
	// a cached TLS session ticket → dial ticket-only in 0-RTT with NO relay
	// punch at all. It runs AHEAD of the punch: a hit returns without ever
	// starting the relay, and a miss (node restarted, port changed, ticket
	// rotated) falls through to the cold start below.
	var warmCh chan *winner
	var warmPeer peer
	warmLocal := false
	if allowEarly && cache != nil {
		if e, ok := cache.get(key, time.Now()); ok && usablePeerCacheEntry(e) {
			if pub, err := parseHostKey(e.HostKey); err == nil {
				if host := r.filterRoutableCandidates(lanHostCandidates(e.Candidates)); len(host) > 0 {
					if tc := r.ticketCacheFor(pub); tc.hasTicket() {
						r.resumeMode = e.Resume && env.Bool("TUNN_RESUME", true)
						tlsx := pinTLSTicketCached(pub, r.directFlags(), tc)
						warmPeer = peer{cands: host, hostPub: pub, resume: e.Resume}
						warmLocal = hasLocalLan(netiface.List(), host)
						warmCh = make(chan *winner, 1)
						wctx, wcancel := context.WithCancel(ctx)
						defer wcancel()
						go func() { warmCh <- r.ticketDirectRace(wctx, host, tlsx) }()
					}
				}
			}
		}
	}
	if warmCh != nil && warmLocal {
		// Give the warm dial a short head start before the relay punch only
		// when a cached host candidate shares a local subnet (or loopback):
		// an on-LAN warm hit lands in ~10–20ms, while an off-LAN caller whose
		// cached host candidates belong to another network skips the wait and
		// starts the relay punch immediately (warmCh still races alongside).
		t := time.NewTimer(warmHeadStart)
		select {
		case w := <-warmCh:
			t.Stop()
			if w != nil {
				r.earlyW = w
				return warmPeer, nil
			}
			// A definitive miss: fall through to the cold start.
			warmCh = nil
		case <-t.C:
			t.Stop()
			// Still pending: keep it racing against the relay punch below.
		case <-ctx.Done():
			t.Stop()
			return peer{}, ctx.Err()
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
	var pch RelayPunch
	var pcancel context.CancelFunc
	var err error
	if mdnsCh != nil {
		type startRes struct {
			pch RelayPunch
			err error
		}
		var pctx context.Context
		pctx, pcancel = context.WithCancel(ctx)
		sch := make(chan startRes, 1)
		go func() {
			p, e := r.transport.StartPunch(pctx)
			sch <- startRes{pch: p, err: e}
		}()
		select {
		case mr := <-mdnsCh:
			mdnsCh = nil
			if mr.win != nil {
				pcancel()
				go func() {
					if sr := <-sch; sr.pch != nil {
						_ = sr.pch.Close()
					}
				}()
				go drainEarlyWinner(warmCh)
				r.earlyW = mr.win
				return mr.peer, nil
			}
			// mDNS finished without a winner; wait for StartPunch.
			sr := <-sch
			pch, err = sr.pch, sr.err
		case sr := <-sch:
			pch, err = sr.pch, sr.err
		case <-ctx.Done():
			pcancel()
			go func() {
				if sr := <-sch; sr.pch != nil {
					_ = sr.pch.Close()
				}
			}()
			mdnsCancel()
			go drainEarlyWinner(warmCh)
			go drainMDNSResult(mdnsCh)
			return peer{}, ctx.Err()
		}
		if err != nil {
			pcancel()
			if definitiveRefusal(err) || mdnsCh == nil {
				mdnsCancel()
				go drainEarlyWinner(warmCh)
				go drainMDNSResult(mdnsCh)
				return peer{}, err
			}
			// Relay failed (possibly offline): give mDNS discovery its bounded
			// window to find the peer on the LAN.
			t := time.NewTimer(r.mdnsTimeout())
			defer t.Stop()
			select {
			case mr := <-mdnsCh:
				mdnsCh = nil
				if mr.win != nil {
					go drainEarlyWinner(warmCh)
					r.earlyW = mr.win
					return mr.peer, nil
				}
				if len(mr.peer.cands) > 0 {
					go drainEarlyWinner(warmCh)
					return mr.peer, nil
				}
			case <-t.C:
				mdnsCancel()
				go drainMDNSResult(mdnsCh)
			case <-ctx.Done():
				mdnsCancel()
				go drainEarlyWinner(warmCh)
				go drainMDNSResult(mdnsCh)
				return peer{}, ctx.Err()
			}
			go drainEarlyWinner(warmCh)
			return peer{}, err
		}
	} else {
		pch, err = r.transport.StartPunch(ctx)
		if err != nil {
			return peer{}, err
		}
	}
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

	// Cold early-punch hint. Usable when it names candidates we can dial early:
	// host candidates (reachable on our own link regardless of our own srflx) or,
	// when the caller has a srflx mapping or is behind a symmetric NAT, srflx
	// candidates (mirroring routeWAN: a symmetric caller sprays at the node's
	// endpoint-independent mapping and relies on the node's pong to the observed
	// source; STUN's "cone" proves EIM only, so a port-restricted-cone node
	// still drops the caller's first punch).
	var cached peer
	hit := false
	if allowEarly && cache != nil {
		if e, ok := cache.get(key, time.Now()); ok && usablePeerCacheEntry(e) {
			if pub, err := parseHostKey(e.HostKey); err == nil {
				eCands := r.filterRoutableCandidates(synthesizeNAT64Candidates(ctx, e.Candidates))
				lan := lanHostCandidates(eCands)
				wanDirect := wanDirectCandidates(eCands)
				var wanPunch []proto.Candidate
				wanUsable := srflx != nil || symmetric
				if wanUsable {
					wanPunch = filterHairpinCandidates(wanPunchCandidates(eCands), srflx, r.noHairpin.Load())
				}
				all := dedupeCandidates(append(append(append([]proto.Candidate{}, lan...), wanDirect...), wanPunch...))
				if len(all) > 0 {
					cached = peer{cands: all, hostPub: pub, wan: wanUsable, resume: e.Resume}
					hit = true
				}
			}
		}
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
		// Only WAN candidates (srflx and public-unicast host) need a spray to
		// open the caller's NAT pinhole / IPv6 stateful firewall; non-public
		// LAN host candidates are reachable without one.
		r.spray(ctx, wanCandidates(cached.cands), r.token, r.wanWindow())
		if !r.resumeMode {
			r.resumeMode = cached.resume && env.Bool("TUNN_RESUME", true)
		}
		earlyCh = make(chan *winner, 1)
		ectx, ecancel := context.WithCancel(ctx)
		defer ecancel()
		earlyFlags := r.directFlags()
		go func() {
			earlyCh <- r.earlyDirectRaceFlags(ectx, cached.cands, cached.hostPub, r.token, earlyFlags, punchCh)
		}()
	}

	// The punch exchange runs in its own goroutine so a cached-candidate win can
	// pre-empt the relay round trip.
	ech := make(chan punchResult, 1)
	go func() {
		resp, err := pch.Exchange(proto.PunchReq{Token: r.token, Candidates: r.callerCandidates(srflx, srflx6)})
		ech <- punchResult{resp: resp, err: err}
	}()

	// refresh consumes the relay's PunchResp in the background after an early
	// winner already won, refreshing the peer cache and closing the punch.
	refresh := func() {
		res := <-ech
		if res.err == nil && res.resp.OK && cache != nil {
			cache.put(key, peerCacheEntry{Candidates: res.resp.Candidates, HostKey: res.resp.HostKey, Resume: res.resp.Resume})
		}
		closePunch()
	}

	var res punchResult
	// foldResp refreshes the peer cache from the relay's PunchResp once it is
	// known (used when an early winner pre-empted the relay).
	foldResp := func() {
		if res.err == nil && res.resp.OK && cache != nil {
			cache.put(key, peerCacheEntry{Candidates: res.resp.Candidates, HostKey: res.resp.HostKey, Resume: res.resp.Resume})
		}
	}
	if hit || warmCh != nil || mdnsCh != nil {
		// Race the relay's PunchResp against whichever early path is running:
		// the cold early-punch (earlyCh, when a cached candidate is dialable),
		// the warm ticket-only dial (warmCh, when the head start above did not
		// already settle it), and/or passive mDNS LAN discovery (mdnsCh). A nil
		// channel never fires in the select.
	race:
		for {
			select {
			case w := <-earlyCh:
				earlyCh = nil
				if w == nil {
					continue
				}
				// The direct path was proven before the relay answered: hand
				// the winner to run() and let the punch finish in the
				// background to refresh the cache.
				r.earlyW = w
				if mdnsCancel != nil {
					mdnsCancel()
				}
				go drainMDNSResult(mdnsCh)
				go refresh()
				return cached, nil
			case w := <-warmCh:
				warmCh = nil
				if w == nil {
					continue
				}
				// The warm ticket-only dial won before the relay answered.
				r.earlyW = w
				if mdnsCancel != nil {
					mdnsCancel()
				}
				go drainMDNSResult(mdnsCh)
				go refresh()
				return warmPeer, nil
			case mr := <-mdnsCh:
				mdnsCh = nil
				if mr.win == nil {
					continue
				}
				r.earlyW = mr.win
				go drainEarlyWinner(earlyCh)
				go drainEarlyWinner(warmCh)
				go refresh()
				return mr.peer, nil
			case res = <-ech:
				// The relay answered. Prefer an early winner that landed at
				// the same instant (it already consumed the node's token) over
				// the relay result; otherwise drain the still-pending early
				// paths in the background — neither can win any more.
				select {
				case w := <-earlyCh:
					earlyCh = nil
					if w != nil {
						foldResp()
						r.earlyW = w
						if mdnsCancel != nil {
							mdnsCancel()
						}
						go drainMDNSResult(mdnsCh)
						closePunch()
						return cached, nil
					}
				case w := <-warmCh:
					warmCh = nil
					if w != nil {
						foldResp()
						r.earlyW = w
						if mdnsCancel != nil {
							mdnsCancel()
						}
						go drainMDNSResult(mdnsCh)
						closePunch()
						return warmPeer, nil
					}
				case mr := <-mdnsCh:
					mdnsCh = nil
					if mr.win != nil {
						foldResp()
						r.earlyW = mr.win
						go drainEarlyWinner(earlyCh)
						go drainEarlyWinner(warmCh)
						closePunch()
						return mr.peer, nil
					}
				default:
				}
				// If the relay failed (not a definitive refusal) and mDNS is
				// still listening, give mDNS its bounded window to discover
				// the peer on the LAN before giving up.
				if mdnsCh != nil && res.err != nil && !definitiveRefusal(res.err) {
					t := time.NewTimer(r.mdnsTimeout())
					select {
					case mr := <-mdnsCh:
						t.Stop()
						mdnsCh = nil
						if mr.win != nil {
							r.earlyW = mr.win
							go drainEarlyWinner(earlyCh)
							go drainEarlyWinner(warmCh)
							closePunch()
							return mr.peer, nil
						}
						if len(mr.peer.cands) > 0 {
							go drainEarlyWinner(earlyCh)
							go drainEarlyWinner(warmCh)
							closePunch()
							return mr.peer, nil
						}
					case <-t.C:
						t.Stop()
					case <-ctx.Done():
						t.Stop()
					}
				}
				if mdnsCancel != nil {
					mdnsCancel()
				}
				go drainEarlyWinner(earlyCh)
				go drainEarlyWinner(warmCh)
				go drainMDNSResult(mdnsCh)
				break race
			}
		}
	} else {
		res = <-ech
	}
	closePunch()
	if res.err != nil {
		r.warnPunchDenied(res.err)
		return peer{}, res.err
	}
	if !res.resp.OK {
		msg := res.resp.Error
		if msg == "" {
			msg = "punch refused"
		}
		err := proto.NewSignalError(res.resp.Code, msg)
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
	if punchCh != nil {
		r.setPendingPunch(r.token, punchCh, punchUnwatch)
		punchHandedOff = true
	}
	return p, nil
}

// punchResult is one PunchResp (or its transport error), delivered on a channel
// so the exchange can overlap the early dial.
type punchResult struct {
	resp proto.PunchResp
	err  error
}

// gatherStun learns the caller's IPv4 server-reflexive mapping and whether its
// IPv4 NAT is symmetric. Kept as a convenience wrapper over gatherStunDual for
// tests that only inspect IPv4 classification.
func (r *runner) gatherStun(ctx context.Context) (*proto.Candidate, bool) {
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
func (r *runner) gatherStunDual(ctx context.Context) (*proto.Candidate, *proto.Candidate, bool) {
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
		key = natCacheKey(ifaceFingerprint(), normPrimary, normSecondary)
		cached, hit = cache.get(key, time.Now())
	}

	probeSecondaries := secondaries
	r.noHairpin.Store(false)
	if hit {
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
		case natCacheHairpin:
			// Same primary-only fast path as "cone", plus remember that this
			// NAT does not hairpin so same-public-IPv4 WAN punches are skipped.
			probeSecondaries = nil
			r.noHairpin.Store(true)
		default:
			// An unknown class (never served by get) is treated as a miss.
			hit = false
		}
	}
	res, srflx, srflx6, err := r.detectSTUNDual(ctx, primary, probeSecondaries, stunGatherTimeout, v6StunGrace)
	if err != nil {
		// Only a canceled, expired, or unresolved probe reaches here: no verdict to cache.
		return nil, nil, false
	}
	if cache != nil && res.V4.Class != "" {
		// A cone with an invalid mapping is not a usable verdict: the mapping it was
		// inferred from belongs to a secondary leg, not the primary, so caching
		// "cone => probe the primary only" would lock every later dial onto a silent
		// primary and it would never regain an srflx. Every other class caches as before.
		if srflx != nil || res.V4.Class != stun.NATCone {
			cacheClass(cache, key, res.V4.Class, hit, cached)
		}
		// On a fresh (non-hairpin) IPv4 srflx mapping, asynchronously test
		// whether the NAT supports hairpinning. Best-effort and never blocks
		// the dial; a non-reply caches natCacheHairpin for subsequent dials.
		if srflx != nil && res.V4.Class != stun.NATSymmetric && (!hit || cached.Class != natCacheHairpin) {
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
// that the mapping was proven endpoint-independent.
func cacheClass(cache *natCache, key, class string, hit bool, cached natCacheEntry) {
	switch class {
	case stun.NATCone:
		cache.put(key, natCacheCone)
	case stun.NATSplitExit:
		cache.put(key, natCacheSplit)
	case stun.NATSymmetric:
		cache.put(key, natCacheSymmetric)
	case stun.NATUDPBlocked, stun.NATStunTimeout:
		cache.put(key, natCacheBlocked)
	case stun.NATUnknown:
		if hit && (cached.Class == natCacheCone || cached.Class == natCacheHairpin) {
			cache.put(key, cached.Class)
			return
		}
		cache.put(key, natCachePrimaryOnly)
	}
}

// ── race ────────────────────────────────────────────────────────────────────
