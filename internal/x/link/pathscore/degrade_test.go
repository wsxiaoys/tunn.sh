package pathscore

import (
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
		if !ev1.Evaluated || !ev1.Suspect || !ev1.Silent || ev1.SilentConfirmed || ev1.Trigger || ev1.LossRate != 0 {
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
		if !evA.Silent || evA.SilentConfirmed || evA.LossRate != 0 || evA.Trigger {
			t.Fatalf("silent A = %+v, want unconfirmed silent", evA)
		}
		evB := tr.Sample(ConnStats{SmoothedRTT: ms(50), PacketsSent: 60, PacketsReceived: 32})
		if !evB.Silent || !evB.SilentConfirmed || evB.LossRate != 1.0 || !evB.Trigger {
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
		if !ev.Trigger || ev.LossRate != 1.0 {
			t.Fatalf("second silent window = %+v, want Trigger=true LossRate=1.0", ev)
		}
		// Inbound progress observed via LiveSnapshot clears confirmed silent state.
		_, loss := tr.LiveSnapshot(ConnStats{SmoothedRTT: ms(20), PacketsSent: 30, PacketsReceived: 12})
		if loss != 0 || tr.SilentWindows() != 0 || tr.SilentConfirmed() || tr.SuspectWindows() != 0 {
			t.Fatalf("LiveSnapshot did not clear silent state: loss=%v silent=%d confirmed=%v suspect=%d",
				loss, tr.SilentWindows(), tr.SilentConfirmed(), tr.SuspectWindows())
		}
	})
}
