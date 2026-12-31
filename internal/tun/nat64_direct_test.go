package tun

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/x/netiface"
)

// fakeNAT64PacketConn simulates an IPv6-only NAT64 PacketConn: it records the
// network it was opened with, rejects non-IPv6 writes with ENETUNREACH when
// opened on udp6, and echoes payloads back from the written UDP address so
// tests can assert exact wire destinations and reverse-NAT IPv4 replies.
type fakeNAT64PacketConn struct {
	network string

	mu     sync.Mutex
	writes []netip.AddrPort
	rxCh   chan fakeUDPRx
	closed chan struct{}
	once   sync.Once
}

type fakeUDPRx struct {
	from    *net.UDPAddr
	payload []byte
}

func newFakeNAT64PacketConn(network string) *fakeNAT64PacketConn {
	return &fakeNAT64PacketConn{
		network: network,
		rxCh:    make(chan fakeUDPRx, 32),
		closed:  make(chan struct{}),
	}
}

func (c *fakeNAT64PacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case <-c.closed:
		return 0, nil, net.ErrClosed
	case msg := <-c.rxCh:
		n := copy(p, msg.payload)
		return n, msg.from, nil
	}
}

func (c *fakeNAT64PacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	ua, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, syscall.EINVAL
	}
	ap := ua.AddrPort()
	ip := ap.Addr().Unmap()
	if c.network == "udp6" && !ip.Is6() {
		return 0, syscall.ENETUNREACH
	}
	c.mu.Lock()
	c.writes = append(c.writes, netip.AddrPortFrom(ip, ap.Port()))
	c.mu.Unlock()

	reply := append([]byte("echo:"), p...)
	select {
	case c.rxCh <- fakeUDPRx{
		from:    net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, ap.Port())),
		payload: reply,
	}:
	default:
	}
	return len(p), nil
}

func (c *fakeNAT64PacketConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *fakeNAT64PacketConn) LocalAddr() net.Addr {
	if c.network == "udp6" {
		return &net.UDPAddr{IP: net.IPv6loopback, Port: 40000}
	}
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40000}
}

func (c *fakeNAT64PacketConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeNAT64PacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeNAT64PacketConn) SetWriteDeadline(time.Time) error { return nil }

func (c *fakeNAT64PacketConn) recordedWrites() []netip.AddrPort {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]netip.AddrPort, len(c.writes))
	copy(out, c.writes)
	return out
}

func (c *fakeNAT64PacketConn) inject(from netip.AddrPort, payload []byte) bool {
	cp := append([]byte(nil), payload...)
	select {
	case <-c.closed:
		return false
	case c.rxCh <- fakeUDPRx{
		from:    net.UDPAddrFromAddrPort(from),
		payload: cp,
	}:
		return true
	}
}

func startDualRecordMockDNS(t *testing.T, records map[string][]netip.Addr) string {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			n, peer, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var p dnsmessage.Parser
			hdr, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			qname := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))
			b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
				ID:                 hdr.ID,
				Response:           true,
				RecursionDesired:   hdr.RecursionDesired,
				RecursionAvailable: true,
				RCode:              dnsmessage.RCodeSuccess,
			})
			_ = b.StartQuestions()
			_ = b.Question(q)
			_ = b.StartAnswers()
			for _, ip := range records[qname] {
				ip = ip.Unmap()
				if q.Type == dnsmessage.TypeA && ip.Is4() {
					_ = b.AResource(dnsmessage.ResourceHeader{
						Name:  q.Name,
						Type:  dnsmessage.TypeA,
						Class: dnsmessage.ClassINET,
						TTL:   60,
					}, dnsmessage.AResource{A: ip.As4()})
				} else if q.Type == dnsmessage.TypeAAAA && ip.Is6() {
					_ = b.AAAAResource(dnsmessage.ResourceHeader{
						Name:  q.Name,
						Type:  dnsmessage.TypeAAAA,
						Class: dnsmessage.ClassINET,
						TTL:   60,
					}, dnsmessage.AAAAResource{AAAA: ip.As16()})
				}
			}
			if resp, err := b.Finish(); err == nil {
				_, _ = pc.WriteTo(resp, peer)
			}
		}
	}()
	return pc.LocalAddr().String()
}

