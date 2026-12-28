//go:build !windows

package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	wgtun "golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/server"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/tun"
)

type e2eSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *e2eSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *e2eSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// e2ePipeTUN is an in-memory wireguard-go tun.Device bridged to a gVisor
// channel.Endpoint so e2e tests can drive a real tun.Engine without OS utun
// privileges.
type e2ePipeTUN struct {
	rxCh      chan []byte
	txCh      chan []byte
	events    chan wgtun.Event
	mtu       int
	closeOnce sync.Once
	closed    chan struct{}
}

func newE2EPipeTUN(mtu int) *e2ePipeTUN {
	return &e2ePipeTUN{
		rxCh:   make(chan []byte, 256),
		txCh:   make(chan []byte, 256),
		events: make(chan wgtun.Event, 1),
		mtu:    mtu,
		closed: make(chan struct{}),
	}
}

func (p *e2ePipeTUN) File() *os.File { return nil }

func (p *e2ePipeTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case <-p.closed:
		return 0, os.ErrClosed
	case pkt := <-p.rxCh:
		n := copy(bufs[0][offset:], pkt)
		sizes[0] = n
		return 1, nil
	}
}

func (p *e2ePipeTUN) Write(bufs [][]byte, offset int) (int, error) {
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

func (p *e2ePipeTUN) MTU() (int, error)          { return p.mtu, nil }
func (p *e2ePipeTUN) Name() (string, error)      { return "e2e-pipe-tun", nil }
func (p *e2ePipeTUN) Events() <-chan wgtun.Event { return p.events }
func (p *e2ePipeTUN) BatchSize() int             { return 1 }

func (p *e2ePipeTUN) Close() error {
	p.closeOnce.Do(func() {
		close(p.closed)
		close(p.events)
	})
	return nil
}

// e2eTUNClientStack wraps a client-side gVisor stack connected via a
// channel.Endpoint to an e2ePipeTUN feeding tun.Engine.
type e2eTUNClientStack struct {
	stack  *stack.Stack
	ep     *channel.Endpoint
	dev    *e2ePipeTUN
	cancel context.CancelFunc
	wg     sync.WaitGroup

	closeOnce sync.Once
}

func newE2ETUNClientStack(t *testing.T, dev *e2ePipeTUN, mtu int) *e2eTUNClientStack {
	t.Helper()

	s := stack.New(stack.Options{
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

	ep := channel.New(256, uint32(mtu), "")
	if err := s.CreateNIC(1, ep); err != nil {
		s.Close()
		t.Fatalf("client CreateNIC: %s", err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: netip.MustParsePrefix("10.0.0.2/24"),
	}, stack.AddressProperties{}); err != nil {
		s.Close()
		t.Fatalf("client AddProtocolAddress v4: %s", err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv6.ProtocolNumber,
		AddressWithPrefix: netip.MustParsePrefix("fd00::2/64"),
	}, stack.AddressProperties{}); err != nil {
		s.Close()
		t.Fatalf("client AddProtocolAddress v6: %s", err)
	}
	s.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: 1},
		{Destination: header.IPv6EmptySubnet, NIC: 1},
	})

	ctx, cancel := context.WithCancel(context.Background())
	cs := &e2eTUNClientStack{
		stack:  s,
		ep:     ep,
		dev:    dev,
		cancel: cancel,
	}

	// Client stack -> tun.Engine
	cs.wg.Add(1)
	go func() {
		defer cs.wg.Done()
		for {
			pkt := ep.ReadContext(ctx)
			if pkt == nil {
				return
			}
			raw := make([]byte, 0, pkt.Size())
			for _, slice := range pkt.AsSlices() {
				raw = append(raw, slice...)
			}
			pkt.DecRef()
			if len(raw) == 0 {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-dev.closed:
				return
			case dev.rxCh <- raw:
			}
		}
	}()

	// tun.Engine -> Client stack
	cs.wg.Add(1)
	go func() {
		defer cs.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-dev.closed:
				return
			case raw := <-dev.txCh:
				if len(raw) == 0 {
					continue
				}
				var proto tcpip.NetworkProtocolNumber
				switch header.IPVersion(raw) {
				case header.IPv4Version:
					proto = header.IPv4ProtocolNumber
				case header.IPv6Version:
					proto = header.IPv6ProtocolNumber
				default:
					continue
				}
				pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
					Payload: buffer.MakeWithData(raw),
				})
				ep.InjectInbound(proto, pkt)
				pkt.DecRef()
			}
		}
	}()

	return cs
}

