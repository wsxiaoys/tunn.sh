package pathscore

import "time"

// ConnStats is a point-in-time transport quality snapshot (for example from
// quic.ConnectionStats) evaluated by DegradeTracker.
type ConnStats struct {
	SmoothedRTT     time.Duration
	LatestRTT       time.Duration
	MinRTT          time.Duration
	PacketsSent     uint64
	PacketsLost     uint64
	PacketsReceived uint64
}

// DegradeConfig configures a DegradeTracker. Zero fields use package defaults.
type DegradeConfig struct {
	// InitialRTT seeds the fallback RTT and initial baseline RTT (when below
	// DegradeHardRTT) before live stats arrive.
	InitialRTT time.Duration

	// MinPackets is the minimum packet delta required to evaluate a window.
	// Defaults to DegradeMinPackets.
	MinPackets uint64

	// ConfirmWindows is the number of consecutive suspect (or silent) windows
	// required to confirm sustained degradation. Defaults to DegradeConfirmWindows.
	ConfirmWindows int

	// LazyAnchor, when true, anchors the tracker on the first Sample call
	// instead of evaluating against zero counters.
	LazyAnchor bool

	// CarryPrevWindowLoss, when true, also evaluates the combined
	// (previous + current) packet window when newly declared losses arrive
	// across a window boundary (~1 RTT/PTO delayed QUIC loss declaration).
	CarryPrevWindowLoss bool
}

// DegradeEval is the outcome of a single DegradeTracker.Sample call.
type DegradeEval struct {
	Evaluated       bool
	Suspect         bool
	Trigger         bool
	Healthy         bool
	LossDegraded    bool
	Silent          bool
	SilentConfirmed bool
	RTT             time.Duration
	LossRate        float64
}

// DegradeTracker evaluates periodic QUIC connection stats windows for sustained
// soft degradation (packet loss, RTT inflation, or silent blackholes).
//
// A zero-value DegradeTracker is ready to use with default thresholds and
// zero-anchored counters; call Anchor to re-anchor after a migration/hop/roam,
// or construct with NewDegradeTracker(DegradeConfig{LazyAnchor: true}) to
// anchor on the first Sample call.
type DegradeTracker struct {
	initialRTT          time.Duration
	minPackets          uint64
	confirmWindows      int
	lazyAnchor          bool
	carryPrevWindowLoss bool
	anchored            bool
	prevSent            uint64
	prevLost            uint64
	prevRecv            uint64
	prevWinSent         uint64
	prevWinLost         uint64
	sawRecv             bool
	lastRTT             time.Duration
	lastLossRate        float64
	baselineRTT         time.Duration
	suspectWindows      int
	silentWindows       int
	silentConfirmed     bool
}

// NewDegradeTracker creates a DegradeTracker with the given configuration.
func NewDegradeTracker(cfg DegradeConfig) *DegradeTracker {
	t := &DegradeTracker{
		initialRTT:          cfg.InitialRTT,
		minPackets:          cfg.MinPackets,
		confirmWindows:      cfg.ConfirmWindows,
		lazyAnchor:          cfg.LazyAnchor,
		carryPrevWindowLoss: cfg.CarryPrevWindowLoss,
		lastRTT:             cfg.InitialRTT,
	}
	if cfg.InitialRTT > 0 && cfg.InitialRTT < DegradeHardRTT {
		t.baselineRTT = cfg.InitialRTT
	}
	return t
}

func (t *DegradeTracker) effectiveMinPackets() uint64 {
	if t.minPackets > 0 {
		return t.minPackets
	}
	return DegradeMinPackets
}

func (t *DegradeTracker) effectiveConfirmWindows() int {
	if t.confirmWindows > 0 {
		return t.confirmWindows
	}
	return DegradeConfirmWindows
}

func (t *DegradeTracker) resolveRTT(st ConnStats) time.Duration {
	liveRTT := max(st.SmoothedRTT, st.LatestRTT)
	if liveRTT <= 0 {
		liveRTT = st.MinRTT
	}
	if liveRTT > 0 {
		t.lastRTT = liveRTT
	}
	curRTT := t.lastRTT
	if curRTT <= 0 {
		curRTT = t.initialRTT
	}
	return curRTT
}

// Reset clears all dynamic window, loss, carried-window, silent-blackhole,
// suspect, and RTT state while preserving the tracker configuration.
func (t *DegradeTracker) Reset() {
	t.anchored = false
	t.prevSent = 0
	t.prevLost = 0
	t.prevRecv = 0
	t.prevWinSent = 0
	t.prevWinLost = 0
	t.sawRecv = false
	t.lastRTT = t.initialRTT
	t.lastLossRate = 0
	t.baselineRTT = 0
	if t.initialRTT > 0 && t.initialRTT < DegradeHardRTT {
		t.baselineRTT = t.initialRTT
	}
	t.suspectWindows = 0
	t.silentWindows = 0
	t.silentConfirmed = false
}

