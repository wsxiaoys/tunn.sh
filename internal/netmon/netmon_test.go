package netmon

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"tunn.sh/internal/x/netiface"
)

// stepClock is a deterministic clock: every read advances the wall and the
// monotonic reading by the same step, so no wake is ever detected unless a
// one-shot jump is armed. The jump only moves the wall clock, mirroring a host
// suspend that the monotonic clock does not count.
type stepClock struct {
	step int64
	wall atomic.Int64
	mono atomic.Int64
	jump atomic.Int64
}

func (c *stepClock) now() (int64, int64) {
	w := c.wall.Add(c.step + c.jump.Swap(0))
	m := c.mono.Add(c.step)
	return w, m
}

// expectChange waits up to d for a change and returns it, failing otherwise.
func expectChange(t *testing.T, w *Watcher, d time.Duration) Change {
	t.Helper()
	select {
	case c := <-w.Changes():
		return c
	case <-time.After(d):
		t.Fatal("no change event")
		return Change{}
	}
}

// expectNone asserts no change event arrives within d.
func expectNone(t *testing.T, w *Watcher, d time.Duration) {
	t.Helper()
	select {
	case c := <-w.Changes():
		t.Fatalf("unexpected change: %+v", c)
	case <-time.After(d):
	}
}

// A change in the interface fingerprint emits ReasonIface; identical snapshots
// emit nothing.
func TestWatcherIfaceChange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clk := &stepClock{step: int64(10 * time.Millisecond)}
		var snap atomic.Value
		snap.Store("a")
		w := newWatcher(Config{Interval: 10 * time.Millisecond}, clk.now,
			func() string { return snap.Load().(string) })

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.Start(ctx)
		defer w.Stop()

		// A stable fingerprint must stay silent across several polls.
		expectNone(t, w, 80*time.Millisecond)

		snap.Store("b")
		c := expectChange(t, w, 2*time.Second)
		if c.Reason != ReasonIface {
			t.Fatalf("reason = %q, want %q", c.Reason, ReasonIface)
		}
		if c.Fingerprint != "b" {
			t.Fatalf("fingerprint = %q, want %q", c.Fingerprint, "b")
		}

		// The new fingerprint is now the baseline: silence resumes.
		expectNone(t, w, 80*time.Millisecond)
	})
}

// A one-shot wall-clock jump that the monotonic clock does not follow (a host
// resume) emits ReasonWake, with no interface change involved.
func TestWatcherWakeJump(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clk := &stepClock{step: int64(10 * time.Millisecond)}
		w := newWatcher(Config{Interval: 10 * time.Millisecond}, clk.now,
			func() string { return "same" })

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.Start(ctx)
		defer w.Stop()

		// Sanity: no event before the jump.
		expectNone(t, w, 60*time.Millisecond)

		// The host was asleep for a minute: the wall clock jumps, the monotonic
		// clock keeps stepping one interval.
		clk.jump.Store(int64(60 * time.Second))

		c := expectChange(t, w, 2*time.Second)
		if c.Reason != ReasonWake {
			t.Fatalf("reason = %q, want %q", c.Reason, ReasonWake)
		}
		if c.Fingerprint != "same" {
			t.Fatalf("fingerprint = %q, want %q", c.Fingerprint, "same")
		}

		// The jump is consumed: the next polls are quiet again.
		expectNone(t, w, 80*time.Millisecond)
	})
}

// A wake outranks an interface change reported on the same poll (both funnel to
// the same recovery action, and the wake is the more urgent signal).
func TestWatcherWakeBeatsIface(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clk := &stepClock{step: int64(10 * time.Millisecond)}
		var snap atomic.Value
		snap.Store("a")
		w := newWatcher(Config{Interval: 10 * time.Millisecond}, clk.now,
			func() string { return snap.Load().(string) })

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.Start(ctx)
		defer w.Stop()

		expectNone(t, w, 60*time.Millisecond)
		snap.Store("b")
		clk.jump.Store(int64(60 * time.Second))

		if c := expectChange(t, w, 2*time.Second); c.Reason != ReasonWake {
			t.Fatalf("reason = %q, want %q", c.Reason, ReasonWake)
		}
	})
}

// Cancelling the context shuts the loop down cleanly; Stop then returns without
// leaking a goroutine (the test suite runs under -race).
func TestWatcherShutdownOnCancel(t *testing.T) {
	t.Parallel()
	clk := &stepClock{step: 1}
	w := newWatcher(Config{Interval: time.Millisecond}, clk.now, func() string { return "same" })

	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)
	cancel()

	done := make(chan struct{})
	go func() { w.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop never returned after ctx cancel")
	}
}

// Stop ends the loop even while its context is still live.
func TestWatcherStop(t *testing.T) {
	t.Parallel()
	clk := &stepClock{step: 1}
	w := newWatcher(Config{Interval: time.Millisecond}, clk.now, func() string { return "same" })
	w.Start(context.Background())

	done := make(chan struct{})
	go func() { w.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop never returned")
	}
	// Stop is idempotent.
	w.Stop()
}

// A coalescing channel never blocks the poll loop: many changes with no reader
// still let Stop finish promptly.
func TestWatcherCoalescesWithoutReader(t *testing.T) {
	t.Parallel()
	clk := &stepClock{step: int64(10 * time.Millisecond)}
	var n atomic.Int64
	polled := make(chan struct{}, 1)
	w := newWatcher(Config{Interval: 2 * time.Millisecond}, clk.now, func() string {
		cur := n.Add(1)
		if cur >= 3 {
			select {
			case polled <- struct{}{}:
			default:
			}
		}
		return string(rune('a' + cur%26))
	})

	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)
	select {
	case <-polled:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not poll multiple changes")
	}
	cancel()

	done := make(chan struct{})
	go func() { w.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop blocked with an unread change pending")
	}
}

