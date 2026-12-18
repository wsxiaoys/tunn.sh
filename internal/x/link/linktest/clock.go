package linktest

import (
	"sync"
	"testing"
	"time"
)

// Eventually polls cond until it returns true or timeout elapses, using a
// ticker rather than time.Sleep.
func Eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
	}
}

// FakeClockWaitTimeout bounds how long FakeClock.WaitForDuration and
// WaitForDurationRange wait in wall time for a fake timer to be armed.
// It must stay comfortably above real-time work that tests transitively wait on,
// notably upgrade probe I/O bounded by UpgradeWindow (default 1.5s; tests set
// up to 2s), so the boundary is upgradeWindow() < FakeClockWaitTimeout.
const FakeClockWaitTimeout = 10 * time.Second

// fakeTimer is a single timer or AfterFunc callback registered on FakeClock.
type fakeTimer struct {
	deadline time.Time
	dur      time.Duration
	ch       chan time.Time
	fn       func()
	stopped  bool
}

// FakeClock is a goroutine-safe controllable clock for deterministic tests
// (e.g. RelayPool idle-reaper, upgradeLoop, migrate, and channelPipe tests)
// without wall-clock sleeps.
type FakeClock struct {
	// WaitTimeout overrides FakeClockWaitTimeout when > 0.
	WaitTimeout time.Duration

	mu      sync.Mutex
	now     time.Time
	waiters []*fakeTimer
	armed   chan struct{}
}

// NewFakeClock creates a FakeClock initialized to start.
func NewFakeClock(start time.Time) *FakeClock {
	return &FakeClock{
		now:   start,
		armed: make(chan struct{}, 1),
	}
}

func (c *FakeClock) waitTimeout() time.Duration {
	if c.WaitTimeout > 0 {
		return c.WaitTimeout
	}
	return FakeClockWaitTimeout
}

// Now returns the clock's current simulated time.
func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *FakeClock) notifyArmed() {
	select {
	case c.armed <- struct{}{}:
	default:
	}
}

func (c *FakeClock) removeLocked(target *fakeTimer) {
	for i, ft := range c.waiters {
		if ft == target {
			c.waiters[i] = c.waiters[len(c.waiters)-1]
			c.waiters[len(c.waiters)-1] = nil
			c.waiters = c.waiters[:len(c.waiters)-1]
			return
		}
	}
}

// NewTimer registers a channel-backed timer for duration d and returns its
// channel and stop function.
func (c *FakeClock) NewTimer(d time.Duration) (<-chan time.Time, func() bool) {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	if d <= 0 {
		ch <- c.now
		c.mu.Unlock()
		return ch, func() bool { return false }
	}
	ft := &fakeTimer{
		deadline: c.now.Add(d),
		dur:      d,
		ch:       ch,
	}
	c.waiters = append(c.waiters, ft)
	c.mu.Unlock()
	c.notifyArmed()
	return ch, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ft.stopped {
			return false
		}
		ft.stopped = true
		c.removeLocked(ft)
		return true
	}
}

// AfterFunc registers a callback f to run when the clock advances by d and
// returns its stop function.
func (c *FakeClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	if d <= 0 {
		c.mu.Unlock()
		go f()
		return func() bool { return false }
	}
	ft := &fakeTimer{
		deadline: c.now.Add(d),
		dur:      d,
		fn:       f,
	}
	c.waiters = append(c.waiters, ft)
	c.mu.Unlock()
	c.notifyArmed()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ft.stopped {
			return false
		}
		ft.stopped = true
		c.removeLocked(ft)
		return true
	}
}

// Advance moves the clock forward by d and fires all due timers and callbacks.
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var due []*fakeTimer
	kept := c.waiters[:0]
	for _, ft := range c.waiters {
		if ft.stopped {
			continue
		}
		if !ft.deadline.After(now) {
			ft.stopped = true
			due = append(due, ft)
		} else {
			kept = append(kept, ft)
		}
	}
	c.waiters = kept
	c.mu.Unlock()

	for _, ft := range due {
		if ft.ch != nil {
			ft.ch <- now
		}
		if ft.fn != nil {
			ft.fn()
		}
	}
}

// WaitForDuration blocks until an active timer with duration d is registered on
// the clock, failing t if the bounded timeout elapses.
func (c *FakeClock) WaitForDuration(t *testing.T, d time.Duration) {
	t.Helper()
	has := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, ft := range c.waiters {
			if !ft.stopped && ft.dur == d {
				return true
			}
		}
		return false
	}
	if has() {
		return
	}
	timer := time.NewTimer(c.waitTimeout())
	defer timer.Stop()
	for {
		select {
		case <-c.armed:
			if has() {
				return
			}
		case <-timer.C:
			if has() {
				return
			}
			t.Fatalf("timed out waiting for FakeClock timer of %s", d)
		}
	}
}

// WaitForDurationRange blocks until an active timer with duration in
// [minD, maxD] is registered on the clock, failing t if the bounded timeout
// elapses.
func (c *FakeClock) WaitForDurationRange(t *testing.T, minD, maxD time.Duration) {
	t.Helper()
	has := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, ft := range c.waiters {
			if !ft.stopped && ft.dur >= minD && ft.dur <= maxD {
				return true
			}
		}
		return false
	}
	if has() {
		return
	}
	timer := time.NewTimer(c.waitTimeout())
	defer timer.Stop()
	for {
		select {
		case <-c.armed:
			if has() {
				return
			}
		case <-timer.C:
			if has() {
				return
			}
			t.Fatalf("timed out waiting for FakeClock timer in [%s, %s]", minD, maxD)
		}
	}
}
