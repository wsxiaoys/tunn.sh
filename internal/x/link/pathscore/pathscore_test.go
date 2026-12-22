package pathscore

import (
	"testing"
	"time"
)

func TestTierForKindAndString(t *testing.T) {
	t.Parallel()

	cases := []struct {
		kind string
		tier Tier
	}{
		{"direct", TierDirect},
		{"direct-wan", TierDirect},
		{"peer-relay", TierPeerRelay},
		{"relay", TierRelay},
		{"idle", TierRelay},
		{"", TierRelay},
		{"unknown", TierRelay},
	}
	for _, tc := range cases {
		if got := TierForKind(tc.kind); got != tc.tier {
			t.Errorf("TierForKind(%q) = %v, want %v", tc.kind, got, tc.tier)
		}
	}

	if got := TierDirect.String(); got != "direct" {
		t.Errorf("TierDirect.String() = %q, want direct", got)
	}
	if got := TierPeerRelay.String(); got != "peer-relay" {
		t.Errorf("TierPeerRelay.String() = %q, want peer-relay", got)
	}
	if got := TierRelay.String(); got != "relay" {
		t.Errorf("TierRelay.String() = %q, want relay", got)
	}
}

func TestIsLossDegradedAndIsRTTSuspect(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }

	if IsLossDegraded(0.24, ms(200)) {
		t.Error("24% loss at 200ms should not be loss-degraded")
	}
	if IsLossDegraded(DegradeLossRate, ms(99)) {
		t.Error("25% loss below DegradeLossMinRTT should not be loss-degraded")
	}
	if !IsLossDegraded(DegradeLossRate, DegradeLossMinRTT) {
		t.Error("25% loss at DegradeLossMinRTT should be loss-degraded")
	}
	if !IsLossDegraded(DegradeSevereLossRate, ms(10)) {
		t.Error("30% severe loss should be loss-degraded regardless of RTT")
	}

	if IsRTTSuspect(ms(299), ms(50)) {
		t.Error("299ms should not be RTT-suspect")
	}
	if !IsRTTSuspect(DegradeRTTThreshold, 0) {
		t.Error("300ms with no baseline should be RTT-suspect")
	}
	if IsRTTSuspect(DegradeRTTThreshold, ms(200)) {
		t.Error("300ms with 200ms baseline (<2x) should not be RTT-suspect")
	}
	if !IsRTTSuspect(DegradeRTTThreshold, ms(150)) {
		t.Error("300ms with 150ms baseline (==2x) should be RTT-suspect")
	}
	if !IsRTTSuspect(DegradeHardRTT, ms(400)) {
		t.Error("500ms hard ceiling should be RTT-suspect regardless of baseline")
	}
}

func TestTierBonusesAndEffectiveCost(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }

	if got := EffectiveCost(Snapshot{Tier: TierDirect, RTT: ms(100)}); got != ms(25) {
		t.Fatalf("EffectiveCost(direct 100ms) = %s, want 25ms", got)
	}
	if got := EffectiveCost(Snapshot{Kind: "direct", RTT: ms(100)}); got != ms(25) {
		t.Fatalf("EffectiveCost(kind=direct 100ms) = %s, want 25ms", got)
	}
	if got := EffectiveCost(Snapshot{Kind: "direct-wan", RTT: ms(100)}); got != ms(55) {
		t.Fatalf("EffectiveCost(direct-wan 100ms) = %s, want 55ms", got)
	}
	if got := EffectiveCost(Snapshot{Kind: "peer-relay", RTT: ms(100)}); got != ms(60) {
		t.Fatalf("EffectiveCost(peer-relay 100ms) = %s, want 60ms", got)
	}
	if got := EffectiveCost(Snapshot{Kind: "relay", RTT: ms(100)}); got != ms(100) {
		t.Fatalf("EffectiveCost(relay 100ms) = %s, want 100ms", got)
	}
	if got := EffectiveCost(Snapshot{Tier: TierDirect, RTT: ms(100), LossDeg: true}); got != ms(325) {
		t.Fatalf("EffectiveCost(direct 100ms lossDeg) = %s, want 325ms", got)
	}
	if got := EffectiveCost(Snapshot{Kind: "direct-wan", RTT: ms(100), LossRate: 0.02}); got != ms(55) {
		t.Fatalf("EffectiveCost(direct-wan 100ms 2%% loss) = %s, want 55ms", got)
	}
	if got := EffectiveCost(Snapshot{Kind: "direct-wan", RTT: ms(100), LossRate: 0.03}); got != ms(85) {
		t.Fatalf("EffectiveCost(direct-wan 100ms 3%% loss) = %s, want 85ms", got)
	}
	if got := EffectiveCost(Snapshot{Kind: "direct-wan", RTT: ms(100), LossRate: 0.10}); got != ms(155) {
		t.Fatalf("EffectiveCost(direct-wan 100ms 10%% loss) = %s, want 155ms", got)
	}
	// Soft loss capped at LossDegradePenalty (e.g. 29% at 50ms < DegradeLossMinRTT).
	if got := EffectiveCost(Snapshot{Kind: "direct-wan", RTT: ms(50), LossRate: 0.29}); got != ms(50)+TierBonusDirectWAN+ms(290) {
		t.Fatalf("EffectiveCost(direct-wan 50ms 29%% loss) = %s, want %s", got, ms(50)+TierBonusDirectWAN+ms(290))
	}
}

