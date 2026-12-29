package dial

import (
	"bytes"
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
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
)

// TestActiveMigrateDirectSuccess proves that a Probe signal while on a live
// direct QUIC path migrates the existing QUIC connection in 1-RTT onto a fresh
// UDP socket with zero dropped bytes and zero redials, and cleans up the old
// UDP socket once the connection closes.
func TestActiveMigrateDirectSuccess(t *testing.T) {
	t.Parallel()
	h := startRoamRun(t, roamRunOpts{
		customize: func(cfg *Config, _ *roamRunHarness) {
			cfg.ActiveMigrateCooldown = -1
		},
	})

	h.writeAndWait(t, "before-migrate\n", 6*time.Second)

	// Trigger active migration on Probe.
	select {
	case h.probeCh <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending probe signal")
	}

	// Wait until socket #2 is bound and carries QUIC traffic.
	eventually(t, 4*time.Second, "second UDP socket bound and active", func() bool {
		return h.sockCount() >= 2 && h.socket(1).writes.Load() > 0 && h.socket(1).reads.Load() > 0
	})

	sock1 := h.socket(0)
	sock2 := h.socket(1)

	if sock1.LocalAddr().String() == sock2.LocalAddr().String() {
		t.Fatalf("migrated socket has identical address %s", sock1.LocalAddr())
	}
	// Old socket must NOT be closed yet while qconn is still alive.
	if sock1.isClosed() {
		t.Fatal("old UDP socket was closed while QUIC connection was still alive")
	}

	// Verify data continues flowing seamlessly on the migrated connection.
	h.writeAndWait(t, "after-migrate\n", 6*time.Second)

	// Zero redials and zero extra server connections.
	if got := h.learns.Load(); got != 1 {
		t.Fatalf("learnPeer called %d times, want 1 (zero redials)", got)
	}
	if connCount := h.nodeConnCount(); connCount != 1 {
		t.Fatalf("node accepted %d connections, want 1 (migrated in place)", connCount)
	}
	if n := h.mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1", n)
	}

	// Shut down session; both old (retired) and new UDP sockets must close.
	h.stop()
	eventually(t, 2*time.Second, "retired socket closed on teardown", sock1.isClosed)
	eventually(t, 2*time.Second, "active socket closed on teardown", sock2.isClosed)
}

// TestActiveMigrateProbeFailureKeepsHealthyConnAndFallsBack proves that if
// active migration's Probe times out on a blackholed new socket, the existing
// healthy QUIC connection is NOT destroyed, and rebindNeeded is set so a
// subsequent transport drop rebinds a fresh working socket and recovers.
func TestActiveMigrateProbeFailureKeepsHealthyConnAndFallsBack(t *testing.T) {
	t.Parallel()
	h := startRoamRun(t, roamRunOpts{
		useFakeClock: true,
		// Socket #2 (migration attempt) is a blackhole; sockets #1 and #3 work.
		blackholeSocket: func(n int32) bool { return n == 2 },
		customize: func(cfg *Config, _ *roamRunHarness) {
			cfg.ActiveMigrateTimeout = 150 * time.Millisecond
			cfg.ActiveMigrateCooldown = -1
		},
	})

	h.writeAndWait(t, "one\n", 6*time.Second)

	// Trigger active migration onto blackholed socket #2.
	h.probeCh <- struct{}{}
	eventually(t, 2*time.Second, "blackholed migration socket bound", func() bool {
		return h.sockNum.Load() >= 2
	})
	// Wait for tryActiveMigrateGate to arm ActiveMigrateTimeout (150ms),
	// verify it has not timed out 1ms before the boundary, then advance past
	// it so Probe times out and defers socket #2 retirement.
	h.clock.WaitForDuration(t, 150*time.Millisecond)
	h.clock.Advance(149 * time.Millisecond)
	select {
	case ok := <-h.migrateDone:
		t.Fatalf("active migrate finished before ActiveMigrateTimeout elapsed (ok=%v)", ok)
	default:
	}
	h.clock.Advance(1 * time.Millisecond)
	select {
	case ok := <-h.migrateDone:
		if ok {
			t.Fatal("active migrate unexpectedly succeeded on blackholed socket")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for active migrate probe timeout")
	}

	// Healthy qconn on socket #1 must STILL be alive (not destroyed by retiring
	// socket #2) with zero redials.
	h.writeAndWait(t, "still-alive\n", 4*time.Second)
	if got := h.learns.Load(); got != 1 {
		t.Fatalf("learnPeer called %d times, want 1 (healthy conn should survive probe timeout)", got)
	}

	// Now sever the live transport; because Probe failure set rebindNeeded,
	// redial must rebind socket #3 and recover the same resume session.
	h.closeNodeConns()

	h.writeAndWait(t, "recovered\n", 6*time.Second)
	if h.sockNum.Load() < 3 {
		t.Fatalf("expected rebind on redial (sockNum=%d, want >= 3)", h.sockNum.Load())
	}
	if n := h.mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1", n)
	}

	h.stop()
	for _, s := range h.allSockets() {
		eventually(t, 2*time.Second, "socket closed on shutdown", s.isClosed)
	}
}

