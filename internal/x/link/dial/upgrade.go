package dial

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/link/pathscore"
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
	PeerRelayLateralMinGain  = pathscore.PeerRelayLateralMinGain
	PeerRelayLateralMinRatio = pathscore.PeerRelayLateralMinRatio
)

// DefaultUpgradeBackoff is the retry schedule after a failed or rejected
// upgrade probe; the last entry repeats.
var DefaultUpgradeBackoff = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}

// pathTier orders the transports a live session can ride: the central relay is
// the fallback, an in-room peer relay offloads the edge, and a direct LAN/WAN
// path is best. The background upgrade loop keeps the session on the best tier
// it can reach — it probes upward from relay or peer-relay and idles on direct.
type pathTier = pathscore.Tier

const (
	pathRelay     = pathscore.TierRelay
	pathPeerRelay = pathscore.TierPeerRelay
	pathDirect    = pathscore.TierDirect
)

// tierForKind maps a chosen path's winner kind to its tier.
func tierForKind(kind string) pathTier {
	return pathscore.TierForKind(kind)
}

// setPathTier records the tier of the path the session is riding.
func (r *runner) setPathTier(t pathTier) { r.pathCtrl.setPathTier(t) }

// currentTier returns the tier of the path the session is currently riding.
func (r *runner) currentTier() pathTier { return r.pathCtrl.currentTier() }

func (r *runner) minDwell() time.Duration {
	if r.cfg.UpgradeCooldown > 0 && r.cfg.UpgradeCooldown < DefaultMinDwell {
		return r.cfg.UpgradeCooldown
	}
	return DefaultMinDwell
}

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

// startUpgrade launches the background path-upgrade loop for a resumed session.
// It runs unconditionally — the loop decides what to do from the live path tier
// — and TUNN_UPGRADE=false disables it.
func (r *runner) startUpgrade(ctx context.Context, cl *resume.Client) {
	r.startUpgradeWithCarry(ctx, cl, nil)
}

func (r *runner) startUpgradeWithCarry(ctx context.Context, cl *resume.Client, carry <-chan *winner) <-chan struct{} {
	done := make(chan struct{})
	if r.cfg.DisableUpgrade {
		if carry != nil {
			go func() {
				defer close(done)
				for dw := range carry {
					if dw != nil {
						_ = dw.rw.Close()
					}
				}
			}()
			return done
		}
		close(done)
		return done
	}
	go func() {
		defer close(done)
		if carry != nil {
			r.carryoverSwap(ctx, cl, carry)
		}
		r.upgradeLoop(ctx, cl)
	}()
	return done
}

