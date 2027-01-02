package tun

import (
	"context"
	"errors"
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
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
)

func (h *testHarness) listenClientUDP4(t *testing.T) *gonet.UDPConn {
	t.Helper()
	laddr := &tcpip.FullAddress{
		NIC:  1,
		Addr: netip.MustParseAddr("10.0.0.2"),
		Port: 0,
	}
	c, err := gonet.DialUDP(h.clientStack, laddr, nil, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatalf("DialUDP unconnected v4: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (h *testHarness) listenClientUDP6(t *testing.T) *gonet.UDPConn {
	t.Helper()
	v6Prefix := netip.MustParsePrefix("fd00::2/64")
	if err := h.clientStack.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv6.ProtocolNumber,
		AddressWithPrefix: v6Prefix,
	}, stack.AddressProperties{}); err != nil {
		t.Fatalf("client AddProtocolAddress v6: %s", err)
	}
	laddr := &tcpip.FullAddress{
		NIC:  1,
		Addr: v6Prefix.Addr(),
		Port: 0,
	}
	c, err := gonet.DialUDP(h.clientStack, laddr, nil, ipv6.ProtocolNumber)
	if err != nil {
		t.Fatalf("DialUDP unconnected v6: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

type observedUDPEcho struct {
	pc       net.PacketConn
	addr     *net.UDPAddr
	lastPeer chan *net.UDPAddr
}

func startObservedUDPEcho(t *testing.T, network, listenAddr, prefix string) *observedUDPEcho {
	t.Helper()
	pc, err := net.ListenPacket(network, listenAddr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			t.Skipf("address %s already in use: %v", listenAddr, err)
		}
		t.Fatalf("ListenPacket(%s, %s): %v", network, listenAddr, err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	srv := &observedUDPEcho{
		pc:       pc,
		addr:     pc.LocalAddr().(*net.UDPAddr),
		lastPeer: make(chan *net.UDPAddr, 16),
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, raddr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			ua := raddr.(*net.UDPAddr)
			cp := *ua
			select {
			case srv.lastPeer <- &cp:
			default:
			}
			reply := append([]byte(prefix), buf[:n]...)
			_, _ = pc.WriteTo(reply, raddr)
		}
	}()
	return srv
}

func TestDirectUDPConeNATSameMappedPort(t *testing.T) {
	t.Parallel()

	srv1 := startObservedUDPEcho(t, "udp4", "127.0.0.1:0", "s1:")
	srv2 := startObservedUDPEcho(t, "udp4", "127.0.0.1:0", "s2:")

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		UDPIdleTimeout: 5 * time.Second,
	})

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	if _, err := client.WriteTo([]byte("hello1"), srv1.addr); err != nil {
		t.Fatalf("WriteTo srv1: %v", err)
	}
	if _, err := client.WriteTo([]byte("hello2"), srv2.addr); err != nil {
		t.Fatalf("WriteTo srv2: %v", err)
	}

	got := make(map[string]string, 2)
	buf := make([]byte, 1024)
	for i := 0; i < 2; i++ {
		n, from, err := client.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom #%d: %v", i, err)
		}
		got[from.String()] = string(buf[:n])
	}

	if got[srv1.addr.String()] != "s1:hello1" {
		t.Fatalf("reply from srv1 (%s) = %q, want %q", srv1.addr, got[srv1.addr.String()], "s1:hello1")
	}
	if got[srv2.addr.String()] != "s2:hello2" {
		t.Fatalf("reply from srv2 (%s) = %q, want %q", srv2.addr, got[srv2.addr.String()], "s2:hello2")
	}

	peer1 := <-srv1.lastPeer
	peer2 := <-srv2.lastPeer
	if peer1.String() != peer2.String() {
		t.Fatalf("Cone NAT violation: srv1 saw %s, srv2 saw %s (want identical mapped IP:port)", peer1, peer2)
	}

	if st := h.engine.Stats(); st.ActiveUDP != 1 || st.TotalUDP != 1 {
		t.Fatalf("Stats = %+v, want ActiveUDP=1 TotalUDP=1 (shared Cone NAT session)", st)
	}
}

func TestDirectUDPFullConeUnsolicitedReply(t *testing.T) {
	t.Parallel()

	srv1 := startObservedUDPEcho(t, "udp4", "127.0.0.1:0", "s1:")

	// Unsolicited 3rd UDP peer that the client never sent to.
	peer3, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen peer3: %v", err)
	}
	defer peer3.Close()
	peer3Addr := peer3.LocalAddr().(*net.UDPAddr)

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		UDPIdleTimeout: 5 * time.Second,
	})

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	// Establish NAT mapping by sending to srv1.
	if _, err := client.WriteTo([]byte("punch"), srv1.addr); err != nil {
		t.Fatalf("WriteTo srv1: %v", err)
	}
	buf := make([]byte, 1024)
	n, from, err := client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom srv1: %v", err)
	}
	if from.String() != srv1.addr.String() || string(buf[:n]) != "s1:punch" {
		t.Fatalf("got (%s, %q), want (%s, s1:punch)", from, buf[:n], srv1.addr)
	}

	mappedAddr := <-srv1.lastPeer

	// Now peer3 sends an unsolicited packet to the client's observed mapped port.
	if _, err := peer3.WriteTo([]byte("unsolicited-p2p"), mappedAddr); err != nil {
		t.Fatalf("peer3 WriteTo(%s): %v", mappedAddr, err)
	}

	n, from, err = client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom unsolicited peer3: %v", err)
	}
	if from.String() != peer3Addr.String() || string(buf[:n]) != "unsolicited-p2p" {
		t.Fatalf("unsolicited reply = (%s, %q), want (%s, unsolicited-p2p)", from, buf[:n], peer3Addr)
	}
}

