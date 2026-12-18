package node

import (
	"bytes"
	"context"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/geneve"
)

// armViaRelay drives one RelayControl through srv.serveRelay over an in-memory
// pipe and returns the node's answer, exactly as the server's armRelay does.
func armViaRelay(t *testing.T, srv *innerServer, ctrl proto.RelayControl) proto.RelayControlResp {
	t.Helper()
	node, caller := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.serveRelay(node)
	}()
	if err := proto.WriteRelayLine(caller, ctrl); err != nil {
		t.Fatal(err)
	}
	var resp proto.RelayControlResp
	if err := proto.ReadRelayLine(caller, &resp); err != nil {
		t.Fatalf("read relay resp: %v", err)
	}
	_ = caller.Close()
	<-done
	return resp
}

// relayTarget installs punchTok on B and starts B's real Geneve bind toward R.
func relayTarget(dlB, dlR *directLink, vni uint32, tokB, punchTok string) {
	dlB.tokens.add(punchTok)
	go dlB.bindRelay(proto.RelayControl{
		Role:       "target",
		VNI:        vni,
		RelayCands: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.port}},
		Token:      tokB,
		PunchToken: punchTok,
	})
}

// R is a 100% blind UDP forwarder: an unauthorized caller key is refused by B's
// inner server, so R cannot be terminating (or authenticating) the SSH session.
func TestRelayGeneveUnauthorizedKeyRefused(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	b := newInnerServer(hostKey(t), "")
	good := signer(t)
	b.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dlB := startDirect2(t, b, StunConfig{Primary: "off"})

	const vni = uint32(0x111111)
	if _, ok := dlR.relays.install(vni, "badKeyA", "badKeyB", nil, nil, 0, 0); !ok {
		t.Fatal("install relay slot")
	}
	relayTarget(dlB, dlR, vni, "badKeyB", "punchBadKey")

	if _, err := dialGeneveSSH(t, dlR, vni, "badKeyA", b, "punchBadKey", 0, signer(t)); err == nil {
		t.Fatal("unauthorized key completed a relayed SSH session")
	}
}

// Revoking a caller key on B closes its inner SSH connection, which tears the
// end-to-end QUIC connection down and ends A's session.
func TestRelayGeneveRevocation(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	b := newInnerServer(hostKey(t), "")
	good := signer(t)
	b.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dlB := startDirect2(t, b, StunConfig{Primary: "off"})

	const vni = uint32(0x222222)
	if _, ok := dlR.relays.install(vni, "revA", "revB", nil, nil, 0, 0); !ok {
		t.Fatal("install relay slot")
	}
	relayTarget(dlB, dlR, vni, "revB", "punchRev")

	cl, err := dialGeneveSSH(t, dlR, vni, "revA", b, "punchRev", 0, good)
	if err != nil {
		t.Fatalf("relayed inner ssh: %v", err)
	}
	s, _ := cl.NewSession()
	if out, err := s.Output("echo live"); err != nil || string(out) != "live\n" {
		t.Fatalf("live relayed session: %q %v", out, err)
	}
	done := make(chan error, 1)
	go func() { done <- cl.Wait() }()
	b.setKeys(nil) // revoke
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("revoked relayed session stayed open")
	}
}