type noopExitDialer struct{}

func (noopExitDialer) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, io.EOF
}

func (noopExitDialer) OpenUDP(context.Context) (exit.ExitUDPSession, error) {
	return nil, io.EOF
}

func TestDirectTCPNAT64SynthesisAndPrivateIPv4Safety(t *testing.T) {
	t.Cleanup(func() {
		netiface.ClearPlatformNAT64Prefix()
		netiface.SetPlatformInterfaces(nil)
		netiface.InvalidateNAT64()
	})
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:           "pdp_ip0",
			Addrs:          []netip.Prefix{netip.MustParsePrefix("2001:db8:c001::5/64")},
			IsDefault:      true,
			IsUp:           true,
			IsPointToPoint: true,
		},
	})
	netiface.SetPlatformNAT64Prefix(netip.MustParsePrefix("2001:2:0:aab1::/96"))

	type dialRecord struct {
		network string
		addr    string
	}
	var (
		mu    sync.Mutex
		dials []dialRecord
	)

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		DirectTCPDialer: func(ctx context.Context, network, addr string, protectFD func(int) error) (net.Conn, error) {
			mu.Lock()
			dials = append(dials, dialRecord{network: network, addr: addr})
			mu.Unlock()
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				buf := make([]byte, 128)
				n, err := c2.Read(buf)
				if err == nil {
					_, _ = c2.Write(append([]byte("nat64-tcp:"), buf[:n]...))
				}
			}()
			return c1, nil
		},
	})

	// 1. Public IPv4 (exit-off -> ActionDirect) must synthesize via custom Apple Review prefix.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := h.dialTCP(ctx, netip.MustParseAddr("203.0.113.42"), 8080)
	if err != nil {
		t.Fatalf("dialTCP public IPv4 over NAT64: %v", err)
	}
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.CloseWrite()
	got, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "nat64-tcp:hello" {
		t.Fatalf("TCP payload = %q, want %q", string(got), "nat64-tcp:hello")
	}

	mu.Lock()
	if len(dials) != 1 || dials[0].network != "tcp6" || dials[0].addr != "[2001:2:0:aab1::cb00:712a]:8080" {
		t.Fatalf("public IPv4 dial = %+v, want [{tcp6 [2001:2:0:aab1::cb00:712a]:8080}]", dials)
	}
	dials = nil
	mu.Unlock()

	// 2. Non-public IPv4 targets (RFC1918, CGNAT, loopback) must NEVER be synthesized.
	for _, rawIP := range []string{"192.168.1.50", "10.0.0.5", "100.64.1.2", "127.0.0.1"} {
		ip := netip.MustParseAddr(rawIP)
		netw, addr := resolveDirectTCPTarget(ctx, net.JoinHostPort(ip.String(), "8080"))
		if netw != "tcp" || addr != net.JoinHostPort(ip.String(), "8080") {
			t.Errorf("resolveDirectTCPTarget(%s) = (%q, %q), want (\"tcp\", %q)", rawIP, netw, addr, net.JoinHostPort(ip.String(), "8080"))
		}
	}

	// 3. On dual-stack Wi-Fi (HasIPv4Route() == true), public IPv4 must NOT be synthesized.
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("192.168.1.42/24"), netip.MustParsePrefix("2001:db8:f1f1::42/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	netw, addr := resolveDirectTCPTarget(ctx, "203.0.113.42:8080")
	if netw != "tcp" || addr != "203.0.113.42:8080" {
		t.Fatalf("dual-stack resolveDirectTCPTarget = (%q, %q), want (\"tcp\", \"203.0.113.42:8080\")", netw, addr)
	}
}

