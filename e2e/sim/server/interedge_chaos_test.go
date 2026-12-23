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

func parseInterEdgeChaosConfig(t *testing.T) (seeds []int64, steps int) {
	t.Helper()
	seeds = []int64{5101, 5102, 5103}
	steps = 10

	if raw := strings.TrimSpace(os.Getenv("INTEREDGESIM_SEED")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			t.Fatalf("invalid INTEREDGESIM_SEED %q: %v", raw, err)
		}
		seeds = []int64{v}
	} else if raw := strings.TrimSpace(os.Getenv("INTEREDGESIM_SEEDS")); raw != "" {
		if strings.Contains(raw, ",") {
			var parsed []int64
			for _, part := range strings.Split(raw, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				v, err := strconv.ParseInt(part, 10, 64)
				if err != nil {
					t.Fatalf("invalid INTEREDGESIM_SEEDS entry %q: %v", part, err)
				}
				parsed = append(parsed, v)
			}
			if len(parsed) > 0 {
				seeds = parsed
			}
		} else {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				t.Fatalf("invalid INTEREDGESIM_SEEDS count %q: %v", raw, err)
			}
			seeds = make([]int64, n)
			for i := 0; i < n; i++ {
				seeds[i] = int64(5101 + i)
			}
		}
	}

	if raw := strings.TrimSpace(os.Getenv("INTEREDGESIM_STEPS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			t.Fatalf("invalid INTEREDGESIM_STEPS %q: %v", raw, err)
		}
		steps = n
	}
	return seeds, steps
}

// TestInterEdgeSimChaos runs seeded randomized multi-edge federation chaos
// across 3 real internal/server.Server edges sharing miniredis, migrating
// nodes across edges, restarting random edges, injecting UDP faults, roaming
// callers, and verifying zero byte corruption.
//
// Default CI: 3 fixed seeds x 10 steps.
// Local soak: INTEREDGESIM_SEEDS=20 INTEREDGESIM_STEPS=15 go test -race -count=1 ./e2e/sim/server -run TestInterEdgeSimChaos
func TestInterEdgeSimChaos(t *testing.T) {
	seeds, steps := parseInterEdgeChaosConfig(t)
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			runInterEdgeChaosSeed(t, seed, steps)
		})
	}
}

