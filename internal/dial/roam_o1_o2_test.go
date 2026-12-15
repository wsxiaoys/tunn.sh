package dial

import (
	"context"
	"crypto/ed25519"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

type dummyAddr string

func (d dummyAddr) Network() string { return "udp" }
func (d dummyAddr) String() string  { return string(d) }

func makeLocalAddr(cidr string) netiface.Addr {
	p := netip.MustParsePrefix(cidr)
	return netiface.Addr{
		IP:     p.Addr(),
		Prefix: p.Masked(),
		Iface:  "eth0",
	}
}

// TestRemoteAddrReachableForMigrate covers the pure pre-flight reachability
// filter across RFC1918, ULA, IPv4/IPv6 link-local, loopback, public IPs,
// 4-in-6 mapped addresses, and nil/invalid inputs.
func TestRemoteAddrReachableForMigrate(t *testing.T) {
	t.Parallel()

	lan192 := []netiface.Addr{makeLocalAddr("192.168.1.10/24")}
	lan10 := []netiface.Addr{makeLocalAddr("10.0.0.5/24")}
	ulaA := []netiface.Addr{makeLocalAddr("fd12:3456:789a::1/64")}
	ulaB := []netiface.Addr{makeLocalAddr("fd99:1111:2222::1/64")}
	llV4 := []netiface.Addr{makeLocalAddr("169.254.1.1/16")}
	llV6 := []netiface.Addr{makeLocalAddr("fe80::1/64")}

	cases := []struct {
		name   string
		remote net.Addr
		local  []netiface.Addr
		want   bool
	}{
		// nil / invalid
		{"nil remote", nil, nil, true},
		{"invalid addr string", dummyAddr("not-an-addr"), lan10, true},

		// RFC1918
		{"rfc1918 same subnet", &net.UDPAddr{IP: net.ParseIP("192.168.1.50"), Port: 443}, lan192, true},
		{"rfc1918 different subnet", &net.UDPAddr{IP: net.ParseIP("192.168.1.50"), Port: 443}, lan10, false},
		{"rfc1918 empty local", &net.UDPAddr{IP: net.ParseIP("10.1.2.3"), Port: 443}, nil, false},
		{"rfc1918 fallback string parse", dummyAddr("192.168.1.99:443"), lan192, true},
		{"rfc1918 fallback string mismatch", dummyAddr("192.168.1.99:443"), lan10, false},

		// IPv6 ULA
		{"ula same subnet", &net.UDPAddr{IP: net.ParseIP("fd12:3456:789a::5"), Port: 443}, ulaA, true},
		{"ula different subnet", &net.UDPAddr{IP: net.ParseIP("fd12:3456:789a::5"), Port: 443}, ulaB, false},
		{"ula empty local", &net.UDPAddr{IP: net.ParseIP("fd12:3456:789a::5"), Port: 443}, nil, false},

		// IPv4 / IPv6 link-local
		{"ipv4 link-local same subnet", &net.UDPAddr{IP: net.ParseIP("169.254.2.3"), Port: 443}, llV4, true},
		{"ipv4 link-local no match", &net.UDPAddr{IP: net.ParseIP("169.254.2.3"), Port: 443}, lan192, false},
		{"ipv6 link-local same subnet", &net.UDPAddr{IP: net.ParseIP("fe80::2"), Port: 443}, llV6, true},
		{"ipv6 link-local with zone same subnet", dummyAddr("[fe80::2%eth0]:443"), llV6, true},
		{"ipv6 link-local no match", &net.UDPAddr{IP: net.ParseIP("fe80::2"), Port: 443}, ulaA, false},

		// Loopback
		{"ipv4 loopback empty local", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}, nil, true},
		{"ipv6 loopback empty local", &net.UDPAddr{IP: net.IPv6loopback, Port: 443}, nil, true},

		// Public IPv4 / IPv6 / TEST-NET
		{"public ipv4 empty local", &net.UDPAddr{IP: net.ParseIP("8.8.8.8"), Port: 443}, nil, true},
		{"testnet ipv4 empty local", &net.UDPAddr{IP: net.ParseIP("198.51.100.10"), Port: 443}, nil, true},
		{"public ipv6 empty local", &net.UDPAddr{IP: net.ParseIP("2606:4700:4700::1111"), Port: 443}, nil, true},
		{"doc ipv6 empty local", &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 443}, nil, true},

		// 4-in-6 mapped
		{"4in6 rfc1918 same subnet", &net.UDPAddr{IP: net.ParseIP("::ffff:192.168.1.50"), Port: 443}, lan192, true},
		{"4in6 rfc1918 different subnet", &net.UDPAddr{IP: net.ParseIP("::ffff:192.168.1.50"), Port: 443}, lan10, false},
		{"4in6 loopback", &net.UDPAddr{IP: net.ParseIP("::ffff:127.0.0.1"), Port: 443}, nil, true},
		{"4in6 public", &net.UDPAddr{IP: net.ParseIP("::ffff:8.8.8.8"), Port: 443}, nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := remoteAddrReachableForMigrate(tc.remote, tc.local); got != tc.want {
				t.Fatalf("remoteAddrReachableForMigrate(%v, %v) = %v, want %v", tc.remote, tc.local, got, tc.want)
			}
		})
	}
}