// fingerprint is stable and discerns an address or prefix-length change.
func TestFingerprint(t *testing.T) {
	t.Parallel()
	// The empty set is the empty fingerprint.
	if got := fingerprint(nil); got != "" {
		t.Fatalf("empty fingerprint = %q", got)
	}
	a := []netiface.Addr{{
		IP:     netip.MustParseAddr("192.168.1.5"),
		Prefix: netip.MustParsePrefix("192.168.1.0/24"),
	}}
	if fingerprint(a) != "192.168.1.5/24;" {
		t.Fatalf("fingerprint = %q", fingerprint(a))
	}
	// A prefix-length change is a change (a subnet move), even for the same IP.
	b := []netiface.Addr{{
		IP:     netip.MustParseAddr("192.168.1.5"),
		Prefix: netip.MustParsePrefix("192.168.1.0/16"),
	}}
	if fingerprint(a) == fingerprint(b) {
		t.Fatal("prefix-length change must change the fingerprint")
	}
	// Interface name is included when non-empty, so moving the same IP/prefix
	// onto a different interface (e.g. en0 -> en1 or VPN) changes the fingerprint.
	en0 := []netiface.Addr{{
		Iface:  "en0",
		IP:     netip.MustParseAddr("192.168.1.5"),
		Prefix: netip.MustParsePrefix("192.168.1.0/24"),
	}}
	en1 := []netiface.Addr{{
		Iface:  "en1",
		IP:     netip.MustParseAddr("192.168.1.5"),
		Prefix: netip.MustParsePrefix("192.168.1.0/24"),
	}}
	if got := fingerprint(en0); got != "en0:192.168.1.5/24;" {
		t.Fatalf("en0 fingerprint = %q, want %q", got, "en0:192.168.1.5/24;")
	}
	if fingerprint(en0) == fingerprint(en1) {
		t.Fatal("interface name change must change the fingerprint")
	}
	// CGNAT/VPN interface coming up changes the fingerprint.
	withVPN := append(append([]netiface.Addr(nil), en0...), netiface.Addr{
		Iface:  "utun3",
		IP:     netip.MustParseAddr("100.64.0.5"),
		Prefix: netip.MustParsePrefix("100.64.0.0/10"),
	})
	if fingerprint(en0) == fingerprint(withVPN) {
		t.Fatal("adding CGNAT/VPN address must change the fingerprint")
	}
}

// TestFingerprintIPv6PrefixDedup verifies that IPv6 addresses are fingerprinted
// by their masked network prefix (deduplicated per interface) so SLAAC
// temporary privacy address rotation on the same /64 does not emit ReasonIface,
// while an actual prefix, prefix-length, or interface change still does.
func TestFingerprintIPv6PrefixDedup(t *testing.T) {
	t.Parallel()
	base := []netiface.Addr{
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("192.168.1.5"),
			Prefix: netip.MustParsePrefix("192.168.1.0/24"),
		},
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("2001:db8:1::aaaa"),
			Prefix: netip.MustParsePrefix("2001:db8:1::/64"),
		},
	}
	// Rotating the 64-bit host identifier on the same /64 must keep the same fingerprint.
	rotated := []netiface.Addr{
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("192.168.1.5"),
			Prefix: netip.MustParsePrefix("192.168.1.0/24"),
		},
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("2001:db8:1::bbbb"),
			Prefix: netip.MustParsePrefix("2001:db8:1::/64"),
		},
	}
	if fingerprint(base) != fingerprint(rotated) {
		t.Fatalf("same-/64 SLAAC rotation changed fingerprint: %q vs %q", fingerprint(base), fingerprint(rotated))
	}

	// Accumulating multiple SLAAC temporary addresses on the same (iface, /64)
	// must deduplicate to the same fingerprint.
	multiTemp := append(append([]netiface.Addr(nil), base...),
		netiface.Addr{
			Iface:  "en0",
			IP:     netip.MustParseAddr("2001:db8:1::cccc"),
			Prefix: netip.MustParsePrefix("2001:db8:1::/64"),
		},
		netiface.Addr{
			Iface:  "en0",
			IP:     netip.MustParseAddr("2001:db8:1::dddd"),
			Prefix: netip.MustParsePrefix("2001:db8:1::/64"),
		},
	)
	if fingerprint(base) != fingerprint(multiTemp) {
		t.Fatalf("extra same-/64 SLAAC addresses changed fingerprint: %q vs %q", fingerprint(base), fingerprint(multiTemp))
	}

	// A different /64 prefix must change the fingerprint.
	diffPrefix := []netiface.Addr{
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("192.168.1.5"),
			Prefix: netip.MustParsePrefix("192.168.1.0/24"),
		},
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("2001:db8:2::aaaa"),
			Prefix: netip.MustParsePrefix("2001:db8:2::/64"),
		},
	}
	if fingerprint(base) == fingerprint(diffPrefix) {
		t.Fatalf("different /64 prefix kept same fingerprint %q", fingerprint(base))
	}

	// Same /64 prefix on a different interface must change the fingerprint.
	diffIface := []netiface.Addr{
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("192.168.1.5"),
			Prefix: netip.MustParsePrefix("192.168.1.0/24"),
		},
		{
			Iface:  "en1",
			IP:     netip.MustParseAddr("2001:db8:1::aaaa"),
			Prefix: netip.MustParsePrefix("2001:db8:1::/64"),
		},
	}
	if fingerprint(base) == fingerprint(diffIface) {
		t.Fatalf("different interface kept same fingerprint %q", fingerprint(base))
	}

	// Different prefix length on the same IP must change the fingerprint.
	diffBits := []netiface.Addr{
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("192.168.1.5"),
			Prefix: netip.MustParsePrefix("192.168.1.0/24"),
		},
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("2001:db8:1::aaaa"),
			Prefix: netip.MustParsePrefix("2001:db8:1::/48"),
		},
	}
	if fingerprint(base) == fingerprint(diffBits) {
		t.Fatalf("different prefix length kept same fingerprint %q", fingerprint(base))
	}
}

// ── shared Subscribe fan-out ────────────────────────────────────────────────

// swapSharedNew replaces the process-wide shared-watcher constructor for one
// test, restoring it on cleanup, so a test drives the fan-out with an injectable
// clock and fingerprint instead of a real 2s poll.
func swapSharedNew(t *testing.T, build func() *Watcher) {
	t.Helper()
	prev := sharedNew
	sharedNew = build
	t.Cleanup(func() { sharedNew = prev })
}

