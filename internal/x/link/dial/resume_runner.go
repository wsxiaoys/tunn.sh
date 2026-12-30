package dial

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/mdns"
	"tunn.sh/internal/x/link/internal/resume"
)

// probeOnNetworkChange watches for a userspace network change or a wake from
// sleep (Config.NetMonitor), as well as explicit caller-triggered Probe signals
// (mobile foreground wake / OS connectivity callbacks), normalising both
// sources into roamEvents for r.handleRoamEvent.
func (r *runner) probeOnNetworkChange(ctx context.Context, cl *resume.Client) {
	subscribe := r.cfg.Subscribe
	if subscribe == nil && r.cfg.NetMonitor != nil {
		subscribe = r.cfg.NetMonitor.Subscribe
	}
	var changes <-chan link.NetChange
	if subscribe != nil {
		var unsub func()
		changes, unsub = subscribe(ctx)
		if unsub != nil {
			defer unsub()
		}
	}
	defer r.cancelActiveMigrate()
	if fp := r.snapshotFP(); r.pathCtrl.initFP(fp) {
		r.handleRoamEvent(ctx, cl, roamEvent{
			source: roamSourceProbe,
			fp:     fp,
			at:     r.clockNow(),
		})
	}
	probe := r.cfg.Probe
	for {
		select {
		case <-ctx.Done():
			return
		case c, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			r.handleRoamEvent(ctx, cl, roamEvent{
				source: roamSourceNetmon,
				kind:   c.Reason,
				fp:     c.Fingerprint,
				at:     r.clockNow(),
			})
		case _, ok := <-probe:
			if !ok {
				probe = nil
				continue
			}
			r.handleRoamEvent(ctx, cl, roamEvent{
				source: roamSourceProbe,
				at:     r.clockNow(),
			})
		}
	}
}

// ensureDetachTime returns the cutoff timestamp for the current detached
// reconnect cycle, latching time.Now() once if OnTransport(false) has not
// already recorded it (e.g. direct redial calls in unit tests).
func (r *runner) ensureDetachTime() time.Time {
	if ns := r.detachAt.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	now := time.Now()
	if r.detachAt.CompareAndSwap(0, now.UnixNano()) {
		return now
	}
	return time.Unix(0, r.detachAt.Load())
}

// redial acquires a fresh transport for a resume reconnect: always rebinding
// the UDP socket (cheap, and ensures recovery even when a network switch was
// missed by netmon/Probe), retiring this target's stale pooled relay connection
// (created before this detach cycle, without cancelling in-flight dials or
// touching other pool keys), then a new punch (so the node issues a new
// one-time token and current candidates) and a fresh race.
func (r *runner) redial(ctx context.Context) (net.Conn, error) {
	return r.redialWithReason(ctx, nil)
}

func (r *runner) beginRedial(ctx context.Context) (context.Context, func()) {
	dctx, dcancel := context.WithCancel(ctx)
	r.redialMu.Lock()
	r.redialSeq++
	seq := r.redialSeq
	r.redialCancel = dcancel
	r.redialMu.Unlock()
	return dctx, func() {
		r.redialMu.Lock()
		if r.redialSeq == seq {
			r.redialCancel = nil
		}
		r.redialMu.Unlock()
		dcancel()
	}
}

