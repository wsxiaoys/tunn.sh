package dial

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/link/pathscore"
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
	DirectDegradeRTTThreshold = pathscore.DegradeRTTThreshold
	// DirectDegradeHardRTT is the RTT above which any direct path is suspect
	// regardless of baseline.
	DirectDegradeHardRTT = pathscore.DegradeHardRTT
	// DirectDegradeLossRate is the QUIC packet loss ratio that marks direct
	// suspect when RTT is at least DirectDegradeLossMinRTT.
	DirectDegradeLossRate = pathscore.DegradeLossRate
	// DirectDegradeMinPackets is the minimum packet delta required before
	// evaluating a QUIC packet loss window.
	DirectDegradeMinPackets = pathscore.DegradeMinPackets
	// DirectDegradeLossMinRTT gates moderate-loss degradation so low-latency
	// links with minor reordering do not prematurely downgrade.
	DirectDegradeLossMinRTT = pathscore.DegradeLossMinRTT
	// DirectDegradeSevereLossRate marks direct suspect regardless of RTT.
	DirectDegradeSevereLossRate = pathscore.DegradeSevereLossRate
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
	healthGen    uint64
	roamEpoch    uint64
}

// directHealth tracks transient liveness/quality metrics for the current
// live direct transport. Protected by mu (strictly a leaf lock).
type directHealth struct {
	mu           sync.Mutex
	gen          uint64
	baseRTT      time.Duration
	lastRTT      time.Duration
	lastLossRate float64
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
	r.health.gen++
	r.health.baseRTT = 0
	r.health.lastRTT = 0
	r.health.lastLossRate = 0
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

func (r *runner) directHealthGen() uint64 {
	r.health.mu.Lock()
	gen := r.health.gen
	r.health.mu.Unlock()
	return gen
}

func (r *runner) directDegradeStale(gen, roamEpoch uint64) bool {
	return r.directHealthGen() != gen || r.pathCtrl.currentRoamEpoch() != roamEpoch
}

func (r *runner) markDirectDegraded(info directDegradeInfo) {
	r.pathCtrl.markDirectDegraded(info, r.clockNow())
}

func (r *runner) clearDirectDegraded() {
	r.pathCtrl.clearDirectDegraded()
}

func (r *runner) directDegradedState() (directDegradeInfo, bool) {
	return r.pathCtrl.directDegradedState()
}

func (r *runner) directDegradeHoldRemaining(hold time.Duration) time.Duration {
	return r.pathCtrl.directDegradeHoldRemaining(hold, r.clockNow())
}

func (r *runner) hedgeHoldForStreak(streak int) time.Duration {
	cooldown := r.upgradeCooldown()
	if streak == 2 {
		return cooldown
	}
	if len(r.cfg.UpgradeBackoff) == 0 && r.cfg.UpgradeCooldown > 0 && r.cfg.UpgradeCooldown < DefaultUpgradeCooldown {
		shift := min(streak-2, 2)
		return cooldown * time.Duration(1<<shift)
	}
	return r.upgradeBackoff(streak - 2)
}

func (r *runner) recordHedgeFallback(directSince time.Time) time.Duration {
	return r.pathCtrl.recordHedgeFallback(directSince, r.clockNow(), r.upgradeCooldown(), r.hedgeHoldForStreak)
}

func (r *runner) hedgeHoldRemaining() time.Duration {
	return r.pathCtrl.hedgeHoldRemaining(r.clockNow())
}

// directHoldRemaining returns the longest active hold suppressing an upgrade
// back to direct: the maximum of hedgeHoldRemaining and
// directDegradeHoldRemaining(cooldown).
func (r *runner) directHoldRemaining(cooldown time.Duration) time.Duration {
	return r.pathCtrl.directHoldRemaining(cooldown, r.clockNow())
}

func isRTTSuspect(rtt, baseRTT time.Duration) bool {
	return pathscore.IsRTTSuspect(rtt, baseRTT)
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
		h.lastLossRate = 0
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
		return pathscore.IsLossDegraded(float64(lost)/float64(sent), evalRTT)
	}
	if deltaSent < DirectDegradeMinPackets {
		combSent := h.prevWinSent + deltaSent
		if deltaLost > 0 && combSent >= DirectDegradeMinPackets && isLossBad(h.prevWinLost+deltaLost, combSent) {
			h.lastLossRate = float64(h.prevWinLost+deltaLost) / float64(combSent)
			h.prevSent = stats.PacketsSent
			h.prevLost = stats.PacketsLost
			h.prevWinSent = 0
			h.prevWinLost = 0
			return true, true, stats.SmoothedRTT, stats.LatestRTT
		}
		return false, false, stats.SmoothedRTT, stats.LatestRTT
	}
	rate := float64(deltaLost) / float64(deltaSent)
	lossBad = isLossBad(deltaLost, deltaSent)
	if h.prevWinSent > 0 && deltaLost > 0 {
		combRate := float64(h.prevWinLost+deltaLost) / float64(h.prevWinSent+deltaSent)
		if combRate > rate {
			rate = combRate
		}
		if !lossBad {
			lossBad = isLossBad(h.prevWinLost+deltaLost, h.prevWinSent+deltaSent)
		}
	}
	h.lastLossRate = rate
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
	r.health.lastLossRate = 0
	r.health.prevSent = stats.PacketsSent
	r.health.prevLost = stats.PacketsLost
	r.health.prevWinSent = 0
	r.health.prevWinLost = 0
	r.health.hasStats = true
}

