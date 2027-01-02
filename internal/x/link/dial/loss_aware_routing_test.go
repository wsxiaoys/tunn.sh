package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/testing/natlab"
)

// dropPacketConn wraps a net.PacketConn and drops outgoing UDP datagrams when
// dropFn returns true. Used to trigger deterministic QUIC packet loss in unit
// tests without flakiness.
type dropPacketConn struct {
	net.PacketConn
	dropFn    func(seq int64, dst net.Addr) bool
	dropPktFn func(seq int64, p []byte, dst net.Addr) bool
	seq       atomic.Int64
}

func (d *dropPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	n := d.seq.Add(1)
	if d.dropFn != nil && d.dropFn(n, addr) {
		return len(p), nil
	}
	if d.dropPktFn != nil && d.dropPktFn(n, p, addr) {
		return len(p), nil
	}
	return d.PacketConn.WriteTo(p, addr)
}

// ── Peer-Relay runtime degradation & cooldown ────────────────────────────────

func TestPeerRelayRuntimeDegradeToDirectAndCooldown(t *testing.T) {
	t.Parallel()

	// High-latency live peer-relay link (~250ms RTT -> 500ms+ confirm RTT) so
	// degradation confirms cleanly, while a local loopback direct node is fast.
	cl, mgr := loopbackResumeClientDelayed(t, 260*time.Millisecond)
	key := testHostKey(t)
	node := startTestNode(t, key, "", func(c net.Conn) {
		if err := mgr.Serve(c); err != nil {
			_ = c.Close()
		}
	})

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	routes := make(chan link.Route, 8)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, newUpgradeTestConfig(t, Config{
		Target:               "x",
		HeadStart:            20 * time.Millisecond,
		PeerRelayWindow:      50 * time.Millisecond,
		UpgradeDelay:         10 * time.Millisecond,
		UpgradeCooldown:      30 * time.Second,
		UpgradeBackoff:       []time.Duration{10 * time.Second},
		DegradeCheckInterval: 25 * time.Millisecond,
		DegradeConfirmDelay:  15 * time.Millisecond,
		OnRoute:              func(rt link.Route) { routes <- rt },
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				resume:  true,
				hostPub: key.Public().(ed25519.PublicKey),
				cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
			}, nil
		},
	}), tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.resumeMode = true

	// Install a peer-relay path (not direct): currentDirectPipe() MUST stay nil.
	dummyPR := &quicPipe{}
	r.setPathTier(pathPeerRelay)
	r.setRouteKind("peer-relay")
	r.pathCtrl.setActivePeerRelay("r1")
	r.setActiveDirect(&winner{kind: "peer-relay", relayName: "r1", rw: dummyPR})
	if r.currentDirectPipe() != nil {
		t.Fatal("currentDirectPipe() must be nil while riding pathPeerRelay")
	}
	if r.currentPeerRelayPipe() != dummyPR {
		t.Fatal("currentPeerRelayPipe() was not set for pathPeerRelay")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.upgradeLoop(ctx, cl)
	}()

	// Pass initial delay so upgradeLoop arms degradeWake and periodic health.
	clock.WaitForDuration(t, 10*time.Millisecond)
	clock.Advance(10 * time.Millisecond)

	// Wait for the initial upgrade or trigger degradation via observeDirectRTT.
	// Note: because learnPeer immediately offers the fast direct node, either
	// the initial upgrade OR degrade switches to direct. To test specifically
	// the degrade path during a long upgrade backoff, we verify degradeWake
	// directly in the next subtest; here verify peer-relay -> direct lands and
	// never triggers portHops.
	rt := awaitRouteWithFakeClock(t, routes, clock, 25*time.Millisecond, 3*r.cfg.UpgradeWindow, nil)
	if rt.Kind != "direct" {
		t.Fatalf("route = %q, want direct", rt.Kind)
	}
	if r.portHops.Load() != 0 {
		t.Fatalf("portHops = %d, want 0 (tryPortHop is direct-only)", r.portHops.Load())
	}
	if r.currentTier() != pathDirect {
		t.Fatalf("tier = %v, want pathDirect", r.currentTier())
	}
	if r.currentDirectPipe() == nil {
		t.Fatal("currentDirectPipe() should be non-nil after switching to direct")
	}
	if r.currentPeerRelayPipe() != nil {
		t.Fatal("currentPeerRelayPipe() should be nil after switching to direct")
	}
	cancel()
	<-done
}

