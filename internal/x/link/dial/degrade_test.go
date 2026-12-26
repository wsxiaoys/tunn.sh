package dial

import (
	"context"
	"crypto/ed25519"
	"io"
	"math"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link/pathscore"
	"tunn.sh/internal/x/testing/natlab"
)

func TestDirectHealthDegradeTrackerDelegation(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }

	t.Run("delayed-loss-2-window-carry", func(t *testing.T) {
		t.Parallel()
		r := &runner{cfg: Config{Log: io.Discard}}
		r.setRouteKind("direct-wan")
		r.resetDirectHealth(nil, ms(20), false)

		r.health.mu.Lock()
		// First sample anchors lazily.
		r.pollConnStatsLocked(pathscore.ConnStats{
			SmoothedRTT: ms(20), PacketsSent: 10, PacketsLost: 0, PacketsReceived: 10,
		}, 0)
		// Healthy window (10 sent, 0 lost yet) populates carried window.
		r.pollConnStatsLocked(pathscore.ConnStats{
			SmoothedRTT: ms(20), PacketsSent: 20, PacketsLost: 0, PacketsReceived: 18,
		}, 0)
		if r.health.suspect || r.health.lossSuspect {
			r.health.mu.Unlock()
			t.Fatalf("healthy window marked suspect=%v lossSuspect=%v", r.health.suspect, r.health.lossSuspect)
		}
		// Small follow-up tick (deltaSent=2 < MinPackets) declares 4 delayed losses (4/12 = 33.3%).
		r.pollConnStatsLocked(pathscore.ConnStats{
			SmoothedRTT: ms(20), PacketsSent: 22, PacketsLost: 4, PacketsReceived: 20,
		}, 0)
		suspect, lossSuspect, lossRate := r.health.suspect, r.health.lossSuspect, r.health.lastLossRate
		r.health.mu.Unlock()

		wantRate := 4.0 / 12.0
		if !suspect || !lossSuspect || math.Abs(lossRate-wantRate) > 1e-9 {
			t.Fatalf("delayed-loss carry = (suspect=%v, lossSuspect=%v, rate=%v), want (true, true, %v)",
				suspect, lossSuspect, lossRate, wantRate)
		}
	})

	t.Run("silent-blackhole-requires-confirm-windows-and-recovers", func(t *testing.T) {
		t.Parallel()
		r := &runner{cfg: Config{Log: io.Discard}}
		r.setRouteKind("direct-wan")
		r.resetDirectHealth(nil, ms(30), false)

		r.health.mu.Lock()
		// Anchor with inbound packets observed (sawRecv = true).
		r.pollConnStatsLocked(pathscore.ConnStats{
			SmoothedRTT: ms(30), PacketsSent: 10, PacketsReceived: 10,
		}, 0)

		// Single burst where ACKs are still in flight must NOT false-trigger suspect.
		r.pollConnStatsLocked(pathscore.ConnStats{
			SmoothedRTT: ms(30), PacketsSent: 20, PacketsReceived: 10,
		}, 0)
		if r.health.suspect || r.health.lossSuspect || r.health.lastLossRate != 0 {
			r.health.mu.Unlock()
			t.Fatalf("single silent burst false-triggered: suspect=%v lossSuspect=%v rate=%v",
				r.health.suspect, r.health.lossSuspect, r.health.lastLossRate)
		}

		// Low-traffic idle tick with inbound ACK clears pending silent state cleanly.
		r.pollConnStatsLocked(pathscore.ConnStats{
			SmoothedRTT: ms(30), PacketsSent: 22, PacketsReceived: 18,
		}, 0)
		if r.health.suspect || r.health.tr.SilentWindows() != 0 {
			r.health.mu.Unlock()
			t.Fatalf("idle inbound tick did not clear silent state: suspect=%v silent=%d",
				r.health.suspect, r.health.tr.SilentWindows())
		}

		// Two consecutive silent windows confirm silent blackhole on direct/peer-relay path.
		r.pollConnStatsLocked(pathscore.ConnStats{
			SmoothedRTT: ms(30), PacketsSent: 32, PacketsReceived: 18,
		}, 0)
		if r.health.suspect || r.health.lossSuspect {
			r.health.mu.Unlock()
			t.Fatalf("first silent window prematurely set suspect=%v lossSuspect=%v",
				r.health.suspect, r.health.lossSuspect)
		}
		r.pollConnStatsLocked(pathscore.ConnStats{
			SmoothedRTT: ms(30), PacketsSent: 42, PacketsReceived: 18,
		}, 0)
		if !r.health.suspect || !r.health.lossSuspect || r.health.lastLossRate != 1.0 {
			r.health.mu.Unlock()
			t.Fatalf("confirmed silent blackhole = (suspect=%v, lossSuspect=%v, rate=%v), want (true, true, 1.0)",
				r.health.suspect, r.health.lossSuspect, r.health.lastLossRate)
		}

		// Recovery on inbound progress clears confirmed silent state and loss rate.
		r.clearSuspectLocked()
		r.pollConnStatsLocked(pathscore.ConnStats{
			SmoothedRTT: ms(30), PacketsSent: 44, PacketsReceived: 24,
		}, 0)
		if r.health.suspect || r.health.lastLossRate != 0 || r.health.tr.SilentConfirmed() {
			r.health.mu.Unlock()
			t.Fatalf("inbound recovery left dirty state: suspect=%v rate=%v silentConfirmed=%v",
				r.health.suspect, r.health.lastLossRate, r.health.tr.SilentConfirmed())
		}
		r.health.mu.Unlock()
	})

	t.Run("reset-clears-carried-window-state", func(t *testing.T) {
		t.Parallel()
		r := &runner{cfg: Config{Log: io.Discard}}
		r.setRouteKind("direct-wan")
		r.resetDirectHealth(nil, ms(20), false)

		r.health.mu.Lock()
		r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 10, PacketsReceived: 10}, 0)
		r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 20, PacketsReceived: 20}, 0)
		r.health.mu.Unlock()

		r.resetDirectHealth(nil, ms(20), false)
		r.health.mu.Lock()
		r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 20, PacketsReceived: 20}, 0)
		r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 22, PacketsLost: 4, PacketsReceived: 22}, 0)
		suspect := r.health.suspect
		r.health.mu.Unlock()
		if suspect {
			t.Fatal("small loss tick triggered after resetDirectHealth cleared carried state")
		}
	})
}

