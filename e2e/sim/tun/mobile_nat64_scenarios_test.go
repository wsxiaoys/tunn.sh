//go:build !windows

package tunsim

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/tun"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/testing/natlab"
)

// TestTunSimIPv6OnlyNAT64 verifies end-to-end tun.Engine Fake-IP DNS + TCP +
// UDP traffic over an IPv6-only NAT64 (RFC 6052 64:ff9b::/96, Cone) client
// connected to an IPv4-only Public exit node, including IPv6 roam recovery,
// zero routing loops, and zero .tunn DNS leaks.
//
// Non-parallel because it mutates global netiface.SetPlatformInterfaces and
// netiface.SetNAT64ForTest.
func TestTunSimIPv6OnlyNAT64(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			IsDefault: true,
			IsUp:      true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("2001:db8:cafe::10/64"),
			},
		},
	})

	nat64Raw := netip.MustParsePrefix("64:ff9b::/96")
	nat64Pfx, ok := netiface.NewNAT64Prefix(nat64Raw)
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}
	t.Cleanup(netiface.SetNAT64ForTest(nat64Pfx))

	sim := newTunSim(t, defaultTunSimOptions(601))

	// Client exit sockets are IPv6-only + NAT64; exit-a is IPv4-only Public.
	sim.SetClientIPv6(true)
	sim.BlackholeClientIPv4(true)
	sim.EnableClientNAT64(nat64Raw, natlab.Cone)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sim.wan.ResetStats()
	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine})
	if err != nil {
		t.Fatalf("Select(exit-a) over NAT64: %v", err)
	}
	t.Logf("TUN NAT64 initial Select(exit-a): status=%q remoteIP=%v", st, sim.client.RemoteIP())

	assertTunNAT64Traffic := func(stage string) {
		t.Helper()
		simutil.WaitUntil(t, 10*time.Second, stage+" TUN DNS+TCP+UDP over NAT64", func() bool {
			tctx, tcancel := context.WithTimeout(ctx, 2*time.Second)
			defer tcancel()
			fakeIP, err := sim.clientStack.QueryDNSA(tctx, publicEchoHost)
			if err != nil || !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
				return false
			}
			gotTCP, err := sim.tunEchoTCP(tctx, fakeIP, echoPort, "tcp-"+stage)
			if err != nil || gotTCP != "exit-a:tcp-"+stage {
				return false
			}
			gotUDP, err := sim.tunEchoUDP(tctx, fakeIP, echoPort, "udp-"+stage)
			return err == nil && gotUDP == "exit-a:udp-"+stage
		})
	}

	assertTunNAT64Traffic("pre-roam")

	if got := sim.wan.StatsTo(sim.exitA.EP.PublicAddr()); got.DeliveredPackets == 0 {
		t.Fatalf("expected NAT64-translated UDP packets delivered to IPv4 exit-a %v, got %+v",
			sim.exitA.EP.PublicAddr(), got)
	}

	// Query a .tunn domain through TUN DNS and verify it never leaks upstream.
	qctx, qcancel := context.WithTimeout(ctx, 1*time.Second)
	_, _ = sim.clientStack.QueryDNSA(qctx, "unknown.tunn")
	qcancel()
	if q, leaked := sim.upstreamDNS.HasTunnQuery(); leaked {
		t.Fatalf("pre-roam: leaked .tunn query %q to upstream DNS", q)
	}
	sim.osRouter.AssertNoLoops(t, "pre-roam-nat64")

	// Simulate IPv6 roam over NAT64.
	sim.RebindClientIPv6()
	sim.client.Reset()
	sim.dialer.ClearDegraded()

	assertTunNAT64Traffic("post-roam")
	if q, leaked := sim.upstreamDNS.HasTunnQuery(); leaked {
		t.Fatalf("post-roam: leaked .tunn query %q to upstream DNS", q)
	}
	sim.osRouter.AssertNoLoops(t, "post-roam-nat64")

	// Verify clean shutdown reaps all server-side and engine sessions.
	sim.Close()
	simutil.WaitUntil(t, 5*time.Second, "all sessions reaped after Close", func() bool {
		engStats := sim.eng.Stats()
		return sim.exitA.Srv.ActiveUDPSessions() == 0 && engStats.ActiveUDP == 0 && engStats.ActiveTCP == 0
	})
}

