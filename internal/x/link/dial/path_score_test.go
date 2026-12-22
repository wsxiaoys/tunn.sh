package dial

import (
	"testing"
	"time"
)

func TestPathScoreTierBonusesAndEffectiveCost(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }

	if got := effectiveCost(pathSnapshot{Tier: pathDirect, RTT: ms(100)}); got != ms(25) {
		t.Fatalf("effectiveCost(direct 100ms) = %s, want 25ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathDirect, Kind: "direct", RTT: ms(100)}); got != ms(25) {
		t.Fatalf("effectiveCost(kind=direct 100ms) = %s, want 25ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(100)}); got != ms(70) {
		t.Fatalf("effectiveCost(direct-wan 100ms) = %s, want 70ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathPeerRelay, RTT: ms(100)}); got != ms(75) {
		t.Fatalf("effectiveCost(peer-relay 100ms) = %s, want 75ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathRelay, RTT: ms(100)}); got != ms(100) {
		t.Fatalf("effectiveCost(relay 100ms) = %s, want 100ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathRelay, Kind: "direct-wan", RTT: ms(100)}); got != ms(70) {
		t.Fatalf("effectiveCost(kind=direct-wan 100ms) = %s, want 70ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathDirect, RTT: ms(100), LossDeg: true}); got != ms(325) {
		t.Fatalf("effectiveCost(direct 100ms lossDeg) = %s, want 325ms", got)
	}
	// Soft-loss penalty: <3% adds 0, 3% -> +30ms, 5% -> +50ms, 10% -> +100ms.
	if got := effectiveCost(pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(100), LossRate: 0.02}); got != ms(70) {
		t.Fatalf("effectiveCost(direct-wan 100ms 2%% loss) = %s, want 70ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(100), LossRate: 0.03}); got != ms(100) {
		t.Fatalf("effectiveCost(direct-wan 100ms 3%% loss) = %s, want 100ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(100), LossRate: 0.05}); got != ms(120) {
		t.Fatalf("effectiveCost(direct-wan 100ms 5%% loss) = %s, want 120ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(100), LossRate: 0.10}); got != ms(170) {
		t.Fatalf("effectiveCost(direct-wan 100ms 10%% loss) = %s, want 170ms", got)
	}
	if !(pathSnapshot{Tier: pathDirect, RTT: ms(100), LossRate: DirectDegradeLossRate}).isLossDegraded() {
		t.Fatal("expected loss rate 0.25 at 100ms RTT to count as loss-degraded")
	}
	if (pathSnapshot{Tier: pathDirect, RTT: ms(20), LossRate: DirectDegradeLossRate}).isLossDegraded() {
		t.Fatal("moderate loss at 20ms (<100ms) should not trigger loss-degraded")
	}
	if !(pathSnapshot{Tier: pathDirect, RTT: ms(20), LossRate: DirectDegradeSevereLossRate}).isLossDegraded() {
		t.Fatal("severe loss >=0.30 should trigger loss-degraded regardless of RTT")
	}
}

// TestPathScoreReversibilityGrid proves the core anti-ping-pong invariant: for
// any pair of paths (A, B) across all tiers, RTTs, and dwell timings,
// shouldSwitch(A -> B) and shouldSwitch(B -> A) can never both be true.
func TestPathScoreReversibilityGrid(t *testing.T) {
	t.Parallel()
	kinds := []struct {
		tier pathTier
		kind string
	}{
		{pathRelay, "relay"},
		{pathPeerRelay, "peer-relay"},
		{pathDirect, "direct-wan"},
		{pathDirect, "direct"},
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

	var grid []pathSnapshot
	for _, k := range kinds {
		for _, rtt := range rtts {
			for _, lossRate := range lossRates {
				grid = append(grid, pathSnapshot{
					Tier:     k.tier,
					Kind:     k.kind,
					RTT:      rtt,
					LossRate: lossRate,
				})
			}
		}
	}

	optCases := []switchOpts{
		{IgnoreDwell: true},
		{MinDwell: DefaultMinDwell, Elapsed: 0},
		{MinDwell: DefaultMinDwell, Elapsed: 5 * time.Second},
	}

	for _, opts := range optCases {
		for _, a := range grid {
			for _, b := range grid {
				ab := shouldSwitch(a, b, opts)
				ba := shouldSwitch(b, a, opts)
				if ab && ba {
					t.Fatalf("reversibility violated under %+v: both A->B and B->A true for A=%+v B=%+v", opts, a, b)
				}
				if ab && !a.isLossDegraded() && b.RTT > 0 && effectiveCost(b) >= effectiveCost(a) {
					t.Fatalf("switch accepted without strict cost improvement under %+v: A=%+v (cost=%s) B=%+v (cost=%s)",
						opts, a, effectiveCost(a), b, effectiveCost(b))
				}
			}
		}
	}
}

// TestPathScoreRealWorldDialProbeCases reproduces the real multi-node RTT
// scenarios from 1.5.0 (1314) diagnostics and pins non-oscillating decisions.
func TestPathScoreRealWorldDialProbeCases(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	noDwell := switchOpts{IgnoreDwell: true}

	cases := []struct {
		name string
		cur  pathSnapshot
		cand pathSnapshot
		opts switchOpts
		want bool
	}{
		{
			name: "low-rtt-relay-1ms-accepts-healthy-direct-wan-5ms-carryover",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(1)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(5)},
			opts: noDwell,
			want: true,
		},
		{
			name: "low-rtt-relay-1ms-rejects-slower-direct-wan-36ms",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(1)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(36)},
			opts: noDwell,
			want: false,
		},
		{
			name: "low-rtt-relay-1ms-accepts-lan-direct-36ms",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(1)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct", RTT: ms(36)},
			opts: noDwell,
			want: true,
		},
		{
			name: "soft-loss-5pct-direct-wan-loses-to-clean-peer-relay-same-rtt",
			cur:  pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(80), LossRate: 0.05},
			cand: pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(80)},
			opts: noDwell,
			want: true,
		},
		{
			name: "clean-direct-wan-150ms-switches-to-faster-amp-peer-relay-110ms",
			cur:  pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(150)},
			cand: pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(110)},
			opts: noDwell,
			want: true,
		},
		{
			name: "node3-peer-relay-193ms-rejects-226ms-direct-wan",
			cur:  pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(193)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(226)},
			opts: noDwell,
			want: false,
		},
		{
			name: "node3-peer-relay-193ms-accepts-155ms-direct-wan",
			cur:  pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(193)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(155)},
			opts: noDwell,
			want: true,
		},
		{
			name: "node3-relay-234ms-accepts-193ms-peer-relay",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(234)},
			cand: pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(193)},
			opts: noDwell,
			want: true,
		},
		{
			name: "300ms-boundary-direct-wan-does-not-oscillate-with-234ms-relay",
			cur:  pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(300)},
			cand: pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(234)},
			opts: noDwell,
			want: false,
		},
		{
			name: "300ms-boundary-234ms-relay-rejects-300ms-direct-wan",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(234)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(300)},
			opts: noDwell,
			want: false,
		},
		{
			name: "loss-degraded-direct-120ms-loses-to-healthy-relay-120ms",
			cur:  pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(120), LossDeg: true},
			cand: pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(120)},
			opts: noDwell,
			want: true,
		},
		{
			name: "loss-degraded-direct-120ms-loses-to-healthy-peer-relay-150ms",
			cur:  pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(120), LossDeg: true},
			cand: pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(150)},
			opts: noDwell,
			want: true,
		},
		{
			name: "recovery-probe-with-packet-loss-rejected",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(150)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(20), LossDeg: true},
			opts: noDwell,
			want: false,
		},
		{
			name: "recovery-probe-with-severe-loss-rate-rejected",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(150)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(20), LossRate: 0.35},
			opts: noDwell,
			want: false,
		},
		{
			name: "port-hop-same-tier-clean-hop-accepted",
			cur:  pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(400)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(60)},
			opts: noDwell,
			want: true,
		},
		{
			name: "port-hop-above-soft-threshold-rejected",
			cur:  pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(500)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: DirectDegradeRTTThreshold},
			opts: noDwell,
			want: false,
		},
		{
			name: "hard-rtt-ceiling-candidate-rejected-from-healthy-path",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(200)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: DirectDegradeHardRTT},
			opts: noDwell,
			want: false,
		},
		{
			name: "hard-rtt-ceiling-candidate-allowed-when-current-far-worse",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(700)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: DirectDegradeHardRTT},
			opts: noDwell,
			want: true,
		},
		{
			name: "loss-degraded-peer-relay-120ms-downgrades-to-healthy-relay-120ms",
			cur:  pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(120), LossDeg: true},
			cand: pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(120)},
			opts: switchOpts{MinDwell: DefaultMinDwell, Elapsed: 100 * time.Millisecond},
			want: true,
		},
		{
			name: "loss-degraded-peer-relay-120ms-switches-to-alternate-peer-relay-150ms",
			cur:  pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(120), LossDeg: true},
			cand: pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(150)},
			opts: switchOpts{MinDwell: DefaultMinDwell, Elapsed: 100 * time.Millisecond},
			want: true,
		},
		{
			name: "loss-degraded-peer-relay-120ms-switches-to-direct-150ms",
			cur:  pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(120), LossDeg: true},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(150)},
			opts: switchOpts{MinDwell: DefaultMinDwell, Elapsed: 100 * time.Millisecond},
			want: true,
		},
		{
			name: "loss-degraded-peer-relay-unknown-rtt-switches-to-healthy-relay",
			cur:  pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: 0, LossDeg: true},
			cand: pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(100)},
			opts: noDwell,
			want: true,
		},
		{
			name: "loss-degraded-peer-relay-unknown-rtt-switches-to-alternate-peer-relay",
			cur:  pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: 0, LossDeg: true},
			cand: pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(100)},
			opts: noDwell,
			want: true,
		},
		{
			name: "lossy-peer-relay-candidate-rejected-from-relay",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(200)},
			cand: pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(50), LossDeg: true},
			opts: noDwell,
			want: false,
		},
		{
			name: "lossy-peer-relay-candidate-rejected-from-degraded-peer-relay",
			cur:  pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(150), LossDeg: true},
			cand: pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(50), LossDeg: true},
			opts: noDwell,
			want: false,
		},
		{
			name: "lossy-direct-candidate-rejected-from-degraded-peer-relay",
			cur:  pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(150), LossDeg: true},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(30), LossDeg: true},
			opts: noDwell,
			want: false,
		},
		{
			name: "lossy-peer-relay-candidate-rejected-from-degraded-direct",
			cur:  pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(150), LossDeg: true},
			cand: pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: ms(50), LossDeg: true},
			opts: noDwell,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldSwitch(tc.cur, tc.cand, tc.opts); got != tc.want {
				t.Fatalf("shouldSwitch(%+v -> %+v) = %v, want %v", tc.cur, tc.cand, got, tc.want)
			}
			if tc.want && shouldSwitch(tc.cand, tc.cur, tc.opts) {
				t.Fatalf("reverse switch(%+v -> %+v) also returned true", tc.cand, tc.cur)
			}
		})
	}
}

