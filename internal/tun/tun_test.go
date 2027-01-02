package tun

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/ports"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
)

// pipeTUN is an in-memory wireguard-go tun.Device backed by buffered channels.
type pipeTUN struct {
	rxCh      chan []byte
	txCh      chan []byte
	events    chan tun.Event
	mtu       int
	closeOnce sync.Once
	closed    chan struct{}
}

func newPipeTUNPair(mtu int) (*pipeTUN, *pipeTUN) {
	a2b := make(chan []byte, 256)
	b2a := make(chan []byte, 256)
	a := &pipeTUN{
		rxCh:   b2a,
		txCh:   a2b,
		events: make(chan tun.Event, 1),
		mtu:    mtu,
		closed: make(chan struct{}),
	}
	b := &pipeTUN{
		rxCh:   a2b,
		txCh:   b2a,
		events: make(chan tun.Event, 1),
		mtu:    mtu,
		closed: make(chan struct{}),
	}
	return a, b
}

func (p *pipeTUN) File() *os.File { return nil }

func (p *pipeTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case <-p.closed:
		return 0, os.ErrClosed
	case pkt := <-p.rxCh:
		n := copy(bufs[0][offset:], pkt)
		sizes[0] = n
		return 1, nil
	}
}

func (p *pipeTUN) Write(bufs [][]byte, offset int) (int, error) {
	written := 0
	for _, b := range bufs {
		if offset > len(b) {
			continue
		}
		cp := make([]byte, len(b)-offset)
		copy(cp, b[offset:])
		select {
		case <-p.closed:
			return written, os.ErrClosed
		case p.txCh <- cp:
			written++
		}
	}
	return written, nil
}

func (p *pipeTUN) MTU() (int, error)        { return p.mtu, nil }
func (p *pipeTUN) Name() (string, error)    { return "pipe-tun", nil }
func (p *pipeTUN) Events() <-chan tun.Event { return p.events }
func (p *pipeTUN) BatchSize() int           { return 1 }
func (p *pipeTUN) Close() error {
	p.closeOnce.Do(func() {
		close(p.closed)
		close(p.events)
	})
	return nil
}

// testHarness wires a client-side gVisor stack to an Engine over an in-memory
// pipeTUN pair so tests exercise the full real L3/L4 TCP/UDP/DNS dataplane.
type testHarness struct {
	engine      *Engine
	clientStack *stack.Stack
	clientEP    *tunLinkEndpoint
	clientDev   *pipeTUN
	engineDev   *pipeTUN
}

func newTestHarness(t *testing.T, cfg Config) *testHarness {
	t.Helper()
	mtu := cfg.MTU
	if mtu <= 0 {
		mtu = DefaultMTU
	}
	engineDev, clientDev := newPipeTUNPair(mtu)
	cfg.Device = engineDev
	eng, err := Start(cfg)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	cs := stack.New(stack.Options{
		NetworkProtocols: []stack.NetworkProtocolFactory{
			ipv4.NewProtocolWithOptions(ipv4.Options{
				AllowExternalLoopbackTraffic: true,
			}),
			ipv6.NewProtocolWithOptions(ipv6.Options{
				AllowExternalLoopbackTraffic: true,
			}),
		},
		TransportProtocols: []stack.TransportProtocolFactory{
			tcp.NewProtocol,
			udp.NewProtocol,
		},
	})
	clientEP := newTUNLinkEndpoint(clientDev, mtu, nil, nil)
	if err := cs.CreateNIC(1, clientEP); err != nil {
		_ = eng.Close()
		t.Fatalf("client CreateNIC: %s", err)
	}
	clientPrefix := netip.MustParsePrefix("10.0.0.2/24")
	if err := cs.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: clientPrefix,
	}, stack.AddressProperties{}); err != nil {
		_ = eng.Close()
		t.Fatalf("client AddProtocolAddress: %s", err)
	}
	cs.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: 1},
		{Destination: header.IPv6EmptySubnet, NIC: 1},
	})

	h := &testHarness{
		engine:      eng,
		clientStack: cs,
		clientEP:    clientEP,
		clientDev:   clientDev,
		engineDev:   engineDev,
	}
	t.Cleanup(h.Close)
	return h
}

func (h *testHarness) Close() {
	if h.clientEP != nil {
		h.clientEP.Close()
	}
	if h.clientStack != nil {
		h.clientStack.Close()
		h.clientStack.Wait()
	}
	if h.clientEP != nil {
		h.clientEP.Wait()
	}
	if h.engine != nil {
		_ = h.engine.Close()
	}
}

func (h *testHarness) dialTCP(ctx context.Context, ip netip.Addr, port uint16) (*gonet.TCPConn, error) {
	addr := tcpip.FullAddress{
		NIC:  1,
		Addr: tcpip.AddrFromSlice(ip.AsSlice()),
		Port: port,
	}
	proto := ipv4.ProtocolNumber
	if ip.Is6() {
		proto = ipv6.ProtocolNumber
	}
	return gonet.DialContextTCP(ctx, h.clientStack, addr, proto)
}

func (h *testHarness) dialUDP(ip netip.Addr, port uint16) (*gonet.UDPConn, error) {
	raddr := &tcpip.FullAddress{
		NIC:  1,
		Addr: tcpip.AddrFromSlice(ip.AsSlice()),
		Port: port,
	}
	proto := ipv4.ProtocolNumber
	if ip.Is6() {
		proto = ipv6.ProtocolNumber
	}
	return gonet.DialUDP(h.clientStack, nil, raddr, proto)
}

