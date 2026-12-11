package stun

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"
)

// localAddrPort is the netip.AddrPort the socket is bound to.
func localAddrPort(t *testing.T, pc net.PacketConn) netip.AddrPort {
	t.Helper()
	ua, ok := pc.LocalAddr().(*net.UDPAddr)
	if !ok {
		t.Fatalf("local addr %T, want *net.UDPAddr", pc.LocalAddr())
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	if !ok {
		t.Fatalf("bad local IP %v", ua.IP)
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port))
}

// startServe runs the real Serve on a loopback UDP socket and returns its
// address. The socket and the server are torn down with the test.
func startServe(t *testing.T, ctx context.Context) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() { _ = Serve(ctx, pc) }()
	return pc.LocalAddr().(*net.UDPAddr)
}

// startResponder runs a scripted STUN responder on a loopback socket: reply
// maps a received datagram to the datagrams to send back. It models a STUN
// server whose observed mapping the test controls (a real NAT rewrite).
func startResponder(t *testing.T, reply func(req []byte) [][]byte) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, maxDatagram)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			for _, r := range reply(append([]byte(nil), buf[:n]...)) {
				_, _ = pc.WriteTo(r, from)
			}
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr)
}

// fixedReply answers with a Binding Success Response reporting fixed as the
// peer's mapping, whatever the real source address. When wrongFirst is set it
// first sends a reply tagged with a different transaction ID, to prove a client
// ignores a stale/spoofed datagram.
func fixedReply(fixed netip.AddrPort, wrongFirst bool) func([]byte) [][]byte {
	return func(req []byte) [][]byte {
		msg, err := Decode(req)
		if err != nil || msg.Type != BindingRequest {
			return nil
		}
		var out [][]byte
		if wrongFirst {
			bad := msg.TransactionID
			bad[0] ^= 0xff
			out = append(out, EncodeBindingResponse(bad, netip.MustParseAddrPort("127.0.0.1:1")))
		}
		out = append(out, EncodeBindingResponse(msg.TransactionID, fixed))
		return out
	}
}

func clientSocket(t *testing.T) net.PacketConn {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	return pc
}

// blackholeAddr is a bound UDP socket that never replies — a STUN server that is
// reachable but silent (as if replies were dropped in the path).
func blackholeAddr(t *testing.T) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	return pc.LocalAddr().(*net.UDPAddr)
}

// startDelayedResponder runs a scripted STUN responder that answers every
// request reporting fixed, but only after delay — modelling a high-RTT WAN
// server. It replies from its own goroutine so a slow answer does not stall the
// read loop or a second request.
func startDelayedResponder(t *testing.T, delay time.Duration, fixed netip.AddrPort) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, maxDatagram)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			req := append([]byte(nil), buf[:n]...)
			go func() {
				time.Sleep(delay)
				msg, err := Decode(req)
				if err != nil || msg.Type != BindingRequest {
					return
				}
				_, _ = pc.WriteTo(EncodeBindingResponse(msg.TransactionID, fixed), from)
			}()
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr)
}

// TestServeAndBindLoopback is the end-to-end path: a real Serve socket answers
// a real Bind, and on loopback the mapped address is the client's own socket —
// the server-reflexive address, here with nothing in between.
func TestServeAndBindLoopback(t *testing.T) {
	t.Parallel()
	srv := startServe(t, t.Context())
	pc := clientSocket(t)

	mapped, err := Bind(t.Context(), pc, srv)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if want := localAddrPort(t, pc); mapped != want {
		t.Errorf("mapped = %s, want %s (the client's own address)", mapped, want)
	}
}

