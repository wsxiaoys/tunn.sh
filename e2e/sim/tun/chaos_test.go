//go:build !windows

package tunsim

import (
	"context"
	"fmt"
	"math/rand"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/tun"
	"tunn.sh/internal/x/testing/natlab"
)

func parseTunChaosConfig(t *testing.T) (seeds []int64, steps int) {
	t.Helper()
	seeds = []int64{2001, 2002, 2003}
	steps = 12

	if raw := strings.TrimSpace(os.Getenv("TUNSIM_SEED")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			t.Fatalf("invalid TUNSIM_SEED %q: %v", raw, err)
		}
		seeds = []int64{v}
	} else if raw := strings.TrimSpace(os.Getenv("TUNSIM_SEEDS")); raw != "" {
		if strings.Contains(raw, ",") {
			var parsed []int64
			for _, part := range strings.Split(raw, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				v, err := strconv.ParseInt(part, 10, 64)
				if err != nil {
					t.Fatalf("invalid TUNSIM_SEEDS entry %q: %v", part, err)
				}
				parsed = append(parsed, v)
			}
			if len(parsed) > 0 {
				seeds = parsed
			}
		} else {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				t.Fatalf("invalid TUNSIM_SEEDS count %q: %v", raw, err)
			}
			seeds = make([]int64, n)
			for i := 0; i < n; i++ {
				seeds[i] = int64(2001 + i)
			}
		}
	}

	if raw := strings.TrimSpace(os.Getenv("TUNSIM_STEPS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			t.Fatalf("invalid TUNSIM_STEPS %q: %v", raw, err)
		}
		steps = n
	}
	return seeds, steps
}

// TestTunSimChaos runs seeded randomized chaos sequences across the full TUN
// dataplane + Fake OS Router + exitroute + exit.Client + exitdial + natlab
// stack.
//
// Default in CI: 3 seeds x 12 steps.
// Local soak: TUNSIM_SEEDS=20 TUNSIM_STEPS=15 go test -race -count=1 ./e2e/sim/tun -run TestTunSimChaos
func TestTunSimChaos(t *testing.T) {
	seeds, steps := parseTunChaosConfig(t)
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			runTunChaosSeed(t, seed, steps)
		})
	}
}

