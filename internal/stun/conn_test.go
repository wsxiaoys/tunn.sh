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

// TestDetectSymmetric covers the three outcomes of the dual-STUN check: same
// mapping across both servers (not symmetric), different mapping (symmetric),
// and a missing second server (degrade to non-symmetric).
func TestDetectSymmetric(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddrPort("203.0.113.5:50000")
	b := netip.MustParseAddrPort("203.0.113.5:50001") // same IP, different port
	farIP := netip.MustParseAddrPort("203.0.113.99:50000")

	t.Run("same mapping", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		secondary := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		mapped, sym, err := testClient().detectSymmetric(t.Context(), pc, primary, secondary)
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
		mapped, sym, err := testClient().detectSymmetric(t.Context(), pc, primary, secondary)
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
		mapped, sym, err := testClient().detectSymmetric(t.Context(), pc, primary, secondary)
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
		mapped, sym, err := testClient().detectSymmetric(t.Context(), pc, primary, secondary)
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

	t.Run("primary fails falls back to secondary", func(t *testing.T) {
		primary := blackholeAddr(t)
		secondary := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		mapped, sym, err := testClient().detectSymmetric(t.Context(), pc, primary, secondary)
		if err != nil {
			t.Fatalf("detectSymmetric with an unreachable primary: %v, want the secondary's mapping", err)
		}
		if sym {
			t.Error("symmetric = true, want false on a single answer")
		}
		if mapped != a {
			t.Errorf("mapped = %s, want secondary's %s", mapped, a)
		}
	})

	t.Run("both silent errors", func(t *testing.T) {
		primary := blackholeAddr(t)
		secondary := blackholeAddr(t)
		pc := clientSocket(t)
		if _, _, err := testClient().detectSymmetric(t.Context(), pc, primary, secondary); err == nil {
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

// TestDetectNAT covers the honest classifications DetectNAT reports where
// DetectSymmetric folds every non-cone outcome into a bare error: a proven cone
// (both servers agree), a symmetric NAT (they differ), a silent primary
// (stun-timeout), a primary that cannot be written to (udp-blocked), and an
// unreachable secondary (unknown — the primary answer cannot be confirmed).
func TestDetectNAT(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddrPort("203.0.113.5:50000")
	b := netip.MustParseAddrPort("203.0.113.5:50001")    // same IP, different port
	far := netip.MustParseAddrPort("198.51.100.9:50000") // different IP (split-tunnel exit)

	t.Run("cone", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		secondary := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, primary, secondary)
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
	})

	t.Run("symmetric", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		secondary := startResponder(t, fixedReply(b, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, primary, secondary)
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

	t.Run("split-exit", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		secondary := startResponder(t, fixedReply(far, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, primary, secondary)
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
			t.Errorf("mapped2 = %s, want secondary's %s", res.Mapped2, far)
		}
	})

	t.Run("both silent is stun-timeout", func(t *testing.T) {
		primary := blackholeAddr(t)
		secondary := blackholeAddr(t)
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, primary, secondary)
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATStunTimeout {
			t.Errorf("class = %q, want %q", res.Class, NATStunTimeout)
		}
		if res.Mapped.IsValid() {
			t.Errorf("mapped = %s, want invalid when neither server answered", res.Mapped)
		}
	})

	t.Run("primary blocked is udp-blocked", func(t *testing.T) {
		primary := &net.UDPAddr{IP: net.ParseIP("203.0.113.5"), Port: 3478}
		res, err := testClient().detectNAT(t.Context(), errWriteConn{}, primary, nil)
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATUDPBlocked {
			t.Errorf("class = %q, want %q", res.Class, NATUDPBlocked)
		}
	})

	t.Run("secondary unreachable is unknown", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		blackhole, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer blackhole.Close()
		secondary := blackhole.LocalAddr().(*net.UDPAddr)
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, primary, secondary)
		if err != nil {
			t.Fatalf("detectNAT: %v", err)
		}
		if res.Class != NATUnknown {
			t.Errorf("class = %q, want %q", res.Class, NATUnknown)
		}
		if res.Mapped != a {
			t.Errorf("mapped = %s, want primary's %s", res.Mapped, a)
		}
	})

	t.Run("no secondary is unknown", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		res, err := testClient().detectNAT(t.Context(), pc, primary, nil)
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
		if _, err := testClient().detectNAT(ctx, pc, primary, nil); err == nil {
			t.Fatal("detectNAT with a canceled context: err = nil, want error")
		}
	})
}

// TestDetectNATParallel pins the speedup: two servers that each take 200ms to
// answer must complete in one round trip (<350ms), not their sum (>=400ms),
// while still classifying cone and symmetric correctly.
func TestDetectNATParallel(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddrPort("203.0.113.5:50000")
	b := netip.MustParseAddrPort("203.0.113.5:50001") // same IP, different port
	// A timeout longer than the server delay, so each exchange resolves on its
	// first attempt and the measured time is a single round trip.
	c := client{timeout: 300 * time.Millisecond, retries: 2}

	t.Run("cone in one round trip", func(t *testing.T) {
		primary := startDelayedResponder(t, 200*time.Millisecond, a)
		secondary := startDelayedResponder(t, 200*time.Millisecond, a)
		pc := clientSocket(t)
		start := time.Now()
		res, err := c.detectNAT(t.Context(), pc, primary, secondary)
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
			t.Errorf("detectNAT took %v, want < 350ms: the two 200ms servers were queried serially", elapsed)
		}
	})

	t.Run("symmetric in one round trip", func(t *testing.T) {
		primary := startDelayedResponder(t, 200*time.Millisecond, a)
		secondary := startDelayedResponder(t, 200*time.Millisecond, b)
		pc := clientSocket(t)
		start := time.Now()
		res, err := c.detectNAT(t.Context(), pc, primary, secondary)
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
			t.Errorf("detectNAT took %v, want < 350ms: the two 200ms servers were queried serially", elapsed)
		}
	})
}