// TestServeIgnoresJunk: garbage, a TURN ChannelData datagram (leading bits 01)
// and a wrong-cookie STUN-shaped packet must not crash or stall the server — a
// valid Bind after them still succeeds.
func TestServeIgnoresJunk(t *testing.T) {
	t.Parallel()
	srv := startServe(t, t.Context())
	pc := clientSocket(t)

	junk := [][]byte{
		[]byte("hello, not stun at all"),
		{0x40, 0x00, 0x00, 0x00, 0x21, 0x12, 0xa4, 0x42, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, // 01 bits
		{0x00, 0x01, 0x00, 0x00, 0xde, 0xad, 0xbe, 0xef, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, // bad cookie
		{0x00}, // short
	}
	for _, j := range junk {
		if _, err := pc.WriteTo(j, srv); err != nil {
			t.Fatalf("write junk: %v", err)
		}
	}
	if mapped, err := Bind(t.Context(), pc, srv); err != nil {
		t.Fatalf("Bind after junk: %v", err)
	} else if want := localAddrPort(t, pc); mapped != want {
		t.Errorf("mapped = %s, want %s", mapped, want)
	}
}

// TestBindIgnoresWrongTransactionID: a reply tagged with the wrong ID is
// skipped, and the correct reply that follows still resolves.
func TestBindIgnoresWrongTransactionID(t *testing.T) {
	t.Parallel()
	want := netip.MustParseAddrPort("198.51.100.7:54321")
	srv := startResponder(t, fixedReply(want, true))
	pc := clientSocket(t)

	mapped, err := Bind(t.Context(), pc, srv)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if mapped != want {
		t.Errorf("mapped = %s, want %s", mapped, want)
	}
}

// TestBindTimeout: a server that never replies yields an error, bounded by the
// client's timeout/retry budget.
func TestBindTimeout(t *testing.T) {
	t.Parallel()
	blackhole, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer blackhole.Close()
	srv := blackhole.LocalAddr().(*net.UDPAddr)
	pc := clientSocket(t)

	c := client{timeout: 30 * time.Millisecond, retries: 2}
	if _, err := c.bind(t.Context(), pc, srv); err == nil {
		t.Fatal("bind to a black hole: err = nil, want timeout")
	}
}

// TestBindContextCancel: a canceled context ends the wait promptly.
func TestBindContextCancel(t *testing.T) {
	t.Parallel()
	blackhole, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer blackhole.Close()
	srv := blackhole.LocalAddr().(*net.UDPAddr)
	pc := clientSocket(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Bind(ctx, pc, srv); err == nil {
		t.Fatal("bind with a canceled context: err = nil, want error")
	}
}

// legsOf builds a slice of Legs from resolved UDP addresses for tests.
func legsOf(addrs ...*net.UDPAddr) []Leg {
	out := make([]Leg, 0, len(addrs))
	for _, a := range addrs {
		if a == nil {
			continue
		}
		out = append(out, Leg{Server: a.String(), Addr: a})
	}
	return out
}

// TestDetectSymmetric covers the outcomes of the multi-leg STUN check: same
// mapping (not symmetric), different port on same IP (symmetric), different IP
// (split-exit, not symmetric), silent secondary (degrades), silent primary
// (errors — no substitution), and all silent (errors).
func TestDetectSymmetric(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddrPort("203.0.113.5:50000")
	b := netip.MustParseAddrPort("203.0.113.5:50001") // same IP, different port
	farIP := netip.MustParseAddrPort("203.0.113.99:50000")

	t.Run("same mapping", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		secondary := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		mapped, sym, err := testClient().detectSymmetric(t.Context(), pc, legsOf(primary, secondary))
		if err != nil {
			t.Fatalf("detectSymmetric: %v", err)
		}
		if sym {
			t.Error("symmetric = true, want false (same mapping)")
		}
		if mapped != a {
			t.Errorf("mapped = %s, want %s", mapped, a)
		}
	})

	t.Run("different port", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		secondary := startResponder(t, fixedReply(b, false))
		pc := clientSocket(t)
		mapped, sym, err := testClient().detectSymmetric(t.Context(), pc, legsOf(primary, secondary))
		if err != nil {
			t.Fatalf("detectSymmetric: %v", err)
		}
		if !sym {
			t.Error("symmetric = false, want true (mapping differs by port)")
		}
		if mapped != a {
			t.Errorf("mapped = %s, want primary's %s", mapped, a)
		}
	})

	t.Run("different ip is split-exit not symmetric", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		secondary := startResponder(t, fixedReply(farIP, false))
		pc := clientSocket(t)
		mapped, sym, err := testClient().detectSymmetric(t.Context(), pc, legsOf(primary, secondary))
		if err != nil {
			t.Fatalf("detectSymmetric: %v", err)
		}
		if sym {
			t.Error("symmetric = true, want false (different IP is split-exit, not symmetric)")
		}
		if mapped != a {
			t.Errorf("mapped = %s, want primary's %s", mapped, a)
		}
	})

	t.Run("secondary silent degrades", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		blackhole, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer blackhole.Close()
		secondary := blackhole.LocalAddr().(*net.UDPAddr)
		pc := clientSocket(t)
		mapped, sym, err := testClient().detectSymmetric(t.Context(), pc, legsOf(primary, secondary))
		if err != nil {
			t.Fatalf("detectSymmetric: %v, want graceful degrade", err)
		}
		if sym {
			t.Error("symmetric = true, want false on degrade")
		}
		if mapped != a {
			t.Errorf("mapped = %s, want primary's %s", mapped, a)
		}
	})

	t.Run("primary silent errors without substituting secondary", func(t *testing.T) {
		primary := blackholeAddr(t)
		secondary := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		if _, _, err := testClient().detectSymmetric(t.Context(), pc, legsOf(primary, secondary)); !errors.Is(err, ErrNoResponse) {
			t.Fatalf("detectSymmetric with silent primary: err = %v, want ErrNoResponse", err)
		}
	})

	t.Run("both silent errors", func(t *testing.T) {
		primary := blackholeAddr(t)
		secondary := blackholeAddr(t)
		pc := clientSocket(t)
		if _, _, err := testClient().detectSymmetric(t.Context(), pc, legsOf(primary, secondary)); err == nil {
			t.Fatal("detectSymmetric with two silent servers: err = nil, want error")
		}
	})
}