func TestPeerRelayRuntimeDegradeToAlternatePeerRelayAndRoamReset(t *testing.T) {
	t.Parallel()

	// Live peer-relay r1 has high RTT (~260ms one-way => ~520ms RTT >= HardRTT).
	cl, mgr := loopbackResumeClientDelayed(t, 260*time.Millisecond)
	key := testHostKey(t)
	hostKeyLine := authKeyLine(t, key)

	// Alternate peer-relay r2 is fast (loopback) and serves resume.
	sim1 := startSimV3(t, key, "tok-r1", true, 5*time.Millisecond, 5*time.Second, func(c net.Conn) {
		if err := mgr.Serve(c); err != nil {
			_ = c.Close()
		}
	}, nil)
	sim2 := startSimV3(t, key, "tok-r2", true, 5*time.Millisecond, 5*time.Second, func(c net.Conn) {
		if err := mgr.Serve(c); err != nil {
			_ = c.Close()
		}
	}, nil)

	tr := newPRTransport(link.RelayResp{
		OK: true,
		Relays: []link.RelayOffer{
			{
				Name:          "r1",
				Token:         "bind-r1",
				VNI:           301,
				PunchToken:    "tok-r1",
				TargetHostKey: hostKeyLine,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim1.Port}},
			},
			{
				Name:          "r2",
				Token:         "bind-r2",
				VNI:           302,
				PunchToken:    "tok-r2",
				TargetHostKey: hostKeyLine,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim2.Port}},
			},
		},
	}, 0)

	var (
		dialMu   sync.Mutex
		dialVNIs []uint32
	)
	routes := make(chan link.Route, 8)
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		PeerRelayWindow:      500 * time.Millisecond,
		UpgradeWindow:        2 * time.Second,
		UpgradeCooldown:      30 * time.Second,
		DegradeConfirmDelay:  10 * time.Millisecond,
		DegradeCheckInterval: 20 * time.Millisecond,
		OnRoute:              func(rt link.Route) { routes <- rt },
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: key.Public().(ed25519.PublicKey), resume: true}, nil
		},
	}, tr)
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		ga, ok := addr.(geneve.Addr)
		if !ok {
			return nil, errors.New("unexpected non-geneve addr")
		}
		dialMu.Lock()
		dialVNIs = append(dialVNIs, ga.VNI)
		dialMu.Unlock()
		port := sim1.Port
		if ga.VNI == 302 {
			port = sim2.Port
		}
		return r.quicTransport().Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}, tlsCfg, qc)
	}
	r.resumeMode = true
	r.setPathTier(pathPeerRelay)
	r.setRouteKind("peer-relay")
	r.pathCtrl.setActivePeerRelay("r1")
	r.pathCtrl.initFP("wifi-1")
	r.setActiveDirect(&winner{kind: "peer-relay", relayName: "r1", rw: &quicPipe{}})

	// Seed degraded RTT on r1 to mark health suspect, then invoke handlePathHealth.
	r.observeDirectRTT(550 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := r.handlePathHealth(ctx, cl, pathPeerRelay)
	if res != directHealthDowngraded {
		t.Fatalf("handlePathHealth(pathPeerRelay) = %v, want directHealthDowngraded", res)
	}
	if r.currentTier() != pathPeerRelay {
		t.Fatalf("tier = %v, want pathPeerRelay (alternate r2)", r.currentTier())
	}
	if got := r.pathCtrl.activePeerRelayName(); got != "r2" {
		t.Fatalf("activePeerRelayName = %q, want r2", got)
	}
	if r.currentDirectPipe() != nil {
		t.Fatal("currentDirectPipe() must stay nil on peer-relay -> peer-relay swap")
	}
	if r.currentPeerRelayPipe() == nil {
		t.Fatal("currentPeerRelayPipe() must be set to r2's quicPipe")
	}
	dialMu.Lock()
	gotVNIs := append([]uint32(nil), dialVNIs...)
	dialMu.Unlock()
	for _, vni := range gotVNIs {
		if vni == 301 {
			t.Fatalf("degraded relay r1 (VNI 301) was dialed during degrade probe: %v", gotVNIs)
		}
	}
	if !r.pathCtrl.isPeerRelayDegraded("r1", r.upgradeCooldown(), r.clockNow()) {
		t.Fatal("r1 should be recorded in degraded peer-relay cooldown")
	}

	// Roam epoch change must reset degraded peer-relay cooldown.
	r.pathCtrl.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "cell-1",
		at:     r.clockNow(),
	}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})
	if r.pathCtrl.isPeerRelayDegraded("r1", r.upgradeCooldown(), r.clockNow()) {
		t.Fatal("degraded peer-relay cooldown should reset on roam epoch change")
	}
}

