package dial

import (
	"context"
	"errors"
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

const (
	// degradePortHopTimeout caps the source-port hop probe during active
	// direct degradation when ActiveMigrateTimeout is not explicitly overridden.
	degradePortHopTimeout = 1500 * time.Millisecond
	// degradeAltDirectHeadStart bounds how long alt-direct probing runs before
	// peer-relay / central-relay degradation fallback starts concurrently.
	degradeAltDirectHeadStart = 700 * time.Millisecond
	// degradePeerRelayHeadStart bounds how long peer-relay downgrade probing
	// runs before the central-relay fallback starts concurrently.
	degradePeerRelayHeadStart = 500 * time.Millisecond
)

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
	tr           *pathscore.DegradeTracker
}

func (h *directHealth) trackerLocked() *pathscore.DegradeTracker {
	if h.tr == nil {
		h.tr = pathscore.NewDegradeTracker(pathscore.DegradeConfig{
			MinPackets:          DirectDegradeMinPackets,
			LazyAnchor:          true,
			CarryPrevWindowLoss: true,
		})
	}
	return h.tr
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
	var baseline time.Duration
	if !rttPending && initialRTT > 0 {
		baseline = initialRTT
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
	tr := r.health.trackerLocked()
	if hasStats {
		tr.Anchor(connStatsFromQUIC(stats), baseline)
	} else {
		tr.Reset()
	}
	if baseline > 0 {
		tr.ObserveBaselineRTT(baseline)
		r.health.baseRTT = tr.BaselineRTT()
		r.health.lastRTT = baseline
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
	if r.health.tr != nil {
		r.health.tr.ResetSuspect()
	}
}

func (r *runner) recordDirectRTTLocked(rtt time.Duration) {
	tr := r.health.trackerLocked()
	tr.ObserveBaselineRTT(rtt)
	r.health.baseRTT = tr.BaselineRTT()
	r.health.lastRTT = rtt
	r.health.lastSampleAt = r.clockNow()
}

// sampleConnStatsLocked delegates QUIC stats window, 2-window delayed-loss
// carry, RTT baseline, and silent-blackhole evaluation to
// pathscore.DegradeTracker. r.health.mu must be held.
func (r *runner) sampleConnStatsLocked(stats pathscore.ConnStats, probeRTT time.Duration) pathscore.DegradeEval {
	h := &r.health
	tr := h.trackerLocked()
	if probeRTT > stats.LatestRTT {
		stats.LatestRTT = probeRTT
	}
	ev := tr.Sample(stats)
	h.baseRTT = tr.BaselineRTT()
	h.lastLossRate = ev.LossRate
	return ev
}

func (r *runner) pollStatsLocked() {
	r.pollStatsWithRTTLocked(0)
}

func (r *runner) pollStatsWithRTTLocked(probeRTT time.Duration) {
	h := &r.health
	if h.qconn == nil {
		return
	}
	r.pollConnStatsLocked(connStatsFromQUIC(h.qconn.ConnectionStats()), probeRTT)
}

func (r *runner) pollConnStatsLocked(stats pathscore.ConnStats, probeRTT time.Duration) {
	h := &r.health
	ev := r.sampleConnStatsLocked(stats, probeRTT)
	curRTT := max(h.lastRTT, stats.SmoothedRTT, stats.LatestRTT)
	lossBad := ev.Evaluated && ev.LossDegraded
	rttBad := isRTTSuspect(stats.SmoothedRTT, h.baseRTT) || isRTTSuspect(stats.LatestRTT, h.baseRTT)
	if lossBad || rttBad {
		h.suspect = true
		if lossBad {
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
	tr := r.health.trackerLocked()
	tr.Anchor(connStatsFromQUIC(stats), tr.BaselineRTT())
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
	r.recordDirectRTTLocked(rtt)
	if isRTTSuspect(rtt, r.health.baseRTT) {
		r.health.suspect = true
		if rtt > r.health.suspectRTT {
			r.health.suspectRTT = rtt
		}
	}
	r.pollStatsWithRTTLocked(rtt)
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
		r.recordDirectRTTLocked(rtt)

		var (
			ev      pathscore.DegradeEval
			stats   quic.ConnectionStats
			hasConn bool
		)
		if r.health.qconn != nil {
			stats = r.health.qconn.ConnectionStats()
			hasConn = true
			ev = r.sampleConnStatsLocked(connStatsFromQUIC(stats), rtt)
		}
		baseRTT := r.health.baseRTT
		enough := hasConn && ev.Evaluated
		lossBad := enough && ev.LossDegraded
		rttSuspect := isRTTSuspect(rtt, baseRTT) || isRTTSuspect(stats.SmoothedRTT, baseRTT) || isRTTSuspect(stats.LatestRTT, baseRTT)
		if rttSuspect || lossBad {
			effRTT := max(rtt, stats.SmoothedRTT, stats.LatestRTT)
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
	return r.handlePathHealth(ctx, cl, pathDirect)
}

func (r *runner) handlePeerRelayHealth(ctx context.Context, cl *resume.Client) directHealthResult {
	return r.handlePathHealth(ctx, cl, pathPeerRelay)
}

func (r *runner) handlePathHealth(ctx context.Context, cl *resume.Client, tier pathTier) directHealthResult {
	if r.degradeWake != nil {
		select {
		case <-r.degradeWake:
		default:
		}
	}
	var pipe *quicPipe
	if tier == pathPeerRelay {
		pipe = r.currentPeerRelayPipe()
	} else {
		pipe = r.currentDirectPipe()
	}
	activeConn := pipe.activeConn()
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
	info, confirmed, kicked := r.confirmPathDegradation(ctx, cl, tier, gen, roamEpoch)
	if kicked {
		return directHealthKicked
	}
	if !confirmed || r.directDegradeStale(gen, roamEpoch) {
		return directHealthOK
	}
	info.healthGen = gen
	info.roamEpoch = roamEpoch
	if tier == pathPeerRelay {
		if r.probePeerRelayDegrade(ctx, cl, info) {
			return directHealthDowngraded
		}
	} else {
		if r.tryPortHop(ctx, cl, info) {
			return directHealthHopped
		}
		if r.directDegradeStale(gen, roamEpoch) {
			return directHealthOK
		}
		if res := r.recoverDirectDegrade(ctx, cl, info); res != directHealthConfirmedNoSwap {
			return res
		}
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
		if w.isHandshakeLossy() {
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
	w, fromRelay := r.probePeerRelayDegradeConcurrent(ctx, info, acceptDirect)
	if w == nil {
		return false
	}
	if r.trySwapPeerRelayDegrade(ctx, cl, w, info, degradedRelay) {
		return true
	}
	if fromRelay {
		return false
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
		w.close()
		return false
	}
	candTier := tierForKind(w.kind)
	var dwellRejected bool
	candRTT, swapErr := r.swapCandidate(ctx, cl, w, swapCandidateOpts{
		checkLoss: candTier == pathDirect || candTier == pathPeerRelay,
		stale:     func() bool { return r.directDegradeStale(info.healthGen, info.roamEpoch) },
		accept: func(rtt time.Duration, loss swapLossInfo) bool {
			accepted, byDwell := r.pathCtrl.canDowngradeFromToDetailed(pathPeerRelay, info, pathSnapshot{
				Tier:    candTier,
				Kind:    w.kind,
				RTT:     rtt,
				LossDeg: loss.hasLoss,
			}, r.minDwell(), r.clockNow())
			dwellRejected = byDwell
			return accepted
		},
		commit: func(w *winner) *winner {
			return r.pathCtrl.commitPeerRelayDegrade(w, degradedRelay, info, r.clockNow())
		},
	})
	if swapErr != nil {
		if !errors.Is(swapErr, errSwapStale) {
			if errors.Is(swapErr, resume.ErrSwapRejected) && candTier == pathPeerRelay && w.relayName != "" && !dwellRejected {
				r.pathCtrl.markPeerRelayRejected(w.relayName, r.rejectedPeerRelayCooldown(), r.clockNow())
			}
			r.dbg("peer-relay degrade: %s swap failed/rejected (cand=%s vs peer-relay=%s): %v", w.kind, candRTT, info.rtt, swapErr)
		}
		return false
	}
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
	hopCtx := ctx
	var hopCancel context.CancelFunc
	if r.cfg.ActiveMigrateTimeout <= 0 {
		hopCtx, hopCancel = context.WithTimeout(ctx, degradePortHopTimeout)
		defer hopCancel()
	}
	hopRTT, ok, contended := r.tryActiveMigrateGateEpoch(hopCtx, 0, true, func(probeRTT time.Duration) bool {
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
		if w.isHandshakeLossy() {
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
	w, _ := r.runIsolatedProbe(ctx, isolatedProbeOpts{
		stillValid: func() bool {
			return r.currentTier() == pathDirect && !r.directDegradeStale(gen, roamEpoch)
		},
		allowDialFnOnUDPErr:             true,
		allowCachedPeerWithoutTransport: true,
		filterPeer: func(p peer) bool {
			return len(filterSkipDirectAddr(p.cands, skipAddr)) > 0
		},
		buildRaceOpts: func() raceOpts {
			return raceOpts{
				allowRelay:     false,
				allowPeerRelay: false,
				acceptDirect:   acceptDirect,
				skipDirectAddr: skipAddr,
			}
		},
	})
	return w
}

func (r *runner) trySwapAltDirect(ctx context.Context, cl *resume.Client, w *winner, info directDegradeInfo, curKind string) bool {
	if w == nil {
		return false
	}
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		w.close()
		return false
	}
	candRTT, swapErr := r.swapCandidate(ctx, cl, w, swapCandidateOpts{
		checkLoss: true,
		stale:     func() bool { return r.directDegradeStale(info.healthGen, info.roamEpoch) },
		accept: func(reattachRTT time.Duration, loss swapLossInfo) bool {
			return shouldSwitch(
				pathSnapshot{Tier: pathDirect, Kind: curKind, RTT: info.rtt, LossDeg: info.lossDegraded},
				pathSnapshot{Tier: pathDirect, Kind: w.kind, RTT: reattachRTT, LossDeg: loss.hasLoss},
				switchOpts{IgnoreDwell: true},
			)
		},
	})
	if swapErr != nil {
		if !errors.Is(swapErr, errSwapStale) {
			r.dbg("degrade: alt-direct %s swap failed/rejected (cand=%s vs direct=%s): %v", w.kind, candRTT, info.rtt, swapErr)
		}
		return false
	}
	r.dbg("degrade: switched direct → alt %s (cand=%s vs direct=%s loss=%v)", w.kind, w.rtt, info.rtt, info.lossDegraded)
	return true
}

type degradeStageKind uint8

const (
	degradeStageNone degradeStageKind = iota
	degradeStageAltDirect
	degradeStagePeerRelay
	degradeStageRelay
)

type degradeCandidate struct {
	stage degradeStageKind
	w     *winner
}

// recoverDirectDegrade coordinates alt-direct, peer-relay, and central-relay
// recovery after a confirmed direct degradation (and after tryPortHop) with
// bounded stage head starts and concurrent overlap so fast alt-direct /
// peer-relay paths retain priority without stacking 6-15+s of serial timeouts.
func (r *runner) recoverDirectDegrade(ctx context.Context, cl *resume.Client, info directDegradeInfo) directHealthResult {
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return directHealthConfirmedNoSwap
	}
	curKind := r.currentRouteKind()
	if curKind == "" {
		curKind = "direct"
	}
	skipAddr, hasSkip := r.currentDirectRemoteAddr()
	cand := r.probeDirectDegradeConcurrent(ctx, info, curKind, skipAddr, hasSkip)
	if r.directDegradeStale(info.healthGen, info.roamEpoch) {
		cand.w.close()
		return directHealthOK
	}
	switch cand.stage {
	case degradeStageAltDirect:
		if r.trySwapAltDirect(ctx, cl, cand.w, info, curKind) {
			return directHealthHopped
		}
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return directHealthOK
		}
		if r.probeDowngrade(ctx, cl, info) {
			return directHealthDowngraded
		}
	case degradeStagePeerRelay:
		if r.trySwapDowngrade(ctx, cl, cand.w, info) {
			return directHealthDowngraded
		}
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return directHealthOK
		}
		if r.trySwapDowngrade(ctx, cl, r.probeDowngradeRelayGuarded(ctx, info.healthGen, info.roamEpoch, true), info) {
			return directHealthDowngraded
		}
	case degradeStageRelay:
		if r.trySwapDowngrade(ctx, cl, cand.w, info) {
			return directHealthDowngraded
		}
	}
	if r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return directHealthOK
	}
	return directHealthConfirmedNoSwap
}

func (r *runner) degradeHeadStart(base, budget time.Duration) time.Duration {
	if budget <= 0 {
		budget = r.upgradeWindow()
	}
	capHeadStart := budget / 3
	if capHeadStart > 0 && capHeadStart < base {
		return capHeadStart
	}
	return base
}

func (r *runner) runAltDirectProbeUnlocked(sessCtx, rctx context.Context, info directDegradeInfo, curKind string, skipAddr netip.AddrPort) *winner {
	pr := r.newProbeRunner()
	if err := pr.initUDP(r.sessionCtx(sessCtx), &pr.waiter); err != nil {
		if r.dialFn == nil {
			return nil
		}
	}
	pr.token = newToken()
	defer pr.clearPendingPunch()
	var p peer
	usedCachedPeer := false
	if r.cfg.learnPeer == nil && r.transport == nil {
		if len(r.lastPeer.cands) == 0 {
			pr.shutdownUDP()
			return nil
		}
		p = r.lastPeer
		usedCachedPeer = true
	} else {
		lctx, lcancel := context.WithTimeout(rctx, r.upgradeWindow())
		var err error
		p, err = pr.learnNoEarly(lctx)
		lcancel()
		if rctx.Err() != nil || r.currentTier() != pathDirect || r.directDegradeStale(info.healthGen, info.roamEpoch) {
			pr.shutdownUDP()
			return nil
		}
		if err != nil {
			if len(r.lastPeer.cands) == 0 {
				pr.shutdownUDP()
				return nil
			}
			p = r.lastPeer
			usedCachedPeer = true
		} else {
			r.lastPeer = p
		}
	}
	if len(filterSkipDirectAddr(p.cands, skipAddr)) == 0 {
		pr.shutdownUDP()
		return nil
	}
	if p.hostPub != nil {
		if usedCachedPeer {
			pr.configureCachedPeerTLS(p)
		} else {
			if p.token != "" {
				pr.token = p.token
			}
			pr.tlsx = pinTLSDirect(p.hostPub, pr.token, pr.directFlags())
		}
	}
	acceptDirect := func(w *winner) bool {
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return false
		}
		if w.isHandshakeLossy() {
			return false
		}
		return shouldSwitch(
			pathSnapshot{Tier: pathDirect, Kind: curKind, RTT: info.rtt, LossDeg: info.lossDegraded},
			pathSnapshot{Tier: pathDirect, Kind: w.kind, RTT: w.rtt},
			switchOpts{IgnoreDwell: true},
		)
	}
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

func (r *runner) runPeerRelayDowngradeUnlocked(sessCtx, rctx context.Context, info directDegradeInfo) *winner {
	pr := r.newProbeRunner()
	if err := pr.initUDP(r.sessionCtx(sessCtx), &pr.waiter); err != nil {
		if r.dialFn == nil {
			return nil
		}
	}
	run := pr.newRace()
	run.skipPeerRelays = r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), r.clockNow())
	run.allowBlindPeerRelaySRFLX = true
	run.acceptDirect = func(w *winner) bool {
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return false
		}
		return r.pathCtrl.canDowngradeTo(info, pathSnapshot{
			Tier:    tierForKind(w.kind),
			Kind:    w.kind,
			RTT:     w.rtt,
			LossDeg: w.isHandshakeLossy(),
		}, r.minDwell(), r.clockNow())
	}
	run.onPeerRelayRejected = func(name string) {
		if r.directDegradeStale(info.healthGen, info.roamEpoch) {
			return
		}
		if !info.lossDegraded && info.rtt < DirectDegradeHardRTT && r.pathCtrl.dwellRemaining(r.minDwell(), r.clockNow()) > 0 {
			return
		}
		r.pathCtrl.markPeerRelayRejected(name, r.rejectedPeerRelayCooldown(), r.clockNow())
	}
	cnt := newCounter()
	ch := make(chan *winner, 4)
	prStream := pr.startPeerRelayStream(rctx, pr.callerCandidates(pr.srflx, pr.srflx6), run.excludedPeerRelays())
	cnt.launch()
	go func() {
		defer cnt.finish()
		pr.peerRelayStage(rctx, prStream, nil, 0, false, ch, cnt, run)
	}()
	cnt.relayStarted()
	w := waitRaceWinner(rctx, ch, nil, cnt.done)
	run.abortLosers(w)
	if w == nil {
		pr.shutdownUDP()
		return nil
	}
	pr.attachOrCloseBundle(w)
	return w
}

func (r *runner) runCentralRelayDowngradeUnlocked(rctx context.Context) *winner {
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

// probeDirectDegradeConcurrent runs alt-direct, peer-relay, and central-relay
// probes under a single raceMu acquisition with bounded per-stage head starts
// so fast higher-tier candidates preempt lower tiers while stalled stages
// overlap concurrently instead of stacking serially.
func (r *runner) probeDirectDegradeConcurrent(ctx context.Context, info directDegradeInfo, curKind string, skipAddr netip.AddrPort, hasSkip bool) degradeCandidate {
	pctx, cleanup := r.beginUpgradeProbe(ctx)
	defer cleanup()
	if r.detachAt.Load() != 0 || r.currentTier() != pathDirect || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return degradeCandidate{}
	}
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	if pctx.Err() != nil || r.detachAt.Load() != 0 || r.currentTier() != pathDirect || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return degradeCandidate{}
	}

	budget := r.upgradeWindow()
	if r.cfg.startRelayFn == nil && budget < 3*time.Second {
		budget = 3 * time.Second
	}
	rctx, rcancel := context.WithTimeout(pctx, budget)
	defer rcancel()

	winCh := make(chan degradeCandidate, 3)
	var wg sync.WaitGroup
	launch := func(stage degradeStageKind, fn func() *winner) <-chan struct{} {
		done := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(done)
			if w := fn(); w != nil {
				winCh <- degradeCandidate{stage: stage, w: w}
			}
		}()
		return done
	}
	drainWinners := func(keep *winner) {
		rcancel()
		wg.Wait()
		for {
			select {
			case c := <-winCh:
				if c.w != nil && c.w != keep {
					c.w.close()
				}
			default:
				return
			}
		}
	}

	var (
		altDone   <-chan struct{}
		prDone    <-chan struct{}
		relayDone <-chan struct{}
	)
	if hasSkip {
		altDone = launch(degradeStageAltDirect, func() *winner {
			return r.runAltDirectProbeUnlocked(ctx, rctx, info, curKind, skipAddr)
		})
		headStart := r.degradeHeadStart(degradeAltDirectHeadStart, budget)
		t := time.NewTimer(headStart)
		select {
		case c := <-winCh:
			t.Stop()
			drainWinners(c.w)
			return c
		case <-altDone:
			t.Stop()
			select {
			case c := <-winCh:
				drainWinners(c.w)
				return c
			default:
			}
		case <-t.C:
		case <-rctx.Done():
			t.Stop()
			drainWinners(nil)
			return degradeCandidate{}
		}
	}

	if !r.cfg.DisablePeerRelay {
		prDone = launch(degradeStagePeerRelay, func() *winner {
			return r.runPeerRelayDowngradeUnlocked(ctx, rctx, info)
		})
		headStart := r.degradeHeadStart(degradePeerRelayHeadStart, budget)
		t := time.NewTimer(headStart)
		select {
		case c := <-winCh:
			t.Stop()
			drainWinners(c.w)
			return c
		case <-prDone:
			t.Stop()
			select {
			case c := <-winCh:
				drainWinners(c.w)
				return c
			default:
			}
		case <-t.C:
		case <-rctx.Done():
			t.Stop()
			drainWinners(nil)
			return degradeCandidate{}
		}
	}

	relayDone = launch(degradeStageRelay, func() *winner {
		return r.runCentralRelayDowngradeUnlocked(rctx)
	})

	allDone := make(chan struct{})
	go func() {
		if altDone != nil {
			<-altDone
		}
		if prDone != nil {
			<-prDone
		}
		if relayDone != nil {
			<-relayDone
		}
		close(allDone)
	}()

	select {
	case c := <-winCh:
		drainWinners(c.w)
		return c
	case <-allDone:
		select {
		case c := <-winCh:
			drainWinners(c.w)
			return c
		default:
			drainWinners(nil)
			return degradeCandidate{}
		}
	case <-rctx.Done():
		drainWinners(nil)
		return degradeCandidate{}
	}
}

