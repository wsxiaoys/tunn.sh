package serversim

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/x/testing/natlab"
)

func parseChaosConfig(t *testing.T) (seeds []int64, steps int) {
	t.Helper()
	seeds = []int64{4001, 4002, 4003}
	steps = 10

	if raw := strings.TrimSpace(os.Getenv("SERVERSIM_SEED")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			t.Fatalf("invalid SERVERSIM_SEED %q: %v", raw, err)
		}
		seeds = []int64{v}
	} else if raw := strings.TrimSpace(os.Getenv("SERVERSIM_SEEDS")); raw != "" {
		if strings.Contains(raw, ",") {
			var parsed []int64
			for _, part := range strings.Split(raw, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				v, err := strconv.ParseInt(part, 10, 64)
				if err != nil {
					t.Fatalf("invalid SERVERSIM_SEEDS entry %q: %v", part, err)
				}
				parsed = append(parsed, v)
			}
			if len(parsed) > 0 {
				seeds = parsed
			}
		} else {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				t.Fatalf("invalid SERVERSIM_SEEDS count %q: %v", raw, err)
			}
			seeds = make([]int64, n)
			for i := 0; i < n; i++ {
				seeds[i] = int64(4001 + i)
			}
		}
	}

	if raw := strings.TrimSpace(os.Getenv("SERVERSIM_STEPS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			t.Fatalf("invalid SERVERSIM_STEPS %q: %v", raw, err)
		}
		steps = n
	}
	return seeds, steps
}

