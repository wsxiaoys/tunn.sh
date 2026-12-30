package stun

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"tunn.sh/internal/x/netiface"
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

// TestDetectNATTwoLegOutcomes covers the two-leg STUN outcomes: same mapping
// (cone, not symmetric), different port on same IP (symmetric), different IP
// (split-exit, not symmetric), silent secondary (degrades, primary retained),
// silent primary (no substitution from secondary), and both silent (timeout).
func TestDetectNATTwoLegOutcomes(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddrPort("203.0.113.5:50000")
	b := netip.MustParseAddrPort("203.0.113.5:50001") // same IP, different port
	farIP := netip.MustParseAddrPort("203.0.113.99:50000")

	// Zero netip.AddrPort represents a silent (blackhole) STUN server.
	tests := []struct {
		name           string
		primary        netip.AddrPort
		secondary      netip.AddrPort
		wantClass      string
		wantSym        bool
		wantMap        netip.AddrPort
		wantPrimaryErr error
	}{
		{name: "same mapping", primary: a, secondary: a, wantClass: NATCone, wantSym: false, wantMap: a},
		{name: "different port", primary: a, secondary: b, wantClass: NATSymmetric, wantSym: true, wantMap: a},
		{name: "different ip is split-exit not symmetric", primary: a, secondary: farIP, wantClass: NATSplitExit, wantSym: false, wantMap: a},
		{name: "secondary silent degrades", primary: a, wantClass: NATUnknown, wantSym: false, wantMap: a},
		{name: "primary silent does not substitute secondary", secondary: a, wantClass: NATUnknown, wantPrimaryErr: ErrNoResponse},
		{name: "both silent times out", wantClass: NATStunTimeout, wantPrimaryErr: ErrNoResponse},
	}
	legAddr := func(t *testing.T, ap netip.AddrPort) *net.UDPAddr {
		t.Helper()
		if !ap.IsValid() {
			return blackholeAddr(t)
		}
		return startResponder(t, fixedReply(ap, false))
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			primary := legAddr(t, tc.primary)
			secondary := legAddr(t, tc.secondary)
			pc := clientSocket(t)
			res, err := testClient().detectNAT(t.Context(), pc, legsOf(primary, secondary))
			if err != nil {
				t.Fatalf("detectNAT: %v", err)
			}
			if res.Class != tc.wantClass {
				t.Errorf("class = %q, want %q", res.Class, tc.wantClass)
			}
			if sym := res.Class == NATSymmetric; sym != tc.wantSym {
				t.Errorf("symmetric = %v, want %v", sym, tc.wantSym)
			}
			if tc.wantPrimaryErr != nil {
				if res.Mapped.IsValid() {
					t.Errorf("mapped = %s, want invalid", res.Mapped)
				}
				if len(res.Legs) == 0 || !errors.Is(res.Legs[0].Err, tc.wantPrimaryErr) {
					t.Errorf("leg 0 err = %v, want %v", res.Legs[0].Err, tc.wantPrimaryErr)
				}
				return
			}
			if res.Mapped != tc.wantMap {
				t.Errorf("mapped = %s, want %s", res.Mapped, tc.wantMap)
			}
		})
	}
}

// testClient is a fast timeout/retry policy so the negative cases (a silent
// server) do not slow the suite.
func testClient() client {
	return client{timeout: 50 * time.Millisecond, retries: 2}
}