func TestPeerRelayRuntimeLossDowngradeToCentralRelayAndCooldown(t *testing.T) {
	t.Parallel()

	// Real local QUIC peer-relay connection over a lossy UDP socket that drops
	// 40% of outgoing packets once dropEnabled is toggled on.
	cl, mgr := loopbackResumeClient(t)
	key := testHostKey(t)
	sim := startSimV3(t, key, "tok-lossy-pr", true, 5*time.Millisecond, 5*time.Second, echoBackend, nil)

	var dropEnabled atomic.Bool
	rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	dpc := &dropPacketConn{
		PacketConn: rawPC,
		dropFn: func(seq int64, _ net.Addr) bool {
			// Drop 2 of every 5 packets (40% >= pathscore.DegradeSevereLossRate 30%).
			return dropEnabled.Load() && (seq%5 == 0 || seq%5 == 2)
		},
	}
	qtr := &quic.Transport{Conn: dpc}
	t.Cleanup(func() {
		_ = qtr.Close()
		_ = rawPC.Close()
	})

	tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-lossy-pr", 0)
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	qconn, err := qtr.Dial(dialCtx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sim.Port}, tlsx, quicConfig())
	if err != nil {
		t.Fatalf("dial peer-relay QUIC: %v", err)
	}
	st, err := qconn.OpenStreamSync(dialCtx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	prPipe := &quicPipe{st: st, conn: qconn}
	t.Cleanup(func() { _ = prPipe.Close() })

	// No direct or alternate peer-relay available -> must downgrade to central relay.
	hostKeyLine := authKeyLine(t, key)
	var prDialCalls atomic.Int32
	tr := newPRTransport(link.RelayResp{
		OK: true,
		Relays: []link.RelayOffer{{
			Name:          "r1",
			Token:         "bind-r1",
			VNI:           401,
			PunchToken:    "tok-lossy-pr",
			TargetHostKey: hostKeyLine,
			Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim.Port}},
		}},
	}, 0)

	relayRoutes := make(chan link.Route, 8)
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		PeerRelayWindow:      100 * time.Millisecond,
		UpgradeDelay:         10 * time.Millisecond,
		UpgradeWindow:        300 * time.Millisecond,
		UpgradeCooldown:      30 * time.Second,
		UpgradeBackoff:       []time.Duration{30 * time.Second},
		DegradeCheckInterval: 20 * time.Millisecond,
		DegradeConfirmDelay:  15 * time.Millisecond,
		OnRoute:              func(rt link.Route) { relayRoutes <- rt },
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: key.Public().(ed25519.PublicKey), resume: true}, nil
		},
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			c1, s1 := net.Pipe()
			go func() {
				if err := mgr.Serve(s1); err != nil {
					_ = s1.Close()
				}
			}()
			ch <- &winner{kind: "relay", rw: &trackedDuplex{Conn: c1}}
		},
	}, tr)
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		prDialCalls.Add(1)
		return nil, errors.New("should not redial skipped r1")
	}
	r.resumeMode = true
	r.setPathTier(pathPeerRelay)
	r.setRouteKind("peer-relay")
	r.pathCtrl.setActivePeerRelay("r1")
	r.setActiveDirect(&winner{kind: "peer-relay", relayName: "r1", rw: prPipe})

	// Enable 40% loss and pump traffic across prPipe so QUIC declares packet loss.
	dropEnabled.Store(true)
	pumpStop := make(chan struct{})
	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		payload := make([]byte, 1200)
		buf := make([]byte, 1200)
		for {
			select {
			case <-pumpStop:
				return
			default:
			}
			_ = prPipe.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
			_, _ = prPipe.Write(payload)
			_ = prPipe.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			_, _ = prPipe.Read(buf)
		}
	}()
	defer func() {
		close(pumpStop)
		<-pumpDone
	}()

	// Wait until QUIC reports >= DirectDegradeMinPackets sent with >= 30% loss.
	eventually(t, 5*time.Second, "peer-relay QUIC stats to observe packet loss", func() bool {
		st := qconn.ConnectionStats()
		return st.PacketsSent >= DirectDegradeMinPackets && st.PacketsLost >= 3
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Run upgradeLoop: even with a 30s upgrade backoff, periodic health checks
	// (20ms) must detect the loss on activePeerRelayPipe and downgrade to relay!
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		r.upgradeLoop(ctx, cl)
	}()

	select {
	case rt := <-relayRoutes:
		if rt.Kind != "relay" {
			t.Fatalf("downgraded route = %q, want relay", rt.Kind)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("upgradeLoop did not downgrade lossy peer-relay to central relay")
	}
	cancel()
	<-loopDone

	if r.currentTier() != pathRelay {
		t.Fatalf("tier = %v, want pathRelay", r.currentTier())
	}
	if r.currentPeerRelayPipe() != nil {
		t.Fatal("currentPeerRelayPipe() should be nil after downgrade to relay")
	}
	if !r.pathCtrl.isPeerRelayDegraded("r1", r.upgradeCooldown(), r.clockNow()) {
		t.Fatal("r1 should be in degraded peer-relay cooldown after downgrade to relay")
	}
	// Verify a subsequent upgrade probe skips degraded r1.
	w, _ := r.probeUpgradeOpts(context.Background(), true, nil)
	if w != nil {
		w.close()
		t.Fatalf("probeUpgradeOpts unexpectedly returned %+v (r1 should be skipped)", w)
	}
	if got := prDialCalls.Load(); got != 0 {
		t.Fatalf("dialFn called %d times, want 0 (degraded r1 must be skipped during cooldown)", got)
	}
}

// dialWithMultiPacketLoss dials via a fresh dropPacketConn-backed transport and
// deterministically triggers >= minHandshakeLossDegraded (2+) lost packets on
// the resulting *quic.Conn before returning it to dialWinner, using RFC 9002
// kPacketThreshold=3 on an auxiliary unidirectional stream so there is zero PTO
// timing flakiness.
func dialWithMultiPacketLoss(t *testing.T, ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
	t.Helper()
	var (
		armed    atomic.Bool
		attempts atomic.Int32
	)
	rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	// Drop only 1-RTT short-header STREAM datagrams (RFC 9000 §17.3: bit 7 == 0,
	// >= 900 bytes) and disable DPLPMTUD on the test transport:
	//  - quic-go excludes non-ack-eliciting ACK-only packets and Path MTU probe
	//    packets (IsPathMTUProbePacket) from ConnectionStats.PacketsLost.
	//  - quic-go flushes outgoing packets asynchronously via sendQueue, so a
	//    1200-byte long-header (bit 7 == 1) coalesced Initial+Handshake Finished
	//    datagram can still reach WriteTo after qtr.Dial returns and armed is
	//    set. Dropping it consumes a drop slot and stalls server handshake
	//    completion until Handshake PTO fires, letting 1-RTT PTO probes (which do
	//    not increment PacketsLost) mask kPacketThreshold loss detection.
	dpc := &dropPacketConn{
		PacketConn: rawPC,
		dropPktFn: func(_ int64, p []byte, _ net.Addr) bool {
			return armed.Load() && len(p) >= 900 && p[0]&0x80 == 0 && attempts.Add(1) <= 3
		},
	}
	qtr := &quic.Transport{Conn: dpc}
	t.Cleanup(func() {
		_ = qtr.Close()
		_ = rawPC.Close()
	})
	dialQC := &quic.Config{}
	if qc != nil {
		dialQC = qc.Clone()
	}
	dialQC.DisablePathMTUDiscovery = true
	qconn, err := qtr.Dial(ctx, addr, tlsCfg, dialQC)
	if err != nil {
		return nil, err
	}
	ust, err := qconn.OpenUniStream()
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	armed.Store(true)
	chunk := make([]byte, 1000)
	for range 12 {
		if _, werr := ust.Write(chunk); werr != nil {
			_ = qconn.CloseWithError(0, "")
			return nil, werr
		}
	}
	_ = ust.Close()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for qconn.ConnectionStats().PacketsLost < minHandshakeLossDegraded {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			_ = qconn.CloseWithError(0, "")
			return nil, ctx.Err()
		case <-deadline.C:
			st := qconn.ConnectionStats()
			_ = qconn.CloseWithError(0, "")
			return nil, fmt.Errorf("timed out waiting for multi-packet QUIC loss (sent=%d lost=%d dropped=%d)", st.PacketsSent, st.PacketsLost, attempts.Load())
		}
	}
	return qconn, nil
}

// ── Cold-start runRace lossy winner deferral ─────────────────────────────────