func (h *testHarness) queryDNSUDP(t *testing.T, domain string, qtype dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	conn, err := h.dialUDP(DefaultDNSAddr, 53)
	if err != nil {
		t.Fatalf("dialUDP DNS: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	raw := buildDNSQuery(t, domain, qtype)
	if _, err := conn.Write(raw); err != nil {
		t.Fatalf("write DNS query: %v", err)
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read DNS response: %v", err)
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(buf[:n]); err != nil {
		t.Fatalf("unpack DNS response: %v", err)
	}
	return msg
}

func (h *testHarness) queryDNSTCP(t *testing.T, domain string, qtype dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := h.dialTCP(ctx, DefaultDNSAddr, 53)
	if err != nil {
		t.Fatalf("dialTCP DNS: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	raw := buildDNSQuery(t, domain, qtype)
	if err := writeDNSMessageTCP(conn, raw); err != nil {
		t.Fatalf("write TCP DNS query: %v", err)
	}
	resp, err := readDNSMessageTCP(conn)
	if err != nil {
		t.Fatalf("read TCP DNS response: %v", err)
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(resp); err != nil {
		t.Fatalf("unpack TCP DNS response: %v", err)
	}
	return msg
}

func buildDNSQuery(t *testing.T, domain string, qtype dnsmessage.Type) []byte {
	t.Helper()
	name := domain
	if len(name) == 0 || name[len(name)-1] != '.' {
		name += "."
	}
	mustName, err := dnsmessage.NewName(name)
	if err != nil {
		t.Fatalf("dnsmessage.NewName(%q): %v", name, err)
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:               0x1234,
		RecursionDesired: true,
	})
	if err := b.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := b.Question(dnsmessage.Question{
		Name:  mustName,
		Type:  qtype,
		Class: dnsmessage.ClassINET,
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func startMockUpstreamDNS(t *testing.T, answerIP [4]byte) (string, *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock DNS: %v", err)
	}
	var count atomic.Int32
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			count.Add(1)
			var p dnsmessage.Parser
			hdr, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			resp, err := buildAResponse(hdr, q, answerIP, 60)
			if err != nil {
				continue
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	t.Cleanup(func() { _ = pc.Close() })
	return pc.LocalAddr().String(), &count
}

type mockExitDialer struct {
	mu           sync.Mutex
	tcpTargets   []string
	udpTargets   []exit.TargetAddr
	tcpHandler   func(ctx context.Context, host string, port uint16) (net.Conn, error)
	udpReplyPref string
}

func (m *mockExitDialer) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	m.mu.Lock()
	m.tcpTargets = append(m.tcpTargets, host)
	fn := m.tcpHandler
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, host, port)
	}
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		_, _ = io.Copy(c2, c2)
	}()
	return c1, nil
}

func (m *mockExitDialer) OpenUDP(_ context.Context) (exit.ExitUDPSession, error) {
	return &mockExitUDPSession{
		parent: m,
		ch:     make(chan udpPacket, 16),
		closed: make(chan struct{}),
	}, nil
}

type udpPacket struct {
	target  exit.TargetAddr
	payload []byte
}

type mockExitUDPSession struct {
	parent    *mockExitDialer
	ch        chan udpPacket
	closed    chan struct{}
	closeOnce sync.Once
}

func (s *mockExitUDPSession) ID() uint16 { return 1 }

func (s *mockExitUDPSession) SendTarget(target exit.TargetAddr, payload []byte) error {
	s.parent.mu.Lock()
	s.parent.udpTargets = append(s.parent.udpTargets, target)
	pref := s.parent.udpReplyPref
	s.parent.mu.Unlock()

	reply := append([]byte(pref), payload...)
	select {
	case <-s.closed:
		return io.ErrClosedPipe
	case s.ch <- udpPacket{target: target, payload: reply}:
		return nil
	}
}

func (s *mockExitUDPSession) Receive(ctx context.Context) (exit.TargetAddr, []byte, error) {
	select {
	case <-ctx.Done():
		return exit.TargetAddr{}, nil, ctx.Err()
	case <-s.closed:
		return exit.TargetAddr{}, nil, io.EOF
	case pkt := <-s.ch:
		return pkt.target, pkt.payload, nil
	}
}

func (s *mockExitUDPSession) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

func TestFakeIPPoolLRUAndReserved(t *testing.T) {
	t.Parallel()
	prefix := netip.MustParsePrefix("198.18.0.0/29") // 8 IPs: .0 (net), .1 (dns), .2 (local), .3..6 (usable = 4), .7 (bcast)
	dnsIP := netip.MustParseAddr("198.18.0.1")
	localIP := netip.MustParseAddr("198.18.0.2")
	pool, err := newFakeIPPool(prefix, dnsIP, localIP, 3)
	if err != nil {
		t.Fatalf("newFakeIPPool: %v", err)
	}

	if pool.Contains(dnsIP) {
		t.Fatalf("Contains(%v) = true, want false", dnsIP)
	}
	if pool.Contains(localIP) {
		t.Fatalf("Contains(%v) = true, want false", localIP)
	}

	ipA, ok := pool.Allocate("a.example.com.")
	if !ok {
		t.Fatal("allocate a failed")
	}
	if ipA == netip.MustParseAddr("198.18.0.0") || ipA == dnsIP || ipA == localIP || ipA == netip.MustParseAddr("198.18.0.7") {
		t.Fatalf("allocated reserved IP %v", ipA)
	}
	ipA2, ok := pool.Allocate("A.EXAMPLE.COM")
	if !ok || ipA2 != ipA {
		t.Fatalf("expected stable IP %v, got %v (ok=%v)", ipA, ipA2, ok)
	}

	ipB, _ := pool.Allocate("b.example.com")
	ipC, _ := pool.Allocate("c.example.com")
	if ipB == ipA || ipC == ipA || ipC == ipB {
		t.Fatalf("duplicate IPs allocated: %v %v %v", ipA, ipB, ipC)
	}
	for _, ip := range []netip.Addr{ipB, ipC} {
		if ip == dnsIP || ip == localIP {
			t.Fatalf("allocated reserved IP %v", ip)
		}
	}

	// Touch A so B becomes the LRU entry.
	if dom, ok := pool.LookupIP(ipA); !ok || dom != "a.example.com" {
		t.Fatalf("LookupIP(%v) = (%q, %v)", ipA, dom, ok)
	}

	// Capacity is 3, so allocating D must evict B and reuse ipB.
	ipD, ok := pool.Allocate("d.example.com")
	if !ok || ipD != ipB {
		t.Fatalf("expected LRU reuse of %v, got %v (ok=%v)", ipB, ipD, ok)
	}
	if dom, ok := pool.LookupIP(ipD); !ok || dom != "d.example.com" {
		t.Fatalf("LookupIP(%v) = (%q, %v), want d.example.com", ipD, dom, ok)
	}
}

func TestFakeIPPoolReservesDefaultLocalAndDNS(t *testing.T) {
	t.Parallel()

	var cfg Config
	cfg.applyDefaults()
	if cfg.LocalAddr != DefaultLocalAddr {
		t.Fatalf("default LocalAddr = %v, want %v", cfg.LocalAddr, DefaultLocalAddr)
	}

	pool, err := newFakeIPPool(cfg.FakeIPPrefix, cfg.DNSAddr, cfg.LocalAddr, cfg.FakeIPPoolSize)
	if err != nil {
		t.Fatalf("newFakeIPPool: %v", err)
	}

	if pool.Contains(DefaultDNSAddr) {
		t.Fatalf("Contains(DefaultDNSAddr %v) = true, want false", DefaultDNSAddr)
	}
	if pool.Contains(DefaultLocalAddr) {
		t.Fatalf("Contains(DefaultLocalAddr %v) = true, want false", DefaultLocalAddr)
	}
	firstWant := netip.MustParseAddr("198.18.0.3")
	if !pool.Contains(firstWant) {
		t.Fatalf("Contains(%v) = false, want true", firstWant)
	}

	first, ok := pool.Allocate("first.example.com")
	if !ok || first != firstWant {
		t.Fatalf("first Allocate = (%v, %v), want (%v, true)", first, ok, firstWant)
	}
	for i := 0; i < 16; i++ {
		ip, ok := pool.Allocate(strings.Repeat("a", i+1) + ".example.com")
		if !ok {
			t.Fatalf("Allocate #%d failed", i)
		}
		if ip == DefaultDNSAddr || ip == DefaultLocalAddr {
			t.Fatalf("Allocate #%d returned reserved IP %v", i, ip)
		}
	}

	// A /30 prefix with both usable hosts (.1 and .2) reserved has no usable IPs.
	slash30 := netip.MustParsePrefix("198.18.0.0/30")
	if _, err := newFakeIPPool(slash30, DefaultDNSAddr, DefaultLocalAddr, 4); err == nil {
		t.Fatal("expected error for /30 prefix with both .1 and .2 reserved")
	}

	// If LocalAddr is outside the /30 prefix, .2 remains usable.
	pool30, err := newFakeIPPool(slash30, DefaultDNSAddr, netip.MustParseAddr("10.0.0.2"), 4)
	if err != nil {
		t.Fatalf("newFakeIPPool(/30 with external localAddr): %v", err)
	}
	if got, ok := pool30.Allocate("only.example.com"); !ok || got != netip.MustParseAddr("198.18.0.2") {
		t.Fatalf("Allocate on /30 = (%v, %v), want (198.18.0.2, true)", got, ok)
	}
}

func TestDNSExitNodeAndDirect(t *testing.T) {
	t.Parallel()
	realIP := [4]byte{93, 184, 216, 34}
	upstreamAddr, upstreamHits := startMockUpstreamDNS(t, realIP)

	var protectCalls atomic.Int32
	h := newTestHarness(t, Config{
		UpstreamDNS: upstreamAddr,
		Router:      exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:        &mockExitDialer{},
		ProtectFD: func(fd int) error {
			protectCalls.Add(1)
			return nil
		},
	})

	// 1. ActionExit TypeA -> Fake-IP
	msgExitA := h.queryDNSUDP(t, "example.com", dnsmessage.TypeA)
	if msgExitA.RCode != dnsmessage.RCodeSuccess || len(msgExitA.Answers) != 1 {
		t.Fatalf("exit A response: rcode=%v answers=%d", msgExitA.RCode, len(msgExitA.Answers))
	}
	ar, ok := msgExitA.Answers[0].Body.(*dnsmessage.AResource)
	if !ok {
		t.Fatalf("expected AResource, got %T", msgExitA.Answers[0].Body)
	}
	fakeIP := netip.AddrFrom4(ar.A)
	if !DefaultFakeIPPrefix.Contains(fakeIP) || fakeIP == DefaultDNSAddr || fakeIP == DefaultLocalAddr {
		t.Fatalf("unexpected Fake-IP %v", fakeIP)
	}

	// 2. ActionExit TypeAAAA -> NOERROR empty
	msgExitAAAA := h.queryDNSUDP(t, "example.com", dnsmessage.TypeAAAA)
	if msgExitAAAA.RCode != dnsmessage.RCodeSuccess || len(msgExitAAAA.Answers) != 0 {
		t.Fatalf("exit AAAA response: rcode=%v answers=%d, want NOERROR empty", msgExitAAAA.RCode, len(msgExitAAAA.Answers))
	}

	// 3. ActionNode TypeA -> Fake-IP
	msgNode := h.queryDNSUDP(t, "laptop.tunn", dnsmessage.TypeA)
	if msgNode.RCode != dnsmessage.RCodeSuccess || len(msgNode.Answers) != 1 {
		t.Fatalf("node A response: rcode=%v answers=%d", msgNode.RCode, len(msgNode.Answers))
	}
	nodeIP := netip.AddrFrom4(msgNode.Answers[0].Body.(*dnsmessage.AResource).A)
	if !DefaultFakeIPPrefix.Contains(nodeIP) || nodeIP == fakeIP {
		t.Fatalf("unexpected node Fake-IP %v", nodeIP)
	}

	// 4. ActionDirect (stun.cloudflare.com) -> forwarded to mock upstream DNS with ProtectFD
	msgDirect := h.queryDNSUDP(t, "stun.cloudflare.com", dnsmessage.TypeA)
	if msgDirect.RCode != dnsmessage.RCodeSuccess || len(msgDirect.Answers) != 1 {
		t.Fatalf("direct A response: rcode=%v answers=%d", msgDirect.RCode, len(msgDirect.Answers))
	}
	gotReal := msgDirect.Answers[0].Body.(*dnsmessage.AResource).A
	if gotReal != realIP {
		t.Fatalf("direct IP = %v, want %v", gotReal, realIP)
	}
	if upstreamHits.Load() < 1 {
		t.Fatalf("expected mock upstream DNS to be queried")
	}
	if protectCalls.Load() < 1 {
		t.Fatalf("expected ProtectFD to be invoked for ActionDirect DNS")
	}
	if dom, ok := h.engine.realIPs.Lookup(netip.AddrFrom4(realIP)); !ok || dom != "stun.cloudflare.com" {
		t.Fatalf("realIPs.Lookup = (%q, %v), want (stun.cloudflare.com, true)", dom, ok)
	}

	// 5. TCP/53 query for ActionExit -> Fake-IP
	msgTCP := h.queryDNSTCP(t, "tcp-exit.example.com", dnsmessage.TypeA)
	if msgTCP.RCode != dnsmessage.RCodeSuccess || len(msgTCP.Answers) != 1 {
		t.Fatalf("TCP DNS response: rcode=%v answers=%d", msgTCP.RCode, len(msgTCP.Answers))
	}
}

func TestTCPRoutingExitNodeAndDirect(t *testing.T) {
	t.Parallel()

	// Local direct TCP echo server.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen direct echo: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	directPort := uint16(ln.Addr().(*net.TCPAddr).Port)

	exitMock := &mockExitDialer{}
	var (
		nodeMu    sync.Mutex
		gotNode   string
		gotPort   uint16
		protCalls atomic.Int32
	)

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:   exitMock,
		DialNode: func(_ context.Context, node string, port uint16) (net.Conn, error) {
			nodeMu.Lock()
			gotNode = node
			gotPort = port
			nodeMu.Unlock()
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				_, _ = io.Copy(c2, c2)
			}()
			return c1, nil
		},
		ProtectFD: func(fd int) error {
			protCalls.Add(1)
			return nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. ActionExit via Fake-IP -> DialTCP receives domain, not Fake-IP
	exitDNS := h.queryDNSUDP(t, "api.example.com", dnsmessage.TypeA)
	exitFakeIP := netip.AddrFrom4(exitDNS.Answers[0].Body.(*dnsmessage.AResource).A)

	connExit, err := h.dialTCP(ctx, exitFakeIP, 443)
	if err != nil {
		t.Fatalf("dialTCP exit: %v", err)
	}
	_ = connExit.SetDeadline(time.Now().Add(5 * time.Second))
	wantExit := []byte("hello-exit-tcp")
	if _, err := connExit.Write(wantExit); err != nil {
		t.Fatalf("write exit TCP: %v", err)
	}
	gotBuf := make([]byte, len(wantExit))
	if _, err := io.ReadFull(connExit, gotBuf); err != nil {
		t.Fatalf("read exit TCP: %v", err)
	}
	_ = connExit.Close()
	if !bytes.Equal(gotBuf, wantExit) {
		t.Fatalf("exit TCP echo = %q, want %q", gotBuf, wantExit)
	}
	exitMock.mu.Lock()
	if len(exitMock.tcpTargets) != 1 || exitMock.tcpTargets[0] != "api.example.com" {
		exitMock.mu.Unlock()
		t.Fatalf("exit DialTCP targets = %v, want [api.example.com]", exitMock.tcpTargets)
	}
	exitMock.mu.Unlock()

	// 2. ActionNode via Fake-IP -> DialNode receives "laptop" and port 2222
	nodeDNS := h.queryDNSUDP(t, "laptop.tunn", dnsmessage.TypeA)
	nodeFakeIP := netip.AddrFrom4(nodeDNS.Answers[0].Body.(*dnsmessage.AResource).A)

	connNode, err := h.dialTCP(ctx, nodeFakeIP, 2222)
	if err != nil {
		t.Fatalf("dialTCP node: %v", err)
	}
	_ = connNode.SetDeadline(time.Now().Add(5 * time.Second))
	wantNode := []byte("hello-node-tcp")
	if _, err := connNode.Write(wantNode); err != nil {
		t.Fatalf("write node TCP: %v", err)
	}
	gotBuf = make([]byte, len(wantNode))
	if _, err := io.ReadFull(connNode, gotBuf); err != nil {
		t.Fatalf("read node TCP: %v", err)
	}
	_ = connNode.Close()
	if !bytes.Equal(gotBuf, wantNode) {
		t.Fatalf("node TCP echo = %q, want %q", gotBuf, wantNode)
	}
	nodeMu.Lock()
	if gotNode != "laptop" || gotPort != 2222 {
		nodeMu.Unlock()
		t.Fatalf("DialNode got (%q, %d), want (laptop, 2222)", gotNode, gotPort)
	}
	nodeMu.Unlock()

	// 3. ActionDirect via bare loopback IP -> invokes ProtectFD
	connDirect, err := h.dialTCP(ctx, netip.MustParseAddr("127.0.0.1"), directPort)
	if err != nil {
		t.Fatalf("dialTCP direct: %v", err)
	}
	_ = connDirect.SetDeadline(time.Now().Add(5 * time.Second))
	wantDirect := []byte("hello-direct-tcp")
	if _, err := connDirect.Write(wantDirect); err != nil {
		t.Fatalf("write direct TCP: %v", err)
	}
	gotBuf = make([]byte, len(wantDirect))
	if _, err := io.ReadFull(connDirect, gotBuf); err != nil {
		t.Fatalf("read direct TCP: %v", err)
	}
	_ = connDirect.Close()
	if !bytes.Equal(gotBuf, wantDirect) {
		t.Fatalf("direct TCP echo = %q, want %q", gotBuf, wantDirect)
	}
	if protCalls.Load() < 1 {
		t.Fatalf("expected ProtectFD to be invoked for ActionDirect TCP")
	}
}

func TestUDPRoutingExitAndDirect(t *testing.T) {
	t.Parallel()

	// Local direct UDP echo server.
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen direct UDP echo: %v", err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo(buf[:n], addr)
		}
	}()
	directPort := uint16(pc.LocalAddr().(*net.UDPAddr).Port)

	exitMock := &mockExitDialer{udpReplyPref: "exit:"}
	var protCalls atomic.Int32

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           exitMock,
		UDPIdleTimeout: 2 * time.Second,
		ProtectFD: func(fd int) error {
			protCalls.Add(1)
			return nil
		},
	})

	// 1. ActionExit via Fake-IP
	dnsMsg := h.queryDNSUDP(t, "quic.example.com", dnsmessage.TypeA)
	fakeIP := netip.AddrFrom4(dnsMsg.Answers[0].Body.(*dnsmessage.AResource).A)

	uExit, err := h.dialUDP(fakeIP, 443)
	if err != nil {
		t.Fatalf("dialUDP exit: %v", err)
	}
	defer uExit.Close()
	_ = uExit.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := uExit.Write([]byte("ping-exit")); err != nil {
		t.Fatalf("write exit UDP: %v", err)
	}
	buf := make([]byte, 1024)
	n, err := uExit.Read(buf)
	if err != nil {
		t.Fatalf("read exit UDP: %v", err)
	}
	if string(buf[:n]) != "exit:ping-exit" {
		t.Fatalf("exit UDP reply = %q, want %q", buf[:n], "exit:ping-exit")
	}
	exitMock.mu.Lock()
	if len(exitMock.udpTargets) != 1 || exitMock.udpTargets[0].Domain != "quic.example.com" || exitMock.udpTargets[0].Port != 443 {
		exitMock.mu.Unlock()
		t.Fatalf("exit UDP targets = %+v", exitMock.udpTargets)
	}
	exitMock.mu.Unlock()

	// 2. ActionDirect via bare loopback IP -> invokes ProtectFD
	uDirect, err := h.dialUDP(netip.MustParseAddr("127.0.0.1"), directPort)
	if err != nil {
		t.Fatalf("dialUDP direct: %v", err)
	}
	defer uDirect.Close()
	_ = uDirect.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := uDirect.Write([]byte("ping-direct")); err != nil {
		t.Fatalf("write direct UDP: %v", err)
	}
	n, err = uDirect.Read(buf)
	if err != nil {
		t.Fatalf("read direct UDP: %v", err)
	}
	if string(buf[:n]) != "ping-direct" {
		t.Fatalf("direct UDP reply = %q, want %q", buf[:n], "ping-direct")
	}
	if protCalls.Load() < 1 {
		t.Fatalf("expected ProtectFD to be invoked for ActionDirect UDP")
	}
}