func (cs *e2eTUNClientStack) Close() {
	cs.closeOnce.Do(func() {
		cs.cancel()
		cs.ep.Close()
		cs.stack.Close()
		cs.stack.Wait()
		_ = cs.dev.Close()
		cs.wg.Wait()
	})
}

func (cs *e2eTUNClientStack) dialTCP(ctx context.Context, ip netip.Addr, port uint16) (*gonet.TCPConn, error) {
	addr := tcpip.FullAddress{
		NIC:  1,
		Addr: tcpip.AddrFromSlice(ip.AsSlice()),
		Port: port,
	}
	proto := ipv4.ProtocolNumber
	if ip.Is6() {
		proto = ipv6.ProtocolNumber
	}
	return gonet.DialContextTCP(ctx, cs.stack, addr, proto)
}

func (cs *e2eTUNClientStack) dialUDP(ip netip.Addr, port uint16) (*gonet.UDPConn, error) {
	raddr := &tcpip.FullAddress{
		NIC:  1,
		Addr: tcpip.AddrFromSlice(ip.AsSlice()),
		Port: port,
	}
	proto := ipv4.ProtocolNumber
	if ip.Is6() {
		proto = ipv6.ProtocolNumber
	}
	return gonet.DialUDP(cs.stack, nil, raddr, proto)
}

