// Package pathscore implements the unified path-tier scoring, packet-loss
// degradation, hysteresis, and dwell comparator shared by internal/x/link/dial
// and internal/exit.
package pathscore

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
	TierBonusDirect    = -75 * time.Millisecond
	TierBonusDirectWAN = -45 * time.Millisecond
	TierBonusPeerRelay = -40 * time.Millisecond
	TierBonusRelay     = 0

	// SoftLossRate is the live QUIC packet-loss ratio (3%) at or above which
	// EffectiveCost adds a proportional soft-loss penalty and background
	// probing evaluates peer-relay/amp alternatives from a direct-wan path.
	SoftLossRate = 0.03

	// LossDegradePenalty penalizes a path with confirmed packet-loss
	// degradation so it loses cleanly to a healthy relay or peer-relay.
	LossDegradePenalty = 300 * time.Millisecond

	// DegradeRTTThreshold is the RTT above which a direct path becomes suspect
	// when it has doubled over its observed baseline (or lacks one).
	DegradeRTTThreshold = 300 * time.Millisecond

	// DegradeHardRTT is the RTT above which any direct path is suspect
	// regardless of baseline.
	DegradeHardRTT = 500 * time.Millisecond

	// DegradeLossRate is the QUIC packet loss ratio that marks a path suspect
	// when RTT is at least DegradeLossMinRTT.
	DegradeLossRate = 0.25

	// DegradeMinPackets is the minimum packet delta required before evaluating
	// a QUIC packet loss window.
	DegradeMinPackets = 8

	// DegradeLossMinRTT gates moderate-loss degradation so low-latency links
	// with minor reordering do not prematurely downgrade.
	DegradeLossMinRTT = 100 * time.Millisecond

	// DegradeSevereLossRate marks a path suspect regardless of RTT.
	DegradeSevereLossRate = 0.30

	// DegradeConfirmWindows is the number of consecutive suspect stats windows
	// required to confirm sustained degradation.
	DegradeConfirmWindows = 2

	// HysteresisMinGain is the minimum effective-cost improvement required to
	// switch paths across tiers or on a degraded direct hop.
	HysteresisMinGain = 25 * time.Millisecond

	// HysteresisMinRatioNum / HysteresisMinRatioDen require the effective-cost
	// improvement to be at least 20% of the current path's live RTT.
	HysteresisMinRatioNum = 1
	HysteresisMinRatioDen = 5

	// PeerRelayLateralMinGain and PeerRelayLateralMinRatio gate a lateral
	// peer-relay -> peer-relay swap: the candidate must be at least
	// PeerRelayLateralMinGain faster AND at least 20% faster than the live
	// path's RTT sample.
	PeerRelayLateralMinGain  = 20 * time.Millisecond
	PeerRelayLateralMinRatio = 0.20

	// DefaultMinDwell is the minimum time a session remains on a switched path
	// before non-emergency switching is permitted.
	DefaultMinDwell = 5 * time.Second

	// HighRTTProbeThreshold is the steady-state RTT on a non-LAN direct path
	// (direct-wan) at or above which background peer-relay probing runs.
	HighRTTProbeThreshold = 100 * time.Millisecond
)

// Tier orders the transports a live session can ride: the central relay is the
// fallback, an in-room peer relay offloads the edge, and a direct LAN/WAN path
// is best.
type Tier int32

const (
	TierRelay Tier = iota
	TierPeerRelay
	TierDirect
)

// String returns the canonical kind label for t.
func (t Tier) String() string {
	switch t {
	case TierDirect:
		return "direct"
	case TierPeerRelay:
		return "peer-relay"
	default:
		return "relay"
	}
}

// TierForKind maps a path kind string to its Tier.
func TierForKind(kind string) Tier {
	switch kind {
	case "direct", "direct-wan":
		return TierDirect
	case "peer-relay":
		return TierPeerRelay
	default:
		return TierRelay
	}
}

// Snapshot captures the immutable metrics of a candidate or active path for
// pure comparator evaluation.
type Snapshot struct {
	Tier     Tier
	Kind     string
	RTT      time.Duration
	LossRate float64
	LossDeg  bool
}

// SwitchOpts configures dwell gating for ShouldSwitch.
type SwitchOpts struct {
	Elapsed     time.Duration
	MinDwell    time.Duration
	IgnoreDwell bool
}

// ResolvedTier returns p.Tier, deriving it from p.Kind when p.Tier is the zero
// value (TierRelay) and p.Kind names a non-relay path.
func (p Snapshot) ResolvedTier() Tier {
	if p.Tier == TierRelay && p.Kind != "" && p.Kind != "relay" {
		return TierForKind(p.Kind)
	}
	return p.Tier
}

