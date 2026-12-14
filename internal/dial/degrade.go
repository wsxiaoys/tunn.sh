package dial

import (
	"context"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/resume"
)

const (
	// DefaultDegradeCheckInterval is how often upgradeLoop polls live direct
	// QUIC stats while riding a direct path.
	DefaultDegradeCheckInterval = 1 * time.Second
	// DefaultDegradeConfirmDelay is how long upgradeLoop waits after a direct
	// path turns suspect before running a confirming SampleRTT probe.
	DefaultDegradeConfirmDelay = 1500 * time.Millisecond
	// DirectDegradeSampleTimeout bounds the confirming SampleRTT probe.
	DirectDegradeSampleTimeout = 2 * time.Second
	// DirectDegradeRTTThreshold is the RTT above which a direct path becomes
	// suspect when it has doubled over its observed baseline (or lacks one).
	DirectDegradeRTTThreshold = 300 * time.Millisecond
	// DirectDegradeHardRTT is the RTT above which any direct path is suspect
	// regardless of baseline.
	DirectDegradeHardRTT = 500 * time.Millisecond
	// DirectDegradeLossRate is the QUIC packet loss ratio that marks direct
	// suspect when RTT is at least DirectDegradeLossMinRTT.
	DirectDegradeLossRate = 0.25
	// DirectDegradeMinPackets is the minimum packet delta required before
	// evaluating a QUIC packet loss window.
	DirectDegradeMinPackets = 8
	// DirectDegradeLossMinRTT gates moderate-loss degradation so low-latency
	// links with minor reordering do not prematurely downgrade.
	DirectDegradeLossMinRTT = 100 * time.Millisecond
	// DirectDegradeSevereLossRate marks direct suspect regardless of RTT.
	DirectDegradeSevereLossRate = 0.30
	// DirectDowngradeMinGain is the minimum RTT improvement required to
	// downgrade an RTT-only-degraded direct path.
	DirectDowngradeMinGain = 100 * time.Millisecond
	// DirectDowngradeMaxCandRTT caps the candidate relay/peer-relay RTT
	// allowed for an active downgrade: high enough to admit healthy
	// trans-oceanic relays (300–450ms) when direct degrades severely, while
	// still rejecting genuinely slow or broken relays (>= 500ms).
	DirectDowngradeMaxCandRTT = DirectDegradeHardRTT
	// DirectDowngradeRatioNum and DirectDowngradeRatioDen require an RTT-only
	// downgrade candidate to be at least 1.5x faster
	// (candRTT*3 <= directRTT*2) to prevent oscillation.
	DirectDowngradeRatioNum = 3
	DirectDowngradeRatioDen = 2
	// DirectRecoverRTTCeiling caps the REATTACH RTT allowed when recovering back
	// to direct after a degradation downgrade.
	DirectRecoverRTTCeiling = 240 * time.Millisecond
)

// maxPortHops bounds how many fresh-source-port hops a single direct-path
// lifetime may attempt before falling back to the relay downgrade.
const maxPortHops = 2

// DefaultDegradeBackoff is the retry schedule after a confirmed degradation
// could not find an acceptable relay/peer-relay swap; the last entry repeats.
var DefaultDegradeBackoff = []time.Duration{10 * time.Second, 20 * time.Second, 30 * time.Second}

type directHealthResult int

const (
	directHealthOK directHealthResult = iota
	directHealthKicked
	directHealthDowngraded
	directHealthConfirmedNoSwap
	directHealthHopped
)

type directDegradeInfo struct {
	rtt          time.Duration
	lossDegraded bool
}