func (r *runner) observeDirectRTT(rtt time.Duration) {
	if rtt <= 0 {
		return
	}
	kind := r.currentRouteKind()
	var tier pathTier
	if kind != "" {
		tier = tierForKind(kind)
	} else {
		tier = r.currentTier()
	}
	if tier != pathDirect && tier != pathPeerRelay {
		return
	}
	activeConn := r.currentHealthPipe().activeConn()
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

func (r *runner) confirmDirectDegradation(ctx context.Context, cl *resume.Client, gen, roamEpoch uint64) (info directDegradeInfo, confirmed, kicked bool) {
	return r.confirmPathDegradation(ctx, cl, pathDirect, gen, roamEpoch)
}

func (r *runner) confirmPathDegradation(ctx context.Context, cl *resume.Client, wantTier pathTier, gen, roamEpoch uint64) (info directDegradeInfo, confirmed, kicked bool) {
	confirmDelay := r.degradeConfirmDelay()
	if ok, kicked := r.waitConfirmDelay(ctx, confirmDelay); !ok {
		return directDegradeInfo{}, false, kicked
	}
	if r.currentTier() != wantTier || !cl.Connected() || r.directDegradeStale(gen, roamEpoch) {
		return directDegradeInfo{}, false, false
	}

	r.health.mu.Lock()
	if r.health.gen != gen {
		r.health.mu.Unlock()
		return directDegradeInfo{}, false, false
	}
	initialLossSuspect := r.health.lossSuspect
	suspectRTT := r.health.suspectRTT
	r.health.mu.Unlock()

	checkOnce := func() (info directDegradeInfo, decided, confirmed bool) {
		if r.directDegradeStale(gen, roamEpoch) {
			return directDegradeInfo{}, true, false
		}
		rtt, ok := sampleDirectRTT(ctx, cl)
		if r.directDegradeStale(gen, roamEpoch) {
			return directDegradeInfo{}, true, false
		}
		if !ok {
			if ctx.Err() == nil && r.currentTier() == wantTier && cl.Connected() {
				r.health.mu.Lock()
				if r.health.gen != gen {
					r.health.mu.Unlock()
					return directDegradeInfo{}, true, false
				}
				r.clearSuspectLocked()
				r.health.mu.Unlock()
				if r.directDegradeStale(gen, roamEpoch) {
					return directDegradeInfo{}, true, false
				}
				return directDegradeInfo{
					rtt:          max(suspectRTT, DirectDegradeSampleTimeout),
					lossDegraded: true,
					healthGen:    gen,
					roamEpoch:    roamEpoch,
				}, true, true
			}
			return directDegradeInfo{}, true, false
		}

		activeConn := r.currentHealthPipe().activeConn()
		r.health.mu.Lock()
		defer r.health.mu.Unlock()
		if r.health.gen != gen {
			return directDegradeInfo{}, true, false
		}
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
				healthGen:    gen,
				roamEpoch:    roamEpoch,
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
		if confirmed && r.directDegradeStale(gen, roamEpoch) {
			return directDegradeInfo{}, false, false
		}
		return info, confirmed, false
	}

	// Loss was suspected, the first SampleRTT happened to succeed cleanly, and
	// fewer than DirectDegradeMinPackets arrived since the prior stats window.
	// Wait half a confirmation delay and re-check once so an unlost ping does
	// not mask sustained loss while a transient spike still clears quickly.
	if ok, kicked := r.waitConfirmDelay(ctx, confirmDelay/2); !ok {
		if !kicked {
			r.health.mu.Lock()
			if r.health.gen == gen {
				r.clearSuspectLocked()
			}
			r.health.mu.Unlock()
		}
		return directDegradeInfo{}, false, kicked
	}
	if r.currentTier() != wantTier || !cl.Connected() || r.directDegradeStale(gen, roamEpoch) {
		return directDegradeInfo{}, false, false
	}

	info, decided, confirmed = checkOnce()
	if decided {
		if confirmed && r.directDegradeStale(gen, roamEpoch) {
			return directDegradeInfo{}, false, false
		}
		return info, confirmed, false
	}
	r.health.mu.Lock()
	if r.health.gen == gen {
		r.clearSuspectLocked()
	}
	r.health.mu.Unlock()
	return directDegradeInfo{}, false, false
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
	gen := r.health.gen
	r.health.mu.Unlock()
	if !suspect {
		return directHealthOK
	}
	roamEpoch := r.pathCtrl.currentRoamEpoch()
	info, confirmed, kicked := r.confirmDirectDegradation(ctx, cl, gen, roamEpoch)
	if kicked {
		return directHealthKicked
	}
	if !confirmed || r.directDegradeStale(gen, roamEpoch) {
		return directHealthOK
	}
	info.healthGen = gen
	info.roamEpoch = roamEpoch
	if r.tryPortHop(ctx, cl, info) {
		return directHealthHopped
	}
	if r.directDegradeStale(gen, roamEpoch) {
		return directHealthOK
	}
	if r.tryAltDirect(ctx, cl, info) {
		return directHealthHopped
	}
	if r.directDegradeStale(gen, roamEpoch) {
		return directHealthOK
	}
	if r.probeDowngrade(ctx, cl, info) {
		return directHealthDowngraded
	}
	if r.directDegradeStale(gen, roamEpoch) {
		return directHealthOK
	}
	return directHealthConfirmedNoSwap
}

func (r *runner) handlePeerRelayHealth(ctx context.Context, cl *resume.Client) directHealthResult {
	if r.degradeWake != nil {
		select {
		case <-r.degradeWake:
		default:
		}
	}
	activeConn := r.currentPeerRelayPipe().activeConn()
	r.health.mu.Lock()
	r.syncDirectConnLocked(activeConn)
	r.pollStatsLocked()
	suspect := r.health.suspect
	gen := r.health.gen
	r.health.mu.Unlock()
	if !suspect {
		return directHealthOK
	}
	roamEpoch := r.pathCtrl.currentRoamEpoch()
	info, confirmed, kicked := r.confirmPathDegradation(ctx, cl, pathPeerRelay, gen, roamEpoch)
	if kicked {
		return directHealthKicked
	}
	if !confirmed || r.directDegradeStale(gen, roamEpoch) {
		return directHealthOK
	}
	info.healthGen = gen
	info.roamEpoch = roamEpoch
	if r.probePeerRelayDegrade(ctx, cl, info) {
		return directHealthDowngraded
	}
	if r.directDegradeStale(gen, roamEpoch) {
		return directHealthOK
	}
	return directHealthConfirmedNoSwap
}

func (r *runner) probePeerRelayDegrade(ctx context.Context, cl *resume.Client, info directDegradeInfo) bool {
	if ctx.Err() != nil || r.currentTier() != pathPeerRelay || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return false
	}
	degradedRelay := r.pathCtrl.activePeerRelayName()
	acceptDirect := func(w *winner) bool {
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return false
		}
		if w.handshakeLost > 0 {
			return false
		}
		if tierForKind(w.kind) == pathDirect && r.directHoldRemaining(r.upgradeCooldown()) > 0 {
			return false
		}
		return r.pathCtrl.canDowngradeFromTo(pathPeerRelay, info, pathSnapshot{
			Tier: tierForKind(w.kind),
			Kind: w.kind,
			RTT:  w.rtt,
		}, r.minDwell(), r.clockNow())
	}
	if w, err := r.probeUpgradeOpts(ctx, true, acceptDirect); err == nil && w != nil {
		if r.trySwapPeerRelayDegrade(ctx, cl, w, info, degradedRelay) {
			return true
		}
	}
	if ctx.Err() != nil || r.currentTier() != pathPeerRelay || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return false
	}
	return r.trySwapPeerRelayDegrade(ctx, cl, r.probeDowngradeRelayForTierGuarded(ctx, pathPeerRelay, info.healthGen, info.roamEpoch, true), info, degradedRelay)
}

