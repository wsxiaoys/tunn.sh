package dial

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/netwin"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

func (r *runner) run(ctx context.Context) error {
	if err := r.initUDP(ctx); err != nil {
		// No local UDP socket: the relay is the only path.
		_, rerr := r.race(ctx, peer{})
		return rerr
	}
	defer r.shutdownUDP()

	r.token = newToken()

	p, perr := r.learn(ctx)
	if perr == nil {
		r.lastPeer = p
		// The punch succeeded, so the relay master is warm: refresh the
		// caller's client, ssh config and skill in the background.
		r.spawnSync()
	} else if definitiveRefusal(perr) {
		// The server refused the target outright (unknown/offline/denied): the
		// relay fallback (`ssh -W` to the same relay) would reject it
		// identically, so surface the server's own message at once instead of
		// spending a second relay round trip on a path that cannot work.
		return perr
	} else {
		r.dbg("punch: %v (using the relay)", perr)
	}
	// Resume mode is opt-in per node (its punch names the capability) and per
	// run (TUNN_RESUME=false forces the legacy raw pipe). A punch failure is not a
	// resume-capable peer, so it keeps the exact previous behavior.
	r.resumeMode = p.resume && env.Bool("TUNN_RESUME", true)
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
			return r.pipeResume(ctx, w, nil)
		}
		if r.awaitEarly0RTT(ctx, w) {
			r.dbg("%s link (early punch)", w.kind)
			r.reportRoute(w)
			return r.pipe(ctx, w)
		}
	}

	var (
		w     *winner
		carry <-chan *winner
	)
	if r.relayFirstEnabled() {
		var err error
		w, carry, err = r.relayFirstRace(ctx, p)
		if err != nil {
			return err
		}
		r.dbg("%s link (relay-first)", w.kind)
	} else {
		var err error
		w, err = r.race(ctx, p)
		if err != nil {
			return err
		}
		r.dbg("%s link", w.kind)
	}
	if r.resumeMode {
		return r.pipeResume(ctx, w, carry)
	}
	return r.pipe(ctx, w)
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

// bind returns the caller's local UDP socket: the shared transport for STUN,
// punch probes and QUIC, so LAN and WAN see the same NAT mapping.
func (r *runner) bind() (net.PacketConn, error) {
	if r.cfg.newSocket != nil {
		return r.cfg.newSocket()
	}
	pc, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	netwin.TuneUDPBuffers(pc)
	return pc, nil
}

var errUDPShutdown = errors.New("dial: UDP transport shut down")

// initUDP binds a local UDP socket, installs quic.Transport + STUN channel
// views, and starts readNonQUIC on a child context so rebindUDP can replace the
// socket cleanly without racing older readers. Returns errUDPShutdown if
// shutdownUDP has already run, ensuring no socket leaks after runner.run exits.
func (r *runner) initUDP(ctx context.Context) error {
	r.udpMu.RLock()
	shut := r.udpShutdown
	r.udpMu.RUnlock()
	if shut {
		return errUDPShutdown
	}
	pc, err := r.bind()
	if err != nil {
		return err
	}
	// The raw UDP socket goes straight to quic.Transport, so the transport owns
	// every read: it decodes QUIC packets natively and hands the rest back
	// through ReadNonQUICPacket (readNonQUIC feeds the STUN client). On close,
	// close the transport first (unblocking its reader) and then the socket.
	tr := &quic.Transport{Conn: pc}
	closed := make(chan struct{})
	stunCh := make(chan stun.Datagram, 32)
	stunPC := stun.NewChanConn(tr.WriteTo, tr.Conn.LocalAddr, stunCh, closed)
	udpCtx, udpCancel := context.WithCancel(ctx)

	r.udpMu.Lock()
	if r.udpShutdown {
		r.udpMu.Unlock()
		udpCancel()
		close(closed)
		_ = tr.Close()
		_ = pc.Close()
		return errUDPShutdown
	}
	r.pc = pc
	r.tr = tr
	r.stunCh = stunCh
	r.stunPC = stunPC
	r.udpClosed = closed
	r.udpCtx = udpCtx
	r.udpCancel = udpCancel
	r.udpMu.Unlock()

	go r.readNonQUIC(udpCtx, tr, stunCh)
	return nil
}

// closeUDP tears down the runner's current UDP transport and socket (if any).
// Safe to call repeatedly or when no socket is bound.
func (r *runner) closeUDP() {
	r.teardownUDP(false)
}

// shutdownUDP permanently marks the runner's UDP transport shut down and tears
// down any active socket immediately without waiting on r.raceMu.
func (r *runner) shutdownUDP() {
	r.teardownUDP(true)
}