// TestServerSimChaos runs seeded randomized control-plane and data-plane chaos
// against a real internal/server.Server, real SSH node tunnels, real
// listener.Listener nodes, and real relayssh + dial.Dial clients over natlab.WAN.
//
// Default CI: 3 fixed seeds x 10 steps.
// Local soak: SERVERSIM_SEEDS=20 SERVERSIM_STEPS=15 go test -race -count=1 ./e2e/sim/server -run TestServerSimChaos
func TestServerSimChaos(t *testing.T) {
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
	opts.numPeerRelays = 2
	switch seed % 3 {
	case 1:
		opts.callerNAT = natlab.Symmetric
		opts.targetNAT = natlab.Symmetric
		opts.directCandidates = false
	case 2:
		opts.directCandidates = true
		opts.callerNAT = natlab.Cone
		opts.targetNAT = natlab.Cone
	default:
		opts.directCandidates = true
	}

	sim := newServerSim(t, opts)

	var trace []string
	record := func(action string) {
		trace = append(trace, action)
	}
	failf := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nseed=%d steps=%d routes=%v\nrepro: SERVERSIM_SEED=%d SERVERSIM_STEPS=%d go test -race -count=1 ./e2e/sim/server -run TestServerSimChaos\nactions:\n  %s",
			fmt.Sprintf(format, args...), seed, steps, sim.RouteHistory(), seed, steps, strings.Join(trace, "\n  "))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	primaryConn, err := sim.DialClient(ctx, "client-primary")
	if err != nil {
		failf("initial DialClient failed: %v", err)
	}
	defer primaryConn.Close()

	primary := newStreamDriver(primaryConn)
	defer func() {
		primary.Close()
		_ = primaryConn.Close()
		primary.WaitReader()
	}()

	record("initial-burst")
	if err := primary.SendBurst(6, 192, 5*time.Second); err != nil {
		failf("initial burst failed: %v", err)
	}

	directBlackholed := false
	directDegraded := false
	secondarySeq := 0

	for step := 1; step <= steps; step++ {
		if err := primary.IntegrityErr(); err != nil {
			failf("step %d: primary integrity error: %v", step, err)
		}

		switch rng.Intn(7) {
		case 0:
			// Restart real internal/server + reconnect all online nodes.
			record(fmt.Sprintf("step %d: restart-server", step))
			sim.RestartServer()

		case 1:
			// Drop & reconnect target node.
			record(fmt.Sprintf("step %d: drop-reconnect-target", step))
			sim.DropNode("target")
			time.Sleep(40 * time.Millisecond)
			sim.ReconnectNode("target")

		case 2:
			// Drop & reconnect a peer-relay node.
			prName := fmt.Sprintf("peer-relay-%d", 1+rng.Intn(opts.numPeerRelays))
			record(fmt.Sprintf("step %d: drop-reconnect-%s", step, prName))
			sim.SetPeerRelayImpairment(prName, natlab.Impairment{LossRate: 1.0})
			sim.DropNode(prName)
			time.Sleep(40 * time.Millisecond)
			sim.SetPeerRelayImpairment(prName, natlab.Impairment{Latency: opts.peerRelayLatency})
			sim.ReconnectNode(prName)

		case 3:
			// Toggle direct UDP blackhole / degrade / recover.
			switch rng.Intn(3) {
			case 0:
				directBlackholed = !directBlackholed
				directDegraded = false
				record(fmt.Sprintf("step %d: blackhole-direct=%v", step, directBlackholed))
				sim.BlackholeDirect(directBlackholed)
			case 1:
				directDegraded = !directDegraded
				directBlackholed = false
				record(fmt.Sprintf("step %d: degrade-direct=%v", step, directDegraded))
				if directDegraded {
					sim.SetDirectImpairment(natlab.Impairment{Latency: 120 * time.Millisecond, LossRate: 0.25})
				} else {
					sim.SetDirectImpairment(natlab.Impairment{Latency: opts.directLatency})
				}
			default:
				directBlackholed = false
				directDegraded = false
				record(fmt.Sprintf("step %d: recover-direct", step))
				sim.BlackholeDirect(false)
			}

		case 4:
			// Roam caller (Rebind + NetChange + Probe).
			record(fmt.Sprintf("step %d: roam-caller", step))
			sim.Roam()

		case 5:
			// Concurrent secondary client dial & CRC32 echo burst.
			secondarySeq++
			cname := fmt.Sprintf("client-sec-%d", secondarySeq)
			record(fmt.Sprintf("step %d: secondary-dial-%s", step, cname))
			dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
			c2, err := sim.DialClient(dctx, cname)
			dcancel()
			if err != nil {
				failf("step %d: secondary dial %s failed: %v", step, cname, err)
			}
			drv2 := newStreamDriver(c2)
			burstErr := drv2.SendBurst(4, 128, 5*time.Second)
			drv2.Close()
			_ = c2.Close()
			drv2.WaitReader()
			if burstErr != nil {
				failf("step %d: secondary burst %s failed: %v", step, cname, burstErr)
			}

		case 6:
			// Primary client bidirectional CRC32 burst.
			record(fmt.Sprintf("step %d: primary-burst", step))
			if err := primary.SendBurst(5, 256, 8*time.Second); err != nil {
				failf("step %d: primary burst failed: %v", step, err)
			}
		}

		time.Sleep(time.Duration(25+rng.Intn(40)) * time.Millisecond)
	}

	// Restore all faults cleanly at the end.
	record("restore-all-faults")
	sim.BlackholeDirect(false)
	for i := 0; i < opts.numPeerRelays; i++ {
		prName := fmt.Sprintf("peer-relay-%d", i+1)
		sim.SetPeerRelayImpairment(prName, natlab.Impairment{Latency: opts.peerRelayLatency})
		if !sim.isNodeOnline(prName) {
			sim.ReconnectNode(prName)
		}
	}
	if !sim.isNodeOnline("target") {
		sim.ReconnectNode("target")
	}

	// Verify primary client stream recovers and finishes with 0 integrity errors.
	record("final-primary-burst")
	if err := primary.SendBurst(10, 256, 10*time.Second); err != nil {
		failf("final primary burst failed: %v", err)
	}
	if err := primary.IntegrityErr(); err != nil {
		failf("final primary integrity error: %v", err)
	}

	// Verify a fresh secondary client dial also succeeds cleanly.
	record("final-fresh-dial")
	finalConn, err := sim.DialClient(ctx, "client-final")
	if err != nil {
		failf("final fresh DialClient failed: %v", err)
	}
	defer finalConn.Close()
	finalDrv := newStreamDriver(finalConn)
	defer func() {
		finalDrv.Close()
		_ = finalConn.Close()
		finalDrv.WaitReader()
	}()
	if err := finalDrv.SendBurst(8, 256, 6*time.Second); err != nil {
		failf("final fresh burst failed: %v", err)
	}
	if err := finalDrv.IntegrityErr(); err != nil {
		failf("final fresh integrity error: %v", err)
	}
}
