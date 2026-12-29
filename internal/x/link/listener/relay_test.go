package listener

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
)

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
		b := make([]byte, link.GeneveHeaderLen+len(payload))
		link.WriteGeneveHeader(b, link.GeneveProtoQUIC, vni)
		copy(b[link.GeneveHeaderLen:], payload)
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
	badReq := link.EncodeGeneveBindReq(vni, "wrong-token")
	tt.handleControl(vni, addrA, badReq[link.GeneveHeaderLen:], writeTo)
	if pkts := popSent(); len(pkts) != 0 {
		t.Fatalf("wrong-token BindReq drew %d response(s)", len(pkts))
	}

	bindPeer := func(addr *net.UDPAddr, tok string) {
		t.Helper()
		req := link.EncodeGeneveBindReq(vni, tok)
		tt.handleControl(vni, addr, req[link.GeneveHeaderLen:], writeTo)
		pkts := popSent()
		if len(pkts) != 1 {
			t.Fatalf("BindReq drew %d responses; want 1", len(pkts))
		}
		if len(pkts[0].data) >= len(req) {
			t.Fatalf("amplification: BindChallenge=%d >= BindReq=%d", len(pkts[0].data), len(req))
		}
		nonce, ok := link.DecodeGeneveBindChallenge(pkts[0].data[link.GeneveHeaderLen:])
		if !ok {
			t.Fatalf("response was not BindChallenge")
		}
		ans := link.EncodeGeneveBindAnswer(vni, nonce, tok)
		tt.handleControl(vni, spoof, ans[link.GeneveHeaderLen:], writeTo)
		if len(popSent()) != 0 {
			t.Fatal("spoofed BindAnswer was accepted")
		}
		tt.handleControl(vni, addr, ans[link.GeneveHeaderLen:], writeTo)
		acks := popSent()
		if len(acks) != 1 || !link.IsGeneveBindAck(acks[0].data[link.GeneveHeaderLen:]) {
			t.Fatalf("BindAnswer did not draw BindAck: %+v", acks)
		}
		if len(acks[0].data) >= len(ans) {
			t.Fatalf("amplification: BindAck=%d >= BindAnswer=%d", len(acks[0].data), len(ans))
		}
	}

	bindPeer(addrA, tokA)
	tt.forward(vni, addrA, makeQUICPkt("only-a"), writeTo)
	if len(popSent()) != 0 {
		t.Fatal("forwarded before partner B bound")
	}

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

	tt.forward(vni, spoof, makeQUICPkt("spoofed"), writeTo)
	if len(popSent()) != 0 {
		t.Fatal("spoofed QUIC packet was forwarded")
	}

	addrA2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 50001}
	bindPeer(addrA2, tokA)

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

