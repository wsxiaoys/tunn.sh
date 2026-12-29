package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"math"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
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
					runtime.Gosched()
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
	res := r.handlePathHealth(ctx, cl, pathDirect)
	elapsed := time.Since(start)
	if res != directHealthDowngraded {
		t.Fatalf("handlePathHealth(pathDirect) = %v, want directHealthDowngraded", res)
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

// newAltDirectDegradeRunner constructs a runner on degraded direct path with
// port-hop budget exhausted so handleDirectHealth exercises alt-direct recovery.
func newAltDirectDegradeRunner(t *testing.T, upgradeWindow time.Duration, degradedPort int, cands []link.Candidate, key ed25519.PrivateKey, onRoute func(link.Route)) (*resume.Client, *resume.Manager, *runner, *atomic.Int32, *prTransport) {
	t.Helper()
	cl, mgr := loopbackResumeClientDelayed(t, 260*time.Millisecond)
	var relayDials atomic.Int32
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		HeadStart:            20 * time.Millisecond,
		UpgradeWindow:        upgradeWindow,
		DegradeConfirmDelay:  10 * time.Millisecond,
		DegradeCheckInterval: 20 * time.Millisecond,
		OnRoute:              onRoute,
		startRelayFn: pipeRelayFn(func(c net.Conn) {
			if err := mgr.Serve(c); err != nil {
				_ = c.Close()
			}
		}, &relayDials),
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				resume:  true,
				hostPub: key.Public().(ed25519.PublicKey),
				cands:   cands,
			}, nil
		},
		directRemoteAddrFn: func() net.Addr {
			return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: degradedPort}
		},
	}, tr)
	r.resumeMode = true
	r.setPathTier(pathDirect)
	r.setRouteKind("direct")
	r.portHops.Store(maxPortHops)
	r.observeDirectRTT(550 * time.Millisecond)
	return cl, mgr, r, &relayDials, tr
}

