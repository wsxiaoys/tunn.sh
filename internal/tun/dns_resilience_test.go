package tun

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"

	"tunn.sh/internal/exitroute"
)

func buildRawDNSQuery(t *testing.T, id uint16, domain string, qtype dnsmessage.Type) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:               id,
		RecursionDesired: true,
	})
	if err := b.StartQuestions(); err != nil {
		t.Fatalf("StartQuestions: %v", err)
	}
	if err := b.Question(dnsmessage.Question{
		Name:  dnsmessage.MustNewName(domain + "."),
		Type:  qtype,
		Class: dnsmessage.ClassINET,
	}); err != nil {
		t.Fatalf("Question: %v", err)
	}
	raw, err := b.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return raw
}

func startBlackholeUDP(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen blackhole udp4: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	var hits atomic.Int32
	go func() {
		buf := make([]byte, 4096)
		for {
			_, _, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			hits.Add(1)
		}
	}()
	return pc.LocalAddr().String(), &hits
}

func startBlackholeTCP(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen blackhole tcp4: %v", err)
	}
	var (
		mu    sync.Mutex
		conns []net.Conn
		hits  atomic.Int32
	)
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			// Read request and stall indefinitely without replying.
			go func(conn net.Conn) {
				_, _ = readDNSMessageTCP(conn)
				<-t.Context().Done()
			}(c)
		}
	}()
	return ln.Addr().String(), &hits
}