// IsLossDegraded reports whether lossRate and rtt exceed the confirmed
// packet-loss degradation thresholds.
func IsLossDegraded(lossRate float64, rtt time.Duration) bool {
	if lossRate >= DegradeSevereLossRate {
		return true
	}
	return lossRate >= DegradeLossRate && rtt >= DegradeLossMinRTT
}

// IsRTTSuspect reports whether rtt indicates latency degradation relative to
// baseRTT.
func IsRTTSuspect(rtt, baseRTT time.Duration) bool {
	if rtt >= DegradeHardRTT {
		return true
	}
	return rtt >= DegradeRTTThreshold && (baseRTT <= 0 || rtt >= baseRTT*2)
}

// IsLossDegraded reports whether p is in a confirmed packet-loss degraded state.
func (p Snapshot) IsLossDegraded() bool {
	if p.LossDeg {
		return true
	}
	return IsLossDegraded(p.LossRate, p.RTT)
}

// TierBonus returns the additive latency-equivalent tier bonus for p.
func TierBonus(p Snapshot) time.Duration {
	switch p.ResolvedTier() {
	case TierDirect:
		if p.Kind == "direct-wan" {
			return TierBonusDirectWAN
		}
		return TierBonusDirect
	case TierPeerRelay:
		return TierBonusPeerRelay
	default:
		return TierBonusRelay
	}
}

// EffectiveCost computes a path's single comparable latency-equivalent cost.
// Lower is better.
func EffectiveCost(p Snapshot) time.Duration {
	c := p.RTT + TierBonus(p)
	if p.IsLossDegraded() {
		c += LossDegradePenalty
	} else if p.LossRate >= SoftLossRate {
		c += min(time.Duration(p.LossRate*float64(time.Second)), LossDegradePenalty)
	}
	return c
}

// ShouldSwitch is the single pure path-switching comparator governing upgrades,
// lateral swaps, downgrades, source-port hops, and post-degradation recovery.
//
// Invariant (reversibility): for any measured cur and cand (RTT > 0), a true
// result strictly requires EffectiveCost(cand) < EffectiveCost(cur), so
// ShouldSwitch(cur, cand) and ShouldSwitch(cand, cur) can never both be true.
func ShouldSwitch(cur, cand Snapshot, opts SwitchOpts) bool {
	if cand.RTT <= 0 || cand.IsLossDegraded() {
		return false
	}

	curTier := cur.ResolvedTier()
	candTier := cand.ResolvedTier()

	// Reject candidates at or above DegradeHardRTT unless the current path
	// itself is already at/above the hard ceiling (even then hysteresis decides).
	if cand.RTT >= DegradeHardRTT && (cur.RTT <= 0 || cur.RTT < DegradeHardRTT) {
		return false
	}

	// Same-tier direct hop (tryPortHop / shouldExitPortHop): the replacement
	// socket must be below the soft-degrade RTT threshold and no slower than
	// the degraded direct RTT.
	if curTier == TierDirect && candTier == TierDirect {
		if cand.RTT >= DegradeRTTThreshold {
			return false
		}
		if cur.RTT > 0 && cand.RTT > cur.RTT {
			return false
		}
	}

	// Without a live current RTT sample, allow strict upward tier upgrades or
	// escaping confirmed loss degradation onto any healthy candidate.
	if cur.RTT <= 0 {
		if cur.IsLossDegraded() {
			return true
		}
		return candTier > curTier
	}

	// Enforce minimum dwell unless explicitly bypassed or escaping confirmed
	// loss degradation / hard RTT ceiling.
	if !opts.IgnoreDwell && !cur.IsLossDegraded() && cur.RTT < DegradeHardRTT {
		minDwell := opts.MinDwell
		if minDwell <= 0 {
			minDwell = DefaultMinDwell
		}
		if opts.Elapsed < minDwell {
			return false
		}
	}

	curCost := EffectiveCost(cur)
	candCost := EffectiveCost(cand)
	gain := curCost - candCost

	// Lateral peer-relay -> peer-relay keeps PeerRelayLateralMinGain (20ms) and
	// PeerRelayLateralMinRatio (20% of live peer-relay RTT).
	if curTier == TierPeerRelay && candTier == TierPeerRelay {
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

// ShouldSwitchKind reports whether a healthy session on curKind/curRTT should
// switch to a healthy candidate on candKind/candRTT using the unified
// effective-cost and hysteresis comparator (ignoring dwell).
func ShouldSwitchKind(curKind string, curRTT time.Duration, candKind string, candRTT time.Duration) bool {
	return ShouldSwitch(
		Snapshot{Kind: curKind, RTT: curRTT},
		Snapshot{Kind: candKind, RTT: candRTT},
		SwitchOpts{IgnoreDwell: true},
	)
}