func TestDirectUDPNAT64BidirectionalReverseNATAndPrivateRejection(t *testing.T) {
	t.Cleanup(func() {
		netiface.ClearPlatformNAT64Prefix()
		netiface.SetPlatformInterfaces(nil)
		netiface.InvalidateNAT64()
	})
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:           "pdp_ip0",
			Addrs:          []netip.Prefix{netip.MustParsePrefix("2001:db8:c001::5/64")},
			IsDefault:      true,
			IsUp:           true,
			IsPointToPoint: true,
		},
	})
	netiface.SetPlatformNAT64Prefix(netip.MustParsePrefix("2001:2:0:aab1::/96"))

	var (
		mu       sync.Mutex
		opened   []string
		fakeConn *fakeNAT64PacketConn
	)

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		DirectUDPListener: func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
			fc := newFakeNAT64PacketConn(network)
			mu.Lock()
			opened = append(opened, network)
			fakeConn = fc
			mu.Unlock()
			return fc, nil
		},
	})

	// 1. Send IPv4 UDP datagram to public IPv4 203.0.113.42:9000 -> must open udp6,
	// synthesize to [2001:2:0:aab1::cb00:712a]:9000, and reverse-NAT reply back as IPv4.
	dstIP := netip.MustParseAddr("203.0.113.42")
	uconn, err := h.dialUDP(dstIP, 9000)
	if err != nil {
		t.Fatalf("dialUDP: %v", err)
	}
	defer uconn.Close()
	_ = uconn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := uconn.Write([]byte("ping-v4")); err != nil {
		t.Fatalf("write UDP: %v", err)
	}
	buf := make([]byte, 128)
	n, err := uconn.Read(buf)
	if err != nil {
		t.Fatalf("read reverse-NAT UDP reply: %v", err)
	}
	if string(buf[:n]) != "echo:ping-v4" {
		t.Fatalf("UDP reply = %q, want %q", string(buf[:n]), "echo:ping-v4")
	}

	mu.Lock()
	gotOpened := append([]string(nil), opened...)
	fc := fakeConn
	mu.Unlock()
	if len(gotOpened) != 1 || gotOpened[0] != "udp6" {
		t.Fatalf("opened UDP networks = %v, want [udp6]", gotOpened)
	}
	writes := fc.recordedWrites()
	wantWire := netip.MustParseAddrPort("[2001:2:0:aab1::cb00:712a]:9000")
	if len(writes) != 1 || writes[0] != wantWire {
		t.Fatalf("wire UDP writes = %v, want [%v]", writes, wantWire)
	}

	// 2. Non-public IPv4 (RFC1918 / CGNAT) must NOT be synthesized onto the udp6 socket.
	for _, priv := range []string{"192.168.1.50", "100.64.1.2"} {
		pconn, err := h.dialUDP(netip.MustParseAddr(priv), 9000)
		if err != nil {
			t.Fatalf("dialUDP(%s): %v", priv, err)
		}
		_, _ = pconn.Write([]byte("priv-drop"))
		_ = pconn.Close()
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	// Check that no NAT64 writes were made for RFC1918 / CGNAT addresses.
	if fakeConn != nil {
		for _, w := range fakeConn.recordedWrites() {
			if w != wantWire {
				t.Fatalf("unexpected wire write to %v for private IPv4 target", w)
			}
		}
	}
	mu.Unlock()
}

