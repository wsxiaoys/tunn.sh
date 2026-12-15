package dial

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// TestB1PeerRelayTempSocketRetriesAfterTransientFailure verifies that on
// pathPeerRelay after a roam (roamEpoch > udpBoundEpoch), a transient probe
// failure does NOT permanently disable temporary-socket probing for that epoch:
// subsequent probes keep using a fresh temp socket until udpBoundEpoch catches up.
func TestB1PeerRelayTempSocketRetriesAfterTransientFailure(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)

	// Unit check on pathController.
	var pc pathController
	pc.initFP("wifi-1")
	pc.setPathTier(pathPeerRelay)
	pc.syncUDPBoundEpoch()
	if _, ok := pc.shouldProbeTempSocketForPeerRelay(); ok {
		t.Fatal("shouldProbeTempSocketForPeerRelay = true before roam, want false")
	}

	dec := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   netmon.ReasonIface,
		fp:     "cell-1",
		at:     t0,
	}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})
	if !dec.newEpoch || dec.epoch != 1 {
		t.Fatalf("dec = %+v, want newEpoch=true epoch=1", dec)
	}
	for i := 0; i < 3; i++ {
		ep, ok := pc.shouldProbeTempSocketForPeerRelay()
		if !ok || ep != 1 {
			t.Fatalf("call %d: shouldProbeTempSocketForPeerRelay = (%d, %v), want (1, true)", i+1, ep, ok)
		}
	}
	pc.advanceUDPBoundEpoch(1)
	if _, ok := pc.shouldProbeTempSocketForPeerRelay(); ok {
		t.Fatal("shouldProbeTempSocketForPeerRelay = true after advanceUDPBoundEpoch(1), want false")
	}

	// Runner-level check: two consecutive failed probeUpgradeOpts after roam
	// both invoke probeUpgradeOnTempSocket.
	var tempProbes atomic.Int32
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target:            "x",
		UpgradeWindow:     100 * time.Millisecond,
		onTempSocketProbe: func() { tempProbes.Add(1) },
		newSocket: func() (net.PacketConn, error) {
			return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		},
		learnPeer: func(context.Context) (peer, error) {
			return peer{}, errors.New("transient punch failure")
		},
	}, tr)
	r.setPathTier(pathPeerRelay)
	r.pathCtrl.initFP("wifi-1")
	r.pathCtrl.syncUDPBoundEpoch()
	r.pathCtrl.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   netmon.ReasonIface,
		fp:     "cell-1",
		at:     t0,
	}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})

	ctx := context.Background()
	if _, err := r.probeUpgradeOpts(ctx, true, nil); err == nil {
		t.Fatal("first probeUpgradeOpts unexpectedly succeeded")
	}
	if _, err := r.probeUpgradeOpts(ctx, true, nil); err == nil {
		t.Fatal("second probeUpgradeOpts unexpectedly succeeded")
	}
	if got := tempProbes.Load(); got != 2 {
		t.Fatalf("temp socket probes = %d, want 2 (must retry after transient failure)", got)
	}
}

