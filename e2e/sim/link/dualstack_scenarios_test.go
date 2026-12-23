package linksim

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/testing/natlab"
)

// TestLinkSimNATKindSwitchConeToSymmetricAndBack verifies that an active
// direct-WAN Cone<->Cone session survives roaming onto a Symmetric NAT
// (falling back to peer-relay/relay with zero byte loss) and upgrades back to
// direct-WAN when the caller roams back to a Cone NAT.
func TestLinkSimNATKindSwitchConeToSymmetricAndBack(t *testing.T) {
	t.Parallel()

	opts := defaultSimOptions(201)
	opts.callerNAT = natlab.Cone
	opts.targetNAT = natlab.Cone
	opts.numPeerRelays = 1
	opts.upgradeDelay = 150 * time.Millisecond
	opts.upgradeCooldown = 250 * time.Millisecond
	opts.upgradeBackoff = []time.Duration{200 * time.Millisecond, 350 * time.Millisecond}
	sim := newLinkSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := sim.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if rt, ok := sim.WaitForRoute(6*time.Second, 0, "direct", "direct-wan"); !ok {
		t.Fatalf("expected initial direct route, got history=%v", sim.RouteHistory())
	} else {
		t.Logf("initial route: %+v", rt)
	}

	drv := newStreamDriver(conn)
	defer drv.Close()
	stopWriter := drv.StartContinuousWriter(20*time.Millisecond, 256)
	defer stopWriter()

	if err := drv.WaitAcked(8, 5*time.Second); err != nil {
		t.Fatalf("pre-switch streaming failed: %v", err)
	}

	// Switch caller from Cone -> Symmetric and trigger roam.
	beforeSymIdx := sim.RouteCount()
	sim.SwitchCallerNAT(natlab.Symmetric)
	sim.TriggerNetChange(link.NetChangeIface, "cell-sym-1")
	sim.TriggerProbe()

	fbRoute, ok := sim.WaitForRoute(12*time.Second, beforeSymIdx, "peer-relay", "relay")
	if !ok {
		t.Fatalf("expected fallback to peer-relay/relay after Cone->Symmetric switch; routes=%v", sim.RouteHistory())
	}
	t.Logf("Cone->Symmetric fallback route: %+v", fbRoute)

	_, ackedOnSym, _, _ := drv.Stats()
	if err := drv.WaitAcked(ackedOnSym+12, 8*time.Second); err != nil {
		t.Fatalf("streaming on Symmetric NAT failed: %v (routes=%v)", err, sim.RouteHistory())
	}

	// Switch caller back from Symmetric -> Cone and trigger roam.
	beforeConeIdx := sim.RouteCount()
	sim.SwitchCallerNAT(natlab.Cone)
	sim.TriggerNetChange(link.NetChangeIface, "wifi-cone-2")
	sim.TriggerProbe()

	upRoute, ok := sim.WaitForRoute(12*time.Second, beforeConeIdx, "direct", "direct-wan")
	if !ok {
		t.Fatalf("expected upgrade back to direct after Symmetric->Cone switch; routes=%v", sim.RouteHistory())
	}
	t.Logf("Symmetric->Cone recovered route: %+v", upRoute)

	_, ackedBack, _, _ := drv.Stats()
	if err := drv.WaitAcked(ackedBack+12, 8*time.Second); err != nil {
		t.Fatalf("streaming after Cone recovery failed: %v", err)
	}

	stopWriter()
	sent, _, _, _ := drv.Stats()
	if err := drv.WaitAcked(sent, 8*time.Second); err != nil {
		t.Fatalf("final drain failed: %v", err)
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("byte integrity violation: %v", err)
	}
	if n := sim.targetLn.ResumeSessionCount(); n != 1 {
		t.Fatalf("ResumeSessionCount = %d, want 1", n)
	}
	_ = conn.Close()
	drv.WaitReader()
}