func TestPolicyHotSwap(t *testing.T) {
	t.Parallel()
	realIP := [4]byte{198, 51, 100, 42}
	upstreamAddr, _ := startMockUpstreamDNS(t, realIP)

	h := newTestHarness(t, Config{
		UpstreamDNS: upstreamAddr,
		Router:      exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:        &mockExitDialer{},
	})

	// Under ModeAll, hot.example.com -> ActionExit -> Fake-IP.
	m1 := h.queryDNSUDP(t, "hot.example.com", dnsmessage.TypeA)
	ip1 := netip.AddrFrom4(m1.Answers[0].Body.(*dnsmessage.AResource).A)
	if !DefaultFakeIPPrefix.Contains(ip1) {
		t.Fatalf("ModeAll expected Fake-IP, got %v", ip1)
	}

	// Hot-swap to ModeOnly with code 86 (hot.example.com is not in region 86 -> ActionDirect).
	newPol := exitroute.Policy{Mode: exitroute.ModeOnly, Code: 86}
	h.engine.SetRoutePolicy(newPol)
	if got := h.engine.Policy(); got != newPol {
		t.Fatalf("Policy() = %+v, want %+v", got, newPol)
	}

	m2 := h.queryDNSUDP(t, "hot.example.com", dnsmessage.TypeA)
	ip2 := m2.Answers[0].Body.(*dnsmessage.AResource).A
	if ip2 != realIP {
		t.Fatalf("after hot-swap expected real IP %v, got %v", realIP, ip2)
	}
}

func TestStaleFakeIPRejectedAfterPolicyHotSwap(t *testing.T) {
	t.Parallel()

	var protCalls atomic.Int32
	exitMock := &mockExitDialer{}

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:   exitMock,
		ProtectFD: func(fd int) error {
			protCalls.Add(1)
			return nil
		},
	})

	// Resolve stale.example.com under ModeAll (ActionExit) -> Fake-IP.
	m := h.queryDNSUDP(t, "stale.example.com", dnsmessage.TypeA)
	staleFakeIP := netip.AddrFrom4(m.Answers[0].Body.(*dnsmessage.AResource).A)
	if !DefaultFakeIPPrefix.Contains(staleFakeIP) {
		t.Fatalf("expected Fake-IP, got %v", staleFakeIP)
	}

	// Hot-swap policy so stale.example.com is now ActionDirect.
	h.engine.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeOnly, Code: 86})

	// TCP connect to the stale Fake-IP must fail fast (RST) without dialing direct or calling ProtectFD.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	c, err := h.dialTCP(ctx, staleFakeIP, 443)
	elapsed := time.Since(start)
	if err == nil {
		_ = c.Close()
		t.Fatal("expected TCP dial to stale Fake-IP to fail")
	}
	if elapsed > time.Second {
		t.Fatalf("stale Fake-IP TCP dial took %v, expected fast RST rejection", elapsed)
	}
	if got := protCalls.Load(); got != 0 {
		t.Fatalf("ProtectFD called %d times for stale Fake-IP TCP, want 0", got)
	}

	// UDP send to the stale Fake-IP must be dropped cleanly without opening a direct socket or calling ProtectFD.
	uc, err := h.dialUDP(staleFakeIP, 443)
	if err != nil {
		t.Fatalf("dialUDP stale Fake-IP: %v", err)
	}
	defer uc.Close()
	if _, err := uc.Write([]byte("stale-udp")); err != nil {
		t.Fatalf("write stale UDP: %v", err)
	}
	// Negative assertion: give the TUN/gVisor UDP pipeline a brief window to
	// confirm the stale Fake-IP datagram is dropped without triggering ProtectFD.
	time.Sleep(50 * time.Millisecond)
	if got := protCalls.Load(); got != 0 {
		t.Fatalf("ProtectFD called %d times for stale Fake-IP UDP, want 0", got)
	}
	if st := h.engine.Stats(); st.TotalUDP != 0 {
		t.Fatalf("TotalUDP = %d after stale Fake-IP UDP, want 0", st.TotalUDP)
	}
}

func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-deadline.C:
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		}
	}
}

func TestCloseIdempotentAndCleanUnderRace(t *testing.T) {
	t.Parallel()

	exitMock := &mockExitDialer{
		tcpHandler: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			c1, c2 := net.Pipe()
			go func() {
				<-ctx.Done()
				_ = c2.Close()
			}()
			return c1, nil
		},
	}

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           exitMock,
		UDPIdleTimeout: 5 * time.Second,
	})

	// Open active TCP and UDP flows before closing Engine.
	dnsMsg := h.queryDNSUDP(t, "hang.example.com", dnsmessage.TypeA)
	fakeIP := netip.AddrFrom4(dnsMsg.Answers[0].Body.(*dnsmessage.AResource).A)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tc, err := h.dialTCP(ctx, fakeIP, 80)
	if err != nil {
		t.Fatalf("dialTCP: %v", err)
	}
	defer tc.Close()

	uc, err := h.dialUDP(fakeIP, 5353)
	if err != nil {
		t.Fatalf("dialUDP: %v", err)
	}
	defer uc.Close()
	_, _ = uc.Write([]byte("keepalive"))

	// Wait until ActiveTCP and ActiveUDP goroutines are running.
	eventually(t, 2*time.Second, "active TCP and UDP flows", func() bool {
		st := h.engine.Stats()
		return st.ActiveTCP >= 1 && st.ActiveUDP >= 1
	})

	// Close Engine twice concurrently to verify idempotency and race-free shutdown.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.engine.Close(); err != nil {
				t.Errorf("Engine.Close: %v", err)
			}
		}()
	}
	wg.Wait()

	st := h.engine.Stats()
	if st.ActiveTCP != 0 || st.ActiveUDP != 0 {
		t.Fatalf("after Close expected 0 active flows, got TCP=%d UDP=%d", st.ActiveTCP, st.ActiveUDP)
	}
}

func TestProtectControlAndInterfaceBinder(t *testing.T) {
	t.Parallel()
	if ProtectControl(nil) != nil {
		t.Fatal("ProtectControl(nil) should return nil")
	}

	var b InterfaceBinder
	if b.InterfaceIndex() != 0 {
		t.Fatalf("initial InterfaceIndex = %d, want 0", b.InterfaceIndex())
	}
	if err := b.ProtectFD(0); err != nil {
		t.Fatalf("ProtectFD with index 0: %v", err)
	}
	b.SetInterfaceIndex(42)
	if b.InterfaceIndex() != 42 {
		t.Fatalf("InterfaceIndex = %d, want 42", b.InterfaceIndex())
	}
}

func TestOpenTUNFromFDInvalid(t *testing.T) {
	t.Parallel()
	if _, err := OpenTUNFromFD(0, 1360); err == nil {
		t.Fatal("expected error for fd=0")
	}
	if _, err := Start(Config{}); err == nil {
		t.Fatal("expected error for empty Config")
	}
}

func TestEffectiveUpstreamDNSByPolicy(t *testing.T) {
	t.Parallel()
	router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
	h := &dnsHandler{router: router}

	if got := h.effectiveUpstreamDNSServers(); len(got) == 0 || got[0] != DefaultUpstreamDNS {
		t.Fatalf("ModeAll upstream DNS = %v, want primary %q", got, DefaultUpstreamDNS)
	}

	router.SetPolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
	if got := h.effectiveUpstreamDNSServers(); len(got) == 0 || got[0] != DefaultCNUpstreamDNS {
		t.Fatalf("bypass:86 upstream DNS = %v, want primary %q", got, DefaultCNUpstreamDNS)
	}

	router.SetPolicy(exitroute.Policy{Mode: exitroute.ModeOnly, Code: 86})
	if got := h.effectiveUpstreamDNSServers(); len(got) == 0 || got[0] != DefaultUpstreamDNS {
		t.Fatalf("only:86 upstream DNS = %v, want primary %q", got, DefaultUpstreamDNS)
	}

	router.SetPolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 44})
	if got := h.effectiveUpstreamDNSServers(); len(got) == 0 || got[0] != DefaultUpstreamDNS {
		t.Fatalf("bypass:44 upstream DNS = %v, want primary %q", got, DefaultUpstreamDNS)
	}

	explicit := &dnsHandler{router: router, upstreamDNS: "9.9.9.9:53"}
	router.SetPolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
	if got := explicit.effectiveUpstreamDNSServers(); len(got) == 0 || got[0] != "9.9.9.9:53" {
		t.Fatalf("explicit upstream DNS = %v, want primary 9.9.9.9:53", got)
	}
}

type fakeRemoteIPExit struct {
	remoteIP netip.Addr
}

func (f *fakeRemoteIPExit) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, io.EOF
}

func (f *fakeRemoteIPExit) OpenUDP(context.Context) (exit.ExitUDPSession, error) {
	return nil, io.EOF
}

func (f *fakeRemoteIPExit) RemoteIP() netip.Addr { return f.remoteIP }