// TestH2aPromoteRetiredDirectUDPAndCleanup verifies retiredUDP lifecycle on
// both rejection/close (closes udpClosed, cancels udpCancel, closes sockets)
// and promotion via promoteRetiredDirectUDP (promotes (pc, tr), closes temp
// udpClosed/relayTr/genevePC, retires old bundle tied to qconn, and prevents
// ru.close() from closing the promoted transport).
func TestH2aPromoteRetiredDirectUDPAndCleanup(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "tok-h2a", func(c net.Conn) {
		defer c.Close()
		_, _ = io.Copy(io.Discard, c)
	})

	dialLoopbackQUIC := func(t *testing.T, u *udpTransport) *quic.Conn {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.port}
		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-h2a", 0)
		qconn, err := u.dialQUIC(ctx, addr, tlsx, quicConfig(), false)
		if err != nil {
			t.Fatalf("dialQUIC: %v", err)
		}
		return qconn
	}

	// Case 1: Retired bundle whose qconn closes (simulating swap rejected/failed)
	// closes udpClosed, cancels udpCancel, and closes the underlying socket.
	var u1 udpTransport
	u1.newSocket = func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		return newTrackingPacketConn(pc, false), nil
	}
	ctx := context.Background()
	if err := u1.initUDP(ctx, nil); err != nil {
		t.Fatalf("u1.initUDP: %v", err)
	}
	defer u1.shutdownUDP()

	var temp1 udpTransport
	var temp1Sock *trackingPacketConn
	temp1.newSocket = func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		temp1Sock = newTrackingPacketConn(pc, false)
		return temp1Sock, nil
	}
	if err := temp1.initUDP(ctx, nil); err != nil {
		t.Fatalf("temp1.initUDP: %v", err)
	}
	qconn1 := dialLoopbackQUIC(t, &temp1)
	temp1.udpMu.Lock()
	t1Closed := temp1.udpClosed
	t1Ctx := temp1.udpCtx
	ru1 := u1.retireUDPBundle(qconn1, temp1.tr, temp1.relayTr, temp1.genevePC, temp1.pc, temp1.udpClosed, temp1.udpCancel)
	temp1.tr, temp1.relayTr, temp1.genevePC, temp1.pc, temp1.udpClosed, temp1.udpCancel = nil, nil, nil, nil, nil, nil
	temp1.udpMu.Unlock()
	if ru1 == nil {
		t.Fatal("retireUDPBundle returned nil")
	}

	_ = qconn1.CloseWithError(0, "swap rejected")
	select {
	case <-t1Closed:
	case <-time.After(2 * time.Second):
		t.Fatal("temp1 udpClosed was not closed after qconn closed")
	}
	select {
	case <-t1Ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("temp1 udpCancel was not cancelled after qconn closed")
	}
	if u1.promoteRetiredDirectUDP(ctx, qconn1, ru1, nil) {
		t.Fatal("promoteRetiredDirectUDP succeeded on closed qconn")
	}

	// Case 2: Live qconn promoted via promoteRetiredDirectUDP.
	var oldSock *trackingPacketConn
	var u2 udpTransport
	u2.newSocket = func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		oldSock = newTrackingPacketConn(pc, false)
		return oldSock, nil
	}
	if err := u2.initUDP(ctx, nil); err != nil {
		t.Fatalf("u2.initUDP: %v", err)
	}
	defer u2.shutdownUDP()

	var temp2 udpTransport
	var temp2Sock *trackingPacketConn
	temp2.newSocket = func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		temp2Sock = newTrackingPacketConn(pc, false)
		return temp2Sock, nil
	}
	if err := temp2.initUDP(ctx, nil); err != nil {
		t.Fatalf("temp2.initUDP: %v", err)
	}
	qconn2 := dialLoopbackQUIC(t, &temp2)
	defer qconn2.CloseWithError(0, "done")

	temp2.udpMu.Lock()
	t2Closed := temp2.udpClosed
	t2Ctx := temp2.udpCtx
	t2TR := temp2.tr
	ru2 := u2.retireUDPBundle(qconn2, temp2.tr, temp2.relayTr, temp2.genevePC, temp2.pc, temp2.udpClosed, temp2.udpCancel)
	temp2.tr, temp2.relayTr, temp2.genevePC, temp2.pc, temp2.udpClosed, temp2.udpCancel = nil, nil, nil, nil, nil, nil
	temp2.udpMu.Unlock()

	if !u2.promoteRetiredDirectUDP(ctx, qconn2, ru2, nil) {
		t.Fatal("promoteRetiredDirectUDP returned false on live qconn")
	}
	select {
	case <-t2Closed:
	case <-time.After(2 * time.Second):
		t.Fatal("temp2 udpClosed was not closed on promotion")
	}
	select {
	case <-t2Ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("temp2 udpCancel was not cancelled on promotion")
	}
	if u2.quicTransport() != t2TR {
		t.Fatal("u2.tr was not promoted to temp2.tr")
	}
	if u2.packetConn() != temp2Sock {
		t.Fatal("u2.pc was not promoted to temp2Sock")
	}
	// Calling ru2.close() after promotion must NOT close the promoted socket.
	ru2.close()
	if temp2Sock.isClosed() {
		t.Fatal("ru2.close() closed promoted socket")
	}
	if oldSock.isClosed() {
		t.Fatal("oldSock closed prematurely while qconn2 is still live")
	}
	// Closing qconn2 retires and closes oldSock.
	_ = qconn2.CloseWithError(0, "done")
	deadline := time.Now().Add(2 * time.Second)
	for !oldSock.isClosed() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !oldSock.isClosed() {
		t.Fatal("oldSock was not closed after qconn2 closed")
	}
}

