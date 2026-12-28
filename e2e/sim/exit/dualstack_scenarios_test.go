package exitsim

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/testing/natlab"
)

// TestExitSimNATSwitchConeToSymmetricAndBack verifies that an exit session
// where exit-a sits behind a Cone NAT starts on StatusDirectWAN (Cone<->Cone),
// fails over to StatusPeerRelay when the client switches to Symmetric NAT and
// roams, and recovers back to StatusDirectWAN when the client returns to Cone
// NAT and roams.
func TestExitSimNATSwitchConeToSymmetricAndBack(t *testing.T) {
	t.Parallel()

	opts := defaultSimOptions(301)
	opts.exitNAT = natlab.Cone
	sim := newExitSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	// Temporarily disable BOTH AMPs during initial Select so -race CPU
	// contention cannot race past WanWindow and let peer-relay win the
	// initial Select (either amp can offer a peer-relay path).
	sim.amp1.Enabled.Store(false)
	sim.amp2.Enabled.Store(false)
	node := exit.ExitNode{Name: "exit-a"}
	st, err := sim.client.Select(ctx, node)
	if err != nil {
		t.Fatalf("Select(exit-a): %v", err)
	}
	if st != exit.StatusDirectWAN {
		t.Fatalf("initial status = %q, want %q", st, exit.StatusDirectWAN)
	}
	sim.amp1.Enabled.Store(true)
	sim.amp2.Enabled.Store(true)
	if err := sim.echoTCP(ctx, "cone-direct-tcp"); err != nil {
		t.Fatalf("initial echoTCP: %v", err)
	}
	if err := sim.echoUDP(ctx, "cone-direct-udp"); err != nil {
		t.Fatalf("initial echoUDP: %v", err)
	}

	// Switch both client and exit-a to Symmetric NAT and roam. (Note: Cone<->
	// sequential Symmetric is intentionally punchable via listener's port-stride
	// predictor, so Symmetric<->Symmetric forces AMP peer-relay failover.)
	sim.SwitchClientNAT(natlab.Symmetric)
	sim.SwitchExitNAT(sim.exitA, natlab.Symmetric)
	sim.client.Reset()
	sim.dialer.ClearDegraded()

	// Drive traffic so exit.Client redials under Symmetric<->Symmetric NAT and lands on AMP peer-relay.
	simutil.WaitUntil(t, 10*time.Second, "failover to StatusPeerRelay under Symmetric NAT", func() bool {
		tctx, tcancel := context.WithTimeout(ctx, 2*time.Second)
		errTCP := sim.echoTCP(tctx, "sym-relay-tcp")
		errUDP := sim.echoUDP(tctx, "sym-relay-udp")
		tcancel()
		return errTCP == nil && errUDP == nil && sim.client.Status() == exit.StatusPeerRelay
	})

	// Switch both back to Cone NAT and roam.
	sim.SwitchClientNAT(natlab.Cone)
	sim.SwitchExitNAT(sim.exitA, natlab.Cone)
	sim.client.Reset()
	sim.dialer.ClearDegraded()

	// Drive traffic and verify recovery back to StatusDirectWAN.
	simutil.WaitUntil(t, 10*time.Second, "recovery back to StatusDirectWAN after Cone NAT restore", func() bool {
		tctx, tcancel := context.WithTimeout(ctx, 2*time.Second)
		errTCP := sim.echoTCP(tctx, "cone-recovered-tcp")
		errUDP := sim.echoUDP(tctx, "cone-recovered-udp")
		tcancel()
		return errTCP == nil && errUDP == nil && sim.client.Status() == exit.StatusDirectWAN
	})
}

// TestExitSimDualStackIPv6BlackholeFailover verifies that a dual-stack exit
// session (client and exit-a both with Cone IPv4 + stateful-firewall IPv6)
// keeps TCP + UDP echo working when IPv6 is blackholed mid-session, then when
// IPv6 recovers and IPv4 is blackholed mid-session, and after full recovery.
//
// Non-parallel because it installs a deterministic dual-stack PlatformInterface
// snapshot via netiface.SetPlatformInterfaces.
func TestExitSimDualStackIPv6BlackholeFailover(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			IsDefault: true,
			IsUp:      true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("198.51.100.1/24"),
				netip.MustParsePrefix("2001:db8:cafe::10/64"),
			},
		},
	})

	opts := defaultSimOptions(302)
	opts.exitNAT = natlab.Cone
	opts.enableIPv6 = true
	opts.v6StatefulFirewall = false
	sim := newExitSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("Select(exit-a): %v", err)
	}
	if err := sim.echoTCP(ctx, "dual-init-tcp"); err != nil {
		t.Fatalf("initial echoTCP: %v", err)
	}
	if err := sim.echoUDP(ctx, "dual-init-udp"); err != nil {
		t.Fatalf("initial echoUDP: %v", err)
	}

	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	assertEchoConverges := func(phase string) {
		t.Helper()
		deadline := time.Now().Add(12 * time.Second)
		var lastTCP, lastUDP error
		for {
			tctx, tcancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			lastTCP = sim.echoTCP(tctx, phase+"-tcp")
			tcancel()
			if lastTCP == nil {
				uctx, ucancel := context.WithTimeout(ctx, 1500*time.Millisecond)
				lastUDP = sim.echoUDP(uctx, phase+"-udp")
				ucancel()
			}
			if lastTCP == nil && lastUDP == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: TCP+UDP echo did not succeed within 12s: tcpErr=%v udpErr=%v status=%q",
					phase, lastTCP, lastUDP, sim.client.Status())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	// Phase 1: Blackhole IPv6 mid-session; IPv4 direct or AMP relay must keep TCP+UDP working.
	sim.BlackholeClientIPv6(true)
	assertEchoConverges("v6-blackhole")

	// Phase 2: Recover IPv6 and blackhole IPv4 mid-session; IPv6 direct must keep TCP+UDP working.
	sim.BlackholeClientIPv6(false)
	sim.BlackholeClientIPv4(true)
	assertEchoConverges("v4-blackhole")

	// Phase 3: Recover all families.
	sim.BlackholeClientIPv4(false)
	assertEchoConverges("all-recovered")
}