func (cs *e2eTUNClientStack) queryDNS(t *testing.T, domain string, qtype dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	conn, err := cs.dialUDP(tun.DefaultDNSAddr, 53)
	if err != nil {
		t.Fatalf("dialUDP DNS: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	name := domain
	if !strings.HasSuffix(name, ".") {
		name += "."
	}
	dnsName, err := dnsmessage.NewName(name)
	if err != nil {
		t.Fatalf("dnsmessage.NewName(%q): %v", name, err)
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:               0x4242,
		RecursionDesired: true,
	})
	if err := b.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := b.Question(dnsmessage.Question{
		Name:  dnsName,
		Type:  qtype,
		Class: dnsmessage.ClassINET,
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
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
	if len(msg.Answers) == 0 {
		t.Fatalf("DNS response for %q (%v) has 0 answers (rcode=%v)", domain, qtype, msg.Header.RCode)
	}
	return msg
}

func (cs *e2eTUNClientStack) queryDNSA(t *testing.T, domain string) netip.Addr {
	t.Helper()
	msg := cs.queryDNS(t, domain, dnsmessage.TypeA)
	a, ok := msg.Answers[0].Body.(*dnsmessage.AResource)
	if !ok {
		t.Fatalf("DNS A answer for %q is %T, want *dnsmessage.AResource", domain, msg.Answers[0].Body)
	}
	return netip.AddrFrom4(a.A)
}

func (cs *e2eTUNClientStack) queryDNSAAAA(t *testing.T, domain string) netip.Addr {
	t.Helper()
	msg := cs.queryDNS(t, domain, dnsmessage.TypeAAAA)
	aaaa, ok := msg.Answers[0].Body.(*dnsmessage.AAAAResource)
	if !ok {
		t.Fatalf("DNS AAAA answer for %q is %T, want *dnsmessage.AAAAResource", domain, msg.Answers[0].Body)
	}
	return netip.AddrFrom16(aaaa.AAAA)
}

func startE2ETCPEcho(t *testing.T, network, addr string) (string, func()) {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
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
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func startE2EUDPEchoV6(t *testing.T) (*net.UDPAddr, func()) {
	t.Helper()
	pc, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, raddr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteToUDP(buf[:n], raddr)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr), func() { _ = pc.Close() }
}

func startE2EMockUpstreamDNS(t *testing.T, answerV4 [4]byte, answerV6 [16]byte) (string, func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := pc.ReadFrom(buf)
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
			b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
				ID:                 hdr.ID,
				Response:           true,
				RecursionDesired:   hdr.RecursionDesired,
				RecursionAvailable: true,
			})
			if err := b.StartQuestions(); err != nil {
				continue
			}
			if err := b.Question(q); err != nil {
				continue
			}
			if err := b.StartAnswers(); err != nil {
				continue
			}
			switch q.Type {
			case dnsmessage.TypeA:
				if err := b.AResource(dnsmessage.ResourceHeader{
					Name:  q.Name,
					Type:  dnsmessage.TypeA,
					Class: dnsmessage.ClassINET,
					TTL:   60,
				}, dnsmessage.AResource{A: answerV4}); err != nil {
					continue
				}
			case dnsmessage.TypeAAAA:
				if err := b.AAAAResource(dnsmessage.ResourceHeader{
					Name:  q.Name,
					Type:  dnsmessage.TypeAAAA,
					Class: dnsmessage.ClassINET,
					TTL:   60,
				}, dnsmessage.AAAAResource{AAAA: answerV6}); err != nil {
					continue
				}
			}
			resp, err := b.Finish()
			if err != nil {
				continue
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	return pc.LocalAddr().String(), func() { _ = pc.Close() }
}

func TestE2ETUNExitTCPUDPAndDirectFallback(t *testing.T) {
	t.Parallel()

	m := newDirectMesh(t, server.Config{})

	// Local echo servers backing the real exit node's outbound DialTCP/ListenUDP.
	exitTCPEchoAddr, stopExitTCPEcho := startE2ETCPEcho(t, "tcp4", "127.0.0.1:0")
	defer stopExitTCPEcho()
	exitUDPEchoAddr, stopExitUDPEcho := startE2EUDPEcho(t)
	defer stopExitUDPEcho()

	// Local IPv6 loopback (::1) echo servers for the Direct fallback phase after
	// exitClient.Clear(). Using ::1 (which is NOT in eng.bypassIPs, unlike
	// 127.0.0.1 from DirectHosts/relayAddr) ensures TCP and UDP genuinely
	// traverse router.Match -> ActionExit && !exitActive() -> ActionDirect.
	directTCPEchoAddr, stopDirectTCPEcho := startE2ETCPEcho(t, "tcp6", "[::1]:0")
	defer stopDirectTCPEcho()
	directUDPEchoAddr, stopDirectUDPEcho := startE2EUDPEchoV6(t)
	defer stopDirectUDPEcho()

	// Mock direct upstream DNS returning 127.0.0.1 (A) and ::1 (AAAA) for
	// ActionDirect lookups.
	upstreamDNSAddr, stopUpstreamDNS := startE2EMockUpstreamDNS(t, [4]byte{127, 0, 0, 1}, netip.MustParseAddr("::1").As16())
	defer stopUpstreamDNS()

	publicIP := netip.MustParseAddr("93.184.216.34")
	publicUDPAddr := &net.UDPAddr{IP: net.IPv4(93, 184, 216, 34), Port: 5353}

	var exitTCPHits atomic.Int32
	var exitUDPHits atomic.Int32
	exitSrv := &exit.Server{
		LookupIP: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{publicIP}, nil
		},
		DialTCP: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			exitTCPHits.Add(1)
			var d net.Dialer
			return d.DialContext(ctx, "tcp4", exitTCPEchoAddr)
		},
		ListenUDP: func() (net.PacketConn, error) {
			exitUDPHits.Add(1)
			pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return nil, err
			}
			return &e2eRedirectUDPConn{
				UDPConn:    pc,
				echoAddr:   exitUDPEchoAddr,
				reportAddr: publicUDPAddr,
			}, nil
		},
	}

	target := m.addRoomNode(t, "exit-tun")
	m.startExitRoomNode(t, target, exitSrv)

	callerSigner := loadSSHSigner(t, m.adminKey)
	relayAddr := fmt.Sprintf("127.0.0.1:%d", m.holderPort)

	var logBuf e2eSyncBuffer
	var engPtr atomic.Pointer[tun.Engine]
	var bypassMu sync.Mutex
	reportedBypassIPs := make(map[netip.Addr]struct{})
	protectFD := func(int) error { return nil }

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Mirror cmd/libtunn/internal/tunsession/session.go wiring:
	// tnet.Client + exit.Client + tun.Engine sharing SocketControl, Resolver,
	// ResolveDirect, OnBypassIP, and Log.
	tnetClient, err := tnet.Open(ctx, tnet.Config{
		Relay:         relayAddr,
		Signer:        callerSigner,
		SocketControl: tun.ProtectControl(protectFD),
		Resolver: func() *net.Resolver {
			if eng := engPtr.Load(); eng != nil {
				return eng.DirectResolver()
			}
			return nil
		},
		ResolveDirect: func(ctx context.Context, host string) (netip.Addr, error) {
			if eng := engPtr.Load(); eng != nil {
				return eng.ResolveDirectIP(ctx, host)
			}
			return netip.Addr{}, errors.New("tun: engine unavailable")
		},
		OnBypassIP: func(ip netip.Addr) {
			if ip.IsValid() {
				bypassMu.Lock()
				reportedBypassIPs[ip.Unmap()] = struct{}{}
				bypassMu.Unlock()
			}
			if eng := engPtr.Load(); eng != nil {
				eng.AddBypassIP(ip)
			}
		},
		Logf: func(format string, args ...any) {
			_, _ = fmt.Fprintf(&logBuf, format+"\n", args...)
		},
	})
	if err != nil {
		t.Fatalf("tnet.Open: %v", err)
	}
	var cleanedUp bool
	defer func() {
		if !cleanedUp {
			_ = tnetClient.Close()
		}
	}()

	nodes, err := tnetClient.Nodes(ctx)
	if err != nil {
		t.Fatalf("tnetClient.Nodes: %v", err)
	}
	var exitHostKey string
	for _, n := range nodes {
		if n.Name == "exit-tun" {
			exitHostKey = n.HostKey
			break
		}
	}
	if exitHostKey == "" {
		t.Fatalf("exit-tun node missing host key in Nodes(): %+v", nodes)
	}

	exitClient := exit.NewClient(exit.ClientConfig{
		Dial:           tnetClient.DialExit,
		PeerRelayDial:  tnetClient.DialExitPeerRelay,
		DirectDial:     tnetClient.DialExitDirect,
		DegradedRelays: tnetClient.ExitDegradedRelays(),
		OnReset:        tnetClient.ClearExitDegraded,
		Log:            &logBuf,
	})
	defer func() {
		if !cleanedUp {
			_ = exitClient.Close()
		}
	}()

	dev := newE2EPipeTUN(tun.DefaultMTU)
	clientStack := newE2ETUNClientStack(t, dev, tun.DefaultMTU)
	defer func() {
		if !cleanedUp {
			clientStack.Close()
		}
	}()

	router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
	eng, err := tun.Start(tun.Config{
		Device:         dev,
		MTU:            tun.DefaultMTU,
		UpstreamDNS:    upstreamDNSAddr,
		ProtectFD:      protectFD,
		Router:         router,
		Exit:           exitClient,
		DirectHosts:    []string{relayAddr},
		UDPIdleTimeout: 5 * time.Second,
		Log:            &logBuf,
	})
	if err != nil {
		t.Fatalf("tun.Start: %v", err)
	}
	engPtr.Store(eng)
	defer func() {
		if !cleanedUp {
			_ = eng.Close()
		}
	}()

	// Select the real exit node (connect-on-select over real directMesh).
	status, err := exitClient.Select(ctx, exit.ExitNode{
		Name:    "exit-tun",
		HostKey: exitHostKey,
	})
	if err != nil {
		t.Fatalf("exitClient.Select(exit-tun): %v", err)
	}
	if status != exit.StatusDirect && status != exit.StatusDirectWAN {
		t.Fatalf("exitClient.Select status = %q, want direct or direct-wan", status)
	}

	// 1. Fake-IP DNS + real Exit TCP & UDP round-trip.
	fakeIP := clientStack.queryDNSA(t, "echo.example.com")
	if !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
		t.Fatalf("Fake-IP %v not in %v", fakeIP, tun.DefaultFakeIPPrefix)
	}
	if fakeIP == tun.DefaultLocalAddr {
		t.Fatalf("Fake-IP collided with TUN LocalAddr %v", tun.DefaultLocalAddr)
	}
	if fakeIP == tun.DefaultDNSAddr {
		t.Fatalf("Fake-IP collided with TUN DNSAddr %v", tun.DefaultDNSAddr)
	}

	// Real Exit TCP echo through <fakeIP>:80 -> tun.Engine -> exit.Client -> exit.Server.
	tcpConn, err := clientStack.dialTCP(ctx, fakeIP, 80)
	if err != nil {
		t.Fatalf("clientStack.dialTCP(%v:80): %v", fakeIP, err)
	}
	_ = tcpConn.SetDeadline(time.Now().Add(10 * time.Second))
	tcpMsg := []byte("hello-tun-exit-tcp")
	if _, err := tcpConn.Write(tcpMsg); err != nil {
		t.Fatalf("tcpConn.Write: %v", err)
	}
	if err := tcpConn.CloseWrite(); err != nil {
		t.Fatalf("tcpConn.CloseWrite: %v", err)
	}
	gotTCP, err := io.ReadAll(tcpConn)
	_ = tcpConn.Close()
	if err != nil {
		t.Fatalf("tcpConn ReadAll: %v", err)
	}
	if !bytes.Equal(gotTCP, tcpMsg) {
		t.Fatalf("exit TCP echo = %q, want %q", gotTCP, tcpMsg)
	}
	if hits := exitTCPHits.Load(); hits != 1 {
		t.Fatalf("exitSrv.DialTCP hits = %d, want 1", hits)
	}

	// Real Exit UDP echo through <fakeIP>:5353 -> tun.Engine -> exit.Client -> exit.Server.
	udpConn, err := clientStack.dialUDP(fakeIP, 5353)
	if err != nil {
		t.Fatalf("clientStack.dialUDP(%v:5353): %v", fakeIP, err)
	}
	_ = udpConn.SetDeadline(time.Now().Add(10 * time.Second))
	udpMsg := []byte("hello-tun-exit-udp")
	if _, err := udpConn.Write(udpMsg); err != nil {
		t.Fatalf("udpConn.Write: %v", err)
	}
	udpBuf := make([]byte, 1024)
	n, err := udpConn.Read(udpBuf)
	_ = udpConn.Close()
	if err != nil {
		t.Fatalf("udpConn.Read: %v", err)
	}
	if !bytes.Equal(udpBuf[:n], udpMsg) {
		t.Fatalf("exit UDP echo = %q, want %q", udpBuf[:n], udpMsg)
	}
	if hits := exitUDPHits.Load(); hits != 1 {
		t.Fatalf("exitSrv.ListenUDP hits = %d, want 1", hits)
	}

	// 2. Anti-loopback bypass: the active exit's own RemoteIP must be bypassed
	// in tun.Engine (the engine consults the active exit's RemoteIP
	// dynamically), but the direct exit RemoteIP must NOT be pinned through
	// tnet.Config.OnBypassIP — only tunnel endpoints (central relay, external
	// peer-relay host) are reported there, so a direct exit's IP is never
	// permanently bypassed after the session moves elsewhere. Distinct
	// Exit.RemoteIP() vs DirectHosts isolation is unit-tested in
	// internal/tun.TestIsBypassIPDirectHostsAndExitRemoteIP because directMesh
	// uses loopback for both the relay and the local exit node.
	activeRemoteIP := exitClient.RemoteIP()
	if !activeRemoteIP.IsValid() {
		t.Fatal("exitClient.RemoteIP() is invalid while exit is active")
	}
	bypassMu.Lock()
	_, reported := reportedBypassIPs[activeRemoteIP.Unmap()]
	bypassMu.Unlock()
	if reported {
		t.Fatalf("active exit RemoteIP %v must not be pinned via tnet.Config.OnBypassIP", activeRemoteIP)
	}
	if !eng.IsBypassIP(activeRemoteIP) {
		t.Fatalf("eng.IsBypassIP(%v) = false, want true for active exit RemoteIP", activeRemoteIP)
	}
	if !eng.IsBypassIP(netip.MustParseAddr("127.0.0.1")) {
		t.Fatal("eng.IsBypassIP(127.0.0.1) = false, want true for configured relay host")
	}

	// 3. Clear Exit -> Direct Fallback while policy remains ModeAll (ActionExit).
	exitClient.Clear()
	if got := eng.Policy(); got.Mode != exitroute.ModeAll {
		t.Fatalf("engine policy = %+v, want ModeAll", got)
	}

	// With exit cleared, an ActionExit domain must bypass Fake-IP allocation and
	// resolve via UpstreamDNS directly to ::1 (which is NOT in eng.bypassIPs,
	// so TCP/UDP must traverse router.Match -> ActionExit && !exitActive()).
	directIP := clientStack.queryDNSAAAA(t, "fallback.example.com")
	if tun.DefaultFakeIPPrefix.Contains(directIP) {
		t.Fatalf("DNS after exitClient.Clear() returned Fake-IP %v, want direct IP ::1", directIP)
	}
	if directIP != netip.MustParseAddr("::1") {
		t.Fatalf("DNS after exitClient.Clear() = %v, want ::1", directIP)
	}
	if eng.IsBypassIP(directIP) {
		t.Fatalf("eng.IsBypassIP(%v) = true, want false so direct fallback does not short-circuit through bypassIPs", directIP)
	}

	// Direct TCP echo succeeds without touching exitSrv.
	directTCPAP := netip.MustParseAddrPort(directTCPEchoAddr)
	directTCPConn, err := clientStack.dialTCP(ctx, directIP, directTCPAP.Port())
	if err != nil {
		t.Fatalf("direct fallback dialTCP(%v:%d): %v", directIP, directTCPAP.Port(), err)
	}
	_ = directTCPConn.SetDeadline(time.Now().Add(5 * time.Second))
	directTCPMsg := []byte("hello-direct-fallback-tcp")
	if _, err := directTCPConn.Write(directTCPMsg); err != nil {
		t.Fatalf("directTCPConn.Write: %v", err)
	}
	if err := directTCPConn.CloseWrite(); err != nil {
		t.Fatalf("directTCPConn.CloseWrite: %v", err)
	}
	gotDirectTCP, err := io.ReadAll(directTCPConn)
	_ = directTCPConn.Close()
	if err != nil {
		t.Fatalf("directTCPConn ReadAll: %v", err)
	}
	if !bytes.Equal(gotDirectTCP, directTCPMsg) {
		t.Fatalf("direct fallback TCP echo = %q, want %q", gotDirectTCP, directTCPMsg)
	}

	// Direct UDP echo succeeds without touching exitSrv.
	directUDPAP := directUDPEchoAddr.AddrPort()
	directUDPConn, err := clientStack.dialUDP(directIP, directUDPAP.Port())
	if err != nil {
		t.Fatalf("direct fallback dialUDP(%v:%d): %v", directIP, directUDPAP.Port(), err)
	}
	_ = directUDPConn.SetDeadline(time.Now().Add(5 * time.Second))
	directUDPMsg := []byte("hello-direct-fallback-udp")
	if _, err := directUDPConn.Write(directUDPMsg); err != nil {
		t.Fatalf("directUDPConn.Write: %v", err)
	}
	n, err = directUDPConn.Read(udpBuf)
	_ = directUDPConn.Close()
	if err != nil {
		t.Fatalf("directUDPConn.Read: %v", err)
	}
	if !bytes.Equal(udpBuf[:n], directUDPMsg) {
		t.Fatalf("direct fallback UDP echo = %q, want %q", udpBuf[:n], directUDPMsg)
	}
	if hits := exitTCPHits.Load(); hits != 1 {
		t.Fatalf("exitSrv.DialTCP hits after direct fallback = %d, want 1", hits)
	}
	if hits := exitUDPHits.Load(); hits != 1 {
		t.Fatalf("exitSrv.ListenUDP hits after direct fallback = %d, want 1", hits)
	}

	// 4. Clean shutdown (no races or hangs).
	cleanedUp = true
	clientStack.Close()
	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}
	if err := exitClient.Close(); err != nil {
		t.Fatalf("exitClient.Close: %v", err)
	}
	if err := tnetClient.Close(); err != nil {
		t.Fatalf("tnetClient.Close: %v", err)
	}

	// 5. End-to-end Debug Logging: shared buffer captured real tun: and exit: lines.
	logs := logBuf.String()
	if !strings.Contains(logs, "tun: started") {
		t.Fatalf("log buffer missing 'tun: started':\n%s", logs)
	}
	if !strings.Contains(logs, "tun: stopped") {
		t.Fatalf("log buffer missing 'tun: stopped':\n%s", logs)
	}
	if !strings.Contains(logs, "exit: select node=exit-tun") {
		t.Fatalf("log buffer missing 'exit: select node=exit-tun':\n%s", logs)
	}
	if !strings.Contains(logs, "exit: cleared node=exit-tun") {
		t.Fatalf("log buffer missing 'exit: cleared node=exit-tun':\n%s", logs)
	}
}