// directHealth tracks both transient liveness/quality metrics for the current
// live direct transport and persistent post-downgrade state used for recovery
// anti-oscillation. Protected by mu (strictly a leaf lock).
type directHealth struct {
	mu           sync.Mutex
	baseRTT      time.Duration
	lastRTT      time.Duration
	lastSampleAt time.Time
	suspect      bool
	suspectRTT   time.Duration
	lossSuspect  bool
	qconn        *quic.Conn
	prevSent     uint64
	prevLost     uint64
	prevWinSent  uint64
	prevWinLost  uint64
	hasStats     bool

	// Persistent across a downgrade until re-upgrade or direct redial.
	directDegraded bool
	degradedAt     time.Time
	degradedRTT    time.Duration
	degradedLoss   bool

	// Hedged-fallback backoff state: suppresses immediate re-upgrade to a
	// flaky direct path after ProbeNow's hedged dial rescues the session onto
	// the relay, escalating on repeated short-lived direct cycles.
	hedgeStreak    int
	hedgeHoldUntil time.Time
}

func (r *runner) degradeCheckInterval() time.Duration {
	if r.cfg.DegradeCheckInterval > 0 {
		return r.cfg.DegradeCheckInterval
	}
	return DefaultDegradeCheckInterval
}

func (r *runner) degradeConfirmDelay() time.Duration {
	if r.cfg.DegradeConfirmDelay > 0 {
		return r.cfg.DegradeConfirmDelay
	}
	return DefaultDegradeConfirmDelay
}

