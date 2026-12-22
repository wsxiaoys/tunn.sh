package dial

import "time"

const (
	// Tier bonuses model path-tier preference as a bounded additive latency
	// offset rather than an asymmetric multiplier, preventing slow direct links
	// from displacing much faster relay/peer-relay paths. LAN ("direct") keeps
	// a strong preference (-75ms), while WAN ("direct-wan") uses -45ms and
	// peer-relay/amp uses -40ms so WAN competes fairly with peer-relay/amp (5ms
	// gap) while giving direct-wan (20ms) and peer-relay (15ms) comfortable
	// headroom above HysteresisMinGain (25ms) to offload off the central relay
	// (0ms), preserving strict reversibility.
	tierBonusDirect    = -75 * time.Millisecond
	tierBonusDirectWAN = -45 * time.Millisecond
	tierBonusPeerRelay = -40 * time.Millisecond
	tierBonusRelay     = 0

	// DirectSoftLossRate is the live QUIC packet-loss ratio (3%) at or above
	// which effectiveCost adds a proportional soft-loss penalty and upgradeLoop
	// probes peer-relay/amp alternatives from a direct-wan path.
	DirectSoftLossRate = 0.03

	// lossDegradePenalty penalizes a path with confirmed packet-loss degradation
	// so it loses cleanly to a healthy relay or peer-relay.
	lossDegradePenalty = 300 * time.Millisecond

	// HysteresisMinGain is the minimum effective-cost improvement required to
	// switch paths across tiers or on a degraded direct hop.
	HysteresisMinGain = 25 * time.Millisecond

	// HysteresisMinRatioNum / HysteresisMinRatioDen require the effective-cost
	// improvement to be at least 20% of the current path's live RTT.
	HysteresisMinRatioNum = 1
	HysteresisMinRatioDen = 5

	// DefaultMinDwell is the minimum time a session remains on a switched path
	// before non-emergency switching is permitted.
	DefaultMinDwell = 5 * time.Second

	// DirectHighRTTProbeThreshold is the steady-state RTT on a non-LAN direct
	// path (direct-wan) at or above which background peer-relay probing runs.
	DirectHighRTTProbeThreshold = 100 * time.Millisecond
)

// ShouldSwitchPath reports whether a healthy session on curKind/curRTT should
// switch to a healthy candidate on candKind/candRTT using the unified
// effective-cost and hysteresis comparator (ignoring dwell).
func ShouldSwitchPath(curKind string, curRTT time.Duration, candKind string, candRTT time.Duration) bool {
	return shouldSwitch(
		pathSnapshot{Kind: curKind, RTT: curRTT},
		pathSnapshot{Kind: candKind, RTT: candRTT},
		switchOpts{IgnoreDwell: true},
	)
}

// pathSnapshot captures the immutable metrics of a candidate or active path for
// pure comparator evaluation.
type pathSnapshot struct {
	Tier     pathTier
	Kind     string
	RTT      time.Duration
	LossRate float64
	LossDeg  bool
}

// switchOpts configures dwell gating for shouldSwitch.
type switchOpts struct {
	Elapsed     time.Duration
	MinDwell    time.Duration
	IgnoreDwell bool
}

func (p pathSnapshot) resolvedTier() pathTier {
	if p.Tier == pathRelay && p.Kind != "" && p.Kind != "relay" {
		return tierForKind(p.Kind)
	}
	return p.Tier
}

func (p pathSnapshot) isLossDegraded() bool {
	if p.LossDeg {
		return true
	}
	if p.LossRate >= DirectDegradeSevereLossRate {
		return true
	}
	return p.LossRate >= DirectDegradeLossRate && p.RTT >= DirectDegradeLossMinRTT
}

func tierBonus(p pathSnapshot) time.Duration {
	switch p.resolvedTier() {
	case pathDirect:
		if p.Kind == "direct-wan" {
			return tierBonusDirectWAN
		}
		return tierBonusDirect
	case pathPeerRelay:
		return tierBonusPeerRelay
	default:
		return tierBonusRelay
	}
}

// effectiveCost computes a path's single comparable latency-equivalent cost.
// Lower is better.
func effectiveCost(p pathSnapshot) time.Duration {
	c := p.RTT + tierBonus(p)
	if p.isLossDegraded() {
		c += lossDegradePenalty
	} else if p.LossRate >= DirectSoftLossRate {
		c += min(time.Duration(p.LossRate*float64(time.Second)), lossDegradePenalty)
	}
	return c
}

// shouldSwitch is the single pure path-switching comparator governing upgrades,
// lateral swaps, downgrades, source-port hops, and post-degradation recovery.
//
// Invariant (reversibility): for any measured cur and cand (RTT > 0), a true
// result strictly requires effectiveCost(cand) < effectiveCost(cur), so
// shouldSwitch(cur, cand) and shouldSwitch(cand, cur) can never both be true.
func shouldSwitch(cur, cand pathSnapshot, opts switchOpts) bool {
	if cand.RTT <= 0 || cand.isLossDegraded() {
		return false
	}

	curTier := cur.resolvedTier()
	candTier := cand.resolvedTier()

	// Reject candidates at or above DirectDegradeHardRTT unless the current path
	// itself is already at/above the hard ceiling (even then hysteresis decides).
	if cand.RTT >= DirectDegradeHardRTT && (cur.RTT <= 0 || cur.RTT < DirectDegradeHardRTT) {
		return false
	}

	// Same-tier direct hop (tryPortHop / shouldExitPortHop): the replacement
	// socket must be below the soft-degrade RTT threshold and no slower than
	// the degraded direct RTT.
	if curTier == pathDirect && candTier == pathDirect {
		if cand.RTT >= DirectDegradeRTTThreshold {
			return false
		}
		if cur.RTT > 0 && cand.RTT > cur.RTT {
			return false
		}
	}

	// Without a live current RTT sample, allow strict upward tier upgrades or
	// escaping confirmed loss degradation onto any healthy candidate.
	if cur.RTT <= 0 {
		if cur.isLossDegraded() {
			return true
		}
		return candTier > curTier
	}

	// Enforce minimum dwell unless explicitly bypassed or escaping confirmed
	// loss degradation / hard RTT ceiling.
	if !opts.IgnoreDwell && !cur.isLossDegraded() && cur.RTT < DirectDegradeHardRTT {
		minDwell := opts.MinDwell
		if minDwell <= 0 {
			minDwell = DefaultMinDwell
		}
		if opts.Elapsed < minDwell {
			return false
		}
	}

	curCost := effectiveCost(cur)
	candCost := effectiveCost(cand)
	gain := curCost - candCost

	// Lateral peer-relay -> peer-relay keeps PeerRelayLateralMinGain (20ms) and
	// PeerRelayLateralMinRatio (20% of live peer-relay RTT).
	if curTier == pathPeerRelay && candTier == pathPeerRelay {
		if gain < PeerRelayLateralMinGain {
			return false
		}
		return gain*5 >= cur.RTT
	}

	if gain < HysteresisMinGain {
		return false
	}
	return gain*HysteresisMinRatioDen >= cur.RTT*HysteresisMinRatioNum
}
