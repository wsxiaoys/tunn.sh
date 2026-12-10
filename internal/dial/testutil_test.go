package dial

import (
	"sync"
	"testing"
	"time"
)

// eventually polls cond until it returns true or timeout elapses, using a
// ticker rather than time.Sleep.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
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

// fakeTimer is a single timer or AfterFunc callback registered on fakeClock.
type fakeTimer struct {
	deadline time.Time
	dur      time.Duration
	ch       chan time.Time
	fn       func()
	stopped  bool
}

// fakeClock is a goroutine-safe controllable clock for deterministic tests
// (e.g. RelayPool idle-reaper, upgradeLoop, migrate, and channelPipe tests)
// without wall-clock sleeps.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeTimer
	armed   chan struct{}
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{
		now:   start,
		armed: make(chan struct{}, 1),
	}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) notifyArmed() {
	select {
	case c.armed <- struct{}{}:
	default:
	}
}

func (c *fakeClock) removeLocked(target *fakeTimer) {
	for i, ft := range c.waiters {
		if ft == target {
			c.waiters[i] = c.waiters[len(c.waiters)-1]
			c.waiters[len(c.waiters)-1] = nil
			c.waiters = c.waiters[:len(c.waiters)-1]
			return
		}
	}
}

func (c *fakeClock) NewTimer(d time.Duration) (<-chan time.Time, func() bool) {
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

func (c *fakeClock) AfterFunc(d time.Duration, f func()) func() bool {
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

func (c *fakeClock) Advance(d time.Duration) {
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
func (c *fakeClock) WaitForDuration(t *testing.T, d time.Duration) {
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
	timer := time.NewTimer(2 * time.Second)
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
			t.Fatalf("timed out waiting for fakeClock timer of %s", d)
		}
	}
}

// newTestPool returns an isolated RelayPool and closes it on test cleanup so
// parallel tests never share defaultRelayPool or leak reaper goroutines.
func newTestPool(t *testing.T) *RelayPool {
	t.Helper()
	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}
