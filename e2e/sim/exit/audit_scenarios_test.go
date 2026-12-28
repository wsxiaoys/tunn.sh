package exitsim

import (
	"context"
	"slices"
	"testing"
	"time"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/testing/natlab"
)

// TestExitSimAMPMidSessionHardBlackhole probes Scenario A:
// AMP-1 stops forwarding 100% of packets mid-session (hard crash / blackhole)
// while TCP/UDP traffic is active. Direct is unavailable; AMP-2 is healthy at
// the same baseline latency as AMP-1.
func TestExitSimAMPMidSessionHardBlackhole(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(501)
	opts.probeDelay = 200 * time.Millisecond
	opts.minDwell = 200 * time.Millisecond
	opts.healthInterval = 80 * time.Millisecond
	opts.probeBackoff = []time.Duration{200 * time.Millisecond, 400 * time.Millisecond}
	sim := newExitSim(t, opts)

	// Force initial session onto AMP-1 (direct unavailable, AMP-2 disabled initially).
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{LossRate: 1.0})
	sim.amp2.Enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil {
		t.Fatalf("Select(exit-a via AMP-1): %v", err)
	}
	if st != exit.StatusPeerRelay || sim.client.RemoteIP() != sim.amp1.EP.PublicAddr().Addr() {
		t.Fatalf("initial status=%q remote=%v, want peer-relay on AMP-1 (%v)",
			st, sim.client.RemoteIP(), sim.amp1.EP.PublicAddr().Addr())
	}
	if err := sim.echoTCP(ctx, "amp1-before-blackhole"); err != nil {
		t.Fatalf("echoTCP before blackhole: %v", err)
	}

	// Enable healthy AMP-2 (same 25ms latency as AMP-1 had before crash), then
	// hard-blackhole AMP-1 mid-session while traffic is actively pumped.
	sim.amp2.Enabled.Store(true)
	blackholedAt := time.Now()
	sim.BlackholeAMP(sim.amp1, true)

	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	// Wait up to 10s (>= 3x PeerRelayProbeTimeout 3s + probeDelay 200ms) for
	// exit.Client to detect the dead AMP-1, mark it degraded, and switch to
	// healthy AMP-2.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if sim.client.RemoteIP() == sim.amp2.EP.PublicAddr().Addr() {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	elapsed := time.Since(blackholedAt)
	degraded := sim.getDegradedRelays()
	t.Logf("AMP-1 hard blackhole after %s: status=%q remoteIP=%v amp1=%v amp2=%v degradedRelays=%v relayCalls=%d",
		elapsed.Round(time.Millisecond), sim.client.Status(), sim.client.RemoteIP(),
		sim.amp1.EP.PublicAddr().Addr(), sim.amp2.EP.PublicAddr().Addr(),
		degraded, len(sim.getRelayCalls()))

	if sim.client.RemoteIP() != sim.amp2.EP.PublicAddr().Addr() {
		t.Fatalf("stalled on 100%%-blackholed AMP-1 for %s (status=%q remoteIP=%v degradedRelays=%v); failed to fail over to healthy AMP-2 (%v)",
			elapsed.Round(time.Millisecond), sim.client.Status(), sim.client.RemoteIP(), degraded, sim.amp2.EP.PublicAddr().Addr())
	}
	if !slices.Contains(degraded, "amp-1") {
		t.Fatalf("expected amp-1 to be marked degraded, got degradedRelays=%v", degraded)
	}
	stopPump()
	if err := sim.echoTCP(ctx, "amp2-after-failover"); err != nil {
		t.Fatalf("echoTCP on AMP-2 after failover: %v", err)
	}
}