func (r *runner) teardownUDP(markShutdown bool) {
	r.udpMu.Lock()
	if markShutdown {
		r.udpShutdown = true
	}
	closed := r.udpClosed
	cancel := r.udpCancel
	tr := r.tr
	pc := r.pc
	retired := r.retired
	r.udpClosed = nil
	r.udpCancel = nil
	r.udpCtx = nil
	r.tr = nil
	r.pc = nil
	r.stunPC = nil
	r.stunCh = nil
	r.retired = nil
	r.udpMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if closed != nil {
		close(closed)
	}
	if tr != nil {
		_ = tr.Close()
	}
	if pc != nil {
		_ = pc.Close()
	}
	for _, u := range retired {
		u.close()
	}
}

// rebindUDP replaces the runner's UDP socket and QUIC transport so a defunct
// socket (after mobile suspend, Wi-Fi↔5G handoff, or ENOTCONN) does not wedge
// resume redials. Caller holds r.raceMu (only called from redial while
// detached, or from probeUpgrade while on pathRelay). If bind fails, UDP fields
// stay nil and rebindNeeded remains set so redial safely falls back to the
// relay and retries binding next time.
func (r *runner) rebindUDP(ctx context.Context) {
	r.closeUDP()
	if err := r.initUDP(ctx); err != nil {
		if !errors.Is(err, errUDPShutdown) {
			r.dbg("resume: UDP rebind failed (%v); falling back to relay", err)
			r.rebindNeeded.Store(true)
		}
	}
}

func (r *runner) currentPC() net.PacketConn {
	r.udpMu.RLock()
	pc := r.pc
	r.udpMu.RUnlock()
	return pc
}

func (r *runner) currentTR() *quic.Transport {
	r.udpMu.RLock()
	tr := r.tr
	r.udpMu.RUnlock()
	return tr
}

func (r *runner) currentStunPC() *stun.ChanConn {
	r.udpMu.RLock()
	sp := r.stunPC
	r.udpMu.RUnlock()
	return sp
}

// readNonQUIC drains the datagrams quic.Transport classifies as non-QUIC (both
// leading bits of the first byte clear), forwarding STUN replies to the STUN
// client view. A punch probe is the node's direct-path proof: it wakes the
// watcher registered for that token (so a route can dial without waiting for the
// relay's PunchResp) and, for a Ping, answers with a Pong so the node stops
// spraying early. An unregistered token is ignored — a probe the caller never
// asked for must not draw a reply.
func (r *runner) readNonQUIC(ctx context.Context, tr *quic.Transport, stunCh chan stun.Datagram) {
	if tr == nil {
		return
	}
	buf := make([]byte, 65535)
	for {
		n, addr, err := tr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			return
		}
		b := buf[:n]
		if proto.IsPunchProbe(b) {
			tok := proto.PunchToken(b)
			if tok == "" || !r.waiter.signalPunch(tok, addr) {
				continue
			}
			if proto.PunchKind(b) == proto.PunchKindPing {
				_, _ = tr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPong, tok), addr)
			}
			continue
		}
		if !stun.IsPacket(b) {
			continue
		}
		cb := make([]byte, n)
		copy(cb, b)
		select {
		case stunCh <- stun.Datagram{Data: cb, Addr: addr}:
		default:
		}
	}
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
				if host := lanHostCandidates(e.Candidates); len(host) > 0 {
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

	// Start ssh (ControlMaster + punch stream).
	pch, err := r.transport.StartPunch(ctx)
	if err != nil {
		return peer{}, err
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
				lan := lanHostCandidates(e.Candidates)
				wanDirect := wanDirectCandidates(e.Candidates)
				var wanPunch []proto.Candidate
				wanUsable := srflx != nil || symmetric
				if wanUsable {
					wanPunch = wanPunchCandidates(e.Candidates)
				}
				all := dedupeCandidates(append(append(append([]proto.Candidate{}, lan...), wanDirect...), wanPunch...))
				if len(all) > 0 {
					cached = peer{cands: all, hostPub: pub, wan: wanUsable, resume: e.Resume}
					hit = true
				}
			}
		}
	}
	var earlyCh chan *winner
	if hit {
		seen := r.watchPunch(r.token)
		defer r.unwatchPunch(r.token)
		// Only WAN candidates (srflx and public-unicast host) need a spray to
		// open the caller's NAT pinhole / IPv6 stateful firewall; non-public
		// LAN host candidates are reachable without one.
		r.launchSpray(ctx, wanCandidates(cached.cands), r.token, r.wanWindow())
		if !r.resumeMode {
			r.resumeMode = cached.resume && env.Bool("TUNN_RESUME", true)
		}
		earlyCh = make(chan *winner, 1)
		ectx, ecancel := context.WithCancel(ctx)
		defer ecancel()
		earlyFlags := r.directFlags()
		go func() {
			earlyCh <- r.earlyDirectRaceFlags(ectx, cached.cands, cached.hostPub, r.token, earlyFlags, seen)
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
		_ = pch.Close()
	}

	var res punchResult
	// foldResp refreshes the peer cache from the relay's PunchResp once it is
	// known (used when an early winner pre-empted the relay).
	foldResp := func() {
		if res.err == nil && res.resp.OK && cache != nil {
			cache.put(key, peerCacheEntry{Candidates: res.resp.Candidates, HostKey: res.resp.HostKey, Resume: res.resp.Resume})
		}
	}
	if hit || warmCh != nil {
		// Race the relay's PunchResp against whichever early path is running:
		// the cold early-punch (earlyCh, when a cached candidate is dialable)
		// and/or the warm ticket-only dial (warmCh, when the head start above
		// did not already settle it). A nil channel never fires in the select.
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
				go refresh()
				return cached, nil
			case w := <-warmCh:
				warmCh = nil
				if w == nil {
					continue
				}
				// The warm ticket-only dial won before the relay answered.
				r.earlyW = w
				go refresh()
				return warmPeer, nil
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
						_ = pch.Close()
						return cached, nil
					}
				case w := <-warmCh:
					warmCh = nil
					if w != nil {
						foldResp()
						r.earlyW = w
						_ = pch.Close()
						return warmPeer, nil
					}
				default:
				}
				go drainEarlyWinner(earlyCh)
				go drainEarlyWinner(warmCh)
				break race
			}
		}
	} else {
		res = <-ech
	}
	_ = pch.Close()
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
	p.wan = wanDirectUsable(res.resp.Candidates, srflx, symmetric)
	if cache != nil {
		cache.put(key, peerCacheEntry{Candidates: res.resp.Candidates, HostKey: res.resp.HostKey, Resume: res.resp.Resume})
	}
	return p, nil
}