// TestLinkSimDualStackIPv6FailoverToIPv4AndBack verifies that a dual-stack
// (Cone IPv4 + stateful-firewall IPv6) session stays healthy with zero data
// corruption when IPv6 is blackholed (failing over to IPv4/relay), then when
// IPv6 recovers and IPv4 is blackholed (failing over to IPv6/relay), and
// finally when both families recover.
//
// Non-parallel because it installs a deterministic dual-stack PlatformInterface
// snapshot via netiface.SetPlatformInterfaces.
func TestLinkSimDualStackIPv6FailoverToIPv4AndBack(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			IsDefault: true,
			IsUp:      true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("198.51.100.1/24"),
				netip.MustParsePrefix("2001:db8::1/64"),
			},
		},
	})

	opts := defaultSimOptions(202)
	opts.callerNAT = natlab.Cone
	opts.targetNAT = natlab.Cone
	opts.enableIPv6 = true
	opts.v6StatefulFirewall = true
	opts.numPeerRelays = 1
	opts.upgradeDelay = 150 * time.Millisecond
	opts.upgradeCooldown = 250 * time.Millisecond
	sim := newLinkSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := sim.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if rt, ok := sim.WaitForRoute(6*time.Second, 0, "direct", "direct-wan"); !ok {
		t.Fatalf("expected initial direct route on dual-stack, got history=%v", sim.RouteHistory())
	} else {
		t.Logf("initial dual-stack route: %+v", rt)
	}

	drv := newStreamDriver(conn)
	defer drv.Close()
	stopWriter := drv.StartContinuousWriter(20*time.Millisecond, 256)
	defer stopWriter()

	if err := drv.WaitAcked(8, 5*time.Second); err != nil {
		t.Fatalf("initial dual-stack streaming failed: %v", err)
	}

	// Phase 1: Blackhole IPv6; stream must remain healthy over IPv4/relay.
	sim.BlackholeCallerIPv6(true)
	_, acked1, _, _ := drv.Stats()
	if err := drv.WaitAcked(acked1+12, 10*time.Second); err != nil {
		t.Fatalf("streaming during IPv6 blackhole failed: %v (routes=%v)", err, sim.RouteHistory())
	}

	// Phase 2: Recover IPv6 and blackhole IPv4; stream must remain healthy over IPv6/relay.
	sim.BlackholeCallerIPv6(false)
	sim.BlackholeCallerIPv4(true)
	sim.TriggerProbe()
	_, acked2, _, _ := drv.Stats()
	if err := drv.WaitAcked(acked2+12, 10*time.Second); err != nil {
		t.Fatalf("streaming during IPv4 blackhole failed: %v (routes=%v)", err, sim.RouteHistory())
	}

	// Phase 3: Recover all families and drain.
	sim.BlackholeCallerIPv4(false)
	sim.TriggerProbe()
	_, acked3, _, _ := drv.Stats()
	if err := drv.WaitAcked(acked3+10, 8*time.Second); err != nil {
		t.Fatalf("streaming after full recovery failed: %v (routes=%v)", err, sim.RouteHistory())
	}

	stopWriter()
	sent, _, _, _ := drv.Stats()
	if err := drv.WaitAcked(sent, 8*time.Second); err != nil {
		t.Fatalf("final drain failed: %v", err)
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("byte integrity violation: %v", err)
	}
	if n := sim.targetLn.ResumeSessionCount(); n != 1 {
		t.Fatalf("ResumeSessionCount = %d, want 1", n)
	}
	_ = conn.Close()
	drv.WaitReader()
}