func TestRelaySlotLifetimes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tt := newRelayTable(80*time.Millisecond, 150*time.Millisecond, 8)
		defer tt.Close()

		if _, ok := tt.install(1, "expA", "expB", nil, nil, 0, 0); !ok {
			t.Fatal("install unbound slot")
		}
		if got := tt.activeCount(); got != 1 {
			t.Fatalf("activeCount = %d; want 1", got)
		}
		eventually(t, 2*time.Second, "unbound slot to expire", func() bool {
			return tt.activeCount() == 0
		})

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
			req := link.EncodeGeneveBindReq(2, tok)
			tt.handleControl(2, addr, req[link.GeneveHeaderLen:], capWrite)
			nonce, _ := link.DecodeGeneveBindChallenge(chal[link.GeneveHeaderLen:])
			ans := link.EncodeGeneveBindAnswer(2, nonce, tok)
			tt.handleControl(2, addr, ans[link.GeneveHeaderLen:], noopWrite)
		}
		bindFast(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10001}, "stA")
		bindFast(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10002}, "stB")

		time.Sleep(90 * time.Millisecond)
		synctest.Wait()
		if got := tt.activeCount(); got != 1 {
			t.Fatalf("bound slot expired at BindLifetime: activeCount = %d", got)
		}
		eventually(t, 2*time.Second, "idle bound slot to expire", func() bool {
			return tt.activeCount() == 0
		})
	})
}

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
	if _, ok := tt.install(link.GeneveMaxVNI+1, "x1", "x2", nil, nil, 0, 0); ok {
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

func TestHandleRelayBusyAndCleanup(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	dl.relays.max = 2

	var cleanups []func()
	for i, toks := range [][2]string{{"p1", "p2"}, {"q1", "q2"}} {
		resp, cleanup := dl.HandleRelay(t.Context(), link.RelayControl{Role: "relay", VNI: uint32(i + 1), TokenA: toks[0], TokenB: toks[1]})
		if !resp.OK {
			t.Fatalf("arm %v refused: %+v", toks, resp)
		}
		cleanups = append(cleanups, cleanup)
	}
	resp, _ := dl.HandleRelay(t.Context(), link.RelayControl{Role: "relay", VNI: 3, TokenA: "r1", TokenB: "r2"})
	if resp.OK || resp.Error != "relay busy" {
		t.Fatalf("full table resp = %+v, want relay busy", resp)
	}
	// Invoking cleanup removes the slot (preserving orphan-slot cleanup on write failure).
	cleanups[0]()
	if got := dl.relays.activeCount(); got != 1 {
		t.Fatalf("activeCount after cleanup = %d, want 1", got)
	}
}

func TestHandleRelayRoles(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	if resp, _ := dl.HandleRelay(t.Context(), link.RelayControl{Role: "relay", VNI: 77, TokenA: "sa", TokenB: "sb"}); !resp.OK {
		t.Fatalf("relay arm refused: %+v", resp)
	}
	if !dl.relays.valid("sa") || !dl.relays.valid("sb") {
		t.Fatal("relay tokens were not armed")
	}
	if resp, _ := dl.HandleRelay(t.Context(), link.RelayControl{Role: "target", VNI: 0, Token: "t", PunchToken: "p"}); resp.OK {
		t.Fatalf("VNI=0 target request was accepted: %+v", resp)
	}
	if resp, _ := dl.HandleRelay(t.Context(), link.RelayControl{Role: "target", VNI: 77, Token: "t"}); resp.OK {
		t.Fatalf("missing PunchToken target request was accepted: %+v", resp)
	}
	if resp, cleanup := dl.HandleRelay(t.Context(), link.RelayControl{Role: "target", VNI: 77, Token: "t", PunchToken: "punch77"}); !resp.OK || cleanup == nil {
		t.Fatalf("a valid target request was refused or returned no bind cleanup: %+v", resp)
	} else {
		cleanup() // aborts the in-flight bind on a failed RelayControlResp write
	}
	if !dl.tokens.valid("punch77") {
		t.Fatal("target PunchToken was not admitted into tokenTable")
	}
	if resp, _ := dl.HandleRelay(t.Context(), link.RelayControl{Role: "nope"}); resp.OK {
		t.Fatal("an unknown role was accepted")
	}
}

func TestHandleRelayDisabledPeerRelayAllowsTarget(t *testing.T) {
	t.Parallel()
	dl, err := New(Config{
		HostKey:          hostKey(t),
		Stun:             StunConfig{Primary: "off"},
		DisablePeerRelay: true,
		DisableExit:      true,
		DisableMDNS:      true,
		DisableResume:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dl.Close() })

	if resp, _ := dl.HandleRelay(t.Context(), link.RelayControl{Role: "relay", VNI: 77, TokenA: "sa", TokenB: "sb"}); resp.OK || resp.Error != "relay disabled" {
		t.Fatalf("Role=relay with DisablePeerRelay=true = %+v; want {OK:false Error:relay disabled}", resp)
	}
	if resp, cleanup := dl.HandleRelay(t.Context(), link.RelayControl{Role: "target", VNI: 77, Token: "tb", PunchToken: "punch-no-relay"}); !resp.OK || cleanup == nil {
		t.Fatalf("Role=target with DisablePeerRelay=true = %+v; want OK=true", resp)
	} else {
		cleanup()
	}
	if !dl.tokens.valid("punch-no-relay") {
		t.Fatal("target PunchToken was not admitted into tokenTable when DisablePeerRelay=true")
	}
}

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
				req := link.EncodeGeneveBindReq(vni, tokA)
				tt.handleControl(vni, addr, req[link.GeneveHeaderLen:], capWrite)
				if len(chal) >= link.GeneveHeaderLen {
					if nonce, ok := link.DecodeGeneveBindChallenge(chal[link.GeneveHeaderLen:]); ok {
						ans := link.EncodeGeneveBindAnswer(vni, nonce, tokA)
						tt.handleControl(vni, addr, ans[link.GeneveHeaderLen:], noopWrite)
					}
				}
				pkt := make([]byte, link.GeneveHeaderLen+16)
				link.WriteGeneveHeader(pkt, link.GeneveProtoQUIC, vni)
				tt.forward(vni, addr, pkt, noopWrite)
			}
		}()
		go func() {
			defer wg.Done()
			addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(30000 + vni)}
			for j := 0; j < 20; j++ {
				pkt := make([]byte, link.GeneveHeaderLen+16)
				link.WriteGeneveHeader(pkt, link.GeneveProtoQUIC, vni)
				tt.forward(vni, addr, pkt, noopWrite)
				_ = tt.activeCount()
				_ = geneve.NewAddr(net.UDPAddrFromAddrPort(addr.AddrPort()).AddrPort(), vni)
			}
		}()
	}
	wg.Wait()
}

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
		et, gotVNI, ok := link.ParseGeneveHeader(p)
		if !ok || et != link.GeneveProtoControl || gotVNI != vni {
			return len(p), nil
		}
		payload := append([]byte(nil), p[link.GeneveHeaderLen:]...)
		if link.IsGeneveBindAck(payload) && ackCount.Add(1) == 1 {
			return len(p), nil
		}
		go binder.HandleControl(vni, relayAddr, payload)
		return len(p), nil
	}
	peerWrite := func(p []byte, _ net.Addr) (int, error) {
		et, gotVNI, ok := link.ParseGeneveHeader(p)
		if !ok || et != link.GeneveProtoControl || gotVNI != vni {
			return len(p), nil
		}
		payload := append([]byte(nil), p[link.GeneveHeaderLen:]...)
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
		b := make([]byte, link.GeneveHeaderLen+len(payload))
		link.WriteGeneveHeader(b, link.GeneveProtoQUIC, vni)
		copy(b[link.GeneveHeaderLen:], payload)
		return b
	}
	sendBindReq := func(addr *net.UDPAddr, tok string) [link.GeneveNonceLen]byte {
		t.Helper()
		req := link.EncodeGeneveBindReq(vni, tok)
		tt.handleControl(vni, addr, req[link.GeneveHeaderLen:], writeTo)
		pkts := popSent()
		if len(pkts) != 1 {
			t.Fatalf("BindReq from %s drew %d responses, want 1", addr, len(pkts))
		}
		nonce, ok := link.DecodeGeneveBindChallenge(pkts[0].data[link.GeneveHeaderLen:])
		if !ok {
			t.Fatalf("response to %s was not BindChallenge", addr)
		}
		return nonce
	}
	sendBindAns := func(addr *net.UDPAddr, nonce [link.GeneveNonceLen]byte, tok string) []sentPkt {
		ans := link.EncodeGeneveBindAnswer(vni, nonce, tok)
		tt.handleControl(vni, addr, ans[link.GeneveHeaderLen:], writeTo)
		return popSent()
	}

	cand1 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41001}
	cand2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41002}
	roamA := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41003}
	addrB := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 20), Port: 42001}

	nonceB := sendBindReq(addrB, tokB)
	if acks := sendBindAns(addrB, nonceB, tokB); len(acks) != 1 || !link.IsGeneveBindAck(acks[0].data[link.GeneveHeaderLen:]) {
		t.Fatalf("B bind failed: %+v", acks)
	}

	nonce1 := sendBindReq(cand1, tokA)
	nonce2 := sendBindReq(cand2, tokA)

	if acks := sendBindAns(cand1, nonce1, tokA); len(acks) != 1 || !link.IsGeneveBindAck(acks[0].data[link.GeneveHeaderLen:]) {
		t.Fatalf("cand1 bind failed: %+v", acks)
	}
	if acks := sendBindAns(cand2, nonce2, tokA); len(acks) != 0 {
		t.Fatalf("stale race BindAnswer from cand2 drew %d packet(s), want 0", len(acks))
	}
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

	nonce2Late := sendBindReq(cand2, tokA)
	tt.forward(vni, cand1, makeQUICPkt("cand1-active-quic"), writeTo)
	_ = popSent()
	if acks := sendBindAns(cand2, nonce2Late, tokA); len(acks) != 0 {
		t.Fatalf("BindAnswer from cand2 while cand1 actively forwarding drew %d packet(s), want 0", len(acks))
	}
	tt.forward(vni, addrB, makeQUICPkt("b-still-cand1"), writeTo)
	if pkts := popSent(); len(pkts) != 1 || pkts[0].dst.String() != cand1.String() {
		t.Fatalf("B->A after active-data rejection went to %+v, want %s", pkts, cand1)
	}

	nonceRoam := sendBindReq(roamA, tokA)
	if acks := sendBindAns(roamA, nonceRoam, tokA); len(acks) != 1 || !link.IsGeneveBindAck(acks[0].data[link.GeneveHeaderLen:]) {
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

func TestRelayTableInstallAndBindLongTokens(t *testing.T) {
	t.Parallel()
	tt := newRelayTable(5*time.Second, 10*time.Second, 8)
	defer tt.Close()

	const vni = uint32(0x445566)
	tokA := strings.Repeat("a", 108)
	tokB := strings.Repeat("b", 108)

	// 256-char token is rejected.
	if _, ok := tt.install(vni, strings.Repeat("x", link.GeneveMaxTokenLen+1), tokB, nil, nil, 0, 0); ok {
		t.Fatal("install accepted tokA > GeneveMaxTokenLen")
	}
	if _, ok := tt.install(vni, tokA, strings.Repeat("y", link.GeneveMaxTokenLen+1), nil, nil, 0, 0); ok {
		t.Fatal("install accepted tokB > GeneveMaxTokenLen")
	}

	// 108-char tokens install and complete the full 3-way bind.
	if _, ok := tt.install(vni, tokA, tokB, nil, nil, 0, 0); !ok {
		t.Fatal("install with 108-char tokens failed")
	}

	var (
		mu   sync.Mutex
		sent [][]byte
	)
	writeTo := func(p []byte, _ net.Addr) (int, error) {
		mu.Lock()
		sent = append(sent, append([]byte(nil), p...))
		mu.Unlock()
		return len(p), nil
	}
	popSent := func() [][]byte {
		mu.Lock()
		out := sent
		sent = nil
		mu.Unlock()
		return out
	}

	addrA := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41001}
	addrB := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 20), Port: 41002}

	for _, peer := range []struct {
		addr *net.UDPAddr
		tok  string
	}{
		{addrA, tokA},
		{addrB, tokB},
	} {
		req := link.EncodeGeneveBindReq(vni, peer.tok)
		if req == nil {
			t.Fatalf("EncodeGeneveBindReq(%d-char) returned nil", len(peer.tok))
		}
		tt.handleControl(vni, peer.addr, req[link.GeneveHeaderLen:], writeTo)
		pkts := popSent()
		if len(pkts) != 1 {
			t.Fatalf("BindReq drew %d responses; want 1", len(pkts))
		}
		nonce, ok := link.DecodeGeneveBindChallenge(pkts[0][link.GeneveHeaderLen:])
		if !ok {
			t.Fatal("response was not BindChallenge")
		}
		ans := link.EncodeGeneveBindAnswer(vni, nonce, peer.tok)
		tt.handleControl(vni, peer.addr, ans[link.GeneveHeaderLen:], writeTo)
		acks := popSent()
		if len(acks) != 1 || !link.IsGeneveBindAck(acks[0][link.GeneveHeaderLen:]) {
			t.Fatalf("BindAnswer did not draw BindAck: %d packet(s)", len(acks))
		}
	}
}

