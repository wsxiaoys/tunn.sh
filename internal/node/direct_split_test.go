package node

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/natlab"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// TestSplitExitRetainsSrflxAndSymmetricDropsIt drives the real dual-STUN
// classifier over natlab and feeds its verdict into srflxCandidate (the exact
// call refreshStun makes): a split-tunnel exit classifies NATSplitExit and
// retains the primary srflx, while a real same-IP symmetric NAT classifies
// NATSymmetric and drops the srflx.
func TestSplitExitRetainsSrflxAndSymmetricDropsIt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("split-exit retains srflx", func(t *testing.T) {
		w := natlab.New(1)
		primary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
		secondary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))
		ep := w.AddSplit("split-node", natlab.Cone)
		defer ep.Close()
		ep.ProxyRoute(secondary)

		legs := []stun.Leg{
			{Server: primary.String(), Addr: net.UDPAddrFromAddrPort(primary)},
			{Server: secondary.String(), Addr: net.UDPAddrFromAddrPort(secondary)},
		}
		res, err := stun.DetectNATDual(ctx, ep, legs, nil, 0)
		if err != nil {
			t.Fatalf("DetectNATDual: %v", err)
		}
		if res.V4.Class != stun.NATSplitExit {
			t.Fatalf("V4.Class = %q, want %q", res.V4.Class, stun.NATSplitExit)
		}
		cand := srflxCandidate(res.V4.Mapped, res.V4.Class == stun.NATSymmetric)
		if cand == nil {
			t.Fatalf("srflxCandidate returned nil for split-exit (mapped=%v)", res.V4.Mapped)
		}
		want := ep.PublicAddr()
		if cand.Type != "srflx" || cand.Host != want.Addr().String() || cand.Port != int(want.Port()) {
			t.Fatalf("srflxCandidate = %+v, want srflx %v", cand, want)
		}
	})

	t.Run("real symmetric drops srflx", func(t *testing.T) {
		w := natlab.New(1)
		primary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
		secondary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))
		ep := w.Add("sym-node", natlab.Symmetric)
		defer ep.Close()

		legs := []stun.Leg{
			{Server: primary.String(), Addr: net.UDPAddrFromAddrPort(primary)},
			{Server: secondary.String(), Addr: net.UDPAddrFromAddrPort(secondary)},
		}
		res, err := stun.DetectNATDual(ctx, ep, legs, nil, 0)
		if err != nil {
			t.Fatalf("DetectNATDual: %v", err)
		}
		if res.V4.Class != stun.NATSymmetric {
			t.Fatalf("V4.Class = %q, want %q", res.V4.Class, stun.NATSymmetric)
		}
		if cand := srflxCandidate(res.V4.Mapped, res.V4.Class == stun.NATSymmetric); cand != nil {
			t.Fatalf("srflxCandidate = %+v, want nil for symmetric NAT", cand)
		}
	})
}