func startLossyMockUpstreamDNS(t *testing.T, network, listenAddr string, dropFirst int32, answerIP [4]byte) (string, *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenPacket(network, listenAddr)
	if err != nil {
		t.Fatalf("listen %s %s: %v", network, listenAddr, err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	var hits atomic.Int32
	go func() {
		buf := make([]byte, 4096)
		for {
			n, raddr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			c := hits.Add(1)
			if c <= dropFirst {
				continue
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
			var resp []byte
			if q.Type == dnsmessage.TypeA {
				resp, err = buildAResponse(hdr, q, answerIP, 60)
			} else {
				resp, err = buildEmptyDNSResponse(hdr, q, true, dnsmessage.RCodeSuccess)
			}
			if err != nil {
				continue
			}
			_, _ = pc.WriteTo(resp, raddr)
		}
	}()
	return pc.LocalAddr().String(), &hits
}

func queryDNSTCPOnConn(t *testing.T, conn net.Conn, domain string, qtype dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	raw := buildRawDNSQuery(t, 0x2233, domain, qtype)
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetDeadline: %v", err)
	}
	if err := writeDNSMessageTCP(conn, raw); err != nil {
		t.Fatalf("writeDNSMessageTCP: %v", err)
	}
	resp, err := readDNSMessageTCP(conn)
	if err != nil {
		t.Fatalf("readDNSMessageTCP: %v", err)
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(resp); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	return msg
}

func TestDNSFakeIPIsolatedFromStalledUpstream(t *testing.T) {
	t.Parallel()

	t.Run("stalled_64_udp_direct_queries", func(t *testing.T) {
		t.Parallel()
		blackholeAddr, _ := startBlackholeUDP(t)
		router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
		router.SetDirectHosts([]string{"direct-stall.example"})

		h := newTestHarness(t, Config{
			Router:      router,
			Exit:        &mockExitDialer{},
			UpstreamDNS: blackholeAddr,
		})

		// Fire 64 ActionDirect UDP/53 queries that stall on the blackhole upstream
		// so all 64 slots in e.dnsSem are occupied.
		for i := 0; i < cap(h.engine.dnsSem); i++ {
			uconn, err := gonet.DialUDP(h.clientStack, nil, &tcpip.FullAddress{
				NIC:  defaultNICID,
				Addr: tcpip.AddrFromSlice(DefaultDNSAddr.AsSlice()),
				Port: 53,
			}, ipv4.ProtocolNumber)
			if err != nil {
				t.Fatalf("DialUDP %d: %v", i, err)
			}
			t.Cleanup(func() { _ = uconn.Close() })
			raw := buildRawDNSQuery(t, uint16(1000+i), "direct-stall.example", dnsmessage.TypeA)
			if _, err := uconn.Write(raw); err != nil {
				t.Fatalf("Write UDP DNS %d: %v", i, err)
			}
		}

		// Wait until dnsSem is completely saturated.
		eventually(t, 2*time.Second, "dnsSem saturated", func() bool {
			return len(h.engine.dnsSem) == cap(h.engine.dnsSem)
		})

		// ActionExit and ActionNode Fake-IP queries over both UDP/53 and TCP/53
		// must succeed immediately without touching dnsSem.
		for _, domain := range []string{"exit-target.example.com", "gpu.tunn"} {
			msg := h.queryDNSUDP(t, domain, dnsmessage.TypeA)
			if msg.RCode != dnsmessage.RCodeSuccess || len(msg.Answers) != 1 {
				t.Fatalf("UDP Fake-IP query %s failed while dnsSem saturated: rcode=%v answers=%d", domain, msg.RCode, len(msg.Answers))
			}
			ip := netip.AddrFrom4(msg.Answers[0].Body.(*dnsmessage.AResource).A)
			if !DefaultFakeIPPrefix.Contains(ip) {
				t.Fatalf("UDP Fake-IP %s = %s, want inside %s", domain, ip, DefaultFakeIPPrefix)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		tcpConn, err := h.dialTCP(ctx, DefaultDNSAddr, 53)
		if err != nil {
			t.Fatalf("dialTCP/53 while dnsSem saturated: %v", err)
		}
		defer tcpConn.Close()
		for _, domain := range []string{"tcp-exit.example.com", "mac-mini.tunn"} {
			msg := queryDNSTCPOnConn(t, tcpConn, domain, dnsmessage.TypeA)
			if msg.RCode != dnsmessage.RCodeSuccess || len(msg.Answers) != 1 {
				t.Fatalf("TCP Fake-IP query %s failed while dnsSem saturated: rcode=%v answers=%d", domain, msg.RCode, len(msg.Answers))
			}
		}
	})

	t.Run("stalled_64_tcp_direct_queries", func(t *testing.T) {
		t.Parallel()
		blackholeAddr, _ := startBlackholeTCP(t)
		router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
		router.SetDirectHosts([]string{"direct-tcp-stall.example"})

		h := newTestHarness(t, Config{
			Router:      router,
			Exit:        &mockExitDialer{},
			UpstreamDNS: blackholeAddr,
		})

		// Open 64 TCP/53 connections and send a stalled ActionDirect query on each.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for i := 0; i < cap(h.engine.dnsSem); i++ {
			c, err := h.dialTCP(ctx, DefaultDNSAddr, 53)
			if err != nil {
				t.Fatalf("dialTCP %d: %v", i, err)
			}
			t.Cleanup(func() { _ = c.Close() })
			raw := buildRawDNSQuery(t, uint16(2000+i), "direct-tcp-stall.example", dnsmessage.TypeA)
			if err := writeDNSMessageTCP(c, raw); err != nil {
				t.Fatalf("writeDNSMessageTCP %d: %v", i, err)
			}
		}

		eventually(t, 2*time.Second, "dnsSem saturated", func() bool {
			return len(h.engine.dnsSem) == cap(h.engine.dnsSem)
		})

		// Both UDP/53 and a 65th TCP/53 connection must still serve Fake-IPs immediately.
		msg := h.queryDNSUDP(t, "after-tcp-stall.example.com", dnsmessage.TypeA)
		if msg.RCode != dnsmessage.RCodeSuccess || len(msg.Answers) != 1 {
			t.Fatalf("UDP Fake-IP failed while TCP dnsSem saturated: rcode=%v", msg.RCode)
		}
		c65, err := h.dialTCP(ctx, DefaultDNSAddr, 53)
		if err != nil {
			t.Fatalf("65th TCP/53 dial failed while dnsSem saturated: %v", err)
		}
		defer c65.Close()
		tcpMsg := queryDNSTCPOnConn(t, c65, "node65.tunn", dnsmessage.TypeA)
		if tcpMsg.RCode != dnsmessage.RCodeSuccess || len(tcpMsg.Answers) != 1 {
			t.Fatalf("65th TCP/53 Fake-IP failed: rcode=%v", tcpMsg.RCode)
		}
	})
}

func TestDNSTCPIdleConnectionsDoNotHoldUpstreamSem(t *testing.T) {
	t.Parallel()

	realIP := [4]byte{203, 0, 113, 77}
	upstreamAddr, _ := startMockUpstreamDNS(t, realIP)
	router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
	router.SetDirectHosts([]string{"direct-ok.example"})

	h := newTestHarness(t, Config{
		Router:      router,
		Exit:        &mockExitDialer{},
		UpstreamDNS: upstreamAddr,
	})

	// Open 64 TCP/53 connections, issue a local Fake-IP query on each, and leave
	// them idle (blocked on dnsTCPIdleWait reads).
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for i := 0; i < cap(h.engine.dnsSem); i++ {
		c, err := h.dialTCP(ctx, DefaultDNSAddr, 53)
		if err != nil {
			t.Fatalf("dialTCP %d: %v", i, err)
		}
		t.Cleanup(func() { _ = c.Close() })
		msg := queryDNSTCPOnConn(t, c, "idle-conn.tunn", dnsmessage.TypeA)
		if msg.RCode != dnsmessage.RCodeSuccess || len(msg.Answers) != 1 {
			t.Fatalf("idle conn %d Fake-IP failed: rcode=%v", i, msg.RCode)
		}
	}

	if got := len(h.engine.dnsSem); got != 0 {
		t.Fatalf("64 idle TCP/53 connections hold %d dnsSem slots, want 0", got)
	}

	// ActionDirect UDP/53 query must succeed immediately.
	msg := h.queryDNSUDP(t, "direct-ok.example", dnsmessage.TypeA)
	if msg.RCode != dnsmessage.RCodeSuccess || len(msg.Answers) != 1 {
		t.Fatalf("ActionDirect UDP query failed with 64 idle TCP/53 conns: rcode=%v", msg.RCode)
	}
	if got := msg.Answers[0].Body.(*dnsmessage.AResource).A; got != realIP {
		t.Fatalf("ActionDirect answer = %v, want %v", got, realIP)
	}
}

func TestForwardUpstreamUDPRetryOnDroppedFirstPacket(t *testing.T) {
	t.Parallel()

	wantIP := [4]byte{198, 51, 100, 42}
	srvAddr, hits := startLossyMockUpstreamDNS(t, "udp4", "127.0.0.1:0", 1, wantIP)

	h := &dnsHandler{
		upstreamDNS: srvAddr,
	}
	raw := buildRawDNSQuery(t, 0x7788, "lossy.example", dnsmessage.TypeA)

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := h.forwardUpstreamUDP(ctx, raw)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("forwardUpstreamUDP failed after dropped first packet: %v", err)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("forwardUpstreamUDP took %v, want bounded retry within ~1s", elapsed)
	}
	if hits.Load() < 2 {
		t.Fatalf("upstream hits = %d, want >= 2", hits.Load())
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(resp); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if len(msg.Answers) != 1 || msg.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
		t.Fatalf("unexpected DNS answer: %+v", msg.Answers)
	}
}

func TestForwardUpstreamUDPFallsBackToIPv6Secondary(t *testing.T) {
	t.Parallel()

	wantIP := [4]byte{203, 0, 113, 99}

	t.Run("immediate_failover_on_ipv4_enetunreach", func(t *testing.T) {
		t.Parallel()
		v6Addr, v6Hits := startLossyMockUpstreamDNS(t, "udp6", "[::1]:0", 0, wantIP)
		h := &dnsHandler{
			upstreamDNS: "192.0.2.1:53," + v6Addr,
			listenDirectUDPFn: func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
				if network == "udp4" {
					return nil, syscall.ENETUNREACH
				}
				return listenDirectUDP(ctx, network, protectFD)
			},
		}
		raw := buildRawDNSQuery(t, 0x3344, "v6-failover.example", dnsmessage.TypeA)
		start := time.Now()
		resp, err := h.forwardUpstreamUDP(context.Background(), raw)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("forwardUpstreamUDP failed on IPv4 ENETUNREACH -> IPv6: %v", err)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("immediate failover took %v, want < 300ms (no hedge stall)", elapsed)
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(resp); err != nil {
			t.Fatalf("Unpack: %v", err)
		}
		if len(msg.Answers) != 1 || msg.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
			t.Fatalf("unexpected answer: %+v", msg.Answers)
		}
		if v6Hits.Load() < 1 {
			t.Fatalf("expected IPv6 mock upstream to serve query, hits=%d", v6Hits.Load())
		}
	})

	t.Run("hedged_failover_on_blackholed_ipv4", func(t *testing.T) {
		t.Parallel()
		v6Addr, v6Hits := startLossyMockUpstreamDNS(t, "udp6", "[::1]:0", 0, wantIP)
		blackholeV4, _ := startBlackholeUDP(t)
		h := &dnsHandler{
			upstreamDNS: blackholeV4 + "," + v6Addr,
		}
		raw := buildRawDNSQuery(t, 0x5566, "v6-hedge.example", dnsmessage.TypeA)
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		resp, err := h.forwardUpstreamUDP(ctx, raw)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("forwardUpstreamUDP hedge to IPv6 failed: %v", err)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("hedged IPv6 fallback took %v, want ~500ms-1s", elapsed)
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(resp); err != nil {
			t.Fatalf("Unpack: %v", err)
		}
		if len(msg.Answers) != 1 || msg.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
			t.Fatalf("unexpected answer: %+v", msg.Answers)
		}
		if v6Hits.Load() < 1 {
			t.Fatalf("expected IPv6 mock upstream to serve query, hits=%d", v6Hits.Load())
		}
	})
}