func TestDirectUDPFakeIPSTUNAndResolveDirectIPOverIPv6OnlyNAT64(t *testing.T) {
	t.Cleanup(func() {
		netiface.ClearPlatformNAT64Prefix()
		netiface.SetPlatformInterfaces(nil)
		netiface.InvalidateNAT64()
	})
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:           "pdp_ip0",
			Addrs:          []netip.Prefix{netip.MustParsePrefix("2001:db8:c001::5/64")},
			IsDefault:      true,
			IsUp:           true,
			IsPointToPoint: true,
		},
	})
	netiface.SetPlatformNAT64Prefix(netip.MustParsePrefix("2001:2:0:aab1::/96"))

	dualV4 := netip.MustParseAddr("198.51.100.10")
	dualV6 := netip.MustParseAddr("2001:db8:5700::10")
	v4Only := netip.MustParseAddr("198.51.100.20")
	dnsAddr := startDualRecordMockDNS(t, map[string][]netip.Addr{
		"dual-stun.example":   {dualV4, dualV6},
		"v4only-stun.example": {v4Only},
	})

	var (
		mu      sync.Mutex
		conns   []*fakeNAT64PacketConn
		openCnt atomic.Int32
	)
	h := newTestHarness(t, Config{
		UpstreamDNS: dnsAddr,
		Router:      exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:        noopExitDialer{}, // exitActive() == true so DNS allocates Fake-IPs
		DirectUDPListener: func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
			fc := newFakeNAT64PacketConn(network)
			openCnt.Add(1)
			mu.Lock()
			conns = append(conns, fc)
			mu.Unlock()
			return fc, nil
		},
	})

	// 1. ResolveDirectIP must prefer IPv6 when !HasIPv4Route().
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gotDual, err := h.engine.ResolveDirectIP(ctx, "dual-stun.example")
	if err != nil {
		t.Fatalf("ResolveDirectIP(dual-stun.example): %v", err)
	}
	if gotDual != dualV6 {
		t.Fatalf("ResolveDirectIP(dual-stun.example) on IPv6-only = %v, want IPv6 %v", gotDual, dualV6)
	}

	// 2. Fake-IP STUN to dual-stack host: allocates Fake-IP 198.18.x.y via TUN DNS,
	// resolves to native IPv6 via DirectResolver, sends over udp6, and reverse-maps reply to Fake-IP.
	allocFakeIP := func(domain string) netip.Addr {
		t.Helper()
		resp := h.queryDNSUDP(t, domain, dnsmessage.TypeA)
		for _, ans := range resp.Answers {
			if ar, ok := ans.Body.(*dnsmessage.AResource); ok {
				ip := netip.AddrFrom4(ar.A)
				if DefaultFakeIPPrefix.Contains(ip) {
					return ip
				}
			}
		}
		t.Fatalf("no Fake-IP allocated for %s: %+v", domain, resp.Answers)
		return netip.Addr{}
	}

	dualFakeIP := allocFakeIP("dual-stun.example")
	u1, err := h.dialUDP(dualFakeIP, stunUDPPort)
	if err != nil {
		t.Fatalf("dialUDP dual Fake-IP STUN: %v", err)
	}
	defer u1.Close()
	_ = u1.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := u1.Write([]byte("stun-dual")); err != nil {
		t.Fatalf("write dual STUN: %v", err)
	}
	buf := make([]byte, 128)
	n, err := u1.Read(buf)
	if err != nil {
		t.Fatalf("read dual Fake-IP STUN reply: %v", err)
	}
	if string(buf[:n]) != "echo:stun-dual" {
		t.Fatalf("dual STUN reply = %q, want %q", string(buf[:n]), "echo:stun-dual")
	}

	// 3. Fake-IP STUN to IPv4-only host: resolves to public IPv4 198.51.100.20,
	// synthesizes NAT64 [2001:2:0:aab1::c633:6414]:3478 over udp6, and reverse-maps reply to Fake-IP.
	v4FakeIP := allocFakeIP("v4only-stun.example")
	u2, err := h.dialUDP(v4FakeIP, stunUDPPort)
	if err != nil {
		t.Fatalf("dialUDP v4only Fake-IP STUN: %v", err)
	}
	defer u2.Close()
	_ = u2.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := u2.Write([]byte("stun-v4only")); err != nil {
		t.Fatalf("write v4only STUN: %v", err)
	}
	n, err = u2.Read(buf)
	if err != nil {
		t.Fatalf("read v4only Fake-IP STUN reply: %v", err)
	}
	if string(buf[:n]) != "echo:stun-v4only" {
		t.Fatalf("v4only STUN reply = %q, want %q", string(buf[:n]), "echo:stun-v4only")
	}

	wantDualWire := netip.AddrPortFrom(dualV6, stunUDPPort)
	wantV4NAT64Wire := netip.MustParseAddrPort("[2001:2:0:aab1::c633:6414]:3478")
	var sawDual, sawV4NAT64 bool
	mu.Lock()
	for _, fc := range conns {
		if fc.network != "udp6" {
			t.Errorf("STUN direct socket network = %q, want udp6", fc.network)
		}
		for _, w := range fc.recordedWrites() {
			if w == wantDualWire {
				sawDual = true
			}
			if w == wantV4NAT64Wire {
				sawV4NAT64 = true
			}
		}
	}
	mu.Unlock()
	if !sawDual {
		t.Fatalf("expected native IPv6 STUN write to %v", wantDualWire)
	}
	if !sawV4NAT64 {
		t.Fatalf("expected NAT64-synthesized IPv6 STUN write to %v", wantV4NAT64Wire)
	}

	// 4. Switch to dual-stack -> ResolveDirectIP must prefer IPv4 again.
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("192.168.1.42/24"), netip.MustParsePrefix("2001:db8:f1f1::42/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	gotDualV4, err := h.engine.ResolveDirectIP(ctx, "dual-stun.example")
	if err != nil {
		t.Fatalf("ResolveDirectIP dual-stack: %v", err)
	}
	if gotDualV4 != dualV4 {
		t.Fatalf("ResolveDirectIP(dual-stun.example) on dual-stack = %v, want IPv4 %v", gotDualV4, dualV4)
	}
}