// answeringClient gives answering loopback responders enough headroom under
// scheduler load (unlike testClient, whose 50ms window is meant for silent
// servers).
func answeringClient() client {
	return client{timeout: 500 * time.Millisecond, retries: 2}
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
	fallbackMapped := netip.MustParseAddrPort("203.0.113.7:41000")
	var silent netip.AddrPort

	// Each entry in legs is either a responder's fixed reply or zero (silent/blackhole).
	tests := []struct {
		name               string
		legs               []netip.AddrPort
		rawAddrs           []*net.UDPAddr // overrides legs when set (e.g. errWriteConn)
		conn               PacketConn
		cancelCtx          bool
		wantErr            bool
		wantClass          string
		wantMapped         netip.AddrPort
		wantInvalidMapped  bool
		wantMapped2        netip.AddrPort
		wantInvalidMapped2 bool
		check              func(t *testing.T, res NATResult)
	}{
		{
			name:        "cone 3 identical",
			legs:        []netip.AddrPort{a, a, a},
			wantClass:   NATCone,
			wantMapped:  a,
			wantMapped2: a,
			check: func(t *testing.T, res NATResult) {
				if res.RTT <= 0 {
					t.Errorf("rtt = %v, want > 0", res.RTT)
				}
				if len(res.Legs) != 3 {
					t.Errorf("len(Legs) = %d, want 3", len(res.Legs))
				}
			},
		},
		{
			name:       "cone 2 identical and 1 differs",
			legs:       []netip.AddrPort{a, far, a},
			wantClass:  NATCone,
			wantMapped: a,
		},
		{
			name:        "cone 2 answering and 1 silent",
			legs:        []netip.AddrPort{a, silent, a},
			wantClass:   NATCone,
			wantMapped:  a,
			wantMapped2: a,
		},
		{
			name:        "symmetric 2 legs",
			legs:        []netip.AddrPort{a, b},
			wantClass:   NATSymmetric,
			wantMapped:  a,
			wantMapped2: b,
		},
		{
			name:       "symmetric 3 legs same ip different ports",
			legs:       []netip.AddrPort{a, b, c},
			wantClass:  NATSymmetric,
			wantMapped: a,
			check: func(t *testing.T, res NATResult) {
				if res.Mapped2 != b && res.Mapped2 != c {
					t.Errorf("mapped2 = %s, want %s or %s", res.Mapped2, b, c)
				}
			},
		},
		{
			name:        "symmetric 2 same ip different ports and 1 other ip",
			legs:        []netip.AddrPort{a, far, b},
			wantClass:   NATSymmetric,
			wantMapped:  a,
			wantMapped2: b,
			check: func(t *testing.T, res NATResult) {
				if res.Mapped.Addr().Unmap() != res.Mapped2.Addr().Unmap() || res.Mapped.Port() == res.Mapped2.Port() {
					t.Errorf("stride pair broken: mapped=%s mapped2=%s", res.Mapped, res.Mapped2)
				}
			},
		},
		{
			name:       "three distinct IPs is unknown",
			legs:       []netip.AddrPort{a, far, far2},
			wantClass:  NATUnknown,
			wantMapped: a,
		},
		{
			name:        "split-exit 2 answering legs with different IPs",
			legs:        []netip.AddrPort{a, silent, far},
			wantClass:   NATSplitExit,
			wantMapped:  a,
			wantMapped2: far,
		},
		{
			name:              "leg 0 silent with two others answering votes class with invalid Mapped",
			legs:              []netip.AddrPort{silent, a, a},
			wantClass:         NATCone,
			wantInvalidMapped: true,
			wantMapped2:       a,
			check: func(t *testing.T, res NATResult) {
				if len(res.Legs) != 3 || res.Legs[0].Err == nil || res.Legs[1].Err != nil || res.Legs[2].Err != nil {
					t.Errorf("unexpected leg outcomes: %+v", res.Legs)
				}
			},
		},
		{
			name:              "all silent is stun-timeout",
			legs:              []netip.AddrPort{silent, silent},
			wantClass:         NATStunTimeout,
			wantInvalidMapped: true,
		},
		{
			name:      "primary blocked is udp-blocked",
			rawAddrs:  []*net.UDPAddr{{IP: net.ParseIP("203.0.113.5"), Port: 3478}},
			conn:      errWriteConn{},
			wantClass: NATUDPBlocked,
		},
		{
			name:               "one answer out of two is unknown",
			legs:               []netip.AddrPort{a, silent},
			wantClass:          NATUnknown,
			wantMapped:         a,
			wantInvalidMapped2: true,
		},
		{
			name:      "single leg is unknown",
			legs:      []netip.AddrPort{a},
			wantClass: NATUnknown,
		},
		{
			name:      "canceled context is an error",
			legs:      []netip.AddrPort{a},
			cancelCtx: true,
			wantErr:   true,
		},
		{
			name:              "primary down fallback",
			legs:              []netip.AddrPort{silent, fallbackMapped},
			wantClass:         NATUnknown,
			wantInvalidMapped: true,
			wantMapped2:       fallbackMapped,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			addrs := tc.rawAddrs
			if addrs == nil {
				addrs = make([]*net.UDPAddr, len(tc.legs))
				for i, ap := range tc.legs {
					if !ap.IsValid() {
						addrs[i] = blackholeAddr(t)
					} else {
						addrs[i] = startResponder(t, fixedReply(ap, false))
					}
				}
			}
			pc := tc.conn
			if pc == nil {
				pc = clientSocket(t)
			}
			ctx := t.Context()
			if tc.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(context.Background())
				cancel()
			}
			res, err := testClient().detectNAT(ctx, pc, legsOf(addrs...))
			if tc.wantErr {
				if err == nil {
					t.Fatal("detectNAT: err = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("detectNAT: %v", err)
			}
			if res.Class != tc.wantClass {
				t.Errorf("class = %q, want %q", res.Class, tc.wantClass)
			}
			if tc.wantInvalidMapped {
				if res.Mapped.IsValid() {
					t.Errorf("mapped = %s, want invalid", res.Mapped)
				}
			} else if tc.wantMapped.IsValid() && res.Mapped != tc.wantMapped {
				t.Errorf("mapped = %s, want %s", res.Mapped, tc.wantMapped)
			}
			if tc.wantInvalidMapped2 {
				if res.Mapped2.IsValid() {
					t.Errorf("mapped2 = %s, want invalid", res.Mapped2)
				}
			} else if tc.wantMapped2.IsValid() && res.Mapped2 != tc.wantMapped2 {
				t.Errorf("mapped2 = %s, want %s", res.Mapped2, tc.wantMapped2)
			}
			if tc.check != nil {
				tc.check(t, res)
			}
		})
	}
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

func TestResolveV6Fallback(t *testing.T) {
	t.Parallel()
	if got := ResolveV6(t.Context(), "192.0.2.10:3478", []string{"198.51.100.11:3478", "[2001:db8::10]:3478"}); got == nil || got.String() != "[2001:db8::10]:3478" {
		t.Errorf("ResolveV6 = %v, want [2001:db8::10]:3478", got)
	}
}

// Not parallel: installs SetNAT64ForTest so NAT64 lookup stays purely in-memory
// inside the synctest bubble.
func TestGatherDualUnresolvableSecondary(t *testing.T) {
	t.Cleanup(netiface.SetNAT64ForTest(netiface.NAT64Prefix{}))

	synctest.Test(t, func(t *testing.T) {
		a := netip.MustParseAddrPort("203.0.113.5:50000")
		primary := "127.0.0.1:34781"
		secondary := "127.0.0.1:34782"

		inCh := make(chan Datagram, 4)
		reply := fixedReply(a, false)
		pc := NewChanConn(
			func(p []byte, addr net.Addr) (int, error) {
				for _, resp := range reply(p) {
					inCh <- Datagram{Data: resp, Addr: addr}
				}
				return len(p), nil
			},
			func() net.Addr { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40000} },
			inCh,
			nil,
		)

		// Gate leg 2 behind synctest.Wait so leg 1's DNS failure is observed by
		// bindLegs before leg 0 and leg 2 trigger NATCone consensus early exit
		// (which otherwise intentionally cancels unfinished legs with ErrNoResponse).
		releaseSecondary := make(chan struct{})
		cl := testClient()
		cl.res = resolver{resolveUDPAddr: func(ctx context.Context, network, addr string) (*net.UDPAddr, error) {
			switch addr {
			case "nonexistent.invalid:3478":
				return nil, errors.New("no such host")
			case secondary:
				select {
				case <-releaseSecondary:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return resolveUDPAddrCtx(ctx, network, addr)
		}}

		type gatherOut struct {
			res DualNATResult
			err error
		}
		done := make(chan gatherOut, 1)
		go func() {
			res, err := cl.gatherDual(t.Context(), pc, primary, []string{"nonexistent.invalid:3478", secondary}, false, 0)
			done <- gatherOut{res: res, err: err}
		}()

		// Wait until leg 0 has answered, leg 1's ErrResolve has been applied,
		// and leg 2 is durably blocked on releaseSecondary.
		synctest.Wait()
		close(releaseSecondary)

		out := <-done
		if out.err != nil {
			t.Fatalf("gatherDual: %v", out.err)
		}
		res := out.res
		if res.V4.Class != NATCone {
			t.Errorf("class = %q, want %q", res.V4.Class, NATCone)
		}
		if len(res.V4.Legs) != 3 {
			t.Fatalf("len(res.V4.Legs) = %d, want 3", len(res.V4.Legs))
		}
		if res.V4.Legs[1].Server != "nonexistent.invalid:3478" || !errors.Is(res.V4.Legs[1].Err, ErrResolve) {
			t.Errorf("res.V4.Legs[1] = %+v, want Server=nonexistent.invalid:3478 with ErrResolve", res.V4.Legs[1])
		}
	})
}

func TestResolveV6Cancel(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	exited := make(chan struct{}, 2)

	r := resolver{resolveUDPAddr: func(_ context.Context, _, _ string) (*net.UDPAddr, error) {
		entered <- struct{}{}
		<-release
		exited <- struct{}{}
		return nil, errors.New("unblocked after test")
	}}
	t.Cleanup(func() {
		close(release)
		for range 2 {
			<-exited
		}
	})

	// Already-canceled context returns nil immediately without resolving.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if got := r.resolveV6(canceledCtx, "primary.example:3478", []string{"secondary.example:3478"}); got != nil {
		t.Fatalf("resolveV6(canceled) = %v, want nil", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	resCh := make(chan *net.UDPAddr, 1)
	go func() {
		resCh <- r.resolveV6(ctx, "primary.example:3478", []string{"secondary.example:3478"})
	}()

	<-entered
	cancel()

	select {
	case got := <-resCh:
		if got != nil {
			t.Fatalf("ResolveV6 = %v, want nil on context cancel", got)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("ResolveV6 did not return promptly on context cancel")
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

type manualDeadlineContext struct {
	parent context.Context
	done   chan struct{}
	mu     sync.Mutex
	err    error
}

func newManualDeadlineContext(parent context.Context) *manualDeadlineContext {
	return &manualDeadlineContext{parent: parent, done: make(chan struct{})}
}

func (c *manualDeadlineContext) expire() {
	c.mu.Lock()
	if c.err == nil {
		c.err = context.DeadlineExceeded
		close(c.done)
	}
	c.mu.Unlock()
}

func (c *manualDeadlineContext) Deadline() (time.Time, bool) {
	return time.Now().Add(time.Minute), true
}
func (c *manualDeadlineContext) Done() <-chan struct{} { return c.done }
func (c *manualDeadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
func (c *manualDeadlineContext) Value(key any) any { return c.parent.Value(key) }

// TestDetectNATDualPreservesV6OnV4DeadlineCancelRace verifies that when the
// parent context expires with context.DeadlineExceeded, stopV4() calling
// v4Cancel() cannot race ahead of child context propagation and turn the IPv4
// leg errors into context.Canceled (which would discard a valid IPv6 mapping).
func TestDetectNATDualPreservesV6OnV4DeadlineCancelRace(t *testing.T) {
	t.Parallel()
	v4Primary := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 34781}
	v4Secondary := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 34782}
	v6Server := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 3478}
	wantV6 := netip.MustParseAddrPort("[2001:db8::99]:54321")
	replyV6 := fixedReply(wantV6, false)

	for i := range 50 {
		synctest.Test(t, func(t *testing.T) {
			inCh := make(chan Datagram, 4)
			pc := NewChanConn(
				func(p []byte, addr net.Addr) (int, error) {
					if ua, ok := addr.(*net.UDPAddr); ok && ua.IP.Equal(v6Server.IP) {
						for _, resp := range replyV6(p) {
							inCh <- Datagram{Data: resp, Addr: addr}
						}
					}
					return len(p), nil
				},
				func() net.Addr { return &net.UDPAddr{IP: net.IPv6loopback, Port: 54321} },
				inCh,
				nil,
			)
			dctx := newManualDeadlineContext(t.Context())
			type out struct {
				res DualNATResult
				err error
			}
			done := make(chan out, 1)
			go func() {
				c := client{timeout: 500 * time.Millisecond, retries: 3}
				res, err := c.detectNATDual(dctx, pc, legsOf(v4Primary, v4Secondary), v6Server, 50*time.Millisecond)
				done <- out{res: res, err: err}
			}()

			// Wait until IPv6 has answered into v6Ch and both IPv4 probes are
			// durably blocked waiting for a reply, then expire the parent ctx.
			synctest.Wait()
			dctx.expire()

			got := <-done
			if got.err != nil {
				t.Fatalf("iter %d: detectNATDual returned error %v, want nil with preserved V6", i, got.err)
			}
			if got.res.V6 != wantV6 {
				t.Fatalf("iter %d: V6 = %v, want %v", i, got.res.V6, wantV6)
			}
			if got.res.V4.Class != NATStunTimeout {
				t.Fatalf("iter %d: V4.Class = %q, want %q", i, got.res.V4.Class, NATStunTimeout)
			}
		})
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

			res, err := answeringClient().detectNATDual(ctx, pc, legsOf(primary, secondary), v6Server, 0)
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

func TestTokenBucket(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("burst and drop", func(t *testing.T) {
		b := newTokenBucket(10, 3, t0)
		for i := range 3 {
			if !b.allow(t0) {
				t.Fatalf("allow #%d at t0 = false, want true", i+1)
			}
		}
		if b.allow(t0) {
			t.Fatal("allow #4 at t0 = true, want false (burst exhausted)")
		}
	})

	t.Run("fractional refill stays dropped until full token", func(t *testing.T) {
		b := newTokenBucket(10, 2, t0) // 1 token per 100ms
		if !b.allow(t0) || !b.allow(t0) {
			t.Fatal("initial burst unexpectedly denied")
		}
		// 50ms -> 0.5 tokens: still denied.
		if b.allow(t0.Add(50 * time.Millisecond)) {
			t.Fatal("allow at +50ms (0.5 tokens) = true, want false")
		}
		// +40ms (total 90ms) -> 0.9 tokens: still denied.
		if b.allow(t0.Add(90 * time.Millisecond)) {
			t.Fatal("allow at +90ms (0.9 tokens) = true, want false")
		}
		// +10ms (total 100ms) -> 1.0 token: allowed.
		if !b.allow(t0.Add(100 * time.Millisecond)) {
			t.Fatal("allow at +100ms (1.0 token) = false, want true")
		}
		// Immediately after at same timestamp: denied.
		if b.allow(t0.Add(100 * time.Millisecond)) {
			t.Fatal("second allow at +100ms = true, want false")
		}
	})

	t.Run("long idle caps at burst", func(t *testing.T) {
		b := newTokenBucket(10, 3, t0)
		for range 3 {
			if !b.allow(t0) {
				t.Fatal("initial burst unexpectedly denied")
			}
		}
		later := t0.Add(10 * time.Second) // would refill 100, must cap at 3
		for i := range 3 {
			if !b.allow(later) {
				t.Fatalf("allow #%d after idle = false, want true", i+1)
			}
		}
		if b.allow(later) {
			t.Fatal("allow #4 after idle = true, want false (must cap at burst)")
		}
	})

	t.Run("backward and equal clock is safe", func(t *testing.T) {
		b := newTokenBucket(10, 3, t0)
		t1 := t0.Add(10 * time.Second)
		// Consume 1 token at t1; 2 remain and last is t1.
		if !b.allow(t1) {
			t.Fatal("allow at t1 = false, want true")
		}
		// Step backwards by 5s: must not corrupt tokens or move last backwards.
		back := t1.Add(-5 * time.Second)
		if !b.allow(back) || !b.allow(back) {
			t.Fatal("remaining 2 tokens should still be allowed on backward clock")
		}
		if b.allow(back) {
			t.Fatal("allow with 0 tokens on backward clock = true, want false")
		}
		// Stepping to t1 + 50ms must only refill 0.5 tokens (not 5.05s from back).
		if b.allow(t1.Add(50 * time.Millisecond)) {
			t.Fatal("allow at t1+50ms = true, want false (last must not have moved backwards)")
		}
		// Stepping to t1 + 100ms refills 1 full token.
		if !b.allow(t1.Add(100 * time.Millisecond)) {
			t.Fatal("allow at t1+100ms = false, want true")
		}
	})
}

// Not parallel: calls testing.AllocsPerRun.
func TestTokenBucketAllowAllocs(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b := newTokenBucket(defaultServeRate, defaultServeBurst, now)
	allocs := testing.AllocsPerRun(1000, func() {
		now = now.Add(time.Millisecond)
		_ = b.allow(now)
	})
	if allocs != 0 {
		t.Fatalf("tokenBucket.allow allocated %v times per run, want 0", allocs)
	}
}

type scriptedDatagram struct {
	data []byte
	from net.Addr
	at   time.Time
}

type writtenDatagram struct {
	data []byte
	to   net.Addr
}

// scriptedPacketConn feeds a deterministic sequence of incoming datagrams into
// serve, advancing now before each packet is returned, and records every WriteTo.
type scriptedPacketConn struct {
	packets []scriptedDatagram
	idx     int
	now     *time.Time
	writes  []writtenDatagram
}

func (c *scriptedPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	if c.idx >= len(c.packets) {
		return 0, nil, net.ErrClosed
	}
	pkt := c.packets[c.idx]
	c.idx++
	*c.now = pkt.at
	n := copy(p, pkt.data)
	return n, pkt.from, nil
}

func (c *scriptedPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	cp := append([]byte(nil), p...)
	c.writes = append(c.writes, writtenDatagram{data: cp, to: addr})
	return len(p), nil
}

func (c *scriptedPacketConn) SetReadDeadline(time.Time) error { return nil }

func makeBindingReq(id byte) ([]byte, [12]byte) {
	var txID [12]byte
	txID[0] = id
	return EncodeBindingRequest(txID), txID
}

func TestServeRateLimit(t *testing.T) {
	t.Parallel()

	if defaultServeRate != 500 {
		t.Errorf("defaultServeRate = %v, want 500", defaultServeRate)
	}
	if defaultServeBurst != 1000 {
		t.Errorf("defaultServeBurst = %v, want 1000", defaultServeBurst)
	}
	if defaultServeConfig.rate != defaultServeRate || defaultServeConfig.burst != defaultServeBurst {
		t.Errorf("defaultServeConfig = %+v, want rate=%v burst=%v", defaultServeConfig, defaultServeRate, defaultServeBurst)
	}

	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 42), Port: 54321}

	t.Run("burst answered excess silently dropped and refills on clock advance", func(t *testing.T) {
		req1, tx1 := makeBindingReq(1)
		req2, tx2 := makeBindingReq(2)
		req3, tx3 := makeBindingReq(3)
		req4, _ := makeBindingReq(4)
		req5, _ := makeBindingReq(5)
		req6, tx6 := makeBindingReq(6)
		req7, _ := makeBindingReq(7)

		now := t0
		pc := &scriptedPacketConn{
			now: &now,
			packets: []scriptedDatagram{
				{data: req1, from: peer, at: t0},
				{data: req2, from: peer, at: t0},
				{data: req3, from: peer, at: t0},
				{data: req4, from: peer, at: t0},                            // burst+1 -> dropped
				{data: req5, from: peer, at: t0.Add(50 * time.Millisecond)}, // 0.5 tokens -> dropped
				{data: req6, from: peer, at: t0.Add(100 * time.Millisecond)},
				{data: req7, from: peer, at: t0.Add(100 * time.Millisecond)}, // 0 tokens -> dropped
			},
		}

		cfg := serveConfig{
			rate:  10,
			burst: 3,
			now:   func() time.Time { return now },
		}
		if err := serve(t.Context(), pc, cfg); err != nil {
			t.Fatalf("serve: %v", err)
		}

		wantTx := [][12]byte{tx1, tx2, tx3, tx6}
		if len(pc.writes) != len(wantTx) {
			t.Fatalf("WriteTo count = %d, want %d", len(pc.writes), len(wantTx))
		}
		for i, w := range pc.writes {
			msg, err := Decode(w.data)
			if err != nil {
				t.Fatalf("reply #%d decode: %v", i, err)
			}
			if msg.Type != BindingSuccess {
				t.Errorf("reply #%d type = 0x%04x, want BindingSuccess", i, msg.Type)
			}
			if msg.TransactionID != wantTx[i] {
				t.Errorf("reply #%d txID = %x, want %x", i, msg.TransactionID, wantTx[i])
			}
		}
	})

	t.Run("non-STUN flood consumes tokens before Decode", func(t *testing.T) {
		reqDropped, _ := makeBindingReq(10)
		reqAfterRefill, txAfterRefill := makeBindingReq(11)

		now := t0
		pc := &scriptedPacketConn{
			now: &now,
			packets: []scriptedDatagram{
				{data: []byte("not stun"), from: peer, at: t0},
				{data: []byte{0x00, 0x01, 0x00, 0x00, 0xde, 0xad, 0xbe, 0xef, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, from: peer, at: t0},
				{data: []byte{0x00}, from: peer, at: t0},
				{data: reqDropped, from: peer, at: t0}, // starved by flood
				{data: reqAfterRefill, from: peer, at: t0.Add(100 * time.Millisecond)},
			},
		}

		cfg := serveConfig{
			rate:  10,
			burst: 3,
			now:   func() time.Time { return now },
		}
		if err := serve(t.Context(), pc, cfg); err != nil {
			t.Fatalf("serve: %v", err)
		}

		if len(pc.writes) != 1 {
			t.Fatalf("WriteTo count = %d, want 1 (only request after refill)", len(pc.writes))
		}
		msg, err := Decode(pc.writes[0].data)
		if err != nil {
			t.Fatalf("reply decode: %v", err)
		}
		if msg.TransactionID != txAfterRefill {
			t.Errorf("reply txID = %x, want %x", msg.TransactionID, txAfterRefill)
		}
	})
}

func TestNATResultEffectiveMapped(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddrPort("203.0.113.5:50000")
	aMappedV6 := netip.MustParseAddrPort("[::ffff:203.0.113.5]:50000")
	b := netip.MustParseAddrPort("203.0.113.5:50001")
	far := netip.MustParseAddrPort("198.51.100.9:50000")

	mkOutcomes := func(aps ...netip.AddrPort) []LegOutcome {
		out := make([]LegOutcome, len(aps))
		for i, ap := range aps {
			if ap.IsValid() {
				out[i] = LegOutcome{Server: "leg", Mapped: ap, RTT: time.Millisecond}
			} else {
				out[i] = LegOutcome{Server: "leg", Err: ErrNoResponse}
			}
		}
		return out
	}

	var silent netip.AddrPort
	tests := []struct {
		name       string
		res        NATResult
		wantMapped netip.AddrPort
		wantLeg    int
	}{
		{
			name: "leg 0 answered cone",
			res: func() NATResult {
				r, _ := summarizeOutcomes(mkOutcomes(a, a), false)
				return r
			}(),
			wantMapped: a,
			wantLeg:    0,
		},
		{
			name: "silent leg 0 with two agreeing secondaries",
			res: func() NATResult {
				r, _ := summarizeOutcomes(mkOutcomes(silent, a, a), false)
				return r
			}(),
			wantMapped: a,
			wantLeg:    1,
		},
		{
			name: "silent leg 0 with 4 legs picks consensus not Mapped2",
			res: func() NATResult {
				r, _ := summarizeOutcomes(mkOutcomes(silent, far, a, a), false)
				if r.Mapped.IsValid() {
					t.Fatalf("expected invalid Mapped, got %s", r.Mapped)
				}
				if r.Mapped2 != far {
					t.Fatalf("expected Mapped2 = %s, got %s", far, r.Mapped2)
				}
				return r
			}(),
			wantMapped: a,
			wantLeg:    2,
		},
		{
			name: "silent leg 0 matches IPv4-in-IPv6 with plain IPv4",
			res: func() NATResult {
				r, _ := summarizeOutcomes(mkOutcomes(silent, aMappedV6, a), false)
				return r
			}(),
			wantMapped: aMappedV6,
			wantLeg:    1,
		},
		{
			name: "silent leg 0 with single secondary (NATUnknown) has no effective mapping",
			res: func() NATResult {
				r, _ := summarizeOutcomes(mkOutcomes(silent, a), false)
				return r
			}(),
			wantMapped: netip.AddrPort{},
			wantLeg:    -1,
		},
		{
			name: "silent leg 0 with split-exit has no effective mapping",
			res: func() NATResult {
				r, _ := summarizeOutcomes(mkOutcomes(silent, a, far), false)
				return r
			}(),
			wantMapped: netip.AddrPort{},
			wantLeg:    -1,
		},
		{
			name: "silent leg 0 with symmetric secondaries has no effective mapping",
			res: func() NATResult {
				r, _ := summarizeOutcomes(mkOutcomes(silent, a, b), false)
				return r
			}(),
			wantMapped: netip.AddrPort{},
			wantLeg:    -1,
		},
		{
			name: "all silent (NATStunTimeout) has no effective mapping",
			res: func() NATResult {
				r, _ := summarizeOutcomes(mkOutcomes(silent, silent), false)
				return r
			}(),
			wantMapped: netip.AddrPort{},
			wantLeg:    -1,
		},
		{
			name:       "synthetic NATResult with Mapped and no Legs returns Mapped",
			res:        NATResult{Class: NATCone, Mapped: a},
			wantMapped: a,
			wantLeg:    -1,
		},
		{
			name:       "synthetic NATCone without Mapped or Legs returns invalid",
			res:        NATResult{Class: NATCone, Mapped2: a},
			wantMapped: netip.AddrPort{},
			wantLeg:    -1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.res.EffectiveMapped(); got != tc.wantMapped {
				t.Errorf("EffectiveMapped() = %v, want %v", got, tc.wantMapped)
			}
			if got := tc.res.EffectiveLeg(); got != tc.wantLeg {
				t.Errorf("EffectiveLeg() = %d, want %d", got, tc.wantLeg)
			}
		})
	}
}

func TestResolveUDPAddrCtxLiteralsAndFamily(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Literal IPv4 works on udp4 and udp, rejected on udp6.
	a4, err := resolveUDPAddrCtx(ctx, "udp4", "192.0.2.1:3478")
	if err != nil || a4.String() != "192.0.2.1:3478" {
		t.Fatalf("udp4 literal = (%v, %v)", a4, err)
	}
	if _, err := resolveUDPAddrCtx(ctx, "udp6", "192.0.2.1:3478"); err == nil {
		t.Fatal("udp6 accepted IPv4 literal, want error")
	}

	// Literal IPv6 with %zone works on udp6 and preserves zone, rejected on udp4.
	a6, err := resolveUDPAddrCtx(ctx, "udp6", "[fe80::1%eth0]:3478")
	if err != nil || a6.Zone != "eth0" || a6.Port != 3478 {
		t.Fatalf("udp6 literal with zone = (%+v, %v)", a6, err)
	}
	if _, err := resolveUDPAddrCtx(ctx, "udp4", "[2001:db8::1]:3478"); err == nil {
		t.Fatal("udp4 accepted IPv6 literal, want error")
	}

	// Canceled context fails hostname lookup promptly.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := resolveUDPAddrCtx(cctx, "udp4", "example.invalid:3478"); err == nil {
		t.Fatal("canceled hostname lookup succeeded, want error")
	}
}

type cancelDeadlineConn struct {
	mu           sync.Mutex
	deadlines    []time.Time
	deadlineWake chan struct{}
	reading      chan struct{}
	readOnce     sync.Once
}

func (c *cancelDeadlineConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }

func (c *cancelDeadlineConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadlines = append(c.deadlines, t)
	c.mu.Unlock()
	if !t.IsZero() && !t.After(time.Now()) {
		select {
		case c.deadlineWake <- struct{}{}:
		default:
		}
	}
	return nil
}

func (c *cancelDeadlineConn) ReadFrom(_ []byte) (int, net.Addr, error) {
	c.readOnce.Do(func() { close(c.reading) })
	<-c.deadlineWake
	return 0, nil, &timeoutErr{}
}

func TestBindRTTCancelUnblocksAndClearsDeadline(t *testing.T) {
	t.Parallel()
	pc := &cancelDeadlineConn{
		deadlineWake: make(chan struct{}, 1),
		reading:      make(chan struct{}),
	}
	cl := client{timeout: 30 * time.Second, retries: 1}
	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		_, _, err := cl.bindRTT(ctx, pc, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 3478})
		errCh <- err
	}()

	<-pc.reading
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("bindRTT err = %v, want context.Canceled", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("bindRTT did not unblock promptly on context cancel")
	}

	// The final SetReadDeadline call MUST be the zero time so the reused socket
	// is never poisoned by a late cancel nudge.
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if len(pc.deadlines) == 0 || !pc.deadlines[len(pc.deadlines)-1].IsZero() {
		t.Fatalf("last SetReadDeadline = %v, want zero time (all=%v)", pc.deadlines[len(pc.deadlines)-1], pc.deadlines)
	}
}

func TestServeCancelUnblocksAndClearsDeadline(t *testing.T) {
	t.Parallel()
	pc := &cancelDeadlineConn{
		deadlineWake: make(chan struct{}, 1),
		reading:      make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		errCh <- Serve(ctx, pc)
	}()

	<-pc.reading
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve err = %v, want nil on cancel", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("Serve did not unblock promptly on context cancel")
	}

	// The final SetReadDeadline call MUST be the zero time so a reused socket is
	// never poisoned by the cancel nudge.
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if len(pc.deadlines) < 2 || pc.deadlines[0].IsZero() || !pc.deadlines[len(pc.deadlines)-1].IsZero() {
		t.Fatalf("SetReadDeadline history = %v, want [non-zero, ..., zero]", pc.deadlines)
	}
}

