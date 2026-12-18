package dial

import (
	"time"

	"github.com/quic-go/quic-go"
)

const (
	defaultPortHopInterval    = 2 * time.Second
	defaultPortHopCooldown    = 60 * time.Second
	exitPortHopMinPackets     = 20
	exitPortHopConfirmWindows = 2
	exitPortHopLossRate       = 0.25
	exitPortHopSevereLossRate = 0.35
	exitPortHopRTTThreshold   = 250 * time.Millisecond
	exitPortHopHardRTT        = 500 * time.Millisecond
)

type exitDegradeEval struct {
	evaluated bool
	suspect   bool
	trigger   bool
	curRTT    time.Duration
	lossRate  float64
}

// exitDegradeTracker evaluates periodic QUIC connection stats windows for
// sustained soft degradation (such as per-5-tuple UDP QoS throttling) on a
// bulk-egress ExitConn.
type exitDegradeTracker struct {
	prevSent       uint64
	prevLost       uint64
	baselineRTT    time.Duration
	suspectWindows int
}

// anchor resets the tracker's packet counters and suspect streak to stats,
// optionally setting a fresh baseline RTT (for example from a migration probe).
func (t *exitDegradeTracker) anchor(stats quic.ConnectionStats, baselineRTT time.Duration) {
	t.prevSent = stats.PacketsSent
	t.prevLost = stats.PacketsLost
	t.suspectWindows = 0
	if baselineRTT > 0 {
		t.baselineRTT = baselineRTT
	} else {
		t.baselineRTT = 0
	}
}

// observe evaluates a single stats snapshot against the prior anchored window.
// Idle or low-traffic windows (< exitPortHopMinPackets) are skipped without
// mutating baselineRTT or suspectWindows so packets accumulate across ticks.
func (t *exitDegradeTracker) observe(stats quic.ConnectionStats) exitDegradeEval {
	if stats.PacketsSent < t.prevSent {
		t.prevSent = stats.PacketsSent
		t.prevLost = stats.PacketsLost
		return exitDegradeEval{}
	}
	deltaSent := stats.PacketsSent - t.prevSent
	if deltaSent < exitPortHopMinPackets {
		return exitDegradeEval{}
	}

	var deltaLost uint64
	if stats.PacketsLost > t.prevLost {
		deltaLost = stats.PacketsLost - t.prevLost
	}
	if deltaLost > deltaSent {
		deltaLost = deltaSent
	}
	t.prevSent = stats.PacketsSent
	t.prevLost = stats.PacketsLost

	curRTT := max(stats.SmoothedRTT, stats.LatestRTT)
	lossRate := float64(deltaLost) / float64(deltaSent)

	severeLoss := lossRate >= exitPortHopSevereLossRate
	rttDoubled := t.baselineRTT > 0 && curRTT >= t.baselineRTT*2
	lossAndRTT := lossRate >= exitPortHopLossRate &&
		curRTT >= exitPortHopRTTThreshold &&
		(t.baselineRTT == 0 || rttDoubled)
	extremeRTT := curRTT >= exitPortHopHardRTT && rttDoubled
	suspect := severeLoss || lossAndRTT || extremeRTT

	if !suspect {
		t.suspectWindows = 0
		if curRTT > 0 && (t.baselineRTT == 0 || curRTT < t.baselineRTT) {
			t.baselineRTT = curRTT
		}
		return exitDegradeEval{
			evaluated: true,
			curRTT:    curRTT,
			lossRate:  lossRate,
		}
	}

	t.suspectWindows++
	return exitDegradeEval{
		evaluated: true,
		suspect:   true,
		trigger:   t.suspectWindows >= exitPortHopConfirmWindows,
		curRTT:    curRTT,
		lossRate:  lossRate,
	}
}

// shouldExitPortHop decides whether a make-before-break source-port hop with
// measured probeRTT should replace the currently degraded 5-tuple.
func shouldExitPortHop(curRTT, probeRTT time.Duration, lossRate float64) bool {
	if probeRTT <= 0 {
		return false
	}
	if lossRate >= exitPortHopSevereLossRate {
		return probeRTT < exitPortHopHardRTT
	}
	if probeRTT >= exitPortHopHardRTT {
		return false
	}
	if curRTT <= 0 {
		return probeRTT < exitPortHopRTTThreshold
	}
	return probeRTT < curRTT*3/4
}
