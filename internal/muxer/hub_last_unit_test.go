package muxer

import (
	"context"
	"testing"
	"time"

	"tunn.sh/internal/muxer/muxertest"
)

func TestHCHubDefaultAttachIDPreservesLastUnit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := startFakeHCServer(t,
		muxertest.HCTerminal{Address: "t1", State: "live"},
		muxertest.HCTerminal{Address: "t2", State: "live"},
	)
	hub := hcHubFor(srv.SockPath)
	t.Cleanup(func() { closeHCHub(srv.SockPath) })

	// Initially falls back to first live terminal.
	got, err := hub.DefaultAttachID(ctx)
	if err != nil || got != "t1" {
		t.Fatalf("initial DefaultAttachID = (%q, %v), want (t1, nil)", got, err)
	}

	// Selecting t2 updates lastUnit.
	hub.NoteActive("t2")
	got, err = hub.DefaultAttachID(ctx)
	if err != nil || got != "t2" {
		t.Fatalf("after NoteActive(t2), DefaultAttachID = (%q, %v), want (t2, nil)", got, err)
	}

	// NewTab creates t3 and updates lastUnit to t3.
	created, err := hub.NewTab(ctx, Query{Unit: "t2"}, NewTabOpts{})
	if err != nil || created == "" || created == "t1" || created == "t2" {
		t.Fatalf("NewTab = (%q, %v), want new terminal id", created, err)
	}
	got, err = hub.DefaultAttachID(ctx)
	if err != nil || got != created {
		t.Fatalf("after NewTab, DefaultAttachID = (%q, %v), want (%q, nil)", got, err, created)
	}

	// Closing non-active tab t1 preserves lastUnit == created.
	next, err := hub.CloseTab(ctx, Query{Unit: created}, "t1")
	if err != nil || next != created {
		t.Fatalf("CloseTab(non-active t1) = (%q, %v), want (%q, nil)", next, err, created)
	}
	got, err = hub.DefaultAttachID(ctx)
	if err != nil || got != created {
		t.Fatalf("after CloseTab(non-active), DefaultAttachID = (%q, %v), want (%q, nil)", got, err, created)
	}

	// Closing active tab created moves lastUnit to surviving neighbour t2.
	next, err = hub.CloseTab(ctx, Query{Unit: created}, created)
	if err != nil || next != "t2" {
		t.Fatalf("CloseTab(active %s) = (%q, %v), want (t2, nil)", created, next, err)
	}
	got, err = hub.DefaultAttachID(ctx)
	if err != nil || got != "t2" {
		t.Fatalf("after CloseTab(active), DefaultAttachID = (%q, %v), want (t2, nil)", got, err)
	}

	// If lastUnit points to a closed/unknown terminal, DefaultAttachID falls back to first live.
	hub.NoteActive("t999")
	got, err = hub.DefaultAttachID(ctx)
	if err != nil || got != "t2" {
		t.Fatalf("fallback DefaultAttachID = (%q, %v), want (t2, nil)", got, err)
	}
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

	// Initially no lastUnit remembered.
	if got := hub.DefaultAttachID(ctx, ""); got != "" {
		t.Fatalf("initial DefaultAttachID = %q, want empty", got)
	}

	// Selecting b2 updates lastUnit.
	hub.NoteActive("block:b2")
	if got := hub.DefaultAttachID(ctx, ""); got != "block:b2" {
		t.Fatalf("after NoteActive(b2), DefaultAttachID = %q, want block:b2", got)
	}

	// NewTab creates b3 and updates lastUnit to b3.
	created, err := hub.NewTab(ctx, Query{Unit: "block:b2"}, NewTabOpts{})
	if err != nil || created == "" || created == "block:b1" || created == "block:b2" {
		t.Fatalf("NewTab = (%q, %v), want new block id", created, err)
	}
	if got := hub.DefaultAttachID(ctx, ""); got != created {
		t.Fatalf("after NewTab, DefaultAttachID = %q, want %q", got, created)
	}

	// Closing non-active block b1 preserves lastUnit == created.
	next, err := hub.CloseTab(ctx, Query{Unit: created}, "block:b1")
	if err != nil || next != created {
		t.Fatalf("CloseTab(non-active b1) = (%q, %v), want (%q, nil)", next, err, created)
	}
	if got := hub.DefaultAttachID(ctx, ""); got != created {
		t.Fatalf("after CloseTab(non-active), DefaultAttachID = %q, want %q", got, created)
	}

	// Closing active block created moves lastUnit to surviving neighbour b2.
	next, err = hub.CloseTab(ctx, Query{Unit: created}, created)
	if err != nil || next != "block:b2" {
		t.Fatalf("CloseTab(active %s) = (%q, %v), want (block:b2, nil)", created, next, err)
	}
	if got := hub.DefaultAttachID(ctx, ""); got != "block:b2" {
		t.Fatalf("after CloseTab(active), DefaultAttachID = %q, want block:b2", got)
	}

	// If lastUnit points to a closed/unknown block, DefaultAttachID returns "" so openRexTarget falls back.
	hub.NoteActive("block:missing")
	if got := hub.DefaultAttachID(ctx, ""); got != "" {
		t.Fatalf("fallback DefaultAttachID = %q, want empty", got)
	}
}
