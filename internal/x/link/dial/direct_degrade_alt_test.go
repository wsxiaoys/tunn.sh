package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
)

func TestDirectDegradeTriesAltDirectBeforeRelay(t *testing.T) {
	t.Parallel()

	// Delayed resume client (~520ms RTT >= DirectDegradeHardRTT) so confirming
	// degradation succeeds deterministically.
	cl, mgr := loopbackResumeClientDelayed(t, 260*time.Millisecond)
	key := testHostKey(t)

	degradedNode := startTestNode(t, key, "", func(c net.Conn) {
		if err := mgr.Serve(c); err != nil {
			_ = c.Close()
		}
	})
	altNode := startTestNode(t, key, "", func(c net.Conn) {
		if err := mgr.Serve(c); err != nil {
			_ = c.Close()
		}
	})

	var (
		relayDials atomic.Int32
		dialMu     sync.Mutex
		dialed     []netip.AddrPort
	)
	routes := make(chan link.Route, 8)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		HeadStart:            20 * time.Millisecond,
		UpgradeWindow:        2 * time.Second,
		DegradeConfirmDelay:  10 * time.Millisecond,
		DegradeCheckInterval: 20 * time.Millisecond,
		OnRoute:              func(rt link.Route) { routes <- rt },
		startRelayFn: pipeRelayFn(func(c net.Conn) {
			if err := mgr.Serve(c); err != nil {
				_ = c.Close()
			}
		}, &relayDials),
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				resume:  true,
				hostPub: key.Public().(ed25519.PublicKey),
				cands: []link.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: degradedNode.Port},
					{Type: "host", Host: "127.0.0.1", Port: altNode.Port},
				},
			}, nil
		},
		directRemoteAddrFn: func() net.Addr {
			return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: degradedNode.Port}
		},
	}, tr)
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		if ap, ok := udpAddrPort(addr); ok {
			dialMu.Lock()
			dialed = append(dialed, ap)
			dialMu.Unlock()
		}
		return r.quicTransport().Dial(ctx, addr, tlsCfg, qc)
	}
	r.resumeMode = true
	r.setPathTier(pathDirect)
	r.setRouteKind("direct")
	r.portHops.Store(maxPortHops) // exhaust port-hop budget so tryAltDirect runs
	r.observeDirectRTT(550 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := r.handleDirectHealth(ctx, cl)
	if res != directHealthHopped {
		t.Fatalf("handleDirectHealth = %v, want directHealthHopped", res)
	}
	if got := r.currentTier(); got != pathDirect {
		t.Fatalf("tier = %v, want pathDirect", got)
	}
	if got := r.portHops.Load(); got != 0 {
		t.Fatalf("portHops = %d, want 0 (fresh remote resets port-hop budget)", got)
	}
	if got := relayDials.Load(); got != 0 {
		t.Fatalf("relayDials = %d, want 0 (alt direct must preempt relay)", got)
	}
	if got := tr.calls.Load(); got != 0 {
		t.Fatalf("peer-relay signaling calls = %d, want 0 (alt direct must preempt peer-relay)", got)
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

	cl, mgr := loopbackResumeClientDelayed(t, 260*time.Millisecond)
	key := testHostKey(t)
	altNode := startTestNode(t, key, "", func(c net.Conn) {
		if err := mgr.Serve(c); err != nil {
			_ = c.Close()
		}
	})

	// Dial altNode over a UDP socket that drops the very first QUIC Initial
	// datagram so the handshake completes with handshakeLost > 0.
	rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	lossyPC := &dropPacketConn{
		PacketConn: rawPC,
		dropFn: func(seq int64, _ net.Addr) bool {
			return seq == 1
		},
	}
	lossyTR := &quic.Transport{Conn: lossyPC}
	t.Cleanup(func() {
		_ = lossyTR.Close()
		_ = rawPC.Close()
	})

	var (
		altDials   atomic.Int32
		relayDials atomic.Int32
	)
	degradedPort := altNode.Port + 1
	if degradedPort > 65535 {
		degradedPort = altNode.Port - 1
	}
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		HeadStart:            20 * time.Millisecond,
		UpgradeWindow:        2 * time.Second,
		DegradeConfirmDelay:  10 * time.Millisecond,
		DegradeCheckInterval: 20 * time.Millisecond,
		startRelayFn: pipeRelayFn(func(c net.Conn) {
			if err := mgr.Serve(c); err != nil {
				_ = c.Close()
			}
		}, &relayDials),
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				resume:  true,
				hostPub: key.Public().(ed25519.PublicKey),
				cands: []link.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: degradedPort},
					{Type: "host", Host: "127.0.0.1", Port: altNode.Port},
				},
			}, nil
		},
		directRemoteAddrFn: func() net.Addr {
			return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: degradedPort}
		},
	}, tr)
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		altDials.Add(1)
		return lossyTR.Dial(ctx, addr, tlsCfg, qc)
	}
	r.resumeMode = true
	r.setPathTier(pathDirect)
	r.setRouteKind("direct")
	r.portHops.Store(maxPortHops)
	r.observeDirectRTT(550 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := r.handleDirectHealth(ctx, cl)
	if res != directHealthDowngraded {
		t.Fatalf("handleDirectHealth = %v, want directHealthDowngraded", res)
	}
	if altDials.Load() == 0 {
		t.Fatal("expected alt direct candidate to be probed")
	}
	if got := r.currentTier(); got != pathRelay {
		t.Fatalf("tier = %v, want pathRelay after lossy alt direct rejected", got)
	}
	if got := relayDials.Load(); got != 1 {
		t.Fatalf("relayDials = %d, want 1", got)
	}
}