// TestTunSimMobileSleepWakeStorm runs continuous background TUN DNS + TCP +
// UDP traffic while executing 4 rapid mobile sleep/wake cycles
// (ReclaimClientUDPSockets + client.Reset + dialer.ClearDegraded + policy
// hot-swap), verifying zero routing loops, zero .tunn DNS leaks, clean
// post-wake convergence, and prompt sim.Close().
func TestTunSimMobileSleepWakeStorm(t *testing.T) {
	t.Parallel()

	opts := defaultTunSimOptions(602)
	opts.udpIdleTimeout = 2 * time.Second
	sim := newTunSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine}); err != nil {
		t.Fatalf("initial Select(exit-a): %v", err)
	}

	// Continuous background TUN DNS + TCP + UDP traffic.
	bgCtx, bgCancel := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	var bgIters atomic.Int32
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		domains := []string{publicEchoHost, cnBypassHost, directTestHost, "unknown.tunn"}
		i := 0
		for {
			select {
			case <-bgCtx.Done():
				return
			default:
			}
			dom := domains[i%len(domains)]
			i++
			bctx, bcancel := context.WithTimeout(bgCtx, 350*time.Millisecond)
			ip, err := sim.clientStack.QueryDNSA(bctx, dom)
			if err == nil && ip.IsValid() {
				tcpPort := echoPort
				udpPort := echoPort
				if ip == netip.MustParseAddr("127.0.0.1") {
					tcpPort = netip.MustParseAddrPort(sim.directTCPV4Addr).Port()
					udpPort = sim.directUDPV4Addr.Port()
				}
				_, _ = sim.tunEchoTCP(bctx, ip, tcpPort, fmt.Sprintf("wake-bg-tcp-%d", i))
				_, _ = sim.tunEchoUDP(bctx, ip, udpPort, fmt.Sprintf("wake-bg-udp-%d", i))
			}
			bcancel()
			bgIters.Add(1)
			select {
			case <-bgCtx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	defer func() {
		bgCancel()
		bgWG.Wait()
	}()

	policies := []exitroute.Policy{
		{Mode: exitroute.ModeBypass, Code: 86},
		{Mode: exitroute.ModeAll},
		{Mode: exitroute.ModeOnly, Code: 86},
		{Mode: exitroute.ModeAll},
	}

	for cycle := 0; cycle < len(policies); cycle++ {
		before := bgIters.Load()
		simutil.WaitUntil(t, 3*time.Second, fmt.Sprintf("bg traffic before cycle %d", cycle+1), func() bool {
			return bgIters.Load() > before
		})
		sim.ReclaimClientUDPSockets()
		sim.client.Reset()
		sim.dialer.ClearDegraded()
		sim.eng.SetRoutePolicy(policies[cycle])

		sim.osRouter.AssertNoLoops(t, fmt.Sprintf("sleep-wake-cycle-%d", cycle+1))
		if q, leaked := sim.upstreamDNS.HasTunnQuery(); leaked {
			t.Fatalf("cycle %d: leaked .tunn query %q to upstream DNS", cycle+1, q)
		}
		after := bgIters.Load()
		simutil.WaitUntil(t, 3*time.Second, fmt.Sprintf("bg traffic after cycle %d", cycle+1), func() bool {
			return bgIters.Load() > after
		})
	}

	// Stop background traffic and verify clean post-wake convergence under ModeAll.
	bgCancel()
	bgWG.Wait()
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeAll})

	simutil.WaitUntil(t, 10*time.Second, "post-wake convergence", func() bool {
		cctx, ccancel := context.WithTimeout(ctx, 2*time.Second)
		defer ccancel()
		fakeIP, err := sim.clientStack.QueryDNSA(cctx, publicEchoHost)
		if err != nil || !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
			return false
		}
		gotTCP, err := sim.tunEchoTCP(cctx, fakeIP, echoPort, "post-wake-tcp")
		if err != nil || gotTCP != "exit-a:post-wake-tcp" {
			return false
		}
		gotUDP, err := sim.tunEchoUDP(cctx, fakeIP, echoPort, "post-wake-udp")
		return err == nil && gotUDP == "exit-a:post-wake-udp"
	})

	sim.osRouter.AssertNoLoops(t, "final")
	if q, leaked := sim.upstreamDNS.HasTunnQuery(); leaked {
		t.Fatalf("final: leaked .tunn query %q to upstream DNS", q)
	}

	// Prompt sim.Close() and verify zero leaked sessions.
	closeStart := time.Now()
	sim.Close()
	if elapsed := time.Since(closeStart); elapsed > 5*time.Second {
		t.Fatalf("sim.Close() took %s, want <= 5s", elapsed)
	}
	simutil.WaitUntil(t, 5*time.Second, "all sessions reaped after Close", func() bool {
		engStats := sim.eng.Stats()
		return sim.exitA.Srv.ActiveUDPSessions() == 0 && engStats.ActiveUDP == 0 && engStats.ActiveTCP == 0
	})
}