// Anti-amplification & in-place forwarding on relayTable:
//   - Unbound peers and spoofed source addresses are dropped.
//   - BindChallenge is strictly smaller than BindReq (with 32-byte token), and
//     BindAck is strictly smaller than BindAnswer.
//   - Once both A and B complete the 3-way bind, GeneveProtoQUIC packets are
//     forwarded in place (identical 8-byte header + payload).
//   - A NAT port change / roaming re-bind with a fresh challenge updates the
//     peer's forwarding address and immediately rejects the old address.
func TestRelayTableAntiAmplificationForwardAndRebind(t *testing.T) {
	t.Parallel()
	tt := newRelayTable(5*time.Second, 10*time.Second, 8)
	defer tt.Close()

	const vni = uint32(0x334455)
	tokA := "0123456789abcdef0123456789abcdef"
	tokB := "fedcba9876543210fedcba9876543210"
	if _, ok := tt.install(vni, tokA, tokB, nil, nil, 0, 0); !ok {
		t.Fatal("install failed")
	}

	type sentPkt struct {
		data []byte
		dst  net.Addr
	}
	var (
		mu   sync.Mutex
		sent []sentPkt
	)
	writeTo := func(p []byte, a net.Addr) (int, error) {
		mu.Lock()
		sent = append(sent, sentPkt{data: append([]byte(nil), p...), dst: a})
		mu.Unlock()
		return len(p), nil
	}
	popSent := func() []sentPkt {
		mu.Lock()
		out := sent
		sent = nil
		mu.Unlock()
		return out
	}

	addrA := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 40001}
	addrB := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 2), Port: 40002}
	spoof := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 99), Port: 55555}

	makeQUICPkt := func(payload string) []byte {
		b := make([]byte, proto.GeneveHeaderLen+len(payload))
		proto.WriteGeneveHeader(b, proto.GeneveProtoQUIC, vni)
		copy(b[proto.GeneveHeaderLen:], payload)
		return b
	}

	// Unbound QUIC packet must be dropped (zero forwarded packets).
	if !tt.forward(vni, addrA, makeQUICPkt("early"), writeTo) {
		t.Fatal("forward did not recognize armed VNI")
	}
	if pkts := popSent(); len(pkts) != 0 {
		t.Fatalf("unbound packet was forwarded: %d", len(pkts))
	}

	// Wrong token BindReq must produce no response.
	badReq := proto.EncodeGeneveBindReq(vni, "wrong-token")
	tt.handleControl(vni, addrA, badReq[proto.GeneveHeaderLen:], writeTo)
	if pkts := popSent(); len(pkts) != 0 {
		t.Fatalf("wrong-token BindReq drew %d response(s)", len(pkts))
	}

	// Helper to run 3-way bind for a peer and assert anti-amplification sizes.
	bindPeer := func(addr *net.UDPAddr, tok string) {
		t.Helper()
		req := proto.EncodeGeneveBindReq(vni, tok)
		tt.handleControl(vni, addr, req[proto.GeneveHeaderLen:], writeTo)
		pkts := popSent()
		if len(pkts) != 1 {
			t.Fatalf("BindReq drew %d responses; want 1", len(pkts))
		}
		if len(pkts[0].data) >= len(req) {
			t.Fatalf("amplification: BindChallenge=%d >= BindReq=%d", len(pkts[0].data), len(req))
		}
		nonce, ok := proto.DecodeGeneveBindChallenge(pkts[0].data[proto.GeneveHeaderLen:])
		if !ok {
			t.Fatalf("response was not BindChallenge")
		}
		// Spoofed source answering with valid nonce must be ignored.
		ans := proto.EncodeGeneveBindAnswer(vni, nonce)
		tt.handleControl(vni, spoof, ans[proto.GeneveHeaderLen:], writeTo)
		if len(popSent()) != 0 {
			t.Fatal("spoofed BindAnswer was accepted")
		}
		// Real source answers with valid nonce -> receives tiny BindAck.
		tt.handleControl(vni, addr, ans[proto.GeneveHeaderLen:], writeTo)
		acks := popSent()
		if len(acks) != 1 || !proto.IsGeneveBindAck(acks[0].data[proto.GeneveHeaderLen:]) {
			t.Fatalf("BindAnswer did not draw BindAck: %+v", acks)
		}
		if len(acks[0].data) >= len(ans) {
			t.Fatalf("amplification: BindAck=%d >= BindAnswer=%d", len(acks[0].data), len(ans))
		}
	}

	// Bind A only -> packets from A still dropped until B binds.
	bindPeer(addrA, tokA)
	tt.forward(vni, addrA, makeQUICPkt("only-a"), writeTo)
	if len(popSent()) != 0 {
		t.Fatal("forwarded before partner B bound")
	}

	// Bind B -> bidirectional in-place forwarding works!
	bindPeer(addrB, tokB)
	pktAB := makeQUICPkt("from-A-to-B")
	tt.forward(vni, addrA, pktAB, writeTo)
	if pkts := popSent(); len(pkts) != 1 || !bytes.Equal(pkts[0].data, pktAB) || pkts[0].dst.String() != addrB.String() {
		t.Fatalf("A->B forward = %+v; want exact packet to %s", pkts, addrB)
	}

	pktBA := makeQUICPkt("from-B-to-A")
	tt.forward(vni, addrB, pktBA, writeTo)
	if pkts := popSent(); len(pkts) != 1 || !bytes.Equal(pkts[0].data, pktBA) || pkts[0].dst.String() != addrA.String() {
		t.Fatalf("B->A forward = %+v; want exact packet to %s", pkts, addrA)
	}

	// Spoofed source on bound VNI is dropped.
	tt.forward(vni, spoof, makeQUICPkt("spoofed"), writeTo)
	if len(popSent()) != 0 {
		t.Fatal("spoofed QUIC packet was forwarded")
	}

	// Roaming / NAT port change: A moves to addrA2 and re-binds with a fresh challenge.
	addrA2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 50001}
	bindPeer(addrA2, tokA)

	// Old addrA is now rejected; new addrA2 forwards to B, and B forwards to addrA2.
	tt.forward(vni, addrA, makeQUICPkt("old-A"), writeTo)
	if len(popSent()) != 0 {
		t.Fatal("old address of A was still forwarded after rebind")
	}
	pktA2B := makeQUICPkt("from-A2-to-B")
	tt.forward(vni, addrA2, pktA2B, writeTo)
	if pkts := popSent(); len(pkts) != 1 || !bytes.Equal(pkts[0].data, pktA2B) || pkts[0].dst.String() != addrB.String() {
		t.Fatalf("A2->B forward = %+v", pkts)
	}
	tt.forward(vni, addrB, pktBA, writeTo)
	if pkts := popSent(); len(pkts) != 1 || pkts[0].dst.String() != addrA2.String() {
		t.Fatalf("B->A2 forward dst = %+v; want %s", pkts, addrA2)
	}
}