type blockingNudgeConn struct {
	mu           sync.Mutex
	deadlines    []time.Time
	reading      chan struct{}
	readOnce     sync.Once
	unblockRead  chan struct{}
	nudgeEntered chan struct{}
	nudgeOnce    sync.Once
	releaseNudge chan struct{}
}

func (c *blockingNudgeConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }

func (c *blockingNudgeConn) SetReadDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		c.nudgeOnce.Do(func() { close(c.nudgeEntered) })
		<-c.releaseNudge
	}
	c.mu.Lock()
	c.deadlines = append(c.deadlines, t)
	c.mu.Unlock()
	return nil
}

func (c *blockingNudgeConn) ReadFrom(_ []byte) (int, net.Addr, error) {
	c.readOnce.Do(func() { close(c.reading) })
	<-c.unblockRead
	return 0, nil, &timeoutErr{}
}

// TestCancelDeadlineJoinsNudgeBeforeClearing proves both Serve and bindRTT wait
// for an in-flight cancel SetReadDeadline nudge to finish before clearing the
// read deadline to zero and returning.
func TestCancelDeadlineJoinsNudgeBeforeClearing(t *testing.T) {
	t.Parallel()

	runCase := func(t *testing.T, run func(ctx context.Context, pc PacketConn) error, wantErr error) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			pc := &blockingNudgeConn{
				reading:      make(chan struct{}),
				unblockRead:  make(chan struct{}),
				nudgeEntered: make(chan struct{}),
				releaseNudge: make(chan struct{}),
			}
			ctx, cancel := context.WithCancel(context.Background())

			errCh := make(chan error, 1)
			go func() {
				errCh <- run(ctx, pc)
			}()

			<-pc.reading
			cancel()
			<-pc.nudgeEntered

			// Unblock ReadFrom while the cancel nudge is still inside SetReadDeadline.
			close(pc.unblockRead)
			synctest.Wait()

			select {
			case err := <-errCh:
				t.Fatalf("returned early (%v) before cancel nudge finished", err)
			default:
			}

			// Release the nudge: it must finish before the zero-deadline clear runs.
			close(pc.releaseNudge)
			err := <-errCh
			if !errors.Is(err, wantErr) {
				t.Fatalf("err = %v, want %v", err, wantErr)
			}

			pc.mu.Lock()
			defer pc.mu.Unlock()
			n := len(pc.deadlines)
			if n < 2 || pc.deadlines[n-2].IsZero() || !pc.deadlines[n-1].IsZero() {
				t.Fatalf("SetReadDeadline history = %v, want [..., non-zero nudge, zero clear]", pc.deadlines)
			}
		})
	}

	t.Run("Serve", func(t *testing.T) {
		t.Parallel()
		runCase(t, func(ctx context.Context, pc PacketConn) error {
			return Serve(ctx, pc)
		}, nil)
	})

	t.Run("bindRTT", func(t *testing.T) {
		t.Parallel()
		cl := client{timeout: 30 * time.Second, retries: 1}
		runCase(t, func(ctx context.Context, pc PacketConn) error {
			_, _, err := cl.bindRTT(ctx, pc, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 3478})
			return err
		}, context.Canceled)
	})
}