func TestColdStartRunRaceCleanWinnerBeatsLossyWinner(t *testing.T) {
	t.Parallel()

	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)

	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	relayCh := make(chan struct{})
	r := &runner{
		cfg: Config{
			Target:           "x",
			Log:              io.Discard,
			LANDialTimeout:   5 * time.Second,
			HeadStart:        20 * time.Millisecond,
			WanWindow:        20 * time.Millisecond,
			PeerRelayWindow:  20 * time.Millisecond,
			LossyGraceWindow: 2 * time.Second,
			startRelayFn: func(ctx context.Context, ch chan<- *winner) {
				// Wait until runRace defers the multi-packet lossy direct winner
				// and arms LossyGraceWindow, then offer a clean relay winner.
				select {
				case <-relayCh:
				case <-ctx.Done():
					return
				}
				ch <- &winner{kind: "relay", rw: nopDuplex{}}
			},
		},
		transport:   tr,
		upgradeKick: make(chan struct{}, 1),
		degradeWake: make(chan struct{}, 1),
	}
	if err := r.initUDP(context.Background(), &r.waiter); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.shutdownUDP)
	var (
		dialErrMu sync.Mutex
		dialErr   error
	)
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		qcConn, derr := dialWithMultiPacketLoss(t, ctx, addr, tlsCfg, qc)
		if derr != nil {
			dialErrMu.Lock()
			dialErr = derr
			dialErrMu.Unlock()
		}
		return qcConn, derr
	}
	r.tlsx = pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0)

	// Release the clean relay deterministically the instant runRace defers the
	// lossy direct winner and arms LossyGraceWindow.
	var releaseOnce sync.Once
	r.newTimer = func(d time.Duration) (<-chan time.Time, func() bool) {
		if d == r.cfg.LossyGraceWindow {
			releaseOnce.Do(func() { close(relayCh) })
		}
		tm := time.NewTimer(d)
		return tm.C, tm.Stop
	}

	p := peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	w, _, err := r.runRace(ctx, p, raceOpts{allowRelay: true, allowPeerRelay: false})
	if err != nil {
		dialErrMu.Lock()
		derr := dialErr
		dialErrMu.Unlock()
		t.Fatalf("runRace: %v (dialFn err=%v)", err, derr)
	}
	defer w.close()
	if w.kind != "relay" {
		t.Fatalf("winner.kind = %q (handshakeLost=%d), want clean relay beating lossy direct", w.kind, w.handshakeLost)
	}
}

func TestColdStartRunRaceLossyFallbackAdoptedWhenNoCleanWinner(t *testing.T) {
	t.Parallel()

	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)

	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := &runner{
		cfg: Config{
			Target:           "x",
			Log:              io.Discard,
			LANDialTimeout:   5 * time.Second,
			HeadStart:        20 * time.Millisecond,
			WanWindow:        20 * time.Millisecond,
			PeerRelayWindow:  20 * time.Millisecond,
			LossyGraceWindow: 150 * time.Millisecond,
			startRelayFn: func(ctx context.Context, _ chan<- *winner) {
				// Relay never answers: lossy direct must be adopted after grace window.
				<-ctx.Done()
			},
		},
		transport:   tr,
		upgradeKick: make(chan struct{}, 1),
		degradeWake: make(chan struct{}, 1),
	}
	if err := r.initUDP(context.Background(), &r.waiter); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.shutdownUDP)
	var (
		dialErrMu sync.Mutex
		dialErr   error
	)
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		qcConn, derr := dialWithMultiPacketLoss(t, ctx, addr, tlsCfg, qc)
		if derr != nil {
			dialErrMu.Lock()
			dialErr = derr
			dialErrMu.Unlock()
		}
		return qcConn, derr
	}
	r.tlsx = pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0)

	p := peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	w, _, err := r.runRace(ctx, p, raceOpts{allowRelay: true, allowPeerRelay: false})
	if err != nil {
		dialErrMu.Lock()
		derr := dialErr
		dialErrMu.Unlock()
		t.Fatalf("runRace: %v (dialFn err=%v)", err, derr)
	}
	defer w.close()
	if w.kind != "direct" {
		t.Fatalf("winner.kind = %q, want direct fallback", w.kind)
	}
	if w.handshakeLost < minHandshakeLossDegraded {
		t.Fatalf("expected handshakeLost >= %d on lossy fallback, got %d", minHandshakeLossDegraded, w.handshakeLost)
	}
}

func TestColdStartRunRaceCleanWinnerZeroAddedLatency(t *testing.T) {
	t.Parallel()

	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:           "x",
		HeadStart:        200 * time.Millisecond,
		LossyGraceWindow: 5 * time.Second, // huge grace window; must not be waited on clean path
	}, tr)
	r.tlsx = pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0)

	p := peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	w, _, err := r.runRace(ctx, p, raceOpts{allowRelay: true, allowPeerRelay: false})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("runRace: %v", err)
	}
	defer w.close()
	if w.kind != "direct" || w.handshakeLost != 0 {
		t.Fatalf("winner = {kind:%q handshakeLost:%d}, want clean direct", w.kind, w.handshakeLost)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("clean path took %s; must not wait for LossyGraceWindow (5s)", elapsed)
	}
}

// ── Relay-First carryoverSwap rejecting lossy direct-wan ─────────────────────