func TestDirectResolverUsesDualStackFallbackAndRetry(t *testing.T) {
	t.Parallel()

	wantIP := [4]byte{198, 51, 100, 88}
	v6Addr, _ := startLossyMockUpstreamDNS(t, "udp6", "[::1]:0", 1, wantIP)
	blackholeV4, _ := startBlackholeUDP(t)

	dev, peer := newPipeTUNPair(DefaultMTU)
	defer peer.Close()

	eng, err := Start(Config{
		Device:      dev,
		UpstreamDNS: blackholeV4 + "," + v6Addr,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Close()

	// Even when the primary IPv4 server blackholes AND the IPv6 secondary drops
	// its first packet, DirectResolver uses the same dual-stack hedging + retry.
	eng.dns.udpHedgeInterval = 150 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addrs, err := eng.DirectResolver().LookupNetIP(ctx, "ip4", "relay.example")
	if err != nil {
		t.Fatalf("DirectResolver.LookupNetIP failed: %v", err)
	}
	want := netip.AddrFrom4(wantIP)
	if !slices.Contains(addrs, want) {
		t.Fatalf("DirectResolver returned %v, want %s", addrs, want)
	}
}

func TestEffectiveUpstreamDNSServersDualStackAndLoopFilter(t *testing.T) {
	t.Parallel()

	router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
	h := &dnsHandler{
		router:    router,
		dnsAddr:   DefaultDNSAddr,
		localAddr: DefaultLocalAddr,
	}

	gotAll := h.effectiveUpstreamDNSServers()
	if !slices.Contains(gotAll, DefaultUpstreamDNS) || !slices.Contains(gotAll, DefaultUpstreamDNSV6) {
		t.Fatalf("ModeAll defaults = %v, want both %s and %s", gotAll, DefaultUpstreamDNS, DefaultUpstreamDNSV6)
	}

	router.SetPolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
	gotCN := h.effectiveUpstreamDNSServers()
	if !slices.Contains(gotCN, DefaultCNUpstreamDNS) || !slices.Contains(gotCN, DefaultCNUpstreamDNSV6) {
		t.Fatalf("bypass:86 defaults = %v, want both %s and %s", gotCN, DefaultCNUpstreamDNS, DefaultCNUpstreamDNSV6)
	}

	// System DNS list with TUN loop IPs filtered out and "default" expanded dynamically.
	sys := &dnsHandler{
		router:      router,
		dnsAddr:     DefaultDNSAddr,
		localAddr:   DefaultLocalAddr,
		upstreamDNS: "198.18.0.1, 198.18.0.2:53, 0.0.0.0:53, 192.168.1.1, 2001:db8::53, default",
	}
	gotSys := sys.effectiveUpstreamDNSServers()
	if len(gotSys) < 4 || gotSys[0] != "192.168.1.1:53" || gotSys[1] != "[2001:db8::53]:53" {
		t.Fatalf("system + default = %v, want 192.168.1.1:53 and [2001:db8::53]:53 first", gotSys)
	}
	if !slices.Contains(gotSys, DefaultCNUpstreamDNS) || !slices.Contains(gotSys, DefaultCNUpstreamDNSV6) {
		t.Fatalf("system + default under bypass:86 = %v, want CN dual-stack fallbacks", gotSys)
	}
	for _, s := range gotSys {
		if s == "198.18.0.1:53" || s == "198.18.0.2:53" || s == "0.0.0.0:53" {
			t.Fatalf("loop/unspecified IP leaked into upstream list: %v", gotSys)
		}
	}

	// Only TUN virtual DNS IP configured -> falls back cleanly to policy defaults instead of looping.
	loopOnly := &dnsHandler{
		router:      router,
		dnsAddr:     DefaultDNSAddr,
		localAddr:   DefaultLocalAddr,
		upstreamDNS: "198.18.0.1:53",
	}
	gotLoop := loopOnly.effectiveUpstreamDNSServers()
	if len(gotLoop) == 0 || gotLoop[0] != DefaultCNUpstreamDNS {
		t.Fatalf("loop-only upstream = %v, want fallback to %s", gotLoop, DefaultCNUpstreamDNS)
	}

	// Guard against unused errors import check.
	_ = errors.New
}

func startRCodeMockUpstreamDNS(t *testing.T, network, listenAddr string, rcode dnsmessage.RCode, answerIP [4]byte) (string, *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenPacket(network, listenAddr)
	if err != nil {
		t.Fatalf("listen %s %s: %v", network, listenAddr, err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	var hits atomic.Int32
	go func() {
		buf := make([]byte, 4096)
		for {
			n, raddr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			hits.Add(1)
			var p dnsmessage.Parser
			hdr, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			var resp []byte
			if rcode == dnsmessage.RCodeSuccess && q.Type == dnsmessage.TypeA {
				resp, err = buildAResponse(hdr, q, answerIP, 60)
			} else {
				resp, err = buildEmptyDNSResponse(hdr, q, true, rcode)
			}
			if err != nil {
				continue
			}
			_, _ = pc.WriteTo(resp, raddr)
		}
	}()
	return pc.LocalAddr().String(), &hits
}

func startMockTCPUpstreamDNS(t *testing.T, network, listenAddr string, rcode dnsmessage.RCode, answerIP [4]byte) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen(network, listenAddr)
	if err != nil {
		t.Fatalf("listen tcp %s %s: %v", network, listenAddr, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var hits atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			go func(conn net.Conn) {
				defer conn.Close()
				req, err := readDNSMessageTCP(conn)
				if err != nil {
					return
				}
				var p dnsmessage.Parser
				hdr, err := p.Start(req)
				if err != nil {
					return
				}
				q, err := p.Question()
				if err != nil {
					return
				}
				var resp []byte
				if rcode == dnsmessage.RCodeSuccess && q.Type == dnsmessage.TypeA {
					resp, err = buildAResponse(hdr, q, answerIP, 60)
				} else {
					resp, err = buildEmptyDNSResponse(hdr, q, true, rcode)
				}
				if err != nil {
					return
				}
				_ = writeDNSMessageTCP(conn, resp)
			}(c)
		}
	}()
	return ln.Addr().String(), &hits
}

type spoofInjectPacketConn struct {
	net.PacketConn
	spoofPC  net.PacketConn
	spoofIP  [4]byte
	injected atomic.Bool
}

func (c *spoofInjectPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	n, err := c.PacketConn.WriteTo(p, addr)
	if err == nil && c.injected.CompareAndSwap(false, true) {
		var parser dnsmessage.Parser
		if hdr, perr := parser.Start(p); perr == nil {
			if q, qerr := parser.Question(); qerr == nil {
				if spoofResp, berr := buildAResponse(hdr, q, c.spoofIP, 60); berr == nil {
					_, _ = c.spoofPC.WriteTo(spoofResp, c.PacketConn.LocalAddr())
				}
			}
		}
	}
	return n, err
}

func TestBypassDNSRejectsSpoofedSourceAndReflectedPackets(t *testing.T) {
	t.Parallel()

	t.Run("spoofed_udp_source_port_rejected", func(t *testing.T) {
		t.Parallel()
		wantIP := [4]byte{203, 0, 113, 55}
		spoofIP := [4]byte{192, 0, 2, 99}

		realPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen real udp4: %v", err)
		}
		t.Cleanup(func() { _ = realPC.Close() })
		go func() {
			buf := make([]byte, 4096)
			for {
				n, raddr, err := realPC.ReadFrom(buf)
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
				resp, err := buildAResponse(hdr, q, wantIP, 60)
				if err != nil {
					continue
				}
				time.Sleep(60 * time.Millisecond)
				_, _ = realPC.WriteTo(resp, raddr)
			}
		}()

		spoofPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen spoof udp4: %v", err)
		}
		t.Cleanup(func() { _ = spoofPC.Close() })

		h := &dnsHandler{
			upstreamDNS: realPC.LocalAddr().String(),
			listenDirectUDPFn: func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
				pc, err := listenDirectUDP(ctx, network, protectFD)
				if err != nil {
					return nil, err
				}
				return &spoofInjectPacketConn{
					PacketConn: pc,
					spoofPC:    spoofPC,
					spoofIP:    spoofIP,
				}, nil
			},
		}

		raw := buildRawDNSQuery(t, 0x1234, "spoof-check.example", dnsmessage.TypeA)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		resp, err := h.forwardUpstreamUDP(ctx, raw)
		if err != nil {
			t.Fatalf("forwardUpstreamUDP: %v", err)
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(resp); err != nil {
			t.Fatalf("Unpack: %v", err)
		}
		if len(msg.Answers) != 1 || msg.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
			t.Fatalf("got answer %+v, want real upstream %v (spoof %v must be rejected)", msg.Answers, wantIP, spoofIP)
		}
	})

	t.Run("reflected_qr1_dropped_by_handler", func(t *testing.T) {
		t.Parallel()
		upstreamAddr, hits := startRCodeMockUpstreamDNS(t, "udp4", "127.0.0.1:0", dnsmessage.RCodeSuccess, [4]byte{198, 51, 100, 1})
		router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
		router.SetDirectHosts([]string{"direct-reflect.example"})
		pool, err := newFakeIPPool(DefaultFakeIPPrefix, DefaultDNSAddr, DefaultLocalAddr, 64)
		if err != nil {
			t.Fatal(err)
		}
		var fakeAllocs atomic.Uint64
		h := &dnsHandler{
			router:      router,
			fakeIPs:     pool,
			upstreamDNS: upstreamAddr,
			fakeAllocs:  &fakeAllocs,
		}

		buildQR1 := func(domain string) []byte {
			b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
				ID:       0x4242,
				Response: true,
				RCode:    dnsmessage.RCodeSuccess,
			})
			_ = b.StartQuestions()
			_ = b.Question(dnsmessage.Question{
				Name:  dnsmessage.MustNewName(domain + "."),
				Type:  dnsmessage.TypeA,
				Class: dnsmessage.ClassINET,
			})
			raw, err := b.Finish()
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for _, domain := range []string{"exit-reflect.example", "direct-reflect.example"} {
			for _, overTCP := range []bool{false, true} {
				resp, err := h.HandleQuery(ctx, buildQR1(domain), overTCP)
				if err != nil || len(resp) != 0 {
					t.Fatalf("QR=1 packet (%s overTCP=%v) was not dropped: len(resp)=%d err=%v", domain, overTCP, len(resp), err)
				}
			}
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream received %d reflected QR=1 packets, want 0", got)
		}
		if got := fakeAllocs.Load(); got != 0 {
			t.Fatalf("fakeAllocs = %d for QR=1 packets, want 0", got)
		}
	})

	t.Run("reflected_qr0_from_upstream_ignored", func(t *testing.T) {
		t.Parallel()
		wantIP := [4]byte{203, 0, 113, 66}
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		go func() {
			buf := make([]byte, 4096)
			for {
				n, raddr, err := pc.ReadFrom(buf)
				if err != nil {
					return
				}
				_, _ = pc.WriteTo(buf[:n], raddr)
				var p dnsmessage.Parser
				hdr, err := p.Start(buf[:n])
				if err != nil {
					continue
				}
				q, err := p.Question()
				if err != nil {
					continue
				}
				resp, err := buildAResponse(hdr, q, wantIP, 60)
				if err != nil {
					continue
				}
				time.Sleep(20 * time.Millisecond)
				_, _ = pc.WriteTo(resp, raddr)
			}
		}()

		h := &dnsHandler{upstreamDNS: pc.LocalAddr().String()}
		raw := buildRawDNSQuery(t, 0x5678, "qr0-reflect.example", dnsmessage.TypeA)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		resp, err := h.forwardUpstreamUDP(ctx, raw)
		if err != nil {
			t.Fatalf("forwardUpstreamUDP: %v", err)
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(resp); err != nil {
			t.Fatalf("Unpack: %v", err)
		}
		if !msg.Response || len(msg.Answers) != 1 || msg.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
			t.Fatalf("got Response=%v answers=%+v, want Response=true and %v", msg.Response, msg.Answers, wantIP)
		}
	})
}

