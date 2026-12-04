package node

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

// sameTab compares two tabs by their client-visible fields. Tab carries an
// unexported pane process-id list that never reaches a client, so a Tab struct
// literal is no longer comparable with ==.
func sameTab(a, b Tab) bool {
	return a.ID == b.ID && a.Title == b.Title && a.Workspace == b.Workspace &&
		a.WorkspaceLabel == b.WorkspaceLabel &&
		a.Active == b.Active && a.Harness == b.Harness && a.Status == b.Status
}

func TestNestingEnv(t *testing.T) {
	drop := []string{"TUNN_SSH", "TUNN_CACHE", "TERM", "TMUX", "TMUX_PANE",
		"HERDR_SOCKET_PATH", "HERDR_ANYTHING",
		"ZELLIJ", "ZELLIJ_SESSION_NAME", "ZELLIJ_PANE_ID",
		"REX_BLOCK", "REX_SERVER", "REX_BIN_DIR", "REX_ANYTHING"}
	for _, k := range drop {
		if !nestingEnv(k) {
			t.Errorf("nestingEnv(%q) = false, want true", k)
		}
	}
	// GNU screen is gone from the node, so its markers are no longer ours to
	// drop (STY/WINDOW are generic enough to be someone else's anyway).
	keep := []string{"PATH", "HOME", "LANG", "TERM_PROGRAM", "STYLE", "WINDOWS",
		"STY", "WINDOW", "WINDOWNAME"}
	for _, k := range keep {
		if nestingEnv(k) {
			t.Errorf("nestingEnv(%q) = true, want false", k)
		}
	}
}

// GNU screen is dropped from the node: it is not in the registry, so it is
// neither detected nor offered as a --shell choice. The name is spelled in
// two pieces so this file does not carry the literal the node no longer has.
func TestMuxersDropScreen(t *testing.T) {
	const dropped = "scr" + "een"
	for _, m := range muxers {
		if m.name == dropped || programName(m.attach) == dropped {
			t.Fatalf("the dropped muxer is still in the registry: %+v", m)
		}
	}
	for _, c := range shellChoices() {
		if c.label == dropped || c.value == dropped {
			t.Errorf("the dropped muxer is still offered by the picker: %+v", c)
		}
	}
}

func TestProgramName(t *testing.T) {
	cases := map[string]string{
		"tmux":                 "tmux",
		"/usr/bin/tmux":        "tmux",
		"tmux new -A -s main":  "tmux",
		"herdr --session work": "herdr",
		"rex":                  "rex",
		"rex --session work":   "rex",
		"  zellij  ":           "zellij",
		"":                     "",
	}
	for in, want := range cases {
		if got := programName(in); got != want {
			t.Errorf("programName(%q) = %q, want %q", in, got, want)
		}
	}
}

// withRun replaces the command runner for one test.
func withRun(t *testing.T, fn func(ctx context.Context, name string, args ...string) ([]byte, error)) {
	t.Helper()
	old := runContext
	runContext = fn
	t.Cleanup(func() { runContext = old })
}

func TestMuxerCwdTmuxTargetsClient(t *testing.T) {
	work := t.TempDir()
	var gotName string
	var gotArgs []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		gotName, gotArgs = name, args
		if name == "ps" {
			return []byte("ttys003\n"), nil
		}
		return []byte(work + "\n"), nil
	})
	if got := muxerCwd(context.Background(), term{pid: 42, shell: "tmux new -A -s main"}); got != work {
		t.Fatalf("muxerCwd = %q, want %q", got, work)
	}
	if gotName != "tmux" {
		t.Fatalf("ran %q, want tmux", gotName)
	}
	if want := "display-message -p -c /dev/ttys003 #{pane_current_path}"; strings.Join(gotArgs, " ") != want {
		t.Errorf("args = %q, want %q", strings.Join(gotArgs, " "), want)
	}
}

func TestMuxerCwdNoMuxer(t *testing.T) {
	withRun(t, func(_ context.Context, name string, _ ...string) ([]byte, error) {
		t.Fatalf("ran %q unexpectedly", name)
		return nil, nil
	})
	// pid 0: no process to name, so the registry reads nothing.
	if got := muxerCwd(context.Background(), term{shell: "bash -l"}); got != "" {
		t.Fatalf("muxerCwd = %q, want none", got)
	}
}

func TestMuxerCwdMuxerFailureFallsThrough(t *testing.T) {
	withRun(t, func(_ context.Context, name string, _ ...string) ([]byte, error) {
		return nil, context.DeadlineExceeded
	})
	if got := muxerCwd(context.Background(), term{pid: 42, shell: "tmux"}); got != "" {
		t.Fatalf("muxerCwd = %q, want none after a failed query", got)
	}
}

func TestHerdrPaneCwd(t *testing.T) {
	work := t.TempDir()
	out := []byte(`{"id":"cli:pane:current","result":{"pane":{"cwd":"/nope","foreground_cwd":` +
		strconv.Quote(work) + `,"focused":true},"type":"pane_current"}}`)
	if got := herdrPaneCwd(out); got != work {
		t.Fatalf("herdrPaneCwd = %q, want %q", got, work)
	}
	if got := herdrPaneCwd([]byte("not json")); got != "" {
		t.Fatalf("herdrPaneCwd(bad) = %q, want none", got)
	}
}