// TestH2aUpgradeLoopPromotesTempDirectSocketAndAdvancesBoundEpoch verifies
// end-to-end that when upgradeLoop upgrades pathPeerRelay -> pathDirect via
// probeUpgradeOnTempSocket, a successful SwapTransportIf promotes the temp
// socket into r.udpTransport and advances udpBoundEpoch to tempBindEpoch.
func TestH2aUpgradeLoopPromotesTempDirectSocketAndAdvancesBoundEpoch(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	cl, mgr := loopbackResumeClientDelayed(t, 50*time.Millisecond)

	node := startTestNode(t, key, "", func(c net.Conn) {
		_ = mgr.Serve(c)
	})

	var (
		sockMu  sync.Mutex
		sockets []*trackingPacketConn
	)
	newSocket := func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		tc := newTrackingPacketConn(pc, false)
		sockMu.Lock()
		sockets = append(sockets, tc)
		sockMu.Unlock()
		return tc, nil
	}

	var tempProbes atomic.Int32
	upgraded := make(chan string, 4)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target:            "x",
		HeadStart:         500 * time.Millisecond,
		UpgradeDelay:      10 * time.Millisecond,
		UpgradeWindow:     2 * time.Second,
		UpgradeCooldown:   30 * time.Second,
		newSocket:         newSocket,
		learnPeer:         resumePeerSeam(key, node.port, true),
		onTempSocketProbe: func() { tempProbes.Add(1) },
		OnRoute: func(rt Route) {
			select {
			case upgraded <- rt.Kind:
			default:
			}
		},
	}, tr)
	r.resumeMode = true
	r.udpTransport.newSocket = newSocket

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Bind initial socket at epoch 0, set tier to pathPeerRelay, then bump
	// roamEpoch to 1 so upgradeLoop uses probeUpgradeOnTempSocket.
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()
	initialPC := r.packetConn()
	r.pathCtrl.initFP("wifi-1")
	r.pathCtrl.syncUDPBoundEpoch()
	r.setPathTier(pathPeerRelay)
	r.pathCtrl.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   netmon.ReasonIface,
		fp:     "cell-1",
		at:     time.Now(),
	}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.upgradeLoop(ctx, cl)
	}()

	select {
	case kind := <-upgraded:
		if kind != "direct" {
			t.Fatalf("upgraded to %q, want direct", kind)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for temp-socket direct upgrade")
	}

	if got := tempProbes.Load(); got != 1 {
		t.Fatalf("tempSocketProbes = %d, want 1", got)
	}
	if r.packetConn() == initialPC {
		t.Fatal("r.packetConn() was not promoted from the temp socket after direct swap")
	}
	r.pathCtrl.mu.Lock()
	boundEp := r.pathCtrl.udpBoundEpoch
	r.pathCtrl.mu.Unlock()
	if boundEp != 1 {
		t.Fatalf("udpBoundEpoch = %d, want 1", boundEp)
	}

	cancel()
	<-done
}