func TestBypassDNSFailoverOnSERVFAILAndREFUSED(t *testing.T) {
	t.Parallel()
	wantIP := [4]byte{198, 51, 100, 77}

	for _, tc := range []struct {
		name  string
		rcode dnsmessage.RCode
	}{
		{"SERVFAIL", dnsmessage.RCodeServerFailure},
		{"REFUSED", dnsmessage.RCodeRefused},
	} {
		t.Run("udp_"+tc.name+"_fails_over_to_backup", func(t *testing.T) {
			t.Parallel()
			primary, pHits := startRCodeMockUpstreamDNS(t, "udp4", "127.0.0.1:0", tc.rcode, [4]byte{})
			backup, bHits := startRCodeMockUpstreamDNS(t, "udp4", "127.0.0.1:0", dnsmessage.RCodeSuccess, wantIP)
			h := &dnsHandler{upstreamDNS: primary + "," + backup}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			resp, err := h.forwardUpstreamUDP(ctx, buildRawDNSQuery(t, 0x1111, "failover.example", dnsmessage.TypeA))
			if err != nil {
				t.Fatalf("forwardUpstreamUDP: %v", err)
			}
			var msg dnsmessage.Message
			if err := msg.Unpack(resp); err != nil {
				t.Fatalf("Unpack: %v", err)
			}
			if msg.RCode != dnsmessage.RCodeSuccess || len(msg.Answers) != 1 || msg.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
				t.Fatalf("got rcode=%v answers=%+v (pHits=%d bHits=%d), want backup %v", msg.RCode, msg.Answers, pHits.Load(), bHits.Load(), wantIP)
			}
		})

		t.Run("tcp_"+tc.name+"_fails_over_to_backup", func(t *testing.T) {
			t.Parallel()
			primary, pHits := startMockTCPUpstreamDNS(t, "tcp4", "127.0.0.1:0", tc.rcode, [4]byte{})
			backup, bHits := startMockTCPUpstreamDNS(t, "tcp4", "127.0.0.1:0", dnsmessage.RCodeSuccess, wantIP)
			h := &dnsHandler{upstreamDNS: primary + "," + backup}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			resp, err := h.forwardUpstreamTCP(ctx, buildRawDNSQuery(t, 0x1112, "failover-tcp.example", dnsmessage.TypeA))
			if err != nil {
				t.Fatalf("forwardUpstreamTCP: %v", err)
			}
			var msg dnsmessage.Message
			if err := msg.Unpack(resp); err != nil {
				t.Fatalf("Unpack: %v", err)
			}
			if msg.RCode != dnsmessage.RCodeSuccess || len(msg.Answers) != 1 || msg.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
				t.Fatalf("got rcode=%v answers=%+v (pHits=%d bHits=%d), want backup %v", msg.RCode, msg.Answers, pHits.Load(), bHits.Load(), wantIP)
			}
		})
	}

	t.Run("single_upstream_REFUSED_preserved_and_NXDOMAIN_no_failover", func(t *testing.T) {
		t.Parallel()
		refusedUDP, _ := startRCodeMockUpstreamDNS(t, "udp4", "127.0.0.1:0", dnsmessage.RCodeRefused, [4]byte{})
		hRef := &dnsHandler{upstreamDNS: refusedUDP}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		resp, err := hRef.forwardUpstreamUDP(ctx, buildRawDNSQuery(t, 0x1113, "refused.example", dnsmessage.TypeA))
		if err != nil {
			t.Fatalf("single REFUSED err=%v", err)
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(resp); err != nil {
			t.Fatalf("Unpack: %v", err)
		}
		if msg.RCode != dnsmessage.RCodeRefused {
			t.Fatalf("single REFUSED rcode=%v, want REFUSED", msg.RCode)
		}

		nxUDP, _ := startRCodeMockUpstreamDNS(t, "udp4", "127.0.0.1:0", dnsmessage.RCodeNameError, [4]byte{})
		backupUDP, bHits := startRCodeMockUpstreamDNS(t, "udp4", "127.0.0.1:0", dnsmessage.RCodeSuccess, wantIP)
		hNX := &dnsHandler{upstreamDNS: nxUDP + "," + backupUDP}
		resp, err = hNX.forwardUpstreamUDP(ctx, buildRawDNSQuery(t, 0x1114, "nx.example", dnsmessage.TypeA))
		if err != nil {
			t.Fatalf("NXDOMAIN err=%v", err)
		}
		msg = dnsmessage.Message{}
		if err := msg.Unpack(resp); err != nil {
			t.Fatalf("Unpack: %v", err)
		}
		if msg.RCode != dnsmessage.RCodeNameError || bHits.Load() != 0 {
			t.Fatalf("NXDOMAIN rcode=%v backupHits=%d, want NXDOMAIN and 0", msg.RCode, bHits.Load())
		}
	})
}

