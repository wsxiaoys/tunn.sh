package stun

import (
	"context"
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

// TestServeAndBindLoopback is the end-to-end path: a real Serve socket answers
// a real Bind, and on loopback the mapped address is the client's own socket —
// the server-reflexive address, here with nothing in between.
func TestServeAndBindLoopback(t *testing.T) {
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

	t.Run("different ip", func(t *testing.T) {
		primary := startResponder(t, fixedReply(a, false))
		secondary := startResponder(t, fixedReply(farIP, false))
		pc := clientSocket(t)
		_, sym, err := testClient().detectSymmetric(t.Context(), pc, primary, secondary)
		if err != nil {
			t.Fatalf("detectSymmetric: %v", err)
		}
		if !sym {
			t.Error("symmetric = false, want true (mapping differs by IP)")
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

	t.Run("primary fails", func(t *testing.T) {
		blackhole, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer blackhole.Close()
		primary := blackhole.LocalAddr().(*net.UDPAddr)
		secondary := startResponder(t, fixedReply(a, false))
		pc := clientSocket(t)
		if _, _, err := testClient().detectSymmetric(t.Context(), pc, primary, secondary); err == nil {
			t.Fatal("detectSymmetric with an unreachable primary: err = nil, want error")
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
	if err := ListenAndServe(t.Context(), "127.0.0.1:99999"); err == nil {
		t.Fatal("ListenAndServe on a bad port: err = nil, want error")
	}
}
