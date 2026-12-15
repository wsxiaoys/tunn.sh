package dial

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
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
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, token)
	for i := 0; i < 5; i++ {
		if _, err := sim.tr.WriteTo(pkt, target); err != nil {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// sendPingUntilCancel sends periodic PunchPing probes until ctx is canceled
// (stopping on socket close), mirroring a real node's periodic punch
// retransmits so heavy -race parallel load cannot miss a short fixed burst.
func sendPingUntilCancel(ctx context.Context, sim *nodeSim, target *net.UDPAddr, token string) {
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, token)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := sim.tr.WriteTo(pkt, target); err != nil {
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
	defer node.sim.close()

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

	pub, err := parseHostKey(node.hostKeyLine)
	if err != nil {
		t.Fatal(err)
	}
	r.tlsx = pinTLSDirect(pub, tok, 0)

	// Give raceMode an unreachable candidate so the ONLY way it can win is via
	// the dynamic prflx address learned from the node's PunchPing.
	p := peer{
		hostPub: pub,
		wan:     true,
		cands: []proto.Candidate{
			{Type: "srflx", Host: "203.0.113.1", Port: 9},
		},
	}

	callerAddr := r.packetConn().LocalAddr().(*net.UDPAddr)
	pingTarget := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerAddr.Port}

	// Send PunchPing from a separate probe observer? No, node.sim's own socket
	// is the QUIC server, so sending PunchPing from node.sim.tr advertises
	// node.sim's real port as the prflx source address.
	go sendPingUntilCancel(ctx, node.sim, pingTarget, tok)

	w, err := r.raceMode(ctx, p, false, false, false)
	if err != nil {
		t.Fatalf("raceMode failed to learn prflx candidate: %v", err)
	}
	defer w.rw.Close()
	if w.kind != "direct-wan" {
		t.Fatalf("winner kind = %q, want direct-wan", w.kind)
	}
}

type prflxPipeDuplex struct{ net.Conn }

func (prflxPipeDuplex) CloseWrite() error { return nil }

func TestRelayFirstRacePrflxCarryover(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	key := testHostKey(t)
	tok := "prflx-carryover-tok"
	node := startTestNode(t, key, tok, echoBackend)
	defer node.sim.close()

	c1, c2 := net.Pipe()
	defer c2.Close()

	r := &runner{
		cfg: Config{
			Target:           "node.tunn",
			Log:              io.Discard,
			HeadStart:        10 * time.Millisecond,
			WanWindow:        300 * time.Millisecond,
			CarryoverTimeout: 2 * time.Second,
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				ch <- &winner{kind: "relay", rw: prflxPipeDuplex{c1}}
			},
		},
		transport:  &fakePrflxRelayTransport{},
		token:      tok,
		resumeMode: true,
	}
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	pub, err := parseHostKey(node.hostKeyLine)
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
		cands: []proto.Candidate{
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
	sendPingAndWaitPong(t, node.sim, pingTarget, tok)

	select {
	case cw, ok := <-carry:
		if !ok || cw == nil {
			t.Fatalf("carry closed without prflx winner (ok=%v)", ok)
		}
		defer cw.rw.Close()
		if cw.kind != "direct-wan" {
			t.Fatalf("carry winner kind = %q, want direct-wan", cw.kind)
		}
	case <-time.After(3 * time.Second):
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
	defer node.sim.close()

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
		transport:  &fakePrflxRelayTransport{},
		token:      tok,
		resumeMode: true,
	}
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	pub, err := parseHostKey(node.hostKeyLine)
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
	go sendPingUntilCancel(ctx, node.sim, pingTarget, tok)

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

// fakePrflxRelayTransport simulates a relay whose Punch Exchange triggers the
// node to send a PunchPing while PunchResp is still in flight, returning only
// an unreachable candidate so the dialer must rely on the buffered prflx
// address handed off from learnNoEarly into raceMode.
type fakePrflxRelayTransport struct {
	onPunch func(req proto.PunchReq) proto.PunchResp
}

func (f *fakePrflxRelayTransport) StartPunch(context.Context) (RelayPunch, error) {
	return &fakePrflxPunch{onPunch: f.onPunch}, nil
}
func (f *fakePrflxRelayTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{OK: false}, nil
}
func (f *fakePrflxRelayTransport) DialRelay(context.Context) (duplex, error) {
	return nil, io.EOF
}

type fakePrflxPunch struct {
	onPunch func(req proto.PunchReq) proto.PunchResp
}

func (p *fakePrflxPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	return p.onPunch(req), nil
}
func (p *fakePrflxPunch) Close() error { return nil }

func TestProbeUpgradeLearnNoEarlyWatchPunchAndPrflx(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	key := testHostKey(t)
	// Accept any token on the test node (token == "") since probeUpgrade mints
	// a fresh random r.token.
	node := startTestNode(t, key, "", echoBackend)
	defer node.sim.close()

	var pongSeen atomic.Bool
	// Send PunchPing from a separate UDP socket? No, we want the node's own
	// socket to be the prflx source, AND we want to verify PunchPong is sent
	// back to the node. Send a second probe from a dedicated observer socket
	// with the same token to verify PunchPong reply, AND send from node.sim so
	// prflx dials node.sim!
	obs, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer obs.Close()

	var r *runner
	tr := &fakePrflxRelayTransport{
		onPunch: func(req proto.PunchReq) proto.PunchResp {
			callerAddr := r.packetConn().LocalAddr().(*net.UDPAddr)
			pingTarget := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerAddr.Port}

			// Send PunchPing from observer socket WHILE PunchResp is still in
			// flight to prove learnNoEarly armed watchPunch before Exchange!
			_, _ = obs.WriteTo(proto.EncodePunchProbe(proto.PunchKindPing, req.Token), pingTarget)
			_ = obs.SetReadDeadline(time.Now().Add(time.Second))
			buf := make([]byte, 256)
			if n, _, rerr := obs.ReadFrom(buf); rerr == nil {
				if proto.IsPunchProbe(buf[:n]) && proto.PunchKind(buf[:n]) == proto.PunchKindPong && proto.PunchToken(buf[:n]) == req.Token {
					pongSeen.Store(true)
				}
			}

			// Also send PunchPing from node.sim while PunchResp is in flight so
			// its address is buffered and handed off to raceMode!
			sendPingAndWaitPong(t, node.sim, pingTarget, req.Token)
			// Brief pause so readNonQUIC buffers the address before Exchange returns.
			time.Sleep(20 * time.Millisecond)

			return proto.PunchResp{
				OK:      true,
				HostKey: node.hostKeyLine,
				Candidates: []proto.Candidate{
					{Type: "srflx", Host: "203.0.113.3", Port: 9},
				},
			}
		},
	}

	r = &runner{
		cfg: Config{
			Target:        "node.tunn",
			Log:           io.Discard,
			StunPrimary:   "off",
			HeadStart:     10 * time.Millisecond,
			WanWindow:     500 * time.Millisecond,
			UpgradeWindow: 2 * time.Second,
		},
		transport: tr,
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