func TestDirectDegradeTriesAltDirectBeforeRelay(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	var mgrRef atomic.Pointer[resume.Manager]
	serveMgr := func(c net.Conn) {
		if err := mgrRef.Load().Serve(c); err != nil {
			_ = c.Close()
		}
	}
	degradedNode := startTestNode(t, key, "", serveMgr)
	altNode := startTestNode(t, key, "", serveMgr)
	routes := make(chan link.Route, 8)
	cands := []link.Candidate{
		{Type: "host", Host: "127.0.0.1", Port: degradedNode.Port},
		{Type: "host", Host: "127.0.0.1", Port: altNode.Port},
	}
	cl, mgr, r, relayDials, tr := newAltDirectDegradeRunner(t, 2*time.Second, degradedNode.Port, cands, key, func(rt link.Route) { routes <- rt })
	mgrRef.Store(mgr)

	var (
		dialMu sync.Mutex
		dialed []netip.AddrPort
	)
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		if ap, ok := udpAddrPort(addr); ok {
			dialMu.Lock()
			dialed = append(dialed, ap)
			dialMu.Unlock()
		}
		return r.quicTransport().Dial(ctx, addr, tlsCfg, qc)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if res := r.handlePathHealth(ctx, cl, pathDirect); res != directHealthHopped {
		t.Fatalf("handlePathHealth(pathDirect) = %v, want directHealthHopped", res)
	}
	if r.currentTier() != pathDirect || r.portHops.Load() != 0 || relayDials.Load() != 0 || tr.calls.Load() != 0 {
		t.Fatalf("post-hop state: tier=%v portHops=%d relayDials=%d prCalls=%d", r.currentTier(), r.portHops.Load(), relayDials.Load(), tr.calls.Load())
	}
	degradedAP := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(degradedNode.Port))
	altAP := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(altNode.Port))
	dialMu.Lock()
	gotDialed := append([]netip.AddrPort(nil), dialed...)
	dialMu.Unlock()
	sawAlt := false
	for _, ap := range gotDialed {
		if ap == degradedAP {
			t.Fatalf("degraded remote %s was dialed during alt-direct probe: %v", degradedAP, gotDialed)
		}
		if ap == altAP {
			sawAlt = true
		}
	}
	if !sawAlt {
		t.Fatalf("alt direct remote %s was not dialed: %v", altAP, gotDialed)
	}
	if qp := r.currentDirectPipe(); qp == nil || qp.activeConn() == nil {
		t.Fatal("currentDirectPipe() was not updated to alt direct connection")
	} else if gotAP, ok := udpAddrPort(qp.activeConn().RemoteAddr()); !ok || gotAP != altAP {
		t.Fatalf("active direct remote = %v, want %s", qp.activeConn().RemoteAddr(), altAP)
	}
	select {
	case rt := <-routes:
		if rt.Kind != "direct" {
			t.Fatalf("emitted route = %q, want direct", rt.Kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnRoute emission after alt-direct switch")
	}
}

func TestDirectDegradeAltDirectRejectsLossyAndFallsThroughToRelay(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	var mgrRef atomic.Pointer[resume.Manager]
	altNode := startTestNode(t, key, "", func(c net.Conn) {
		if err := mgrRef.Load().Serve(c); err != nil {
			_ = c.Close()
		}
	})
	degradedPort := altNode.Port + 1
	if degradedPort > 65535 {
		degradedPort = altNode.Port - 1
	}
	cands := []link.Candidate{
		{Type: "host", Host: "127.0.0.1", Port: degradedPort},
		{Type: "host", Host: "127.0.0.1", Port: altNode.Port},
	}
	cl, mgr, r, relayDials, _ := newAltDirectDegradeRunner(t, 2*time.Second, degradedPort, cands, key, nil)
	mgrRef.Store(mgr)

	var altDials atomic.Int32
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		altDials.Add(1)
		return dialWithMultiPacketLoss(t, ctx, addr, tlsCfg, qc)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if res := r.handlePathHealth(ctx, cl, pathDirect); res != directHealthDowngraded {
		t.Fatalf("handlePathHealth(pathDirect) = %v, want directHealthDowngraded", res)
	}
	if altDials.Load() == 0 || r.currentTier() != pathRelay || relayDials.Load() != 1 {
		t.Fatalf("state: altDials=%d tier=%v relayDials=%d", altDials.Load(), r.currentTier(), relayDials.Load())
	}
}

func TestDirectDegradeNoAltDirectCandidatesFastFallbackToRelay(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	const degradedPort = 44444
	cands := []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: degradedPort}}
	cl, _, r, relayDials, _ := newAltDirectDegradeRunner(t, 8*time.Second, degradedPort, cands, key, nil)

	var directDials atomic.Int32
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		directDials.Add(1)
		return r.quicTransport().Dial(ctx, addr, tlsCfg, qc)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if res := r.handlePathHealth(ctx, cl, pathDirect); res != directHealthDowngraded {
		t.Fatalf("handlePathHealth(pathDirect) = %v, want directHealthDowngraded", res)
	}
	if directDials.Load() != 0 || r.currentTier() != pathRelay || relayDials.Load() != 1 {
		t.Fatalf("state: directDials=%d tier=%v relayDials=%d", directDials.Load(), r.currentTier(), relayDials.Load())
	}
	if elapsed := time.Since(start); elapsed >= 4*time.Second {
		t.Fatalf("fallback took %v, want fast bailout well below 8s UpgradeWindow", elapsed)
	}
}

func TestRunRaceSkipDirectAddrSkipsPrflx(t *testing.T) {
	t.Parallel()

	key := testHostKey(t)
	skippedNode := startTestNode(t, key, "tok-skip-prflx", echoBackend)
	altNode := startTestNode(t, key, "tok-skip-prflx", echoBackend)

	var (
		dialMu sync.Mutex
		dialed []netip.AddrPort
	)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:    "x",
		HeadStart: 20 * time.Millisecond,
	}, tr)
	r.token = "tok-skip-prflx"
	r.tlsx = pinTLSDirect(key.Public().(ed25519.PublicKey), r.token, 0)
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		if ap, ok := udpAddrPort(addr); ok {
			dialMu.Lock()
			dialed = append(dialed, ap)
			dialMu.Unlock()
		}
		return r.quicTransport().Dial(ctx, addr, tlsCfg, qc)
	}

	// Pre-arm punch watcher and buffer two prflx punches: the skipped remote
	// first, then the alternate remote.
	punchCh, unwatch := r.waiter.watchPunchCleanup(r.token)
	r.setPendingPunch(r.token, punchCh, unwatch)
	r.waiter.signalPunch(r.token, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: skippedNode.Port})
	r.waiter.signalPunch(r.token, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: altNode.Port})

	skipAP := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(skippedNode.Port))
	altAP := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(altNode.Port))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w, _, err := r.runRace(ctx, peer{hostPub: key.Public().(ed25519.PublicKey)}, raceOpts{
		allowRelay:     false,
		allowPeerRelay: false,
		skipDirectAddr: skipAP,
	})
	if err != nil {
		t.Fatalf("runRace: %v", err)
	}
	defer w.close()

	dialMu.Lock()
	gotDialed := append([]netip.AddrPort(nil), dialed...)
	dialMu.Unlock()
	for _, ap := range gotDialed {
		if ap == skipAP {
			t.Fatalf("skipped prflx addr %s was dialed: %v", skipAP, gotDialed)
		}
	}
	qp, ok := w.rw.(*quicPipe)
	if !ok || qp.activeConn() == nil {
		t.Fatalf("winner rw = %T, want *quicPipe with activeConn", w.rw)
	}
	if gotAP, ok := udpAddrPort(qp.activeConn().RemoteAddr()); !ok || gotAP != altAP {
		t.Fatalf("winner remote = %v, want %s", qp.activeConn().RemoteAddr(), altAP)
	}
}