// TestPreflightSkipUnreachableLANMigrate verifies that when the active direct
// QUIC connection's remote address is a private LAN IP outside the new
// network's local subnets, handleRoamEvent skips AddPath completely (0 extra
// sockets bound), sets rebindNeeded, and immediately triggers ProbeNow().
func TestPreflightSkipUnreachableLANMigrate(t *testing.T) {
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

	var fp atomic.Value
	fp.Store("wifi-lan")
	subscribed := make(chan struct{})
	var subOnce sync.Once
	roamHandled := make(chan struct{}, 4)
	migrateCalled := atomic.Int32{}
	hedgeStarted := make(chan struct{}, 4)
	netChanges := make(chan netmon.Change)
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
			ActiveMigrateTimeout: 5 * time.Second,
			Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
				subOnce.Do(func() { close(subscribed) })
				return netChanges, func() {}
			},
			snapshotFn:         func() string { return fp.Load().(string) },
			localAddrsFn:       func() []netiface.Addr { return []netiface.Addr{makeLocalAddr("10.0.0.5/24")} },
			directRemoteAddrFn: func() net.Addr { return &net.UDPAddr{IP: net.ParseIP("192.168.1.50"), Port: 443} },
			newSocket:          newSocket,
			learnPeer:          resumePeerSeam(key, node.port, true),
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				select {
				case hedgeStarted <- struct{}{}:
				default:
				}
				c, s := net.Pipe()
				go func() { _ = mgr.Serve(s) }()
				ch <- &winner{kind: "relay", rw: relayDuplex{c}}
			},
			onActiveMigrate: func(bool) { migrateCalled.Add(1) },
			onRoamHandled:   func() { roamHandled <- struct{}{} },
		})
	}()

	if _, err := pw.Write([]byte("init\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", out.String())
	}
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}

	// Blackhole the initial direct socket so ProbeNow's PING gets no PONG and
	// triggers hedged relay recovery immediately.
	mu.Lock()
	if len(sockets) != 1 {
		mu.Unlock()
		t.Fatalf("initial sockCount = %d, want 1", len(sockets))
	}
	sockets[0].blackhole.Store(true)
	mu.Unlock()

	start := time.Now()
	fp.Store("cell-10")
	netChanges <- netmon.Change{Reason: netmon.ReasonIface, Fingerprint: "cell-10"}

	select {
	case <-roamHandled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for roamHandled")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("handleRoamEvent took %s, expected immediate pre-flight skip", elapsed)
	}
	if got := migrateCalled.Load(); got != 0 {
		t.Fatalf("onActiveMigrate called %d times, want 0 (pre-flight skip)", got)
	}
	if got := sockCount(); got != 1 {
		t.Fatalf("sockCount = %d after pre-flight skip, want 1 (0 extra sockets bound)", got)
	}

	// ProbeNow must have started immediately and recovered via hedged relay
	// well before the 5s ActiveMigrateTimeout.
	select {
	case <-hedgeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("ProbeNow did not trigger hedged relay immediately after pre-flight skip")
	}
	if _, err := pw.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\nafter\n"), 2*time.Second) {
		t.Fatalf("session did not recover via hedged relay; got %q", out.String())
	}

	cancel()
	<-done
}