// TestLinkSimIPv6OnlyNAT64 verifies dialing, bidirectional byte-integrity
// streaming, and roaming from an IPv6-only NAT64 (RFC 6052 64:ff9b::/96)
// caller to an IPv4-only Public target.
//
// Non-parallel because it mutates global netiface.SetPlatformInterfaces and
// netiface.SetNAT64ForTest.
func TestLinkSimIPv6OnlyNAT64(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			IsDefault: true,
			IsUp:      true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("2001:db8::1/64"),
			},
		},
	})
	nat64Raw := netip.MustParsePrefix("64:ff9b::/96")
	nat64Pfx, ok := netiface.NewNAT64Prefix(nat64Raw)
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}
	t.Cleanup(netiface.SetNAT64ForTest(nat64Pfx))

	opts := defaultSimOptions(203)
	opts.callerNAT = natlab.Cone
	opts.targetNAT = natlab.Public // IPv4-only public target
	opts.enableIPv6 = false        // target is IPv4-only; caller gets IPv6 + NAT64 below
	opts.numPeerRelays = 1
	opts.upgradeDelay = 150 * time.Millisecond
	opts.upgradeCooldown = 250 * time.Millisecond
	sim := newLinkSim(t, opts)

	// Configure caller as IPv6-only with NAT64 Cone gateway.
	sim.SetCallerIPv6(true)
	sim.BlackholeCallerIPv4(true)
	sim.EnableCallerNAT64(nat64Raw, natlab.Cone)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := sim.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial over NAT64: %v", err)
	}
	defer conn.Close()

	if rt, ok := sim.WaitForRoute(8*time.Second, 0, "direct", "direct-wan"); !ok {
		t.Fatalf("expected direct route over NAT64, got history=%v", sim.RouteHistory())
	} else {
		t.Logf("NAT64 initial route: %+v", rt)
	}

	drv := newStreamDriver(conn)
	defer drv.Close()
	stopWriter := drv.StartContinuousWriter(20*time.Millisecond, 256)
	defer stopWriter()

	if err := drv.WaitAcked(10, 6*time.Second); err != nil {
		t.Fatalf("pre-roam NAT64 streaming failed: %v", err)
	}

	// Verify packets actually arrived at targetEP over the IPv4 WAN via NAT64.
	if st := sim.wan.StatsTo(sim.targetEP.PublicAddr()); st.DeliveredPackets == 0 {
		t.Fatalf("expected NAT64-translated UDP packets delivered to target %v, got %+v",
			sim.targetEP.PublicAddr(), st)
	}

	// Roam over NAT64 (rebind NAT64 IPv4 mapping + IPv6 address + NetChange + Probe).
	sim.RebindClientSockets()
	sim.RebindCallerIPv6()
	sim.TriggerNetChange(link.NetChangeIface, "nat64-roam-1")
	sim.TriggerProbe()

	_, ackedAtRoam, _, _ := drv.Stats()
	if err := drv.WaitAcked(ackedAtRoam+15, 10*time.Second); err != nil {
		t.Fatalf("post-roam NAT64 streaming failed: %v (routes=%v)", err, sim.RouteHistory())
	}

	stopWriter()
	sent, _, _, _ := drv.Stats()
	if err := drv.WaitAcked(sent, 8*time.Second); err != nil {
		t.Fatalf("final drain failed: %v", err)
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("byte integrity violation: %v", err)
	}
	if n := sim.targetLn.ResumeSessionCount(); n != 1 {
		t.Fatalf("ResumeSessionCount = %d, want 1", n)
	}
	_ = conn.Close()
	drv.WaitReader()
}

// TestLinkSimSplitTunnelSTUNDirectAndRoam verifies that a caller behind a
// rule-based split-tunnel VPN (where primary STUN exits directly and secondary
// STUN exits via a proxy with a distinct public IP) dials cleanly (direct or
// peer-relay, no wedge) and survives a roam with continuous data integrity.
func TestLinkSimSplitTunnelSTUNDirectAndRoam(t *testing.T) {
	t.Parallel()

	opts := defaultSimOptions(204)
	opts.callerNAT = natlab.Cone
	opts.targetNAT = natlab.Cone
	opts.splitTunnelSTUN = true
	opts.numPeerRelays = 1
	opts.upgradeDelay = 150 * time.Millisecond
	opts.upgradeCooldown = 250 * time.Millisecond
	sim := newLinkSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := sim.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial under split-tunnel STUN: %v", err)
	}
	defer conn.Close()

	if rt, ok := sim.WaitForRoute(8*time.Second, 0, "direct", "direct-wan", "peer-relay"); !ok {
		t.Fatalf("expected direct or peer-relay route under split-tunnel STUN, got history=%v", sim.RouteHistory())
	} else {
		t.Logf("split-tunnel initial route: %+v", rt)
	}

	drv := newStreamDriver(conn)
	defer drv.Close()
	stopWriter := drv.StartContinuousWriter(20*time.Millisecond, 256)
	defer stopWriter()

	if err := drv.WaitAcked(10, 6*time.Second); err != nil {
		t.Fatalf("pre-roam split-tunnel streaming failed: %v", err)
	}

	// Roam and verify continuous data integrity.
	sim.RebindClientSockets()
	sim.TriggerNetChange(link.NetChangeIface, "split-roam-1")
	sim.TriggerProbe()

	_, ackedAtRoam, _, _ := drv.Stats()
	if err := drv.WaitAcked(ackedAtRoam+15, 10*time.Second); err != nil {
		t.Fatalf("post-roam split-tunnel streaming failed: %v (routes=%v)", err, sim.RouteHistory())
	}

	stopWriter()
	sent, _, _, _ := drv.Stats()
	if err := drv.WaitAcked(sent, 8*time.Second); err != nil {
		t.Fatalf("final drain failed: %v", err)
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("byte integrity violation: %v", err)
	}
	if n := sim.targetLn.ResumeSessionCount(); n != 1 {
		t.Fatalf("ResumeSessionCount = %d, want 1", n)
	}
	_ = conn.Close()
	drv.WaitReader()
}