// TestUpgradeLoopDirectWANHealthPeerRelayPolicy verifies both steady high-RTT
// and soft-loss peer-relay switch policies for direct-wan vs LAN direct.
func TestUpgradeLoopDirectWANHealthPeerRelayPolicy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		routeKind  string
		oneWay     time.Duration
		initRTT    time.Duration
		lossRate   float64
		wantSwitch bool
	}{
		{"steady-high-rtt-direct-wan-switches", "direct-wan", 120 * time.Millisecond, 240 * time.Millisecond, 0, true},
		{"low-rtt-direct-wan-skips", "direct-wan", 40 * time.Millisecond, 80 * time.Millisecond, 0, false},
		{"high-rtt-lan-direct-skips", "direct", 120 * time.Millisecond, 240 * time.Millisecond, 0, false},
		// 22% soft loss (< 25% DegradeLossRate, so IsLossDegraded stays false) adds +220ms penalty
		// leaving ~250ms candidate RTT headroom on loaded Windows CI runners (from T-136).
		{"soft-loss-direct-wan-switches", "direct-wan", 30 * time.Millisecond, 60 * time.Millisecond, 0.22, true},
		{"soft-loss-lan-direct-skips", "direct", 30 * time.Millisecond, 60 * time.Millisecond, 0.05, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cl, mgr := loopbackResumeClientDelayed(t, tc.oneWay)
			prNode := startTestNode(t, testHostKey(t), "tok", func(c net.Conn) {
				_ = mgr.Serve(c)
			})
			tr := newPRTransport(link.RelayResp{
				OK:     true,
				Relays: []link.RelayOffer{peerRelayOffer("r-fast", "tok", prNode)},
			}, 0)

			routes := make(chan link.Route, 8)
			var logBuf bufWriter
			t.Cleanup(func() {
				if t.Failed() {
					t.Logf("dial debug log:\n%s", logBuf.String())
				}
			})
			cfg := Config{
				Target:               "x",
				LANDialTimeout:       3 * time.Second,
				UpgradeDelay:         20 * time.Millisecond,
				UpgradeBackoff:       []time.Duration{40 * time.Millisecond},
				UpgradeWindow:        3 * time.Second,
				UpgradeCooldown:      50 * time.Millisecond,
				PeerRelayWindow:      2 * time.Second,
				DegradeCheckInterval: 20 * time.Millisecond,
				Log:                  &logBuf,
				Debug:                true,
			}
			var clock *fakeClock
			if tc.wantSwitch {
				cfg.OnRoute = func(rt link.Route) { routes <- rt }
			} else {
				clock = newFakeClock(time.Unix(1_700_000_000, 0))
				cfg.UpgradeDelay = 15 * time.Millisecond
				cfg.UpgradeBackoff = []time.Duration{20 * time.Millisecond}
				cfg.UpgradeWindow = time.Second
				cfg.DegradeCheckInterval = 15 * time.Millisecond
			}
			r := newPeerRelayRunner(t, cfg, tr)
			if clock != nil {
				r.now = clock.Now
				r.newTimer = clock.NewTimer
			}
			r.resumeMode = true
			r.cfg.learnPeer = func(context.Context) (peer, error) { return peer{}, nil }
			r.setPathTier(pathDirect)
			r.setRouteKind(tc.routeKind)
			r.resetDirectHealth(nil, tc.initRTT, false)
			if tc.lossRate > 0 {
				r.health.mu.Lock()
				r.health.lastLossRate = tc.lossRate
				r.health.mu.Unlock()
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.wantSwitch {
				go r.upgradeLoop(ctx, cl)
				select {
				case rt := <-routes:
					if rt.Kind != "peer-relay" {
						t.Fatalf("switched to %q, want peer-relay", rt.Kind)
					}
					if got := r.currentTier(); got != pathPeerRelay {
						t.Fatalf("tier = %v, want pathPeerRelay", got)
					}
					if tr.calls.Load() == 0 {
						t.Fatal("expected peer-relay signaling call, got 0")
					}
				case <-time.After(6 * time.Second):
					t.Fatalf("upgradeLoop did not switch %s to peer-relay", tc.name)
				}
				return
			}

			loopDone := make(chan struct{})
			go func() {
				defer close(loopDone)
				r.upgradeLoop(ctx, cl)
			}()
			for range 6 {
				clock.WaitForDuration(t, 15*time.Millisecond)
				clock.Advance(15 * time.Millisecond)
			}
			clock.WaitForDuration(t, 15*time.Millisecond)
			cancel()
			<-loopDone
			if got := tr.calls.Load(); got != 0 {
				t.Fatalf("peer-relay signaling called %d time(s) for %s, want 0", got, tc.name)
			}
			if got := r.currentTier(); got != pathDirect {
				t.Fatalf("tier = %v, want pathDirect", got)
			}
		})
	}
}

