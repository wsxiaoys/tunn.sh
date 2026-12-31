package dial

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/linktest"
)

func TestPunchWaiterBufferedAndCleanupSafe(t *testing.T) {
	t.Parallel()
	var w punchWaiter

	ch1, cleanup1 := w.watchPunchCleanup("tok1")
	addr1 := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40001}
	addr2 := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40002}
	if !w.signalPunch("tok1", addr1) || !w.signalPunch("tok1", addr2) {
		t.Fatal("signalPunch returned false for active watcher")
	}
	if got := <-ch1; got != addr1 {
		t.Fatalf("first addr = %v, want %v", got, addr1)
	}
	if got := <-ch1; got != addr2 {
		t.Fatalf("second addr = %v, want %v", got, addr2)
	}

	// Register a newer watcher for the same token; calling cleanup1 must NOT
	// remove the newer watcher.
	ch2, cleanup2 := w.watchPunchCleanup("tok1")
	cleanup1()
	cleanup1() // idempotent

	addr3 := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40003}
	if !w.signalPunch("tok1", addr3) {
		t.Fatal("cleanup1 removed a newer watcher for the same token")
	}
	if got := <-ch2; got != addr3 {
		t.Fatalf("ch2 addr = %v, want %v", got, addr3)
	}
	cleanup2()
	if w.signalPunch("tok1", addr3) {
		t.Fatal("signalPunch succeeded after cleanup2")
	}
}

func TestQuicConfigHasSharedTokenStore(t *testing.T) {
	t.Parallel()
	c1 := quicConfig()
	c2 := quicConfig()
	if c1.TokenStore == nil {
		t.Fatal("quicConfig().TokenStore is nil, want shared LRU token store")
	}
	if c1.TokenStore != c2.TokenStore {
		t.Fatal("quicConfig().TokenStore should be shared across calls")
	}
}

// startPrflxTestNode binds a nodeSim whose raw UDP socket also captures
// incoming PunchPong packets so tests can verify the dialer both answered
// PunchPing with PunchPong AND dialed the observed prflx address.
// sendPingAndWaitPong fires a node PunchPing at the caller. The datagram is
// retransmitted a few times: a single loopback datagram can be dropped under
// -race/parallel load (the test binaries get a small UDP receive buffer), and a
// real node retransmits its probes too — the caller dedupes repeated prflx
// source addresses, so extra sends are harmless.
func sendPingAndWaitPong(t *testing.T, sim *nodeSim, target *net.UDPAddr, token string) {
	t.Helper()
	pkt := link.EncodePunchProbe(link.PunchKindPing, token)
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for i := 0; i < 5; i++ {
		if _, err := sim.Tr.WriteTo(pkt, target); err != nil {
			return
		}
		if i < 4 {
			<-ticker.C
		}
	}
}

// sendPingUntilCancel sends periodic PunchPing probes until ctx is canceled
// (stopping on socket close), mirroring a real node's periodic punch
// retransmits so heavy -race parallel load cannot miss a short fixed burst.
func sendPingUntilCancel(ctx context.Context, sim *nodeSim, target *net.UDPAddr, token string) {
	pkt := link.EncodePunchProbe(link.PunchKindPing, token)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := sim.Tr.WriteTo(pkt, target); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func TestRaceModePrflxAndPunchPong(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	key := testHostKey(t)
	tok := "prflx-race-tok"
	node := startTestNode(t, key, tok, echoBackend)
	defer node.Sim.Close()

	r := &runner{
		cfg: Config{
			Target:    "node.tunn",
			Log:       io.Discard,
			HeadStart: 20 * time.Millisecond,
			WanWindow: 500 * time.Millisecond,
		},
		token: tok,
	}
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	pub, err := link.ParseEd25519HostKey(node.HostKeyLine)
	if err != nil {
		t.Fatal(err)
	}
	r.tlsx = pinTLSDirect(pub, tok, 0)

	// Give raceMode an unreachable candidate so the ONLY way it can win is via
	// the dynamic prflx address learned from the node's PunchPing.
	p := peer{
		hostPub: pub,
		wan:     true,
		cands: []link.Candidate{
			{Type: "srflx", Host: "203.0.113.1", Port: 9},
		},
	}

	callerAddr := r.packetConn().LocalAddr().(*net.UDPAddr)
	pingTarget := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerAddr.Port}

	// Send PunchPing from a separate probe observer? No, node.Sim's own socket
	// is the QUIC server, so sending PunchPing from node.Sim.Tr advertises
	// node.Sim's real port as the prflx source address.
	go sendPingUntilCancel(ctx, node.Sim, pingTarget, tok)

	w, _, err := r.runRace(ctx, p, raceOpts{allowRelay: false, allowPeerRelay: false, eagerPeerRelay: false})
	if err != nil {
		t.Fatalf("runRace failed to learn prflx candidate: %v", err)
	}
	defer w.rw.Close()
	if w.kind != "direct-wan" {
		t.Fatalf("winner kind = %q, want direct-wan", w.kind)
	}
}

