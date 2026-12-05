package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readRexFixture reads a verbatim CLI capture from testdata/rex/.
// Fixtures were captured against real rex 1.0.1:
//   - rex_ls.json:                     `rex ls --json`
//   - rex_block_ls.json:               `rex block ls -s <session> --json`
//   - rex_program_status_<label>.json: `rex block call -s <session> -b <block> program_status`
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

// TestRexTabsFixtures drives rexMuxer.Tabs with the verbatim rex 1.0.1 captures:
//   - `rex ls --json`                                       -> rex_ls.json
//   - `rex block ls -s <sid> --json`                        -> rex_block_ls.json
//   - `rex block call -s <sid> -b <bid> program_status`     -> rex_program_status_<label>.json
//
// It verifies flat block listing (empty Workspace), title from label, Active
// following q.unit, and OSC 7501 status decoding (state, kind, msg).
func TestRexTabsFixtures(t *testing.T) {
	lsBytes := readRexFixture(t, "rex_ls.json")
	blockLsBytes := readRexFixture(t, "rex_block_ls.json")

	var sessions struct {
		Sessions []rexSessionRow `json:"sessions"`
	}
	if err := json.Unmarshal(lsBytes, &sessions); err != nil || len(sessions.Sessions) != 1 {
		t.Fatalf("decode rex_ls.json: err=%v sessions=%+v", err, sessions.Sessions)
	}
	sid := sessions.Sessions[0].SessionID

	var blocks struct {
		Blocks []rexBlockRow `json:"blocks"`
	}
	if err := json.Unmarshal(blockLsBytes, &blocks); err != nil || len(blocks.Blocks) != 4 {
		t.Fatalf("decode rex_block_ls.json: err=%v blocks=%+v", err, blocks.Blocks)
	}

	statusByBlock := make(map[string][]byte, len(blocks.Blocks))
	var workerID string
	for _, b := range blocks.Blocks {
		statusByBlock[b.BlockID] = readRexFixture(t, "rex_program_status_"+b.Label+".json")
		if b.Label == "worker" {
			workerID = b.BlockID
		}
	}
	if workerID == "" {
		t.Fatal("worker block not found in rex_block_ls.json")
	}

	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		call := strings.TrimSpace(name + " " + strings.Join(args, " "))
		switch {
		case call == "rex ls --json":
			return lsBytes, nil
		case call == "rex block ls -s "+sid+" --json":
			return blockLsBytes, nil
		case name == "rex" && len(args) == 7 &&
			args[0] == "block" && args[1] == "call" &&
			args[2] == "-s" && args[3] == sid &&
			args[4] == "-b" && args[6] == "program_status":
			if body, ok := statusByBlock[args[5]]; ok {
				return body, nil
			}
		}
		t.Errorf("unexpected command: %s", call)
		return nil, errors.New("unexpected " + call)
	})

	tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{unit: workerID})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if cwd != "" {
		t.Errorf("cwd = %q, want empty", cwd)
	}
	if len(tabs) != 4 {
		t.Fatalf("len(tabs) = %d, want 4: %+v", len(tabs), tabs)
	}

	for i, row := range blocks.Blocks {
		tab := tabs[i]
		if tab.ID != row.BlockID {
			t.Errorf("tab[%d].ID = %q, want %q", i, tab.ID, row.BlockID)
		}
		if tab.Title != row.Label {
			t.Errorf("tab[%d].Title = %q, want %q", i, tab.Title, row.Label)
		}
		if tab.Workspace != "" {
			t.Errorf("tab[%d].Workspace = %q, want empty", i, tab.Workspace)
		}
		wantActive := row.BlockID == workerID
		if tab.Active != wantActive {
			t.Errorf("tab[%d] (%s) Active = %v, want %v", i, row.Label, tab.Active, wantActive)
		}
	}

	// shell and worker never reported status -> Status is nil.
	if tabs[0].Status != nil {
		t.Errorf("shell Status = %+v, want nil", tabs[0].Status)
	}
	if tabs[1].Status != nil {
		t.Errorf("worker Status = %+v, want nil", tabs[1].Status)
	}
	// blocked -> blocked/permission with msg.
	wantBlocked := AgentStatus{State: "blocked", Kind: "permission", Msg: "approve Write: /tmp/rex-fixture.txt"}
	if tabs[2].Status == nil || *tabs[2].Status != wantBlocked {
		t.Errorf("blocked Status = %+v, want %+v", tabs[2].Status, wantBlocked)
	}
	// working -> working with msg and empty kind.
	wantWorking := AgentStatus{State: "working", Kind: "", Msg: "Syncing files"}
	if tabs[3].Status == nil || *tabs[3].Status != wantWorking {
		t.Errorf("working Status = %+v, want %+v", tabs[3].Status, wantWorking)
	}
}