func TestIsBypassIPDirectHostsAndExitRemoteIP(t *testing.T) {
	t.Parallel()
	exitIP := netip.MustParseAddr("38.55.96.70")
	relayIP := netip.MustParseAddr("198.51.100.10")
	otherIP := netip.MustParseAddr("1.1.1.1")

	engDev, _ := newPipeTUNPair(DefaultMTU)
	eng, err := Start(Config{
		Device:      engDev,
		Router:      exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:        &fakeRemoteIPExit{remoteIP: exitIP},
		DirectHosts: []string{relayIP.String() + ":22"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Close()

	if !eng.isBypassIP(relayIP) {
		t.Fatalf("expected DirectHosts IP %s to be bypassed", relayIP)
	}
	if !eng.isBypassIP(exitIP) {
		t.Fatalf("expected active exit RemoteIP %s to be bypassed", exitIP)
	}
	if eng.isBypassIP(otherIP) {
		t.Fatalf("did not expect unrelated IP %s to be bypassed", otherIP)
	}
}

type remoteIPMockExit struct {
	*mockExitDialer
	remoteIP netip.Addr
}

func (r *remoteIPMockExit) RemoteIP() netip.Addr { return r.remoteIP }

func TestBypassIPPeerRelayExitRoutesDirectTCPAndUDP(t *testing.T) {
	t.Parallel()
	relayIP := netip.MustParseAddr("38.55.96.70")
	otherIP := netip.MustParseAddr("198.51.100.99")

	t.Run("exit_remote_ip_routes_direct_tcp_and_udp", func(t *testing.T) {
		t.Parallel()
		exitMock := &mockExitDialer{udpReplyPref: "exit:"}
		var directProtCalls atomic.Int32
		protCh := make(chan struct{}, 8)

		h := newTestHarness(t, Config{
			Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:           &remoteIPMockExit{mockExitDialer: exitMock, remoteIP: relayIP},
			UDPIdleTimeout: time.Second,
			ProtectFD: func(fd int) error {
				directProtCalls.Add(1)
				select {
				case protCh <- struct{}{}:
				default:
				}
				return errors.New("direct-attempted-in-test")
			},
		})

		if !h.engine.IsBypassIP(relayIP) {
			t.Fatalf("expected peer-relay exit IP %s to be bypassed", relayIP)
		}

		// TCP to relayIP must take ActionDirect (invoking ProtectFD), not ActionExit.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if conn, err := h.dialTCP(ctx, relayIP, 41641); err == nil {
			_ = conn.Close()
		}
		select {
		case <-protCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for direct TCP ProtectFD call for relay IP")
		}

		// UDP to relayIP must also take ActionDirect (invoking ProtectFD), not ActionExit.
		uConn, err := h.dialUDP(relayIP, 41641)
		if err != nil {
			t.Fatalf("dialUDP relayIP: %v", err)
		}
		defer uConn.Close()
		if _, err := uConn.Write([]byte("geneve-probe")); err != nil {
			t.Fatalf("write UDP relayIP: %v", err)
		}
		select {
		case <-protCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for direct UDP ProtectFD call for relay IP")
		}

		exitMock.mu.Lock()
		tcpTargets := append([]string(nil), exitMock.tcpTargets...)
		udpTargets := append([]exit.TargetAddr(nil), exitMock.udpTargets...)
		exitMock.mu.Unlock()
		if len(tcpTargets) != 0 {
			t.Fatalf("relay IP TCP entered exit tunnel: targets=%v", tcpTargets)
		}
		if len(udpTargets) != 0 {
			t.Fatalf("relay IP UDP entered exit tunnel: targets=%+v", udpTargets)
		}
		if directProtCalls.Load() < 2 {
			t.Fatalf("direct ProtectFD calls = %d, want >= 2 (TCP + UDP)", directProtCalls.Load())
		}
	})

	t.Run("add_bypass_ip_routes_direct_while_other_ip_uses_exit", func(t *testing.T) {
		t.Parallel()
		exitMock := &mockExitDialer{udpReplyPref: "exit:"}
		protCh := make(chan struct{}, 8)

		h := newTestHarness(t, Config{
			Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:           exitMock,
			UDPIdleTimeout: time.Second,
			ProtectFD: func(fd int) error {
				select {
				case protCh <- struct{}{}:
				default:
				}
				return errors.New("direct-attempted-in-test")
			},
		})

		if h.engine.IsBypassIP(relayIP) {
			t.Fatalf("did not expect %s to be bypassed before AddBypassIP", relayIP)
		}
		h.engine.AddBypassIP(relayIP)
		if !h.engine.IsBypassIP(relayIP) {
			t.Fatalf("expected %s to be bypassed after AddBypassIP", relayIP)
		}

		// TCP + UDP to relayIP go direct.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if conn, err := h.dialTCP(ctx, relayIP, 41641); err == nil {
			_ = conn.Close()
		}
		select {
		case <-protCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for direct TCP ProtectFD call after AddBypassIP")
		}
		uRelay, err := h.dialUDP(relayIP, 41641)
		if err != nil {
			t.Fatalf("dialUDP relayIP: %v", err)
		}
		defer uRelay.Close()
		if _, err := uRelay.Write([]byte("geneve-probe")); err != nil {
			t.Fatalf("write UDP relayIP: %v", err)
		}
		select {
		case <-protCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for direct UDP ProtectFD call after AddBypassIP")
		}

		// Unrelated public IP still routes through ActionExit under ModeAll.
		connOther, err := h.dialTCP(ctx, otherIP, 443)
		if err != nil {
			t.Fatalf("dialTCP otherIP: %v", err)
		}
		_ = connOther.Close()

		exitMock.mu.Lock()
		tcpTargets := append([]string(nil), exitMock.tcpTargets...)
		udpTargets := append([]exit.TargetAddr(nil), exitMock.udpTargets...)
		exitMock.mu.Unlock()
		if len(tcpTargets) != 1 || tcpTargets[0] != otherIP.String() {
			t.Fatalf("exit TCP targets = %v, want [%s]", tcpTargets, otherIP)
		}
		if len(udpTargets) != 0 {
			t.Fatalf("relay IP UDP entered exit tunnel: targets=%+v", udpTargets)
		}
	})
}

type enobufsStubTUN struct {
	*pipeTUN
	mu      sync.Mutex
	results []struct {
		n   int
		err error
	}
	calls int
}

func (s *enobufsStubTUN) Write(bufs [][]byte, offset int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.calls
	s.calls++
	if idx < len(s.results) {
		return s.results[idx].n, s.results[idx].err
	}
	return len(bufs), nil
}

func TestWriteWithENOBUFSRetry(t *testing.T) {
	t.Parallel()
	base, _ := newPipeTUNPair(DefaultMTU)
	defer base.Close()

	// 1. Partial write + transient ENOBUFS succeeds on retry.
	stub := &enobufsStubTUN{
		pipeTUN: base,
		results: []struct {
			n   int
			err error
		}{
			{n: 1, err: syscall.ENOBUFS},
			{n: 1, err: nil},
		},
	}
	ep := newTUNLinkEndpoint(stub, DefaultMTU, nil, nil)
	bufs := [][]byte{make([]byte, tunPacketOffset+20), make([]byte, tunPacketOffset+20)}
	n, err := ep.writeWithENOBUFSRetry(bufs)
	if err != nil || n != 2 {
		t.Fatalf("partial ENOBUFS retry = (%d, %v), want (2, nil)", n, err)
	}

	// 2. Persistent ENOBUFS drops silently (returns nil, not ErrClosedForSend).
	stubDrop := &enobufsStubTUN{
		pipeTUN: base,
		results: []struct {
			n   int
			err error
		}{
			{0, syscall.ENOBUFS},
			{0, syscall.ENOBUFS},
			{0, syscall.ENOBUFS},
			{0, syscall.ENOBUFS},
			{0, syscall.ENOBUFS},
		},
	}
	epDrop := newTUNLinkEndpoint(stubDrop, DefaultMTU, nil, nil)
	n, err = epDrop.writeWithENOBUFSRetry(bufs[:1])
	if err != nil || n != 0 {
		t.Fatalf("persistent ENOBUFS = (%d, %v), want (0, nil)", n, err)
	}

	// 3. Fatal error propagates immediately without retry.
	stubFatal := &enobufsStubTUN{
		pipeTUN: base,
		results: []struct {
			n   int
			err error
		}{
			{0, os.ErrClosed},
		},
	}
	epFatal := newTUNLinkEndpoint(stubFatal, DefaultMTU, nil, nil)
	if _, err := epFatal.writeWithENOBUFSRetry(bufs[:1]); err != os.ErrClosed {
		t.Fatalf("fatal write err = %v, want os.ErrClosed", err)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMaxInFlightUDPEnforcement(t *testing.T) {
	t.Parallel()

	exitMock := &mockExitDialer{udpReplyPref: "ok:"}
	var logBuf syncBuffer

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           exitMock,
		MaxInFlightUDP: 2,
		UDPIdleTimeout: 250 * time.Millisecond,
		Log:            &logBuf,
	})

	dnsMsg := h.queryDNSUDP(t, "cap.example.com", dnsmessage.TypeA)
	fakeIP := netip.AddrFrom4(dnsMsg.Answers[0].Body.(*dnsmessage.AResource).A)

	// Open 2 concurrent UDP sessions (filling MaxInFlightUDP=2).
	u1, err := h.dialUDP(fakeIP, 443)
	if err != nil {
		t.Fatalf("dialUDP u1: %v", err)
	}
	defer u1.Close()
	u2, err := h.dialUDP(fakeIP, 444)
	if err != nil {
		t.Fatalf("dialUDP u2: %v", err)
	}
	defer u2.Close()

	buf := make([]byte, 256)
	for i, u := range []*gonet.UDPConn{u1, u2} {
		_ = u.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := u.Write([]byte("ping")); err != nil {
			t.Fatalf("u%d write: %v", i+1, err)
		}
		n, err := u.Read(buf)
		if err != nil || string(buf[:n]) != "ok:ping" {
			t.Fatalf("u%d read = (%q, %v), want (ok:ping, nil)", i+1, buf[:n], err)
		}
	}

	if st := h.engine.Stats(); st.ActiveUDP != 2 || st.TotalUDP != 2 {
		t.Fatalf("Stats = %+v, want ActiveUDP=2 TotalUDP=2", st)
	}

	// 3rd concurrent UDP session must be dropped cleanly without exceeding the cap.
	// Send multiple packets to also verify semaphore-exhaustion logs are rate-limited.
	u3, err := h.dialUDP(fakeIP, 445)
	if err != nil {
		t.Fatalf("dialUDP u3: %v", err)
	}
	defer u3.Close()
	_ = u3.SetDeadline(time.Now().Add(100 * time.Millisecond))
	for i := 0; i < 5; i++ {
		if _, err := u3.Write([]byte("over-cap")); err != nil {
			t.Fatalf("u3 write #%d: %v", i, err)
		}
	}
	if n, err := u3.Read(buf); err == nil {
		t.Fatalf("u3 unexpectedly received %q while at MaxInFlightUDP=2", buf[:n])
	}
	if st := h.engine.Stats(); st.ActiveUDP != 2 || st.TotalUDP != 2 {
		t.Fatalf("Stats after excess UDP = %+v, want ActiveUDP=2 TotalUDP=2", st)
	}
	if got := strings.Count(logBuf.String(), "udp session limit (2) reached"); got != 1 {
		t.Fatalf("UDP limit log count = %d, want 1 (rate-limited); log:\n%s", got, logBuf.String())
	}

	// Virtual DNS UDP/53 remains exempt from udpSem while at capacity.
	dnsMsg2 := h.queryDNSUDP(t, "still-works.example.com", dnsmessage.TypeA)
	if dnsMsg2.RCode != dnsmessage.RCodeSuccess || len(dnsMsg2.Answers) != 1 {
		t.Fatalf("DNS query while UDP cap full failed: rcode=%v answers=%d", dnsMsg2.RCode, len(dnsMsg2.Answers))
	}

	// Wait for u1 and u2 to expire on UDPIdleTimeout so slots are released.
	eventually(t, 2*time.Second, "ActiveUDP == 0 after idle timeout", func() bool {
		return h.engine.Stats().ActiveUDP == 0
	})

	// After slots are released, a new UDP session succeeds.
	u4, err := h.dialUDP(fakeIP, 446)
	if err != nil {
		t.Fatalf("dialUDP u4: %v", err)
	}
	defer u4.Close()
	_ = u4.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := u4.Write([]byte("after-release")); err != nil {
		t.Fatalf("u4 write: %v", err)
	}
	n, err := u4.Read(buf)
	if err != nil || string(buf[:n]) != "ok:after-release" {
		t.Fatalf("u4 read = (%q, %v), want (ok:after-release, nil)", buf[:n], err)
	}
}

func TestConfigLogLifecycleAndErrors(t *testing.T) {
	t.Parallel()

	var logBuf syncBuffer
	exitMock := &mockExitDialer{
		tcpHandler: func(context.Context, string, uint16) (net.Conn, error) {
			return nil, errors.New("mock exit dial failure")
		},
	}

	h := newTestHarness(t, Config{
		Router:      exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:        exitMock,
		UpstreamDNS: "invalid-upstream-without-port",
		Log:         &logBuf,
	})

	if !strings.Contains(logBuf.String(), "tun: started ") {
		t.Fatalf("expected start log line, got:\n%s", logBuf.String())
	}

	// Trigger exit TCP dial error via Fake-IP.
	dnsMsg := h.queryDNSUDP(t, "fail-tcp.example.com", dnsmessage.TypeA)
	fakeIP := netip.AddrFrom4(dnsMsg.Answers[0].Body.(*dnsmessage.AResource).A)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c, err := h.dialTCP(ctx, fakeIP, 443); err == nil {
		_ = c.Close()
		t.Fatal("expected dialTCP to fail")
	}

	// Trigger upstream DNS error via ActionDirect domain (stun.cloudflare.com).
	directDNS := h.queryDNSUDP(t, "stun.cloudflare.com", dnsmessage.TypeA)
	if directDNS.RCode != dnsmessage.RCodeServerFailure {
		t.Fatalf("expected SERVFAIL for broken upstream DNS, got %v", directDNS.RCode)
	}

	// Close engine and verify lifecycle + error log lines.
	if err := h.engine.Close(); err != nil {
		t.Fatalf("engine.Close: %v", err)
	}

	logs := logBuf.String()
	for _, want := range []string{
		"tun: started ",
		"mock exit dial failure",
		"dns upstream invalid-upstream-without-port query stun.cloudflare.com failed",
		"tun: stopped",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("log output missing %q; full log:\n%s", want, logs)
		}
	}
}

