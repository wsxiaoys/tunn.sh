package muxer

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/muxer/muxertest"
)

// TestCloseStopsActiveHubs verifies that Close() shuts down both active hc and
// rex hubs, clears the hub registries, and terminates their background event
// loop goroutines cleanly.
func TestCloseStopsActiveHubs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Start an active hc hub.
	hcSrv := startFakeHCServer(t, muxertest.HCTerminal{Address: "t1", State: "live"})
	hcHub := hcHubFor(hcSrv.SockPath)
	hcConn, err := hcHub.ensureConnected(ctx)
	if err != nil {
		t.Fatalf("hc ensureConnected: %v", err)
	}
	hcDone := hcConn.done

	// Start an active rex hub.
	rexSrv := newFakeRexServer(t)
	rexSrv.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:close-test",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "sh"}},
	})
	rexHub := rexHubFor(rexSrv.SockPath)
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

	if hcCount := hcHubs.len(); hcCount != 0 {
		t.Errorf("hcHubs still has %d entries after Close()", hcCount)
	}

	if rexCount := rexHubs.len(); rexCount != 0 {
		t.Errorf("rexHubs still has %d entries after Close()", rexCount)
	}
}

// TestHubEventLoopStopsDrainingOnConnDone verifies that closing connDone while
// a sync drain is in progress stops draining immediately instead of processing
// all 512 buffered events against a dead connection.
func TestHubEventLoopStopsDrainingOnConnDone(t *testing.T) {
	t.Parallel()
	loop := newHubEventLoop[int]()
	connDone := make(chan struct{})

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var processed atomic.Int32

	// Pre-fill the queue to capacity before starting the loop.
	for i := range hubEventQueueSize {
		loop.enqueue(i)
	}

	// Queue a sync request so the loop enters drainQueued or processes events.
	syncDone := make(chan struct{})
	go func() {
		loop.syncEvents(context.Background())
		close(syncDone)
	}()

	go loop.run(
		connDone,
		nil,
		nil,
		func(_ int) {
			if processed.Add(1) == 1 {
				close(firstStarted)
				<-releaseFirst
			}
		},
		func() {},
		nil,
	)

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first event was not dispatched")
	}

	// Close the connection before releasing the in-flight handler.
	close(connDone)
	close(releaseFirst)

	select {
	case <-loop.done:
	case <-time.After(2 * time.Second):
		t.Fatal("hubEventLoop did not exit promptly after connDone closed")
	}
	select {
	case <-syncDone:
	case <-time.After(2 * time.Second):
		t.Fatal("syncEvents waiter did not unblock after connDone closed")
	}
	if got := processed.Load(); got != 1 {
		t.Fatalf("processed %d events after connDone closed; want 1", got)
	}
}

// TestRexHubCloseCancelsConnContextAndExitsPromptly verifies that closing a
// rexHub cancels the control connection's lifecycle context immediately and
// exits promptly even when refresh-triggering events are queued.
func TestRexHubCloseCancelsConnContextAndExitsPromptly(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rexSrv := newFakeRexServer(t)
	rexSrv.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:shutdown-test",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "sh"}},
	})
	hub := rexHubFor(rexSrv.SockPath)
	t.Cleanup(func() { closeRexHub(rexSrv.SockPath) })

	hc, err := hub.ensureConnected(ctx)
	if err != nil {
		t.Fatalf("rex ensureConnected: %v", err)
	}
	connCtx := hc.ctrl.context()
	if connCtx.Err() != nil {
		t.Fatalf("control context already cancelled before close: %v", connCtx.Err())
	}

	// Queue several refresh-triggering events right before closing.
	for range 16 {
		hc.enqueueEvent(rexControlEvent{Payload: json.RawMessage(`{"type":"event_dropped"}`)})
	}

	closeDone := make(chan struct{})
	go func() {
		closeRexHub(rexSrv.SockPath)
		close(closeDone)
	}()

	select {
	case <-connCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("rexControl context was not cancelled on Close()")
	}
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("closeRexHub did not finish promptly")
	}
	select {
	case <-hc.done:
	case <-time.After(2 * time.Second):
		t.Fatal("rexHubConn loop did not exit")
	}
}
