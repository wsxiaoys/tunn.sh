package dial

import (
	"context"
	"errors"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/env"
	"tunn.sh/internal/resume"
)

// Background path upgrade: when a resumed session lands on the central relay,
// tunn dial keeps probing in the background for a faster direct (LAN/WAN)
// or in-room peer-relay path, and hands the live session to it with a seamless
// transport swap (resume.Client.SwapTransport) — zero disconnect, zero dropped
// bytes. The probe is speed-aware: it never switches to a path that is slower
// than the relay it is already using.
const (
	// DefaultUpgradeDelay is how long the first probe waits after landing on
	// the relay, so SSH auth and startup finish cleanly first.
	DefaultUpgradeDelay = 2 * time.Second
	// DefaultUpgradeWindow bounds one upgrade race: the LAN head start, the WAN
	// punch window and the peer-relay window together.
	DefaultUpgradeWindow = 1500 * time.Millisecond
	// DefaultUpgradeCooldown is how long the loop waits before re-probing after
	// the session was found detached (the reconnect owns recovery then).
	DefaultUpgradeCooldown = 30 * time.Second

	// PeerRelayRTTMargin: a peer relay must be within this of the live relay
	// RTT to win, so a nearby peer offloads the edge but a slow cross-ocean peer
	// never degrades a fast local edge. Both sides are 1-RTT path samples: the
	// peer-relay candidate RTT is the post-handshake preface round trip (see
	// probeQUIC, which peer-relay legs keep), and the relay RTT is
	// resume.Client.SampleRTT's PING/PONG.
	PeerRelayRTTMargin = 25 * time.Millisecond
	// DirectRTTMargin: a direct path wins unless it is dramatically slower,
	// protecting against bizarre asymmetric routing while never rejecting a
	// normal LAN/WAN direct link. The direct candidate RTT is likewise a 1-RTT
	// sample, comparable to the relay's 1-RTT PING/PONG: on a rung-3 direct leg
	// (tunn-direct/3) it is the bare QUIC+TLS handshake duration — the connect
	// itself, since the token rides the handshake — and on a rung-2 fallback it
	// is the post-handshake preface round trip.
	DirectRTTMargin = 50 * time.Millisecond

	// PeerRelayLateralMinGain and PeerRelayLateralMinRatio gate a lateral
	// peer-relay → peer-relay swap: the session only moves sideways when the
	// candidate is materially faster, so a marginal win can never make two
	// nearby relays trade the session back and forth. Both must hold — the
	// candidate must be at least PeerRelayLateralMinGain faster AND at least
	// PeerRelayLateralMinRatio (20%) faster than the live path's RTT sample.
	// Without this a session that first-finisher racing pinned to a slow or
	// cross-region peer relay stayed there for its whole lifetime (the
	// tailscale#22321 failure mode); the dual gate mirrors NetBird v0.84's
	// HA latency routing.
	PeerRelayLateralMinGain  = 20 * time.Millisecond
	PeerRelayLateralMinRatio = 0.20
)

// DefaultUpgradeBackoff is the retry schedule after a failed or rejected
// upgrade probe; the last entry repeats.
var DefaultUpgradeBackoff = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}

// pathTier orders the transports a live session can ride: the central relay is
// the fallback, an in-room peer relay offloads the edge, and a direct LAN/WAN
// path is best. The background upgrade loop keeps the session on the best tier
// it can reach — it probes upward from relay or peer-relay and idles on direct.
type pathTier int32

const (
	pathRelay pathTier = iota
	pathPeerRelay
	pathDirect
)

func (t pathTier) String() string {
	switch t {
	case pathDirect:
		return "direct"
	case pathPeerRelay:
		return "peer-relay"
	default:
		return "relay"
	}
}

// tierForKind maps a chosen path's winner kind to its tier.
func tierForKind(kind string) pathTier {
	switch kind {
	case "direct", "direct-wan":
		return pathDirect
	case "peer-relay":
		return pathPeerRelay
	default:
		return pathRelay
	}
}

