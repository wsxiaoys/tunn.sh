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
	DefaultUpgradeWindow = 4 * time.Second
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

func (r *runner) rejectedPeerRelayCooldown() time.Duration {
	return DefaultRejectedPeerRelayCooldown
}

func (r *runner) startUpgradeWithCarry(ctx context.Context, cl *resume.Client, carry <-chan *winner) <-chan struct{} {
	done := make(chan struct{})
	if r.cfg.DisableUpgrade {
		if carry != nil {
			go func() {
				defer close(done)
				for dw := range carry {
					if dw != nil {
						dw.close()
					}
				}
			}()
			return done
		}
		close(done)
		return done
	}
	startedAt := r.clockNow()
	go func() {
		defer close(done)
		if carry != nil {
			r.carryoverSwap(ctx, cl, carry)
		}
		r.upgradeLoopFrom(ctx, cl, startedAt)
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
			r.currentTier() == pathDirect
	}
	abortedFor := func(tier pathTier) bool {
		if aborted() {
			return true
		}
		if tier == pathDirect && r.directHoldRemaining(r.upgradeCooldown()) > 0 {
			return true
		}
		if tier == pathPeerRelay && r.currentTier() != pathRelay {
			return true
		}
		return false
	}
	closeWinner := func(dw *winner) {
		if dw != nil {
			dw.close()
		}
	}
	drainCarry := func(ch <-chan *winner) {
		if ch == nil {
			return
		}
		go func() {
			for dw := range ch {
				closeWinner(dw)
			}
		}()
	}

	if aborted() {
		drainCarry(carry)
		return
	}

	// Wait until the resume session has finished its initial OPEN/OK handshake
	// on the relay; before Ready() there is no live transport to swap.
	select {
	case <-cl.Ready():
	case <-r.upgradeKick:
		r.kickUpgrade()
		drainCarry(carry)
		return
	case <-ctx.Done():
		drainCarry(carry)
		return
	}
	if aborted() {
		drainCarry(carry)
		return
	}
	// Let initial SSH key exchange and auth finish uninterrupted on the relay
	// before swapping in an already-connected direct-wan or peer-relay
	// transport. While waiting for swapAt, continue listening on carry so a
	// direct-wan winner always supersedes an earlier peer-relay winner.
	swapAt := r.clockNow().Add(r.carryoverSwapDelay())
	var (
		pendingDirect *winner
		pendingPR     *winner
		swapTimerC    <-chan time.Time
		stopSwapTimer func() bool
		carryCh       = carry
	)
	stopTimer := func() {
		if stopSwapTimer != nil {
			stopSwapTimer()
			stopSwapTimer = nil
		}
		swapTimerC = nil
	}
	cleanupPending := func() {
		stopTimer()
		closeWinner(pendingDirect)
		pendingDirect = nil
		closeWinner(pendingPR)
		pendingPR = nil
	}
	defer cleanupPending()

	armSwapTimer := func() {
		if swapTimerC != nil {
			return
		}
		wait := swapAt.Sub(r.clockNow())
		if wait <= 0 {
			ch := make(chan time.Time, 1)
			ch <- r.clockNow()
			swapTimerC = ch
			stopSwapTimer = func() bool { return true }
			return
		}
		swapTimerC, stopSwapTimer = r.clockTimer(wait)
	}

	trySwap := func(dw *winner) (swapped bool, stopLoop bool) {
		if dw == nil {
			return false, false
		}
		candTier := tierForKind(dw.kind)
		if abortedFor(candTier) {
			closeWinner(dw)
			return false, aborted()
		}
		// Compare against any live RTT sample already observed on the relay
		// without issuing an extra blocking SampleRTT round-trip during
		// startup; when !haveCur, shouldSwitch prefers the higher tier.
		curRTT, haveCur := cl.LastRTT()
		if !haveCur {
			curRTT = 0
		}
		if !r.pathCtrl.canCarryoverTo(pathSnapshot{
			Tier:    candTier,
			Kind:    dw.kind,
			RTT:     dw.rtt,
			LossDeg: dw.isHandshakeLossy(),
		}, curRTT) {
			if candTier == pathPeerRelay && dw.relayName != "" {
				r.pathCtrl.markPeerRelayRejected(dw.relayName, r.rejectedPeerRelayCooldown(), r.clockNow())
			}
			r.dbg("carryover: rejected %s (cand=%s vs current=%s loss=%d)", dw.kind, dw.rtt, curRTT, dw.handshakeLost)
			closeWinner(dw)
			return false, false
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
		candRTT, swapErr := r.swapCandidate(swapCtx, cl, dw, swapCandidateOpts{
			checkLoss: true,
			stale:     func() bool { return abortedFor(candTier) },
			accept: func(reattachRTT time.Duration, loss swapLossInfo) bool {
				liveRTT, haveLive := cl.LastRTT()
				if !haveLive {
					liveRTT = curRTT
				}
				if r.onCarryoverAccept != nil {
					r.onCarryoverAccept(reattachRTT, liveRTT, loss.hasLoss, loss.packetsLost, loss.lostBefore)
				}
				return r.pathCtrl.canCarryoverTo(pathSnapshot{
					Tier:    candTier,
					Kind:    dw.kind,
					RTT:     reattachRTT,
					LossDeg: loss.hasLoss,
				}, liveRTT)
			},
		})
		swapCancel()
		if watchDone != nil {
			<-watchDone
		}
		if swapErr != nil {
			if !errors.Is(swapErr, errSwapStale) {
				if errors.Is(swapErr, resume.ErrSwapRejected) {
					if candTier == pathPeerRelay && dw.relayName != "" {
						r.pathCtrl.markPeerRelayRejected(dw.relayName, r.rejectedPeerRelayCooldown(), r.clockNow())
					}
					r.dbg("carryover: rejected %s (cand=%s vs current=%s)", dw.kind, candRTT, curRTT)
				} else {
					r.dbg("carryover: swap to %s failed: %v", dw.kind, swapErr)
				}
			}
			return false, kicked || aborted()
		}
		r.dbg("resume: upgraded to %s (carryover)", dw.kind)
		return true, candTier == pathDirect
	}

	for {
		if aborted() {
			drainCarry(carryCh)
			return
		}
		if carryCh == nil && pendingDirect == nil && pendingPR == nil {
			return
		}
		select {
		case <-ctx.Done():
			drainCarry(carryCh)
			return
		case <-r.upgradeKick:
			r.kickUpgrade()
			drainCarry(carryCh)
			return
		case dw, ok := <-carryCh:
			if !ok {
				carryCh = nil
				if pendingDirect == nil && pendingPR == nil {
					return
				}
				continue
			}
			if dw == nil {
				continue
			}
			candTier := tierForKind(dw.kind)
			if abortedFor(candTier) {
				closeWinner(dw)
				continue
			}
			if candTier == pathDirect {
				closeWinner(pendingDirect)
				pendingDirect = dw
				closeWinner(pendingPR)
				pendingPR = nil
				armSwapTimer()
			} else if candTier == pathPeerRelay {
				if pendingDirect != nil || r.currentTier() != pathRelay {
					closeWinner(dw)
					continue
				}
				closeWinner(pendingPR)
				pendingPR = dw
				armSwapTimer()
			} else {
				closeWinner(dw)
			}
		case <-swapTimerC:
			stopTimer()
			if pendingDirect != nil {
				cand := pendingDirect
				pendingDirect = nil
				swapped, stopLoop := trySwap(cand)
				if swapped || stopLoop {
					drainCarry(carryCh)
					return
				}
				if pendingPR != nil {
					armSwapTimer()
				}
				continue
			}
			if pendingPR != nil {
				cand := pendingPR
				pendingPR = nil
				_, stopLoop := trySwap(cand)
				if stopLoop {
					drainCarry(carryCh)
					return
				}
			}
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
	r.upgradeLoopFrom(ctx, cl, time.Time{})
}

func (r *runner) upgradeLoopFrom(ctx context.Context, cl *resume.Client, startedAt time.Time) {
	delay := r.upgradeDelay()
	if r.currentTier() == pathDirect && delay > DefaultUpgradeDelay {
		delay = DefaultUpgradeDelay
	}
	if !startedAt.IsZero() && r.currentTier() == pathRelay {
		// Subtract elapsed session uptime (e.g. carryoverTimeout) so carryover
		// and DefaultUpgradeDelay never stack serially on central relay.
		if elapsed := r.clockNow().Sub(startedAt); elapsed > 0 {
			delay = max(0, delay-elapsed)
		}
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
			switch r.handlePathHealth(ctx, cl, pathDirect) {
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
				if r.currentRouteKind() != "direct-wan" || r.cfg.DisablePeerRelay {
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
				switch r.handlePathHealth(ctx, cl, pathPeerRelay) {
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
		directHoldRem := r.directHoldRemaining(r.upgradeCooldown())
		// directHoldRemaining suppresses only pathDirect upgrades: when riding
		// pathRelay with peer-relay enabled, still allow upgrading to
		// pathPeerRelay/AMP instead of stalling on central relay for the hold.
		peerRelayOnlyDuringHold := directHoldRem > 0
		if peerRelayOnlyDuringHold && (r.cfg.DisablePeerRelay || tier != pathRelay) {
			delay = scheduleNonDirect(directHoldRem)
			continue
		}
		// Sample the live path's RTT before racing so slow direct/direct-wan
		// and slow peer-relay probes that fail shouldSwitch can be discarded
		// in-race without canceling faster in-flight candidates.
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
		if haveCur && curRTT > 0 && curRTT < DirectDegradeHardRTT && !r.pathCtrl.isPeerRelayRoamStale() {
			if rem := r.pathCtrl.dwellRemaining(r.minDwell(), r.clockNow()); rem > 0 {
				delay = scheduleNonDirect(rem)
				continue
			}
		}
		acceptDirect := func(w *winner) bool {
			candTier := tierForKind(w.kind)
			if peerRelayOnlyDuringHold && candTier == pathDirect {
				return false
			}
			if tier == pathPeerRelay && candTier == pathPeerRelay &&
				r.pathCtrl.isPeerRelayRoamStale() &&
				normalizePeerRelayName(w.relayName) != "" &&
				normalizePeerRelayName(w.relayName) == r.pathCtrl.activePeerRelayName() {
				return !w.isHandshakeLossy() && (w.rtt <= 0 || w.rtt < DirectDegradeHardRTT)
			}
			return r.pathCtrl.canSwitchTo(pathSnapshot{
				Tier:    candTier,
				Kind:    w.kind,
				RTT:     w.rtt,
				LossDeg: w.isHandshakeLossy(),
			}, curRTT, haveCur, r.minDwell(), r.clockNow())
		}
		// On the relay, race direct + peer-relay (or peer-relay-only while
		// directHoldRemaining is active); on a peer relay, race direct +
		// peer-relay too — a laterally faster peer relay can take over, gated
		// by the unified hysteresis comparator.
		roamEpoch := r.pathCtrl.currentRoamEpoch()
		var (
			w   *winner
			err error
		)
		if peerRelayOnlyDuringHold {
			w, err = r.probePeerRelayUpgradeOpts(ctx, acceptDirect)
		} else {
			w, err = r.probeUpgradeOpts(ctx, tier == pathRelay || tier == pathPeerRelay, acceptDirect)
		}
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
			d := r.pathCtrl.recordUpgradeResult(r.upgradeBackoff)
			if peerRelayOnlyDuringHold {
				if rem := r.directHoldRemaining(r.upgradeCooldown()); rem > 0 && rem < d {
					d = rem
				}
			}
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
				LossDeg: w.isHandshakeLossy(),
			}, curRTT, ok, r.minDwell(), r.clockNow()) {
				r.dbg("upgrade: rejected %s (cand=%s vs current=%s)", w.kind, w.rtt, curRTT)
				_ = w.rw.Close()
				delay = scheduleNonDirect(r.pathCtrl.recordUpgradeResult(r.upgradeBackoff))
				continue
			}
		}
		checkLoss := (isDeg && candTier == pathDirect) || candTier == pathPeerRelay || w.handshakeLost > 0
		roamRebind := tier == pathPeerRelay && candTier == pathPeerRelay &&
			r.pathCtrl.isPeerRelayRoamStale() &&
			normalizePeerRelayName(w.relayName) != "" && normalizePeerRelayName(w.relayName) == r.pathCtrl.activePeerRelayName()
		var dwellRejected bool
		candRTT, swapErr = r.swapCandidate(ctx, cl, w, swapCandidateOpts{
			checkLoss: checkLoss,
			stale:     func() bool { return r.pathCtrl.currentRoamEpoch() != roamEpoch },
			accept: func(reattachRTT time.Duration, loss swapLossInfo) bool {
				if roamRebind {
					dwellRejected = false
					return !loss.hasLoss && reattachRTT > 0 && reattachRTT < DirectDegradeHardRTT
				}
				accepted, byDwell := r.pathCtrl.canSwitchToDetailed(pathSnapshot{
					Tier:    candTier,
					Kind:    w.kind,
					RTT:     reattachRTT,
					LossDeg: loss.hasLoss,
				}, curRTT, ok, 0, r.minDwell(), r.clockNow())
				dwellRejected = byDwell
				return accepted
			},
		})
		if errors.Is(swapErr, errSwapStale) {
			delay = scheduleNonDirect(r.upgradeCooldown())
			continue
		}
		if errors.Is(swapErr, resume.ErrSwapRejected) {
			if r.pathCtrl.currentRoamEpoch() != roamEpoch {
				delay = scheduleNonDirect(r.upgradeCooldown())
				continue
			}
			if dwellRejected {
				if rem := r.pathCtrl.dwellRemaining(r.minDwell(), r.clockNow()); rem > 0 {
					delay = scheduleNonDirect(rem)
					continue
				}
			}
			if candTier == pathPeerRelay && w.relayName != "" && !dwellRejected {
				r.pathCtrl.markPeerRelayRejected(w.relayName, r.rejectedPeerRelayCooldown(), r.clockNow())
			}
			if isDeg && candTier == pathDirect {
				r.dbg("upgrade: rejected %s recovery (cand=%s vs current=%s)", w.kind, candRTT, curRTT)
			} else {
				r.dbg("upgrade: rejected %s (cand=%s vs current=%s)", w.kind, candRTT, curRTT)
			}
			d := r.pathCtrl.recordUpgradeResult(r.upgradeBackoff)
			if peerRelayOnlyDuringHold {
				if rem := r.directHoldRemaining(r.upgradeCooldown()); rem > 0 && rem < d {
					d = rem
				}
			}
			delay = scheduleNonDirect(d)
			continue
		}
		if swapErr != nil {
			if r.pathCtrl.currentRoamEpoch() != roamEpoch && errors.Is(swapErr, context.Canceled) {
				delay = scheduleNonDirect(r.upgradeCooldown())
				continue
			}
			if ctx.Err() == nil && !errors.Is(swapErr, resume.ErrClosed) && !errors.Is(swapErr, net.ErrClosed) {
				r.dbg("upgrade: swap to %s failed: %v", w.kind, swapErr)
			}
			delay = scheduleNonDirect(r.pathCtrl.recordUpgradeResult(r.upgradeBackoff))
			continue
		}
		r.dbg("upgraded %s → %s (cand=%s vs current=%s)", tier, w.kind, w.rtt, curRTT)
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

// newProbeRunner constructs an ephemeral child runner with its own isolated
// udpTransport for background upgrade, alt-direct, and peer-relay probes.
func (r *runner) newProbeRunner() *runner {
	newSocket := r.udpTransport.newSocket
	if newSocket == nil {
		newSocket = r.cfg.newSocket
	}
	listenUDP := r.udpTransport.listenUDP
	if listenUDP == nil {
		listenUDP = r.cfg.ListenUDP
	}
	socketControl := r.udpTransport.socketControl
	if socketControl == nil {
		socketControl = r.cfg.SocketControl
	}
	hasPublicV6 := r.udpTransport.hasPublicV6
	if hasPublicV6 == nil {
		hasPublicV6 = r.cfg.hasPublicV6
	}
	hasLocalV6 := r.udpTransport.hasLocalV6
	if hasLocalV6 == nil {
		hasLocalV6 = r.cfg.hasLocalV6
	}

	prCfg := r.cfg
	prCfg.Log = runnerLogWriter{r: r}
	pr := &runner{
		cfg:             prCfg,
		transport:       r.transport,
		port:            r.port,
		resumeMode:      r.resumeMode,
		dialFn:          r.dialFn,
		now:             r.now,
		newTimer:        r.newTimer,
		snapshotFn:      r.snapshotFn,
		localAddrsFn:    r.localAddrsFn,
		onStunGather:    r.onStunGather,
		invalidateNAT64: r.invalidateNAT64,
		udpTransport: udpTransport{
			newSocket:       newSocket,
			listenUDP:       listenUDP,
			socketControl:   socketControl,
			hasPublicV6:     hasPublicV6,
			hasLocalV6:      hasLocalV6,
			forbidLocalAddr: r.currentDirectPipe().currentLocalAddr(),
		},
	}
	pr.no0RTT.Store(r.no0RTT.Load())
	pr.noHairpin.Store(r.noHairpin.Load())
	return pr
}

var errSwapStale = errors.New("dial: swap candidate stale")

type swapLossInfo struct {
	hasLoss     bool
	packetsLost uint64
	lostBefore  uint64
}

type swapCandidateOpts struct {
	checkLoss bool
	stale     func() bool
	accept    func(reattachRTT time.Duration, loss swapLossInfo) bool
	commit    func(w *winner) *winner
}

// swapCandidate owns the shared SwapTransportIf lifecycle across upgrade,
// carryover, alt-direct, and degrade swaps: optional QUIC PacketsLost snapshot,
// beginUpgradeProbe registration, post-registration stale check, loss-delta
// evaluation in accept, commitSwap + setActiveDirect in beforeAttach, and
// emitRoute on success. It guarantees w is closed on every rejection, error,
// or stale-preemption path.
func (r *runner) swapCandidate(ctx context.Context, cl *resume.Client, w *winner, opts swapCandidateOpts) (time.Duration, error) {
	if w == nil {
		return 0, errSwapStale
	}
	var (
		qconn      *quic.Conn
		lostBefore uint64
	)
	if opts.checkLoss {
		if qp, isQP := w.rw.(*quicPipe); isQP {
			qconn = qp.activeConn()
			if qconn != nil {
				lostBefore = qconn.ConnectionStats().PacketsLost
			}
		}
	}
	sctx, scleanup := r.beginUpgradeProbe(ctx)
	defer scleanup()
	if opts.stale != nil && opts.stale() {
		w.close()
		return 0, errSwapStale
	}
	var (
		measuredRTT time.Duration
		toPublish   *winner
	)
	candRTT, swapErr := cl.SwapTransportIf(sctx, newTransportConn(w.rw), func(reattachRTT time.Duration) bool {
		if opts.stale != nil && opts.stale() {
			return false
		}
		var packetsLost uint64
		if qconn != nil {
			packetsLost = qconn.ConnectionStats().PacketsLost
		}
		loss := swapLossInfo{
			hasLoss:     w.isHandshakeLossy() || (opts.checkLoss && qconn != nil && packetsLost > lostBefore),
			packetsLost: packetsLost,
			lostBefore:  lostBefore,
		}
		if opts.accept != nil && !opts.accept(reattachRTT, loss) {
			return false
		}
		measuredRTT = reattachRTT
		return true
	}, func() {
		if measuredRTT > 0 {
			w.rtt = measuredRTT
		}
		if opts.commit != nil {
			toPublish = opts.commit(w)
		} else {
			toPublish = r.pathCtrl.commitSwap(w, r.clockNow())
		}
		r.setActiveDirect(w)
	})
	if swapErr != nil {
		return candRTT, swapErr
	}
	r.emitRoute(toPublish)
	return candRTT, nil
}

type isolatedProbeOpts struct {
	stillValid                      func() bool
	logUDPBindErr                   string
	allowDialFnOnUDPErr             bool
	skipLearn                       bool
	allowCachedPeerWithoutTransport bool
	lastPeerValid                   func(peer) bool
	filterPeer                      func(peer) bool
	buildRaceOpts                   func() raceOpts
	customRun                       func(rctx context.Context, pr *runner) (*winner, error)
}

// runIsolatedProbe runs one background probe over a freshly bound
// self-contained *udpBundle without touching r.udpTransport.
//
// The probe socket's non-QUIC reader is rooted on the session ctx (not the
// ephemeral probe pctx) so a winning direct or peer-relay QUIC connection stays
// alive after runIsolatedProbe returns. On a QUIC win, the bundle is attached
// directly to the winning *quicPipe (so SwapTransportIf transferring or
// rejecting/closing w.rw owns the full bundle lifecycle); on failure or no
// winner, the bundle is closed immediately.
func (r *runner) runIsolatedProbe(ctx context.Context, opts isolatedProbeOpts) (*winner, error) {
	pctx, cleanup := r.beginUpgradeProbe(ctx)
	defer cleanup()
	if r.detachAt.Load() != 0 || (opts.stillValid != nil && !opts.stillValid()) {
		return nil, context.Canceled
	}
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	if pctx.Err() != nil || r.detachAt.Load() != 0 || (opts.stillValid != nil && !opts.stillValid()) {
		return nil, context.Canceled
	}

	pr := r.newProbeRunner()
	if err := pr.initUDP(r.sessionCtx(ctx), &pr.waiter); err != nil {
		if !opts.allowDialFnOnUDPErr || r.dialFn == nil {
			if opts.logUDPBindErr != "" && !errors.Is(err, errUDPShutdown) {
				r.dbg(opts.logUDPBindErr, err)
			}
			return nil, err
		}
	}

	var p peer
	if !opts.skipLearn {
		pr.token = newToken()
		defer pr.clearPendingPunch()
		lastPeerOK := opts.lastPeerValid
		if lastPeerOK == nil {
			lastPeerOK = func(lp peer) bool { return len(lp.cands) > 0 }
		}
		usedCachedPeer := false
		if opts.allowCachedPeerWithoutTransport && r.cfg.learnPeer == nil && r.transport == nil {
			if !lastPeerOK(r.lastPeer) {
				pr.shutdownUDP()
				return nil, nil
			}
			p = r.lastPeer
			usedCachedPeer = true
		} else {
			lctx, lcancel := context.WithTimeout(pctx, r.upgradeWindow())
			var err error
			p, err = pr.learnNoEarly(lctx)
			lcancel()
			if pctx.Err() != nil {
				pr.shutdownUDP()
				return nil, pctx.Err()
			}
			if opts.stillValid != nil && !opts.stillValid() {
				pr.shutdownUDP()
				return nil, context.Canceled
			}
			if err != nil {
				if !lastPeerOK(r.lastPeer) {
					pr.shutdownUDP()
					return nil, err
				}
				p = r.lastPeer
				usedCachedPeer = true
			} else {
				r.lastPeer = p
			}
		}
		if opts.filterPeer != nil && !opts.filterPeer(p) {
			pr.shutdownUDP()
			return nil, nil
		}
		if p.hostPub != nil {
			if usedCachedPeer {
				// No relay-registered punch token was issued for pr.token: use
				// cached TLS session-ticket SNI (works across LAN, WANDirect,
				// and srflx with allow0RTT=false -> true 1-RTT measurement)
				// and/or room LANAuthToken instead of an unregistered random token.
				pr.configureCachedPeerTLS(p)
			} else {
				if p.token != "" {
					pr.token = p.token
				}
				// Deliberately the cache-free config (not runner.directTLS): the probe
				// needs a true 1-RTT handshake time in winner.rtt for acceptUpgrade to
				// compare against the live session's PING/PONG sample, and a 0-RTT dial
				// returns before that is measurable. The extra RTT costs a background
				// probe nothing, and the resumed session keeps its 0-RTT fast path.
				pr.tlsx = pinTLSDirect(p.hostPub, pr.token, pr.directFlags())
			}
		}
	}

	rctx, cancel := context.WithTimeout(pctx, r.upgradeWindow())
	defer cancel()
	var (
		w   *winner
		err error
	)
	if opts.customRun != nil {
		w, err = opts.customRun(rctx, pr)
	} else {
		w, _, err = pr.runRace(rctx, p, opts.buildRaceOpts())
	}
	if err != nil || w == nil {
		pr.shutdownUDP()
		return nil, err
	}
	pr.attachOrCloseBundle(w)
	return w, nil
}

// probeUpgradeOpts runs one background upgrade race over a freshly bound
// self-contained *udpBundle without touching r.udpTransport.
func (r *runner) probeUpgradeOpts(ctx context.Context, allowPeerRelay bool, acceptDirect func(*winner) bool) (*winner, error) {
	return r.runIsolatedProbe(ctx, isolatedProbeOpts{
		stillValid:    func() bool { return r.currentTier() != pathDirect },
		logUDPBindErr: "upgrade: probe UDP bind failed (%v)",
		buildRaceOpts: func() raceOpts {
			return raceOpts{
				allowRelay:     false,
				allowPeerRelay: allowPeerRelay,
				eagerPeerRelay: r.currentTier() == pathRelay,
				acceptDirect:   acceptDirect,
				onPeerRelayRejected: func(name string) {
					if r.pathCtrl.dwellRemaining(r.minDwell(), r.clockNow()) > 0 {
						return
					}
					r.pathCtrl.markPeerRelayRejected(name, r.rejectedPeerRelayCooldown(), r.clockNow())
				},
				skipPeerRelays: r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), r.clockNow()),
			}
		},
	})
}

// probePeerRelayUpgradeOpts probes peer-relay/AMP upgrades while direct
// upgrades are suppressed by directHoldRemaining (skipping STUN and PunchReq).
func (r *runner) probePeerRelayUpgradeOpts(ctx context.Context, acceptDirect func(*winner) bool) (*winner, error) {
	return r.runIsolatedProbe(ctx, isolatedProbeOpts{
		stillValid:    func() bool { return r.currentTier() == pathRelay },
		logUDPBindErr: "upgrade: probe UDP bind failed (%v)",
		skipLearn:     true,
		buildRaceOpts: func() raceOpts {
			return raceOpts{
				allowRelay:     false,
				allowPeerRelay: true,
				eagerPeerRelay: true,
				peerRelayOnly:  true,
				acceptDirect:   acceptDirect,
				onPeerRelayRejected: func(name string) {
					if r.pathCtrl.dwellRemaining(r.minDwell(), r.clockNow()) > 0 {
						return
					}
					r.pathCtrl.markPeerRelayRejected(name, r.rejectedPeerRelayCooldown(), r.clockNow())
				},
				skipPeerRelays: r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), r.clockNow()),
			}
		},
	})
}

// runnerLogWriter serializes log writes from a probe runner through the parent
// runner's logMu so cfg.Log (which may be a non-thread-safe buffer in tests) is
// never written concurrently.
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
	return r.probePeerRelayOnlyOpts(ctx, nil)
}

