package node

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
)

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
	if tabs[0] != (Tab{ID: "@0", Title: "agents", Active: true}) {
		t.Errorf("tab 0 = %+v", tabs[0])
	}
	if tabs[1] != (Tab{ID: "@1", Title: "logs", Active: false}) {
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
		if err := muxerTabAction(ctx, tm, tc.action, tc.id, tc.ws); err != nil {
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
	if err := muxerTabAction(ctx, term{pid: 42, shell: "tmux new -A -s tunn"}, "new", "", ""); err != nil {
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
	if tabs[0] != (Tab{ID: "w1:t1", Title: "agents", Workspace: "w1", Active: true}) {
		t.Errorf("tab 0 = %+v", tabs[0])
	}
	if tabs[1] != (Tab{ID: "w1:t2", Title: "logs", Workspace: "w1", Active: false}) {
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
		case name == "herdr" && args[0] == "pane":
			return []byte(`{"result":{"pane":{"foreground_cwd":` + strconv.Quote(work) + `}}}`), nil
		case name == "herdr" && args[0] == "tab":
			return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","workspace_id":"w1","label":"agents","focused":true}]}}`), nil
		}
		return nil, errors.New("unexpected " + name)
	})
	tabs, cwd := herdrTabs(context.Background(), term{shell: "herdr"})
	if cwd != work {
		t.Fatalf("cwd = %q, want %q", cwd, work)
	}
	if len(tabs) != 1 || tabs[0].ID != "w1:t1" || tabs[0].Workspace != "w1" || !tabs[0].Active {
		t.Fatalf("tabs = %+v", tabs)
	}
}

func TestHerdrTabActions(t *testing.T) {
	calls := withRunLog(t, func(string, []string) ([]byte, error) { return nil, nil })
	ctx := context.Background()
	hd := term{shell: "herdr"}
	for _, tc := range []struct{ action, id, ws string }{
		{"select", "w1:t2", ""},
		{"new", "", "w1"},
		{"new", "", ""},
		{"close", "w1:t1", ""},
	} {
		if err := muxerTabAction(ctx, hd, tc.action, tc.id, tc.ws); err != nil {
			t.Fatalf("%s %s: %v", tc.action, tc.id, err)
		}
	}
	want := []string{
		"herdr tab focus w1:t2",
		"herdr tab create --focus --workspace w1",
		"herdr tab create --focus",
		"herdr tab close w1:t1",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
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
	if tabs[0] != (Tab{ID: "0", Title: "Tab #1"}) {
		t.Errorf("tab 0 = %+v", tabs[0])
	}
	if tabs[1] != (Tab{ID: "1", Title: "editor", Active: true}) {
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
		if err := muxerTabAction(ctx, zl, tc.action, tc.id, ""); err != nil {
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
	if err := muxerTabAction(ctx, term{shell: "bash -l"}, "select", "@0", ""); err == nil {
		t.Error("a plain shell accepted a tab action")
	}
	if err := muxerTabAction(ctx, term{shell: "rex"}, "select", "1", ""); err == nil {
		t.Error("rex accepted a tab action")
	}
	if err := muxerTabAction(ctx, term{shell: "tmux"}, "select", "", ""); err == nil {
		t.Error("select without an id was accepted")
	}
	if err := muxerTabAction(ctx, term{shell: "tmux"}, "nope", "@0", ""); err == nil {
		t.Error("an unknown action was accepted")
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

func keys(m map[string]json.RawMessage) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