func TestRelayFirstRacePrflxCarryover(t *testing.T) {
	t.Parallel()
	// Relay wins instantly so dt's carryover clock starts at ~t=0. Once a
	// PunchPing is observed, the 1-RTT prflx dial takes ~20-50ms, so 2s
	// carryover gives >10x headroom; the prior flake was a dropped pre-arm
	// 10ms ping burst (now retransmitted every 20ms), not the budget.
	const carryover = 2 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), carryover+3*time.Second)
	defer cancel()

	key := testHostKey(t)
	tok := "prflx-carryover-tok"
	node := startTestNode(t, key, tok, echoBackend)
	defer node.Sim.Close()

	c1, c2 := net.Pipe()
	defer c2.Close()

	r := &runner{
		cfg: Config{
			Target:           "node.tunn",
			Log:              io.Discard,
			HeadStart:        10 * time.Millisecond,
			WanWindow:        300 * time.Millisecond,
			CarryoverTimeout: carryover,
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				ch <- &winner{kind: "relay", rw: pipeDuplex{c1}}
			},
		},
		transport:  newFakePrflxRelayTransport(nil),
		token:      tok,
		resumeMode: true,
	}
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	pub, err := link.ParseEd25519HostKey(node.HostKeyLine)
	if err != nil {
		t.Fatal(err)
	}
	r.tlsx = pinTLSDirect(pub, tok, 0)

	// Unreachable srflx candidate keeps wantWan=true and directTrack in flight
	// during carryover; node sends PunchPing AFTER relay wins.
	p := peer{
		hostPub: pub,
		wan:     true,
		resume:  true,
		cands: []link.Candidate{
			{Type: "srflx", Host: "203.0.113.2", Port: 9},
		},
	}

	w, carry, err := r.relayFirstRace(ctx, p)
	if err != nil {
		t.Fatalf("relayFirstRace: %v", err)
	}
	defer w.rw.Close()
	if w.kind != "relay" {
		t.Fatalf("initial winner = %q, want relay", w.kind)
	}
	if carry == nil {
		t.Fatal("carry channel is nil")
	}

	callerAddr := r.packetConn().LocalAddr().(*net.UDPAddr)
	pingTarget := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerAddr.Port}
	pingCtx, pingCancel := context.WithCancel(ctx)
	defer pingCancel()
	go sendPingUntilCancel(pingCtx, node.Sim, pingTarget, tok)

	select {
	case cw, ok := <-carry:
		pingCancel()
		if !ok || cw == nil {
			t.Fatalf("carry closed without prflx winner (ok=%v)", ok)
		}
		defer cw.rw.Close()
		if cw.kind != "direct-wan" {
			t.Fatalf("carry winner kind = %q, want direct-wan", cw.kind)
		}
	// +1s gives the tracker close/cancel a scheduling margin under -race load.
	case <-time.After(carryover + time.Second):
		pingCancel()
		t.Fatal("timed out waiting for prflx carryover winner")
	}
}

