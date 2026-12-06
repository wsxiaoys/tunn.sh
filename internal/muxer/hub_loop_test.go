package muxer

import (
	"context"
	"testing"
	"time"
)

// TestCloseStopsActiveHubs verifies that Close() shuts down both active hc and
// rex hubs, clears the hub registries, and terminates their background event
// loop goroutines cleanly.
func TestCloseStopsActiveHubs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Start an active hc hub.
	hcSrv := startFakeHCServer(t, hcTerminal{Address: "t1", State: "live"})
	hcHub := hcHubFor(hcSrv.sockPath)
	hcConn, err := hcHub.ensureConnected(ctx)
	if err != nil {
		t.Fatalf("hc ensureConnected: %v", err)
	}
	hcDone := hcConn.done

	// Start an active rex hub.
	rexSrv := newFakeRexServer(t)
	rexSrv.addSession(&fakeRexSession{
		SessionID: "session:close-test",
		Blocks:    []*fakeRexBlock{{BlockID: "block:1", Label: "sh"}},
	})
	rexHub := rexHubFor(rexSrv.sockPath)
	rexConn, err := rexHub.ensureConnected(ctx)
	if err != nil {
		t.Fatalf("rex ensureConnected: %v", err)
	}
	rexDone := rexConn.done

	// Close must terminate both hubs and clear both global maps.
	Close()

	select {
	case <-hcDone:
	case <-time.After(2 * time.Second):
		t.Fatal("hc hub event loop goroutine did not exit after Close()")
	}
	select {
	case <-rexDone:
	case <-time.After(2 * time.Second):
		t.Fatal("rex hub event loop goroutine did not exit after Close()")
	}

	hcHubsMu.Lock()
	hcCount := len(hcHubs)
	hcHubsMu.Unlock()
	if hcCount != 0 {
		t.Errorf("hcHubs still has %d entries after Close()", hcCount)
	}

	rexHubsMu.Lock()
	rexCount := len(rexHubs)
	rexHubsMu.Unlock()
	if rexCount != 0 {
		t.Errorf("rexHubs still has %d entries after Close()", rexCount)
	}
}
