package netwin

import (
	"testing"
	"time"
)

// The flow-control windows are tunables, not design decisions: pin the exact
// values so an accidental edit is caught here rather than on a WAN link.
func TestWindowValues(t *testing.T) {
	t.Parallel()
	if SessionStreamWindow != 4<<20 {
		t.Errorf("SessionStreamWindow = %d, want %d", SessionStreamWindow, 4<<20)
	}
	if SessionKeepAlive != 20*time.Second {
		t.Errorf("SessionKeepAlive = %s, want 20s", SessionKeepAlive)
	}
}
