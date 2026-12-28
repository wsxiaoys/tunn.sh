package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
)

func fakeExitCertAndTLS(t *testing.T, wantToken string) (ed25519.PublicKey, ed25519.PrivateKey, tls.Certificate, *tls.Config) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "fake-exit-migrate"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	exitTLS := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{link.DirectALPNExit},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			tok, _, ok := link.ParseDirectSNI(hello.ServerName)
			if !ok || (wantToken != "" && tok != wantToken) {
				return nil, errors.New("bad token")
			}
			return exitTLS, nil
		},
	}
	return pub, priv, cert, tlsConf
}

type exitSockPool struct {
	mu      sync.Mutex
	socks   []*trackingPacketConn
	bhAt    map[int]bool // socket index (0-based) to blackhole
	onBound func(idx int, pc *trackingPacketConn)
}

func (p *exitSockPool) newSocket() (net.PacketConn, error) {
	raw, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	idx := len(p.socks)
	bh := p.bhAt != nil && p.bhAt[idx]
	tc := newTrackingPacketConn(raw, bh)
	p.socks = append(p.socks, tc)
	cb := p.onBound
	p.mu.Unlock()
	if cb != nil {
		cb(idx, tc)
	}
	return tc, nil
}

func (p *exitSockPool) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.socks)
}

func (p *exitSockPool) get(i int) *trackingPacketConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.socks[i]
}

func (p *exitSockPool) assertAllClosed(t *testing.T) {
	t.Helper()
	p.mu.Lock()
	socks := append([]*trackingPacketConn(nil), p.socks...)
	p.mu.Unlock()
	for i, s := range socks {
		if !s.isClosed() {
			t.Errorf("socket #%d (%s) was NOT closed after ExitConn.Close()", i, s.LocalAddr())
		}
	}
}

func dialTrackedExitDirect(t *testing.T, tok string, pool *exitSockPool, timeout time.Duration) (*ExitConn, func()) {
	t.Helper()
	pub, addr, stopSrv := startEchoQUICServer(t, tok)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:               "exit-migrate.tunn",
		ActiveMigrateTimeout: timeout,
		RelayTransport:       newNoRelayTransport(),
		newSocket:            pool.newSocket,
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				hostPub: pub,
				token:   tok,
				cands:   []link.Candidate{{Type: "host", Host: addr.IP.String(), Port: addr.Port}},
			}, nil
		},
	})
	if err != nil {
		stopSrv()
		t.Fatalf("DialExitQUIC: %v", err)
	}
	return ec, stopSrv
}

func TestExitConnMigrateNowAndAutoMigrate(t *testing.T) {
	t.Parallel()
	pool := &exitSockPool{}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-mig-direct-123456", pool, 2*time.Second)
	defer stopSrv()
	defer ec.Close()

	if ec.PathKind != "direct" {
		t.Fatalf("PathKind = %q, want direct", ec.PathKind)
	}
	if pool.count() != 1 {
		t.Fatalf("initial sockets = %d, want 1", pool.count())
	}
	assertQUICStreamEcho(t, ec.Conn, "before-migrate-now")
	assertQUICDatagramEcho(t, ec.Conn, "dg-before-migrate-now")

	// 1. Explicit MigrateNow.
	rtt, ok, err := ec.MigrateNow(context.Background())
	if err != nil || !ok || rtt <= 0 {
		t.Fatalf("MigrateNow = (rtt=%v, ok=%v, err=%v), want (rtt>0, true, nil)", rtt, ok, err)
	}
	if pool.count() != 2 {
		t.Fatalf("sockets after MigrateNow = %d, want 2", pool.count())
	}
	if pool.get(0).isClosed() {
		t.Fatal("initial socket #0 closed while ExitConn is still alive")
	}
	assertQUICStreamEcho(t, ec.Conn, "after-migrate-now")
	assertQUICDatagramEcho(t, ec.Conn, "dg-after-migrate-now")
	if pool.get(1).writes.Load() == 0 || pool.get(1).reads.Load() == 0 {
		t.Fatalf("socket #1 writes=%d reads=%d, want >0 both", pool.get(1).writes.Load(), pool.get(1).reads.Load())
	}

	// 2. Auto-migrate via RoamCh.
	roamCh := make(chan link.NetChange, 2)
	migratedCh := make(chan time.Duration, 2)
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		CloseOnRoamFail: true,
		OnMigrated: func(probeRTT time.Duration) {
			migratedCh <- probeRTT
		},
	})

	roamCh <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "wifi->5g"}
	select {
	case gotRTT := <-migratedCh:
		if gotRTT <= 0 {
			t.Fatalf("OnMigrated rtt = %v, want > 0", gotRTT)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnMigrated after RoamCh event")
	}

	if pool.count() != 3 {
		t.Fatalf("sockets after RoamCh = %d, want 3", pool.count())
	}
	if pool.get(0).isClosed() || pool.get(1).isClosed() {
		t.Fatal("retired sockets closed while ExitConn is still alive")
	}
	assertQUICStreamEcho(t, ec.Conn, "after-roam-migrate")
	assertQUICDatagramEcho(t, ec.Conn, "dg-after-roam-migrate")
	if pool.get(2).writes.Load() == 0 || pool.get(2).reads.Load() == 0 {
		t.Fatalf("socket #2 writes=%d reads=%d, want >0 both", pool.get(2).writes.Load(), pool.get(2).reads.Load())
	}

	// 3. Close must deterministically tear down ALL sockets (initial + retired + active).
	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnPeerRelaySkipsMigration(t *testing.T) {
	t.Parallel()
	var bound atomic.Int32
	ec := &ExitConn{
		PathKind: "peer-relay",
		newSocket: func() (net.PacketConn, error) {
			bound.Add(1)
			return bindDefaultUDP()
		},
	}

	rtt, ok, err := ec.MigrateNow(context.Background())
	if err != nil || ok || rtt != 0 {
		t.Fatalf("peer-relay MigrateNow = (%v, %v, %v), want (0, false, nil)", rtt, ok, err)
	}
	if bound.Load() != 0 {
		t.Fatalf("peer-relay MigrateNow bound %d sockets, want 0", bound.Load())
	}

	roamCh := make(chan link.NetChange, 1)
	var called atomic.Bool
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		EnablePortHop:   true,
		PortHopInterval: 5 * time.Millisecond,
		CloseOnRoamFail: true,
		OnMigrated:      func(time.Duration) { called.Store(true) },
		OnPortHopped:    func(time.Duration, time.Duration) { called.Store(true) },
		OnFailed:        func(error) { called.Store(true) },
		statsFn: func() quic.ConnectionStats {
			called.Store(true)
			return quic.ConnectionStats{}
		},
	})
	roamCh <- link.NetChange{Reason: link.NetChangeIface}
	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if bound.Load() != 0 || called.Load() {
		t.Fatalf("peer-relay StartAutoMigrate unexpectedly ran (bound=%d called=%v)", bound.Load(), called.Load())
	}
}