// Unbound slots expire after BindLifetime; bound slots expire after
// SteadyStateLifetime of idle inactivity.
func TestRelaySlotLifetimes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tt := newRelayTable(80*time.Millisecond, 150*time.Millisecond, 8)
		defer tt.Close()

		// 1. Unbound slot expires after BindLifetime.
		if _, ok := tt.install(1, "expA", "expB", nil, nil, 0, 0); !ok {
			t.Fatal("install unbound slot")
		}
		if got := tt.activeCount(); got != 1 {
			t.Fatalf("activeCount = %d; want 1", got)
		}
		eventually(t, 2*time.Second, "unbound slot to expire", func() bool {
			return tt.activeCount() == 0
		})

		// 2. Bound slot survives past BindLifetime and expires after SteadyStateLifetime.
		if _, ok := tt.install(2, "stA", "stB", nil, nil, 60*time.Millisecond, 160*time.Millisecond); !ok {
			t.Fatal("install bound slot")
		}
		noopWrite := func(p []byte, _ net.Addr) (int, error) { return len(p), nil }
		bindFast := func(addr *net.UDPAddr, tok string) {
			var chal []byte
			capWrite := func(p []byte, _ net.Addr) (int, error) {
				chal = append([]byte(nil), p...)
				return len(p), nil
			}
			req := proto.EncodeGeneveBindReq(2, tok)
			tt.handleControl(2, addr, req[proto.GeneveHeaderLen:], capWrite)
			nonce, _ := proto.DecodeGeneveBindChallenge(chal[proto.GeneveHeaderLen:])
			ans := proto.EncodeGeneveBindAnswer(2, nonce)
			tt.handleControl(2, addr, ans[proto.GeneveHeaderLen:], noopWrite)
		}
		bindFast(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10001}, "stA")
		bindFast(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10002}, "stB")

		// After BindLifetime (60ms), the bound slot must still be live.
		time.Sleep(90 * time.Millisecond)
		synctest.Wait()
		if got := tt.activeCount(); got != 1 {
			t.Fatalf("bound slot expired at BindLifetime: activeCount = %d", got)
		}
		// After SteadyStateLifetime (160ms total idle), it must be reclaimed.
		eventually(t, 2*time.Second, "idle bound slot to expire", func() bool {
			return tt.activeCount() == 0
		})
	})
}