func TestDirectSTUNMixedFakeIPAndRealIP(t *testing.T) {
	// Not parallel because it binds 127.0.0.1:3478.
	stunSrv := startObservedUDPEcho(t, "udp4", "127.0.0.1:3478", "stun:")
	realSrv := startObservedUDPEcho(t, "udp4", "127.0.0.1:0", "real:")

	// Mock upstream DNS resolves stun-fake.example.com -> 127.0.0.1.
	upstreamAddr, _ := startMockUpstreamDNS(t, [4]byte{127, 0, 0, 1})

	h := newTestHarness(t, Config{
		UpstreamDNS:    upstreamAddr,
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           &mockExitDialer{},
		UDPIdleTimeout: 5 * time.Second,
	})

	// Under ModeAll, stun-fake.example.com resolves to a Fake-IP.
	dnsMsg := h.queryDNSUDP(t, "stun-fake.example.com", dnsmessage.TypeA)
	fakeIP := netip.AddrFrom4(dnsMsg.Answers[0].Body.(*dnsmessage.AResource).A)
	if !DefaultFakeIPPrefix.Contains(fakeIP) {
		t.Fatalf("expected Fake-IP, got %v", fakeIP)
	}

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	fakeSTUNAddr := net.UDPAddrFromAddrPort(netip.AddrPortFrom(fakeIP, stunUDPPort))
	if _, err := client.WriteTo([]byte("probe-fake"), fakeSTUNAddr); err != nil {
		t.Fatalf("WriteTo fake STUN: %v", err)
	}
	if _, err := client.WriteTo([]byte("probe-real"), realSrv.addr); err != nil {
		t.Fatalf("WriteTo real srv: %v", err)
	}

	got := make(map[string]string, 2)
	buf := make([]byte, 1024)
	for i := 0; i < 2; i++ {
		n, from, err := client.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom #%d: %v", i, err)
		}
		got[from.String()] = string(buf[:n])
	}

	if got[fakeSTUNAddr.String()] != "stun:probe-fake" {
		t.Fatalf("reply from fake STUN (%s) = %q, want %q (all=%v)", fakeSTUNAddr, got[fakeSTUNAddr.String()], "stun:probe-fake", got)
	}
	if got[realSrv.addr.String()] != "real:probe-real" {
		t.Fatalf("reply from real srv (%s) = %q, want %q (all=%v)", realSrv.addr, got[realSrv.addr.String()], "real:probe-real", got)
	}

	peerSTUN := <-stunSrv.lastPeer
	peerReal := <-realSrv.lastPeer
	if peerSTUN.String() != peerReal.String() {
		t.Fatalf("STUN Fake-IP and real-IP did not share outbound port: STUN saw %s, real saw %s", peerSTUN, peerReal)
	}
	if st := h.engine.Stats(); st.ActiveUDP != 1 || st.TotalUDP != 1 {
		t.Fatalf("Stats = %+v, want ActiveUDP=1 TotalUDP=1", st)
	}
}

func TestDirectUDPConeNATIPv6(t *testing.T) {
	t.Parallel()

	srv1 := startObservedUDPEcho(t, "udp6", "[::1]:0", "v6s1:")
	srv2 := startObservedUDPEcho(t, "udp6", "[::1]:0", "v6s2:")

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		UDPIdleTimeout: 5 * time.Second,
	})

	client := h.listenClientUDP6(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	if _, err := client.WriteTo([]byte("ping1"), srv1.addr); err != nil {
		t.Fatalf("WriteTo v6 srv1: %v", err)
	}
	if _, err := client.WriteTo([]byte("ping2"), srv2.addr); err != nil {
		t.Fatalf("WriteTo v6 srv2: %v", err)
	}

	got := make(map[string]string, 2)
	buf := make([]byte, 1024)
	for i := 0; i < 2; i++ {
		n, from, err := client.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom v6 #%d: %v", i, err)
		}
		got[from.String()] = string(buf[:n])
	}

	if got[srv1.addr.String()] != "v6s1:ping1" {
		t.Fatalf("v6 reply from srv1 = %q, want v6s1:ping1", got[srv1.addr.String()])
	}
	if got[srv2.addr.String()] != "v6s2:ping2" {
		t.Fatalf("v6 reply from srv2 = %q, want v6s2:ping2", got[srv2.addr.String()])
	}

	peer1 := <-srv1.lastPeer
	peer2 := <-srv2.lastPeer
	if peer1.String() != peer2.String() {
		t.Fatalf("IPv6 Cone NAT violation: srv1 saw %s, srv2 saw %s", peer1, peer2)
	}
}

type coneMockExitDialer struct {
	mu       sync.Mutex
	openCnt  atomic.Int32
	sessions []*coneMockExitUDPSession
	resolve  func(domain string) netip.Addr
}

func (m *coneMockExitDialer) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, io.EOF
}

func (m *coneMockExitDialer) OpenUDP(_ context.Context) (exit.ExitUDPSession, error) {
	id := uint16(m.openCnt.Add(1))
	s := &coneMockExitUDPSession{
		id:     id,
		parent: m,
		ch:     make(chan udpPacket, 32),
		closed: make(chan struct{}),
		sentCh: make(chan exit.TargetAddr, 32),
	}
	m.mu.Lock()
	m.sessions = append(m.sessions, s)
	m.mu.Unlock()
	return s, nil
}

type coneMockExitUDPSession struct {
	id        uint16
	parent    *coneMockExitDialer
	ch        chan udpPacket
	sentCh    chan exit.TargetAddr
	closed    chan struct{}
	closeOnce sync.Once
}

func (s *coneMockExitUDPSession) ID() uint16 { return s.id }

