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

// readTuiosFixture reads a verbatim CLI capture from testdata/tuios/.
// Fixtures were captured against real tuios 0.13.3 on this host:
//   - tuios_list_windows.json:           `tuios list-windows -s work --json`
//   - tuios_agent_state_blocked.json:    `tuios get-agent-state -w build -s work --json`
//     after `tuios status blocked --kind permission
//     --app deploy --msg 'Approve deploy to production?'`
//   - tuios_agent_state_none.json:       `tuios get-agent-state -w <plain> -s work --json`
func readTuiosFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "tuios", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

// TestTuiosProviderRegistry pins tuios's registration as a pipe-a-TUI provider,
// its attach form, its TUIOS_ nesting-env stripping, and its socket re-export.
func TestTuiosProviderRegistry(t *testing.T) {
	var found *muxProvider
	for i := range muxers {
		if muxers[i].Name() == "tuios" {
			found = &muxers[i]
			break
		}
	}
	if found == nil {
		t.Fatal("tuios provider not registered in muxers")
	}
	if found.kind != kindPipeTUI {
		t.Errorf("tuios kind = %q, want %q", found.kind, kindPipeTUI)
	}
	if got := found.AttachCmd(); got != "tuios attach" {
		t.Errorf("tuios AttachCmd = %q, want %q", got, "tuios attach")
	}
	for _, k := range []string{"TUIOS_ENV", "TUIOS_PANE_ID", "TUIOS_SESSION", "TUIOS_SOCKET", "TUIOS_ANYTHING"} {
		if !found.StripEnv(k) || !nestingEnv(k) {
			t.Errorf("nestingEnv/StripEnv(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"PATH", "HOME", "TERM_PROGRAM", "HERDR_SOCKET_PATH"} {
		if found.StripEnv(k) {
			t.Errorf("tuios.StripEnv(%q) = true, want false", k)
		}
	}
	// The daemon socket is re-exported so a child `tuios attach` reaches the
	// same daemon the parent pane runs under; absent, nothing is added.
	t.Setenv("TUIOS_SOCKET", "/run/user/1000/tuios/tuios.sock")
	if got := found.ChildEnv(); len(got) != 1 || got[0] != "TUIOS_SOCKET=/run/user/1000/tuios/tuios.sock" {
		t.Errorf("tuios ChildEnv = %v, want the socket re-export", got)
	}
	t.Setenv("TUIOS_SOCKET", "")
	if got := found.ChildEnv(); got != nil {
		t.Errorf("tuios ChildEnv without a socket = %v, want nil", got)
	}
}

// TestTuiosTabsFixtures drives tuiosMuxer.Tabs with the verbatim captures: a
// plain window (agent_state "none") and a blocked one (needs_input + a
// program_status record). It verifies one unit per window, the title chain,
// the workspace index, Active following q.unit, and OSC 7501 status decoding
// (needs_input -> blocked, kind from the program_status record read through
// rawStatus).
func TestTuiosTabsFixtures(t *testing.T) {
	listBytes := readTuiosFixture(t, "tuios_list_windows.json")
	blockedBytes := readTuiosFixture(t, "tuios_agent_state_blocked.json")

	var listing struct {
		Windows []tuiosWindow `json:"windows"`
	}
	if err := json.Unmarshal(listBytes, &listing); err != nil || len(listing.Windows) != 2 {
		t.Fatalf("decode tuios_list_windows.json: err=%v windows=%+v", err, listing.Windows)
	}
	buildID := listing.Windows[1].WindowID

	var ran []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		call := strings.TrimSpace(name + " " + strings.Join(args, " "))
		ran = append(ran, call)
		switch call {
		case "tuios list-windows -s work --json":
			return listBytes, nil
		case "tuios get-agent-state -w " + buildID + " -s work --json":
			return blockedBytes, nil
		}
		t.Errorf("unexpected command: %s", call)
		return nil, errors.New("unexpected " + call)
	})

	tabs, cwd, err := (tuiosMuxer{}).Tabs(context.Background(), muxQuery{shell: "tuios attach work", unit: buildID, needCwd: true})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if cwd != "/tmp" {
		t.Errorf("cwd = %q, want /tmp", cwd)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2: %+v", len(tabs), tabs)
	}

	// Plain window: one unit, no status, not the picked one.
	if tabs[0].ID != listing.Windows[0].WindowID {
		t.Errorf("tab[0].ID = %q, want %q", tabs[0].ID, listing.Windows[0].WindowID)
	}
	if tabs[0].Title != "hermes@hermes: /tmp" {
		t.Errorf("tab[0].Title = %q, want %q", tabs[0].Title, "hermes@hermes: /tmp")
	}
	if tabs[0].Workspace != "1" {
		t.Errorf("tab[0].Workspace = %q, want %q", tabs[0].Workspace, "1")
	}
	if tabs[0].Active {
		t.Errorf("tab[0].Active = true, want false (the pick names the other window)")
	}
	if tabs[0].Status != nil {
		t.Errorf("tab[0].Status = %+v, want nil (agent_state none)", tabs[0].Status)
	}

	// Blocked window: the picked, active unit, carried as blocked/permission.
	if tabs[1].ID != buildID || !tabs[1].Active {
		t.Errorf("tab[1] = %+v, want id=%s active", tabs[1], buildID)
	}
	if tabs[1].Title != "build" {
		t.Errorf("tab[1].Title = %q, want %q", tabs[1].Title, "build")
	}
	want := AgentStatus{State: "blocked", Kind: "permission", Msg: "Approve deploy to production?"}
	if tabs[1].Status == nil || *tabs[1].Status != want {
		t.Errorf("tab[1].Status = %+v, want %+v", tabs[1].Status, want)
	}

	// A non-blocked window never pays the extra get-agent-state fork.
	for _, c := range ran {
		if strings.HasPrefix(c, "tuios get-agent-state") && !strings.Contains(c, buildID) {
			t.Errorf("forked get-agent-state for a non-blocked window: %q", c)
		}
	}
}

