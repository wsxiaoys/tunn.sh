package netmon

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"tunn.sh/internal/x/netiface"
)

// dstOSMonitor is a deterministic, controllable osMonitor for DST tests.
// Send never blocks; Close is idempotent so both the test harness (mid-run
// channel close) and Watcher.loop's defer Close() can call it safely.
type dstOSMonitor struct {
	mu     sync.Mutex
	ch     chan struct{}
	closed bool
}

func newDSTOSMonitor() *dstOSMonitor {
	return &dstOSMonitor{ch: make(chan struct{}, 16)}
}

func (m *dstOSMonitor) Events() <-chan struct{} { return m.ch }

func (m *dstOSMonitor) Send() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	select {
	case m.ch <- struct{}{}:
		return true
	default:
		return false
	}
}

func (m *dstOSMonitor) Close() error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.ch)
	}
	m.mu.Unlock()
	return nil
}

func (m *dstOSMonitor) IsClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// dstClock is a deterministic wall+monotonic clock for DST tests.
// Normal reads advance wall and mono identically using the synctest virtual
// clock; ArmWakeJump injects a one-shot wall-only jump exceeding wakeThreshold
// and records via onWakeConsumed when Watcher.loop actually observes it.
type dstClock struct {
	mu             sync.Mutex
	start          time.Time
	extraWall      int64
	pendingJump    int64
	wakeThreshold  int64
	onWakeConsumed func()
}

func newDSTClock(wakeThreshold time.Duration, onWakeConsumed func()) *dstClock {
	return &dstClock{
		start:          time.Now(),
		wakeThreshold:  int64(wakeThreshold),
		onWakeConsumed: onWakeConsumed,
	}
}

func (c *dstClock) ArmWakeJump(d time.Duration) {
	c.mu.Lock()
	c.pendingJump += int64(d)
	c.mu.Unlock()
}

func (c *dstClock) now() (int64, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	mono := int64(time.Since(c.start))
	if c.pendingJump > 0 {
		jump := c.pendingJump
		c.pendingJump = 0
		c.extraWall += jump
		if jump > c.wakeThreshold && c.onWakeConsumed != nil {
			c.onWakeConsumed()
		}
	}
	wall := c.start.UnixNano() + mono + c.extraWall
	return wall, mono
}

// dstNetWorld holds mutable network interface addresses and default route
// protected by a mutex for deterministic simulation.
type dstNetWorld struct {
	mu        sync.Mutex
	addrs     []netiface.Addr
	route     netiface.DefaultRoute
	snapCalls atomic.Int64
}

func (nw *dstNetWorld) snapshot() string {
	nw.snapCalls.Add(1)
	nw.mu.Lock()
	addrs := slices.Clone(nw.addrs)
	route := nw.route
	nw.mu.Unlock()
	return netiface.FingerprintFor(addrs, route)
}

func (nw *dstNetWorld) currentFP() string {
	nw.mu.Lock()
	addrs := slices.Clone(nw.addrs)
	route := nw.route
	nw.mu.Unlock()
	return netiface.FingerprintFor(addrs, route)
}

func (nw *dstNetWorld) set(addrs []netiface.Addr, route netiface.DefaultRoute) {
	nw.mu.Lock()
	nw.addrs = slices.Clone(addrs)
	nw.route = route
	nw.mu.Unlock()
}

type dstSubscriber struct {
	id            int
	name          string
	ch            <-chan Change
	unsub         func()
	slow          bool
	lastDrainedFP string
	everChanged   bool
	wakePending   bool
}

var (
	dstRealIfaces  = []string{"en0", "en1", "pdp_ip0", "utun3"}
	dstNoisyIfaces = []string{"awdl0", "llw0", "anpi0", "ap1", "ipsec0", "bridge0", "lo0"}
)

func randIPv4Addr(rng *rand.Rand, iface string) netiface.Addr {
	subnet := rng.IntN(4) + 1
	host := rng.IntN(200) + 10
	ip := netip.AddrFrom4([4]byte{192, 168, byte(subnet), byte(host)})
	bits := 24
	if rng.IntN(4) == 0 {
		bits = 16
	}
	return netiface.Addr{
		Iface:  iface,
		IP:     ip,
		Prefix: netip.PrefixFrom(ip, bits),
	}
}