func (r *runner) cancelRedial() {
	r.redialMu.Lock()
	cancel := r.redialCancel
	r.redialCancel = nil
	r.redialMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (r *runner) redialWithReason(ctx context.Context, dropErr error) (net.Conn, error) {
	dctx, cleanup := r.beginRedial(ctx)
	defer cleanup()
	r.cancelUpgradeProbe()
	r.cancelActiveMigrate()
	r.cancelCarryover()
	if dropErr != nil {
		r.dbg("resume: transport dropped (%v); reconnecting", dropErr)
	} else {
		r.dbg("resume: transport dropped; reconnecting")
	}
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	if dctx.Err() != nil {
		return nil, dctx.Err()
	}
	r.clearActiveDirect()
	r.rebind(ctx)
	defer r.closeUDP()
	if !errors.Is(dropErr, resume.ErrSessionTableFull) {
		if pr, ok := r.transport.(link.StalePoolRetirer); ok {
			pr.RetireStalePool(r.ensureDetachTime())
		}
	}
	r.token = newToken()
	r.earlyW = nil
	r.curRun.Store(nil)
	r.pathCtrl.clearParkedRoute()
	defer r.clearPendingPunch()

	// Recover the link via central relay (with a short warm-LAN head start when
	// lastPeer has local LAN candidates + a cached TLS ticket) without letting
	// learn() (STUN + punch signaling) or peer-relay signaling block recovery.
	// Once reattached over relay, kickUpgrade() promotes to direct/peer-relay
	// in the background.
	if conn, ok, err := r.fastRedial(ctx, dctx); ok {
		return conn, err
	}

	learnCtx, learnCancel := context.WithTimeout(dctx, redialLearnTimeout)
	p, err := r.learn(learnCtx)
	learnCancel()
	usedCachedPeer := false
	if err != nil {
		if dctx.Err() != nil {
			return nil, dctx.Err()
		}
		// A failed re-punch (a transient relay outage, or the caller having been
		// revoked) must not strand an established session retrying the relay:
		// fall back to the candidates already learned, so the reattach can still
		// be attempted — and a revoked session learns INVALID_SESSION from the
		// node instead of hanging until the grace window.
		if isFatalRevocationError(err) {
			return nil, wrapFatalDial(err)
		}
		if len(r.lastPeer.cands) == 0 {
			return nil, err
		}
		r.dbg("resume: punch failed (%v); retrying known candidates", err)
		p = r.lastPeer
		usedCachedPeer = true
	} else {
		r.lastPeer = p
	}
	if usedCachedPeer {
		r.configureCachedPeerTLS(p)
	} else {
		if p.token != "" {
			r.token = p.token
		}
		if p.hostPub != nil {
			r.tlsx = r.directTLS(p.hostPub, r.token, r.directFlags())
		}
	}
	// A peer-cache hit may have reestablished the direct link from the node's
	// PunchPing before the relay's PunchResp; use it and skip the race.
	if w := r.takeEarlyWinner(); w != nil {
		if dctx.Err() != nil {
			_ = w.rw.Close()
			return nil, dctx.Err()
		}
		r.attachOrCloseBundle(w)
		r.dbg("resume: reattached over %s (early punch)", w.kind)
		r.pathCtrl.commitRedial(w, true, r.clockNow())
		r.setActiveDirect(w)
		r.kickUpgrade()
		r.guardEarly0RTT(ctx, w)
		return newTransportConn(w.rw), nil
	}
	if r.transportDead() {
		r.dbg("resume: UDP transport died during learn; rebinding before race")
		r.rebind(ctx)
	}
	w, err := r.raceRedial(dctx, p)
	if err != nil {
		if isFatalRevocationError(err) {
			return nil, wrapFatalDial(err)
		}
		return nil, err
	}
	if dctx.Err() != nil {
		_ = w.rw.Close()
		return nil, dctx.Err()
	}
	r.attachOrCloseBundle(w)
	r.dbg("resume: reattached over %s", w.kind)
	// Record the path the reconnect landed on and wake the upgrade loop at
	// once: a fall back to the relay (or peer-relay) re-arms the probe without
	// waiting out the loop's current backoff, and landing on direct idles it.
	r.pathCtrl.commitRedial(w, false, r.clockNow())
	r.setActiveDirect(w)
	r.kickUpgrade()
	return newTransportConn(w.rw), nil
}

type redialRelayRes struct {
	w    *winner
	conn net.Conn
	err  error
}

// fastRedial recovers a detached resume session without blocking on learn()
// (STUN + punch) or peer-relay signaling: when lastPeer has cached LAN host or
// srflx-independent WAN-direct candidates and a cached TLS ticket, it starts a
// warm ticket-only race. Only a local LAN warm receives a short head start
// ahead of the central relay; a WAN-only warm skips the head start and races
// alongside the central relay immediately. It returns ok=true when a transport
// was acquired or dctx was cancelled, and ok=false when no fast path succeeded
// so the caller should fall back to learn() + raceRedial().
const (
	// fastRedialRelayTimeout bounds the central-relay dial in fastRedial so a
	// silent TCP SYN blackhole cannot wedge recovery for OS SYN timeout
	// (75-127s) instead of falling through to known direct candidates / retry.
	//
	// Invariant: MUST stay strictly greater than relayssh.relaySetupTimeout
	// (5s) and cli.controlMasterProbeTimeout (5s). When a pooled relay
	// connection created after detachAt becomes silently blackholed,
	// relayssh.setup() only retires the dead connection when its own 5s setup
	// timer fires while the caller's context is still alive (ctx.Err() == nil).
	// If fastRedialRelayTimeout <= relaySetupTimeout, fastRedial's timer fires
	// first, setup() treats the call as caller-abandoned without retiring the
	// dead connection, and repeated redials keep hitting the same poisoned pool
	// entry until the 30s keepalive kills it. At 8s, setup() fires at 5s,
	// retires the dead connection, and leaves ~3s for withRelay to dial a fresh
	// connection in the same redial (while a truly blackholed TCP SYN still
	// times out at 5s inside dialRelayClient).
	fastRedialRelayTimeout = 8 * time.Second
	// redialLearnTimeout bounds re-punch learn() during resume redial so
	// blackholed signaling cannot wedge recovery past fastRedial/raceRedial.
	// Must stay strictly greater than relayssh.relaySetupTimeout (5s) and
	// cli.controlMasterProbeTimeout (5s) so dead pooled relay conns retire
	// cleanly inside setup() before learnCtx fires.
	redialLearnTimeout = 8 * time.Second
	// raceRedialTimeout bounds one fallback raceRedial attempt so a blackholed
	// relay + direct outage returns cleanly to resume.Client for retry.
	raceRedialTimeout = 8 * time.Second
)

func (r *runner) fastRedial(ctx, dctx context.Context) (net.Conn, bool, error) {
	warm := r.startRedialWarmLAN(dctx)
	warmCh, warmCancel := warm.ch, warm.cancel
	if warmCancel != nil {
		defer warmCancel()
	}
	if warmCh != nil && warm.local {
		t := time.NewTimer(r.warmHeadStart())
		select {
		case w := <-warmCh:
			t.Stop()
			warmCh = nil
			if w != nil {
				return r.finishFastRedial(ctx, dctx, w, newTransportConn(w.rw), true)
			}
		case <-t.C:
			// Still pending: keep warmCh racing alongside the central relay.
		case <-dctx.Done():
			t.Stop()
			warmCancel()
			go drainEarlyWinner(warmCh)
			return nil, true, dctx.Err()
		}
	}

	if r.cfg.startRelayFn == nil && r.transport == nil {
		if warmCh != nil {
			warmCancel()
			go drainEarlyWinner(warmCh)
		}
		return nil, false, nil
	}

	relayCtx, relayCancel := context.WithTimeout(dctx, fastRedialRelayTimeout)
	relayCh := make(chan redialRelayRes, 1)
	go func() {
		w, conn, err := r.dialCentralRelay(relayCtx)
		relayCh <- redialRelayRes{w: w, conn: conn, err: err}
	}()
	drainRelay := func() {
		go func() {
			if res := <-relayCh; res.conn != nil {
				_ = res.conn.Close()
			}
		}()
	}

	for {
		select {
		case w := <-warmCh:
			warmCh = nil
			if w == nil {
				continue
			}
			relayCancel()
			drainRelay()
			return r.finishFastRedial(ctx, dctx, w, newTransportConn(w.rw), true)
		case res := <-relayCh:
			relayCancel()
			if res.err == nil && res.w != nil && res.conn != nil {
				if warmCancel != nil {
					warmCancel()
				}
				go drainEarlyWinner(warmCh)
				return r.finishFastRedial(ctx, dctx, res.w, res.conn, false)
			}
			if dctx.Err() != nil {
				if warmCancel != nil {
					warmCancel()
				}
				go drainEarlyWinner(warmCh)
				return nil, true, dctx.Err()
			}
			r.dbg("resume: fast redial relay failed (%v)", res.err)
			if isFatalRevocationError(res.err) {
				if warmCancel != nil {
					warmCancel()
				}
				go drainEarlyWinner(warmCh)
				return nil, true, wrapFatalDial(res.err)
			}
			if fastRedialShouldFailFast(res.err) {
				// The central relay already timed out or explicitly refused the
				// channel, so falling through to learn() would only hit the
				// same relay again. Let any in-flight warm LAN dial finish
				// first, then try known direct candidates from lastPeer without
				// touching the relay, before returning the relay error to
				// resume.Client's retry loop.
				if warmCh != nil {
					select {
					case w := <-warmCh:
						warmCh = nil
						warmCancel()
						if w != nil {
							return r.finishFastRedial(ctx, dctx, w, newTransportConn(w.rw), true)
						}
					case <-dctx.Done():
						warmCancel()
						go drainEarlyWinner(warmCh)
						return nil, true, dctx.Err()
					}
				}
				if conn, ok, err := r.redialKnownDirect(ctx, dctx); ok {
					return conn, true, err
				}
				return nil, true, res.err
			}
			// Central relay failed or is unavailable: check if warm LAN landed
			// simultaneously, otherwise fall back to learn() + raceRedial().
			if warmCh != nil {
				select {
				case w := <-warmCh:
					warmCh = nil
					if w != nil {
						return r.finishFastRedial(ctx, dctx, w, newTransportConn(w.rw), true)
					}
				default:
				}
				warmCancel()
				go drainEarlyWinner(warmCh)
			}
			return nil, false, nil
		case <-dctx.Done():
			relayCancel()
			drainRelay()
			if warmCancel != nil {
				warmCancel()
			}
			go drainEarlyWinner(warmCh)
			return nil, true, dctx.Err()
		}
	}
}

func (r *runner) finishFastRedial(ctx, dctx context.Context, w *winner, conn net.Conn, early bool) (net.Conn, bool, error) {
	if dctx.Err() != nil {
		_ = conn.Close()
		return nil, true, dctx.Err()
	}
	r.attachOrCloseBundle(w)
	if early {
		r.dbg("resume: reattached over %s (warm)", w.kind)
	} else {
		r.dbg("resume: reattached over %s", w.kind)
	}
	r.pathCtrl.commitRedial(w, true, r.clockNow())
	r.setActiveDirect(w)
	r.kickUpgrade()
	if early {
		r.guardEarly0RTT(ctx, w)
	}
	return conn, true, nil
}

type fatalDialError struct {
	err error
}

func (e *fatalDialError) Error() string { return e.err.Error() }
func (e *fatalDialError) Unwrap() error { return e.err }
func (e *fatalDialError) Fatal() bool   { return true }

func isFatalRevocationError(err error) bool {
	if err == nil {
		return false
	}
	if link.ErrorCode(err) == link.ErrCodeDenied {
		return true
	}
	var fe interface{ Fatal() bool }
	return errors.As(err, &fe) && fe.Fatal()
}

func wrapFatalDial(err error) error {
	if err == nil {
		return nil
	}
	var fe interface{ Fatal() bool }
	if errors.As(err, &fe) && fe.Fatal() {
		return err
	}
	return &fatalDialError{err: err}
}

// fastRedialShouldFailFast reports whether a central-relay error during
// fastRedial should return straight to resume.Client's retry loop instead of
// falling through to learn() + raceRedial() against the exact same relay.
//   - context.DeadlineExceeded: dialCentralRelay already spent relaySetupTimeout
//     waiting on the relay; running learn() would stack a second 5s stall.
//   - relay refusal (RelayRefused() bool) / definitiveRefusal: the relay is
//     reachable and explicitly refused the channel (e.g. "node is offline"), so
//     punch over the same relay would return the same refusal; any local LAN
//     path with a cached ticket was already raced via startRedialWarmLAN.
func fastRedialShouldFailFast(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || definitiveRefusal(err) {
		return true
	}
	var rr interface{ RelayRefused() bool }
	return errors.As(err, &rr) && rr.RelayRefused()
}

// redialKnownDirect attempts a direct-only reconnect against r.lastPeer's
// cached candidates without calling learn(), peer-relay signaling, or the
// central relay. Used when fastRedial's central relay already timed out or
// refused the channel so reachable LAN/direct peers (or revoked sessions that
// need INVALID_SESSION from the node) still recover without stacking a second
// relay round trip.
// configureCachedPeerTLS prepares r.token and r.tlsx when dialing r.lastPeer
// without a relay-registered punch token (during a relay outage or offline
// probe). A random unregistered punch token is rejected 100% of the time by
// listener/quic.go ("unknown or missing punch token in SNI"), so this prefers:
//  1. p.token when already populated (e.g. off-relay mDNS LANAuthToken),
//  2. pinTLSTicketCached (EncodeDirectTicketSNI) whenever a cached TLS session
//     ticket exists for p.hostPub (works across LAN, WANDirect, and srflx),
//  3. mdns.LANAuthToken(r.mdnsRoom()) when a room is configured (LAN admission
//     without a cached ticket),
//  4. r.directTLS fallback when none of the above apply (e.g. token-free test
//     listeners).
func (r *runner) configureCachedPeerTLS(p peer) {
	if p.hostPub == nil {
		return
	}
	flags := r.directFlags()
	if p.token != "" {
		r.token = p.token
		r.tlsx = r.directTLS(p.hostPub, p.token, flags)
		return
	}
	if cache := r.ticketCacheFor(p.hostPub); cache != nil && cache.hasTicket() {
		r.tlsx = pinTLSTicketCached(p.hostPub, flags, cache)
		return
	}
	if lanTok := mdns.LANAuthToken(r.mdnsRoom()); lanTok != "" {
		r.token = lanTok
		r.tlsx = pinTLSDirect(p.hostPub, lanTok, flags)
		return
	}
	r.tlsx = r.directTLS(p.hostPub, r.token, flags)
}

// cachedPeerLANFallbackTLS returns a LANAuthToken-authenticated TLS config
// when a ticket-only direct LAN dial hits errWarmNoResume (e.g. rotated ticket
// key during a relay outage) and a room is configured.
func (r *runner) cachedPeerLANFallbackTLS(p peer, cur *tls.Config) (string, *tls.Config) {
	if p.hostPub == nil || cur == nil {
		return "", nil
	}
	if _, isTicket := link.ParseDirectTicketSNI(cur.ServerName); !isTicket {
		return "", nil
	}
	lanTok := mdns.LANAuthToken(r.mdnsRoom())
	if lanTok == "" {
		return "", nil
	}
	return lanTok, pinTLSDirect(p.hostPub, lanTok, r.directFlags())
}

func (r *runner) redialKnownDirect(ctx, dctx context.Context) (net.Conn, bool, error) {
	p := r.lastPeer
	if len(p.cands) == 0 {
		return nil, false, nil
	}
	r.configureCachedPeerTLS(p)
	if r.transportDead() {
		r.dbg("resume: UDP transport died during fast redial; rebinding before direct retry")
		r.rebind(ctx)
	}
	if r.quicTransport() == nil && r.dialFn == nil {
		return nil, false, nil
	}
	rctx, rcancel := context.WithTimeout(dctx, r.upgradeWindow())
	defer rcancel()
	w, _, err := r.runRace(rctx, p, raceOpts{
		allowRelay:     false,
		allowPeerRelay: false,
	})
	if err != nil {
		if dctx.Err() != nil {
			return nil, true, dctx.Err()
		}
		// If a cached ticket failed (e.g. rotated ticket key) and we know the
		// room, retry LAN candidates using mdns.LANAuthToken.
		if lanTok, lanTLS := r.cachedPeerLANFallbackTLS(p, r.tlsx); lanTLS != nil {
			r.token = lanTok
			r.tlsx = lanTLS
			lctx, lcancel := context.WithTimeout(dctx, r.lanDialTimeout())
			w, _, err = r.runRace(lctx, p, raceOpts{
				allowRelay:     false,
				allowPeerRelay: false,
			})
			lcancel()
		}
		if err != nil {
			if dctx.Err() != nil {
				return nil, true, dctx.Err()
			}
			return nil, false, nil
		}
	}
	if dctx.Err() != nil {
		_ = w.rw.Close()
		return nil, true, dctx.Err()
	}
	r.attachOrCloseBundle(w)
	r.dbg("resume: reattached over %s (known candidates)", w.kind)
	r.pathCtrl.commitRedial(w, true, r.clockNow())
	r.setActiveDirect(w)
	r.kickUpgrade()
	return newTransportConn(w.rw), true, nil
}

// startRedialWarmLAN launches a ticket-only 0-RTT direct dial against
// lastPeer's cached LAN host and srflx-independent WAN-direct candidates when a
// cached TLS session ticket exists.
func (r *runner) startRedialWarmLAN(ctx context.Context) warmStart {
	return r.startWarmDirect(ctx, r.lastPeer.cands, r.lastPeer.hostPub, r.lastPeer.resume, r.lanDialTimeout())
}

// dialCentralRelay opens a central-relay transport using a detached context so
// cancelling ctx after dial completion does not tear down an active ssh -W
// child process. Used by both fastRedial and hedgeDial.
func (r *runner) dialCentralRelay(ctx context.Context) (*winner, net.Conn, error) {
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if start := r.cfg.startRelayFn; start != nil {
		ch := make(chan *winner, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			start(ctx, ch)
		}()
		var w *winner
		select {
		case w = <-ch:
		case <-done:
			select {
			case w = <-ch:
			default:
				return nil, nil, errors.New("relay unavailable")
			}
		case <-ctx.Done():
			go func() {
				<-done
				select {
				case stale := <-ch:
					if stale != nil && stale.rw != nil {
						_ = stale.rw.Close()
					}
				default:
				}
			}()
			return nil, nil, ctx.Err()
		}
		if w == nil || w.rw == nil {
			return nil, nil, errors.New("relay unavailable")
		}
		if ctx.Err() != nil {
			_ = w.rw.Close()
			return nil, nil, ctx.Err()
		}
		return w, newTransportConn(w.rw), nil
	}
	if r.transport == nil {
		return nil, nil, errors.New("no relay transport")
	}
	if rt, ok := r.transport.(link.ResumeFallbackTransport); ok {
		rt.SetResumeFallback(r.resumeMode)
	}
	dctx, dcancel := context.WithCancel(context.Background())
	dialDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			dcancel()
		case <-dialDone:
		}
	}()
	rw, err := r.transport.DialRelay(dctx)
	close(dialDone)
	<-watchDone
	if err != nil {
		dcancel()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, err
	}
	if dctx.Err() != nil {
		_ = rw.Close()
		dcancel()
		return nil, nil, ctx.Err()
	}
	w := &winner{kind: "relay", rw: rw}
	return w, &cancelOnCloseConn{Conn: newTransportConn(rw), cancel: dcancel}, nil
}