func TestExitConnAutoMigrateUnreachableRemoteFailsFast(t *testing.T) {
	t.Parallel()
	pool := &exitSockPool{}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-unreach-12345678", pool, 2*time.Second)
	defer stopSrv()
	defer ec.Close()

	roamCh := make(chan link.NetChange, 1)
	failedCh := make(chan error, 1)
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		CloseOnRoamFail: true,
		OnFailed: func(err error) {
			failedCh <- err
		},
		// Pretend the remote is on a private LAN subnet 192.168.1.50, while the
		// host roamed to 10.20.0.5/24.
		remoteAddrFn: func() net.Addr {
			return &net.UDPAddr{IP: net.IPv4(192, 168, 1, 50), Port: 4433}
		},
		localAddrsFn: func() []netiface.Addr {
			return []netiface.Addr{{
				IP:     netip.MustParseAddr("10.20.0.5"),
				Prefix: netip.MustParsePrefix("10.20.0.5/24"),
			}}
		},
	})

	roamCh <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "lan->cell"}

	select {
	case err := <-failedCh:
		if err == nil {
			t.Fatal("OnFailed got nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnFailed on unreachable remote")
	}

	// ExitConn must have failed fast by closing qconn (no new socket bound).
	select {
	case <-ec.Conn.Context().Done():
	case <-time.After(3 * time.Second):
		t.Fatal("ExitConn was not closed on unreachable remote roam")
	}
	if pool.count() != 1 {
		t.Fatalf("sockets bound = %d, want 1 (should skip probe when unreachable)", pool.count())
	}
	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnAutoMigrateProbeFailFailsFast(t *testing.T) {
	t.Parallel()
	// Socket #1 (first migration attempt) is blackholed so probe times out.
	pool := &exitSockPool{bhAt: map[int]bool{1: true}}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-probefail-123456", pool, 150*time.Millisecond)
	defer stopSrv()
	defer ec.Close()

	roamCh := make(chan link.NetChange, 1)
	failedCh := make(chan error, 1)
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		CloseOnRoamFail: true,
		Timeout:         150 * time.Millisecond,
		OnFailed: func(err error) {
			failedCh <- err
		},
	})

	roamCh <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "roam-blackhole"}

	select {
	case err := <-failedCh:
		if err == nil {
			t.Fatal("OnFailed got nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnFailed on probe failure")
	}

	select {
	case <-ec.Conn.Context().Done():
	case <-time.After(3 * time.Second):
		t.Fatal("ExitConn was not closed on roam probe failure")
	}
	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if pool.count() != 2 {
		t.Fatalf("sockets bound = %d, want 2", pool.count())
	}
	pool.assertAllClosed(t)
}