func TestRelayTableGeneveUnbindFreesSlotImmediately(t *testing.T) {
	t.Parallel()
	tt := newRelayTable(5*time.Second, 10*time.Minute, 8)
	defer tt.Close()

	const vni = uint32(0x556677)
	tokA := "0123456789abcdef0123456789abcdef"
	tokB := "fedcba9876543210fedcba9876543210"
	if _, ok := tt.install(vni, tokA, tokB, nil, nil, 0, 0); !ok {
		t.Fatal("install failed")
	}

	var sent [][]byte
	writeTo := func(p []byte, _ net.Addr) (int, error) {
		sent = append(sent, append([]byte(nil), p...))
		return len(p), nil
	}
	addrA := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 41001}
	addrB := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 2), Port: 41002}
	stranger := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 49999}

	for _, peer := range []struct {
		addr *net.UDPAddr
		tok  string
	}{{addrA, tokA}, {addrB, tokB}} {
		sent = nil
		req := link.EncodeGeneveBindReq(vni, peer.tok)
		tt.handleControl(vni, peer.addr, req[link.GeneveHeaderLen:], writeTo)
		nonce, _ := link.DecodeGeneveBindChallenge(sent[0][link.GeneveHeaderLen:])
		sent = nil
		ans := link.EncodeGeneveBindAnswer(vni, nonce, peer.tok)
		tt.handleControl(vni, peer.addr, ans[link.GeneveHeaderLen:], writeTo)
	}
	if tt.activeCount() != 1 {
		t.Fatalf("activeCount = %d, want 1", tt.activeCount())
	}

	// Wrong token or wrong source address must NOT remove the slot.
	sent = nil
	tt.handleControl(vni, stranger, link.EncodeGeneveUnbind(vni, tokA)[link.GeneveHeaderLen:], writeTo)
	tt.handleControl(vni, addrA, link.EncodeGeneveUnbind(vni, tokB)[link.GeneveHeaderLen:], writeTo)
	if tt.activeCount() != 1 || len(sent) != 0 {
		t.Fatalf("invalid unbind altered table: active=%d sent=%d", tt.activeCount(), len(sent))
	}

	// Valid unbind from bound peerA frees the slot immediately with zero response.
	tt.handleControl(vni, addrA, link.EncodeGeneveUnbind(vni, tokA)[link.GeneveHeaderLen:], writeTo)
	if tt.activeCount() != 0 || len(sent) != 0 {
		t.Fatalf("after valid unbind: active=%d sent=%d, want 0, 0", tt.activeCount(), len(sent))
	}
}