// TestDetectNATDualConsensusEarlyExitDeadThirdLeg verifies that DetectNATDual
// returns NATCone immediately (~20-50ms) when 2 of 3 IPv4 legs answer
// identically while the 3rd leg drops packets, never waiting 500-1500ms.
func TestDetectNATDualConsensusEarlyExitDeadThirdLeg(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("203.0.113.55:51000")
	l0 := startResponder(t, fixedReply(mapped, false))
	l1 := startResponder(t, fixedReply(mapped, false))
	dead := blackholeAddr(t)
	pc := clientSocket(t)

	// Production-like timeout/retries (500ms * 3 = 1500ms) so waiting on the
	// dead 3rd leg would take >=1500ms.
	cl := client{timeout: 500 * time.Millisecond, retries: 3}
	start := time.Now()
	res, err := cl.detectNATDual(t.Context(), pc, legsOf(l0, l1, dead), nil, 0)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("detectNATDual: %v", err)
	}
	if res.V4.Class != NATCone || res.V4.Mapped != mapped {
		t.Fatalf("V4 = %+v, want cone %s", res.V4, mapped)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("detectNATDual took %v with 2/3 cone consensus and blackholed 3rd leg, want <100ms", elapsed)
	}
}

// TestDetectNATDualConsensusEarlyExitHungDNSThirdLeg verifies that per-leg
// streaming Resolve + Bind returns NATCone immediately (~20-50ms) when 2 of 3
// IPv4 legs answer identically while the 3rd leg hangs in DNS (even if the DNS
// lookup ignores ctx cancellation).
func TestDetectNATDualConsensusEarlyExitHungDNSThirdLeg(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("203.0.113.56:51001")
	l0 := startResponder(t, fixedReply(mapped, false))
	l1 := startResponder(t, fixedReply(mapped, false))
	pc := clientSocket(t)

	releaseDNS := make(chan struct{})
	dnsExited := make(chan struct{}, 1)
	t.Cleanup(func() {
		close(releaseDNS)
		<-dnsExited
	})

	cl := client{
		timeout: 500 * time.Millisecond,
		retries: 3,
		res: resolver{resolveUDPAddr: func(ctx context.Context, network, addr string) (*net.UDPAddr, error) {
			if addr == "hung.dns.invalid:3478" {
				<-releaseDNS
				dnsExited <- struct{}{}
				return nil, errors.New("dns hung")
			}
			return resolveUDPAddrCtx(ctx, network, addr)
		}},
	}

	legs := []Leg{
		{Server: l0.String()},
		{Server: l1.String()},
		{Server: "hung.dns.invalid:3478"},
	}
	start := time.Now()
	res, err := cl.detectNATDual(t.Context(), pc, legs, nil, 0)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("detectNATDual: %v", err)
	}
	if res.V4.Class != NATCone || res.V4.Mapped != mapped {
		t.Fatalf("V4 = %+v, want cone %s", res.V4, mapped)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("detectNATDual took %v with hung DNS 3rd leg, want <100ms", elapsed)
	}
}

