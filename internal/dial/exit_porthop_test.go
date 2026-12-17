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
		if tr.baselineRTT != 30*time.Millisecond || tr.suspectWindows != 0 {
			t.Fatalf("idle mutated tracker: baseline=%v suspectWindows=%d", tr.baselineRTT, tr.suspectWindows)
		}

		// Low traffic: 10 packets sent with 100% loss (< 20 minPackets) -> skipped,
		// counters not advanced so packets accumulate.
		ev = tr.observe(quic.ConnectionStats{
			PacketsSent: 110,
			PacketsLost: 10,
			SmoothedRTT: 300 * time.Millisecond,
		})
		if ev.evaluated || ev.suspect || ev.trigger {
			t.Fatalf("low traffic window = %+v, want not evaluated", ev)
		}

		// Next 10 packets arrive (total delta = 20, 10 lost = 50% severe loss) ->
		// evaluated as 1st suspect window (not triggered yet).
		ev = tr.observe(quic.ConnectionStats{
			PacketsSent: 120,
			PacketsLost: 10,
			SmoothedRTT: 40 * time.Millisecond,
		})
		if !ev.evaluated || !ev.suspect || ev.trigger {
			t.Fatalf("accumulated 1st suspect window = %+v, want evaluated=true suspect=true trigger=false", ev)
		}
		if tr.suspectWindows != 1 {
			t.Fatalf("suspectWindows = %d, want 1", tr.suspectWindows)
		}

		// Idle tick while suspectWindows==1 must NOT reset or trigger.
		ev = tr.observe(quic.ConnectionStats{
			PacketsSent: 120,
			PacketsLost: 10,
			SmoothedRTT: 40 * time.Millisecond,
		})
		if ev.evaluated || ev.trigger {
			t.Fatalf("idle after suspect = %+v, want skipped", ev)
		}
		if tr.suspectWindows != 1 {
			t.Fatalf("idle tick reset suspectWindows to %d, want 1", tr.suspectWindows)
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
		if tr.baselineRTT != 40*time.Millisecond {
			t.Fatalf("baselineRTT = %v, want 40ms", tr.baselineRTT)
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
		if tr.suspectWindows != 0 || tr.baselineRTT != 25*time.Millisecond {
			t.Fatalf("after recovery: suspectWindows=%d baselineRTT=%v, want 0 and 25ms", tr.suspectWindows, tr.baselineRTT)
		}
	})

	t.Run("two consecutive severe loss windows trigger regardless of RTT", func(t *testing.T) {
		var tr exitDegradeTracker
		tr.anchor(quic.ConnectionStats{}, 20*time.Millisecond)

		// 7/20 = 0.35 (exact boundary).
		ev1 := tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 7,
			SmoothedRTT: 25 * time.Millisecond,
		})
		if !ev1.suspect || ev1.trigger {
			t.Fatalf("window 1 = %+v, want suspect=true trigger=false", ev1)
		}
		ev2 := tr.observe(quic.ConnectionStats{
			PacketsSent: 40,
			PacketsLost: 14,
			SmoothedRTT: 25 * time.Millisecond,
		})
		if !ev2.suspect || !ev2.trigger {
			t.Fatalf("window 2 = %+v, want suspect=true trigger=true", ev2)
		}
	})

	t.Run("moderate loss requires RTT threshold and doubling over baseline", func(t *testing.T) {
		var tr exitDegradeTracker
		tr.anchor(quic.ConnectionStats{}, 150*time.Millisecond)

		// 25% loss (5/20), RTT=260ms >= 250ms, but NOT doubled over 150ms baseline (< 300ms).
		ev := tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 5,
			SmoothedRTT: 260 * time.Millisecond,
		})
		if ev.suspect {
			t.Fatalf("moderate loss without RTT doubling = %+v, want healthy", ev)
		}

		// 25% loss (5/20), RTT=200ms < 250ms threshold -> healthy.
		tr.anchor(quic.ConnectionStats{}, 50*time.Millisecond)
		ev = tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 5,
			SmoothedRTT: 200 * time.Millisecond,
		})
		if ev.suspect {
			t.Fatalf("moderate loss below RTT threshold = %+v, want healthy", ev)
		}

		// 25% loss (5/20), RTT=250ms >= 250ms AND >= 2*50ms -> suspect, 2 windows trigger.
		ev1 := tr.observe(quic.ConnectionStats{
			PacketsSent: 40,
			PacketsLost: 10,
			LatestRTT:   250 * time.Millisecond,
		})
		ev2 := tr.observe(quic.ConnectionStats{
			PacketsSent: 60,
			PacketsLost: 15,
			LatestRTT:   250 * time.Millisecond,
		})
		if !ev1.suspect || ev1.trigger || !ev2.trigger {
			t.Fatalf("moderate loss + doubled RTT: ev1=%+v ev2=%+v, want suspect then trigger", ev1, ev2)
		}

		// When baselineRTT == 0, moderate loss + RTT >= 250ms still marks suspect.
		tr.anchor(quic.ConnectionStats{}, 0)
		ev1 = tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 5,
			SmoothedRTT: 250 * time.Millisecond,
		})
		if !ev1.suspect {
			t.Fatalf("moderate loss + RTT >= 250ms with zero baseline = %+v, want suspect", ev1)
		}
	})

	t.Run("extreme RTT requires doubling over baseline", func(t *testing.T) {
		// Without baseline, extreme RTT alone with 0% loss does not trigger.
		var tr exitDegradeTracker
		ev := tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 0,
			SmoothedRTT: 600 * time.Millisecond,
		})
		if ev.suspect {
			t.Fatalf("extreme RTT with zero baseline = %+v, want healthy", ev)
		}

		// With baseline 300ms, 500ms is NOT doubled (< 600ms).
		tr.anchor(quic.ConnectionStats{}, 300*time.Millisecond)
		ev = tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 0,
			SmoothedRTT: 500 * time.Millisecond,
		})
		if ev.suspect {
			t.Fatalf("extreme RTT not doubled over 300ms baseline = %+v, want healthy", ev)
		}

		// With baseline 100ms, 500ms IS doubled and >= HardRTT -> 2 windows trigger.
		tr.anchor(quic.ConnectionStats{}, 100*time.Millisecond)
		ev1 := tr.observe(quic.ConnectionStats{
			PacketsSent: 20,
			PacketsLost: 0,
			SmoothedRTT: 500 * time.Millisecond,
		})
		ev2 := tr.observe(quic.ConnectionStats{
			PacketsSent: 40,
			PacketsLost: 0,
			SmoothedRTT: 520 * time.Millisecond,
		})
		if !ev1.suspect || ev1.trigger || !ev2.trigger {
			t.Fatalf("extreme doubled RTT: ev1=%+v ev2=%+v, want suspect then trigger", ev1, ev2)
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
		if tr.prevSent != 20 || tr.prevLost != 10 {
			t.Fatalf("re-anchored counters = (%d, %d), want (20, 10)", tr.prevSent, tr.prevLost)
		}

		// PacketsLost goes backwards while PacketsSent advances -> deltaLost clamped to 0.
		ev = tr.observe(quic.ConnectionStats{PacketsSent: 40, PacketsLost: 2, SmoothedRTT: 50 * time.Millisecond})
		if !ev.evaluated || ev.suspect || ev.lossRate != 0 {
			t.Fatalf("backwards PacketsLost = %+v, want evaluated with 0 loss", ev)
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

		{"severe loss accepts below HardRTT even if higher than curRTT", 40 * time.Millisecond, 80 * time.Millisecond, 0.35, true},
		{"severe loss accepts 499ms", 300 * time.Millisecond, 499 * time.Millisecond, 0.35, true},
		{"severe loss rejects at HardRTT", 300 * time.Millisecond, 500 * time.Millisecond, 0.35, false},
		{"severe loss rejects above HardRTT", 800 * time.Millisecond, 600 * time.Millisecond, 0.50, false},

		{"moderate loss accepts strictly below 3/4 curRTT", 400 * time.Millisecond, 299 * time.Millisecond, 0.25, true},
		{"moderate loss rejects at 3/4 curRTT", 400 * time.Millisecond, 300 * time.Millisecond, 0.25, false},
		{"moderate loss rejects worse probeRTT", 400 * time.Millisecond, 450 * time.Millisecond, 0.25, false},

		{"extreme RTT accepts below HardRTT and 3/4 curRTT", 800 * time.Millisecond, 499 * time.Millisecond, 0.0, true},
		{"extreme RTT rejects at HardRTT even if below 3/4 curRTT", 800 * time.Millisecond, 500 * time.Millisecond, 0.0, false},

		{"zero curRTT falls back to RTTThreshold accept", 0, 249 * time.Millisecond, 0.25, true},
		{"zero curRTT falls back to RTTThreshold reject", 0, 250 * time.Millisecond, 0.25, false},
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