func TestZellijPaneCwd(t *testing.T) {
	work := t.TempDir()
	other := t.TempDir()
	out := []byte(`{"panes":[{"is_focused":false,"pane_cwd":` + strconv.Quote(other) +
		`},{"is_focused":true,"pane_cwd":` + strconv.Quote(work) + `}]}`)
	if got := zellijPaneCwd(out); got != work {
		t.Fatalf("zellijPaneCwd = %q, want %q", got, work)
	}
	if got := zellijPaneCwd([]byte("not json")); got != "" {
		t.Fatalf("zellijPaneCwd(bad) = %q, want none", got)
	}
}

func TestRexPaneCwd(t *testing.T) {
	work := t.TempDir()
	// The process reply names the foreground process's folder.
	process := []byte(`{"foreground":{"name":"vim","cwd":` + strconv.Quote(work) +
		`,"pid":123},"ancestors":[]}`)
	if got := rexPaneCwd(process); got != work {
		t.Fatalf("rexPaneCwd = %q, want %q", got, work)
	}
	// The pwd reply is a file:// URL of the folder the terminal reported.
	pwd := []byte(strconv.Quote("file://host" + work))
	if got := rexPaneCwd(pwd); got != work {
		t.Fatalf("rexPaneCwd(pwd) = %q, want %q", got, work)
	}
	// A result wrapper and a bare path both read.
	wrapped := []byte(`{"result":{"cwd":` + strconv.Quote(work) + `}}`)
	if got := rexPaneCwd(wrapped); got != work {
		t.Fatalf("rexPaneCwd(result) = %q, want %q", got, work)
	}
	if got := rexPaneCwd([]byte(strconv.Quote(work))); got != work {
		t.Fatalf("rexPaneCwd(string) = %q, want %q", got, work)
	}
	if got := rexPaneCwd([]byte("not json")); got != "" {
		t.Fatalf("rexPaneCwd(bad) = %q, want none", got)
	}
	// A folder that is not there is no answer.
	if got := rexPaneCwd([]byte(`{"cwd":"/nope/nowhere"}`)); got != "" {
		t.Fatalf("rexPaneCwd(missing) = %q, want none", got)
	}
}

func TestRexCwdPwdFallback(t *testing.T) {
	work := t.TempDir()
	var ran []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		call := name + " " + strings.Join(args, " ")
		ran = append(ran, call)
		if call == "rex block call pwd" {
			return []byte(strconv.Quote("file://host" + work)), nil
		}
		return []byte(`{"foreground":{"cwd":"/nope/nowhere"}}`), nil
	})
	if got := rexCwd(context.Background(), term{}); got != work {
		t.Fatalf("rexCwd = %q, want %q", got, work)
	}
	want := []string{"rex block call process", "rex block call pwd"}
	if strings.Join(ran, ", ") != strings.Join(want, ", ") {
		t.Fatalf("ran %q, want %q", ran, want)
	}
}

// withRunLog replaces the command runner and records every call as
// "name arg arg…", for the tab tests below.
func withRunLog(t *testing.T, fn func(name string, args []string) ([]byte, error)) *[]string {
	t.Helper()
	var calls []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
		return fn(name, args)
	})
	return &calls
}

func TestTmuxTabs(t *testing.T) {
	work := t.TempDir()
	calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
		switch {
		case name == "ps":
			return []byte("ttys003\n"), nil
		case name == "tmux" && args[0] == "display-message":
			return []byte("$3\n"), nil
		case name == "tmux" && args[0] == "list-windows":
			return []byte("@0	agents	1	" + work + "\n@1	logs	0	/nope\n"), nil
		}
		return nil, errors.New("unexpected " + name)
	})

	tabs, cwd := tmuxTabs(context.Background(), term{pid: 42, shell: "tmux new -A -s tunn"})
	if cwd != work {
		t.Fatalf("cwd = %q, want %q", cwd, work)
	}
	if len(tabs) != 2 {
		t.Fatalf("tabs = %+v, want 2", tabs)
	}
	if !sameTab(tabs[0], Tab{ID: "@0", Title: "agents", Active: true}) {
		t.Errorf("tab 0 = %+v", tabs[0])
	}
	if !sameTab(tabs[1], Tab{ID: "@1", Title: "logs", Active: false}) {
		t.Errorf("tab 1 = %+v", tabs[1])
	}
	// The listing names the client's session, read off the client's tty.
	want := "tmux list-windows -F " + tmuxTabFormat + " -t $3"
	if got := (*calls)[len(*calls)-1]; got != want {
		t.Errorf("last call = %q, want %q", got, want)
	}
}