func (r *runner) trySwapPeerRelayDegrade(ctx context.Context, cl *resume.Client, w *winner, info directDegradeInfo, degradedRelay string) bool {
	if w == nil {
		return false
	}
	if ctx.Err() != nil || r.currentTier() != pathPeerRelay || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		_ = w.rw.Close()
		return false
	}
	candTier := tierForKind(w.kind)
	var (
		qconn      *quic.Conn
		lostBefore uint64
	)
	if candTier == pathDirect || candTier == pathPeerRelay {
		if qp, isQP := w.rw.(*quicPipe); isQP {
			qconn = qp.activeConn()
			if qconn != nil {
				lostBefore = qconn.ConnectionStats().PacketsLost
			}
		}
	}
	sctx, scleanup := r.beginUpgradeProbe(ctx)
	defer scleanup()
	if r.directDegradeStale(info.healthGen, info.roamEpoch) {
		_ = w.rw.Close()
		return false
	}
	var (
		measuredRTT time.Duration
		toPublish   *winner
	)
	candRTT, swapErr := cl.SwapTransportIf(sctx, newTransportConn(w.rw), func(rtt time.Duration) bool {
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return false
		}
		hasLoss := w.handshakeLost > 0 || (qconn != nil && qconn.ConnectionStats().PacketsLost > lostBefore)
		if !r.pathCtrl.canDowngradeFromTo(pathPeerRelay, info, pathSnapshot{
			Tier:    candTier,
			Kind:    w.kind,
			RTT:     rtt,
			LossDeg: hasLoss,
		}, r.minDwell(), r.clockNow()) {
			return false
		}
		measuredRTT = rtt
		return true
	}, func() {
		if measuredRTT > 0 {
			w.rtt = measuredRTT
		}
		toPublish = r.pathCtrl.commitPeerRelayDegrade(w, degradedRelay, info, r.clockNow())
		r.setActiveDirect(w)
	})
	if swapErr != nil {
		r.dbg("peer-relay degrade: %s swap failed/rejected (cand=%s vs peer-relay=%s): %v", w.kind, candRTT, info.rtt, swapErr)
		return false
	}
	r.emitRoute(toPublish)
	r.dbg("degraded peer-relay (%s) → %s (cand=%s vs peer-relay=%s loss=%v)", degradedRelay, w.kind, w.rtt, info.rtt, info.lossDegraded)
	return true
}

