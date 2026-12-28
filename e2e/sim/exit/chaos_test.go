package exitsim

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/testing/natlab"
)

func parseChaosConfig(t *testing.T) (seeds []int64, steps int) {
	t.Helper()
	seeds = []int64{1001, 2002, 3003}
	steps = 15

	if raw := strings.TrimSpace(os.Getenv("EXITSIM_SEED")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			t.Fatalf("invalid EXITSIM_SEED %q: %v", raw, err)
		}
		seeds = []int64{v}
	} else if raw := strings.TrimSpace(os.Getenv("EXITSIM_SEEDS")); raw != "" {
		if strings.Contains(raw, ",") {
			var parsed []int64
			for _, part := range strings.Split(raw, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				v, err := strconv.ParseInt(part, 10, 64)
				if err != nil {
					t.Fatalf("invalid EXITSIM_SEEDS entry %q: %v", part, err)
				}
				parsed = append(parsed, v)
			}
			if len(parsed) > 0 {
				seeds = parsed
			}
		} else {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				t.Fatalf("invalid EXITSIM_SEEDS count %q: %v", raw, err)
			}
			seeds = make([]int64, n)
			for i := 0; i < n; i++ {
				seeds[i] = int64(1001 + i)
			}
		}
	}

	if raw := strings.TrimSpace(os.Getenv("EXITSIM_STEPS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			t.Fatalf("invalid EXITSIM_STEPS %q: %v", raw, err)
		}
		steps = n
	}
	return seeds, steps
}