const (
	relayBindAnchorWait = 15 * time.Second
	relayCancelWait     = 5 * time.Second
)

// A winning Geneve bind cancels losing candidates promptly: a blackholed
// candidate does not stall bindRelay until BindLifetimeMs once a live relay
// candidate answers BindAck.
func TestBindRelayCancelsStalledLoserOnWin(t *testing.T) {
	t.Parallel()
	dlR := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	dlB := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	const vni = uint32(0x556677)
	slot, ok := dlR.relays.install(vni, "cancelA", "cancelB", nil, nil, 0, 0)
	if !ok {
		t.Fatal("install relay slot")
	}

	// Blackhole UDP port: never responds to BindReq.
	bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh.Close() })

	ctrl := link.RelayControl{
		Role:           "target",
		VNI:            vni,
		Token:          "cancelB",
		PunchToken:     "cancelPunch",
		BindLifetimeMs: 15000,
		RelayCands: []link.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port},
			{Type: "host", Host: "127.0.0.1", Port: dlR.port},
		},
	}

	done := make(chan struct{})
	go func() {
		dlB.bindRelay(ctrl)
		close(done)
	}()

	// Event anchor: wait until the live candidate has actually bound on dlR
	// (or bindRelay has already returned after binding) before starting the
	// promptness budget for cancelling the blackholed loser.
	anchorDeadline := time.Now().Add(relayBindAnchorWait)
	var boundAt time.Time
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
waitAnchor:
	for {
		select {
		case <-done:
			slot.mu.RLock()
			bound := slot.boundB
			slot.mu.RUnlock()
			if !bound {
				t.Fatal("bindRelay returned before live candidate bound")
			}
			break waitAnchor
		case <-ticker.C:
			slot.mu.RLock()
			bound := slot.boundB
			slot.mu.RUnlock()
			if bound {
				boundAt = time.Now()
				break waitAnchor
			}
			if time.Now().After(anchorDeadline) {
				t.Fatal("live candidate never bound on relay slot")
			}
		}
	}

	select {
	case <-done:
		if !boundAt.IsZero() && time.Since(boundAt) > relayCancelWait {
			t.Fatalf("bindRelay took %v after live candidate bound (limit %v)", time.Since(boundAt), relayCancelWait)
		}
	case <-time.After(relayCancelWait):
		t.Fatal("bindRelay did not return promptly after live candidate bound")
	}
}