func (r *runner) probePeerRelayOnlyOpts(ctx context.Context, acceptDirect func(*winner) bool) (*winner, error) {
	return r.runIsolatedProbe(ctx, isolatedProbeOpts{
		stillValid: func() bool {
			return r.currentTier() == pathDirect && r.currentRouteKind() == "direct-wan"
		},
		skipLearn: true,
		buildRaceOpts: func() raceOpts {
			return raceOpts{
				allowRelay:     false,
				allowPeerRelay: true,
				eagerPeerRelay: true,
				peerRelayOnly:  true,
				acceptDirect:   acceptDirect,
				onPeerRelayRejected: func(name string) {
					if r.pathCtrl.dwellRemaining(r.minDwell(), r.clockNow()) > 0 {
						return
					}
					r.pathCtrl.markPeerRelayRejected(name, r.rejectedPeerRelayCooldown(), r.clockNow())
				},
				skipPeerRelays: r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), r.clockNow()),
			}
		},
	})
}

func (r *runner) probeDirectHighRTTPeerRelay(ctx context.Context, cl *resume.Client, liveRTT time.Duration, liveLoss float64) bool {
	roamEpoch := r.pathCtrl.currentRoamEpoch()
	acceptPR := func(w *winner) bool {
		curRTT := liveRTT
		if latest, ok := cl.LastRTT(); ok && latest > 0 {
			curRTT = latest
		}
		curLoss := r.steadyDirectLossRate()
		return r.pathCtrl.canSwitchToWithLoss(pathSnapshot{
			Tier:    pathPeerRelay,
			Kind:    w.kind,
			RTT:     w.rtt,
			LossDeg: w.isHandshakeLossy(),
		}, curRTT, true, curLoss, r.minDwell(), r.clockNow())
	}
	w, err := r.probePeerRelayOnlyOpts(ctx, acceptPR)
	if err != nil || w == nil {
		return false
	}
	if w.kind != "peer-relay" || w.isHandshakeLossy() || !cl.Connected() || r.currentTier() != pathDirect || r.currentRouteKind() != "direct-wan" {
		w.close()
		return false
	}
	var dwellRejected bool
	candRTT, swapErr := r.swapCandidate(ctx, cl, w, swapCandidateOpts{
		checkLoss: true,
		stale:     func() bool { return r.pathCtrl.currentRoamEpoch() != roamEpoch },
		accept: func(reattachRTT time.Duration, loss swapLossInfo) bool {
			curRTT := liveRTT
			if latest, ok := cl.LastRTT(); ok && latest > 0 {
				curRTT = latest
			}
			curLoss := r.steadyDirectLossRate()
			accepted, byDwell := r.pathCtrl.canSwitchToDetailed(pathSnapshot{
				Tier:    pathPeerRelay,
				Kind:    w.kind,
				RTT:     reattachRTT,
				LossDeg: loss.hasLoss,
			}, curRTT, true, curLoss, r.minDwell(), r.clockNow())
			dwellRejected = byDwell
			return accepted
		},
	})
	if swapErr != nil {
		if !errors.Is(swapErr, errSwapStale) {
			if errors.Is(swapErr, resume.ErrSwapRejected) {
				if r.pathCtrl.currentRoamEpoch() == roamEpoch && w.relayName != "" && !dwellRejected {
					r.pathCtrl.markPeerRelayRejected(w.relayName, r.rejectedPeerRelayCooldown(), r.clockNow())
				}
				r.dbg("direct high-RTT probe: rejected %s (cand=%s vs current=%s loss=%.2f)", w.kind, candRTT, liveRTT, liveLoss)
			} else {
				r.dbg("direct high-RTT probe: swap to %s failed: %v", w.kind, swapErr)
			}
		}
		return false
	}
	r.dbg("switched direct-wan → %s (cand=%s vs current=%s loss=%.2f)", w.kind, w.rtt, liveRTT, liveLoss)
	return true
}
