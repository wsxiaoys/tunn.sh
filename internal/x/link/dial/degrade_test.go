package dial

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"math"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"net"
	"sync/atomic"
	"tunn.sh/internal/x/link"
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

func TestDirectDegradeConcurrentStagesAvoidSerialStacking(t *testing.T) {
	t.Parallel()
	// Live degraded direct path (~520ms RTT).
	cl, mgr := loopbackResumeClientDelayed(t, 260*time.Millisecond)
	key := testHostKey(t)

	// Blackholed alt-direct candidate + blackholed peer-relay offer + live central relay.
	// With UpgradeWindow=3s, serial execution would stack 3s (alt-direct) + 3s (peer-relay) = 6s+;
	// concurrent head-start recovery must fall back to central relay in ~1.2-2.0s.
	bhDirect, _ := startCountingUDPListener(t)
	bhRelay, _ := startCountingUDPListener(t)
	tr := newPRTransport(link.RelayResp{
		OK: true,
		Relays: []link.RelayOffer{{
			Name:          "bh-relay",
			VNI:           701,
			Token:         "bind-bh",
			TargetHostKey: authKeyLine(t, key),
			PunchToken:    "tok-bh",
			Candidates:    []link.Candidate{{Type: "host", Host: bhRelay.IP.String(), Port: bhRelay.Port}},
		}},
	}, 0)

	var relayDials atomic.Int32
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		HeadStart:            20 * time.Millisecond,
		UpgradeWindow:        3 * time.Second,
		DegradeConfirmDelay:  10 * time.Millisecond,
		DegradeCheckInterval: 20 * time.Millisecond,
		startRelayFn: pipeRelayFn(func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		}, &relayDials),
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				resume:  true,
				hostPub: key.Public().(ed25519.PublicKey),
				cands: []link.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: 1}, // degraded remote (skipped)
					{Type: "host", Host: bhDirect.IP.String(), Port: bhDirect.Port},
				},
			}, nil
		},
		directRemoteAddrFn: func() net.Addr {
			return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
		},
	}, tr)
	r.resumeMode = true
	r.setPathTier(pathDirect)
	r.setRouteKind("direct")
	r.portHops.Store(maxPortHops)
	r.observeDirectRTT(550 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	res := r.handleDirectHealth(ctx, cl)
	elapsed := time.Since(start)
	if res != directHealthDowngraded {
		t.Fatalf("handleDirectHealth = %v, want directHealthDowngraded", res)
	}
	if r.currentTier() != pathRelay {
		t.Fatalf("tier = %v, want pathRelay", r.currentTier())
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("degrade recovery took %s; concurrent stages should not stack serially (>= 3s)", elapsed)
	}
}

func TestProbePeerRelayDegradeNoDuplicateCentralRelayProbe(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)
	var relayCalls atomic.Int32
	tr := &stubRelayTransport{
		RelayStreamFn: func(_ context.Context, _ link.RelayReq, _ func(link.RelayOffer) bool) (link.RelayResp, error) {
			return link.RelayResp{OK: true}, nil
		},
	}
	r := newPeerRelayRunner(t, Config{
		Target:        "x",
		UpgradeWindow: 400 * time.Millisecond,
		learnPeer: func(context.Context) (peer, error) {
			return peer{}, errors.New("no direct")
		},
		startRelayFn: func(_ context.Context, _ chan<- *winner) {
			relayCalls.Add(1)
		},
	}, tr)
	r.resumeMode = true
	r.setPathTier(pathPeerRelay)
	r.setRouteKind("peer-relay")
	r.pathCtrl.setActivePeerRelay("r-deg")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	info := directDegradeInfo{
		rtt:       650 * time.Millisecond,
		healthGen: 0,
		roamEpoch: r.pathCtrl.currentRoamEpoch(),
	}
	if r.probePeerRelayDegrade(ctx, cl, info) {
		t.Fatal("probePeerRelayDegrade = true, want false when all recovery stages fail")
	}
	if got := relayCalls.Load(); got != 1 {
		t.Fatalf("central relay probe count = %d, want 1 (must not re-probe after concurrent stage returned nil)", got)
	}
}

func TestDegradeHeadStartClampedToThirdOfBudget(t *testing.T) {
	t.Parallel()
	r := &runner{cfg: Config{UpgradeWindow: 900 * time.Millisecond}}
	if got := r.degradeHeadStart(degradeAltDirectHeadStart, 900*time.Millisecond); got != 300*time.Millisecond {
		t.Fatalf("degradeHeadStart(alt, 900ms) = %s, want 300ms", got)
	}
	if got := r.degradeHeadStart(degradePeerRelayHeadStart, 900*time.Millisecond); got != 300*time.Millisecond {
		t.Fatalf("degradeHeadStart(pr, 900ms) = %s, want 300ms", got)
	}
	if got := r.degradeHeadStart(degradeAltDirectHeadStart, 4*time.Second); got != degradeAltDirectHeadStart {
		t.Fatalf("degradeHeadStart(alt, 4s) = %s, want %s", got, degradeAltDirectHeadStart)
	}
}