// punchResult is one PunchResp (or its transport error), delivered on a channel
// so the exchange can overlap the early dial.
type punchResult struct {
	resp proto.PunchResp
	err  error
}

func (r *runner) hasPublicIPv6() bool {
	if r.cfg.hasPublicV6 != nil {
		return r.cfg.hasPublicV6()
	}
	return netiface.HasPublicIPv6(netiface.List())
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
	primary := r.stunServer(r.cfg.StunPrimary, "TUNN_STUN")
	if disabledStun(primary) {
		return nil, nil, false
	}
	secondary := r.stunServer(r.cfg.StunSecondary, "TUNN_STUN_SECONDARY")

	// Consult the cache *before* any DNS resolution, keyed on the normalized
	// raw server strings. Keying on the resolved addresses (as this once did)
	// forced a lookup for both servers on every dial and broke the hit on a
	// round-robin/Anycast secondary whose resolved IP changes between dials.
	// With the raw key, a warm cache decides the probe's shape — or skips it
	// entirely — with zero resolver work, so a slow or poisoned secondary
	// resolver never costs a dial.
	normPrimary := strings.ToLower(strings.TrimSpace(primary))
	normSecondary := ""
	if !disabledStun(secondary) {
		normSecondary = strings.ToLower(strings.TrimSpace(secondary))
	}
	cache := r.natCache()
	var key string
	var cached natCacheEntry
	var hit bool
	if cache != nil {
		key = natCacheKey(ifaceFingerprint(), normPrimary, normSecondary)
		cached, hit = cache.get(key, time.Now())
	}

	wantV6 := r.hasPublicIPv6()
	stunPC := r.currentStunPC()

	var paddr, saddr, v6addr *net.UDPAddr
	if hit {
		switch cached.Class {
		case natCacheSymmetric:
			if !wantV6 || stunPC == nil {
				return nil, nil, true
			}
			v6addr = stun.ResolveV6(primary, secondary)
			if v6addr == nil {
				return nil, nil, true
			}
			sctx, cancel := context.WithTimeout(ctx, v6CacheStunTimeout)
			defer cancel()
			res, err := stun.DetectNATDual(sctx, stunPC, nil, nil, v6addr, 0)
			if err != nil {
				return nil, nil, true
			}
			return nil, v6Candidate(res.V6), true
		case natCacheBlocked:
			if !wantV6 || stunPC == nil {
				return nil, nil, false
			}
			v6addr = stun.ResolveV6(primary, secondary)
			if v6addr == nil {
				return nil, nil, false
			}
			sctx, cancel := context.WithTimeout(ctx, v6CacheStunTimeout)
			defer cancel()
			res, err := stun.DetectNATDual(sctx, stunPC, nil, nil, v6addr, 0)
			if err != nil {
				return nil, nil, false
			}
			return nil, v6Candidate(res.V6), false
		case natCacheCone, natCachePrimaryOnly:
			// Query the primary only, which still yields the new socket's fresh
			// srflx port, while the secondary — the one that stalled or timed
			// out — is skipped instead of stalling the gather. Resolve only the
			// primary: the secondary's DNS is never consulted.
			var err error
			paddr, _, v6addr, err = stun.ResolveDual(primary, "", wantV6)
			if err != nil {
				return nil, nil, false
			}
		default:
			// An unknown class (never served by get) is treated as a miss.
			hit = false
		}
	}
	if !hit {
		var err error
		paddr, saddr, v6addr, err = stun.ResolveDual(primary, secondary, wantV6)
		if err != nil {
			return nil, nil, false
		}
	}
	if stunPC == nil {
		return nil, nil, false
	}
	sctx, cancel := context.WithTimeout(ctx, stunGatherTimeout)
	defer cancel()
	res, err := stun.DetectNATDual(sctx, stunPC, paddr, saddr, v6addr, v6StunGrace)
	if err != nil {
		// Only a canceled or expired context reaches here: no verdict to cache.
		return nil, nil, false
	}
	if cache != nil && res.V4.Class != "" {
		cacheClass(cache, key, res.V4.Class, hit, cached)
	}
	return natCandidate(res.V4), v6Candidate(res.V6), res.V4.Class == stun.NATSymmetric
}

