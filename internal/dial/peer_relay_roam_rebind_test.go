package dial

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/natlab"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// destFilterConn wraps a net.PacketConn and optionally blocks writes to a
// specific destination address (simulating an iOS/mobile pre-roam UDP socket
// whose cached route/interface cannot reach a newly joined LAN peer, returning
// EADDRNOTAVAIL or dropping packets while its pre-roam peer-relay flow remains
// live). It also tracks close state and reports every destination written.
type destFilterConn struct {
	net.PacketConn
	mu        sync.Mutex
	blocked   map[string]error
	onWriteTo func(localAddr, dstAddr string)
	closed    chan struct{}
	closeOnce sync.Once
}

func newDestFilterConn(pc net.PacketConn, onWriteTo func(localAddr, dstAddr string)) *destFilterConn {
	return &destFilterConn{
		PacketConn: pc,
		blocked:    map[string]error{},
		onWriteTo:  onWriteTo,
		closed:     make(chan struct{}),
	}
}

func (c *destFilterConn) blockDest(dst string, err error) {
	c.mu.Lock()
	c.blocked[dst] = err
	c.mu.Unlock()
}

func (c *destFilterConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	dst := addr.String()
	local := c.PacketConn.LocalAddr().String()
	c.mu.Lock()
	err, isBlocked := c.blocked[dst]
	c.mu.Unlock()
	if c.onWriteTo != nil {
		c.onWriteTo(local, dst)
	}
	if isBlocked {
		if err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *destFilterConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.PacketConn.Close()
}

func (c *destFilterConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// TestPeerRelayRoamProbesOnFreshSocket verifies that when a session is already
// established on pathPeerRelay and a real interface roam (netmon.ReasonIface)
// invalidates the pre-roam socket's reachability to a new same-network peer
// relay, the post-roam upgrade race probes over a freshly bound temporary UDP
// socket (without closing the live pre-roam socket) so the same-network peer
// relay is measured and wins within the race window.
func TestPeerRelayRoamProbesOnFreshSocket(t *testing.T) {
	t.Parallel()
	w := natlab.New(9471)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	key := testHostKey(t)
	hostKeyLine := authKeyLine(t, key)

	// Slow pre-roam peer relay (~240ms RTT = 120ms one-way).
	slowRelayEP := w.Add("slow-relay", natlab.Public)
	slowRelayEP.SetImpairment(natlab.Impairment{Latency: 120 * time.Millisecond})
	t.Cleanup(func() { _ = slowRelayEP.Close() })
	_ = startSim(t, key, "tok-slow", slowRelayEP, nil, func(c net.Conn) {
		_ = mgr.Serve(softClose{c})
	})

	// Fast post-roam same-LAN peer relay (~1-5ms RTT, 0ms added latency).
	fastRelayEP := w.Add("fast-relay", natlab.Public)
	t.Cleanup(func() { _ = fastRelayEP.Close() })
	_ = startSim(t, key, "tok-fast", fastRelayEP, nil, func(c net.Conn) {
		_ = mgr.Serve(softClose{c})
	})
	fastDst := fastRelayEP.PublicAddr().String()

	var (
		sockMu     sync.Mutex
		sockets    []*destFilterConn
		fastProbes []string // local addrs that sent packets to fastRelayEP
	)
	newSocket := func() (net.PacketConn, error) {
		sockMu.Lock()
		idx := len(sockets) + 1
		sockMu.Unlock()
		ep := w.Add(fmt.Sprintf("caller-%d", idx), natlab.Public)
		t.Cleanup(func() { _ = ep.Close() })
		fc := newDestFilterConn(ep, func(localAddr, dstAddr string) {
			if dstAddr == fastDst {
				sockMu.Lock()
				fastProbes = append(fastProbes, localAddr)
				sockMu.Unlock()
			}
		})
		sockMu.Lock()
		sockets = append(sockets, fc)
		sockMu.Unlock()
		return fc, nil
	}

	var roamed atomic.Bool
	var relayCalls atomic.Int32
	tr := &natlabRelayTransport{
		relayFn: func(context.Context, proto.RelayReq) (proto.RelayResp, error) {
			relayCalls.Add(1)
			if !roamed.Load() {
				return proto.RelayResp{
					OK: true,
					Relays: []proto.RelayOffer{{
						Name:          "slow-relay",
						VNI:           601,
						Token:         "bind-slow",
						TargetHostKey: hostKeyLine,
						PunchToken:    "tok-slow",
						Candidates:    []proto.Candidate{candOf("host", slowRelayEP.PublicAddr())},
					}},
				}, nil
			}
			return proto.RelayResp{
				OK: true,
				Relays: []proto.RelayOffer{{
					Name:          "fast-relay",
					VNI:           602,
					Token:         "bind-fast",
					TargetHostKey: hostKeyLine,
					PunchToken:    "tok-fast",
					Candidates:    []proto.Candidate{candOf("host", fastRelayEP.PublicAddr())},
				}},
			}, nil
		},
	}

	var logBuf lockedLogBuf
	var fp atomic.Value
	fp.Store("pre-roam")
	subscribed := make(chan struct{})
	var subOnce sync.Once
	routes := make(chan Route, 16)
	netChanges := make(chan netmon.Change)
	pr, pw := io.Pipe()
	out := &bufWriter{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay:           "relay",
			Target:          "gpu.tunn",
			Port:            "22",
			CacheDir:        t.TempDir(),
			StunPrimary:     "off",
			Stdin:           pr,
			Stdout:          out,
			Log:             &logBuf,
			HeadStart:       20 * time.Millisecond,
			PeerRelayWindow: 1500 * time.Millisecond,
			UpgradeDelay:    10 * time.Second, // stay idle until roam kicks it
			UpgradeWindow:   1500 * time.Millisecond,
			UpgradeCooldown: 30 * time.Second,
			RelayTransport:  tr,
			Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
				subOnce.Do(func() { close(subscribed) })
				return netChanges, func() {}
			},
			OnRoute:    func(rt Route) { routes <- rt },
			snapshotFn: func() string { return fp.Load().(string) },
			newSocket:  newSocket,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
		})
	}()

	// 1. Establish session on pathPeerRelay over slowRelayEP (socket #1).
	if _, err := pw.Write([]byte("before-roam\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("before-roam\n"), 6*time.Second) {
		t.Fatalf("no initial echo over slow peer-relay; got %q\nlogs:\n%s", out.String(), logBuf.String())
	}

	sockMu.Lock()
	if len(sockets) != 1 {
		sockMu.Unlock()
		t.Fatalf("initial socket count = %d, want 1", len(sockets))
	}
	preRoamSock := sockets[0]
	preRoamAddr := preRoamSock.LocalAddr().String()
	sockMu.Unlock()
	t.Logf("DIAG pre-roam pathPeerRelay socket localAddr=%s", preRoamAddr)

	// Wait for a live RTT sample on slow-relay so lateral hysteresis has a baseline.
	waitInitial := time.After(4 * time.Second)
	var liveRTT time.Duration
	for liveRTT < 100*time.Millisecond {
		select {
		case rt := <-routes:
			if rt.Kind == "peer-relay" && rt.RTT > 0 {
				liveRTT = rt.RTT
			}
		case <-waitInitial:
			t.Fatalf("timed out waiting for slow peer-relay RTT sample (last=%s)", liveRTT)
		}
	}
	t.Logf("DIAG live pre-roam peer-relay RTT=%s", liveRTT)

	// 2. Simulate a real Wi-Fi -> 5G -> Wi-Fi roam:
	//    The pre-roam socket cannot reach the newly joined same-LAN peer relay
	//    (EADDRNOTAVAIL on the old socket), while a freshly bound socket on the
	//    new network reaches fastRelayEP in ~1-5ms.
	preRoamSock.blockDest(fastDst, errors.New("sendmsg: can't assign requested address"))
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}
	roamed.Store(true)
	fp.Store("post-roam")

	select {
	case netChanges <- netmon.Change{Reason: netmon.ReasonIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface roam")
	}

	// 3. The post-roam upgrade race must probe fastRelayEP on a fresh socket
	//    and swap the live peer-relay session to fastRelayEP (< 50ms RTT) within
	//    the race window.
	deadline := time.After(4 * time.Second)
	var upgraded Route
	for {
		select {
		case rt := <-routes:
			if rt.Kind == "peer-relay" && rt.RTT > 0 && rt.RTT < 50*time.Millisecond {
				upgraded = rt
				goto gotUpgrade
			}
		case <-deadline:
			sockMu.Lock()
			numSocks := len(sockets)
			probesCopy := append([]string(nil), fastProbes...)
			sockMu.Unlock()
			t.Fatalf("post-roam upgrade to fast peer-relay did NOT land: socketsBound=%d preRoamAddr=%s fastRelayProbedFrom=%v relayCalls=%d\nlogs:\n%s",
				numSocks, preRoamAddr, probesCopy, relayCalls.Load(), logBuf.String())
		}
	}

gotUpgrade:
	sockMu.Lock()
	numSocks := len(sockets)
	probesCopy := append([]string(nil), fastProbes...)
	sockMu.Unlock()
	t.Logf("DIAG post-roam upgraded route=%+v socketsBound=%d preRoamAddr=%s fastRelayProbedFrom=%v",
		upgraded, numSocks, preRoamAddr, probesCopy)

	if numSocks < 2 {
		t.Fatalf("expected a fresh socket to be bound after ReasonIface roam, got %d socket(s)", numSocks)
	}
	var usedFresh bool
	for _, src := range probesCopy {
		if src != preRoamAddr {
			usedFresh = true
			break
		}
	}
	if !usedFresh {
		t.Fatalf("fast peer-relay was never probed from a fresh socket (preRoamAddr=%s, probedFrom=%v)", preRoamAddr, probesCopy)
	}

	// Verify session continuity after the lateral peer-relay upgrade.
	if _, err := pw.Write([]byte("after-roam\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("before-roam\nafter-roam\n"), 6*time.Second) {
		t.Fatalf("no echo after post-roam upgrade; got %q", out.String())
	}

	cancel()
	<-done
}

// TestPeerRelayRoamPreservesLiveSocketWhenProbeFails verifies that when a
// ReasonIface roam triggers a temporary-socket probe while on pathPeerRelay and
// no candidate answers, the temporary socket is closed cleanly while the live
// pre-roam socket stays open and carries session traffic uninterrupted.
func TestPeerRelayRoamPreservesLiveSocketWhenProbeFails(t *testing.T) {
	t.Parallel()
	w := natlab.New(9472)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	key := testHostKey(t)
	hostKeyLine := authKeyLine(t, key)

	liveRelayEP := w.Add("live-relay", natlab.Public)
	t.Cleanup(func() { _ = liveRelayEP.Close() })
	_ = startSim(t, key, "tok-live", liveRelayEP, nil, func(c net.Conn) {
		_ = mgr.Serve(softClose{c})
	})

	var (
		sockMu  sync.Mutex
		sockets []*destFilterConn
	)
	newSocket := func() (net.PacketConn, error) {
		sockMu.Lock()
		idx := len(sockets) + 1
		sockMu.Unlock()
		ep := w.Add(fmt.Sprintf("caller-%d", idx), natlab.Public)
		t.Cleanup(func() { _ = ep.Close() })
		fc := newDestFilterConn(ep, nil)
		sockMu.Lock()
		sockets = append(sockets, fc)
		sockMu.Unlock()
		return fc, nil
	}

	var roamed atomic.Bool
	probeFinished := make(chan struct{}, 4)
	tr := &natlabRelayTransport{
		relayFn: func(context.Context, proto.RelayReq) (proto.RelayResp, error) {
			if !roamed.Load() {
				return proto.RelayResp{
					OK: true,
					Relays: []proto.RelayOffer{{
						Name:          "live-relay",
						VNI:           603,
						Token:         "bind-live",
						TargetHostKey: hostKeyLine,
						PunchToken:    "tok-live",
						Candidates:    []proto.Candidate{candOf("host", liveRelayEP.PublicAddr())},
					}},
				}, nil
			}
			select {
			case probeFinished <- struct{}{}:
			default:
			}
			return proto.RelayResp{Error: "no peer relay"}, nil
		},
	}

	var fp atomic.Value
	fp.Store("pre-roam")
	subscribed := make(chan struct{})
	var subOnce sync.Once
	netChanges := make(chan netmon.Change)
	pr, pw := io.Pipe()
	out := &bufWriter{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay:           "relay",
			Target:          "gpu.tunn",
			Port:            "22",
			CacheDir:        t.TempDir(),
			StunPrimary:     "off",
			Stdin:           pr,
			Stdout:          out,
			Log:             io.Discard,
			HeadStart:       20 * time.Millisecond,
			PeerRelayWindow: 1500 * time.Millisecond,
			UpgradeDelay:    10 * time.Second,
			UpgradeWindow:   250 * time.Millisecond,
			UpgradeCooldown: 30 * time.Second,
			RelayTransport:  tr,
			Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
				subOnce.Do(func() { close(subscribed) })
				return netChanges, func() {}
			},
			snapshotFn: func() string { return fp.Load().(string) },
			newSocket:  newSocket,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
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
	roamed.Store(true)
	fp.Store("post-roam")
	select {
	case netChanges <- netmon.Change{Reason: netmon.ReasonIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface")
	}

	select {
	case <-probeFinished:
	case <-time.After(3 * time.Second):
		t.Fatal("post-roam upgrade probe did not run")
	}

	// Wait for the temporary socket to be bound and then closed once the failed
	// probe returns; the original socket must remain open.
	deadline := time.Now().Add(3 * time.Second)
	for {
		sockMu.Lock()
		n := len(sockets)
		var origClosed, tempClosed bool
		if n >= 1 {
			origClosed = sockets[0].isClosed()
		}
		if n >= 2 {
			tempClosed = sockets[1].isClosed()
		}
		sockMu.Unlock()
		if origClosed {
			t.Fatal("live pre-roam UDP socket was closed during failed peer-relay roam probe")
		}
		if n >= 2 && tempClosed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for temp socket close (sockets=%d, origClosed=%v, tempClosed=%v)", n, origClosed, tempClosed)
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Live peer-relay session on socket #1 must still echo with zero disconnect.
	if _, err := pw.Write([]byte("still-alive\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("init\nstill-alive\n"), 6*time.Second) {
		t.Fatalf("live peer-relay session broke after failed roam probe; got %q", out.String())
	}

	cancel()
	<-done
}

// TestPeerRelaySameNetworkProbeDoesNotBindFreshSocket verifies that a
// same-network Probe or netmon.ReasonWake trigger while on pathPeerRelay does
// NOT bind a fresh temporary socket; only netmon.ReasonIface triggers one.
func TestPeerRelaySameNetworkProbeDoesNotBindFreshSocket(t *testing.T) {
	t.Parallel()
	probed := make(chan struct{}, 8)
	cl, _ := loopbackResumeClientWithConfig(t, 0, func(cfg *resume.Config) {
		cfg.OnProbe = func() { probed <- struct{}{} }
	})
	clock := newFakeClock(time.Unix(1_700_000_000, 0))

	var sockCount atomic.Int32
	newSocket := func() (net.PacketConn, error) {
		sockCount.Add(1)
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}

	netChanges := make(chan netmon.Change)
	netProbe := make(chan struct{})
	probeRan := make(chan struct{}, 8)
	handled := make(chan struct{}, 8)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}

	r := newPeerRelayRunner(t, Config{
		Target:          "x",
		HeadStart:       10 * time.Millisecond,
		PeerRelayWindow: 30 * time.Millisecond,
		UpgradeDelay:    10 * time.Second,
		UpgradeWindow:   150 * time.Millisecond,
		UpgradeCooldown: 30 * time.Second,
		Probe:           netProbe,
		Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
			return netChanges, func() {}
		},
		newSocket:     newSocket,
		onRoamHandled: func() { handled <- struct{}{} },
	}, tr)
	r.udpTransport.newSocket = newSocket
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		select {
		case probeRan <- struct{}{}:
		default:
		}
		return peer{}, errors.New("no direct")
	}
	r.setPathTier(pathPeerRelay)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)
	go r.probeOnNetworkChange(ctx, cl)

	clock.WaitForDuration(t, 10*time.Second)

	// Trigger same-network Probe (reason=="").
	select {
	case netProbe <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending Probe")
	}
	select {
	case <-probed:
	case <-time.After(3 * time.Second):
		t.Fatal("ProbeNow did not run on Probe")
	}
	select {
	case <-probeRan:
	case <-time.After(3 * time.Second):
		t.Fatal("upgradeLoop did not run on Probe")
	}
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Probe onRoamHandled")
	}
	if got := sockCount.Load(); got != 0 {
		t.Fatalf("same-network Probe bound %d fresh socket(s), want 0", got)
	}

	// Advance past probeDebounceWindow so ReasonWake from netmon is not
	// debounced: liveness ProbeNow must run without binding a fresh socket and
	// without repeating kickUpgrade in the same epoch.
	clock.Advance(probeDebounceWindow + 50*time.Millisecond)

	// Trigger ReasonWake (not a real interface change).
	select {
	case netChanges <- netmon.Change{Reason: netmon.ReasonWake}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonWake")
	}
	select {
	case <-probed:
	case <-time.After(3 * time.Second):
		t.Fatal("ProbeNow did not run on ReasonWake")
	}
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReasonWake onRoamHandled")
	}
	select {
	case <-probeRan:
		t.Fatal("ReasonWake unexpectedly repeated upgradeLoop probe in the same epoch")
	default:
	}
	if got := sockCount.Load(); got != 0 {
		t.Fatalf("ReasonWake bound %d fresh socket(s), want 0", got)
	}
}