// TestActiveMigrateSkippedWhenNotDirect proves that a Probe signal while on
// pathRelay skips active migration.
func TestActiveMigrateSkippedWhenNotDirect(t *testing.T) {
	t.Parallel()
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	newSocket := func() (net.PacketConn, error) {
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}
	startRelay := func(ctx context.Context, ch chan<- *winner) {
		c1, c2 := net.Pipe()
		go func() { _ = mgr.Serve(c2) }()
		ch <- &winner{kind: "relay", rw: pipeDuplex{c1}}
	}

	var migrated atomic.Int32
	probeCh := make(chan struct{})
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runDialSplice(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			StunPrimary:     "off",
			Log:             io.Discard,
			HeadStart:       10 * time.Millisecond,
			UpgradeDelay:    time.Hour,
			Probe:           probeCh,
			newSocket:       newSocket,
			learnPeer:       func(context.Context) (peer, error) { return peer{resume: true, cands: []link.Candidate{}}, nil },
			startRelayFn:    startRelay,
			onActiveMigrate: func(bool) { migrated.Add(1) },
		}, pr, out)
	}()

	if _, err := pw.Write([]byte("relay-hi\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("relay-hi\n"), 4*time.Second) {
		t.Fatalf("no relay echo; got %q", out.String())
	}

	// Send two probe signals on the unbuffered channel so the first is
	// guaranteed processed before we assert.
	for i := 0; i < 2; i++ {
		select {
		case probeCh <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending probe %d", i+1)
		}
	}
	if got := migrated.Load(); got != 0 {
		t.Fatalf("onActiveMigrate called %d times on pathRelay, want 0 (active migration must be skipped)", got)
	}

	cancel()
	<-done
}

// TestActiveMigrateGateRejectReturnsMeasuredProbeRTT verifies that when
// tryActiveMigrateGate rejects a path via its RTT gate, it returns the
// measured probeRTT (> 0) alongside ok=false so callers log the real RTT
// rather than 0s.
func TestActiveMigrateGateRejectReturnsMeasuredProbeRTT(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)

	r := &runner{
		cfg: Config{
			Log:                  io.Discard,
			ActiveMigrateTimeout: 2 * time.Second,
		},
		udpTransport: udpTransport{
			newSocket: func() (net.PacketConn, error) {
				return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	pub := key.Public().(ed25519.PublicKey)
	qconn, err := r.quicTransport().Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}, pinTLSDirect(pub, newToken(), 0), quicConfig())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer qconn.CloseWithError(0, "")

	r.setPathTier(pathDirect)
	qp := &quicPipe{conn: qconn}
	defer qp.Close()
	r.setActiveDirect(&winner{kind: "direct", rw: qp})

	var seenRTT time.Duration
	gotRTT, ok, _ := r.tryActiveMigrateGateEpoch(ctx, 0, true, func(probeRTT time.Duration) bool {
		seenRTT = probeRTT
		return false
	})
	if ok {
		t.Fatal("tryActiveMigrateGateEpoch returned ok=true despite rejecting gate")
	}
	if seenRTT <= 0 {
		t.Fatalf("gate observed probeRTT = %s, want > 0", seenRTT)
	}
	if gotRTT != seenRTT {
		t.Fatalf("tryActiveMigrateGateEpoch returned probeRTT = %s, want %s", gotRTT, seenRTT)
	}
}