// setPathTier records the tier of the path the session is riding.
func (r *runner) setPathTier(t pathTier) { r.pathTier.Store(int32(t)) }

// currentTier returns the tier of the path the session is currently riding.
func (r *runner) currentTier() pathTier { return pathTier(r.pathTier.Load()) }

// kickUpgrade wakes the background upgrade loop without waiting for its current
// backoff or cooldown, so a fall back to a slower tier is re-probed at once. It
// is a no-op when no loop is running (a nil upgradeKick — a runner built
// without the channel, or one that never launched the loop).
func (r *runner) kickUpgrade() {
	if r.upgradeKick == nil {
		return
	}
	select {
	case r.upgradeKick <- struct{}{}:
	default:
	}
}

func (r *runner) clockNow() time.Time {
	if r != nil {
		if r.now != nil {
			return r.now()
		}
		if r.cfg.now != nil {
			return r.cfg.now()
		}
	}
	return time.Now()
}

func (r *runner) clockTimer(d time.Duration) (<-chan time.Time, func() bool) {
	if r != nil {
		if r.newTimer != nil {
			return r.newTimer(d)
		}
		if r.cfg.newTimer != nil {
			return r.cfg.newTimer(d)
		}
	}
	t := time.NewTimer(d)
	return t.C, t.Stop
}

func (r *runner) withClockTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if r == nil || (r.newTimer == nil && r.cfg.newTimer == nil) {
		return context.WithTimeout(ctx, d)
	}
	cctx, cancel := context.WithCancelCause(ctx)
	timerC, stop := r.clockTimer(d)
	go func() {
		select {
		case <-timerC:
			cancel(context.DeadlineExceeded)
		case <-cctx.Done():
			stop()
		}
	}()
	return cctx, func() {
		stop()
		cancel(nil)
	}
}

func (r *runner) upgradeDelay() time.Duration {
	if r.cfg.UpgradeDelay > 0 {
		return r.cfg.UpgradeDelay
	}
	return DefaultUpgradeDelay
}

func (r *runner) upgradeWindow() time.Duration {
	if r.cfg.UpgradeWindow > 0 {
		return r.cfg.UpgradeWindow
	}
	return DefaultUpgradeWindow
}

func (r *runner) upgradeCooldown() time.Duration {
	if r.cfg.UpgradeCooldown > 0 {
		return r.cfg.UpgradeCooldown
	}
	return DefaultUpgradeCooldown
}

func (r *runner) upgradeBackoff(idx int) time.Duration {
	b := r.cfg.UpgradeBackoff
	custom := len(b) > 0
	if !custom {
		b = DefaultUpgradeBackoff
	}
	var d time.Duration
	if idx >= len(b) {
		d = b[len(b)-1]
	} else {
		d = b[idx]
	}
	if !custom && r.newTimer == nil && r.cfg.newTimer == nil {
		return jitterBackoff(d)
	}
	return d
}

// acceptUpgrade is the speed-selection policy: never switch to a path slower
// than the one the session is on now (the live transport's 1-RTT sample). A
// direct LAN/WAN path is preferred unless it is dramatically slower or would
// land at/above DirectDegradeHardRTT while the current path is healthy (below
// DirectDegradeHardRTT); a peer relay is preferred only when it is at least as
// fast as the current path (within a small margin). With no current RTT sample
// yet, any answer is accepted (a direct/peer-relay path is generally
// preferable).
func acceptUpgrade(kind string, candRTT, curRTT time.Duration, haveCur bool) bool {
	if !haveCur {
		return true
	}
	switch kind {
	case "peer-relay":
		return candRTT <= curRTT+PeerRelayRTTMargin
	default: // direct, direct-wan
		if candRTT >= DirectDegradeHardRTT && curRTT < DirectDegradeHardRTT {
			return false
		}
		return candRTT <= curRTT*2+DirectRTTMargin
	}
}