// TestPeerRelayRoamReachableDuringDegradeAndHedgeHold verifies that a genuine
// netmon.ReasonIface roam while on pathPeerRelay with BOTH a direct-degrade
// hold and a hedge hold armed clears the direct-degrade hold, caps the
// short-cycle hedge hold to upgradeCooldown/2 (15s), and probes on a fresh
// temporary socket once the preserved min-hold elapses.
func TestPeerRelayRoamReachableDuringDegradeAndHedgeHold(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)
	clock := newFakeClock(time.Unix(1_700_000_000, 0))

	var sockCount atomic.Int32
	newSocket := func() (net.PacketConn, error) {
		sockCount.Add(1)
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}

	var fp atomic.Value
	fp.Store("pre-roam")
	subscribed := make(chan struct{})
	var subOnce sync.Once
	netChanges := make(chan netmon.Change)
	probeRan := make(chan struct{}, 4)
	handled := make(chan struct{}, 4)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}

	r := newPeerRelayRunner(t, Config{
		Target:          "x",
		HeadStart:       10 * time.Millisecond,
		PeerRelayWindow: 30 * time.Millisecond,
		UpgradeDelay:    10 * time.Millisecond,
		UpgradeWindow:   150 * time.Millisecond,
		UpgradeCooldown: 30 * time.Second,
		Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
			subOnce.Do(func() { close(subscribed) })
			return netChanges, func() {}
		},
		newSocket:     newSocket,
		onRoamHandled: func() { handled <- struct{}{} },
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		},
	}, tr)
	r.udpTransport.newSocket = newSocket
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.snapshotFn = func() string { return fp.Load().(string) }
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		select {
		case probeRan <- struct{}{}:
		default:
		}
		return peer{}, errors.New("no direct")
	}

	// Arm a 30s hedge hold (streak 2) AND a 30s direct-degrade hold on pathPeerRelay.
	for i := 0; i < 2; i++ {
		r.setPathTier(pathDirect)
		r.pathCtrl.setDirectSince(clock.Now())
		clock.Advance(2 * time.Second)
		conn, commit, err := r.hedgeDial(context.Background())
		if err != nil {
			t.Fatalf("hedgeDial %d: %v", i+1, err)
		}
		defer conn.Close()
		commit()
	}
	r.setPathTier(pathPeerRelay)
	r.markDirectDegraded(directDegradeInfo{rtt: 600 * time.Millisecond})
	select {
	case <-r.upgradeKick:
	default:
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.upgradeLoop(ctx, cl)
	go r.probeOnNetworkChange(ctx, cl)

	// Advance past initial UpgradeDelay so upgradeLoop parks on the holds.
	clock.WaitForDuration(t, 10*time.Millisecond)
	clock.Advance(10 * time.Millisecond)
	clock.WaitForDuration(t, 30*time.Second-10*time.Millisecond)

	// Now deliver a genuine ReasonIface roam.
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}
	fp.Store("post-roam")
	select {
	case netChanges <- netmon.Change{Reason: netmon.ReasonIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface")
	}
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReasonIface onRoamHandled")
	}

	if rem := r.directDegradeHoldRemaining(30 * time.Second); rem != 0 {
		t.Fatalf("directDegradeHoldRemaining after ReasonIface = %s, want 0", rem)
	}
	if rem := r.hedgeHoldRemaining(); rem != 15*time.Second {
		t.Fatalf("hedgeHoldRemaining after ReasonIface = %s, want 15s (upgradeCooldown/2)", rem)
	}
	select {
	case <-probeRan:
		t.Fatal("upgradeLoop probed immediately despite short-cycle hedge hold preservation")
	default:
	}

	// Wait for upgradeLoop to re-arm to the 15s min-hold, then advance 15s.
	clock.WaitForDuration(t, 15*time.Second)
	clock.Advance(15 * time.Second)

	select {
	case <-probeRan:
	case <-time.After(3 * time.Second):
		t.Fatal("upgradeLoop did not probe after decayed 15s hedge hold elapsed")
	}

	if got := sockCount.Load(); got != 1 {
		t.Fatalf("ReasonIface roam after preserved hedge hold bound %d fresh socket(s), want 1", got)
	}
}