func runTunChaosSeed(t *testing.T, seed int64, steps int) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))

	opts := defaultTunSimOptions(seed)
	opts.probeDelay = 90 * time.Millisecond
	opts.minDwell = 180 * time.Millisecond
	opts.healthInterval = 60 * time.Millisecond
	opts.udpIdleTimeout = 2 * time.Second
	if seed%3 == 0 {
		opts.fakeIPPoolSize = 24
	}
	sim := newTunSim(t, opts)

	var trace []string
	record := func(action string) {
		trace = append(trace, action)
	}
	failf := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nseed=%d steps=%d\nrepro: TUNSIM_SEED=%d TUNSIM_STEPS=%d go test -race -count=1 ./e2e/sim/tun -run TestTunSimChaos\nactions:\n  %s",
			fmt.Sprintf(format, args...), seed, steps, seed, steps, strings.Join(trace, "\n  "))
	}

	exitAIP := sim.exitA.EP.PublicAddr().Addr()
	exitBIP := sim.exitB.EP.PublicAddr().Addr()

	checkInvariants := func(where string) {
		if loops := sim.osRouter.Loops(); len(loops) > 0 {
			failf("routing loop(s) at %s: %v", where, loops)
		}
		if sim.hasReportedBypassIP(exitAIP) || sim.hasReportedBypassIP(exitBIP) {
			failf("direct exit IP pinned via OnBypassIP at %s (exitA=%v exitB=%v reported=%v)",
				where, exitAIP, exitBIP, sim.reportedBypassIPs())
		}
		if q, leaked := sim.upstreamDNS.HasTunnQuery(); leaked {
			failf("leaked .tunn query %q to upstream DNS at %s", q, where)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	record("select(exit-a)")
	if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine}); err != nil {
		failf("initial Select(exit-a): %v", err)
	}
	activeNode := "exit-a"
	policies := []exitroute.Policy{
		{Mode: exitroute.ModeAll},
		{Mode: exitroute.ModeBypass, Code: 86},
		{Mode: exitroute.ModeOnly, Code: 86},
	}

	// Run continuous background TUN DNS+TCP+UDP traffic concurrently with the
	// chaos step loop (policy hot-swaps, exit swaps, roams, blackholes, and
	// asymmetric impairments) to catch deadlocks and routing loops under load.
	bgCtx, bgCancel := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		domains := []string{publicEchoHost, cnBypassHost, directTestHost, "unknown.tunn"}
		i := 0
		for {
			select {
			case <-bgCtx.Done():
				return
			default:
			}
			dom := domains[i%len(domains)]
			i++
			bctx, bcancel := context.WithTimeout(bgCtx, 350*time.Millisecond)
			ip, err := sim.clientStack.queryDNSA(bctx, dom)
			if err == nil && ip.IsValid() {
				port := echoPort
				if ip == netip.MustParseAddr("127.0.0.1") {
					port = netip.MustParseAddrPort(sim.directTCPV4Addr).Port()
				}
				_, _ = sim.tunEchoTCP(bctx, ip, port, fmt.Sprintf("bg-tcp-%d", i))
				udpPort := echoPort
				if ip == netip.MustParseAddr("127.0.0.1") {
					udpPort = sim.directUDPV4Addr.Port()
				}
				_, _ = sim.tunEchoUDP(bctx, ip, udpPort, fmt.Sprintf("bg-udp-%d", i))
			}
			bcancel()
			select {
			case <-bgCtx.Done():
				return
			case <-time.After(35 * time.Millisecond):
			}
		}
	}()
	defer func() {
		bgCancel()
		bgWG.Wait()
	}()

	var (
		pendingDirectRestore *simutil.ExitNode
		pendingDNSRestore    bool
		churnCounter         int
	)

	for step := 0; step < steps; step++ {
		if pendingDirectRestore != nil {
			target := pendingDirectRestore
			pendingDirectRestore = nil
			record(fmt.Sprintf("step %d: restore-direct-blackhole(%s)", step, target.Name))
			sim.BlackholeDirect(target, false)
		}
		if pendingDNSRestore {
			pendingDNSRestore = false
			record(fmt.Sprintf("step %d: restore-upstream-dns", step))
			sim.upstreamDNS.SetFault(dnsFaultNone)
			sim.upstreamDNS.ClearDomainFaults()
			sim.upstreamDNS.DropRate(0)
		}

		switch rng.Intn(17) {
		case 0: // Degrade direct link on exit-a or exit-b
			target := sim.exitA
			if rng.Intn(2) == 1 {
				target = sim.exitB
			}
			lat := time.Duration(100+rng.Intn(120)) * time.Millisecond
			loss := 0.05 + float64(rng.Intn(35))/100.0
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

		case 4: // Swap exit node (exit-a <-> exit-b)
			next := sim.exitA
			if activeNode == "exit-a" {
				next = sim.exitB
			}
			record(fmt.Sprintf("step %d: swap-exit(%s)", step, next.Name))
			sctx, scancel := context.WithTimeout(ctx, 2*time.Second)
			_, _ = sim.client.Select(sctx, exit.ExitNode{Name: next.Name, HostKey: next.HostKeyLine})
			scancel()
			activeNode = next.Name

		case 5: // Clear or re-select exit
			if activeNode != "" && rng.Intn(2) == 0 {
				record(fmt.Sprintf("step %d: clear-exit", step))
				sim.client.Clear()
				activeNode = ""
			} else {
				target := sim.exitA
				if rng.Intn(2) == 1 {
					target = sim.exitB
				}
				record(fmt.Sprintf("step %d: reselect(%s)", step, target.Name))
				sctx, scancel := context.WithTimeout(ctx, 2*time.Second)
				_, _ = sim.client.Select(sctx, exit.ExitNode{Name: target.Name, HostKey: target.HostKeyLine})
				scancel()
				activeNode = target.Name
			}

		case 6: // Hot-swap exitroute policy
			p := policies[rng.Intn(len(policies))]
			record(fmt.Sprintf("step %d: set-policy(%s)", step, p.Mode.String()))
			sim.eng.SetRoutePolicy(p)

		case 7: // Roam: Rebind + Reset + ClearDegraded
			record(fmt.Sprintf("step %d: roam(rebind+reset+clear-degraded)", step))
			sim.RebindClientSockets()
			sim.client.Reset()
			sim.dialer.ClearDegraded()

		case 8: // Concurrent TCP + UDP + Fake-IP DNS burst through tun.Engine
			record(fmt.Sprintf("step %d: tun-traffic-burst", step))
			var wg sync.WaitGroup
			domains := []string{publicEchoHost, cnBypassHost, directTestHost, "unknown.tunn"}
			for w := 0; w < 3; w++ {
				wg.Add(1)
				dom := domains[(step+w)%len(domains)]
				go func(id int, domain string) {
					defer wg.Done()
					bctx, bcancel := context.WithTimeout(ctx, 600*time.Millisecond)
					defer bcancel()
					ip, err := sim.clientStack.queryDNSA(bctx, domain)
					if err != nil || !ip.IsValid() {
						return
					}
					port := echoPort
					if ip == netip.MustParseAddr("127.0.0.1") {
						port = netip.MustParseAddrPort(sim.directTCPV4Addr).Port()
					}
					_, _ = sim.tunEchoTCP(bctx, ip, port, fmt.Sprintf("chaos-tcp-%d-%d", step, id))
					udpPort := echoPort
					if ip == netip.MustParseAddr("127.0.0.1") {
						udpPort = sim.directUDPV4Addr.Port()
					}
					_, _ = sim.tunEchoUDP(bctx, ip, udpPort, fmt.Sprintf("chaos-udp-%d-%d", step, id))
				}(w, dom)
			}
			wg.Wait()

		case 9: // Direct blackhole (full endpoint blackhole for one step or existing-flow blackhole)
			target := sim.exits[activeNode]
			if target == nil {
				target = sim.exitA
			}
			if rng.Intn(2) == 0 {
				record(fmt.Sprintf("step %d: blackhole-direct(%s)", step, target.Name))
				sim.BlackholeDirect(target, true)
				pendingDirectRestore = target
			} else {
				blocked := target.EP.BlackholeExistingFlows()
				record(fmt.Sprintf("step %d: blackhole-direct-flows(%s, count=%d)", step, target.Name, len(blocked)))
			}

		case 10: // AMP hard blackhole (amp-1 or amp-2)
			amp := sim.amps[rng.Intn(len(sim.amps))]
			record(fmt.Sprintf("step %d: blackhole-amp(%s)", step, amp.Name))
			sim.BlackholeAMP(amp, true)

		case 11: // Asymmetric downlink-only or uplink-only loss (direct or AMP)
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

		case 12: // Compound policy + exit/roam hot-swap while background TUN traffic runs
			p := policies[rng.Intn(len(policies))]
			next := sim.exitA
			if activeNode == "exit-a" {
				next = sim.exitB
			}
			record(fmt.Sprintf("step %d: compound-policy(%s)+roam+select(%s)", step, p.Mode.String(), next.Name))
			sim.eng.SetRoutePolicy(p)
			sim.RebindClientSockets()
			sim.client.Reset()
			sim.dialer.ClearDegraded()
			sctx, scancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			_, _ = sim.client.Select(sctx, exit.ExitNode{Name: next.Name, HostKey: next.HostKeyLine})
			scancel()
			activeNode = sim.client.SelectedNode().Name

		case 13: // Upstream DNS fault injection (auto-restored on next step or final restore)
			faults := []struct {
				name string
				mode dnsFaultMode
			}{
				{"SERVFAIL", dnsFaultSERVFAIL},
				{"NXDOMAIN", dnsFaultNXDOMAIN},
				{"Hang", dnsFaultHang},
			}
			f := faults[rng.Intn(len(faults))]
			record(fmt.Sprintf("step %d: dns-fault(%s)", step, f.name))
			sim.upstreamDNS.SetFault(f.mode)
			pendingDNSRestore = true

		case 14: // Unique-hostname Fake-IP churn burst
			const burstN = 6
			startIdx := churnCounter
			churnCounter += burstN
			record(fmt.Sprintf("step %d: fakeip-churn-burst(%d..%d)", step, startIdx, churnCounter-1))
			var wg sync.WaitGroup
			for j := 0; j < burstN; j++ {
				wg.Add(1)
				dom := fmt.Sprintf("host-%d.churn.example", startIdx+j)
				go func(id int, domain string) {
					defer wg.Done()
					bctx, bcancel := context.WithTimeout(ctx, 350*time.Millisecond)
					defer bcancel()
					ip, err := sim.clientStack.queryDNSA(bctx, domain)
					if err != nil || !ip.IsValid() {
						return
					}
					port := echoPort
					if ip == netip.MustParseAddr("127.0.0.1") {
						port = netip.MustParseAddrPort(sim.directTCPV4Addr).Port()
					}
					_, _ = sim.tunEchoTCP(bctx, ip, port, fmt.Sprintf("churn-%d-%d", step, id))
				}(j, dom)
			}
			wg.Wait()

		case 15: // Multi-socket UDP burst (8-12 concurrent sockets to stress conntrack & reaping)
			nSocks := 8 + rng.Intn(5)
			record(fmt.Sprintf("step %d: udp-conntrack-burst(sockets=%d)", step, nSocks))
			var wg sync.WaitGroup
			for j := 0; j < nSocks; j++ {
				wg.Add(1)
				dom := publicEchoHost
				if j%2 == 1 {
					dom = directTestHost
				}
				go func(id int, domain string) {
					defer wg.Done()
					bctx, bcancel := context.WithTimeout(ctx, 350*time.Millisecond)
					defer bcancel()
					ip, err := sim.clientStack.queryDNSA(bctx, domain)
					if err != nil || !ip.IsValid() {
						return
					}
					udpPort := echoPort
					if ip == netip.MustParseAddr("127.0.0.1") {
						udpPort = sim.directUDPV4Addr.Port()
					}
					_, _ = sim.tunEchoUDP(bctx, ip, udpPort, fmt.Sprintf("udp-burst-%d-%d", step, id))
				}(j, dom)
			}
			wg.Wait()

		case 16: // Mobile sleep/wake: OS reclaims client UDP sockets + Reset + ClearDegraded
			record(fmt.Sprintf("step %d: mobile-sleep-wake(reclaim+reset+clear-degraded)", step))
			sim.ReclaimClientUDPSockets()
			sim.client.Reset()
			sim.dialer.ClearDegraded()
		}

		checkInvariants(fmt.Sprintf("step %d", step))
		time.Sleep(time.Duration(20+rng.Intn(45)) * time.Millisecond)
	}

	// Stop background TUN traffic before clean restore & final convergence/reap checks.
	bgCancel()
	bgWG.Wait()

	// Restore clean links, upstream DNS, ModeAll policy, and active exit-a.
	record("restore-all-clean")
	sim.upstreamDNS.SetFault(dnsFaultNone)
	sim.upstreamDNS.ClearDomainFaults()
	sim.upstreamDNS.DropRate(0)
	for _, ex := range []*simutil.ExitNode{sim.exitA, sim.exitB} {
		ex.EP.Blackhole(false)
		ex.EP.ClearBlockedSources()
		sim.SetDirectImpairment(ex, natlab.Impairment{Latency: 10 * time.Millisecond})
	}
	for _, amp := range sim.amps {
		amp.EP.Blackhole(false)
		amp.EP.ClearBlockedSources()
		sim.SetAMPImpairment(amp, natlab.Impairment{Latency: 25 * time.Millisecond})
	}
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeAll})
	sim.dialer.ClearDegraded()
	if sim.client.SelectedNode().Name == "" {
		record("re-select(exit-a)")
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine}); err != nil {
			failf("re-select(exit-a) after clean restore: %v", err)
		}
	}
	wantPrefix := sim.client.SelectedNode().Name + ":"

	// Global invariant 1: converges to working Fake-IP DNS + TCP + UDP within bounded time.
	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for {
		cctx, ccancel := context.WithTimeout(ctx, 2*time.Second)
		fakeIP, err := sim.clientStack.queryDNSA(cctx, publicEchoHost)
		if err == nil && !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
			err = fmt.Errorf("expected Fake-IP, got %v", fakeIP)
		}
		if err == nil {
			var gotTCP string
			gotTCP, err = sim.tunEchoTCP(cctx, fakeIP, echoPort, "chaos-final-tcp")
			if err == nil && gotTCP != wantPrefix+"chaos-final-tcp" {
				err = fmt.Errorf("tcp echo = %q, want %q", gotTCP, wantPrefix+"chaos-final-tcp")
			}
		}
		if err == nil {
			var gotUDP string
			gotUDP, err = sim.tunEchoUDP(cctx, fakeIP, echoPort, "chaos-final-udp")
			if err == nil && gotUDP != wantPrefix+"chaos-final-udp" {
				err = fmt.Errorf("udp echo = %q, want %q", gotUDP, wantPrefix+"chaos-final-udp")
			}
		}
		ccancel()
		if err == nil {
			break
		}
		lastErr = err
		if time.Now().After(deadline) {
			failf("failed to converge to working TUN DNS+TCP+UDP after restore: err=%v status=%q",
				lastErr, sim.client.Status())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Global invariant 2: zero routing loops, zero pinned direct IPs, zero .tunn DNS leaks.
	checkInvariants("final")

	// Global invariant 3: clean shutdown reaps all server-side and engine UDP sessions.
	sim.Close()
	reapDeadline := time.Now().Add(5 * time.Second)
	for {
		a, b := sim.exitA.Srv.ActiveUDPSessions(), sim.exitB.Srv.ActiveUDPSessions()
		engStats := sim.eng.Stats()
		if a == 0 && b == 0 && engStats.ActiveUDP == 0 && engStats.ActiveTCP == 0 {
			break
		}
		if time.Now().After(reapDeadline) {
			failf("leaked sessions after Close: exitA_udp=%d exitB_udp=%d eng=%+v", a, b, engStats)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
