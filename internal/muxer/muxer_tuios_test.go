package muxer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	var found *Provider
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
		if !found.StripEnv(k) || !NestingEnv(k) {
			t.Errorf("NestingEnv/StripEnv(%q) = false, want true", k)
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
// plain window (agent_state "none", focused: false) and a blocked one
// (needs_input + a program_status record, focused: true). It verifies one unit
// per window, the title chain, the workspace index, Active/cwd following
// win.Focused even when q.unit names the non-focused window, and OSC 7501
// status decoding (needs_input -> blocked, kind from the program_status record
// read through rawStatus).
func TestTuiosTabsFixtures(t *testing.T) {
	listBytes := readTuiosFixture(t, "tuios_list_windows.json")
	blockedBytes := readTuiosFixture(t, "tuios_agent_state_blocked.json")

	var listing struct {
		Windows []tuiosWindow `json:"windows"`
	}
	if err := json.Unmarshal(listBytes, &listing); err != nil || len(listing.Windows) != 2 {
		t.Fatalf("decode tuios_list_windows.json: err=%v windows=%+v", err, listing.Windows)
	}
	plainID := listing.Windows[0].WindowID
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

	// Pass the NON-focused window in q.unit: win.Focused must still lead.
	tabs, cwd, err := (tuiosMuxer{}).Tabs(context.Background(), Query{Shell: "tuios attach work", Unit: plainID, NeedCwd: true})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	wantCwd := "/tmp"
	if runtime.GOOS == "windows" {
		// Fixture captures a POSIX /tmp cwd, which dir() rejects on Windows.
		wantCwd = ""
	}
	if cwd != wantCwd {
		t.Errorf("cwd = %q, want %q", cwd, wantCwd)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2: %+v", len(tabs), tabs)
	}

	// Plain window: one unit, no status, not active despite being named in q.unit.
	if tabs[0].ID != plainID {
		t.Errorf("tab[0].ID = %q, want %q", tabs[0].ID, plainID)
	}
	if tabs[0].Title != "bash" {
		t.Errorf("tab[0].Title = %q, want %q", tabs[0].Title, "bash")
	}
	if tabs[0].Workspace != "1" {
		t.Errorf("tab[0].Workspace = %q, want %q", tabs[0].Workspace, "1")
	}
	if tabs[0].Active {
		t.Errorf("tab[0].Active = true, want false (win.Focused must lead over q.unit)")
	}
	if tabs[0].Status != nil {
		t.Errorf("tab[0].Status = %+v, want nil (agent_state none)", tabs[0].Status)
	}

	// Blocked window: tuios's focused window, active and carried as blocked/permission.
	if tabs[1].ID != buildID || !tabs[1].Active {
		t.Errorf("tab[1] = %+v, want id=%s active", tabs[1], buildID)
	}
	if tabs[1].Title != "build" {
		t.Errorf("tab[1].Title = %q, want %q", tabs[1].Title, "build")
	}
	if tabs[1].App != "deploy" {
		t.Errorf("tab[1].App = %q, want %q", tabs[1].App, "deploy")
	}
	if tabs[1].Status == nil || tabs[1].Status.State != "blocked" || tabs[1].Status.Kind != "permission" ||
		tabs[1].Status.Msg != "Approve deploy to production?" ||
		tabs[1].Status.Progress == nil || *tabs[1].Status.Progress != 30 {
		t.Errorf("tab[1].Status = %+v, want blocked/permission/'Approve deploy to production?' progress=30", tabs[1].Status)
	}

	// A non-blocked window never pays the extra get-agent-state fork.
	for _, c := range ran {
		if strings.HasPrefix(c, "tuios get-agent-state") && !strings.Contains(c, buildID) {
			t.Errorf("forked get-agent-state for a non-blocked window: %q", c)
		}
	}

	// With distinct cwds, the focused window's cwd wins over q.unit's cwd.
	unfocusedDir := t.TempDir()
	focusedDir := t.TempDir()
	distinctBytes, err := json.Marshal(struct {
		Windows []tuiosWindow `json:"windows"`
	}{
		Windows: []tuiosWindow{
			{WindowID: "w-stale", DisplayName: "stale", Workspace: 1, Focused: false, Cwd: unfocusedDir, AgentState: "none"},
			{WindowID: "w-live", DisplayName: "live", Workspace: 1, Focused: true, Cwd: focusedDir, AgentState: "none"},
		},
	})
	if err != nil {
		t.Fatalf("marshal distinct windows: %v", err)
	}
	withRun(t, func(context.Context, string, ...string) ([]byte, error) {
		return distinctBytes, nil
	})
	tabs, cwd, err = (tuiosMuxer{}).Tabs(context.Background(), Query{Shell: "tuios attach work", Unit: "w-stale", NeedCwd: true})
	if err != nil {
		t.Fatalf("Tabs(distinct) err = %v", err)
	}
	if cwd != focusedDir {
		t.Errorf("cwd = %q, want focused window dir %q", cwd, focusedDir)
	}
	if tabs[0].Active || !tabs[1].Active {
		t.Errorf("active = [%v %v], want [false true]", tabs[0].Active, tabs[1].Active)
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

	// If get-agent-state returned a non-blocked state, do not graft its msg/kind onto blocked.
	withRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"state":"working","message":"Compiling","program_status":[{"state":"working","msg":"Compiling"}]}`), nil
	})
	got = tuiosWindowStatus(ctx, "work", tuiosWindow{WindowID: "w", AgentState: "needs_input", AgentMessage: "Approve?"})
	want = AgentStatus{State: "blocked", Msg: "Approve?"}
	if got == nil || *got != want {
		t.Errorf("blocked status with non-blocked full = %+v, want %+v", got, want)
	}
}

// TestTuiosAgentStatusFoldsProgramStatus pins that the program_status records
// and the collapsed state/blocked_by are folded together by priority, so a
// blocked report from either source wins over a working one; and that the
// verbatim `tuios_agent_state_none.json` fixture returns nil.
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

	// Older working program_status must not beat a hook-sourced needs_input.
	withRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"state":"needs_input","blocked_by":"approval","message":"Allow push?","program_status":[
			{"state":"working","app":"build","msg":"Compiling"}
		]}`), nil
	})
	got = tuiosAgentStatus(context.Background(), "work", "w")
	want = AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow push?"}
	if got == nil || *got != want {
		t.Fatalf("tuiosAgentStatus (working program_status + hook blocked) = %+v, want %+v", got, want)
	}

	withRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"state":"needs_input","blocked_by":"auth","message":"Sign in","program_status":[]}`), nil
	})
	got = tuiosAgentStatus(context.Background(), "work", "w")
	want = AgentStatus{State: "blocked", Kind: "auth", Msg: "Sign in"}
	if got == nil || *got != want {
		t.Fatalf("tuiosAgentStatus (hook) = %+v, want %+v", got, want)
	}

	// Higher-priority program_status must overwrite a lower-priority record'''s app
	// (and title), while HarnessID still acts as fallback when program_status has no app.
	withRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"state":"working","harness_id":"fallback-agent","program_status":[
			{"state":"working","app":"aider","title":"Build","msg":"Compiling"},
			{"state":"blocked","kind":"permission","app":"claude","title":"Approve","msg":"Allow push?"}
		]}`), nil
	})
	gotMeta, gotApp, gotTitle := tuiosAgentStatusMeta(context.Background(), "work", "w")
	wantMeta := AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow push?"}
	if gotMeta == nil || *gotMeta != wantMeta || gotApp != "claude" || gotTitle != "Approve" {
		t.Fatalf("tuiosAgentStatusMeta = (%+v, %q, %q), want (%+v, claude, Approve)", gotMeta, gotApp, gotTitle, wantMeta)
	}

	// Verbatim capture for a plain window with state "none" returns nil.
	noneBytes := readTuiosFixture(t, "tuios_agent_state_none.json")
	withRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return noneBytes, nil
	})
	if got := tuiosAgentStatus(context.Background(), "work", "w"); got != nil {
		t.Fatalf("tuiosAgentStatus(none fixture) = %+v, want nil", got)
	}
}