func TestCarryoverSwapRejectsLossyDirectWAN(t *testing.T) {
	t.Parallel()

	t.Run("HandshakeLostRejected", func(t *testing.T) {
		t.Parallel()
		cl, mgr := loopbackResumeClient(t)

		r := &runner{
			cfg: Config{
				Log:                io.Discard,
				CarryoverSwapDelay: -1,
			},
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
		}
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")

		c1, s1 := net.Pipe()
		go func() {
			if err := mgr.Serve(s1); err != nil {
				_ = s1.Close()
			}
		}()
		td := &trackedDuplex{Conn: c1}
		carry := make(chan *winner, 1)
		carry <- &winner{
			kind:          "direct-wan",
			rw:            td,
			rtt:           5 * time.Millisecond,
			handshakeLost: 2,
		}
		close(carry)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.carryoverSwap(ctx, cl, carry)

		if r.currentTier() != pathRelay {
			t.Fatalf("tier = %v, want pathRelay (lossy carryover must be rejected)", r.currentTier())
		}
		if !td.closed.Load() {
			t.Fatal("rejected lossy carryover winner was not closed")
		}
	})

	t.Run("ReattachLossRejected", func(t *testing.T) {
		t.Parallel()
		// Use a delayed relay client (liveRTT ~240ms) so the direct-wan
		// candidate's RTT easily passes hysteresis and DirectDegradeHardRTT;
		// rejection can only come from PacketsLost > lostBefore.
		cl, mgr := loopbackResumeClientDelayed(t, 120*time.Millisecond)
		key := testHostKey(t)
		node := startTestNode(t, key, "", func(c net.Conn) {
			if err := mgr.Serve(c); err != nil {
				_ = c.Close()
			}
		})

		// Complete a clean QUIC handshake first (handshakeLost == 0). On the
		// first stream Write (probeRTT's PING inside SwapTransportIf), send 6
		// 1000-byte chunks on an auxiliary unidirectional stream so each chunk
		// occupies its own 1-RTT packet: drop the first 3 (P1..P3) and deliver
		// the next 3 (P4..P6). Receiving ACK(P4..P6) satisfies RFC 9002's
		// kPacketThreshold=3 in detectLostPackets (unlike PTO QueueProbePacket,
		// which calls DeclareLost without incrementing PacketsLost) and forces
		// PacketsLost > lostBefore before probeRTT's PING/PONG completes.
		var dropReattach atomic.Bool
		var dropAttempts atomic.Int32
		var dropped atomic.Int32
		var droppedLens [3]atomic.Int32
		var armOnce sync.Once
		var injErr error
		rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		dpc := &dropPacketConn{
			PacketConn: rawPC,
			dropPktFn: func(_ int64, p []byte, _ net.Addr) bool {
				if dropReattach.Load() {
					idx := dropAttempts.Add(1)
					if idx <= 3 {
						droppedLens[idx-1].Store(int32(len(p)))
						dropped.Add(1)
						return true
					}
				}
				return false
			},
		}
		qtr := &quic.Transport{Conn: dpc}
		t.Cleanup(func() {
			_ = qtr.Close()
			_ = rawPC.Close()
		})

		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0)
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		qconn, err := qtr.Dial(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}, tlsx, quicConfig())
		if err != nil {
			t.Fatalf("dial direct-wan QUIC: %v", err)
		}
		st, err := qconn.OpenStreamSync(dctx)
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		qp := &quicPipe{
			st:   st,
			conn: qconn,
			onWrite: func() {
				armOnce.Do(func() {
					ust, uerr := qconn.OpenUniStream()
					if uerr != nil {
						injErr = uerr
						return
					}
					dropReattach.Store(true)
					chunk := make([]byte, 1000)
					for range 6 {
						if _, werr := ust.Write(chunk); werr != nil {
							injErr = werr
							return
						}
					}
					_ = ust.Close()
					// Wait for the peer's ACK of P4..P6 to be processed so
					// detectLostPackets increments PacketsLost before PING/PONG
					// completes and accept(probeRTT) runs.
					deadline := time.NewTimer(2 * time.Second)
					ticker := time.NewTicker(time.Millisecond)
					for qconn.ConnectionStats().PacketsLost == 0 {
						select {
						case <-ticker.C:
						case <-deadline.C:
							ticker.Stop()
							deadline.Stop()
							injErr = errors.New("timed out waiting for PacketsLost > 0 after ACK(P4..P6)")
							return
						}
					}
					ticker.Stop()
					deadline.Stop()
				})
			},
		}
		t.Cleanup(func() { _ = qp.Close() })

		// Wait for post-handshake QUIC control frames (HANDSHAKE_DONE / tickets /
		// delayed ACKs) to settle so they cannot consume the 3-packet drop budget
		// once probeRTT arms dropReattach.
		idleDeadline := time.NewTimer(2 * time.Second)
		idleTicker := time.NewTicker(10 * time.Millisecond)
		lastSeq := dpc.seq.Load()
		idleSince := time.Now()
		for settled := false; !settled; {
			select {
			case <-idleTicker.C:
				if cur := dpc.seq.Load(); cur != lastSeq {
					lastSeq = cur
					idleSince = time.Now()
					continue
				}
				if time.Since(idleSince) >= 50*time.Millisecond {
					settled = true
				}
			case <-idleDeadline.C:
				settled = true
			}
		}
		idleTicker.Stop()
		idleDeadline.Stop()

		var (
			acceptCalled   bool
			gotCandRTT     time.Duration
			gotLiveRTT     time.Duration
			gotHasLoss     bool
			gotPacketsLost uint64
			gotLostBefore  uint64
		)
		r := &runner{
			cfg: Config{
				Log:                io.Discard,
				CarryoverSwapDelay: -1,
			},
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
			onCarryoverAccept: func(candRTT, liveRTT time.Duration, hasLoss bool, packetsLost, lostBefore uint64) {
				acceptCalled = true
				gotCandRTT = candRTT
				gotLiveRTT = liveRTT
				gotHasLoss = hasLoss
				gotPacketsLost = packetsLost
				gotLostBefore = lostBefore
			},
		}
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")

		carry := make(chan *winner, 1)
		carry <- &winner{
			kind:          "direct-wan",
			rw:            qp,
			rtt:           5 * time.Millisecond,
			handshakeLost: 0,
		}
		close(carry)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.carryoverSwap(ctx, cl, carry)

		if injErr != nil {
			t.Fatalf("loss injection failed: %v", injErr)
		}
		if got := dropped.Load(); got != 3 {
			t.Fatalf("loss injection did not fire as expected during probeRTT: dropped = %d, want 3", got)
		}
		if !acceptCalled {
			t.Fatal("carryoverSwap never reached accept callback")
		}
		if gotPacketsLost <= gotLostBefore {
			t.Fatalf("PacketsLost did not advance at accept: PacketsLost=%d lostBefore=%d (candRTT=%s liveRTT=%s)",
				gotPacketsLost, gotLostBefore, gotCandRTT, gotLiveRTT)
		}
		if !gotHasLoss {
			t.Fatalf("hasLoss = false at accept despite PacketsLost=%d > lostBefore=%d", gotPacketsLost, gotLostBefore)
		}
		if gotCandRTT >= DirectDegradeHardRTT || !r.pathCtrl.canCarryoverTo(pathSnapshot{
			Tier:    pathDirect,
			Kind:    "direct-wan",
			RTT:     gotCandRTT,
			LossDeg: false,
		}, gotLiveRTT) {
			t.Fatalf("RTT/hysteresis alone would reject candidate (candRTT=%s liveRTT=%s); rejection is masked by RTT",
				gotCandRTT, gotLiveRTT)
		}
		if r.currentTier() != pathRelay {
			st := qconn.ConnectionStats()
			t.Fatalf("tier = %v, want pathRelay (carryover with reattach packet loss must be rejected); dropped=%d lens=[%d %d %d] PacketsSent=%d PacketsLost=%d",
				r.currentTier(), dropped.Load(), droppedLens[0].Load(), droppedLens[1].Load(), droppedLens[2].Load(), st.PacketsSent, st.PacketsLost)
		}
	})
}

