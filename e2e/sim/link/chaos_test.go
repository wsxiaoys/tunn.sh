package linksim

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/testing/natlab"
)

func parseChaosConfig(t *testing.T) (seeds []int64, steps int) {
	t.Helper()
	seeds = []int64{2001, 2002, 2003}
	steps = 15

	if raw := strings.TrimSpace(os.Getenv("LINKSIM_SEED")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			t.Fatalf("invalid LINKSIM_SEED %q: %v", raw, err)
		}
		seeds = []int64{v}
	} else if raw := strings.TrimSpace(os.Getenv("LINKSIM_SEEDS")); raw != "" {
		if strings.Contains(raw, ",") {
			var parsed []int64
			for _, part := range strings.Split(raw, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				v, err := strconv.ParseInt(part, 10, 64)
				if err != nil {
					t.Fatalf("invalid LINKSIM_SEEDS entry %q: %v", part, err)
				}
				parsed = append(parsed, v)
			}
			if len(parsed) > 0 {
				seeds = parsed
			}
		} else {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				t.Fatalf("invalid LINKSIM_SEEDS count %q: %v", raw, err)
			}
			seeds = make([]int64, n)
			for i := 0; i < n; i++ {
				seeds[i] = int64(2001 + i)
			}
		}
	}

	if raw := strings.TrimSpace(os.Getenv("LINKSIM_STEPS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			t.Fatalf("invalid LINKSIM_STEPS %q: %v", raw, err)
		}
		steps = n
	}
	return seeds, steps
}

// TestLinkSimChaos runs seeded randomized fault-injection screening across the
// full dial.Dial + listener.Listener + Geneve peer-relay + central relay +
// resume stack over natlab.WAN.
//
// Default in CI: 3 fixed seeds x 15 steps.
// Local soak: LINKSIM_SEEDS=30 LINKSIM_STEPS=20 go test -race -count=1 ./e2e/sim/link -run TestLinkSimChaos
func TestLinkSimChaos(t *testing.T) {
	seeds, steps := parseChaosConfig(t)
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			runChaosSeed(t, seed, steps)
		})
	}
}