func randIPv6AddrInPrefix(rng *rand.Rand, iface string, netID uint16) netiface.Addr {
	var b [16]byte
	b[0] = 0x20
	b[1] = 0x01
	b[2] = 0x0d
	b[3] = 0xb8
	b[4] = byte(netID >> 8)
	b[5] = byte(netID)
	// Random 64-bit interface identifier (SLAAC privacy address).
	for i := 8; i < 16; i++ {
		b[i] = byte(rng.IntN(256))
	}
	b[15] |= 1 // avoid all-zeros host
	ip := netip.AddrFrom16(b)
	return netiface.Addr{
		Iface:  iface,
		IP:     ip,
		Prefix: netip.PrefixFrom(ip, 64),
	}
}

func randNoisyAddr(rng *rand.Rand, iface string) netiface.Addr {
	ip := netip.AddrFrom4([4]byte{169, 254, byte(rng.IntN(10) + 1), byte(rng.IntN(200) + 1)})
	return netiface.Addr{
		Iface:  iface,
		IP:     ip,
		Prefix: netip.PrefixFrom(ip, 16),
	}
}

func randDefaultRoute(rng *rand.Rand) netiface.DefaultRoute {
	var r netiface.DefaultRoute
	if rng.IntN(5) != 0 {
		r.Iface4 = dstRealIfaces[rng.IntN(len(dstRealIfaces))]
		r.Gateway4 = netip.AddrFrom4([4]byte{192, 168, byte(rng.IntN(4) + 1), byte(rng.IntN(3) + 1)})
	}
	if rng.IntN(3) != 0 {
		r.Iface6 = dstRealIfaces[rng.IntN(len(dstRealIfaces))]
		gw := netip.MustParseAddr(fmt.Sprintf("fe80::%d", rng.IntN(4)+1))
		if rng.IntN(2) == 0 {
			gw = gw.WithZone(r.Iface6)
		}
		r.Gateway6 = gw
	}
	return r
}

// TestNetmonDSTStateful runs deterministic stateful simulation tests across
// 50 seeds x 150 steps inside testing/synctest, exercising:
//   - real network state mutations, IPv6 same-/64 privacy rotations, noisy
//     non-default interfaces, default route changes, slice permutations
//   - OS event bursts (< debounce) and mid-run osEvents channel close
//   - host sleep/wake wall-clock jumps
//   - fast, slow/stalled, and dynamically added/removed subscribers
//
// Asserts:
//  1. Order & Noise Invariance
//  2. Convergence + Latest-Wins + Wake Preservation
//  3. Closed osEvents Resilience (no busy-spin, polling fallback works)
//  4. Clean Shutdown without deadlock or goroutine leak
func TestNetmonDSTStateful(t *testing.T) {
	t.Parallel()

	const (
		numSeeds = 50
		numSteps = 150
	)

	for seed := uint64(1); seed <= numSeeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				runDSTSeed(t, seed, numSteps)
			})
		})
	}
}