// TestNonBlockingPreemptibleActiveMigrate verifies that epoch 1's active
// migrate on a blackholed socket with a long ActiveMigrateTimeout does not
// block probeOnNetworkChange, is immediately cancelled when epoch 2 arrives on
// a healthy socket, frees raceMu for epoch 2 to migrate in 1-RTT, and does not
// poison epoch 2's cooldown or rebindNeeded state.
func TestNonBlockingPreemptibleActiveMigrate(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	node := startTestNode(t, key, "tok-preempt", func(c net.Conn) {
		_ = mgr.Serve(c)
	})
	cl, _ := loopbackResumeClient(t)

	var (
		mu      sync.Mutex
		sockets []*trackingPacketConn
		nextBH  atomic.Bool
	)
	newSocket := func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		tc := newTrackingPacketConn(pc, nextBH.Load())
		mu.Lock()
		sockets = append(sockets, tc)
		mu.Unlock()
		return tc, nil
	}

	migrateResults := make(chan bool, 4)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		ActiveMigrateTimeout: 5 * time.Second,
		newSocket:            newSocket,
		onActiveMigrate:      func(ok bool) { migrateResults <- ok },
	}, tr)
	r.udpTransport.newSocket = newSocket

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()
	defer r.cancelActiveMigrate()

	dctx, dcancel := context.WithTimeout(ctx, 3*time.Second)
	defer dcancel()
	qconn, err := r.dialQUIC(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-preempt", 0), quicConfig(), false)
	if err != nil {
		t.Fatalf("dialQUIC: %v", err)
	}
	defer qconn.CloseWithError(0, "done")
	<-qconn.HandshakeComplete()
	qp := &quicPipe{conn: qconn}
	r.setPathTier(pathDirect)
	r.setActiveDirect(&winner{kind: "direct", rw: qp, rtt: 10 * time.Millisecond})
	r.pathCtrl.initFP("wifi-1")

	t0 := time.Now()

	// Epoch 1: bind a blackholed socket so path.Probe stalls for 5s unless preempted.
	nextBH.Store(true)
	start1 := time.Now()
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   netmon.ReasonIface,
		fp:     "dead-net",
		at:     t0,
	})
	if elapsed := time.Since(start1); elapsed > 500*time.Millisecond {
		t.Fatalf("epoch 1 handleRoamEvent blocked for %s (want non-blocking)", elapsed)
	}

	// Epoch 2 arrives shortly after on a healthy socket: must preempt epoch 1
	// immediately, release raceMu, and migrate in 1-RTT.
	nextBH.Store(false)
	start2 := time.Now()
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   netmon.ReasonIface,
		fp:     "good-net",
		at:     t0.Add(50 * time.Millisecond),
	})
	if elapsed := time.Since(start2); elapsed > 1*time.Second {
		t.Fatalf("epoch 2 handleRoamEvent took %s (preemption stalled)", elapsed)
	}

	// Collect both migrate results: epoch 1 (false, preempted) and epoch 2 (true).
	var gotFalse, gotTrue bool
	deadline := time.After(2 * time.Second)
	for !(gotFalse && gotTrue) {
		select {
		case ok := <-migrateResults:
			if ok {
				gotTrue = true
			} else {
				gotFalse = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for migrate results (gotFalse=%v, gotTrue=%v)", gotFalse, gotTrue)
		}
	}

	if r.rebindNeeded.Load() {
		t.Fatal("rebindNeeded = true after epoch 2 succeeded; epoch 1 poisoned epoch 2")
	}
	r.pathCtrl.mu.Lock()
	failStreak := r.pathCtrl.migrateCooldown.failStreak
	lastOutcome := r.pathCtrl.migrateCooldown.lastOutcome
	r.pathCtrl.mu.Unlock()
	if failStreak != 0 || lastOutcome != outcomeSuccess {
		t.Fatalf("migrateCooldown after epoch 2 = {failStreak:%d, lastOutcome:%v}, want {0, outcomeSuccess}", failStreak, lastOutcome)
	}
}

