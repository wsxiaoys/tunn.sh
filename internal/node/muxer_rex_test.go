package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// readRexFixture reads a verbatim CLI capture from testdata/rex/.
// Fixtures were captured against real rex 1.0.1:
//   - rex_do_snapshot.json: `rex do -e "<script>" --json`
//   - rex_ls.json:          `rex ls --json`
//   - rex_block_ls.json:    `rex block ls -s <session> --json`
func readRexFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "rex", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

// withEnviron replaces environ for the duration of the test.
func withEnviron(t *testing.T, env []string) {
	t.Helper()
	prev := environ
	environ = func() []string { return env }
	t.Cleanup(func() { environ = prev })
}

// TestRexProviderRegistry pins rex's registration as a speak-a-core provider,
// its AttachCmd (intercepted via protoSource), and its nesting-env stripping.
func TestRexProviderRegistry(t *testing.T) {
	var found *muxProvider
	for i := range muxers {
		if muxers[i].Name() == "rex" {
			found = &muxers[i]
			break
		}
	}
	if found == nil {
		t.Fatal("rex provider not registered in muxers")
	}
	if found.kind != kindSpeakCore {
		t.Errorf("rex kind = %q, want %q", found.kind, kindSpeakCore)
	}
	if got := found.AttachCmd(); got != "rex attach" {
		t.Errorf("rex AttachCmd = %q, want %q", got, "rex attach")
	}
	if asProtoSource(*found) == nil {
		t.Error("rexMuxer does not implement protoSource")
	}
	if got := found.ChildEnv(); got != nil {
		t.Errorf("rex ChildEnv = %v, want nil", got)
	}
	if got := found.Cwd(context.Background(), muxQuery{}); got != "" {
		t.Errorf("rex Cwd = %q, want empty", got)
	}
	for _, k := range []string{"REX_SERVER", "REX_BLOCK", "REX_ANYTHING"} {
		if !found.StripEnv(k) || !nestingEnv(k) {
			t.Errorf("nestingEnv/StripEnv(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"PATH", "HOME", "HC_SCOPE"} {
		if found.StripEnv(k) {
			t.Errorf("rex.StripEnv(%q) = true, want false", k)
		}
	}
}

// TestRexTabsFixtures drives rexMuxer.Tabs with the verbatim rex 1.0.1
// `rex do -e "<script>" --json` capture (rex_do_snapshot.json). It proves the
// runner is invoked exactly once and verifies flat block listing (empty
// Workspace), title from label, Active following q.unit, and OSC 7501 status
// decoding (state, kind, msg).
func TestRexTabsFixtures(t *testing.T) {
	snapBytes := readRexFixture(t, "rex_do_snapshot.json")

	calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
		if name == "rex" && len(args) >= 4 && args[0] == "do" && args[1] == "-e" && args[len(args)-1] == "--json" {
			return snapBytes, nil
		}
		t.Errorf("unexpected command: %s %v", name, args)
		return nil, errors.New("unexpected command")
	})

	const workerID = "block:01a246b0-2f0d-7f1e-8452-29cc9f5e1fe9"
	tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{unit: workerID})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("runner called %d times, want 1", len(*calls))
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
			status: &AgentStatus{State: "working", Kind: "", Msg: "Syncing files"},
		},
		{
			id:     "block:01a246b0-2eca-705d-aac4-8b508feae7b8",
			label:  "blocked",
			active: false,
			status: &AgentStatus{State: "blocked", Kind: "permission", Msg: "approve Write: /tmp/rex-fixture.txt"},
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
		if tab.Workspace != "" {
			t.Errorf("tab[%d].Workspace = %q, want empty", i, tab.Workspace)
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
}

// TestRexTabsFallbacks verifies `rex do` error propagation, empty Lua table
// (`{}`) and `null` session/block lists, and empty/absent record lists.
func TestRexTabsFallbacks(t *testing.T) {
	t.Run("rex do failure returns error", func(t *testing.T) {
		withRun(t, func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("rex server down")
		})
		if _, _, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{}); err == nil {
			t.Fatal("Tabs succeeded on rex do failure, want error")
		}
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty sessions object", `{"sessions":{}}`},
		{"null sessions", `{"sessions":null}`},
		{"zero blocks object", `{"sessions":[{"session_id":"s","blocks":{}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withRun(t, func(context.Context, string, ...string) ([]byte, error) {
				return []byte(tc.body), nil
			})
			tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
			if err != nil || tabs != nil || cwd != "" {
				t.Errorf("Tabs(%s) = (%+v, %q, %v), want (nil, \"\", nil)", tc.name, tabs, cwd, err)
			}
		})
	}

	t.Run("empty and absent records yield nil status", func(t *testing.T) {
		withRun(t, func(context.Context, string, ...string) ([]byte, error) {
			return []byte(`{"sessions":[{"session_id":"s","blocks":[` +
				`{"block_id":"b1","label":"empty","records":{}},` +
				`{"block_id":"b2","label":"absent"}` +
				`]}]}`), nil
		})
		tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
		if err != nil || cwd != "" || len(tabs) != 2 {
			t.Fatalf("Tabs = (%+v, %q, %v), want 2 tabs with no error", tabs, cwd, err)
		}
		for i, tab := range tabs {
			if tab.Status != nil {
				t.Errorf("tab[%d].Status = %+v, want nil", i, tab.Status)
			}
		}
	})
}

// TestRexHostEnvRecognition verifies activeMuxer recognises rex via its host
// environment markers (REX_SERVER / REX_BLOCK) and returns nil otherwise.
func TestRexHostEnvRecognition(t *testing.T) {
	ctx := context.Background()

	for _, env := range [][]string{
		{"PATH=/usr/bin", "REX_SERVER=unix:///tmp/rex.sock"},
		{"PATH=/usr/bin", "REX_BLOCK=block:123"},
		{"REX_SERVER=unix:///tmp/rex.sock", "REX_BLOCK=block:123"},
	} {
		withEnviron(t, env)
		m := activeMuxer(ctx, muxQuery{})
		if m == nil || m.Name() != "rex" {
			t.Errorf("activeMuxer(env=%v) = %v, want rex", env, m)
		}
	}

	for _, env := range [][]string{
		nil,
		{},
		{"PATH=/usr/bin", "HOME=/home/user", "HC_SCOPE=default"},
		// Review finding 2: empty env marker values must not trigger rex.
		{"PATH=/usr/bin", "REX_SERVER="},
		{"PATH=/usr/bin", "REX_BLOCK="},
		{"REX_SERVER=", "REX_BLOCK="},
	} {
		withEnviron(t, env)
		if m := activeMuxer(ctx, muxQuery{}); m != nil {
			t.Errorf("activeMuxer(env=%v) = %v, want nil", env, m)
		}
	}
}

// TestRexSnapshotFoldsAllRecords verifies that Tabs folds across ALL records on
// a block using higherStatus so a later blocked record is never hidden behind
// an earlier lower-priority record.
func TestRexSnapshotFoldsAllRecords(t *testing.T) {
	withRun(t, func(context.Context, string, ...string) ([]byte, error) {
		return []byte(`{"sessions":[{"session_id":"session:1","blocks":[{"block_id":"block:1","label":"agent","records":[
			{"state":"working","msg":"Compiling"},
			{"state":"blocked","kind":"permission","msg":"Allow rm -rf?"}
		]}]}]}`), nil
	})
	tabs, _, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
	if err != nil || len(tabs) != 1 {
		t.Fatalf("Tabs = (%+v, %v), want 1 tab", tabs, err)
	}
	want := AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow rm -rf?"}
	if tabs[0].Status == nil || *tabs[0].Status != want {
		t.Fatalf("Status = %+v, want %+v", tabs[0].Status, want)
	}
}

// TestRexTabsDeterministic verifies that consecutive Tabs calls on the same
// snapshot produce identical tabs and identical observer agent snapshots, so
// unchanged polls publish nothing new.
func TestRexTabsDeterministic(t *testing.T) {
	snapBytes := readRexFixture(t, "rex_do_snapshot.json")
	withRun(t, func(context.Context, string, ...string) ([]byte, error) {
		return snapBytes, nil
	})

	tabs1, _, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
	if err != nil {
		t.Fatalf("first Tabs err = %v", err)
	}
	tabs2, _, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
	if err != nil {
		t.Fatalf("second Tabs err = %v", err)
	}
	if !reflect.DeepEqual(tabs1, tabs2) {
		t.Fatalf("consecutive Tabs differ:\n  1: %+v\n  2: %+v", tabs1, tabs2)
	}

	obs := newAgentObserver("rex attach", nil, nil)
	now := time.Date(2026, 12, 5, 14, 51, 21, 0, time.UTC)
	obs.now = func() time.Time { return now }
	snap1 := obs.buildSnapshot(tabs1)
	now = now.Add(3 * time.Second)
	snap2 := obs.buildSnapshot(tabs2)
	if !slices.Equal(snap1, snap2) {
		t.Fatalf("consecutive snapshots differ:\n  1: %+v\n  2: %+v", snap1, snap2)
	}
}

// TestRexSampleBudget verifies that only rex declares a custom sampleBudgeter
// capability (> stateTimeout and <= rex's 10s CLI timeout) and that
// agentObserver.sampleBudget resolves it per active muxer.
func TestRexSampleBudget(t *testing.T) {
	withEnviron(t, nil)

	for _, p := range muxers {
		_, ok := p.Muxer.(sampleBudgeter)
		if p.Name() == "rex" {
			if !ok {
				t.Error("rexMuxer does not implement sampleBudgeter")
			}
		} else if ok {
			t.Errorf("provider %q unexpectedly implements sampleBudgeter", p.Name())
		}
	}

	if got := muxerSampleBudget(rexMuxer{}); got != rexSampleBudget {
		t.Errorf("muxerSampleBudget(rexMuxer) = %v, want %v", got, rexSampleBudget)
	}
	if rexSampleBudget <= stateTimeout || rexSampleBudget > 10*time.Second {
		t.Errorf("rexSampleBudget = %v, want within (%v, 10s]", rexSampleBudget, stateTimeout)
	}
	if got := muxerSampleBudget(herdrMuxer{}); got != stateTimeout {
		t.Errorf("muxerSampleBudget(herdrMuxer) = %v, want %v", got, stateTimeout)
	}

	ctx := context.Background()
	if got := newAgentObserver("rex attach", nil, nil).sampleBudget(ctx); got != rexSampleBudget {
		t.Errorf("rex observer sampleBudget = %v, want %v", got, rexSampleBudget)
	}
	if got := newAgentObserver("herdr", nil, nil).sampleBudget(ctx); got != stateTimeout {
		t.Errorf("herdr observer sampleBudget = %v, want %v", got, stateTimeout)
	}
}

// TestRexIncludedInShellPicker verifies rex is offered as a --shell row in the
// install picker alongside hc.
func TestRexIncludedInShellPicker(t *testing.T) {
	choices := shellChoices()
	sawRex, sawHC := false, false
	for _, c := range choices {
		if c.label == "rex" {
			sawRex = true
			if c.value != "rex attach" {
				t.Errorf("rex shellChoice value = %q, want %q", c.value, "rex attach")
			}
		}
		if c.label == "hc" {
			sawHC = true
		}
	}
	if !sawRex {
		t.Error("shellChoices() missing rex")
	}
	if !sawHC {
		t.Error("shellChoices() missing hc")
	}
}

// TestRexTabActions verifies SelectTab (identity, no subprocess), session-scoped
// NewTab (`rex window new -s <sess> --json --focus=false [-- cmd]`, returning
// the newly created block ID or falling back to q.unit on unparseable stdout),
// and session-scoped CloseTab (`rex block close -s <sess> <id>`).
func TestRexTabActions(t *testing.T) {
	withEnviron(t, []string{"REX_SERVER=unix:///tmp/rex.sock"})
	newOutputs := []string{
		`{"window_id":"window:1","block_ids":["block:new-1"],"revision":2}`,
		`{"window_id":"window:2","block_ids":["block:new-2"],"revision":3}`,
		`{"window_id":"window:3","block_ids":["block:new-3"],"revision":4}`,
		``, // malformed/empty fallback
	}
	newIdx := 0
	calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
		if name == "rex" && len(args) >= 2 && args[0] == "window" && args[1] == "new" {
			out := newOutputs[newIdx]
			newIdx++
			return []byte(out), nil
		}
		return nil, nil
	})
	ctx := context.Background()
	rex := term{shell: "rex attach -s session:demo", unit: "block:1"}

	// SelectTab is identity and forks nothing.
	next, err := muxerTabAction(ctx, rex, "select", "block:2", "", "")
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if next != "block:2" {
		t.Errorf("select nextUnit = %q, want %q", next, "block:2")
	}
	if len(*calls) != 0 {
		t.Errorf("select forked %v, want no subprocess", *calls)
	}

	// NewTab with empty harness opens a plain shell window and returns its block ID.
	next, err = muxerTabAction(ctx, rex, "new", "", "w1", "")
	if err != nil {
		t.Fatalf("new plain: %v", err)
	}
	if next != "block:new-1" {
		t.Errorf("new plain nextUnit = %q, want %q", next, "block:new-1")
	}

	// NewTab with a harness passes `-- <cmd>` to `rex window new -s <sess> --json --focus=false`
	// and returns the newly created block ID.
	for _, tc := range []struct{ harness, wantUnit string }{
		{"claude", "block:new-2"},
		{"antigravity", "block:new-3"},
	} {
		next, err = muxerTabAction(ctx, rex, "new", "", "ignored", tc.harness)
		if err != nil {
			t.Fatalf("new %s: %v", tc.harness, err)
		}
		if next != tc.wantUnit {
			t.Errorf("new %s nextUnit = %q, want %q", tc.harness, next, tc.wantUnit)
		}
	}

	// NewTab falls back to q.unit when stdout carries no block ID.
	next, err = muxerTabAction(ctx, rex, "new", "", "", "")
	if err != nil {
		t.Fatalf("new fallback: %v", err)
	}
	if next != "block:1" {
		t.Errorf("new fallback nextUnit = %q, want %q", next, "block:1")
	}

	// CloseTab of a non-active block closes it without listing and preserves q.unit.
	next, err = muxerTabAction(ctx, rex, "close", "block:2", "", "")
	if err != nil {
		t.Fatalf("close non-active: %v", err)
	}
	if next != "block:1" {
		t.Errorf("close non-active nextUnit = %q, want %q", next, "block:1")
	}

	// Unknown harness fails before any subprocess is run.
	if _, err := muxerTabAction(ctx, rex, "new", "", "", "gpt"); err == nil {
		t.Error("rex accepted an unknown harness")
	}

	want := []string{
		"rex window new -s session:demo --json --focus=false",
		"rex window new -s session:demo --json --focus=false -- claude",
		"rex window new -s session:demo --json --focus=false -- agy",
		"rex window new -s session:demo --json --focus=false",
		"rex block close -s session:demo block:2",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

// TestRexCloseTabNeighbourSelection verifies CloseTab returns the surviving
// neighbour when closing the active block (including across sessions when no
// -s flag scopes the attach), returns "" when closing the last block, and
// preserves q.unit when closing a non-active block.
func TestRexCloseTabNeighbourSelection(t *testing.T) {
	withEnviron(t, []string{"REX_SERVER=unix:///tmp/rex.sock"})
	ctx := context.Background()

	t.Run("scoped session picks neighbour", func(t *testing.T) {
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "rex" && len(args) >= 4 && args[0] == "block" && args[1] == "ls" {
				return []byte(`{"blocks":[{"block_id":"block:1"},{"block_id":"block:2"},{"block_id":"block:3"}]}`), nil
			}
			return nil, nil
		})
		rex := term{shell: "rex attach -s session:demo", unit: "block:1"}
		next, err := muxerTabAction(ctx, rex, "close", "block:1", "", "")
		if err != nil {
			t.Fatalf("close active: %v", err)
		}
		if next != "block:2" {
			t.Errorf("nextUnit = %q, want %q", next, "block:2")
		}
		want := []string{
			"rex block ls -s session:demo --json",
			"rex block close -s session:demo block:1",
		}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("ran %q, want %q", *calls, want)
		}
	})

	t.Run("closing last block returns empty", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "rex" && len(args) >= 4 && args[0] == "block" && args[1] == "ls" {
				return []byte(`{"blocks":[{"block_id":"block:only"}]}`), nil
			}
			return nil, nil
		})
		rex := term{shell: "rex attach -s session:demo", unit: "block:only"}
		next, err := muxerTabAction(ctx, rex, "close", "block:only", "", "")
		if err != nil {
			t.Fatalf("close last: %v", err)
		}
		if next != "" {
			t.Errorf("nextUnit = %q, want empty", next)
		}
	})

	t.Run("unscoped multi-session falls back to surviving session block", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			call := strings.TrimSpace(name + " " + strings.Join(args, " "))
			switch call {
			case "rex ls --json":
				return []byte(`{"sessions":[{"session_id":"session:1"},{"session_id":"session:2"}]}`), nil
			case "rex block ls -s session:1 --json":
				return []byte(`{"blocks":[{"block_id":"block:1"}]}`), nil
			case "rex block ls -s session:2 --json":
				return []byte(`{"blocks":[{"block_id":"block:2"}]}`), nil
			}
			return nil, nil
		})
		rex := term{shell: "rex attach", unit: "block:1"}
		next, err := muxerTabAction(ctx, rex, "close", "block:1", "", "")
		if err != nil {
			t.Fatalf("close cross-session: %v", err)
		}
		if next != "block:2" {
			t.Errorf("nextUnit = %q, want %q", next, "block:2")
		}
	})
}

// TestRexTabActionsResolveSessionFromBlocks verifies review finding 3 when
// --shell does not carry -s: CloseTab and NewTab resolve the block's owning
// session via rex ls / rex block ls and pass -s <session>.
func TestRexTabActionsResolveSessionFromBlocks(t *testing.T) {
	withEnviron(t, []string{"REX_SERVER=unix:///tmp/rex.sock"})
	lsBytes := readRexFixture(t, "rex_ls.json")
	blockLsBytes := readRexFixture(t, "rex_block_ls.json")
	var sessions struct {
		Sessions []rexSessionRow `json:"sessions"`
	}
	_ = json.Unmarshal(lsBytes, &sessions)
	sid := sessions.Sessions[0].SessionID
	var blocks struct {
		Blocks []rexBlockRow `json:"blocks"`
	}
	_ = json.Unmarshal(blockLsBytes, &blocks)
	bid := blocks.Blocks[0].BlockID

	var ran []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		call := strings.TrimSpace(name + " " + strings.Join(args, " "))
		ran = append(ran, call)
		switch call {
		case "rex ls --json":
			return lsBytes, nil
		case "rex block ls -s " + sid + " --json":
			return blockLsBytes, nil
		}
		return nil, nil
	})

	ctx := context.Background()
	rex := term{unit: bid}
	next, err := muxerTabAction(ctx, rex, "close", bid, "", "")
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	wantNext := blocks.Blocks[1].BlockID
	if next != wantNext {
		t.Errorf("close nextUnit = %q, want %q", next, wantNext)
	}
	wantClose := "rex block close -s " + sid + " " + bid
	if ran[len(ran)-1] != wantClose {
		t.Errorf("close ran %q, want %q", ran[len(ran)-1], wantClose)
	}

	if _, err := muxerTabAction(ctx, rex, "new", "", "", ""); err != nil {
		t.Fatalf("new: %v", err)
	}
	wantNew := "rex window new -s " + sid + " --json --focus=false"
	if ran[len(ran)-1] != wantNew {
		t.Errorf("new ran %q, want %q", ran[len(ran)-1], wantNew)
	}
}

// TestRexNewTabZeroSessions verifies NewTab falls back to `rex new --json [-- cmd]`
// when rex has no sessions yet and returns the initial window's created block ID.
func TestRexNewTabZeroSessions(t *testing.T) {
	withEnviron(t, []string{"REX_SERVER=unix:///tmp/rex.sock"})
	newOutputs := []string{
		`{"session_id":"session:1","initial_windows":[{"window_id":"window:1","block_ids":["block:init-1"],"revision":1}]}`,
		`{"session_id":"session:2","initial_windows":[{"window_id":"window:2","block_ids":["block:init-2"],"revision":1}]}`,
	}
	newIdx := 0
	calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
		if name == "rex" && len(args) > 0 && args[0] == "ls" {
			return []byte(`{"sessions":[]}`), nil
		}
		if name == "rex" && len(args) > 0 && args[0] == "new" {
			out := newOutputs[newIdx]
			newIdx++
			return []byte(out), nil
		}
		return nil, nil
	})
	ctx := context.Background()
	rex := term{shell: "rex attach"}

	if next, err := muxerTabAction(ctx, rex, "new", "", "", ""); err != nil || next != "block:init-1" {
		t.Fatalf("new plain = (%q, %v), want (%q, nil)", next, err, "block:init-1")
	}
	if next, err := muxerTabAction(ctx, rex, "new", "", "", "claude"); err != nil || next != "block:init-2" {
		t.Fatalf("new claude = (%q, %v), want (%q, nil)", next, err, "block:init-2")
	}

	want := []string{
		"rex ls --json",
		"rex new --json",
		"rex ls --json",
		"rex new --json -- claude",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

// TestRexEnsureAttachUnit verifies rexMuxer.ensureAttachUnit: scopes to the
// target session (explicit -s or Sessions[0]), creates one unfocused window
// (`rex window new -s <session> --focus=false`) when that session has zero
// blocks (even if another session has blocks), creates a session (`rex new`)
// when there are zero sessions, avoids double `rex ls`, and creates nothing
// when the target session already has a block or listing fails.
func TestRexEnsureAttachUnit(t *testing.T) {
	t.Run("explicit empty session creates window even when another session has blocks", func(t *testing.T) {
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "rex" && len(args) >= 4 && args[0] == "block" && args[1] == "ls" && args[2] == "-s" {
				if args[3] == "session:empty" {
					return []byte(`{"blocks":[]}`), nil
				}
				return []byte(`{"blocks":[{"block_id":"block:other","label":"other"}]}`), nil
			}
			if name == "rex" && len(args) >= 2 && args[0] == "window" && args[1] == "new" {
				return nil, nil
			}
			t.Errorf("unexpected command: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "rex attach -s session:empty"})
		if err != nil || got != "" {
			t.Errorf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		want := []string{
			"rex block ls -s session:empty --json",
			"rex window new -s session:empty --focus=false",
		}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})

	t.Run("zero blocks without session flag resolves Sessions[0] with single rex ls", func(t *testing.T) {
		t.Setenv("REX_BLOCK", "")
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "rex" && len(args) > 0 && args[0] == "ls" {
				return []byte(`{"sessions":[{"session_id":"session:auto","label":"auto"},{"session_id":"session:busy","label":"busy"}]}`), nil
			}
			if name == "rex" && len(args) >= 4 && args[0] == "block" && args[1] == "ls" && args[2] == "-s" {
				if args[3] == "session:auto" {
					return []byte(`{"blocks":[]}`), nil
				}
				return []byte(`{"blocks":[{"block_id":"block:busy","label":"busy"}]}`), nil
			}
			return nil, nil
		})

		got := ensureAttachUnit(context.Background(), rexMuxer{}, muxQuery{shell: "rex attach"})
		if got != "" {
			t.Errorf("ensureAttachUnit = %q, want empty", got)
		}
		want := []string{
			"rex ls --json",
			"rex block ls -s session:auto --json",
			"rex window new -s session:auto --focus=false",
		}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})

	t.Run("zero sessions creates a session via rex new with single rex ls", func(t *testing.T) {
		t.Setenv("REX_BLOCK", "")
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "rex" && len(args) > 0 && args[0] == "ls" {
				return []byte(`{"sessions":[]}`), nil
			}
			return nil, nil
		})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "rex attach"})
		if err != nil || got != "" {
			t.Errorf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		want := []string{
			"rex ls --json",
			"rex new",
		}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})

	t.Run("explicit session with existing block does not create", func(t *testing.T) {
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "rex" && len(args) >= 4 && args[0] == "block" && args[1] == "ls" && args[2] == "-s" && args[3] == "session:demo" {
				return []byte(`{"blocks":[{"block_id":"block:1","label":"shell"}]}`), nil
			}
			t.Errorf("unexpected command: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "rex attach -s session:demo"})
		if err != nil || got != "" {
			t.Errorf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		want := []string{"rex block ls -s session:demo --json"}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})

	t.Run("ls error does not create", func(t *testing.T) {
		calls := withRunLog(t, func(string, []string) ([]byte, error) {
			return nil, errors.New("rex server down")
		})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "rex attach"})
		if err != nil || got != "" {
			t.Errorf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		want := []string{"rex ls --json"}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})
}

// TestRexBlockTitlePriority verifies the tab title fallback chain for rex
// blocks: custom block label > terminal OSC title > custom window label >
// foreground process > child process > raw label > block ID, ignoring Rex's
// default "shell", "Block <8-hex>", and "Window <8-hex>" labels.
func TestRexBlockTitlePriority(t *testing.T) {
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
			name: "default shell label yields to terminal OSC title",
			row: rexSnapshotBlock{
				BlockID:     "block:2",
				Label:       "shell",
				WindowLabel: "backend",
				Title:       "  dev@workstation: ~/repo\nextra",
				Foreground:  &rexSnapshotProcess{Name: "bash", Argv0: "-bash"},
			},
			want: "dev@workstation: ~/repo",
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
			name: "default shell and auto Window label yield to foreground process",
			row: rexSnapshotBlock{
				BlockID:     "block:4",
				Label:       "shell",
				WindowLabel: "Window 2c9adc7b",
				Foreground:  &rexSnapshotProcess{Name: "agy", Argv0: "agy"},
			},
			want: "agy",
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
			want: "codex",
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
			name: "falls back to child process when foreground is absent",
			row: rexSnapshotBlock{
				BlockID:     "block:7",
				Label:       "shell",
				WindowLabel: "Window deadbeef",
				Child:       &rexSnapshotProcess{Name: "claude"},
			},
			want: "claude",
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

// TestRexTabsCwdAndWorkspaceFallback verifies rexMuxer.Tabs extracts each
// block's cwd from foreground/child process info, returns the active block's
// cwd when needCwd is set, and feeds applyWorkspaceFallback through muxerTabs.
func TestRexTabsCwdAndWorkspaceFallback(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "alpha")
	dirB := filepath.Join(t.TempDir(), "beta")
	if err := os.Mkdir(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dirB, 0o755); err != nil {
		t.Fatal(err)
	}

	snap := map[string]any{
		"sessions": []map[string]any{
			{
				"session_id": "session:1",
				"blocks": []map[string]any{
					{
						"block_id":     "block:a",
						"label":        "shell",
						"window_label": "Window 11111111",
						"title":        "",
						"foreground":   map[string]any{"name": "agy", "argv0": "agy", "cwd": dirA},
						"child":        map[string]any{"name": "agy", "argv0": "agy", "cwd": "/nonexistent/path"},
						"records":      map[string]any{},
					},
					{
						"block_id":     "block:b",
						"label":        "shell",
						"window_label": "Window 22222222",
						"title":        "editor",
						"foreground":   map[string]any{"name": "nvim", "cwd": "/nonexistent/fg"},
						"child":        map[string]any{"name": "bash", "cwd": dirB},
						"records":      map[string]any{},
					},
				},
			},
		},
	}
	snapBytes, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	withRun(t, func(context.Context, string, ...string) ([]byte, error) {
		return snapBytes, nil
	})

	tabs, cwd, err := muxerTabs(context.Background(), rexMuxer{}, muxQuery{unit: "block:b", needCwd: true})
	if err != nil {
		t.Fatalf("muxerTabs err = %v", err)
	}
	if cwd != dirB {
		t.Errorf("cwd = %q, want %q", cwd, dirB)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}
	if tabs[0].Title != "agy" || tabs[0].Workspace != dirA || tabs[0].WorkspaceLabel != "alpha" || tabs[0].Active {
		t.Errorf("tab[0] = %+v, want title=agy workspace=%q label=alpha active=false", tabs[0], dirA)
	}
	if tabs[1].Title != "editor" || tabs[1].Workspace != dirB || tabs[1].WorkspaceLabel != "beta" || !tabs[1].Active {
		t.Errorf("tab[1] = %+v, want title=editor workspace=%q label=beta active=true", tabs[1], dirB)
	}
}

// TestRexNewTabWorkspaceCwd verifies NewTab forwards an existing directory
// workspace as --cwd for both `rex window new` and zero-session `rex new`.
func TestRexNewTabWorkspaceCwd(t *testing.T) {
	workDir := t.TempDir()
	withEnviron(t, []string{"REX_SERVER=unix:///tmp/rex.sock"})

	t.Run("existing session", func(t *testing.T) {
		calls := withRunLog(t, func(string, []string) ([]byte, error) { return nil, nil })
		rex := term{shell: "rex attach -s session:demo"}
		if _, err := muxerTabAction(context.Background(), rex, "new", "", workDir, "claude"); err != nil {
			t.Fatalf("new with cwd: %v", err)
		}
		want := []string{"rex window new -s session:demo --json --focus=false --cwd " + workDir + " -- claude"}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("ran %q, want %q", *calls, want)
		}
	})

	t.Run("zero sessions", func(t *testing.T) {
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "rex" && len(args) > 0 && args[0] == "ls" {
				return []byte(`{"sessions":[]}`), nil
			}
			return nil, nil
		})
		rex := term{shell: "rex attach"}
		if _, err := muxerTabAction(context.Background(), rex, "new", "", workDir, ""); err != nil {
			t.Fatalf("new zero-session with cwd: %v", err)
		}
		want := []string{
			"rex ls --json",
			"rex new --json --cwd " + workDir,
		}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("ran %q, want %q", *calls, want)
		}
	})
}