// The forwarding table enforces its concurrent-pair cap and rejects malformed
// VNIs / token pairs.
func TestRelayTableCapAndTokens(t *testing.T) {
	t.Parallel()
	tt := newRelayTable(time.Minute, time.Minute, 2)
	defer tt.Close()
	if _, ok := tt.install(1, "a1", "a2", nil, nil, 0, 0); !ok {
		t.Fatal("slot 1 refused")
	}
	if _, ok := tt.install(2, "b1", "b2", nil, nil, 0, 0); !ok {
		t.Fatal("slot 2 refused")
	}
	if _, ok := tt.install(3, "c1", "c2", nil, nil, 0, 0); ok {
		t.Fatal("cap not enforced")
	}
	if _, ok := tt.install(1, "z1", "z2", nil, nil, 0, 0); ok {
		t.Fatal("duplicate VNI was accepted")
	}
	if _, ok := tt.install(0, "x1", "x2", nil, nil, 0, 0); ok {
		t.Fatal("VNI 0 was accepted")
	}
	if _, ok := tt.install(proto.GeneveMaxVNI+1, "x1", "x2", nil, nil, 0, 0); ok {
		t.Fatal("VNI > 24 bits was accepted")
	}
	if _, ok := tt.install(4, "", "x", nil, nil, 0, 0); ok {
		t.Fatal("an empty token was accepted")
	}
	if _, ok := tt.install(4, "y", "y", nil, nil, 0, 0); ok {
		t.Fatal("equal tokens were accepted")
	}
	if !tt.valid("a1") || !tt.valid("a2") {
		t.Fatal("armed tokens did not validate")
	}
}

// R answers the server "relay busy" when its slot table is full.
func TestServeRelayBusy(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	dl.relays.max = 2 // shrink the cap for the test (no readers yet)

	for i, toks := range [][2]string{{"p1", "p2"}, {"q1", "q2"}} {
		if resp := armViaRelay(t, srv, proto.RelayControl{Role: "relay", VNI: uint32(i + 1), TokenA: toks[0], TokenB: toks[1]}); !resp.OK {
			t.Fatalf("arm %v refused: %+v", toks, resp)
		}
	}
	resp := armViaRelay(t, srv, proto.RelayControl{Role: "relay", VNI: 3, TokenA: "r1", TokenB: "r2"})
	if resp.OK || resp.Error != "relay busy" {
		t.Fatalf("full table resp = %+v, want relay busy", resp)
	}
}

// serveRelay dispatches both roles and rejects an unknown one: "relay" arms a
// Geneve VNI slot, "target" validates VNI/Token/PunchToken and admits PunchToken.
func TestServeRelayRoles(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	if resp := armViaRelay(t, srv, proto.RelayControl{Role: "relay", VNI: 77, TokenA: "sa", TokenB: "sb"}); !resp.OK {
		t.Fatalf("relay arm refused: %+v", resp)
	}
	if !dl.relays.valid("sa") || !dl.relays.valid("sb") {
		t.Fatal("relay tokens were not armed")
	}
	if resp := armViaRelay(t, srv, proto.RelayControl{Role: "target", VNI: 0, Token: "t", PunchToken: "p"}); resp.OK {
		t.Fatalf("VNI=0 target request was accepted: %+v", resp)
	}
	if resp := armViaRelay(t, srv, proto.RelayControl{Role: "target", VNI: 77, Token: "t"}); resp.OK {
		t.Fatalf("missing PunchToken target request was accepted: %+v", resp)
	}
	if resp := armViaRelay(t, srv, proto.RelayControl{Role: "target", VNI: 77, Token: "t", PunchToken: "punch77"}); !resp.OK {
		t.Fatalf("a valid target request was refused: %+v", resp)
	}
	if !dl.tokens.valid("punch77") {
		t.Fatal("target PunchToken was not admitted into B's tokenTable")
	}
	if resp := armViaRelay(t, srv, proto.RelayControl{Role: "nope"}); resp.OK {
		t.Fatal("an unknown role was accepted")
	}
}

