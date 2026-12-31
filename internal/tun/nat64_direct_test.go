package tun

import (
	"context"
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