func runChaosSeed(t *testing.T, seed int64, steps int) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))

	opts := defaultSimOptions(seed)
	// Diversify topologies across seeds: Cone<->Cone, Dual-Stack IPv4+IPv6,
	// Split-Tunnel STUN, and Symmetric<->Symmetric.
	switch seed % 4 {
	case 1:
		opts.enableIPv6 = true
		opts.v6StatefulFirewall = true
	case 2:
		opts.splitTunnelSTUN = true
	case 3:
		opts.callerNAT = natlab.Symmetric
		opts.targetNAT = natlab.Symmetric
		opts.directCandidates = false
	}
	opts.numPeerRelays = 2
	opts.upgradeDelay = 150 * time.Millisecond
	opts.upgradeCooldown = 250 * time.Millisecond
	opts.upgradeBackoff = []time.Duration{200 * time.Millisecond, 350 * time.Millisecond}
	opts.degradeCheckInterval = 80 * time.Millisecond
	opts.degradeConfirmDelay = 150 * time.Millisecond
	sim := newLinkSim(t, opts)

	var trace []string
	record := func(action string) {
		trace = append(trace, action)
	}
	failf := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nseed=%d steps=%d routes=%v\nrepro: LINKSIM_SEED=%d LINKSIM_STEPS=%d go test -race -count=1 ./e2e/sim/link -run TestLinkSimChaos\nactions:\n  %s",
			fmt.Sprintf(format, args...), seed, steps, sim.RouteHistory(), seed, steps, strings.Join(trace, "\n  "))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	record("dial")
	conn, err := sim.Dial(ctx)
	if err != nil {
		failf("initial Dial: %v", err)
	}
	defer conn.Close()

	drv := newStreamDriver(conn)
	defer drv.Close()
	stopWriter := drv.StartContinuousWriter(25*time.Millisecond, 256)
	defer stopWriter()

	// Verify initial stream works.
	if err := drv.WaitAcked(3, 5*time.Second); err != nil {
		failf("initial echo: %v", err)
	}

	var (
		burstWG    sync.WaitGroup
		burstErrMu sync.Mutex
		burstErr   error
	)
	recordBurstErr := func(err error) {
		if err == nil {
			return
		}
		burstErrMu.Lock()
		if burstErr == nil {
			burstErr = err
		}
		burstErrMu.Unlock()
	}

	roamSeq := 0
	for step := 0; step < steps; step++ {
		if err := drv.IntegrityErr(); err != nil {
			failf("integrity violation before step %d: %v", step, err)
		}

		switch rng.Intn(16) {
		case 0: // Blackhole direct UDP
			record(fmt.Sprintf("step %d: blackhole-direct(true)", step))
			sim.BlackholeDirect(true)

		case 1: // Recover direct UDP
			record(fmt.Sprintf("step %d: blackhole-direct(false)", step))
			sim.BlackholeDirect(false)

		case 2: // Degrade direct UDP (symmetric, downlink-only, or uplink-only)
			lat := time.Duration(80+rng.Intn(160)) * time.Millisecond
			switch rng.Intn(3) {
			case 0:
				loss := 0.05 + float64(rng.Intn(35))/100.0
				record(fmt.Sprintf("step %d: degrade-direct-sym(lat=%s, loss=%.2f)", step, lat, loss))
				sim.SetDirectImpairment(natlab.Impairment{Latency: lat, LossRate: loss})
			case 1:
				loss := 0.05 + float64(rng.Intn(35))/100.0
				record(fmt.Sprintf("step %d: degrade-direct-downlink(lat=%s, loss=%.2f)", step, lat, loss))
				sim.SetDirectAsymmetricImpairment(
					natlab.Impairment{Latency: opts.directLatency},
					natlab.Impairment{Latency: lat, LossRate: loss},
				)
			default:
				loss := 0.30 + float64(rng.Intn(21))/100.0
				record(fmt.Sprintf("step %d: degrade-direct-uplink(lat=%s, loss=%.2f)", step, lat, loss))
				sim.SetDirectAsymmetricImpairment(
					natlab.Impairment{Latency: lat, LossRate: loss},
					natlab.Impairment{Latency: opts.directLatency},
				)
			}

		case 3: // Blackhole a peer-relay
			pr := sim.peerRelays[rng.Intn(len(sim.peerRelays))]
			record(fmt.Sprintf("step %d: blackhole-peer-relay(%s, true)", step, pr.name))
			sim.BlackholePeerRelay(pr, true)

		case 4: // Recover a peer-relay
			pr := sim.peerRelays[rng.Intn(len(sim.peerRelays))]
			record(fmt.Sprintf("step %d: recover-peer-relay(%s)", step, pr.name))
			sim.BlackholePeerRelay(pr, false)
			sim.SetPeerRelayImpairment(pr, natlab.Impairment{Latency: opts.peerRelayLatency})

		case 5: // Degrade a peer-relay (symmetric, uplink-only, or downlink-only)
			pr := sim.peerRelays[rng.Intn(len(sim.peerRelays))]
			lat := time.Duration(100+rng.Intn(150)) * time.Millisecond
			switch rng.Intn(3) {
			case 0:
				loss := 0.10 + float64(rng.Intn(35))/100.0
				record(fmt.Sprintf("step %d: degrade-peer-relay-sym(%s, lat=%s, loss=%.2f)", step, pr.name, lat, loss))
				sim.SetPeerRelayImpairment(pr, natlab.Impairment{Latency: lat, LossRate: loss})
			case 1:
				loss := 0.30 + float64(rng.Intn(21))/100.0
				record(fmt.Sprintf("step %d: degrade-peer-relay-uplink(%s, lat=%s, loss=%.2f)", step, pr.name, lat, loss))
				sim.SetPeerRelayAsymmetricImpairment(pr,
					natlab.Impairment{Latency: lat, LossRate: loss},
					natlab.Impairment{Latency: opts.peerRelayLatency},
				)
			default:
				loss := 0.25 + float64(rng.Intn(25))/100.0
				record(fmt.Sprintf("step %d: degrade-peer-relay-downlink(%s, lat=%s, loss=%.2f)", step, pr.name, lat, loss))
				sim.SetPeerRelayAsymmetricImpairment(pr,
					natlab.Impairment{Latency: opts.peerRelayLatency},
					natlab.Impairment{Latency: lat, LossRate: loss},
				)
			}

		case 6: // Central relay fault: drop active conns, data blackhole, signal blackhole, or dial error
			switch rng.Intn(4) {
			case 0:
				n := sim.relay.DropActiveConns()
				record(fmt.Sprintf("step %d: relay-drop-active(n=%d)", step, n))
			case 1:
				record(fmt.Sprintf("step %d: relay-data-blackhole(true)", step))
				sim.relay.SetDataBlackhole(true)
			case 2:
				record(fmt.Sprintf("step %d: relay-dial-err(transient)", step))
				sim.relay.SetDialRelayError(errors.New("transient relay error"))
			case 3:
				record(fmt.Sprintf("step %d: relay-signal-blackhole(true)", step))
				sim.relay.SetSignalBlackhole(true)
			}

		case 7: // Recover central relay
			record(fmt.Sprintf("step %d: relay-recover", step))
			sim.relay.SetDataBlackhole(false)
			sim.relay.SetSignalBlackhole(false)
			sim.relay.SetDialRelayError(nil)
			sim.relay.SetDialRelayDelay(0)
			sim.relay.SetLatency(opts.centralRelayLatency)

		case 8: // Roam (Rebind + NetChange + Probe) or Probe alone
			if rng.Intn(2) == 0 {
				roamSeq++
				record(fmt.Sprintf("step %d: roam(rebind+netchange+probe #%d)", step, roamSeq))
				sim.RebindClientSockets()
				sim.TriggerNetChange(link.NetChangeIface, fmt.Sprintf("chaos-fp-%d", roamSeq))
				sim.TriggerProbe()
			} else {
				record(fmt.Sprintf("step %d: trigger-probe", step))
				sim.TriggerProbe()
			}

		case 9: // Send bidirectional integrity-checked burst (small or large 16-32 KiB backpressure burst)
			if rng.Intn(2) == 0 {
				count := 1 + rng.Intn(4)
				size := 128 + rng.Intn(1024)
				record(fmt.Sprintf("step %d: send-burst(count=%d, size=%d)", step, count, size))
				burstWG.Add(1)
				go func(step, count, size int) {
					defer burstWG.Done()
					for i := 0; i < count; i++ {
						if _, err := drv.SendFrame(size); err != nil {
							recordBurstErr(fmt.Errorf("SendFrame failed at step %d: %w", step, err))
							return
						}
					}
				}(step, count, size)
			} else {
				count := 1 + rng.Intn(2)
				size := 16*1024 + rng.Intn(16*1024)
				record(fmt.Sprintf("step %d: send-large-burst(count=%d, size=%d)", step, count, size))
				burstWG.Add(1)
				go func(step, count, size int) {
					defer burstWG.Done()
					for i := 0; i < count; i++ {
						if _, err := drv.SendFrame(size); err != nil {
							recordBurstErr(fmt.Errorf("large SendFrame failed at step %d: %w", step, err))
							return
						}
					}
				}(step, count, size)
			}

		case 10: // Mid-swap / rapid back-to-back roam (optionally right after path recovery)
			gap := time.Duration(10+rng.Intn(21)) * time.Millisecond
			recoverFirst := rng.Intn(2) == 0
			roamSeq += 2
			firstSeq, secondSeq := roamSeq-1, roamSeq
			record(fmt.Sprintf("step %d: rapid-roam(recoverFirst=%v, gap=%s, #%d->#%d)", step, recoverFirst, gap, firstSeq, secondSeq))
			if recoverFirst {
				sim.BlackholeDirect(false)
			}
			sim.RebindClientSockets()
			sim.TriggerNetChange(link.NetChangeIface, fmt.Sprintf("chaos-fp-%d", firstSeq))
			sim.TriggerProbe()
			time.Sleep(gap)
			sim.RebindClientSockets()
			sim.TriggerNetChange(link.NetChangeIface, fmt.Sprintf("chaos-fp-%d", secondSeq))

		case 11: // Compound simultaneous fault: direct blackhole + signal blackhole, then restore
			dwell := time.Duration(30+rng.Intn(35)) * time.Millisecond
			record(fmt.Sprintf("step %d: compound-direct+signal-blackhole(dwell=%s)", step, dwell))
			sim.BlackholeDirect(true)
			sim.relay.SetSignalBlackhole(true)
			time.Sleep(dwell)
			sim.BlackholeDirect(false)
			sim.relay.SetSignalBlackhole(false)

		case 12: // Rapid double peer-relay failover (peer-relay-1 then immediately peer-relay-2)
			gap := time.Duration(15+rng.Intn(20)) * time.Millisecond
			hard := rng.Intn(2) == 0
			record(fmt.Sprintf("step %d: rapid-double-peer-relay-failover(hard=%v, gap=%s)", step, hard, gap))
			if hard {
				sim.BlackholePeerRelay(sim.peerRelays[0], true)
				time.Sleep(gap)
				if len(sim.peerRelays) > 1 {
					sim.BlackholePeerRelay(sim.peerRelays[1], true)
				}
			} else {
				imp := natlab.Impairment{Latency: 180 * time.Millisecond, LossRate: 0.40}
				sim.SetPeerRelayImpairment(sim.peerRelays[0], imp)
				time.Sleep(gap)
				if len(sim.peerRelays) > 1 {
					sim.SetPeerRelayImpairment(sim.peerRelays[1], imp)
				}
			}

		case 13: // Slow central relay dial + DropActiveConns (slow relay recovery racing UDP paths)
			delay := time.Duration(150+rng.Intn(251)) * time.Millisecond
			sim.relay.SetDialRelayDelay(delay)
			n := sim.relay.DropActiveConns()
			record(fmt.Sprintf("step %d: relay-slow-dial+drop(delay=%s, dropped=%d)", step, delay, n))

		case 14: // Dynamic NAT kind switch (Cone <-> Symmetric <-> Public) + NetChange + Probe
			kinds := []natlab.NATKind{natlab.Cone, natlab.Symmetric, natlab.Public}
			kindNames := []string{"cone", "symmetric", "public"}
			idx := rng.Intn(len(kinds))
			roamSeq++
			record(fmt.Sprintf("step %d: switch-caller-nat(%s, #%d)", step, kindNames[idx], roamSeq))
			sim.SwitchCallerNAT(kinds[idx])
			sim.TriggerNetChange(link.NetChangeIface, fmt.Sprintf("chaos-nat-%s-%d", kindNames[idx], roamSeq))
			sim.TriggerProbe()

		case 15: // Dual-stack IPv6 dynamic fault (blackhole / rebind / disable-enable)
			if opts.enableIPv6 {
				switch rng.Intn(4) {
				case 0:
					record(fmt.Sprintf("step %d: blackhole-caller-v6(true)", step))
					sim.BlackholeCallerIPv6(true)
				case 1:
					record(fmt.Sprintf("step %d: blackhole-caller-v6(false)", step))
					sim.BlackholeCallerIPv6(false)
				case 2:
					roamSeq++
					record(fmt.Sprintf("step %d: rebind-caller-v6(#%d)", step, roamSeq))
					sim.RebindCallerIPv6()
					sim.TriggerNetChange(link.NetChangeIface, fmt.Sprintf("chaos-v6-%d", roamSeq))
					sim.TriggerProbe()
				default:
					enable := rng.Intn(2) == 1
					record(fmt.Sprintf("step %d: set-caller-v6(%v)", step, enable))
					sim.SetCallerIPv6(enable)
					sim.TriggerProbe()
				}
			} else {
				roamSeq++
				record(fmt.Sprintf("step %d: switch-caller-nat-fallback(cone, #%d)", step, roamSeq))
				sim.SwitchCallerNAT(natlab.Cone)
				sim.TriggerNetChange(link.NetChangeIface, fmt.Sprintf("chaos-nat-cone-%d", roamSeq))
				sim.TriggerProbe()
			}
		}

		// Brief randomized dwell so async monitors/timers/swaps interleave.
		time.Sleep(time.Duration(30+rng.Intn(80)) * time.Millisecond)
	}

	// Restore clean network across direct, peer-relays, and central relay
	// without injecting an artificial Probe: the resumed stream must recover
	// naturally via WriteProbeDelay / keepalive / reconnect.
	record("restore-all-clean")
	sim.BlackholeDirect(false)
	sim.BlackholeCallerIPv4(false)
	sim.BlackholeCallerIPv6(false)
	if opts.enableIPv6 {
		sim.SetCallerIPv6(true)
	}
	for _, pr := range sim.peerRelays {
		sim.BlackholePeerRelay(pr, false)
		sim.SetPeerRelayImpairment(pr, natlab.Impairment{Latency: opts.peerRelayLatency})
	}
	sim.relay.SetDataBlackhole(false)
	sim.relay.SetSignalBlackhole(false)
	sim.relay.SetDialRelayError(nil)
	sim.relay.SetDialRelayDelay(0)
	sim.relay.SetLatency(opts.centralRelayLatency)

	// Wait for any backpressured async burst writes to finish after clean restore.
	burstWG.Wait()
	burstErrMu.Lock()
	bErr := burstErr
	burstErrMu.Unlock()
	if bErr != nil {
		failf("async burst write failed: %v", bErr)
	}

	// Stop the background writer, send a final integrity burst, and verify
	// EVERY single frame sent across the entire chaos run is echoed in exact
	// order with zero loss/corruption!
	record("final-send-and-drain")
	stopWriter()
	for i := 0; i < 5; i++ {
		if _, err := drv.SendFrame(512); err != nil {
			failf("final SendFrame #%d failed: %v", i, err)
		}
	}
	sent, _, _, _ := drv.Stats()
	if err := drv.WaitAcked(sent, 20*time.Second); err != nil {
		failf("failed to drain all %d frames after restore: %v", sent, err)
	}
	if err := drv.IntegrityErr(); err != nil {
		failf("final integrity check failed: %v", err)
	}
	if n := sim.targetLn.ResumeSessionCount(); n != 1 {
		failf("ResumeSessionCount = %d, want 1 (session must survive without rebuild)", n)
	}

	// Clean close.
	if err := conn.Close(); err != nil {
		failf("conn.Close: %v", err)
	}
	drv.WaitReader()
}