func TestExitConnAutoMigratePreemption(t *testing.T) {
	t.Parallel()
	sock1Bound := make(chan struct{})
	// Socket #1 is blackholed (stalls probe #1); socket #2 works (probe #2 succeeds).
	pool := &exitSockPool{
		bhAt: map[int]bool{1: true},
		onBound: func(idx int, _ *trackingPacketConn) {
			if idx == 1 {
				close(sock1Bound)
			}
		},
	}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-preempt-12345678", pool, 5*time.Second)
	defer stopSrv()
	defer ec.Close()

	roamCh := make(chan link.NetChange, 4)
	migratedCh := make(chan time.Duration, 2)
	var failedCnt atomic.Int32
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		CloseOnRoamFail: true,
		Timeout:         5 * time.Second,
		OnMigrated: func(rtt time.Duration) {
			migratedCh <- rtt
		},
		OnFailed: func(error) {
			failedCnt.Add(1)
		},
	})

	// Roam #1 triggers a stalled 5s probe on blackholed socket #1.
	roamCh <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "roam-1-stalled"}
	select {
	case <-sock1Bound:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stalled probe socket #1")
	}

	// Roam #2 arrives immediately and must preempt probe #1 and succeed well
	// before the 5s timeout on socket #2.
	start := time.Now()
	roamCh <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "roam-2-good"}
	select {
	case rtt := <-migratedCh:
		if rtt <= 0 {
			t.Fatalf("OnMigrated rtt = %v, want > 0", rtt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second roam did not preempt stalled 5s probe in time")
	}
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Fatalf("preemption took %v, expected much less than 5s timeout", elapsed)
	}
	if failedCnt.Load() != 0 {
		t.Fatalf("OnFailed called %d times during preemption, want 0", failedCnt.Load())
	}

	// Preempted socket #1 must be retired (NOT closed yet while qconn is alive).
	if pool.get(1).isClosed() {
		t.Fatal("preempted socket #1 was closed while ExitConn is still alive")
	}
	assertQUICStreamEcho(t, ec.Conn, "alive-after-preemption")
	assertQUICDatagramEcho(t, ec.Conn, "dg-after-preemption")

	// Close must tear down all 3 sockets (initial #0, preempted #1, active #2).
	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if pool.count() != 3 {
		t.Fatalf("sockets bound = %d, want 3", pool.count())
	}
	pool.assertAllClosed(t)
}

func TestExitConnMigrateMaxRetiredCap(t *testing.T) {
	t.Parallel()
	pool := &exitSockPool{}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-cap-tok-12345678", pool, 2*time.Second)
	defer stopSrv()
	defer ec.Close()

	for i := 0; i < maxRetiredUDP; i++ {
		rtt, ok, err := ec.MigrateNow(context.Background())
		if err != nil || !ok || rtt <= 0 {
			t.Fatalf("migration #%d = (%v, %v, %v), want success", i+1, rtt, ok, err)
		}
	}
	wantSocks := 1 + maxRetiredUDP
	if pool.count() != wantSocks {
		t.Fatalf("sockets after %d migrations = %d, want %d", maxRetiredUDP, pool.count(), wantSocks)
	}

	// Next migration must be a clean no-op without binding another socket.
	rtt, ok, err := ec.MigrateNow(context.Background())
	if err != nil || ok || rtt != 0 {
		t.Fatalf("post-cap MigrateNow = (%v, %v, %v), want (0, false, nil)", rtt, ok, err)
	}
	if pool.count() != wantSocks {
		t.Fatalf("post-cap MigrateNow bound extra socket: got %d, want %d", pool.count(), wantSocks)
	}

	assertQUICStreamEcho(t, ec.Conn, "alive-at-cap")

	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnConcurrentCloseAndAutoMigrateLifecycle(t *testing.T) {
	t.Parallel()
	pool := &exitSockPool{}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-close-race-1234", pool, 2*time.Second)
	defer stopSrv()

	roamCh := make(chan link.NetChange, 4)
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		CloseOnRoamFail: false,
		Timeout:         2 * time.Second,
		localAddrsFn:    func() []netiface.Addr { return nil },
	})
	// Calling StartAutoMigrate a second time must be a clean no-op and must not
	// overwrite timeout or spawn a second goroutine.
	roamCh2 := make(chan link.NetChange, 1)
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:  roamCh2,
		Timeout: 1 * time.Nanosecond,
	})

	// Race MigrateNow, roam events, and Close concurrently under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, _ = ec.MigrateNow(context.Background())
	}()
	go func() {
		defer wg.Done()
		roamCh <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "race-roam"}
		_ = ec.Close()
	}()
	wg.Wait()

	// Calling StartAutoMigrate after Close must also be a clean no-op.
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:  roamCh2,
		Timeout: 1 * time.Nanosecond,
	})

	pool.assertAllClosed(t)
}

type fakeExitStats struct {
	mu      sync.Mutex
	sent    uint64
	lost    uint64
	rtt     time.Duration
	degrade bool
	ticks   atomic.Int64
}

func (f *fakeExitStats) setDegraded(degrade bool, rtt time.Duration) {
	f.mu.Lock()
	f.degrade = degrade
	f.rtt = rtt
	f.mu.Unlock()
}

func (f *fakeExitStats) stats() quic.ConnectionStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.ticks.Add(1)
	// First call is startup anchor (no traffic yet).
	if n > 1 && f.degrade {
		f.sent += 20
		f.lost += 10 // 50% severe loss
	}
	return quic.ConnectionStats{
		PacketsSent: f.sent,
		PacketsLost: f.lost,
		SmoothedRTT: f.rtt,
		LatestRTT:   f.rtt,
	}
}

type exitFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *exitFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *exitFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestExitConnPortHopOnSustainedDegradation(t *testing.T) {
	t.Parallel()
	pool := &exitSockPool{}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-porthop-ok-12345", pool, 2*time.Second)
	defer stopSrv()
	defer ec.Close()

	assertQUICStreamEcho(t, ec.Conn, "before-porthop")
	assertQUICDatagramEcho(t, ec.Conn, "dg-before-porthop")

	stats := &fakeExitStats{rtt: 350 * time.Millisecond, degrade: true}
	migratedCh := make(chan time.Duration, 2)
	hoppedCh := make(chan [2]time.Duration, 2)
	var failedCnt atomic.Int32

	// RoamCh is nil to verify EnablePortHop works standalone.
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		EnablePortHop:   true,
		PortHopInterval: 5 * time.Millisecond,
		PortHopCooldown: time.Hour,
		CloseOnRoamFail: true,
		OnMigrated: func(probeRTT time.Duration) {
			migratedCh <- probeRTT
		},
		OnPortHopped: func(probeRTT, prevRTT time.Duration) {
			stats.setDegraded(false, probeRTT)
			hoppedCh <- [2]time.Duration{probeRTT, prevRTT}
		},
		OnFailed: func(error) {
			failedCnt.Add(1)
		},
		statsFn: stats.stats,
	})

	select {
	case rtt := <-migratedCh:
		if rtt <= 0 {
			t.Fatalf("OnMigrated rtt = %v, want > 0", rtt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnMigrated from port hop")
	}

	select {
	case pair := <-hoppedCh:
		if pair[0] <= 0 || pair[1] != 350*time.Millisecond {
			t.Fatalf("OnPortHopped = (probe=%v, prev=%v), want (>0, 350ms)", pair[0], pair[1])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnPortHopped")
	}

	if failedCnt.Load() != 0 {
		t.Fatalf("OnFailed called %d times, want 0", failedCnt.Load())
	}
	if pool.count() != 2 {
		t.Fatalf("sockets bound = %d, want 2", pool.count())
	}
	if pool.get(0).isClosed() {
		t.Fatal("initial socket #0 closed while ExitConn is still alive")
	}

	assertQUICStreamEcho(t, ec.Conn, "after-porthop")
	assertQUICDatagramEcho(t, ec.Conn, "dg-after-porthop")
	if pool.get(1).writes.Load() == 0 || pool.get(1).reads.Load() == 0 {
		t.Fatalf("socket #1 writes=%d reads=%d, want >0 both", pool.get(1).writes.Load(), pool.get(1).reads.Load())
	}

	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnPortHopRejectAndFailKeepAliveWithBudgetAndCooldown(t *testing.T) {
	t.Parallel()
	// Socket #1 succeeds probe (will be gate-rejected); socket #2 is blackholed (probe fails).
	sock2Bound := make(chan struct{})
	pool := &exitSockPool{
		bhAt: map[int]bool{2: true},
		onBound: func(idx int, _ *trackingPacketConn) {
			if idx == 2 {
				close(sock2Bound)
			}
		},
	}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-porthop-rej-1234", pool, 150*time.Millisecond)
	defer stopSrv()
	defer ec.Close()

	clk := &exitFakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	stats := &fakeExitStats{rtt: 400 * time.Millisecond, degrade: true}

	gateRejectedCh := make(chan struct{}, 4)
	var migratedCnt, failedCnt atomic.Int32

	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		EnablePortHop:   true,
		PortHopInterval: 5 * time.Millisecond,
		PortHopCooldown: 60 * time.Second,
		PortHopMaxHops:  2,
		Timeout:         150 * time.Millisecond,
		CloseOnRoamFail: true,
		OnMigrated: func(time.Duration) {
			migratedCnt.Add(1)
		},
		OnFailed: func(error) {
			failedCnt.Add(1)
		},
		statsFn: stats.stats,
		nowFn:   clk.Now,
		portHopGateFn: func(curRTT, probeRTT time.Duration, lossRate float64) bool {
			gateRejectedCh <- struct{}{}
			return false
		},
	})

	// Attempt #1: gate rejects.
	select {
	case <-gateRejectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first port-hop gate evaluation")
	}

	// Wait a few ticks while inside cooldown and verify no second socket is bound.
	ticksAtReject := stats.ticks.Load()
	eventually(t, 2*time.Second, "post-reject ticks during cooldown", func() bool {
		return stats.ticks.Load() >= ticksAtReject+5
	})
	if pool.count() != 2 {
		t.Fatalf("sockets during cooldown = %d, want 2 (initial + rejected #1)", pool.count())
	}
	// ExitConn must remain alive and functional after gate rejection.
	assertQUICStreamEcho(t, ec.Conn, "alive-after-gate-reject")
	assertQUICDatagramEcho(t, ec.Conn, "dg-after-gate-reject")

	// Advance fake clock past cooldown -> Attempt #2 runs on blackholed socket #2 and fails.
	clk.Advance(61 * time.Second)
	select {
	case <-sock2Bound:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second port-hop attempt after cooldown")
	}

	// Wait for socket #2 to be recorded in the pool, then wait until stats.ticks
	// resumes advancing (the monitor skips statsFn() while inFlight is true, so
	// ticking only resumes after the 150ms probe goroutine delivers its outcome).
	eventually(t, 3*time.Second, "pool.count()==3", func() bool {
		return pool.count() == 3
	})
	ticksDuringProbe := stats.ticks.Load()
	eventually(t, 3*time.Second, "ticks resume after probe timeout", func() bool {
		return stats.ticks.Load() >= ticksDuringProbe+2
	})
	clk.Advance(61 * time.Second)
	ticksAfterBudget := stats.ticks.Load()
	eventually(t, 2*time.Second, "ticks after budget exhaustion", func() bool {
		return stats.ticks.Load() >= ticksAfterBudget+5
	})

	if pool.count() != 3 {
		t.Fatalf("sockets after PortHopMaxHops=2 = %d, want 3 (no 3rd hop)", pool.count())
	}
	if migratedCnt.Load() != 0 {
		t.Fatalf("OnMigrated called %d times, want 0", migratedCnt.Load())
	}
	if failedCnt.Load() != 0 {
		t.Fatalf("OnFailed called %d times, want 0", failedCnt.Load())
	}
	if ec.Conn.Context().Err() != nil {
		t.Fatalf("ExitConn closed on port-hop failure: %v", ec.Conn.Context().Err())
	}

	// ExitConn must STILL carry traffic cleanly after both gate rejection and probe failure.
	assertQUICStreamEcho(t, ec.Conn, "alive-after-probe-fail")
	assertQUICDatagramEcho(t, ec.Conn, "dg-after-probe-fail")

	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnRoamPreemptsPortHopAndResetsBudget(t *testing.T) {
	t.Parallel()
	sock1Bound := make(chan struct{})
	// Socket #1 (port-hop #1) is blackholed (stalls 5s probe).
	// Socket #2 (roam) works.
	// Socket #3 (post-roam port-hop) works.
	pool := &exitSockPool{
		bhAt: map[int]bool{1: true},
		onBound: func(idx int, _ *trackingPacketConn) {
			if idx == 1 {
				close(sock1Bound)
			}
		},
	}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-roam-preempt-hop", pool, 5*time.Second)
	defer stopSrv()
	defer ec.Close()

	clk := &exitFakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	stats := &fakeExitStats{rtt: 400 * time.Millisecond, degrade: true}
	roamCh := make(chan link.NetChange, 2)
	migratedCh := make(chan time.Duration, 4)
	hoppedCh := make(chan time.Duration, 4)
	var failedCnt atomic.Int32

	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		EnablePortHop:   true,
		PortHopInterval: 5 * time.Millisecond,
		PortHopCooldown: 10 * time.Minute,
		PortHopMaxHops:  1,
		Timeout:         5 * time.Second,
		CloseOnRoamFail: true,
		OnMigrated: func(rtt time.Duration) {
			migratedCh <- rtt
		},
		OnPortHopped: func(probeRTT, _ time.Duration) {
			stats.setDegraded(false, probeRTT)
			hoppedCh <- probeRTT
		},
		OnFailed: func(error) {
			failedCnt.Add(1)
		},
		statsFn: stats.stats,
		nowFn:   clk.Now,
	})

	// Wait for port-hop #1 to bind blackholed socket #1 and stall.
	select {
	case <-sock1Bound:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stalled port-hop socket #1")
	}

	// Roam arrives and must preempt stalled port-hop #1 immediately (well before 5s).
	start := time.Now()
	roamCh <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "wifi->5g"}
	select {
	case rtt := <-migratedCh:
		if rtt <= 0 {
			t.Fatalf("roam OnMigrated rtt = %v, want > 0", rtt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("roam did not preempt stalled 5s port-hop in time")
	}
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Fatalf("roam preemption took %v, want << 5s", elapsed)
	}
	if failedCnt.Load() != 0 {
		t.Fatalf("OnFailed called %d times, want 0", failedCnt.Load())
	}

	// Because the preempted port-hop did NOT burn the budget (PortHopMaxHops=1)
	// and the successful roam reset budget + cooldown, sustained degradation now
	// triggers a fresh port-hop on socket #3 without advancing the 10-minute clock.
	select {
	case hopRTT := <-hoppedCh:
		if hopRTT <= 0 {
			t.Fatalf("post-roam OnPortHopped rtt = %v, want > 0", hopRTT)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for post-roam port-hop (budget/cooldown was not preserved/reset)")
	}
	select {
	case migRTT := <-migratedCh:
		if migRTT <= 0 {
			t.Fatalf("post-roam port-hop OnMigrated rtt = %v, want > 0", migRTT)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnMigrated from post-roam port-hop")
	}

	if pool.count() != 4 {
		t.Fatalf("sockets bound = %d, want 4 (init #0, preempted #1, roam #2, hop #3)", pool.count())
	}
	assertQUICStreamEcho(t, ec.Conn, "alive-after-roam-and-hop")
	assertQUICDatagramEcho(t, ec.Conn, "dg-after-roam-and-hop")

	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnConcurrentCloseAndPortHopLifecycle(t *testing.T) {
	t.Parallel()
	sock1Bound := make(chan struct{})
	pool := &exitSockPool{
		bhAt: map[int]bool{1: true},
		onBound: func(idx int, _ *trackingPacketConn) {
			if idx == 1 {
				close(sock1Bound)
			}
		},
	}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-close-hop-race-1", pool, 5*time.Second)
	defer stopSrv()

	stats := &fakeExitStats{rtt: 400 * time.Millisecond, degrade: true}
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		EnablePortHop:   true,
		PortHopInterval: 5 * time.Millisecond,
		Timeout:         5 * time.Second,
		statsFn:         stats.stats,
	})

	// Wait until port-hop probe is actively in-flight on socket #1, then Close().
	select {
	case <-sock1Bound:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for port-hop socket #1")
	}

	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnPortHopExhaustedClosesOnFinalHopFail(t *testing.T) {
	t.Parallel()
	// Both hop #1 and hop #2 are gate-rejected; with PortHopMaxHops=2 and
	// CloseOnPortHopExhausted=true, hop #1 keeps the conn alive and hop #2
	// fires OnPortHopExhausted and closes the ExitConn.
	pool := &exitSockPool{}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-exhaust-fail-12", pool, 2*time.Second)
	defer stopSrv()
	defer ec.Close()

	clk := &exitFakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	stats := &fakeExitStats{rtt: 400 * time.Millisecond, degrade: true}
	gateCh := make(chan struct{}, 4)
	type exhaustedEvent struct {
		rtt      time.Duration
		lossRate float64
	}
	exhaustedCh := make(chan exhaustedEvent, 2)

	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		EnablePortHop:           true,
		PortHopInterval:         5 * time.Millisecond,
		PortHopCooldown:         60 * time.Second,
		PortHopMaxHops:          2,
		CloseOnPortHopExhausted: true,
		OnPortHopExhausted: func(curRTT time.Duration, lossRate float64) {
			exhaustedCh <- exhaustedEvent{rtt: curRTT, lossRate: lossRate}
		},
		statsFn: stats.stats,
		nowFn:   clk.Now,
		portHopGateFn: func(curRTT, probeRTT time.Duration, lossRate float64) bool {
			gateCh <- struct{}{}
			return false
		},
	})

	// Hop #1 rejected: connection must stay open and not exhaust yet.
	select {
	case <-gateCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for hop #1 gate evaluation")
	}
	ticksAfterHop1 := stats.ticks.Load()
	eventually(t, 2*time.Second, "post-hop1 ticks", func() bool {
		return stats.ticks.Load() >= ticksAfterHop1+3
	})
	if ec.Conn.Context().Err() != nil {
		t.Fatalf("ExitConn closed prematurely after hop #1: %v", ec.Conn.Context().Err())
	}
	select {
	case ev := <-exhaustedCh:
		t.Fatalf("OnPortHopExhausted fired prematurely after hop #1: %+v", ev)
	default:
	}

	// Advance past cooldown -> hop #2 rejected -> exhausted + closed.
	clk.Advance(61 * time.Second)
	select {
	case <-gateCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for hop #2 gate evaluation")
	}
	select {
	case ev := <-exhaustedCh:
		if ev.rtt != 400*time.Millisecond || ev.lossRate < 0.49 {
			t.Fatalf("OnPortHopExhausted = %+v, want rtt=400ms lossRate>=0.50", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnPortHopExhausted after final hop failure")
	}
	select {
	case <-ec.Conn.Context().Done():
	case <-time.After(3 * time.Second):
		t.Fatal("ExitConn was not closed after final port-hop failure")
	}
	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnPortHopExhaustedClosesOnRecurringDegradeAfterMaxHops(t *testing.T) {
	t.Parallel()
	pool := &exitSockPool{}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-exhaust-recur-1", pool, 2*time.Second)
	defer stopSrv()
	defer ec.Close()

	clk := &exitFakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	stats := &fakeExitStats{rtt: 380 * time.Millisecond, degrade: true}
	hoppedCh := make(chan struct{}, 2)
	exhaustedCh := make(chan time.Duration, 2)

	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		EnablePortHop:           true,
		PortHopInterval:         5 * time.Millisecond,
		PortHopCooldown:         60 * time.Second,
		PortHopMaxHops:          1,
		CloseOnPortHopExhausted: true,
		OnPortHopped: func(probeRTT, _ time.Duration) {
			hoppedCh <- struct{}{}
		},
		OnPortHopExhausted: func(curRTT time.Duration, _ float64) {
			exhaustedCh <- curRTT
		},
		statsFn: stats.stats,
		nowFn:   clk.Now,
	})

	// Hop #1 succeeds (consuming PortHopMaxHops=1).
	select {
	case <-hoppedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for hop #1 to succeed")
	}

	// While inside cooldown, recurring degradation must NOT prematurely close.
	ticksAfterHop := stats.ticks.Load()
	eventually(t, 2*time.Second, "cooldown ticks after successful hop", func() bool {
		return stats.ticks.Load() >= ticksAfterHop+5
	})
	if ec.Conn.Context().Err() != nil {
		t.Fatalf("ExitConn closed during port-hop cooldown: %v", ec.Conn.Context().Err())
	}
	select {
	case rtt := <-exhaustedCh:
		t.Fatalf("OnPortHopExhausted fired during cooldown (rtt=%v)", rtt)
	default:
	}

	// Advance past cooldown -> confirmed degradation exhausts and closes.
	clk.Advance(61 * time.Second)
	select {
	case rtt := <-exhaustedCh:
		if rtt != 380*time.Millisecond {
			t.Fatalf("OnPortHopExhausted rtt = %v, want 380ms", rtt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnPortHopExhausted after cooldown")
	}
	select {
	case <-ec.Conn.Context().Done():
	case <-time.After(3 * time.Second):
		t.Fatal("ExitConn was not closed on recurring degradation after PortHopMaxHops")
	}
	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnPortHopExhaustedClosesWhenRetiredCapReached(t *testing.T) {
	t.Parallel()
	pool := &exitSockPool{}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-exhaust-cap-123", pool, 2*time.Second)
	defer stopSrv()
	defer ec.Close()

	// Fill retired bundles to maxRetiredUDP so no new hop socket can be bound.
	ec.trMu.Lock()
	for len(ec.bundles) < maxRetiredUDP {
		ec.bundles = append(ec.bundles, &udpBundle{})
	}
	ec.trMu.Unlock()

	stats := &fakeExitStats{rtt: 420 * time.Millisecond, degrade: true}
	exhaustedCh := make(chan float64, 2)

	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		EnablePortHop:           true,
		PortHopInterval:         5 * time.Millisecond,
		PortHopMaxHops:          5,
		CloseOnPortHopExhausted: true,
		OnPortHopExhausted: func(_ time.Duration, lossRate float64) {
			exhaustedCh <- lossRate
		},
		statsFn: stats.stats,
	})

	select {
	case lossRate := <-exhaustedCh:
		if lossRate < 0.49 {
			t.Fatalf("OnPortHopExhausted lossRate = %.2f, want >= 0.50", lossRate)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnPortHopExhausted when retiredCount >= maxRetiredUDP")
	}
	select {
	case <-ec.Conn.Context().Done():
	case <-time.After(3 * time.Second):
		t.Fatal("ExitConn was not closed when retiredCount >= maxRetiredUDP")
	}
	if pool.count() != 1 {
		t.Fatalf("sockets bound = %d, want 1 (no hop socket bound at retired cap)", pool.count())
	}
	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnPortHopExhaustedCallbackWithoutClose(t *testing.T) {
	t.Parallel()
	pool := &exitSockPool{}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-exhaust-noclose", pool, 2*time.Second)
	defer stopSrv()
	defer ec.Close()

	stats := &fakeExitStats{rtt: 400 * time.Millisecond, degrade: true}
	exhaustedCh := make(chan struct{}, 4)

	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		EnablePortHop:           true,
		PortHopInterval:         5 * time.Millisecond,
		PortHopCooldown:         time.Hour,
		PortHopMaxHops:          1,
		CloseOnPortHopExhausted: false,
		OnPortHopExhausted: func(time.Duration, float64) {
			exhaustedCh <- struct{}{}
		},
		statsFn: stats.stats,
		portHopGateFn: func(time.Duration, time.Duration, float64) bool {
			return false
		},
	})

	select {
	case <-exhaustedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnPortHopExhausted")
	}
	if ec.Conn.Context().Err() != nil {
		t.Fatalf("ExitConn closed despite CloseOnPortHopExhausted=false: %v", ec.Conn.Context().Err())
	}
	assertQUICStreamEcho(t, ec.Conn, "still-open-when-close-disabled")

	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnPortHopSilentBlackholeExhaustsWithoutCooldown(t *testing.T) {
	t.Parallel()
	// Under a confirmed 100% silent blackhole (PacketsSent rising,
	// PacketsReceived flat) where a fresh source-port probe fails with a
	// transport/timeout error, StartAutoMigrate must exhaust immediately on
	// hop #1 instead of stalling behind the 60s PortHopCooldown.
	pool := &exitSockPool{}
	ec, stopSrv := dialTrackedExitDirect(t, "exit-silent-blackhole-exhaust", pool, 150*time.Millisecond)
	defer stopSrv()
	defer ec.Close()

	// Make every new port-hop socket return an error so the probe fails cleanly.
	ec.newSocket = func() (net.PacketConn, error) {
		return nil, errors.New("simulated blackhole socket fail")
	}

	var sent atomic.Uint64
	sent.Store(100)
	exhaustedCh := make(chan float64, 2)

	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		EnablePortHop:           true,
		PortHopInterval:         5 * time.Millisecond,
		PortHopCooldown:         60 * time.Second,
		PortHopMaxHops:          2,
		CloseOnPortHopExhausted: true,
		OnPortHopExhausted: func(_ time.Duration, lossRate float64) {
			exhaustedCh <- lossRate
		},
		statsFn: func() quic.ConnectionStats {
			s := sent.Add(25)
			return quic.ConnectionStats{
				SmoothedRTT:     20 * time.Millisecond,
				LatestRTT:       20 * time.Millisecond,
				MinRTT:          20 * time.Millisecond,
				PacketsSent:     s,
				PacketsReceived: 100, // flat -> silent blackhole
			}
		},
	})

	select {
	case loss := <-exhaustedCh:
		if loss < 1.0 {
			t.Fatalf("OnPortHopExhausted lossRate = %.2f, want 1.0", loss)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for immediate silent-blackhole exhaustion")
	}
	select {
	case <-ec.Conn.Context().Done():
	case <-time.After(3 * time.Second):
		t.Fatal("ExitConn was not closed after silent-blackhole exhaustion")
	}
	if err := ec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pool.assertAllClosed(t)
}

func TestExitConnFailedPortHopDoesNotImpose60sCooldown(t *testing.T) {
	t.Parallel()

	t.Run("gate_rejected_hop_retries_in_short_cooldown_not_60s", func(t *testing.T) {
		t.Parallel()
		pool := &exitSockPool{}
		ec, stopSrv := dialTrackedExitDirect(t, "exit-short-fail-cd-12", pool, 2*time.Second)
		defer stopSrv()
		defer ec.Close()

		clk := &exitFakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		stats := &fakeExitStats{rtt: 400 * time.Millisecond, degrade: true}
		gateCh := make(chan struct{}, 4)
		exhaustedCh := make(chan struct{}, 2)

		ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
			EnablePortHop:           true,
			PortHopInterval:         5 * time.Millisecond,
			PortHopCooldown:         60 * time.Second,
			PortHopMaxHops:          2,
			CloseOnPortHopExhausted: true,
			OnPortHopExhausted:      func(time.Duration, float64) { exhaustedCh <- struct{}{} },
			statsFn:                 stats.stats,
			nowFn:                   clk.Now,
			portHopGateFn: func(time.Duration, time.Duration, float64) bool {
				gateCh <- struct{}{}
				return false
			},
		})

		// Hop #1 gate-rejected.
		select {
		case <-gateCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for hop #1")
		}
		// Wait until StartAutoMigrate finishes processing hop #1 outcome (ticks
		// resume once inFlight==false and portHopCooldownUntil is armed at t0).
		ticksAfterHop1 := stats.ticks.Load()
		eventually(t, 2*time.Second, "post-hop1 ticks", func() bool {
			return stats.ticks.Load() >= ticksAfterHop1+2
		})

		// Advance clock by only 4s (<< 60s PortHopCooldown): hop #2 MUST run and exhaust!
		clk.Advance(defaultPortHopFailCooldown + time.Second)
		select {
		case <-gateCh:
		case <-time.After(3 * time.Second):
			t.Fatal("hop #2 did not retry after short fail cooldown (stalled behind 60s cooldown)")
		}
		select {
		case <-exhaustedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("OnPortHopExhausted did not fire after hop #2 rejection")
		}
		select {
		case <-ec.Conn.Context().Done():
		case <-time.After(3 * time.Second):
			t.Fatal("ExitConn was not closed after exhaustion")
		}
	})

	t.Run("transport_error_hop_exhausts_immediately_without_cooldown", func(t *testing.T) {
		t.Parallel()
		pool := &exitSockPool{}
		ec, stopSrv := dialTrackedExitDirect(t, "exit-err-exhaust-1234", pool, 150*time.Millisecond)
		defer stopSrv()
		defer ec.Close()

		ec.newSocket = func() (net.PacketConn, error) {
			return nil, errors.New("simulated bind failure")
		}
		stats := &fakeExitStats{rtt: 400 * time.Millisecond, degrade: true}
		exhaustedCh := make(chan struct{}, 2)

		ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
			EnablePortHop:           true,
			PortHopInterval:         5 * time.Millisecond,
			PortHopCooldown:         60 * time.Second,
			PortHopMaxHops:          2,
			CloseOnPortHopExhausted: true,
			OnPortHopExhausted:      func(time.Duration, float64) { exhaustedCh <- struct{}{} },
			statsFn:                 stats.stats,
		})

		select {
		case <-exhaustedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("transport-error hop #1 did not exhaust immediately")
		}
		select {
		case <-ec.Conn.Context().Done():
		case <-time.After(3 * time.Second):
			t.Fatal("ExitConn was not closed on transport-error hop exhaustion")
		}
	})
}