// probePeerRelayDegradeConcurrent races direct + alternate peer-relay (with a
// bounded head start) against the central relay when riding a degraded peer
// relay, avoiding serial UpgradeWindow stacking.
func (r *runner) probePeerRelayDegradeConcurrent(ctx context.Context, info directDegradeInfo, acceptDirect func(*winner) bool) (*winner, bool) {
	pctx, cleanup := r.beginUpgradeProbe(ctx)
	defer cleanup()
	if r.detachAt.Load() != 0 || r.currentTier() != pathPeerRelay || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return nil, false
	}
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	if pctx.Err() != nil || r.detachAt.Load() != 0 || r.currentTier() != pathPeerRelay || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return nil, false
	}

	budget := r.upgradeWindow()
	if r.cfg.startRelayFn == nil && budget < 3*time.Second {
		budget = 3 * time.Second
	}
	rctx, rcancel := context.WithTimeout(pctx, budget)
	defer rcancel()

	winCh := make(chan degradeCandidate, 2)
	var wg sync.WaitGroup
	launch := func(stage degradeStageKind, fn func() *winner) <-chan struct{} {
		done := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(done)
			if w := fn(); w != nil {
				winCh <- degradeCandidate{stage: stage, w: w}
			}
		}()
		return done
	}
	drainWinners := func(keep *winner) {
		rcancel()
		wg.Wait()
		for {
			select {
			case c := <-winCh:
				if c.w != nil && c.w != keep {
					c.w.close()
				}
			default:
				return
			}
		}
	}

	upgDone := launch(degradeStageAltDirect, func() *winner {
		pr := r.newProbeRunner()
		if err := pr.initUDP(r.sessionCtx(ctx), &pr.waiter); err != nil {
			return nil
		}
		pr.token = newToken()
		defer pr.clearPendingPunch()
		lctx, lcancel := context.WithTimeout(rctx, r.upgradeWindow())
		p, err := pr.learnNoEarly(lctx)
		lcancel()
		if rctx.Err() != nil || r.currentTier() != pathPeerRelay || r.directDegradeStale(info.healthGen, info.roamEpoch) {
			pr.shutdownUDP()
			return nil
		}
		usedCachedPeer := false
		if err != nil {
			if len(r.lastPeer.cands) == 0 {
				pr.shutdownUDP()
				return nil
			}
			p = r.lastPeer
			usedCachedPeer = true
		} else {
			r.lastPeer = p
		}
		if p.hostPub != nil {
			if usedCachedPeer {
				pr.configureCachedPeerTLS(p)
			} else {
				if p.token != "" {
					pr.token = p.token
				}
				pr.tlsx = pinTLSDirect(p.hostPub, pr.token, pr.directFlags())
			}
		}
		w, _, rerr := pr.runRace(rctx, p, raceOpts{
			allowRelay:     false,
			allowPeerRelay: true,
			eagerPeerRelay: false,
			acceptDirect:   acceptDirect,
			onPeerRelayRejected: func(name string) {
				if r.directDegradeStale(info.healthGen, info.roamEpoch) {
					return
				}
				if !info.lossDegraded && info.rtt < DirectDegradeHardRTT && r.pathCtrl.dwellRemaining(r.minDwell(), r.clockNow()) > 0 {
					return
				}
				r.pathCtrl.markPeerRelayRejected(name, r.rejectedPeerRelayCooldown(), r.clockNow())
			},
			skipPeerRelays: r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), r.clockNow()),
		})
		if rerr != nil || w == nil {
			pr.shutdownUDP()
			return nil
		}
		pr.attachOrCloseBundle(w)
		return w
	})

	headStart := r.degradeHeadStart(degradeAltDirectHeadStart, budget)
	t := time.NewTimer(headStart)
	select {
	case c := <-winCh:
		t.Stop()
		drainWinners(c.w)
		return c.w, false
	case <-upgDone:
		t.Stop()
		select {
		case c := <-winCh:
			drainWinners(c.w)
			return c.w, false
		default:
		}
	case <-t.C:
	case <-rctx.Done():
		t.Stop()
		drainWinners(nil)
		return nil, false
	}

	relayDone := launch(degradeStageRelay, func() *winner {
		return r.runCentralRelayDowngradeUnlocked(rctx)
	})
	allDone := make(chan struct{})
	go func() {
		<-upgDone
		<-relayDone
		close(allDone)
	}()

	select {
	case c := <-winCh:
		drainWinners(c.w)
		return c.w, c.stage == degradeStageRelay
	case <-allDone:
		select {
		case c := <-winCh:
			drainWinners(c.w)
			return c.w, c.stage == degradeStageRelay
		default:
			drainWinners(nil)
			return nil, false
		}
	case <-rctx.Done():
		drainWinners(nil)
		return nil, false
	}
}

