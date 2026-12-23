package dial

import (
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link/pathscore"
)

const (
	defaultPortHopInterval    = 2 * time.Second
	defaultPortHopCooldown    = 60 * time.Second
	exitPortHopConfirmWindows = pathscore.DegradeConfirmWindows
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
	prevRecv       uint64
	sawRecv        bool
	baselineRTT    time.Duration
	suspectWindows int
}

// anchor resets the tracker's packet counters and suspect streak to stats,
// optionally setting a fresh baseline RTT (for example from a migration probe).
func (t *exitDegradeTracker) anchor(stats quic.ConnectionStats, baselineRTT time.Duration) {
	t.prevSent = stats.PacketsSent
	t.prevLost = stats.PacketsLost
	t.prevRecv = stats.PacketsReceived
	t.sawRecv = stats.PacketsReceived > 0
	t.suspectWindows = 0
	if baselineRTT > 0 {
		t.baselineRTT = baselineRTT
	} else {
		t.baselineRTT = 0
	}
}

// observe evaluates a single stats snapshot against the prior anchored window.
// Idle or low-traffic windows (< DirectDegradeMinPackets) are skipped without
// mutating baselineRTT or suspectWindows so packets accumulate across ticks.
func (t *exitDegradeTracker) observe(stats quic.ConnectionStats) exitDegradeEval {
	if stats.PacketsReceived > 0 {
		t.sawRecv = true
	}
	if stats.PacketsSent < t.prevSent {
		t.prevSent = stats.PacketsSent
		t.prevLost = stats.PacketsLost
		t.prevRecv = stats.PacketsReceived
		return exitDegradeEval{}
	}
	deltaSent := stats.PacketsSent - t.prevSent
	if deltaSent < DirectDegradeMinPackets {
		return exitDegradeEval{}
	}

	var deltaLost uint64
	if stats.PacketsLost > t.prevLost {
		deltaLost = stats.PacketsLost - t.prevLost
	}
	if deltaLost > deltaSent {
		deltaLost = deltaSent
	}
	var deltaRecv uint64
	if stats.PacketsReceived > t.prevRecv {
		deltaRecv = stats.PacketsReceived - t.prevRecv
	}
	t.prevSent = stats.PacketsSent
	t.prevLost = stats.PacketsLost
	t.prevRecv = stats.PacketsReceived

	curRTT := max(stats.SmoothedRTT, stats.LatestRTT)
	lossRate := float64(deltaLost) / float64(deltaSent)
	silentBlackhole := t.sawRecv && deltaRecv == 0
	if silentBlackhole {
		lossRate = 1.0
	}

	suspect := silentBlackhole || pathscore.IsLossDegraded(lossRate, curRTT) || pathscore.IsRTTSuspect(curRTT, t.baselineRTT)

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
// measured probeRTT should replace the currently degraded 5-tuple, aligned with
// shouldSwitch in path_score.go.
func shouldExitPortHop(curRTT, probeRTT time.Duration, lossRate float64) bool {
	return shouldSwitch(
		pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: curRTT, LossRate: lossRate},
		pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: probeRTT},
		switchOpts{IgnoreDwell: true},
	)
}