func runDSTSeed(t *testing.T, seed uint64, numSteps int) {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	var trace []string
	logAction := func(format string, args ...any) {
		trace = append(trace, fmt.Sprintf(format, args...))
	}
	failf := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("seed=%d: %s\ntrace (last 30 of %d):\n%s",
			seed, fmt.Sprintf(format, args...), len(trace),
			strings.Join(trace[max(0, len(trace)-30):], "\n"))
	}

	const (
		interval      = 200 * time.Millisecond
		wakeThreshold = 5 * time.Second
		debounce      = 30 * time.Millisecond
		debounceMax   = 100 * time.Millisecond
	)

	world := &dstNetWorld{}
	// Seed initial realistic network state.
	initAddrs := []netiface.Addr{
		randIPv4Addr(rng, "en0"),
		randIPv6AddrInPrefix(rng, "en0", 1),
	}
	initRoute := randDefaultRoute(rng)
	world.set(initAddrs, initRoute)

	mon := newDSTOSMonitor()

	// Track subscribers and watcher-observed emissions.
	var subsMu sync.Mutex
	var subs []*dstSubscriber
	nextSubID := 1

	// Track Watcher's own view of baseline/emissions by observing when
	// Watcher samples wake jumps and fingerprints.
	var watcherPrevFP string
	var watcherHasBaseline bool
	var wakeConsumedOnThisSample bool

	clk := newDSTClock(wakeThreshold, func() {
		wakeConsumedOnThisSample = true
	})

	// Wrap snapshot+now? Note Watcher.loop calls snapFn() BEFORE now().
	// So we record onWakeConsumed inside clk.now(), and we update subscriber
	// expectations right after Watcher samples! Wait: clk.now() is called
	// once for baseline (with no pending jump), and once per sample right
	// after snapFn().
	var lastSampledFP string
	wrappedSnap := func() string {
		fp := world.snapshot()
		lastSampledFP = fp
		return fp
	}
	wrappedNow := func() (int64, int64) {
		wakeConsumedOnThisSample = false
		w, m := clk.now()
		subsMu.Lock()
		if !watcherHasBaseline {
			watcherHasBaseline = true
			watcherPrevFP = lastSampledFP
			subsMu.Unlock()
			return w, m
		}
		emittedWake := wakeConsumedOnThisSample
		emittedIface := !emittedWake && lastSampledFP != watcherPrevFP
		watcherPrevFP = lastSampledFP
		if emittedWake || emittedIface {
			for _, s := range subs {
				s.everChanged = true
				if emittedWake {
					s.wakePending = true
				}
			}
		}
		subsMu.Unlock()
		return w, m
	}

	w := newWatcher(Config{
		Interval:      interval,
		WakeThreshold: wakeThreshold,
	}, wrappedNow, wrappedSnap)
	w.osMonFn = func() (osMonitor, error) { return mon, nil }
	w.debounce = debounce
	w.debounceMax = debounceMax

	// Register w.Changes() + one fast subscriber + one slow subscriber upfront.
	addSub := func(name string, ch <-chan Change, unsub func(), slow bool) *dstSubscriber {
		subsMu.Lock()
		s := &dstSubscriber{
			id:            nextSubID,
			name:          name,
			ch:            ch,
			unsub:         unsub,
			slow:          slow,
			lastDrainedFP: watcherPrevFP,
		}
		nextSubID++
		subs = append(subs, s)
		subsMu.Unlock()
		return s
	}

	addSub("changes", w.Changes(), func() {}, false)
	fastCh, fastUnsub := w.Subscribe()
	addSub("fast-init", fastCh, fastUnsub, false)
	slowCh, slowUnsub := w.Subscribe()
	addSub("slow-init", slowCh, slowUnsub, true)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w.Start(ctx)
	synctest.Wait()

	drainSub := func(s *dstSubscriber, requireIfChanged bool) {
		select {
		case c := <-s.ch:
			subsMu.Lock()
			wakePending := s.wakePending
			s.lastDrainedFP = c.Fingerprint
			s.everChanged = false
			s.wakePending = false
			subsMu.Unlock()
			if wakePending && c.Reason != ReasonWake {
				failf("sub %s lost ReasonWake: got %+v (wakePending=true)", s.name, c)
			}
			logAction("drain(%s) -> %s fp=%q", s.name, c.Reason, c.Fingerprint)
		default:
			subsMu.Lock()
			everChanged := s.everChanged
			wakePending := s.wakePending
			subsMu.Unlock()
			if requireIfChanged && everChanged {
				failf("sub %s expected pending change (wakePending=%v, curFP=%q), got none",
					s.name, wakePending, world.currentFP())
			}
		}
	}

	// Settle helper: advance past interval + debounceMax so Watcher samples
	// the current world state, then verify Convergence + Latest-Wins + Wake
	// Preservation across all active subscribers.
	settleAndCheck := func(label string) {
		time.Sleep(interval + debounceMax + 10*time.Millisecond)
		synctest.Wait()

		finalFP := world.currentFP()
		subsMu.Lock()
		active := slices.Clone(subs)
		subsMu.Unlock()

		for _, s := range active {
			select {
			case c := <-s.ch:
				subsMu.Lock()
				wakePending := s.wakePending
				s.lastDrainedFP = c.Fingerprint
				s.everChanged = false
				s.wakePending = false
				subsMu.Unlock()
				if c.Fingerprint != finalFP {
					failf("%s: sub %s got stale fingerprint %q, want latest %q (reason=%s)",
						label, s.name, c.Fingerprint, finalFP, c.Reason)
				}
				if wakePending && c.Reason != ReasonWake {
					failf("%s: sub %s lost ReasonWake: got %+v", label, s.name, c)
				}
			default:
				subsMu.Lock()
				everChanged := s.everChanged
				wakePending := s.wakePending
				subsMu.Unlock()
				if everChanged {
					failf("%s: sub %s missed change (wakePending=%v, finalFP=%q)",
						label, s.name, wakePending, finalFP)
				}
			}
		}
	}

	osClosedStep := -1
	for step := 0; step < numSteps; step++ {
		roll := rng.IntN(100)
		switch {
		case roll < 32:
			// Action 1: Mutate network state (real or noise-only).
			subRoll := rng.IntN(6)
			world.mu.Lock()
			addrs := slices.Clone(world.addrs)
			route := world.route
			world.mu.Unlock()
			oldFP := netiface.FingerprintFor(addrs, route)

			switch subRoll {
			case 0:
				// Add or replace IPv4 on a real interface.
				iface := dstRealIfaces[rng.IntN(len(dstRealIfaces))]
				addrs = append(addrs, randIPv4Addr(rng, iface))
				if len(addrs) > 8 {
					addrs = addrs[1:]
				}
				world.set(addrs, route)
				logAction("step=%d mutate:add-ipv4(%s)", step, iface)
			case 1:
				// Remove a random address (possibly going offline).
				if len(addrs) > 0 {
					idx := rng.IntN(len(addrs))
					addrs = slices.Delete(addrs, idx, idx+1)
					world.set(addrs, route)
					logAction("step=%d mutate:remove-addr(len=%d)", step, len(addrs))
				}
			case 2:
				// NOISE-ONLY: Rotate IPv6 SLAAC privacy address within the same /64
				// on an interface that already has a /64 IPv6 address.
				rotated := false
				for i, a := range addrs {
					if a.IP.Unmap().Is6() && a.Prefix.IsValid() && a.Prefix.Bits() == 64 {
						// Keep exact same /64 network prefix, randomize host bits.
						b := a.IP.As16()
						for j := 8; j < 16; j++ {
							b[j] = byte(rng.IntN(256))
						}
						b[15] |= 1
						ip := netip.AddrFrom16(b)
						addrs[i] = netiface.Addr{
							Iface:  a.Iface,
							IP:     ip,
							Prefix: netip.PrefixFrom(ip, 64),
						}
						rotated = true
						break
					}
				}
				if !rotated {
					// Add an IPv6 /64 first (real change).
					addrs = append(addrs, randIPv6AddrInPrefix(rng, "en0", uint16(rng.IntN(3)+1)))
					world.set(addrs, route)
					logAction("step=%d mutate:add-ipv6", step)
				} else {
					newFP := netiface.FingerprintFor(addrs, route)
					if newFP != oldFP {
						failf("step=%d: IPv6 same-/64 rotation changed fingerprint: %q -> %q", step, oldFP, newFP)
					}
					world.set(addrs, route)
					logAction("step=%d noise:rotate-ipv6-same-64", step)
				}
			case 3:
				// Change default route.
				route = randDefaultRoute(rng)
				world.set(addrs, route)
				logAction("step=%d mutate:route(v4=%s v6=%s)", step, route.Iface4, route.Iface6)
			case 4:
				// NOISE-ONLY: Permute slice order.
				rng.Shuffle(len(addrs), func(i, j int) { addrs[i], addrs[j] = addrs[j], addrs[i] })
				newFP := netiface.FingerprintFor(addrs, route)
				if newFP != oldFP {
					failf("step=%d: slice permutation changed fingerprint: %q -> %q", step, oldFP, newFP)
				}
				world.set(addrs, route)
				logAction("step=%d noise:permute(len=%d)", step, len(addrs))
			case 5:
				// NOISE-ONLY: Toggle noisy non-default interface.
				noisyIface := dstNoisyIfaces[rng.IntN(len(dstNoisyIfaces))]
				if noisyIface != route.Iface4 && noisyIface != route.Iface6 {
					removed := false
					for i := 0; i < len(addrs); i++ {
						if addrs[i].Iface == noisyIface {
							addrs = slices.Delete(addrs, i, i+1)
							removed = true
							break
						}
					}
					if !removed {
						addrs = append(addrs, randNoisyAddr(rng, noisyIface))
					}
					newFP := netiface.FingerprintFor(addrs, route)
					if newFP != oldFP {
						failf("step=%d: noisy non-default iface %s changed fingerprint: %q -> %q",
							step, noisyIface, oldFP, newFP)
					}
					world.set(addrs, route)
					logAction("step=%d noise:toggle-noisy(%s)", step, noisyIface)
				}
			}

		case roll < 50:
			// Action 2: Fire osEvents burst (1..10 rapid events with small gaps < debounce).
			burstN := rng.IntN(10) + 1
			logAction("step=%d osEvents-burst(n=%d closed=%v)", step, burstN, mon.IsClosed())
			for i := 0; i < burstN; i++ {
				mon.Send()
				synctest.Wait()
				if i+1 < burstN {
					gap := time.Duration(rng.IntN(15)+1) * time.Millisecond
					time.Sleep(gap)
					synctest.Wait()
				}
			}

		case roll < 58:
			// Action 3: Trigger host sleep/wake clock jump (> wakeThreshold).
			jump := wakeThreshold + time.Duration(rng.IntN(60)+1)*time.Second
			clk.ArmWakeJump(jump)
			logAction("step=%d wake-jump(%v)", step, jump)

		case roll < 76:
			// Action 4: Advance virtual time.
			durations := []time.Duration{
				5 * time.Millisecond,
				20 * time.Millisecond,
				50 * time.Millisecond,
				150 * time.Millisecond,
				interval + 20*time.Millisecond,
			}
			dt := durations[rng.IntN(len(durations))]
			time.Sleep(dt)
			synctest.Wait()
			logAction("step=%d sleep(%v)", step, dt)

		case roll < 88:
			// Action 5: Drain a subscriber (fast subscribers drain often;
			// slow subscribers drain rarely so they accumulate multiple events).
			subsMu.Lock()
			idx := rng.IntN(len(subs))
			s := subs[idx]
			subsMu.Unlock()
			if !s.slow || rng.IntN(5) == 0 {
				drainSub(s, false)
			}

		case roll < 96:
			// Action 6: Add or remove a dynamic subscriber.
			subsMu.Lock()
			canRemove := len(subs) > 3
			subsMu.Unlock()
			if canRemove && rng.IntN(2) == 0 {
				subsMu.Lock()
				idx := 3 + rng.IntN(len(subs)-3) // keep changes, fast-init, slow-init
				s := subs[idx]
				subs = slices.Delete(subs, idx, idx+1)
				subsMu.Unlock()
				s.unsub()
				logAction("step=%d unsub(%s)", step, s.name)
			} else {
				ch, unsub := w.Subscribe()
				slow := rng.IntN(2) == 0
				name := fmt.Sprintf("dyn-%d", nextSubID)
				addSub(name, ch, unsub, slow)
				logAction("step=%d sub(%s slow=%v)", step, name, slow)
			}

		default:
			// Action 7: Close osEvents mid-run (once per seed) and verify no busy-spin.
			if !mon.IsClosed() && step > 20 {
				_ = mon.Close()
				synctest.Wait()
				osClosedStep = step
				logAction("step=%d close-osEvents", step)

				// Flush any already-armed debounce/maxWait timer, then verify
				// quiet sub-interval sleep does NOT spin snapCalls.
				time.Sleep(debounceMax + 5*time.Millisecond)
				synctest.Wait()
				callsBefore := world.snapCalls.Load()
				time.Sleep(interval / 4)
				synctest.Wait()
				callsAfter := world.snapCalls.Load()
				if callsAfter-callsBefore > 1 {
					failf("step=%d: closed osEvents busy-spun snapCalls: %d -> %d in %v",
						step, callsBefore, callsAfter, interval/4)
				}
			}
		}

		// Periodic settle checkpoint every 50 steps.
		if step > 0 && step%50 == 0 {
			settleAndCheck(fmt.Sprintf("checkpoint-step-%d", step))
		}
	}

	// Final convergence check across all active subscribers.
	settleAndCheck("final-convergence")

	// If osEvents was closed during the run, explicitly verify polling fallback
	// still detects a fresh network change after close.
	if osClosedStep >= 0 {
		world.set([]netiface.Addr{
			{
				Iface:  "en0",
				IP:     netip.MustParseAddr("10.250.250.1"),
				Prefix: netip.MustParsePrefix("10.250.250.0/24"),
			},
		}, netiface.DefaultRoute{
			Iface4:   "en0",
			Gateway4: netip.MustParseAddr("10.250.250.254"),
		})
		settleAndCheck("post-osEvents-close-polling")
	}

	// Invariant 5: Clean shutdown (no deadlock, no goroutine leak).
	subsMu.Lock()
	for _, s := range subs {
		s.unsub()
	}
	subsMu.Unlock()
	w.Stop()
	// Idempotent second Stop.
	w.Stop()
}