func TestSingleHandshakeLossNotFatal(t *testing.T) {
	t.Parallel()

	t.Run("runRace_does_not_stall_on_single_packet_loss", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		node := startTestNode(t, key, "", echoBackend)

		var dropCount atomic.Int32
		r := &runner{
			cfg: Config{
				Target:           "x",
				Log:              io.Discard,
				HeadStart:        200 * time.Millisecond,
				LossyGraceWindow: 5 * time.Second, // huge; must NOT be waited on single loss
				startRelayFn: func(ctx context.Context, _ chan<- *winner) {
					<-ctx.Done()
				},
			},
			transport:   newPRTransport(link.RelayResp{Error: "no peer relay"}, 0),
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
			udpTransport: udpTransport{
				newSocket: func() (net.PacketConn, error) {
					pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
					if err != nil {
						return nil, err
					}
					return &dropPacketConn{
						PacketConn: pc,
						dropFn: func(_ int64, _ net.Addr) bool {
							// Drop exactly 1 Initial packet -> real PacketsLost == 1.
							return dropCount.Add(1) == 1
						},
					}, nil
				},
			},
		}
		if err := r.initUDP(context.Background(), &r.waiter); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.shutdownUDP)
		r.tlsx = pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0)

		p := peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}}}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		start := time.Now()
		w, _, err := r.runRace(ctx, p, raceOpts{allowRelay: true, allowPeerRelay: false})
		elapsed := time.Since(start)
		if err != nil || w == nil {
			t.Fatalf("runRace = (%v, %v), want direct winner", w, err)
		}
		defer w.close()
		if w.kind != "direct" {
			t.Fatalf("winner.kind = %q, want direct", w.kind)
		}
		if w.handshakeLost != 1 {
			t.Fatalf("handshakeLost = %d, want 1", w.handshakeLost)
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("single handshake loss took %s; must not stall for LossyGraceWindow (5s)", elapsed)
		}
	})

	t.Run("carryoverSwap_accepts_single_handshake_loss_when_reattach_is_clean", func(t *testing.T) {
		t.Parallel()
		cl, mgr := loopbackResumeClientDelayed(t, 120*time.Millisecond)
		key := testHostKey(t)
		node := startTestNode(t, key, "", func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		})

		rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		qtr := &quic.Transport{Conn: rawPC}
		t.Cleanup(func() {
			_ = qtr.Close()
			_ = rawPC.Close()
		})
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		qconn, err := qtr.Dial(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0), quicConfig())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		st, err := qconn.OpenStreamSync(dctx)
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		qp := &quicPipe{st: st, conn: qconn}
		t.Cleanup(func() { _ = qp.Close() })

		r := &runner{
			cfg:         Config{Log: io.Discard, CarryoverSwapDelay: -1},
			upgradeKick: make(chan struct{}, 1),
			degradeWake: make(chan struct{}, 1),
		}
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")

		carry := make(chan *winner, 1)
		carry <- &winner{
			kind:          "direct-wan",
			rw:            qp,
			rtt:           5 * time.Millisecond,
			handshakeLost: 1, // single pre-pinhole PTO
		}
		close(carry)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.carryoverSwap(ctx, cl, carry)

		if r.currentTier() != pathDirect {
			t.Fatalf("tier = %v, want pathDirect (single handshakeLost==1 with clean reattach must succeed)", r.currentTier())
		}
	})
}