func (r *runner) probeDowngrade(ctx context.Context, cl *resume.Client, info directDegradeInfo) bool {
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return false
	}
	cand := r.probeDirectDegradeConcurrent(ctx, info, "", netip.AddrPort{}, false)
	if r.directDegradeStale(info.healthGen, info.roamEpoch) {
		cand.w.close()
		return false
	}
	if cand.w != nil && r.trySwapDowngrade(ctx, cl, cand.w, info) {
		return true
	}
	if cand.stage == degradeStagePeerRelay && ctx.Err() == nil && r.currentTier() == pathDirect && cl.Connected() && !r.directDegradeStale(info.healthGen, info.roamEpoch) {
		return r.trySwapDowngrade(ctx, cl, r.probeDowngradeRelayGuarded(ctx, info.healthGen, info.roamEpoch, true), info)
	}
	return false
}

func (r *runner) trySwapDowngrade(ctx context.Context, cl *resume.Client, w *winner, info directDegradeInfo) bool {
	if w == nil {
		return false
	}
	if ctx.Err() != nil || r.currentTier() != pathDirect || !cl.Connected() || r.directDegradeStale(info.healthGen, info.roamEpoch) {
		w.close()
		return false
	}
	candTier := tierForKind(w.kind)
	var dwellRejected bool
	candRTT, swapErr := r.swapCandidate(ctx, cl, w, swapCandidateOpts{
		checkLoss: candTier == pathPeerRelay,
		stale:     func() bool { return r.directDegradeStale(info.healthGen, info.roamEpoch) },
		accept: func(rtt time.Duration, loss swapLossInfo) bool {
			accepted, byDwell := r.pathCtrl.canDowngradeFromToDetailed(pathDirect, info, pathSnapshot{
				Tier:    candTier,
				Kind:    w.kind,
				RTT:     rtt,
				LossDeg: loss.hasLoss,
			}, r.minDwell(), r.clockNow())
			dwellRejected = byDwell
			return accepted
		},
		commit: func(w *winner) *winner {
			return r.pathCtrl.commitDowngrade(w, info, r.clockNow())
		},
	})
	if swapErr != nil {
		if !errors.Is(swapErr, errSwapStale) {
			if errors.Is(swapErr, resume.ErrSwapRejected) && candTier == pathPeerRelay && w.relayName != "" && !dwellRejected {
				r.pathCtrl.markPeerRelayRejected(w.relayName, r.rejectedPeerRelayCooldown(), r.clockNow())
			}
			r.dbg("downgrade: %s swap failed/rejected (cand=%s vs direct=%s): %v", w.kind, candRTT, info.rtt, swapErr)
		}
		return false
	}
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
	var stillValid func() bool
	if checkStale {
		stillValid = func() bool {
			return r.currentTier() == pathDirect && !r.directDegradeStale(gen, roamEpoch)
		}
	}
	w, _ := r.runIsolatedProbe(ctx, isolatedProbeOpts{
		stillValid:          stillValid,
		allowDialFnOnUDPErr: true,
		skipLearn:           true,
		customRun: func(rctx context.Context, pr *runner) (*winner, error) {
			run := pr.newRace()
			run.skipPeerRelays = r.pathCtrl.skippedPeerRelays(r.upgradeCooldown(), r.clockNow())
			run.allowBlindPeerRelaySRFLX = true
			cnt := newCounter()
			ch := make(chan *winner, 4)
			prStream := pr.startPeerRelayStream(rctx, pr.callerCandidates(pr.srflx, pr.srflx6), run.excludedPeerRelays())
			cnt.launch()
			go func() {
				defer cnt.finish()
				// signalTimeout=0 bounds trickle signaling by rctx (UpgradeWindow)
				// rather than cold-start peerRelayWindow, while cnt.done still exits
				// early once the stream finishes and all offered candidates fail.
				pr.peerRelayStage(rctx, prStream, nil, 0, false, ch, cnt, run)
			}()
			cnt.relayStarted()
			w := waitRaceWinner(rctx, ch, nil, cnt.done)
			run.abortLosers(w)
			return w, nil
		},
	})
	return w
}

func (r *runner) probeDowngradeRelay(ctx context.Context) *winner {
	return r.probeDowngradeRelayGuarded(ctx, 0, 0, false)
}

func (r *runner) probeDowngradeRelayGuarded(ctx context.Context, gen, roamEpoch uint64, checkStale bool) *winner {
	return r.probeDowngradeRelayForTierGuarded(ctx, pathDirect, gen, roamEpoch, checkStale)
}

func (r *runner) probeDowngradeRelayForTierGuarded(ctx context.Context, wantTier pathTier, gen, roamEpoch uint64, checkStale bool) *winner {
	pctx, cleanup := r.beginUpgradeProbe(ctx)
	defer cleanup()
	if r.detachAt.Load() != 0 {
		return nil
	}
	r.raceMu.Lock()
	defer r.raceMu.Unlock()
	if pctx.Err() != nil || r.detachAt.Load() != 0 {
		return nil
	}
	if checkStale && (r.currentTier() != wantTier || r.directDegradeStale(gen, roamEpoch)) {
		return nil
	}

	timeout := r.upgradeWindow()
	if r.cfg.startRelayFn == nil && timeout < 3*time.Second {
		timeout = 3 * time.Second
	}
	rctx, cancel := context.WithTimeout(pctx, timeout)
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