type toggleDelayConn struct {
	net.Conn
	delay  time.Duration
	active *atomic.Bool
}

func (c *toggleDelayConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err == nil && c.active.Load() {
		time.Sleep(c.delay)
	}
	return n, err
}

func (c *toggleDelayConn) Write(b []byte) (int, error) {
	if c.active.Load() {
		time.Sleep(c.delay)
	}
	return c.Conn.Write(b)
}

// TestDirectDegradeAltDirectNoPingPongFlap regresses dual-stack direct upload
// degradation flapping (e.g. IPv6 -> IPv4 -> IPv6 -> IPv4 forever): when
// candidate A degrades and hops to alt-direct B, and B subsequently degrades
// within UpgradeCooldown, recovery must skip both B and A and fall back to
// relay instead of flapping back to A.
func TestDirectDegradeAltDirectNoPingPongFlap(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	var mgrRef atomic.Pointer[resume.Manager]
	var stallB atomic.Bool

	serveA := func(c net.Conn) {
		if err := mgrRef.Load().Serve(c); err != nil {
			_ = c.Close()
		}
	}
	serveB := func(c net.Conn) {
		dc := &toggleDelayConn{Conn: c, delay: 260 * time.Millisecond, active: &stallB}
		if err := mgrRef.Load().Serve(dc); err != nil {
			_ = c.Close()
		}
	}

	nodeA := startTestNode(t, key, "", serveA)
	nodeB := startTestNode(t, key, "", serveB)
	cands := []link.Candidate{
		{Type: "host", Host: "127.0.0.1", Port: nodeA.Port},
		{Type: "host", Host: "127.0.0.1", Port: nodeB.Port},
	}

	cl, mgr, r, relayDials, _ := newAltDirectDegradeRunner(t, 2*time.Second, nodeA.Port, cands, key, nil)
	mgrRef.Store(mgr)
	// Keep UpgradeCooldown well above test duration so nodeA stays in the
	// degraded-direct cooldown ledger when nodeB degrades.
	r.cfg.UpgradeCooldown = 30 * time.Second
	r.cfg.directRemoteAddrFn = nil
	r.directRemoteAddrFn = func() net.Addr {
		if qp := r.currentDirectPipe(); qp != nil && qp.activeConn() != nil {
			return qp.activeConn().RemoteAddr()
		}
		return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: nodeA.Port}
	}

	var (
		dialMu sync.Mutex
		dialed []netip.AddrPort
	)
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		if ap, ok := udpAddrPort(addr); ok {
			dialMu.Lock()
			dialed = append(dialed, ap)
			dialMu.Unlock()
		}
		return r.quicTransport().Dial(ctx, addr, tlsCfg, qc)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	addrA := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(nodeA.Port))
	addrB := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(nodeB.Port))

	// Step 1: nodeA degrades -> hops to alt-direct nodeB.
	if res := r.handlePathHealth(ctx, cl, pathDirect); res != directHealthHopped {
		t.Fatalf("first handlePathHealth = %v, want directHealthHopped", res)
	}
	if qp := r.currentDirectPipe(); qp == nil || qp.activeConn() == nil {
		t.Fatal("expected active direct pipe on nodeB after first hop")
	} else if gotAP, ok := udpAddrPort(qp.activeConn().RemoteAddr()); !ok || gotAP != addrB {
		t.Fatalf("active direct remote after first hop = %v, want %s", qp.activeConn().RemoteAddr(), addrB)
	}
	if relayDials.Load() != 0 {
		t.Fatalf("relayDials after first hop = %d, want 0", relayDials.Load())
	}

	// Step 2: nodeB now stalls under upload too -> must NOT ping-pong back to
	// nodeA; must skip both nodeA and nodeB and downgrade to relay.
	dialMu.Lock()
	dialed = nil
	dialMu.Unlock()
	stallB.Store(true)
	r.portHops.Store(maxPortHops)
	r.observeDirectRTT(550 * time.Millisecond)

	if res := r.handlePathHealth(ctx, cl, pathDirect); res != directHealthDowngraded {
		t.Fatalf("second handlePathHealth = %v, want directHealthDowngraded (must not flap back to nodeA)", res)
	}
	if r.currentTier() != pathRelay {
		t.Fatalf("tier after second degradation = %v, want pathRelay", r.currentTier())
	}
	if relayDials.Load() != 1 {
		t.Fatalf("relayDials after second degradation = %d, want 1", relayDials.Load())
	}
	dialMu.Lock()
	secondDials := append([]netip.AddrPort(nil), dialed...)
	dialMu.Unlock()
	for _, ap := range secondDials {
		if ap == addrA || ap == addrB {
			t.Fatalf("second degradation re-dialed degraded direct addr %s: %v", ap, secondDials)
		}
	}
}