// testClient is a fast timeout/retry policy so the negative cases (a silent
// server) do not slow the suite.
func testClient() client {
	return client{timeout: 50 * time.Millisecond, retries: 2}
}

// TestServeStopsOnCancel: canceling the context returns Serve without an error.
func TestServeStopsOnCancel(t *testing.T) {
	t.Parallel()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer pc.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, pc) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve returned %v, want nil on cancel", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}

// TestServeStopsOnClose: closing the socket (the server's own shutdown path)
// also returns Serve cleanly.
func TestServeStopsOnClose(t *testing.T) {
	t.Parallel()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- Serve(context.Background(), pc) }()
	_ = pc.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve returned %v, want nil on close", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after close")
	}
}

// TestListenAndServeBindError: an unusable address fails fast.
func TestListenAndServeBindError(t *testing.T) {
	t.Parallel()
	if err := ListenAndServe(t.Context(), "127.0.0.1:99999"); err == nil {
		t.Fatal("ListenAndServe on a bad port: err = nil, want error")
	}
}

// errWriteConn is a PacketConn whose WriteTo always fails — a socket with no
// route, the signature of UDP being blocked outright.
type errWriteConn struct{}

func (errWriteConn) WriteTo([]byte, net.Addr) (int, error) {
	return 0, errors.New("network is unreachable")
}
func (errWriteConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, nil, errors.New("unused")
}
func (errWriteConn) SetReadDeadline(time.Time) error { return nil }

