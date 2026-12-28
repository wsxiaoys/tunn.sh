package pathscore

import (
	"math"
	"testing"
	"time"
)

func TestDegradeTracker(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }

	t.Run("lazy_anchor_and_live_snapshot_sub_rtt_burst", func(t *testing.T) {
		tr := NewDegradeTracker(DegradeConfig{
			InitialRTT: ms(150),
			LazyAnchor: true,
		})
		if tr.BaselineRTT() != ms(150) {
			t.Fatalf("initial baselineRTT = %v, want 150ms", tr.BaselineRTT())
		}

		// First Sample anchors without evaluating.
		ev := tr.Sample(ConnStats{SmoothedRTT: ms(150), PacketsSent: 20, PacketsReceived: 20})
		if ev.Evaluated || ev.Suspect || ev.Trigger || ev.LossRate != 0 || ev.RTT != ms(150) {
			t.Fatalf("anchor sample = %+v, want unevaluated 150ms/0", ev)
		}

		// Sub-RTT burst inspected via LiveSnapshot must not advance window or poison loss.
		rtt, loss := tr.LiveSnapshot(ConnStats{SmoothedRTT: ms(160), PacketsSent: 32, PacketsReceived: 20})
		if rtt != ms(160) || loss != 0 {
			t.Fatalf("LiveSnapshot = (%v, %v), want (160ms, 0)", rtt, loss)
		}

		// ACKs arrive before next Sample -> healthy window.
		ev = tr.Sample(ConnStats{SmoothedRTT: ms(140), PacketsSent: 32, PacketsReceived: 32})
		if !ev.Evaluated || !ev.Healthy || ev.Suspect || ev.Trigger || ev.LossRate != 0 {
			t.Fatalf("post-ACK sample = %+v, want healthy", ev)
		}
		if tr.BaselineRTT() != ms(140) {
			t.Fatalf("baselineRTT = %v, want 140ms", tr.BaselineRTT())
		}
	})

	t.Run("silent_blackhole_requires_confirm_windows_and_clears_on_idle_recv", func(t *testing.T) {
		tr := NewDegradeTracker(DegradeConfig{InitialRTT: ms(50), LazyAnchor: true})
		tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 20, PacketsReceived: 20})

		// First silent window: Suspect & Silent, but LossRate stays 0 until confirmed.
		ev1 := tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 30, PacketsReceived: 20})
		if !ev1.Evaluated || !ev1.Suspect || !ev1.Silent || ev1.SilentConfirmed || ev1.LossDegraded || ev1.Trigger || ev1.LossRate != 0 {
			t.Fatalf("first silent window = %+v, want unconfirmed silent with loss=0", ev1)
		}

		// Idle tick with inbound progress clears silent + suspect state.
		evIdle := tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 32, PacketsReceived: 32})
		if evIdle.Evaluated || evIdle.Trigger || evIdle.LossRate != 0 {
			t.Fatalf("idle recovery = %+v, want skipped/0", evIdle)
		}
		if tr.SilentWindows() != 0 || tr.SilentConfirmed() || tr.SuspectWindows() != 0 {
			t.Fatalf("silent state not cleared: silent=%d confirmed=%v suspect=%d",
				tr.SilentWindows(), tr.SilentConfirmed(), tr.SuspectWindows())
		}

		// Two consecutive genuinely silent windows confirm loss=1.0 and trigger.
		evA := tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 45, PacketsReceived: 32})
		if !evA.Silent || evA.SilentConfirmed || evA.LossDegraded || evA.LossRate != 0 || evA.Trigger {
			t.Fatalf("silent A = %+v, want unconfirmed silent", evA)
		}
		evB := tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 60, PacketsReceived: 32})
		if !evB.Silent || !evB.SilentConfirmed || !evB.LossDegraded || evB.LossRate != 1.0 || !evB.Trigger {
			t.Fatalf("silent B = %+v, want confirmed silent trigger with loss=1.0", evB)
		}

		// LiveSnapshot observing inbound progress clears confirmed silent state and loss.
		_, loss := tr.LiveSnapshot(ConnStats{SmoothedRTT: ms(50), PacketsSent: 60, PacketsReceived: 60})
		if loss != 0 || tr.SilentWindows() != 0 || tr.SilentConfirmed() || tr.SuspectWindows() != 0 {
			t.Fatalf("LiveSnapshot recovery: loss=%v silent=%d confirmed=%v suspect=%d",
				loss, tr.SilentWindows(), tr.SilentConfirmed(), tr.SuspectWindows())
		}
	})

	t.Run("low_traffic_accumulation_preserves_recv_delta", func(t *testing.T) {
		var tr DegradeTracker
		tr.Anchor(ConnStats{PacketsSent: 0, PacketsReceived: 0}, ms(30))

		// 4 packets sent + 4 received (< MinPackets): skipped, must not advance prevRecv.
		ev1 := tr.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 4, PacketsReceived: 4})
		if ev1.Evaluated {
			t.Fatalf("low traffic tick 1 = %+v, want skipped", ev1)
		}
		// Next 4 packets sent, ACKs not yet back: accumulated window [0..8] saw 4 recv -> not silent.
		ev2 := tr.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 8, PacketsReceived: 4})
		if !ev2.Evaluated || ev2.Silent || ev2.Suspect {
			t.Fatalf("accumulated tick 2 = %+v, want healthy non-silent", ev2)
		}
	})

	t.Run("counter_reset_and_loss_clamping", func(t *testing.T) {
		var tr DegradeTracker
		tr.Anchor(ConnStats{PacketsSent: 100, PacketsLost: 10, PacketsReceived: 90}, ms(40))

		// PacketsSent decreases -> re-anchors and skips.
		ev := tr.Sample(ConnStats{SmoothedRTT: ms(600), PacketsSent: 20, PacketsLost: 10, PacketsReceived: 15})
		if ev.Evaluated || ev.Suspect || tr.prevSent != 20 || tr.prevLost != 10 || tr.prevRecv != 15 {
			t.Fatalf("counter reset = %+v prev=(%d,%d,%d)", ev, tr.prevSent, tr.prevLost, tr.prevRecv)
		}

		// PacketsLost decreases while PacketsSent advances -> deltaLost clamped to 0.
		ev = tr.Sample(ConnStats{SmoothedRTT: ms(40), PacketsSent: 40, PacketsLost: 2, PacketsReceived: 35})
		if !ev.Evaluated || !ev.Healthy || ev.LossRate != 0 {
			t.Fatalf("backwards PacketsLost = %+v, want healthy 0 loss", ev)
		}
	})

	t.Run("custom_min_packets_confirm_windows_and_reset_suspect", func(t *testing.T) {
		tr := NewDegradeTracker(DegradeConfig{
			MinPackets:     4,
			ConfirmWindows: 3,
		})
		for i := 1; i <= 2; i++ {
			ev := tr.Sample(ConnStats{
				SmoothedRTT: ms(600),
				PacketsSent: uint64(i * 4),
			})
			if !ev.Evaluated || !ev.Suspect || ev.Trigger {
				t.Fatalf("window %d = %+v, want suspect/no-trigger", i, ev)
			}
		}
		tr.ResetSuspect()
		if tr.SuspectWindows() != 0 {
			t.Fatalf("SuspectWindows after ResetSuspect = %d, want 0", tr.SuspectWindows())
		}
	})

	t.Run("rtt_fallback_to_min_and_initial", func(t *testing.T) {
		tr := NewDegradeTracker(DegradeConfig{InitialRTT: ms(80), LazyAnchor: true})
		rtt, _ := tr.LiveSnapshot(ConnStats{})
		if rtt != ms(80) {
			t.Fatalf("zero stats fallback = %v, want 80ms", rtt)
		}
		rtt, _ = tr.LiveSnapshot(ConnStats{MinRTT: ms(55)})
		if rtt != ms(55) {
			t.Fatalf("MinRTT fallback = %v, want 55ms", rtt)
		}
		// High initialRTT (>= DegradeHardRTT) does not seed baselineRTT.
		trHigh := NewDegradeTracker(DegradeConfig{InitialRTT: DegradeHardRTT, LazyAnchor: true})
		if trHigh.BaselineRTT() != 0 {
			t.Fatalf("hard initialRTT baseline = %v, want 0", trHigh.BaselineRTT())
		}
	})

	t.Run("zero_value_live_snapshot_clears_confirmed_silent_on_inbound", func(t *testing.T) {
		var tr DegradeTracker
		// Establish sawRecv with a healthy window.
		tr.Sample(ConnStats{SmoothedRTT: ms(20), PacketsSent: 10, PacketsReceived: 10})
		// Two consecutive silent windows confirm silent blackhole (loss=1.0).
		tr.Sample(ConnStats{SmoothedRTT: ms(20), PacketsSent: 20, PacketsReceived: 10})
		ev := tr.Sample(ConnStats{SmoothedRTT: ms(20), PacketsSent: 30, PacketsReceived: 10})
		if !ev.Trigger || !ev.LossDegraded || ev.LossRate != 1.0 {
			t.Fatalf("second silent window = %+v, want Trigger=true LossDegraded=true LossRate=1.0", ev)
		}
		// Inbound progress observed via LiveSnapshot clears confirmed silent state.
		_, loss := tr.LiveSnapshot(ConnStats{SmoothedRTT: ms(20), PacketsSent: 30, PacketsReceived: 12})
		if loss != 0 || tr.SilentWindows() != 0 || tr.SilentConfirmed() || tr.SuspectWindows() != 0 {
			t.Fatalf("LiveSnapshot did not clear silent state: loss=%v silent=%d confirmed=%v suspect=%d",
				loss, tr.SilentWindows(), tr.SilentConfirmed(), tr.SuspectWindows())
		}
	})

	t.Run("carry_prev_window_delayed_loss_in_small_followup_tick", func(t *testing.T) {
		tr := NewDegradeTracker(DegradeConfig{
			LazyAnchor:          true,
			CarryPrevWindowLoss: true,
		})
		tr.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 10, PacketsReceived: 10})

		// Window 1: 10 packets sent, 0 losses declared yet -> healthy, carried.
		ev1 := tr.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 20, PacketsLost: 0, PacketsReceived: 18})
		if !ev1.Evaluated || !ev1.Healthy || ev1.Suspect {
			t.Fatalf("window 1 = %+v, want healthy", ev1)
		}

		// Small follow-up tick (deltaSent=2 < MinPackets) with loss below threshold (2/12 = 16.7%):
		// must NOT trigger or advance window counters.
		evLow := tr.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 22, PacketsLost: 2, PacketsReceived: 19})
		if evLow.Evaluated || evLow.Suspect || evLow.LossDegraded {
			t.Fatalf("below-threshold carry tick = %+v, want unevaluated", evLow)
		}

		// Delayed loss reaches 4/12 (33.3% >= DegradeSevereLossRate): must trigger on combined window.
		evCarry := tr.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 22, PacketsLost: 4, PacketsReceived: 20})
		wantRate := 4.0 / 12.0
		if !evCarry.Evaluated || !evCarry.Suspect || !evCarry.LossDegraded || math.Abs(evCarry.LossRate-wantRate) > 1e-9 {
			t.Fatalf("carry trigger = %+v, want Evaluated/Suspect/LossDegraded rate=%v", evCarry, wantRate)
		}

		// Carried counters were cleared on trigger so another small tick with no new loss does not double-count.
		evNext := tr.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 24, PacketsLost: 4, PacketsReceived: 22})
		if evNext.Evaluated || evNext.Suspect {
			t.Fatalf("post-carry tick = %+v, want unevaluated", evNext)
		}
	})

	t.Run("carry_prev_window_disabled_by_default", func(t *testing.T) {
		tr := NewDegradeTracker(DegradeConfig{LazyAnchor: true})
		tr.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 10, PacketsReceived: 10})
		tr.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 20, PacketsLost: 0, PacketsReceived: 18})

		// With CarryPrevWindowLoss=false, small follow-up tick with 4 delayed losses is skipped.
		ev := tr.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 22, PacketsLost: 4, PacketsReceived: 20})
		if ev.Evaluated || ev.Suspect || ev.LossDegraded {
			t.Fatalf("carry disabled tick = %+v, want unevaluated", ev)
		}
	})

	t.Run("carry_prev_window_moderate_loss_respects_rtt_gate_and_full_window_combo", func(t *testing.T) {
		tr := NewDegradeTracker(DegradeConfig{
			LazyAnchor:          true,
			CarryPrevWindowLoss: true,
		})
		tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 0, PacketsReceived: 10})

		// Window 1: 40 sent, 11 lost (27.5%) at 50ms (< 100ms gate, < 30% severe) -> healthy, carried.
		ev1 := tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 40, PacketsLost: 11, PacketsReceived: 39})
		if !ev1.Evaluated || !ev1.Healthy || ev1.LossDegraded {
			t.Fatalf("window 1 = %+v, want healthy at low RTT", ev1)
		}

		// Window 2: 10 sent, 2 lost (20% alone < 25%) at 120ms (>= 100ms gate).
		// Combined: 13/50 = 26% >= 25% -> must mark LossDegraded with combined rate.
		ev2 := tr.Sample(ConnStats{SmoothedRTT: ms(120), PacketsSent: 50, PacketsLost: 13, PacketsReceived: 47})
		wantRate := 13.0 / 50.0
		if !ev2.Evaluated || !ev2.Suspect || !ev2.LossDegraded || math.Abs(ev2.LossRate-wantRate) > 1e-9 {
			t.Fatalf("combined full window = %+v, want LossDegraded rate=%v", ev2, wantRate)
		}
	})

	t.Run("carry_prev_window_interacts_cleanly_with_silent_blackhole", func(t *testing.T) {
		tr := NewDegradeTracker(DegradeConfig{
			LazyAnchor:          true,
			CarryPrevWindowLoss: true,
		})
		tr.Sample(ConnStats{SmoothedRTT: ms(40), PacketsSent: 10, PacketsReceived: 10})

		// Window 1 silent (10 sent, 0 recv): Suspect & Silent, not yet confirmed; carries 10 sent.
		ev1 := tr.Sample(ConnStats{SmoothedRTT: ms(40), PacketsSent: 20, PacketsLost: 0, PacketsReceived: 10})
		if !ev1.Evaluated || !ev1.Silent || ev1.SilentConfirmed || ev1.LossDegraded || ev1.Trigger {
			t.Fatalf("silent window 1 = %+v, want unconfirmed silent", ev1)
		}

		// Window 2 silent (10 more sent, still 0 recv): confirms silent blackhole with loss=1.0 and clears carry.
		ev2 := tr.Sample(ConnStats{SmoothedRTT: ms(40), PacketsSent: 30, PacketsLost: 0, PacketsReceived: 10})
		if !ev2.Evaluated || !ev2.Silent || !ev2.SilentConfirmed || !ev2.LossDegraded || !ev2.Trigger || ev2.LossRate != 1.0 {
			t.Fatalf("silent window 2 = %+v, want confirmed silent trigger", ev2)
		}
		if tr.prevWinSent != 0 || tr.prevWinLost != 0 {
			t.Fatalf("carried counters after confirmed silent = (%d,%d), want (0,0)", tr.prevWinSent, tr.prevWinLost)
		}

		// Also verify silent window 1 followed by delayed loss declaration in small follow-up tick
		// with inbound ACK clears silent state and confirms degradation via 2nd suspect window.
		tr.Anchor(ConnStats{PacketsSent: 10, PacketsReceived: 10}, ms(40))
		evS1 := tr.Sample(ConnStats{SmoothedRTT: ms(40), PacketsSent: 20, PacketsLost: 0, PacketsReceived: 10})
		if !evS1.Silent || evS1.Trigger {
			t.Fatalf("silent S1 = %+v, want unconfirmed silent", evS1)
		}
		evDelayed := tr.Sample(ConnStats{SmoothedRTT: ms(40), PacketsSent: 22, PacketsLost: 5, PacketsReceived: 12})
		if !evDelayed.Evaluated || !evDelayed.Suspect || !evDelayed.LossDegraded || !evDelayed.Trigger || evDelayed.Silent {
			t.Fatalf("delayed loss after silent = %+v, want Trigger+LossDegraded non-silent", evDelayed)
		}
		if tr.SilentWindows() != 0 || tr.SilentConfirmed() {
			t.Fatalf("silent state after inbound ACK = (%d, %v), want (0, false)", tr.SilentWindows(), tr.SilentConfirmed())
		}
	})

	t.Run("reset_anchor_and_counter_reset_clear_carried_state", func(t *testing.T) {
		tr := NewDegradeTracker(DegradeConfig{
			InitialRTT:          ms(50),
			LazyAnchor:          true,
			CarryPrevWindowLoss: true,
		})
		tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 10, PacketsReceived: 10})
		// Populate carried window (10 sent, 0 lost).
		tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 20, PacketsLost: 0, PacketsReceived: 20})
		if tr.prevWinSent != 10 {
			t.Fatalf("prevWinSent = %d, want 10", tr.prevWinSent)
		}

		// Anchor clears carried state so a subsequent small loss tick does not trigger.
		tr.Anchor(ConnStats{PacketsSent: 20, PacketsLost: 0, PacketsReceived: 20}, ms(40))
		if tr.prevWinSent != 0 || tr.prevWinLost != 0 {
			t.Fatalf("carried counters after Anchor = (%d,%d), want (0,0)", tr.prevWinSent, tr.prevWinLost)
		}
		ev := tr.Sample(ConnStats{SmoothedRTT: ms(40), PacketsSent: 22, PacketsLost: 4, PacketsReceived: 22})
		if ev.Evaluated || ev.Suspect {
			t.Fatalf("small tick after Anchor = %+v, want unevaluated", ev)
		}

		// Re-populate carried window, then Reset clears everything and restores LazyAnchor + InitialRTT.
		tr.Sample(ConnStats{SmoothedRTT: ms(40), PacketsSent: 30, PacketsLost: 0, PacketsReceived: 30})
		if tr.prevWinSent == 0 {
			t.Fatal("expected carried window to be populated before Reset")
		}
		tr.Reset()
		if tr.prevWinSent != 0 || tr.prevWinLost != 0 || tr.anchored || tr.BaselineRTT() != ms(50) || tr.SuspectWindows() != 0 || tr.SilentWindows() != 0 {
			t.Fatalf("state after Reset: prevWin=(%d,%d) anchored=%v base=%v suspect=%d silent=%d",
				tr.prevWinSent, tr.prevWinLost, tr.anchored, tr.BaselineRTT(), tr.SuspectWindows(), tr.SilentWindows())
		}
		// First sample after Reset re-anchors lazily.
		evReanchor := tr.Sample(ConnStats{SmoothedRTT: ms(35), PacketsSent: 100, PacketsLost: 50, PacketsReceived: 50})
		if evReanchor.Evaluated || evReanchor.Suspect {
			t.Fatalf("re-anchor sample after Reset = %+v, want unevaluated", evReanchor)
		}

		// Re-populate carried window, then counter reset (PacketsSent decreases) clears carried state.
		tr.Sample(ConnStats{SmoothedRTT: ms(35), PacketsSent: 110, PacketsLost: 50, PacketsReceived: 60})
		if tr.prevWinSent != 10 {
			t.Fatalf("prevWinSent before counter reset = %d, want 10", tr.prevWinSent)
		}
		tr.Sample(ConnStats{SmoothedRTT: ms(35), PacketsSent: 5, PacketsLost: 0, PacketsReceived: 5})
		if tr.prevWinSent != 0 || tr.prevWinLost != 0 {
			t.Fatalf("carried counters after counter reset = (%d,%d), want (0,0)", tr.prevWinSent, tr.prevWinLost)
		}
	})

	t.Run("transient_spike_recovery_idle_preserves_suspect_and_zero_recv_no_false_silent", func(t *testing.T) {
		var tr DegradeTracker
		tr.Anchor(ConnStats{PacketsSent: 0, PacketsLost: 0}, 0)

		// Healthy window sets baselineRTT = 40ms.
		ev := tr.Sample(ConnStats{SmoothedRTT: ms(40), PacketsSent: 25, PacketsLost: 0})
		if !ev.Evaluated || !ev.Healthy || tr.BaselineRTT() != ms(40) {
			t.Fatalf("healthy window = %+v baseline=%v", ev, tr.BaselineRTT())
		}

		// 1st suspect window (40% severe loss).
		ev = tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 50, PacketsLost: 10})
		if !ev.Suspect || ev.Trigger || tr.SuspectWindows() != 1 {
			t.Fatalf("1st suspect = %+v suspectWindows=%d", ev, tr.SuspectWindows())
		}

		// Idle tick while suspectWindows==1 must not reset or trigger.
		ev = tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 50, PacketsLost: 10})
		if ev.Evaluated || ev.Trigger || tr.SuspectWindows() != 1 {
			t.Fatalf("idle after suspect = %+v suspectWindows=%d", ev, tr.SuspectWindows())
		}

		// Healthy recovery window resets suspectWindows and improves baselineRTT.
		ev = tr.Sample(ConnStats{SmoothedRTT: ms(25), PacketsSent: 75, PacketsLost: 10})
		if ev.Suspect || ev.Trigger || tr.SuspectWindows() != 0 || tr.BaselineRTT() != ms(25) {
			t.Fatalf("recovery = %+v suspect=%d base=%v", ev, tr.SuspectWindows(), tr.BaselineRTT())
		}

		// Synthetic PacketsReceived==0 throughout never false-triggers silent blackhole.
		var zeroRecv DegradeTracker
		zeroRecv.Anchor(ConnStats{PacketsSent: 10, PacketsReceived: 0}, ms(20))
		ev1 := zeroRecv.Sample(ConnStats{SmoothedRTT: ms(20), PacketsSent: 30, PacketsReceived: 0})
		ev2 := zeroRecv.Sample(ConnStats{SmoothedRTT: ms(20), PacketsSent: 50, PacketsReceived: 0})
		if ev1.Suspect || ev1.Silent || ev2.Suspect || ev2.Silent || ev2.Trigger {
			t.Fatalf("zero PacketsReceived false-triggered: ev1=%+v ev2=%+v", ev1, ev2)
		}
	})

	t.Run("two_window_nonsilent_trigger_and_latest_rtt_fallback", func(t *testing.T) {
		// 1. Severe loss (30% at low 30ms RTT) requires 2 consecutive windows to trigger.
		var sev DegradeTracker
		sev.Anchor(ConnStats{PacketsSent: 0, PacketsReceived: 10}, ms(30))
		ev1 := sev.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 30, PacketsLost: 9, PacketsReceived: 31})
		if !ev1.Evaluated || !ev1.Suspect || !ev1.LossDegraded || ev1.Trigger {
			t.Fatalf("severe loss window 1 = %+v, want suspect/lossDegraded without trigger", ev1)
		}
		ev2 := sev.Sample(ConnStats{SmoothedRTT: ms(30), PacketsSent: 60, PacketsLost: 18, PacketsReceived: 52})
		if !ev2.Evaluated || !ev2.Suspect || !ev2.LossDegraded || !ev2.Trigger {
			t.Fatalf("severe loss window 2 = %+v, want Trigger=true", ev2)
		}

		// 2. Moderate loss (25%) using LatestRTT with SmoothedRTT==0:
		// healthy below DegradeLossMinRTT (80ms), 2-window trigger at DegradeLossMinRTT (100ms).
		var mod DegradeTracker
		mod.Anchor(ConnStats{PacketsSent: 0, PacketsReceived: 10}, ms(40))
		evLow := mod.Sample(ConnStats{LatestRTT: ms(80), PacketsSent: 20, PacketsLost: 5, PacketsReceived: 25})
		if !evLow.Evaluated || !evLow.Healthy || evLow.LossDegraded || evLow.Trigger || evLow.RTT != ms(80) {
			t.Fatalf("moderate loss below RTT gate = %+v, want healthy with RTT=80ms", evLow)
		}
		evM1 := mod.Sample(ConnStats{LatestRTT: ms(100), PacketsSent: 40, PacketsLost: 10, PacketsReceived: 40})
		if !evM1.Evaluated || !evM1.Suspect || !evM1.LossDegraded || evM1.Trigger || evM1.RTT != ms(100) {
			t.Fatalf("moderate loss window 1 = %+v, want suspect/lossDegraded RTT=100ms", evM1)
		}
		evM2 := mod.Sample(ConnStats{LatestRTT: ms(100), PacketsSent: 60, PacketsLost: 15, PacketsReceived: 55})
		if !evM2.Evaluated || !evM2.Suspect || !evM2.LossDegraded || !evM2.Trigger || evM2.RTT != ms(100) {
			t.Fatalf("moderate loss window 2 = %+v, want Trigger=true RTT=100ms", evM2)
		}

		// 3. RTT baseline doubling: 300ms vs 120ms triggers in 2 windows; 350ms vs 200ms stays healthy.
		var dbl DegradeTracker
		dbl.Anchor(ConnStats{PacketsSent: 0, PacketsReceived: 10}, ms(120))
		evR1 := dbl.Sample(ConnStats{SmoothedRTT: ms(300), PacketsSent: 20, PacketsReceived: 30})
		if !evR1.Evaluated || !evR1.Suspect || evR1.LossDegraded || evR1.Trigger {
			t.Fatalf("RTT doubled window 1 = %+v, want suspect without trigger", evR1)
		}
		evR2 := dbl.Sample(ConnStats{SmoothedRTT: ms(300), PacketsSent: 40, PacketsReceived: 50})
		if !evR2.Evaluated || !evR2.Suspect || evR2.LossDegraded || !evR2.Trigger {
			t.Fatalf("RTT doubled window 2 = %+v, want Trigger=true", evR2)
		}

		var nonDbl DegradeTracker
		nonDbl.Anchor(ConnStats{PacketsSent: 0, PacketsReceived: 10}, ms(200))
		evH1 := nonDbl.Sample(ConnStats{SmoothedRTT: ms(350), PacketsSent: 20, PacketsReceived: 30})
		evH2 := nonDbl.Sample(ConnStats{SmoothedRTT: ms(350), PacketsSent: 40, PacketsReceived: 50})
		if !evH1.Healthy || evH1.Suspect || !evH2.Healthy || evH2.Suspect || evH2.Trigger {
			t.Fatalf("non-doubled 350ms vs 200ms = (%+v, %+v), want healthy", evH1, evH2)
		}

		// 4. Hard RTT ceiling (500ms) triggers in 2 windows even when < 2x baseline (260ms).
		var hard DegradeTracker
		hard.Anchor(ConnStats{PacketsSent: 0, PacketsReceived: 10}, ms(260))
		evC1 := hard.Sample(ConnStats{SmoothedRTT: ms(500), PacketsSent: 20, PacketsReceived: 30})
		if !evC1.Evaluated || !evC1.Suspect || evC1.Trigger {
			t.Fatalf("hard RTT window 1 = %+v, want suspect without trigger", evC1)
		}
		evC2 := hard.Sample(ConnStats{SmoothedRTT: ms(500), PacketsSent: 40, PacketsReceived: 50})
		if !evC2.Evaluated || !evC2.Suspect || evC2.LossDegraded || !evC2.Trigger {
			t.Fatalf("hard RTT window 2 = %+v, want Trigger=true", evC2)
		}
	})
}
