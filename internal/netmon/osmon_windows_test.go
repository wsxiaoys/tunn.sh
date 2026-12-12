//go:build windows

package netmon

import (
	"testing"
)

func TestWinChangeCallbackDispatch(t *testing.T) {
	t.Parallel()

	m := &winOSMonitor{
		events: make(chan struct{}, 1),
	}
	winMonMu.Lock()
	winMonNextID++
	if winMonNextID == 0 {
		winMonNextID = 1
	}
	m.id = winMonNextID
	winMonitors[m.id] = m
	winMonMu.Unlock()
	t.Cleanup(func() {
		winMonMu.Lock()
		delete(winMonitors, m.id)
		winMonMu.Unlock()
	})

	// Unknown ID is a safe no-op.
	if got := winChangeCallback(0, 0, 0); got != 0 {
		t.Fatalf("winChangeCallback(0) = %d, want 0", got)
	}

	// Repeated callbacks coalesce into the buffered-1 channel without blocking.
	for i := 0; i < 4; i++ {
		if got := winChangeCallback(m.id, 0, 0); got != 0 {
			t.Fatalf("winChangeCallback(%d) = %d, want 0", m.id, got)
		}
	}
	select {
	case <-m.Events():
	default:
		t.Fatal("expected an event on m.Events()")
	}
	select {
	case <-m.Events():
		t.Fatal("expected events to coalesce to a single notification")
	default:
	}

	// Close with zero handles still removes m.id from the dispatch map.
	if err := m.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	winMonMu.RLock()
	_, stillPresent := winMonitors[m.id]
	winMonMu.RUnlock()
	if stillPresent {
		t.Fatal("monitor ID remained in dispatch map after Close()")
	}
}