// TestTuiosWindowStatusNoForkForNonBlocked pins that only a blocked window
// forks the full agent-state read, and that the collapsed state maps across
// the tuios vocabulary.
func TestTuiosWindowStatusNoForkForNonBlocked(t *testing.T) {
	var ran []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, strings.TrimSpace(name+" "+strings.Join(args, " ")))
		return []byte(`{}`), nil
	})
	ctx := context.Background()

	for _, tc := range []struct {
		agentState string
		msg        string
		want       *AgentStatus
	}{
		{"working", "Compiling", &AgentStatus{State: "working", Msg: "Compiling"}},
		{"idle", "", &AgentStatus{State: "idle"}},
		{"done", "Built", &AgentStatus{State: "done", Msg: "Built"}},
		{"errored", "boom", &AgentStatus{State: "error", Msg: "boom"}},
		{"none", "", nil},
		{"bogus", "", nil},
	} {
		got := tuiosWindowStatus(ctx, "work", tuiosWindow{WindowID: "w", AgentState: tc.agentState, AgentMessage: tc.msg})
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("tuiosWindowStatus(%q) = %+v, want %+v", tc.agentState, got, tc.want)
		}
	}
	if len(ran) != 0 {
		t.Errorf("non-blocked states forked %v, want none", ran)
	}

	// A blocked window forks once.
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, strings.TrimSpace(name+" "+strings.Join(args, " ")))
		return []byte(`{"state":"needs_input","blocked_by":"question","message":"Which branch?","program_status":[]}`), nil
	})
	got := tuiosWindowStatus(ctx, "work", tuiosWindow{WindowID: "w", AgentState: "needs_input", AgentMessage: "stale"})
	want := AgentStatus{State: "blocked", Kind: "question", Msg: "Which branch?"}
	if got == nil || *got != want {
		t.Errorf("blocked status = %+v, want %+v", got, want)
	}
}

// TestTuiosAgentStatusFoldsProgramStatus pins that the program_status records
// are read through rawStatus and folded by priority, so a later blocked record
// wins over an earlier working one; and that a hook-sourced state (no
// program_status) is mapped from blocked_by.
func TestTuiosAgentStatusFoldsProgramStatus(t *testing.T) {
	withRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"state":"needs_input","blocked_by":"approval","message":"Approve?","program_status":[
			{"state":"working","app":"build","msg":"Compiling"},
			{"state":"blocked","kind":"permission","app":"build","msg":"Allow rm -rf?"}
		]}`), nil
	})
	got := tuiosAgentStatus(context.Background(), "work", "w")
	want := AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow rm -rf?"}
	if got == nil || *got != want {
		t.Fatalf("tuiosAgentStatus = %+v, want %+v", got, want)
	}

	withRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"state":"needs_input","blocked_by":"auth","message":"Sign in","program_status":[]}`), nil
	})
	got = tuiosAgentStatus(context.Background(), "work", "w")
	want = AgentStatus{State: "blocked", Kind: "auth", Msg: "Sign in"}
	if got == nil || *got != want {
		t.Fatalf("tuiosAgentStatus (hook) = %+v, want %+v", got, want)
	}
}

