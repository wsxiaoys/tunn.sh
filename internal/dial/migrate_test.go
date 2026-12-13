package dial

import (
	"context"
	"crypto/ed25519"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// trackingPacketConn wraps a net.PacketConn to record packet activity,
// optional blackholing (drops all outgoing packets and blocks reads until
// closed), and close notifications.
type trackingPacketConn struct {
	net.PacketConn
	blackhole atomic.Bool
	writes    atomic.Int64
	reads     atomic.Int64
	closed    chan struct{}
	closeOnce sync.Once
}

func newTrackingPacketConn(pc net.PacketConn, blackhole bool) *trackingPacketConn {
	t := &trackingPacketConn{
		PacketConn: pc,
		closed:     make(chan struct{}),
	}
	t.blackhole.Store(blackhole)
	return t
}

func (c *trackingPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(p)
		if err != nil {
			return 0, nil, err
		}
		if c.blackhole.Load() {
			continue
		}
		c.reads.Add(1)
		return n, addr, nil
	}
}

func (c *trackingPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.blackhole.Load() {
		return len(p), nil
	}
	n, err := c.PacketConn.WriteTo(p, addr)
	if err == nil {
		c.writes.Add(1)
	}
	return n, err
}

func (c *trackingPacketConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.PacketConn.Close()
}

func (c *trackingPacketConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// TestActiveMigrateDirectSuccess proves that a Probe signal while on a live
// direct QUIC path migrates the existing QUIC connection in 1-RTT onto a fresh
// UDP socket with zero dropped bytes and zero redials, and cleans up the old
// UDP socket once the connection closes.
func TestActiveMigrateDirectSuccess(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	var (
		mu        sync.Mutex
		nodeConns []net.Conn
		sockets   []*trackingPacketConn
		learns    atomic.Int32
	)
	node := startTestNode(t, key, "", func(c net.Conn) {
		mu.Lock()
		nodeConns = append(nodeConns, c)
		mu.Unlock()
		_ = mgr.Serve(c)
	})

	newSocket := func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		tc := newTrackingPacketConn(pc, false)
		mu.Lock()
		sockets = append(sockets, tc)
		mu.Unlock()
		return tc, nil
	}
	learnPeer := func(ctx context.Context) (peer, error) {
		learns.Add(1)
		return resumePeerSeam(key, node.port, true)(ctx)
	}

	probeCh := make(chan struct{})
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:             3 * time.Second,
			ActiveMigrateTimeout:  2 * time.Second,
			ActiveMigrateCooldown: -1,
			Probe:                 probeCh,
			newSocket:             newSocket,
			learnPeer:             learnPeer,
			startRelayFn:          func(context.Context, chan<- *winner) {},
		})
	}()

	if _, err := pw.Write([]byte("before-migrate\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("before-migrate\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", out.String())
	}

	// Trigger active migration on Probe.
	select {
	case probeCh <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending probe signal")
	}

	// Wait until socket #2 is bound and carries QUIC traffic.
	eventually(t, 4*time.Second, "second UDP socket bound and active", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(sockets) >= 2 && sockets[1].writes.Load() > 0 && sockets[1].reads.Load() > 0
	})

	mu.Lock()
	sock1 := sockets[0]
	sock2 := sockets[1]
	connCount := len(nodeConns)
	mu.Unlock()

	if sock1.LocalAddr().String() == sock2.LocalAddr().String() {
		t.Fatalf("migrated socket has identical address %s", sock1.LocalAddr())
	}
	// Old socket must NOT be closed yet while qconn is still alive.
	if sock1.isClosed() {
		t.Fatal("old UDP socket was closed while QUIC connection was still alive")
	}

	// Verify data continues flowing seamlessly on the migrated connection.
	if _, err := pw.Write([]byte("after-migrate\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("before-migrate\nafter-migrate\n"), 6*time.Second) {
		t.Fatalf("no post-migrate echo; got %q", out.String())
	}

	// Zero redials and zero extra server connections.
	if got := learns.Load(); got != 1 {
		t.Fatalf("learnPeer called %d times, want 1 (zero redials)", got)
	}
	if connCount != 1 {
		t.Fatalf("node accepted %d connections, want 1 (migrated in place)", connCount)
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1", n)
	}

	// Shut down session; both old (retired) and new UDP sockets must close.
	cancel()
	<-done
	eventually(t, 2*time.Second, "retired socket closed on teardown", sock1.isClosed)
	eventually(t, 2*time.Second, "active socket closed on teardown", sock2.isClosed)
}