// TestGatherDualPrimaryDNSFailPreservesSecondaryConsensus verifies that when
// leg 0 fails DNS while two secondaries resolve and agree, GatherDual preserves
// the secondaries and returns NATCone with EffectiveMapped() valid.
func TestGatherDualPrimaryDNSFailPreservesSecondaryConsensus(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("203.0.113.57:51002")
	s1 := startResponder(t, fixedReply(mapped, false))
	s2 := startResponder(t, fixedReply(mapped, false))
	pc := clientSocket(t)

	cl := client{
		timeout: 500 * time.Millisecond,
		retries: 2,
		res: resolver{resolveUDPAddr: func(ctx context.Context, network, addr string) (*net.UDPAddr, error) {
			if addr == "primary.fail.invalid:3478" {
				return nil, errors.New("no such host")
			}
			return resolveUDPAddrCtx(ctx, network, addr)
		}},
	}

	start := time.Now()
	res, err := cl.gatherDual(t.Context(), pc, "primary.fail.invalid:3478", []string{s1.String(), s2.String()}, false, 0)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("gatherDual: %v", err)
	}
	if res.V4.Class != NATCone {
		t.Fatalf("V4.Class = %q, want %q", res.V4.Class, NATCone)
	}
	if res.V4.Mapped.IsValid() {
		t.Fatalf("V4.Mapped = %v, want invalid when primary failed DNS", res.V4.Mapped)
	}
	if got := res.V4.EffectiveMapped(); got != mapped {
		t.Fatalf("EffectiveMapped() = %v, want %v", got, mapped)
	}
	if idx := res.V4.EffectiveLeg(); idx != 1 || res.V4.Legs[idx].Addr == nil {
		t.Fatalf("EffectiveLeg() = %d (legs=%+v), want 1 with non-nil Addr", idx, res.V4.Legs)
	}
	if !errors.Is(res.V4.Legs[0].Err, ErrResolve) {
		t.Fatalf("Legs[0].Err = %v, want ErrResolve", res.V4.Legs[0].Err)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("gatherDual took %v, want <100ms", elapsed)
	}
}