// TestTuiosStateMapping pins the tuios-agent-vocabulary -> OSC 7501 mapping.
func TestTuiosStateMapping(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	cases := map[string]string{
		"tuios attach work":                        "work",
		"tuios attach -- work":                     "work",
		"tuios attach -- -work":                    "-work",
		"tuios attach --":                          "",
		"tuios attach -d work":                     "work",
		"tuios attach --socket /tmp/x work":        "work",
		"tuios attach --server s1 work":            "work",
		"tuios attach --host build work":           "work",
		"tuios attach --host=build work":           "work",
		"tuios attach --theme nord -c work":        "work",
		"tuios --theme nord attach work":           "work",
		"tuios --theme nord -d a work":             "work",
		"tuios --socket /tmp/x new --cwd /tmp api": "api",
		"tuios --theme nord list-windows work":     "",
		"tuios -- attach work":                     "",
		"tuios new --cwd /tmp --space s api":       "api",
		"tuios -s dev":                             "dev",
		"tuios --session dev":                      "dev",
		"tuios --session=dev":                      "dev",
		"tuios attach":                             "",
		"/usr/bin/tuios attach w2":                 "w2",
		"tuios":                                    "",
		"herdr":                                    "",
		"":                                         "",
	}
	for in, want := range cases {
		if got := tuiosSessionFlag(in); got != want {
			t.Errorf("tuiosSessionFlag(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestTuiosFocusedCwd verifies tuiosFocusedCwd reads the focused window's
// directory, passes -s when a session is given, and returns "" on errors or
// when no window is focused.
func TestTuiosFocusedCwd(t *testing.T) {
	listBytes := readTuiosFixture(t, "tuios_list_windows.json")
	d1 := t.TempDir()
	d2 := t.TempDir()
	distinctBytes, err := json.Marshal(struct {
		Windows []tuiosWindow `json:"windows"`
	}{
		Windows: []tuiosWindow{
			{WindowID: "w1", Focused: false, Cwd: d1},
			{WindowID: "w2", Focused: true, Cwd: d2},
		},
	})
	if err != nil {
		t.Fatalf("marshal distinct: %v", err)
	}

	for _, tc := range []struct {
		name     string
		session  string
		out      []byte
		runErr   error
		wantCall string
		wantCwd  string
	}{
		{
			name:     "fixture with session",
			session:  "work",
			out:      listBytes,
			wantCall: "tuios list-windows -s work --json",
			wantCwd:  "/tmp",
		},
		{
			name:     "focused window dir without session",
			session:  "",
			out:      distinctBytes,
			wantCall: "tuios list-windows --json",
			wantCwd:  d2,
		},
		{
			name:     "no focused window",
			session:  "work",
			out:      []byte(`{"windows":[{"window_id":"w1","focused":false,"cwd":"/tmp"}]}`),
			wantCall: "tuios list-windows -s work --json",
			wantCwd:  "",
		},
		{
			name:     "malformed json",
			session:  "work",
			out:      []byte(`{not json`),
			wantCall: "tuios list-windows -s work --json",
			wantCwd:  "",
		},
		{
			name:     "command error",
			session:  "work",
			runErr:   errors.New("daemon down"),
			wantCall: "tuios list-windows -s work --json",
			wantCwd:  "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "fixture with session" && runtime.GOOS == "windows" {
				t.Skip("fixture uses POSIX /tmp cwd")
			}
			var gotCall string
			withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
				gotCall = strings.TrimSpace(name + " " + strings.Join(args, " "))
				return tc.out, tc.runErr
			})
			if got := tuiosFocusedCwd(context.Background(), tc.session); got != tc.wantCwd {
				t.Errorf("tuiosFocusedCwd = %q, want %q", got, tc.wantCwd)
			}
			if gotCall != tc.wantCall {
				t.Errorf("command = %q, want %q", gotCall, tc.wantCall)
			}
		})
	}
}

