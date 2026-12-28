//go:build !windows

package tunsim

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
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
