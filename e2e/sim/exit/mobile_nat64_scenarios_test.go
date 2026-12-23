package exitsim

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/testing/natlab"
)

// TestExitSimIPv6OnlyNAT64AndRoam verifies that an IPv6-only client behind a
// NAT64 gateway (RFC 6052 64:ff9b::/96, Cone) can connect to an IPv4-only
// Public exit node, pass TCP + UDP echo traffic, and recover cleanly after an
// IPv6 roam (RebindClientIPv6 + client.Reset + dialer.ClearDegraded).
//
// Non-parallel because it mutates global netiface.SetPlatformInterfaces and
// netiface.SetNAT64ForTest.
func TestExitSimIPv6OnlyNAT64AndRoam(t *testing.T) {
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

	opts := defaultSimOptions(401)
	opts.exitNAT = natlab.Public // IPv4-only Public exit
	opts.enableIPv6 = false      // exit stays IPv4-only; client gets IPv6 + NAT64 below
	sim := newExitSim(t, opts)

	// Configure client as IPv6-only with NAT64 Cone gateway.
	sim.SetClientIPv6(true)
	sim.BlackholeClientIPv4(true)
	sim.EnableClientNAT64(nat64Raw, natlab.Cone)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	sim.wan.ResetStats()
	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil {
		t.Fatalf("Select(exit-a) over NAT64: %v", err)
	}
	t.Logf("NAT64 initial Select(exit-a): status=%q remoteIP=%v", st, sim.client.RemoteIP())

	if err := sim.echoTCP(ctx, "nat64-pre-roam-tcp"); err != nil {
		t.Fatalf("pre-roam echoTCP over NAT64: %v", err)
	}
	if err := sim.echoUDP(ctx, "nat64-pre-roam-udp"); err != nil {
		t.Fatalf("pre-roam echoUDP over NAT64: %v", err)
	}
	if got := sim.wan.StatsTo(sim.exitA.ep.PublicAddr()); got.DeliveredPackets == 0 {
		t.Fatalf("expected NAT64-translated UDP packets delivered to IPv4 exit-a %v, got %+v",
			sim.exitA.ep.PublicAddr(), got)
	}

	// Simulate IPv6 network roam over NAT64.
	sim.RebindClientIPv6()
	sim.client.Reset()
	sim.dialer.ClearDegraded()

	deadline := time.Now().Add(10 * time.Second)
	var lastTCP, lastUDP error
	for {
		tctx, tcancel := context.WithTimeout(ctx, 2*time.Second)
		lastTCP = sim.echoTCP(tctx, "nat64-post-roam-tcp")
		if lastTCP == nil {
			lastUDP = sim.echoUDP(tctx, "nat64-post-roam-udp")
		}
		tcancel()
		if lastTCP == nil && lastUDP == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("post-roam NAT64 TCP+UDP did not recover within 10s: tcpErr=%v udpErr=%v status=%q",
				lastTCP, lastUDP, sim.client.Status())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestExitSimMobileSleepWakeAndMixedServerStorm wires exit.MixedServer (HTTP
// CONNECT + SOCKS5 TCP + SOCKS5 UDP) in front of sim.client and runs 4 rapid
// mobile sleep/wake cycles (ReclaimClientUDPSockets + client.Reset +
// dialer.ClearDegraded) concurrently with active proxy echo bursts, verifying
// clean post-wake convergence with zero deadlocks or leaked UDP sessions.
func TestExitSimMobileSleepWakeAndMixedServerStorm(t *testing.T) {
	t.Parallel()

	opts := defaultSimOptions(402)
	sim := newExitSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	// Local direct TCP echo server for MixedServer direct path.
	directLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen direct echo: %v", err)
	}
	go serveTCPEcho(directLn)
	t.Cleanup(func() { _ = directLn.Close() })

	mixed, err := exit.NewMixedServer(exit.MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: sim.client,
		DirectDial: func(dctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dctx, "tcp", directLn.Addr().String())
		},
		ResolveDirect: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{echoTargetIP}, nil
		},
		ListenDirectUDP: func() (net.PacketConn, error) {
			return newEchoPacketConn(), nil
		},
		Log: &sim.logBuf,
	})
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := mixed.Listen()
	if err != nil {
		t.Fatalf("mixed.Listen: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- mixed.Serve(ln) }()
	defer func() {
		_ = mixed.Close()
		<-serveDone
	}()
	proxyAddr := ln.Addr().String()

	if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("initial Select(exit-a): %v", err)
	}

	assertMixedConverges := func(stage string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		var httpErr, s5TCPErr, s5UDPErr error
		for {
			httpErr = proxyHTTPConnectEcho(proxyAddr, fmt.Sprintf("%s:%d", echoTargetHost, echoTargetPort), "http-"+stage)
			if httpErr == nil {
				s5TCPErr = proxySOCKS5TCPEcho(proxyAddr, echoTargetHost, echoTargetPort, "s5tcp-"+stage)
			}
			if httpErr == nil && s5TCPErr == nil {
				s5UDPErr = proxySOCKS5UDPEcho(proxyAddr, echoTargetIP, echoTargetPort, "s5udp-"+stage)
			}
			if httpErr == nil && s5TCPErr == nil && s5UDPErr == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: MixedServer did not converge within 10s: http=%v s5tcp=%v s5udp=%v status=%q",
					stage, httpErr, s5TCPErr, s5UDPErr, sim.client.Status())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	assertMixedConverges("initial")

	const wakeCycles = 4
	for cycle := 1; cycle <= wakeCycles; cycle++ {
		// Launch concurrent HTTP CONNECT + SOCKS5 TCP + SOCKS5 UDP bursts racing
		// with mobile OS socket reclamation and Reset.
		var wg sync.WaitGroup
		for w := 0; w < 2; w++ {
			wg.Add(3)
			tag := fmt.Sprintf("c%d-w%d", cycle, w)
			go func() {
				defer wg.Done()
				_ = proxyHTTPConnectEcho(proxyAddr, fmt.Sprintf("%s:%d", echoTargetHost, echoTargetPort), "storm-http-"+tag)
			}()
			go func() {
				defer wg.Done()
				_ = proxySOCKS5TCPEcho(proxyAddr, echoTargetHost, echoTargetPort, "storm-s5tcp-"+tag)
			}()
			go func() {
				defer wg.Done()
				_ = proxySOCKS5UDPEcho(proxyAddr, echoTargetIP, echoTargetPort, "storm-s5udp-"+tag)
			}()
		}

		// Brief stagger so in-flight dials/sessions are active when OS reclaims sockets.
		time.Sleep(25 * time.Millisecond)
		sim.ReclaimClientUDPSockets()
		sim.client.Reset()
		sim.dialer.ClearDegraded()

		wg.Wait()

		// Every post-wake cycle must converge cleanly to working HTTP CONNECT +
		// SOCKS5 TCP + SOCKS5 UDP.
		assertMixedConverges(fmt.Sprintf("post-wake-%d", cycle))
	}

	// Clean teardown must not deadlock and must reap all server-side UDP sessions.
	_ = mixed.Close()
	if err := sim.client.Close(); err != nil {
		t.Fatalf("client.Close: %v", err)
	}
	reapDeadline := time.Now().Add(7 * time.Second)
	for {
		if n := sim.exitA.srv.ActiveUDPSessions(); n == 0 {
			break
		}
		if time.Now().After(reapDeadline) {
			t.Fatalf("ActiveUDPSessions() = %d after Close, want 0", sim.exitA.srv.ActiveUDPSessions())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