// carryoverSwap promotes a Relay-First session from the relay to the settled
// winner of the initial, still-in-flight direct-wan attempt (see relayfirst.go)
// — no second punch and no wait for the upgrade loop's delay. carry yields at
// most one winner; when the channel closes with none (the node could not be
// punched, or the attempt lost), the normal upgrade loop takes over on its own
// schedule. The session's live RTT is the relay's 1-RTT PING/PONG sample, the
// same base the upgrade loop compares candidates against.
func (r *runner) carryoverSwap(ctx context.Context, cl *resume.Client, carry <-chan *winner) {
	startEpoch := r.pathCtrl.currentRoamEpoch()
	if r.carryoverEpochSet.Load() {
		startEpoch = r.carryoverEpoch.Load()
	}
	aborted := func() bool {
		return r.pathCtrl.currentRoamEpoch() != startEpoch ||
			r.currentTier() == pathDirect ||
			r.directHoldRemaining(r.upgradeCooldown()) > 0
	}
	closeWinner := func(dw *winner) {
		if dw != nil && dw.rw != nil {
			_ = dw.rw.Close()
		}
	}
	drainCarry := func() {
		go func() {
			for dw := range carry {
				closeWinner(dw)
			}
		}()
	}

	if aborted() {
		drainCarry()
		return
	}

	// Wait until the resume session has finished its initial OPEN/OK handshake
	// on the relay; before Ready() there is no live transport to swap.
	select {
	case <-cl.Ready():
	case <-r.upgradeKick:
		r.kickUpgrade()
		drainCarry()
		return
	case <-ctx.Done():
		drainCarry()
		return
	}
	if aborted() {
		drainCarry()
		return
	}
	// Let initial SSH key exchange and auth finish uninterrupted on the relay
	// before swapping in the already-connected direct-wan transport. Capture
	// the ready deadline once so a direct-wan winner that arrived early waits
	// out the remaining window rather than freezing mid-SSH-auth.
	swapAt := r.clockNow().Add(r.carryoverSwapDelay())
	for {
		if aborted() {
			drainCarry()
			return
		}
		select {
		case <-ctx.Done():
			drainCarry()
			return
		case <-r.upgradeKick:
			r.kickUpgrade()
			drainCarry()
			return
		case dw, ok := <-carry:
			if !ok {
				return
			}
			if dw == nil {
				continue
			}
			if aborted() {
				closeWinner(dw)
				drainCarry()
				return
			}
			if wait := swapAt.Sub(r.clockNow()); wait > 0 {
				timerC, stop := r.clockTimer(wait)
				select {
				case <-timerC:
					stop()
				case <-r.upgradeKick:
					stop()
					r.kickUpgrade()
					closeWinner(dw)
					drainCarry()
					return
				case <-ctx.Done():
					stop()
					closeWinner(dw)
					drainCarry()
					return
				}
			}
			if aborted() {
				closeWinner(dw)
				drainCarry()
				return
			}
			// Compare against any live RTT sample already observed on the relay
			// without issuing an extra blocking SampleRTT round-trip during
			// startup; when !haveCur, shouldSwitch prefers the direct path.
			curRTT, haveCur := cl.LastRTT()
			if !haveCur {
				curRTT = 0
			}
			if !r.pathCtrl.canCarryoverTo(pathSnapshot{
				Tier:    tierForKind(dw.kind),
				Kind:    dw.kind,
				RTT:     dw.rtt,
				LossDeg: dw.handshakeLost > 0,
			}, curRTT) {
				r.dbg("carryover: rejected %s (cand=%s vs current=%s loss=%d)", dw.kind, dw.rtt, curRTT, dw.handshakeLost)
				closeWinner(dw)
				continue
			}
			var (
				qconn      *quic.Conn
				lostBefore uint64
			)
			if qp, isQP := dw.rw.(*quicPipe); isQP {
				qconn = qp.activeConn()
				if qconn != nil {
					lostBefore = qconn.ConnectionStats().PacketsLost
				}
			}
			swapCtx, swapCancel := context.WithCancel(ctx)
			var (
				watchDone chan struct{}
				kicked    bool
			)
			if r.upgradeKick != nil {
				watchDone = make(chan struct{})
				go func() {
					defer close(watchDone)
					select {
					case <-r.upgradeKick:
						kicked = true
						r.kickUpgrade()
						swapCancel()
					case <-swapCtx.Done():
					}
				}()
			}
			var (
				measuredRTT time.Duration
				toPublish   *winner
			)
			candRTT, swapErr := cl.SwapTransportIf(swapCtx, newTransportConn(dw.rw), func(reattachRTT time.Duration) bool {
				if aborted() {
					return false
				}
				liveRTT, haveLive := cl.LastRTT()
				if !haveLive {
					liveRTT = curRTT
				}
				var packetsLost uint64
				if qconn != nil {
					packetsLost = qconn.ConnectionStats().PacketsLost
				}
				hasLoss := dw.handshakeLost > 0 || (qconn != nil && packetsLost > lostBefore)
				if r.onCarryoverAccept != nil {
					r.onCarryoverAccept(reattachRTT, liveRTT, hasLoss, packetsLost, lostBefore)
				}
				if !r.pathCtrl.canCarryoverTo(pathSnapshot{
					Tier:    tierForKind(dw.kind),
					Kind:    dw.kind,
					RTT:     reattachRTT,
					LossDeg: hasLoss,
				}, liveRTT) {
					return false
				}
				measuredRTT = reattachRTT
				return true
			}, func() {
				if measuredRTT > 0 {
					dw.rtt = measuredRTT
				}
				toPublish = r.pathCtrl.commitSwap(dw, r.clockNow())
				r.setActiveDirect(dw)
			})
			swapCancel()
			if watchDone != nil {
				<-watchDone
			}
			if swapErr != nil {
				if errors.Is(swapErr, resume.ErrSwapRejected) {
					r.dbg("carryover: rejected %s (cand=%s vs current=%s)", dw.kind, candRTT, curRTT)
				} else {
					r.dbg("carryover: swap to %s failed: %v", dw.kind, swapErr)
				}
				if kicked || aborted() {
					drainCarry()
					return
				}
				continue
			}
			r.dbg("resume: upgraded to direct-wan (carryover)")
			r.emitRoute(toPublish)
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
	degradeBackoff := 0
	directPRBackoff := 0
	pastInitialDelay := false
	var (
		nextUpgradeAt  time.Time
		nextHealthAt   time.Time
		nextDirectPRAt time.Time
	)
	if r.currentTier() == pathDirect {
		nextDirectPRAt = r.clockNow().Add(r.upgradeDelay())
	}
	schedulePeerRelay := func(upgradeDelay time.Duration) time.Duration {
		now := r.clockNow()
		if upgradeDelay < 0 {
			upgradeDelay = 0
		}
		nextUpgradeAt = now.Add(upgradeDelay)
		if r.activePeerRelayPipe.Load() == nil && r.cfg.DegradeCheckInterval <= 0 {
			nextHealthAt = time.Time{}
			return upgradeDelay
		}
		if nextHealthAt.IsZero() {
			nextHealthAt = now.Add(r.degradeCheckInterval())
		}
		healthRem := nextHealthAt.Sub(now)
		if healthRem < 0 {
			healthRem = 0
		}
		if healthRem < upgradeDelay {
			return healthRem
		}
		return upgradeDelay
	}
	scheduleNonDirect := func(upgradeDelay time.Duration) time.Duration {
		if r.currentTier() == pathPeerRelay {
			return schedulePeerRelay(upgradeDelay)
		}
		nextUpgradeAt = time.Time{}
		nextHealthAt = time.Time{}
		return upgradeDelay
	}
	for {
		timerC, stopTimer := r.clockTimer(delay)
		var wake <-chan struct{}
		curTier := r.currentTier()
		if (curTier == pathDirect || curTier == pathPeerRelay) && degradeBackoff == 0 && pastInitialDelay {
			wake = r.degradeWake
		}
		var wokeByDegrade bool
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-r.upgradeKick:
			stopTimer()
			// A fall back just re-armed us: re-probe now, not after a stale
			// backoff or cooldown.
			r.pathCtrl.resetUpgradeBackoff()
			delay = 0
			degradeBackoff = 0
			directPRBackoff = 0
			nextUpgradeAt = time.Time{}
			nextHealthAt = time.Time{}
			nextDirectPRAt = time.Time{}
			pastInitialDelay = true
		case <-wake:
			stopTimer()
			delay = 0
			wokeByDegrade = true
		case <-timerC:
			pastInitialDelay = true
		}
		tier := r.currentTier()
		if tier == pathDirect {
			nextUpgradeAt = time.Time{}
			nextHealthAt = time.Time{}
			r.pathCtrl.resetUpgradeBackoff()
			if !cl.Connected() {
				degradeBackoff = 0
				directPRBackoff = 0
				nextDirectPRAt = time.Time{}
				delay = r.degradeCheckInterval()
				continue
			}
			switch r.handleDirectHealth(ctx, cl) {
			case directHealthKicked:
				degradeBackoff = 0
				directPRBackoff = 0
				nextDirectPRAt = time.Time{}
				delay = 0
			case directHealthDowngraded:
				degradeBackoff = 0
				directPRBackoff = 0
				nextDirectPRAt = time.Time{}
				delay = scheduleNonDirect(r.upgradeCooldown())
			case directHealthConfirmedNoSwap:
				degradeBackoff++
				directPRBackoff = 0
				nextDirectPRAt = time.Time{}
				delay = r.degradeBackoff(degradeBackoff - 1)
			case directHealthHopped:
				degradeBackoff = 0
				directPRBackoff = 0
				nextDirectPRAt = time.Time{}
				delay = r.degradeCheckInterval()
			default:
				degradeBackoff = 0
				delay = r.degradeCheckInterval()
				// Steady high-RTT direct-wan -> peer-relay probe: symmetric
				// with upgradeLoop's DefaultUpgradeDelay / DefaultUpgradeBackoff
				// cadence, gated by shouldSwitch. Never runs on LAN "direct".
				if r.currentRouteKind() != "direct-wan" || !r.peerRelayEnabled() {
					directPRBackoff = 0
					nextDirectPRAt = time.Time{}
					continue
				}
				liveRTT := r.steadyDirectRTT(cl)
				liveLoss := r.steadyDirectLossRate()
				if liveRTT < DirectHighRTTProbeThreshold && liveLoss < DirectSoftLossRate {
					directPRBackoff = 0
					nextDirectPRAt = time.Time{}
					continue
				}
				now := r.clockNow()
				if nextDirectPRAt.IsZero() {
					nextDirectPRAt = now.Add(r.upgradeDelay())
				}
				if rem := nextDirectPRAt.Sub(now); rem > 0 {
					if rem < delay {
						delay = rem
					}
					continue
				}
				if rem := r.pathCtrl.dwellRemaining(r.minDwell(), now); rem > 0 {
					nextDirectPRAt = now.Add(rem)
					if rem < delay {
						delay = rem
					}
					continue
				}
				if r.probeDirectHighRTTPeerRelay(ctx, cl, liveRTT, liveLoss) {
					directPRBackoff = 0
					nextDirectPRAt = time.Time{}
					degradeBackoff = 0
					nextHealthAt = time.Time{}
					delay = scheduleNonDirect(r.upgradeCooldown())
					continue
				}
				directPRBackoff++
				nextDirectPRAt = r.clockNow().Add(r.upgradeBackoff(directPRBackoff - 1))
				if rem := nextDirectPRAt.Sub(r.clockNow()); rem > 0 && rem < delay {
					delay = rem
				}
			}
			continue
		}
		directPRBackoff = 0
		nextDirectPRAt = time.Time{}
		if !cl.Connected() {
			// Detached: the resume reconnect owns recovery. Re-arm after a
			// cooldown so a fall back to the relay is picked up later.
			r.pathCtrl.resetUpgradeBackoff()
			degradeBackoff = 0
			nextUpgradeAt = time.Time{}
			nextHealthAt = time.Time{}
			delay = r.upgradeCooldown()
			continue
		}
		if tier == pathPeerRelay {
			if wokeByDegrade || nextHealthAt.IsZero() || !r.clockNow().Before(nextHealthAt) {
				switch r.handlePeerRelayHealth(ctx, cl) {
				case directHealthKicked:
					r.pathCtrl.resetUpgradeBackoff()
					degradeBackoff = 0
					nextUpgradeAt = time.Time{}
					nextHealthAt = time.Time{}
					delay = 0
					continue
				case directHealthDowngraded:
					degradeBackoff = 0
					nextUpgradeAt = time.Time{}
					nextHealthAt = time.Time{}
					if r.currentTier() == pathDirect {
						delay = r.degradeCheckInterval()
					} else {
						delay = scheduleNonDirect(r.upgradeCooldown())
					}
					continue
				case directHealthConfirmedNoSwap:
					degradeBackoff++
					nextHealthAt = r.clockNow().Add(r.degradeBackoff(degradeBackoff - 1))
				default:
					degradeBackoff = 0
					if r.activePeerRelayPipe.Load() != nil || r.cfg.DegradeCheckInterval > 0 {
						nextHealthAt = r.clockNow().Add(r.degradeCheckInterval())
					} else {
						nextHealthAt = time.Time{}
					}
				}
			}
			if !nextUpgradeAt.IsZero() {
				if rem := nextUpgradeAt.Sub(r.clockNow()); rem > 0 {
					delay = schedulePeerRelay(rem)
					continue
				}
			}
		} else {
			degradeBackoff = 0
			nextUpgradeAt = time.Time{}
			nextHealthAt = time.Time{}
		}
		if rem := r.directHoldRemaining(r.upgradeCooldown()); rem > 0 {
			delay = scheduleNonDirect(rem)
			continue
		}
		// Sample the live path's RTT before racing so slow direct/direct-wan
		// probes that fail shouldSwitch can be discarded in-race without
		// canceling an in-flight peer-relay attempt.
		curRTT, haveCur := cl.LastRTT()
		if !haveCur {
			sctx, cancel := context.WithTimeout(ctx, r.upgradeWindow())
			curRTT, haveCur = cl.SampleRTT(sctx)
			cancel()
		}
		if !cl.Connected() {
			r.pathCtrl.resetUpgradeBackoff()
			degradeBackoff = 0
			nextUpgradeAt = time.Time{}
			nextHealthAt = time.Time{}
			delay = r.upgradeCooldown()
			continue
		}
		if haveCur && curRTT < DirectDegradeHardRTT {
			if rem := r.pathCtrl.dwellRemaining(r.minDwell(), r.clockNow()); rem > 0 {
				delay = scheduleNonDirect(rem)
				continue
			}
		}
		acceptDirect := func(w *winner) bool {
			return r.pathCtrl.canSwitchTo(pathSnapshot{
				Tier:    tierForKind(w.kind),
				Kind:    w.kind,
				RTT:     w.rtt,
				LossDeg: w.handshakeLost > 0,
			}, curRTT, haveCur, r.minDwell(), r.clockNow())
		}
		// On the relay, race direct + peer-relay; on a peer relay, race direct
		// + peer-relay too — a laterally faster peer relay can take over,
		// gated by the unified hysteresis comparator.
		w, err := r.probeUpgradeOpts(ctx, tier == pathRelay || tier == pathPeerRelay, acceptDirect)
		if !cl.Connected() {
			if w != nil && w.rw != nil {
				_ = w.rw.Close()
			}
			r.pathCtrl.resetUpgradeBackoff()
			degradeBackoff = 0
			nextUpgradeAt = time.Time{}
			nextHealthAt = time.Time{}
			delay = r.upgradeCooldown()
			continue
		}
		if err != nil || w == nil {
			d := r.pathCtrl.recordUpgradeResult(pathRelay, outcomeProbeFailed, r.clockNow(), r.upgradeBackoff)
			if !errors.Is(err, context.Canceled) {
				r.dbg("upgrade: no faster path (%s), backoff %s", upgradeNoWinnerReason(err), d)
			}
			delay = scheduleNonDirect(d)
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
		candTier := tierForKind(w.kind)
		_, isDeg := r.directDegradedState()
		var (
			candRTT time.Duration
			swapErr error
		)
		if candTier == pathDirect {
			if !r.pathCtrl.canSwitchTo(pathSnapshot{
				Tier:    candTier,
				Kind:    w.kind,
				RTT:     w.rtt,
				LossDeg: w.handshakeLost > 0,
			}, curRTT, ok, r.minDwell(), r.clockNow()) {
				r.dbg("upgrade: rejected %s (cand=%s vs current=%s)", w.kind, w.rtt, curRTT)
				_ = w.rw.Close()
				delay = scheduleNonDirect(r.pathCtrl.recordUpgradeResult(candTier, outcomeRejected, r.clockNow(), r.upgradeBackoff))
				continue
			}
		}
		var (
			qconn      *quic.Conn
			lostBefore uint64
		)
		checkLoss := (isDeg && candTier == pathDirect) || candTier == pathPeerRelay || w.handshakeLost > 0
		if checkLoss {
			if qp, isQP := w.rw.(*quicPipe); isQP {
				qconn = qp.activeConn()
				if qconn != nil {
					lostBefore = qconn.ConnectionStats().PacketsLost
				}
			}
		}
		var (
			measuredRTT time.Duration
			toPublish   *winner
		)
		roamRebind := tier == pathPeerRelay && candTier == pathPeerRelay &&
			w.tempRetired != nil && w.tempBindEpoch > 0 &&
			w.relayName != "" && w.relayName == r.pathCtrl.activePeerRelayName()
		candRTT, swapErr = cl.SwapTransportIf(ctx, newTransportConn(w.rw), func(reattachRTT time.Duration) bool {
			hasLoss := w.handshakeLost > 0 || (checkLoss && qconn != nil && qconn.ConnectionStats().PacketsLost > lostBefore)
			if roamRebind {
				if hasLoss || reattachRTT <= 0 || reattachRTT >= DirectDegradeHardRTT {
					return false
				}
				measuredRTT = reattachRTT
				return true
			}
			if !r.pathCtrl.canSwitchTo(pathSnapshot{
				Tier:    candTier,
				Kind:    w.kind,
				RTT:     reattachRTT,
				LossDeg: hasLoss,
			}, curRTT, ok, r.minDwell(), r.clockNow()) {
				return false
			}
			measuredRTT = reattachRTT
			return true
		}, func() {
			if measuredRTT > 0 {
				w.rtt = measuredRTT
			}
			toPublish = r.pathCtrl.commitSwap(w, r.clockNow())
			r.setActiveDirect(w)
		})
		if errors.Is(swapErr, resume.ErrSwapRejected) {
			if isDeg && candTier == pathDirect {
				r.dbg("upgrade: rejected %s recovery (cand=%s vs current=%s)", w.kind, candRTT, curRTT)
			} else {
				r.dbg("upgrade: rejected %s (cand=%s vs current=%s)", w.kind, candRTT, curRTT)
			}
			delay = scheduleNonDirect(r.pathCtrl.recordUpgradeResult(candTier, outcomeRejected, r.clockNow(), r.upgradeBackoff))
			continue
		}
		if swapErr != nil {
			if ctx.Err() == nil && !errors.Is(swapErr, resume.ErrClosed) && !errors.Is(swapErr, net.ErrClosed) {
				r.dbg("upgrade: swap to %s failed: %v", w.kind, swapErr)
			}
			delay = scheduleNonDirect(r.pathCtrl.recordUpgradeResult(candTier, outcomeProbeFailed, r.clockNow(), r.upgradeBackoff))
			continue
		}
		if w.tempRetired != nil {
			if candTier == pathDirect {
				var promoteConn *quic.Conn
				if qp, isQP := w.rw.(*quicPipe); isQP {
					promoteConn = qp.activeConn()
				}
				if promoteConn != nil && r.promoteRetiredDirectUDP(ctx, promoteConn, w.tempRetired, &r.waiter) {
					r.pathCtrl.advanceUDPBoundEpoch(w.tempBindEpoch)
				}
			} else if candTier == pathPeerRelay && w.tempBindEpoch > 0 {
				r.rebindUDPAfterPeerRelayTempSwap(ctx, w.tempRetired, w.tempBindEpoch)
			}
		}
		r.dbg("upgraded %s → %s (cand=%s vs current=%s)", tier, w.kind, w.rtt, curRTT)
		r.emitRoute(toPublish)
		if candTier == pathDirect {
			nextUpgradeAt = time.Time{}
			nextHealthAt = time.Time{}
			delay = r.degradeCheckInterval()
		} else {
			degradeBackoff = 0
			nextHealthAt = time.Time{}
			delay = scheduleNonDirect(r.upgradeCooldown())
		}
	}
}

// rebindUDPAfterPeerRelayTempSwap refreshes r.udpTransport after a temp-socket
// pathPeerRelay swap has retired the old pre-roam transport, so subsequent
// non-roam upgrade/degrade probes do not run on a dead pre-roam socket. It
// advances udpBoundEpoch only to tempBindEpoch (preserving any newer concurrent
// roam) and only when rebind succeeds.
func (r *runner) rebindUDPAfterPeerRelayTempSwap(ctx context.Context, tempRetired *retiredUDP, tempBindEpoch uint64) {
	if tempRetired == nil || tempBindEpoch == 0 {
		return
	}
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	// Guard against a concurrent redial having already retired/replaced the
	// temp-socket peer-relay session or switched tiers before we acquired raceMu.
	if r.detachAt.Load() != 0 || r.currentTier() != pathPeerRelay || !r.hasRetired(tempRetired) {
		return
	}
	if err := r.rebindActiveUDP(ctx, &r.waiter); err != nil {
		if !errors.Is(err, errUDPShutdown) {
			r.dbg("upgrade: UDP rebind after peer-relay temp swap failed (%v)", err)
			r.rebindNeeded.Store(true)
		}
		return
	}
	r.pathCtrl.advanceUDPBoundEpoch(tempBindEpoch)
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
		if _, ok := r.pathCtrl.shouldProbeTempSocketForPeerRelay(); ok {
			// On pathPeerRelay the live session rides r.tr, so we must NOT rebind
			// r.udpTransport in place. Instead, while roamEpoch > udpBoundEpoch,
			// run the probe over a freshly bound temporary UDP socket: if it
			// produces a winner, retire the temporary bundle tied to that
			// winner's QUIC conn lifetime (and promote it into r.udpTransport on
			// a successful direct swap); otherwise tear it down at once.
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
		skipPeerRelays: r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), r.clockNow()),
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
			newSocket:     r.udpTransport.newSocket,
			listenUDP:     r.udpTransport.listenUDP,
			socketControl: r.udpTransport.socketControl,
			hasPublicV6:   r.udpTransport.hasPublicV6,
			hasLocalV6:    r.udpTransport.hasLocalV6,
		},
	}
	pr.no0RTT.Store(r.no0RTT.Load())
	pr.noHairpin.Store(r.noHairpin.Load())

	bindEpoch := r.pathCtrl.currentRoamEpoch()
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
		skipPeerRelays: r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), r.clockNow()),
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
	udpClosed := pr.udpClosed
	udpCancel := pr.udpCancel
	pr.tr = nil
	pr.relayTr = nil
	pr.genevePC = nil
	pr.pc = nil
	pr.udpClosed = nil
	pr.udpCancel = nil
	pr.udpMu.Unlock()

	ru := r.retireUDPBundle(qconn, tr, relayTr, genevePC, pc, udpClosed, udpCancel)
	w.tempRetired = ru
	w.tempBindEpoch = bindEpoch
	return w, nil
}