// TestB2PortHopVsRoamConcurrency verifies that port-hop outcomes never pollute
// roam migrateCooldown/lastDirectAt/lastPathActionEpoch, and that migrate
// success advances udpBoundEpoch only to bindEpoch (never past a concurrent
// roamEpoch).
func TestB2PortHopVsRoamConcurrency(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}

	var pc pathController
	pc.initFP("wifi-1")
	pc.setPathTier(pathDirect)

	// Port-hop failure and rejection must NOT activate migrateCooldown or mark
	// lastPathActionValid.
	pc.recordMigrateResult(0, 0, true, outcomeProbeFailed, t0, cfg.migrateCooldown)
	pc.recordMigrateResult(0, 0, true, outcomeRejected, t0.Add(100*time.Millisecond), cfg.migrateCooldown)
	if pc.inActiveMigrateCooldown(t0.Add(200*time.Millisecond), cfg.migrateCooldown) {
		t.Fatal("port-hop failure/rejection polluted migrateCooldown")
	}
	if !pc.directSince().IsZero() {
		t.Fatalf("port-hop modified lastDirectAt = %v, want zero", pc.directSince())
	}

	// Simulate roamEpoch advancing from 1 -> 2 while a port-hop bound at
	// bindEpoch=1 succeeds: udpBoundEpoch must advance only to 1 (NOT 2),
	// and migrateCooldown/lastDirectAt must stay untouched.
	pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: netmon.ReasonIface, fp: "wifi-2", at: t0.Add(1 * time.Second)}, cfg)
	bindEp := pc.currentRoamEpoch() // 1
	pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: netmon.ReasonIface, fp: "cell-1", at: t0.Add(2 * time.Second)}, cfg)
	if pc.currentRoamEpoch() != 2 {
		t.Fatalf("roamEpoch = %d, want 2", pc.currentRoamEpoch())
	}

	pc.recordMigrateResult(0, bindEp, true, outcomeSuccess, t0.Add(2500*time.Millisecond), cfg.migrateCooldown)
	pc.mu.Lock()
	gotBound := pc.udpBoundEpoch
	pc.mu.Unlock()
	if gotBound != 1 {
		t.Fatalf("udpBoundEpoch after port-hop bound at epoch 1 = %d, want 1 (must not jump to roamEpoch=2)", gotBound)
	}
	if pc.inActiveMigrateCooldown(t0.Add(2600*time.Millisecond), cfg.migrateCooldown) {
		t.Fatal("port-hop success polluted migrateCooldown")
	}

	// Stale non-port-hop migrate from epoch 1 completing after roamEpoch moved
	// to 2 must be ignored so it cannot poison epoch 2's cooldown or action state.
	pc.recordMigrateResult(1, bindEp, false, outcomeSuccess, t0.Add(3*time.Second), cfg.migrateCooldown)
	if pc.inActiveMigrateCooldown(t0.Add(3100*time.Millisecond), cfg.migrateCooldown) {
		t.Fatal("stale epoch 1 migrate result poisoned epoch 2 migrateCooldown")
	}

	// Current-epoch (epoch 2) non-port-hop migrate bound at epoch 1 completing:
	// udpBoundEpoch stays 1, while cooldown IS set.
	pc.recordMigrateResult(2, bindEp, false, outcomeSuccess, t0.Add(3*time.Second), cfg.migrateCooldown)
	pc.mu.Lock()
	gotBound = pc.udpBoundEpoch
	pc.mu.Unlock()
	if gotBound != 1 {
		t.Fatalf("udpBoundEpoch after roam migrate bound at epoch 1 = %d, want 1", gotBound)
	}
	if !pc.inActiveMigrateCooldown(t0.Add(4*time.Second), cfg.migrateCooldown) {
		t.Fatal("expected migrateCooldown active after non-port-hop migrate success")
	}
}

