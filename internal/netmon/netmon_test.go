package netmon

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/netiface"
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
	clk := &stepClock{step: int64(10 * time.Millisecond)}
	var snap atomic.Value
	snap.Store("a")
	w := newWatcher(Config{Interval: 10 * time.Millisecond}, clk.now,
		func() string { return snap.Load().(string) })

	ctx, cancel := context.WithCancel(context.Background())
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

	// The new fingerprint is now the baseline: silence resumes.
	expectNone(t, w, 80*time.Millisecond)
}

// A one-shot wall-clock jump that the monotonic clock does not follow (a host
// resume) emits ReasonWake, with no interface change involved.
func TestWatcherWakeJump(t *testing.T) {
	clk := &stepClock{step: int64(10 * time.Millisecond)}
	w := newWatcher(Config{Interval: 10 * time.Millisecond}, clk.now,
		func() string { return "same" })

	ctx, cancel := context.WithCancel(context.Background())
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

	// The jump is consumed: the next polls are quiet again.
	expectNone(t, w, 80*time.Millisecond)
}

// A wake outranks an interface change reported on the same poll (both funnel to
// the same recovery action, and the wake is the more urgent signal).
func TestWatcherWakeBeatsIface(t *testing.T) {
	clk := &stepClock{step: int64(10 * time.Millisecond)}
	var snap atomic.Value
	snap.Store("a")
	w := newWatcher(Config{Interval: 10 * time.Millisecond}, clk.now,
		func() string { return snap.Load().(string) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.Start(ctx)
	defer w.Stop()

	expectNone(t, w, 60*time.Millisecond)
	snap.Store("b")
	clk.jump.Store(int64(60 * time.Second))

	if c := expectChange(t, w, 2*time.Second); c.Reason != ReasonWake {
		t.Fatalf("reason = %q, want %q", c.Reason, ReasonWake)
	}
}

// Cancelling the context shuts the loop down cleanly; Stop then returns without
// leaking a goroutine (the test suite runs under -race).
func TestWatcherShutdownOnCancel(t *testing.T) {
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
	clk := &stepClock{step: int64(10 * time.Millisecond)}
	var n atomic.Int64
	w := newWatcher(Config{Interval: 2 * time.Millisecond}, clk.now,
		func() string { return string(rune('a' + n.Add(1)%26)) })

	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)
	time.Sleep(30 * time.Millisecond)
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
}