func TestDirectHealthSilentBlackholeQUIC(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"direct-wan", "peer-relay"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w := natlab.New(88)
			key := testHostKey(t)
			callerEP := w.Add("caller", natlab.Public)
			nodeEP := w.Add("node", natlab.Public)
			defer callerEP.Close()
			defer nodeEP.Close()

			_ = startSim(t, key, "", nodeEP, nil, echoBackend)
			tr := &quic.Transport{Conn: callerEP}
			defer tr.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			qconn, err := tr.Dial(ctx, natAddr(nodeEP.PublicAddr()), pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0), quicConfig())
			if err != nil {
				t.Fatalf("quic dial: %v", err)
			}
			defer qconn.CloseWithError(0, "")

			// Warm up cwnd and exchange clean packets so PacketsReceived > 0 and
			// cwnd has headroom for multiple windows of outbound writes.
			st, err := qconn.OpenStreamSync(ctx)
			if err != nil {
				t.Fatalf("OpenStreamSync: %v", err)
			}
			defer st.Close()
			payload := make([]byte, 1200)
			echoBuf := make([]byte, len(payload))
			for range 12 {
				if _, err := st.Write(payload); err != nil {
					t.Fatalf("warmup write: %v", err)
				}
				if _, err := io.ReadFull(st, echoBuf); err != nil {
					t.Fatalf("warmup read: %v", err)
				}
			}

			r := &runner{cfg: Config{Log: io.Discard}, degradeWake: make(chan struct{}, 1)}
			r.setRouteKind(kind)
			r.setPathTier(tierForKind(kind))
			r.resetDirectHealth(qconn, 5*time.Millisecond, false)
			baseStats := qconn.ConnectionStats()
			if baseStats.PacketsReceived == 0 {
				t.Fatalf("expected PacketsReceived > 0 after warmup, got %+v", baseStats)
			}

			// Drop 100% of inbound packets (silent blackhole): ACKs never arrive,
			// so PacketsReceived freezes and PacketsLost stays 0 while PacketsSent advances.
			nodeEP.SetImpairment(natlab.Impairment{LossRate: 1.0})

			writeBatch := func(n int) {
				for range n {
					if _, err := st.Write(payload); err != nil {
						return
					}
					time.Sleep(2 * time.Millisecond)
				}
			}
			// Send two batches separated by polls so DegradeTracker observes two
			// consecutive silent windows with >= DirectDegradeMinPackets each.
			writeBatch(12)
			eventually(t, 2*time.Second, "first silent window", func() bool {
				r.health.mu.Lock()
				r.pollStatsLocked()
				sw := r.health.tr.SilentWindows()
				r.health.mu.Unlock()
				return sw >= 1
			})

			writeBatch(12)
			eventually(t, 4*time.Second, "silent blackhole to confirm and mark suspect", func() bool {
				r.health.mu.Lock()
				r.pollStatsLocked()
				ok := r.health.suspect && r.health.lossSuspect && r.health.lastLossRate == 1.0 && r.health.tr.SilentConfirmed()
				r.health.mu.Unlock()
				return ok
			})

			endStats := qconn.ConnectionStats()
			if endStats.PacketsLost != baseStats.PacketsLost {
				t.Fatalf("expected silent blackhole without ACK-declared loss: baseLost=%d endLost=%d",
					baseStats.PacketsLost, endStats.PacketsLost)
			}
		})
	}
}