// TestResolveV6Concurrent verifies that ResolveV6 resolves all candidates
// concurrently so a hung primary AAAA lookup never blocks a fast secondary.
func TestResolveV6Concurrent(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		exited := make(chan struct{}, 1)
		t.Cleanup(func() {
			close(release)
			<-exited
			synctest.Wait()
		})

		r := resolver{resolveUDPAddr: func(ctx context.Context, network, addr string) (*net.UDPAddr, error) {
			if addr == "slow-v6.invalid:3478" {
				<-release
				exited <- struct{}{}
				return nil, errors.New("hung")
			}
			return resolveUDPAddrCtx(ctx, network, addr)
		}}

		start := time.Now()
		got := r.resolveV6(t.Context(), "slow-v6.invalid:3478", []string{"[2001:db8::99]:3478"})
		elapsed := time.Since(start)
		if got == nil || got.String() != "[2001:db8::99]:3478" {
			t.Fatalf("resolveV6 = %v, want [2001:db8::99]:3478", got)
		}
		if elapsed > 100*time.Millisecond {
			t.Fatalf("resolveV6 took %v, want immediate concurrent return", elapsed)
		}
	})
}

// TestGatherDualDuplicateResolvedIPDoesNotFalseCone verifies that two distinct
// hostnames resolving to the exact same IP:port cannot falsely vote NATCone.
func TestGatherDualDuplicateResolvedIPDoesNotFalseCone(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("203.0.113.58:51003")
	srv := startResponder(t, fixedReply(mapped, false))
	pc := clientSocket(t)

	cl := client{
		timeout: 100 * time.Millisecond,
		retries: 1,
		res: resolver{resolveUDPAddr: func(_ context.Context, network, addr string) (*net.UDPAddr, error) {
			if network == "udp4" && (addr == "alias-a.example:3478" || addr == "alias-b.example:3478") {
				return srv, nil
			}
			return nil, errors.New("unexpected")
		}},
	}
	res, err := cl.gatherDual(t.Context(), pc, "alias-a.example:3478", []string{"alias-b.example:3478"}, false, 0)
	if err != nil {
		t.Fatalf("gatherDual: %v", err)
	}
	if res.V4.Class != NATUnknown {
		t.Fatalf("V4.Class = %q, want %q (duplicate resolved IP must not vote cone)", res.V4.Class, NATUnknown)
	}
	if len(res.V4.Legs) != 1 {
		t.Fatalf("len(Legs) = %d, want 1 (duplicate dropped)", len(res.V4.Legs))
	}
}