// TestDetectNAT covers the honest classifications DetectNAT reports across 1,
// 2, and 3 legs: cone (majority identical), symmetric (same IP different
// ports), split-exit (two answering legs with different IPs), unknown (single
// answer or three distinct IPs), silent leg 0 (voted class with invalid
// Mapped), stun-timeout, udp-blocked, and canceled context.
func TestDetectNAT(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddrPort("203.0.113.5:50000")
	b := netip.MustParseAddrPort("203.0.113.5:50001")    // same IP, different port
	c := netip.MustParseAddrPort("203.0.113.5:50002")    // same IP, third port
	far := netip.MustParseAddrPort("198.51.100.9:50000") // second IP
	far2 := netip.MustParseAddrPort("192.0.2.20:50000")  // third distinct IP

	t.Run("cone 3 identical", func(t *testing.T) {
		l0 := startResponder(t, fixedReply(a, false))
		l1 := startResponder(t, fixedReply(a, false))
		l2 := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(l0, l1, l2))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATCone {
			t.Errorf("class = %q, want %q", res.Class, NATCone)
		}
		if res.Mapped != a {
			t.Errorf("mapped = %s, want %s", res.Mapped, a)
		}
		if res.Mapped2 != a {
			t.Errorf("mapped2 = %s, want %s", res.Mapped2, a)
		}
		if res.RTT <= 0 {
			t.Errorf("rtt = %v, want > 0", res.RTT)
		}
		if len(res.Legs) != 3 {
			t.Errorf("len(Legs) = %d, want 3", len(res.Legs))
		}
	})

	t.Run("cone 2 identical and 1 differs", func(t *testing.T) {
		l0 := startResponder(t, fixedReply(a, false))
		l1 := startResponder(t, fixedReply(far, false))
		l2 := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(l0, l1, l2))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATCone {
			t.Errorf("class = %q, want %q", res.Class, NATCone)
		}
		if res.Mapped != a {
			t.Errorf("mapped = %s, want leg 0's %s", res.Mapped, a)
		}
		if res.Mapped2 != far {
			t.Errorf("mapped2 = %s, want first answering non-leg-0 %s", res.Mapped2, far)
		}
	})

	t.Run("cone 2 answering and 1 silent", func(t *testing.T) {
		l0 := startResponder(t, fixedReply(a, false))
		l1 := blackholeAddr(t)
		l2 := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(l0, l1, l2))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATCone {
			t.Errorf("class = %q, want %q", res.Class, NATCone)
		}
		if res.Mapped != a || res.Mapped2 != a {
			t.Errorf("mapped=%s mapped2=%s, want both %s", res.Mapped, res.Mapped2, a)
		}
	})

	t.Run("symmetric 2 legs", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		secondary := startResponder(t, fixedReply(b, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(primary, secondary))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATSymmetric {
			t.Errorf("class = %q, want %q", res.Class, NATSymmetric)
		}
		if res.Mapped != a {
			t.Errorf("mapped = %s, want primary's %s", res.Mapped, a)
		}
		if res.Mapped2 != b {
			t.Errorf("mapped2 = %s, want secondary's %s", res.Mapped2, b)
		}
	})

	t.Run("symmetric 3 legs same ip different ports", func(t *testing.T) {
		l0 := startResponder(t, fixedReply(a, false))
		l1 := startResponder(t, fixedReply(b, false))
		l2 := startResponder(t, fixedReply(c, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(l0, l1, l2))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATSymmetric {
			t.Errorf("class = %q, want %q", res.Class, NATSymmetric)
		}
		if res.Mapped != a || res.Mapped2 != b {
			t.Errorf("mapped=%s mapped2=%s, want %s and %s", res.Mapped, res.Mapped2, a, b)
		}
	})

	t.Run("symmetric 2 same ip different ports and 1 other ip", func(t *testing.T) {
		l0 := startResponder(t, fixedReply(a, false))
		l1 := startResponder(t, fixedReply(far, false))
		l2 := startResponder(t, fixedReply(b, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(l0, l1, l2))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATSymmetric {
			t.Errorf("class = %q, want %q", res.Class, NATSymmetric)
		}
		if res.Mapped != a {
			t.Errorf("mapped = %s, want leg 0's %s", res.Mapped, a)
		}
		if res.Mapped2 != b {
			t.Errorf("mapped2 = %s, want same-IP leg 2's %s (not leg 1's %s)", res.Mapped2, b, far)
		}
		if res.Mapped.Addr().Unmap() != res.Mapped2.Addr().Unmap() || res.Mapped.Port() == res.Mapped2.Port() {
			t.Errorf("stride pair broken: mapped=%s mapped2=%s", res.Mapped, res.Mapped2)
		}
	})

	t.Run("three distinct IPs is unknown", func(t *testing.T) {
		l0 := startResponder(t, fixedReply(a, false))
		l1 := startResponder(t, fixedReply(far, false))
		l2 := startResponder(t, fixedReply(far2, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(l0, l1, l2))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATUnknown {
			t.Errorf("class = %q, want %q", res.Class, NATUnknown)
		}
		if res.Mapped != a {
			t.Errorf("mapped = %s, want leg 0's %s", res.Mapped, a)
		}
	})

	t.Run("split-exit 2 answering legs with different IPs", func(t *testing.T) {
		l0 := startResponder(t, fixedReply(a, false))
		l1 := blackholeAddr(t)
		l2 := startResponder(t, fixedReply(far, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(l0, l1, l2))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATSplitExit {
			t.Errorf("class = %q, want %q", res.Class, NATSplitExit)
		}
		if res.Mapped != a {
			t.Errorf("mapped = %s, want primary's %s", res.Mapped, a)
		}
		if res.Mapped2 != far {
			t.Errorf("mapped2 = %s, want first answering non-leg-0 %s", res.Mapped2, far)
		}
	})

	t.Run("leg 0 silent with two others answering votes class with invalid Mapped", func(t *testing.T) {
		l0 := blackholeAddr(t)
		l1 := startResponder(t, fixedReply(a, false))
		l2 := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(l0, l1, l2))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATCone {
			t.Errorf("class = %q, want %q", res.Class, NATCone)
		}
		if res.Mapped.IsValid() {
			t.Errorf("mapped = %s, want invalid when leg 0 is silent", res.Mapped)
		}
		if res.Mapped2 != a {
			t.Errorf("mapped2 = %s, want %s", res.Mapped2, a)
		}
		if len(res.Legs) != 3 || res.Legs[0].Err == nil || res.Legs[1].Err != nil || res.Legs[2].Err != nil {
			t.Errorf("unexpected leg outcomes: %+v", res.Legs)
		}
	})

	t.Run("all silent is stun-timeout", func(t *testing.T) {
		primary := blackholeAddr(t)
		secondary := blackholeAddr(t)
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(primary, secondary))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATStunTimeout {
			t.Errorf("class = %q, want %q", res.Class, NATStunTimeout)
		}
		if res.Mapped.IsValid() {
			t.Errorf("mapped = %s, want invalid when no server answered", res.Mapped)
		}
	})

	t.Run("primary blocked is udp-blocked", func(t *testing.T) {
		primary := &net.UDPAddr{IP: net.ParseIP("203.0.113.5"), Port: 3478}
		res, err := testClient().detectNAT(t.Context(), errWriteConn{}, legsOf(primary))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATUDPBlocked {
			t.Errorf("class = %q, want %q", res.Class, NATUDPBlocked)
		}
	})

	t.Run("one answer out of two is unknown", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		secondary := blackholeAddr(t)
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(primary, secondary))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATUnknown {
			t.Errorf("class = %q, want %q", res.Class, NATUnknown)
		}
		if res.Mapped != a {
			t.Errorf("mapped = %s, want primary's %s", res.Mapped, a)
		}
		if res.Mapped2.IsValid() {
			t.Errorf("mapped2 = %s, want invalid when only leg 0 answered", res.Mapped2)
		}
	})

	t.Run("single leg is unknown", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, legsOf(primary))
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATUnknown {
			t.Errorf("class = %q, want %q", res.Class, NATUnknown)
		}
	})

	t.Run("canceled context is an error", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := testClient().detectNAT(ctx, pc, legsOf(primary)); err == nil {
			t.Fatal("detectNAT with a canceled context: err = nil, want error")
		}
	})
}