// TestB3RaceMuContentionReleasesPathAction verifies that when tryActiveMigrate
// cannot acquire raceMu (TryLock contention), handleRoamEvent releases the
// epoch's path action budget so a subsequent same-epoch trigger retries and
// migrates once raceMu is free.
func TestB3RaceMuContentionReleasesPathAction(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}

	// Unit check on releasePathAction: clears only matching epoch.
	var pc pathController
	pc.initFP("wifi-1")
	pc.setPathTier(pathDirect)
	dec1 := pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: netmon.ReasonIface, fp: "wifi-2", at: t0}, cfg)
	if !dec1.tryMigrate || dec1.epoch != 1 {
		t.Fatalf("dec1 = %+v, want tryMigrate=true epoch=1", dec1)
	}
	pc.releasePathAction(99) // wrong epoch: no-op
	decBlocked := pc.onRoamEvent(roamEvent{source: roamSourceProbe, fp: "wifi-2", at: t0.Add(time.Second)}, cfg)
	if decBlocked.tryMigrate {
		t.Fatal("releasePathAction with wrong epoch cleared action")
	}
	pc.releasePathAction(1) // matching epoch
	decRetry := pc.onRoamEvent(roamEvent{source: roamSourceProbe, fp: "wifi-2", at: t0.Add(2 * time.Second)}, cfg)
	if !decRetry.tryMigrate {
		t.Fatalf("same-epoch retry after releasePathAction(1) = %+v, want tryMigrate=true", decRetry)
	}

	// End-to-end check on runner with real loopback QUIC connection.
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")
	node := startTestNode(t, key, "tok-b3", func(c net.Conn) {
		_ = mgr.Serve(c)
	})
	cl, _ := loopbackResumeClient(t)

	var sockCount atomic.Int32
	newSocket := func() (net.PacketConn, error) {
		sockCount.Add(1)
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		ActiveMigrateTimeout: 2 * time.Second,
		newSocket:            newSocket,
	}, tr)
	r.udpTransport.newSocket = newSocket

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	dctx, dcancel := context.WithTimeout(ctx, 3*time.Second)
	defer dcancel()
	qconn, err := r.dialQUIC(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-b3", 0), quicConfig(), false)
	if err != nil {
		t.Fatalf("dialQUIC: %v", err)
	}
	defer qconn.CloseWithError(0, "done")
	<-qconn.HandshakeComplete()
	qp := &quicPipe{conn: qconn}
	r.setPathTier(pathDirect)
	r.setActiveDirect(&winner{kind: "direct", rw: qp, rtt: 10 * time.Millisecond})
	r.pathCtrl.initFP("wifi-1")

	// Hold raceMu during the initial roam so TryLock contends.
	r.raceMu.Lock()
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   netmon.ReasonIface,
		fp:     "cell-1",
		at:     t0,
	})
	r.raceMu.Unlock()

	if got := sockCount.Load(); got != 1 {
		t.Fatalf("sockCount during contention = %d, want 1", got)
	}

	// Same-epoch Probe after raceMu is released must now retry and migrate.
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceProbe,
		fp:     "cell-1",
		at:     t0.Add(time.Second),
	})
	if got := sockCount.Load(); got != 2 {
		t.Fatalf("sockCount after contention cleared = %d, want 2 (retry succeeded)", got)
	}
}