func TestStartFailureDoesNotCloseCallerDevice(t *testing.T) {
	t.Parallel()

	isClosed := func(d *pipeTUN) bool {
		select {
		case <-d.closed:
			return true
		default:
			return false
		}
	}

	// 1. Failure during fakeIPPool setup must leave caller-provided Device open.
	dev1, peer1 := newPipeTUNPair(DefaultMTU)
	defer dev1.Close()
	defer peer1.Close()
	if _, err := Start(Config{
		Device:       dev1,
		FakeIPPrefix: netip.MustParsePrefix("198.18.0.0/32"), // too small -> error
	}); err == nil {
		t.Fatal("expected Start to fail on /32 FakeIPPrefix")
	}
	if isClosed(dev1) {
		t.Fatal("Start closed caller-provided Device on fakeIPPool failure")
	}

	// 2. Failure during buildStack must also leave caller-provided Device open.
	dev2, peer2 := newPipeTUNPair(DefaultMTU)
	defer dev2.Close()
	defer peer2.Close()
	var logBuf syncBuffer
	if _, err := Start(Config{
		Device:               dev2,
		TCPReceiveBufferSize: 1, // below gVisor 4 KiB minimum -> buildStack error
		Log:                  &logBuf,
	}); err == nil {
		t.Fatal("expected Start to fail on invalid TCPReceiveBufferSize")
	}
	if isClosed(dev2) {
		t.Fatal("Start closed caller-provided Device on buildStack failure")
	}
	if !strings.Contains(logBuf.String(), "tun: start failed:") {
		t.Fatalf("expected start failure log line, got:\n%s", logBuf.String())
	}
}

func TestUpstreamDNSDefaultPreservesDynamicPolicy(t *testing.T) {
	t.Parallel()

	dev, peer := newPipeTUNPair(DefaultMTU)
	defer peer.Close()

	router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
	eng, err := Start(Config{
		Device: dev,
		Router: router,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Close()

	if eng.cfg.UpstreamDNS != "" {
		t.Fatalf("cfg.UpstreamDNS = %q, want empty when unset", eng.cfg.UpstreamDNS)
	}
	if got := eng.dns.effectiveUpstreamDNSServers(); len(got) == 0 || got[0] != DefaultCNUpstreamDNS {
		t.Fatalf("effectiveUpstreamDNSServers(bypass:86) = %v, want primary %q", got, DefaultCNUpstreamDNS)
	}
}

type selectableMockExit struct {
	*mockExitDialer
	selMu      sync.RWMutex
	selected   exit.ExitNode
	openUDPFn  func(context.Context) (exit.ExitUDPSession, error)
	openUDPHit atomic.Int32
}

func (s *selectableMockExit) SelectedNode() exit.ExitNode {
	s.selMu.RLock()
	defer s.selMu.RUnlock()
	return s.selected
}

func (s *selectableMockExit) SetSelected(n exit.ExitNode) {
	s.selMu.Lock()
	s.selected = n
	s.selMu.Unlock()
}

func (s *selectableMockExit) OpenUDP(ctx context.Context) (exit.ExitUDPSession, error) {
	s.openUDPHit.Add(1)
	if s.openUDPFn != nil {
		return s.openUDPFn(ctx)
	}
	return s.mockExitDialer.OpenUDP(ctx)
}

func startLocalTCPEcho(t *testing.T, prefix string) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen TCP echo: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						_, _ = c.Write(append([]byte(prefix), buf[:n]...))
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	return uint16(ln.Addr().(*net.TCPAddr).Port)
}

func startLocalUDPEcho(t *testing.T, prefix string) uint16 {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen UDP echo: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo(append([]byte(prefix), buf[:n]...), addr)
		}
	}()
	return uint16(pc.LocalAddr().(*net.UDPAddr).Port)
}

func TestNoExitRoutesActionExitDirectAndKeepsActionNode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		makeExit func() (ExitDialer, *selectableMockExit)
	}{
		{
			name: "exit_nil",
			makeExit: func() (ExitDialer, *selectableMockExit) {
				return nil, nil
			},
		},
		{
			name: "exit_unselected",
			makeExit: func() (ExitDialer, *selectableMockExit) {
				m := &selectableMockExit{mockExitDialer: &mockExitDialer{udpReplyPref: "exit:"}}
				return m, m
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			directTCPPort := startLocalTCPEcho(t, "direct-tcp:")
			directUDPPort := startLocalUDPEcho(t, "direct-udp:")
			publicIP := [4]byte{93, 184, 216, 34}
			loopbackIP := netip.MustParseAddr("127.0.0.1")
			upstreamAddr, upstreamHits := startMockUpstreamDNS(t, publicIP)

			exitDialer, selExit := tc.makeExit()
			var (
				protCalls atomic.Int32
				nodeMu    sync.Mutex
				gotNode   string
				gotPort   uint16
			)

			h := newTestHarness(t, Config{
				UpstreamDNS:    upstreamAddr,
				Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
				Exit:           exitDialer,
				UDPIdleTimeout: 2 * time.Second,
				DialNode: func(_ context.Context, node string, port uint16) (net.Conn, error) {
					nodeMu.Lock()
					gotNode = node
					gotPort = port
					nodeMu.Unlock()
					c1, c2 := net.Pipe()
					go func() {
						defer c2.Close()
						buf := make([]byte, 1024)
						for {
							n, err := c2.Read(buf)
							if n > 0 {
								_, _ = c2.Write(append([]byte("node:"), buf[:n]...))
							}
							if err != nil {
								return
							}
						}
					}()
					return c1, nil
				},
				ProtectFD: func(fd int) error {
					protCalls.Add(1)
					return nil
				},
			})

			// 1. ActionExit DNS downgrades to ActionDirect -> upstream real IP + ProtectFD + realIPs recorded.
			dnsMsg := h.queryDNSUDP(t, "example.com", dnsmessage.TypeA)
			if dnsMsg.RCode != dnsmessage.RCodeSuccess || len(dnsMsg.Answers) != 1 {
				t.Fatalf("DNS example.com: rcode=%v answers=%d", dnsMsg.RCode, len(dnsMsg.Answers))
			}
			gotIP := dnsMsg.Answers[0].Body.(*dnsmessage.AResource).A
			if gotIP != publicIP {
				t.Fatalf("DNS example.com = %v, want real IP %v", gotIP, publicIP)
			}
			if upstreamHits.Load() < 1 {
				t.Fatal("expected upstream DNS to be queried when no exit is active")
			}
			if dom, ok := h.engine.realIPs.Lookup(netip.AddrFrom4(publicIP)); !ok || dom != "example.com" {
				t.Fatalf("realIPs.Lookup = (%q, %v), want (example.com, true)", dom, ok)
			}

			// 2. TCP to 127.0.0.1 routes direct via ProtectFD.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			protBeforeTCP := protCalls.Load()
			tcpConn, err := h.dialTCP(ctx, loopbackIP, directTCPPort)
			if err != nil {
				t.Fatalf("dialTCP direct fallback: %v", err)
			}
			_ = tcpConn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := tcpConn.Write([]byte("hi")); err != nil {
				t.Fatalf("write TCP: %v", err)
			}
			gotTCP := make([]byte, len("direct-tcp:hi"))
			if _, err := io.ReadFull(tcpConn, gotTCP); err != nil {
				t.Fatalf("read TCP: %v", err)
			}
			_ = tcpConn.Close()
			if string(gotTCP) != "direct-tcp:hi" {
				t.Fatalf("TCP reply = %q, want %q", gotTCP, "direct-tcp:hi")
			}
			if protCalls.Load() <= protBeforeTCP {
				t.Fatal("expected ProtectFD to be invoked for downgraded ActionExit TCP")
			}

			// 3. UDP to 127.0.0.1 routes direct via ProtectFD.
			protBeforeUDP := protCalls.Load()
			udpConn, err := h.dialUDP(loopbackIP, directUDPPort)
			if err != nil {
				t.Fatalf("dialUDP direct fallback: %v", err)
			}
			defer udpConn.Close()
			_ = udpConn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := udpConn.Write([]byte("ping")); err != nil {
				t.Fatalf("write UDP: %v", err)
			}
			udpBuf := make([]byte, 256)
			n, err := udpConn.Read(udpBuf)
			if err != nil {
				t.Fatalf("read UDP: %v", err)
			}
			if string(udpBuf[:n]) != "direct-udp:ping" {
				t.Fatalf("UDP reply = %q, want %q", udpBuf[:n], "direct-udp:ping")
			}
			if protCalls.Load() <= protBeforeUDP {
				t.Fatal("expected ProtectFD to be invoked for downgraded ActionExit UDP")
			}

			if selExit != nil {
				selExit.mu.Lock()
				tcpTargets := append([]string(nil), selExit.tcpTargets...)
				selExit.mu.Unlock()
				if len(tcpTargets) != 0 || selExit.openUDPHit.Load() != 0 {
					t.Fatalf("exit dialer should not be invoked when unselected: tcp=%v udpHits=%d", tcpTargets, selExit.openUDPHit.Load())
				}
			}

			// 4. ActionNode (*.tunn) still allocates Fake-IP and dials DialNode.
			nodeDNS := h.queryDNSUDP(t, "laptop.tunn", dnsmessage.TypeA)
			if nodeDNS.RCode != dnsmessage.RCodeSuccess || len(nodeDNS.Answers) != 1 {
				t.Fatalf("DNS laptop.tunn: rcode=%v answers=%d", nodeDNS.RCode, len(nodeDNS.Answers))
			}
			nodeFakeIP := netip.AddrFrom4(nodeDNS.Answers[0].Body.(*dnsmessage.AResource).A)
			if !DefaultFakeIPPrefix.Contains(nodeFakeIP) {
				t.Fatalf("laptop.tunn IP = %v, want Fake-IP", nodeFakeIP)
			}
			nodeConn, err := h.dialTCP(ctx, nodeFakeIP, 2222)
			if err != nil {
				t.Fatalf("dialTCP laptop.tunn: %v", err)
			}
			_ = nodeConn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := nodeConn.Write([]byte("ssh")); err != nil {
				t.Fatalf("write node TCP: %v", err)
			}
			gotNodeBuf := make([]byte, len("node:ssh"))
			if _, err := io.ReadFull(nodeConn, gotNodeBuf); err != nil {
				t.Fatalf("read node TCP: %v", err)
			}
			_ = nodeConn.Close()
			if string(gotNodeBuf) != "node:ssh" {
				t.Fatalf("node TCP reply = %q, want %q", gotNodeBuf, "node:ssh")
			}
			nodeMu.Lock()
			if gotNode != "laptop" || gotPort != 2222 {
				nodeMu.Unlock()
				t.Fatalf("DialNode got (%q, %d), want (laptop, 2222)", gotNode, gotPort)
			}
			nodeMu.Unlock()
		})
	}
}