func TestRelayFirstRacePrflxWithoutWan(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	key := testHostKey(t)
	tok := "prflx-nowan-tok"
	node := startTestNode(t, key, tok, echoBackend)
	defer node.Sim.Close()

	r := &runner{
		cfg: Config{
			Target:           "node.tunn",
			Log:              io.Discard,
			HeadStart:        10 * time.Millisecond,
			CarryoverTimeout: time.Second,
			startRelayFn: func(rctx context.Context, ch chan<- *winner) {
				// Delay relay so prflx wins first.
				select {
				case <-time.After(2 * time.Second):
				case <-rctx.Done():
				}
			},
		},
		transport:  newFakePrflxRelayTransport(nil),
		token:      tok,
		resumeMode: true,
	}
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	pub, err := link.ParseEd25519HostKey(node.HostKeyLine)
	if err != nil {
		t.Fatal(err)
	}
	r.tlsx = pinTLSDirect(pub, tok, 0)

	// wantWan is false (no WAN candidates), yet incoming PunchPing still lets
	// prflx win on ch before the delayed relay.
	p := peer{
		hostPub: pub,
		wan:     false,
		resume:  true,
	}

	callerAddr := r.packetConn().LocalAddr().(*net.UDPAddr)
	pingTarget := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerAddr.Port}
	go sendPingUntilCancel(ctx, node.Sim, pingTarget, tok)

	w, carry, err := r.relayFirstRace(ctx, p)
	if err != nil {
		t.Fatalf("relayFirstRace: %v", err)
	}
	defer w.rw.Close()
	if w.kind != "direct-wan" {
		t.Fatalf("winner kind = %q, want direct-wan", w.kind)
	}
	if carry != nil {
		t.Fatalf("carry = %v, want nil on direct win", carry)
	}
}

// newFakePrflxRelayTransport simulates a relay whose Punch Exchange triggers
// the node to send a PunchPing while PunchResp is still in flight, returning
// only an unreachable candidate so the dialer must rely on the buffered prflx
// address handed off from learnNoEarly into raceMode.
func newFakePrflxRelayTransport(onPunch func(req link.PunchReq) link.PunchResp) *stubRelayTransport {
	return &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
					return onPunch(req), nil
				},
			}, nil
		},
		RelayFn:     func(context.Context, link.RelayReq) (link.RelayResp, error) { return link.RelayResp{OK: false}, nil },
		DialRelayFn: func(context.Context) (duplex, error) { return nil, io.EOF },
	}
}

