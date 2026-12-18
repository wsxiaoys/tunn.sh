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

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/natlab"
	"tunn.sh/internal/x/link/resume"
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

// peerRelayNatlabHarness encapsulates the shared natlab world, resume manager,
// tracked destFilterConn sockets, and Run() lifecycle for peer-relay roam tests.
type peerRelayNatlabHarness struct {
	w           *natlab.WAN
	mgr         *resume.Manager
	key         ed25519.PrivateKey
	hostKeyLine string
	fp          atomic.Value
	subscribed  chan struct{}
	routes      chan Route
	netChanges  chan netmon.Change
	pw          *io.PipeWriter
	out         *bufWriter
	logBuf      bufWriter
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan error
	expectedOut int

	sockMu  sync.Mutex
	sockets []*destFilterConn
}

func newPeerRelayNatlabHarness(t *testing.T, seed int64) *peerRelayNatlabHarness {
	t.Helper()
	w := natlab.New(seed)
	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })
	echoAndOwn(mgr, "")
	key := testHostKey(t)
	h := &peerRelayNatlabHarness{
		w:           w,
		mgr:         mgr,
		key:         key,
		hostKeyLine: authKeyLine(t, key),
		subscribed:  make(chan struct{}),
		routes:      make(chan Route, 16),
		netChanges:  make(chan netmon.Change),
		out:         &bufWriter{},
	}
	h.fp.Store("pre-roam")
	return h
}

func (h *peerRelayNatlabHarness) addRelayEndpoint(t *testing.T, name, tok string, latency time.Duration) *natlab.Endpoint {
	t.Helper()
	ep := h.w.Add(name, natlab.Public)
	if latency > 0 {
		ep.SetImpairment(natlab.Impairment{Latency: latency})
	}
	t.Cleanup(func() { _ = ep.Close() })
	_ = startSim(t, h.key, tok, ep, nil, func(c net.Conn) {
		_ = h.mgr.Serve(softClose{c})
	})
	return ep
}

func (h *peerRelayNatlabHarness) start(t *testing.T, upgradeWindow time.Duration, onWriteTo func(localAddr, dstAddr string), relayFn func(context.Context, proto.RelayReq) (proto.RelayResp, error)) {
	t.Helper()
	newSocket := func() (net.PacketConn, error) {
		h.sockMu.Lock()
		idx := len(h.sockets) + 1
		h.sockMu.Unlock()
		ep := h.w.Add(fmt.Sprintf("caller-%d", idx), natlab.Public)
		t.Cleanup(func() { _ = ep.Close() })
		fc := newDestFilterConn(ep, onWriteTo)
		h.sockMu.Lock()
		h.sockets = append(h.sockets, fc)
		h.sockMu.Unlock()
		return fc, nil
	}

	pr, pw := io.Pipe()
	h.pw = pw
	var subOnce sync.Once
	h.ctx, h.cancel = context.WithCancel(context.Background())
	t.Cleanup(h.cancel)
	h.done = make(chan error, 1)
	go func() {
		h.done <- Run(h.ctx, Config{
			Relay:           "relay",
			Target:          "gpu.tunn",
			Port:            "22",
			CacheDir:        t.TempDir(),
			StunPrimary:     "off",
			Stdin:           pr,
			Stdout:          h.out,
			Log:             &h.logBuf,
			HeadStart:       20 * time.Millisecond,
			PeerRelayWindow: 1500 * time.Millisecond,
			UpgradeDelay:    10 * time.Second, // stay idle until roam kicks it
			UpgradeWindow:   upgradeWindow,
			UpgradeCooldown: 30 * time.Second,
			RelayTransport:  &natlabRelayTransport{relayFn: relayFn},
			Subscribe: func(context.Context) (<-chan netmon.Change, func()) {
				subOnce.Do(func() { close(h.subscribed) })
				return h.netChanges, func() {}
			},
			OnRoute:    func(rt Route) { h.routes <- rt },
			snapshotFn: func() string { return h.fp.Load().(string) },
			newSocket:  newSocket,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: h.key.Public().(ed25519.PublicKey),
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
		})
	}()
}

func (h *peerRelayNatlabHarness) writeAndWait(t *testing.T, msg string) {
	t.Helper()
	if _, err := h.pw.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	h.expectedOut += len(msg)
	if !h.out.waitFor(h.expectedOut, 6*time.Second) {
		t.Fatalf("no echo for %q; got %q\nlogs:\n%s", msg, h.out.String(), h.logBuf.String())
	}
}