func TestTmuxTabActions(t *testing.T) {
	calls := withRunLog(t, func(string, []string) ([]byte, error) { return nil, nil })
	ctx := context.Background()
	tm := term{shell: "tmux new -A -s tunn"}
	for _, tc := range []struct{ action, id, ws string }{
		{"select", "@1", ""},
		{"new", "", ""},
		{"close", "@2", ""},
	} {
		if err := muxerTabAction(ctx, tm, tc.action, tc.id, tc.ws, ""); err != nil {
			t.Fatalf("%s: %v", tc.action, err)
		}
	}
	want := []string{"tmux select-window -t @1", "tmux new-window", "tmux kill-window -t @2"}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}

	// When the client's tty resolves a session id, new-window targets it.
	scoped := withRunLog(t, func(name string, args []string) ([]byte, error) {
		switch name {
		case "ps":
			return []byte("pts/7\n"), nil
		case "tmux":
			if len(args) > 0 && args[0] == "display-message" {
				return []byte("$3\n"), nil
			}
		}
		return nil, nil
	})
	if err := muxerTabAction(ctx, term{pid: 42, shell: "tmux new -A -s tunn"}, "new", "", "", ""); err != nil {
		t.Fatalf("scoped new: %v", err)
	}
	if got := (*scoped)[len(*scoped)-1]; got != "tmux new-window -t $3" {
		t.Errorf("scoped new ran %q, want %q", got, "tmux new-window -t $3")
	}
}

func TestHerdrTabsParse(t *testing.T) {
	out := []byte(`{"result":{"tabs":[` +
		`{"tab_id":"w1:t1","workspace_id":"w1","number":1,"label":"agents","focused":true,"pane_count":1},` +
		`{"tab_id":"w1:t2","workspace_id":"w1","number":2,"label":"logs","focused":false,"pane_count":1}]}}`)
	tabs := herdrTabsParse(out)
	if len(tabs) != 2 {
		t.Fatalf("tabs = %+v, want 2", tabs)
	}
	if !sameTab(tabs[0], Tab{ID: "w1:t1", Title: "agents", Workspace: "w1", Active: true}) {
		t.Errorf("tab 0 = %+v", tabs[0])
	}
	if !sameTab(tabs[1], Tab{ID: "w1:t2", Title: "logs", Workspace: "w1", Active: false}) {
		t.Errorf("tab 1 = %+v", tabs[1])
	}
	if got := herdrTabsParse([]byte("not json")); got != nil {
		t.Errorf("herdrTabsParse(bad) = %+v, want none", got)
	}
}