func (s *coneMockExitUDPSession) SendTarget(target exit.TargetAddr, payload []byte) error {
	select {
	case s.sentCh <- target:
	default:
	}

	replySrc := target
	if target.ATYP == exit.AtypDomain && s.parent.resolve != nil {
		if ip := s.parent.resolve(target.Domain); ip.IsValid() {
			atyp := byte(exit.AtypIPv4)
			if ip.Is6() {
				atyp = exit.AtypIPv6
			}
			replySrc = exit.TargetAddr{ATYP: atyp, IP: ip, Port: target.Port}
		}
	}

	reply := append([]byte("exit:"), payload...)
	return s.inject(replySrc, reply)
}

func (s *coneMockExitUDPSession) inject(src exit.TargetAddr, payload []byte) error {
	cp := make([]byte, len(payload))
	copy(cp, payload)
	select {
	case <-s.closed:
		return io.ErrClosedPipe
	case s.ch <- udpPacket{target: src, payload: cp}:
		return nil
	}
}

func (s *coneMockExitUDPSession) Receive(ctx context.Context) (exit.TargetAddr, []byte, error) {
	select {
	case <-ctx.Done():
		return exit.TargetAddr{}, nil, ctx.Err()
	case <-s.closed:
		return exit.TargetAddr{}, nil, io.EOF
	case pkt := <-s.ch:
		return pkt.target, pkt.payload, nil
	}
}

func (s *coneMockExitUDPSession) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

func TestExitUDPConeNATReusesSessionAndUnsolicitedPeer(t *testing.T) {
	t.Parallel()

	exitMock := &coneMockExitDialer{}
	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           exitMock,
		UDPIdleTimeout: 5 * time.Second,
	})

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	dst1 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 5001}
	dst2 := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 20), Port: 5002}

	if _, err := client.WriteTo([]byte("one"), dst1); err != nil {
		t.Fatalf("WriteTo dst1: %v", err)
	}
	if _, err := client.WriteTo([]byte("two"), dst2); err != nil {
		t.Fatalf("WriteTo dst2: %v", err)
	}

	got := make(map[string]string, 2)
	buf := make([]byte, 1024)
	for i := 0; i < 2; i++ {
		n, from, err := client.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom #%d: %v", i, err)
		}
		got[from.String()] = string(buf[:n])
	}
	if got[dst1.String()] != "exit:one" || got[dst2.String()] != "exit:two" {
		t.Fatalf("got replies = %v, want %s=exit:one and %s=exit:two", got, dst1, dst2)
	}

	if opens := exitMock.openCnt.Load(); opens != 1 {
		t.Fatalf("OpenUDP called %d times, want 1 (same ExitUDPSession reused)", opens)
	}
	if st := h.engine.Stats(); st.ActiveUDP != 1 || st.TotalUDP != 1 {
		t.Fatalf("Stats = %+v, want ActiveUDP=1 TotalUDP=1", st)
	}

	// Inject an unsolicited 3rd-party packet from the exit node's Full-Cone NAT.
	exitMock.mu.Lock()
	sess := exitMock.sessions[0]
	exitMock.mu.Unlock()

	peer3IP := netip.MustParseAddr("192.0.2.99")
	if err := sess.inject(exit.TargetAddr{ATYP: exit.AtypIPv4, IP: peer3IP, Port: 6003}, []byte("from-peer3")); err != nil {
		t.Fatalf("inject peer3: %v", err)
	}

	n, from, err := client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom unsolicited exit peer3: %v", err)
	}
	if from.String() != "192.0.2.99:6003" || string(buf[:n]) != "from-peer3" {
		t.Fatalf("unsolicited exit reply = (%s, %q), want (192.0.2.99:6003, from-peer3)", from, buf[:n])
	}
}

func TestExitUDPFakeIPResolvedRealIPReplyMapping(t *testing.T) {
	t.Parallel()

	realIP := netip.MustParseAddr("93.184.216.34")
	exitMock := &coneMockExitDialer{
		resolve: func(domain string) netip.Addr {
			if domain == "game.example.com" {
				return realIP
			}
			return netip.Addr{}
		},
	}

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           exitMock,
		UDPIdleTimeout: 5 * time.Second,
	})

	dnsMsg := h.queryDNSUDP(t, "game.example.com", dnsmessage.TypeA)
	fakeIP := netip.AddrFrom4(dnsMsg.Answers[0].Body.(*dnsmessage.AResource).A)

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	fakeDst := net.UDPAddrFromAddrPort(netip.AddrPortFrom(fakeIP, 443))
	realDst := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 77), Port: 443}

	// Send to Fake-IP domain AND a real IP on the same port from the same socket.
	if _, err := client.WriteTo([]byte("via-fake"), fakeDst); err != nil {
		t.Fatalf("WriteTo fakeDst: %v", err)
	}
	if _, err := client.WriteTo([]byte("via-real"), realDst); err != nil {
		t.Fatalf("WriteTo realDst: %v", err)
	}

	got := make(map[string]string, 2)
	buf := make([]byte, 1024)
	for i := 0; i < 2; i++ {
		n, from, err := client.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom #%d: %v", i, err)
		}
		got[from.String()] = string(buf[:n])
	}

	if got[fakeDst.String()] != "exit:via-fake" {
		t.Fatalf("Fake-IP reply (%s) = %q, want exit:via-fake (all=%v)", fakeDst, got[fakeDst.String()], got)
	}
	if got[realDst.String()] != "exit:via-real" {
		t.Fatalf("real-IP reply (%s) = %q, want exit:via-real (all=%v)", realDst, got[realDst.String()], got)
	}
	if opens := exitMock.openCnt.Load(); opens != 1 {
		t.Fatalf("OpenUDP called %d times, want 1", opens)
	}
}