// tryPortHop attempts a make-before-break source-port hop on a confirmed soft
// degradation: it binds a fresh UDP socket (a new 5-tuple, escaping per-5-tuple
// carrier QoS) and probes the direct path on it, promoting the new path only
// when the hop yields a healthy direct RTT. Bounded to maxPortHops attempts per
// direct-path lifetime; when the hop fails or is unhealthy the caller proceeds
// to the existing relay downgrade unchanged.
func (r *runner) tryPortHop(ctx context.Context, cl *resume.Client, info directDegradeInfo) bool {
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return false
	}
	if r.portHops.Add(1) > maxPortHops {
		r.dbg("degrade: source-port hop budget exhausted (%d)", maxPortHops)
		return false
	}
	hopRTT, ok, contended := r.tryActiveMigrateGateEpoch(ctx, 0, true, func(probeRTT time.Duration) bool {
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return false
		}
		kind := r.currentRouteKind()
		if kind == "" {
			kind = "direct"
		}
		return shouldSwitch(
			pathSnapshot{Tier: pathDirect, Kind: kind, RTT: info.rtt, LossDeg: info.lossDegraded},
			pathSnapshot{Tier: pathDirect, Kind: kind, RTT: probeRTT},
			switchOpts{IgnoreDwell: true},
		)
	})
	if contended {
		r.portHops.Add(-1)
		return false
	}
	if !ok {
		r.dbg("degrade: source-port hop failed or unhealthy (probe=%s vs direct=%s loss=%v)", hopRTT, info.rtt, info.lossDegraded)
		return false
	}
	r.dbg("degrade: hopped direct to a fresh source port (probe=%s vs direct=%s loss=%v)", hopRTT, info.rtt, info.lossDegraded)
	return true
}