// advertisedStreams advertises the relay capability only with a direct listener
// and without --peer-relay=false, the resume kind only when resume is enabled, and
// always advertises the base kinds.
func TestAdvertisedStreams(t *testing.T) {
	t.Parallel()
	for _, k := range []string{proto.StreamSSH, proto.StreamPunch, proto.StreamDiag} {
		if !slices.Contains(advertisedStreams(nil, false, false), k) {
			t.Errorf("base kind %q missing from the hello", k)
		}
	}
	if slices.Contains(advertisedStreams(nil, false, false), proto.StreamSSHResume) {
		t.Error("resume kind advertised while resume is disabled")
	}
	if !slices.Contains(advertisedStreams(nil, false, true), proto.StreamSSHResume) {
		t.Error("resume kind missing while resume is enabled")
	}
	if slices.Contains(advertisedStreams(nil, false, false), proto.StreamRelay) {
		t.Error("a node without a direct listener advertised the relay capability")
	}

	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if !slices.Contains(advertisedStreams(dl, false, false), proto.StreamRelay) {
		t.Error("the relay capability is not advertised by default")
	}
	if slices.Contains(advertisedStreams(dl, true, false), proto.StreamRelay) {
		t.Error("--peer-relay=false still advertised the relay capability")
	}
}

// Concurrent stress test for relayTable under -race: concurrent installs,
// binds, re-binds, in-place forwards, and sweeps.
func TestRelayTableConcurrentRace(t *testing.T) {
	t.Parallel()
	tt := newRelayTable(2*time.Second, 5*time.Second, 32)
	defer tt.Close()

	noopWrite := func(p []byte, _ net.Addr) (int, error) { return len(p), nil }
	var wg sync.WaitGroup
	for i := uint32(1); i <= 8; i++ {
		vni := i
		tokA := "tokA-" + string(rune('a'+i))
		tokB := "tokB-" + string(rune('a'+i))
		if _, ok := tt.install(vni, tokA, tokB, nil, nil, 0, 0); !ok {
			t.Fatalf("install %d", vni)
		}
		wg.Add(2)
		go func() {
			defer wg.Done()
			addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(20000 + vni)}
			for j := 0; j < 20; j++ {
				var chal []byte
				capWrite := func(p []byte, _ net.Addr) (int, error) {
					chal = append([]byte(nil), p...)
					return len(p), nil
				}
				req := proto.EncodeGeneveBindReq(vni, tokA)
				tt.handleControl(vni, addr, req[proto.GeneveHeaderLen:], capWrite)
				if len(chal) >= proto.GeneveHeaderLen {
					if nonce, ok := proto.DecodeGeneveBindChallenge(chal[proto.GeneveHeaderLen:]); ok {
						ans := proto.EncodeGeneveBindAnswer(vni, nonce)
						tt.handleControl(vni, addr, ans[proto.GeneveHeaderLen:], noopWrite)
					}
				}
				pkt := make([]byte, proto.GeneveHeaderLen+16)
				proto.WriteGeneveHeader(pkt, proto.GeneveProtoQUIC, vni)
				tt.forward(vni, addr, pkt, noopWrite)
			}
		}()
		go func() {
			defer wg.Done()
			addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(30000 + vni)}
			for j := 0; j < 20; j++ {
				pkt := make([]byte, proto.GeneveHeaderLen+16)
				proto.WriteGeneveHeader(pkt, proto.GeneveProtoQUIC, vni)
				tt.forward(vni, addr, pkt, noopWrite)
				_ = tt.activeCount()
				_ = geneve.NewAddr(net.UDPAddrFromAddrPort(addr.AddrPort()).AddrPort(), vni)
			}
		}()
	}
	wg.Wait()
}