func TestDistinctClientSourcePortsGetDistinctSessions(t *testing.T) {
	t.Parallel()

	directSrv := startObservedUDPEcho(t, "udp4", "127.0.0.1:0", "d:")
	exitMock := &coneMockExitDialer{}

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           exitMock,
		UDPIdleTimeout: 5 * time.Second,
	})

	// Two distinct client sockets -> two distinct direct outbound ports.
	c1 := h.listenClientUDP4(t)
	c2 := h.listenClientUDP4(t)
	_ = c1.SetDeadline(time.Now().Add(5 * time.Second))
	_ = c2.SetDeadline(time.Now().Add(5 * time.Second))

	buf := make([]byte, 1024)
	if _, err := c1.WriteTo([]byte("c1"), directSrv.addr); err != nil {
		t.Fatalf("c1 WriteTo direct: %v", err)
	}
	if _, _, err := c1.ReadFrom(buf); err != nil {
		t.Fatalf("c1 ReadFrom direct: %v", err)
	}
	peer1 := <-directSrv.lastPeer

	if _, err := c2.WriteTo([]byte("c2"), directSrv.addr); err != nil {
		t.Fatalf("c2 WriteTo direct: %v", err)
	}
	if _, _, err := c2.ReadFrom(buf); err != nil {
		t.Fatalf("c2 ReadFrom direct: %v", err)
	}
	peer2 := <-directSrv.lastPeer

	if peer1.String() == peer2.String() {
		t.Fatalf("distinct client sockets shared direct outbound port %s", peer1)
	}

	// Same two sockets sending to exit -> two distinct ExitUDPSessions.
	exitDst := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 55), Port: 7000}
	if _, err := c1.WriteTo([]byte("e1"), exitDst); err != nil {
		t.Fatalf("c1 WriteTo exit: %v", err)
	}
	if _, _, err := c1.ReadFrom(buf); err != nil {
		t.Fatalf("c1 ReadFrom exit: %v", err)
	}
	if _, err := c2.WriteTo([]byte("e2"), exitDst); err != nil {
		t.Fatalf("c2 WriteTo exit: %v", err)
	}
	if _, _, err := c2.ReadFrom(buf); err != nil {
		t.Fatalf("c2 ReadFrom exit: %v", err)
	}

	if opens := exitMock.openCnt.Load(); opens != 2 {
		t.Fatalf("OpenUDP called %d times, want 2", opens)
	}
	if st := h.engine.Stats(); st.ActiveUDP != 4 || st.TotalUDP != 4 {
		t.Fatalf("Stats = %+v, want ActiveUDP=4 TotalUDP=4 (2 direct + 2 exit)", st)
	}
}

func TestDirectUDPConeNATIdleTimeoutRefreshAndReap(t *testing.T) {
	t.Parallel()

	srv := startObservedUDPEcho(t, "udp4", "127.0.0.1:0", "ok:")
	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		UDPIdleTimeout: 600 * time.Millisecond,
	})

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 256)

	// Send packets every 150ms across 750ms (> 600ms idle timeout) and verify
	// the session stays alive and keeps the same mapped port.
	if _, err := client.WriteTo([]byte("p0"), srv.addr); err != nil {
		t.Fatalf("WriteTo p0: %v", err)
	}
	if _, _, err := client.ReadFrom(buf); err != nil {
		t.Fatalf("ReadFrom p0: %v", err)
	}
	firstPeer := <-srv.lastPeer

	for i := 0; i < 5; i++ {
		time.Sleep(150 * time.Millisecond)
		if _, err := client.WriteTo([]byte("keepalive"), srv.addr); err != nil {
			t.Fatalf("WriteTo keepalive %d: %v", i, err)
		}
		if _, _, err := client.ReadFrom(buf); err != nil {
			t.Fatalf("ReadFrom keepalive %d: %v", i, err)
		}
		peer := <-srv.lastPeer
		if peer.String() != firstPeer.String() {
			t.Fatalf("mapped port changed during active traffic: got %s, want %s", peer, firstPeer)
		}
	}

	if st := h.engine.Stats(); st.ActiveUDP != 1 || st.TotalUDP != 1 {
		t.Fatalf("Stats during keepalive = %+v, want ActiveUDP=1 TotalUDP=1", st)
	}

	// Now go idle and verify reclamation.
	eventually(t, 3*time.Second, "ActiveUDP == 0 after idle", func() bool {
		return h.engine.Stats().ActiveUDP == 0
	})
}

