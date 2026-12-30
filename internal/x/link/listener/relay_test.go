package listener

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"io"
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

type sentPkt struct {
	data []byte
	dst  net.Addr
}

type relayTableHarness struct {
	t    *testing.T
	tt   *relayTable
	vni  uint32
	mu   sync.Mutex
	sent []sentPkt
}

func newRelayTableHarness(t *testing.T, tt *relayTable, vni uint32) *relayTableHarness {
	t.Helper()
	return &relayTableHarness{t: t, tt: tt, vni: vni}
}

func (h *relayTableHarness) writeTo(p []byte, a net.Addr) (int, error) {
	h.mu.Lock()
	h.sent = append(h.sent, sentPkt{data: append([]byte(nil), p...), dst: a})
	h.mu.Unlock()
	return len(p), nil
}

func (h *relayTableHarness) popSent() []sentPkt {
	h.mu.Lock()
	out := h.sent
	h.sent = nil
	h.mu.Unlock()
	return out
}

func (h *relayTableHarness) makeQUICPkt(payload string) []byte {
	b := make([]byte, link.GeneveHeaderLen+len(payload))
	link.WriteGeneveHeader(b, link.GeneveProtoQUIC, h.vni)
	copy(b[link.GeneveHeaderLen:], payload)
	return b
}

func (h *relayTableHarness) sendBindReq(addr *net.UDPAddr, tok string) [link.GeneveNonceLen]byte {
	h.t.Helper()
	req := link.EncodeGeneveBindReq(h.vni, tok)
	if req == nil {
		h.t.Fatalf("EncodeGeneveBindReq(%d-char) returned nil", len(tok))
	}
	h.tt.handleControl(h.vni, addr, req[link.GeneveHeaderLen:], h.writeTo)
	pkts := h.popSent()
	if len(pkts) != 1 {
		h.t.Fatalf("BindReq from %s drew %d responses, want 1", addr, len(pkts))
	}
	nonce, ok := link.DecodeGeneveBindChallenge(pkts[0].data[link.GeneveHeaderLen:])
	if !ok {
		h.t.Fatalf("response to %s was not BindChallenge", addr)
	}
	return nonce
}

func (h *relayTableHarness) sendBindAns(addr *net.UDPAddr, nonce [link.GeneveNonceLen]byte, tok string) []sentPkt {
	ans := link.EncodeGeneveBindAnswer(h.vni, nonce, tok)
	h.tt.handleControl(h.vni, addr, ans[link.GeneveHeaderLen:], h.writeTo)
	return h.popSent()
}