func filterSkipDirectAddr(cands []link.Candidate, skip netip.AddrPort) []link.Candidate {
	if !skip.IsValid() || len(cands) == 0 {
		return cands
	}
	skip = netip.AddrPortFrom(skip.Addr().Unmap(), skip.Port())
	out := make([]link.Candidate, 0, len(cands))
	for _, c := range cands {
		if ap, ok := candidateAddrPort(c); ok && ap == skip {
			continue
		}
		out = append(out, c)
	}
	return out
}

func buildSkipIPSet(ips []netip.Addr) map[netip.Addr]struct{} {
	var set map[netip.Addr]struct{}
	for _, ip := range ips {
		if !ip.IsValid() || ip.Zone() != "" {
			continue
		}
		if set == nil {
			set = make(map[netip.Addr]struct{}, len(ips))
		}
		set[ip.Unmap()] = struct{}{}
	}
	return set
}

func filterSkipDirectIPs(cands []link.Candidate, skip map[netip.Addr]struct{}) []link.Candidate {
	if len(skip) == 0 || len(cands) == 0 {
		return cands
	}
	out := make([]link.Candidate, 0, len(cands))
	for _, c := range cands {
		if ap, ok := candidateAddrPort(c); ok {
			if _, excluded := skip[ap.Addr().Unmap()]; excluded {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func (r *runner) currentDirectRemoteAddr() (netip.AddrPort, bool) {
	var remote net.Addr
	if r.directRemoteAddrFn != nil {
		remote = r.directRemoteAddrFn()
	} else if r.cfg.directRemoteAddrFn != nil {
		remote = r.cfg.directRemoteAddrFn()
	} else if qconn := r.currentDirectPipe().activeConn(); qconn != nil {
		remote = qconn.RemoteAddr()
	}
	if remote == nil {
		return netip.AddrPort{}, false
	}
	if ap, ok := udpAddrPort(remote); ok {
		return ap, true
	}
	if ap, err := netip.ParseAddrPort(remote.String()); err == nil {
		return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
	}
	return netip.AddrPort{}, false
}

// tryAltDirect probes alternate direct candidates (different remote IP:port
// from the currently degraded direct connection, e.g. IPv4 when IPv6 is
// degraded) before falling back to peer-relay or central relay downgrade.
func (r *runner) tryAltDirect(ctx context.Context, cl *resume.Client, info directDegradeInfo) bool {
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return false
	}
	skipAddr, ok := r.currentDirectRemoteAddr()
	if !ok {
		return false
	}
	curKind := r.currentRouteKind()
	if curKind == "" {
		curKind = "direct"
	}
	acceptDirect := func(w *winner) bool {
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return false
		}
		if w.handshakeLost > 0 {
			return false
		}
		return shouldSwitch(
			pathSnapshot{Tier: pathDirect, Kind: curKind, RTT: info.rtt, LossDeg: info.lossDegraded},
			pathSnapshot{Tier: pathDirect, Kind: w.kind, RTT: w.rtt},
			switchOpts{IgnoreDwell: true},
		)
	}
	w := r.probeAltDirectGuarded(ctx, info.healthGen, info.roamEpoch, skipAddr, acceptDirect)
	return r.trySwapAltDirect(ctx, cl, w, info, curKind)
}

func (r *runner) probeAltDirectGuarded(ctx context.Context, gen, roamEpoch uint64, skipAddr netip.AddrPort, acceptDirect func(*winner) bool) *winner {
	pctx, cleanup := r.beginUpgradeProbe(ctx)
	defer cleanup()
	if r.detachAt.Load() != 0 {
		return nil
	}
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	if pctx.Err() != nil || r.detachAt.Load() != 0 || r.currentTier() != pathDirect || r.directDegradeStale(gen, roamEpoch) {
		return nil
	}

	pr := r.newProbeRunner()
	if err := pr.initUDP(r.sessionCtx(ctx), &pr.waiter); err != nil {
		if r.dialFn == nil {
			return nil
		}
	}
	pr.token = newToken()
	defer pr.clearPendingPunch()

	var (
		p   peer
		err error
	)
	if r.cfg.learnPeer == nil && r.transport == nil {
		if len(r.lastPeer.cands) == 0 {
			pr.shutdownUDP()
			return nil
		}
		p = r.lastPeer
	} else {
		lctx, lcancel := context.WithTimeout(pctx, r.upgradeWindow())
		p, err = pr.learnNoEarly(lctx)
		lcancel()
		if pctx.Err() != nil || r.directDegradeStale(gen, roamEpoch) {
			pr.shutdownUDP()
			return nil
		}
		if err != nil {
			if len(r.lastPeer.cands) == 0 {
				pr.shutdownUDP()
				return nil
			}
			p = r.lastPeer
		} else {
			r.lastPeer = p
		}
	}

	if len(filterSkipDirectAddr(p.cands, skipAddr)) == 0 {
		pr.shutdownUDP()
		return nil
	}
	if p.hostPub != nil {
		pr.tlsx = pinTLSDirect(p.hostPub, pr.token, pr.directFlags())
	}
	rctx, cancel := context.WithTimeout(pctx, r.upgradeWindow())
	defer cancel()
	w, _, err := pr.runRace(rctx, p, raceOpts{
		allowRelay:     false,
		allowPeerRelay: false,
		acceptDirect:   acceptDirect,
		skipDirectAddr: skipAddr,
	})
	if err != nil || w == nil {
		pr.shutdownUDP()
		return nil
	}
	pr.attachOrCloseBundle(w)
	return w
}

func (r *runner) trySwapAltDirect(ctx context.Context, cl *resume.Client, w *winner, info directDegradeInfo, curKind string) bool {
	if w == nil {
		return false
	}
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		_ = w.rw.Close()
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
	sctx, scleanup := r.beginUpgradeProbe(ctx)
	defer scleanup()
	if r.directDegradeStale(info.healthGen, info.roamEpoch) {
		_ = w.rw.Close()
		return false
	}
	var (
		measuredRTT time.Duration
		toPublish   *winner
	)
	candRTT, swapErr := cl.SwapTransportIf(sctx, newTransportConn(w.rw), func(reattachRTT time.Duration) bool {
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return false
		}
		hasLoss := w.handshakeLost > 0 || (qconn != nil && qconn.ConnectionStats().PacketsLost > lostBefore)
		if !shouldSwitch(
			pathSnapshot{Tier: pathDirect, Kind: curKind, RTT: info.rtt, LossDeg: info.lossDegraded},
			pathSnapshot{Tier: pathDirect, Kind: w.kind, RTT: reattachRTT, LossDeg: hasLoss},
			switchOpts{IgnoreDwell: true},
		) {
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
		r.dbg("degrade: alt-direct %s swap failed/rejected (cand=%s vs direct=%s): %v", w.kind, candRTT, info.rtt, swapErr)
		return false
	}
	r.emitRoute(toPublish)
	r.dbg("degrade: switched direct → alt %s (cand=%s vs direct=%s loss=%v)", w.kind, w.rtt, info.rtt, info.lossDegraded)
	return true
}

func (r *runner) probeDowngrade(ctx context.Context, cl *resume.Client, info directDegradeInfo) bool {
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return false
	}
	if !r.cfg.DisablePeerRelay {
		if r.trySwapDowngrade(ctx, cl, r.probeDowngradePeerRelayGuarded(ctx, info.healthGen, info.roamEpoch, true), info) {
			return true
		}
	}
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return false
	}
	return r.trySwapDowngrade(ctx, cl, r.probeDowngradeRelayGuarded(ctx, info.healthGen, info.roamEpoch, true), info)
}

func (r *runner) trySwapDowngrade(ctx context.Context, cl *resume.Client, w *winner, info directDegradeInfo) bool {
	if w == nil {
		return false
	}
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		_ = w.rw.Close()
		return false
	}
	candTier := tierForKind(w.kind)
	var (
		qconn      *quic.Conn
		lostBefore uint64
	)
	if candTier == pathPeerRelay {
		if qp, isQP := w.rw.(*quicPipe); isQP {
			qconn = qp.activeConn()
			if qconn != nil {
				lostBefore = qconn.ConnectionStats().PacketsLost
			}
		}
	}
	sctx, scleanup := r.beginUpgradeProbe(ctx)
	defer scleanup()
	if r.directDegradeStale(info.healthGen, info.roamEpoch) {
		_ = w.rw.Close()
		return false
	}
	var (
		measuredRTT time.Duration
		toPublish   *winner
	)
	candRTT, swapErr := cl.SwapTransportIf(sctx, newTransportConn(w.rw), func(rtt time.Duration) bool {
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return false
		}
		hasLoss := w.handshakeLost > 0 || (qconn != nil && qconn.ConnectionStats().PacketsLost > lostBefore)
		if !r.pathCtrl.canDowngradeTo(info, pathSnapshot{
			Tier:    candTier,
			Kind:    w.kind,
			RTT:     rtt,
			LossDeg: hasLoss,
		}, r.minDwell(), r.clockNow()) {
			return false
		}
		measuredRTT = rtt
		return true
	}, func() {
		if measuredRTT > 0 {
			w.rtt = measuredRTT
		}
		toPublish = r.pathCtrl.commitDowngrade(w, info, r.clockNow())
		r.setActiveDirect(w)
	})
	if swapErr != nil {
		r.dbg("downgrade: %s swap failed/rejected (cand=%s vs direct=%s): %v", w.kind, candRTT, info.rtt, swapErr)
		return false
	}
	r.emitRoute(toPublish)
	r.dbg("downgraded direct → %s (cand=%s vs direct=%s loss=%v)", w.kind, w.rtt, info.rtt, info.lossDegraded)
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
	return r.probeDowngradePeerRelayGuarded(ctx, 0, 0, false)
}

