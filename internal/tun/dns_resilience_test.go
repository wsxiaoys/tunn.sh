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
		deadline := time.Now().Add(2 * time.Second)
		for len(h.engine.dnsSem) < cap(h.engine.dnsSem) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if got, want := len(h.engine.dnsSem), cap(h.engine.dnsSem); got != want {
			t.Fatalf("dnsSem occupancy = %d, want %d (saturated)", got, want)
		}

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

		deadline := time.Now().Add(2 * time.Second)
		for len(h.engine.dnsSem) < cap(h.engine.dnsSem) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if got, want := len(h.engine.dnsSem), cap(h.engine.dnsSem); got != want {
			t.Fatalf("dnsSem occupancy = %d, want %d (saturated)", got, want)
		}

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
	v6Addr, v6Hits := startLossyMockUpstreamDNS(t, "udp6", "[::1]:0", 0, wantIP)

	t.Run("immediate_failover_on_ipv4_enetunreach", func(t *testing.T) {
		t.Parallel()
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
	})

	t.Run("hedged_failover_on_blackholed_ipv4", func(t *testing.T) {
		t.Parallel()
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
		if v6Hits.Load() < 2 {
			t.Fatalf("expected IPv6 mock upstream to serve both subtests, hits=%d", v6Hits.Load())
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