func TestHerdrTabs(t *testing.T) {
	work := t.TempDir()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "herdr" && args[0] == "pane" && args[1] == "current":
			return []byte(`{"result":{"pane":{"foreground_cwd":` + strconv.Quote(work) + `}}}`), nil
		case name == "herdr" && args[0] == "tab":
			return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","workspace_id":"w1","label":"agents","focused":true}]}}`), nil
		case name == "herdr" && args[0] == "workspace":
			return []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"backend"},{"workspace_id":"w2","label":"docs"}]}}`), nil
		case name == "herdr" && args[0] == "pane" && args[1] == "list":
			return []byte(`{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true}]}}`), nil
		}
		return nil, errors.New("unexpected " + name)
	})
	tabs, cwd := herdrTabs(context.Background(), term{shell: "herdr"})
	if cwd != work {
		t.Fatalf("cwd = %q, want %q", cwd, work)
	}
	if len(tabs) != 1 || tabs[0].ID != "w1:p1" || tabs[0].Workspace != "w1" || !tabs[0].Active {
		t.Fatalf("tabs = %+v", tabs)
	}
	// The tab's workspace id resolves to herdr's human label.
	if tabs[0].WorkspaceLabel != "backend" {
		t.Errorf("workspace label = %q, want %q", tabs[0].WorkspaceLabel, "backend")
	}
}

// TestHerdrWorkspaceLabels pins the label merge: the id → label map comes from
// `herdr workspace list`, a workspace herdr reports without a label leaves
// the tab's label empty, and an unparseable listing is not an error.
func TestHerdrWorkspaceLabels(t *testing.T) {
	labels := herdrWorkspacesParse([]byte(`{"result":{"workspaces":[` +
		`{"workspace_id":"w1","label":"backend"},` +
		`{"workspace_id":"w2","label":""},` +
		`{"workspace_id":"","label":"orphan"}]}}`))
	if labels["w1"] != "backend" {
		t.Errorf("labels[w1] = %q, want backend", labels["w1"])
	}
	if _, ok := labels["w2"]; ok {
		t.Errorf("a workspace with no label was recorded: %v", labels)
	}
	if _, ok := labels[""]; ok {
		t.Errorf("an unnamed workspace was recorded: %v", labels)
	}
	if got := herdrWorkspacesParse([]byte("not json")); got != nil {
		t.Errorf("herdrWorkspacesParse(bad) = %+v, want none", got)
	}

	tabs := []Tab{
		{ID: "w1:t1", Workspace: "w1"},
		{ID: "w3:t1", Workspace: "w3"},
	}
	herdrMergeWorkspaceLabels(tabs, labels)
	if tabs[0].WorkspaceLabel != "backend" {
		t.Errorf("tab w1 label = %q, want backend", tabs[0].WorkspaceLabel)
	}
	if tabs[1].WorkspaceLabel != "" {
		t.Errorf("tab w3 label = %q, want empty", tabs[1].WorkspaceLabel)
	}
}

func TestHerdrTabActions(t *testing.T) {
	calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
		// The unit → tab / pane lookups read `herdr pane list`.
		if name == "herdr" && len(args) >= 2 && args[0] == "pane" && args[1] == "list" {
			return []byte(`{"result":{"panes":[` +
				`{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1"},` +
				`{"pane_id":"w1:p2","terminal_id":"term_2","tab_id":"w1:t2"}]}}`), nil
		}
		return nil, nil
	})
	ctx := context.Background()
	hd := term{shell: "herdr"}
	for _, tc := range []struct{ action, id, ws string }{
		{"select", "w1:p2", ""},
		{"new", "", "w1"},
		{"new", "", ""},
		{"close", "w1:p1", ""},
	} {
		if err := muxerTabAction(ctx, hd, tc.action, tc.id, tc.ws, ""); err != nil {
			t.Fatalf("%s %s: %v", tc.action, tc.id, err)
		}
	}
	// A unit id is resolved to its tab (focus) or pane (close) first, and a
	// select then walks the tab's pane focus toward the picked pane: the walk
	// resolves the unit again and reads the tab's layout, and stops there
	// because this stand-in answers nothing about that layout.
	want := []string{
		"herdr pane list",
		"herdr tab focus w1:t2",
		"herdr pane list",
		"herdr pane layout --pane w1:p2",
		"herdr tab create --focus --workspace w1",
		"herdr tab create --focus",
		"herdr pane list",
		"herdr pane close w1:p1",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

// TestNewTabHarness drives {"action":"new","workspace":"w1F","harness":<h>}
// through every muxer and pins the argv each one issues: herdr creates the
// tab and runs the command in its root pane, tmux sends it into the new
// window, zellij passes it to new-tab. An empty harness issues exactly the
// plain new-tab command each muxer issued before.
func TestNewTabHarness(t *testing.T) {
	// herdr answers tab create with the new tab's root pane id.
	herdrReply := func(string, []string) ([]byte, error) {
		return []byte(`{"result":{"root_pane":{"pane_id":"w1F:p9"}}}`), nil
	}
	tmuxShell := "tmux new -A -s tunn"
	zellijShell := "zellij attach -c tunn"
	cases := []struct {
		name    string
		shell   string
		fn      func(string, []string) ([]byte, error)
		harness string
		want    []string
	}{
		{"tmux plain", tmuxShell, nil, "", []string{"tmux new-window"}},
		{"tmux claude", tmuxShell, nil, "claude", []string{"tmux new-window", "tmux send-keys claude Enter"}},
		{"tmux codex", tmuxShell, nil, "codex", []string{"tmux new-window", "tmux send-keys codex Enter"}},
		{"tmux opencode", tmuxShell, nil, "opencode", []string{"tmux new-window", "tmux send-keys opencode Enter"}},
		{"tmux pi", tmuxShell, nil, "pi", []string{"tmux new-window", "tmux send-keys pi Enter"}},
		{"tmux antigravity", tmuxShell, nil, "antigravity", []string{"tmux new-window", "tmux send-keys agy Enter"}},
		{"herdr plain", "herdr", herdrReply, "", []string{"herdr tab create --focus --workspace w1F"}},
		{"herdr claude", "herdr", herdrReply, "claude", []string{"herdr tab create --focus --workspace w1F", "herdr pane run w1F:p9 claude"}},
		{"herdr codex", "herdr", herdrReply, "codex", []string{"herdr tab create --focus --workspace w1F", "herdr pane run w1F:p9 codex"}},
		{"herdr opencode", "herdr", herdrReply, "opencode", []string{"herdr tab create --focus --workspace w1F", "herdr pane run w1F:p9 opencode"}},
		{"herdr pi", "herdr", herdrReply, "pi", []string{"herdr tab create --focus --workspace w1F", "herdr pane run w1F:p9 pi"}},
		{"herdr antigravity", "herdr", herdrReply, "antigravity", []string{"herdr tab create --focus --workspace w1F", "herdr pane run w1F:p9 agy"}},
		{"zellij plain", zellijShell, nil, "", []string{"zellij action new-tab"}},
		{"zellij claude", zellijShell, nil, "claude", []string{"zellij action new-tab -- claude"}},
		{"zellij codex", zellijShell, nil, "codex", []string{"zellij action new-tab -- codex"}},
		{"zellij opencode", zellijShell, nil, "opencode", []string{"zellij action new-tab -- opencode"}},
		{"zellij pi", zellijShell, nil, "pi", []string{"zellij action new-tab -- pi"}},
		{"zellij antigravity", zellijShell, nil, "antigravity", []string{"zellij action new-tab -- agy"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fn := tc.fn
			if fn == nil {
				fn = func(string, []string) ([]byte, error) { return nil, nil }
			}
			calls := withRunLog(t, fn)
			if err := muxerTabAction(context.Background(), term{shell: tc.shell}, "new", "", "w1F", tc.harness); err != nil {
				t.Fatalf("new: %v", err)
			}
			if strings.Join(*calls, ", ") != strings.Join(tc.want, ", ") {
				t.Errorf("ran %q, want %q", *calls, tc.want)
			}
		})
	}
}

// TestNormalizeHarness pins the muxer-label → canonical-vocabulary mapping,
// including Antigravity, whose label may be the product name or the launcher.
func TestNormalizeHarness(t *testing.T) {
	cases := map[string]string{
		"claude":          harnessClaude,
		"claude-code":     harnessClaude,
		"claudecode":      harnessClaude,
		"codex":           harnessCodex,
		"codex-cli":       harnessCodex,
		"opencode":        harnessOpencode,
		"open-code":       harnessOpencode,
		"pi":              harnessPi,
		"pi-coding-agent": harnessPi,
		"antigravity":     harnessAntigravity,
		"agy":             harnessAntigravity,
		"Antigravity":     harnessAntigravity,
		"":                "",
		"bogus":           "",
	}
	for in, want := range cases {
		if got := normalizeHarness(in); got != want {
			t.Errorf("normalizeHarness(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestZellijTabsParse(t *testing.T) {
	work := t.TempDir()
	// A bare array (current zellij): panes of two tabs, the focused one in the
	// second; tab order follows first sighting, panes collapse into one tab.
	out := []byte(`[` +
		`{"tab_id":0,"tab_name":"Tab #1","is_focused":false,"pane_cwd":"/nope"},` +
		`{"tab_id":1,"tab_name":"editor","is_focused":true,"pane_cwd":` + strconv.Quote(work) + `},` +
		`{"tab_id":1,"tab_name":"editor","is_focused":false,"pane_cwd":"/nope"}]`)
	tabs, cwd := zellijTabsParse(zellijPanes(out))
	if cwd != work {
		t.Fatalf("cwd = %q, want %q", cwd, work)
	}
	if len(tabs) != 2 {
		t.Fatalf("tabs = %+v, want 2", tabs)
	}
	if !sameTab(tabs[0], Tab{ID: "0", Title: "Tab #1"}) {
		t.Errorf("tab 0 = %+v", tabs[0])
	}
	if !sameTab(tabs[1], Tab{ID: "1", Title: "editor", Active: true}) {
		t.Errorf("tab 1 = %+v", tabs[1])
	}
	// Older zellij wraps the array in {"panes":[…]}; both read.
	wrapped := []byte(`{"panes":[{"tab_id":2,"tab_name":"logs","is_focused":true,"pane_cwd":` + strconv.Quote(work) + `}]}`)
	if got, _ := zellijTabsParse(zellijPanes(wrapped)); len(got) != 1 || got[0].Title != "logs" {
		t.Errorf("wrapped listing = %+v", got)
	}
	if got := zellijPanes([]byte("not json")); got != nil {
		t.Errorf("zellijPanes(bad) = %+v, want none", got)
	}
}

func TestZellijTabActions(t *testing.T) {
	calls := withRunLog(t, func(string, []string) ([]byte, error) { return nil, nil })
	ctx := context.Background()
	zl := term{shell: "zellij attach -c tunn"}
	for _, tc := range []struct{ action, id string }{
		{"select", "2"},
		{"new", ""},
		{"close", "2"},
	} {
		if err := muxerTabAction(ctx, zl, tc.action, tc.id, "", ""); err != nil {
			t.Fatalf("%s: %v", tc.action, err)
		}
	}
	want := []string{
		"zellij action go-to-tab-by-id 2",
		"zellij action new-tab",
		"zellij action close-tab-by-id 2",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

func TestMuxerTabActionErrors(t *testing.T) {
	withRun(t, func(_ context.Context, name string, _ ...string) ([]byte, error) {
		t.Fatalf("ran %q unexpectedly", name)
		return nil, nil
	})
	ctx := context.Background()
	if err := muxerTabAction(ctx, term{shell: "bash -l"}, "select", "@0", "", ""); err == nil {
		t.Error("a plain shell accepted a tab action")
	}
	if err := muxerTabAction(ctx, term{shell: "rex"}, "select", "1", "", ""); err == nil {
		t.Error("rex accepted a tab action")
	}
	if err := muxerTabAction(ctx, term{shell: "tmux"}, "select", "", "", ""); err == nil {
		t.Error("select without an id was accepted")
	}
	if err := muxerTabAction(ctx, term{shell: "tmux"}, "nope", "@0", "", ""); err == nil {
		t.Error("an unknown action was accepted")
	}
	// An unknown harness must fail before any tab is created, whatever the
	// muxer, so a mistyped name never leaves a dead tab behind.
	for _, shell := range []string{"tmux new -A -s tunn", "herdr", "zellij attach -c tunn"} {
		if err := muxerTabAction(ctx, term{shell: shell}, "new", "", "w1F", "gpt"); err == nil {
			t.Errorf("%s accepted an unknown harness", shell)
		}
	}
}

// TestTermStateContract pins the JSON shape both control channels carry: the
// pinned TermState object, keyed exactly as the Flutter / web clients read it.
func TestTermStateContract(t *testing.T) {
	work := t.TempDir()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "ps":
			return []byte("ttys003\n"), nil
		case name == "tmux" && args[0] == "display-message":
			return []byte("$0\n"), nil
		case name == "tmux" && args[0] == "list-windows":
			return []byte("@0	agents	1	" + work + "\n"), nil
		}
		return nil, errors.New("unexpected " + name)
	})

	b, err := json.Marshal(termState(context.Background(), term{pid: 42, shell: "tmux new -A -s tunn"}))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("state keys = %v, want cwd, stats, muxer, tabs", keys(got))
	}
	if c := string(got["cwd"]); c != strconv.Quote(work) {
		t.Errorf("cwd = %s, want %q", c, work)
	}
	if m := string(got["muxer"]); m != `"tmux"` {
		t.Errorf("muxer = %s, want \"tmux\"", m)
	}
	var st struct {
		CPU, Mem, Disk *int
	}
	if err := json.Unmarshal(got["stats"], &st); err != nil || st.CPU == nil || st.Mem == nil || st.Disk == nil {
		t.Errorf("stats = %s (err %v), want cpu/mem/disk", got["stats"], err)
	}
	var tabs []map[string]json.RawMessage
	if err := json.Unmarshal(got["tabs"], &tabs); err != nil {
		t.Fatal(err)
	}
	if len(tabs) != 1 || len(tabs[0]) != 3 {
		t.Fatalf("tabs = %s, want one tab of id/title/active", got["tabs"])
	}
	if string(tabs[0]["id"]) != `"@0"` || string(tabs[0]["title"]) != `"agents"` || string(tabs[0]["active"]) != "true" {
		t.Errorf("tab = %s", got["tabs"])
	}
}

// A plain shell has no muxer: the state carries the status sample only, and
// the optional keys stay out of the JSON entirely.
func TestTermStatePlainShell(t *testing.T) {
	withRun(t, func(_ context.Context, name string, _ ...string) ([]byte, error) {
		t.Fatalf("ran %q unexpectedly", name)
		return nil, nil
	})
	b, err := json.Marshal(termState(context.Background(), term{}))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("state keys = %v, want stats only", keys(got))
	}
	if _, ok := got["stats"]; !ok {
		t.Fatalf("state = %s, want stats", b)
	}
}

// TestTabWireFields pins the wire names shared with the Flutter tab selector:
// a herdr tab carries its workspace_label, an unlabelled tab omits it, and a
// tab action request reads harness off both control channels.
func TestTabWireFields(t *testing.T) {
	b, err := json.Marshal(Tab{ID: "w1F:t1", Title: "agents", Workspace: "w1F", WorkspaceLabel: "backend", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if string(got["workspace_label"]) != `"backend"` {
		t.Errorf("workspace_label = %s, want \"backend\"", got["workspace_label"])
	}
	// A tab with no label omits the key (tmux / zellij).
	b, err = json.Marshal(Tab{ID: "@0", Title: "agents"})
	if err != nil {
		t.Fatal(err)
	}
	var bare map[string]json.RawMessage
	if err := json.Unmarshal(b, &bare); err != nil {
		t.Fatal(err)
	}
	if _, ok := bare["workspace_label"]; ok {
		t.Errorf("an unlabelled tab carried workspace_label: %s", b)
	}
	// The tab action request reads harness off both control channels.
	var req tabRequest
	if err := json.Unmarshal([]byte(`{"action":"new","workspace":"w1F","harness":"claude"}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.Harness != "claude" || req.Workspace != "w1F" {
		t.Errorf("tabRequest = %+v", req)
	}
}

func keys(m map[string]json.RawMessage) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ── OSC 7501 agent status ──────────────────────────────────────────────────

// TestHerdrTabStatusParse reads herdr's per-tab status in each shape it is
// seen in: a nested status object, flat fields, a bare agent_status string,
// and per-pane records nested in the tab (rolled up by priority).
func TestHerdrTabStatusParse(t *testing.T) {
	out := []byte(`{"result":{"tabs":[` +
		// Nested status object on the tab.
		`{"tab_id":"w1:t1","workspace_id":"w1","label":"agents","focused":true,` +
		`"status":{"state":"blocked","kind":"permission","msg":"Allow git push?"}},` +
		// Flat fields on the tab.
		`{"tab_id":"w1:t2","workspace_id":"w1","label":"flat","state":"working"},` +
		// A bare agent_status string, which carries no kind or message.
		`{"tab_id":"w1:t3","workspace_id":"w1","label":"bare","agent_status":"done"},` +
		// No status at all.
		`{"tab_id":"w1:t4","workspace_id":"w1","label":"quiet"},` +
		// Pane-level status nested in the tab.
		`{"tab_id":"w1:t5","workspace_id":"w1","label":"panes","panes":[` +
		`{"pane_id":"w1:p1","status":{"state":"done"}},` +
		`{"pane_id":"w1:p2","status":{"state":"blocked","kind":"question","msg":"Which branch?"}}` +
		`]}]}}`)
	tabs := herdrTabsParse(out)
	if len(tabs) != 5 {
		t.Fatalf("tabs = %+v, want 5", tabs)
	}
	want := []*AgentStatus{
		{State: "blocked", Kind: "permission", Msg: "Allow git push?"},
		{State: "working"},
		{State: "done"},
		nil, // w1:t4 reports no status (w1:t5 is checked below)
	}
	for i, w := range want {
		if w == nil {
			if tabs[i].Status != nil {
				t.Errorf("tab %d status = %+v, want none", i, tabs[i].Status)
			}
			continue
		}
		if tabs[i].Status == nil || *tabs[i].Status != *w {
			t.Errorf("tab %d status = %+v, want %+v", i, tabs[i].Status, w)
		}
	}
	// The pane rollup picks blocked over done.
	if got := tabs[4].Status; got == nil || got.State != "blocked" || got.Kind != "question" || got.Msg != "Which branch?" {
		t.Errorf("rolled-up pane status = %+v", got)
	}
}

// TestHerdrStatusTolerantShapes: an unknown state, or an unknown agent_status,
// yields no status rather than a guessed one.
func TestHerdrStatusTolerantShapes(t *testing.T) {
	out := []byte(`{"result":{"tabs":[` +
		`{"tab_id":"w1:t1","label":"unknown","agent_status":"unknown"},` +
		`{"tab_id":"w1:t2","label":"bogus","status":{"state":"thinking"}},` +
		`{"tab_id":"w1:t3","label":"pending","agent_status":"pending"}]}}`)
	for _, tab := range herdrTabsParse(out) {
		if tab.Status != nil {
			t.Errorf("tab %s status = %+v, want none", tab.ID, tab.Status)
		}
	}
}

// TestHerdrPaneListStatus: `herdr pane list` supplies each unit's status, id
// and focus; a split tab becomes one unit per pane, each named from the pane's
// label chain.
func TestHerdrPaneListStatus(t *testing.T) {
	work := t.TempDir()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "herdr" && args[0] == "pane" && args[1] == "current":
			return []byte(`{"result":{"pane":{"foreground_cwd":` + strconv.Quote(work) + `}}}`), nil
		case name == "herdr" && args[0] == "tab":
			return []byte(`{"result":{"tabs":[` +
				`{"tab_id":"w1:t1","workspace_id":"w1","label":"agents","focused":true},` +
				`{"tab_id":"w1:t2","workspace_id":"w1","label":"logs","focused":false}]}}`), nil
		case name == "herdr" && args[0] == "pane" && args[1] == "list":
			return []byte(`{"result":{"panes":[` +
				`{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true,"agent_status":"working"},` +
				`{"pane_id":"w1:p2","terminal_id":"term_2","tab_id":"w1:t1","status":{"state":"blocked","kind":"auth","msg":"Sign in"}},` +
				`{"pane_id":"w1:p3","terminal_id":"term_3","tab_id":"w1:t2","status":{"state":"done"}}]}}`), nil
		}
		return nil, errors.New("unexpected " + name)
	})
	tabs, cwd := herdrTabs(context.Background(), term{shell: "herdr"})
	if cwd != work {
		t.Fatalf("cwd = %q, want %q", cwd, work)
	}
	// One unit per pane, ordered by (workspace, tab, pane).
	if len(tabs) != 3 {
		t.Fatalf("tabs = %+v, want 3", tabs)
	}
	wantIDs := []string{"w1:p1", "w1:p2", "w1:p3"}
	for i, id := range wantIDs {
		if tabs[i].ID != id {
			t.Errorf("tab %d id = %q, want %q", i, tabs[i].ID, id)
		}
	}
	// The tab name is shown and the pane index disambiguates the split tab.
	if tabs[0].Title != "agents · 1" || tabs[1].Title != "agents · 2" || tabs[2].Title != "logs" {
		t.Errorf("titles = %q/%q/%q, want agents · 1/agents · 2/logs",
			tabs[0].Title, tabs[1].Title, tabs[2].Title)
	}
	if got := tabs[0].Status; got == nil || got.State != "working" {
		t.Errorf("tab 0 status = %+v", got)
	}
	if got := tabs[1].Status; got == nil || got.State != "blocked" || got.Kind != "auth" || got.Msg != "Sign in" {
		t.Errorf("tab 1 status = %+v", got)
	}
	if got := tabs[2].Status; got == nil || got.State != "done" {
		t.Errorf("tab 2 status = %+v", got)
	}
	// No pane is selected yet: the focused pane's unit is the active one.
	if !tabs[0].Active || tabs[1].Active || tabs[2].Active {
		t.Errorf("active = %v/%v/%v, want the focused pane", tabs[0].Active, tabs[1].Active, tabs[2].Active)
	}
}

// TestZellijTabStatusParse rolls a tab's panes up by priority, and reports no
// status when the zellij version exposes none.
func TestZellijTabStatusParse(t *testing.T) {
	work := t.TempDir()
	out := []byte(`[` +
		`{"tab_id":0,"tab_name":"Tab #1","is_focused":false,"pane_cwd":"/nope",` +
		`"status":{"state":"done"}},` +
		`{"tab_id":0,"tab_name":"Tab #1","is_focused":false,"pane_cwd":"/nope",` +
		`"status":{"state":"error"}},` +
		`{"tab_id":1,"tab_name":"editor","is_focused":true,"pane_cwd":` + strconv.Quote(work) + `,` +
		`"agent_status":"working"},` +
		`{"tab_id":1,"tab_name":"editor","is_focused":false,"pane_cwd":"/nope",` +
		`"status":{"state":"blocked","kind":"question","msg":"Continue?"}}]`)
	tabs, cwd := zellijTabsParse(zellijPanes(out))
	if cwd != work {
		t.Fatalf("cwd = %q, want %q", cwd, work)
	}
	if len(tabs) != 2 {
		t.Fatalf("tabs = %+v, want 2", tabs)
	}
	if got := tabs[0].Status; got == nil || got.State != "error" {
		t.Errorf("tab 0 status = %+v, want error over done", got)
	}
	if got := tabs[1].Status; got == nil || got.State != "blocked" || got.Kind != "question" || got.Msg != "Continue?" {
		t.Errorf("tab 1 status = %+v, want the blocked pane", got)
	}

	// A version that reports no status leaves every tab's status nil.
	quiet := []byte(`[{"tab_id":0,"tab_name":"shell","is_focused":true,"pane_cwd":"/nope"}]`)
	qt, _ := zellijTabsParse(zellijPanes(quiet))
	if len(qt) != 1 || qt[0].Status != nil {
		t.Errorf("quiet zellij tabs = %+v, want one status-less tab", qt)
	}
}

// TestTmuxTabsNeverStatus: tmux is excluded from the agent layer, so no tmux
// tab ever carries a status, whatever the listing holds.
func TestTmuxTabsNeverStatus(t *testing.T) {
	work := t.TempDir()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "ps":
			return []byte("ttys003\n"), nil
		case name == "tmux" && args[0] == "display-message":
			return []byte("$3\n"), nil
		case name == "tmux" && args[0] == "list-windows":
			return []byte("@0	agents	1	" + work + "\n@1	logs	0	/nope\n"), nil
		}
		return nil, errors.New("unexpected " + name)
	})
	tabs, _ := tmuxTabs(context.Background(), term{pid: 42, shell: "tmux new -A -s tunn"})
	if len(tabs) != 2 {
		t.Fatalf("tabs = %+v, want 2", tabs)
	}
	for _, tab := range tabs {
		if tab.Status != nil {
			t.Errorf("tmux tab %s status = %+v, want none", tab.ID, tab.Status)
		}
	}
}

// TestTermStateStatusContract pins where a status does and does not appear:
// a plain shell carries it at the top level, a muxer carries it per tab, and
// tmux carries it nowhere.
func TestTermStateStatusContract(t *testing.T) {
	work := t.TempDir()
	blocked := esc + "state=blocked:kind=permission:msg=QWxsb3cgZ2l0IHB1c2g/" + st

	// A plain shell: the sniffer's status is the terminal's status.
	sniff := newOscSniffer()
	sniff.Write([]byte(blocked))
	b, err := json.Marshal(termState(context.Background(), term{status: sniff}))
	if err != nil {
		t.Fatal(err)
	}
	var plain map[string]json.RawMessage
	if err := json.Unmarshal(b, &plain); err != nil {
		t.Fatal(err)
	}
	if len(plain) != 2 {
		t.Fatalf("plain-shell keys = %v, want stats and status", keys(plain))
	}
	if got := string(plain["status"]); got != `{"state":"blocked","kind":"permission","msg":"Allow git push?"}` {
		t.Errorf("plain-shell status = %s", got)
	}
	if _, ok := plain["muxer"]; ok {
		t.Errorf("plain shell carried a muxer: %s", b)
	}

	// herdr: the status lives on the tab, never at the top level.
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "herdr" && args[0] == "pane" && args[1] == "current":
			return []byte(`{"result":{"pane":{"foreground_cwd":` + strconv.Quote(work) + `}}}`), nil
		case name == "herdr" && args[0] == "tab":
			return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","workspace_id":"w1","label":"agents","focused":true,` +
				`"status":{"state":"blocked","kind":"permission","msg":"Allow git push?"}}]}}`), nil
		case name == "herdr" && args[0] == "pane" && args[1] == "list":
			return []byte(`{"result":{"panes":[]}}`), nil
		}
		return nil, errors.New("unexpected " + name)
	})
	b, err = json.Marshal(termState(context.Background(), term{shell: "herdr", status: sniff}))
	if err != nil {
		t.Fatal(err)
	}
	var hd map[string]json.RawMessage
	if err := json.Unmarshal(b, &hd); err != nil {
		t.Fatal(err)
	}
	if _, ok := hd["status"]; ok {
		t.Errorf("herdr state carried a top-level status: %s", b)
	}
	var hdTabs []map[string]json.RawMessage
	if err := json.Unmarshal(hd["tabs"], &hdTabs); err != nil {
		t.Fatal(err)
	}
	if len(hdTabs) != 1 {
		t.Fatalf("herdr tabs = %s", hd["tabs"])
	}
	if got := string(hdTabs[0]["status"]); got != `{"state":"blocked","kind":"permission","msg":"Allow git push?"}` {
		t.Errorf("herdr tab status = %s", got)
	}

	// tmux: nowhere, even with the sniffer reporting a status.
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "ps":
			return []byte("ttys003\n"), nil
		case name == "tmux" && args[0] == "display-message":
			return []byte("$0\n"), nil
		case name == "tmux" && args[0] == "list-windows":
			return []byte("@0	agents	1	" + work + "\n"), nil
		}
		return nil, errors.New("unexpected " + name)
	})
	b, err = json.Marshal(termState(context.Background(), term{pid: 42, shell: "tmux new -A -s tunn", status: sniff}))
	if err != nil {
		t.Fatal(err)
	}
	var tm map[string]json.RawMessage
	if err := json.Unmarshal(b, &tm); err != nil {
		t.Fatal(err)
	}
	if _, ok := tm["status"]; ok {
		t.Errorf("tmux state carried a top-level status: %s", b)
	}
	var tmTabs []map[string]json.RawMessage
	if err := json.Unmarshal(tm["tabs"], &tmTabs); err != nil {
		t.Fatal(err)
	}
	if len(tmTabs) != 1 || len(tmTabs[0]) != 3 {
		t.Fatalf("tmux tabs = %s, want one id/title/active tab", tm["tabs"])
	}
	if _, ok := tmTabs[0]["status"]; ok {
		t.Errorf("tmux tab carried a status: %s", tm["tabs"])
	}
}