// Mutation guard: with no live candidate (both candidates blackholed),
// bindRelay must wait out BindLifetimeMs rather than returning early on the
// cancellation path.
func TestBindRelayWaitsLifetimeWithoutLiveWinner(t *testing.T) {
	t.Parallel()
	dlB := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	bh1, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh1.Close() })

	bh2, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh2.Close() })

	const lifetime = 1500 * time.Millisecond
	ctrl := link.RelayControl{
		Role:           "target",
		VNI:            0x667788,
		Token:          "noWinTok",
		PunchToken:     "noWinPunch",
		BindLifetimeMs: int(lifetime.Milliseconds()),
		RelayCands: []link.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: bh1.LocalAddr().(*net.UDPAddr).Port},
			{Type: "host", Host: "127.0.0.1", Port: bh2.LocalAddr().(*net.UDPAddr).Port},
		},
	}

	start := time.Now()
	done := make(chan struct{})
	go func() {
		dlB.bindRelay(ctrl)
		close(done)
	}()

	// Wait for at least one probe on bh1 so bindRelay is actively in-flight.
	_ = bh1.SetReadDeadline(time.Now().Add(5 * time.Second))
	var probeBuf [256]byte
	if _, _, err := bh1.ReadFrom(probeBuf[:]); err != nil {
		t.Fatalf("blackhole never received bind probe: %v", err)
	}

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed < lifetime-50*time.Millisecond {
			t.Fatalf("bindRelay returned before BindLifetimeMs (%v < %v)", elapsed, lifetime)
		}
	case <-time.After(relayCancelWait):
		t.Fatalf("bindRelay did not return after BindLifetimeMs (%v)", lifetime)
	}
}