// acceptUpgradeForTier is acceptUpgrade extended with lateral peer-relay moves.
// A session already riding a peer relay may only swap to another peer relay
// when the candidate is materially faster (peerRelayLateralWins) and there is a
// live RTT sample to compare against — never blind, so a sideways swap can
// never fire on a stale or missing measurement. Direct upgrades (from the relay
// or a peer relay) and peer-relay upgrades from the central relay keep
// acceptUpgrade's policy unchanged.
func acceptUpgradeForTier(curTier pathTier, kind string, candRTT, curRTT time.Duration, haveCur bool) bool {
	if curTier == pathPeerRelay && kind == "peer-relay" {
		if !haveCur {
			return false
		}
		return peerRelayLateralWins(candRTT, curRTT)
	}
	return acceptUpgrade(kind, candRTT, curRTT, haveCur)
}

// peerRelayLateralWins reports whether swapping an existing peer relay for a
// candidate measured at candRTT is a material improvement over curRTT. The gain
// must clear BOTH gates: at least PeerRelayLateralMinGain absolute, and at
// least PeerRelayLateralMinRatio relative. The ratio is checked in integer math
// (candRTT*5 <= curRTT*4 is ≥20% faster) to avoid a float divide.
func peerRelayLateralWins(candRTT, curRTT time.Duration) bool {
	if curRTT-candRTT < PeerRelayLateralMinGain {
		return false
	}
	return candRTT*5 <= curRTT*4
}

// startUpgrade launches the background path-upgrade loop for a resumed session.
// It runs unconditionally — the loop decides what to do from the live path tier
// — and TUNN_UPGRADE=false disables it.
func (r *runner) startUpgrade(ctx context.Context, cl *resume.Client) {
	r.startUpgradeWithCarry(ctx, cl, nil)
}

func (r *runner) startUpgradeWithCarry(ctx context.Context, cl *resume.Client, carry <-chan *winner) {
	if !env.Bool("TUNN_UPGRADE", true) {
		if carry != nil {
			go func() {
				for dw := range carry {
					if dw != nil {
						_ = dw.rw.Close()
					}
				}
			}()
		}
		return
	}
	go func() {
		if carry != nil {
			r.carryoverSwap(ctx, cl, carry)
		}
		r.upgradeLoop(ctx, cl)
	}()
}

// carryoverSwap promotes a Relay-First session from the relay to the settled
// winner of the initial, still-in-flight direct-wan attempt (see relayfirst.go)
// — no second punch and no wait for the upgrade loop's delay. carry yields at
// most one winner; when the channel closes with none (the node could not be
// punched, or the attempt lost), the normal upgrade loop takes over on its own
// schedule. The session's live RTT is the relay's 1-RTT PING/PONG sample, the
// same base the upgrade loop compares candidates against.
func (r *runner) carryoverSwap(ctx context.Context, cl *resume.Client, carry <-chan *winner) {
	// Wait until the resume session has finished its initial OPEN/OK handshake
	// on the relay; before Ready() there is no live transport to swap.
	select {
	case <-cl.Ready():
	case <-ctx.Done():
		select {
		case dw := <-carry:
			if dw != nil {
				_ = dw.rw.Close()
			}
		default:
		}
		return
	}
	// Let initial SSH key exchange and auth finish uninterrupted on the relay
	// before swapping in the already-connected direct-wan transport. Capture
	// the ready deadline once so a direct-wan winner that arrived early waits
	// out the remaining window rather than freezing mid-SSH-auth.
	swapAt := time.Now().Add(r.carryoverSwapDelay())
	for {
		select {
		case <-ctx.Done():
			return
		case dw, ok := <-carry:
			if !ok {
				return
			}
			if dw == nil {
				continue
			}
			if wait := time.Until(swapAt); wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-t.C:
				case <-ctx.Done():
					t.Stop()
					_ = dw.rw.Close()
					return
				}
			}
			// Compare against any live RTT sample already observed on the relay
			// without issuing an extra blocking SampleRTT round-trip during
			// startup; when !haveCur, acceptUpgrade prefers the direct path.
			curRTT, haveCur := cl.LastRTT()
			if !acceptUpgrade(dw.kind, dw.rtt, curRTT, haveCur) {
				r.dbg("carryover: rejected %s (cand=%s vs current=%s)", dw.kind, dw.rtt, curRTT)
				_ = dw.rw.Close()
				continue
			}
			if err := cl.SwapTransport(ctx, newTransportConn(dw.rw)); err != nil {
				r.dbg("carryover: swap to %s failed: %v", dw.kind, err)
				continue
			}
			if rtt, ok := cl.LastRTT(); ok && rtt > 0 {
				dw.rtt = rtt
			}
			r.setPathTier(tierForKind(dw.kind))
			r.setActiveDirect(dw)
			r.dbg("resume: upgraded to direct-wan (carryover)")
			r.reportRoute(dw)
			return
		}
	}
}