// TestSubscribeFanOut: the first subscriber starts ONE shared watcher, every
// concurrent subscriber on the process-wide Subscribe receives each emitted
// change, and the last release stops the watcher and zeroes the refcount (so no
// poll goroutine leaks).
func TestSubscribeFanOut(t *testing.T) {
	clk := &stepClock{step: int64(10 * time.Millisecond)}
	var snap atomic.Value
	snap.Store("a")
	baselines := make(chan chan struct{}, 2)
	swapSharedNew(t, func() *Watcher {
		baselineTaken := make(chan struct{})
		baselines <- baselineTaken
		var once sync.Once
		return newWatcher(Config{Interval: 10 * time.Millisecond}, clk.now, func() string {
			v := snap.Load().(string)
			once.Do(func() { close(baselineTaken) })
			return v
		})
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// One change fans out to every subscriber.
	const n = 3
	chans := make([]<-chan Change, n)
	unsubs := make([]func(), n)
	for i := 0; i < n; i++ {
		chans[i], unsubs[i] = Subscribe(ctx)
	}

	sharedMu.Lock()
	w, refs := sharedWatcher, sharedRefs
	sharedMu.Unlock()
	if w == nil || refs != n {
		t.Fatalf("shared watcher = %v, refs = %d, want a watcher with %d refs", w, refs, n)
	}

	waitBaseline := func(label string) {
		t.Helper()
		var baseline chan struct{}
		select {
		case baseline = <-baselines:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s watcher was never constructed", label)
		}
		select {
		case <-baseline:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s watcher never took its baseline fingerprint", label)
		}
	}

	// Wait until the shared poll loop has taken its baseline fingerprint before
	// moving it, so the flip below reads as a change.
	waitBaseline("shared")
	snap.Store("b")
	for i, ch := range chans {
		select {
		case c := <-ch:
			if c.Reason != ReasonIface {
				t.Fatalf("subscriber %d got reason %q, want %q", i, c.Reason, ReasonIface)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("subscriber %d received no change", i)
		}
	}
	// Releasing every subscriber stops the shared watcher and clears the state.
	done := w.done
	for _, u := range unsubs {
		u()
	}
	sharedMu.Lock()
	left, refs := sharedWatcher, sharedRefs
	sharedMu.Unlock()
	if left != nil || refs != 0 {
		t.Fatalf("after the last release: shared watcher = %v, refs = %d, want nil/0", left, refs)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shared watcher loop did not stop after the last release")
	}

	// A later subscribe starts a fresh shared watcher that still delivers.
	ch, unsub := Subscribe(ctx)
	defer unsub()
	// Wait until the new poll loop has taken its baseline fingerprint before
	// moving it, so the flip below reads as a change.
	waitBaseline("restarted shared")
	snap.Store("c")
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("the restarted shared watcher delivered no change")
	}
}

// TestSubscribeReleasesOnCtxCancel: a subscriber whose ctx is cancelled releases
// itself, stopping the shared watcher when it was the last one.
func TestSubscribeReleasesOnCtxCancel(t *testing.T) {
	swapSharedNew(t, func() *Watcher { return New(Config{Interval: time.Hour}) })

	ctx, cancel := context.WithCancel(context.Background())
	_, unsub := Subscribe(ctx)
	_ = unsub // release must also happen through the ctx, not only this func

	sharedMu.Lock()
	w := sharedWatcher
	sharedMu.Unlock()
	if w == nil {
		t.Fatal("no shared watcher after Subscribe")
	}

	cancel()
	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		t.Fatal("shared watcher did not stop after the subscriber's ctx was cancelled")
	}
	sharedMu.Lock()
	left, refs := sharedWatcher, sharedRefs
	sharedMu.Unlock()
	if left != nil || refs != 0 {
		t.Fatalf("after ctx cancel: shared watcher = %v, refs = %d, want nil/0", left, refs)
	}
}

// TestSubscribeConcurrent: concurrent Subscribe/release is safe under -race and
// leaves no shared watcher or refcount behind.
func TestSubscribeConcurrent(t *testing.T) {
	swapSharedNew(t, func() *Watcher { return New(Config{Interval: 10 * time.Millisecond}) })

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, unsub := Subscribe(ctx)
			unsub()
		}()
	}
	wg.Wait()

	sharedMu.Lock()
	left, refs := sharedWatcher, sharedRefs
	sharedMu.Unlock()
	if left != nil || refs != 0 {
		t.Fatalf("after concurrent release: shared watcher = %v, refs = %d, want nil/0", left, refs)
	}
}

type fakeOSMon struct {
	ch     chan struct{}
	closed atomic.Bool
}

func newFakeOSMon() *fakeOSMon {
	return &fakeOSMon{ch: make(chan struct{}, 8)}
}

func (f *fakeOSMon) Events() <-chan struct{} { return f.ch }
func (f *fakeOSMon) Close() error {
	f.closed.Store(true)
	return nil
}

// TestWatcherOSEventFastDetectionAndCoalescing verifies that OS network events
// trigger change detection in <50ms (even with a long poll interval), coalesce
// bursts into a single snapshot check, and close the OS monitor cleanly on Stop.
func TestWatcherOSEventFastDetectionAndCoalescing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clk := &stepClock{step: int64(10 * time.Millisecond)}
		var snap atomic.Value
		snap.Store("a")
		var snapCalls atomic.Int32
		baselineTaken := make(chan struct{})
		var baseOnce sync.Once

		mon := newFakeOSMon()
		w := newWatcher(Config{Interval: time.Hour}, clk.now, func() string {
			v := snap.Load().(string)
			snapCalls.Add(1)
			baseOnce.Do(func() { close(baselineTaken) })
			return v
		})
		w.osMonFn = func() (osMonitor, error) { return mon, nil }
		w.debounce = 15 * time.Millisecond

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.Start(ctx)

		select {
		case <-baselineTaken:
		case <-time.After(2 * time.Second):
			t.Fatal("baseline not taken")
		}

		// Flip snapshot and fire a burst of 5 OS events.
		snap.Store("b")
		start := time.Now()
		for i := 0; i < 5; i++ {
			mon.ch <- struct{}{}
		}

		c := expectChange(t, w, 500*time.Millisecond)
		elapsed := time.Since(start)
		if c.Reason != ReasonIface {
			t.Fatalf("reason = %q, want %q", c.Reason, ReasonIface)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("OS-event detection took %v, want fast (<200ms)", elapsed)
		}
		// Baseline (1) + 1 coalesced burst check = 2 calls (not 6).
		if got := snapCalls.Load(); got != 2 {
			t.Fatalf("snapCalls = %d, want 2 (1 baseline + 1 coalesced burst)", got)
		}

		w.Stop()
		if !mon.closed.Load() {
			t.Fatal("OS monitor was not closed on Watcher.Stop()")
		}
	})
}