// TestDetectNATParallel pins the speedup: three servers that each take 200ms to
// answer must complete in one round trip (<350ms), not their sum (>=600ms),
// while still classifying cone and symmetric correctly.
func TestDetectNATParallel(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddrPort("203.0.113.5:50000")
	b := netip.MustParseAddrPort("203.0.113.5:50001") // same IP, different port
	cAddr := netip.MustParseAddrPort("203.0.113.5:50002")
	// A timeout longer than the server delay, so each exchange resolves on its
	// first attempt and the measured time is a single round trip.
	cl := client{timeout: 300 * time.Millisecond, retries: 2}

	t.Run("three legs cone in one round trip", func(t *testing.T) {
		l0 := startDelayedResponder(t, 200*time.Millisecond, a)
		l1 := startDelayedResponder(t, 200*time.Millisecond, a)
		l2 := startDelayedResponder(t, 200*time.Millisecond, a)
		pc := clientSocket(t)
		start := time.Now()
		res, err := cl.detectNAT(t.Context(), pc, legsOf(l0, l1, l2))
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATCone {
			t.Errorf("class = %q, want %q", res.Class, NATCone)
		}
		if res.Mapped != a {
			t.Errorf("mapped = %s, want %s", res.Mapped, a)
		}
		if elapsed >= 350*time.Millisecond {
			t.Errorf("detectNAT took %v, want < 350ms: the three 200ms servers were queried serially", elapsed)
		}
	})

	t.Run("three legs symmetric in one round trip", func(t *testing.T) {
		l0 := startDelayedResponder(t, 200*time.Millisecond, a)
		l1 := startDelayedResponder(t, 200*time.Millisecond, b)
		l2 := startDelayedResponder(t, 200*time.Millisecond, cAddr)
		pc := clientSocket(t)
		start := time.Now()
		res, err := cl.detectNAT(t.Context(), pc, legsOf(l0, l1, l2))
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATSymmetric {
			t.Errorf("class = %q, want %q", res.Class, NATSymmetric)
		}
		if res.Mapped != a {
			t.Errorf("mapped = %s, want primary's %s", res.Mapped, a)
		}
		if elapsed >= 350*time.Millisecond {
			t.Errorf("detectNAT took %v, want < 350ms: the three 200ms servers were queried serially", elapsed)
		}
	})
}

// TestDetectNATPrimaryDownFallback pins the no-substitution rule: when leg 0
// is silent and only leg 1 answers, Mapped stays invalid (never substituted
// from another leg), Mapped2 records leg 1's mapping, and the class is unknown.
func TestDetectNATPrimaryDownFallback(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("203.0.113.7:41000")
	primary := blackholeAddr(t)
	secondary := startResponder(t, fixedReply(mapped, false))
	pc := clientSocket(t)
	res, err := testClient().detectNAT(t.Context(), pc, legsOf(primary, secondary))
	if err != nil {
		t.Fatalf("detectNAT: %v", err)
	}
	if res.Class != NATUnknown {
		t.Errorf("class = %q, want %q", res.Class, NATUnknown)
	}
	if res.Mapped.IsValid() {
		t.Errorf("mapped = %s, want invalid when leg 0 is silent", res.Mapped)
	}
	if res.Mapped2 != mapped {
		t.Errorf("mapped2 = %s, want secondary's %s", res.Mapped2, mapped)
	}
}

