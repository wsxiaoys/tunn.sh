package dial

import (
	"testing"
	"time"

	"github.com/quic-go/quic-go"
)

func TestExitDegradeTracker(t *testing.T) {
	t.Parallel()

	t.Run("idle and below minPackets skipped and accumulates", func(t *testing.T) {
		var tr exitDegradeTracker
		tr.anchor(quic.ConnectionStats{PacketsSent: 100, PacketsLost: 0}, 30*time.Millisecond)

		// Completely idle: 0 packets sent.
		ev := tr.observe(quic.ConnectionStats{
			PacketsSent: 100,
			PacketsLost: 0,
			SmoothedRTT: 600 * time.Millisecond,
		})
		if ev.evaluated || ev.suspect || ev.trigger {
			t.Fatalf("idle window = %+v, want not evaluated", ev)
		}
		if tr.tr.BaselineRTT() != 30*time.Millisecond || tr.tr.SuspectWindows() != 0 {
			t.Fatalf("idle mutated tracker: baseline=%v suspectWindows=%d", tr.tr.BaselineRTT(), tr.tr.SuspectWindows())
		}

		// Low traffic: 4 packets sent with 100% loss (< 8 minPackets) -> skipped,
		// counters not advanced so packets accumulate.
		ev = tr.observe(quic.ConnectionStats{
			PacketsSent: 104,
			PacketsLost: 4,
			SmoothedRTT: 300 * time.Millisecond,
		})
		if ev.evaluated || ev.suspect || ev.trigger {
			t.Fatalf("low traffic window = %+v, want not evaluated", ev)
		}

		// Next 4 packets arrive (total delta = 8, 4 lost = 50% severe loss) ->
		// evaluated as 1st suspect window (not triggered yet).
		ev = tr.observe(quic.ConnectionStats{
			PacketsSent: 108,
			PacketsLost: 4,
			SmoothedRTT: 40 * time.Millisecond,
		})
		if !ev.evaluated || !ev.suspect || ev.trigger {
			t.Fatalf("accumulated 1st suspect window = %+v, want evaluated=true suspect=true trigger=false", ev)
		}
		if tr.tr.SuspectWindows() != 1 {
			t.Fatalf("suspectWindows = %d, want 1", tr.tr.SuspectWindows())
		}

		// Idle tick while suspectWindows==1 must NOT reset or trigger.
		ev = tr.observe(quic.ConnectionStats{
			PacketsSent: 108,
			PacketsLost: 4,
			SmoothedRTT: 40 * time.Millisecond,
		})
		if ev.evaluated || ev.trigger {
			t.Fatalf("idle after suspect = %+v, want skipped", ev)
		}
		if tr.tr.SuspectWindows() != 1 {
			t.Fatalf("idle tick reset suspectWindows to %d, want 1", tr.tr.SuspectWindows())
		}
	})

	t.Run("transient spike cleared by healthy window", func(t *testing.T) {
		var tr exitDegradeTracker
		tr.anchor(quic.ConnectionStats{PacketsSent: 0, PacketsLost: 0}, 0)

		// Healthy window establishes baselineRTT = 40ms.
		ev := tr.observe(quic.ConnectionStats{
			PacketsSent: 25,
			PacketsLost: 0,
			SmoothedRTT: 40 * time.Millisecond,
			LatestRTT:   35 * time.Millisecond,
		})
		if !ev.evaluated || ev.suspect || ev.trigger {
			t.Fatalf("healthy window = %+v, want healthy", ev)
		}
		if tr.tr.BaselineRTT() != 40*time.Millisecond {
			t.Fatalf("baselineRTT = %v, want 40ms", tr.tr.BaselineRTT())
		}

		// 1st suspect window (severe loss 40%): suspect=true, trigger=false.
		ev = tr.observe(quic.ConnectionStats{
			PacketsSent: 50,
			PacketsLost: 10,
			SmoothedRTT: 50 * time.Millisecond,
		})
		if !ev.suspect || ev.trigger {
			t.Fatalf("single spike = %+v, want suspect=true trigger=false", ev)
		}

		// Healthy window with lower RTT resets suspectWindows and improves baselineRTT.
		ev = tr.observe(quic.ConnectionStats{
			PacketsSent: 75,
			PacketsLost: 10,
			SmoothedRTT: 25 * time.Millisecond,
			LatestRTT:   25 * time.Millisecond,
		})
		if ev.suspect || ev.trigger {
			t.Fatalf("recovery window = %+v, want healthy", ev)
		}
		if tr.tr.SuspectWindows() != 0 || tr.tr.BaselineRTT() != 25*time.Millisecond {
			t.Fatalf("after recovery: suspectWindows=%d baselineRTT=%v, want 0 and 25ms", tr.tr.SuspectWindows(), tr.tr.BaselineRTT())
		}
	})

	t.Run("two consecutive severe loss windows trigger regardless of RTT", func(t *testing.T) {
		var tr exitDegradeTracker
		tr.anchor(quic.ConnectionStats{}, 20*time.Millisecond)

		// 6/20 = 0.30 (exact DirectDegradeSevereLossRate boundary).
		ev1 := tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 6,
			SmoothedRTT: 25 * time.Millisecond,
		})
		if !ev1.suspect || ev1.trigger {
			t.Fatalf("window 1 = %+v, want suspect=true trigger=false", ev1)
		}
		ev2 := tr.observe(quic.ConnectionStats{
			PacketsSent: 40,
			PacketsLost: 12,
			SmoothedRTT: 25 * time.Millisecond,
		})
		if !ev2.suspect || !ev2.trigger {
			t.Fatalf("window 2 = %+v, want suspect=true trigger=true", ev2)
		}
	})

	t.Run("moderate loss requires DirectDegradeLossMinRTT", func(t *testing.T) {
		var tr exitDegradeTracker
		tr.anchor(quic.ConnectionStats{}, 50*time.Millisecond)

		// 25% loss (5/20), RTT=80ms < DirectDegradeLossMinRTT (100ms) -> healthy.
		ev := tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 5,
			SmoothedRTT: 80 * time.Millisecond,
		})
		if ev.suspect {
			t.Fatalf("moderate loss below DirectDegradeLossMinRTT = %+v, want healthy", ev)
		}

		// 25% loss (5/20), RTT=100ms >= DirectDegradeLossMinRTT -> suspect, 2 windows trigger.
		ev1 := tr.observe(quic.ConnectionStats{
			PacketsSent: 40,
			PacketsLost: 10,
			LatestRTT:   100 * time.Millisecond,
		})
		ev2 := tr.observe(quic.ConnectionStats{
			PacketsSent: 60,
			PacketsLost: 15,
			LatestRTT:   100 * time.Millisecond,
		})
		if !ev1.suspect || ev1.trigger || !ev2.trigger {
			t.Fatalf("moderate loss + RTT >= 100ms: ev1=%+v ev2=%+v, want suspect then trigger", ev1, ev2)
		}
	})

	t.Run("RTT threshold 300ms requires doubling over baseline", func(t *testing.T) {
		var tr exitDegradeTracker
		tr.anchor(quic.ConnectionStats{}, 200*time.Millisecond)

		// 350ms >= 300ms, but NOT doubled over 200ms baseline (< 400ms) -> healthy.
		ev := tr.observe(quic.ConnectionStats{
			PacketsSent: 10,
			PacketsLost: 0,
			SmoothedRTT: 350 * time.Millisecond,
		})
		if ev.suspect {
			t.Fatalf("350ms with 200ms baseline = %+v, want healthy", ev)
		}

		// 120ms baseline -> 300ms IS doubled and >= 300ms -> suspect, 2 windows trigger.
		tr.anchor(quic.ConnectionStats{}, 120*time.Millisecond)
		ev1 := tr.observe(quic.ConnectionStats{
			PacketsSent: 10,
			PacketsLost: 0,
			SmoothedRTT: 300 * time.Millisecond,
		})
		ev2 := tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 0,
			SmoothedRTT: 310 * time.Millisecond,
		})
		if !ev1.suspect || ev1.trigger || !ev2.trigger {
			t.Fatalf("doubled RTT >= 300ms: ev1=%+v ev2=%+v, want suspect then trigger", ev1, ev2)
		}
	})

	t.Run("hard RTT >= 500ms is suspect unconditionally even with high baseline", func(t *testing.T) {
		// Without baseline, >= 500ms is suspect unconditionally.
		var tr exitDegradeTracker
		ev := tr.observe(quic.ConnectionStats{
			PacketsSent: 10,
			PacketsLost: 0,
			SmoothedRTT: 500 * time.Millisecond,
		})
		if !ev.suspect || ev.trigger {
			t.Fatalf("hard RTT with zero baseline = %+v, want suspect=true trigger=false", ev)
		}

		// Regression: high-baseline direct RTT (>= 251ms) climbing to >= 500ms
		// without doubling MUST still be suspect and trigger after 2 windows.
		tr.anchor(quic.ConnectionStats{}, 260*time.Millisecond)
		ev1 := tr.observe(quic.ConnectionStats{
			PacketsSent: 10,
			PacketsLost: 0,
			SmoothedRTT: 500 * time.Millisecond,
		})
		ev2 := tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 0,
			SmoothedRTT: 510 * time.Millisecond,
		})
		if !ev1.suspect || ev1.trigger || !ev2.trigger {
			t.Fatalf("high-baseline hard RTT regression: ev1=%+v ev2=%+v, want suspect then trigger", ev1, ev2)
		}
	})

	t.Run("non-monotonic counters handled safely", func(t *testing.T) {
		var tr exitDegradeTracker
		tr.anchor(quic.ConnectionStats{PacketsSent: 100, PacketsLost: 10}, 50*time.Millisecond)

		// PacketsSent goes backwards -> re-anchor and skip.
		ev := tr.observe(quic.ConnectionStats{PacketsSent: 20, PacketsLost: 10, SmoothedRTT: 600 * time.Millisecond})
		if ev.evaluated || ev.suspect {
			t.Fatalf("backwards PacketsSent = %+v, want skipped", ev)
		}
		// Sub-threshold advance from re-anchored 20 -> skipped.
		ev = tr.observe(quic.ConnectionStats{PacketsSent: 24, PacketsLost: 10, SmoothedRTT: 50 * time.Millisecond})
		if ev.evaluated || ev.suspect {
			t.Fatalf("below minPackets after re-anchor = %+v, want skipped", ev)
		}

		// PacketsLost goes backwards while PacketsSent advances -> deltaLost clamped to 0.
		ev = tr.observe(quic.ConnectionStats{PacketsSent: 40, PacketsLost: 2, SmoothedRTT: 50 * time.Millisecond})
		if !ev.evaluated || ev.suspect || ev.lossRate != 0 {
			t.Fatalf("backwards PacketsLost = %+v, want evaluated with 0 loss", ev)
		}
	})

	t.Run("silent blackhole with sawRecv triggers after confirm windows", func(t *testing.T) {
		var tr exitDegradeTracker
		tr.anchor(quic.ConnectionStats{PacketsSent: 50, PacketsReceived: 40, PacketsLost: 0}, 20*time.Millisecond)

		// Healthy traffic continues -> not suspect.
		ev := tr.observe(quic.ConnectionStats{
			PacketsSent:     60,
			PacketsReceived: 48,
			PacketsLost:     0,
			SmoothedRTT:     20 * time.Millisecond,
		})
		if !ev.evaluated || ev.suspect || ev.trigger {
			t.Fatalf("healthy window = %+v, want healthy", ev)
		}

		// 100% blackhole: PacketsSent advances, PacketsLost stays 0 (no ACKs to
		// detect loss), PacketsReceived frozen -> lossRate=1.0, suspect=true.
		ev1 := tr.observe(quic.ConnectionStats{
			PacketsSent:     68,
			PacketsReceived: 48,
			PacketsLost:     0,
			SmoothedRTT:     20 * time.Millisecond,
		})
		if !ev1.evaluated || !ev1.suspect || ev1.trigger || ev1.lossRate != 1.0 {
			t.Fatalf("silent blackhole window 1 = %+v, want suspect=true trigger=false lossRate=1.0", ev1)
		}

		// Second consecutive blackhole window triggers port-hop.
		ev2 := tr.observe(quic.ConnectionStats{
			PacketsSent:     76,
			PacketsReceived: 48,
			PacketsLost:     0,
			SmoothedRTT:     20 * time.Millisecond,
		})
		if !ev2.evaluated || !ev2.suspect || !ev2.trigger || ev2.lossRate != 1.0 {
			t.Fatalf("silent blackhole window 2 = %+v, want suspect=true trigger=true lossRate=1.0", ev2)
		}
	})

	t.Run("synthetic zero PacketsReceived throughout does not false-trigger", func(t *testing.T) {
		var tr exitDegradeTracker
		tr.anchor(quic.ConnectionStats{PacketsSent: 10, PacketsReceived: 0, PacketsLost: 0}, 20*time.Millisecond)

		ev1 := tr.observe(quic.ConnectionStats{
			PacketsSent:     30,
			PacketsReceived: 0,
			PacketsLost:     0,
			SmoothedRTT:     20 * time.Millisecond,
		})
		ev2 := tr.observe(quic.ConnectionStats{
			PacketsSent:     50,
			PacketsReceived: 0,
			PacketsLost:     0,
			SmoothedRTT:     20 * time.Millisecond,
		})
		if ev1.suspect || ev1.trigger || ev2.suspect || ev2.trigger {
			t.Fatalf("synthetic PacketsReceived==0 false-triggered: ev1=%+v ev2=%+v", ev1, ev2)
		}
	})
}