func TestExitLiveSelectionTransitions(t *testing.T) {
	t.Parallel()

	directTCPPort := startLocalTCPEcho(t, "direct-tcp:")
	directUDPPort := startLocalUDPEcho(t, "direct-udp:")
	realIP := [4]byte{127, 0, 0, 1}
	upstreamAddr, _ := startMockUpstreamDNS(t, realIP)

	selExit := &selectableMockExit{
		mockExitDialer: &mockExitDialer{
			udpReplyPref: "exit-udp:",
			tcpHandler: func(_ context.Context, _ string, _ uint16) (net.Conn, error) {
				c1, c2 := net.Pipe()
				go func() {
					defer c2.Close()
					buf := make([]byte, 1024)
					for {
						n, err := c2.Read(buf)
						if n > 0 {
							_, _ = c2.Write(append([]byte("exit-tcp:"), buf[:n]...))
						}
						if err != nil {
							return
						}
					}
				}()
				return c1, nil
			},
		},
		selected: exit.ExitNode{Name: "tokyo-vps"},
	}
	var protCalls atomic.Int32

	h := newTestHarness(t, Config{
		UpstreamDNS:    upstreamAddr,
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           selExit,
		UDPIdleTimeout: 2 * time.Second,
		ProtectFD: func(fd int) error {
			protCalls.Add(1)
			return nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Phase 1: Exit selected -> Fake-IP DNS + Exit TCP/UDP.
	m1 := h.queryDNSUDP(t, "live.example.com", dnsmessage.TypeA)
	fakeIP := netip.AddrFrom4(m1.Answers[0].Body.(*dnsmessage.AResource).A)
	if !DefaultFakeIPPrefix.Contains(fakeIP) {
		t.Fatalf("Phase 1 DNS = %v, want Fake-IP", fakeIP)
	}

	tc1, err := h.dialTCP(ctx, fakeIP, 443)
	if err != nil {
		t.Fatalf("Phase 1 dialTCP: %v", err)
	}
	_ = tc1.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = tc1.Write([]byte("p1"))
	got := make([]byte, len("exit-tcp:p1"))
	if _, err := io.ReadFull(tc1, got); err != nil {
		t.Fatalf("Phase 1 read TCP: %v", err)
	}
	_ = tc1.Close()
	if string(got) != "exit-tcp:p1" {
		t.Fatalf("Phase 1 TCP = %q, want exit-tcp:p1", got)
	}

	uc1, err := h.dialUDP(fakeIP, 443)
	if err != nil {
		t.Fatalf("Phase 1 dialUDP: %v", err)
	}
	_ = uc1.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = uc1.Write([]byte("p1"))
	ubuf := make([]byte, 256)
	n, err := uc1.Read(ubuf)
	if err != nil {
		t.Fatalf("Phase 1 read UDP: %v", err)
	}
	_ = uc1.Close()
	if string(ubuf[:n]) != "exit-udp:p1" {
		t.Fatalf("Phase 1 UDP = %q, want exit-udp:p1", ubuf[:n])
	}

	// Phase 2: Exit cleared -> stale Fake-IP fast-RST TCP & dropped UDP; new DNS returns real IP; real IP dials direct.
	selExit.SetSelected(exit.ExitNode{})

	protBeforeStale := protCalls.Load()
	start := time.Now()
	if c, err := h.dialTCP(ctx, fakeIP, 443); err == nil {
		_ = c.Close()
		t.Fatal("Phase 2 stale Fake-IP TCP unexpectedly succeeded")
	} else if time.Since(start) > time.Second {
		t.Fatalf("Phase 2 stale Fake-IP TCP took %v, expected fast RST", time.Since(start))
	}
	if protCalls.Load() != protBeforeStale {
		t.Fatal("Phase 2 stale Fake-IP TCP must not invoke ProtectFD")
	}

	udpTotalBeforeStale := h.engine.Stats().TotalUDP
	ucStale, err := h.dialUDP(fakeIP, 443)
	if err != nil {
		t.Fatalf("Phase 2 dialUDP stale: %v", err)
	}
	_, _ = ucStale.Write([]byte("stale"))
	// Negative assertion: confirm stale Fake-IP UDP is dropped before DNS (which calls ProtectFD).
	time.Sleep(50 * time.Millisecond)
	_ = ucStale.Close()
	if protCalls.Load() != protBeforeStale {
		t.Fatal("Phase 2 stale Fake-IP UDP must not invoke ProtectFD")
	}
	if h.engine.Stats().TotalUDP != udpTotalBeforeStale {
		t.Fatalf("Phase 2 stale Fake-IP UDP opened a session: before=%d after=%d", udpTotalBeforeStale, h.engine.Stats().TotalUDP)
	}

	m2 := h.queryDNSUDP(t, "live.example.com", dnsmessage.TypeA)
	if gotIP := m2.Answers[0].Body.(*dnsmessage.AResource).A; gotIP != realIP {
		t.Fatalf("Phase 2 DNS = %v, want real IP %v", gotIP, realIP)
	}

	tc2, err := h.dialTCP(ctx, netip.AddrFrom4(realIP), directTCPPort)
	if err != nil {
		t.Fatalf("Phase 2 direct TCP: %v", err)
	}
	_ = tc2.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = tc2.Write([]byte("p2"))
	got2 := make([]byte, len("direct-tcp:p2"))
	if _, err := io.ReadFull(tc2, got2); err != nil {
		t.Fatalf("Phase 2 read direct TCP: %v", err)
	}
	_ = tc2.Close()
	if string(got2) != "direct-tcp:p2" {
		t.Fatalf("Phase 2 TCP = %q, want direct-tcp:p2", got2)
	}

	uc2, err := h.dialUDP(netip.AddrFrom4(realIP), directUDPPort)
	if err != nil {
		t.Fatalf("Phase 2 direct UDP: %v", err)
	}
	_ = uc2.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = uc2.Write([]byte("p2"))
	n, err = uc2.Read(ubuf)
	if err != nil {
		t.Fatalf("Phase 2 read direct UDP: %v", err)
	}
	_ = uc2.Close()
	if string(ubuf[:n]) != "direct-udp:p2" {
		t.Fatalf("Phase 2 UDP = %q, want direct-udp:p2", ubuf[:n])
	}

	// Phase 3: Exit re-selected -> Fake-IP DNS + Exit TCP/UDP again.
	selExit.SetSelected(exit.ExitNode{Name: "tokyo-vps"})

	m3 := h.queryDNSUDP(t, "live.example.com", dnsmessage.TypeA)
	fakeIP3 := netip.AddrFrom4(m3.Answers[0].Body.(*dnsmessage.AResource).A)
	if !DefaultFakeIPPrefix.Contains(fakeIP3) {
		t.Fatalf("Phase 3 DNS = %v, want Fake-IP", fakeIP3)
	}

	tc3, err := h.dialTCP(ctx, fakeIP3, 443)
	if err != nil {
		t.Fatalf("Phase 3 dialTCP: %v", err)
	}
	_ = tc3.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = tc3.Write([]byte("p3"))
	got3 := make([]byte, len("exit-tcp:p3"))
	if _, err := io.ReadFull(tc3, got3); err != nil {
		t.Fatalf("Phase 3 read TCP: %v", err)
	}
	_ = tc3.Close()
	if string(got3) != "exit-tcp:p3" {
		t.Fatalf("Phase 3 TCP = %q, want exit-tcp:p3", got3)
	}

	uc3, err := h.dialUDP(fakeIP3, 443)
	if err != nil {
		t.Fatalf("Phase 3 dialUDP: %v", err)
	}
	_ = uc3.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = uc3.Write([]byte("p3"))
	n, err = uc3.Read(ubuf)
	if err != nil {
		t.Fatalf("Phase 3 read UDP: %v", err)
	}
	_ = uc3.Close()
	if string(ubuf[:n]) != "exit-udp:p3" {
		t.Fatalf("Phase 3 UDP = %q, want exit-udp:p3", ubuf[:n])
	}
}

func TestExitTOCTOURaceErrNoExitNodeFallback(t *testing.T) {
	t.Parallel()

	directTCPPort := startLocalTCPEcho(t, "direct-tcp:")
	directUDPPort := startLocalUDPEcho(t, "direct-udp:")

	var (
		exitTCPCalls atomic.Int32
		exitUDPCalls atomic.Int32
	)
	// Exit reports a selected node (so exitActive() == true) but DialTCP and
	// OpenUDP return exit.ErrNoExitNode to simulate a concurrent clear.
	selExit := &selectableMockExit{
		mockExitDialer: &mockExitDialer{
			tcpHandler: func(context.Context, string, uint16) (net.Conn, error) {
				exitTCPCalls.Add(1)
				return nil, exit.ErrNoExitNode
			},
		},
		selected: exit.ExitNode{Name: "tokyo-vps"},
		openUDPFn: func(context.Context) (exit.ExitUDPSession, error) {
			exitUDPCalls.Add(1)
			return nil, exit.ErrNoExitNode
		},
	}

	var (
		protCalls atomic.Int32
		logBuf    syncBuffer
	)

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:   selExit,
		// MaxInFlightUDP=1 ensures runExitUDPSession releases the semaphore slot
		// before falling back to dispatchUDPDirect.
		MaxInFlightUDP: 1,
		UDPIdleTimeout: 200 * time.Millisecond,
		Log:            &logBuf,
		ProtectFD: func(fd int) error {
			protCalls.Add(1)
			return nil
		},
	})

	// Seed realIPs with a public IP so resolveTarget maps it to an ActionExit
	// domain, and redirect the direct fallback dial/UDP socket to loopback while
	// still exercising ProtectFD on real OS sockets.
	realIP := netip.MustParseAddr("93.184.216.34")
	h.engine.realIPs.Put(realIP, "race.example.com")
	h.engine.dialDirectTCPFn = func(ctx context.Context, addr string, protectFD func(int) error) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err == nil && host == realIP.String() {
			addr = net.JoinHostPort("127.0.0.1", port)
		}
		return dialDirectTCP(ctx, addr, protectFD)
	}
	h.engine.listenDirectUDPFn = func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
		pc, err := listenDirectUDP(ctx, network, protectFD)
		if err != nil {
			return nil, err
		}
		return &redirectUDPPacketConn{PacketConn: pc, virtualIP: realIP}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Real IP TCP TOCTOU -> hits Exit DialTCP (ErrNoExitNode), then falls back to direct TCP via ProtectFD.
	tc, err := h.dialTCP(ctx, realIP, directTCPPort)
	if err != nil {
		t.Fatalf("TOCTOU real-IP TCP fallback failed: %v", err)
	}
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = tc.Write([]byte("tcp-race"))
	gotTCP := make([]byte, len("direct-tcp:tcp-race"))
	if _, err := io.ReadFull(tc, gotTCP); err != nil {
		t.Fatalf("read TOCTOU TCP: %v", err)
	}
	_ = tc.Close()
	if string(gotTCP) != "direct-tcp:tcp-race" {
		t.Fatalf("TOCTOU TCP = %q, want direct-tcp:tcp-race", gotTCP)
	}
	if exitTCPCalls.Load() != 1 {
		t.Fatalf("selExit.DialTCP calls = %d, want 1", exitTCPCalls.Load())
	}

	// 2. Real IP UDP TOCTOU -> hits Exit OpenUDP (ErrNoExitNode), cleans up exit session,
	// releases udpSem, and falls back to direct UDP via ProtectFD.
	uc, err := h.dialUDP(realIP, directUDPPort)
	if err != nil {
		t.Fatalf("dialUDP TOCTOU: %v", err)
	}
	_ = uc.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = uc.Write([]byte("udp-race"))
	ubuf := make([]byte, 256)
	n, err := uc.Read(ubuf)
	if err != nil {
		t.Fatalf("read TOCTOU UDP: %v", err)
	}
	_ = uc.Close()
	if string(ubuf[:n]) != "direct-udp:udp-race" {
		t.Fatalf("TOCTOU UDP = %q, want direct-udp:udp-race", ubuf[:n])
	}
	if exitUDPCalls.Load() != 1 {
		t.Fatalf("selExit.OpenUDP calls = %d, want 1", exitUDPCalls.Load())
	}
	if protCalls.Load() < 2 {
		t.Fatalf("ProtectFD calls = %d, want >= 2 (TCP + UDP fallback)", protCalls.Load())
	}

	// Wait for the direct UDP session to expire so MaxInFlightUDP=1 slot is free again.
	eventually(t, 2*time.Second, "ActiveUDP == 0 after TOCTOU direct UDP idle", func() bool {
		return h.engine.Stats().ActiveUDP == 0
	})

	// 3. Fake-IP TCP & UDP TOCTOU -> fast-RST TCP / dropped UDP, no ProtectFD, no noisy error log.
	m := h.queryDNSUDP(t, "fake-race.example.com", dnsmessage.TypeA)
	fakeIP := netip.AddrFrom4(m.Answers[0].Body.(*dnsmessage.AResource).A)
	if !DefaultFakeIPPrefix.Contains(fakeIP) {
		t.Fatalf("expected Fake-IP, got %v", fakeIP)
	}

	protBeforeFake := protCalls.Load()
	start := time.Now()
	if c, err := h.dialTCP(ctx, fakeIP, 443); err == nil {
		_ = c.Close()
		t.Fatal("TOCTOU Fake-IP TCP unexpectedly succeeded")
	} else if time.Since(start) > time.Second {
		t.Fatalf("TOCTOU Fake-IP TCP took %v, expected fast RST", time.Since(start))
	}

	ucFake, err := h.dialUDP(fakeIP, 443)
	if err != nil {
		t.Fatalf("dialUDP fake TOCTOU: %v", err)
	}
	_, _ = ucFake.Write([]byte("drop-me"))
	eventually(t, 2*time.Second, "exitUDPSessions cleaned up after TOCTOU Fake-IP", func() bool {
		h.engine.udpMu.Lock()
		n := len(h.engine.exitUDPSessions)
		h.engine.udpMu.Unlock()
		return n == 0 && len(h.engine.udpSem) == 0
	})
	_ = ucFake.Close()

	if protCalls.Load() != protBeforeFake {
		t.Fatalf("ProtectFD called for Fake-IP TOCTOU: before=%d after=%d", protBeforeFake, protCalls.Load())
	}
	if strings.Contains(logBuf.String(), exit.ErrNoExitNode.Error()) {
		t.Fatalf("expected no noisy ErrNoExitNode log on TOCTOU, got:\n%s", logBuf.String())
	}
}