// TestWatcherOSMonitorErrorFallsBackToPolling verifies that an OS monitor
// creation error does not break the Watcher: it falls back to ticker polling.
func TestWatcherOSMonitorErrorFallsBackToPolling(t *testing.T) {
	t.Parallel()
	clk := &stepClock{step: int64(10 * time.Millisecond)}
	var snap atomic.Value
	snap.Store("a")
	baselineTaken := make(chan struct{})
	var baseOnce sync.Once

	w := newWatcher(Config{Interval: 10 * time.Millisecond}, clk.now, func() string {
		v := snap.Load().(string)
		baseOnce.Do(func() { close(baselineTaken) })
		return v
	})
	w.osMonFn = func() (osMonitor, error) { return nil, errors.New("netlink unavailable") }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.Start(ctx)
	defer w.Stop()

	select {
	case <-baselineTaken:
	case <-time.After(2 * time.Second):
		t.Fatal("baseline not taken")
	}
	snap.Store("b")
	if c := expectChange(t, w, 2*time.Second); c.Reason != ReasonIface {
		t.Fatalf("reason = %q, want %q", c.Reason, ReasonIface)
	}
}

// TestRealOSMonitorOpenClose verifies the platform-native OS monitor opens and
// closes cleanly without blocking or racing.
func TestRealOSMonitorOpenClose(t *testing.T) {
	t.Parallel()
	mon, err := newOSMonitor()
	if err != nil {
		t.Skipf("OS monitor unavailable in this environment: %v", err)
	}
	if mon == nil {
		return // unsupported OS stub
	}
	done := make(chan struct{})
	go func() {
		_ = mon.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("real OS monitor Close() blocked")
	}
	// Idempotent second close.
	_ = mon.Close()
}

// TestDefaultOSMonitorDisabledInSynctest verifies that defaultOSMonitor skips
// opening a blocking OS route socket inside a testing/synctest bubble (where
// fake time starts in year 2000) so callers starting a Watcher in synctest
// bubbles fall back to polling without stalling fake time.
func TestDefaultOSMonitorDisabledInSynctest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mon, err := defaultOSMonitor()
		if err != nil {
			t.Fatalf("defaultOSMonitor() err = %v, want nil", err)
		}
		if mon != nil {
			_ = mon.Close()
			t.Fatal("defaultOSMonitor() returned non-nil monitor inside synctest bubble")
		}
		w := New(Config{Interval: 100 * time.Millisecond})
		w.snapFn = func() string { return "stable" }
		ctx, cancel := context.WithCancel(t.Context())
		w.Start(ctx)
		synctest.Wait()
		time.Sleep(250 * time.Millisecond)
		cancel()
		w.Stop()
	})
}

// TestFingerprintWithRoute verifies that default-route egress (interface and
// gateway for IPv4 and IPv6) is included in the fingerprint so dual-NIC route
// switches and gateway changes emit ReasonIface even when interface IPs do not
// change, while offline empty addrs always remain "".
func TestFingerprintWithRoute(t *testing.T) {
	t.Parallel()

	dualNIC := []netiface.Addr{
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("192.168.1.5"),
			Prefix: netip.MustParsePrefix("192.168.1.0/24"),
		},
		{
			Iface:  "en1",
			IP:     netip.MustParseAddr("10.0.0.5"),
			Prefix: netip.MustParsePrefix("10.0.0.0/24"),
		},
	}

	rWiFi := netiface.DefaultRoute{
		Iface4:   "en0",
		Gateway4: netip.MustParseAddr("192.168.1.1"),
	}
	rEth := netiface.DefaultRoute{
		Iface4:   "en1",
		Gateway4: netip.MustParseAddr("10.0.0.1"),
	}
	rWiFiNewGW := netiface.DefaultRoute{
		Iface4:   "en0",
		Gateway4: netip.MustParseAddr("192.168.1.254"),
	}

	fpWiFi := fingerprintWithRoute(dualNIC, rWiFi)
	fpEth := fingerprintWithRoute(dualNIC, rEth)
	fpWiFiNewGW := fingerprintWithRoute(dualNIC, rWiFiNewGW)

	if fpWiFi == fpEth {
		t.Fatalf("dual-NIC default route switch produced identical fingerprint %q", fpWiFi)
	}
	if fpWiFi == fpWiFiNewGW {
		t.Fatalf("gateway change on same iface produced identical fingerprint %q", fpWiFi)
	}

	// IPv6 default route switch on dual-stack host with identical IPv4 route.
	rV6A := netiface.DefaultRoute{
		Iface4:   "en0",
		Gateway4: netip.MustParseAddr("192.168.1.1"),
		Iface6:   "en0",
		Gateway6: netip.MustParseAddr("fe80::1").WithZone("en0"),
	}
	rV6B := netiface.DefaultRoute{
		Iface4:   "en0",
		Gateway4: netip.MustParseAddr("192.168.1.1"),
		Iface6:   "en1",
		Gateway6: netip.MustParseAddr("fe80::2"),
	}
	fpV6A := fingerprintWithRoute(dualNIC, rV6A)
	fpV6B := fingerprintWithRoute(dualNIC, rV6B)
	if fpV6A == fpV6B {
		t.Fatalf("IPv6 default route switch produced identical fingerprint %q", fpV6A)
	}
	// IPv6 gateway zone must be stripped so zone formatting cannot cause churn.
	rV6ANoZone := rV6A
	rV6ANoZone.Gateway6 = netip.MustParseAddr("fe80::1")
	if fpV6A != fingerprintWithRoute(dualNIC, rV6ANoZone) {
		t.Fatalf("IPv6 gateway zone was not stripped: %q vs %q", fpV6A, fingerprintWithRoute(dualNIC, rV6ANoZone))
	}

	// Offline empty addrs must always produce "" even if a stale route is passed.
	if got := fingerprintWithRoute(nil, rWiFi); got != "" {
		t.Fatalf("offline fingerprint with non-zero route = %q, want empty", got)
	}
}

