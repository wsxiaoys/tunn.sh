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

// fakeClock is a goroutine-safe controllable clock for deterministic tests
// (e.g. RelayPool idle-reaper tests) without wall-clock sleeps.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// newTestPool returns an isolated RelayPool and closes it on test cleanup so
// parallel tests never share defaultRelayPool or leak reaper goroutines.
func newTestPool(t *testing.T) *RelayPool {
	t.Helper()
	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}