// TestNetmonDSTBoundedLivenessUnderStorm verifies Invariant 2 across 30 seeds:
// under a continuous osEvents storm (firing every debounce/2) after a real
// network change, a Change MUST be emitted within debounceMax (+ small slack),
// never starved.
func TestNetmonDSTBoundedLivenessUnderStorm(t *testing.T) {
	t.Parallel()

	for seed := uint64(1); seed <= 30; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				rng := rand.New(rand.NewPCG(seed, 0x517cc1b727220a95))
				debounce := time.Duration(rng.IntN(40)+10) * time.Millisecond
				debounceMax := debounce + time.Duration(rng.IntN(120)+20)*time.Millisecond
				stormStep := debounce / 2
				if stormStep < time.Millisecond {
					stormStep = time.Millisecond
				}

				world := &dstNetWorld{}
				world.set([]netiface.Addr{randIPv4Addr(rng, "en0")}, randDefaultRoute(rng))
				mon := newDSTOSMonitor()
				clk := newDSTClock(DefaultWakeThreshold, nil)

				w := newWatcher(Config{
					Interval:      time.Hour, // polling disabled; only OS events drive detection
					WakeThreshold: DefaultWakeThreshold,
				}, clk.now, world.snapshot)
				w.osMonFn = func() (osMonitor, error) { return mon, nil }
				w.debounce = debounce
				w.debounceMax = debounceMax

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w.Start(ctx)
				defer w.Stop()
				synctest.Wait()

				// Apply a guaranteed real network change.
				oldFP := world.currentFP()
				var newFP string
				for attempt := 0; attempt < 20; attempt++ {
					addrs := []netiface.Addr{
						{
							Iface:  "pdp_ip0",
							IP:     netip.AddrFrom4([4]byte{100, 64, byte(seed), byte(attempt + 1)}),
							Prefix: netip.MustParsePrefix("100.64.0.0/10"),
						},
					}
					route := netiface.DefaultRoute{
						Iface4:   "pdp_ip0",
						Gateway4: netip.MustParseAddr("100.64.0.1"),
					}
					world.set(addrs, route)
					newFP = world.currentFP()
					if newFP != oldFP {
						break
					}
				}

				// Drive a continuous OS event storm spaced by debounce/2.
				start := time.Now()
				var got Change
				var received bool
				for time.Since(start) <= debounceMax+stormStep {
					mon.Send()
					synctest.Wait()
					select {
					case got = <-w.Changes():
						received = true
					default:
					}
					if received {
						break
					}
					time.Sleep(stormStep)
					synctest.Wait()
					select {
					case got = <-w.Changes():
						received = true
					default:
					}
					if received {
						break
					}
				}
				elapsed := time.Since(start)
				if !received {
					t.Fatalf("seed=%d: starved under osEvents storm (debounce=%v debounceMax=%v stormStep=%v elapsed=%v)",
						seed, debounce, debounceMax, stormStep, elapsed)
				}
				if elapsed > debounceMax+stormStep {
					t.Fatalf("seed=%d: emission exceeded debounceMax: elapsed=%v debounceMax=%v",
						seed, elapsed, debounceMax)
				}
				if got.Reason != ReasonIface || got.Fingerprint != newFP {
					t.Fatalf("seed=%d: got %+v, want ReasonIface/%q", seed, got, newFP)
				}
			})
		})
	}
}