func TestPathControllerDegradedDirectAddrsExpiryAndRoamClear(t *testing.T) {
	t.Parallel()
	var pc pathController
	t0 := time.Unix(1_700_000_000, 0)
	pc.initFP("wifi-a")

	v6 := netip.MustParseAddrPort("[2001:db8::1]:40000")
	v4Mapped := netip.MustParseAddrPort("[::ffff:198.51.100.1]:40000")
	v4 := netip.MustParseAddrPort("198.51.100.1:40000")

	w := &winner{kind: "direct-wan"}
	pc.commitAltDirectDegrade(w, v6, t0)

	got := pc.skippedDirectAddrs(v4Mapped, 30*time.Second, t0.Add(5*time.Second))
	if len(got) != 2 {
		t.Fatalf("skippedDirectAddrs = %v, want 2 entries (%s, %s)", got, v4, v6)
	}
	has := func(addrs []netip.AddrPort, want netip.AddrPort) bool {
		for _, ap := range addrs {
			if ap == want {
				return true
			}
		}
		return false
	}
	if !has(got, v4) || !has(got, v6) {
		t.Fatalf("skippedDirectAddrs = %v, want both %s and %s", got, v4, v6)
	}

	// After cooldown elapses, v6 expires and only current v4 remains.
	gotExpired := pc.skippedDirectAddrs(v4, 30*time.Second, t0.Add(30*time.Second))
	if len(gotExpired) != 1 || gotExpired[0] != v4 {
		t.Fatalf("skippedDirectAddrs after expiry = %v, want [%s]", gotExpired, v4)
	}

	// Re-record v6, then trigger a network roam -> cleared immediately.
	pc.commitAltDirectDegrade(w, v6, t0.Add(31*time.Second))
	dec := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "lte-b",
		at:     t0.Add(32 * time.Second),
	}, roamPolicyCfg{upgradeCooldown: 30 * time.Second})
	if !dec.newEpoch {
		t.Fatal("expected roam to start a new epoch")
	}
	gotAfterRoam := pc.skippedDirectAddrs(v4, 30*time.Second, t0.Add(32*time.Second))
	if len(gotAfterRoam) != 1 || gotAfterRoam[0] != v4 {
		t.Fatalf("skippedDirectAddrs after roam = %v, want [%s]", gotAfterRoam, v4)
	}
}
