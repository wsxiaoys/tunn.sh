//go:build !windows

package tunsim

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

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
	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.hostKeyLine})
	if err != nil {
		t.Fatalf("Select(exit-a) over NAT64: %v", err)
	}
	t.Logf("TUN NAT64 initial Select(exit-a): status=%q remoteIP=%v", st, sim.client.RemoteIP())

	assertTunNAT64Traffic := func(stage string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		var lastErr error
		for {
			tctx, tcancel := context.WithTimeout(ctx, 2*time.Second)
			fakeIP, err := sim.clientStack.queryDNSA(tctx, publicEchoHost)
			if err == nil && !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
				err = fmt.Errorf("expected Fake-IP, got %v", fakeIP)
			}
			if err == nil {
				var gotTCP string
				gotTCP, err = sim.tunEchoTCP(tctx, fakeIP, echoPort, "tcp-"+stage)
				if err == nil && gotTCP != "exit-a:tcp-"+stage {
					err = fmt.Errorf("tcp echo = %q, want %q", gotTCP, "exit-a:tcp-"+stage)
				}
			}
			if err == nil {
				var gotUDP string
				gotUDP, err = sim.tunEchoUDP(tctx, fakeIP, echoPort, "udp-"+stage)
				if err == nil && gotUDP != "exit-a:udp-"+stage {
					err = fmt.Errorf("udp echo = %q, want %q", gotUDP, "exit-a:udp-"+stage)
				}
			}
			tcancel()
			if err == nil {
				return
			}
			lastErr = err
			if time.Now().After(deadline) {
				t.Fatalf("%s: TUN DNS+TCP+UDP over NAT64 did not succeed within 10s: err=%v status=%q",
					stage, lastErr, sim.client.Status())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	assertTunNAT64Traffic("pre-roam")

	if got := sim.wan.StatsTo(sim.exitA.ep.PublicAddr()); got.DeliveredPackets == 0 {
		t.Fatalf("expected NAT64-translated UDP packets delivered to IPv4 exit-a %v, got %+v",
			sim.exitA.ep.PublicAddr(), got)
	}

	// Query a .tunn domain through TUN DNS and verify it never leaks upstream.
	qctx, qcancel := context.WithTimeout(ctx, 1*time.Second)
	_, _ = sim.clientStack.queryDNSA(qctx, "unknown.tunn")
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
	reapDeadline := time.Now().Add(5 * time.Second)
	for {
		a := sim.exitA.srv.ActiveUDPSessions()
		engStats := sim.eng.Stats()
		if a == 0 && engStats.ActiveUDP == 0 && engStats.ActiveTCP == 0 {
			break
		}
		if time.Now().After(reapDeadline) {
			t.Fatalf("leaked sessions after Close: exitA_udp=%d eng=%+v", a, engStats)
		}
		time.Sleep(20 * time.Millisecond)
	}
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

	if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.hostKeyLine}); err != nil {
		t.Fatalf("initial Select(exit-a): %v", err)
	}

	// Continuous background TUN DNS + TCP + UDP traffic.
	bgCtx, bgCancel := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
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
			ip, err := sim.clientStack.queryDNSA(bctx, dom)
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
			select {
			case <-bgCtx.Done():
				return
			case <-time.After(25 * time.Millisecond):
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
		time.Sleep(60 * time.Millisecond)
		sim.ReclaimClientUDPSockets()
		sim.client.Reset()
		sim.dialer.ClearDegraded()
		sim.eng.SetRoutePolicy(policies[cycle])

		sim.osRouter.AssertNoLoops(t, fmt.Sprintf("sleep-wake-cycle-%d", cycle+1))
		if q, leaked := sim.upstreamDNS.HasTunnQuery(); leaked {
			t.Fatalf("cycle %d: leaked .tunn query %q to upstream DNS", cycle+1, q)
		}
		time.Sleep(80 * time.Millisecond)
	}

	// Stop background traffic and verify clean post-wake convergence under ModeAll.
	bgCancel()
	bgWG.Wait()
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeAll})

	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for {
		cctx, ccancel := context.WithTimeout(ctx, 2*time.Second)
		fakeIP, err := sim.clientStack.queryDNSA(cctx, publicEchoHost)
		if err == nil && !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
			err = fmt.Errorf("expected Fake-IP, got %v", fakeIP)
		}
		if err == nil {
			var gotTCP string
			gotTCP, err = sim.tunEchoTCP(cctx, fakeIP, echoPort, "post-wake-tcp")
			if err == nil && gotTCP != "exit-a:post-wake-tcp" {
				err = fmt.Errorf("tcp echo = %q, want %q", gotTCP, "exit-a:post-wake-tcp")
			}
		}
		if err == nil {
			var gotUDP string
			gotUDP, err = sim.tunEchoUDP(cctx, fakeIP, echoPort, "post-wake-udp")
			if err == nil && gotUDP != "exit-a:post-wake-udp" {
				err = fmt.Errorf("udp echo = %q, want %q", gotUDP, "exit-a:post-wake-udp")
			}
		}
		ccancel()
		if err == nil {
			break
		}
		lastErr = err
		if time.Now().After(deadline) {
			t.Fatalf("failed to converge after 4 sleep/wake cycles: err=%v status=%q",
				lastErr, sim.client.Status())
		}
		time.Sleep(50 * time.Millisecond)
	}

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
	reapDeadline := time.Now().Add(5 * time.Second)
	for {
		a := sim.exitA.srv.ActiveUDPSessions()
		engStats := sim.eng.Stats()
		if a == 0 && engStats.ActiveUDP == 0 && engStats.ActiveTCP == 0 {
			break
		}
		if time.Now().After(reapDeadline) {
			t.Fatalf("leaked sessions after Close: exitA_udp=%d eng=%+v", a, engStats)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