// upgradeLoop keeps the session on the best reachable path. It probes upward
// from the current tier — relay → peer-relay/direct, peer-relay → direct — and
// hands the live session to a faster path with a seamless transport swap. It
// stays idle while the session rides direct, and a fall back to a slower tier
// (redial, via kickUpgrade) wakes it at once so the probe re-arms without
// waiting out a stale backoff.
func (r *runner) upgradeLoop(ctx context.Context, cl *resume.Client) {
	delay := r.upgradeDelay()
	if r.currentTier() == pathDirect && delay > DefaultUpgradeDelay {
		delay = DefaultUpgradeDelay
	}
	backoff := 0
	degradeBackoff := 0
	pastInitialDelay := false
	for {
		timerC, stopTimer := r.clockTimer(delay)
		var wake <-chan struct{}
		if r.currentTier() == pathDirect && degradeBackoff == 0 && pastInitialDelay {
			wake = r.degradeWake
		}
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-r.upgradeKick:
			stopTimer()
			// A fall back just re-armed us: re-probe now, not after a stale
			// backoff or cooldown.
			delay = 0
			degradeBackoff = 0
			pastInitialDelay = true
		case <-wake:
			stopTimer()
			delay = 0
		case <-timerC:
			pastInitialDelay = true
		}
		tier := r.currentTier()
		if tier == pathDirect {
			backoff = 0
			if !cl.Connected() {
				degradeBackoff = 0
				delay = r.degradeCheckInterval()
				continue
			}
			switch r.handleDirectHealth(ctx, cl) {
			case directHealthKicked:
				degradeBackoff = 0
				delay = 0
			case directHealthDowngraded:
				degradeBackoff = 0
				delay = r.upgradeCooldown()
			case directHealthConfirmedNoSwap:
				degradeBackoff++
				delay = r.degradeBackoff(degradeBackoff - 1)
			case directHealthHopped:
				degradeBackoff = 0
				delay = r.degradeCheckInterval()
			default:
				degradeBackoff = 0
				delay = r.degradeCheckInterval()
			}
			continue
		}
		degradeBackoff = 0
		if !cl.Connected() {
			// Detached: the resume reconnect owns recovery. Re-arm after a
			// cooldown so a fall back to the relay is picked up later.
			backoff = 0
			delay = r.upgradeCooldown()
			continue
		}
		if rem := r.directHoldRemaining(r.upgradeCooldown()); rem > 0 {
			delay = rem
			continue
		}
		// Sample the live path's RTT before racing so slow direct/direct-wan
		// probes that would fail acceptUpgrade can be discarded in-race without
		// canceling an in-flight peer-relay attempt.
		curRTT, haveCur := cl.LastRTT()
		if !haveCur {
			sctx, cancel := context.WithTimeout(ctx, r.upgradeWindow())
			curRTT, haveCur = cl.SampleRTT(sctx)
			cancel()
		}
		if !cl.Connected() {
			backoff = 0
			delay = r.upgradeCooldown()
			continue
		}
		acceptDirect := func(w *winner) bool {
			if haveCur && !acceptUpgradeForTier(tier, w.kind, w.rtt, curRTT, haveCur) {
				return false
			}
			if _, isDeg := r.directDegradedState(); isDeg && w.rtt >= DirectDegradeHardRTT {
				return false
			}
			return true
		}
		// On the relay, race direct + peer-relay; on a peer relay, race direct
		// + peer-relay too — a laterally faster peer relay (mostly, e.g., a
		// nearer room relay than the one first-finisher racing picked) can now
		// take over, gated by the hysteresis margin in acceptUpgradeForTier so
		// two comparable relays never trade the session back and forth.
		w, err := r.probeUpgradeOpts(ctx, tier == pathRelay || tier == pathPeerRelay, acceptDirect)
		if !cl.Connected() {
			if w != nil && w.rw != nil {
				_ = w.rw.Close()
			}
			backoff = 0
			delay = r.upgradeCooldown()
			continue
		}
		if err != nil || w == nil {
			backoff++
			delay = r.upgradeBackoff(backoff - 1)
			if !errors.Is(err, context.Canceled) {
				r.dbg("upgrade: no faster path (%s), backoff %s", upgradeNoWinnerReason(err), delay)
			}
			continue
		}
		// The live path's RTT is the current transport's end-to-end sample,
		// whatever tier it rides, so a candidate is always compared against
		// the path the session actually has now. Refresh if we did not have a
		// sample before the race.
		ok := haveCur
		if !ok {
			curRTT, ok = cl.LastRTT()
		}
		if !ok {
			sctx, cancel := context.WithTimeout(ctx, r.upgradeWindow())
			curRTT, ok = cl.SampleRTT(sctx)
			cancel()
		}
		var (
			candRTT time.Duration
			swapErr error
		)
		if w.kind == "peer-relay" {
			// Verify the candidate peer-relay path with a live 1-RTT end-to-end
			// resume PING → PONG round trip to the target before freezing and
			// committing frameReattach, so lateral/upgrade hysteresis compares
			// like-for-like live RTT against curRTT.
			candRTT, swapErr = cl.SwapTransportIf(ctx, newTransportConn(w.rw), func(rtt time.Duration) bool {
				return acceptUpgradeForTier(tier, w.kind, rtt, curRTT, ok)
			})
			if errors.Is(swapErr, resume.ErrSwapRejected) {
				r.dbg("upgrade: rejected %s (cand=%s vs current=%s)", w.kind, candRTT, curRTT)
				backoff++
				delay = r.upgradeBackoff(backoff - 1)
				continue
			}
		} else if degraded, isDeg := r.directDegradedState(); isDeg && tierForKind(w.kind) == pathDirect {
			if !acceptUpgradeForTier(tier, w.kind, w.rtt, curRTT, ok) || w.rtt >= DirectDegradeHardRTT {
				r.dbg("upgrade: rejected %s (cand=%s vs current=%s)", w.kind, w.rtt, curRTT)
				_ = w.rw.Close()
				backoff++
				delay = r.upgradeBackoff(backoff - 1)
				continue
			}
			var (
				qconn      *quic.Conn
				lostBefore uint64
			)
			if qp, isQP := w.rw.(*quicPipe); isQP {
				qconn = qp.activeConn()
				if qconn != nil {
					lostBefore = qconn.ConnectionStats().PacketsLost
				}
			}
			candRTT, swapErr = cl.SwapTransportIf(ctx, newTransportConn(w.rw), func(reattachRTT time.Duration) bool {
				return r.acceptDirectRecovery(tier, w.kind, reattachRTT, curRTT, ok, degraded, qconn, lostBefore)
			})
			if errors.Is(swapErr, resume.ErrSwapRejected) {
				r.dbg("upgrade: rejected %s recovery (cand=%s vs current=%s)", w.kind, candRTT, curRTT)
				backoff++
				delay = r.upgradeBackoff(backoff - 1)
				continue
			}
			if candRTT <= 0 {
				candRTT = w.rtt
			}
		} else {
			if !acceptUpgradeForTier(tier, w.kind, w.rtt, curRTT, ok) {
				r.dbg("upgrade: rejected %s (cand=%s vs current=%s)", w.kind, w.rtt, curRTT)
				_ = w.rw.Close()
				backoff++
				delay = r.upgradeBackoff(backoff - 1)
				continue
			}
			candRTT, swapErr = cl.SwapTransportIf(ctx, newTransportConn(w.rw), func(rtt time.Duration) bool {
				return acceptUpgradeForTier(tier, w.kind, rtt, curRTT, ok)
			})
			if errors.Is(swapErr, resume.ErrSwapRejected) {
				r.dbg("upgrade: rejected %s (cand=%s vs current=%s)", w.kind, candRTT, curRTT)
				backoff++
				delay = r.upgradeBackoff(backoff - 1)
				continue
			}
			if candRTT <= 0 {
				candRTT = w.rtt
			}
		}
		if swapErr != nil {
			r.dbg("upgrade: swap to %s failed: %v", w.kind, swapErr)
			backoff++
			delay = r.upgradeBackoff(backoff - 1)
			continue
		}
		w.rtt = candRTT
		// The swap has landed, so the live path really is w.kind now: record
		// its tier so the next iteration monitors direct health or keeps
		// probing upward (peer-relay). Non-direct swaps wait upgradeCooldown
		// (30s default) so two relays cannot oscillate; direct swaps re-arm at
		// degradeCheckInterval so the first health check is not delayed 30s.
		if tierForKind(w.kind) == pathDirect {
			r.clearDirectDegraded()
		}
		r.setPathTier(tierForKind(w.kind))
		r.setActiveDirect(w)
		r.dbg("upgraded %s → %s (cand=%s vs current=%s)", tier, w.kind, w.rtt, curRTT)
		r.reportRoute(w)
		backoff = 0
		if tierForKind(w.kind) == pathDirect {
			r.observeDirectRTT(candRTT)
			delay = r.degradeCheckInterval()
		} else {
			delay = r.upgradeCooldown()
		}
	}
}