func TestExitUDPUnsolicitedPeerSamePortAfterFakeIPBound(t *testing.T) {
	t.Parallel()

	realIP := netip.MustParseAddr("93.184.216.34")
	exitMock := &coneMockExitDialer{
		resolve: func(domain string) netip.Addr {
			if domain == "bound.example.com" {
				return realIP
			}
			return netip.Addr{}
		},
	}

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           exitMock,
		UDPIdleTimeout: 5 * time.Second,
	})

	dnsMsg := h.queryDNSUDP(t, "bound.example.com", dnsmessage.TypeA)
	fakeIP := netip.AddrFrom4(dnsMsg.Answers[0].Body.(*dnsmessage.AResource).A)

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	fakeDst := net.UDPAddrFromAddrPort(netip.AddrPortFrom(fakeIP, 443))

	buf := make([]byte, 1024)
	// First exchange binds realIP:443 <-> fakeIP:443 and drains pendingFakeByPort[443].
	if _, err := client.WriteTo([]byte("first"), fakeDst); err != nil {
		t.Fatalf("WriteTo first: %v", err)
	}
	n, from, err := client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom first: %v", err)
	}
	if from.String() != fakeDst.String() || string(buf[:n]) != "exit:first" {
		t.Fatalf("first reply = (%s, %q), want (%s, exit:first)", from, buf[:n], fakeDst)
	}

	// Second send to the already-bound Fake-IP must NOT re-add it to pendingFakeByPort.
	if _, err := client.WriteTo([]byte("second"), fakeDst); err != nil {
		t.Fatalf("WriteTo second: %v", err)
	}
	n, from, err = client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom second: %v", err)
	}
	if from.String() != fakeDst.String() || string(buf[:n]) != "exit:second" {
		t.Fatalf("second reply = (%s, %q), want (%s, exit:second)", from, buf[:n], fakeDst)
	}

	// Unsolicited 3rd-party packet arriving on the exact same port (443) must be
	// delivered with the 3rd party's real IP, NOT hijacked to fakeIP.
	exitMock.mu.Lock()
	sess := exitMock.sessions[0]
	exitMock.mu.Unlock()

	thirdPartyIP := netip.MustParseAddr("192.0.2.88")
	if err := sess.inject(exit.TargetAddr{ATYP: exit.AtypIPv4, IP: thirdPartyIP, Port: 443}, []byte("unsolicited-443")); err != nil {
		t.Fatalf("inject third party: %v", err)
	}
	n, from, err = client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom third party: %v", err)
	}
	if from.String() != "192.0.2.88:443" || string(buf[:n]) != "unsolicited-443" {
		t.Fatalf("third-party reply = (%s, %q), want (192.0.2.88:443, unsolicited-443)", from, buf[:n])
	}
}

func TestExitUDPConeNATIdleTimeoutRefreshAndReap(t *testing.T) {
	t.Parallel()

	exitMock := &coneMockExitDialer{}
	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           exitMock,
		UDPIdleTimeout: 600 * time.Millisecond,
	})

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	dst := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 12), Port: 5000}
	buf := make([]byte, 256)

	// Send packets every 150ms across 750ms (> 600ms idle timeout) and verify
	// the session stays alive without reopening.
	for i := 0; i < 6; i++ {
		if i > 0 {
			time.Sleep(150 * time.Millisecond)
		}
		if _, err := client.WriteTo([]byte("ka"), dst); err != nil {
			t.Fatalf("WriteTo %d: %v", i, err)
		}
		n, from, err := client.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom %d: %v", i, err)
		}
		if from.String() != dst.String() || string(buf[:n]) != "exit:ka" {
			t.Fatalf("reply %d = (%s, %q), want (%s, exit:ka)", i, from, buf[:n], dst)
		}
	}

	if opens := exitMock.openCnt.Load(); opens != 1 {
		t.Fatalf("OpenUDP called %d times during active traffic, want 1", opens)
	}
	if st := h.engine.Stats(); st.ActiveUDP != 1 || st.TotalUDP != 1 {
		t.Fatalf("Stats during keepalive = %+v, want ActiveUDP=1 TotalUDP=1", st)
	}

	eventually(t, 3*time.Second, "ActiveUDP == 0 after exit idle", func() bool {
		return h.engine.Stats().ActiveUDP == 0
	})
}

func TestUDPZeroLengthPayload(t *testing.T) {
	t.Parallel()

	directSrv := startObservedUDPEcho(t, "udp4", "127.0.0.1:0", "")
	exitMock := &coneMockExitDialer{}

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:           exitMock,
		UDPIdleTimeout: 5 * time.Second,
	})

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 256)

	// 1. Direct zero-length UDP datagram.
	if _, err := client.WriteTo(nil, directSrv.addr); err != nil {
		t.Fatalf("direct WriteTo empty: %v", err)
	}
	n, from, err := client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("direct ReadFrom empty: %v", err)
	}
	if from.String() != directSrv.addr.String() || n != 0 {
		t.Fatalf("direct empty reply = (%s, len=%d), want (%s, len=0)", from, n, directSrv.addr)
	}

	// 2. Exit zero-length UDP datagram (inject empty reply directly).
	exitDst := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 33), Port: 7777}
	if _, err := client.WriteTo([]byte{}, exitDst); err != nil {
		t.Fatalf("exit WriteTo empty: %v", err)
	}
	n, from, err = client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("exit ReadFrom empty: %v", err)
	}
	if from.String() != exitDst.String() || string(buf[:n]) != "exit:" {
		t.Fatalf("exit empty-send reply = (%s, %q), want (%s, exit:)", from, buf[:n], exitDst)
	}

	exitMock.mu.Lock()
	sess := exitMock.sessions[0]
	exitMock.mu.Unlock()
	if err := sess.inject(exit.TargetAddr{ATYP: exit.AtypIPv4, IP: netip.MustParseAddr("198.51.100.33"), Port: 7777}, nil); err != nil {
		t.Fatalf("inject empty reply: %v", err)
	}
	n, from, err = client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom injected empty reply: %v", err)
	}
	if from.String() != exitDst.String() || n != 0 {
		t.Fatalf("injected empty reply = (%s, len=%d), want (%s, len=0)", from, n, exitDst)
	}
}