// upgradeNoWinnerReason formats the no-winner outcome for debug logging without
// echoing noPathError's central-relay clause on a race that never dialed it.
func upgradeNoWinnerReason(err error) string {
	var npe *noPathError
	switch {
	case err == nil:
		return "no candidate answered"
	case errors.As(err, &npe):
		if npe.rejected {
			return "candidates rejected"
		}
		return "no candidate answered"
	default:
		return err.Error()
	}
}

func (r *runner) steadyDirectRTT(cl *resume.Client) time.Duration {
	if rtt, ok := cl.LastRTT(); ok && rtt > 0 {
		return rtt
	}
	r.health.mu.Lock()
	rtt := r.health.lastRTT
	r.health.mu.Unlock()
	if rtt > 0 {
		return rtt
	}
	if qconn := r.currentDirectPipe().activeConn(); qconn != nil {
		st := qconn.ConnectionStats()
		if st.SmoothedRTT > 0 {
			return st.SmoothedRTT
		}
		if st.LatestRTT > 0 {
			return st.LatestRTT
		}
	}
	return 0
}

func (r *runner) steadyDirectLossRate() float64 {
	r.health.mu.Lock()
	rate := r.health.lastLossRate
	r.health.mu.Unlock()
	return rate
}

func (r *runner) probePeerRelayOnly(ctx context.Context) (*winner, error) {
	pctx, cleanup := r.beginUpgradeProbe(ctx)
	defer cleanup()
	if r.detachAt.Load() != 0 {
		return nil, context.Canceled
	}
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	if pctx.Err() != nil || r.detachAt.Load() != 0 || r.currentTier() != pathDirect || r.currentRouteKind() != "direct-wan" {
		return nil, context.Canceled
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
		if r.lastPeer.hostPub == nil {
			return nil, err
		}
		p = r.lastPeer
	} else {
		r.lastPeer = p
	}
	if p.hostPub != nil {
		r.tlsx = pinTLSDirect(p.hostPub, r.token, r.directFlags())
	}
	rctx, cancel := context.WithTimeout(pctx, r.upgradeWindow())
	defer cancel()
	w, _, err := r.runRace(rctx, p, raceOpts{
		allowRelay:     false,
		allowPeerRelay: true,
		eagerPeerRelay: true,
		peerRelayOnly:  true,
		skipPeerRelays: r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), r.clockNow()),
	})
	return w, err
}

