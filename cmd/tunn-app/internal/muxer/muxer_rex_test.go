package muxer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
)

// readRexFixture reads a verbatim capture from testdata/rex/.
func readRexFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "rex", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func broadcastRexBlockEvent(fs *muxertest.FakeRexServer, sessionID, blockID, name string, payload map[string]any) {
	fs.BroadcastEvent(map[string]any{
		"type": "session_event",
		"payload": map[string]any{
			"session_id": sessionID,
			"event": map[string]any{
				"type": "block_event",
				"payload": map[string]any{
					"block_id":     blockID,
					"creator_name": rexTerminalCreator,
					"name":         name,
					"payload":      payload,
				},
			},
		},
	})
}

func findRexCall(fs *muxertest.FakeRexServer, method string) *muxertest.FakeRexCall {
	for _, c := range fs.RecordedCalls() {
		if c.Method == method {
			cp := c
			return &cp
		}
	}
	return nil
}

func rexBlockOptions(payload map[string]any) map[string]any {
	layout, _ := payload["layout"].(map[string]any)
	blk, _ := layout["block"].(map[string]any)
	opts, _ := blk["options"].(map[string]any)
	return opts
}

// loadRexSnapshotFixture populates fs from testdata/rex/rex_do_snapshot.json.
func loadRexSnapshotFixture(t *testing.T, fs *muxertest.FakeRexServer) {
	t.Helper()
	raw := readRexFixture(t, "rex_do_snapshot.json")
	var parsed struct {
		Sessions []struct {
			SessionID string `json:"session_id"`
			Blocks    []struct {
				BlockID string          `json:"block_id"`
				Label   string          `json:"label"`
				Records json.RawMessage `json:"records"`
			} `json:"blocks"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parse rex_do_snapshot.json: %v", err)
	}
	for _, s := range parsed.Sessions {
		sess := &muxertest.FakeRexSession{SessionID: s.SessionID, Label: "fixture"}
		for _, b := range s.Blocks {
			var recs []map[string]any
			_ = json.Unmarshal(b.Records, &recs)
			sess.Blocks = append(sess.Blocks, &muxertest.FakeRexBlock{
				BlockID:     b.BlockID,
				Label:       b.Label,
				CreatorName: rexTerminalCreator,
				Records:     recs,
			})
		}
		fs.AddSession(sess)
	}
}

// TestRexProviderRegistry pins rex's registration as a speak-a-core provider,
// its AttachCmd (intercepted via ProtoSource), and its nesting-env stripping.
func TestRexProviderRegistry(t *testing.T) {
	t.Parallel()
	found := findProvider(t, "rex")
	if found.kind != kindSpeakCore {
		t.Errorf("rex kind = %q, want %q", found.kind, kindSpeakCore)
	}
	if got := found.AttachCmd(); got != "rex attach" {
		t.Errorf("rex AttachCmd = %q, want %q", got, "rex attach")
	}
	if _, ok := found.Muxer.(ProtoSource); !ok {
		t.Error("rexMuxer does not implement ProtoSource")
	}
	if got := found.ChildEnv(); got != nil {
		t.Errorf("rex ChildEnv = %v, want nil", got)
	}
	for _, k := range []string{"REX_SERVER", "REX_BLOCK", "REX_ANYTHING"} {
		if !found.StripEnv(k) || !NestingEnv(k) {
			t.Errorf("NestingEnv/StripEnv(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"PATH", "HOME", "HC_SCOPE"} {
		if found.StripEnv(k) {
			t.Errorf("rex.StripEnv(%q) = true, want false", k)
		}
	}
}

// TestRexTabsFixtures drives rexMuxer.Tabs over rexHub with the fixture data
// from rex_do_snapshot.json, verifying zero CLI forks, flat block listing
// (empty Workspace), title from label, Active following q.unit, OSC 7501 status
// decoding, and cached subsequent Tabs calls without re-fetching RPCs.
func TestRexTabsFixtures(t *testing.T) {
	fs := newFakeRexServer(t)
	loadRexSnapshotFixture(t, fs)
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})
	forbidSubprocess(t)

	const workerID = "block:01a246b0-2f0d-7f1e-8452-29cc9f5e1fe9"
	tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), Query{Unit: workerID})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if cwd != "" {
		t.Errorf("cwd = %q, want empty", cwd)
	}
	if len(tabs) != 4 {
		t.Fatalf("len(tabs) = %d, want 4: %+v", len(tabs), tabs)
	}

	wantOrder := []struct {
		id     string
		label  string
		active bool
		status *AgentStatus
	}{
		{
			id:     "block:01a246b0-2e4e-7c01-b9c6-2380b27b44dd",
			label:  "shell",
			active: false,
			status: nil,
		},
		{
			id:     "block:01a246b0-2e8c-7998-9fd4-d75018a0bf58",
			label:  "working",
			active: false,
			status: &AgentStatus{State: "working", Kind: "", Msg: "Syncing files", Since: "2026-12-05T14:51:21Z"},
		},
		{
			id:     "block:01a246b0-2eca-705d-aac4-8b508feae7b8",
			label:  "blocked",
			active: false,
			status: &AgentStatus{State: "blocked", Kind: "permission", Msg: "approve Write: /tmp/rex-fixture.txt", Since: "2026-12-05T14:51:21Z"},
		},
		{
			id:     workerID,
			label:  "worker",
			active: true,
			status: nil,
		},
	}

	for i, w := range wantOrder {
		tab := tabs[i]
		if tab.ID != w.id {
			t.Errorf("tab[%d].ID = %q, want %q", i, tab.ID, w.id)
		}
		if tab.Title != w.label {
			t.Errorf("tab[%d].Title = %q, want %q", i, tab.Title, w.label)
		}
		const wantSess = "session:01a246b0-2e4e-7a97-9015-ec537bb6837b"
		if tab.Workspace != wantSess || tab.WorkspaceLabel != "fixture" {
			t.Errorf("tab[%d] workspace = (%q, %q), want (%q, fixture)", i, tab.Workspace, tab.WorkspaceLabel, wantSess)
		}
		if tab.Active != w.active {
			t.Errorf("tab[%d] (%s) Active = %v, want %v", i, w.label, tab.Active, w.active)
		}
		if w.status == nil {
			if tab.Status != nil {
				t.Errorf("tab[%d] (%s) Status = %+v, want nil", i, w.label, tab.Status)
			}
		} else if tab.Status == nil || *tab.Status != *w.status {
			t.Errorf("tab[%d] (%s) Status = %+v, want %+v", i, w.label, tab.Status, *w.status)
		}
	}

	// Second Tabs call should be served directly from rexHub cache with zero RPCs.
	fs.ClearCalls()
	tabs2, _, err := (rexMuxer{}).Tabs(context.Background(), Query{Unit: workerID})
	if err != nil {
		t.Fatalf("second Tabs err = %v", err)
	}
	if !reflect.DeepEqual(tabs, tabs2) {
		t.Fatalf("cached Tabs differ:\n  1: %+v\n  2: %+v", tabs, tabs2)
	}
	if got := fs.RecordedCalls(); len(got) != 0 {
		t.Errorf("second Tabs issued %d RPCs (%v), want 0 (cached)", len(got), got)
	}
}

// TestRexTabsFallbacks verifies connection error propagation and empty session/
// block lists over rexHub.
func TestRexTabsFallbacks(t *testing.T) {
	t.Run("missing socket returns error", func(t *testing.T) {
		withEnviron(t, []string{"REX_SERVER=unix://" + filepath.Join(t.TempDir(), "missing.sock")})
		if _, _, err := (rexMuxer{}).Tabs(context.Background(), Query{}); err == nil {
			t.Fatal("Tabs succeeded when socket missing, want error")
		}
	})

	t.Run("zero sessions yields nil tabs", func(t *testing.T) {
		fs := newFakeRexServer(t)
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})
		tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), Query{})
		if err != nil || tabs != nil || cwd != "" {
			t.Errorf("Tabs = (%+v, %q, %v), want (nil, \"\", nil)", tabs, cwd, err)
		}
	})

	t.Run("session with zero blocks yields nil tabs", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{SessionID: "session:empty", Label: "empty"})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})
		tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), Query{})
		if err != nil || tabs != nil || cwd != "" {
			t.Errorf("Tabs = (%+v, %q, %v), want (nil, \"\", nil)", tabs, cwd, err)
		}
	})
}

// TestRexHubEventsAndReconnect verifies that rexHub updates its cached state
// incrementally from server events (session_created, block_created,
// program_status_changed, program_status_removed, title_changed,
// process_changed, block_closed, session_destroyed), refreshes fully on
// event_dropped, and automatically reconnects after a server drop.
func TestRexHubEventsAndReconnect(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "proj-a")
	if err := os.Mkdir(dirA, 0o755); err != nil {
		t.Fatal(err)
	}

	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Label:     "main",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:1", Label: "shell", WindowLabel: "Window 11111111"},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})
	ctx := context.Background()

	// Initial sync.
	tabs, _, err := (rexMuxer{}).Tabs(ctx, Query{})
	if err != nil || len(tabs) != 1 || tabs[0].ID != "block:1" || tabs[0].Title != "shell" {
		t.Fatalf("initial Tabs = (%+v, %v), want 1 tab block:1", tabs, err)
	}

	// Incremental block events: title_changed, process_changed, program_status_changed (zero RPCs!).
	fs.ClearCalls()
	broadcastRexBlockEvent(fs, "session:1", "block:1", "title_changed", map[string]any{"title": "nvim main.go"})
	broadcastRexBlockEvent(fs, "session:1", "block:1", "process_changed", map[string]any{
		"generation": 1,
		"foreground": map[string]any{"name": "nvim", "cwd": dirA},
	})
	broadcastRexBlockEvent(fs, "session:1", "block:1", "program_status_changed", map[string]any{
		"id":     "",
		"reason": "report",
		"record": map[string]any{"state": "blocked", "kind": "permission", "msg": "Allow edit?"},
	})

	var cwd string
	eventually(t, 2*time.Second, "incremental block events to apply", func() bool {
		tabs, cwd, err = Tabs(ctx, rexMuxer{}, Query{Unit: "block:1", NeedCwd: true})
		return err == nil && len(tabs) == 1 && tabs[0].Title == "nvim main.go" && cwd == dirA && tabs[0].Status != nil && tabs[0].Status.State == "blocked"
	})
	if calls := fs.RecordedCalls(); len(calls) != 0 {
		t.Errorf("incremental block events triggered %d unexpected RPCs: %v", len(calls), calls)
	}

	// program_status_removed clears status without RPCs.
	broadcastRexBlockEvent(fs, "session:1", "block:1", "program_status_removed", map[string]any{"ids": []string{""}, "reason": "clear"})
	eventually(t, 2*time.Second, "program_status_removed to clear status", func() bool {
		tabs, _, _ = (rexMuxer{}).Tabs(ctx, Query{})
		return len(tabs) == 1 && tabs[0].Status == nil
	})

	// session_created + block_closed + session_destroyed.
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:2",
		Label:     "extra",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:2", Label: "runner"},
		},
	})
	fs.BroadcastEvent(map[string]any{
		"type":    "session_created",
		"payload": map[string]any{"session": map[string]any{"session_id": "session:2", "label": "extra"}},
	})
	eventually(t, 2*time.Second, "session_created to add block:2", func() bool {
		tabs, _, _ = (rexMuxer{}).Tabs(ctx, Query{})
		return len(tabs) == 2
	})
	if len(tabs) != 2 || tabs[1].ID != "block:2" || tabs[1].Title != "runner" {
		t.Fatalf("tabs after session_created = %+v, want 2 tabs with block:2", tabs)
	}

	fs.BroadcastEvent(map[string]any{
		"type":    "session_destroyed",
		"payload": map[string]any{"session_id": "session:2"},
	})
	eventually(t, 2*time.Second, "session_destroyed to remove block:2", func() bool {
		tabs, _, _ = (rexMuxer{}).Tabs(ctx, Query{})
		return len(tabs) == 1
	})
	if len(tabs) != 1 || tabs[0].ID != "block:1" {
		t.Fatalf("tabs after session_destroyed = %+v, want only block:1", tabs)
	}

	// Simulate server dropping the control connection and updating server state:
	// rexHub must auto-reconnect and refresh cleanly on the next Tabs call.
	fs.SetSessions(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Label:     "main",
		Revision:  5,
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:reconnected", Label: "fresh"},
		},
	})
	fs.CloseAllClients()

	// Wait for hub's readLoop to observe disconnect and reconnect cleanly.
	eventually(t, 2*time.Second, "hub reconnect and refresh", func() bool {
		tabs, _, err = (rexMuxer{}).Tabs(ctx, Query{})
		return err == nil && len(tabs) == 1 && tabs[0].ID == "block:reconnected"
	})
	if err != nil || len(tabs) != 1 || tabs[0].ID != "block:reconnected" || tabs[0].Title != "fresh" {
		t.Fatalf("after reconnect: tabs=%+v err=%v, want block:reconnected", tabs, err)
	}
}

// TestRexHostEnvRecognition verifies Active recognises rex via its host
// environment markers (REX_SERVER / REX_BLOCK) and returns nil otherwise.
func TestRexHostEnvRecognition(t *testing.T) {
	ctx := context.Background()

	for _, env := range [][]string{
		{"PATH=/usr/bin", "REX_SERVER=unix:///tmp/rex.sock"},
		{"PATH=/usr/bin", "REX_BLOCK=block:123"},
		{"REX_SERVER=unix:///tmp/rex.sock", "REX_BLOCK=block:123"},
	} {
		withEnviron(t, env)
		m := Active(ctx, Query{})
		if m == nil || m.Name() != "rex" {
			t.Errorf("Active(env=%v) = %v, want rex", env, m)
		}
	}

	for _, env := range [][]string{
		nil,
		{},
		{"PATH=/usr/bin", "HOME=/home/user", "HC_SCOPE=default"},
		{"PATH=/usr/bin", "REX_SERVER="},
		{"PATH=/usr/bin", "REX_BLOCK="},
		{"REX_SERVER=", "REX_BLOCK="},
	} {
		withEnviron(t, env)
		if m := Active(ctx, Query{}); m != nil {
			t.Errorf("Active(env=%v) = %v, want nil", env, m)
		}
	}
}

// TestRexSnapshotFoldsAllRecords verifies that Tabs folds across ALL records on
// a block using higherStatus so a later blocked record is never hidden behind
// an earlier lower-priority record.
func TestRexSnapshotFoldsAllRecords(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks: []*muxertest.FakeRexBlock{
			{
				BlockID: "block:1",
				Label:   "agent",
				Records: []map[string]any{
					{"id": "", "state": "working", "msg": "Compiling"},
					{"id": "child", "state": "blocked", "kind": "permission", "msg": "Allow rm -rf?"},
				},
			},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	tabs, _, err := (rexMuxer{}).Tabs(context.Background(), Query{})
	if err != nil || len(tabs) != 1 {
		t.Fatalf("Tabs = (%+v, %v), want 1 tab", tabs, err)
	}
	want := AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow rm -rf?"}
	if tabs[0].Status == nil || *tabs[0].Status != want {
		t.Fatalf("Status = %+v, want %+v", tabs[0].Status, want)
	}
}

// TestRexSampleBudget verifies that only rex declares a custom sampleBudget
// in muxers and that agentObserver.sampleBudget resolves it per active muxer.
func TestRexSampleBudget(t *testing.T) {
	withEnviron(t, nil)

	for i := range muxers {
		p := &muxers[i]
		if p.Name() == "rex" {
			if p.sampleBudget != rexSampleBudget {
				t.Errorf("rex provider sampleBudget = %v, want %v", p.sampleBudget, rexSampleBudget)
			}
			if got := p.EffectiveSampleBudget(DefaultSampleBudget); got != rexSampleBudget {
				t.Errorf("rex effectiveSampleBudget = %v, want %v", got, rexSampleBudget)
			}
		} else {
			if p.sampleBudget != 0 {
				t.Errorf("provider %q unexpectedly declares sampleBudget = %v", p.Name(), p.sampleBudget)
			}
			if got := p.EffectiveSampleBudget(DefaultSampleBudget); got != DefaultSampleBudget {
				t.Errorf("provider %q effectiveSampleBudget = %v, want %v", p.Name(), got, DefaultSampleBudget)
			}
		}
	}

	if rexSampleBudget <= DefaultSampleBudget || rexSampleBudget > 10*time.Second {
		t.Errorf("rexSampleBudget = %v, want within (%v, 10s]", rexSampleBudget, DefaultSampleBudget)
	}
	var nilProvider *Provider
	if got := nilProvider.EffectiveSampleBudget(DefaultSampleBudget); got != DefaultSampleBudget {
		t.Errorf("nilProvider.EffectiveSampleBudget(DefaultSampleBudget) = %v, want %v", got, DefaultSampleBudget)
	}
}

// TestRexTabActions verifies SelectTab (identity, no RPC/subprocess),
// session-scoped NewTab via session.new_window (with focus=false, harness
// command, and empty-ID fallback), and CloseTab via block.close.
func TestRexTabActions(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:demo",
		Label:     "demo",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:1", Label: "shell"},
			{BlockID: "block:2", Label: "other"},
		},
	})
	fs.SetNewBlockIDs("block:new-1", "block:new-2", "block:new-3", "")
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})
	forbidSubprocess(t)

	ctx := context.Background()
	rex := Query{Shell: "rex attach -s session:demo", Unit: "block:1"}

	// SelectTab is identity and makes no RPCs or subprocesses.
	next, err := DoTabAction(ctx, rex, TabRequest{Action: "select", ID: "block:2"})
	if err != nil || next != "block:2" {
		t.Fatalf("select = (%q, %v), want (block:2, nil)", next, err)
	}
	if len(fs.RecordedCalls()) != 0 {
		t.Errorf("select made RPCs: %v", fs.RecordedCalls())
	}

	// NewTab with empty harness opens a plain shell window via session.new_window.
	next, err = DoTabAction(ctx, rex, TabRequest{Action: "new", Cwd: "not-a-dir"})
	if err != nil || next != "block:new-1" {
		t.Fatalf("new plain = (%q, %v), want (block:new-1, nil)", next, err)
	}

	// NewTab with harnesses passes options.command=[cmd].
	for _, tc := range []struct{ harness, wantCmd, wantUnit string }{
		{"claude", "claude", "block:new-2"},
		{"antigravity", "agy", "block:new-3"},
	} {
		fs.ClearCalls()
		next, err = DoTabAction(ctx, rex, TabRequest{Action: "new", Harness: tc.harness})
		if err != nil || next != tc.wantUnit {
			t.Fatalf("new %s = (%q, %v), want (%q, nil)", tc.harness, next, err, tc.wantUnit)
		}
		foundNewWin := findRexCall(fs, "session.new_window")
		if foundNewWin == nil {
			t.Fatalf("new %s did not call session.new_window", tc.harness)
		}
		if foundNewWin.Payload["focus"] != false || foundNewWin.Payload["session_id"] != "session:demo" {
			t.Errorf("new %s payload = %+v, want session_id=session:demo focus=false", tc.harness, foundNewWin.Payload)
		}
		cmdSlice, _ := rexBlockOptions(foundNewWin.Payload)["command"].([]any)
		if len(cmdSlice) != 1 || cmdSlice[0] != tc.wantCmd {
			t.Errorf("new %s options.command = %+v, want [%q]", tc.harness, cmdSlice, tc.wantCmd)
		}
	}

	// NewTab falls back to q.unit when server response carries no block ID.
	next, err = DoTabAction(ctx, rex, TabRequest{Action: "new"})
	if err != nil || next != "block:1" {
		t.Fatalf("new fallback = (%q, %v), want (block:1, nil)", next, err)
	}

	// CloseTab of a non-active block calls block.close and preserves q.unit.
	fs.ClearCalls()
	next, err = DoTabAction(ctx, rex, TabRequest{Action: "close", ID: "block:2"})
	if err != nil || next != "block:1" {
		t.Fatalf("close non-active = (%q, %v), want (block:1, nil)", next, err)
	}
	if c := findRexCall(fs, "block.close"); c == nil || c.Payload["session_id"] != "session:demo" || c.Payload["block_id"] != "block:2" {
		t.Errorf("expected block.close(session:demo, block:2); calls=%v", fs.RecordedCalls())
	}

	// Unknown harness fails before any RPC.
	fs.ClearCalls()
	if _, err := DoTabAction(ctx, rex, TabRequest{Action: "new", Harness: "gpt"}); err == nil {
		t.Error("rex accepted an unknown harness")
	}
	if len(fs.RecordedCalls()) != 0 {
		t.Errorf("unknown harness issued RPCs: %v", fs.RecordedCalls())
	}
}

// TestRexCloseTabNeighbourSelection verifies CloseTab returns the surviving
// neighbour when closing the active block, returns "" when closing the last
// block, and falls back across sessions when unscoped.
func TestRexCloseTabNeighbourSelection(t *testing.T) {
	ctx := context.Background()

	t.Run("scoped session picks neighbour", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:demo",
			Blocks: []*muxertest.FakeRexBlock{
				{BlockID: "block:1"},
				{BlockID: "block:2"},
				{BlockID: "block:3"},
			},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		rex := Query{Shell: "rex attach -s session:demo", Unit: "block:1"}
		next, err := DoTabAction(ctx, rex, TabRequest{Action: "close", ID: "block:1"})
		if err != nil || next != "block:2" {
			t.Fatalf("close active = (%q, %v), want (block:2, nil)", next, err)
		}
	})

	t.Run("closing last block returns empty", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:demo",
			Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:only"}},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		rex := Query{Shell: "rex attach -s session:demo", Unit: "block:only"}
		next, err := DoTabAction(ctx, rex, TabRequest{Action: "close", ID: "block:only"})
		if err != nil || next != "" {
			t.Fatalf("close last = (%q, %v), want (\"\", nil)", next, err)
		}
	})

	t.Run("unscoped multi-session falls back to surviving session block", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:1",
			Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1"}},
		})
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:2",
			Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:2"}},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		rex := Query{Shell: "rex attach", Unit: "block:1"}
		next, err := DoTabAction(ctx, rex, TabRequest{Action: "close", ID: "block:1"})
		if err != nil || next != "block:2" {
			t.Fatalf("close cross-session = (%q, %v), want (block:2, nil)", next, err)
		}
	})
}

// TestRexNewTabZeroSessions verifies NewTab calls session.create when rex has
// no sessions yet and returns the initial window's created block ID.
func TestRexNewTabZeroSessions(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.SetNewBlockIDs("block:init-1")
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	ctx := context.Background()
	rex := Query{Shell: "rex attach"}

	next, err := DoTabAction(ctx, rex, TabRequest{Action: "new", Harness: "claude"})
	if err != nil || next != "block:init-1" {
		t.Fatalf("new claude = (%q, %v), want (block:init-1, nil)", next, err)
	}
	if findRexCall(fs, "session.create") == nil {
		t.Fatalf("expected session.create RPC; calls=%v", fs.RecordedCalls())
	}
}

// TestRexEnsureAttachUnit verifies rexMuxer.EnsureAttachUnit over rexHub:
// creates an unfocused window when the target session has zero blocks, creates
// a session via session.create when zero sessions exist, and creates nothing
// when the target session already has a block.
func TestRexEnsureAttachUnit(t *testing.T) {
	t.Run("explicit empty session creates window even when another session has blocks", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{SessionID: "session:empty", Label: "empty"})
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:other",
			Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:other"}},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "rex attach -s session:empty"})
		if err != nil || got != "" {
			t.Errorf("EnsureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		if c := findRexCall(fs, "session.new_window"); c == nil || c.Payload["session_id"] != "session:empty" || c.Payload["focus"] != false {
			t.Errorf("expected session.new_window(session:empty, focus=false); calls=%v", fs.RecordedCalls())
		}
	})

	t.Run("zero sessions creates session via session.create", func(t *testing.T) {
		fs := newFakeRexServer(t)
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "rex attach"})
		if err != nil || got != "" {
			t.Errorf("EnsureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		if findRexCall(fs, "session.create") == nil {
			t.Errorf("expected session.create; calls=%v", fs.RecordedCalls())
		}
	})

	t.Run("explicit session with existing block does not create", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:demo",
			Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "shell"}},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "rex attach -s session:demo"})
		if err != nil || got != "" {
			t.Errorf("EnsureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		if c := findRexCall(fs, "session.new_window"); c != nil {
			t.Errorf("unexpected create RPC %s", c.Method)
		}
		if c := findRexCall(fs, "session.create"); c != nil {
			t.Errorf("unexpected create RPC %s", c.Method)
		}
	})
}

// TestRexBlockTitlePriority verifies the unified tab title chain for rex
// blocks: custom block label > cleaned meaningful terminal OSC title (skipping
// stale shell-owned titles) > custom window label > canonical harness or
// foreground/child process label > raw label > block ID, ignoring Rex's
// default "shell", "Block <8-hex>", and "Window <8-hex>" labels.
func TestRexBlockTitlePriority(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cases := []struct {
		name string
		row  rexSnapshotBlock
		want string
	}{
		{
			name: "custom block label wins over title, window, and process",
			row: rexSnapshotBlock{
				BlockID:     "block:1",
				Label:       "api",
				WindowLabel: "backend",
				Title:       "vim main.go",
				Foreground:  &rexSnapshotProcess{Name: "nvim", Argv0: "nvim"},
			},
			want: "api",
		},
		{
			name: "default shell label strips user@host prefix and shortens path title when cwd differs",
			row: rexSnapshotBlock{
				BlockID:     "block:2",
				Label:       "shell",
				WindowLabel: "backend",
				Title:       "  dev@workstation: ~/repo\nextra",
				Foreground:  &rexSnapshotProcess{Name: "bash", Argv0: "-bash"},
			},
			want: "repo",
		},
		{
			name: "shell home title falls back to custom window label",
			row: rexSnapshotBlock{
				BlockID:     "block:2b",
				Label:       "shell",
				WindowLabel: "backend",
				Title:       "dev@workstation: ~",
				Foreground:  &rexSnapshotProcess{PID: 100, Name: "bash", Argv0: "-bash", Cwd: home},
			},
			want: "backend",
		},
		{
			name: "stale shell-owned title yields to foreground coding agent",
			row: rexSnapshotBlock{
				BlockID:     "block:2c",
				Label:       "shell",
				WindowLabel: "Window 2c9adc7b",
				Title:       "dev@workstation: ~",
				TitleOwner:  &rexTitleOwner{PID: 100, Name: "bash"},
				Agent:       "antigravity",
				Child:       &rexSnapshotProcess{PID: 100, Name: "bash", Argv0: "-bash", Cwd: home},
				Foreground:  &rexSnapshotProcess{PID: 200, Name: "agy", Argv0: "agy", Cwd: home},
			},
			want: "Antigravity",
		},
		{
			name: "auto Block label yields to custom window label",
			row: rexSnapshotBlock{
				BlockID:     "block:3",
				Label:       "Block 89abcdef",
				WindowLabel: "logs",
				Foreground:  &rexSnapshotProcess{Name: "tail", Argv0: "tail"},
			},
			want: "logs",
		},
		{
			name: "default shell and auto Window label yield to canonical foreground harness",
			row: rexSnapshotBlock{
				BlockID:     "block:4",
				Label:       "shell",
				WindowLabel: "Window 2c9adc7b",
				Foreground:  &rexSnapshotProcess{Name: "agy", Argv0: "agy"},
			},
			want: "Antigravity",
		},
		{
			name: "process label prefers script basename over interpreter argv0 and name",
			row: rexSnapshotBlock{
				BlockID:     "block:5",
				Label:       "shell",
				WindowLabel: "Window 30d40f0d",
				Foreground: &rexSnapshotProcess{
					Name:   "node",
					Argv0:  "/usr/bin/node",
					Script: "/usr/local/bin/codex",
				},
			},
			want: "Codex",
		},
		{
			name: "process label strips login shell dash and path from argv0",
			row: rexSnapshotBlock{
				BlockID:     "block:6",
				Label:       "shell",
				WindowLabel: "Window 00112233",
				Foreground:  &rexSnapshotProcess{Name: "zsh", Argv0: "-/bin/zsh"},
			},
			want: "zsh",
		},
		{
			name: "falls back to canonical child harness when foreground is absent",
			row: rexSnapshotBlock{
				BlockID:     "block:7",
				Label:       "shell",
				WindowLabel: "Window deadbeef",
				Child:       &rexSnapshotProcess{Name: "claude"},
			},
			want: "Claude Code",
		},
		{
			name: "non-hex Window label is treated as custom",
			row: rexSnapshotBlock{
				BlockID:     "block:8",
				Label:       "shell",
				WindowLabel: "Window main",
				Foreground:  &rexSnapshotProcess{Name: "bash"},
			},
			want: "Window main",
		},
		{
			name: "falls back to shell when no metadata is available",
			row: rexSnapshotBlock{
				BlockID:     "block:9",
				Label:       "shell",
				WindowLabel: "Window 12345678",
			},
			want: "shell",
		},
		{
			name: "falls back to block ID when label is empty",
			row: rexSnapshotBlock{
				BlockID: "block:10",
			},
			want: "block:10",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rexBlockTitle(tc.row); got != tc.want {
				t.Errorf("rexBlockTitle = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRexTabsCwdAndSingleSession verifies rexMuxer.Tabs extracts each block's
// cwd into Cwd/CwdLabel, returns the active block's cwd when NeedCwd is set,
// and keeps Workspace/WorkspaceLabel empty for a single unnamed/default session.
func TestRexTabsCwdAndSingleSession(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "alpha")
	dirB := filepath.Join(t.TempDir(), "beta")
	if err := os.Mkdir(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dirB, 0o755); err != nil {
		t.Fatal(err)
	}

	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks: []*muxertest.FakeRexBlock{
			{
				BlockID:     "block:a",
				Label:       "shell",
				WindowLabel: "Window 11111111",
				Foreground:  &rexSnapshotProcess{Name: "agy", Argv0: "agy", Cwd: dirA},
				Child:       &rexSnapshotProcess{Name: "agy", Argv0: "agy", Cwd: "/nonexistent/path"},
			},
			{
				BlockID:     "block:b",
				Label:       "shell",
				WindowLabel: "Window 22222222",
				Title:       "editor",
				Foreground:  &rexSnapshotProcess{Name: "nvim", Cwd: "/nonexistent/fg"},
				Child:       &rexSnapshotProcess{Name: "bash", Cwd: dirB},
			},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	tabs, cwd, err := Tabs(context.Background(), rexMuxer{}, Query{Unit: "block:b", NeedCwd: true})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if cwd != dirB {
		t.Errorf("cwd = %q, want %q", cwd, dirB)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}
	home := homeDir()
	wantCwdA, wantCwdB := tildePath(dirA, home), tildePath(dirB, home)
	if tabs[0].Title != "Antigravity" || tabs[0].Workspace != "" || tabs[0].WorkspaceLabel != "" || tabs[0].Cwd != wantCwdA || tabs[0].CwdLabel != "alpha" || tabs[0].Active {
		t.Errorf("tab[0] = %+v, want title=Antigravity empty workspace cwd=%q cwdLabel=alpha active=false", tabs[0], wantCwdA)
	}
	if tabs[1].Title != "editor" || tabs[1].Workspace != "" || tabs[1].WorkspaceLabel != "" || tabs[1].Cwd != wantCwdB || tabs[1].CwdLabel != "beta" || !tabs[1].Active {
		t.Errorf("tab[1] = %+v, want title=editor empty workspace cwd=%q cwdLabel=beta active=true", tabs[1], wantCwdB)
	}
}

func TestRexTabsMultiSessionWorkspace(t *testing.T) {
	home := t.TempDir()
	apiDir := filepath.Join(home, "Projects", "api")
	if err := os.MkdirAll(apiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	t.Run("multi-session emits native workspace and label", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:main",
			Label:     "default",
			Blocks: []*muxertest.FakeRexBlock{
				{BlockID: "b1", Label: "shell", Child: &rexSnapshotProcess{Name: "zsh", Cwd: apiDir}},
			},
		})
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:ci",
			Label:     "ci-jobs",
			Blocks: []*muxertest.FakeRexBlock{
				{BlockID: "b2", Label: "runner", Child: &rexSnapshotProcess{Name: "bash", Cwd: apiDir}},
			},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		tabs, _, err := Tabs(context.Background(), rexMuxer{}, Query{Unit: "b1"})
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		if len(tabs) != 2 {
			t.Fatalf("len(tabs) = %d, want 2", len(tabs))
		}
		if tabs[0].Workspace != "session:main" || tabs[0].WorkspaceLabel != "default" || tabs[0].Cwd != "~/Projects/api" || tabs[0].CwdLabel != "api" {
			t.Errorf("tab[0] = %+v", tabs[0])
		}
		if tabs[1].Workspace != "session:ci" || tabs[1].WorkspaceLabel != "ci-jobs" || tabs[1].Cwd != "~/Projects/api" || tabs[1].CwdLabel != "api" {
			t.Errorf("tab[1] = %+v", tabs[1])
		}
	})

	t.Run("single custom session emits workspace and label", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:work",
			Label:     "work",
			Blocks: []*muxertest.FakeRexBlock{
				{BlockID: "b1", Label: "shell", Child: &rexSnapshotProcess{Name: "zsh", Cwd: apiDir}},
			},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		tabs, _, err := Tabs(context.Background(), rexMuxer{}, Query{Unit: "b1"})
		if err != nil || len(tabs) != 1 {
			t.Fatalf("Tabs = (%+v, %v)", tabs, err)
		}
		if tabs[0].Workspace != "session:work" || tabs[0].WorkspaceLabel != "work" || tabs[0].Cwd != "~/Projects/api" || tabs[0].CwdLabel != "api" {
			t.Errorf("tab[0] = %+v", tabs[0])
		}
	})

	for _, defLabel := range []string{"", "default", "Default", "Session 1a2b3c4d"} {
		t.Run("single default session omits workspace ("+defLabel+")", func(t *testing.T) {
			fs := newFakeRexServer(t)
			fs.AddSession(&muxertest.FakeRexSession{
				SessionID: "session:only",
				Label:     defLabel,
				Blocks: []*muxertest.FakeRexBlock{
					{BlockID: "b1", Label: "shell", Child: &rexSnapshotProcess{Name: "zsh", Cwd: apiDir}},
				},
			})
			withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

			tabs, _, err := Tabs(context.Background(), rexMuxer{}, Query{Unit: "b1"})
			if err != nil || len(tabs) != 1 {
				t.Fatalf("Tabs = (%+v, %v)", tabs, err)
			}
			if tabs[0].Workspace != "" || tabs[0].WorkspaceLabel != "" || tabs[0].Cwd != "~/Projects/api" || tabs[0].CwdLabel != "api" {
				t.Errorf("tab[0] = %+v, want empty workspace and cwdLabel=api", tabs[0])
			}
		})
	}
}

func TestRexNewTabWorkspaceAndTildeCwd(t *testing.T) {
	home := t.TempDir()
	apiDir := filepath.Join(home, "Projects", "api")
	if err := os.MkdirAll(apiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:main",
		Label:     "main",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "b-main", Label: "shell"}},
	})
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:ci",
		Label:     "ci-jobs",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "b-ci", Label: "runner"}},
	})
	fs.SetNewBlockIDs("b-new-1", "b-new-2")
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	// 1. By session ID + tilde cwd (overrides --shell -s session:main and active unit b-main).
	q := Query{Shell: "rex attach -s session:main", Unit: "b-main"}
	if _, err := DoTabAction(context.Background(), q, TabRequest{
		Action:    "new",
		Workspace: "session:ci",
		Cwd:       "~/Projects/api",
	}); err != nil {
		t.Fatalf("new by session id: %v", err)
	}
	c := findRexCall(fs, "session.new_window")
	if c == nil || c.Payload["session_id"] != "session:ci" {
		t.Fatalf("session.new_window session_id = %v, want session:ci", c)
	}
	if opts := rexBlockOptions(c.Payload); opts["cwd"] != apiDir {
		t.Fatalf("session.new_window cwd = %v, want %q", opts["cwd"], apiDir)
	}

	// 2. By session label.
	fs.ClearCalls()
	if _, err := DoTabAction(context.Background(), q, TabRequest{
		Action:    "new",
		Workspace: "ci-jobs",
	}); err != nil {
		t.Fatalf("new by session label: %v", err)
	}
	c = findRexCall(fs, "session.new_window")
	if c == nil || c.Payload["session_id"] != "session:ci" {
		t.Fatalf("session.new_window by label session_id = %v, want session:ci", c)
	}
}

func TestRexCloseTabAndFallbackPreferSameSession(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:a",
		Label:     "main",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "a1", Label: "one"},
			{BlockID: "a2", Label: "two"},
		},
	})
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:b",
		Label:     "ci-jobs",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "b1", Label: "three"},
			{BlockID: "b2", Label: "four"},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	ctx := context.Background()
	// Closing active a2 in unscoped mode stays in session:a (picks a1, not b1).
	next, err := DoTabAction(ctx, Query{Shell: "rex attach", Unit: "a2"}, TabRequest{Action: "close", ID: "a2"})
	if err != nil {
		t.Fatalf("close a2: %v", err)
	}
	if next != "a1" {
		t.Errorf("close a2 next = %q, want a1 (same session)", next)
	}

	// FallbackUnit after b2 exits (even after block_closed evicted b2) picks b1 (same session), not a1.
	fs.BroadcastEvent(map[string]any{
		"type": "session_event",
		"payload": map[string]any{
			"session_id": "session:b",
			"event": map[string]any{
				"type":    "block_closed",
				"payload": map[string]any{"block_id": "b2"},
			},
		},
	})
	eventually(t, time.Second, "b2 evicted", func() bool {
		tabs, _, err := (rexMuxer{}).Tabs(ctx, Query{})
		if err != nil {
			return false
		}
		for _, tb := range tabs {
			if tb.ID == "b2" {
				return false
			}
		}
		return true
	})
	if fb := (rexMuxer{}).FallbackUnit(ctx, Query{Shell: "rex attach"}, "b2"); fb != "b1" {
		t.Errorf("FallbackUnit(b2) = %q, want b1 (same session)", fb)
	}

	// Closing the last remaining block in session:b (b1) falls back to session:a (a1).
	next, err = DoTabAction(ctx, Query{Shell: "rex attach", Unit: "b1"}, TabRequest{Action: "close", ID: "b1"})
	if err != nil {
		t.Fatalf("close b1: %v", err)
	}
	if next != "a1" {
		t.Errorf("close last block in session:b next = %q, want a1 (cross-session fallback)", next)
	}
}

// TestRexNewTabCwd verifies NewTab forwards an existing directory cwd as
// options.cwd for both session.new_window and session.create, and ignores
// Workspace even when it names an existing directory.
func TestRexNewTabCwd(t *testing.T) {
	workDir := t.TempDir()

	t.Run("existing session", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{SessionID: "session:demo", Label: "demo"})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		rex := Query{Shell: "rex attach -s session:demo"}
		if _, err := DoTabAction(context.Background(), rex, TabRequest{Action: "new", Cwd: workDir, Harness: "claude"}); err != nil {
			t.Fatalf("new with cwd: %v", err)
		}
		c := findRexCall(fs, "session.new_window")
		var opts map[string]any
		if c != nil {
			opts = rexBlockOptions(c.Payload)
		}
		cmds, _ := opts["command"].([]any)
		if opts["cwd"] != workDir || len(cmds) != 1 || cmds[0] != "claude" {
			t.Fatalf("session.new_window missing cwd=%q command=[claude]; calls=%v", workDir, fs.RecordedCalls())
		}
	})

	t.Run("zero sessions", func(t *testing.T) {
		fs := newFakeRexServer(t)
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		rex := Query{Shell: "rex attach"}
		if _, err := DoTabAction(context.Background(), rex, TabRequest{Action: "new", Cwd: workDir}); err != nil {
			t.Fatalf("new zero-session with cwd: %v", err)
		}
		var opts map[string]any
		if c := findRexCall(fs, "session.create"); c != nil {
			if iw, _ := c.Payload["initial_windows"].([]any); len(iw) == 1 {
				win, _ := iw[0].(map[string]any)
				opts = rexBlockOptions(win)
			}
		}
		if opts["cwd"] != workDir {
			t.Fatalf("session.create missing cwd=%q; calls=%v", workDir, fs.RecordedCalls())
		}
	})

	t.Run("prompt passed as command argv", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{SessionID: "session:demo", Label: "demo"})
		fs.SetNewBlockIDs("block:p1", "block:p2")
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		rex := Query{Shell: "rex attach -s session:demo"}
		cases := []struct {
			harness string
			prompt  string
			want    []string
		}{
			{"claude", "fix the failing test", []string{"claude", "--", "fix the failing test"}},
			{"antigravity", "--help\nsecond line", []string{"agy", "--prompt-interactive", "--help\nsecond line"}},
		}
		for _, tc := range cases {
			fs.ClearCalls()
			if _, err := DoTabAction(context.Background(), rex, TabRequest{
				Action:  "new",
				Cwd:     workDir,
				Harness: tc.harness,
				Prompt:  tc.prompt,
			}); err != nil {
				t.Fatalf("new %s with prompt: %v", tc.harness, err)
			}
			var gotCmd []string
			if c := findRexCall(fs, "session.new_window"); c != nil {
				for _, v := range rexBlockOptions(c.Payload)["command"].([]any) {
					gotCmd = append(gotCmd, v.(string))
				}
			}
			if len(gotCmd) != len(tc.want) {
				t.Fatalf("%s options.command = %#v, want %#v", tc.harness, gotCmd, tc.want)
			}
			for i := range tc.want {
				if gotCmd[i] != tc.want[i] {
					t.Errorf("%s options.command[%d] = %q, want %q", tc.harness, i, gotCmd[i], tc.want[i])
				}
			}
		}

		fs.ClearCalls()
		if _, err := DoTabAction(context.Background(), rex, TabRequest{Action: "new", Prompt: "hello"}); err == nil {
			t.Error("rex accepted a prompt without harness")
		}
		if len(fs.RecordedCalls()) != 0 {
			t.Errorf("rejected prompt issued RPCs: %v", fs.RecordedCalls())
		}
	})
}

func TestRexProgramStatusRichFieldsAndMemory(t *testing.T) {
	ctx := context.Background()
	workDir := filepath.Join(t.TempDir(), "svc")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	withTabStatusClock(t, func() time.Time { return now })

	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:rich",
		Blocks: []*muxertest.FakeRexBlock{
			{
				BlockID:     "block:1",
				Label:       "shell",
				WindowLabel: "Window 11111111",
				Title:       "old terminal title",
				Foreground:  &rexSnapshotProcess{PID: 10, Name: "claude", Argv0: "claude", Cwd: workDir},
				Records: []map[string]any{{
					"id":            "",
					"state":         "done",
					"app":           "claude",
					"effective_app": "claude",
					"title":         "Refactor auth flow",
					"msg":           "Built 42 targets",
					"progress":      100,
					"updated_at":    "2026-12-06T10:15:30.987654+02:00",
				}},
			},
			{
				BlockID:     "block:2",
				Label:       "shell",
				WindowLabel: "Window 22222222",
				Foreground:  &rexSnapshotProcess{PID: 20, Name: "codex", Argv0: "codex", Cwd: workDir},
				Records: []map[string]any{{
					"id":       "",
					"state":    "working",
					"app":      "codex",
					"msg":      "Step 1",
					"progress": 150, // out of range -> dropped to nil
				}},
			},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	pushStatus := func(blockID string, rec map[string]any) {
		broadcastRexBlockEvent(fs, "session:rich", blockID, "program_status_changed", map[string]any{
			"id":     "",
			"record": rec,
		})
	}
	removeStatus := func(blockID string) {
		broadcastRexBlockEvent(fs, "session:rich", blockID, "program_status_removed", map[string]any{
			"ids": []string{""},
		})
	}

	// 1. Initial poll: StatusTitle beats TerminalTitle, fractional +02:00 updated_at normalizes to UTC RFC3339,
	//    valid progress=100 preserved, invalid progress=150 dropped, App populated, CwdLabel populated.
	tabs, _, err := Tabs(ctx, rexMuxer{}, Query{})
	if err != nil || len(tabs) != 2 {
		t.Fatalf("initial Tabs = (%+v, %v)", tabs, err)
	}
	if tabs[0].Title != "Refactor auth flow" || tabs[0].App != "claude" || tabs[0].CwdLabel != "svc" {
		t.Errorf("tab[0] = (title=%q app=%q cwdLabel=%q)", tabs[0].Title, tabs[0].App, tabs[0].CwdLabel)
	}
	if tabs[0].Status == nil || tabs[0].Status.State != "done" || tabs[0].Status.Msg != "Built 42 targets" ||
		tabs[0].Status.PrevMsg || tabs[0].Status.Progress == nil || *tabs[0].Status.Progress != 100 ||
		tabs[0].Status.Since != "2026-12-06T08:15:30Z" {
		t.Errorf("tab[0].Status = %+v", tabs[0].Status)
	}
	if tabs[1].Status == nil || tabs[1].Status.Progress != nil || tabs[1].Status.Since != "2026-12-06T09:00:00Z" {
		t.Errorf("tab[1].Status = %+v, want Progress=nil Since=2026-12-06T09:00:00Z", tabs[1].Status)
	}

	// 2. Transition block:1 from done(msg) -> working(msg="") without updated_at:
	//    last non-empty msg carried over with PrevMsg=true, fallback Since stamped from clock.
	now = now.Add(2 * time.Minute)
	pushStatus("block:1", map[string]any{"state": "working", "app": "claude", "msg": ""})
	eventually(t, time.Second, "working state", func() bool {
		tabs, _, err = Tabs(ctx, rexMuxer{}, Query{})
		if err != nil {
			t.Fatal(err)
		}
		return tabs[0].Status != nil && tabs[0].Status.State == "working"
	})
	if tabs[0].Status.Msg != "Built 42 targets" || !tabs[0].Status.PrevMsg || tabs[0].Status.Since != "2026-12-06T09:02:00Z" {
		t.Errorf("carry-over status = %+v, want Msg='Built 42 targets' PrevMsg=true Since=2026-12-06T09:02:00Z", tabs[0].Status)
	}

	// 3. New non-empty msg replaces carried-over msg with PrevMsg=false.
	now = now.Add(time.Minute)
	pushStatus("block:1", map[string]any{"state": "done", "app": "claude", "msg": "All green"})
	eventually(t, time.Second, "new done msg", func() bool {
		tabs, _, err = Tabs(ctx, rexMuxer{}, Query{})
		if err != nil {
			t.Fatal(err)
		}
		return tabs[0].Status != nil && tabs[0].Status.State == "done" && tabs[0].Status.Msg == "All green"
	})
	if tabs[0].Status.PrevMsg {
		t.Errorf("new non-empty msg unexpectedly kept PrevMsg=true: %+v", tabs[0].Status)
	}

	// 4. idle(msg="") must NOT carry over lastMsg.
	pushStatus("block:1", map[string]any{"state": "idle", "app": "claude", "msg": ""})
	eventually(t, time.Second, "idle state", func() bool {
		tabs, _, err = Tabs(ctx, rexMuxer{}, Query{})
		if err != nil {
			t.Fatal(err)
		}
		return tabs[0].Status != nil && tabs[0].Status.State == "idle"
	})
	if tabs[0].Status.Msg != "" || tabs[0].Status.PrevMsg {
		t.Errorf("idle carried over msg: %+v", tabs[0].Status)
	}

	// 5. App change (claude -> codex) with empty msg resets lastMsg.
	pushStatus("block:1", map[string]any{"state": "working", "app": "codex", "msg": ""})
	eventually(t, time.Second, "app change to codex", func() bool {
		tabs, _, err = Tabs(ctx, rexMuxer{}, Query{})
		if err != nil {
			t.Fatal(err)
		}
		return tabs[0].Status != nil && tabs[0].Status.State == "working" && tabs[0].App == "codex"
	})
	if tabs[0].Status.Msg != "" || tabs[0].Status.PrevMsg {
		t.Errorf("app change did not reset lastMsg: %+v", tabs[0].Status)
	}

	// 6. Removing status (Status == nil) clears memory so next working(msg="") has no carry-over.
	pushStatus("block:1", map[string]any{"state": "done", "app": "codex", "msg": "Before clear"})
	eventually(t, time.Second, "'Before clear' status", func() bool {
		tabs, _, err = Tabs(ctx, rexMuxer{}, Query{})
		if err != nil {
			t.Fatal(err)
		}
		return tabs[0].Status != nil && tabs[0].Status.Msg == "Before clear"
	})
	removeStatus("block:1")
	eventually(t, time.Second, "nil status", func() bool {
		tabs, _, err = Tabs(ctx, rexMuxer{}, Query{})
		if err != nil {
			t.Fatal(err)
		}
		return tabs[0].Status == nil
	})
	pushStatus("block:1", map[string]any{"state": "working", "app": "codex", "msg": ""})
	eventually(t, time.Second, "post-clear working status", func() bool {
		tabs, _, err = Tabs(ctx, rexMuxer{}, Query{})
		if err != nil {
			t.Fatal(err)
		}
		return tabs[0].Status != nil && tabs[0].Status.State == "working"
	})
	if tabs[0].Status.Msg != "" || tabs[0].Status.PrevMsg {
		t.Errorf("nil status did not clear lastMsg: %+v", tabs[0].Status)
	}
}

func withRexRunUserDir(t *testing.T, dir string) {
	t.Helper()
	prev := rexRunUserDir
	rexRunUserDir = func() string { return dir }
	t.Cleanup(func() { rexRunUserDir = prev })
}

func newColdRexEnv(t *testing.T) (xdgDir, sockPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		xdgDir = t.TempDir()
	} else {
		// Keep the socket path short for sockaddr_un.sun_path limits.
		var err error
		xdgDir, err = os.MkdirTemp("/tmp", "rex-cold-*")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(xdgDir) })
	}
	withRexRunUserDir(t, "")
	withEnviron(t, []string{
		"XDG_RUNTIME_DIR=" + xdgDir,
		"XDG_STATE_HOME=" + filepath.Join(xdgDir, "state"),
		"HOME=" + filepath.Join(xdgDir, "home"),
	})
	return xdgDir, filepath.Join(xdgDir, "rex", "server.sock")
}

// TestRexEnsureSocket covers socket reuse, explicit REX_SERVER suppression,
// and direct cold-start via `rex server start`.
func TestRexEnsureSocket(t *testing.T) {
	wantDirectCmd := []string{"rex", "server", "start"}

	t.Run("existing socket runs no command", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("rex Unix domain socket server requires Unix")
		}
		_, sockPath := newColdRexEnv(t)
		_ = newFakeRexServerAt(t, sockPath)
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		got, err := rexSockets.ensureSocket(context.Background())
		if err != nil || got != sockPath {
			t.Fatalf("rexSockets.ensureSocket = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
	})

	t.Run("explicit REX_SERVER does not autostart", func(t *testing.T) {
		withRexRunUserDir(t, "")
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command with REX_SERVER set: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		// Non-local / unparseable REX_SERVER returns error without starting.
		withEnviron(t, []string{"REX_SERVER=ssh://example/rex.sock"})
		if got, err := rexSockets.ensureSocket(context.Background()); err == nil || got != "" {
			t.Fatalf("rexSockets.ensureSocket(remote) = (%q, %v), want error", got, err)
		}

		// Explicit missing unix socket path returns the path without starting.
		if runtime.GOOS == "windows" {
			t.Skip("unix:// socket URLs are not supported on windows")
		}
		missing := filepath.Join(t.TempDir(), "missing.sock")
		withEnviron(t, []string{"REX_SERVER=unix://" + missing})
		if got, err := rexSockets.ensureSocket(context.Background()); err != nil || got != missing {
			t.Fatalf("rexSockets.ensureSocket(missing unix) = (%q, %v), want (%q, nil)", got, err, missing)
		}
	})

	t.Run("cold-starts via rex server start", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("rex Unix domain socket server requires Unix")
		}
		_, sockPath := newColdRexEnv(t)
		var cmds [][]string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			_ = newFakeRexServerAt(t, sockPath)
			return nil, nil
		})

		got, err := rexSockets.ensureSocket(context.Background())
		if err != nil || got != sockPath {
			t.Fatalf("rexSockets.ensureSocket = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
		if !reflect.DeepEqual(cmds, [][]string{wantDirectCmd}) {
			t.Fatalf("commands = %#v, want %#v", cmds, [][]string{wantDirectCmd})
		}
	})

	t.Run("returns error when rex server start fails", func(t *testing.T) {
		newColdRexEnv(t)
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			return nil, errors.New("start failed")
		})

		if got, err := rexSockets.ensureSocket(context.Background()); err == nil || got != "" {
			t.Fatalf("rexSockets.ensureSocket = (%q, %v), want error", got, err)
		}
	})
}

func setupColdStartRex(t *testing.T, onStart func(*muxertest.FakeRexServer)) func() *muxertest.FakeRexServer {
	t.Helper()
	_, sockPath := newColdRexEnv(t)
	var (
		fs   *muxertest.FakeRexServer
		cmds [][]string
	)
	withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
		cmds = append(cmds, append([]string{name}, args...))
		fs = newFakeRexServerAt(t, sockPath)
		if onStart != nil {
			onStart(fs)
		}
		return nil, nil
	})
	return func() *muxertest.FakeRexServer {
		t.Helper()
		if !reflect.DeepEqual(cmds, [][]string{{"rex", "server", "start"}}) {
			t.Fatalf("commands = %#v, want [[rex server start]]", cmds)
		}
		if fs == nil {
			t.Fatal("fake server was not started")
		}
		return fs
	}
}

// TestRexColdStartEnsureAttachAndNewTab verifies that cold-starting rex uses
// rexSockets.ensureSocket (`rex server start`) instead of `rex new`, preserving
// restored sessions without spawning an extra one while still creating a block
// on an empty server or via NewTab.
func TestRexColdStartEnsureAttachAndNewTab(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("rex Unix domain socket server requires Unix")
	}
	t.Run("EnsureAttachUnit preserves restored blocks without creating extra session", func(t *testing.T) {
		assertStarted := setupColdStartRex(t, func(fs *muxertest.FakeRexServer) {
			fs.AddSession(&muxertest.FakeRexSession{
				SessionID: "session:restored",
				Label:     "restored",
				Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:restored-1", Label: "shell"}},
			})
		})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "rex attach"})
		if err != nil || got != "" {
			t.Fatalf("EnsureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		fs := assertStarted()
		if c := findRexCall(fs, "session.create"); c != nil {
			t.Errorf("unexpected create RPC %s on restored server", c.Method)
		}
		if c := findRexCall(fs, "session.new_window"); c != nil {
			t.Errorf("unexpected create RPC %s on restored server", c.Method)
		}
	})

	t.Run("EnsureAttachUnit creates one session when cold-started server is empty", func(t *testing.T) {
		assertStarted := setupColdStartRex(t, nil)

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "rex attach"})
		if err != nil || got != "" {
			t.Fatalf("EnsureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		fs := assertStarted()
		if findRexCall(fs, "session.create") == nil {
			t.Errorf("expected session.create on empty server; calls=%v", fs.RecordedCalls())
		}
	})

	t.Run("NewTab cold-starts server via rexSockets.ensureSocket and creates tab via rexHub", func(t *testing.T) {
		workDir := t.TempDir()
		assertStarted := setupColdStartRex(t, func(fs *muxertest.FakeRexServer) {
			fs.SetNewBlockIDs("block:cold-1")
		})

		got, err := (rexMuxer{}).NewTab(context.Background(), Query{Shell: "rex attach"}, NewTabOpts{
			Cwd:     workDir,
			Harness: "claude",
		})
		if err != nil || got != "block:cold-1" {
			t.Fatalf("NewTab = (%q, %v), want (block:cold-1, nil)", got, err)
		}
		fs := assertStarted()
		if findRexCall(fs, "session.create") == nil {
			t.Errorf("expected session.create via rexHub; calls=%v", fs.RecordedCalls())
		}
	})
}

// createStaleUnixSocket binds a real Unix domain socket at sockPath and closes
// the listener without unlinking, leaving a genuine stale socket inode on disk
// that returns ECONNREFUSED on dial.
func createStaleUnixSocket(t *testing.T, sockPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(sockPath), err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen(unix, %s): %v", sockPath, err)
	}
	if uln, ok := ln.(*net.UnixListener); ok {
		uln.SetUnlinkOnClose(false)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("close unix listener %s: %v", sockPath, err)
	}
	info, err := os.Lstat(sockPath)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("expected stale socket inode at %s, got info=%v err=%v", sockPath, info, err)
	}
}

func TestRexStaleSocketRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("rex Unix domain socket server requires Unix")
	}

	t.Run("EnsureAttachUnit recovers from stale auto-discovered socket", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		createStaleUnixSocket(t, sockPath)

		var (
			fs   *muxertest.FakeRexServer
			cmds [][]string
		)
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("stale socket %s still present before rex server start (err=%v)", sockPath, err)
			}
			fs = newFakeRexServerAt(t, sockPath)
			return nil, nil
		})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "rex attach"})
		if err != nil || got != "" {
			t.Fatalf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		if !reflect.DeepEqual(cmds, [][]string{{"rex", "server", "start"}}) {
			t.Fatalf("commands = %#v, want [[rex server start]]", cmds)
		}
		if fs == nil || findRexCall(fs, "session.create") == nil {
			t.Fatalf("expected session.create on recovered server; fs=%v", fs)
		}
	})

	t.Run("NewTab recovers from stale auto-discovered socket", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		createStaleUnixSocket(t, sockPath)
		workDir := t.TempDir()

		var (
			fs   *muxertest.FakeRexServer
			cmds [][]string
		)
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("stale socket %s still present before rex server start (err=%v)", sockPath, err)
			}
			fs = newFakeRexServerAt(t, sockPath)
			fs.SetNewBlockIDs("block:recovered-1")
			return nil, nil
		})

		got, err := (rexMuxer{}).NewTab(context.Background(), Query{Shell: "rex attach"}, NewTabOpts{
			Cwd: workDir,
		})
		if err != nil || got != "block:recovered-1" {
			t.Fatalf("NewTab = (%q, %v), want (block:recovered-1, nil)", got, err)
		}
		if !reflect.DeepEqual(cmds, [][]string{{"rex", "server", "start"}}) {
			t.Fatalf("commands = %#v, want [[rex server start]]", cmds)
		}
		if fs == nil || findRexCall(fs, "session.create") == nil {
			t.Fatalf("expected session.create on recovered server; fs=%v", fs)
		}
	})

	t.Run("stale earlier candidate falls through to live later candidate without autostart", func(t *testing.T) {
		xdgDir, staleSock := newColdRexEnv(t)
		liveSock := filepath.Join(xdgDir, "state", "rex", "server.sock")
		fs := newFakeRexServerAt(t, liveSock)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:live",
			Label:     "default",
			Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:live-1", Label: "shell"}},
		})
		fs.SetNewBlockIDs("block:live-2")

		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command when later candidate is live: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		// Tabs removes stale candidate #1 and connects to live candidate #2.
		createStaleUnixSocket(t, staleSock)
		tabs, _, err := (rexMuxer{}).Tabs(context.Background(), Query{Shell: "rex attach"})
		if err != nil {
			t.Fatalf("Tabs: %v", err)
		}
		if len(tabs) != 1 || tabs[0].ID != "block:live-1" {
			t.Fatalf("Tabs = %+v, want [block:live-1]", tabs)
		}
		if _, err := os.Lstat(staleSock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale candidate %s to be removed, err=%v", staleSock, err)
		}

		// NewTab also falls through stale candidate #1 to live candidate #2 without autostart.
		createStaleUnixSocket(t, staleSock)
		got, err := (rexMuxer{}).NewTab(context.Background(), Query{Shell: "rex attach"}, NewTabOpts{})
		if err != nil || got != "block:live-2" {
			t.Fatalf("NewTab = (%q, %v), want (block:live-2, nil)", got, err)
		}
		if _, err := os.Lstat(staleSock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale candidate %s to be removed, err=%v", staleSock, err)
		}

		// Source also falls through stale candidate #1 to live candidate #2.
		createStaleUnixSocket(t, staleSock)
		stream, err := (rexMuxer{}).Source(context.Background(), Query{Shell: "rex attach"}, "block:live-1")
		if err != nil {
			t.Fatalf("Source: %v", err)
		}
		_ = stream.Close()
		if _, err := os.Lstat(staleSock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale candidate %s to be removed, err=%v", staleSock, err)
		}
	})

	t.Run("multiple stale candidates cleaned before single rex server start", func(t *testing.T) {
		xdgDir, firstSock := newColdRexEnv(t)
		secondSock := filepath.Join(xdgDir, "state", "rex", "server.sock")
		createStaleUnixSocket(t, firstSock)
		createStaleUnixSocket(t, secondSock)

		var cmds [][]string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			if _, err := os.Lstat(firstSock); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("first stale socket %s still present before start (err=%v)", firstSock, err)
			}
			if _, err := os.Lstat(secondSock); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("second stale socket %s still present before start (err=%v)", secondSock, err)
			}
			fs := newFakeRexServerAt(t, firstSock)
			fs.SetNewBlockIDs("block:fresh-1")
			return nil, nil
		})

		got, err := (rexMuxer{}).NewTab(context.Background(), Query{Shell: "rex attach"}, NewTabOpts{})
		if err != nil || got != "block:fresh-1" {
			t.Fatalf("NewTab = (%q, %v), want (block:fresh-1, nil)", got, err)
		}
		if !reflect.DeepEqual(cmds, [][]string{{"rex", "server", "start"}}) {
			t.Fatalf("commands = %#v, want [[rex server start]]", cmds)
		}
	})

	t.Run("explicit REX_SERVER stale socket is never unlinked or autostarted", func(t *testing.T) {
		xdgDir, _ := newColdRexEnv(t)
		deadSock := filepath.Join(xdgDir, "explicit.sock")
		createStaleUnixSocket(t, deadSock)

		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command with explicit REX_SERVER: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		for _, envVal := range []string{"unix://" + deadSock, deadSock} {
			withEnviron(t, []string{"REX_SERVER=" + envVal})

			if _, err := (rexMuxer{}).NewTab(context.Background(), Query{Shell: "rex attach"}, NewTabOpts{}); !errors.Is(err, syscall.ECONNREFUSED) {
				t.Fatalf("NewTab(REX_SERVER=%q) err = %v, want ECONNREFUSED", envVal, err)
			}
			if _, _, err := (rexMuxer{}).Tabs(context.Background(), Query{Shell: "rex attach"}); !errors.Is(err, syscall.ECONNREFUSED) {
				t.Fatalf("Tabs(REX_SERVER=%q) err = %v, want ECONNREFUSED", envVal, err)
			}
			if got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "rex attach"}); err != nil || got != "" {
				t.Fatalf("ensureAttachUnit(REX_SERVER=%q) = (%q, %v), want (\"\", nil)", envVal, got, err)
			}
			info, err := os.Lstat(deadSock)
			if err != nil || info.Mode()&os.ModeSocket == 0 {
				t.Fatalf("explicit REX_SERVER socket %s was modified/removed: info=%v err=%v", deadSock, info, err)
			}
		}
	})

	t.Run("symlink to stale socket is never unlinked", func(t *testing.T) {
		xdgDir, linkPath := newColdRexEnv(t)
		targetSock := filepath.Join(xdgDir, "elsewhere", "dead.sock")
		createStaleUnixSocket(t, targetSock)
		if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.Symlink(targetSock, linkPath); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command for Tabs: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		if _, _, err := (rexMuxer{}).Tabs(context.Background(), Query{Shell: "rex attach"}); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("Tabs(symlink) err = %v, want ECONNREFUSED", err)
		}
		if linfo, err := os.Lstat(linkPath); err != nil || linfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink %s was modified/removed: info=%v err=%v", linkPath, linfo, err)
		}
		if tinfo, err := os.Lstat(targetSock); err != nil || tinfo.Mode()&os.ModeSocket == 0 {
			t.Fatalf("symlink target %s was modified/removed: info=%v err=%v", targetSock, tinfo, err)
		}
	})

	t.Run("no infinite loop when rex server start still leaves refusing socket", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		createStaleUnixSocket(t, sockPath)

		var starts atomic.Int32
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			starts.Add(1)
			// Simulate rex server start succeeding yet leaving another dead socket.
			createStaleUnixSocket(t, sockPath)
			return nil, nil
		})

		_, err := (rexMuxer{}).NewTab(context.Background(), Query{Shell: "rex attach"}, NewTabOpts{})
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("NewTab err = %v, want ECONNREFUSED", err)
		}
		if got := starts.Load(); got != 1 {
			t.Fatalf("rex server start count = %d, want 1", got)
		}
	})

	t.Run("no infinite loop when rex server start fails", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		createStaleUnixSocket(t, sockPath)

		var starts atomic.Int32
		startErr := errors.New("rex start failed")
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			starts.Add(1)
			return nil, startErr
		})

		_, err := (rexMuxer{}).NewTab(context.Background(), Query{Shell: "rex attach"}, NewTabOpts{})
		if !errors.Is(err, startErr) {
			t.Fatalf("NewTab err = %v, want %v", err, startErr)
		}
		if got := starts.Load(); got != 1 {
			t.Fatalf("rex server start count = %d, want 1", got)
		}
	})

	t.Run("concurrent stale socket recovery serializes single start", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		createStaleUnixSocket(t, sockPath)

		var starts atomic.Int32
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			starts.Add(1)
			_ = newFakeRexServerAt(t, sockPath)
			return nil, nil
		})

		const workers = 6
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				id, err := (rexMuxer{}).NewTab(context.Background(), Query{Shell: "rex attach"}, NewTabOpts{})
				if err != nil {
					errs <- err
					return
				}
				if id == "" {
					errs <- errors.New("empty block id")
					return
				}
				errs <- nil
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent NewTab failed: %v", err)
			}
		}
		if got := starts.Load(); got != 1 {
			t.Fatalf("rex server start count = %d, want 1", got)
		}
	})

	t.Run("steady-state live server performs no extra probe dials", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		fs := newFakeRexServerAt(t, sockPath)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:steady",
			Label:     "default",
			Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:steady-1", Label: "shell"}},
		})
		fs.SetNewBlockIDs("block:steady-2")

		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command on live server: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		if got, err := rexSockets.ensureSocket(context.Background()); err != nil || got != sockPath {
			t.Fatalf("rexSockets.ensureSocket = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
		if n := fs.AcceptedConns(); n != 0 {
			t.Fatalf("AcceptedConns after rexSockets.ensureSocket = %d, want 0 (no probe dial)", n)
		}

		for i := range 5 {
			tabs, _, err := (rexMuxer{}).Tabs(context.Background(), Query{Shell: "rex attach"})
			if err != nil || len(tabs) != 1 {
				t.Fatalf("Tabs[%d] = (%v, %v), want 1 tab", i, tabs, err)
			}
		}
		if n := fs.AcceptedConns(); n != 1 {
			t.Fatalf("AcceptedConns after 5 Tabs calls = %d, want 1 (single persistent hub, zero probe dials)", n)
		}

		if got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "rex attach"}); err != nil || got != "" {
			t.Fatalf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		if got, err := (rexMuxer{}).NewTab(context.Background(), Query{Shell: "rex attach"}, NewTabOpts{}); err != nil || got != "block:steady-2" {
			t.Fatalf("NewTab = (%q, %v), want (block:steady-2, nil)", got, err)
		}
		if n := fs.AcceptedConns(); n != 1 {
			t.Fatalf("AcceptedConns after EnsureAttachUnit+NewTab = %d, want 1", n)
		}

		stream, err := (rexMuxer{}).Source(context.Background(), Query{Shell: "rex attach"}, "block:steady-1")
		if err != nil {
			t.Fatalf("Source: %v", err)
		}
		_ = stream.Close()
		if n := fs.AcceptedConns(); n != 3 {
			t.Fatalf("AcceptedConns after Source = %d, want 3 (1 hub + 1 control + 1 data, zero probe dials)", n)
		}
	})
}

// ── Bare terminal reports (folded from rex_report_test.go) ──────────────────

func TestIsBareTerminalReport(t *testing.T) {
	t.Parallel()
	reports := []string{
		"\x1b[I", "\x1b[O", "\x1b[?62;4;22c", "\x1b[>1;95;0c", "\x1b[>0;10;1q",
		"\x1b[?2026;1$y", "\x1b[?2026;2$y", "\x1b[?1;2u", "\x1b[12;40R",
		"\x1b[8;40;120t", "\x1b[4;800;1200t", "\x1b[0n",
		"\x1b]11;rgb:1616/1616/1616\x07", "\x1b]10;rgb:dddd/dddd/dddd\x1b\\",
		"\x1b[?62;4;22c\x1b[I\x1b[0n",
	}
	for _, p := range reports {
		if !isBareTerminalReport([]byte(p)) {
			t.Errorf("isBareTerminalReport(%q) = false, want true", p)
		}
	}
	inputs := []string{
		"a", "\r", "ls\r", "\x04", "\x1b[A", "\x1b[1;5C", "\x1b[3~", "\x1bOP",
		"\x1bx", "\x1b[200~hello\x1b[201~", "\x1b[<35;10;5M", "\x1b[?62;4;22ck",
		"\x1b", "\x1b[", "\x1b[?62", "",
	}
	for _, p := range inputs {
		if isBareTerminalReport([]byte(p)) {
			t.Errorf("isBareTerminalReport(%q) = true, want false", p)
		}
	}
}

func TestRexStreamReportWriteDoesNotClaimOwnership(t *testing.T) {
	t.Parallel()
	const nonce uint64 = 5150
	fs, stream, _ := openFakeRexStream(t,
		&muxertest.FakeRexBlock{Owner: "client:desktop"},
		nonce, rexResizeAPC(nonce, 120, 40, "client:desktop"))

	if stream.isOwning() {
		t.Fatal("owning = true while client:desktop owns block:1, want false")
	}

	// A size report is forwarded, but must not claim ownership.
	fs.ClearCalls()
	if _, err := stream.Write([]byte("\x1b[8;40;120t")); err != nil {
		t.Fatalf("report Write: %v", err)
	}
	calls := fs.RecordedCalls()
	assertNoRexMethod(t, calls, "session.own_block")
	if findRexCall(fs, "com.superlogical.terminal.write") == nil {
		t.Fatalf("report write was not forwarded; calls=%v", calls)
	}
	if stream.isOwning() {
		t.Fatal("owning = true after a report write, want false")
	}

	// Real input still claims ownership.
	fs.ClearCalls()
	if _, err := stream.Write([]byte("ls\r")); err != nil {
		t.Fatalf("input Write: %v", err)
	}
	assertRexCallOrder(t, fs.RecordedCalls(), "own_take", "com.superlogical.terminal.write")
}

func TestRexHubRefreshSessionConcurrentBlockEventsRace(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:race",
		Label:     "race",
		Revision:  1,
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:1", Label: "shell-1", CreatorName: rexTerminalCreator},
			{BlockID: "block:2", Label: "shell-2", CreatorName: rexTerminalCreator},
		},
	})

	ctx := context.Background()
	hub := rexHubFor(fs.SockPath)
	hc, err := hub.ensureConnected(ctx)
	if err != nil {
		t.Fatalf("ensureConnected: %v", err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Tight storm of all block_event mutations on existing blocks in the session.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			bid := "block:1"
			if i%2 == 1 {
				bid = "block:2"
			}
			recID := fmt.Sprintf("rec-%d", i%8)
			hc.handleBlockEvent(bid, "program_status_changed", json.RawMessage(fmt.Sprintf(
				`{"id":%q,"record":{"state":"working","msg":"iter %d","progress":%d}}`,
				recID, i, i%101,
			)))
			hc.handleBlockEvent(bid, "title_changed", json.RawMessage(fmt.Sprintf(
				`{"title":"title-%d","owner":{"kind":"program"}}`, i,
			)))
			hc.handleBlockEvent(bid, "process_changed", json.RawMessage(fmt.Sprintf(
				`{"foreground":{"name":"proc-%d","cwd":"/tmp"}}`, i,
			)))
			hc.handleBlockEvent(bid, "pwd_changed", json.RawMessage(fmt.Sprintf(
				`{"pwd":"file://host/tmp/dir-%d"}`, i,
			)))
			hc.handleBlockEvent(bid, "program_status_removed", json.RawMessage(fmt.Sprintf(
				`{"ids":[%q]}`, fmt.Sprintf("rec-%d", (i+4)%8),
			)))
		}
	}()

	const refreshes = 30
	for i := 0; i < refreshes; i++ {
		if err := hub.refreshSession(ctx, hc.ctrl, "session:race", ""); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("refreshSession #%d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()

	tabs, _, err := hub.Tabs(ctx, Query{})
	if err != nil {
		t.Fatalf("Tabs: %v", err)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}
}

func TestRexHubRefreshSessionMidRPCPreservationAndRevisionGuard(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Label:     "main",
		Revision:  2,
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:keep", Label: "shell-old", WindowLabel: "win-old", CreatorName: rexTerminalCreator},
			{BlockID: "block:gone", Label: "ephemeral", WindowLabel: "win-gone", CreatorName: rexTerminalCreator},
		},
	})

	ctx := context.Background()
	hub := rexHubFor(fs.SockPath)
	hc, err := hub.ensureConnected(ctx)
	if err != nil {
		t.Fatalf("ensureConnected: %v", err)
	}
	fs.ClearCalls()

	inViewRPC := make(chan struct{})
	releaseViewRPC := make(chan struct{})
	fs.SetRPCHook(func(_, method string, payload map[string]any) (bool, any, any) {
		switch method {
		case "session.view":
			close(inViewRPC)
			<-releaseViewRPC
			return true, map[string]any{
				"revision":   3,
				"session_id": "session:1",
				"label":      "main-renamed",
				"windows": []any{
					map[string]any{
						"window_id": "window:1",
						"label":     "win-new",
						"layers": []any{map[string]any{
							"blocks": []any{
								map[string]any{"block_id": "block:keep", "label": "shell-new", "creator_name": rexTerminalCreator},
								map[string]any{"block_id": "block:gone", "label": "ephemeral", "creator_name": rexTerminalCreator},
								map[string]any{"block_id": "block:fresh", "label": "fresh", "creator_name": rexTerminalCreator},
							},
						}},
					},
				},
			}, nil
		case "com.superlogical.terminal.title":
			if payload["block_id"] == "block:fresh" {
				return true, map[string]any{"title": "fresh-title"}, nil
			}
		case "com.superlogical.terminal.process":
			if payload["block_id"] == "block:fresh" {
				return true, map[string]any{}, nil
			}
		case "com.superlogical.terminal.program_status":
			if payload["block_id"] == "block:fresh" {
				return true, map[string]any{"records": []any{}}, nil
			}
		}
		return false, nil, nil
	})

	refreshErr := make(chan error, 1)
	go func() {
		refreshErr <- hub.refreshSession(ctx, hc.ctrl, "session:1", "")
	}()

	select {
	case <-inViewRPC:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for session.view RPC")
	}

	// Mutate block:keep and remove block:gone while session.view is in flight.
	hc.handleBlockEvent("block:keep", "title_changed", json.RawMessage(`{"title":"mid-rpc-title"}`))
	hc.handleBlockEvent("block:keep", "program_status_changed", json.RawMessage(
		`{"id":"agent","record":{"state":"working","msg":"building"}}`,
	))
	hub.removeBlock("block:gone")

	close(releaseViewRPC)
	if err := <-refreshErr; err != nil {
		t.Fatalf("refreshSession: %v", err)
	}

	// Known blocks must NOT re-fetch metadata; only block:fresh should.
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.title" ||
			c.Method == "com.superlogical.terminal.process" ||
			c.Method == "com.superlogical.terminal.program_status" {
			if bid, _ := c.Payload["block_id"].(string); bid != "block:fresh" {
				t.Errorf("unexpected metadata RPC %s for known block %q", c.Method, bid)
			}
		}
	}

	hub.mu.Lock()
	hs := hub.sessionMap["session:1"]
	keep := hub.blocks["block:keep"]
	_, goneExists := hub.blocks["block:gone"]
	fresh := hub.blocks["block:fresh"]
	var keepTitle, keepLabel, keepWinLabel, keepStatusState, keepStatusMsg, freshTitle, sessLabel string
	var sessRev int64
	var blockCount int
	if hs != nil {
		sessLabel = hs.label
		sessRev = hs.revision
		blockCount = len(hs.blocks)
	}
	if keep != nil {
		keepTitle = keep.title
		keepLabel = keep.label
		keepWinLabel = keep.windowLabel
		if rec, ok := keep.records["agent"]; ok {
			keepStatusState = rec.State
			keepStatusMsg = rec.Msg
		}
	}
	if fresh != nil {
		freshTitle = fresh.title
	}
	hub.mu.Unlock()

	if goneExists {
		t.Fatal("removed block:gone was resurrected by in-flight refreshSession")
	}
	if blockCount != 2 {
		t.Fatalf("session block count = %d, want 2 (block:keep + block:fresh)", blockCount)
	}
	if sessLabel != "main-renamed" || sessRev != 3 {
		t.Errorf("session = (label=%q, rev=%d), want (main-renamed, 3)", sessLabel, sessRev)
	}
	if keepTitle != "mid-rpc-title" {
		t.Errorf("block:keep title = %q, want mid-rpc-title", keepTitle)
	}
	if keepStatusState != "working" || keepStatusMsg != "building" {
		t.Errorf("block:keep status = (%q, %q), want (working, building)", keepStatusState, keepStatusMsg)
	}
	if keepLabel != "shell-new" || keepWinLabel != "win-new" {
		t.Errorf("block:keep labels = (%q, %q), want (shell-new, win-new)", keepLabel, keepWinLabel)
	}
	if freshTitle != "fresh-title" {
		t.Errorf("block:fresh title = %q, want fresh-title", freshTitle)
	}

	// A stale older revision from refreshSession must not overwrite revision 3.
	fs.SetRPCHook(func(_, method string, _ map[string]any) (bool, any, any) {
		if method == "session.view" {
			return true, map[string]any{
				"revision":   2,
				"session_id": "session:1",
				"label":      "stale-label",
				"windows": []any{
					map[string]any{
						"window_id": "window:1",
						"label":     "win-stale",
						"layers": []any{map[string]any{
							"blocks": []any{
								map[string]any{"block_id": "block:keep", "label": "shell-stale", "creator_name": rexTerminalCreator},
							},
						}},
					},
				},
			}, nil
		}
		return false, nil, nil
	})

	if err := hub.refreshSession(ctx, hc.ctrl, "session:1", ""); err != nil {
		t.Fatalf("stale refreshSession: %v", err)
	}

	hub.mu.Lock()
	hs = hub.sessionMap["session:1"]
	keep = hub.blocks["block:keep"]
	gotRev := hs.revision
	gotSessLabel := hs.label
	gotKeepLabel := keep.label
	gotBlockCount := len(hs.blocks)
	hub.mu.Unlock()

	if gotRev != 3 || gotSessLabel != "main-renamed" || gotKeepLabel != "shell-new" || gotBlockCount != 2 {
		t.Errorf("stale revision overwrote state: rev=%d label=%q keepLabel=%q blocks=%d",
			gotRev, gotSessLabel, gotKeepLabel, gotBlockCount)
	}
}