func TestUDPSessionMapsBounded(t *testing.T) {
	t.Parallel()

	sess := &exitUDPSession{
		key: exitUDPKey{
			srcIP:   netip.MustParseAddr("10.0.0.2"),
			srcPort: 40000,
		},
		domainToFake:      make(map[string]netip.Addr),
		pendingFakeByPort: make(map[uint16][]netip.Addr),
		fakeBound:         make(map[netip.AddrPort]struct{}),
		realSent:          make(map[netip.AddrPort]struct{}),
		realToFake:        make(map[netip.AddrPort]netip.Addr),
	}

	total := udpSessionMaxMapEntries + 100

	// Sending a real IP BEFORE a Fake-IP on the same port must still record
	// realSent so a subsequent reply from that real IP does not hijack the
	// pending Fake-IP mapping.
	preReal := netip.MustParseAddr("198.51.100.77")
	fakeBefore := netip.MustParseAddr("198.18.0.77")
	realForFake := netip.MustParseAddr("203.0.113.77")
	sess.recordOutbound(udpOutboundPkt{
		dstIP:    preReal,
		dstPort:  443,
		target:   preReal.String(),
		isFakeIP: false,
	})
	sess.recordOutbound(udpOutboundPkt{
		dstIP:    fakeBefore,
		dstPort:  443,
		target:   "late-fake.example.com",
		isFakeIP: true,
	})
	if gotIP, gotPort, ok := sess.resolveReplySourceWithLookup(exit.TargetAddr{ATYP: exit.AtypIPv4, IP: preReal, Port: 443}, nil); !ok || gotIP != preReal || gotPort != 443 {
		t.Fatalf("pre-sent real IP reply = (%v, %d, %v), want (%s, 443, true)", gotIP, gotPort, ok, preReal)
	}
	if gotIP, gotPort, ok := sess.resolveReplySourceWithLookup(exit.TargetAddr{ATYP: exit.AtypIPv4, IP: realForFake, Port: 443}, nil); !ok || gotIP != fakeBefore || gotPort != 443 {
		t.Fatalf("fake-IP reply after pre-sent real IP = (%v, %d, %v), want (%s, 443, true)", gotIP, gotPort, ok, fakeBefore)
	}

	// Send > udpSessionMaxMapEntries Fake-IP targets on distinct ports and bind them.
	for i := 0; i < total; i++ {
		fakeIP := netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)})
		realIP := netip.AddrFrom4([4]byte{203, 0, byte(i >> 8), byte(i)})
		port := uint16(10000 + i)
		sess.recordOutbound(udpOutboundPkt{
			dstIP:    fakeIP,
			dstPort:  port,
			target:   "d" + fakeIP.String() + ".example.com",
			isFakeIP: true,
		})
		// Also send a real IP while pendingFakeByPort is non-empty.
		sess.recordOutbound(udpOutboundPkt{
			dstIP:    netip.AddrFrom4([4]byte{192, 0, byte(i >> 8), byte(i)}),
			dstPort:  port,
			target:   "192.0.2.1",
			isFakeIP: false,
		})
		// Bind Fake-IP via real-IP reply.
		sess.resolveReplySourceWithLookup(exit.TargetAddr{ATYP: exit.AtypIPv4, IP: realIP, Port: port}, nil)
	}

	if len(sess.domainToFake) > udpSessionMaxMapEntries {
		t.Fatalf("domainToFake len = %d, want <= %d", len(sess.domainToFake), udpSessionMaxMapEntries)
	}
	if len(sess.pendingFakeByPort) > udpSessionMaxMapEntries {
		t.Fatalf("pendingFakeByPort len = %d, want <= %d", len(sess.pendingFakeByPort), udpSessionMaxMapEntries)
	}
	if len(sess.fakeBound) > udpSessionMaxMapEntries {
		t.Fatalf("fakeBound len = %d, want <= %d", len(sess.fakeBound), udpSessionMaxMapEntries)
	}
	if len(sess.realSent) > udpSessionMaxMapEntries {
		t.Fatalf("realSent len = %d, want <= %d", len(sess.realSent), udpSessionMaxMapEntries)
	}
	if len(sess.realToFake) > udpSessionMaxMapEntries {
		t.Fatalf("realToFake len = %d, want <= %d", len(sess.realToFake), udpSessionMaxMapEntries)
	}

	// Verify directUDPSession helper setBoundedMap also enforces cap.
	m := make(map[netip.Addr]netip.Addr)
	for i := 0; i < total; i++ {
		k := netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)})
		setBoundedMap(m, k, k, udpSessionMaxMapEntries)
	}
	if len(m) > udpSessionMaxMapEntries {
		t.Fatalf("setBoundedMap len = %d, want <= %d", len(m), udpSessionMaxMapEntries)
	}
}