// TestNetmonDSTNoiseOnlyNeverEmits verifies Invariant 1 end-to-end across
// 30 seeds: permuting addrs, rotating IPv6 addresses within the same /64,
// toggling noisy non-default interfaces, and toggling IPv6 gateway zones
// NEVER emit a spurious ReasonIface even under heavy OS event bursts and polls.
func TestNetmonDSTNoiseOnlyNeverEmits(t *testing.T) {
	t.Parallel()

	for seed := uint64(1); seed <= 30; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				rng := rand.New(rand.NewPCG(seed, 0xa0761d6478bd642f))
				world := &dstNetWorld{}
				baseAddrs := []netiface.Addr{
					randIPv4Addr(rng, "en0"),
					randIPv6AddrInPrefix(rng, "en0", 42),
					randIPv6AddrInPrefix(rng, "utun3", 99),
				}
				baseRoute := netiface.DefaultRoute{
					Iface4:   "en0",
					Gateway4: netip.MustParseAddr("192.168.1.1"),
					Iface6:   "en0",
					Gateway6: netip.MustParseAddr("fe80::1").WithZone("en0"),
				}
				world.set(baseAddrs, baseRoute)
				baseFP := world.currentFP()

				mon := newDSTOSMonitor()
				clk := newDSTClock(DefaultWakeThreshold, nil)
				w := newWatcher(Config{
					Interval:      100 * time.Millisecond,
					WakeThreshold: DefaultWakeThreshold,
				}, clk.now, world.snapshot)
				w.osMonFn = func() (osMonitor, error) { return mon, nil }

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w.Start(ctx)
				defer w.Stop()
				synctest.Wait()

				for step := 0; step < 60; step++ {
					// Construct a noise-only perturbation of baseAddrs + baseRoute.
					cur := slices.Clone(baseAddrs)
					// Rotate all IPv6 privacy addresses within their same /64.
					for i, a := range cur {
						if a.IP.Unmap().Is6() {
							b := a.IP.As16()
							for j := 8; j < 16; j++ {
								b[j] = byte(rng.IntN(256))
							}
							b[15] |= 1
							ip := netip.AddrFrom16(b)
							cur[i] = netiface.Addr{
								Iface:  a.Iface,
								IP:     ip,
								Prefix: netip.PrefixFrom(ip, 64),
							}
						}
					}
					// Add 0..3 random noisy non-default interfaces.
					nNoisy := rng.IntN(4)
					for i := 0; i < nNoisy; i++ {
						cur = append(cur, randNoisyAddr(rng, dstNoisyIfaces[rng.IntN(len(dstNoisyIfaces))]))
					}
					// Permute slice order.
					rng.Shuffle(len(cur), func(i, j int) { cur[i], cur[j] = cur[j], cur[i] })

					// Toggle IPv6 gateway zone.
					r := baseRoute
					if rng.IntN(2) == 0 {
						r.Gateway6 = r.Gateway6.WithZone("")
					} else {
						r.Gateway6 = r.Gateway6.WithZone("en0")
					}

					if gotFP := netiface.FingerprintFor(cur, r); gotFP != baseFP {
						t.Fatalf("seed=%d step=%d: noise-only mutation changed fingerprint: %q -> %q",
							seed, step, baseFP, gotFP)
					}
					world.set(cur, r)

					// Fire OS event and advance time.
					mon.Send()
					synctest.Wait()
					time.Sleep(time.Duration(rng.IntN(120)+5) * time.Millisecond)
					synctest.Wait()

					select {
					case c := <-w.Changes():
						t.Fatalf("seed=%d step=%d: spurious change emitted on noise-only mutation: %+v",
							seed, step, c)
					default:
					}
				}
			})
		})
	}
}