// TestActiveMigrateCooldown verifies that probeOnNetworkChange skips
// tryActiveMigrate (without setting rebindNeeded) when a direct link was just
// established or migrated within ActiveMigrateCooldown, resumes migrating once
// the cooldown elapses, and leaves tryActiveMigrateGate (used by tryPortHop)
// unaffected by the cooldown.
func TestActiveMigrateCooldown(t *testing.T) {
	t.Parallel()
	h := startRoamRun(t, roamRunOpts{useFakeClock: true})

	h.writeAndWait(t, "init\n", 6*time.Second)

	// Send two Probe signals well within DefaultActiveMigrateCooldown (5s);
	// sending the second proves the first has already been handled.
	h.clock.Advance(1 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case h.probeCh <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending probe %d during cooldown", i+1)
		}
	}
	select {
	case ok := <-h.migrateDone:
		t.Fatalf("unexpected active migrate during initial cooldown (ok=%v)", ok)
	default:
	}
	if got := h.sockCount(); got != 1 {
		t.Fatalf("socket count = %d during cooldown, want 1", got)
	}

	// Advance past DefaultActiveMigrateCooldown; Probe must now migrate.
	h.clock.Advance(DefaultActiveMigrateCooldown)
	select {
	case h.probeCh <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending probe after cooldown")
	}
	select {
	case ok := <-h.migrateDone:
		if !ok {
			t.Fatal("active migrate after cooldown returned ok=false, want true")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for active migrate after cooldown")
	}
	if got := h.sockCount(); got != 2 {
		t.Fatalf("socket count = %d after post-cooldown migrate, want 2", got)
	}

	// Immediately after a successful migration, another Probe within cooldown
	// must again be suppressed.
	h.clock.Advance(1 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case h.probeCh <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending post-migrate probe %d during cooldown", i+1)
		}
	}
	select {
	case ok := <-h.migrateDone:
		t.Fatalf("unexpected second active migrate during post-migrate cooldown (ok=%v)", ok)
	default:
	}
	if got := h.sockCount(); got != 2 {
		t.Fatalf("socket count = %d during post-migrate cooldown, want 2", got)
	}

	// Data still flows cleanly.
	h.writeAndWait(t, "after\n", 6*time.Second)
	h.stop()
}

// TestActiveMigrateTimeoutRTTAware verifies that activeMigrateTimeout scales
// with the live path RTT (floored at DefaultActiveMigrateTimeout, capped at
// maxActiveMigrateTimeout) while respecting explicit Config.ActiveMigrateTimeout.
func TestActiveMigrateTimeoutRTTAware(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		cfgVal    time.Duration
		healthRTT time.Duration
		want      time.Duration
	}{
		{
			name:      "explicit-override-wins",
			cfgVal:    150 * time.Millisecond,
			healthRTT: 500 * time.Millisecond,
			want:      150 * time.Millisecond,
		},
		{
			name:      "zero-rtt-floors-at-default",
			healthRTT: 0,
			want:      DefaultActiveMigrateTimeout,
		},
		{
			name:      "low-rtt-floors-at-default",
			healthRTT: 100 * time.Millisecond,
			want:      DefaultActiveMigrateTimeout,
		},
		{
			name:      "high-rtt-scales-3x",
			healthRTT: 500 * time.Millisecond,
			want:      1500 * time.Millisecond,
		},
		{
			name:      "extreme-rtt-caps-at-max",
			healthRTT: 2 * time.Second,
			want:      maxActiveMigrateTimeout,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := &runner{
				cfg: Config{ActiveMigrateTimeout: tc.cfgVal},
			}
			r.health.lastRTT = tc.healthRTT
			if got := r.activeMigrateTimeout(nil); got != tc.want {
				t.Fatalf("activeMigrateTimeout(nil) = %s, want %s", got, tc.want)
			}
		})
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
	dec1 := pc.onRoamEvent(roamEvent{source: roamSourceNetmon, kind: link.NetChangeIface, fp: "wifi-2", at: t0}, cfg)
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
	cl, _ := loopbackResumeClient(t)
	var sockCount atomic.Int32
	r, _, ctx := newDirectQUICRunner(t, Config{}, "tok-b3", func() (net.PacketConn, error) {
		sockCount.Add(1)
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	})
	r.pathCtrl.initFP("wifi-1")

	// Hold raceMu during the initial roam so TryLock contends.
	r.raceMu.Lock()
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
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