func TestBypassDNSTCPBlackholePrimaryFailsOverToBackup(t *testing.T) {
	t.Parallel()
	wantIP := [4]byte{198, 51, 100, 89}

	t.Run("accept_and_stall_primary", func(t *testing.T) {
		t.Parallel()
		blackholeAddr, bHits := startBlackholeTCP(t)
		healthyAddr, hHits := startMockTCPUpstreamDNS(t, "tcp4", "127.0.0.1:0", dnsmessage.RCodeSuccess, wantIP)
		h := &dnsHandler{upstreamDNS: blackholeAddr + "," + healthyAddr}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		resp, err := h.forwardUpstreamTCP(ctx, buildRawDNSQuery(t, 0x2221, "tcp-blackhole.example", dnsmessage.TypeA))
		if err != nil {
			t.Fatalf("forwardUpstreamTCP failed instead of failing over (blackholeHits=%d healthyHits=%d): %v", bHits.Load(), hHits.Load(), err)
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(resp); err != nil {
			t.Fatalf("Unpack: %v", err)
		}
		if len(msg.Answers) != 1 || msg.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
			t.Fatalf("answers=%+v, want %v", msg.Answers, wantIP)
		}
	})

	t.Run("dial_blackhole_primary", func(t *testing.T) {
		t.Parallel()
		healthyAddr, _ := startMockTCPUpstreamDNS(t, "tcp4", "127.0.0.1:0", dnsmessage.RCodeSuccess, wantIP)
		h := &dnsHandler{
			upstreamDNS: "192.0.2.1:53," + healthyAddr,
			dialDirectTCPFn: func(ctx context.Context, addr string, protectFD func(int) error) (net.Conn, error) {
				if addr == "192.0.2.1:53" {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return dialDirectTCP(ctx, addr, protectFD)
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		resp, err := h.forwardUpstreamTCP(ctx, buildRawDNSQuery(t, 0x2222, "tcp-dial-blackhole.example", dnsmessage.TypeA))
		if err != nil {
			t.Fatalf("forwardUpstreamTCP dial-blackhole failover failed: %v", err)
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(resp); err != nil {
			t.Fatalf("Unpack: %v", err)
		}
		if len(msg.Answers) != 1 || msg.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
			t.Fatalf("answers=%+v, want %v", msg.Answers, wantIP)
		}
	})
}

func TestBypassDNSIPv6LiteralUpstreamFormatting(t *testing.T) {
	t.Parallel()
	h := &dnsHandler{
		dnsAddr:     DefaultDNSAddr,
		localAddr:   DefaultLocalAddr,
		upstreamDNS: "[2606:4700:4700::1111], [2001:4860:4860::8888]:, 2400:3200::1, [::1]:5353, [::], [::ffff:198.18.0.1]",
	}
	got := h.effectiveUpstreamDNSServers()
	want := []string{
		"[2606:4700:4700::1111]:53",
		"[2001:4860:4860::8888]:53",
		"[2400:3200::1]:53",
		"[::1]:5353",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("effectiveUpstreamDNSServers() = %v, want %v", got, want)
	}
}

func TestEngineSetUpstreamDNSLiveSwitchAndClear(t *testing.T) {
	t.Parallel()

	ipA := [4]byte{198, 51, 100, 11}
	ipB := [4]byte{198, 51, 100, 22}
	srvA, hitsA := startRCodeMockUpstreamDNS(t, "udp4", "127.0.0.1:0", dnsmessage.RCodeSuccess, ipA)
	srvB, hitsB := startRCodeMockUpstreamDNS(t, "udp4", "127.0.0.1:0", dnsmessage.RCodeSuccess, ipB)

	router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
	router.SetDirectHosts([]string{"roam-dns.example"})

	h := newTestHarness(t, Config{
		Router:             router,
		UpstreamDNS:        srvA,
		UpstreamDNSServers: []string{srvA},
	})

	// Initial query uses srvA.
	msg1 := h.queryDNSUDP(t, "roam-dns.example", dnsmessage.TypeA)
	if len(msg1.Answers) != 1 || msg1.Answers[0].Body.(*dnsmessage.AResource).A != ipA {
		t.Fatalf("initial DNS answer = %+v, want %v", msg1.Answers, ipA)
	}
	if hitsA.Load() == 0 || hitsB.Load() != 0 {
		t.Fatalf("initial hits = (A:%d, B:%d), want A>0 B=0", hitsA.Load(), hitsB.Load())
	}

	// Switch upstream DNS live to srvB; both TUN UDP/53 and DirectResolver must use srvB.
	h.engine.SetUpstreamDNS(srvB)
	hitsABefore := hitsA.Load()
	msg2 := h.queryDNSUDP(t, "roam-dns.example", dnsmessage.TypeA)
	if len(msg2.Answers) != 1 || msg2.Answers[0].Body.(*dnsmessage.AResource).A != ipB {
		t.Fatalf("post-switch DNS answer = %+v, want %v", msg2.Answers, ipB)
	}
	if hitsA.Load() != hitsABefore || hitsB.Load() == 0 {
		t.Fatalf("post-switch hits = (A:%d->%d, B:%d), want A unchanged B>0", hitsABefore, hitsA.Load(), hitsB.Load())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addrs, err := h.engine.DirectResolver().LookupNetIP(ctx, "ip4", "direct-roam.example")
	if err != nil {
		t.Fatalf("DirectResolver after SetUpstreamDNS: %v", err)
	}
	if !slices.Contains(addrs, netip.AddrFrom4(ipB)) {
		t.Fatalf("DirectResolver returned %v, want %v", addrs, netip.AddrFrom4(ipB))
	}

	// Clearing via SetUpstreamDNS("") clears both upstreamDNS and UpstreamDNSServers
	// and falls back to routing policy defaults (bypass:86 -> CN dual-stack).
	h.engine.SetUpstreamDNS("")
	gotDefaults := h.engine.dns.effectiveUpstreamDNSServers()
	if len(gotDefaults) == 0 || gotDefaults[0] != DefaultCNUpstreamDNS {
		t.Fatalf(`after SetUpstreamDNS(""), servers = %v, want %s first`, gotDefaults, DefaultCNUpstreamDNS)
	}

	// Concurrent SetUpstreamDNS + queries must be race-free.
	h.engine.SetUpstreamDNS(srvA + "," + srvB)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			if i%2 == 0 {
				h.engine.SetUpstreamDNS(srvA)
			} else {
				h.engine.SetUpstreamDNS(srvB)
			}
		}
	}()
	go func() {
		defer wg.Done()
		raw := buildRawDNSQuery(t, 0x9988, "race.example", dnsmessage.TypeA)
		for i := 0; i < 20; i++ {
			qctx, qcancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = h.engine.dns.forwardUpstreamUDP(qctx, raw)
			qcancel()
		}
	}()
	wg.Wait()
}

func TestDNSUpstreamDeprioritizationCooldownAndReset(t *testing.T) {
	t.Parallel()

	wantIP := [4]byte{203, 0, 113, 44}
	dead1, dead1Hits := startBlackholeUDP(t)
	dead2, dead2Hits := startBlackholeUDP(t)
	healthy, healthyHits := startRCodeMockUpstreamDNS(t, "udp4", "127.0.0.1:0", dnsmessage.RCodeSuccess, wantIP)

	var fakeNowMu sync.Mutex
	fakeNow := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		fakeNowMu.Lock()
		fakeNow = fakeNow.Add(d)
		fakeNowMu.Unlock()
	}

	h := &dnsHandler{
		upstreamDNS:         dead1 + "," + dead2 + "," + healthy,
		udpHedgeInterval:    80 * time.Millisecond,
		upstreamCooldownTTL: 30 * time.Second,
		nowFn: func() time.Time {
			fakeNowMu.Lock()
			defer fakeNowMu.Unlock()
			return fakeNow
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Query 1 stalls across dead1 and dead2, then hedges to healthy and demotes both dead servers.
	resp1, err := h.forwardUpstreamUDP(ctx, buildRawDNSQuery(t, 0x4101, "q1.example", dnsmessage.TypeA))
	if err != nil {
		t.Fatalf("query 1 failed: %v", err)
	}
	var msg1 dnsmessage.Message
	if err := msg1.Unpack(resp1); err != nil {
		t.Fatalf("Unpack q1: %v", err)
	}
	if len(msg1.Answers) != 1 || msg1.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
		t.Fatalf("q1 answers = %+v, want %v", msg1.Answers, wantIP)
	}
	if dead1Hits.Load() < 1 || dead2Hits.Load() < 1 || healthyHits.Load() < 1 {
		t.Fatalf("q1 hits = (dead1:%d, dead2:%d, healthy:%d), want all >= 1", dead1Hits.Load(), dead2Hits.Load(), healthyHits.Load())
	}

	// Effective order now puts healthy first while keeping dead1, dead2 at the tail.
	ordered := h.effectiveUpstreamDNSServers()
	if !slices.Equal(ordered, []string{healthy, dead1, dead2}) {
		t.Fatalf("deprioritized order = %v, want [%s %s %s]", ordered, healthy, dead1, dead2)
	}

	// Query 2 must hit healthy immediately without touching dead1 or dead2.
	d1Before, d2Before := dead1Hits.Load(), dead2Hits.Load()
	start := time.Now()
	resp2, err := h.forwardUpstreamUDP(ctx, buildRawDNSQuery(t, 0x4102, "q2.example", dnsmessage.TypeA))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("query 2 failed: %v", err)
	}
	if elapsed > 60*time.Millisecond {
		t.Fatalf("query 2 took %v, expected immediate hit on healthy server without hedge stall", elapsed)
	}
	if dead1Hits.Load() != d1Before || dead2Hits.Load() != d2Before {
		t.Fatalf("query 2 still probed demoted servers: dead1 %d->%d, dead2 %d->%d", d1Before, dead1Hits.Load(), d2Before, dead2Hits.Load())
	}
	var msg2 dnsmessage.Message
	if err := msg2.Unpack(resp2); err != nil {
		t.Fatalf("Unpack q2: %v", err)
	}
	if len(msg2.Answers) != 1 || msg2.Answers[0].Body.(*dnsmessage.AResource).A != wantIP {
		t.Fatalf("q2 answers = %+v, want %v", msg2.Answers, wantIP)
	}

	// ResetUpstreamHealth (roam) immediately restores original server priority order.
	h.ResetUpstreamHealth()
	if got := h.effectiveUpstreamDNSServers(); !slices.Equal(got, []string{dead1, dead2, healthy}) {
		t.Fatalf("after ResetUpstreamHealth order = %v, want original order", got)
	}

	// Re-demote, then verify cooldown expiry automatically restores order.
	if _, err := h.forwardUpstreamUDP(ctx, buildRawDNSQuery(t, 0x4103, "q3.example", dnsmessage.TypeA)); err != nil {
		t.Fatalf("query 3 failed: %v", err)
	}
	if got := h.effectiveUpstreamDNSServers(); got[0] != healthy {
		t.Fatalf("expected %s first after re-demotion, got %v", healthy, got)
	}
	advance(31 * time.Second)
	if got := h.effectiveUpstreamDNSServers(); !slices.Equal(got, []string{dead1, dead2, healthy}) {
		t.Fatalf("after cooldown expiry order = %v, want original order", got)
	}

	// Epoch guard: an in-flight completion from an older epoch must not pollute the new epoch.
	_, staleEpoch := h.effectiveUpstreamDNSServersWithEpoch()
	h.SetUpstreamDNS(dead1 + "," + healthy)
	h.recordUpstreamOutcome(staleEpoch, healthy, []string{dead1})
	if got := h.effectiveUpstreamDNSServers(); !slices.Equal(got, []string{dead1, healthy}) {
		t.Fatalf("stale epoch polluted new upstream order: %v", got)
	}
}