// TestFingerprintFiltersNoisyIfaces verifies that churn on Apple/internal
// peer-to-peer and virtual interfaces (awdl*, llw*, anpi*, ap*, ipsec*,
// bridge*, lo*) does not change the fingerprint, while changes on real
// interfaces (en0, pdp_ip0, utun3) still do.
func TestFingerprintFiltersNoisyIfaces(t *testing.T) {
	t.Parallel()

	base := []netiface.Addr{
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("192.168.1.10"),
			Prefix: netip.MustParsePrefix("192.168.1.0/24"),
		},
	}
	route := netiface.DefaultRoute{
		Iface4:   "en0",
		Gateway4: netip.MustParseAddr("192.168.1.1"),
	}
	baseFP := fingerprintWithRoute(base, route)

	noisy := []netiface.Addr{
		{Iface: "awdl0", IP: netip.MustParseAddr("fd00:1::1"), Prefix: netip.MustParsePrefix("fd00:1::/64")},
		{Iface: "llw0", IP: netip.MustParseAddr("fd00:2::1"), Prefix: netip.MustParsePrefix("fd00:2::/64")},
		{Iface: "anpi0", IP: netip.MustParseAddr("169.254.10.1"), Prefix: netip.MustParsePrefix("169.254.0.0/16")},
		{Iface: "ap1", IP: netip.MustParseAddr("172.20.10.1"), Prefix: netip.MustParsePrefix("172.20.10.0/28")},
		{Iface: "ipsec0", IP: netip.MustParseAddr("100.64.9.1"), Prefix: netip.MustParsePrefix("100.64.0.0/10")},
		{Iface: "bridge0", IP: netip.MustParseAddr("192.168.64.1"), Prefix: netip.MustParsePrefix("192.168.64.0/24")},
		{Iface: "lo0", IP: netip.MustParseAddr("127.0.0.1"), Prefix: netip.MustParsePrefix("127.0.0.0/8")},
	}
	withNoisy := append(append([]netiface.Addr(nil), base...), noisy...)
	if got := fingerprintWithRoute(withNoisy, route); got != baseFP {
		t.Fatalf("noisy interfaces changed fingerprint: got %q, want %q", got, baseFP)
	}

	// Only noisy interfaces present -> treated as offline ("").
	if got := fingerprintWithRoute(noisy, route); got != "" {
		t.Fatalf("noisy-only fingerprint = %q, want empty", got)
	}

	// Real cellular / VPN interface additions must still change the fingerprint.
	for _, realAddr := range []netiface.Addr{
		{Iface: "pdp_ip0", IP: netip.MustParseAddr("100.64.1.2"), Prefix: netip.MustParsePrefix("100.64.0.0/10")},
		{Iface: "utun3", IP: netip.MustParseAddr("100.64.0.5"), Prefix: netip.MustParsePrefix("100.64.0.0/10")},
	} {
		withReal := append(append([]netiface.Addr(nil), base...), realAddr)
		if got := fingerprintWithRoute(withReal, route); got == baseFP {
			t.Fatalf("adding %s did not change fingerprint %q", realAddr.Iface, baseFP)
		}
	}

	// Default-route exemption: if the host's active default route points to a
	// filtered name (e.g. Linux host on bridge0, or IKEv2 VPN on ipsec0), it
	// must NOT be filtered out as offline.
	bridgeOnly := []netiface.Addr{
		{Iface: "bridge0", IP: netip.MustParseAddr("192.168.64.10"), Prefix: netip.MustParsePrefix("192.168.64.0/24")},
	}
	bridgeRoute := netiface.DefaultRoute{
		Iface4:   "bridge0",
		Gateway4: netip.MustParseAddr("192.168.64.1"),
	}
	bridgeFP := fingerprintWithRoute(bridgeOnly, bridgeRoute)
	if bridgeFP == "" {
		t.Fatal("default-route bridge0 was filtered out to empty fingerprint")
	}
	bridgeChanged := []netiface.Addr{
		{Iface: "bridge0", IP: netip.MustParseAddr("192.168.64.20"), Prefix: netip.MustParsePrefix("192.168.64.0/24")},
	}
	if got := fingerprintWithRoute(bridgeChanged, bridgeRoute); got == bridgeFP {
		t.Fatalf("IP change on default-route bridge0 kept identical fingerprint %q", bridgeFP)
	}

	ipsecOnly := []netiface.Addr{
		{Iface: "ipsec0", IP: netip.MustParseAddr("2001:db8:9::1"), Prefix: netip.MustParsePrefix("2001:db8:9::/64")},
	}
	ipsecRoute := netiface.DefaultRoute{
		Iface6:   "ipsec0",
		Gateway6: netip.MustParseAddr("fe80::1"),
	}
	if got := fingerprintWithRoute(ipsecOnly, ipsecRoute); got == "" {
		t.Fatal("default-route ipsec0 was filtered out to empty fingerprint")
	}
}

// TestWatcherTrailingEdgeDebounceCoalescesSpacedBurst verifies that a spaced
// burst of OS events (e.g. LINK -> IPv4 -> IPv6 -> ROUTE) with gaps shorter
// than debounce and total duration shorter than debounceMax coalesces into a
// SINGLE snapshot check and SINGLE ReasonIface event carrying the final state.
func TestWatcherTrailingEdgeDebounceCoalescesSpacedBurst(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clk := &stepClock{step: int64(10 * time.Millisecond)}
		var snap atomic.Value
		snap.Store("initial")
		var snapCalls atomic.Int32

		mon := newFakeOSMon()
		w := newWatcher(Config{Interval: time.Hour}, clk.now, func() string {
			snapCalls.Add(1)
			return snap.Load().(string)
		})
		w.osMonFn = func() (osMonitor, error) { return mon, nil }
		w.debounce = 30 * time.Millisecond
		w.debounceMax = 100 * time.Millisecond

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.Start(ctx)
		defer w.Stop()
		synctest.Wait()

		if got := snapCalls.Load(); got != 1 {
			t.Fatalf("baseline snapCalls = %d, want 1", got)
		}

		// Simulate LINK -> IPv4 -> IPv6 -> ROUTE arriving 15ms apart (< 30ms
		// debounce, total 45ms < 100ms maxWait).
		stages := []string{"link", "ipv4", "ipv6", "route-final"}
		for i, s := range stages {
			snap.Store(s)
			mon.ch <- struct{}{}
			synctest.Wait()
			if i+1 < len(stages) {
				time.Sleep(15 * time.Millisecond)
				synctest.Wait()
			}
		}

		// Still within the 30ms trailing quiet window: no check yet.
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		if got := snapCalls.Load(); got != 1 {
			t.Fatalf("snapCalls before trailing edge = %d, want 1", got)
		}

		// Advance past the 30ms trailing window (20 + 15 = 35ms > 30ms).
		time.Sleep(15 * time.Millisecond)
		synctest.Wait()

		select {
		case c := <-w.Changes():
			if c.Reason != ReasonIface {
				t.Fatalf("reason = %q, want %q", c.Reason, ReasonIface)
			}
			if c.Fingerprint != "route-final" {
				t.Fatalf("fingerprint = %q, want %q", c.Fingerprint, "route-final")
			}
		default:
			t.Fatal("expected ReasonIface change after trailing debounce window")
		}

		// Baseline (1) + 1 trailing-edge coalesced check = 2 calls.
		if got := snapCalls.Load(); got != 2 {
			t.Fatalf("snapCalls = %d, want 2 (1 baseline + 1 coalesced burst)", got)
		}

		// No second event fires at the old maxWait deadline.
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		select {
		case c := <-w.Changes():
			t.Fatalf("unexpected extra change: %+v", c)
		default:
		}
	})
}