func TestPathScoreMinDwellAndEmergencyBypass(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }

	cur := pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(200)}
	cand := pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(20)}

	// Blocked before DefaultMinDwell (5s) elapses.
	if shouldSwitch(cur, cand, switchOpts{MinDwell: DefaultMinDwell, Elapsed: 4900 * time.Millisecond}) {
		t.Fatal("expected shouldSwitch to respect DefaultMinDwell before 5s")
	}
	// Permitted once 5s elapses.
	if !shouldSwitch(cur, cand, switchOpts{MinDwell: DefaultMinDwell, Elapsed: DefaultMinDwell}) {
		t.Fatal("expected shouldSwitch to allow switch at DefaultMinDwell")
	}

	// Emergency bypass: confirmed loss degradation ignores minDwell.
	lossCur := pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(120), LossDeg: true}
	if !shouldSwitch(lossCur, pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(120)}, switchOpts{MinDwell: DefaultMinDwell, Elapsed: 100 * time.Millisecond}) {
		t.Fatal("expected loss degradation to bypass minDwell")
	}

	// Emergency bypass: RTT >= DirectDegradeHardRTT (500ms) ignores minDwell.
	hardCur := pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: DirectDegradeHardRTT}
	if !shouldSwitch(hardCur, pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(100)}, switchOpts{MinDwell: DefaultMinDwell, Elapsed: 100 * time.Millisecond}) {
		t.Fatal("expected hard RTT ceiling to bypass minDwell")
	}
}