// TestB5AndH1ActiveMigrateResetsPortHopsAndSeedsProbeRTT verifies that a
// successful 1-RTT active migration seeds resetDirectHealth with probeRTT (H1)
// and resets r.portHops on non-port-hop migration while preserving r.portHops
// on port-hop migration (B5).
func TestB5AndH1ActiveMigrateResetsPortHopsAndSeedsProbeRTT(t *testing.T) {
	t.Parallel()

	t.Run("roam-migrate", func(t *testing.T) {
		t.Parallel()
		r, _, ctx := newDirectQUICRunner(t, Config{}, "tok-b5h1-roam", nil)
		r.portHops.Store(maxPortHops)
		if ok, _ := r.tryActiveMigrateEpoch(ctx, 0); !ok {
			t.Fatal("tryActiveMigrateEpoch returned false, want true")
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

	t.Run("port-hop", func(t *testing.T) {
		t.Parallel()
		r, _, ctx := newDirectQUICRunner(t, Config{}, "tok-b5h1-hop", nil)
		r.portHops.Store(2)
		hopRTT, ok, _ := r.tryActiveMigrateGateEpoch(ctx, 0, true, func(time.Duration) bool { return true })
		if !ok || hopRTT <= 0 {
			t.Fatalf("tryActiveMigrateGateEpoch = (%s, %v), want (>0, true)", hopRTT, ok)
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

// startEchoQUICServer starts a loopback QUIC server with datagrams enabled that
// echoes streams and datagrams back to the client.
func startEchoQUICServer(t *testing.T, wantToken string) (pub []byte, addr *net.UDPAddr, cleanup func()) {
	t.Helper()
	edPub, _, _, tlsConf := fakeExitCertAndTLS(t, wantToken)
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.Listen(tlsConf, &quic.Config{EnableDatagrams: true})
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			c, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			// Echo streams.
			go func(c *quic.Conn) {
				for {
					st, err := c.AcceptStream(ctx)
					if err != nil {
						return
					}
					go func(st *quic.Stream) {
						defer st.Close()
						_, _ = io.Copy(st, st)
					}(st)
				}
			}(c)
			// Echo datagrams.
			go func(c *quic.Conn) {
				for {
					dg, err := c.ReceiveDatagram(ctx)
					if err != nil {
						return
					}
					_ = c.SendDatagram(dg)
				}
			}(c)
		}
	}()
	return edPub, pc.LocalAddr().(*net.UDPAddr), func() {
		cancel()
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
	}
}

func assertQUICStreamEcho(t *testing.T, qconn *quic.Conn, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := qconn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	if _, err := st.Write([]byte(msg)); err != nil {
		t.Fatalf("stream Write: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("stream Close: %v", err)
	}
	got, err := io.ReadAll(st)
	if err != nil {
		t.Fatalf("stream ReadAll: %v", err)
	}
	if !bytes.Equal(got, []byte(msg)) {
		t.Fatalf("stream echo = %q, want %q", got, msg)
	}
}

func assertQUICDatagramEcho(t *testing.T, qconn *quic.Conn, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := qconn.SendDatagram([]byte(msg)); err != nil {
		t.Fatalf("SendDatagram: %v", err)
	}
	got, err := qconn.ReceiveDatagram(ctx)
	if err != nil {
		t.Fatalf("ReceiveDatagram: %v", err)
	}
	if !bytes.Equal(got, []byte(msg)) {
		t.Fatalf("datagram echo = %q, want %q", got, msg)
	}
}

func dialTestQUICClient(t *testing.T, tok string) (*quic.Conn, *trackingPacketConn, *quic.Transport, func()) {
	t.Helper()
	pub, addr, stopSrv := startEchoQUICServer(t, tok)
	rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		stopSrv()
		t.Fatal(err)
	}
	pc := newTrackingPacketConn(rawPC, false)
	tr := &quic.Transport{Conn: pc}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	qconn, err := tr.Dial(ctx, addr, pinTLSExit(pub, tok), quicConfig())
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		stopSrv()
		t.Fatalf("tr.Dial: %v", err)
	}
	return qconn, pc, tr, func() {
		_ = qconn.CloseWithError(0, "")
		_ = tr.Close()
		_ = pc.Close()
		stopSrv()
	}
}

func TestProbeAndSwitchQUICPathOutcomes(t *testing.T) {
	t.Parallel()
	t.Run("success", func(t *testing.T) {
		t.Parallel()
		qconn, origPC, _, cleanup := dialTestQUICClient(t, "prim-success-tok-123456")
		defer cleanup()
		assertQUICStreamEcho(t, qconn, "before-switch")

		var newPC *trackingPacketConn
		var retired int
		res := probeAndSwitchQUICPath(context.Background(), qconn, quicMigrateOpts{
			bind: func() (net.PacketConn, error) {
				newPC = newTrackingPacketConn(mustLoopback(t), false)
				return newPC, nil
			},
			timeout: 2 * time.Second,
			retire:  func(*quic.Transport, net.PacketConn) { retired++ },
		})
		if res.status != quicMigrateSuccess {
			t.Fatalf("status = %v (err=%v), want quicMigrateSuccess", res.status, res.err)
		}
		defer func() {
			_ = qconn.CloseWithError(0, "")
			_ = res.newTR.Close()
			_ = res.newPC.Close()
		}()
		if res.probeRTT <= 0 || retired != 0 || origPC.isClosed() || res.oldAddr == newPC.LocalAddr().String() {
			t.Fatalf("unexpected success invariants: rtt=%v retired=%d origClosed=%v old=%s new=%s",
				res.probeRTT, retired, origPC.isClosed(), res.oldAddr, newPC.LocalAddr())
		}
		assertQUICStreamEcho(t, qconn, "after-switch")
		assertQUICDatagramEcho(t, qconn, "dgram-after-switch")
		if newPC.writes.Load() == 0 || newPC.reads.Load() == 0 {
			t.Fatalf("new socket saw writes=%d reads=%d, want >0 both", newPC.writes.Load(), newPC.reads.Load())
		}
	})

	for _, tc := range []struct {
		name       string
		tok        string
		blackhole  bool
		timeout    time.Duration
		rejectGate bool
		wantStatus quicMigrateStatus
		wantErr    bool
		echoMsg    string
	}{
		{"gate_reject_retires_without_killing_conn", "prim-gate-tok-12345678", false, 2 * time.Second, true, quicMigrateGateRejected, false, "alive-after-gate-reject"},
		{"probe_fail_retires_without_killing_conn", "prim-fail-tok-12345678", true, 150 * time.Millisecond, false, quicMigrateProbeFailed, true, "alive-after-probe-timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			qconn, _, _, cleanup := dialTestQUICClient(t, tc.tok)
			defer cleanup()
			var (
				mu      sync.Mutex
				retTR   *quic.Transport
				retPC   net.PacketConn
				retCnt  int
				gateRTT time.Duration
			)
			opts := quicMigrateOpts{
				bind: func() (net.PacketConn, error) {
					return newTrackingPacketConn(mustLoopback(t), tc.blackhole), nil
				},
				timeout: tc.timeout,
				retire: func(tr *quic.Transport, pc net.PacketConn) {
					mu.Lock()
					retCnt++
					retTR, retPC = tr, pc
					mu.Unlock()
				},
			}
			if tc.rejectGate {
				opts.gate = func(rtt time.Duration) bool { gateRTT = rtt; return false }
			}
			res := probeAndSwitchQUICPath(context.Background(), qconn, opts)
			defer func() {
				_ = qconn.CloseWithError(0, "")
				if retTR != nil {
					_ = retTR.Close()
				}
				if retPC != nil {
					_ = retPC.Close()
				}
			}()
			if res.status != tc.wantStatus {
				t.Fatalf("status = %v (err=%v), want %v", res.status, res.err, tc.wantStatus)
			}
			if tc.rejectGate && (gateRTT <= 0 || res.probeRTT != gateRTT) {
				t.Fatalf("probeRTT=%v gateRTT=%v, want equal > 0", res.probeRTT, gateRTT)
			}
			if tc.wantErr && res.err == nil {
				t.Fatal("expected non-nil probe error")
			}
			if retCnt != 1 || retTR == nil || retPC == nil || retPC.(*trackingPacketConn).isClosed() {
				t.Fatalf("retire state invalid: cnt=%d tr=%v pc=%v", retCnt, retTR, retPC)
			}
			if qconn.Context().Err() != nil {
				t.Fatalf("qconn died: %v", qconn.Context().Err())
			}
			assertQUICStreamEcho(t, qconn, tc.echoMsg)
		})
	}

	t.Run("same_local_addr_skip", func(t *testing.T) {
		t.Parallel()
		qconn, origPC, _, cleanup := dialTestQUICClient(t, "prim-same-tok-12345678")
		defer cleanup()
		var retCnt int
		res := probeAndSwitchQUICPath(context.Background(), qconn, quicMigrateOpts{
			bind:    func() (net.PacketConn, error) { return origPC, nil },
			timeout: 2 * time.Second,
			retire:  func(*quic.Transport, net.PacketConn) { retCnt++ },
		})
		if res.status != quicMigrateSameLocalAddr || !errors.Is(res.err, errSameLocalAddr) || retCnt != 0 || origPC.isClosed() {
			t.Fatalf("same-addr skip invalid: status=%v err=%v retCnt=%d closed=%v", res.status, res.err, retCnt, origPC.isClosed())
		}
		assertQUICStreamEcho(t, qconn, "alive-after-same-addr")
	})
}