// TestNonBlockingProbeNowOnUDPBlackhole verifies that with a long
// ActiveMigrateTimeout (3s), a roam onto a UDP blackhole calls ProbeNow()
// immediately without waiting 3s, recovering via hedged relay well before
// ActiveMigrateTimeout.
func TestNonBlockingProbeNowOnUDPBlackhole(t *testing.T) {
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
		nextBH  atomic.Bool
	)
	newSocket := func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		tc := newTrackingPacketConn(pc, nextBH.Load())
		mu.Lock()
		sockets = append(sockets, tc)
		mu.Unlock()
		return tc, nil
	}

	var fp atomic.Value
	fp.Store("wifi-1")
	subscribed := make(chan struct{})
	var subOnce sync.Once
	roamHandled := make(chan struct{}, 4)
	netChanges := make(chan netmon.Change)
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
			ActiveMigrateTimeout: 3 * time.Second,
			Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
				subOnce.Do(func() { close(subscribed) })
				return netChanges, func() {}
			},
			snapshotFn: func() string { return fp.Load().(string) },
			newSocket:  newSocket,
			learnPeer:  resumePeerSeam(key, node.port, true),
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				c, s := net.Pipe()
				go func() { _ = mgr.Serve(s) }()
				ch <- &winner{kind: "relay", rw: relayDuplex{c}}
			},
			onRoamHandled: func() { roamHandled <- struct{}{} },
		})
	}()

	if _, err := pw.Write([]byte("init\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", out.String())
	}
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subscribe")
	}

	// Blackhole both the existing socket and the upcoming migration socket.
	mu.Lock()
	sockets[0].blackhole.Store(true)
	mu.Unlock()
	nextBH.Store(true)

	start := time.Now()
	fp.Store("udp-blackhole")
	netChanges <- netmon.Change{Reason: netmon.ReasonIface, Fingerprint: "udp-blackhole"}

	select {
	case <-roamHandled:
	case <-time.After(1 * time.Second):
		t.Fatal("handleRoamEvent blocked on ActiveMigrateTimeout")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("handleRoamEvent took %s, expected non-blocking", elapsed)
	}

	// Session must recover via hedged relay well before the 3s ActiveMigrateTimeout.
	if _, err := pw.Write([]byte("hedged\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\nhedged\n"), 2*time.Second) {
		t.Fatalf("session did not recover via hedged relay before 3s ActiveMigrateTimeout; got %q", out.String())
	}
	if elapsed := time.Since(start); elapsed >= 2500*time.Millisecond {
		t.Fatalf("hedged recovery took %s, expected well under 3s ActiveMigrateTimeout", elapsed)
	}

	cancel()
	<-done
}