func (r *runner) degradeBackoff(idx int) time.Duration {
	b := r.cfg.DegradeBackoff
	custom := len(b) > 0
	if !custom {
		b = DefaultDegradeBackoff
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

// wakeDegrade wakes upgradeLoop immediately when direct health turns suspect.
// Tolerates a nil channel in tests that construct runner directly.
func (r *runner) wakeDegrade() {
	if r.degradeWake == nil {
		return
	}
	select {
	case r.degradeWake <- struct{}{}:
	default:
	}
}

func (r *runner) resetDirectHealth(qconn *quic.Conn, initialRTT time.Duration, rttPending bool) {
	var (
		stats    quic.ConnectionStats
		hasStats bool
	)
	if qconn != nil {
		stats = qconn.ConnectionStats()
		hasStats = true
	}
	r.health.mu.Lock()
	r.health.baseRTT = 0
	r.health.lastRTT = 0
	r.health.lastSampleAt = time.Time{}
	r.health.suspect = false
	r.health.suspectRTT = 0
	r.health.lossSuspect = false
	r.health.qconn = qconn
	r.health.hasStats = hasStats
	r.health.prevWinSent = 0
	r.health.prevWinLost = 0
	if hasStats {
		r.health.prevSent = stats.PacketsSent
		r.health.prevLost = stats.PacketsLost
	} else {
		r.health.prevSent = 0
		r.health.prevLost = 0
	}
	if !rttPending && initialRTT > 0 {
		r.health.baseRTT = initialRTT
		r.health.lastRTT = initialRTT
		r.health.lastSampleAt = r.clockNow()
	}
	r.health.mu.Unlock()
}

func (r *runner) markDirectDegraded(info directDegradeInfo) {
	r.health.mu.Lock()
	r.health.directDegraded = true
	r.health.degradedAt = r.clockNow()
	r.health.degradedRTT = info.rtt
	r.health.degradedLoss = info.lossDegraded
	r.health.mu.Unlock()
}

func (r *runner) clearDirectDegraded() {
	r.health.mu.Lock()
	r.health.directDegraded = false
	r.health.degradedAt = time.Time{}
	r.health.degradedRTT = 0
	r.health.degradedLoss = false
	r.health.mu.Unlock()
}

func (r *runner) directDegradedState() (directDegradeInfo, bool) {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()
	if !r.health.directDegraded {
		return directDegradeInfo{}, false
	}
	return directDegradeInfo{
		rtt:          r.health.degradedRTT,
		lossDegraded: r.health.degradedLoss,
	}, true
}

func (r *runner) directDegradeHoldRemaining(hold time.Duration) time.Duration {
	if hold <= 0 {
		return 0
	}
	r.health.mu.Lock()
	degraded := r.health.directDegraded
	at := r.health.degradedAt
	r.health.mu.Unlock()
	if !degraded || at.IsZero() {
		return 0
	}
	if rem := hold - r.clockNow().Sub(at); rem > 0 {
		return rem
	}
	return 0
}

func (r *runner) recordHedgeFallback(directSince time.Time) time.Duration {
	now := r.clockNow()
	cooldown := r.upgradeCooldown()
	r.health.mu.Lock()
	if !directSince.IsZero() && now.Sub(directSince) >= 2*cooldown {
		r.health.hedgeStreak = 1
	} else {
		r.health.hedgeStreak++
	}
	streak := r.health.hedgeStreak
	if streak <= 1 {
		r.health.hedgeHoldUntil = time.Time{}
		r.health.mu.Unlock()
		return 0
	}
	var hold time.Duration
	if streak == 2 {
		hold = cooldown
	} else if len(r.cfg.UpgradeBackoff) == 0 && r.cfg.UpgradeCooldown > 0 && r.cfg.UpgradeCooldown < DefaultUpgradeCooldown {
		shift := min(streak-2, 2)
		hold = cooldown * time.Duration(1<<shift)
	} else {
		hold = r.upgradeBackoff(streak - 2)
	}
	r.health.hedgeHoldUntil = now.Add(hold)
	r.health.mu.Unlock()
	return hold
}

func (r *runner) hedgeHoldRemaining() time.Duration {
	r.health.mu.Lock()
	until := r.health.hedgeHoldUntil
	r.health.mu.Unlock()
	if until.IsZero() {
		return 0
	}
	if rem := until.Sub(r.clockNow()); rem > 0 {
		return rem
	}
	return 0
}

// directHoldRemaining returns the longest active hold suppressing an upgrade
// back to direct: the maximum of hedgeHoldRemaining and
// directDegradeHoldRemaining(cooldown).
func (r *runner) directHoldRemaining(cooldown time.Duration) time.Duration {
	return max(r.hedgeHoldRemaining(), r.directDegradeHoldRemaining(cooldown))
}

// resetHedgeHoldOnRoam clears the hedge-fallback streak and any active hold
// when a genuine interface change (netmon.ReasonIface) occurs, so a fallback
// caused by one roam is not counted against the next. It must only be called
// for a real interface change, never from a same-network Probe trigger.
func (r *runner) resetHedgeHoldOnRoam() {
	r.health.mu.Lock()
	r.health.hedgeStreak = 0
	r.health.hedgeHoldUntil = time.Time{}
	r.health.mu.Unlock()
}

func isRTTSuspect(rtt, baseRTT time.Duration) bool {
	if rtt >= DirectDegradeHardRTT {
		return true
	}
	if rtt >= DirectDegradeRTTThreshold && (baseRTT <= 0 || rtt >= baseRTT*2) {
		return true
	}
	return false
}

func (r *runner) clearSuspectLocked() {
	r.health.suspect = false
	r.health.suspectRTT = 0
	r.health.lossSuspect = false
}

// evalStatsWindowLocked checks the live QUIC connection's cumulative packet
// counters when at least DirectDegradeMinPackets packets have been sent since
// the prior baseline. Because QUIC declares packet loss ~1 RTT/PTO after send,
// it also checks the combined (previous + current) window when newly declared
// losses arrive in a smaller follow-up tick. r.health.mu must be held.
func (r *runner) evalStatsWindowLocked(curRTT time.Duration) (enough, lossBad bool, smoothedRTT, latestRTT time.Duration) {
	h := &r.health
	if h.qconn == nil {
		return false, false, 0, 0
	}
	stats := h.qconn.ConnectionStats()
	if !h.hasStats {
		h.prevSent = stats.PacketsSent
		h.prevLost = stats.PacketsLost
		h.prevWinSent = 0
		h.prevWinLost = 0
		h.hasStats = true
		return false, false, stats.SmoothedRTT, stats.LatestRTT
	}
	if stats.PacketsSent < h.prevSent {
		h.prevSent = stats.PacketsSent
		h.prevLost = stats.PacketsLost
		h.prevWinSent = 0
		h.prevWinLost = 0
		return false, false, stats.SmoothedRTT, stats.LatestRTT
	}
	deltaSent := stats.PacketsSent - h.prevSent
	var deltaLost uint64
	if stats.PacketsLost > h.prevLost {
		deltaLost = stats.PacketsLost - h.prevLost
	}
	evalRTT := max(curRTT, stats.SmoothedRTT, stats.LatestRTT)
	isLossBad := func(lost, sent uint64) bool {
		if sent == 0 {
			return false
		}
		rate := float64(lost) / float64(sent)
		return rate >= DirectDegradeSevereLossRate ||
			(rate >= DirectDegradeLossRate && evalRTT >= DirectDegradeLossMinRTT)
	}
	if deltaSent < DirectDegradeMinPackets {
		combSent := h.prevWinSent + deltaSent
		if deltaLost > 0 && combSent >= DirectDegradeMinPackets && isLossBad(h.prevWinLost+deltaLost, combSent) {
			h.prevSent = stats.PacketsSent
			h.prevLost = stats.PacketsLost
			h.prevWinSent = 0
			h.prevWinLost = 0
			return true, true, stats.SmoothedRTT, stats.LatestRTT
		}
		return false, false, stats.SmoothedRTT, stats.LatestRTT
	}
	lossBad = isLossBad(deltaLost, deltaSent)
	if !lossBad && h.prevWinSent > 0 && deltaLost > 0 {
		lossBad = isLossBad(h.prevWinLost+deltaLost, h.prevWinSent+deltaSent)
	}
	h.prevSent = stats.PacketsSent
	h.prevLost = stats.PacketsLost
	if lossBad {
		h.prevWinSent = 0
		h.prevWinLost = 0
	} else {
		h.prevWinSent = deltaSent
		h.prevWinLost = deltaLost
	}
	return true, lossBad, stats.SmoothedRTT, stats.LatestRTT
}

func (r *runner) pollStatsLocked() {
	h := &r.health
	enough, lossBad, smoothed, latest := r.evalStatsWindowLocked(h.lastRTT)
	if !enough && h.qconn == nil {
		return
	}
	curRTT := max(h.lastRTT, smoothed, latest)
	rttBad := isRTTSuspect(smoothed, h.baseRTT) || isRTTSuspect(latest, h.baseRTT)
	if (enough && lossBad) || rttBad {
		h.suspect = true
		if enough && lossBad {
			h.lossSuspect = true
		}
		if curRTT > h.suspectRTT {
			h.suspectRTT = curRTT
		}
	}
}

func (r *runner) syncDirectConnLocked(qconn *quic.Conn) {
	if qconn == nil || qconn == r.health.qconn {
		return
	}
	stats := qconn.ConnectionStats()
	r.health.qconn = qconn
	r.health.prevSent = stats.PacketsSent
	r.health.prevLost = stats.PacketsLost
	r.health.prevWinSent = 0
	r.health.prevWinLost = 0
	r.health.hasStats = true
}

func (r *runner) observeDirectRTT(rtt time.Duration) {
	if rtt <= 0 || tierForKind(r.currentRouteKind()) != pathDirect {
		return
	}
	activeConn := r.currentDirectPipe().activeConn()
	r.health.mu.Lock()
	r.syncDirectConnLocked(activeConn)
	if r.health.baseRTT <= 0 || rtt < r.health.baseRTT {
		r.health.baseRTT = rtt
	}
	r.health.lastRTT = rtt
	r.health.lastSampleAt = r.clockNow()
	if isRTTSuspect(rtt, r.health.baseRTT) {
		r.health.suspect = true
		if rtt > r.health.suspectRTT {
			r.health.suspectRTT = rtt
		}
	}
	r.pollStatsLocked()
	wake := r.health.suspect
	r.health.mu.Unlock()
	if wake {
		r.wakeDegrade()
	}
}

func (r *runner) waitConfirmDelay(ctx context.Context, d time.Duration) (ok, kicked bool) {
	timerC, stop := r.clockTimer(d)
	defer stop()
	select {
	case <-ctx.Done():
		return false, false
	case <-r.upgradeKick:
		return false, true
	case <-timerC:
		return true, false
	}
}

func sampleDirectRTT(ctx context.Context, cl *resume.Client) (time.Duration, bool) {
	sctx, cancel := context.WithTimeout(ctx, DirectDegradeSampleTimeout)
	defer cancel()
	return cl.SampleRTT(sctx)
}

func (r *runner) confirmDirectDegradation(ctx context.Context, cl *resume.Client) (info directDegradeInfo, confirmed, kicked bool) {
	confirmDelay := r.degradeConfirmDelay()
	if ok, kicked := r.waitConfirmDelay(ctx, confirmDelay); !ok {
		return directDegradeInfo{}, false, kicked
	}
	if r.currentTier() != pathDirect || !cl.Connected() {
		return directDegradeInfo{}, false, false
	}

	r.health.mu.Lock()
	initialLossSuspect := r.health.lossSuspect
	suspectRTT := r.health.suspectRTT
	r.health.mu.Unlock()

	checkOnce := func() (info directDegradeInfo, decided, confirmed bool) {
		rtt, ok := sampleDirectRTT(ctx, cl)
		if !ok {
			if ctx.Err() == nil && r.currentTier() == pathDirect && cl.Connected() {
				r.health.mu.Lock()
				r.clearSuspectLocked()
				r.health.mu.Unlock()
				return directDegradeInfo{
					rtt:          max(suspectRTT, DirectDegradeSampleTimeout),
					lossDegraded: true,
				}, true, true
			}
			return directDegradeInfo{}, true, false
		}

		activeConn := r.currentDirectPipe().activeConn()
		r.health.mu.Lock()
		defer r.health.mu.Unlock()
		r.syncDirectConnLocked(activeConn)
		if r.health.baseRTT <= 0 || rtt < r.health.baseRTT {
			r.health.baseRTT = rtt
		}
		r.health.lastRTT = rtt
		r.health.lastSampleAt = time.Now()
		baseRTT := r.health.baseRTT

		enough, lossBad, smoothed, latest := r.evalStatsWindowLocked(rtt)
		rttSuspect := isRTTSuspect(rtt, baseRTT) || isRTTSuspect(smoothed, baseRTT) || isRTTSuspect(latest, baseRTT)
		if rttSuspect || lossBad {
			effRTT := max(rtt, smoothed, latest)
			if lossBad && suspectRTT > effRTT {
				effRTT = suspectRTT
			}
			r.clearSuspectLocked()
			return directDegradeInfo{
				rtt:          effRTT,
				lossDegraded: lossBad || initialLossSuspect,
			}, true, true
		}
		if initialLossSuspect && !enough {
			return directDegradeInfo{}, false, false
		}
		r.clearSuspectLocked()
		return directDegradeInfo{}, true, false
	}

	info, decided, confirmed := checkOnce()
	if decided {
		return info, confirmed, false
	}

	// Loss was suspected, the first SampleRTT happened to succeed cleanly, and
	// fewer than DirectDegradeMinPackets arrived since the prior stats window.
	// Wait half a confirmation delay and re-check once so an unlost ping does
	// not mask sustained loss while a transient spike still clears quickly.
	if ok, kicked := r.waitConfirmDelay(ctx, confirmDelay/2); !ok {
		if !kicked {
			r.health.mu.Lock()
			r.clearSuspectLocked()
			r.health.mu.Unlock()
		}
		return directDegradeInfo{}, false, kicked
	}
	if r.currentTier() != pathDirect || !cl.Connected() {
		return directDegradeInfo{}, false, false
	}

	info, decided, confirmed = checkOnce()
	if decided {
		return info, confirmed, false
	}
	r.health.mu.Lock()
	r.clearSuspectLocked()
	r.health.mu.Unlock()
	return directDegradeInfo{}, false, false
}

// acceptDowngrade decides whether a candidate relay/peer-relay with end-to-end
// REATTACH RTT candRTT is materially better than the degraded direct link.
func acceptDowngrade(info directDegradeInfo, candRTT time.Duration) bool {
	if candRTT <= 0 || candRTT >= DirectDowngradeMaxCandRTT {
		return false
	}
	if info.lossDegraded {
		return candRTT <= info.rtt || (candRTT <= 150*time.Millisecond && candRTT <= info.rtt+50*time.Millisecond)
	}
	return info.rtt-candRTT >= DirectDowngradeMinGain && candRTT*DirectDowngradeRatioNum <= info.rtt*DirectDowngradeRatioDen
}

// acceptDirectRecoveryPolicy decides whether a direct candidate after a
// degradation downgrade is healthy enough to re-upgrade without oscillating.
func acceptDirectRecoveryPolicy(
	tier pathTier,
	kind string,
	reattachRTT, curRTT time.Duration,
	haveCur bool,
	degraded directDegradeInfo,
	hasLossDuringProbe bool,
) bool {
	if !acceptUpgradeForTier(tier, kind, reattachRTT, curRTT, haveCur) {
		return false
	}
	if reattachRTT <= 0 || reattachRTT >= DirectRecoverRTTCeiling {
		return false
	}
	if hasLossDuringProbe {
		return false
	}
	if degraded.rtt > 0 && (!degraded.lossDegraded || degraded.rtt >= DirectDegradeRTTThreshold) {
		if degraded.rtt-reattachRTT < DirectDowngradeMinGain && reattachRTT*DirectDowngradeRatioNum > degraded.rtt*DirectDowngradeRatioDen {
			return false
		}
	}
	return true
}

func (r *runner) acceptDirectRecovery(
	tier pathTier,
	kind string,
	reattachRTT, curRTT time.Duration,
	haveCur bool,
	degraded directDegradeInfo,
	qconn *quic.Conn,
	lostBefore uint64,
) bool {
	hasLoss := qconn != nil && qconn.ConnectionStats().PacketsLost > lostBefore
	return acceptDirectRecoveryPolicy(tier, kind, reattachRTT, curRTT, haveCur, degraded, hasLoss)
}

func (r *runner) handleDirectHealth(ctx context.Context, cl *resume.Client) directHealthResult {
	if r.degradeWake != nil {
		select {
		case <-r.degradeWake:
		default:
		}
	}
	activeConn := r.currentDirectPipe().activeConn()
	r.health.mu.Lock()
	r.syncDirectConnLocked(activeConn)
	r.pollStatsLocked()
	suspect := r.health.suspect
	r.health.mu.Unlock()
	if !suspect {
		return directHealthOK
	}
	info, confirmed, kicked := r.confirmDirectDegradation(ctx, cl)
	if kicked {
		return directHealthKicked
	}
	if !confirmed {
		return directHealthOK
	}
	if r.tryPortHop(ctx, cl, info) {
		return directHealthHopped
	}
	if r.probeDowngrade(ctx, cl, info) {
		return directHealthDowngraded
	}
	return directHealthConfirmedNoSwap
}

// tryPortHop attempts a make-before-break source-port hop on a confirmed soft
// degradation: it binds a fresh UDP socket (a new 5-tuple, escaping per-5-tuple
// carrier QoS) and probes the direct path on it, promoting the new path only
// when the hop yields a healthy direct RTT. Bounded to maxPortHops attempts per
// direct-path lifetime; when the hop fails or is unhealthy the caller proceeds
// to the existing relay downgrade unchanged.
func (r *runner) tryPortHop(ctx context.Context, cl *resume.Client, info directDegradeInfo) bool {
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() {
		return false
	}
	if r.portHops.Add(1) > maxPortHops {
		r.dbg("degrade: source-port hop budget exhausted (%d)", maxPortHops)
		return false
	}
	hopRTT, ok := r.tryActiveMigrateGate(ctx, func(probeRTT time.Duration) bool {
		return healthyHopRTT(probeRTT, info)
	})
	if !ok {
		r.dbg("degrade: source-port hop failed or unhealthy (probe=%s vs direct=%s loss=%v)", hopRTT, info.rtt, info.lossDegraded)
		return false
	}
	r.dbg("degrade: hopped direct to a fresh source port (probe=%s vs direct=%s loss=%v)", hopRTT, info.rtt, info.lossDegraded)
	return true
}

// healthyHopRTT reports whether a fresh-source-port hop's 1-RTT path probe is
// healthy enough to keep the session direct: a real, non-zero RTT below the
// direct-degrade threshold, and no worse than the degraded link it replaces.
func healthyHopRTT(probeRTT time.Duration, info directDegradeInfo) bool {
	if probeRTT <= 0 || probeRTT >= DirectDegradeRTTThreshold {
		return false
	}
	return info.rtt <= 0 || probeRTT <= info.rtt
}

func (r *runner) probeDowngrade(ctx context.Context, cl *resume.Client, info directDegradeInfo) bool {
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() {
		return false
	}
	if r.peerRelayEnabled() {
		if r.trySwapDowngrade(ctx, cl, r.probeDowngradePeerRelay(ctx), info) {
			return true
		}
	}
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() {
		return false
	}
	return r.trySwapDowngrade(ctx, cl, r.probeDowngradeRelay(ctx), info)
}

func (r *runner) trySwapDowngrade(ctx context.Context, cl *resume.Client, w *winner, info directDegradeInfo) bool {
	if w == nil {
		return false
	}
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() {
		_ = w.rw.Close()
		return false
	}
	candRTT, swapErr := cl.SwapTransportIf(ctx, newTransportConn(w.rw), func(rtt time.Duration) bool {
		return acceptDowngrade(info, rtt)
	})
	if swapErr != nil {
		r.dbg("downgrade: %s swap failed/rejected (cand=%s vs direct=%s): %v", w.kind, candRTT, info.rtt, swapErr)
		return false
	}
	w.rtt = candRTT
	r.markDirectDegraded(info)
	r.setPathTier(tierForKind(w.kind))
	r.clearActiveDirect()
	r.reportRoute(w)
	r.dbg("downgraded direct → %s (cand=%s vs direct=%s loss=%v)", w.kind, candRTT, info.rtt, info.lossDegraded)
	return true
}

func waitRaceWinner(ctx context.Context, ch <-chan *winner, timerC <-chan time.Time, waitDone <-chan struct{}) *winner {
	select {
	case w := <-ch:
		return w
	case <-waitDone:
	case <-timerC:
	case <-ctx.Done():
	}
	select {
	case w := <-ch:
		return w
	default:
		return nil
	}
}

func (r *runner) probeDowngradePeerRelay(ctx context.Context) *winner {
	r.raceMu.Lock()
	defer r.raceMu.Unlock()

	pctx, cancel := context.WithTimeout(ctx, r.upgradeWindow())
	defer cancel()

	run := r.newRace()
	cnt := newCounter()
	ch := make(chan *winner, 4)
	prCh := make(chan peerRelayResp, 1)
	go r.signalPeerRelay(pctx, prCh, r.callerCandidates(r.srflx, r.srflx6))

	offers, _, ok := r.resolvePeerRelay(pctx, prCh)
	var w *winner
	if ok {
		r.dialPeerRelays(pctx, offers, ch, cnt, run)
		cnt.relayStarted()
		// Give dialing the remaining upgradeWindow budget (pctx) rather than
		// capping to the cold-start peerRelayWindow, while still exiting early
		// via cnt.done if all offered candidates fail.
		w = waitRaceWinner(pctx, ch, nil, cnt.done)
	}
	run.abortLosers(w)
	return w
}

func (r *runner) probeDowngradeRelay(ctx context.Context) *winner {
	r.raceMu.Lock()
	defer r.raceMu.Unlock()

	timeout := r.upgradeWindow()
	if r.cfg.startRelayFn == nil && timeout < 3*time.Second {
		timeout = 3 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	run := r.newRace()
	cnt := newCounter()
	ch := make(chan *winner, 1)
	r.startRelay(rctx, ch, cnt, run)

	var cntDone <-chan struct{}
	if r.cfg.startRelayFn == nil {
		cntDone = cnt.done
	}

	w := waitRaceWinner(rctx, ch, nil, cntDone)
	run.abortLosers(w)
	return w
}
