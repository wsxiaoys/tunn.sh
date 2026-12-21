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
	if got := effectiveCost(pathSnapshot{Tier: pathPeerRelay, RTT: ms(100)}); got != ms(85) {
		t.Fatalf("effectiveCost(peer-relay 100ms) = %s, want 85ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathRelay, RTT: ms(100)}); got != ms(100) {
		t.Fatalf("effectiveCost(relay 100ms) = %s, want 100ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathRelay, Kind: "direct-wan", RTT: ms(100)}); got != ms(25) {
		t.Fatalf("effectiveCost(kind=direct-wan 100ms) = %s, want 25ms", got)
	}
	if got := effectiveCost(pathSnapshot{Tier: pathDirect, RTT: ms(100), LossDeg: true}); got != ms(325) {
		t.Fatalf("effectiveCost(direct 100ms lossDeg) = %s, want 325ms", got)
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
	tiers := []pathTier{pathRelay, pathPeerRelay, pathDirect}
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
	losses := []bool{false, true}

	var grid []pathSnapshot
	for _, tier := range tiers {
		for _, rtt := range rtts {
			for _, loss := range losses {
				grid = append(grid, pathSnapshot{
					Tier:    tier,
					RTT:     rtt,
					LossDeg: loss,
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
			name: "low-rtt-relay-1ms-accepts-healthy-direct-wan-36ms-carryover",
			cur:  pathSnapshot{Tier: pathRelay, Kind: "relay", RTT: ms(1)},
			cand: pathSnapshot{Tier: pathDirect, Kind: "direct-wan", RTT: ms(36)},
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