// TestTuiosStateMapping pins the tuios-agent-vocabulary -> OSC 7501 mapping.
func TestTuiosStateMapping(t *testing.T) {
	states := map[string]string{
		"idle": "idle", "working": "working", "done": "done",
		"needs_input": "blocked", "errored": "error",
		"none": "", "": "", "bogus": "",
	}
	for in, want := range states {
		if got := tuiosState(in); got != want {
			t.Errorf("tuiosState(%q) = %q, want %q", in, got, want)
		}
	}
	kinds := map[string]string{
		"approval": "permission", "question": "question", "auth": "auth",
		"": "", "bogus": "",
	}
	for in, want := range kinds {
		if got := tuiosKind(in); got != want {
			t.Errorf("tuiosKind(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTuiosSessionFlag(t *testing.T) {
	cases := map[string]string{
		"tuios attach work":        "work",
		"tuios attach -- work":     "work",
		"tuios -s dev":             "dev",
		"tuios --session dev":      "dev",
		"tuios --session=dev":      "dev",
		"tuios attach":             "",
		"/usr/bin/tuios attach w2": "w2",
		"tuios":                    "",
		"herdr":                    "",
		"":                         "",
	}
	for in, want := range cases {
		if got := tuiosSessionFlag(in); got != want {
			t.Errorf("tuiosSessionFlag(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestTuiosTabActions pins the argv each tab action issues: focus-window for a
// select, new-window (session- and workspace-scoped, harness after --) for a
// new, and close-window for a close.
func TestTuiosTabActions(t *testing.T) {
	calls := withRunLog(t, func(string, []string) ([]byte, error) { return nil, nil })
	ctx := context.Background()
	tu := term{shell: "tuios attach work", unit: "win-1"}

	next, err := muxerTabAction(ctx, tu, "select", "win-2", "", "")
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if next != "win-2" {
		t.Errorf("select nextUnit = %q, want %q", next, "win-2")
	}
	if _, err := muxerTabAction(ctx, tu, "new", "", "", ""); err != nil {
		t.Fatalf("new plain: %v", err)
	}
	if _, err := muxerTabAction(ctx, tu, "new", "", "2", "claude"); err != nil {
		t.Fatalf("new claude: %v", err)
	}
	if _, err := muxerTabAction(ctx, tu, "new", "", "", "antigravity"); err != nil {
		t.Fatalf("new antigravity: %v", err)
	}
	next, err = muxerTabAction(ctx, tu, "close", "win-2", "", "")
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if next != "" {
		t.Errorf("close nextUnit = %q, want empty", next)
	}
	if _, err := muxerTabAction(ctx, tu, "new", "", "", "gpt"); err == nil {
		t.Error("tuios accepted an unknown harness")
	}

	want := []string{
		"tuios focus-window -s work win-2",
		"tuios new-window -s work",
		"tuios new-window -s work --workspace 2 -- claude",
		"tuios new-window -s work -- agy",
		"tuios close-window -s work win-2",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

// TestTuiosIncludedInShellPicker verifies tuios is offered as a --shell row in
// the install picker.
func TestTuiosIncludedInShellPicker(t *testing.T) {
	for _, c := range shellChoices() {
		if c.label == "tuios" {
			if c.value != "tuios attach" {
				t.Errorf("tuios shellChoice value = %q, want %q", c.value, "tuios attach")
			}
			return
		}
	}
	t.Error("shellChoices() missing tuios")
}

// TestTuiosTabsEmptyAndError pins the empty listing and query failure.
func TestTuiosTabsEmptyAndError(t *testing.T) {
	withRun(t, func(context.Context, string, ...string) ([]byte, error) {
		return []byte(`{"windows":[]}`), nil
	})
	if tabs, cwd, err := (tuiosMuxer{}).Tabs(context.Background(), muxQuery{shell: "tuios attach work"}); err != nil || tabs != nil || cwd != "" {
		t.Errorf("Tabs(empty) = (%+v, %q, %v), want (nil, \"\", nil)", tabs, cwd, err)
	}

	withRun(t, func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("daemon down")
	})
	if _, _, err := (tuiosMuxer{}).Tabs(context.Background(), muxQuery{shell: "tuios attach work"}); err == nil {
		t.Error("Tabs succeeded on a failed list-windows, want error")
	}
}