// TestValidNAT pins the taxonomy so a value on the wire that is not one of the
// known classes is rejected.
func TestValidNAT(t *testing.T) {
	t.Parallel()
	for _, s := range []string{NATCone, NATSymmetric, NATSplitExit, NATUDPBlocked, NATStunTimeout, NATDisabled, NATUnknown} {
		if !ValidNAT(s) {
			t.Errorf("ValidNAT(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "CONE", "open", "full-cone"} {
		if ValidNAT(s) {
			t.Errorf("ValidNAT(%q) = true, want false", s)
		}
	}
}

func startServeV6(t *testing.T, ctx context.Context) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() { _ = Serve(ctx, pc) }()
	return pc.LocalAddr().(*net.UDPAddr)
}

func TestDetectNATDualLoopback(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	v4Primary := startServe(t, ctx)
	v4Secondary := startServe(t, ctx)
	v6Server := startServeV6(t, ctx)

	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("listen dual-stack: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	port := uint16(pc.LocalAddr().(*net.UDPAddr).Port)

	res, err := DetectNATDual(ctx, pc, legsOf(v4Primary, v4Secondary), v6Server, 0)
	if err != nil {
		t.Fatalf("DetectNATDual: %v", err)
	}
	if res.V4.Class != NATCone {
		t.Errorf("V4.Class = %q, want %q", res.V4.Class, NATCone)
	}
	if wantV4 := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port); res.V4.Mapped != wantV4 {
		t.Errorf("V4.Mapped = %v, want %v", res.V4.Mapped, wantV4)
	}
	if wantV6 := netip.AddrPortFrom(netip.MustParseAddr("::1"), port); res.V6 != wantV6 {
		t.Errorf("V6 = %v, want %v", res.V6, wantV6)
	}
	if res.V6RTT <= 0 {
		t.Errorf("V6RTT = %v, want > 0", res.V6RTT)
	}
}

func TestDetectNATDualBlackholedV6Grace(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	v4Primary := startServe(t, ctx)
	v4Secondary := startServe(t, ctx)

	v6BlackholePC, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	t.Cleanup(func() { _ = v6BlackholePC.Close() })
	v6Blackhole := v6BlackholePC.LocalAddr().(*net.UDPAddr)

	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("listen dual-stack: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	// Client retry budget is 3 * 1s = 3s, while v6Grace is 80ms: DetectNATDual
	// must return shortly after IPv4 finishes + 80ms grace, never waiting 3s.
	c := client{timeout: time.Second, retries: 3}
	start := time.Now()
	res, err := c.detectNATDual(ctx, pc, legsOf(v4Primary, v4Secondary), v6Blackhole, 80*time.Millisecond)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("detectNATDual: %v", err)
	}
	if res.V4.Class != NATCone {
		t.Errorf("V4.Class = %q, want %q", res.V4.Class, NATCone)
	}
	if res.V6.IsValid() {
		t.Errorf("V6 = %v, want invalid for blackholed IPv6 server", res.V6)
	}
	if elapsed > 600*time.Millisecond {
		t.Errorf("detectNATDual took %v, want well under 600ms (v6Grace=80ms)", elapsed)
	}
}

func TestResolveDual(t *testing.T) {
	t.Parallel()
	v4, v6, err := ResolveDual("192.0.2.10:3478", []string{"[2001:db8::10]:3478", "192.0.2.10:3478", "198.51.100.11:3478"}, true)
	if err != nil {
		t.Fatalf("ResolveDual: %v", err)
	}
	if len(v4) != 3 {
		t.Fatalf("len(v4) = %d (%+v), want 3 (duplicate dropped, unresolvable IPv4 entry retained)", len(v4), v4)
	}
	if v4[0].Server != "192.0.2.10:3478" || v4[0].Addr.String() != "192.0.2.10:3478" || v4[0].ResolveErr != nil {
		t.Errorf("v4[0] = %+v, want 192.0.2.10:3478", v4[0])
	}
	if v4[1].Server != "[2001:db8::10]:3478" || v4[1].Addr != nil || !errors.Is(v4[1].ResolveErr, ErrResolve) {
		t.Errorf("v4[1] = %+v, want nil Addr with ErrResolve", v4[1])
	}
	if v4[2].Server != "198.51.100.11:3478" || v4[2].Addr.String() != "198.51.100.11:3478" || v4[2].ResolveErr != nil {
		t.Errorf("v4[2] = %+v, want 198.51.100.11:3478", v4[2])
	}
	if v6 == nil || v6.String() != "[2001:db8::10]:3478" {
		t.Errorf("v6 = %v, want [2001:db8::10]:3478 (fallback to secondary)", v6)
	}

	// When wantV6 is false, IPv6 is never resolved.
	v4_2, v6_2, err := ResolveDual("192.0.2.10:3478", []string{"[2001:db8::10]:3478"}, false)
	if err != nil {
		t.Fatalf("ResolveDual(wantV6=false): %v", err)
	}
	if len(v4_2) != 2 || v4_2[1].Addr != nil || !errors.Is(v4_2[1].ResolveErr, ErrResolve) || v6_2 != nil {
		t.Errorf("got v4=%+v v6=%v, want 2 v4 legs (second with ErrResolve) and v6 nil", v4_2, v6_2)
	}
	if got := ResolveV6("192.0.2.10:3478", []string{"198.51.100.11:3478", "[2001:db8::10]:3478"}); got == nil || got.String() != "[2001:db8::10]:3478" {
		t.Errorf("ResolveV6 = %v, want [2001:db8::10]:3478", got)
	}
}

func TestResolveDualUnresolvableSecondary(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddrPort("203.0.113.5:50000")
	primary := startResponder(t, fixedReply(a, false))
	secondary := startResponder(t, fixedReply(a, false))

	v4, _, err := ResolveDual(primary.String(), []string{"nonexistent.invalid:3478", secondary.String()}, false)
	if err != nil {
		t.Fatalf("ResolveDual: %v", err)
	}
	if len(v4) != 3 {
		t.Fatalf("len(v4) = %d (%+v), want 3 (matching configured legs)", len(v4), v4)
	}
	if v4[1].Server != "nonexistent.invalid:3478" {
		t.Errorf("v4[1].Server = %q, want nonexistent.invalid:3478", v4[1].Server)
	}
	if v4[1].Addr != nil {
		t.Errorf("v4[1].Addr = %v, want nil", v4[1].Addr)
	}
	if !errors.Is(v4[1].ResolveErr, ErrResolve) {
		t.Errorf("v4[1].ResolveErr = %v, want ErrResolve", v4[1].ResolveErr)
	}

	pc := clientSocket(t)
	res, err := testClient().detectNAT(t.Context(), pc, v4)
	if err != nil {
		t.Fatalf("detectNAT: %v", err)
	}
	if res.Class != NATCone {
		t.Errorf("class = %q, want %q", res.Class, NATCone)
	}
	if len(res.Legs) != 3 {
		t.Fatalf("len(res.Legs) = %d, want 3", len(res.Legs))
	}
	if res.Legs[1].Server != "nonexistent.invalid:3478" || !errors.Is(res.Legs[1].Err, ErrResolve) {
		t.Errorf("res.Legs[1] = %+v, want Server=nonexistent.invalid:3478 with ErrResolve", res.Legs[1])
	}
}

// TestDetectNATDualPreservesV6OnV4Deadline verifies that when IPv4 STUN hits
// context.DeadlineExceeded while IPv6 STUN already succeeded, detectNATDual
// preserves the learned IPv6 mapping and reports V4 as NATStunTimeout instead
// of discarding V6 with a deadline error.
func TestDetectNATDualPreservesV6OnV4Deadline(t *testing.T) {
	t.Parallel()
	srvCtx, srvCancel := context.WithCancel(t.Context())
	defer srvCancel()

	v4Primary := blackholeAddr(t)
	v4Secondary := blackholeAddr(t)
	v6Server := startServeV6(t, srvCtx)

	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("listen dual-stack: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	port := uint16(pc.LocalAddr().(*net.UDPAddr).Port)

	// Deadline (150ms) is much shorter than client timeout (500ms) * retries (3),
	// so both IPv4 probes exit with context.DeadlineExceeded while IPv6 answers
	// immediately on loopback.
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	c := client{timeout: 500 * time.Millisecond, retries: 3}
	res, err := c.detectNATDual(ctx, pc, legsOf(v4Primary, v4Secondary), v6Server, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("detectNATDual returned error %v, want nil with preserved V6", err)
	}
	if wantV6 := netip.AddrPortFrom(netip.MustParseAddr("::1"), port); res.V6 != wantV6 {
		t.Errorf("V6 = %v, want %v", res.V6, wantV6)
	}
	if res.V4.Class != NATStunTimeout {
		t.Errorf("V4.Class = %q, want %q", res.V4.Class, NATStunTimeout)
	}
}

// TestDetectNATDualV6OnlyRespectsContextDeadline verifies that an IPv6-only
// gather (v4Primary == nil, e.g. warm natCacheSymmetric hit) honors a context
// deadline shorter than c.timeout rather than blocking for the full per-attempt
// timeout on a blackholed IPv6 path.
func TestDetectNATDualV6OnlyRespectsContextDeadline(t *testing.T) {
	t.Parallel()
	sink, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("ipv6 loopback unavailable: %v", err)
	}
	t.Cleanup(func() { _ = sink.Close() })
	v6Blackhole := sink.LocalAddr().(*net.UDPAddr)

	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("listen dual-stack: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	c := client{timeout: 500 * time.Millisecond, retries: 3}
	_, _ = c.detectNATDual(ctx, pc, nil, v6Blackhole, 0)
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("detectNATDual(v6-only) took %v, want ~100ms (ctx deadline, not 500ms c.timeout)", elapsed)
	}
}

// TestDetectNATDualSplitExitAndMapped2 pins the dual-stack path (v6Server !=
// nil) for split-exit vs true symmetric classification and Mapped2 retention.
func TestDetectNATDualSplitExitAndMapped2(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	v6Server := startServeV6(t, ctx)

	a := netip.MustParseAddrPort("203.0.113.5:50000")
	b := netip.MustParseAddrPort("203.0.113.5:50001")    // same IP, different port -> symmetric
	far := netip.MustParseAddrPort("198.51.100.9:50000") // different IP -> split-exit

	cases := []struct {
		name      string
		secondary netip.AddrPort
		wantClass string
	}{
		{"cone", a, NATCone},
		{"symmetric", b, NATSymmetric},
		{"split-exit", far, NATSplitExit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			primary := startResponder(t, fixedReply(a, false))
			secondary := startResponder(t, fixedReply(tc.secondary, false))
			pc, err := net.ListenPacket("udp", ":0")
			if err != nil {
				t.Fatalf("listen dual-stack: %v", err)
			}
			t.Cleanup(func() { _ = pc.Close() })

			res, err := testClient().detectNATDual(ctx, pc, legsOf(primary, secondary), v6Server, 0)
			if err != nil {
				t.Fatalf("detectNATDual: %v", err)
			}
			if res.V4.Class != tc.wantClass {
				t.Errorf("V4.Class = %q, want %q", res.V4.Class, tc.wantClass)
			}
			if res.V4.Mapped != a {
				t.Errorf("V4.Mapped = %s, want %s", res.V4.Mapped, a)
			}
			if res.V4.Mapped2 != tc.secondary {
				t.Errorf("V4.Mapped2 = %s, want %s", res.V4.Mapped2, tc.secondary)
			}
		})
	}
}