// v6Candidate turns an IPv6 STUN mapping into a caller srflx candidate, or nil
// when the mapping is invalid or not a globally routable IPv6 address.
func v6Candidate(mapped netip.AddrPort) *proto.Candidate {
	if !mapped.IsValid() {
		return nil
	}
	ip := mapped.Addr().Unmap()
	if !ip.Is6() || !netiface.IsPublic(ip) {
		return nil
	}
	return &proto.Candidate{Type: "srflx", Host: ip.String(), Port: int(mapped.Port())}
}

// natCandidate turns a NAT verdict into the srflx candidate the caller offers
// the node, or nil when no usable mapping was learned (a symmetric NAT, or a
// blocked/silent primary).
func natCandidate(res stun.NATResult) *proto.Candidate {
	if !res.Mapped.IsValid() || res.Class == stun.NATSymmetric {
		return nil
	}
	return &proto.Candidate{Type: "srflx", Host: res.Mapped.Addr().String(), Port: int(res.Mapped.Port())}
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
	case stun.NATSymmetric:
		cache.put(key, natCacheSymmetric)
	case stun.NATUDPBlocked, stun.NATStunTimeout:
		cache.put(key, natCacheBlocked)
	case stun.NATUnknown:
		if hit && cached.Class == natCacheCone {
			cache.put(key, natCacheCone)
			return
		}
		cache.put(key, natCachePrimaryOnly)
	}
}

// stunServer resolves one STUN server: the explicit value, else the environment
// variable env, else the derived default — a relay-host default for the primary,
// a public fallback for the secondary. It delegates to internal/stun, the one
// derivation the node and `tunn netcheck` also use, so their NAT views agree.
func (r *runner) stunServer(explicit, env string) string {
	host, _ := splitRelay(r.cfg.Relay)
	return stun.Server(explicit, env, host)
}

func disabledStun(s string) bool { return s == "" || s == "off" }

// callerCandidates is the set of candidates the caller sends the node so it can
// spray its probes back: the caller's srflx mappings (IPv4 and IPv6, when
// known) and its host addresses, all on the shared socket's port, deduplicated
// by (Host, Port) with srflx preferred over host.
func (r *runner) callerCandidates(srflx, srflx6 *proto.Candidate) []proto.Candidate {
	port := 0
	if pc := r.currentPC(); pc != nil {
		if ua, ok := pc.LocalAddr().(*net.UDPAddr); ok {
			port = ua.Port
		}
	}
	var out []proto.Candidate
	if srflx != nil {
		out = append(out, *srflx)
	}
	if srflx6 != nil {
		out = append(out, *srflx6)
	}
	for _, a := range netiface.List() {
		out = append(out, proto.Candidate{Type: "host", Host: a.IP.String(), Port: port})
	}
	return dedupeCandidates(out)
}

// ── race ────────────────────────────────────────────────────────────────────