// TestB4EmptyFingerprintOfflineTransition verifies that ev.fp == "" is treated
// as an offline transition that retires the pool and marks rebindNeeded while
// suppressing tryMigrate/kickUpgrade/rearmHold/probeNow, and that returning to
// a non-empty fingerprint triggers normal roam recovery.
func TestB4EmptyFingerprintOfflineTransition(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}

	for _, tier := range []pathTier{pathDirect, pathPeerRelay, pathRelay} {
		var pc pathController
		pc.initFP("wifi-1")
		pc.setPathTier(tier)
		pc.markDirectDegraded(directDegradeInfo{rtt: 500 * time.Millisecond}, t0)

		// Online -> offline ("").
		decOff := pc.onRoamEvent(roamEvent{
			source: roamSourceNetmon,
			kind:   netmon.ReasonIface,
			fp:     "",
			at:     t0.Add(time.Second),
		}, cfg)
		if !decOff.newEpoch || decOff.epoch != 1 || !decOff.retirePool || !decOff.rebindNeeded {
			t.Fatalf("tier %s offline transition = %+v, want newEpoch=true epoch=1 retirePool=true rebindNeeded=true", tier, decOff)
		}
		if decOff.tryMigrate || decOff.kickUpgrade || decOff.rearmHold || decOff.probeNow {
			t.Fatalf("tier %s offline transition = %+v, want tryMigrate/kickUpgrade/rearmHold/probeNow all false", tier, decOff)
		}
		if _, deg := pc.directDegradedState(); deg {
			t.Fatalf("tier %s: offline transition did not clear stale directDegraded", tier)
		}

		// Repeated offline event ("") -> suppressed.
		decStillOff := pc.onRoamEvent(roamEvent{
			source: roamSourceProbe,
			fp:     "",
			at:     t0.Add(5 * time.Second),
		}, cfg)
		if decStillOff.newEpoch || decStillOff.retirePool || decStillOff.rebindNeeded || decStillOff.tryMigrate || decStillOff.kickUpgrade || decStillOff.probeNow {
			t.Fatalf("tier %s repeated offline = %+v, want all actions suppressed", tier, decStillOff)
		}

		// Offline ("") -> back online ("cell-1") -> normal roam recovery.
		decBack := pc.onRoamEvent(roamEvent{
			source: roamSourceNetmon,
			kind:   netmon.ReasonIface,
			fp:     "cell-1",
			at:     t0.Add(10 * time.Second),
		}, cfg)
		if !decBack.newEpoch || decBack.epoch != 2 || !decBack.retirePool || !decBack.probeNow {
			t.Fatalf("tier %s recovery = %+v, want newEpoch=true epoch=2 retirePool=true probeNow=true", tier, decBack)
		}
		if tier == pathDirect && !decBack.tryMigrate {
			t.Fatalf("tier direct recovery = %+v, want tryMigrate=true", decBack)
		}
		if tier != pathDirect && (!decBack.kickUpgrade || !decBack.rebindNeeded) {
			t.Fatalf("tier %s recovery = %+v, want kickUpgrade=true rebindNeeded=true", tier, decBack)
		}
	}
}

