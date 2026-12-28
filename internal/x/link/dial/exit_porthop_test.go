package dial

import (
	"testing"
	"time"

	"github.com/quic-go/quic-go"
)

func TestExitDegradeTracker(t *testing.T) {
	t.Parallel()

	var tr exitDegradeTracker
	tr.anchor(quic.ConnectionStats{PacketsSent: 50, PacketsReceived: 40}, 20*time.Millisecond)

	// Unevaluated (idle) window returns zero exitDegradeEval.
	if ev := tr.observe(quic.ConnectionStats{PacketsSent: 50, PacketsReceived: 40, SmoothedRTT: 20 * time.Millisecond}); ev.evaluated {
		t.Fatalf("idle window = %+v, want unevaluated", ev)
	}

	// Silent blackhole: observe maps ev.Silent -> lossRate=1.0 on window 1 and triggers on window 2.
	ev1 := tr.observe(quic.ConnectionStats{PacketsSent: 60, PacketsReceived: 40, SmoothedRTT: 20 * time.Millisecond})
	if !ev1.evaluated || !ev1.suspect || ev1.trigger || ev1.lossRate != 1.0 {
		t.Fatalf("silent window 1 = %+v, want evaluated/suspect/no-trigger/lossRate=1.0", ev1)
	}
	ev2 := tr.observe(quic.ConnectionStats{PacketsSent: 70, PacketsReceived: 40, SmoothedRTT: 20 * time.Millisecond})
	if !ev2.evaluated || !ev2.suspect || !ev2.trigger || ev2.lossRate != 1.0 {
		t.Fatalf("silent window 2 = %+v, want evaluated/suspect/trigger/lossRate=1.0", ev2)
	}

	tr.resetSuspect()
	if tr.tr.SuspectWindows() != 0 {
		t.Fatalf("SuspectWindows after resetSuspect = %d, want 0", tr.tr.SuspectWindows())
	}
}

func TestShouldExitPortHop(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }

	cases := []struct {
		name     string
		curRTT   time.Duration
		probeRTT time.Duration
		lossRate float64
		want     bool
	}{
		{"zero probeRTT rejected", ms(400), 0, 0.50, false},
		{"severe loss accepts equal RTT below threshold", ms(80), ms(80), 0.30, true},
		{"severe loss rejects at RTTThreshold", ms(300), ms(300), 0.30, false},
		{"extreme RTT accepts healthy hop", ms(800), ms(250), 0.0, true},
		{"extreme RTT rejects degraded hop", ms(800), ms(440), 0.0, false},
	}
	for _, tc := range cases {
		if got := shouldExitPortHop(tc.curRTT, tc.probeRTT, tc.lossRate); got != tc.want {
			t.Errorf("%s: shouldExitPortHop(%v, %v, %.2f) = %v, want %v",
				tc.name, tc.curRTT, tc.probeRTT, tc.lossRate, got, tc.want)
		}
	}
}