func TestReversibilityGrid(t *testing.T) {
	t.Parallel()
	kinds := []struct {
		tier Tier
		kind string
	}{
		{TierRelay, "relay"},
		{TierPeerRelay, "peer-relay"},
		{TierDirect, "direct-wan"},
		{TierDirect, "direct"},
	}
	rtts := []time.Duration{
		1 * time.Millisecond,
		15 * time.Millisecond,
		40 * time.Millisecond,
		100 * time.Millisecond,
		155 * time.Millisecond,
		193 * time.Millisecond,
		226 * time.Millisecond,
		234 * time.Millisecond,
		299 * time.Millisecond,
		300 * time.Millisecond,
		360 * time.Millisecond,
		499 * time.Millisecond,
		500 * time.Millisecond,
		650 * time.Millisecond,
	}
	lossRates := []float64{0, 0.05, 0.30}

	var grid []Snapshot
	for _, k := range kinds {
		for _, rtt := range rtts {
			for _, lossRate := range lossRates {
				grid = append(grid, Snapshot{
					Tier:     k.tier,
					Kind:     k.kind,
					RTT:      rtt,
					LossRate: lossRate,
				})
			}
		}
	}

	optCases := []SwitchOpts{
		{IgnoreDwell: true},
		{MinDwell: DefaultMinDwell, Elapsed: 0},
		{MinDwell: DefaultMinDwell, Elapsed: 5 * time.Second},
	}

	for _, opts := range optCases {
		for _, a := range grid {
			for _, b := range grid {
				ab := ShouldSwitch(a, b, opts)
				ba := ShouldSwitch(b, a, opts)
				if ab && ba {
					t.Fatalf("reversibility violated under %+v: both A->B and B->A true for A=%+v B=%+v", opts, a, b)
				}
				if ab && !a.IsLossDegraded() && b.RTT > 0 && EffectiveCost(b) >= EffectiveCost(a) {
					t.Fatalf("switch accepted without strict cost improvement under %+v: A=%+v (cost=%s) B=%+v (cost=%s)",
						opts, a, EffectiveCost(a), b, EffectiveCost(b))
				}
			}
		}
	}
}

func TestShouldSwitchDwellLateralAndKindHelper(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }

	// Lateral peer-relay -> peer-relay uses 20ms & 20% gate.
	curPR := Snapshot{Kind: "peer-relay", RTT: ms(100)}
	if ShouldSwitch(curPR, Snapshot{Kind: "peer-relay", RTT: ms(81)}, SwitchOpts{IgnoreDwell: true}) {
		t.Fatal("lateral peer-relay 19ms gain should be rejected")
	}
	if !ShouldSwitch(curPR, Snapshot{Kind: "peer-relay", RTT: ms(80)}, SwitchOpts{IgnoreDwell: true}) {
		t.Fatal("lateral peer-relay 20ms (20%) gain should be accepted")
	}

	// DefaultMinDwell applied when MinDwell <= 0.
	cur := Snapshot{Kind: "relay", RTT: ms(200)}
	cand := Snapshot{Kind: "direct-wan", RTT: ms(20)}
	if ShouldSwitch(cur, cand, SwitchOpts{Elapsed: 4 * time.Second}) {
		t.Fatal("should block before DefaultMinDwell when MinDwell is 0")
	}
	if !ShouldSwitch(cur, cand, SwitchOpts{Elapsed: DefaultMinDwell}) {
		t.Fatal("should allow at DefaultMinDwell")
	}

	// Emergency bypass on loss degradation and hard RTT.
	if !ShouldSwitch(Snapshot{Kind: "direct-wan", RTT: ms(120), LossDeg: true}, Snapshot{Kind: "relay", RTT: ms(120)}, SwitchOpts{Elapsed: ms(100)}) {
		t.Fatal("loss degradation should bypass dwell")
	}
	if !ShouldSwitch(Snapshot{Kind: "direct-wan", RTT: DegradeHardRTT}, Snapshot{Kind: "relay", RTT: ms(100)}, SwitchOpts{Elapsed: ms(100)}) {
		t.Fatal("hard RTT should bypass dwell")
	}

	// Unknown current RTT allows upward tier upgrade or escaping loss degradation.
	if !ShouldSwitch(Snapshot{Kind: "relay", RTT: 0}, Snapshot{Kind: "peer-relay", RTT: ms(100)}, SwitchOpts{IgnoreDwell: true}) {
		t.Fatal("unknown cur RTT should allow upward tier upgrade")
	}
	if ShouldSwitch(Snapshot{Kind: "peer-relay", RTT: 0}, Snapshot{Kind: "relay", RTT: ms(100)}, SwitchOpts{IgnoreDwell: true}) {
		t.Fatal("unknown cur RTT should not downgrade healthy peer-relay to relay")
	}
	if !ShouldSwitch(Snapshot{Kind: "peer-relay", RTT: 0, LossDeg: true}, Snapshot{Kind: "relay", RTT: ms(100)}, SwitchOpts{IgnoreDwell: true}) {
		t.Fatal("unknown cur RTT with LossDeg should allow downgrade to healthy relay")
	}

	// ShouldSwitchKind matches ShouldSwitch with IgnoreDwell: true.
	if !ShouldSwitchKind("direct-wan", ms(150), "peer-relay", ms(110)) {
		t.Fatal("ShouldSwitchKind(direct-wan 150ms -> peer-relay 110ms) = false, want true")
	}
	if ShouldSwitchKind("peer-relay", ms(110), "direct-wan", ms(150)) {
		t.Fatal("ShouldSwitchKind(peer-relay 110ms -> direct-wan 150ms) = true, want false")
	}
}
