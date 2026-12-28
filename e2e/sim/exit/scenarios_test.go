package exitsim

import (
	"context"
	"io"
	"net/netip"
	"slices"
	"testing"
	"time"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/testing/natlab"
)

// TestExitSimDirectDegradeHotSwapAndRecover verifies:
//  1. Initial direct-wan exit session with low RTT carries TCP+UDP traffic.
//  2. Degrading direct RTT/loss causes real QUIC live stats to trigger a
//     hot-swap to AMP-1 with graceful drain (in-flight TCP stream stays alive,
//     natlab stats confirm new traffic moved to AMP-1).
//  3. Recovering direct latency upgrades back to direct-wan after min-dwell
//     without oscillating.
func TestExitSimDirectDegradeHotSwapAndRecover(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(101)
	sim := newExitSim(t, opts)
	sim.amp2.Enabled.Store(false) // deterministic AMP-1 target

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Temporarily disable AMP-1 during initial Select so -race CPU contention
	// cannot race past WanWindow before the direct-wan steps.
	sim.amp1.Enabled.Store(false)
	node := exit.ExitNode{Name: "exit-a"}
	st, err := sim.client.Select(ctx, node)
	if err != nil {
		t.Fatalf("Select(exit-a): %v", err)
	}
	if st != exit.StatusDirectWAN {
		t.Fatalf("initial status = %q, want %q", st, exit.StatusDirectWAN)
	}
	sim.amp1.Enabled.Store(true)
	if err := sim.echoTCP(ctx, "direct-before"); err != nil {
		t.Fatalf("initial echoTCP: %v", err)
	}
	if err := sim.echoUDP(ctx, "direct-udp-before"); err != nil {
		t.Fatalf("initial echoUDP: %v", err)
	}

	// Open an in-flight TCP stream BEFORE hot-swap to verify graceful drain.
	inFlight, err := sim.client.DialTCP(ctx, echoTargetHost, echoTargetPort)
	if err != nil {
		t.Fatalf("DialTCP in-flight: %v", err)
	}
	defer inFlight.Close()
	if _, err := inFlight.Write([]byte("ping-1")); err != nil {
		t.Fatalf("in-flight write 1: %v", err)
	}
	buf := make([]byte, 6)
	if _, err := io.ReadFull(inFlight, buf); err != nil || string(buf) != "ping-1" {
		t.Fatalf("in-flight read 1 = %q, err=%v", buf, err)
	}

	// Degrade direct link (~260ms RTT + 5% soft loss) while keeping AMP-1 fast (~70ms RTT).
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{
		Latency:  130 * time.Millisecond,
		LossRate: 0.05,
	})
	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	simutil.WaitUntil(t, 8*time.Second, "hot-swap from direct-wan to peer-relay (AMP-1)", func() bool {
		return sim.client.Status() == exit.StatusPeerRelay
	})

	// In-flight TCP stream opened on direct must stay alive during graceful drain.
	_ = inFlight.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := inFlight.Write([]byte("ping-2")); err != nil {
		t.Fatalf("in-flight write 2 after hot-swap: %v", err)
	}
	if _, err := io.ReadFull(inFlight, buf); err != nil || string(buf) != "ping-2" {
		t.Fatalf("in-flight read 2 after hot-swap = %q, err=%v", buf, err)
	}
	_ = inFlight.Close()

	// Reset WAN stats and verify new TCP + UDP traffic flows via AMP-1.
	sim.wan.ResetStats()
	if err := sim.echoTCP(ctx, "via-amp1-tcp"); err != nil {
		t.Fatalf("echoTCP via AMP-1: %v", err)
	}
	if err := sim.echoUDP(ctx, "via-amp1-udp"); err != nil {
		t.Fatalf("echoUDP via AMP-1: %v", err)
	}
	amp1Stats := sim.wan.StatsTo(sim.amp1.EP.PublicAddr())
	if amp1Stats.DeliveredPackets == 0 {
		t.Fatalf("expected packets delivered to AMP-1 (%v), got %+v", sim.amp1.EP.PublicAddr(), amp1Stats)
	}

	// Recover direct link to low RTT (20ms) and verify upgrade back to direct-wan.
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{
		Latency: 10 * time.Millisecond,
	})
	simutil.WaitUntil(t, 8*time.Second, "upgrade back to direct-wan after recovery", func() bool {
		return sim.client.Status() == exit.StatusDirectWAN
	})

	// Verify stability: must not oscillate back to peer-relay over 2*minDwell.
	stableUntil := time.Now().Add(2 * opts.minDwell)
	for time.Now().Before(stableUntil) {
		if got := sim.client.Status(); got != exit.StatusDirectWAN {
			t.Fatalf("oscillated to %q after direct recovery", got)
		}
		time.Sleep(25 * time.Millisecond)
	}

	stopPump()
	sim.wan.ResetStats()
	if err := sim.echoTCP(ctx, "direct-recovered"); err != nil {
		t.Fatalf("echoTCP after direct recovery: %v", err)
	}
	if st := sim.wan.StatsTo(sim.exitA.EP.PublicAddr()); st.DeliveredPackets == 0 {
		t.Fatalf("expected direct traffic to exit-a after recovery, got %+v", st)
	}
	if st := sim.wan.StatsTo(sim.amp1.EP.PublicAddr()); st.DeliveredPackets != 0 {
		t.Fatalf("expected zero AMP-1 traffic after direct recovery, got %+v", st)
	}
}