// TestActiveMigrateProbeFailureKeepsHealthyConnAndFallsBack proves that if
// active migration's Probe times out on a blackholed new socket, the existing
// healthy QUIC connection is NOT destroyed, and rebindNeeded is set so a
// subsequent transport drop rebinds a fresh working socket and recovers.
func TestActiveMigrateProbeFailureKeepsHealthyConnAndFallsBack(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	var (
		mu        sync.Mutex
		nodeConns []net.Conn
		sockets   []*trackingPacketConn
		sockNum   atomic.Int32
		learns    atomic.Int32
	)
	node := startTestNode(t, key, "", func(c net.Conn) {
		mu.Lock()
		nodeConns = append(nodeConns, c)
		mu.Unlock()
		_ = mgr.Serve(c)
	})

	newSocket := func() (net.PacketConn, error) {
		n := sockNum.Add(1)
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		// Socket #2 (migration attempt) is a blackhole; sockets #1 and #3 work.
		tc := newTrackingPacketConn(pc, n == 2)
		mu.Lock()
		sockets = append(sockets, tc)
		mu.Unlock()
		return tc, nil
	}
	learnPeer := func(ctx context.Context) (peer, error) {
		learns.Add(1)
		return resumePeerSeam(key, node.port, true)(ctx)
	}

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	migrateDone := make(chan bool, 1)
	probeCh := make(chan struct{})
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:             3 * time.Second,
			ActiveMigrateTimeout:  150 * time.Millisecond,
			ActiveMigrateCooldown: -1,
			Probe:                 probeCh,
			newSocket:             newSocket,
			learnPeer:             learnPeer,
			startRelayFn:          func(context.Context, chan<- *winner) {},
			now:                   clock.Now,
			newTimer:              clock.NewTimer,
			onActiveMigrate:       func(ok bool) { migrateDone <- ok },
		})
	}()

	if _, err := pw.Write([]byte("one\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("one\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", out.String())
	}

	// Trigger active migration onto blackholed socket #2.
	probeCh <- struct{}{}
	eventually(t, 2*time.Second, "blackholed migration socket bound", func() bool {
		return sockNum.Load() >= 2
	})
	// Wait for tryActiveMigrateGate to arm ActiveMigrateTimeout (150ms),
	// verify it has not timed out 1ms before the boundary, then advance past
	// it so Probe times out and defers socket #2 retirement.
	clock.WaitForDuration(t, 150*time.Millisecond)
	clock.Advance(149 * time.Millisecond)
	select {
	case ok := <-migrateDone:
		t.Fatalf("active migrate finished before ActiveMigrateTimeout elapsed (ok=%v)", ok)
	default:
	}
	clock.Advance(1 * time.Millisecond)
	select {
	case ok := <-migrateDone:
		if ok {
			t.Fatal("active migrate unexpectedly succeeded on blackholed socket")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for active migrate probe timeout")
	}

	// Healthy qconn on socket #1 must STILL be alive (not destroyed by retiring
	// socket #2) with zero redials.
	if _, err := pw.Write([]byte("still-alive\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("one\nstill-alive\n"), 4*time.Second) {
		t.Fatalf("healthy connection broke after failed migration probe; got %q", out.String())
	}
	if got := learns.Load(); got != 1 {
		t.Fatalf("learnPeer called %d times, want 1 (healthy conn should survive probe timeout)", got)
	}

	// Now sever the live transport; because Probe failure set rebindNeeded,
	// redial must rebind socket #3 and recover the same resume session.
	mu.Lock()
	first := nodeConns[0]
	mu.Unlock()
	_ = first.Close()

	if _, err := pw.Write([]byte("recovered\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("one\nstill-alive\nrecovered\n"), 6*time.Second) {
		t.Fatalf("did not recover after severing old path; got %q", out.String())
	}
	if sockNum.Load() < 3 {
		t.Fatalf("expected rebind on redial (sockNum=%d, want >= 3)", sockNum.Load())
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1", n)
	}

	cancel()
	<-done
	mu.Lock()
	allSocks := append([]*trackingPacketConn(nil), sockets...)
	mu.Unlock()
	for i, s := range allSocks {
		eventually(t, 2*time.Second, "socket closed on shutdown", s.isClosed)
		_ = i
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
		ch <- &winner{kind: "relay", rw: pipeDuplexResume{c1}}
	}

	var migrated atomic.Int32
	probeCh := make(chan struct{})
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:    10 * time.Millisecond,
			UpgradeDelay: time.Hour,
			Probe:        probeCh,
			newSocket:    newSocket,
			learnPeer:    func(context.Context) (peer, error) { return peer{resume: true, cands: []proto.Candidate{}}, nil },
			startRelayFn: startRelay,
			onActiveMigrate: func(ok bool) {
				if ok {
					migrated.Add(1)
				}
			},
		})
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
		t.Fatalf("onActiveMigrate(true) called %d times on pathRelay, want 0 (active migration must be skipped)", got)
	}

	cancel()
	<-done
}

