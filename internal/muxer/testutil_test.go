package muxer

import (
	"testing"
	"time"
)

// eventually polls cond until it returns true or timeout elapses, failing the
// test with desc if the condition is not met in time.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.C:
			if cond() {
				return
			}
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		case <-ticker.C:
			if cond() {
				return
			}
		}
	}
}