func TestPeerRelayNotBannedDuringMinDwell(t *testing.T) {
	t.Parallel()

	t.Run("probeUpgradeOpts_in_race_MinDwell_rejection_does_not_ban_faster_relay", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		fastSim := startSimV3(t, key, "tok-dwell-fast", true, 2*time.Millisecond, 5*time.Second, echoBackend, nil)

		tr := &stubRelayTransport{
			RelayStreamFn: func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				onOffer(link.RelayOffer{
					Name:          "r-fast-dwell",
					VNI:           611,
					Token:         "bind-fast-dwell",
					TargetHostKey: authKeyLine(t, key),
					PunchToken:    "tok-dwell-fast",
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: fastSim.Port}},
				})
				return link.RelayResp{OK: true}, nil
			},
		}

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		r := newPeerRelayRunner(t, Config{
			Target:        "x",
			UpgradeWindow: 2 * time.Second,
			learnPeer:     func(context.Context) (peer, error) { return peer{hostPub: key.Public().(ed25519.PublicKey)}, nil },
		}, tr)
		r.now = clock.Now
		// Simulate carryoverSwap committing r-cur at t=0, then probing at t=1s (< MinDwell=5s).
		r.pathCtrl.commitSwap(&winner{kind: "peer-relay", relayName: "r-cur"}, clock.Now())
		clock.Advance(time.Second)

		r.dialFn = func(ctx context.Context, _ net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			return r.quicTransport().Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: fastSim.Port}, tlsCfg, qc)
		}

		const curRTT = 120 * time.Millisecond
		accept := func(w *winner) bool {
			return r.pathCtrl.canSwitchTo(pathSnapshot{
				Tier:    tierForKind(w.kind),
				Kind:    w.kind,
				RTT:     w.rtt,
				LossDeg: w.isHandshakeLossy(),
			}, curRTT, true, r.minDwell(), r.clockNow())
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		w, _ := r.probeUpgradeOpts(ctx, true, accept)
		if w != nil {
			w.close()
			t.Fatalf("probeUpgradeOpts unexpectedly accepted winner %+v during MinDwell", w)
		}
		if r.pathCtrl.isPeerRelayRejected("r-fast-dwell", clock.Now()) {
			t.Fatal("r-fast-dwell was falsely banned in rejectedPeerRelays during MinDwell")
		}
	})

	t.Run("upgradeLoopFrom_after_carryover_peer_relay_waits_out_MinDwell_without_banning_faster_relay", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			// Run the full carryover + upgradeLoopFrom + Geneve peer-relay QUIC
			// flow over in-memory net.Pipe + natlab endpoints inside a synctest
			// bubble so RTTs (central relay ~360ms, carryover r-init ~240ms,
			// lateral r-fast ~400µs) are 100% deterministic with zero OS
			// loopback UDP/TCP scheduling jitter.
			w := natlab.New(1)

			mgr := resume.NewManager(resume.ServerDefaults())
			echoAndOwn(mgr, "")

			var srvWG sync.WaitGroup
			cl, err := resume.NewClient(func() (net.Conn, error) {
				c, srv := net.Pipe()
				srvWG.Add(1)
				go func() {
					defer srvWG.Done()
					_ = mgr.Serve(softClose{&slowConn{Conn: srv, d: 180 * time.Millisecond}})
				}()
				return c, nil
			}, resume.ClientDefaults())
			if err != nil {
				t.Fatal(err)
			}
			clCtx, clCancel := context.WithCancel(context.Background())
			clDone := make(chan struct{})
			go func() {
				defer close(clDone)
				_ = cl.Run(clCtx)
			}()

			fastKey := testHostKey(t)
			fastEP := w.Add("r-fast", natlab.Public)
			fastEP.SetImpairment(degradeCleanImpairment)
			fastSim := startSim(t, fastKey, "tok-pr-fast", fastEP, nil, func(c net.Conn) {
				srvWG.Add(1)
				defer srvWG.Done()
				_ = mgr.Serve(softClose{c})
			})
			fastOffer := link.RelayOffer{
				Name:          "r-fast",
				VNI:           401,
				Token:         "bind-tok-pr-fast",
				TargetHostKey: authKeyLine(t, fastKey),
				PunchToken:    "tok-pr-fast",
				Candidates:    []link.Candidate{candOf("host", fastEP.PublicAddr()), candOf("srflx", fastEP.PublicAddr())},
			}

			var (
				epMu      sync.Mutex
				callerEPs []*natlab.Endpoint
			)
			newCallerEP := func() *natlab.Endpoint {
				epMu.Lock()
				defer epMu.Unlock()
				ep := w.Add(fmt.Sprintf("caller-%d", len(callerEPs)), natlab.Cone)
				ep.SetImpairment(degradeCleanImpairment)
				callerEPs = append(callerEPs, ep)
				return ep
			}

			var (
				mu         sync.Mutex
				probeCalls atomic.Int32
				excludes   [][]string
				logBuf     bufWriter
			)
			t.Cleanup(func() {
				if t.Failed() {
					t.Logf("dial debug log:\n%s", logBuf.String())
				}
			})
			tr := &stubRelayTransport{
				RelayStreamFn: func(_ context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
					probeCalls.Add(1)
					mu.Lock()
					excludes = append(excludes, append([]string(nil), req.Exclude...))
					mu.Unlock()
					onOffer(fastOffer)
					return link.RelayResp{OK: true}, nil
				},
			}

			clock := newFakeClock(time.Unix(1_700_000_000, 0))
			r := &runner{
				cfg: Config{
					Target:             "x",
					LANDialTimeout:     3 * time.Second,
					UpgradeDelay:       2 * time.Second,
					UpgradeWindow:      5 * time.Second,
					UpgradeCooldown:    30 * time.Second,
					UpgradeBackoff:     []time.Duration{30 * time.Second},
					CarryoverSwapDelay: 1500 * time.Millisecond,
					Cache:              newMemCacheStore(),
					Log:                &logBuf,
					Debug:              true,
					learnPeer:          func(context.Context) (peer, error) { return peer{}, nil },
					newSocket:          func() (net.PacketConn, error) { return newCallerEP(), nil },
				},
				transport:   tr,
				port:        "22",
				upgradeKick: make(chan struct{}, 1),
				degradeWake: make(chan struct{}, 1),
				now:         clock.Now,
				newTimer:    clock.NewTimer,
			}
			initEP := newCallerEP()
			b := wireUDP(context.Background(), initEP, nil)
			r.installLocked(b)
			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				r.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, &r.waiter)
			}()
			r.setPathTier(pathRelay)
			r.setRouteKind("relay")

			ctx, cancel := context.WithCancel(context.Background())
			var (
				initConn net.Conn
				initSrv  net.Conn
				done     <-chan struct{}
			)
			t.Cleanup(func() {
				cancel()
				if done != nil {
					<-done
				}
				clCancel()
				_ = cl.Close()
				<-clDone
				if initConn != nil {
					_ = initConn.Close()
				}
				if initSrv != nil {
					_ = initSrv.Close()
				}
				r.shutdownUDP()
				fastSim.Close()
				epMu.Lock()
				eps := append([]*natlab.Endpoint(nil), callerEPs...)
				epMu.Unlock()
				for _, ep := range eps {
					_ = ep.Close()
				}
				<-readDone
				_ = mgr.Close()
				srvWG.Wait()
			})

			select {
			case <-cl.Ready():
			case <-time.After(5 * time.Second):
				t.Fatal("resume client did not become ready on delayed pipe")
			}

			// Wire an initial peer-relay carryover winner (r-init, ~240ms RTT).
			initConn, initSrv = net.Pipe()
			srvWG.Add(1)
			go func() {
				defer srvWG.Done()
				_ = mgr.Serve(softClose{&slowConn{Conn: initSrv, d: 120 * time.Millisecond}})
			}()
			carry := make(chan *winner, 1)
			carry <- &winner{kind: "peer-relay", relayName: "r-init", rw: pipeDuplex{initConn}, rtt: 240 * time.Millisecond}

			done = r.startUpgradeWithCarry(ctx, cl, carry)

			// Carryover swaps to r-init at t=1.5s (setting tierChangedAt = 1.5s).
			clock.WaitForDuration(t, 1500*time.Millisecond)
			clock.Advance(1500 * time.Millisecond)
			eventually(t, 5*time.Second, "carryover swap to r-init", func() bool {
				return r.currentTier() == pathPeerRelay && r.pathCtrl.activePeerRelayName() == "r-init"
			})
			// Close carry at t=2.0s (matching DefaultCarryoverTimeout = 2.0s).
			clock.Advance(500 * time.Millisecond)
			close(carry)

			// upgradeLoopFrom must NOT probe immediately at t=2.0s; it waits its
			// initial UpgradeDelay (2s -> t=4.0s), then sees dwellRemaining (2.5s -> t=6.5s)
			// and waits out MinDwell without probing or banning r-fast.
			clock.WaitForDuration(t, 2*time.Second)
			clock.Advance(2 * time.Second)
			clock.WaitForDuration(t, 2500*time.Millisecond)
			if got := probeCalls.Load(); got != 0 {
				t.Fatalf("RelayStream calls during MinDwell = %d, want 0", got)
			}
			if r.pathCtrl.isPeerRelayRejected("r-fast", clock.Now()) {
				t.Fatal("r-fast was falsely marked rejected during MinDwell")
			}

			// Once MinDwell expires (t=6.5s), upgradeLoop probes and switches to r-fast.
			clock.Advance(2500 * time.Millisecond)
			eventually(t, 6*time.Second, "lateral upgrade to r-fast after MinDwell", func() bool {
				return r.pathCtrl.activePeerRelayName() == "r-fast"
			})
			cancel()
			<-done
			done = nil

			if r.pathCtrl.isPeerRelayRejected("r-fast", clock.Now()) {
				t.Fatal("r-fast should not be in rejectedPeerRelays")
			}
			mu.Lock()
			defer mu.Unlock()
			for i, ex := range excludes {
				for _, name := range ex {
					if name == "r-fast" {
						t.Fatalf("probe %d excluded r-fast: %v", i, ex)
					}
				}
			}
		})
	})

	t.Run("canSwitchToDetailed_distinguishes_MinDwell_from_RTT_rejection", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(1_700_000_000, 0)
		pc := &pathController{}
		pc.commitSwap(&winner{kind: "peer-relay", relayName: "r-cur"}, now)

		// Faster healthy peer relay during MinDwell -> rejected with dwellBlocked=true.
		ok, dwellBlocked := pc.canSwitchToDetailed(
			pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: 10 * time.Millisecond},
			100*time.Millisecond, true, 0, 5*time.Second, now.Add(time.Second),
		)
		if ok || !dwellBlocked {
			t.Fatalf("canSwitchToDetailed(fast during MinDwell) = (%v, %v), want (false, true)", ok, dwellBlocked)
		}

		// After MinDwell expires, slow peer relay -> rejected with dwellBlocked=false.
		ok, dwellBlocked = pc.canSwitchToDetailed(
			pathSnapshot{Tier: pathPeerRelay, Kind: "peer-relay", RTT: 150 * time.Millisecond},
			100*time.Millisecond, true, 0, 5*time.Second, now.Add(6*time.Second),
		)
		if ok || dwellBlocked {
			t.Fatalf("canSwitchToDetailed(slow after MinDwell) = (%v, %v), want (false, false)", ok, dwellBlocked)
		}
	})
}