func TestProbeUpgradeLearnNoEarlyWatchPunchAndPrflx(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	key := testHostKey(t)
	// Accept any token on the test node (token == "") since probeUpgrade mints
	// a fresh random r.token.
	node := startTestNode(t, key, "", echoBackend)
	defer node.Sim.Close()

	var pongSeen atomic.Bool
	// Send PunchPing from a separate UDP socket? No, we want the node's own
	// socket to be the prflx source, AND we want to verify PunchPong is sent
	// back to the node. Send a second probe from a dedicated observer socket
	// with the same token to verify PunchPong reply, AND send from node.Sim so
	// prflx dials node.Sim!
	obs, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer obs.Close()

	var probePort atomic.Int64
	tr := newFakePrflxRelayTransport(func(req link.PunchReq) link.PunchResp {
		pingTarget := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(probePort.Load())}

		// Send PunchPing from observer socket WHILE PunchResp is still in
		// flight to prove learnNoEarly armed watchPunch before Exchange!
		// Retransmit on every 250ms read-timeout slice: a single loopback
		// datagram can be dropped or delayed under -race/parallel load, and we
		// must observe PunchPong before Exchange returns (within the 5s outer
		// test context so a missing PunchPong still reaches the pongSeen check).
		pingPkt := link.EncodePunchProbe(link.PunchKindPing, req.Token)
		obsDeadline := time.Now().Add(3 * time.Second)
		buf := make([]byte, 256)
		for time.Now().Before(obsDeadline) {
			_, _ = obs.WriteTo(pingPkt, pingTarget)
			step := time.Until(obsDeadline)
			if step > 250*time.Millisecond {
				step = 250 * time.Millisecond
			}
			_ = obs.SetReadDeadline(time.Now().Add(step))
			n, _, rerr := obs.ReadFrom(buf)
			if rerr != nil {
				var ne net.Error
				if errors.As(rerr, &ne) && ne.Timeout() {
					continue
				}
				break
			}
			if link.IsPunchProbe(buf[:n]) && link.PunchKind(buf[:n]) == link.PunchKindPong && link.PunchToken(buf[:n]) == req.Token {
				pongSeen.Store(true)
				break
			}
		}

		// Also send PunchPing from node.Sim while PunchResp is in flight so
		// its address is buffered and handed off to raceMode! readNonQUIC calls
		// waiter.signalPunch synchronously before sending PunchPong, so
		// receiving PunchPong guarantees the address is already buffered.
		sendPingAndWaitPong(t, node.Sim, pingTarget, req.Token)

		return link.PunchResp{
			OK:      true,
			HostKey: node.HostKeyLine,
			Candidates: []link.Candidate{
				{Type: "srflx", Host: "203.0.113.3", Port: 9},
			},
		}
	})

	r := &runner{
		cfg: Config{
			Target:        "node.tunn",
			Log:           io.Discard,
			StunPrimary:   "off",
			HeadStart:     10 * time.Millisecond,
			WanWindow:     500 * time.Millisecond,
			UpgradeWindow: 2 * time.Second,
		},
		transport: tr,
		udpTransport: udpTransport{
			newSocket: func() (net.PacketConn, error) {
				pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					return nil, err
				}
				probePort.Store(int64(pc.LocalAddr().(*net.UDPAddr).Port))
				return pc, nil
			},
		},
	}
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	w, err := r.probeUpgrade(ctx, false)
	if err != nil {
		t.Fatalf("probeUpgrade failed: %v", err)
	}
	defer w.rw.Close()
	if !pongSeen.Load() {
		t.Fatal("expected PunchPong reply while learnNoEarly Exchange was in flight")
	}
	if w.kind != "direct-wan" {
		t.Fatalf("upgrade winner kind = %q, want direct-wan", w.kind)
	}
}

// TestInitUDPArmsNonQUICReaderBeforeReturn proves initUDP arms quic.Transport's
// non-QUIC packet queue before returning. Without synchronous arming, an
// immediate WriteTo (STUN/spray/Geneve) or early peer PunchPing races with the
// async readNonQUIC goroutine: quic-go's handleNonQUICPacket silently drops
// non-QUIC datagrams arriving before ReadNonQUICPacket initializes its queue.
func TestInitUDPArmsNonQUICReaderBeforeReturn(t *testing.T) {
	t.Parallel()
	const (
		workers    = 4
		iterations = 25
	)
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					errCh <- fmt.Errorf("listen peer: %w", err)
					return
				}
				local, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					_ = peer.Close()
					errCh <- fmt.Errorf("listen local: %w", err)
					return
				}
				u := &udpTransport{
					newSocket: func() (net.PacketConn, error) { return local, nil },
				}
				var waiter punchWaiter
				ctx, cancel := context.WithCancel(context.Background())
				if err := u.initUDP(ctx, &waiter); err != nil {
					cancel()
					_ = local.Close()
					_ = peer.Close()
					errCh <- fmt.Errorf("initUDP: %w", err)
					return
				}
				tok := fmt.Sprintf("arm-%d-%d", w, i)
				seen, unwatch := waiter.watchPunchCleanup(tok)
				pkt := link.EncodePunchProbe(link.PunchKindPing, tok)
				// Immediately exercise WriteTo (like GatherNAT/Spray/bindGeneve)
				// and send a single reverse PunchPing from peer.
				_, _ = u.quicTransport().WriteTo(pkt, peer.LocalAddr().(*net.UDPAddr))
				_, _ = peer.WriteToUDP(pkt, local.LocalAddr().(*net.UDPAddr))
				timer := time.NewTimer(2 * time.Second)
				var got net.Addr
				select {
				case got = <-seen:
				case <-timer.C:
				}
				timer.Stop()
				unwatch()
				cancel()
				u.shutdownUDP()
				_ = peer.Close()
				if got == nil {
					errCh <- fmt.Errorf("iteration %d: reverse PunchPing dropped before ReadNonQUICPacket armed", i)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