// TestTuiosTabActions pins the argv each tab action issues: focus-window for a
// select, new-window (session- and cwd-scoped, harness after --) for a
// new, and close-window for a close.
func TestTuiosTabActions(t *testing.T) {
	work := t.TempDir()
	calls := withRunLog(t, func(string, []string) ([]byte, error) { return nil, nil })
	ctx := context.Background()
	tu := Query{Shell: "tuios attach work", Unit: "win-1"}

	next, err := DoTabAction(ctx, tu, TabRequest{Action: "select", ID: "win-2"})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if next != "win-1" {
		t.Errorf("select nextUnit = %q, want %q", next, "win-1")
	}
	if _, err := DoTabAction(ctx, tu, TabRequest{Action: "new"}); err != nil {
		t.Fatalf("new plain: %v", err)
	}
	if _, err := DoTabAction(ctx, tu, TabRequest{Action: "new", Harness: "claude"}); err != nil {
		t.Fatalf("new claude: %v", err)
	}
	if _, err := DoTabAction(ctx, tu, TabRequest{Action: "new", Cwd: work}); err != nil {
		t.Fatalf("new cwd only: %v", err)
	}
	if _, err := DoTabAction(ctx, tu, TabRequest{Action: "new", Cwd: work, Harness: "claude"}); err != nil {
		t.Fatalf("new cwd+harness: %v", err)
	}
	if _, err := DoTabAction(ctx, tu, TabRequest{Action: "new", Cwd: "/no/such/tuios/dir", Harness: "antigravity"}); err != nil {
		t.Fatalf("new antigravity: %v", err)
	}
	next, err = DoTabAction(ctx, tu, TabRequest{Action: "close", ID: "win-2"})
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if next != "" {
		t.Errorf("close nextUnit = %q, want empty", next)
	}
	if _, err := DoTabAction(ctx, tu, TabRequest{Action: "new", Harness: "gpt"}); err == nil {
		t.Error("tuios accepted an unknown harness")
	}
	if _, err := DoTabAction(ctx, tu, TabRequest{Action: "new", Prompt: "hello"}); err == nil {
		t.Error("tuios accepted a prompt without harness")
	}

	want := []string{
		"tuios focus-window -s work win-2",
		"tuios new-window -s work",
		"tuios new-window -s work claude -- claude",
		"tuios new-window -s work --cwd " + work,
		"tuios new-window -s work --cwd " + work + " claude -- claude",
		"tuios new-window -s work antigravity -- agy",
		"tuios close-window -s work win-2",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}

	var gotArgs [][]string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		gotArgs = append(gotArgs, append([]string{name}, args...))
		return nil, nil
	})
	if _, err := DoTabAction(ctx, tu, TabRequest{
		Action:  "new",
		Cwd:     work,
		Harness: "codex",
		Prompt:  "refactor parser",
	}); err != nil {
		t.Fatalf("new codex with prompt: %v", err)
	}
	wantPrompt := []string{"tuios", "new-window", "-s", "work", "--cwd", work, "codex", "--", "codex", "--", "refactor parser"}
	if len(gotArgs) != 1 || !slices.Equal(gotArgs[0], wantPrompt) {
		t.Fatalf("tuios prompt args = %#v, want [%#v]", gotArgs, wantPrompt)
	}

	gotArgs = nil
	if _, err := DoTabAction(ctx, tu, TabRequest{
		Action:    "new",
		Workspace: "2",
		Cwd:       work,
	}); err != nil {
		t.Fatalf("new workspace+cwd: %v", err)
	}
	wantWs := []string{"tuios", "new-window", "-s", "work", "--workspace", "2", "--cwd", work}
	if len(gotArgs) != 1 || !slices.Equal(gotArgs[0], wantWs) {
		t.Fatalf("tuios workspace args = %#v, want [%#v]", gotArgs, wantWs)
	}
}