// TestHandleProbeLearnsPrflxAndReachesBack verifies that a valid-token punch
// probe causes the node to learn the observed source address as a prflx
// candidate (at most once per token), answer with a pong, and spray back to
// that observed address — while ignoring invalid tokens and oversized probes.
func TestHandleProbeLearnsPrflxAndReachesBack(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	nodeAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	// Caller punches with no advertised candidates (or stale/proxy ones); its
	// real UDP socket is only revealed when its punch ping reaches the node.
	resp := punch(t, srv, proto.PunchReq{Token: "prflx-1"})
	if !resp.OK {
		t.Fatalf("punch refused: %+v", resp)
	}

	caller, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	cport := caller.LocalAddr().(*net.UDPAddr).Port

	pingPkt := proto.EncodePunchProbe(proto.PunchKindPing, "prflx-1")

	// Caller must receive both the immediate pong and at least one spray ping
	// reaching back to its observed socket address. The probe is re-sent on a
	// short cadence inside a wall-clock budget: the node's UDP read loop can
	// start (or be scheduled) slightly after the first datagram, so a single
	// probe is not reliable. Each valid ping re-answers the pong; the prflx is
	// learned once per token, which is what the assertions below pin.
	var sawPong, sawPing bool
	buf := make([]byte, 1024)
	deadline := time.Now().Add(10 * time.Second)
	for !(sawPong && sawPing) {
		if !time.Now().Before(deadline) {
			t.Fatalf("waiting for pong+ping on observed addr (sawPong=%v sawPing=%v)", sawPong, sawPing)
		}
		if _, err := caller.WriteToUDP(pingPkt, nodeAddr); err != nil {
			t.Fatal(err)
		}
		_ = caller.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, _, err := caller.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			t.Fatalf("waiting for pong+ping on observed addr (sawPong=%v sawPing=%v): %v", sawPong, sawPing, err)
		}
		if !proto.IsPunchProbe(buf[:n]) || proto.PunchToken(buf[:n]) != "prflx-1" {
			continue
		}
		switch proto.PunchKind(buf[:n]) {
		case proto.PunchKindPong:
			sawPong = true
		case proto.PunchKindPing:
			sawPing = true
		}
	}

	readPrflx := func(tok string) (proto.Candidate, bool) {
		dl.punchMu.Lock()
		defer dl.punchMu.Unlock()
		c, ok := dl.punchPrflx[tok]
		return c, ok
	}

	got, ok := readPrflx("prflx-1")
	if !ok {
		t.Fatal("prflx candidate was not learned from valid-token probe")
	}
	if got.Type != "prflx" || got.Host != "127.0.0.1" || got.Port != cport {
		t.Fatalf("prflx = %+v, want prflx 127.0.0.1:%d", got, cport)
	}

	// A second probe for the same token from a different socket must NOT
	// overwrite the learned prflx (added at most once per token), and must stop
	// the prflx spray cleanly.
	other, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.WriteToUDP(proto.EncodePunchProbe(proto.PunchKindPing, "prflx-1"), nodeAddr); err != nil {
		t.Fatal(err)
	}
	eventually(t, time.Second, "spray for token prflx-1 to deregister", func() bool {
		return !sprayRegistered(dl, "prflx-1")
	})
	got2, _ := readPrflx("prflx-1")
	if got2 != got {
		t.Fatalf("second probe overwrote prflx: got %+v, want %+v", got2, got)
	}

	// Invalid token and oversized probe must not learn prflx or draw a reply.
	stranger, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer stranger.Close()
	if _, err := stranger.WriteToUDP(proto.EncodePunchProbe(proto.PunchKindPing, "unknown-tok"), nodeAddr); err != nil {
		t.Fatal(err)
	}
	oversized := proto.EncodePunchProbe(proto.PunchKindPing, strings.Repeat("a", punchTokenMax+8))
	if _, err := stranger.WriteToUDP(oversized, nodeAddr); err != nil {
		t.Fatal(err)
	}
	_ = stranger.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if n, _, err := stranger.ReadFromUDP(buf); err == nil {
		t.Fatalf("stranger received unexpected %d-byte reply", n)
	}
	if _, ok := readPrflx("unknown-tok"); ok {
		t.Fatal("invalid token learned a prflx candidate")
	}
}

// TestLearnPrflxBounded pins the memory bound on punchPrflx: even when more
// than punchTokenMax distinct live tokens send probes, the table stays capped
// at punchTokenMax.
func TestLearnPrflxBounded(t *testing.T) {
	t.Parallel()
	dl := &directLink{
		tokens: newTokenTable(time.Minute, punchTokenMax*2),
	}

	for i := 0; i < punchTokenMax+20; i++ {
		tok := "t-" + strconv.Itoa(i)
		dl.tokens.add(tok)
		addr := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1), Port: 30000 + i}
		dl.learnPrflx(tok, addr)
	}
	dl.punchMu.Lock()
	n := len(dl.punchPrflx)
	dl.punchMu.Unlock()
	if n > punchTokenMax {
		t.Fatalf("len(punchPrflx) = %d, want <= %d", n, punchTokenMax)
	}
}
