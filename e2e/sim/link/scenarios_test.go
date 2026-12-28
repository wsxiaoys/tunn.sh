package linksim

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/testing/natlab"
)

// TestLinkSimSilentBlackholeDirectToRelayAndUpgradeBack verifies that an active
// direct QUIC resumed stream under continuous bidirectional load detects a 100%
// silent direct UDP blackhole quickly, fails over to relay/peer-relay with zero
// byte loss or session rebuild, and upgrades back to direct once UDP recovers.
func TestLinkSimSilentBlackholeDirectToRelayAndUpgradeBack(t *testing.T) {
	t.Parallel()

	opts := defaultSimOptions(101)
	opts.disablePeerRelay = true // isolate direct <-> central relay failover and upgrade-back
	opts.pingInterval = 0        // use production default (5s) to verify WriteProbeDelay/hedge detection
	opts.upgradeDelay = 200 * time.Millisecond
	opts.upgradeCooldown = 300 * time.Millisecond
	opts.upgradeBackoff = []time.Duration{250 * time.Millisecond, 400 * time.Millisecond}
	sim := newLinkSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := sim.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	// Ensure we start on a direct path (direct-wan or direct).
	if rt, ok := sim.WaitForRoute(5*time.Second, 0, "direct", "direct-wan"); !ok {
		t.Fatalf("expected initial direct route, got history=%v", sim.RouteHistory())
	} else {
		t.Logf("initial route: %+v", rt)
	}

	drv := newStreamDriver(conn)
	defer drv.Close()
	stopWriter := drv.StartContinuousWriter(20*time.Millisecond, 512)

	// Confirm healthy direct streaming before fault injection.
	if err := drv.WaitAcked(10, 5*time.Second); err != nil {
		t.Fatalf("pre-blackhole streaming failed: %v", err)
	}
	directBefore := sim.ClientStatsTo(sim.targetEP.PublicAddr())
	if directBefore.DeliveredPackets == 0 {
		t.Fatalf("expected direct UDP packets delivered to target before blackhole, got %+v", directBefore)
	}

	// Inject 100% silent direct UDP blackhole while streaming.
	beforeIdx := sim.RouteCount()
	blackholeAt := time.Now()
	sim.BlackholeDirect(true)

	// Failover should happen swiftly via write-probe/hedge/dead-timeout without a 60s stall.
	failoverRoute, ok := sim.WaitForRoute(12*time.Second, beforeIdx, "relay", "peer-relay")
	if !ok {
		t.Fatalf("did not fail over from silent direct blackhole within 12s; routes=%v", sim.RouteHistory())
	}
	failoverDur := time.Since(blackholeAt)
	t.Logf("silent direct blackhole -> %s in %s", failoverRoute.Kind, failoverDur)

	// Verify continuous streaming resumes on the failover path with zero loss.
	_, ackedAtFailover, _, _ := drv.Stats()
	if err := drv.WaitAcked(ackedAtFailover+15, 8*time.Second); err != nil {
		t.Fatalf("post-failover streaming failed: %v (routes=%v)", err, sim.RouteHistory())
	}
	if n := sim.targetLn.ResumeSessionCount(); n != 1 {
		t.Fatalf("ResumeSessionCount after failover = %d, want 1", n)
	}

	// Recover direct UDP and verify background upgrade swaps back to direct.
	beforeUpgradeIdx := sim.RouteCount()
	recoverAt := time.Now()
	sim.BlackholeDirect(false)

	upgradeRoute, ok := sim.WaitForRoute(12*time.Second, beforeUpgradeIdx, "direct", "direct-wan")
	if !ok {
		t.Fatalf("did not upgrade back to direct after UDP recovery; routes=%v", sim.RouteHistory())
	}
	t.Logf("recovered direct UDP -> upgraded to %s in %s", upgradeRoute.Kind, time.Since(recoverAt))

	// Continue streaming on upgraded direct path, then stop writer and drain all frames.
	directAtUpgrade := sim.ClientStatsTo(sim.targetEP.PublicAddr())
	_, ackedAtUpgrade, _, _ := drv.Stats()
	if err := drv.WaitAcked(ackedAtUpgrade+15, 8*time.Second); err != nil {
		t.Fatalf("post-upgrade streaming failed: %v", err)
	}
	directAfter := sim.ClientStatsTo(sim.targetEP.PublicAddr())
	if directAfter.DeliveredPackets <= directAtUpgrade.DeliveredPackets {
		t.Fatalf("expected direct UDP packets to resume after upgrade-back: before=%d after=%d",
			directAtUpgrade.DeliveredPackets, directAfter.DeliveredPackets)
	}
	stopWriter()
	sent, _, _, _ := drv.Stats()
	if err := drv.WaitAcked(sent, 5*time.Second); err != nil {
		t.Fatalf("final drain failed: %v", err)
	}
	if err := drv.IntegrityErr(); err != nil {
		t.Fatalf("byte integrity violation: %v", err)
	}
	if n := sim.targetLn.ResumeSessionCount(); n != 1 {
		t.Fatalf("ResumeSessionCount after upgrade-back = %d, want 1", n)
	}
	_ = conn.Close()
	drv.WaitReader()
}

