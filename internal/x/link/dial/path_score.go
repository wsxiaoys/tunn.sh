package dial

import (
	"time"

	"tunn.sh/internal/x/link/pathscore"
)

const (
	// DirectSoftLossRate is the live QUIC packet-loss ratio (3%) at or above
	// which effectiveCost adds a proportional soft-loss penalty and upgradeLoop
	// probes peer-relay/amp alternatives from a direct-wan path.
	DirectSoftLossRate = pathscore.SoftLossRate

	// HysteresisMinGain is the minimum effective-cost improvement required to
	// switch paths across tiers or on a degraded direct hop.
	HysteresisMinGain = pathscore.HysteresisMinGain

	// HysteresisMinRatioNum / HysteresisMinRatioDen require the effective-cost
	// improvement to be at least 20% of the current path's live RTT.
	HysteresisMinRatioNum = pathscore.HysteresisMinRatioNum
	HysteresisMinRatioDen = pathscore.HysteresisMinRatioDen

	// DefaultMinDwell is the minimum time a session remains on a switched path
	// before non-emergency switching is permitted.
	DefaultMinDwell = pathscore.DefaultMinDwell

	// DirectHighRTTProbeThreshold is the steady-state RTT on a non-LAN direct
	// path (direct-wan) at or above which background peer-relay probing runs.
	DirectHighRTTProbeThreshold = pathscore.HighRTTProbeThreshold
)

// ShouldSwitchPath reports whether a healthy session on curKind/curRTT should
// switch to a healthy candidate on candKind/candRTT using the unified
// effective-cost and hysteresis comparator (ignoring dwell).
func ShouldSwitchPath(curKind string, curRTT time.Duration, candKind string, candRTT time.Duration) bool {
	return pathscore.ShouldSwitchKind(curKind, curRTT, candKind, candRTT)
}

type (
	pathSnapshot = pathscore.Snapshot
	switchOpts   = pathscore.SwitchOpts
)

func effectiveCost(p pathSnapshot) time.Duration {
	return pathscore.EffectiveCost(p)
}

func shouldSwitch(cur, cand pathSnapshot, opts switchOpts) bool {
	return pathscore.ShouldSwitch(cur, cand, opts)
}