func (h *relayTableHarness) bindPeer(addr *net.UDPAddr, tok string) {
	h.t.Helper()
	nonce := h.sendBindReq(addr, tok)
	if acks := h.sendBindAns(addr, nonce, tok); len(acks) != 1 || !link.IsGeneveBindAck(acks[0].data[link.GeneveHeaderLen:]) {
		h.t.Fatalf("BindAnswer from %s did not draw BindAck: %+v", addr, acks)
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

	h := newRelayTableHarness(t, tt, vni)
	addrA := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 40001}
	addrB := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 2), Port: 40002}
	spoof := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 99), Port: 55555}

	// Unbound QUIC packet must be dropped (zero forwarded packets).
	if !tt.forward(vni, addrA, h.makeQUICPkt("early"), h.writeTo) {
		t.Fatal("forward did not recognize armed VNI")
	}
	if pkts := h.popSent(); len(pkts) != 0 {
		t.Fatalf("unbound packet was forwarded: %d", len(pkts))
	}

	// Wrong token BindReq must produce no response.
	badReq := link.EncodeGeneveBindReq(vni, "wrong-token")
	tt.handleControl(vni, addrA, badReq[link.GeneveHeaderLen:], h.writeTo)
	if pkts := h.popSent(); len(pkts) != 0 {
		t.Fatalf("wrong-token BindReq drew %d response(s)", len(pkts))
	}

	bindPeer := func(addr *net.UDPAddr, tok string) {
		t.Helper()
		req := link.EncodeGeneveBindReq(vni, tok)
		tt.handleControl(vni, addr, req[link.GeneveHeaderLen:], h.writeTo)
		pkts := h.popSent()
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
		tt.handleControl(vni, spoof, ans[link.GeneveHeaderLen:], h.writeTo)
		if len(h.popSent()) != 0 {
			t.Fatal("spoofed BindAnswer was accepted")
		}
		tt.handleControl(vni, addr, ans[link.GeneveHeaderLen:], h.writeTo)
		acks := h.popSent()
		if len(acks) != 1 || !link.IsGeneveBindAck(acks[0].data[link.GeneveHeaderLen:]) {
			t.Fatalf("BindAnswer did not draw BindAck: %+v", acks)
		}
		if len(acks[0].data) >= len(ans) {
			t.Fatalf("amplification: BindAck=%d >= BindAnswer=%d", len(acks[0].data), len(ans))
		}
	}

	bindPeer(addrA, tokA)
	tt.forward(vni, addrA, h.makeQUICPkt("only-a"), h.writeTo)
	if len(h.popSent()) != 0 {
		t.Fatal("forwarded before partner B bound")
	}

	bindPeer(addrB, tokB)
	pktAB := h.makeQUICPkt("from-A-to-B")
	tt.forward(vni, addrA, pktAB, h.writeTo)
	if pkts := h.popSent(); len(pkts) != 1 || !bytes.Equal(pkts[0].data, pktAB) || pkts[0].dst.String() != addrB.String() {
		t.Fatalf("A->B forward = %+v; want exact packet to %s", pkts, addrB)
	}

	pktBA := h.makeQUICPkt("from-B-to-A")
	tt.forward(vni, addrB, pktBA, h.writeTo)
	if pkts := h.popSent(); len(pkts) != 1 || !bytes.Equal(pkts[0].data, pktBA) || pkts[0].dst.String() != addrA.String() {
		t.Fatalf("B->A forward = %+v; want exact packet to %s", pkts, addrA)
	}

	tt.forward(vni, spoof, h.makeQUICPkt("spoofed"), h.writeTo)
	if len(h.popSent()) != 0 {
		t.Fatal("spoofed QUIC packet was forwarded")
	}

	addrA2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 50001}
	bindPeer(addrA2, tokA)

	tt.forward(vni, addrA, h.makeQUICPkt("old-A"), h.writeTo)
	if len(h.popSent()) != 0 {
		t.Fatal("old address of A was still forwarded after rebind")
	}
	pktA2B := h.makeQUICPkt("from-A2-to-B")
	tt.forward(vni, addrA2, pktA2B, h.writeTo)
	if pkts := h.popSent(); len(pkts) != 1 || !bytes.Equal(pkts[0].data, pktA2B) || pkts[0].dst.String() != addrB.String() {
		t.Fatalf("A2->B forward = %+v", pkts)
	}
	tt.forward(vni, addrB, pktBA, h.writeTo)
	if pkts := h.popSent(); len(pkts) != 1 || pkts[0].dst.String() != addrA2.String() {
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

	h := newRelayTableHarness(t, tt, vni)
	cand1 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41001}
	cand2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41002}
	roamA := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41003}
	addrB := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 20), Port: 42001}

	h.bindPeer(addrB, tokB)

	nonce1 := h.sendBindReq(cand1, tokA)
	nonce2 := h.sendBindReq(cand2, tokA)

	if acks := h.sendBindAns(cand1, nonce1, tokA); len(acks) != 1 || !link.IsGeneveBindAck(acks[0].data[link.GeneveHeaderLen:]) {
		t.Fatalf("cand1 bind failed: %+v", acks)
	}
	if acks := h.sendBindAns(cand2, nonce2, tokA); len(acks) != 0 {
		t.Fatalf("stale race BindAnswer from cand2 drew %d packet(s), want 0", len(acks))
	}
	pkt1 := h.makeQUICPkt("cand1-live")
	tt.forward(vni, cand1, pkt1, h.writeTo)
	if pkts := h.popSent(); len(pkts) != 1 || pkts[0].dst.String() != addrB.String() {
		t.Fatalf("cand1->B forward failed after stale cand2 answer: %+v", pkts)
	}
	pktB := h.makeQUICPkt("b-to-cand1")
	tt.forward(vni, addrB, pktB, h.writeTo)
	if pkts := h.popSent(); len(pkts) != 1 || pkts[0].dst.String() != cand1.String() {
		t.Fatalf("B->cand1 forward went to %+v, want %s", pkts, cand1)
	}

	nonce2Late := h.sendBindReq(cand2, tokA)
	tt.forward(vni, cand1, h.makeQUICPkt("cand1-active-quic"), h.writeTo)
	_ = h.popSent()
	if acks := h.sendBindAns(cand2, nonce2Late, tokA); len(acks) != 0 {
		t.Fatalf("BindAnswer from cand2 while cand1 actively forwarding drew %d packet(s), want 0", len(acks))
	}
	tt.forward(vni, addrB, h.makeQUICPkt("b-still-cand1"), h.writeTo)
	if pkts := h.popSent(); len(pkts) != 1 || pkts[0].dst.String() != cand1.String() {
		t.Fatalf("B->A after active-data rejection went to %+v, want %s", pkts, cand1)
	}

	nonceRoam := h.sendBindReq(roamA, tokA)
	if acks := h.sendBindAns(roamA, nonceRoam, tokA); len(acks) != 1 || !link.IsGeneveBindAck(acks[0].data[link.GeneveHeaderLen:]) {
		t.Fatalf("legitimate roaming rebind failed: %+v", acks)
	}
	tt.forward(vni, addrB, h.makeQUICPkt("b-to-roamA"), h.writeTo)
	if pkts := h.popSent(); len(pkts) != 1 || pkts[0].dst.String() != roamA.String() {
		t.Fatalf("B->roamA forward went to %+v, want %s", pkts, roamA)
	}
	tt.forward(vni, cand1, h.makeQUICPkt("old-cand1"), h.writeTo)
	if pkts := h.popSent(); len(pkts) != 0 {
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

	h := newRelayTableHarness(t, tt, vni)
	h.bindPeer(&net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41001}, tokA)
	h.bindPeer(&net.UDPAddr{IP: net.IPv4(203, 0, 113, 20), Port: 41002}, tokB)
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

	h := newRelayTableHarness(t, tt, vni)
	addrA := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 41001}
	addrB := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 2), Port: 41002}
	stranger := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 49999}

	h.bindPeer(addrA, tokA)
	h.bindPeer(addrB, tokB)
	if tt.activeCount() != 1 {
		t.Fatalf("activeCount = %d, want 1", tt.activeCount())
	}

	// Wrong token or wrong source address must NOT remove the slot.
	tt.handleControl(vni, stranger, link.EncodeGeneveUnbind(vni, tokA)[link.GeneveHeaderLen:], h.writeTo)
	tt.handleControl(vni, addrA, link.EncodeGeneveUnbind(vni, tokB)[link.GeneveHeaderLen:], h.writeTo)
	if sent := h.popSent(); tt.activeCount() != 1 || len(sent) != 0 {
		t.Fatalf("invalid unbind altered table: active=%d sent=%d", tt.activeCount(), len(sent))
	}

	// Valid unbind from bound peerA frees the slot immediately with zero response.
	tt.handleControl(vni, addrA, link.EncodeGeneveUnbind(vni, tokA)[link.GeneveHeaderLen:], h.writeTo)
	if sent := h.popSent(); tt.activeCount() != 0 || len(sent) != 0 {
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
	bh := loopbackPacketConn(t)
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

	bh1 := loopbackPacketConn(t)
	t.Cleanup(func() { _ = bh1.Close() })

	bh2 := loopbackPacketConn(t)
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

	bh := loopbackPacketConn(t)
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
		pc := loopbackPacketConn(t)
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

// TestTargetUnbindIgnoresUnauthenticatedAndLosingConn proves that on target B,
// an unauthenticated or losing sibling QUIC connection sharing the same
// (relay, vni) does NOT send GeneveUnbind when it closes and destroy the live
// authenticated connection's forwarding slot; GeneveUnbind is emitted only when
// the authenticated connection itself closes.
func TestTargetUnbindIgnoresUnauthenticatedAndLosingConn(t *testing.T) {
	t.Parallel()

	const (
		vni      = uint32(0x7788aa)
		tokA     = "caller-bind-tok"
		tokB     = "target-bind-tok"
		punchTok = "one-time-punch-tok"
	)

	bPriv := hostKey(t)
	bPub := bPriv.Public().(ed25519.PublicKey)

	dlB := startListenerCfg(t, Config{
		HostKey: bPriv,
		Stun:    StunConfig{Primary: "off"},
		OnDiagStream: func(_ context.Context, c net.Conn) {
			defer c.Close()
			_, _ = io.Copy(c, c)
		},
	})

	// Minimal relay forwarding GeneveProtoQUIC between A and B while recording
	// every GeneveUnbind received from B.
	relayPC := loopbackPacketConn(t)
	t.Cleanup(func() { _ = relayPC.Close() })
	relayAddr := relayPC.LocalAddr().(*net.UDPAddr)

	unbinds := make(chan string, 8)
	tt := newRelayTable(10*time.Second, 10*time.Second, 8)
	t.Cleanup(tt.Close)
	if _, ok := tt.install(vni, tokA, tokB, nil, nil, 0, 0); !ok {
		t.Fatal("install relay slot")
	}
	go func() {
		buf := make([]byte, 4096)
		writeTo := func(b []byte, dst net.Addr) (int, error) {
			return relayPC.WriteTo(b, dst)
		}
		for {
			n, from, err := relayPC.ReadFrom(buf)
			if err != nil {
				return
			}
			raw := buf[:n]
			et, pktVNI, ok := link.ParseGeneveHeader(raw)
			if !ok || pktVNI != vni {
				continue
			}
			switch et {
			case link.GeneveProtoControl:
				payload := raw[link.GeneveHeaderLen:]
				if len(payload) > 0 && payload[0] == link.GeneveUnbind {
					if tok, ok := link.DecodeGeneveUnbind(payload); ok && tok == tokB {
						select {
						case unbinds <- tok:
						default:
						}
					}
				}
				tt.handleControl(pktVNI, from, payload, writeTo)
			case link.GeneveProtoQUIC:
				tt.forward(pktVNI, from, raw, writeTo)
			}
		}
	}()

	dlB.tokens.add(punchTok)
	dlB.bindRelay(link.RelayControl{
		Role:           "target",
		VNI:            vni,
		Token:          tokB,
		PunchToken:     punchTok,
		BindLifetimeMs: 10000,
		RelayCands: []link.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: relayAddr.Port},
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	callerPC := loopbackPacketConn(t)
	t.Cleanup(func() { _ = callerPC.Close() })
	cl, clCleanup := newGeneveTestClient(t, ctx, callerPC)
	defer clCleanup()

	if err := cl.binder.Bind(ctx, relayAddr, vni, tokA, true); err != nil {
		t.Fatalf("caller Bind: %v", err)
	}

	rAP, _ := geneve.UDPAddrPort(relayAddr)
	gaddr := geneve.NewAddr(rAP, vni)

	// 1. Complete TLS handshakes for the winner and two losing sibling candidates
	// concurrently before any stream consumes the one-time punchTok (matching
	// multi-candidate peer-relay dialing over the same VNI).
	winner, err := cl.relayTr.Dial(ctx, gaddr, directClientTLS3(bPub, punchTok, link.DirectFlagDiag, nil), relayQUICListenerConfig())
	if err != nil {
		t.Fatalf("dial winner: %v", err)
	}
	defer winner.CloseWithError(0, "")
	loserNoStream, err := cl.relayTr.Dial(ctx, gaddr, directClientTLS3(bPub, punchTok, link.DirectFlagDiag, nil), relayQUICListenerConfig())
	if err != nil {
		t.Fatalf("dial loserNoStream: %v", err)
	}
	loserDupTok, err := cl.relayTr.Dial(ctx, gaddr, directClientTLS3(bPub, punchTok, link.DirectFlagDiag, nil), relayQUICListenerConfig())
	if err != nil {
		t.Fatalf("dial loserDupTok: %v", err)
	}

	// Authenticate the winning connection (opens stream and consumes punchTok).
	stWin, err := winner.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open winner stream: %v", err)
	}
	if err := echoPing(stWin, []byte("hello")); err != nil {
		t.Fatalf("winner initial echoPing: %v", err)
	}

	// 2. Close loserNoStream without opening a stream (AcceptStream error on B).
	_ = loserNoStream.CloseWithError(0, "aborted")

	// 3. Open a stream on loserDupTok after punchTok is already consumed (fails tokens.use on B).
	if stLose, err := loserDupTok.OpenStreamSync(ctx); err == nil {
		_, _ = stLose.Write([]byte("x"))
		var b [1]byte
		_, _ = stLose.Read(b[:])
	}
	_ = loserDupTok.CloseWithError(0, "done")

	// Neither losing sibling may have emitted GeneveUnbind, and winner must stay live.
	select {
	case tok := <-unbinds:
		t.Fatalf("unauthenticated/losing sibling emitted premature GeneveUnbind(%q)", tok)
	case <-time.After(150 * time.Millisecond):
	}
	if err := echoPing(stWin, []byte("still-alive")); err != nil {
		t.Fatalf("winner broke after losing siblings closed: %v", err)
	}

	// 4. Closing the authenticated winner MUST emit GeneveUnbind(tokB).
	_ = stWin.Close()
	_ = winner.CloseWithError(0, "")
	select {
	case tok := <-unbinds:
		if tok != tokB {
			t.Fatalf("GeneveUnbind token = %q, want %q", tok, tokB)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for GeneveUnbind after authenticated winner closed")
	}
}

func TestRelayTableBindReqRetryReusesUnexpiredChallenge(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tt := newRelayTable(30*time.Second, 60*time.Second, 8)
		defer tt.Close()

		const vni = uint32(0x8899aa)
		tokA := "0123456789abcdef0123456789abcdef"
		tokB := "fedcba9876543210fedcba9876543210"
		if _, ok := tt.install(vni, tokA, tokB, nil, nil, 0, 0); !ok {
			t.Fatal("install failed")
		}

		h := newRelayTableHarness(t, tt, vni)
		addrA := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41001}
		addrA2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 41002}
		addrB := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 20), Port: 42001}
		h.bindPeer(addrB, tokB)

		// A BindReq retry from the same (addr, side) before BindAnswer arrives
		// (common whenever client<->relay RTT > bindInitialBackoff) must reuse
		// the unexpired challenge nonce rather than invalidating the in-flight
		// BindAnswer and dropping pipelined QUIC Initial packets.
		nonce1 := h.sendBindReq(addrA, tokA)
		time.Sleep(25 * time.Millisecond)
		nonce2 := h.sendBindReq(addrA, tokA)
		if nonce2 != nonce1 {
			t.Fatalf("BindReq retry issued new nonce %x, want reused %x", nonce2, nonce1)
		}
		if acks := h.sendBindAns(addrA, nonce1, tokA); len(acks) != 1 || !link.IsGeneveBindAck(acks[0].data[link.GeneveHeaderLen:]) {
			t.Fatalf("BindAnswer for first challenge after BindReq retry failed: %+v", acks)
		}
		pkt := h.makeQUICPkt("pipelined-initial")
		tt.forward(vni, addrA, pkt, h.writeTo)
		if pkts := h.popSent(); len(pkts) != 1 || !bytes.Equal(pkts[0].data, pkt) || pkts[0].dst.String() != addrB.String() {
			t.Fatalf("pipelined QUIC packet after BindAnswer = %+v, want forwarded to %s", pkts, addrB)
		}

		// Once dataSeq advances, a subsequent BindReq from another candidate
		// must NOT reuse the pre-data challenge nonce (it needs a fresh anchor).
		nonceCand := h.sendBindReq(addrA2, tokA)
		tt.forward(vni, addrA, h.makeQUICPkt("active-data"), h.writeTo)
		_ = h.popSent()
		nonceCandFresh := h.sendBindReq(addrA2, tokA)
		if nonceCandFresh == nonceCand {
			t.Fatalf("BindReq after dataSeq advance reused stale nonce %x", nonceCand)
		}
		if acks := h.sendBindAns(addrA2, nonceCand, tokA); len(acks) != 0 {
			t.Fatalf("stale pre-data nonce unexpectedly accepted: %+v", acks)
		}

		// After challenge TTL expires, BindReq must rotate to a fresh nonce.
		time.Sleep(relayChallengeTTL + time.Second)
		nonceAfterExp := h.sendBindReq(addrA2, tokA)
		if nonceAfterExp == nonceCandFresh {
			t.Fatalf("BindReq after challenge expiry reused expired nonce %x", nonceCandFresh)
		}
		if acks := h.sendBindAns(addrA2, nonceCandFresh, tokA); len(acks) != 0 {
			t.Fatalf("expired nonce unexpectedly accepted: %+v", acks)
		}
	})
}