func (h *peerRelayNatlabHarness) triggerIfaceRoam(t *testing.T, newFP string) {
	t.Helper()
	select {
	case <-h.subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}
	h.fp.Store(newFP)
	select {
	case h.netChanges <- netmon.Change{Reason: netmon.ReasonIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface roam")
	}
}

func (h *peerRelayNatlabHarness) stop() {
	h.cancel()
	<-h.done
}

// TestPeerRelayRoamProbesOnFreshSocket verifies that when a session is already
// established on pathPeerRelay and a real interface roam (netmon.ReasonIface)
// invalidates the pre-roam socket's reachability to a new same-network peer
// relay, the post-roam upgrade race probes over a freshly bound temporary UDP
// socket (without closing the live pre-roam socket) so the same-network peer
// relay is measured and wins within the race window.
func TestPeerRelayRoamProbesOnFreshSocket(t *testing.T) {
	t.Parallel()
	h := newPeerRelayNatlabHarness(t, 9471)
	slowRelayEP := h.addRelayEndpoint(t, "slow-relay", "tok-slow", 120*time.Millisecond)
	fastRelayEP := h.addRelayEndpoint(t, "fast-relay", "tok-fast", 0)
	fastDst := fastRelayEP.PublicAddr().String()

	var fastProbes []string
	var roamed atomic.Bool
	var relayCalls atomic.Int32
	h.start(t, 1500*time.Millisecond, func(localAddr, dstAddr string) {
		if dstAddr == fastDst {
			h.sockMu.Lock()
			fastProbes = append(fastProbes, localAddr)
			h.sockMu.Unlock()
		}
	}, func(context.Context, proto.RelayReq) (proto.RelayResp, error) {
		relayCalls.Add(1)
		if !roamed.Load() {
			return proto.RelayResp{
				OK: true,
				Relays: []proto.RelayOffer{{
					Name:          "slow-relay",
					VNI:           601,
					Token:         "bind-slow",
					TargetHostKey: h.hostKeyLine,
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
				TargetHostKey: h.hostKeyLine,
				PunchToken:    "tok-fast",
				Candidates:    []proto.Candidate{candOf("host", fastRelayEP.PublicAddr())},
			}},
		}, nil
	})

	// 1. Establish session on pathPeerRelay over slowRelayEP (socket #1).
	h.writeAndWait(t, "before-roam\n")

	h.sockMu.Lock()
	if len(h.sockets) != 1 {
		h.sockMu.Unlock()
		t.Fatalf("initial socket count = %d, want 1", len(h.sockets))
	}
	preRoamSock := h.sockets[0]
	preRoamAddr := preRoamSock.LocalAddr().String()
	h.sockMu.Unlock()

	// Wait for a live RTT sample on slow-relay so lateral hysteresis has a baseline.
	waitInitial := time.After(4 * time.Second)
	var liveRTT time.Duration
	for liveRTT < 100*time.Millisecond {
		select {
		case rt := <-h.routes:
			if rt.Kind == "peer-relay" && rt.RTT > 0 {
				liveRTT = rt.RTT
			}
		case <-waitInitial:
			t.Fatalf("timed out waiting for slow peer-relay RTT sample (last=%s)", liveRTT)
		}
	}

	// 2. Simulate a real roam where pre-roam socket cannot reach fastRelayEP.
	preRoamSock.blockDest(fastDst, errors.New("sendmsg: can't assign requested address"))
	roamed.Store(true)
	h.triggerIfaceRoam(t, "post-roam")

	// 3. Post-roam upgrade race must probe fastRelayEP on a fresh socket and swap.
	deadline := time.After(4 * time.Second)
	for {
		select {
		case rt := <-h.routes:
			if rt.Kind == "peer-relay" && rt.RTT > 0 && rt.RTT < 50*time.Millisecond {
				goto gotUpgrade
			}
		case <-deadline:
			h.sockMu.Lock()
			numSocks := len(h.sockets)
			probesCopy := append([]string(nil), fastProbes...)
			h.sockMu.Unlock()
			t.Fatalf("post-roam upgrade to fast peer-relay did NOT land: socketsBound=%d preRoamAddr=%s fastRelayProbedFrom=%v relayCalls=%d\nlogs:\n%s",
				numSocks, preRoamAddr, probesCopy, relayCalls.Load(), h.logBuf.String())
		}
	}

gotUpgrade:
	h.sockMu.Lock()
	numSocks := len(h.sockets)
	probesCopy := append([]string(nil), fastProbes...)
	h.sockMu.Unlock()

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

	h.writeAndWait(t, "after-roam\n")
	h.stop()
}

// TestPeerRelayRoamPreservesLiveSocketWhenProbeFails verifies that when a
// ReasonIface roam triggers a temporary-socket probe while on pathPeerRelay and
// no candidate answers, the temporary socket is closed cleanly while the live
// pre-roam socket stays open and carries session traffic uninterrupted.
func TestPeerRelayRoamPreservesLiveSocketWhenProbeFails(t *testing.T) {
	t.Parallel()
	h := newPeerRelayNatlabHarness(t, 9472)
	liveRelayEP := h.addRelayEndpoint(t, "live-relay", "tok-live", 0)

	var roamed atomic.Bool
	probeFinished := make(chan struct{}, 4)
	h.start(t, 250*time.Millisecond, nil, func(context.Context, proto.RelayReq) (proto.RelayResp, error) {
		if !roamed.Load() {
			return proto.RelayResp{
				OK: true,
				Relays: []proto.RelayOffer{{
					Name:          "live-relay",
					VNI:           603,
					Token:         "bind-live",
					TargetHostKey: h.hostKeyLine,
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
	})

	h.writeAndWait(t, "init\n")
	roamed.Store(true)
	h.triggerIfaceRoam(t, "post-roam")

	select {
	case <-probeFinished:
	case <-time.After(3 * time.Second):
		t.Fatal("post-roam upgrade probe did not run")
	}

	// Wait for the temporary socket to be bound and then closed once the failed
	// probe returns; the original socket must remain open.
	eventually(t, 3*time.Second, "temp socket closed while live socket stays open", func() bool {
		h.sockMu.Lock()
		defer h.sockMu.Unlock()
		if len(h.sockets) >= 1 && h.sockets[0].isClosed() {
			t.Fatal("live pre-roam UDP socket was closed during failed peer-relay roam probe")
		}
		return len(h.sockets) >= 2 && h.sockets[1].isClosed()
	})

	h.writeAndWait(t, "still-alive\n")
	h.stop()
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
	}, &stubRelayTransport{})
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
