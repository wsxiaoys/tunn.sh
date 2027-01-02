package muxer

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
)

func waitClosed(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestCloseStopsActiveHubs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hcSrv := startFakeHCServer(t, muxertest.HCTerminal{Address: "t1", State: "live"})
	hcConn, err := hcHubFor(hcSrv.SockPath).ensureConnected(ctx)
	if err != nil {
		t.Fatalf("hc ensureConnected: %v", err)
	}

	rexSrv := newFakeRexServer(t)
	rexSrv.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:close-test",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "sh"}},
	})
	rexConn, err := rexHubFor(rexSrv.SockPath).ensureConnected(ctx)
	if err != nil {
		t.Fatalf("rex ensureConnected: %v", err)
	}

	Close()

	waitClosed(t, hcConn.done, "hc hub event loop goroutine to exit after Close()")
	waitClosed(t, rexConn.done, "rex hub event loop goroutine to exit after Close()")

	if hcCount := hcHubs.len(); hcCount != 0 {
		t.Errorf("hcHubs still has %d entries after Close()", hcCount)
	}
	if rexCount := rexHubs.len(); rexCount != 0 {
		t.Errorf("rexHubs still has %d entries after Close()", rexCount)
	}
}

func TestHubEventLoopStopsDrainingOnConnDone(t *testing.T) {
	t.Parallel()
	loop := newHubEventLoop[int]()
	connDone := make(chan struct{})
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var processed atomic.Int32

	for i := range hubEventQueueSize {
		loop.enqueue(i)
	}

	syncDone := make(chan struct{})
	go func() {
		loop.syncEvents(context.Background())
		close(syncDone)
	}()

	go loop.run(connDone, nil, nil, func(_ int) {
		if processed.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
		}
	}, func() {}, nil)

	waitClosed(t, firstStarted, "first event dispatch")
	close(connDone)
	close(releaseFirst)

	waitClosed(t, loop.done, "hubEventLoop exit after connDone")
	waitClosed(t, syncDone, "syncEvents unblock after connDone")
	if got := processed.Load(); got != 1 {
		t.Fatalf("processed %d events after connDone closed; want 1", got)
	}
}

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

	for range 16 {
		hc.enqueueEvent(rexControlEvent{Payload: json.RawMessage(`{"type":"event_dropped"}`)})
	}

	closeDone := make(chan struct{})
	go func() {
		closeRexHub(rexSrv.SockPath)
		close(closeDone)
	}()

	waitClosed(t, connCtx.Done(), "rexControl context cancel on Close()")
	waitClosed(t, closeDone, "closeRexHub completion")
	waitClosed(t, hc.done, "rexHubConn loop exit")
}

func assertHubLastUnitLifecycle(
	t *testing.T,
	ctx context.Context,
	u1, u2, missing, wantInit, wantMissing string,
	defaultID func() string,
	noteActive func(string),
	newTab func(Query) (string, error),
	closeTab func(Query, string) (string, error),
) {
	t.Helper()
	assertDef := func(step, want string) {
		t.Helper()
		if got := defaultID(); got != want {
			t.Fatalf("%s: DefaultAttachID = %q, want %q", step, got, want)
		}
	}

	assertDef("initial", wantInit)
	noteActive(u2)
	assertDef("after NoteActive", u2)

	created, err := newTab(Query{Unit: u2})
	if err != nil || created == "" || created == u1 || created == u2 {
		t.Fatalf("NewTab = (%q, %v), want new unit id", created, err)
	}
	assertDef("after NewTab", created)

	if next, err := closeTab(Query{Unit: created}, u1); err != nil || next != created {
		t.Fatalf("CloseTab(non-active %s) = (%q, %v), want (%q, nil)", u1, next, err, created)
	}
	assertDef("after CloseTab(non-active)", created)

	if next, err := closeTab(Query{Unit: created}, created); err != nil || next != u2 {
		t.Fatalf("CloseTab(active %s) = (%q, %v), want (%q, nil)", created, next, err, u2)
	}
	assertDef("after CloseTab(active)", u2)

	noteActive(missing)
	assertDef("fallback for missing", wantMissing)
}

func TestHCHubDefaultAttachIDPreservesLastUnit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := startFakeHCServer(t,
		muxertest.HCTerminal{Address: "t1", State: "live", Labels: map[string]string{"herdr.space": "sp1"}},
		muxertest.HCTerminal{Address: "t2", State: "live", Labels: map[string]string{"herdr.space": "sp1"}},
	)
	hub := hcHubFor(srv.SockPath)
	t.Cleanup(func() { closeHCHub(srv.SockPath) })

	assertHubLastUnitLifecycle(t, ctx, "t1", "t2", "t999", "t1", "t2",
		func() string {
			got, err := hub.DefaultAttachID(ctx)
			if err != nil {
				t.Fatalf("DefaultAttachID: %v", err)
			}
			return got
		},
		hub.NoteActive,
		func(q Query) (string, error) { return hub.NewTab(ctx, q, NewTabOpts{}) },
		func(q Query, id string) (string, error) { return hub.CloseTab(ctx, q, id) },
	)
}

func TestRexHubDefaultAttachIDPreservesLastUnit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := newFakeRexServer(t)
	srv.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:s1",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:b1", Label: "sh1"},
			{BlockID: "block:b2", Label: "sh2"},
		},
	})
	hub := rexHubFor(srv.SockPath)
	t.Cleanup(func() { closeRexHub(srv.SockPath) })

	assertHubLastUnitLifecycle(t, ctx, "block:b1", "block:b2", "block:missing", "", "",
		func() string { return hub.DefaultAttachID(ctx, "") },
		hub.NoteActive,
		func(q Query) (string, error) { return hub.NewTab(ctx, q, NewTabOpts{}) },
		func(q Query, id string) (string, error) { return hub.CloseTab(ctx, q, id) },
	)
}