func TestClassifyLegs(t *testing.T) {
	t.Parallel()
	v4 := netip.AddrPortFrom(netip.AddrFrom4([4]byte{203, 0, 113, 5}), 50000)
	v4Mapped := netip.AddrPortFrom(netip.AddrFrom16([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 203, 0, 113, 5}), 50000)
	v4DiffPort := netip.AddrPortFrom(netip.AddrFrom4([4]byte{203, 0, 113, 5}), 50001)
	v4DiffPort2 := netip.AddrPortFrom(netip.AddrFrom4([4]byte{203, 0, 113, 5}), 50002)
	v4MappedDiffPort := netip.AddrPortFrom(netip.AddrFrom16([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 203, 0, 113, 5}), 50001)
	otherIP := netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, 9}), 50000)
	otherIPDiffPort := netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, 9}), 50001)
	thirdIP := netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, 20}), 50000)

	cases := []struct {
		name   string
		mapped []netip.AddrPort
		want   string
	}{
		{"zero answers", nil, NATUnknown},
		{"one answer", []netip.AddrPort{v4}, NATUnknown},
		{"cone 2 identical v4", []netip.AddrPort{v4, v4}, NATCone},
		{"cone 2 mixed v4 and v4-in-v6", []netip.AddrPort{v4, v4Mapped}, NATCone},
		{"cone 2 mixed v4-in-v6 and v4", []netip.AddrPort{v4Mapped, v4}, NATCone},
		{"cone 3 identical", []netip.AddrPort{v4, v4, v4}, NATCone},
		{"cone 2 identical plus 1 other IP", []netip.AddrPort{v4, otherIP, v4}, NATCone},
		{"cone 2 identical plus 1 same IP diff port", []netip.AddrPort{v4, v4DiffPort, v4}, NATCone},
		{"symmetric 2 same ip different port", []netip.AddrPort{v4, v4DiffPort}, NATSymmetric},
		{"symmetric 2 mixed v4 and v4-in-v6 different port", []netip.AddrPort{v4, v4MappedDiffPort}, NATSymmetric},
		{"symmetric 3 same ip different ports", []netip.AddrPort{v4, v4DiffPort, v4DiffPort2}, NATSymmetric},
		{"symmetric 2 same ip diff port plus 1 other ip", []netip.AddrPort{v4, otherIP, v4DiffPort}, NATSymmetric},
		{"split-exit 2 different ip same port", []netip.AddrPort{v4, otherIP}, NATSplitExit},
		{"split-exit 2 different ip different port", []netip.AddrPort{v4, otherIPDiffPort}, NATSplitExit},
		{"split-exit 2 mixed v4-in-v6 and different ip", []netip.AddrPort{v4Mapped, otherIP}, NATSplitExit},
		{"unknown 3 distinct IPs", []netip.AddrPort{v4, otherIP, thirdIP}, NATUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyLegs(tc.mapped); got != tc.want {
				t.Errorf("classifyLegs(%v) = %q, want %q", tc.mapped, got, tc.want)
			}
		})
	}
}
