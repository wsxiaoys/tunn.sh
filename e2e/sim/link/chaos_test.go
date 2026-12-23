package linksim

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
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
	// Alternate topologies across seeds: some Cone<->Cone (direct+peer-relay+relay),
	// some Symmetric<->Symmetric (peer-relay+relay).
	if seed%3 == 0 {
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

	roamSeq := 0
	for step := 0; step < steps; step++ {
		if err := drv.IntegrityErr(); err != nil {
			failf("integrity violation before step %d: %v", step, err)
		}

		switch rng.Intn(10) {
		case 0: // Blackhole direct UDP
			record(fmt.Sprintf("step %d: blackhole-direct(true)", step))
			sim.BlackholeDirect(true)

		case 1: // Recover direct UDP
			record(fmt.Sprintf("step %d: blackhole-direct(false)", step))
			sim.BlackholeDirect(false)

		case 2: // Degrade direct UDP (symmetric or asymmetric)
			lat := time.Duration(80+rng.Intn(160)) * time.Millisecond
			loss := 0.05 + float64(rng.Intn(35))/100.0
			if rng.Intn(2) == 0 {
				record(fmt.Sprintf("step %d: degrade-direct-sym(lat=%s, loss=%.2f)", step, lat, loss))
				sim.SetDirectImpairment(natlab.Impairment{Latency: lat, LossRate: loss})
			} else {
				record(fmt.Sprintf("step %d: degrade-direct-downlink(lat=%s, loss=%.2f)", step, lat, loss))
				sim.SetDirectAsymmetricImpairment(
					natlab.Impairment{Latency: opts.directLatency},
					natlab.Impairment{Latency: lat, LossRate: loss},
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

		case 5: // Degrade a peer-relay
			pr := sim.peerRelays[rng.Intn(len(sim.peerRelays))]
			lat := time.Duration(100+rng.Intn(150)) * time.Millisecond
			loss := 0.10 + float64(rng.Intn(35))/100.0
			record(fmt.Sprintf("step %d: degrade-peer-relay(%s, lat=%s, loss=%.2f)", step, pr.name, lat, loss))
			sim.SetPeerRelayImpairment(pr, natlab.Impairment{Latency: lat, LossRate: loss})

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

		case 9: // Send bidirectional integrity-checked burst (non-blocking if backpressured)
			count := 1 + rng.Intn(4)
			size := 128 + rng.Intn(1024)
			record(fmt.Sprintf("step %d: send-burst(count=%d, size=%d)", step, count, size))
			for i := 0; i < count; i++ {
				if _, err := drv.SendFrame(size); err != nil {
					failf("SendFrame failed at step %d: %v", step, err)
				}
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
	for _, pr := range sim.peerRelays {
		sim.BlackholePeerRelay(pr, false)
		sim.SetPeerRelayImpairment(pr, natlab.Impairment{Latency: opts.peerRelayLatency})
	}
	sim.relay.SetDataBlackhole(false)
	sim.relay.SetSignalBlackhole(false)
	sim.relay.SetDialRelayError(nil)
	sim.relay.SetLatency(opts.centralRelayLatency)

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