// TestWatcherTrailingEdgeDebounceBoundedByMaxWait verifies that a continuous
// stream of OS events spaced closer than debounce cannot starve detection:
// debounceMax bounds latency from the first event in the burst.
func TestWatcherTrailingEdgeDebounceBoundedByMaxWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clk := &stepClock{step: int64(10 * time.Millisecond)}
		var snap atomic.Value
		snap.Store("before")
		var snapCalls atomic.Int32

		mon := newFakeOSMon()
		w := newWatcher(Config{Interval: time.Hour}, clk.now, func() string {
			snapCalls.Add(1)
			return snap.Load().(string)
		})
		w.osMonFn = func() (osMonitor, error) { return mon, nil }
		w.debounce = 30 * time.Millisecond
		w.debounceMax = 100 * time.Millisecond

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.Start(ctx)
		defer w.Stop()
		synctest.Wait()

		snap.Store("after")
		start := time.Now()
		// Emit OS events every 20ms (< 30ms debounce) so the trailing-edge
		// timer keeps resetting; maxWait (100ms) must fire at t=100ms.
		for i := 0; i < 4; i++ {
			mon.ch <- struct{}{}
			synctest.Wait()
			time.Sleep(20 * time.Millisecond)
			synctest.Wait()
		}
		// At t=80ms (< 100ms), maxWait has not fired yet.
		if got := snapCalls.Load(); got != 1 {
			t.Fatalf("snapCalls at t=80ms = %d, want 1", got)
		}

		// Emit another event at t=80ms and advance 20ms to t=100ms.
		mon.ch <- struct{}{}
		synctest.Wait()
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()

		elapsed := time.Since(start)
		select {
		case c := <-w.Changes():
			if c.Reason != ReasonIface || c.Fingerprint != "after" {
				t.Fatalf("got %+v, want ReasonIface/after", c)
			}
		default:
			t.Fatalf("expected change at maxWait (elapsed=%v)", elapsed)
		}
		if elapsed != 100*time.Millisecond {
			t.Fatalf("bounded max-wait detection elapsed = %v, want 100ms", elapsed)
		}
		if got := snapCalls.Load(); got != 2 {
			t.Fatalf("snapCalls = %d, want 2", got)
		}
	})
}

// TestWatcherDeliverLatestPreservesWake verifies that a slow subscriber (and
// Changes()) receives the latest fingerprint rather than a stale buffered
// event, and preserves ReasonWake when a subsequent ReasonIface arrives before
// the unread ReasonWake was consumed.
func TestWatcherDeliverLatestPreservesWake(t *testing.T) {
	t.Parallel()
	w := newWatcher(Config{Interval: time.Hour}, nil, func() string { return "" })
	subCh, unsub := w.Subscribe()
	defer unsub()

	// Case 1: consecutive ReasonIface events keep the latest fingerprint.
	w.emit(Change{Reason: ReasonIface, Fingerprint: "fp-1"})
	w.emit(Change{Reason: ReasonIface, Fingerprint: "fp-2"})
	w.emit(Change{Reason: ReasonIface, Fingerprint: "fp-3"})

	for name, ch := range map[string]<-chan Change{"Changes": w.Changes(), "Subscribe": subCh} {
		select {
		case got := <-ch:
			if got.Reason != ReasonIface || got.Fingerprint != "fp-3" {
				t.Fatalf("%s got %+v, want ReasonIface/fp-3", name, got)
			}
		default:
			t.Fatalf("%s had no buffered event", name)
		}
	}

	// Case 2: unread ReasonWake followed by ReasonIface preserves ReasonWake
	// while updating to the latest fingerprint.
	w.emit(Change{Reason: ReasonWake, Fingerprint: "fp-wake"})
	w.emit(Change{Reason: ReasonIface, Fingerprint: "fp-after-wake"})

	for name, ch := range map[string]<-chan Change{"Changes": w.Changes(), "Subscribe": subCh} {
		select {
		case got := <-ch:
			if got.Reason != ReasonWake || got.Fingerprint != "fp-after-wake" {
				t.Fatalf("%s got %+v, want ReasonWake/fp-after-wake", name, got)
			}
		default:
			t.Fatalf("%s had no buffered event", name)
		}
	}
}

// TestWatcherClosedOSEventsFallsBackToPolling verifies that if the OS monitor
// closes its event channel, loop disables osEvents (no busy-spin) and falls
// back to the poll ticker.
func TestWatcherClosedOSEventsFallsBackToPolling(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clk := &stepClock{step: int64(50 * time.Millisecond)}
		var snap atomic.Value
		snap.Store("before")
		var snapCalls atomic.Int32

		mon := newFakeOSMon()
		w := newWatcher(Config{Interval: 50 * time.Millisecond}, clk.now, func() string {
			snapCalls.Add(1)
			return snap.Load().(string)
		})
		w.osMonFn = func() (osMonitor, error) { return mon, nil }

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.Start(ctx)
		defer w.Stop()
		synctest.Wait()

		// Close osEvents channel; loop must nil it out instead of busy-spinning.
		close(mon.ch)
		synctest.Wait()

		// Advance 25ms (< 50ms poll interval): no extra snapCalls should occur.
		callsAfterClose := snapCalls.Load()
		time.Sleep(25 * time.Millisecond)
		synctest.Wait()
		if got := snapCalls.Load(); got != callsAfterClose {
			t.Fatalf("closed osEvents triggered extra polls: got %d, want %d", got, callsAfterClose)
		}

		// Polling fallback still detects interface changes on the next tick.
		snap.Store("after")
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()

		select {
		case c := <-w.Changes():
			if c.Reason != ReasonIface || c.Fingerprint != "after" {
				t.Fatalf("got %+v, want ReasonIface/after", c)
			}
		default:
			t.Fatal("expected polling fallback to emit ReasonIface after osEvents closed")
		}
	})
}