// TestExitSimChaos runs seeded randomized action-sequence screening across the
// full Exit routing stack (natlab + listener + exit.Server + AMP relays +
// exitdial.Dialer + exit.Client).
//
// Default in CI: 3 fixed seeds x 15 steps.
// Local soak: EXITSIM_SEEDS=15 EXITSIM_STEPS=20 go test -race -count=1 ./e2e/sim/exit -run TestExitSimChaos
func TestExitSimChaos(t *testing.T) {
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
	// Diversify topologies across seeds: Public IPv4, Cone exit, and Dual-Stack IPv4+IPv6.
	switch seed % 3 {
	case 1:
		opts.exitNAT = natlab.Cone
	case 2:
		opts.enableIPv6 = true
		opts.v6StatefulFirewall = true
	}
	opts.withAltDirectIP = true
	opts.withSecondExit = true
	opts.portHopInterval = 80 * time.Millisecond
	opts.portHopCooldown = 120 * time.Millisecond
	opts.probeDelay = 100 * time.Millisecond
	opts.minDwell = 200 * time.Millisecond
	opts.healthInterval = 60 * time.Millisecond
	sim := newExitSim(t, opts)

	var trace []string
	record := func(action string) {
		trace = append(trace, action)
	}
	failf := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nseed=%d steps=%d\nrepro: EXITSIM_SEED=%d EXITSIM_STEPS=%d go test -race -count=1 ./e2e/sim/exit -run TestExitSimChaos\nactions:\n  %s",
			fmt.Sprintf(format, args...), seed, steps, seed, steps, strings.Join(trace, "\n  "))
	}

	allDirectIPs := append(sim.exitA.DirectIPs(), sim.exitB.DirectIPs()...)
	checkBypassInvariant := func(where string) {
		for _, dip := range allDirectIPs {
			if sim.hasBypassIP(dip) {
				failf("invariant violated (%s): direct exit IP %v reported via OnBypassIP (all=%v)",
					where, dip, sim.bypassIPList())
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Start with exit-a selected.
	record("select(exit-a)")
	if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"}); err != nil {
		failf("initial Select(exit-a): %v", err)
	}
	activeNode := "exit-a"

	var pendingDirectRestore *simutil.ExitNode

	for step := 0; step < steps; step++ {
		if pendingDirectRestore != nil {
			target := pendingDirectRestore
			pendingDirectRestore = nil
			record(fmt.Sprintf("step %d: restore-direct-blackhole(%s)", step, target.Name))
			target.EP.Blackhole(false)
			if target.AltEP != nil {
				target.AltEP.Blackhole(false)
			}
		}

		switch rng.Intn(17) {
		case 0: // Degrade direct link on exit-a or exit-b
			target := sim.exitA
			if rng.Intn(2) == 1 {
				target = sim.exitB
			}
			lat := time.Duration(100+rng.Intn(120)) * time.Millisecond
			loss := 0.05 + float64(rng.Intn(40))/100.0
			record(fmt.Sprintf("step %d: degrade-direct(%s, lat=%s, loss=%.2f)", step, target.Name, lat, loss))
			sim.SetDirectImpairment(target, natlab.Impairment{Latency: lat, LossRate: loss})

		case 1: // Recover direct link
			target := sim.exitA
			if rng.Intn(2) == 1 {
				target = sim.exitB
			}
			record(fmt.Sprintf("step %d: recover-direct(%s)", step, target.Name))
			target.EP.Blackhole(false)
			target.EP.ClearBlockedSources()
			if target.AltEP != nil {
				target.AltEP.Blackhole(false)
				target.AltEP.ClearBlockedSources()
			}
			sim.SetDirectImpairment(target, natlab.Impairment{Latency: 10 * time.Millisecond})

		case 2: // Degrade AMP-1 or AMP-2
			amp := sim.amps[rng.Intn(len(sim.amps))]
			lat := time.Duration(120+rng.Intn(120)) * time.Millisecond
			loss := 0.25 + float64(rng.Intn(30))/100.0
			record(fmt.Sprintf("step %d: degrade-amp(%s, lat=%s, loss=%.2f)", step, amp.Name, lat, loss))
			sim.SetAMPImpairment(amp, natlab.Impairment{Latency: lat, LossRate: loss})

		case 3: // Recover AMP-1 or AMP-2
			amp := sim.amps[rng.Intn(len(sim.amps))]
			record(fmt.Sprintf("step %d: recover-amp(%s)", step, amp.Name))
			amp.EP.Blackhole(false)
			amp.EP.ClearBlockedSources()
			sim.SetAMPImpairment(amp, natlab.Impairment{Latency: 25 * time.Millisecond})

		case 4: // Blackhole active client flows on active exit
			target := sim.exits[activeNode]
			if target == nil {
				target = sim.exitA
			}
			blocked := target.EP.BlackholeExistingFlows()
			record(fmt.Sprintf("step %d: blackhole-flows(%s, count=%d)", step, target.Name, len(blocked)))

		case 5: // Roam: Rebind + Reset + ClearDegraded
			record(fmt.Sprintf("step %d: roam(rebind+reset+clear-degraded)", step))
			sim.RebindClientSockets()
			sim.client.Reset()
			sim.dialer.ClearDegraded()

		case 6: // Swap exit node or clear & re-select
			if rng.Intn(3) == 0 {
				record(fmt.Sprintf("step %d: clear-exit", step))
				sim.client.Clear()
				activeNode = ""
			} else {
				next := "exit-a"
				if activeNode == "exit-a" {
					next = "exit-b"
				}
				record(fmt.Sprintf("step %d: select(%s)", step, next))
				sctx, scancel := context.WithTimeout(ctx, 2*time.Second)
				_, _ = sim.client.Select(sctx, exit.ExitNode{Name: next})
				scancel()
				activeNode = next
			}

		case 7: // Concurrent TCP + UDP echo burst
			record(fmt.Sprintf("step %d: traffic-burst", step))
			var wg sync.WaitGroup
			for w := 0; w < 3; w++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					bctx, bcancel := context.WithTimeout(ctx, 600*time.Millisecond)
					defer bcancel()
					_ = sim.echoTCP(bctx, fmt.Sprintf("chaos-tcp-%d-%d", step, id))
					_ = sim.echoUDP(bctx, fmt.Sprintf("chaos-udp-%d-%d", step, id))
				}(w)
			}
			wg.Wait()

		case 8: // AMP hard blackhole (amp-1 or amp-2)
			amp := sim.amps[rng.Intn(len(sim.amps))]
			record(fmt.Sprintf("step %d: blackhole-amp(%s)", step, amp.Name))
			sim.BlackholeAMP(amp, true)

		case 9: // Asymmetric downlink-only or uplink-only loss (direct or AMP)
			loss := 0.25 + float64(rng.Intn(30))/100.0
			lat := time.Duration(20+rng.Intn(120)) * time.Millisecond
			uplinkOnly := rng.Intn(2) == 1
			if rng.Intn(2) == 0 {
				target := sim.exitA
				if rng.Intn(2) == 1 {
					target = sim.exitB
				}
				if uplinkOnly {
					record(fmt.Sprintf("step %d: asym-uplink-direct(%s, lat=%s, loss=%.2f)", step, target.Name, lat, loss))
					sim.SetDirectUplinkImpairment(target, natlab.Impairment{Latency: lat, LossRate: loss})
				} else {
					record(fmt.Sprintf("step %d: asym-downlink-direct(%s, lat=%s, loss=%.2f)", step, target.Name, lat, loss))
					sim.SetDirectDownlinkImpairment(target, natlab.Impairment{Latency: lat, LossRate: loss})
				}
			} else {
				amp := sim.amps[rng.Intn(len(sim.amps))]
				if uplinkOnly {
					record(fmt.Sprintf("step %d: asym-uplink-amp(%s, lat=%s, loss=%.2f)", step, amp.Name, lat, loss))
					sim.SetAMPUplinkImpairment(amp, natlab.Impairment{Latency: lat, LossRate: loss})
				} else {
					record(fmt.Sprintf("step %d: asym-downlink-amp(%s, lat=%s, loss=%.2f)", step, amp.Name, lat, loss))
					sim.SetAMPDownlinkImpairment(amp, natlab.Impairment{Latency: lat, LossRate: loss})
				}
			}

		case 10: // Concurrent Select / Clear / Reset with active TCP+UDP traffic
			op := rng.Intn(3)
			var opName string
			switch op {
			case 0:
				opName = "reset"
			case 1:
				opName = "clear"
			default:
				next := "exit-a"
				if activeNode == "exit-a" {
					next = "exit-b"
				}
				opName = "select(" + next + ")"
			}
			record(fmt.Sprintf("step %d: concurrent-%s+traffic", step, opName))
			var wg sync.WaitGroup
			for w := 0; w < 2; w++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					tctx, tcancel := context.WithTimeout(ctx, 500*time.Millisecond)
					defer tcancel()
					_ = sim.echoTCP(tctx, fmt.Sprintf("conc-tcp-%d-%d", step, id))
					_ = sim.echoUDP(tctx, fmt.Sprintf("conc-udp-%d-%d", step, id))
				}(w)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				switch op {
				case 0:
					sim.client.Reset()
				case 1:
					sim.client.Clear()
				default:
					next := "exit-a"
					if activeNode == "exit-a" {
						next = "exit-b"
					}
					sctx, scancel := context.WithTimeout(ctx, 1500*time.Millisecond)
					_, _ = sim.client.Select(sctx, exit.ExitNode{Name: next})
					scancel()
				}
			}()
			wg.Wait()
			activeNode = sim.client.SelectedNode().Name

		case 11: // Full direct hard-blackhole for one step (forcing AMP fallback)
			target := sim.exits[activeNode]
			if target == nil {
				target = sim.exitA
			}
			record(fmt.Sprintf("step %d: hard-blackhole-direct(%s)", step, target.Name))
			target.EP.Blackhole(true)
			if target.AltEP != nil {
				target.AltEP.Blackhole(true)
			}
			pendingDirectRestore = target
			// Drive a brief traffic attempt so health/fallback reacts while blackholed.
			bctx, bcancel := context.WithTimeout(ctx, 350*time.Millisecond)
			_ = sim.echoUDP(bctx, fmt.Sprintf("bh-direct-%d", step))
			bcancel()

		case 12: // Rapid double-AMP failover while direct is degraded, then restore one
			target := sim.exits[activeNode]
			if target == nil {
				target = sim.exitA
			}
			restoreIdx := rng.Intn(len(sim.amps))
			record(fmt.Sprintf("step %d: rapid-double-amp-failover(degrade=%s, restore=%s)", step, target.Name, sim.amps[restoreIdx].Name))
			sim.SetDirectImpairment(target, natlab.Impairment{Latency: 140 * time.Millisecond, LossRate: 0.35})
			sim.BlackholeAMP(sim.amp1, true)
			time.Sleep(time.Duration(15+rng.Intn(25)) * time.Millisecond)
			sim.BlackholeAMP(sim.amp2, true)
			time.Sleep(time.Duration(15+rng.Intn(25)) * time.Millisecond)
			sim.BlackholeAMP(sim.amps[restoreIdx], false)
			sim.SetAMPImpairment(sim.amps[restoreIdx], natlab.Impairment{Latency: 25 * time.Millisecond})

		case 13: // Roam racing active dial / probe / traffic burst
			next := activeNode
			if next == "" {
				next = "exit-a"
			}
			if rng.Intn(2) == 1 {
				if next == "exit-a" {
					next = "exit-b"
				} else {
					next = "exit-a"
				}
			}
			record(fmt.Sprintf("step %d: roam-race-dial(%s)", step, next))
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				sctx, scancel := context.WithTimeout(ctx, 1200*time.Millisecond)
				_, _ = sim.client.Select(sctx, exit.ExitNode{Name: next})
				scancel()
			}()
			go func() {
				defer wg.Done()
				bctx, bcancel := context.WithTimeout(ctx, 450*time.Millisecond)
				defer bcancel()
				_ = sim.echoTCP(bctx, fmt.Sprintf("roam-race-tcp-%d", step))
				_ = sim.echoUDP(bctx, fmt.Sprintf("roam-race-udp-%d", step))
			}()
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(5+rng.Intn(25)) * time.Millisecond)
				sim.RebindClientSockets()
				sim.client.Reset()
				sim.dialer.ClearDegraded()
			}()
			wg.Wait()
			activeNode = sim.client.SelectedNode().Name

		case 14: // Dynamic client NAT switch (Cone <-> Symmetric) + roam
			if rng.Intn(2) == 0 {
				record(fmt.Sprintf("step %d: switch-client-nat(symmetric)+roam", step))
				sim.SwitchClientNAT(natlab.Symmetric)
			} else {
				record(fmt.Sprintf("step %d: switch-client-nat(cone)+roam", step))
				sim.SwitchClientNAT(natlab.Cone)
			}
			sim.client.Reset()
			sim.dialer.ClearDegraded()

		case 15: // IPv6/IPv4 family blackhole or IPv6 rebind
			if opts.enableIPv6 {
				switch rng.Intn(4) {
				case 0:
					record(fmt.Sprintf("step %d: blackhole-client-v6(true)", step))
					sim.BlackholeClientIPv6(true)
				case 1:
					record(fmt.Sprintf("step %d: blackhole-client-v6(false)", step))
					sim.BlackholeClientIPv6(false)
				case 2:
					record(fmt.Sprintf("step %d: rebind-client-v6+reset", step))
					sim.RebindClientIPv6()
					sim.client.Reset()
				default:
					on := rng.Intn(2) == 1
					record(fmt.Sprintf("step %d: blackhole-client-v4(%v)", step, on))
					sim.BlackholeClientIPv4(on)
				}
			} else {
				record(fmt.Sprintf("step %d: switch-client-nat-fallback(cone)+roam", step))
				sim.SwitchClientNAT(natlab.Cone)
				sim.client.Reset()
				sim.dialer.ClearDegraded()
			}

		case 16: // Mobile sleep/wake: OS reclaims client UDP sockets + Reset + ClearDegraded
			record(fmt.Sprintf("step %d: mobile-sleep-wake(reclaim+reset+clear-degraded)", step))
			sim.ReclaimClientUDPSockets()
			sim.client.Reset()
			sim.dialer.ClearDegraded()
		}

		checkBypassInvariant(fmt.Sprintf("step %d", step))
		// Brief randomized dwell between actions so async monitors/timers interleave.
		time.Sleep(time.Duration(25+rng.Intn(60)) * time.Millisecond)
	}

	// Restore clean links across the entire simulated network.
	record("restore-all-clean")
	sim.BlackholeClientIPv4(false)
	sim.BlackholeClientIPv6(false)
	sim.SwitchClientNAT(natlab.Cone)
	for _, ex := range []*simutil.ExitNode{sim.exitA, sim.exitB} {
		ex.EP.Blackhole(false)
		ex.EP.ClearBlockedSources()
		if ex.AltEP != nil {
			ex.AltEP.Blackhole(false)
			ex.AltEP.ClearBlockedSources()
		}
		sim.SetDirectImpairment(ex, natlab.Impairment{Latency: 10 * time.Millisecond})
	}
	for _, amp := range sim.amps {
		amp.EP.Blackhole(false)
		amp.EP.ClearBlockedSources()
		sim.SetAMPImpairment(amp, natlab.Impairment{Latency: 25 * time.Millisecond})
	}
	sim.dialer.ClearDegraded()
	if sim.client.SelectedNode().Name == "" {
		record("re-select(exit-a)")
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"}); err != nil {
			failf("re-select(exit-a) after clean restore: %v", err)
		}
	}

	// Global invariant 1: converges to working TCP + UDP exit session within bounded time.
	deadline := time.Now().Add(10 * time.Second)
	var lastTCPErr, lastUDPErr error
	for {
		cctx, ccancel := context.WithTimeout(ctx, 2*time.Second)
		lastTCPErr = sim.echoTCP(cctx, "chaos-final-tcp")
		lastUDPErr = sim.echoUDP(cctx, "chaos-final-udp")
		ccancel()
		if lastTCPErr == nil && lastUDPErr == nil {
			break
		}
		if time.Now().After(deadline) {
			failf("failed to converge to working TCP+UDP after restore: tcpErr=%v udpErr=%v status=%q",
				lastTCPErr, lastUDPErr, sim.client.Status())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Global invariant 2: direct exit RemoteIP never reported via OnBypassIP.
	checkBypassInvariant("final")

	// Global invariant 3: after closing client, all server-side UDP NAT sessions are reaped.
	if err := sim.client.Close(); err != nil {
		failf("client.Close: %v", err)
	}
	// Allow 2s headroom above sim_test's 5s UDPIdleTimeout so orphaned pre-roam
	// QUIC connections whose CONNECTION_CLOSE was dropped by Rebind still reap.
	reapDeadline := time.Now().Add(7 * time.Second)
	for {
		a, b := sim.exitA.Srv.ActiveUDPSessions(), sim.exitB.Srv.ActiveUDPSessions()
		if a == 0 && b == 0 {
			break
		}
		if time.Now().After(reapDeadline) {
			failf("ActiveUDPSessions() did not reach 0 after client.Close: exitA=%d exitB=%d", a, b)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