// TestCancelStaleRedialOnNewRoamEpoch verifies O2: when redialWithReason is
// stuck on a dead network (either in learn(dctx) or in raceRedial(dctx, p)),
// an offline transition (ev.fp == "") does NOT cancel it, whereas a new
// non-empty roamEpoch immediately cancels dctx so resume.Client.Run wakes
// without waiting for backoff and succeeds on the new network with a fresh UDP
// socket.
func TestCancelStaleRedialOnNewRoamEpoch(t *testing.T) {
	t.Parallel()

	for _, stuckIn := range []string{"learn", "raceRedial"} {
		t.Run(stuckIn, func(t *testing.T) {
			t.Parallel()
			key := testHostKey(t)
			mgr := resume.NewManager(resume.ServerDefaults())
			defer mgr.Close()
			echoAndOwn(mgr, "")

			var (
				nodeMu    sync.Mutex
				nodeConns []net.Conn
			)
			node := startTestNode(t, key, "", func(c net.Conn) {
				nodeMu.Lock()
				nodeConns = append(nodeConns, c)
				nodeMu.Unlock()
				_ = mgr.Serve(c)
			})

			var sockCount atomic.Int32
			newSocket := func() (net.PacketConn, error) {
				sockCount.Add(1)
				return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			}

			var (
				fp           atomic.Value
				learnCalls   atomic.Int32
				stuckCancel  atomic.Bool
				enteredStuck = make(chan struct{}, 2)
				allowGood    atomic.Bool
			)
			fp.Store("wifi-1")

			subscribed := make(chan struct{})
			var subOnce sync.Once
			roamHandled := make(chan struct{}, 8)
			netChanges := make(chan netmon.Change)

			baseLearn := resumePeerSeam(key, node.port, true)
			learnPeer := func(ctx context.Context) (peer, error) {
				n := learnCalls.Add(1)
				if n == 1 || allowGood.Load() {
					return baseLearn(ctx)
				}
				if stuckIn == "learn" {
					select {
					case enteredStuck <- struct{}{}:
					default:
					}
					<-ctx.Done()
					stuckCancel.Store(true)
					return peer{}, ctx.Err()
				}
				// stuckIn == "raceRedial": return an unreachable candidate so
				// raceRedial enters startRelayFn and blocks there until dctx is cancelled.
				return peer{
					cands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: 1}},
					hostPub: key.Public().(ed25519.PublicKey),
					resume:  true,
				}, nil
			}

			startRelayFn := func(ctx context.Context, ch chan<- *winner) {
				if stuckIn == "raceRedial" && !allowGood.Load() {
					select {
					case enteredStuck <- struct{}{}:
					default:
					}
					<-ctx.Done()
					stuckCancel.Store(true)
					return
				}
				// Keep relay idle on initial connect and good redial so direct wins.
			}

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
					HeadStart: 50 * time.Millisecond,
					Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
						subOnce.Do(func() { close(subscribed) })
						return netChanges, func() {}
					},
					snapshotFn:    func() string { return fp.Load().(string) },
					newSocket:     newSocket,
					learnPeer:     learnPeer,
					startRelayFn:  startRelayFn,
					onRoamHandled: func() { roamHandled <- struct{}{} },
				})
			}()

			if _, err := pw.Write([]byte("init\n")); err != nil {
				t.Fatal(err)
			}
			if !out.waitFor(len("init\n"), 6*time.Second) {
				t.Fatalf("no initial echo; got %q", out.String())
			}
			select {
			case <-subscribed:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for subscribe")
			}

			// Drop the live direct connection so resume.Client enters redialWithReason
			// and blocks on the dead network.
			nodeMu.Lock()
			for _, c := range nodeConns {
				_ = c.Close()
			}
			nodeMu.Unlock()

			select {
			case <-enteredStuck:
			case <-time.After(4 * time.Second):
				t.Fatalf("timed out waiting for redialWithReason to enter stuck %s", stuckIn)
			}

			socksBeforeRoam := sockCount.Load()

			// Offline transition (fp == "") must NOT cancel the in-flight redial.
			fp.Store("")
			netChanges <- netmon.Change{Reason: netmon.ReasonIface, Fingerprint: ""}
			select {
			case <-roamHandled:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for offline roamHandled")
			}
			time.Sleep(100 * time.Millisecond)
			if stuckCancel.Load() {
				t.Fatalf("offline transition (fp == \"\") unexpectedly cancelled redial in %s", stuckIn)
			}

			// New non-empty roamEpoch must immediately cancel the stale redial,
			// wake resume.Client without backoff, rebind a fresh UDP socket, and recover.
			allowGood.Store(true)
			startRecover := time.Now()
			fp.Store("cell-1")
			netChanges <- netmon.Change{Reason: netmon.ReasonIface, Fingerprint: "cell-1"}
			select {
			case <-roamHandled:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for online roamHandled")
			}

			if _, err := pw.Write([]byte("recovered\n")); err != nil {
				t.Fatal(err)
			}
			if !out.waitFor(len("init\nrecovered\n"), 4*time.Second) {
				t.Fatalf("session did not recover after new roamEpoch; got %q", out.String())
			}
			if !stuckCancel.Load() {
				t.Fatalf("stale redial in %s was not cancelled by new roamEpoch", stuckIn)
			}
			if got := sockCount.Load(); got <= socksBeforeRoam {
				t.Fatalf("sockCount = %d after new roamEpoch, want > %d (fresh UDP socket)", got, socksBeforeRoam)
			}
			if elapsed := time.Since(startRecover); elapsed > 2*time.Second {
				t.Fatalf("recovery after new roamEpoch took %s (expected immediate wakeup without backoff)", elapsed)
			}

			cancel()
			<-done
		})
	}
}