// TestFingerprintWithRouteOrderIndependent verifies that fingerprintWithRoute
// produces identical output regardless of the input address slice order.
func TestFingerprintWithRouteOrderIndependent(t *testing.T) {
	t.Parallel()
	route := netiface.DefaultRoute{
		Iface4:   "en0",
		Gateway4: netip.MustParseAddr("192.168.1.1"),
		Iface6:   "en0",
		Gateway6: netip.MustParseAddr("fe80::1"),
	}
	a := netiface.Addr{
		Iface:  "en0",
		IP:     netip.MustParseAddr("192.168.1.5"),
		Prefix: netip.MustParsePrefix("192.168.1.0/24"),
	}
	b := netiface.Addr{
		Iface:  "en0",
		IP:     netip.MustParseAddr("2001:db8:1::aaaa"),
		Prefix: netip.MustParsePrefix("2001:db8:1::/64"),
	}
	c := netiface.Addr{
		Iface:  "utun3",
		IP:     netip.MustParseAddr("100.64.0.5"),
		Prefix: netip.MustParsePrefix("100.64.0.0/10"),
	}

	fp1 := fingerprintWithRoute([]netiface.Addr{a, b, c}, route)
	fp2 := fingerprintWithRoute([]netiface.Addr{c, a, b}, route)
	fp3 := fingerprintWithRoute([]netiface.Addr{b, c, a}, route)

	if fp1 == "" {
		t.Fatal("expected non-empty fingerprint")
	}
	if fp1 != fp2 || fp1 != fp3 {
		t.Fatalf("fingerprintWithRoute depended on input order:\n  1: %q\n  2: %q\n  3: %q", fp1, fp2, fp3)
	}
}

func TestWatcherWarmsNAT64OnStartAndEmit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		clk := &stepClock{step: int64(50 * time.Millisecond)}
		var snap atomic.Value
		snap.Store("wifi")
		var warmCalls atomic.Int32

		w := newWatcher(Config{Interval: 50 * time.Millisecond}, clk.now, func() string {
			return snap.Load().(string)
		})
		w.warmNAT64Fn = func() { warmCalls.Add(1) }

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.Start(ctx)
		defer w.Stop()
		synctest.Wait()

		if got := warmCalls.Load(); got != 1 {
			t.Fatalf("warmNAT64 calls on Start = %d, want 1", got)
		}

		snap.Store("cellular")
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()

		if got := warmCalls.Load(); got != 2 {
			t.Fatalf("warmNAT64 calls after network change = %d, want 2", got)
		}
	})
}

func TestFingerprintWindowsVirtualSwitchChurnAndHyperVVMDefaultRoute(t *testing.T) {
	t.Parallel()

	base := []netiface.Addr{
		{Iface: "Wi-Fi", IP: netip.MustParseAddr("192.168.1.50"), Prefix: netip.MustParsePrefix("192.168.1.0/24")},
		{Iface: "Ethernet", IP: netip.MustParseAddr("10.10.0.50"), Prefix: netip.MustParsePrefix("10.10.0.0/24")},
	}
	route := netiface.DefaultRoute{
		Iface4:   "Wi-Fi",
		Gateway4: netip.MustParseAddr("192.168.1.1"),
	}
	baseFP := fingerprintWithRoute(base, route)

	// Virtual switch IP churn (WSL2 restart, Default Switch re-DHCP, VMware/VirtualBox
	// host-only adapters) must not alter the host fingerprint when Wi-Fi is default.
	withSwitchesA := append(append([]netiface.Addr(nil), base...),
		netiface.Addr{Iface: "vEthernet (WSL (Hyper-V firewall))", IP: netip.MustParseAddr("172.24.16.1"), Prefix: netip.MustParsePrefix("172.24.16.0/20")},
		netiface.Addr{Iface: "vEthernet (Default Switch)", IP: netip.MustParseAddr("172.28.144.1"), Prefix: netip.MustParsePrefix("172.28.144.0/20")},
		netiface.Addr{Iface: "VMware Network Adapter VMnet1", IP: netip.MustParseAddr("192.168.152.1"), Prefix: netip.MustParsePrefix("192.168.152.0/24")},
		netiface.Addr{Iface: "VirtualBox Host-Only Network", IP: netip.MustParseAddr("192.168.56.1"), Prefix: netip.MustParsePrefix("192.168.56.0/24")},
	)
	if got := fingerprintWithRoute(withSwitchesA, route); got != baseFP {
		t.Fatalf("Windows virtual switches changed fingerprint: got %q, want %q", got, baseFP)
	}

	withSwitchesB := append(append([]netiface.Addr(nil), base...),
		netiface.Addr{Iface: "vEthernet (WSL (Hyper-V firewall))", IP: netip.MustParseAddr("172.30.112.1"), Prefix: netip.MustParsePrefix("172.30.112.0/20")},
		netiface.Addr{Iface: "vEthernet (Default Switch)", IP: netip.MustParseAddr("172.31.64.1"), Prefix: netip.MustParsePrefix("172.31.64.0/20")},
	)
	if got := fingerprintWithRoute(withSwitchesB, route); got != baseFP {
		t.Fatalf("WSL/Default Switch IP change altered fingerprint: got %q, want %q", got, baseFP)
	}

	// VPN transitions (Tailscale / WireGuard) must remain visible to roam detection.
	for _, vpn := range []netiface.Addr{
		{Iface: "Tailscale", IP: netip.MustParseAddr("100.100.1.5"), Prefix: netip.MustParsePrefix("100.100.1.5/32")},
		{Iface: "WireGuard Tunnel", IP: netip.MustParseAddr("10.66.66.2"), Prefix: netip.MustParsePrefix("10.66.66.2/32")},
	} {
		withVPN := append(append([]netiface.Addr(nil), base...), vpn)
		if got := fingerprintWithRoute(withVPN, route); got == baseFP {
			t.Fatalf("adding VPN %q did not change fingerprint %q", vpn.Iface, baseFP)
		}
	}

	// Hyper-V VM whose default route itself is a Hyper-V external vSwitch must
	// NOT be filtered out as offline, and IP changes on it must still trigger roams.
	vmA := []netiface.Addr{
		{Iface: "vEthernet (External)", IP: netip.MustParseAddr("192.168.10.20"), Prefix: netip.MustParsePrefix("192.168.10.0/24")},
	}
	vmRoute := netiface.DefaultRoute{
		Iface4:   "vEthernet (External)",
		Gateway4: netip.MustParseAddr("192.168.10.1"),
	}
	vmFPA := fingerprintWithRoute(vmA, vmRoute)
	if vmFPA == "" {
		t.Fatal("default-route vEthernet (External) was filtered out to empty fingerprint")
	}
	vmB := []netiface.Addr{
		{Iface: "vEthernet (External)", IP: netip.MustParseAddr("192.168.10.21"), Prefix: netip.MustParsePrefix("192.168.10.0/24")},
	}
	if got := fingerprintWithRoute(vmB, vmRoute); got == vmFPA {
		t.Fatalf("IP change on default-route vEthernet (External) kept identical fingerprint %q", vmFPA)
	}
}