// TestLinkSimSilentBlackholePeerRelayFailover verifies that a Symmetric <->
// Symmetric session riding an in-room Geneve peer-relay under active streaming
// detects a 100% silent blackhole on that peer-relay and fails over cleanly to
// central relay (or alternate peer-relay) with zero byte loss.
func TestLinkSimSilentBlackholePeerRelayFailover(t *testing.T) {
	t.Parallel()

	opts := defaultSimOptions(102)
	opts.callerNAT = natlab.Symmetric
	opts.targetNAT = natlab.Symmetric
	opts.directCandidates = false
	opts.numPeerRelays = 2
	opts.pingInterval = 0         // use production default (5s) to verify WriteProbeDelay/hedge detection
	opts.disableRelayFirst = true // land directly on peer-relay first
	opts.headStart = 30 * time.Millisecond
	opts.wanWindow = 60 * time.Millisecond
	opts.peerRelayWindow = 3 * time.Second
	sim := newLinkSim(t, opts)

	// Start with only peer-relay-1 enabled so we know deterministically which
	// peer-relay carries the active session.
	sim.peerRelays[1].enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := sim.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if rt, ok := sim.WaitForRoute(6*time.Second, 0, "peer-relay"); !ok {
		t.Fatalf("expected initial peer-relay route, got history=%v", sim.RouteHistory())
	} else {
		t.Logf("initial route: %+v", rt)
	}

	drv := newStreamDriver(conn)
	defer drv.Close()
	stopWriter := drv.StartContinuousWriter(20*time.Millisecond, 512)

	if err := drv.WaitAcked(10, 5*time.Second); err != nil {
		t.Fatalf("pre-blackhole peer-relay streaming failed: %v", err)
	}
	prBefore := sim.ClientStatsTo(sim.peerRelays[0].ep.PublicAddr())
	if prBefore.DeliveredPackets == 0 {
		t.Fatalf("expected peer-relay-1 UDP packets before blackhole, got %+v", prBefore)
	}

	// Enable peer-relay-2 as a healthy alternate, then silently blackhole peer-relay-1.
	sim.peerRelays[1].enabled.Store(true)
	beforeIdx := sim.RouteCount()
	blackholeAt := time.Now()
	sim.BlackholePeerRelay(sim.peerRelays[0], true)

	failoverRoute, ok := sim.WaitForRoute(12*time.Second, beforeIdx, "relay", "peer-relay")
	if !ok {
		t.Fatalf("did not fail over from silent peer-relay blackhole within 12s; routes=%v", sim.RouteHistory())
	}
	t.Logf("silent peer-relay-1 blackhole -> %s in %s", failoverRoute.Kind, time.Since(blackholeAt))

	_, ackedAtFailover, _, _ := drv.Stats()
	if err := drv.WaitAcked(ackedAtFailover+15, 8*time.Second); err != nil {
		t.Fatalf("post-failover streaming failed: %v (routes=%v)", err, sim.RouteHistory())
	}

	stopWriter()
	sent, _, _, _ := drv.Stats()
	if err := drv.WaitAcked(sent, 5*time.Second); err != nil {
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

// TestLinkSimAsymmetricDownlinkLossFailover verifies behavior when an active
// direct QUIC link suffers heavy downlink-only loss and elevated RTT while
// streaming bidirectionally.
func TestLinkSimAsymmetricDownlinkLossFailover(t *testing.T) {
	t.Parallel()

	opts := defaultSimOptions(103)
	opts.disablePeerRelay = true
	opts.centralRelayLatency = 25 * time.Millisecond // ~50ms RTT, clearly better than degraded direct
	opts.degradeCheckInterval = 100 * time.Millisecond
	opts.degradeConfirmDelay = 200 * time.Millisecond
	sim := newLinkSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := sim.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if _, ok := sim.WaitForRoute(5*time.Second, 0, "direct", "direct-wan"); !ok {
		t.Fatalf("expected initial direct route, got history=%v", sim.RouteHistory())
	}

	drv := newStreamDriver(conn)
	defer drv.Close()
	stopWriter := drv.StartContinuousWriter(15*time.Millisecond, 512)

	if err := drv.WaitAcked(10, 5*time.Second); err != nil {
		t.Fatalf("pre-degrade streaming failed: %v", err)
	}

	// Inject severe asymmetric downlink-only degradation: clean uplink (10ms, 0% loss),
	// severely degraded downlink (220ms one-way + 35% loss).
	beforeIdx := sim.RouteCount()
	degradeAt := time.Now()
	sim.SetDirectAsymmetricImpairment(
		natlab.Impairment{Latency: 10 * time.Millisecond},
		natlab.Impairment{Latency: 220 * time.Millisecond, LossRate: 0.35},
	)

	// Should detect severe downlink RTT/loss degradation and fail over to central relay.
	failoverRoute, ok := sim.WaitForRoute(12*time.Second, beforeIdx, "relay", "peer-relay")
	if !ok {
		t.Fatalf("did not fail over on severe asymmetric downlink degradation within 12s; routes=%v", sim.RouteHistory())
	}
	t.Logf("asymmetric downlink degradation -> %s in %s", failoverRoute.Kind, time.Since(degradeAt))

	_, ackedAtFailover, _, _ := drv.Stats()
	if err := drv.WaitAcked(ackedAtFailover+20, 8*time.Second); err != nil {
		t.Fatalf("post-failover streaming failed: %v", err)
	}

	stopWriter()
	sent, _, _, _ := drv.Stats()
	if err := drv.WaitAcked(sent, 5*time.Second); err != nil {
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

// TestLinkSimRoamUnderBidirectionalLoad verifies that active direct and
// peer-relay sessions survive mid-stream NAT IP/port roams (Rebind) combined
// with Probe / NetChange triggers with zero byte loss and fast recovery.
func TestLinkSimRoamUnderBidirectionalLoad(t *testing.T) {
	t.Parallel()

	t.Run("direct_roam", func(t *testing.T) {
		t.Parallel()

		opts := defaultSimOptions(104)
		opts.disablePeerRelay = true
		sim := newLinkSim(t, opts)

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		conn, err := sim.Dial(ctx)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer conn.Close()

		if _, ok := sim.WaitForRoute(5*time.Second, 0, "direct", "direct-wan"); !ok {
			t.Fatalf("expected initial direct route, got history=%v", sim.RouteHistory())
		}

		drv := newStreamDriver(conn)
		defer drv.Close()
		stopWriter := drv.StartContinuousWriter(20*time.Millisecond, 512)

		if err := drv.WaitAcked(10, 5*time.Second); err != nil {
			t.Fatalf("pre-roam streaming failed: %v", err)
		}

		// Perform two consecutive NAT roams under active bidirectional load.
		// WaitAcked is the recovery observable (25s > 10s resume HandshakeTimeout
		// so a reattach/swap stalled by a socket rebind does not race the budget).
		// After acked progress, WaitForCurrentRoute waits for any background
		// upgrade from relay back to direct/direct-wan to settle before the next
		// roam fires RebindClientSockets, avoiding an in-flight SwapTransportIf
		// collision; if the session stayed on direct, it returns immediately.
		for roam := 1; roam <= 2; roam++ {
			_, ackedBefore, _, _ := drv.Stats()
			sim.RebindClientSockets()
			sim.TriggerNetChange(link.NetChangeIface, fmt.Sprintf("roam-fp-%d", roam))
			sim.TriggerProbe()

			if err := drv.WaitAcked(ackedBefore+15, 25*time.Second); err != nil {
				t.Fatalf("roam #%d recovery streaming failed: %v (routes=%v)", roam, err, sim.RouteHistory())
			}
			if _, ok := sim.WaitForCurrentRoute(25*time.Second, "direct", "direct-wan"); !ok {
				t.Fatalf("roam #%d did not settle back to direct route: routes=%v", roam, sim.RouteHistory())
			}
		}

		stopWriter()
		sent, _, _, _ := drv.Stats()
		if err := drv.WaitAcked(sent, 5*time.Second); err != nil {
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
	})

	t.Run("peer_relay_roam", func(t *testing.T) {
		t.Parallel()

		opts := defaultSimOptions(105)
		opts.callerNAT = natlab.Symmetric
		opts.targetNAT = natlab.Symmetric
		opts.directCandidates = false
		opts.numPeerRelays = 1
		opts.disableRelayFirst = true
		opts.headStart = 30 * time.Millisecond
		opts.wanWindow = 60 * time.Millisecond
		opts.peerRelayWindow = 3 * time.Second
		sim := newLinkSim(t, opts)

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		conn, err := sim.Dial(ctx)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer conn.Close()

		if _, ok := sim.WaitForRoute(6*time.Second, 0, "peer-relay"); !ok {
			t.Fatalf("expected initial peer-relay route, got history=%v", sim.RouteHistory())
		}

		drv := newStreamDriver(conn)
		defer drv.Close()
		stopWriter := drv.StartContinuousWriter(20*time.Millisecond, 512)

		if err := drv.WaitAcked(10, 5*time.Second); err != nil {
			t.Fatalf("pre-roam peer-relay streaming failed: %v", err)
		}

		_, ackedBefore, _, _ := drv.Stats()
		sim.RebindClientSockets()
		sim.TriggerNetChange(link.NetChangeIface, "peer-relay-roam-1")
		sim.TriggerProbe()

		// The recovery observable is acked frame progress; 25s exceeds the 10s
		// resume HandshakeTimeout in case a reattach/swap stalls on a rebind.
		if err := drv.WaitAcked(ackedBefore+15, 25*time.Second); err != nil {
			t.Fatalf("peer-relay roam recovery failed: %v (routes=%v)", err, sim.RouteHistory())
		}

		stopWriter()
		sent, _, _, _ := drv.Stats()
		if err := drv.WaitAcked(sent, 5*time.Second); err != nil {
			t.Fatalf("final drain failed: %v", err)
		}
		if err := drv.IntegrityErr(); err != nil {
			t.Fatalf("byte integrity violation: %v", err)
		}
		if n := sim.targetLn.ResumeSessionCount(); n != 1 {
			t.Fatalf("ResumeSessionCount = %d, want 1", n)
		}
		// Verify no genuine signaling-storm or spurious all-excluded failure:
		// 1) Zero "no eligible peer relays" replies when at least one enabled
		//    peer relay was not in req.Exclude (i.e. the server had a relay to
		//    offer and failed to offer it). When the single active peer relay IS
		//    excluded by pathController.skippedPeerRelays during a background
		//    probe, "no eligible peer relays" is expected and harmless.
		// 2) Total Relay() calls stay bounded. Over -count=20, the observed max
		//    was 2 (initial arm + post-roam re-dial). Each background upgrade
		//    probe on the peer-relay tier issues at most 1 Relay() call per
		//    upgradeBackoff step ("upgrade: no faster path (...), backoff 250ms",
		//    then 500ms), and downgrade probes at most 1 per degradeBackoff step
		//    (400ms, 800ms). A bound of 10 gives 5x headroom over the observed
		//    max for loaded CI runners while still catching a signaling storm.
		signals := sim.RelaySignals()
		for i, sig := range signals {
			if sig.NoEligibleRelay && len(sig.EligibleEnabled) > 0 {
				t.Fatalf("unexpected no eligible peer relays reply on Relay #%d: exclude=%v eligible=%v\n%s",
					i, sig.Exclude, sig.EligibleEnabled, sim.logBuf.String())
			}
		}
		const maxRelaySignals = 10
		if len(signals) > maxRelaySignals {
			t.Fatalf("Relay() signal count = %d, want <= %d (signals=%+v)\n%s",
				len(signals), maxRelaySignals, signals, sim.logBuf.String())
		}
		_ = conn.Close()
		drv.WaitReader()
	})
}

// TestLinkSimCentralRelayDropDuringUpgradeRace verifies that dropping/resetting
// the central relay connection right as a background direct upgrade is racing
// never causes byte loss, corruption, or deadlock, and cleanly converges to the
// direct path on the same resumed session.
func TestLinkSimCentralRelayDropDuringUpgradeRace(t *testing.T) {
	t.Parallel()

	opts := defaultSimOptions(106)
	opts.disablePeerRelay = true
	opts.upgradeDelay = 150 * time.Millisecond
	opts.upgradeCooldown = 250 * time.Millisecond
	opts.upgradeBackoff = []time.Duration{200 * time.Millisecond, 300 * time.Millisecond}
	sim := newLinkSim(t, opts)

	// Start with direct blackholed so initial session lands on central relay.
	sim.BlackholeDirect(true)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := sim.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if _, ok := sim.WaitForRoute(5*time.Second, 0, "relay"); !ok {
		t.Fatalf("expected initial relay route, got history=%v", sim.RouteHistory())
	}

	drv := newStreamDriver(conn)
	defer drv.Close()
	stopWriter := drv.StartContinuousWriter(15*time.Millisecond, 512)

	if err := drv.WaitAcked(10, 5*time.Second); err != nil {
		t.Fatalf("initial relay streaming failed: %v", err)
	}

	// Un-blackhole direct UDP while simultaneously dropping active central-relay
	// connections to race redial against background upgrade SwapTransport.
	beforeIdx := sim.RouteCount()
	sim.BlackholeDirect(false)
	for i := 0; i < 3; i++ {
		time.Sleep(40 * time.Millisecond)
		sim.relay.DropActiveConns()
	}

	if rt, ok := sim.WaitForRoute(12*time.Second, beforeIdx, "direct", "direct-wan"); !ok {
		t.Fatalf("did not converge to direct after relay drops during upgrade race; routes=%v", sim.RouteHistory())
	} else {
		t.Logf("converged to %+v after relay drops during upgrade race", rt)
	}

	_, ackedAtDirect, _, _ := drv.Stats()
	if err := drv.WaitAcked(ackedAtDirect+20, 8*time.Second); err != nil {
		t.Fatalf("post-race streaming failed: %v", err)
	}

	stopWriter()
	sent, _, _, _ := drv.Stats()
	if err := drv.WaitAcked(sent, 5*time.Second); err != nil {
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

// TestLinkSimTotalMultiPathBlackholeAndRecovery verifies that a complete
// multi-path network outage (direct + peer-relay + central relay all blackholed)
// lasting through multiple resume.Client redial failures and backoff cycles
// recovers automatically once connectivity returns, with zero byte loss and
// ResumeSessionCount == 1.
func TestLinkSimTotalMultiPathBlackholeAndRecovery(t *testing.T) {
	t.Parallel()

	opts := defaultSimOptions(107)
	opts.numPeerRelays = 1
	opts.pingInterval = 200 * time.Millisecond
	opts.upgradeWindow = 400 * time.Millisecond
	opts.upgradeDelay = 200 * time.Millisecond
	opts.upgradeCooldown = 300 * time.Millisecond
	opts.upgradeBackoff = []time.Duration{250 * time.Millisecond, 400 * time.Millisecond}
	sim := newLinkSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := sim.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if _, ok := sim.WaitForRoute(5*time.Second, 0, "direct", "direct-wan"); !ok {
		t.Fatalf("expected initial direct route, got history=%v", sim.RouteHistory())
	}

	drv := newStreamDriver(conn)
	defer drv.Close()
	stopWriter := drv.StartContinuousWriter(20*time.Millisecond, 512)

	if err := drv.WaitAcked(10, 5*time.Second); err != nil {
		t.Fatalf("pre-blackhole streaming failed: %v", err)
	}

	// Inject a total multi-path blackhole: direct UDP 100% dropped, peer-relay
	// 100% dropped, central relay signaling blackholed, and central relay dials
	// timing out quickly so resume.Client exercises multiple failed redial +
	// backoff cycles within a few seconds.
	linkIdxBefore := len(sim.LinkStateHistory())
	sim.BlackholeDirect(true)
	for _, pr := range sim.peerRelays {
		sim.BlackholePeerRelay(pr, true)
	}
	sim.relay.SetSignalBlackhole(true)
	sim.relay.SetDialRelayDelay(150 * time.Millisecond)
	sim.relay.SetDialRelayError(context.DeadlineExceeded)
	sim.TriggerProbe()

	downIdx, ok := sim.WaitForLinkState(linkIdxBefore, false, 6*time.Second)
	if !ok {
		t.Fatalf("session did not detach under total blackhole; linkStates=%v", sim.LinkStateHistory())
	}

	// Wait until multiple redial attempts have failed and entered backoff.
	backoffs, ok := sim.WaitForBackoffCount(3, 12*time.Second)
	if !ok {
		t.Fatalf("expected >= 3 failed redial backoff cycles during total blackhole, got %d (reconnects=%+v)",
			backoffs, sim.ReconnectHistory())
	}
	t.Logf("observed %d redial backoff cycles during total multi-path blackhole", backoffs)

	// Restore all paths and verify automatic recovery on the same resume session.
	recoverAt := time.Now()
	sim.relay.SetDialRelayError(nil)
	sim.relay.SetDialRelayDelay(0)
	sim.relay.SetSignalBlackhole(false)
	for _, pr := range sim.peerRelays {
		sim.BlackholePeerRelay(pr, false)
	}
	sim.BlackholeDirect(false)

	if _, ok := sim.WaitForLinkState(downIdx+1, true, 10*time.Second); !ok {
		t.Fatalf("session did not automatically recover after network restored; linkStates=%v reconnects=%+v",
			sim.LinkStateHistory(), sim.ReconnectHistory())
	}
	t.Logf("recovered automatically after total multi-path blackhole in %s", time.Since(recoverAt))

	_, ackedAtRecovery, _, _ := drv.Stats()
	if err := drv.WaitAcked(ackedAtRecovery+20, 8*time.Second); err != nil {
		t.Fatalf("post-recovery streaming failed: %v (routes=%v)", err, sim.RouteHistory())
	}

	stopWriter()
	sent, _, _, _ := drv.Stats()
	if err := drv.WaitAcked(sent, 5*time.Second); err != nil {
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

// TestLinkSimBulkUploadSurvivesLiveUpgradeAndDrop verifies that a sustained
// multi-megabyte client->server upload (20 MiB > 4x DefaultClientMaxBackup)
// over real relay + direct QUIC (16 MiB stream window) with brief server reader
// pauses survives BOTH a live background SwapTransportIf upgrade (relay ->
// direct) AND a forced direct transport drop + failover reconnect with zero
// ErrInvalidSession and 100% byte-exact delivery.
func TestLinkSimBulkUploadSurvivesLiveUpgradeAndDrop(t *testing.T) {
	t.Parallel()

	const (
		totalBytes  = 20 << 20 // 20 MiB (> 4 × 4 MiB DefaultClientMaxBackup)
		swapAtBytes = 6 << 20  // un-blackhole direct for live SwapTransportIf upgrade
		dropAtBytes = 13 << 20 // blackhole direct after upgrade for forced drop + failover
	)

	swapReady := make(chan struct{})
	swapDone := make(chan struct{})
	dropReady := make(chan struct{})
	dropDone := make(chan struct{})
	serverRelease := make(chan struct{})
	defer close(serverRelease)
	type recvResult struct {
		sum []byte
		n   int
		err error
	}
	recvCh := make(chan recvResult, 1)

	opts := defaultSimOptions(108)
	opts.disablePeerRelay = true
	opts.centralRelayLatency = 20 * time.Millisecond
	opts.directLatency = 5 * time.Millisecond
	opts.upgradeDelay = 100 * time.Millisecond
	opts.upgradeCooldown = 150 * time.Millisecond
	opts.upgradeBackoff = []time.Duration{150 * time.Millisecond, 250 * time.Millisecond}
	opts.onStream = func(sctx context.Context, c net.Conn) {
		h := sha256.New()
		buf := make([]byte, 64<<10)
		var total int
		didSwap := false
		didDrop := false
		for total < totalBytes {
			_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
			n, err := c.Read(buf)
			if n > 0 {
				h.Write(buf[:n])
				total += n
			}
			if err != nil {
				recvCh <- recvResult{sum: h.Sum(nil), n: total, err: err}
				return
			}
			if !didSwap && total >= swapAtBytes {
				didSwap = true
				close(swapReady)
				<-swapDone
			}
			if !didDrop && total >= dropAtBytes {
				didDrop = true
				close(dropReady)
				<-dropDone
			}
		}
		recvCh <- recvResult{sum: h.Sum(nil), n: total}
		// Hold server stream open until the test verifies ResumeSessionCount(),
		// avoiding a race with OnStream's deferred c.Close().
		select {
		case <-serverRelease:
		case <-sctx.Done():
		}
	}
	sim := newLinkSim(t, opts)

	// Start with direct UDP blackholed so the initial session lands on central
	// relay, ready for a live background upgrade to direct mid-upload.
	sim.BlackholeDirect(true)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	conn, err := sim.Dial(ctx)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if _, ok := sim.WaitForRoute(5*time.Second, 0, "relay"); !ok {
		t.Fatalf("expected initial relay route, got history=%v", sim.RouteHistory())
	}

	wantHash := sha256.New()
	writeErrCh := make(chan error, 1)
	go func() {
		chunk := make([]byte, 64<<10)
		var off int
		for off < totalBytes {
			n := len(chunk)
			if totalBytes-off < n {
				n = totalBytes - off
			}
			for i := 0; i < n; i++ {
				chunk[i] = byte((off+i)*53 + 11)
			}
			wantHash.Write(chunk[:n])
			if _, werr := conn.Write(chunk[:n]); werr != nil {
				writeErrCh <- werr
				return
			}
			off += n
		}
		writeErrCh <- nil
	}()

	// 1. Mid-upload: briefly pause server reader and un-blackhole direct UDP so
	// background upgrade executes a live SwapTransportIf while the upload
	// saturates the resume window.
	select {
	case <-swapReady:
	case res := <-recvCh:
		t.Fatalf("server reader ended before swap point (read=%d err=%v)", res.n, res.err)
	case <-time.After(20 * time.Second):
		t.Fatal("timed out reaching swap point during bulk upload")
	}
	beforeUpgradeIdx := sim.RouteCount()
	sim.BlackholeDirect(false)
	// Hold server reader paused briefly to exercise receiver backpressure right
	// across the live upgrade, then resume reading while upgrade completes.
	time.Sleep(150 * time.Millisecond)
	close(swapDone)

	if rt, ok := sim.WaitForRoute(15*time.Second, beforeUpgradeIdx, "direct", "direct-wan"); !ok {
		t.Fatalf("did not live-upgrade to direct during bulk upload; routes=%v", sim.RouteHistory())
	} else {
		t.Logf("live upgraded during bulk upload -> %+v", rt)
	}

	// 2. Mid-upload on direct QUIC (16 MiB stream window): force a direct
	// transport drop + reconnect back to relay.
	select {
	case <-dropReady:
	case res := <-recvCh:
		t.Fatalf("server reader ended before drop point (read=%d err=%v)", res.n, res.err)
	case <-time.After(20 * time.Second):
		t.Fatal("timed out reaching drop point during bulk upload")
	}
	beforeDropIdx := sim.RouteCount()
	sim.BlackholeDirect(true)
	sim.TriggerProbe()
	time.Sleep(150 * time.Millisecond)
	close(dropDone)

	if rt, ok := sim.WaitForRoute(15*time.Second, beforeDropIdx, "relay"); !ok {
		t.Fatalf("did not fail over to relay after forced drop during bulk upload; routes=%v", sim.RouteHistory())
	} else {
		t.Logf("failed over after forced drop during bulk upload -> %+v", rt)
	}

	// Wait for full 20 MiB upload to finish and verify 100% byte-exact SHA-256.
	if werr := <-writeErrCh; werr != nil {
		t.Fatalf("bulk upload write failed: %v (routes=%v)", werr, sim.RouteHistory())
	}
	res := <-recvCh
	if res.err != nil {
		t.Fatalf("bulk upload server read failed after %d/%d bytes: %v (routes=%v)", res.n, totalBytes, res.err, sim.RouteHistory())
	}
	if res.n != totalBytes {
		t.Fatalf("server received %d bytes, want %d", res.n, totalBytes)
	}
	if !bytes.Equal(res.sum, wantHash.Sum(nil)) {
		t.Fatal("20 MiB e2e bulk upload SHA-256 mismatch")
	}
	if n := sim.targetLn.ResumeSessionCount(); n != 1 {
		t.Fatalf("ResumeSessionCount = %d, want 1", n)
	}
}