// TestNetmonSharedSubscribeDST exercises the process-wide shared Subscribe(ctx)
// reference-counting state machine across multiple seeds and concurrent
// subscribers: random interleavings of Subscribe, ctx cancellation, explicit
// release, duplicate release, refcount hitting zero and re-creating the shared
// watcher, and live fingerprint mutations.
func TestNetmonSharedSubscribeDST(t *testing.T) {
	// Not t.Parallel(): overrides package-level sharedNew.
	for seed := uint64(1); seed <= 10; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rng := rand.New(rand.NewPCG(seed, 0x51a7ed01))
				var snap atomic.Value
				snap.Store("v0")
				var created atomic.Int32

				origSharedNew := sharedNew
				sharedNew = func() *Watcher {
					created.Add(1)
					clk := &stepClock{step: int64(20 * time.Millisecond)}
					return newWatcher(
						Config{Interval: 20 * time.Millisecond, WakeThreshold: 5 * time.Second},
						clk.now,
						func() string { return snap.Load().(string) },
					)
				}
				defer func() { sharedNew = origSharedNew }()

				type activeHandle struct {
					ch      <-chan Change
					cancel  context.CancelFunc
					release func()
				}
				var handles []*activeHandle

				for step := 0; step < 60; step++ {
					op := rng.IntN(100)
					switch {
					case op < 35 || len(handles) == 0:
						// Subscribe a new caller (possibly with nil ctx or cancellable ctx).
						var ctx context.Context
						var cancel context.CancelFunc
						if rng.IntN(5) == 0 {
							ctx = nil
							cancel = func() {}
						} else {
							ctx, cancel = context.WithCancel(t.Context())
						}
						ch, rel := Subscribe(ctx)
						handles = append(handles, &activeHandle{ch: ch, cancel: cancel, release: rel})
						synctest.Wait()

					case op < 55:
						// Release one subscriber explicitly (and sometimes twice to test idempotency).
						idx := rng.IntN(len(handles))
						h := handles[idx]
						handles = append(handles[:idx], handles[idx+1:]...)
						h.release()
						if rng.IntN(2) == 0 {
							h.release()
						}
						h.cancel()
						synctest.Wait()

					case op < 75:
						// Cancel ctx to trigger async release, sometimes racing with explicit release.
						idx := rng.IntN(len(handles))
						h := handles[idx]
						handles = append(handles[:idx], handles[idx+1:]...)
						if rng.IntN(2) == 0 {
							go h.release()
						}
						h.cancel()
						synctest.Wait()
						h.release()
						synctest.Wait()

					case op < 90:
						// Mutate fingerprint and advance past poll interval.
						nextFP := fmt.Sprintf("v%d-%d", seed, step)
						snap.Store(nextFP)
						time.Sleep(30 * time.Millisecond)
						synctest.Wait()
						for _, h := range handles {
							select {
							case c := <-h.ch:
								if c.Fingerprint != nextFP {
									t.Fatalf("seed=%d step=%d: subscriber got stale fp %q, want %q",
										seed, step, c.Fingerprint, nextFP)
								}
							default:
								t.Fatalf("seed=%d step=%d: active subscriber missed change %q",
									seed, step, nextFP)
							}
						}

					default:
						// Drain all active subscribers to 0 so sharedWatcher tears down,
						// then verify refcount and watcher are cleanly reset.
						for _, h := range handles {
							h.cancel()
							h.release()
						}
						handles = nil
						synctest.Wait()

						sharedMu.Lock()
						refs := sharedRefs
						sw := sharedWatcher
						sharedMu.Unlock()
						if refs != 0 || sw != nil {
							t.Fatalf("seed=%d step=%d: after releasing all subscribers, sharedRefs=%d sharedWatcher=%v, want 0/nil",
								seed, step, refs, sw)
						}
					}
				}

				// Final teardown invariant: release all remaining handles and verify
				// sharedRefs == 0 and sharedWatcher == nil.
				for _, h := range handles {
					h.cancel()
					h.release()
				}
				synctest.Wait()

				sharedMu.Lock()
				refs := sharedRefs
				sw := sharedWatcher
				sharedMu.Unlock()
				if refs != 0 || sw != nil {
					t.Fatalf("seed=%d final: sharedRefs=%d sharedWatcher=%v, want 0/nil", seed, refs, sw)
				}
				if created.Load() == 0 {
					t.Fatalf("seed=%d: expected sharedNew to be invoked at least once", seed)
				}
			})
		})
	}
}
