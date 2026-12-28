package dial

import (
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link/pathscore"
)

const (
	defaultPortHopInterval     = 2 * time.Second
	defaultPortHopCooldown     = 60 * time.Second
	defaultPortHopFailCooldown = 3 * time.Second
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
	tr pathscore.DegradeTracker
}

func connStatsFromQUIC(stats quic.ConnectionStats) pathscore.ConnStats {
	return pathscore.ConnStats{
		SmoothedRTT:     stats.SmoothedRTT,
		LatestRTT:       stats.LatestRTT,
		MinRTT:          stats.MinRTT,
		PacketsSent:     stats.PacketsSent,
		PacketsLost:     stats.PacketsLost,
		PacketsReceived: stats.PacketsReceived,
	}
}

// anchor resets the tracker's packet counters and suspect streak to stats,
// optionally setting a fresh baseline RTT (for example from a migration probe).
func (t *exitDegradeTracker) anchor(stats quic.ConnectionStats, baselineRTT time.Duration) {
	t.tr.Anchor(connStatsFromQUIC(stats), baselineRTT)
}

func (t *exitDegradeTracker) resetSuspect() {
	t.tr.ResetSuspect()
}

// observe evaluates a single stats snapshot against the prior anchored window.
// Idle or low-traffic windows (< DirectDegradeMinPackets) are skipped without
// mutating baselineRTT or suspectWindows so packets accumulate across ticks.
func (t *exitDegradeTracker) observe(stats quic.ConnectionStats) exitDegradeEval {
	ev := t.tr.Sample(connStatsFromQUIC(stats))
	if !ev.Evaluated {
		return exitDegradeEval{}
	}
	lossRate := ev.LossRate
	if ev.Silent {
		lossRate = 1.0
	}
	return exitDegradeEval{
		evaluated: true,
		suspect:   ev.Suspect,
		trigger:   ev.Trigger,
		curRTT:    ev.RTT,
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