// If R's first BindAck datagram is lost in transit, retrying BindAnswer with
// the same nonce from the already-bound address must elicit a resent BindAck
// so Binder.Bind(..., waitAck=true) recovers cleanly instead of hanging until
// BindLifetime.
func TestRelayTableDroppedBindAckRecovery(t *testing.T) {
	t.Parallel()
	tt := newRelayTable(5*time.Second, 10*time.Second, 8)
	defer tt.Close()

	const vni = uint32(0x654321)
	const tokB = "fedcba9876543210fedcba9876543210"
	if _, ok := tt.install(vni, "0123456789abcdef0123456789abcdef", tokB, nil, nil, 0, 0); !ok {
		t.Fatal("install failed")
	}

	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 49100}
	peerAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 49200}

	closed := make(chan struct{})
	defer close(closed)

	var (
		binder   *geneve.Binder
		ackCount atomic.Int32
	)
	relayWrite := func(p []byte, _ net.Addr) (int, error) {
		et, gotVNI, ok := proto.ParseGeneveHeader(p)
		if !ok || et != proto.GeneveProtoControl || gotVNI != vni {
			return len(p), nil
		}
		payload := append([]byte(nil), p[proto.GeneveHeaderLen:]...)
		// Drop the very first BindAck from R to simulate UDP loss.
		if proto.IsGeneveBindAck(payload) && ackCount.Add(1) == 1 {
			return len(p), nil
		}
		go binder.HandleControl(vni, relayAddr, payload)
		return len(p), nil
	}
	peerWrite := func(p []byte, _ net.Addr) (int, error) {
		et, gotVNI, ok := proto.ParseGeneveHeader(p)
		if !ok || et != proto.GeneveProtoControl || gotVNI != vni {
			return len(p), nil
		}
		payload := append([]byte(nil), p[proto.GeneveHeaderLen:]...)
		go tt.handleControl(vni, peerAddr, payload, relayWrite)
		return len(p), nil
	}

	binder = geneve.NewBinder(peerWrite, closed)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := binder.Bind(ctx, relayAddr, vni, tokB, true); err != nil {
		t.Fatalf("Bind(waitAck=true) after dropped BindAck: %v", err)
	}
	if ackCount.Load() < 2 {
		t.Fatalf("ackCount = %d; want >= 2 (first dropped, second recovered)", ackCount.Load())
	}
}