func TestDirectDegradeNoAltDirectCandidatesFastFallbackToRelay(t *testing.T) {
	t.Parallel()

	cl, mgr := loopbackResumeClientDelayed(t, 260*time.Millisecond)
	key := testHostKey(t)

	var (
		directDials atomic.Int32
		relayDials  atomic.Int32
	)
	const degradedPort = 44444
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target:               "x",
		HeadStart:            20 * time.Millisecond,
		UpgradeWindow:        8 * time.Second, // long window to prove fast bailout
		DegradeConfirmDelay:  10 * time.Millisecond,
		DegradeCheckInterval: 20 * time.Millisecond,
		startRelayFn: pipeRelayFn(func(c net.Conn) {
			if err := mgr.Serve(c); err != nil {
				_ = c.Close()
			}
		}, &relayDials),
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				resume:  true,
				hostPub: key.Public().(ed25519.PublicKey),
				// Only candidate equals the currently degraded direct remote.
				cands: []link.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: degradedPort},
				},
			}, nil
		},
		directRemoteAddrFn: func() net.Addr {
			return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: degradedPort}
		},
	}, tr)
	r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		directDials.Add(1)
		return r.quicTransport().Dial(ctx, addr, tlsCfg, qc)
	}
	r.resumeMode = true
	r.setPathTier(pathDirect)
	r.setRouteKind("direct")
	r.portHops.Store(maxPortHops)
	r.observeDirectRTT(550 * time.Millisecond)

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := r.handleDirectHealth(ctx, cl)
	elapsed := time.Since(start)
	if res != directHealthDowngraded {
		t.Fatalf("handleDirectHealth = %v, want directHealthDowngraded", res)
	}
	if got := directDials.Load(); got != 0 {
		t.Fatalf("directDials = %d, want 0 when all candidates match degraded remote", got)
	}
	if got := r.currentTier(); got != pathRelay {
		t.Fatalf("tier = %v, want pathRelay", got)
	}
	if got := relayDials.Load(); got != 1 {
		t.Fatalf("relayDials = %d, want 1", got)
	}
	if elapsed >= 4*time.Second {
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