func runInterEdgeChaosSeed(t *testing.T, seed int64, steps int) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))

	cfg := defaultEdgeSimConfig(seed)
	cfg.edges = []string{"edge-a", "edge-b", "edge-c"}
	cfg.numPeerRelays = 2
	cfg.nodeEdges = map[string]string{
		"target":       "edge-a",
		"peer-relay-1": "edge-a",
		"peer-relay-2": "edge-b",
	}
	switch seed % 3 {
	case 1:
		cfg.callerNAT = natlab.Symmetric
		cfg.targetNAT = natlab.Symmetric
		cfg.directCandidates = false
	case 2:
		cfg.directCandidates = true
		cfg.callerNAT = natlab.Cone
		cfg.targetNAT = natlab.Cone
	default:
		cfg.directCandidates = true
	}

	sim := newEdgeSim(t, cfg)

	var trace []string
	record := func(action string) {
		trace = append(trace, action)
	}
	failf := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nseed=%d steps=%d routes=%v\nrepro: INTEREDGESIM_SEED=%d INTEREDGESIM_STEPS=%d go test -race -count=1 ./e2e/sim/server -run TestInterEdgeSimChaos\nactions:\n  %s",
			fmt.Sprintf(format, args...), seed, steps, sim.RouteHistory(), seed, steps, strings.Join(trace, "\n  "))
	}

	pickOtherEdge := func(current string) string {
		var others []string
		for _, e := range cfg.edges {
			if e != current {
				others = append(others, e)
			}
		}
		return others[rng.Intn(len(others))]
	}

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	primaryConn, err := sim.DialClientOnEdge(ctx, "client-primary", "edge-b")
	if err != nil {
		failf("initial DialClientOnEdge(edge-b) failed: %v", err)
	}
	defer primaryConn.Close()

	primary := newStreamDriver(primaryConn)
	defer func() {
		primary.Close()
		_ = primaryConn.Close()
		primary.WaitReader()
	}()

	record("initial-burst(caller=edge-b,target=edge-a)")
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

		switch rng.Intn(8) {
		case 0:
			// Migrate target to another edge.
			from := sim.nodes["target"].currentEdge()
			to := pickOtherEdge(from)
			record(fmt.Sprintf("step %d: migrate-target %s -> %s", step, from, to))
			sim.MigrateNode("target", to)

		case 1:
			// Migrate a peer-relay to another edge.
			prName := fmt.Sprintf("peer-relay-%d", 1+rng.Intn(cfg.numPeerRelays))
			from := sim.nodes[prName].currentEdge()
			to := pickOtherEdge(from)
			record(fmt.Sprintf("step %d: migrate-%s %s -> %s", step, prName, from, to))
			sim.MigrateNode(prName, to)

		case 2:
			// Restart a random edge (same SSH + inter-edge addresses).
			ename := cfg.edges[rng.Intn(len(cfg.edges))]
			record(fmt.Sprintf("step %d: restart-%s", step, ename))
			sim.RestartEdge(ename)

		case 3:
			// Drop & reconnect target on its current edge.
			curEdge := sim.nodes["target"].currentEdge()
			record(fmt.Sprintf("step %d: drop-reconnect-target(edge=%s)", step, curEdge))
			sim.DropNode("target")
			time.Sleep(40 * time.Millisecond)
			sim.ConnectNodeToEdge("target", curEdge)

		case 4:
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
					sim.SetDirectImpairment(natlab.Impairment{Latency: cfg.directLatency})
				}
			default:
				directBlackholed = false
				directDegraded = false
				record(fmt.Sprintf("step %d: recover-direct", step))
				sim.BlackholeDirect(false)
			}

		case 5:
			// Roam caller.
			record(fmt.Sprintf("step %d: roam-caller", step))
			sim.Roam()

		case 6:
			// Concurrent secondary client dial on a random edge + CRC32 echo burst.
			secondarySeq++
			cname := fmt.Sprintf("client-sec-%d", secondarySeq)
			ename := cfg.edges[rng.Intn(len(cfg.edges))]
			record(fmt.Sprintf("step %d: secondary-dial-%s(edge=%s,targetEdge=%s)", step, cname, ename, sim.nodes["target"].currentEdge()))
			dctx, dcancel := context.WithTimeout(ctx, 6*time.Second)
			c2, err := sim.DialClientOnEdge(dctx, cname, ename)
			dcancel()
			if err != nil {
				failf("step %d: secondary dial %s on %s failed: %v", step, cname, ename, err)
			}
			drv2 := newStreamDriver(c2)
			burstErr := drv2.SendBurst(4, 128, 5*time.Second)
			drv2.Close()
			_ = c2.Close()
			drv2.WaitReader()
			if burstErr != nil {
				failf("step %d: secondary burst %s on %s failed: %v", step, cname, ename, burstErr)
			}

		case 7:
			// Primary CRC32 burst.
			record(fmt.Sprintf("step %d: primary-burst(targetEdge=%s)", step, sim.nodes["target"].currentEdge()))
			if err := primary.SendBurst(5, 256, 8*time.Second); err != nil {
				failf("step %d: primary burst failed: %v", step, err)
			}
		}

		time.Sleep(time.Duration(25+rng.Intn(40)) * time.Millisecond)
	}

	// Restore all faults cleanly at the end.
	record("restore-all-faults")
	sim.BlackholeDirect(false)
	for i := 0; i < cfg.numPeerRelays; i++ {
		prName := fmt.Sprintf("peer-relay-%d", i+1)
		sim.SetPeerRelayImpairment(prName, natlab.Impairment{Latency: cfg.peerRelayLatency})
		if !sim.nodes[prName].isMarkedOnline() {
			sim.ConnectNodeToEdge(prName, sim.nodes[prName].currentEdge())
		}
	}
	if !sim.nodes["target"].isMarkedOnline() {
		sim.ConnectNodeToEdge("target", sim.nodes["target"].currentEdge())
	}

	// Verify primary stream recovers with 0 byte corruption.
	record("final-primary-burst")
	if err := primary.SendBurst(10, 256, 10*time.Second); err != nil {
		failf("final primary burst failed: %v", err)
	}
	if err := primary.IntegrityErr(); err != nil {
		failf("final primary integrity error: %v", err)
	}

	// Verify fresh cross-edge secondary dial (explicitly from a different edge than target).
	targetEdge := sim.nodes["target"].currentEdge()
	crossEdge := pickOtherEdge(targetEdge)
	record(fmt.Sprintf("final-cross-edge-dial(caller=%s,target=%s)", crossEdge, targetEdge))
	finalConn, err := sim.DialClientOnEdge(ctx, "client-final", crossEdge)
	if err != nil {
		failf("final cross-edge DialClientOnEdge(%s -> %s) failed: %v", crossEdge, targetEdge, err)
	}
	defer finalConn.Close()
	finalDrv := newStreamDriver(finalConn)
	defer func() {
		finalDrv.Close()
		_ = finalConn.Close()
		finalDrv.WaitReader()
	}()
	if err := finalDrv.SendBurst(8, 256, 6*time.Second); err != nil {
		failf("final cross-edge burst failed: %v", err)
	}
	if err := finalDrv.IntegrityErr(); err != nil {
		failf("final cross-edge integrity error: %v", err)
	}
}