// TestRexTabsFallbacks verifies non-fatal status lookup failure, empty listings,
// and `rex ls` error propagation.
func TestRexTabsFallbacks(t *testing.T) {
	t.Run("status call failure is non-fatal", func(t *testing.T) {
		lsBytes := readRexFixture(t, "rex_ls.json")
		blockLsBytes := readRexFixture(t, "rex_block_ls.json")
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "rex" && len(args) > 0 && args[0] == "ls" {
				return lsBytes, nil
			}
			if name == "rex" && len(args) >= 2 && args[0] == "block" && args[1] == "ls" {
				return blockLsBytes, nil
			}
			return nil, errors.New("block vanished")
		})
		tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		if cwd != "" || len(tabs) != 4 {
			t.Fatalf("Tabs = (%d tabs, %q), want (4 tabs, \"\")", len(tabs), cwd)
		}
		for i, tab := range tabs {
			if tab.Status != nil {
				t.Errorf("tab[%d].Status = %+v, want nil on call failure", i, tab.Status)
			}
		}
	})

	t.Run("empty sessions returns nil", func(t *testing.T) {
		withRun(t, func(context.Context, string, ...string) ([]byte, error) {
			return []byte(`{"sessions":[]}`), nil
		})
		tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
		if err != nil || tabs != nil || cwd != "" {
			t.Errorf("Tabs(empty) = (%+v, %q, %v), want (nil, \"\", nil)", tabs, cwd, err)
		}
	})

	t.Run("ls failure returns error", func(t *testing.T) {
		withRun(t, func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("rex server down")
		})
		if _, _, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{}); err == nil {
			t.Fatal("Tabs succeeded on rex ls failure, want error")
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

// TestRexBlockStatusFoldsAllRecords verifies review finding 1: rexBlockStatus
// folds across ALL returned records using higherStatus so a later blocked
// record is never hidden behind an earlier lower-priority record.
func TestRexBlockStatusFoldsAllRecords(t *testing.T) {
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte(`{"records":[
			{"state":"working","msg":"Compiling"},
			{"state":"blocked","kind":"permission","msg":"Allow rm -rf?"}
		]}`), nil
	})
	got := rexBlockStatus(context.Background(), "session:1", "block:1")
	want := AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow rm -rf?"}
	if got == nil || *got != want {
		t.Fatalf("rexBlockStatus = %+v, want %+v", got, want)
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
// NewTab (`rex run -s <sess> --json --focus=false [-- cmd]`, workspace ignored),
// and session-scoped CloseTab (`rex block close -s <sess> <id>`).
func TestRexTabActions(t *testing.T) {
	withEnviron(t, []string{"REX_SERVER=unix:///tmp/rex.sock"})
	calls := withRunLog(t, func(string, []string) ([]byte, error) { return nil, nil })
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

	// NewTab with empty harness opens a plain block; workspace is ignored.
	next, err = muxerTabAction(ctx, rex, "new", "", "w1", "")
	if err != nil {
		t.Fatalf("new plain: %v", err)
	}
	if next != "" {
		t.Errorf("new plain nextUnit = %q, want empty", next)
	}

	// NewTab with a harness passes `-- <cmd>` to `rex run -s <sess> --json --focus=false`.
	for _, tc := range []struct{ harness, want string }{
		{"claude", "rex run -s session:demo --json --focus=false -- claude"},
		{"antigravity", "rex run -s session:demo --json --focus=false -- agy"},
	} {
		next, err = muxerTabAction(ctx, rex, "new", "", "ignored", tc.harness)
		if err != nil {
			t.Fatalf("new %s: %v", tc.harness, err)
		}
		if next != "" {
			t.Errorf("new %s nextUnit = %q, want empty", tc.harness, next)
		}
	}

	// CloseTab closes the block in its session and clears the remembered pick.
	next, err = muxerTabAction(ctx, rex, "close", "block:2", "", "")
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if next != "" {
		t.Errorf("close nextUnit = %q, want empty", next)
	}

	// Unknown harness fails before any subprocess is run.
	if _, err := muxerTabAction(ctx, rex, "new", "", "", "gpt"); err == nil {
		t.Error("rex accepted an unknown harness")
	}

	want := []string{
		"rex run -s session:demo --json --focus=false",
		"rex run -s session:demo --json --focus=false -- claude",
		"rex run -s session:demo --json --focus=false -- agy",
		"rex block close -s session:demo block:2",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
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
	if _, err := muxerTabAction(ctx, rex, "close", bid, "", ""); err != nil {
		t.Fatalf("close: %v", err)
	}
	wantClose := "rex block close -s " + sid + " " + bid
	if ran[len(ran)-1] != wantClose {
		t.Errorf("close ran %q, want %q", ran[len(ran)-1], wantClose)
	}

	if _, err := muxerTabAction(ctx, rex, "new", "", "", ""); err != nil {
		t.Fatalf("new: %v", err)
	}
	wantNew := "rex run -s " + sid + " --json --focus=false"
	if ran[len(ran)-1] != wantNew {
		t.Errorf("new ran %q, want %q", ran[len(ran)-1], wantNew)
	}
}

// TestRexEnsureAttachUnit verifies rexMuxer.ensureAttachUnit: scopes to the
// target session (explicit -s or Sessions[0]), creates one unfocused block
// (`rex run [-s <session>] --focus=false`) when that session has zero blocks
// (even if another session has blocks), avoids double `rex ls`, and creates
// nothing when the target session already has a block or listing fails.
func TestRexEnsureAttachUnit(t *testing.T) {
	t.Run("explicit empty session creates block even when another session has blocks", func(t *testing.T) {
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "rex" && len(args) >= 4 && args[0] == "block" && args[1] == "ls" && args[2] == "-s" {
				if args[3] == "session:empty" {
					return []byte(`{"blocks":[]}`), nil
				}
				return []byte(`{"blocks":[{"block_id":"block:other","label":"other"}]}`), nil
			}
			if name == "rex" && len(args) > 0 && args[0] == "run" {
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
			"rex run -s session:empty --focus=false",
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
			"rex run -s session:auto --focus=false",
		}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})

	t.Run("zero sessions creates a block without -s and with single rex ls", func(t *testing.T) {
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
			"rex run --focus=false",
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