// TestTuiosTabsEmptyAndError pins the empty listing and query failure.
func TestTuiosTabsEmptyAndError(t *testing.T) {
	withRun(t, func(context.Context, string, ...string) ([]byte, error) {
		return []byte(`{"windows":[]}`), nil
	})
	if tabs, cwd, err := (tuiosMuxer{}).Tabs(context.Background(), Query{Shell: "tuios attach work"}); err != nil || tabs != nil || cwd != "" {
		t.Errorf("Tabs(empty) = (%+v, %q, %v), want (nil, \"\", nil)", tabs, cwd, err)
	}

	withRun(t, func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("daemon down")
	})
	if _, _, err := (tuiosMuxer{}).Tabs(context.Background(), Query{Shell: "tuios attach work"}); err == nil {
		t.Error("Tabs succeeded on a failed list-windows, want error")
	}
}

// TestTuiosEnsureAttachUnit verifies tuiosMuxer.EnsureAttachUnit: zero windows
// creates one window (passing -s when --shell names a session) and keeps the
// attach command unchanged; an existing window or listing error creates nothing.
func TestTuiosEnsureAttachUnit(t *testing.T) {
	t.Run("zero windows creates one window without session", func(t *testing.T) {
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[]}`), nil
			}
			return nil, nil
		})

		got := EnsureAttachUnit(context.Background(), tuiosMuxer{}, Query{Shell: "tuios attach"})
		if got != "" {
			t.Errorf("EnsureAttachUnit = %q, want empty", got)
		}
		want := []string{"tuios list-windows --json", "tuios new-window"}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})

	t.Run("zero windows creates one window with session flag", func(t *testing.T) {
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[]}`), nil
			}
			return nil, nil
		})

		got, err := (tuiosMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "tuios attach work"})
		if err != nil || got != "" {
			t.Errorf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		want := []string{"tuios list-windows -s work --json", "tuios new-window -s work"}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})

	t.Run("existing window does not create", func(t *testing.T) {
		calls := withRunLog(t, func(string, []string) ([]byte, error) {
			return []byte(`{"windows":[{"window_id":"w1","display_name":"sh","workspace":1,"focused":true}]}`), nil
		})

		got, err := (tuiosMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "tuios attach work"})
		if err != nil || got != "" {
			t.Errorf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		want := []string{"tuios list-windows -s work --json"}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})

	t.Run("list-windows error does not create", func(t *testing.T) {
		calls := withRunLog(t, func(string, []string) ([]byte, error) {
			return nil, errors.New("daemon down")
		})

		got, err := (tuiosMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "tuios attach"})
		if err != nil || got != "" {
			t.Errorf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		want := []string{"tuios list-windows --json"}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})
}