func TestRealIPCacheSkipsAndNeverHijacksNonPublicIPs(t *testing.T) {
	t.Parallel()

	fakePool, err := newFakeIPPool(DefaultFakeIPPrefix, DefaultDNSAddr, DefaultLocalAddr, DefaultFakeIPPoolSize)
	if err != nil {
		t.Fatalf("newFakeIPPool: %v", err)
	}
	cache := newRealIPCache(64, time.Minute)
	dh := &dnsHandler{
		fakeIPs: fakePool,
		realIPs: cache,
	}

	buildAnswer := func(domain string, ip netip.Addr) []byte {
		t.Helper()
		name := dnsmessage.MustNewName(domain + ".")
		qtype := dnsmessage.TypeA
		if ip.Is6() {
			qtype = dnsmessage.TypeAAAA
		}
		q := dnsmessage.Question{Name: name, Type: qtype, Class: dnsmessage.ClassINET}
		b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 1, Response: true})
		if err := b.StartQuestions(); err != nil {
			t.Fatal(err)
		}
		if err := b.Question(q); err != nil {
			t.Fatal(err)
		}
		if err := b.StartAnswers(); err != nil {
			t.Fatal(err)
		}
		hdr := dnsmessage.ResourceHeader{Name: name, Type: qtype, Class: dnsmessage.ClassINET, TTL: 60}
		if ip.Is4() {
			if err := b.AResource(hdr, dnsmessage.AResource{A: ip.As4()}); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := b.AAAAResource(hdr, dnsmessage.AAAAResource{AAAA: ip.As16()}); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := b.Finish()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	// 1. recordDirectAnswers must skip non-public, special-purpose, and Fake-IP addresses.
	denied := []netip.Addr{
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("10.0.0.1"),
		netip.MustParseAddr("172.16.0.1"),
		netip.MustParseAddr("192.168.1.1"),
		netip.MustParseAddr("169.254.1.1"),
		netip.MustParseAddr("224.0.0.1"),
		netip.MustParseAddr("0.0.0.0"),
		netip.MustParseAddr("100.64.0.1"),
		netip.MustParseAddr("198.18.0.5"),
		netip.MustParseAddr("::1"),
		netip.MustParseAddr("fc00::1"),
		netip.MustParseAddr("fe80::1"),
		netip.MustParseAddr("ff02::1"),
		netip.MustParseAddr("::"),
	}
	for _, ip := range denied {
		dh.recordDirectAnswers("poison.example.com", buildAnswer("poison.example.com", ip))
		if dom, ok := cache.Lookup(ip); ok {
			t.Fatalf("recordDirectAnswers cached non-public IP %v -> %q, want skipped", ip, dom)
		}
	}

	// Public IPs are still cached.
	allowed := []netip.Addr{
		netip.MustParseAddr("93.184.216.34"),
		netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
	}
	for _, ip := range allowed {
		dh.recordDirectAnswers("public.example.com", buildAnswer("public.example.com", ip))
		if dom, ok := cache.Lookup(ip); !ok || dom != "public.example.com" {
			t.Fatalf("recordDirectAnswers(%v) = (%q, %v), want (public.example.com, true)", ip, dom, ok)
		}
	}

	// 2. Defense-in-depth: even if realIPs is directly seeded with non-public IPs,
	// resolveTarget must never rewrite them to a cached domain, and TCP/UDP to
	// 127.0.0.1 under ModeAll with an active exit must stay ActionDirect.
	directTCPPort := startLocalTCPEcho(t, "direct-tcp:")
	directUDPPort := startLocalUDPEcho(t, "direct-udp:")
	exitMock := &mockExitDialer{udpReplyPref: "exit-udp:"}
	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           exitMock,
		UDPIdleTimeout: 2 * time.Second,
	})

	for _, ip := range []netip.Addr{
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("192.168.1.10"),
		netip.MustParseAddr("10.0.0.5"),
		netip.MustParseAddr("100.64.0.1"),
		netip.MustParseAddr("::1"),
	} {
		h.engine.realIPs.Put(ip, "hijack.example.com")
		target, ok := h.engine.resolveTarget(ip)
		if !ok || target != ip.String() {
			t.Fatalf("resolveTarget(%v) = (%q, %v), want (%q, true)", ip, target, ok, ip.String())
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tc, err := h.dialTCP(ctx, netip.MustParseAddr("127.0.0.1"), directTCPPort)
	if err != nil {
		t.Fatalf("dialTCP(127.0.0.1): %v", err)
	}
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = tc.Write([]byte("lan-tcp"))
	gotTCP := make([]byte, len("direct-tcp:lan-tcp"))
	if _, err := io.ReadFull(tc, gotTCP); err != nil {
		t.Fatalf("read direct TCP: %v", err)
	}
	_ = tc.Close()
	if string(gotTCP) != "direct-tcp:lan-tcp" {
		t.Fatalf("TCP reply = %q, want direct-tcp:lan-tcp", gotTCP)
	}

	uc, err := h.dialUDP(netip.MustParseAddr("127.0.0.1"), directUDPPort)
	if err != nil {
		t.Fatalf("dialUDP(127.0.0.1): %v", err)
	}
	_ = uc.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = uc.Write([]byte("lan-udp"))
	ubuf := make([]byte, 256)
	n, err := uc.Read(ubuf)
	if err != nil {
		t.Fatalf("read direct UDP: %v", err)
	}
	_ = uc.Close()
	if string(ubuf[:n]) != "direct-udp:lan-udp" {
		t.Fatalf("UDP reply = %q, want direct-udp:lan-udp", ubuf[:n])
	}

	exitMock.mu.Lock()
	tcpTargets := append([]string(nil), exitMock.tcpTargets...)
	udpTargets := append([]exit.TargetAddr(nil), exitMock.udpTargets...)
	exitMock.mu.Unlock()
	if len(tcpTargets) != 0 || len(udpTargets) != 0 {
		t.Fatalf("exit dialer was unexpectedly invoked for loopback traffic: tcp=%v udp=%v", tcpTargets, udpTargets)
	}
}

type redirectUDPPacketConn struct {
	net.PacketConn
	virtualIP netip.Addr
}

func (c *redirectUDPPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if ua, ok := addr.(*net.UDPAddr); ok {
		if ip, ok := netip.AddrFromSlice(ua.IP); ok && ip.Unmap() == c.virtualIP {
			addr = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: ua.Port}
		}
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *redirectUDPPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := c.PacketConn.ReadFrom(p)
	if err == nil {
		if ua, ok := addr.(*net.UDPAddr); ok {
			if ip, ok := netip.AddrFromSlice(ua.IP); ok && ip.Unmap() == netip.MustParseAddr("127.0.0.1") {
				addr = net.UDPAddrFromAddrPort(netip.AddrPortFrom(c.virtualIP, uint16(ua.Port)))
			}
		}
	}
	return n, addr, err
}

type blockingTransportEndpoint struct {
	abortOnce sync.Once
	aborted   chan struct{}
	proceed   chan struct{}
}

func (e *blockingTransportEndpoint) HandlePacket(stack.TransportEndpointID, *stack.PacketBuffer) {}
func (e *blockingTransportEndpoint) HandleError(stack.TransportError, *stack.PacketBuffer)       {}
func (e *blockingTransportEndpoint) Abort() {
	e.abortOnce.Do(func() {
		close(e.aborted)
		select {
		case <-e.proceed:
			// Hold stack.Close() between RegisteredEndpoints() and
			// networkProtocols.Close() / stack.Wait() until serveTCP enters performHandshake.
			time.Sleep(15 * time.Millisecond)
		case <-time.After(200 * time.Millisecond):
		}
	})
}
func (e *blockingTransportEndpoint) Wait() {}

// closeGateTransportEndpoint holds stack.Close() inside its first
// Abort() pass (after RegisteredEndpoints() was snapshotted) until the test
// releases it, so a second endpoint can be registered behind its back.
type closeGateTransportEndpoint struct {
	abortEntered chan struct{}
	releaseAbort chan struct{}
	abortOnce    sync.Once
}

func (e *closeGateTransportEndpoint) HandlePacket(stack.TransportEndpointID, *stack.PacketBuffer) {}
func (e *closeGateTransportEndpoint) HandleError(stack.TransportError, *stack.PacketBuffer)       {}
func (e *closeGateTransportEndpoint) Abort() {
	e.abortOnce.Do(func() {
		close(e.abortEntered)
		<-e.releaseAbort
	})
}
func (e *closeGateTransportEndpoint) Wait() {}

// waitUntilAbortedEndpoint blocks stack.Wait() until something calls Abort(),
// pinning the abort-poll loop Engine.Close() runs during teardown.
type waitUntilAbortedEndpoint struct {
	aborted   chan struct{}
	abortOnce sync.Once
}

func (e *waitUntilAbortedEndpoint) HandlePacket(stack.TransportEndpointID, *stack.PacketBuffer) {}
func (e *waitUntilAbortedEndpoint) HandleError(stack.TransportError, *stack.PacketBuffer)       {}
func (e *waitUntilAbortedEndpoint) Abort() {
	e.abortOnce.Do(func() { close(e.aborted) })
}
func (e *waitUntilAbortedEndpoint) Wait() { <-e.aborted }

// TestEngineCloseAbortsEndpointRegisteredAfterStackClose pins the abort-poll
// loop in Engine.Close(): stack.Close() snapshots RegisteredEndpoints() before
// aborting them, so an endpoint registered after that snapshot (and before
// stack.Wait() starts waiting) would wedge stack.Wait() forever. Deleting the
// poll loop must turn this test red with a goroutine dump naming Wait().
func TestEngineCloseAbortsEndpointRegisteredAfterStackClose(t *testing.T) {
	t.Parallel()
	gate := &closeGateTransportEndpoint{
		abortEntered: make(chan struct{}),
		releaseAbort: make(chan struct{}),
	}
	late := &waitUntilAbortedEndpoint{aborted: make(chan struct{})}

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
	})
	eng := h.engine
	h.engine = nil

	// Keep the NIC alive across linkEP.Close() so the demuxer stays usable
	// while Engine.Close() runs, matching TestEngineCloseAbortsLateTCPHandshake.
	eng.linkEP.mu.Lock()
	eng.linkEP.onCloseAction = func() {}
	eng.linkEP.mu.Unlock()

	if err := eng.stack.RegisterTransportEndpoint(
		[]tcpip.NetworkProtocolNumber{ipv4.ProtocolNumber},
		tcp.ProtocolNumber,
		stack.TransportEndpointID{Local: netip.AddrPortFrom(netip.Addr{}, 65000)},
		gate,
		ports.Flags{},
		0,
	); err != nil {
		t.Fatalf("RegisterTransportEndpoint(gate): %v", err)
	}

	closeDone := make(chan struct{})
	go func() {
		_ = eng.Close()
		close(closeDone)
	}()

	select {
	case <-gate.abortEntered:
	case <-time.After(2 * time.Second):
		var buf strings.Builder
		_ = pprof.Lookup("goroutine").WriteTo(&buf, 2)
		t.Fatalf("timed out waiting for stack.Close() to abort the gate endpoint\n%s", buf.String())
	}

	// stack.Close() has already snapshotted RegisteredEndpoints(); register a
	// second endpoint behind its back, then let stack.Close() finish and
	// Engine.Close() enter its teardown wait.
	if err := eng.stack.RegisterTransportEndpoint(
		[]tcpip.NetworkProtocolNumber{ipv4.ProtocolNumber},
		tcp.ProtocolNumber,
		stack.TransportEndpointID{Local: netip.AddrPortFrom(netip.Addr{}, 65001)},
		late,
		ports.Flags{},
		0,
	); err != nil {
		close(gate.releaseAbort)
		t.Fatalf("RegisterTransportEndpoint(late): %v", err)
	}
	close(gate.releaseAbort)

	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		var buf strings.Builder
		_ = pprof.Lookup("goroutine").WriteTo(&buf, 2)
		t.Fatalf("Engine.Close() deadlocked / timed out waiting for a late-registered endpoint to be aborted\n%s", buf.String())
	}

	select {
	case <-late.aborted:
	default:
		t.Fatal("late-registered endpoint was never aborted by Engine.Close()")
	}

	h.Close()
}