func (r *runner) probeDirectHighRTTPeerRelay(ctx context.Context, cl *resume.Client, liveRTT time.Duration, liveLoss float64) bool {
	w, err := r.probePeerRelayOnly(ctx)
	if err != nil || w == nil {
		return false
	}
	if w.kind != "peer-relay" || w.handshakeLost > 0 || !cl.Connected() || r.currentTier() != pathDirect || r.currentRouteKind() != "direct-wan" {
		w.close()
		return false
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
	var (
		measuredRTT time.Duration
		toPublish   *winner
	)
	candRTT, swapErr := cl.SwapTransportIf(ctx, newTransportConn(w.rw), func(reattachRTT time.Duration) bool {
		curRTT := liveRTT
		if latest, ok := cl.LastRTT(); ok && latest > 0 {
			curRTT = latest
		}
		curLoss := r.steadyDirectLossRate()
		hasLoss := w.handshakeLost > 0 || (qconn != nil && qconn.ConnectionStats().PacketsLost > lostBefore)
		if !r.pathCtrl.canSwitchToWithLoss(pathSnapshot{
			Tier:    pathPeerRelay,
			Kind:    w.kind,
			RTT:     reattachRTT,
			LossDeg: hasLoss,
		}, curRTT, true, curLoss, r.minDwell(), r.clockNow()) {
			return false
		}
		measuredRTT = reattachRTT
		return true
	}, func() {
		if measuredRTT > 0 {
			w.rtt = measuredRTT
		}
		toPublish = r.pathCtrl.commitSwap(w, r.clockNow())
		r.setActiveDirect(w)
	})
	if swapErr != nil {
		if errors.Is(swapErr, resume.ErrSwapRejected) {
			r.dbg("direct high-RTT probe: rejected %s (cand=%s vs current=%s loss=%.2f)", w.kind, candRTT, liveRTT, liveLoss)
		} else {
			r.dbg("direct high-RTT probe: swap to %s failed: %v", w.kind, swapErr)
		}
		return false
	}
	r.dbg("switched direct-wan → %s (cand=%s vs current=%s loss=%.2f)", w.kind, w.rtt, liveRTT, liveLoss)
	r.emitRoute(toPublish)
	return true
}