// TestActiveMigrateAbortsWhenHedgeFallbackCommitsMidProbe verifies that if
// commitHedgeFallback transitions the session from pathDirect to pathRelay and
// clears activeDirect while startActiveMigrate's path.Probe is in flight (and
// before the old qconn is closed), the migration goroutine aborts cleanly
// without calling path.Switch, without overwriting r.health.conn, without
// setting lastDirectAt/migrateCooldown on pathRelay, and reports ok=false.
func TestActiveMigrateAbortsWhenHedgeFallbackCommitsMidProbe(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")
	node := startTestNode(t, key, "tok-hedge-race", func(c net.Conn) {
		_ = mgr.Serve(c)
	})

	gate := make(chan struct{})
	probeSent := make(chan struct{}, 1)
	var sockNum atomic.Int32
	newSocket := func() (net.PacketConn, error) {
		n := sockNum.Add(1)
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		if n == 2 {
			return &gatedPacketConn{PacketConn: pc, gate: gate, onWrite: probeSent}, nil
		}
		return pc, nil
	}

	migrateDone := make(chan bool, 2)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target:                "x",
		ActiveMigrateTimeout:  3 * time.Second,
		ActiveMigrateCooldown: 5 * time.Second,
		newSocket:             newSocket,
		onActiveMigrate:       func(ok bool) { migrateDone <- ok },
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
	qconn, err := r.dialQUIC(dctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-hedge-race", 0), quicConfig(), false)
	if err != nil {
		t.Fatalf("dialQUIC: %v", err)
	}
	defer qconn.CloseWithError(0, "done")
	<-qconn.HandshakeComplete()

	qp := &quicPipe{conn: qconn}
	r.setPathTier(pathDirect)
	r.setActiveDirect(&winner{kind: "direct", rw: qp, rtt: 10 * time.Millisecond})
	r.pathCtrl.initFP("wifi-1")

	cl, _ := loopbackResumeClient(t)
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   netmon.ReasonIface,
		fp:     "cell-1",
		at:     time.Now(),
	})

	// Wait until socket #2 has sent its PATH_CHALLENGE and is waiting on gate.
	select {
	case <-probeSent:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for active migrate probe packet on socket #2")
	}

	// Simulate commitHedgeFallback committing a relay transport BEFORE qconn is closed.
	r.commitHedgeFallback(&winner{kind: "relay", rw: nopDuplex{}})

	// Now unblock socket #2 so path.Probe completes with err == nil.
	close(gate)

	select {
	case ok := <-migrateDone:
		if ok {
			t.Fatal("startActiveMigrate reported ok=true after commitHedgeFallback superseded direct path")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for startActiveMigrate to finish")
	}

	if got := r.currentTier(); got != pathRelay {
		t.Fatalf("tier = %s, want pathRelay", got)
	}
	r.health.mu.Lock()
	hconn := r.health.qconn
	r.health.mu.Unlock()
	if hconn != nil {
		t.Fatal("r.health.qconn was overwritten with superseded qconn while on pathRelay")
	}
	if !r.pathCtrl.directSince().IsZero() {
		t.Fatalf("lastDirectAt = %v, want zero while on pathRelay", r.pathCtrl.directSince())
	}
	if r.inActiveMigrateCooldown() {
		t.Fatal("migrateCooldown was activated on pathRelay by superseded migration")
	}
}

type gatedPacketConn struct {
	net.PacketConn
	gate    <-chan struct{}
	onWrite chan<- struct{}
}

func (c *gatedPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case c.onWrite <- struct{}{}:
	default:
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *gatedPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	<-c.gate
	return c.PacketConn.ReadFrom(p)
}