func TestTuiosProgramStatusTitleProgressAndCwdLabel(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "frontend")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resetTabStatusMemory()
	t.Cleanup(resetTabStatusMemory)

	listPayload, err := json.Marshal(map[string]any{
		"shell": "bash",
		"windows": []tuiosWindow{
			{
				WindowID:    "w1",
				Title:       "old osc title",
				DisplayName: "old osc title",
				Workspace:   2,
				Focused:     true,
				Cwd:         workDir,
				AgentState:  "needs_input",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
			return listPayload, nil
		}
		if name == "tuios" && len(args) > 0 && args[0] == "get-agent-state" {
			return []byte(`{"state":"needs_input","blocked_by":"approval","program_status":[{"state":"blocked","kind":"permission","app":"claude","title":"Ship v2 UI","msg":"Run npm publish?","progress":80}]}`), nil
		}
		return nil, errors.New("unexpected " + name)
	})

	tabs, _, err := Tabs(context.Background(), tuiosMuxer{}, Query{Shell: "tuios attach"})
	if err != nil || len(tabs) != 1 {
		t.Fatalf("Tabs = (%+v, %v)", tabs, err)
	}
	if tabs[0].Title != "Ship v2 UI" || tabs[0].App != "claude" || tabs[0].Workspace != "2" ||
		tabs[0].WorkspaceLabel != "" || tabs[0].CwdLabel != "frontend" {
		t.Errorf("tab[0] = (title=%q app=%q ws=%q wsLabel=%q cwdLabel=%q)",
			tabs[0].Title, tabs[0].App, tabs[0].Workspace, tabs[0].WorkspaceLabel, tabs[0].CwdLabel)
	}
	if tabs[0].Status == nil || tabs[0].Status.Progress == nil || *tabs[0].Status.Progress != 80 || tabs[0].Status.Since == "" {
		t.Errorf("tab[0].Status = %+v, want Progress=80 and non-empty Since", tabs[0].Status)
	}
}