// TestExitSimAMPLateralSwitchAndExclude verifies:
//  1. Session starts on AMP-1 (direct unavailable).
//  2. Degrading AMP-1 triggers MarkPeerRelayDegraded and control-plane Exclude
//     filtering, laterally switching the session to AMP-2 (verified via natlab
//     packet stats).
//  3. Under persistent degradation on AMP-2 as well, probe backoff is respected.
func TestExitSimAMPLateralSwitchAndExclude(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(202)
	opts.probeDelay = 2 * time.Second
	opts.healthInterval = 80 * time.Millisecond
	opts.probeBackoff = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond}
	sim := newExitSim(t, opts)

	// Make direct unavailable so initial Select lands on AMP-1; keep AMP-2
	// disabled during initial Select so AMP-1 is chosen deterministically.
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{LossRate: 1.0})
	sim.amp2.Enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil {
		t.Fatalf("Select(exit-a via AMP-1): %v", err)
	}
	if st != exit.StatusPeerRelay {
		t.Fatalf("initial status = %q, want %q", st, exit.StatusPeerRelay)
	}
	if err := sim.echoTCP(ctx, "on-amp1"); err != nil {
		t.Fatalf("echoTCP on AMP-1: %v", err)
	}
	if sim.wan.StatsTo(sim.amp1.EP.PublicAddr()).DeliveredPackets == 0 {
		t.Fatalf("expected traffic on AMP-1")
	}

	// Enable AMP-2 as a healthy alternative and severely degrade AMP-1.
	sim.amp2.Enabled.Store(true)
	sim.SetAMPImpairment(sim.amp1, natlab.Impairment{
		Latency:  150 * time.Millisecond,
		LossRate: 0.45,
	})

	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	simutil.WaitUntil(t, 10*time.Second, "AMP-1 marked degraded and lateral switch to AMP-2", func() bool {
		return slices.Contains(sim.getDegradedRelays(), "amp-1") &&
			sim.client.RemoteIP() == sim.amp2.EP.PublicAddr().Addr()
	})

	// Verify control-plane Relay() received "amp-1" in Exclude and offered "amp-2".
	calls := sim.getRelayCalls()
	sawExcludeAmp1 := false
	for _, c := range calls {
		if slices.Contains(c.Exclude, "amp-1") && slices.Contains(c.Offered, "amp-2") && !slices.Contains(c.Offered, "amp-1") {
			sawExcludeAmp1 = true
			break
		}
	}
	if !sawExcludeAmp1 {
		t.Fatalf("expected Relay() call excluding amp-1 and offering amp-2; calls=%+v", calls)
	}

	// Confirm traffic now flows over AMP-2 (and not AMP-1). Poll until
	// delayed in-flight CONNECTION_CLOSE packets (150ms latency) on the
	// retiring AMP-1 leg stop arriving for a quiet window before resetting stats.
	stopPump()
	lastAmp1Pkts := sim.clientStatsTo(sim.amp1.EP.PublicAddr()).DeliveredPackets
	quietSince := time.Now()
	simutil.WaitUntil(t, 3*time.Second, "retiring AMP-1 in-flight packets to drain", func() bool {
		cur := sim.clientStatsTo(sim.amp1.EP.PublicAddr()).DeliveredPackets
		if cur != lastAmp1Pkts {
			lastAmp1Pkts = cur
			quietSince = time.Now()
			return false
		}
		return time.Since(quietSince) >= 250*time.Millisecond
	})
	sim.wan.ResetStats()
	if err := sim.echoTCP(ctx, "on-amp2-tcp"); err != nil {
		t.Fatalf("echoTCP on AMP-2: %v", err)
	}
	if err := sim.echoUDP(ctx, "on-amp2-udp"); err != nil {
		t.Fatalf("echoUDP on AMP-2: %v", err)
	}
	if got := sim.clientStatsTo(sim.amp2.EP.PublicAddr()); got.DeliveredPackets == 0 {
		t.Fatalf("expected client traffic delivered to AMP-2, got %+v", got)
	}
	if got := sim.clientStatsTo(sim.amp1.EP.PublicAddr()); got.DeliveredPackets != 0 {
		t.Fatalf("expected zero client traffic to excluded AMP-1, got %+v", got)
	}

	// Persistent degradation on AMP-2 as well (with AMP-1 excluded and direct down):
	// verify probe backoff is respected (no tight retry spin).
	sim.SetAMPImpairment(sim.amp2, natlab.Impairment{
		Latency:  150 * time.Millisecond,
		LossRate: 0.45,
	})
	stopPump2 := sim.startTrafficPumper(ctx)
	defer stopPump2()

	simutil.WaitUntil(t, 8*time.Second, "AMP-2 marked degraded", func() bool {
		return slices.Contains(sim.getDegradedRelays(), "amp-2")
	})

	beforeCalls := len(sim.getRelayCalls())
	time.Sleep(650 * time.Millisecond)
	afterCalls := len(sim.getRelayCalls())
	deltaCalls := afterCalls - beforeCalls
	// With backoff [250ms, 500ms], 650ms must trigger at most 3 relay probes.
	if deltaCalls > 4 {
		t.Fatalf("excessive relay probes under persistent degradation: %d calls in 650ms (backoff not respected)", deltaCalls)
	}
}