// TestRelayTableRejectsStaleCandidateRaceAndAllowsRoaming verifies that:
//  1. When two candidates race BindReq on R and cand1 wins, a late BindAnswer
//     from cand2 is rejected and cannot overwrite slot.addrA or blackhole cand1.
//  2. A late BindReq+BindAnswer from cand2 while cand1 is actively forwarding
//     QUIC packets (dataSeq advances between BindReq and BindAnswer) is also
//     rejected.
//  3. A legitimate roaming rebind (fresh BindReq+BindAnswer after cand1 stops
//     sending QUIC packets) is accepted and updates slot.addrA.
func TestRelayTableRejectsStaleCandidateRaceAndAllowsRoaming(t *testing.T) {
	t.Parallel()
	tt := newRelayTable(5*time.Second, 10*time.Second, 8)
	defer tt.Close()

	const vni = uint32(0x778899)
	tokA := "0123456789abcdef0123456789abcdef"
	tokB := "fedcba9876543210fedcba9876543210"
	if _, ok := tt.install(vni, tokA, tokB, nil, nil, 0, 0); !ok {
		t.Fatal("install failed")
	}

	type sentPkt struct {
		data []byte
		dst  net.Addr
	}
	var (
		mu   sync.Mutex
		sent []sentPkt
	)
	writeTo := func(p []byte, a net.Addr) (int, error) {
		mu.Lock()
		sent = append(sent, sentPkt{data: append([]byte(nil), p...), dst: a})
		mu.Unlock()
		return len(p), nil
	}
	popSent := func() []sentPkt {
		mu.Lock()
		out := sent
		sent = nil
		mu.Unlock()
		return out
	}
	makeQUICPkt := func(payload string) []byte {
		b := make([]byte, proto.GeneveHeaderLen+len(payload))
		proto.WriteGeneveHeader(b, proto.GeneveProtoQUIC, vni)
		copy(b[proto.GeneveHeaderLen:], payload)
		return b
	}
	sendBindReq := func(addr *net.UDPAddr, tok string) [proto.GeneveNonceLen]byte {
		t.Helper()
		req := proto.EncodeGeneveBindReq(vni, tok)
		tt.handleControl(vni, addr, req[proto.GeneveHeaderLen:], writeTo)
		pkts := popSent()
		if len(pkts) != 1 {
			t.Fatalf("BindReq from %s drew %d responses, want 1", addr, len(pkts))
		}
		nonce, ok := proto.DecodeGeneveBindChallenge(pkts[0].data[proto.GeneveHeaderLen:])
		if !ok {
			t.Fatalf("response to %s was not BindChallenge", addr)
		}
		return nonce
	}
	sendBindAns := func(addr *net.UDPAddr, nonce [proto.GeneveNonceLen]byte) []sentPkt {
		ans := proto.EncodeGeneveBindAnswer(vni, nonce)
		tt.handleControl(vni, addr, ans[proto.GeneveHeaderLen:], writeTo)
		return popSent()
	}

	cand1 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41001}
	cand2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41002}
	roamA := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41003}
	addrB := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 20), Port: 42001}

	// Bind B first.
	nonceB := sendBindReq(addrB, tokB)
	if acks := sendBindAns(addrB, nonceB); len(acks) != 1 || !proto.IsGeneveBindAck(acks[0].data[proto.GeneveHeaderLen:]) {
		t.Fatalf("B bind failed: %+v", acks)
	}

	// 1. Multi-candidate race: both cand1 and cand2 send BindReq before either binds.
	nonce1 := sendBindReq(cand1, tokA)
	nonce2 := sendBindReq(cand2, tokA)

	// cand1 answers first and binds.
	if acks := sendBindAns(cand1, nonce1); len(acks) != 1 || !proto.IsGeneveBindAck(acks[0].data[proto.GeneveHeaderLen:]) {
		t.Fatalf("cand1 bind failed: %+v", acks)
	}
	// Late BindAnswer from cand2 must be rejected (no BindAck, no overwrite).
	if acks := sendBindAns(cand2, nonce2); len(acks) != 0 {
		t.Fatalf("stale race BindAnswer from cand2 drew %d packet(s), want 0", len(acks))
	}
	// cand1's QUIC forwarding must remain intact (and B->A still goes to cand1).
	pkt1 := makeQUICPkt("cand1-live")
	tt.forward(vni, cand1, pkt1, writeTo)
	if pkts := popSent(); len(pkts) != 1 || pkts[0].dst.String() != addrB.String() {
		t.Fatalf("cand1->B forward failed after stale cand2 answer: %+v", pkts)
	}
	pktB := makeQUICPkt("b-to-cand1")
	tt.forward(vni, addrB, pktB, writeTo)
	if pkts := popSent(); len(pkts) != 1 || pkts[0].dst.String() != cand1.String() {
		t.Fatalf("B->cand1 forward went to %+v, want %s", pkts, cand1)
	}

	// 2. Late BindReq from cand2 while cand1 is actively forwarding QUIC packets:
	// dataSeqA advances between cand2's BindReq and BindAnswer, so cand2 is rejected.
	nonce2Late := sendBindReq(cand2, tokA)
	tt.forward(vni, cand1, makeQUICPkt("cand1-active-quic"), writeTo)
	_ = popSent()
	if acks := sendBindAns(cand2, nonce2Late); len(acks) != 0 {
		t.Fatalf("BindAnswer from cand2 while cand1 actively forwarding drew %d packet(s), want 0", len(acks))
	}
	tt.forward(vni, addrB, makeQUICPkt("b-still-cand1"), writeTo)
	if pkts := popSent(); len(pkts) != 1 || pkts[0].dst.String() != cand1.String() {
		t.Fatalf("B->A after active-data rejection went to %+v, want %s", pkts, cand1)
	}

	// 3. Legitimate roaming rebind: cand1 stops sending QUIC; roamA sends fresh
	// BindReq + BindAnswer -> accepted and updates slot.addrA to roamA.
	nonceRoam := sendBindReq(roamA, tokA)
	if acks := sendBindAns(roamA, nonceRoam); len(acks) != 1 || !proto.IsGeneveBindAck(acks[0].data[proto.GeneveHeaderLen:]) {
		t.Fatalf("legitimate roaming rebind failed: %+v", acks)
	}
	tt.forward(vni, addrB, makeQUICPkt("b-to-roamA"), writeTo)
	if pkts := popSent(); len(pkts) != 1 || pkts[0].dst.String() != roamA.String() {
		t.Fatalf("B->roamA forward went to %+v, want %s", pkts, roamA)
	}
	tt.forward(vni, cand1, makeQUICPkt("old-cand1"), writeTo)
	if pkts := popSent(); len(pkts) != 0 {
		t.Fatalf("old cand1 was still forwarded after roaming rebind: %+v", pkts)
	}
}
