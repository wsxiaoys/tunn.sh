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

	r := &runner{cfg: Config{Log: io.Discard}}
	r.setRouteKind("direct-wan")
	r.resetDirectHealth(nil, ms(20), false)

	// Delayed-loss 2-window carry is enabled via runner's tracker config and wired to health fields.
	r.health.mu.Lock()
	r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 10, PacketsReceived: 10}, 0)
	r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 20, PacketsReceived: 18}, 0)
	r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 22, PacketsLost: 4, PacketsReceived: 20}, 0)
	suspect, lossSuspect, lossRate := r.health.suspect, r.health.lossSuspect, r.health.lastLossRate
	r.clearSuspectLocked()
	cleared := !r.health.suspect && !r.health.lossSuspect
	r.health.mu.Unlock()

	if !suspect || !lossSuspect || math.Abs(lossRate-4.0/12.0) > 1e-9 || !cleared {
		t.Fatalf("carry delegation = (suspect=%v, lossSuspect=%v, rate=%v, cleared=%v)", suspect, lossSuspect, lossRate, cleared)
	}

	// resetDirectHealth clears carried window state so a subsequent small loss tick is skipped.
	r.resetDirectHealth(nil, ms(20), false)
	r.health.mu.Lock()
	r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 20, PacketsReceived: 20}, 0)
	r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 22, PacketsLost: 4, PacketsReceived: 22}, 0)
	postResetSuspect := r.health.suspect
	r.health.mu.Unlock()
	if postResetSuspect {
		t.Fatal("small loss tick triggered after resetDirectHealth cleared carried state")
	}

	// Single silent window is not yet LossDegraded, so pollConnStatsLocked must not mark suspect.
	r.resetDirectHealth(nil, ms(20), false)
	r.health.mu.Lock()
	r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 10, PacketsReceived: 10}, 0)
	r.pollConnStatsLocked(pathscore.ConnStats{SmoothedRTT: ms(20), PacketsSent: 20, PacketsReceived: 10}, 0)
	singleSilentSuspect := r.health.suspect || r.health.lossSuspect
	silentWins := r.health.tr.SilentWindows()
	silentConf := r.health.tr.SilentConfirmed()
	r.health.mu.Unlock()
	if singleSilentSuspect || silentWins != 1 || silentConf {
		t.Fatalf("single silent window = (suspect=%v silentWins=%d confirmed=%v), want (false, 1, false)",
			singleSilentSuspect, silentWins, silentConf)
	}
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