type blockingCloseOSMon struct {
	ch      chan struct{}
	started chan struct{}
	unblock chan struct{}
}

func (b *blockingCloseOSMon) Events() <-chan struct{} { return b.ch }
func (b *blockingCloseOSMon) Close() error {
	close(b.started)
	<-b.unblock
	return nil
}

// TestSubscribeDoesNotHoldLockDuringStop verifies that releasing the last
// subscriber releases sharedMu before calling sharedWatcher.Stop(), so a
// concurrent Subscribe does not block behind a slow teardown.
func TestSubscribeDoesNotHoldLockDuringStop(t *testing.T) {
	mon := &blockingCloseOSMon{
		ch:      make(chan struct{}),
		started: make(chan struct{}),
		unblock: make(chan struct{}),
	}
	var calls atomic.Int32
	swapSharedNew(t, func() *Watcher {
		w := newWatcher(Config{Interval: time.Hour}, nil, func() string { return "a" })
		if calls.Add(1) == 1 {
			w.osMonFn = func() (osMonitor, error) { return mon, nil }
		}
		return w
	})

	_, unsub1 := Subscribe(context.Background())

	// Wait until w.loop has opened the blocking OS monitor before releasing.
	// Poll briefly via a second subscribe? No, start unsub1 and wait for Close().
	releaseDone := make(chan struct{})
	go func() {
		defer close(releaseDone)
		unsub1()
	}()

	select {
	case <-mon.started:
	case <-time.After(2 * time.Second):
		// If w.loop exited before opening osMonFn (scheduler race), unblock and skip check.
		close(mon.unblock)
		<-releaseDone
		t.Fatal("timed out waiting for first shared watcher Close() to start")
	}

	// While w1.Stop() is blocked in mon.Close(), a new Subscribe must proceed
	// without blocking on sharedMu.
	sub2Done := make(chan func(), 1)
	go func() {
		_, unsub2 := Subscribe(context.Background())
		sub2Done <- unsub2
	}()

	var unsub2 func()
	select {
	case unsub2 = <-sub2Done:
	case <-time.After(2 * time.Second):
		close(mon.unblock)
		t.Fatal("Subscribe blocked on sharedMu while previous watcher Stop() was in progress")
	}

	close(mon.unblock)
	select {
	case <-releaseDone:
	case <-time.After(2 * time.Second):
		t.Fatal("first release did not finish after unblocking Close()")
	}
	unsub2()
}

// TestWatcherStartStopRace verifies that Watcher.Start and Watcher.Stop
// synchronize cleanly under all interleavings:
//   - Stop before Start prevents loop() and osMonFn from ever running.
//   - Concurrent Start/Stop never lets Stop return while loop() is still
//     running or before an opened OS monitor has been closed.
//   - Concurrent Stop calls all wait until loop() has exited.
func TestWatcherStartStopRace(t *testing.T) {
	t.Parallel()

	t.Run("stop_before_start", func(t *testing.T) {
		t.Parallel()
		var osMonCalls, snapCalls atomic.Int32
		w := newWatcher(Config{Interval: time.Millisecond}, nil, func() string {
			snapCalls.Add(1)
			return "a"
		})
		w.osMonFn = func() (osMonitor, error) {
			osMonCalls.Add(1)
			return newFakeOSMon(), nil
		}

		w.Stop()
		w.Start(context.Background())
		w.Stop()

		if osMonCalls.Load() != 0 || snapCalls.Load() != 0 {
			t.Fatalf("Start after Stop ran loop: osMonCalls=%d snapCalls=%d", osMonCalls.Load(), snapCalls.Load())
		}
	})

	t.Run("concurrent_start_stop", func(t *testing.T) {
		t.Parallel()
		const iters = 500
		for i := 0; i < iters; i++ {
			var opened, closed atomic.Bool
			var stopReturned atomic.Bool
			w := newWatcher(Config{Interval: time.Hour}, nil, func() string { return "a" })
			w.osMonFn = func() (osMonitor, error) {
				if stopReturned.Load() {
					t.Errorf("iter %d: osMonFn invoked after Stop() returned", i)
				}
				opened.Store(true)
				return &closeTrackOSMon{closed: &closed}, nil
			}

			gate := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-gate
				w.Start(context.Background())
			}()
			go func() {
				defer wg.Done()
				<-gate
				w.Stop()
				stopReturned.Store(true)
				if opened.Load() && !closed.Load() {
					t.Errorf("iter %d: Stop() returned before OS monitor Close() finished", i)
				}
				w.stateMu.Lock()
				wasStarted := w.started
				w.stateMu.Unlock()
				if wasStarted {
					select {
					case <-w.done:
					default:
						t.Errorf("iter %d: Stop() returned before w.done closed", i)
					}
				}
			}()
			close(gate)
			wg.Wait()
			if opened.Load() && !closed.Load() {
				t.Fatalf("iter %d: OS monitor leaked (opened without close)", i)
			}
		}
	})

	t.Run("concurrent_double_stop_waits_for_close", func(t *testing.T) {
		t.Parallel()
		mon := &blockingCloseOSMon{
			ch:      make(chan struct{}),
			started: make(chan struct{}),
			unblock: make(chan struct{}),
		}
		w := newWatcher(Config{Interval: time.Hour}, nil, func() string { return "a" })
		w.osMonFn = func() (osMonitor, error) { return mon, nil }
		w.Start(context.Background())

		stop1Done := make(chan struct{})
		stop2Done := make(chan struct{})
		go func() {
			w.Stop()
			close(stop1Done)
		}()
		select {
		case <-mon.started:
		case <-time.After(2 * time.Second):
			close(mon.unblock)
			t.Fatal("timed out waiting for mon.Close() to start")
		}
		go func() {
			w.Stop()
			close(stop2Done)
		}()

		select {
		case <-stop2Done:
			close(mon.unblock)
			t.Fatal("second Stop() returned before loop finished Close()")
		case <-time.After(20 * time.Millisecond):
		}

		close(mon.unblock)
		for name, ch := range map[string]chan struct{}{"stop1": stop1Done, "stop2": stop2Done} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s did not return after unblocking Close()", name)
			}
		}
	})
}

type closeTrackOSMon struct {
	closed *atomic.Bool
}

func (c *closeTrackOSMon) Events() <-chan struct{} { return nil }
func (c *closeTrackOSMon) Close() error {
	c.closed.Store(true)
	return nil
}