func TestOverCapUDPDropsSilentlyWithoutICMP(t *testing.T) {
	t.Parallel()

	assertOverCapSilentDrop := func(t *testing.T, h *testHarness, logBuf *syncBuffer, dstIP netip.Addr, dstPort uint16) {
		t.Helper()

		// Use a connected UDP socket with both local and remote addresses set
		// so gVisor would deliver an ICMP Port Unreachable error as ECONNREFUSED
		// on Read if one were synthesized by the TUN stack.
		laddr := &tcpip.FullAddress{
			NIC:  1,
			Addr: netip.MustParseAddr("10.0.0.2"),
			Port: 0,
		}
		raddr := &tcpip.FullAddress{
			NIC:  1,
			Addr: tcpip.AddrFromSlice(dstIP.AsSlice()),
			Port: dstPort,
		}
		c2, err := gonet.DialUDP(h.clientStack, laddr, raddr, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("DialUDP connected c2: %v", err)
		}
		defer c2.Close()

		if _, err := c2.Write([]byte("over-cap")); err != nil {
			t.Fatalf("c2 Write: %v", err)
		}

		_ = c2.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		buf := make([]byte, 256)
		n, err := c2.Read(buf)
		if err == nil {
			t.Fatalf("c2 Read unexpectedly succeeded with %q, want timeout", buf[:n])
		}
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("c2 Read err = %v (type %T), want timeout (no ICMP ECONNREFUSED)", err, err)
		}

		const wantLog = "udp session limit (1) reached; dropping"
		eventually(t, 2*time.Second, "over-cap UDP drop log line", func() bool {
			return strings.Contains(logBuf.String(), wantLog)
		})

		if got := h.clientStack.Stats().ICMP.V4.PacketsReceived.DstUnreachable.Value(); got != 0 {
			t.Fatalf("clientStack ICMPv4 DstUnreachable received = %d, want 0", got)
		}
	}

	t.Run("direct", func(t *testing.T) {
		t.Parallel()

		srv := startObservedUDPEcho(t, "udp4", "127.0.0.1:0", "ok:")
		var logBuf syncBuffer

		h := newTestHarness(t, Config{
			Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			MaxInFlightUDP: 1,
			UDPIdleTimeout: 5 * time.Second,
			Log:            &logBuf,
		})

		// Establish 1 active direct UDP session to saturate MaxInFlightUDP=1.
		c1 := h.listenClientUDP4(t)
		_ = c1.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := c1.WriteTo([]byte("fill"), srv.addr); err != nil {
			t.Fatalf("c1 WriteTo: %v", err)
		}
		buf := make([]byte, 256)
		n, _, err := c1.ReadFrom(buf)
		if err != nil {
			t.Fatalf("c1 ReadFrom: %v", err)
		}
		if string(buf[:n]) != "ok:fill" {
			t.Fatalf("c1 reply = %q, want ok:fill", buf[:n])
		}

		ap := srv.addr.AddrPort()
		assertOverCapSilentDrop(t, h, &logBuf, ap.Addr().Unmap(), ap.Port())
	})

	t.Run("exit", func(t *testing.T) {
		t.Parallel()

		exitMock := &coneMockExitDialer{}
		var logBuf syncBuffer

		h := newTestHarness(t, Config{
			Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:           exitMock,
			MaxInFlightUDP: 1,
			UDPIdleTimeout: 5 * time.Second,
			Log:            &logBuf,
		})

		dstIP := netip.MustParseAddr("198.51.100.42")
		const dstPort uint16 = 5000
		dstAddr := net.UDPAddrFromAddrPort(netip.AddrPortFrom(dstIP, dstPort))

		// Establish 1 active exit UDP session to saturate MaxInFlightUDP=1.
		c1 := h.listenClientUDP4(t)
		_ = c1.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := c1.WriteTo([]byte("fill"), dstAddr); err != nil {
			t.Fatalf("c1 WriteTo: %v", err)
		}
		buf := make([]byte, 256)
		n, _, err := c1.ReadFrom(buf)
		if err != nil {
			t.Fatalf("c1 ReadFrom: %v", err)
		}
		if string(buf[:n]) != "exit:fill" {
			t.Fatalf("c1 reply = %q, want exit:fill", buf[:n])
		}

		assertOverCapSilentDrop(t, h, &logBuf, dstIP, dstPort)
	})
}

func TestExitUDPSessionEvictsStaleRealToFakeAfterFakeIPPoolReassignment(t *testing.T) {
	t.Parallel()

	pool, err := newFakeIPPool(DefaultFakeIPPrefix, DefaultDNSAddr, DefaultLocalAddr, 2)
	if err != nil {
		t.Fatalf("newFakeIPPool: %v", err)
	}
	fakeA, ok := pool.Allocate("a.example")
	if !ok {
		t.Fatal("Allocate(a.example) failed")
	}
	fakeB, ok := pool.Allocate("b.example")
	if !ok {
		t.Fatal("Allocate(b.example) failed")
	}

	sess := &exitUDPSession{
		key:               exitUDPKey{srcIP: netip.MustParseAddr("10.0.0.2"), srcPort: 27599},
		domainToFake:      make(map[string]netip.Addr),
		fakeToDomain:      make(map[netip.Addr]string),
		pendingFakeByPort: make(map[uint16][]netip.Addr),
		fakeBound:         make(map[netip.AddrPort]struct{}),
		realSent:          make(map[netip.AddrPort]struct{}),
		realToFake:        make(map[netip.AddrPort]netip.Addr),
	}
	sharedReal := netip.MustParseAddr("93.184.216.34")
	const port uint16 = 9000

	// 1. Socket sends to a.example (fakeA) -> reply from sharedReal binds realToFake[sharedReal] = fakeA.
	sess.recordOutbound(udpOutboundPkt{dstIP: fakeA, dstPort: port, target: "a.example", isFakeIP: true})
	gotIP, gotPort, ok := sess.resolveReplySourceWithLookup(exit.TargetAddr{ATYP: exit.AtypIPv4, IP: sharedReal, Port: port}, pool.LookupIP)
	if !ok || gotIP != fakeA || gotPort != port {
		t.Fatalf("initial resolve = (%v, %d, %v), want (%v, %d, true)", gotIP, gotPort, ok, fakeA, port)
	}

	// 2. Fake-IP pool evicts a.example and reassigns fakeA to c.example.
	reusedIP, ok := pool.Allocate("c.example")
	if !ok || reusedIP != fakeA {
		t.Fatalf("Allocate(c.example) = (%v, %v), want (%v, true)", reusedIP, ok, fakeA)
	}

	// 3. Reused ephemeral port now sends to b.example (fakeB), which resolves to the same sharedReal.
	// Because fakeA is no longer mapped to a.example in the Fake-IP pool, resolveReplySourceWithLookup
	// must evict the stale realToFake binding and return fakeB.
	sess.recordOutbound(udpOutboundPkt{dstIP: fakeB, dstPort: port, target: "b.example", isFakeIP: true})
	gotIP, gotPort, ok = sess.resolveReplySourceWithLookup(exit.TargetAddr{ATYP: exit.AtypIPv4, IP: sharedReal, Port: port}, pool.LookupIP)
	if !ok || gotIP != fakeB || gotPort != port {
		t.Fatalf("post-eviction resolve = (%v, %d, %v), want (%v, %d, true)", gotIP, gotPort, ok, fakeB, port)
	}
}