// TestTuiosAttachRetargeter pins that only tuios opts into AttachRetargeter,
// how it builds the single-pane retarget command from a session's --shell, and
// that it resolves the focused window before doing so.
func TestTuiosAttachRetargeter(t *testing.T) {
	r, ok := Muxer(tuiosMuxer{}).(AttachRetargeter)
	if !ok || r == nil {
		t.Fatal("tuiosMuxer{} does not implement AttachRetargeter")
	}
	for _, m := range []Muxer{
		herdrMuxer{},
		zellijMuxer{},
		hcMuxer{},
		rexMuxer{},
		nil,
	} {
		if got, ok := m.(AttachRetargeter); ok {
			t.Errorf("%T unexpectedly implements AttachRetargeter: %v", m, got)
		}
	}

	cases := []struct {
		shell, window, want string
	}{
		{"tuios attach", "w1", "tuios pane-view -w w1"},
		{"tuios --server qa-x attach", "w1", "tuios --server qa-x pane-view -w w1"},
		{"tuios --server qa-x -- attach", "w1", "tuios --server qa-x pane-view -w w1"},
		{"tuios -- attach", "w1", "tuios pane-view -w w1"},
		{"tuios attach work", "w1", "tuios -s work pane-view -w w1"},
		{"tuios -s work new", "w1", "tuios -s work pane-view -w w1"},
		{"tuios", "w1", "tuios pane-view -w w1"},
		{"tuios pane-view -w w0", "w1", "tuios pane-view -w w1"},
		{"tuios attach", "", ""},
		{"herdr", "w1", ""},
	}
	for _, c := range cases {
		if got := tuiosPaneViewCmd(c.shell, c.window); got != c.want {
			t.Errorf("tuiosPaneViewCmd(%q, %q) = %q, want %q", c.shell, c.window, got, c.want)
		}
	}

	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
			return []byte(`{"windows":[{"window_id":"w-a","focused":false},{"window_id":"w-b","focused":true}]}`), nil
		}
		return nil, nil
	})
	if got := r.RetargetCmd(context.Background(), Query{Shell: "tuios --server qa-x attach"}); got != "tuios --server qa-x pane-view -w w-b" {
		t.Errorf("RetargetCmd = %q, want the focused window's pane-view", got)
	}
}

func TestTuiosCurrentSize(t *testing.T) {
	sq, ok := Muxer(tuiosMuxer{}).(SizeQuerier)
	if !ok {
		t.Fatal("tuiosMuxer does not implement SizeQuerier")
	}

	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
			return []byte(`{"windows":[
				{"window_id":"w-a","focused":false,"width":160,"height":42},
				{"window_id":"w-b","focused":true,"width":180,"height":48}
			]}`), nil
		}
		return nil, errors.New("unexpected " + name)
	})

	if cols, rows := sq.CurrentSize(context.Background(), Query{Shell: "tuios attach"}); cols != 180 || rows != 48 {
		t.Fatalf("CurrentSize(focused) = %dx%d, want 180x48", cols, rows)
	}
	if cols, rows := sq.CurrentSize(context.Background(), Query{Shell: "tuios attach", Unit: "w-a"}); cols != 160 || rows != 42 {
		t.Fatalf("CurrentSize(unit w-a) = %dx%d, want 160x42", cols, rows)
	}
}