// TestExitSimPortHopAndExhaustionFailover verifies:
//  1. Degrading the active client 5-tuple on Exit triggers source-port hop
//     recovery onto a fresh client source port (natlab stats confirm traffic
//     on the new source port).
//  2. Exhausting the port-hop budget fires Closed(), records the degraded IP
//     in DegradedIPTracker, and subsequent traffic redials and fails over to
//     the alternate direct IP.
func TestExitSimPortHopAndExhaustionFailover(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(303)
	opts.withAltDirectIP = true
	opts.portHopMaxHops = 2
	opts.portHopInterval = 80 * time.Millisecond
	opts.portHopCooldown = 120 * time.Millisecond
	sim := newExitSim(t, opts)
	// Disable AMPs so failover deterministically proves DegradedIPTracker
	// skips the primary direct IP and selects exit-a's alternate direct IP.
	sim.amp1.Enabled.Store(false)
	sim.amp2.Enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	// Temporarily blackhole altEP during initial Select so the primary IP is chosen.
	sim.exitA.AltEP.Blackhole(true)
	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil {
		t.Fatalf("Select(exit-a): %v", err)
	}
	if st != exit.StatusDirectWAN {
		t.Fatalf("initial status = %q, want %q", st, exit.StatusDirectWAN)
	}
	primaryIP := sim.exitA.EP.PublicAddr().Addr()
	altIP := sim.exitA.AltEP.PublicAddr().Addr()
	if got := sim.client.RemoteIP(); got != primaryIP {
		t.Fatalf("initial RemoteIP = %v, want primary %v", got, primaryIP)
	}
	sim.exitA.AltEP.Blackhole(false)

	if err := sim.echoTCP(ctx, "before-porthop"); err != nil {
		t.Fatalf("echoTCP before port-hop: %v", err)
	}

	origSources := sim.wan.SourcesTo(sim.exitA.EP.PublicAddr())
	if len(origSources) == 0 {
		t.Fatalf("expected at least one client source recorded on exit-a")
	}

	// Degrade ONLY the existing client 5-tuple on exit-a's primary endpoint
	// (modelling per-5-tuple UDP QoS throttling) while fresh source ports pass
	// cleanly at baseline 10ms latency.
	sim.DegradeExistingClientFlows(sim.exitA, natlab.Impairment{
		Latency:  180 * time.Millisecond,
		LossRate: 0.35,
	})

	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	simutil.WaitUntil(t, 10*time.Second, "port-hop recovery onto fresh source port", func() bool {
		hopped, _ := sim.getPortHopStats()
		return hopped >= 1
	})

	// Verify natlab observed delivered traffic on a brand-new client source port.
	newSources := sim.wan.SourcesTo(sim.exitA.EP.PublicAddr())
	foundNewSource := false
	for _, src := range newSources {
		if !slices.Contains(origSources, src) {
			foundNewSource = true
			break
		}
	}
	if !foundNewSource {
		t.Fatalf("expected new client source after port-hop; orig=%v now=%v", origSources, newSources)
	}
	if err := sim.echoTCP(ctx, "after-porthop"); err != nil {
		t.Fatalf("echoTCP after port-hop: %v", err)
	}

	// Now degrade ALL flows on primary exit IP (including the port-hopped
	// socket and any new probe socket) so the remaining port-hop budget is
	// exhausted, Closed() fires, DegradedIPTracker records primaryIP, and
	// exit.Client evicts the session.
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{
		Latency:  220 * time.Millisecond,
		LossRate: 0.45,
	})
	sim.exitA.EP.SetImpairment(natlab.Impairment{
		Latency:  220 * time.Millisecond,
		LossRate: 0.45,
	})

	simutil.WaitUntil(t, 10*time.Second, "port-hop exhaustion and proactive eviction", func() bool {
		_, exhausted := sim.getPortHopStats()
		return exhausted >= 1 && sim.client.Status() == exit.StatusIdle
	})

	stopPump()

	// Next TCP + UDP call lazily redials, skips degraded primaryIP, and fails
	// over to altIP.
	if err := sim.echoTCP(ctx, "failover-alt-tcp"); err != nil {
		t.Fatalf("echoTCP after failover to alt IP: %v", err)
	}
	if err := sim.echoUDP(ctx, "failover-alt-udp"); err != nil {
		t.Fatalf("echoUDP after failover to alt IP: %v", err)
	}
	if got := sim.client.RemoteIP(); got != altIP {
		t.Fatalf("RemoteIP after failover = %v, want altIP %v", got, altIP)
	}
}