func TestHandleTCPDNSRespectsDNSSemaphore(t *testing.T) {
	t.Parallel()

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeBypass}),
	})

	// Saturate e.dnsTCPSem completely to verify TCP/53 still enforces a
	// connection cap (independent of the upstream forwarding dnsSem).
	for i := 0; i < cap(h.engine.dnsTCPSem); i++ {
		h.engine.dnsTCPSem <- struct{}{}
	}
	released := false
	releaseAll := func() {
		if released {
			return
		}
		released = true
		for i := 0; i < cap(h.engine.dnsTCPSem); i++ {
			<-h.engine.dnsTCPSem
		}
	}
	defer releaseAll()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := h.dialTCP(ctx, DefaultDNSAddr, 53)
	if err == nil {
		_ = conn.Close()
		t.Fatal("TCP/53 dial succeeded while dnsTCPSem was saturated; expected RST/rejection")
	}

	// Once dnsTCPSem drains, TCP/53 must accept connections again.
	releaseAll()
	conn, err = h.dialTCP(ctx, DefaultDNSAddr, 53)
	if err != nil {
		t.Fatalf("TCP/53 dial after dnsTCPSem release failed: %v", err)
	}
	_ = conn.Close()
}

func TestEngineResetDirectUDPRecreatesSocketAndClearsDNSHealth(t *testing.T) {
	t.Parallel()

	srv1 := startObservedUDPEcho(t, "udp4", "127.0.0.1:0", "s1:")
	var listenCalls atomic.Int32

	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		UDPIdleTimeout: 30 * time.Second,
	})
	h.engine.listenDirectUDPFn = func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
		listenCalls.Add(1)
		return listenDirectUDP(ctx, network, protectFD)
	}

	// Seed a deprioritized DNS entry to verify ResetDirectUDP clears DNS health too.
	h.engine.SetUpstreamDNS("192.0.2.1:53,192.0.2.2:53")
	_, ep := h.engine.dns.effectiveUpstreamDNSServersWithEpoch()
	h.engine.dns.recordUpstreamOutcome(ep, "192.0.2.2:53", []string{"192.0.2.1:53"})
	if got := h.engine.dns.effectiveUpstreamDNSServers(); got[0] != "192.0.2.2:53" {
		t.Fatalf("pre-reset DNS order = %v, want 192.0.2.2:53 first", got)
	}

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	if _, err := client.WriteTo([]byte("before-roam"), srv1.addr); err != nil {
		t.Fatalf("WriteTo before roam: %v", err)
	}
	buf := make([]byte, 1024)
	n, _, err := client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom before roam: %v", err)
	}
	if string(buf[:n]) != "s1:before-roam" {
		t.Fatalf("before-roam reply = %q, want %q", string(buf[:n]), "s1:before-roam")
	}
	peer1 := <-srv1.lastPeer
	if st := h.engine.Stats(); st.ActiveUDP != 1 || st.TotalUDP != 1 {
		t.Fatalf("pre-reset Stats = %+v, want ActiveUDP=1 TotalUDP=1", st)
	}

	// Simulate physical network roam: ResetDirectUDP closes the old cone socket
	// and resets DNS deprioritization.
	h.engine.ResetDirectUDP()

	if got := h.engine.dns.effectiveUpstreamDNSServers(); got[0] != "192.0.2.1:53" {
		t.Fatalf("post-reset DNS order = %v, want original 192.0.2.1:53 restored", got)
	}
	eventually(t, 2*time.Second, "old direct UDP session closed", func() bool {
		return h.engine.Stats().ActiveUDP == 0 && len(h.engine.udpSem) == 0
	})

	// Next packet from the same client endpoint immediately binds a fresh UDP socket.
	if _, err := client.WriteTo([]byte("after-roam"), srv1.addr); err != nil {
		t.Fatalf("WriteTo after roam: %v", err)
	}
	n, _, err = client.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom after roam: %v", err)
	}
	if string(buf[:n]) != "s1:after-roam" {
		t.Fatalf("after-roam reply = %q, want %q", string(buf[:n]), "s1:after-roam")
	}
	peer2 := <-srv1.lastPeer
	if peer2.String() == peer1.String() {
		t.Fatalf("expected fresh UDP socket after ResetDirectUDP, still got %s", peer2)
	}
	if listenCalls.Load() < 2 {
		t.Fatalf("listenDirectUDPFn calls = %d, want >= 2", listenCalls.Load())
	}
	if st := h.engine.Stats(); st.ActiveUDP != 1 || st.TotalUDP != 2 {
		t.Fatalf("post-roam Stats = %+v, want ActiveUDP=1 TotalUDP=2", st)
	}
}

func TestEngineResetDirectUDPConcurrentRace(t *testing.T) {
	t.Parallel()

	srv := startObservedUDPEcho(t, "udp4", "127.0.0.1:0", "ok:")
	h := newTestHarness(t, Config{
		Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		UDPIdleTimeout: 10 * time.Second,
	})

	client := h.listenClientUDP4(t)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			_, _ = client.WriteTo([]byte("ping"), srv.addr)
			time.Sleep(time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			h.engine.ResetDirectUDP()
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()

	// Final reset must drain cleanly and allow a fresh packet through.
	h.engine.ResetDirectUDP()
	eventually(t, 2*time.Second, "udp sessions drained after stress", func() bool {
		return h.engine.Stats().ActiveUDP == 0 && len(h.engine.udpSem) == 0
	})

	if _, err := client.WriteTo([]byte("final"), srv.addr); err != nil {
		t.Fatalf("final WriteTo: %v", err)
	}
	buf := make([]byte, 1024)
	for {
		n, _, err := client.ReadFrom(buf)
		if err != nil {
			t.Fatalf("final ReadFrom: %v", err)
		}
		if string(buf[:n]) == "ok:final" {
			break
		}
	}
}
