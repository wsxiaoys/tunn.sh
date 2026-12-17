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

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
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
		NextProtos:             []string{proto.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPNExit},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			tok, _, ok := proto.ParseDirectSNI(hello.ServerName)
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
		RelayTransport:       &noRelayTransport{},
		newSocket:            pool.newSocket,
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				hostPub: pub,
				token:   tok,
				cands:   []proto.Candidate{{Type: "host", Host: addr.IP.String(), Port: addr.Port}},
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
	roamCh := make(chan netmon.Change, 2)
	migratedCh := make(chan time.Duration, 2)
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		CloseOnRoamFail: true,
		OnMigrated: func(probeRTT time.Duration) {
			migratedCh <- probeRTT
		},
	})

	roamCh <- netmon.Change{Reason: netmon.ReasonIface, Fingerprint: "wifi->5g"}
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

	roamCh := make(chan netmon.Change, 1)
	var called atomic.Bool
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		CloseOnRoamFail: true,
		OnMigrated:      func(time.Duration) { called.Store(true) },
		OnFailed:        func(error) { called.Store(true) },
	})
	roamCh <- netmon.Change{Reason: netmon.ReasonIface}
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

	roamCh := make(chan netmon.Change, 1)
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

	roamCh <- netmon.Change{Reason: netmon.ReasonIface, Fingerprint: "lan->cell"}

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

	roamCh := make(chan netmon.Change, 1)
	failedCh := make(chan error, 1)
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		CloseOnRoamFail: true,
		Timeout:         150 * time.Millisecond,
		OnFailed: func(err error) {
			failedCh <- err
		},
	})

	roamCh <- netmon.Change{Reason: netmon.ReasonIface, Fingerprint: "roam-blackhole"}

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

	roamCh := make(chan netmon.Change, 4)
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
	roamCh <- netmon.Change{Reason: netmon.ReasonIface, Fingerprint: "roam-1-stalled"}
	select {
	case <-sock1Bound:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stalled probe socket #1")
	}

	// Roam #2 arrives immediately and must preempt probe #1 and succeed well
	// before the 5s timeout on socket #2.
	start := time.Now()
	roamCh <- netmon.Change{Reason: netmon.ReasonIface, Fingerprint: "roam-2-good"}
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

	roamCh := make(chan netmon.Change, 4)
	ec.StartAutoMigrate(context.Background(), ExitMigrateConfig{
		RoamCh:          roamCh,
		CloseOnRoamFail: false,
		Timeout:         2 * time.Second,
		localAddrsFn:    func() []netiface.Addr { return nil },
	})
	// Calling StartAutoMigrate a second time must be a clean no-op and must not
	// overwrite timeout or spawn a second goroutine.
	roamCh2 := make(chan netmon.Change, 1)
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
		roamCh <- netmon.Change{Reason: netmon.ReasonIface, Fingerprint: "race-roam"}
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