func TestDirectUDPNAT64ConeNATAndSpoofRejection(t *testing.T) {
	prefixes := []struct {
		name string
		cidr string
	}{
		{name: "prefix96", cidr: "2001:2:0:aab1::/96"},
		{name: "prefix64", cidr: "2001:db8:122:344::/64"},
	}

	for _, tc := range prefixes {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() {
				netiface.ClearPlatformNAT64Prefix()
				netiface.SetPlatformInterfaces(nil)
				netiface.InvalidateNAT64()
			})
			netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
				{
					Name:           "pdp_ip0",
					Addrs:          []netip.Prefix{netip.MustParsePrefix("2001:db8:c001::5/64")},
					IsDefault:      true,
					IsUp:           true,
					IsPointToPoint: true,
				},
			})
			rawPfx := netip.MustParsePrefix(tc.cidr)
			netiface.SetPlatformNAT64Prefix(rawPfx)
			pfx, ok := netiface.NewNAT64Prefix(rawPfx)
			if !ok {
				t.Fatalf("NewNAT64Prefix(%s) failed", tc.cidr)
			}
			mustSynth := func(v4 string, port uint16) netip.AddrPort {
				t.Helper()
				v6, ok := pfx.Synthesize(netip.MustParseAddr(v4))
				if !ok {
					t.Fatalf("Synthesize(%s) failed", v4)
				}
				return netip.AddrPortFrom(v6, port)
			}

			var (
				mu       sync.Mutex
				fakeConn *fakeNAT64PacketConn
			)
			h := newTestHarness(t, Config{
				Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
				UDPIdleTimeout: 5 * time.Second,
				DirectUDPListener: func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
					fc := newFakeNAT64PacketConn(network)
					mu.Lock()
					fakeConn = fc
					mu.Unlock()
					return fc, nil
				},
			})

			client := h.listenClientUDP4(t)
			_ = client.SetDeadline(time.Now().Add(5 * time.Second))
			buf := make([]byte, 256)

			// 1. Establish the direct UDP Cone NAT session by sending to 203.0.113.42:9000.
			initialDst := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 42), Port: 9000}
			if _, err := client.WriteTo([]byte("hello-cone"), initialDst); err != nil {
				t.Fatalf("WriteTo initial: %v", err)
			}
			n, from, err := client.ReadFrom(buf)
			if err != nil {
				t.Fatalf("ReadFrom initial: %v", err)
			}
			if from.String() != initialDst.String() || string(buf[:n]) != "echo:hello-cone" {
				t.Fatalf("initial reply = (%s, %q), want (%s, echo:hello-cone)", from, buf[:n], initialDst)
			}

			mu.Lock()
			fc := fakeConn
			mu.Unlock()
			if fc == nil {
				t.Fatal("expected fakeNAT64PacketConn to be opened")
			}

			// 2. Cone NAT reply from an alternate remote port on the same peer IPv4
			// (e.g., STUN CHANGE-REQUEST / ICE prflx).
			if !fc.inject(mustSynth("203.0.113.42", 9001), []byte("alt-port")) {
				t.Fatal("inject alt-port failed")
			}
			n, from, err = client.ReadFrom(buf)
			if err != nil {
				t.Fatalf("ReadFrom alt-port: %v", err)
			}
			if from.String() != "203.0.113.42:9001" || string(buf[:n]) != "alt-port" {
				t.Fatalf("alt-port reply = (%s, %q), want (203.0.113.42:9001, alt-port)", from, buf[:n])
			}

			// 3. Cone NAT reply from an alternate remote public IPv4 address
			// (e.g., QUIC preferred_address migration / P2P peer).
			if !fc.inject(mustSynth("198.51.100.77", 54321), []byte("alt-ip")) {
				t.Fatal("inject alt-ip failed")
			}
			n, from, err = client.ReadFrom(buf)
			if err != nil {
				t.Fatalf("ReadFrom alt-ip: %v", err)
			}
			if from.String() != "198.51.100.77:54321" || string(buf[:n]) != "alt-ip" {
				t.Fatalf("alt-ip reply = (%s, %q), want (198.51.100.77:54321, alt-ip)", from, buf[:n])
			}

			// 4. Spoofed NAT64 packets encoding non-public IPv4 addresses (Fake-IP,
			// loopback, TUN client IP, RFC1918, CGNAT), out-of-prefix IPv6, and
			// malformed RFC 6052 u-octet/suffix packets must all be dropped.
			for _, spoofV4 := range []string{"198.18.0.1", "127.0.0.1", "10.0.0.2", "192.168.1.1", "100.64.0.1"} {
				if !fc.inject(mustSynth(spoofV4, 9000), []byte("spoof:"+spoofV4)) {
					t.Fatalf("inject spoof %s failed", spoofV4)
				}
			}
			if !fc.inject(netip.MustParseAddrPort("[2001:db8:ffff::1]:9000"), []byte("spoof:out-of-prefix")) {
				t.Fatal("inject out-of-prefix failed")
			}
			if pfx.Prefix().Bits() < 96 {
				validV6, _ := pfx.Synthesize(netip.MustParseAddr("203.0.113.55"))
				badU := validV6.As16()
				badU[8] = 0x01
				if !fc.inject(netip.AddrPortFrom(netip.AddrFrom16(badU), 9000), []byte("spoof:bad-u")) {
					t.Fatal("inject bad-u failed")
				}
				badSuf := validV6.As16()
				badSuf[15] = 0x01
				if !fc.inject(netip.AddrPortFrom(netip.AddrFrom16(badSuf), 9000), []byte("spoof:bad-suffix")) {
					t.Fatal("inject bad-suffix failed")
				}
			}

			// Inject a valid sentinel packet after all spoofed packets. Because
			// ReadFrom processes packets in FIFO order, receiving the sentinel
			// immediately proves every preceding spoofed packet was dropped.
			if !fc.inject(mustSynth("203.0.113.99", 9999), []byte("sentinel")) {
				t.Fatal("inject sentinel failed")
			}
			n, from, err = client.ReadFrom(buf)
			if err != nil {
				t.Fatalf("ReadFrom sentinel: %v", err)
			}
			if from.String() != "203.0.113.99:9999" || string(buf[:n]) != "sentinel" {
				t.Fatalf("after spoofed packets got (%s, %q), want (203.0.113.99:9999, sentinel)", from, buf[:n])
			}
		})
	}
}