// TestGatherDualLeg0DNSTimeoutWithSilentSecondaryReturnsDeadlineExceeded
// verifies that when parent ctx expires while leg 0 is still in DNS (returning
// ctx.Err()) and leg 1 resolved against a silent server, GatherDual returns
// context.DeadlineExceeded and NOT ErrResolve, so callers classify it as
// NATStunTimeout rather than an unresolvable host.
func TestGatherDualLeg0DNSTimeoutWithSilentSecondaryReturnsDeadlineExceeded(t *testing.T) {
	t.Parallel()
	silentPC, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = silentPC.Close() })
	silentAddr := silentPC.LocalAddr().(*net.UDPAddr)
	pc := clientSocket(t)

	cl := client{
		timeout: 500 * time.Millisecond,
		retries: 3,
		res: resolver{resolveUDPAddr: func(ctx context.Context, network, addr string) (*net.UDPAddr, error) {
			if addr == "slow-primary.invalid:3478" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return resolveUDPAddrCtx(ctx, network, addr)
		}},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()

	_, err = cl.gatherDual(ctx, pc, "slow-primary.invalid:3478", []string{silentAddr.String()}, false, 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("gatherDual err = %v, want context.DeadlineExceeded", err)
	}
	if errors.Is(err, ErrResolve) {
		t.Fatalf("gatherDual err = %v, must NOT wrap ErrResolve on context deadline", err)
	}
}