// Anchor resets the tracker's packet counters, carried previous-window counters,
// suspect/silent streaks, and baseline RTT to st (using baselineRTT when > 0,
// or clearing it otherwise).
func (t *DegradeTracker) Anchor(st ConnStats, baselineRTT time.Duration) {
	t.anchored = true
	t.prevSent = st.PacketsSent
	t.prevLost = st.PacketsLost
	t.prevRecv = st.PacketsReceived
	t.prevWinSent = 0
	t.prevWinLost = 0
	t.sawRecv = st.PacketsReceived > 0
	t.lastRTT = 0
	t.lastLossRate = 0
	t.suspectWindows = 0
	t.silentWindows = 0
	t.silentConfirmed = false
	if baselineRTT > 0 {
		t.baselineRTT = baselineRTT
	} else {
		t.baselineRTT = 0
	}
}

// ObserveBaselineRTT records an externally measured RTT sample (such as a
// dial handshake RTT or application-level ping/pong), updating baselineRTT
// when unset or improved and refreshing the fallback lastRTT.
func (t *DegradeTracker) ObserveBaselineRTT(rtt time.Duration) {
	if rtt <= 0 {
		return
	}
	if t.baselineRTT <= 0 || rtt < t.baselineRTT {
		t.baselineRTT = rtt
	}
	t.lastRTT = rtt
}

// ResetSuspect clears the consecutive suspect-window streak without resetting
// packet counters or baseline RTT.
func (t *DegradeTracker) ResetSuspect() {
	t.suspectWindows = 0
}

// BaselineRTT returns the tracker's current baseline RTT.
func (t *DegradeTracker) BaselineRTT() time.Duration { return t.baselineRTT }

// SuspectWindows returns the current consecutive suspect-window count.
func (t *DegradeTracker) SuspectWindows() int { return t.suspectWindows }

// SilentWindows returns the current consecutive silent-blackhole window count.
func (t *DegradeTracker) SilentWindows() int { return t.silentWindows }

// SilentConfirmed reports whether a silent blackhole has been confirmed across
// ConfirmWindows consecutive windows.
func (t *DegradeTracker) SilentConfirmed() bool { return t.silentConfirmed }

// clearSilentOnInbound clears pending or confirmed silent-blackhole state when
// inbound packets arrive. When advanceRecv is true, prevRecv is updated too.
func (t *DegradeTracker) clearSilentOnInbound(recv uint64, advanceRecv bool) {
	if (t.silentWindows == 0 && !t.silentConfirmed) || recv <= t.prevRecv {
		return
	}
	if advanceRecv {
		t.prevRecv = recv
	}
	if t.silentWindows > 0 {
		t.suspectWindows = 0
	}
	t.silentWindows = 0
	if t.silentConfirmed {
		t.silentConfirmed = false
		t.lastLossRate = 0
	}
}

// LiveSnapshot refreshes live RTT and returns the latest confirmed loss rate
// without advancing the packet-loss/silent-blackhole evaluation window. When
// inbound progress is observed, pending or confirmed silent-blackhole state is
// cleared.
func (t *DegradeTracker) LiveSnapshot(st ConnStats) (curRTT time.Duration, lossRate float64) {
	curRTT = t.resolveRTT(st)
	if st.PacketsReceived > 0 {
		t.sawRecv = true
	}
	t.clearSilentOnInbound(st.PacketsReceived, false)
	return curRTT, t.lastLossRate
}