func TestExitConnPeerRelayReactsImmediatelyToRoamCh(t *testing.T) {
	t.Parallel()
	const tok = "exit-pr-roam-tok"
	targetKey := testHostKey(t)
	relayPort, _ := startFakeExitGeneveRelay(t, targetKey, tok)

	rt := newNoRelayTransport()
	rt.RelayStreamFn = func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
		onOffer(link.RelayOffer{
			Name:          "amp-roam-1",
			VNI:           650,
			Token:         "bind-roam-1",
			TargetHostKey: authKeyLine(t, targetKey),
			PunchToken:    tok,
			Amp:           true,
			Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
		})
		return link.RelayResp{OK: true}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ec, err := DialExitQUIC(ctx, Config{
		Target:         "exit-pr-roam.tunn",
		StunPrimary:    "off",
		PeerRelayOnly:  true,
		RelayTransport: rt,
	})
	if err != nil {
		t.Fatalf("DialExitQUIC: %v", err)
	}
	defer ec.Close()
	if ec.PathKind != "peer-relay" {
		t.Fatalf("PathKind = %q, want peer-relay", ec.PathKind)
	}
	if ec.ClosedByRoam() {
		t.Fatal("ClosedByRoam() = true before roam")
	}

	roamCh := make(chan link.NetChange, 1)
	failedCh := make(chan error, 1)
	var portHopStatsCalled atomic.Int32
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		EnablePortHop:   true, // must be ignored on peer-relay
		PortHopInterval: 5 * time.Millisecond,
		CloseOnRoamFail: true,
		OnFailed:        func(err error) { failedCh <- err },
		statsFn: func() quic.ConnectionStats {
			portHopStatsCalled.Add(1)
			return quic.ConnectionStats{}
		},
	})

	roamCh <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "wifi->5g"}
	select {
	case err := <-failedCh:
		if err == nil {
			t.Fatal("OnFailed got nil error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peer-relay ExitConn did not trigger OnFailed on RoamCh")
	}
	select {
	case <-ec.Conn.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("peer-relay ExitConn did not close immediately on RoamCh")
	}
	if !ec.ClosedByRoam() {
		t.Fatal("ClosedByRoam() = false after roam close, want true")
	}
	if got := portHopStatsCalled.Load(); got != 0 {
		t.Fatalf("port-hop statsFn called %d times on peer-relay ExitConn, want 0", got)
	}
}