func (r *runner) beginUpgradeProbe(ctx context.Context) (context.Context, func()) {
	pctx, pcancel := context.WithCancel(ctx)
	r.upgradeProbeMu.Lock()
	r.upgradeProbeSeq++
	seq := r.upgradeProbeSeq
	r.upgradeProbeCancel = pcancel
	r.upgradeProbeMu.Unlock()
	return pctx, func() {
		r.upgradeProbeMu.Lock()
		if r.upgradeProbeSeq == seq {
			r.upgradeProbeCancel = nil
		}
		r.upgradeProbeMu.Unlock()
		pcancel()
	}
}

func (r *runner) cancelUpgradeProbe() {
	r.upgradeProbeMu.Lock()
	cancel := r.upgradeProbeCancel
	r.upgradeProbeCancel = nil
	r.upgradeProbeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// probeUpgrade runs one upgrade race: a fresh punch (so the candidate probes
// carry a current token) and a direct + peer-relay race with no central-relay
// fallback, bounded by the upgrade window. allowPeerRelay gates the peer-relay
// stage; eagerPeerRelay is enabled only while riding pathRelay (not
// pathPeerRelay, where peer-relay stays deferred behind LAN/WAN so a fast
// lateral relay cannot starve a slower reachable direct upgrade). It holds
// raceMu so it never shares the reconnect race's one-shot state.
func (r *runner) probeUpgrade(ctx context.Context, allowPeerRelay bool) (*winner, error) {
	return r.probeUpgradeOpts(ctx, allowPeerRelay, nil)
}

func (r *runner) probeUpgradeOpts(ctx context.Context, allowPeerRelay bool, acceptDirect func(*winner) bool) (*winner, error) {
	pctx, cleanup := r.beginUpgradeProbe(ctx)
	defer cleanup()
	if r.detachAt.Load() != 0 {
		return nil, context.Canceled
	}
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	tier := r.currentTier()
	if pctx.Err() != nil || r.detachAt.Load() != 0 || tier == pathDirect {
		return nil, context.Canceled
	}
	if tier == pathRelay && (r.rebindNeeded.Swap(false) || r.transportDead()) {
		// Safe only while on the central relay (never on pathPeerRelay, which
		// rides r.tr). Recovers direct upgrades after a transient UDP bind()
		// failure during an earlier redial or an asynchronously closed socket.
		r.rebind(ctx)
	}
	if tier == pathPeerRelay {
		curEpoch := r.roamEpoch.Load()
		if curEpoch > r.udpBoundEpoch.Load() && curEpoch > r.peerRelayProbedEpoch.Load() {
			// On pathPeerRelay the live session rides r.tr, so we must NOT rebind
			// r.udpTransport in place. Instead, after a new roam epoch, run the
			// probe over a freshly bound temporary UDP socket: if it produces a
			// winner, retire the temporary bundle tied to that winner's QUIC conn
			// lifetime; otherwise tear it down at once.
			r.peerRelayProbedEpoch.Store(curEpoch)
			return r.probeUpgradeOnTempSocket(ctx, pctx, allowPeerRelay, acceptDirect)
		}
	}
	r.token = newToken()
	r.earlyW = nil
	r.curRun.Store(nil)
	defer r.clearPendingPunch()
	lctx, lcancel := context.WithTimeout(pctx, r.upgradeWindow())
	p, err := r.learnNoEarly(lctx)
	lcancel()
	if pctx.Err() != nil {
		return nil, pctx.Err()
	}
	if err != nil {
		if len(r.lastPeer.cands) == 0 {
			return nil, err
		}
		p = r.lastPeer
	} else {
		r.lastPeer = p
	}
	if p.hostPub != nil {
		// Deliberately the cache-free config (not runner.directTLS): the probe
		// needs a true 1-RTT handshake time in winner.rtt for acceptUpgrade to
		// compare against the live session's PING/PONG sample, and a 0-RTT dial
		// returns before that is measurable. The extra RTT costs a background
		// probe nothing, and the resumed session keeps its 0-RTT fast path.
		r.tlsx = pinTLSDirect(p.hostPub, r.token, r.directFlags())
	}
	if tier == pathRelay && r.transportDead() {
		if pctx.Err() != nil {
			return nil, pctx.Err()
		}
		r.rebind(ctx)
	}
	rctx, cancel := context.WithTimeout(pctx, r.upgradeWindow())
	defer cancel()
	w, _, err := r.runRace(rctx, p, raceOpts{
		allowRelay:     false,
		allowPeerRelay: allowPeerRelay,
		eagerPeerRelay: tier == pathRelay,
		acceptDirect:   acceptDirect,
	})
	return w, err
}

// runnerLogWriter serializes log writes from a temporary probe runner through
// the parent runner's logMu so cfg.Log (which may be a non-thread-safe buffer
// in tests) is never written concurrently.
type runnerLogWriter struct {
	r *runner
}

func (w runnerLogWriter) Write(p []byte) (int, error) {
	if w.r == nil || w.r.cfg.Log == nil {
		return len(p), nil
	}
	w.r.logMu.Lock()
	defer w.r.logMu.Unlock()
	return w.r.cfg.Log.Write(p)
}

// probeUpgradeOnTempSocket runs one background upgrade probe over a freshly
// bound temporary UDP socket without touching r.udpTransport (the live
// pathPeerRelay socket). Caller holds r.raceMu.
//
// The temporary socket's non-QUIC reader is rooted on the session ctx (not the
// ephemeral probe pctx) so a winning peer-relay or direct QUIC connection stays
// alive after probeUpgradeOpts returns. When a QUIC winner is produced, the
// temporary bundle is handed to r.retireUDP tied to the winner's *quic.Conn
// context (so a rejected swap or later close tears it down cleanly); when no
// winner is produced, the temporary bundle is shut down immediately.
func (r *runner) probeUpgradeOnTempSocket(ctx, pctx context.Context, allowPeerRelay bool, acceptDirect func(*winner) bool) (*winner, error) {
	if r.cfg.onTempSocketProbe != nil {
		r.cfg.onTempSocketProbe()
	}
	prCfg := r.cfg
	prCfg.Log = runnerLogWriter{r: r}
	pr := &runner{
		cfg:        prCfg,
		transport:  r.transport,
		port:       r.port,
		resumeMode: r.resumeMode,
		dialFn:     r.dialFn,
		now:        r.now,
		newTimer:   r.newTimer,
		udpTransport: udpTransport{
			newSocket:   r.udpTransport.newSocket,
			hasPublicV6: r.udpTransport.hasPublicV6,
			hasLocalV6:  r.udpTransport.hasLocalV6,
		},
	}
	pr.no0RTT.Store(r.no0RTT.Load())
	pr.noHairpin.Store(r.noHairpin.Load())

	if err := pr.initUDP(ctx, &pr.waiter); err != nil {
		if !errors.Is(err, errUDPShutdown) {
			r.dbg("upgrade: temp UDP bind failed (%v)", err)
		}
		return nil, err
	}

	pr.token = newToken()
	defer pr.clearPendingPunch()
	lctx, lcancel := context.WithTimeout(pctx, r.upgradeWindow())
	p, err := pr.learnNoEarly(lctx)
	lcancel()
	if pctx.Err() != nil {
		pr.shutdownUDP()
		return nil, pctx.Err()
	}
	if err != nil {
		if len(r.lastPeer.cands) == 0 {
			pr.shutdownUDP()
			return nil, err
		}
		p = r.lastPeer
	} else {
		r.lastPeer = p
	}
	if p.hostPub != nil {
		pr.tlsx = pinTLSDirect(p.hostPub, pr.token, pr.directFlags())
	}
	rctx, cancel := context.WithTimeout(pctx, r.upgradeWindow())
	defer cancel()
	w, _, err := pr.runRace(rctx, p, raceOpts{
		allowRelay:     false,
		allowPeerRelay: allowPeerRelay,
		eagerPeerRelay: false,
		acceptDirect:   acceptDirect,
	})
	if err != nil || w == nil {
		pr.shutdownUDP()
		return w, err
	}

	var qconn *quic.Conn
	if qp, ok := w.rw.(*quicPipe); ok {
		qconn = qp.activeConn()
	}
	if qconn == nil {
		pr.shutdownUDP()
		return w, nil
	}

	pr.udpMu.Lock()
	tr := pr.tr
	relayTr := pr.relayTr
	genevePC := pr.genevePC
	pc := pr.pc
	udpCancel := pr.udpCancel
	pr.tr = nil
	pr.relayTr = nil
	pr.genevePC = nil
	pr.pc = nil
	pr.udpCancel = nil
	pr.udpMu.Unlock()

	if udpCancel != nil {
		context.AfterFunc(qconn.Context(), udpCancel)
	}
	r.retireUDP(qconn, tr, relayTr, genevePC, pc)
	return w, nil
}

// upgradeNoWinnerReason formats the no-winner outcome for debug logging without
// echoing noPathError's central-relay clause on a race that never dialed it.
func upgradeNoWinnerReason(err error) string {
	var npe *noPathError
	switch {
	case err == nil, errors.As(err, &npe):
		return "no candidate answered"
	default:
		return err.Error()
	}
}