// Sample evaluates a periodic connection stats snapshot against the prior
// anchored window. Idle or low-traffic windows (< MinPackets) are skipped
// without mutating baselineRTT or non-silent suspectWindows so packets
// accumulate across ticks (unless CarryPrevWindowLoss is enabled and newly
// declared losses across the combined previous+current window trigger
// packet-loss degradation).
func (t *DegradeTracker) Sample(st ConnStats) DegradeEval {
	curRTT := t.resolveRTT(st)
	if st.PacketsReceived > 0 {
		t.sawRecv = true
	}
	if t.lazyAnchor && !t.anchored {
		t.anchored = true
		t.prevSent = st.PacketsSent
		t.prevLost = st.PacketsLost
		t.prevRecv = st.PacketsReceived
		t.prevWinSent = 0
		t.prevWinLost = 0
		if t.baselineRTT <= 0 && curRTT > 0 && curRTT < DegradeHardRTT {
			t.baselineRTT = curRTT
		}
		return DegradeEval{RTT: curRTT}
	}
	if st.PacketsSent < t.prevSent {
		t.prevSent = st.PacketsSent
		t.prevLost = st.PacketsLost
		t.prevRecv = st.PacketsReceived
		t.prevWinSent = 0
		t.prevWinLost = 0
		t.lastLossRate = 0
		t.silentWindows = 0
		t.silentConfirmed = false
		return DegradeEval{RTT: curRTT}
	}

	minPackets := t.effectiveMinPackets()
	confirmWindows := t.effectiveConfirmWindows()
	deltaSent := st.PacketsSent - t.prevSent
	var rawDeltaLost uint64
	if st.PacketsLost > t.prevLost {
		rawDeltaLost = st.PacketsLost - t.prevLost
	}

	if deltaSent < minPackets {
		if t.carryPrevWindowLoss && rawDeltaLost > 0 && t.prevWinSent > 0 {
			combSent := t.prevWinSent + deltaSent
			combLost := min(t.prevWinLost+rawDeltaLost, combSent)
			combRate := float64(combLost) / float64(combSent)
			if combSent >= minPackets && IsLossDegraded(combRate, curRTT) {
				var deltaRecv uint64
				if st.PacketsReceived > t.prevRecv {
					deltaRecv = st.PacketsReceived - t.prevRecv
				}
				t.prevSent = st.PacketsSent
				t.prevLost = st.PacketsLost
				t.prevRecv = st.PacketsReceived
				t.prevWinSent = 0
				t.prevWinLost = 0
				if deltaRecv > 0 {
					t.silentWindows = 0
					t.silentConfirmed = false
				}
				t.lastLossRate = combRate
				t.suspectWindows++
				return DegradeEval{
					Evaluated:    true,
					Suspect:      true,
					Trigger:      t.suspectWindows >= confirmWindows,
					LossDegraded: true,
					RTT:          curRTT,
					LossRate:     combRate,
				}
			}
		}
		t.clearSilentOnInbound(st.PacketsReceived, true)
		return DegradeEval{RTT: curRTT, LossRate: t.lastLossRate}
	}

	deltaLost := min(rawDeltaLost, deltaSent)
	var deltaRecv uint64
	if st.PacketsReceived > t.prevRecv {
		deltaRecv = st.PacketsReceived - t.prevRecv
	}
	t.prevSent = st.PacketsSent
	t.prevLost = st.PacketsLost
	t.prevRecv = st.PacketsReceived

	lossRate := float64(deltaLost) / float64(deltaSent)
	lossBad := IsLossDegraded(lossRate, curRTT)
	if t.carryPrevWindowLoss && t.prevWinSent > 0 && rawDeltaLost > 0 {
		combSent := t.prevWinSent + deltaSent
		combLost := min(t.prevWinLost+rawDeltaLost, combSent)
		combRate := float64(combLost) / float64(combSent)
		if combRate > lossRate {
			lossRate = combRate
		}
		if !lossBad {
			lossBad = IsLossDegraded(combRate, curRTT)
		}
	}

	silentWindow := t.sawRecv && deltaRecv == 0
	if silentWindow {
		t.silentWindows++
		if t.silentWindows >= confirmWindows {
			t.silentConfirmed = true
			lossRate = 1.0
		}
	} else {
		t.silentWindows = 0
		t.silentConfirmed = false
	}
	t.lastLossRate = lossRate
	lossDegraded := lossBad || t.silentConfirmed

	if t.carryPrevWindowLoss {
		if lossDegraded {
			t.prevWinSent = 0
			t.prevWinLost = 0
		} else {
			t.prevWinSent = deltaSent
			t.prevWinLost = deltaLost
		}
	}

	suspect := silentWindow || lossDegraded || IsRTTSuspect(curRTT, t.baselineRTT)
	if !suspect {
		t.suspectWindows = 0
		if curRTT > 0 && (t.baselineRTT == 0 || curRTT < t.baselineRTT) {
			t.baselineRTT = curRTT
		}
		return DegradeEval{
			Evaluated: true,
			Healthy:   true,
			RTT:       curRTT,
			LossRate:  lossRate,
		}
	}

	t.suspectWindows++
	return DegradeEval{
		Evaluated:       true,
		Suspect:         true,
		Trigger:         t.suspectWindows >= confirmWindows,
		LossDegraded:    lossDegraded,
		Silent:          silentWindow,
		SilentConfirmed: t.silentConfirmed,
		RTT:             curRTT,
		LossRate:        lossRate,
	}
}