// hedgeDial opens a fresh central-relay transport for ProbeNow's speculative
// hedged dial without touching the live UDP socket, active direct link, pooled
// relay connections, or runner route state. The returned commit closure updates
// runner tier/route state and kicks the upgrade loop only once the resume
// engine has actually installed the hedged transport.
func (r *runner) hedgeDial(ctx context.Context) (net.Conn, func(), error) {
	w, conn, err := r.dialCentralRelay(ctx)
	if err != nil {
		return nil, nil, err
	}
	commit := func() {
		r.commitHedgeFallback(w)
	}
	return conn, commit, nil
}

func (r *runner) commitHedgeFallback(w *winner) {
	toPublish, hold := r.pathCtrl.commitHedgeFallback(w, r.clockNow(), r.upgradeCooldown(), r.hedgeHoldForStreak)
	r.clearActiveDirect()
	r.emitRoute(toPublish)
	if hold > 0 {
		r.dbg("resume: hedged reattach over %s (holding direct upgrade for %s)", w.kind, hold)
		return
	}
	r.dbg("resume: hedged reattach over %s", w.kind)
	r.kickUpgrade()
}

type cancelOnCloseConn struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *cancelOnCloseConn) Close() error {
	err := c.Conn.Close()
	c.cancel()
	return err
}

// takeEarlyWinner returns and clears any winner learnPeer established from the
// local peer cache, recording it as the chosen path on a fresh raceRun.
func (r *runner) takeEarlyWinner() *winner {
	w := r.earlyW
	r.earlyW = nil
	if w != nil {
		run := r.newRace()
		run.chosen.Store(w)
	}
	return w
}