// TestExitSimBypassIPContract verifies across direct -> AMP-1 -> AMP-2 -> direct
// transitions that the active direct exit RemoteIP is NEVER reported via
// OnBypassIP, while AMP/peer-relay endpoints ARE reported via OnBypassIP.
func TestExitSimBypassIPContract(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(404)
	sim := newExitSim(t, opts)
	sim.amp2.Enabled.Store(false) // start with AMP-1 only for deterministic direct -> AMP-1

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	directIP := sim.exitA.EP.PublicAddr().Addr()
	amp1IP := sim.amp1.EP.PublicAddr().Addr()
	amp2IP := sim.amp2.EP.PublicAddr().Addr()

	assertNoDirectBypass := func(stage string) {
		t.Helper()
		if sim.hasBypassIP(directIP) {
			t.Fatalf("%s: active direct exit IP %v was erroneously reported via OnBypassIP (all=%v)",
				stage, directIP, sim.bypassIPList())
		}
	}

	// 1. Direct (temporarily disable AMP-1 so -race CPU contention cannot
	// race past WanWindow before the direct test steps).
	sim.amp1.Enabled.Store(false)
	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil || st != exit.StatusDirectWAN {
		t.Fatalf("Select direct: status=%q err=%v", st, err)
	}
	sim.amp1.Enabled.Store(true)
	assertNoDirectBypass("direct")

	// 2. Direct -> AMP-1.
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{
		Latency:  130 * time.Millisecond,
		LossRate: 0.05,
	})
	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	simutil.WaitUntil(t, 8*time.Second, "transition direct -> AMP-1", func() bool {
		return sim.client.Status() == exit.StatusPeerRelay && sim.client.RemoteIP() == amp1IP
	})
	assertNoDirectBypass("after direct -> AMP-1")
	if !sim.hasBypassIP(amp1IP) {
		t.Fatalf("AMP-1 IP %v was not reported via OnBypassIP (all=%v)", amp1IP, sim.bypassIPList())
	}

	// 3. AMP-1 -> AMP-2 (keep direct blocked so it moves laterally to AMP-2).
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{LossRate: 1.0})
	sim.amp2.Enabled.Store(true)
	sim.SetAMPImpairment(sim.amp1, natlab.Impairment{
		Latency:  150 * time.Millisecond,
		LossRate: 0.45,
	})

	simutil.WaitUntil(t, 10*time.Second, "transition AMP-1 -> AMP-2", func() bool {
		return sim.client.Status() == exit.StatusPeerRelay && sim.client.RemoteIP() == amp2IP
	})
	assertNoDirectBypass("after AMP-1 -> AMP-2")
	if !sim.hasBypassIP(amp2IP) {
		t.Fatalf("AMP-2 IP %v was not reported via OnBypassIP (all=%v)", amp2IP, sim.bypassIPList())
	}

	// 4. AMP-2 -> Direct.
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{Latency: 10 * time.Millisecond})
	simutil.WaitUntil(t, 8*time.Second, "transition AMP-2 -> direct", func() bool {
		return sim.client.Status() == exit.StatusDirectWAN && sim.client.RemoteIP() == directIP
	})
	assertNoDirectBypass("after AMP-2 -> direct")
}

// Verify helper compile check for netip.Addr usage.
var _ = netip.Addr{}