// TestB5AndH1ActiveMigrateResetsPortHopsAndSeedsProbeRTT verifies that a
// successful 1-RTT active migration seeds resetDirectHealth with probeRTT (H1)
// and resets r.portHops on non-port-hop migration while preserving r.portHops
// on port-hop migration (B5).
func TestB5AndH1ActiveMigrateResetsPortHopsAndSeedsProbeRTT(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")
	node := startTestNode(t, key, "tok-b5h1", func(c net.Conn) {
		_ = mgr.Serve(c)
	})

	newSocket := func() (net.PacketConn, error) {
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	// Case 1: Non-port-hop active migrate resets portHops to 0 and seeds baseRTT/lastRTT.
	t.Run("roam-migrate", func(t *testing.T) {
		r := newPeerRelayRunner(t, Config{
			Target:               "x",
			ActiveMigrateTimeout: 2 * time.Second,
			newSocket:            newSocket,
		}, tr)
		r.udpTransport.newSocket = newSocket

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()

		dctx, dcancel := context.WithTimeout(ctx, 3*time.Second)
		defer dcancel()
		qconn, err := r.dialQUIC(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-b5h1", 0), quicConfig(), false)
		if err != nil {
			t.Fatalf("dialQUIC: %v", err)
		}
		defer qconn.CloseWithError(0, "done")
		<-qconn.HandshakeComplete()
		qp := &quicPipe{conn: qconn}
		r.setPathTier(pathDirect)
		r.setActiveDirect(&winner{kind: "direct", rw: qp, rtt: 10 * time.Millisecond})

		r.portHops.Store(maxPortHops)
		if !r.tryActiveMigrate(ctx) {
			t.Fatal("tryActiveMigrate returned false, want true")
		}
		if got := r.portHops.Load(); got != 0 {
			t.Fatalf("portHops after roam active migrate = %d, want 0", got)
		}
		r.health.mu.Lock()
		baseRTT := r.health.baseRTT
		lastRTT := r.health.lastRTT
		r.health.mu.Unlock()
		if baseRTT <= 0 || lastRTT <= 0 {
			t.Fatalf("health RTT after migrate = (base=%s, last=%s), want both > 0", baseRTT, lastRTT)
		}
	})

	// Case 2: Port-hop migrate preserves portHops counter and still seeds baseRTT/lastRTT.
	t.Run("port-hop", func(t *testing.T) {
		r := newPeerRelayRunner(t, Config{
			Target:               "x",
			ActiveMigrateTimeout: 2 * time.Second,
			newSocket:            newSocket,
		}, tr)
		r.udpTransport.newSocket = newSocket

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()

		dctx, dcancel := context.WithTimeout(ctx, 3*time.Second)
		defer dcancel()
		qconn, err := r.dialQUIC(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-b5h1", 0), quicConfig(), false)
		if err != nil {
			t.Fatalf("dialQUIC: %v", err)
		}
		defer qconn.CloseWithError(0, "done")
		<-qconn.HandshakeComplete()
		qp := &quicPipe{conn: qconn}
		r.setPathTier(pathDirect)
		r.setActiveDirect(&winner{kind: "direct", rw: qp, rtt: 10 * time.Millisecond})

		r.portHops.Store(2)
		hopRTT, ok := r.tryActiveMigrateGate(ctx, func(time.Duration) bool { return true })
		if !ok || hopRTT <= 0 {
			t.Fatalf("tryActiveMigrateGate = (%s, %v), want (>0, true)", hopRTT, ok)
		}
		if got := r.portHops.Load(); got != 2 {
			t.Fatalf("portHops after port-hop migrate = %d, want 2 (unchanged)", got)
		}
		r.health.mu.Lock()
		hopBase := r.health.baseRTT
		r.health.mu.Unlock()
		if hopBase != hopRTT {
			t.Fatalf("health.baseRTT after port-hop = %s, want %s", hopBase, hopRTT)
		}
	})
}

// TestB6InvalidateNAT64OnNewEpoch verifies that handleRoamEvent calls
// netiface.InvalidateNAT64 on dec.newEpoch == true and does NOT call it on
// same-epoch events.
func TestB6InvalidateNAT64OnNewEpoch(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cl, _ := loopbackResumeClient(t)

	var invalidations atomic.Int32
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{Target: "x"}, tr)
	r.invalidateNAT64 = func() { invalidations.Add(1) }
	r.setPathTier(pathRelay)
	r.pathCtrl.initFP("wifi-1")

	ctx := context.Background()
	// Same-epoch event: must NOT invalidate NAT64.
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceProbe,
		fp:     "wifi-1",
		at:     t0,
	})
	if got := invalidations.Load(); got != 0 {
		t.Fatalf("NAT64 invalidations on same-epoch = %d, want 0", got)
	}

	// New-epoch roam: MUST invalidate NAT64.
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   netmon.ReasonIface,
		fp:     "cell-1",
		at:     t0.Add(time.Second),
	})
	if got := invalidations.Load(); got != 1 {
		t.Fatalf("NAT64 invalidations on new-epoch = %d, want 1", got)
	}
}

// TestB7ColdStartWindowRoamDetection verifies that initFP detects a fingerprint
// change occurring between startup (before initUDP) and probeOnNetworkChange,
// and that probeOnNetworkChange immediately dispatches a roamEvent after
// subscribing to netmon.
func TestB7ColdStartWindowRoamDetection(t *testing.T) {
	t.Parallel()

	// Unit check on pathController.initFP.
	var pc pathController
	if pc.initFP("wifi-1") {
		t.Fatal("first initFP returned true, want false")
	}
	if pc.initFP("wifi-1") {
		t.Fatal("same-FP initFP returned true, want false")
	}
	if !pc.initFP("cell-1") {
		t.Fatal("changed-FP initFP returned false, want true")
	}

	// Runner-level check: seed baseline FP as run() does, roam before
	// probeOnNetworkChange starts, and verify subscribe runs BEFORE
	// handleRoamEvent fires for the cold-start roam.
	cl, _ := loopbackResumeClient(t)
	tr := &matrixRecordingTransport{}
	var fp atomic.Value
	fp.Store("wifi-1")

	var subscribed atomic.Bool
	handled := make(chan bool, 2)
	r := newPeerRelayRunner(t, Config{
		Target: "x",
		Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
			subscribed.Store(true)
			return make(chan netmon.Change), func() {}
		},
		onRoamHandled: func() {
			handled <- subscribed.Load()
		},
	}, tr)
	r.snapshotFn = func() string { return fp.Load().(string) }
	r.setPathTier(pathRelay)

	// Cold-start baseline seeded before initUDP.
	if r.pathCtrl.initFP(r.snapshotFP()) {
		t.Fatal("initial initFP unexpectedly reported change")
	}
	// Roam occurs during cold start before probeOnNetworkChange starts.
	fp.Store("cell-1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.probeOnNetworkChange(ctx, cl)
	}()

	select {
	case wasSubscribed := <-handled:
		if !wasSubscribed {
			t.Fatal("handleRoamEvent fired before netmon Subscribe")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probeOnNetworkChange did not detect cold-start roam")
	}
	if got := tr.retires.Load(); got != 1 {
		t.Fatalf("stalePoolRetires = %d, want 1", got)
	}
	if ep := r.pathCtrl.currentRoamEpoch(); ep != 1 {
		t.Fatalf("roamEpoch = %d, want 1", ep)
	}

	cancel()
	<-done
}