func (r *runner) probeDowngradePeerRelayGuarded(ctx context.Context, gen, roamEpoch uint64, checkStale bool) *winner {
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	if checkStale && (r.currentTier() != pathDirect || r.directDegradeStale(gen, roamEpoch)) {
		return nil
	}

	pr := r.newProbeRunner()
	if err := pr.initUDP(r.sessionCtx(ctx), &pr.waiter); err != nil {
		if r.dialFn == nil {
			return nil
		}
	}

	pctx, cancel := context.WithTimeout(ctx, r.upgradeWindow())
	defer cancel()

	run := pr.newRace()
	run.allowRelay = true
	run.skipPeerRelays = r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), r.clockNow())
	cnt := newCounter()
	ch := make(chan *winner, 4)
	prCh := make(chan peerRelayResp, 1)
	go pr.signalPeerRelay(pctx, prCh, pr.callerCandidates(pr.srflx, pr.srflx6), run.excludedPeerRelays())

	offers, _, ok := pr.resolvePeerRelay(pctx, prCh, nil, run)
	var w *winner
	if ok {
		pr.dialPeerRelays(pctx, offers, ch, cnt, run)
		cnt.relayStarted()
		// Give dialing the remaining upgradeWindow budget (pctx) rather than
		// capping to the cold-start peerRelayWindow, while still exiting early
		// via cnt.done if all offered candidates fail.
		w = waitRaceWinner(pctx, ch, nil, cnt.done)
	}
	run.abortLosers(w)
	if w == nil {
		pr.shutdownUDP()
		return nil
	}
	pr.attachOrCloseBundle(w)
	return w
}

func (r *runner) probeDowngradeRelay(ctx context.Context) *winner {
	return r.probeDowngradeRelayGuarded(ctx, 0, 0, false)
}

func (r *runner) probeDowngradeRelayGuarded(ctx context.Context, gen, roamEpoch uint64, checkStale bool) *winner {
	return r.probeDowngradeRelayForTierGuarded(ctx, pathDirect, gen, roamEpoch, checkStale)
}

func (r *runner) probeDowngradeRelayForTierGuarded(ctx context.Context, wantTier pathTier, gen, roamEpoch uint64, checkStale bool) *winner {
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	if checkStale && (r.currentTier() != wantTier || r.directDegradeStale(gen, roamEpoch)) {
		return nil
	}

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