// TestEngineCloseAbortsLateTCPHandshake verifies Engine.Close() does not hang
// when a TCP forwarder request finishes dialing concurrently with shutdown and
// enters CreateEndpoint after stack.Close() snapshots RegisteredEndpoints.
// Neutralizing linkEP's onCloseAction keeps the NIC alive across linkEP.Close()
// and a blocking TransportEndpoint holds stack.Close() after its snapshot so
// the late CreateEndpoint passes FindRoute and registers deterministically.
func TestEngineCloseAbortsLateTCPHandshake(t *testing.T) {
	t.Parallel()
	dialEntered := make(chan struct{})
	var enteredOnce sync.Once
	stub := &blockingTransportEndpoint{
		aborted: make(chan struct{}),
		proceed: make(chan struct{}),
	}

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit: &mockExitDialer{
			tcpHandler: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
				enteredOnce.Do(func() { close(dialEntered) })
				<-ctx.Done()
				<-stub.aborted
				close(stub.proceed)
				c1, c2 := net.Pipe()
				go func() {
					defer c2.Close()
					_, _ = io.Copy(io.Discard, c2)
				}()
				return c1, nil
			},
		},
	})
	// Detach engine from harness cleanup so a stuck Engine.Close() does not
	// block t.Cleanup(h.Close) on e.closeOnce.Do.
	eng := h.engine
	h.engine = nil

	eng.linkEP.mu.Lock()
	eng.linkEP.onCloseAction = func() {}
	eng.linkEP.mu.Unlock()

	if err := eng.stack.RegisterTransportEndpoint(
		[]tcpip.NetworkProtocolNumber{ipv4.ProtocolNumber},
		tcp.ProtocolNumber,
		stack.TransportEndpointID{},
		stub,
		ports.Flags{},
		0,
	); err != nil {
		t.Fatalf("RegisterTransportEndpoint: %v", err)
	}

	dialDone := make(chan struct{})
	go func() {
		defer close(dialDone)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		c, err := h.dialTCP(ctx, netip.MustParseAddr("198.51.100.10"), 8080)
		if err == nil {
			_ = c.Close()
		}
	}()

	select {
	case <-dialEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DialTCP")
	}

	h.clientEP.Close()
	closeDone := make(chan struct{})
	go func() {
		_ = eng.Close()
		close(closeDone)
	}()

	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		var buf strings.Builder
		_ = pprof.Lookup("goroutine").WriteTo(&buf, 2)
		t.Fatalf("Engine.Close() deadlocked / timed out waiting for late TCP handshake\n%s", buf.String())
	}

	h.Close()
	<-dialDone
}

func TestInvalidTunnHostDNSNXDOMAINAndTCPFastRST(t *testing.T) {
	t.Parallel()

	upstreamAddr, upstreamHits := startMockUpstreamDNS(t, [4]byte{203, 0, 113, 9})

	var (
		dialNodeCalls atomic.Int32
		mu            sync.Mutex
		gotNodes      []string
	)
	h := newTestHarness(t, Config{
		Router:      exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		UpstreamDNS: upstreamAddr,
		DialNode: func(_ context.Context, node string, _ uint16) (net.Conn, error) {
			dialNodeCalls.Add(1)
			mu.Lock()
			gotNodes = append(gotNodes, node)
			mu.Unlock()
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				_, _ = io.Copy(c2, c2)
			}()
			return c1, nil
		},
	})

	invalidHosts := []string{
		"a.b.tunn",
		"foo_bar.tunn",
		"-bad.tunn",
	}

	// 1. DNS (UDP/53 and TCP/53, TypeA and TypeAAAA) must return NXDOMAIN
	// locally without allocating Fake-IPs or querying upstream DNS.
	for _, host := range invalidHosts {
		for _, qtype := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
			udpMsg := h.queryDNSUDP(t, host, qtype)
			if udpMsg.RCode != dnsmessage.RCodeNameError || len(udpMsg.Answers) != 0 {
				t.Fatalf("UDP DNS %s (%v): rcode=%v answers=%d, want NXDOMAIN empty", host, qtype, udpMsg.RCode, len(udpMsg.Answers))
			}
			tcpMsg := h.queryDNSTCP(t, host, qtype)
			if tcpMsg.RCode != dnsmessage.RCodeNameError || len(tcpMsg.Answers) != 0 {
				t.Fatalf("TCP DNS %s (%v): rcode=%v answers=%d, want NXDOMAIN empty", host, qtype, tcpMsg.RCode, len(tcpMsg.Answers))
			}
		}
	}
	if hits := upstreamHits.Load(); hits != 0 {
		t.Fatalf("upstream DNS hits for invalid *.tunn = %d, want 0", hits)
	}
	if allocs := h.engine.Stats().FakeIPAlloc; allocs != 0 {
		t.Fatalf("FakeIPAlloc after invalid *.tunn queries = %d, want 0", allocs)
	}

	// 2. TCP defense-in-depth: even if a Fake-IP maps to an invalid *.tunn
	// target, serveTCP must fail closed with RST without calling DialNode.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, host := range invalidHosts {
		badIP, ok := h.engine.fakeIPs.Allocate(host)
		if !ok {
			t.Fatalf("fakeIPs.Allocate(%q) failed", host)
		}
		conn, err := h.dialTCP(ctx, badIP, 80)
		if err == nil {
			_ = conn.Close()
			t.Fatalf("dialTCP(%s -> %s) succeeded, want fast-RST error", badIP, host)
		}
	}
	if calls := dialNodeCalls.Load(); calls != 0 {
		t.Fatalf("DialNode called %d times for invalid *.tunn targets, want 0", calls)
	}

	// 3. Valid single-label <node>.tunn still allocates a Fake-IP and dials DialNode.
	validDNS := h.queryDNSUDP(t, "laptop.tunn", dnsmessage.TypeA)
	if validDNS.RCode != dnsmessage.RCodeSuccess || len(validDNS.Answers) != 1 {
		t.Fatalf("UDP DNS laptop.tunn: rcode=%v answers=%d, want NOERROR 1 answer", validDNS.RCode, len(validDNS.Answers))
	}
	if allocs := h.engine.Stats().FakeIPAlloc; allocs != 1 {
		t.Fatalf("FakeIPAlloc after valid laptop.tunn query = %d, want 1", allocs)
	}
	validIP := netip.AddrFrom4(validDNS.Answers[0].Body.(*dnsmessage.AResource).A)
	conn, err := h.dialTCP(ctx, validIP, 8080)
	if err != nil {
		t.Fatalf("dialTCP(laptop.tunn): %v", err)
	}
	_ = conn.Close()
	mu.Lock()
	if len(gotNodes) != 1 || gotNodes[0] != "laptop" {
		mu.Unlock()
		t.Fatalf("DialNode nodes = %v, want [laptop]", gotNodes)
	}
	mu.Unlock()
}