// TestGatherDualSingleLegHungDNSRespectsCtxCancel verifies that single-leg
// GatherDual does not block on a custom/hung DNS resolver that ignores ctx.
func TestGatherDualSingleLegHungDNSRespectsCtxCancel(t *testing.T) {
	t.Parallel()
	releaseDNS := make(chan struct{})
	dnsExited := make(chan struct{}, 1)
	t.Cleanup(func() {
		close(releaseDNS)
		<-dnsExited
	})

	pc := clientSocket(t)
	cl := client{
		timeout: 500 * time.Millisecond,
		retries: 2,
		res: resolver{resolveUDPAddr: func(_ context.Context, _ string, _ string) (*net.UDPAddr, error) {
			<-releaseDNS
			dnsExited <- struct{}{}
			return nil, errors.New("dns hung")
		}},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := cl.gatherDual(ctx, pc, "hung-single.invalid:3478", nil, false, 0)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("gatherDual err = %v, want context.DeadlineExceeded", err)
	}
	if errors.Is(err, ErrResolve) {
		t.Fatalf("gatherDual err = %v, must NOT wrap ErrResolve on context deadline", err)
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("single-leg gatherDual took %v with hung DNS, want prompt ctx return", elapsed)
	}
}

// TestGatherDualConsensusCancelUnresolvedLegIsNoResponse verifies that when two
// legs reach NATCone consensus while a third leg is still resolving, the
// consensus early-exit cancellation marks that leg as ErrNoResponse rather than
// misreporting it as ErrResolve ("resolve failed").
func TestGatherDualConsensusCancelUnresolvedLegIsNoResponse(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("203.0.113.59:51004")
	l0 := startResponder(t, fixedReply(mapped, false))
	l2 := startResponder(t, fixedReply(mapped, false))
	pc := clientSocket(t)

	resolveCanceled := make(chan struct{}, 1)
	cl := client{
		timeout: 500 * time.Millisecond,
		retries: 2,
		res: resolver{resolveUDPAddr: func(ctx context.Context, network, addr string) (*net.UDPAddr, error) {
			if addr == "slow-middle.example:3478" {
				<-ctx.Done()
				select {
				case resolveCanceled <- struct{}{}:
				default:
				}
				return nil, ctx.Err()
			}
			return resolveUDPAddrCtx(ctx, network, addr)
		}},
	}

	res, err := cl.gatherDual(t.Context(), pc, l0.String(), []string{"slow-middle.example:3478", l2.String()}, false, 0)
	if err != nil {
		t.Fatalf("gatherDual: %v", err)
	}
	if res.V4.Class != NATCone {
		t.Fatalf("V4.Class = %q, want %q", res.V4.Class, NATCone)
	}
	if len(res.V4.Legs) != 3 {
		t.Fatalf("len(Legs) = %d, want 3", len(res.V4.Legs))
	}
	if errors.Is(res.V4.Legs[1].Err, ErrResolve) {
		t.Fatalf("Legs[1].Err = %v, must NOT wrap ErrResolve on consensus cancel", res.V4.Legs[1].Err)
	}
	if !errors.Is(res.V4.Legs[1].Err, ErrNoResponse) {
		t.Fatalf("Legs[1].Err = %v, want ErrNoResponse", res.V4.Legs[1].Err)
	}
	<-resolveCanceled
}