// TestDetectNATPrimaryDownFallback pins the graceful fallback: a silent primary
// with a live secondary still returns the secondary's mapping instead of losing
// the srflx entirely.
func TestDetectNATPrimaryDownFallback(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("203.0.113.7:41000")
	primary := blackholeAddr(t)
	secondary := startResponder(t, fixedReply(mapped, false))
	pc := clientSocket(t)
	res, err := testClient().detectNAT(t.Context(), pc, primary, secondary)
	if err != nil {
		t.Fatalf("detectNAT: %v", err)
	}
	if res.Class != NATUnknown {
		t.Errorf("class = %q, want %q", res.Class, NATUnknown)
	}
	if res.Mapped != mapped {
		t.Errorf("mapped = %s, want secondary's %s", res.Mapped, mapped)
	}
	if res.RTT <= 0 {
		t.Errorf("rtt = %v, want > 0", res.RTT)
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

	res, err := DetectNATDual(ctx, pc, v4Primary, v4Secondary, v6Server, 0)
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
	res, err := c.detectNATDual(ctx, pc, v4Primary, v4Secondary, v6Blackhole, 80*time.Millisecond)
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
	v4p, v4s, v6, err := ResolveDual("192.0.2.10:3478", "[2001:db8::10]:3478", true)
	if err != nil {
		t.Fatalf("ResolveDual: %v", err)
	}
	if v4p == nil || v4p.String() != "192.0.2.10:3478" {
		t.Errorf("v4p = %v, want 192.0.2.10:3478", v4p)
	}
	if v4s != nil {
		t.Errorf("v4s = %v, want nil for IPv6-only secondary", v4s)
	}
	if v6 == nil || v6.String() != "[2001:db8::10]:3478" {
		t.Errorf("v6 = %v, want [2001:db8::10]:3478 (fallback to secondary)", v6)
	}

	// When wantV6 is false, IPv6 is never resolved.
	v4p2, _, v62, err := ResolveDual("192.0.2.10:3478", "[2001:db8::10]:3478", false)
	if err != nil {
		t.Fatalf("ResolveDual(wantV6=false): %v", err)
	}
	if v4p2 == nil || v62 != nil {
		t.Errorf("got v4p=%v v6=%v, want v4p non-nil and v6 nil", v4p2, v62)
	}
	if got := ResolveV6("192.0.2.10:3478", "[2001:db8::10]:3478"); got == nil || got.String() != "[2001:db8::10]:3478" {
		t.Errorf("ResolveV6 = %v, want [2001:db8::10]:3478", got)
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
	res, err := c.detectNATDual(ctx, pc, v4Primary, v4Secondary, v6Server, 50*time.Millisecond)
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
	_, _ = c.detectNATDual(ctx, pc, nil, nil, v6Blackhole, 0)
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

			res, err := testClient().detectNATDual(ctx, pc, primary, secondary, v6Server, 0)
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

func TestClassifyPair(t *testing.T) {
	t.Parallel()
	v4 := netip.AddrPortFrom(netip.AddrFrom4([4]byte{203, 0, 113, 5}), 50000)
	v4Mapped := netip.AddrPortFrom(netip.AddrFrom16([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 203, 0, 113, 5}), 50000)
	v4DiffPort := netip.AddrPortFrom(netip.AddrFrom4([4]byte{203, 0, 113, 5}), 50001)
	v4MappedDiffPort := netip.AddrPortFrom(netip.AddrFrom16([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 203, 0, 113, 5}), 50001)
	otherIP := netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, 9}), 50000)
	otherIPDiffPort := netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, 9}), 50001)

	cases := []struct {
		name   string
		first  netip.AddrPort
		second netip.AddrPort
		want   string
	}{
		{"cone v4", v4, v4, NATCone},
		{"cone mixed v4 and v4-in-v6", v4, v4Mapped, NATCone},
		{"cone mixed v4-in-v6 and v4", v4Mapped, v4, NATCone},
		{"symmetric same ip different port", v4, v4DiffPort, NATSymmetric},
		{"symmetric mixed v4 and v4-in-v6 different port", v4, v4MappedDiffPort, NATSymmetric},
		{"split-exit different ip same port", v4, otherIP, NATSplitExit},
		{"split-exit different ip different port", v4, otherIPDiffPort, NATSplitExit},
		{"split-exit mixed v4-in-v6 and different ip", v4Mapped, otherIP, NATSplitExit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyPair(tc.first, tc.second); got != tc.want {
				t.Errorf("classifyPair(%v, %v) = %q, want %q", tc.first, tc.second, got, tc.want)
			}
		})
	}
}