// TestTeardownUDPCleansUpRetiredTransports proves that teardownUDP /
// shutdownUDP closes all retired transports and clears r.retired without leaks.
func TestTeardownUDPCleansUpRetiredTransports(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)

	r := &runner{
		cfg: Config{
			Log: io.Discard,
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}

	// Establish a real QUIC connection so qconn.Context().Done() stays open.
	pub := key.Public().(ed25519.PublicKey)
	qconn, err := r.quicTransport().Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.port}, pinTLSDirect(pub, newToken(), 0), quicConfig())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer qconn.CloseWithError(0, "")

	rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	tc := newTrackingPacketConn(rawPC, false)
	r.retireUDP(qconn, nil, nil, nil, tc)

	r.udpMu.RLock()
	nRetired := len(r.retired)
	r.udpMu.RUnlock()
	if nRetired != 1 {
		t.Fatalf("retired count = %d, want 1", nRetired)
	}
	if tc.isClosed() {
		t.Fatal("retired socket closed prematurely while qconn is alive")
	}

	r.shutdownUDP()

	r.udpMu.RLock()
	nAfter := len(r.retired)
	r.udpMu.RUnlock()
	if nAfter != 0 {
		t.Fatalf("retired count after shutdownUDP = %d, want 0", nAfter)
	}
	if !tc.isClosed() {
		t.Fatal("retired socket was not closed by shutdownUDP")
	}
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
	qconn, err := r.quicTransport().Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.port}, pinTLSDirect(pub, newToken(), 0), quicConfig())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer qconn.CloseWithError(0, "")

	r.setPathTier(pathDirect)
	r.setActiveDirect(&winner{kind: "direct", rw: &quicPipe{conn: qconn}})

	var seenRTT time.Duration
	gotRTT, ok := r.tryActiveMigrateGate(ctx, func(probeRTT time.Duration) bool {
		seenRTT = probeRTT
		return false
	})
	if ok {
		t.Fatal("tryActiveMigrateGate returned ok=true despite rejecting gate")
	}
	if seenRTT <= 0 {
		t.Fatalf("gate observed probeRTT = %s, want > 0", seenRTT)
	}
	if gotRTT != seenRTT {
		t.Fatalf("tryActiveMigrateGate returned probeRTT = %s, want %s", gotRTT, seenRTT)
	}
}

// TestActiveMigrateCooldown verifies that probeOnNetworkChange skips
// tryActiveMigrate (without setting rebindNeeded) when a direct link was just
// established or migrated within ActiveMigrateCooldown, resumes migrating once
// the cooldown elapses, and leaves tryActiveMigrateGate (used by tryPortHop)
// unaffected by the cooldown.
func TestActiveMigrateCooldown(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	node := startTestNode(t, key, "", func(c net.Conn) {
		_ = mgr.Serve(c)
	})

	var (
		mu      sync.Mutex
		sockets []*trackingPacketConn
	)
	newSocket := func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		tc := newTrackingPacketConn(pc, false)
		mu.Lock()
		sockets = append(sockets, tc)
		mu.Unlock()
		return tc, nil
	}
	sockCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(sockets)
	}

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	migrateDone := make(chan bool, 4)
	probeCh := make(chan struct{})
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:            3 * time.Second,
			ActiveMigrateTimeout: 2 * time.Second,
			Probe:                probeCh,
			now:                  clock.Now,
			newTimer:             clock.NewTimer,
			newSocket:            newSocket,
			learnPeer:            resumePeerSeam(key, node.port, true),
			startRelayFn:         func(context.Context, chan<- *winner) {},
			onActiveMigrate:      func(ok bool) { migrateDone <- ok },
		})
	}()

	if _, err := pw.Write([]byte("init\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", out.String())
	}

	// Send two Probe signals well within DefaultActiveMigrateCooldown (5s);
	// sending the second proves the first has already been handled.
	clock.Advance(1 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case probeCh <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending probe %d during cooldown", i+1)
		}
	}
	select {
	case ok := <-migrateDone:
		t.Fatalf("unexpected active migrate during initial cooldown (ok=%v)", ok)
	default:
	}
	if got := sockCount(); got != 1 {
		t.Fatalf("socket count = %d during cooldown, want 1", got)
	}

	// Advance past DefaultActiveMigrateCooldown; Probe must now migrate.
	clock.Advance(DefaultActiveMigrateCooldown)
	select {
	case probeCh <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending probe after cooldown")
	}
	select {
	case ok := <-migrateDone:
		if !ok {
			t.Fatal("active migrate after cooldown returned ok=false, want true")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for active migrate after cooldown")
	}
	if got := sockCount(); got != 2 {
		t.Fatalf("socket count = %d after post-cooldown migrate, want 2", got)
	}

	// Immediately after a successful migration, another Probe within cooldown
	// must again be suppressed.
	clock.Advance(1 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case probeCh <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending post-migrate probe %d during cooldown", i+1)
		}
	}
	select {
	case ok := <-migrateDone:
		t.Fatalf("unexpected second active migrate during post-migrate cooldown (ok=%v)", ok)
	default:
	}
	if got := sockCount(); got != 2 {
		t.Fatalf("socket count = %d during post-migrate cooldown, want 2", got)
	}

	// Data still flows cleanly.
	if _, err := pw.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\nafter\n"), 6*time.Second) {
		t.Fatalf("no echo after cooldown probes; got %q", out.String())
	}

	cancel()
	<-done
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