func TestDirectUDPNAT64Over256EndpointsPreservesFakeIPAndCollisionCleanup(t *testing.T) {
	t.Cleanup(func() {
		netiface.ClearPlatformNAT64Prefix()
		netiface.SetPlatformInterfaces(nil)
		netiface.InvalidateNAT64()
	})
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:           "pdp_ip0",
			Addrs:          []netip.Prefix{netip.MustParsePrefix("2001:db8:c001::5/64")},
			IsDefault:      true,
			IsUp:           true,
			IsPointToPoint: true,
		},
	})
	rawPfx := netip.MustParsePrefix("2001:2:0:aab1::/96")
	netiface.SetPlatformNAT64Prefix(rawPfx)
	pfx, ok := netiface.NewNAT64Prefix(rawPfx)
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}

	fakeResolvedV4 := netip.MustParseAddr("198.51.100.20")
	dnsAddr := startDualRecordMockDNS(t, map[string][]netip.Addr{
		"v4only-stun.example": {fakeResolvedV4},
	})

	var (
		mu       sync.Mutex
		fakeConn *fakeNAT64PacketConn
	)
	h := newTestHarness(t, Config{
		UpstreamDNS:    dnsAddr,
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		DirectHosts:    []string{"198.51.100.0/24", "203.0.113.0/24"},
		Exit:           noopExitDialer{},
		UDPIdleTimeout: 5 * time.Second,
		DirectUDPListener: func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
			fc := newFakeNAT64PacketConn(network)
			mu.Lock()
			fakeConn = fc
			mu.Unlock()
			return fc, nil
		},
	})

	// Allocate a Fake-IP for v4only-stun.example.
	resp := h.queryDNSUDP(t, "v4only-stun.example", dnsmessage.TypeA)
	var v4FakeIP netip.Addr
	for _, ans := range resp.Answers {
		if ar, ok := ans.Body.(*dnsmessage.AResource); ok {
			ip := netip.AddrFrom4(ar.A)
			if DefaultFakeIPPrefix.Contains(ip) {
				v4FakeIP = ip
				break
			}
		}
	}
	if !v4FakeIP.IsValid() {
		t.Fatalf("no Fake-IP allocated: %+v", resp.Answers)
	}

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 256)

	// 1. Send a Fake-IP STUN packet on this socket so realToClient records the Fake-IP mapping.
	fakeSTUNAddr := net.UDPAddrFromAddrPort(netip.AddrPortFrom(v4FakeIP, stunUDPPort))
	if _, err := client.WriteTo([]byte("stun-init"), fakeSTUNAddr); err != nil {
		t.Fatalf("WriteTo fake STUN: %v", err)
	}
	n, from, err := client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom fake STUN: %v", err)
	}
	if from.String() != fakeSTUNAddr.String() || string(buf[:n]) != "echo:stun-init" {
		t.Fatalf("fake STUN reply = (%s, %q), want (%s, echo:stun-init)", from, buf[:n], fakeSTUNAddr)
	}

	// 2. Send to 300 distinct public IPv4 destinations (> udpSessionMaxMapEntries=256)
	// on the exact same UDP socket.
	const totalEndpoints = 300
	dsts := make([]netip.AddrPort, 0, totalEndpoints)
	for i := 0; i < totalEndpoints; i++ {
		var ip netip.Addr
		if i < 150 {
			ip = netip.AddrFrom4([4]byte{198, 51, 100, byte(100 + i)})
		} else {
			ip = netip.AddrFrom4([4]byte{203, 0, 113, byte(1 + (i - 150))})
		}
		ap := netip.AddrPortFrom(ip, uint16(10000+i))
		dsts = append(dsts, ap)
		msg := fmt.Sprintf("pkt-%d", i)
		if _, err := client.WriteTo([]byte(msg), net.UDPAddrFromAddrPort(ap)); err != nil {
			t.Fatalf("WriteTo endpoint %d (%s): %v", i, ap, err)
		}
		n, from, err := client.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom endpoint %d (%s): %v", i, ap, err)
		}
		if from.String() != ap.String() || string(buf[:n]) != "echo:"+msg {
			t.Fatalf("endpoint %d reply = (%s, %q), want (%s, %q)", i, from, buf[:n], ap, "echo:"+msg)
		}
	}

	// 3. Verify realToClient was NOT polluted by any of the 300 non-Fake-IP NAT64
	// destinations and still holds only the single Fake-IP entry.
	h.engine.udpMu.Lock()
	if len(h.engine.directUDPSessions) != 1 {
		h.engine.udpMu.Unlock()
		t.Fatalf("directUDPSessions count = %d, want 1", len(h.engine.directUDPSessions))
	}
	var sess *directUDPSession
	for _, s := range h.engine.directUDPSessions {
		sess = s
	}
	h.engine.udpMu.Unlock()

	sess.fakeMu.Lock()
	mapLen := len(sess.realToClient)
	sess.fakeMu.Unlock()
	if mapLen != 1 {
		t.Fatalf("len(sess.realToClient) = %d after %d non-Fake-IP NAT64 destinations, want 1 (Fake-IP only)", mapLen, totalEndpoints)
	}

	mu.Lock()
	fc := fakeConn
	mu.Unlock()

	// 4. Inject fresh replies from ALL 300 endpoints (proving zero eviction drops)
	// AND from the Fake-IP's synthesized real address (proving Fake-IP entry was
	// never evicted and still takes precedence over ExtractIPv4).
	for i, ap := range dsts {
		v6, ok := pfx.Synthesize(ap.Addr())
		if !ok {
			t.Fatalf("Synthesize(%s) failed", ap.Addr())
		}
		wantPayload := fmt.Sprintf("recheck-%d", i)
		if !fc.inject(netip.AddrPortFrom(v6, ap.Port()), []byte(wantPayload)) {
			t.Fatalf("inject recheck %d failed", i)
		}
		n, from, err := client.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom recheck %d (%s): %v", i, ap, err)
		}
		if from.String() != ap.String() || string(buf[:n]) != wantPayload {
			t.Fatalf("recheck %d reply = (%s, %q), want (%s, %q)", i, from, buf[:n], ap, wantPayload)
		}
	}

	fakeWireV6, ok := pfx.Synthesize(fakeResolvedV4)
	if !ok {
		t.Fatal("Synthesize fakeResolvedV4 failed")
	}
	if !fc.inject(netip.AddrPortFrom(fakeWireV6, stunUDPPort), []byte("fakeip-still-live")) {
		t.Fatal("inject fakeip-still-live failed")
	}
	n, from, err = client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom fakeip-still-live: %v", err)
	}
	if from.String() != fakeSTUNAddr.String() || string(buf[:n]) != "fakeip-still-live" {
		t.Fatalf("Fake-IP reply after >256 endpoints = (%s, %q), want (%s, fakeip-still-live)", from, buf[:n], fakeSTUNAddr)
	}

	// 5. Collision cleanup: sending directly to the real IP 198.51.100.20:3478 on
	// the same socket must delete the stale Fake-IP entry from realToClient so
	// replies now surface with the real IPv4 source.
	realSTUNAddr := net.UDPAddrFromAddrPort(netip.AddrPortFrom(fakeResolvedV4, stunUDPPort))
	if _, err := client.WriteTo([]byte("direct-real"), realSTUNAddr); err != nil {
		t.Fatalf("WriteTo real STUN: %v", err)
	}
	n, from, err = client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom real STUN: %v", err)
	}
	if from.String() != realSTUNAddr.String() || string(buf[:n]) != "echo:direct-real" {
		t.Fatalf("real STUN reply after collision cleanup = (%s, %q), want (%s, echo:direct-real)", from, buf[:n], realSTUNAddr)
	}

	sess.fakeMu.Lock()
	mapLenAfter := len(sess.realToClient)
	sess.fakeMu.Unlock()
	if mapLenAfter != 0 {
		t.Fatalf("len(sess.realToClient) after collision cleanup = %d, want 0", mapLenAfter)
	}
}