// TestB17RemHoldSetsLastPathActionEpoch verifies that when a newEpoch roam on
// a non-direct tier is held by remHold > 0 (including rearmHold), pathController
// records lastPathActionEpoch/Valid so subsequent same-epoch Wake/Probe events
// do not bypass hold/backoff or re-trigger rebindNeeded/kickUpgrade.
func TestB17RemHoldSetsLastPathActionEpoch(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cfg := roamPolicyCfg{
		migrateCooldown: DefaultActiveMigrateCooldown,
		upgradeCooldown: DefaultUpgradeCooldown,
	}
	holdFn := func(streak int) time.Duration {
		return DefaultUpgradeCooldown // 30s
	}

	var pc pathController
	pc.initFP("net-0")

	// Arm a 30s hedge hold (streak 2) on pathRelay.
	pc.setPathTier(pathDirect)
	pc.setDirectSince(t0)
	pc.commitHedgeFallback(&winner{kind: "relay"}, t0.Add(2*time.Second), cfg.upgradeCooldown, holdFn)
	pc.setPathTier(pathDirect)
	pc.setDirectSince(t0.Add(2 * time.Second))
	_, hold := pc.commitHedgeFallback(&winner{kind: "relay"}, t0.Add(4*time.Second), cfg.upgradeCooldown, holdFn)
	if hold != 30*time.Second {
		t.Fatalf("hedge hold = %s, want 30s", hold)
	}

	// Roam at +10s: remHold decays to 15s (rearmHold=true, kickUpgrade=false).
	decRoam := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   netmon.ReasonIface,
		fp:     "net-1",
		at:     t0.Add(14 * time.Second),
	}, cfg)
	if !decRoam.newEpoch || decRoam.kickUpgrade || !decRoam.rearmHold {
		t.Fatalf("decRoam = %+v, want newEpoch=true kickUpgrade=false rearmHold=true", decRoam)
	}

	// Same-epoch Wake 1s later while remHold > 0: must NOT set rebindNeeded or kickUpgrade.
	decWake1 := pc.onRoamEvent(roamEvent{
		source: roamSourceNetmon,
		kind:   netmon.ReasonWake,
		fp:     "net-1",
		at:     t0.Add(15 * time.Second),
	}, cfg)
	if decWake1.rebindNeeded || decWake1.kickUpgrade || !decWake1.probeNow {
		t.Fatalf("decWake1 (during hold) = %+v, want rebindNeeded=false kickUpgrade=false probeNow=true", decWake1)
	}

	// Same-epoch Probe after the 15s hold expires: STILL must NOT re-trigger
	// rebindNeeded/kickUpgrade in the same epoch.
	decWake2 := pc.onRoamEvent(roamEvent{
		source: roamSourceProbe,
		fp:     "net-1",
		at:     t0.Add(35 * time.Second),
	}, cfg)
	if decWake2.rebindNeeded || decWake2.kickUpgrade || !decWake2.probeNow {
		t.Fatalf("decWake2 (after hold) = %+v, want rebindNeeded=false kickUpgrade=false probeNow=true", decWake2)
	}
}