func TestShouldExitPortHop(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		curRTT   time.Duration
		probeRTT time.Duration
		lossRate float64
		want     bool
	}{
		{"zero probeRTT rejected", 400 * time.Millisecond, 0, 0.50, false},
		{"negative probeRTT rejected", 400 * time.Millisecond, -5 * time.Millisecond, 0.50, false},

		{"severe loss accepts equal RTT hop below RTTThreshold", 80 * time.Millisecond, 80 * time.Millisecond, 0.30, true},
		{"severe loss rejects slower hop than curRTT", 40 * time.Millisecond, 80 * time.Millisecond, 0.30, false},
		{"severe loss accepts 299ms", 300 * time.Millisecond, 299 * time.Millisecond, 0.30, true},
		{"severe loss rejects at RTTThreshold 300ms", 300 * time.Millisecond, 300 * time.Millisecond, 0.30, false},
		{"severe loss rejects degraded 440ms hop", 500 * time.Millisecond, 440 * time.Millisecond, 0.35, false},
		{"severe loss rejects above HardRTT", 800 * time.Millisecond, 600 * time.Millisecond, 0.50, false},

		{"moderate loss accepts below RTTThreshold", 400 * time.Millisecond, 299 * time.Millisecond, 0.25, true},
		{"moderate loss rejects at RTTThreshold", 400 * time.Millisecond, 300 * time.Millisecond, 0.25, false},
		{"moderate loss rejects degraded 440ms hop", 600 * time.Millisecond, 440 * time.Millisecond, 0.25, false},

		{"extreme RTT accepts healthy hop below RTTThreshold", 800 * time.Millisecond, 250 * time.Millisecond, 0.0, true},
		{"extreme RTT rejects degraded 440ms hop", 800 * time.Millisecond, 440 * time.Millisecond, 0.0, false},
		{"extreme RTT rejects at RTTThreshold", 800 * time.Millisecond, 300 * time.Millisecond, 0.0, false},

		{"zero curRTT with severe loss accepts below RTTThreshold", 0, 250 * time.Millisecond, 0.30, true},
		{"zero curRTT with severe loss rejects at RTTThreshold", 0, 300 * time.Millisecond, 0.30, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldExitPortHop(tc.curRTT, tc.probeRTT, tc.lossRate)
			if got != tc.want {
				t.Fatalf("shouldExitPortHop(cur=%v, probe=%v, loss=%.2f) = %v, want %v",
					tc.curRTT, tc.probeRTT, tc.lossRate, got, tc.want)
			}
		})
	}
}