// Closing the direct link aborts an in-flight bindRelay promptly instead of
// leaving it blocked until BindLifetimeMs.
func TestBindRelayShutdownAbortsInFlight(t *testing.T) {
	t.Parallel()
	dlB := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh.Close() })

	ctrl := link.RelayControl{
		Role:           "target",
		VNI:            0x778899,
		Token:          "shutTok",
		PunchToken:     "shutPunch",
		BindLifetimeMs: 15000,
		RelayCands:     []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port}},
	}
	done := make(chan struct{})
	go func() {
		dlB.bindRelay(ctrl)
		close(done)
	}()

	// Wait until the first bind probe actually lands on bh, proving bindRelay is
	// actively in-flight before closing dlB.
	_ = bh.SetReadDeadline(time.Now().Add(2 * time.Second))
	var probeBuf [256]byte
	if _, _, err := bh.ReadFrom(probeBuf[:]); err != nil {
		t.Fatalf("blackhole never received bind probe: %v", err)
	}
	_ = dlB.Close()
	select {
	case <-done:
	case <-time.After(relayCancelWait):
		t.Fatal("bindRelay did not abort on shutdown promptly")
	}
}

// TestBindRelayCtxMultiCandidateDoesNotSelfUnbind proves that when multiple
// relay candidates in bindRelayCtx reach the same relay VNI (e.g. LAN + WAN
// hairpin), the second candidate completing Bind does NOT send GeneveUnbind
// and destroy the winning VNI slot.
func TestBindRelayCtxMultiCandidateDoesNotSelfUnbind(t *testing.T) {
	t.Parallel()
	dlB := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	const vni = uint32(0x667788)
	const bindTok = "target-multi-cand"

	unbinds := make(chan string, 8)
	var fixedNonce [link.GeneveNonceLen]byte
	copy(fixedNonce[:], []byte("fedcba9876543210"))

	startFakeRelay := func() int {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		go func() {
			buf := make([]byte, 2048)
			for {
				n, from, err := pc.ReadFromUDP(buf)
				if err != nil {
					return
				}
				proto, pktVNI, ok := link.ParseGeneveHeader(buf[:n])
				if !ok || proto != link.GeneveProtoControl || pktVNI != vni {
					continue
				}
				payload := buf[link.GeneveHeaderLen:n]
				if len(payload) == 0 {
					continue
				}
				switch payload[0] {
				case link.GeneveBindReq:
					if chal := link.EncodeGeneveBindChallenge(vni, fixedNonce); chal != nil {
						_, _ = pc.WriteToUDP(chal, from)
					}
				case link.GeneveBindAnswer:
					if ack := link.EncodeGeneveBindAck(vni); ack != nil {
						_, _ = pc.WriteToUDP(ack, from)
					}
				case link.GeneveUnbind:
					if tok, ok := link.DecodeGeneveUnbind(payload); ok {
						select {
						case unbinds <- tok:
						default:
						}
					}
				}
			}
		}()
		return pc.LocalAddr().(*net.UDPAddr).Port
	}

	port1 := startFakeRelay()
	port2 := startFakeRelay()

	dlB.bindRelay(link.RelayControl{
		Role:           "target",
		VNI:            vni,
		Token:          bindTok,
		PunchToken:     "target-punch",
		BindLifetimeMs: 5000,
		RelayCands: []link.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: port1},
			{Type: "host", Host: "127.0.0.1", Port: port2},
		},
	})

	select {
	case tok := <-unbinds:
		t.Fatalf("bindRelayCtx emitted unexpected GeneveUnbind(%q) for sibling candidate", tok)
	case <-time.After(150 * time.Millisecond):
	}
}