// TestCarryoverSwapAcceptsDirectWANAfterInitialPTOBlackhole verifies that when
// a direct-wan QUIC dial loses its first Initial packet (e.g. pre-pinhole NAT
// drop or brief initial UDP blackhole) and succeeds after QUIC Initial PTO,
// dialWinner reports the true QUIC RTT from ConnectionStats rather than the
// PTO-inflated wall-clock dial duration, so carryoverSwap accepts the healthy
// direct-wan path instead of falsely rejecting it against a faster-than-PTO
// live relay.
func TestCarryoverSwapAcceptsDirectWANAfterInitialPTOBlackhole(t *testing.T) {
	t.Parallel()
	// Live relay RTT ~60ms (slowConn 30ms one-way). A PTO-inflated wall-clock
	// sample (>= 200ms) fails canCarryoverTo against 60ms, whereas the true
	// direct-wan wire RTT (~20ms from 10ms one-way delay) easily passes.
	cl, mgr := loopbackResumeClientDelayed(t, 30*time.Millisecond)
	sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
	liveRTT, ok := cl.SampleRTT(sctx)
	scancel()
	if !ok {
		t.Fatal("failed to sample initial relay RTT")
	}

	key := testHostKey(t)
	sim := startSimV3(t, key, "tok-pto-carry", true, 10*time.Millisecond, 5*time.Second, func(c net.Conn) {
		if err := mgr.Serve(c); err != nil {
			_ = c.Close()
		}
	}, nil)

	// Blackhole the entire first Initial flight (100ms, shorter than Initial PTO
	// so only one flight is lost and handshakeLost stays below
	// minHandshakeLossDegraded) so quic-go waits for Initial PTO (~200ms+) before
	// retransmitting, matching a real pre-pinhole NAT drop.
	rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	var droppedFirst atomic.Int32
	var blackholeUntil atomic.Int64
	dpc := &dropPacketConn{
		PacketConn: rawPC,
		dropPktFn: func(_ int64, _ []byte, _ net.Addr) bool {
			if until := blackholeUntil.Load(); until > 0 && time.Now().UnixNano() < until {
				droppedFirst.Add(1)
				return true
			}
			return false
		},
	}
	qt := &quic.Transport{Conn: dpc}
	t.Cleanup(func() {
		_ = qt.Close()
		_ = rawPC.Close()
	})

	r := &runner{
		cfg:         Config{Log: io.Discard, CarryoverSwapDelay: -1},
		upgradeKick: make(chan struct{}, 1),
		degradeWake: make(chan struct{}, 1),
	}
	r.setPathTier(pathRelay)
	r.setRouteKind("relay")
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		return qt.Dial(ctx, addr, tlsCfg, qc)
	}

	pub := key.Public().(ed25519.PublicKey)
	tlsx := pinTLSDirect(pub, "tok-pto-carry", link.DirectFlagResume)
	cand := link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.Port}

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	dialStart := time.Now()
	blackholeUntil.Store(dialStart.Add(100 * time.Millisecond).UnixNano())
	w, err := r.dialWinner(dialCtx, cand, "direct-wan", "tok-pto-carry", tlsx, nil, false)
	dialElapsed := time.Since(dialStart)
	if err != nil {
		t.Fatalf("dialWinner: %v", err)
	}
	if droppedFirst.Load() < 1 {
		t.Fatalf("droppedFirst = %d, want >= 1", droppedFirst.Load())
	}
	if dialElapsed < 150*time.Millisecond {
		t.Fatalf("dialElapsed = %v, want >= 150ms (Initial PTO retransmission must have occurred)", dialElapsed)
	}
	if w.rtt >= dialElapsed/2 {
		t.Fatalf("w.rtt = %v looks PTO-inflated (dialElapsed=%v, liveRTT=%v); want true QUIC RTT from ConnectionStats", w.rtt, dialElapsed, liveRTT)
	}

	carry := make(chan *winner, 1)
	carry <- w
	close(carry)

	swapCtx, swapCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer swapCancel()
	r.carryoverSwap(swapCtx, cl, carry)

	if got := r.currentTier(); got != pathDirect {
		t.Fatalf("tier = %v, want pathDirect after initial-PTO carryover (w.rtt=%v, dialElapsed=%v, liveRTT=%v)", got, w.rtt, dialElapsed, liveRTT)
	}
}