// TestTunSimIPv6OnlyNAT64ActionDirectAndSTUN verifies end-to-end ActionDirect
// (bypass:86 cnBypassHost, literal public IPv4, and exit-off) TCP & UDP
// traffic plus Fake-IP STUN (UDP/3478) over an IPv6-only NAT64 network using a
// custom Apple Review prefix (2001:2:0:aab1::/96), where raw AF_INET dials and
// udp4 binds fail with ENETUNREACH.
//
// Non-parallel because it mutates global netiface platform interfaces and
// platform NAT64 prefix.
func TestTunSimIPv6OnlyNAT64ActionDirectAndSTUN(t *testing.T) {
	t.Cleanup(func() {
		netiface.ClearPlatformNAT64Prefix()
		netiface.SetPlatformInterfaces(nil)
		netiface.InvalidateNAT64()
	})
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:           "pdp_ip0",
			IsDefault:      true,
			IsUp:           true,
			IsPointToPoint: true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("2001:db8:c001::20/64"),
			},
		},
	})
	nat64Raw := netip.MustParsePrefix("2001:2:0:aab1::/96")
	netiface.SetPlatformNAT64Prefix(nat64Raw)

	var sim *tunSim
	var nat64TCPDials atomic.Int32
	var nat64UDPListeners atomic.Int32

	opts := defaultTunSimOptions(603)
	opts.directTCPDialer = func(ctx context.Context, network, addr string, protectFD func(int) error) (net.Conn, error) {
		if network != "tcp6" {
			return nil, syscall.ENETUNREACH
		}
		ap, err := netip.ParseAddrPort(addr)
		if err != nil || !nat64Raw.Contains(ap.Addr()) {
			return nil, syscall.ENETUNREACH
		}
		nat64TCPDials.Add(1)
		// Forward synthesized NAT64 TCP connection to the simulated direct echo server.
		var d net.Dialer
		return d.DialContext(ctx, "tcp4", sim.directTCPV4Addr)
	}
	opts.directUDPListener = func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
		if network != "udp6" {
			return nil, syscall.ENETUNREACH
		}
		nat64UDPListeners.Add(1)
		// Real IPv6-only + NAT64 natlab client endpoint (IPv4 blackholed, NAT64 translates v6 -> v4 on sim.wan).
		return sim.osRouter.WrapPacketConn(sim.clients.NewEndpoint("direct-nat64"), true), nil
	}

	sim = newTunSim(t, opts)
	sim.SetClientIPv6(true)
	sim.BlackholeClientIPv4(true)
	sim.EnableClientNAT64(nat64Raw, natlab.Cone)

	// Register public IPv4 UDP echo servers on sim.wan for cnBypassHost and
	// literal public IPv4, plus a real RFC 5389 STUN responder for Fake-IP STUN.
	startWANUDPEcho := func(name, prefix string) netip.AddrPort {
		t.Helper()
		ep := sim.wan.Add(name, natlab.Public)
		t.Cleanup(func() { _ = ep.Close() })
		go func() {
			buf := make([]byte, 4096)
			for {
				n, peer, err := ep.ReadFrom(buf)
				if err != nil {
					return
				}
				_, _ = ep.WriteTo(append([]byte(prefix), buf[:n]...), peer)
			}
		}()
		return ep.PublicAddr()
	}
	cnTarget := startWANUDPEcho("direct-cn", "direct-cn:")
	litTarget := startWANUDPEcho("direct-lit", "direct-lit:")
	stunAP := sim.wan.STUN(netip.MustParseAddr("192.0.2.55"))

	// Configure upstream DNS records for cnBypassHost (ActionDirect under bypass:86)
	// and fakeSTUNHost (ActionExit -> Fake-IP, but UDP/3478 goes direct via NAT64).
	const fakeSTUNHost = "stun-exit.example"
	sim.upstreamDNS.SetRecord(cnBypassHost, cnTarget.Addr())
	sim.upstreamDNS.SetRecord(fakeSTUNHost, stunAP.Addr())
	sim.upstreamDNS.SetRecord(publicEchoHost, litTarget.Addr())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Select IPv4-only exit-a over custom 2001:2:0:aab1::/96 NAT64 and switch to bypass:86.
	if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine}); err != nil {
		t.Fatalf("Select(exit-a) over custom NAT64: %v", err)
	}
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})

	// 2. ActionDirect via bypass:86 (cnBypassHost) TCP + UDP over NAT64.
	cnIP, err := sim.clientStack.QueryDNSA(ctx, cnBypassHost)
	if err != nil || cnIP != cnTarget.Addr() {
		t.Fatalf("QueryDNSA(%s) = (%v, %v), want %v", cnBypassHost, cnIP, err, cnTarget.Addr())
	}
	gotTCP, err := sim.tunEchoTCP(ctx, cnIP, echoPort, "cn-tcp")
	if err != nil || gotTCP != "direct:cn-tcp" {
		t.Fatalf("bypass:86 TCP over NAT64 = (%q, %v), want direct:cn-tcp", gotTCP, err)
	}
	gotUDP, err := sim.tunEchoUDP(ctx, cnIP, cnTarget.Port(), "cn-udp")
	if err != nil || gotUDP != "direct-cn:cn-udp" {
		t.Fatalf("bypass:86 UDP over NAT64 = (%q, %v), want direct-cn:cn-udp", gotUDP, err)
	}

	// 3. Fake-IP STUN (UDP/3478): fakeSTUNHost routes ActionExit -> Fake-IP,
	// yet UDP/3478 bypasses exit, resolves via DirectResolver, synthesizes NAT64,
	// reaches sim.wan STUN responder, and reverse-maps the Binding Response back
	// to the client Fake-IP.
	fakeSTUNIP, err := sim.clientStack.QueryDNSA(ctx, fakeSTUNHost)
	if err != nil || !tun.DefaultFakeIPPrefix.Contains(fakeSTUNIP) {
		t.Fatalf("QueryDNSA(%s) = (%v, %v), want Fake-IP", fakeSTUNHost, fakeSTUNIP, err)
	}
	stunConn, err := sim.clientStack.DialUDP(fakeSTUNIP, 3478)
	if err != nil {
		t.Fatalf("DialUDP Fake-IP STUN: %v", err)
	}
	defer stunConn.Close()
	_ = stunConn.SetDeadline(time.Now().Add(5 * time.Second))
	// Minimal RFC 5389 Binding Request (type 0x0001, len 0, magic cookie 0x2112A442, 12-byte txID).
	stunReq := []byte{
		0x00, 0x01, 0x00, 0x00,
		0x21, 0x12, 0xa4, 0x42,
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c,
	}
	if _, err := stunConn.Write(stunReq); err != nil {
		t.Fatalf("write Fake-IP STUN request: %v", err)
	}
	stunBuf := make([]byte, 512)
	sn, err := stunConn.Read(stunBuf)
	if err != nil {
		t.Fatalf("read Fake-IP STUN response over NAT64: %v", err)
	}
	if sn < 20 || stunBuf[0] != 0x01 || stunBuf[1] != 0x01 {
		t.Fatalf("unexpected STUN response: len=%d header=%x", sn, stunBuf[:min(sn, 20)])
	}

	// 4. Exit-off (clear exit node): literal public IPv4 flows ActionDirect over NAT64 TCP & UDP.
	if _, err := sim.client.Select(ctx, exit.ExitNode{}); err != nil {
		t.Fatalf("clear exit: %v", err)
	}
	gotLitTCP, err := sim.tunEchoTCP(ctx, litTarget.Addr(), echoPort, "lit-tcp")
	if err != nil || gotLitTCP != "direct:lit-tcp" {
		t.Fatalf("exit-off literal IPv4 TCP over NAT64 = (%q, %v), want direct:lit-tcp", gotLitTCP, err)
	}
	gotLitUDP, err := sim.tunEchoUDP(ctx, litTarget.Addr(), litTarget.Port(), "lit-udp")
	if err != nil || gotLitUDP != "direct-lit:lit-udp" {
		t.Fatalf("exit-off literal IPv4 UDP over NAT64 = (%q, %v), want direct-lit:lit-udp", gotLitUDP, err)
	}

	if nat64TCPDials.Load() < 2 {
		t.Fatalf("expected >= 2 NAT64 TCP6 dials, got %d", nat64TCPDials.Load())
	}
	if nat64UDPListeners.Load() < 3 {
		t.Fatalf("expected >= 3 NAT64 UDP6 listeners, got %d", nat64UDPListeners.Load())
	}
	sim.osRouter.AssertNoLoops(t, "action-direct-nat64")
}