// TestExitSimAsymmetricDownlinkLoss probes Scenario B:
// Downlink (exit -> caller) has heavy packet loss (45%) while uplink
// (caller -> exit) is clean (0% loss, 10ms latency). Verifies whether
// exit.Client / exit_porthop reacts and switches to clean AMP-1.
func TestExitSimAsymmetricDownlinkLoss(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(502)
	opts.probeDelay = 120 * time.Millisecond
	opts.minDwell = 200 * time.Millisecond
	opts.healthInterval = 80 * time.Millisecond
	sim := newExitSim(t, opts)
	sim.amp1.Enabled.Store(false)
	sim.amp2.Enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil {
		t.Fatalf("Select(exit-a): %v", err)
	}
	if st != exit.StatusDirectWAN {
		t.Fatalf("initial status=%q, want %q", st, exit.StatusDirectWAN)
	}
	sim.amp1.Enabled.Store(true)
	if err := sim.echoTCP(ctx, "asym-before"); err != nil {
		t.Fatalf("echoTCP before: %v", err)
	}

	// Apply 45% loss + 120ms latency ONLY on downlink (exit-a -> client).
	// Uplink (client -> exit-a) stays clean (10ms, 0% loss).
	sim.SetDirectDownlinkImpairment(sim.exitA, natlab.Impairment{
		Latency:  120 * time.Millisecond,
		LossRate: 0.45,
	})

	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	started := time.Now()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if sim.client.Status() == exit.StatusPeerRelay {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	hopped, exhausted := sim.getPortHopStats()
	t.Logf("asymmetric downlink loss after %s: status=%q remoteIP=%v portHopped=%d portHopExhausted=%d",
		time.Since(started).Round(time.Millisecond), sim.client.Status(), sim.client.RemoteIP(), hopped, exhausted)

	if sim.client.Status() != exit.StatusPeerRelay {
		t.Fatalf("did not switch to AMP-1 under 45%% asymmetric downlink loss after %s (status=%q)",
			time.Since(started).Round(time.Millisecond), sim.client.Status())
	}
	stopPump()
	if err := sim.echoTCP(ctx, "asym-via-amp1"); err != nil {
		t.Fatalf("echoTCP after switch to AMP-1: %v", err)
	}
}

// TestExitSimSilent5TupleBlackhole probes Scenario C:
// An active direct QUIC 5-tuple goes 100% blackholed (via BlackholeExistingFlows)
// while new client source ports pass cleanly and active traffic is being sent.
// Measures exact recovery time and checks whether exit_porthop triggers or
// stalls until QUIC idle timeout.
func TestExitSimSilent5TupleBlackhole(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(503)
	opts.portHopMaxHops = 2
	opts.portHopInterval = 80 * time.Millisecond
	opts.portHopCooldown = 120 * time.Millisecond
	opts.healthInterval = 80 * time.Millisecond
	sim := newExitSim(t, opts)
	sim.amp1.Enabled.Store(false)
	sim.amp2.Enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil {
		t.Fatalf("Select(exit-a): %v", err)
	}
	if st != exit.StatusDirectWAN {
		t.Fatalf("initial status=%q, want %q", st, exit.StatusDirectWAN)
	}
	if err := sim.echoTCP(ctx, "before-5tuple-blackhole"); err != nil {
		t.Fatalf("echoTCP before: %v", err)
	}

	// Blackhole ONLY existing 5-tuples on exit-a; fresh client source ports
	// pass cleanly at baseline 10ms latency.
	blackholedAt := time.Now()
	blocked := sim.exitA.EP.BlackholeExistingFlows()
	if len(blocked) == 0 {
		t.Fatalf("expected at least one existing client flow to blackhole")
	}

	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	// Wait up to 4s to see if exit_porthop recovers onto a fresh source port.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		hopped, exhausted := sim.getPortHopStats()
		if hopped >= 1 || exhausted >= 1 || sim.client.Status() == exit.StatusIdle {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	elapsed := time.Since(blackholedAt)
	hopped, exhausted := sim.getPortHopStats()
	t.Logf("silent 5-tuple blackhole after %s: status=%q portHopped=%d portHopExhausted=%d blocked=%v",
		elapsed.Round(time.Millisecond), sim.client.Status(), hopped, exhausted, blocked)

	if hopped == 0 && exhausted == 0 && sim.client.Status() != exit.StatusIdle {
		t.Fatalf("stalled for %s on 100%% silent 5-tuple blackhole: exit_porthop did NOT trigger (hopped=%d exhausted=%d status=%q)",
			elapsed.Round(time.Millisecond), hopped, exhausted, sim.client.Status())
	}
	stopPump()
	if err := sim.echoTCP(ctx, "after-5tuple-blackhole"); err != nil {
		t.Fatalf("echoTCP after 5-tuple recovery: %v", err)
	}
}
