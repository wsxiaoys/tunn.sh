package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// withTabStatusClock resets tabStatusMemory, installs fn as its clock for the
// duration of the test, and restores the default clock and empty state on cleanup.
func withTabStatusClock(t *testing.T, fn func() time.Time) {
	t.Helper()
	resetTabStatusMemory()
	setTabStatusClock(fn)
	t.Cleanup(resetTabStatusMemory)
}

// sameTab compares two tabs by their client-visible fields.
func sameTab(a, b Tab) bool {
	return a.ID == b.ID && a.Title == b.Title && a.Workspace == b.Workspace &&
		a.WorkspaceLabel == b.WorkspaceLabel &&
		a.Active == b.Active && a.Status == b.Status
}

func TestNestingEnv(t *testing.T) {
	drop := []string{"TUNN_SSH", "TUNN_CACHE", "TERM",
		"HERDR_SOCKET_PATH", "HERDR_ANYTHING",
		"ZELLIJ", "ZELLIJ_SESSION_NAME", "ZELLIJ_PANE_ID"}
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
		if m.Name() == dropped || programName(m.AttachCmd()) == dropped {
			t.Fatalf("the dropped muxer is still in the registry: %+v", m)
		}
	}
	for _, c := range shellChoices() {
		if c.label == dropped || c.value == dropped {
			t.Errorf("the dropped muxer is still offered by the picker: %+v", c)
		}
	}
}

// TestAttachUnitEnsurerRegistry pins which registered providers implement
// attachUnitEnsurer: hc, tuios, and rex can attach with zero units and must
// implement it; zellij (`attach -c`) and herdr already create on attach and
// must NOT implement it.
func TestAttachUnitEnsurerRegistry(t *testing.T) {
	want := map[string]bool{
		"hc":     true,
		"tuios":  true,
		"rex":    true,
		"zellij": false,
		"herdr":  false,
	}
	seen := make(map[string]bool, len(muxers))
	for _, mp := range muxers {
		name := mp.Name()
		seen[name] = true
		_, ok := mp.Muxer.(attachUnitEnsurer)
		expected, known := want[name]
		if !known {
			t.Errorf("unexpected registered provider %q; update TestAttachUnitEnsurerRegistry", name)
			continue
		}
		if ok != expected {
			t.Errorf("provider %q implements attachUnitEnsurer = %v, want %v", name, ok, expected)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("expected provider %q missing from muxers registry", name)
		}
	}
}

// TestProtoSourceRegistry pins which registered providers implement
// protoSource: rex and hc open in-process framed streams; herdr/zellij/tuios
// exec their interactive TUI clients on a PTY.
func TestProtoSourceRegistry(t *testing.T) {
	want := map[string]bool{
		"hc":     true,
		"rex":    true,
		"herdr":  false,
		"zellij": false,
		"tuios":  false,
	}
	seen := make(map[string]bool, len(muxers))
	for _, mp := range muxers {
		name := mp.Name()
		seen[name] = true
		_, ok := mp.Muxer.(protoSource)
		expected, known := want[name]
		if !known {
			t.Errorf("unexpected registered provider %q; update TestProtoSourceRegistry", name)
			continue
		}
		if ok != expected {
			t.Errorf("provider %q implements protoSource = %v, want %v", name, ok, expected)
		}
		if got := asProtoSource(mp) != nil; got != expected {
			t.Errorf("asProtoSource(%q) != nil = %v, want %v", name, got, expected)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("expected provider %q missing from muxers registry", name)
		}
	}
}

// TestUnitFallbackerRegistry pins which registered providers implement
// unitFallbacker: rex and hc attach one unit at a time and must switch to a
// surviving unit when the attached one closes; herdr/zellij/tuios manage focus
// inside their TUI.
func TestUnitFallbackerRegistry(t *testing.T) {
	want := map[string]bool{
		"hc":     true,
		"herdr":  false,
		"zellij": false,
		"tuios":  false,
		"rex":    true,
	}
	seen := make(map[string]bool, len(muxers))
	for _, mp := range muxers {
		name := mp.Name()
		seen[name] = true
		_, ok := mp.Muxer.(unitFallbacker)
		expected, known := want[name]
		if !known {
			t.Errorf("unexpected registered provider %q; update TestUnitFallbackerRegistry", name)
			continue
		}
		if ok != expected {
			t.Errorf("provider %q implements unitFallbacker = %v, want %v", name, ok, expected)
		}
		if got := asUnitFallbacker(mp) != nil; got != expected {
			t.Errorf("asUnitFallbacker(%q) != nil = %v, want %v", name, got, expected)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("expected provider %q missing from muxers registry", name)
		}
	}
}

func TestNeighbourUnit(t *testing.T) {
	cases := []struct {
		name   string
		ids    []string
		closed string
		want   string
	}{
		{name: "close first", ids: []string{"a", "b", "c"}, closed: "a", want: "b"},
		{name: "close middle", ids: []string{"a", "b", "c"}, closed: "b", want: "c"},
		{name: "close last", ids: []string{"a", "b", "c"}, closed: "c", want: "b"},
		{name: "close only", ids: []string{"a"}, closed: "a", want: ""},
		{name: "closed absent", ids: []string{"b", "c"}, closed: "a", want: "b"},
		{name: "empty list", ids: nil, closed: "a", want: ""},
		{name: "skips empty ids", ids: []string{"", "a", "", "b"}, closed: "a", want: "b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := neighbourUnit(tc.ids, tc.closed); got != tc.want {
				t.Errorf("neighbourUnit(%v, %q) = %q, want %q", tc.ids, tc.closed, got, tc.want)
			}
		})
	}
}

func TestProgramName(t *testing.T) {
	cases := map[string]string{
		"herdr":                 "herdr",
		"/usr/bin/herdr":        "herdr",
		"herdr --session work":  "herdr",
		"zellij attach -c tunn": "zellij",
		"  zellij  ":            "zellij",
		"":                      "",
	}
	for in, want := range cases {
		if got := programName(in); got != want {
			t.Errorf("programName(%q) = %q, want %q", in, got, want)
		}
	}
}

// withRun replaces the command runners (both query and action) for one test.
func withRun(t *testing.T, fn func(ctx context.Context, name string, args ...string) ([]byte, error)) {
	t.Helper()
	old := runContext
	oldDir := runContextDir
	runContext = fn
	runContextDir = func(ctx context.Context, _ string, name string, args ...string) ([]byte, error) {
		return fn(ctx, name, args...)
	}
	t.Cleanup(func() {
		runContext = old
		runContextDir = oldDir
	})
}

// withRunDir replaces runContextDir for one test so callers can inspect the
// working directory passed to muxer actions.
func withRunDir(t *testing.T, fn func(ctx context.Context, dir, name string, args ...string) ([]byte, error)) {
	t.Helper()
	old := runContextDir
	runContextDir = fn
	t.Cleanup(func() { runContextDir = old })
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
	if got := muxerCwd(context.Background(), term{pid: 42, shell: "zellij"}); got != "" {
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
	tabs, cwd, err := (herdrMuxer{}).Tabs(context.Background(), muxQuery{shell: "herdr", needCwd: true})
	if err != nil {
		t.Fatalf("herdrTabs err = %v", err)
	}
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

	tabs := []herdrParsedTab{
		{tab: Tab{ID: "w1:t1", Workspace: "w1"}},
		{tab: Tab{ID: "w3:t1", Workspace: "w3"}},
	}
	herdrMergeWorkspaceLabels(tabs, labels)
	if tabs[0].tab.WorkspaceLabel != "backend" {
		t.Errorf("tab w1 label = %q, want backend", tabs[0].tab.WorkspaceLabel)
	}
	if tabs[1].tab.WorkspaceLabel != "" {
		t.Errorf("tab w3 label = %q, want empty", tabs[1].tab.WorkspaceLabel)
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
	for _, tc := range []tabRequest{
		{Action: "select", ID: "w1:p2"},
		{Action: "new", Workspace: "w1"},
		{Action: "new"},
		{Action: "close", ID: "w1:p1"},
	} {
		if _, err := muxerTabAction(ctx, hd, tc); err != nil {
			t.Fatalf("%s %s: %v", tc.Action, tc.ID, err)
		}
	}
	// A unit id is resolved to its tab (focus) and pane from a single
	// `herdr pane list`, and a select then walks the tab's pane focus toward
	// the picked pane: the walk reads the tab's layout and stops there because
	// this stand-in answers nothing about that layout.
	want := []string{
		"herdr pane list",
		"herdr tab focus w1:t2",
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
// tab and runs the command in its root pane, and zellij passes it to new-tab.
// An empty harness issues exactly the plain new-tab command each muxer issued
// before.
func TestNewTabHarness(t *testing.T) {
	// herdr answers tab create with the new tab's root pane id.
	herdrReply := func(string, []string) ([]byte, error) {
		return []byte(`{"result":{"root_pane":{"pane_id":"w1F:p9"}}}`), nil
	}
	zellijShell := "zellij attach -c tunn"
	cases := []struct {
		name    string
		shell   string
		fn      func(string, []string) ([]byte, error)
		harness string
		want    []string
	}{
		{"herdr plain", "herdr", herdrReply, "", []string{"herdr tab create --focus --workspace w1F"}},
		{"herdr claude", "herdr", herdrReply, "claude", []string{"herdr tab create --focus --workspace w1F", "herdr pane run w1F:p9 claude"}},
		{"herdr codex", "herdr", herdrReply, "codex", []string{"herdr tab create --focus --workspace w1F", "herdr pane run w1F:p9 codex"}},
		{"herdr opencode", "herdr", herdrReply, "opencode", []string{"herdr tab create --focus --workspace w1F", "herdr pane run w1F:p9 opencode"}},
		{"herdr pi", "herdr", herdrReply, "pi", []string{"herdr tab create --focus --workspace w1F", "herdr pane run w1F:p9 pi"}},
		{"herdr antigravity", "herdr", herdrReply, "antigravity", []string{"herdr tab create --focus --workspace w1F", "herdr pane run w1F:p9 agy"}},
		{"zellij plain", zellijShell, nil, "", []string{"zellij -s tunn action new-tab"}},
		{"zellij claude", zellijShell, nil, "claude", []string{"zellij -s tunn action new-tab -- claude"}},
		{"zellij codex", zellijShell, nil, "codex", []string{"zellij -s tunn action new-tab -- codex"}},
		{"zellij opencode", zellijShell, nil, "opencode", []string{"zellij -s tunn action new-tab -- opencode"}},
		{"zellij pi", zellijShell, nil, "pi", []string{"zellij -s tunn action new-tab -- pi"}},
		{"zellij antigravity", zellijShell, nil, "antigravity", []string{"zellij -s tunn action new-tab -- agy"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fn := tc.fn
			if fn == nil {
				fn = func(string, []string) ([]byte, error) { return nil, nil }
			}
			calls := withRunLog(t, fn)
			if _, err := muxerTabAction(context.Background(), term{shell: tc.shell}, tabRequest{Action: "new", Workspace: "w1F", Harness: tc.harness}); err != nil {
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
	for _, tc := range []tabRequest{
		{Action: "select", ID: "2"},
		{Action: "new"},
		{Action: "close", ID: "2"},
	} {
		if _, err := muxerTabAction(ctx, zl, tc); err != nil {
			t.Fatalf("%s: %v", tc.Action, err)
		}
	}
	want := []string{
		"zellij -s tunn action go-to-tab-by-id 2",
		"zellij -s tunn action new-tab",
		"zellij -s tunn action close-tab-by-id 2",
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
	if _, err := muxerTabAction(ctx, term{shell: "bash -l"}, tabRequest{Action: "select", ID: "0"}); err == nil {
		t.Error("a plain shell accepted a tab action")
	}
	if _, err := muxerTabAction(ctx, term{shell: "zellij"}, tabRequest{Action: "select"}); err == nil {
		t.Error("select without an id was accepted")
	}
	if _, err := muxerTabAction(ctx, term{shell: "zellij"}, tabRequest{Action: "nope", ID: "0"}); err == nil {
		t.Error("an unknown action was accepted")
	}
	// An unknown harness must fail before any tab is created, whatever the
	// muxer, so a mistyped name never leaves a dead tab behind.
	for _, shell := range []string{"herdr", "zellij attach -c tunn"} {
		if _, err := muxerTabAction(ctx, term{shell: shell}, tabRequest{Action: "new", Workspace: "w1F", Harness: "gpt"}); err == nil {
			t.Errorf("%s accepted an unknown harness", shell)
		}
	}
}

// TestTermStateContract pins the JSON shape both control channels carry: the
// pinned TermState object, keyed exactly as the Flutter / web clients read it.
func TestTermStateContract(t *testing.T) {
	work := t.TempDir()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "zellij" {
			return []byte(`[{"tab_id":0,"tab_name":"agents","is_focused":true,"pane_cwd":` + strconv.Quote(work) + `}]`), nil
		}
		return nil, errors.New("unexpected " + name)
	})
	withLookPath(t, func(file string) (string, error) {
		if file == "claude" || file == "codex" {
			return "/usr/local/bin/" + file, nil
		}
		return "", errors.New("not found")
	})

	b, err := json.Marshal(termState(context.Background(), term{pid: 42, shell: "zellij attach -c tunn"}))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("state keys = %v, want cwd, stats, muxer, tabs, harnesses", keys(got))
	}
	if c := string(got["cwd"]); c != strconv.Quote(work) {
		t.Errorf("cwd = %s, want %q", c, work)
	}
	if m := string(got["muxer"]); m != `"zellij"` {
		t.Errorf("muxer = %s, want \"zellij\"", m)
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
	if len(tabs) != 1 || len(tabs[0]) != 5 {
		t.Fatalf("tabs = %s, want one tab of id/title/workspace/workspace_label/active", got["tabs"])
	}
	if string(tabs[0]["id"]) != `"0"` ||
		string(tabs[0]["title"]) != `"agents"` ||
		string(tabs[0]["workspace"]) != strconv.Quote(work) ||
		string(tabs[0]["workspace_label"]) != strconv.Quote(filepath.Base(work)) ||
		string(tabs[0]["active"]) != "true" {
		t.Errorf("tab = %s", got["tabs"])
	}
	var gotHarnesses []HarnessInfo
	if err := json.Unmarshal(got["harnesses"], &gotHarnesses); err != nil {
		t.Fatal(err)
	}
	wantHarnesses := []HarnessInfo{
		{ID: "claude", Label: "Claude Code"},
		{ID: "codex", Label: "Codex"},
	}
	if len(gotHarnesses) != len(wantHarnesses) || gotHarnesses[0] != wantHarnesses[0] || gotHarnesses[1] != wantHarnesses[1] {
		t.Errorf("harnesses = %+v, want %+v", gotHarnesses, wantHarnesses)
	}
}

// A plain shell has no muxer: the state carries the stats sample only, and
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
	// A tab with no label omits the key (zellij).
	b, err = json.Marshal(Tab{ID: "0", Title: "agents"})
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
	// The tab action request reads workspace, cwd, and harness orthogonally.
	var req tabRequest
	if err := json.Unmarshal([]byte(`{"action":"new","workspace":"w1F","cwd":"/tmp/work","harness":"claude"}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.Action != "new" || req.Workspace != "w1F" || req.Cwd != "/tmp/work" || req.Harness != "claude" {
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
	tabs, cwd, err := (herdrMuxer{}).Tabs(context.Background(), muxQuery{shell: "herdr", needCwd: true})
	if err != nil {
		t.Fatalf("herdrTabs err = %v", err)
	}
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

// TestTermStateStatusContract pins where a status does and does not appear:
// a muxer carries it per tab. The agent layer is muxer-only, so there is
// never a top-level status.
func TestTermStateStatusContract(t *testing.T) {
	work := t.TempDir()
	fixedNow := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	withTabStatusClock(t, func() time.Time { return fixedNow })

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
	b, err := json.Marshal(termState(context.Background(), term{shell: "herdr"}))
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
	if got := string(hdTabs[0]["status"]); got != `{"state":"blocked","kind":"permission","msg":"Allow git push?","since":"2026-12-06T08:00:00Z"}` {
		t.Errorf("herdr tab status = %s", got)
	}
}

// ── Zellij 0.46+ alignment & session targeting ───────────────────────────────

func TestZellijSession(t *testing.T) {
	cases := map[string]string{
		"zellij attach -c tunn":                 "tunn",
		"zellij attach tunn":                    "tunn",
		"zellij a -c work":                      "work",
		"zellij a work":                         "work",
		"zellij attach -b -c -f work":           "work",
		"zellij attach --create --force work":   "work",
		"zellij attach --index 0":               "",
		"zellij attach -i 1 work":               "work",
		"zellij -s dev":                         "dev",
		"zellij --session dev":                  "dev",
		"zellij --session=dev":                  "dev",
		"/opt/homebrew/bin/zellij attach -c ok": "ok",
		"zellij --config /etc/z.kdl -s prod":    "prod",
		"zellij":                                "",
		"zellij attach -c":                      "",
		"zellij -s":                             "",
		"herdr":                                 "",
		"":                                      "",
	}
	for in, want := range cases {
		if got := zellijSession(in); got != want {
			t.Errorf("zellijSession(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestZellijSessionPropagation(t *testing.T) {
	calls := withRunLog(t, func(string, []string) ([]byte, error) { return []byte(`[]`), nil })
	ctx := context.Background()

	// Named session propagates -s <name> before action on every CLI call.
	named := term{shell: "zellij attach -c work"}
	_ = muxerCwd(ctx, named)
	_, _, _ = (zellijMuxer{}).Tabs(ctx, named.muxQuery(true))
	_, _ = muxerTabAction(ctx, named, tabRequest{Action: "select", ID: "1"})
	_, _ = muxerTabAction(ctx, named, tabRequest{Action: "new", Harness: "claude"})
	_, _ = muxerTabAction(ctx, named, tabRequest{Action: "close", ID: "1"})

	// Bare zellij (no session in --shell) omits -s.
	bare := term{shell: "zellij"}
	_ = muxerCwd(ctx, bare)
	_, _ = muxerTabAction(ctx, bare, tabRequest{Action: "select", ID: "2"})

	want := []string{
		"zellij -s work action list-panes --json",
		"zellij -s work action list-panes --json",
		"zellij -s work action go-to-tab-by-id 1",
		"zellij -s work action new-tab -- claude",
		"zellij -s work action close-tab-by-id 1",
		"zellij action list-panes --json",
		"zellij action go-to-tab-by-id 2",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

// TestZellij046Fixture pins parsing of real Zellij 0.46.1 `list-panes --json`:
// plugin panes are skipped (in both Cwd and Tabs), PascalCase program_status[]
// entries roll up by priority, and harness detection uses program_status[].app
// first, falling back to pane_command when no PID is reported.
func TestZellij046Fixture(t *testing.T) {
	work := t.TempDir()
	pluginDir := t.TempDir()
	out := []byte(`[
		{
			"id": 0,
			"tab_id": 0,
			"tab_name": "Tab #1",
			"is_plugin": true,
			"is_focused": true,
			"pane_cwd": ` + strconv.Quote(pluginDir) + `,
			"pane_command": "zellij:tab-bar",
			"program_status": []
		},
		{
			"id": 1,
			"tab_id": 0,
			"tab_name": "Tab #1",
			"is_plugin": false,
			"is_focused": true,
			"pane_cwd": ` + strconv.Quote(work) + `,
			"pane_command": "/bin/zsh",
			"program_status": [
				{"id": null, "state": "Working", "kind": "", "app": "claude", "msg": "Running tests"},
				{"id": null, "state": "Blocked", "kind": "Permission", "app": "claude", "msg": "Allow git push?"}
			]
		},
		{
			"id": 2,
			"tab_id": 1,
			"tab_name": "codex-tab",
			"is_plugin": false,
			"is_focused": false,
			"pane_cwd": "/nope",
			"pane_command": "/usr/local/bin/codex --full-auto",
			"program_status": []
		},
		{
			"id": 3,
			"tab_id": 2,
			"tab_name": "plugin-only",
			"is_plugin": true,
			"is_focused": false,
			"pane_cwd": "/nope",
			"pane_command": "zellij:status-bar",
			"program_status": []
		},
		{
			"id": 4,
			"tab_id": 3,
			"tab_name": "node-claude",
			"is_plugin": false,
			"is_focused": false,
			"pane_cwd": "/nope",
			"pane_command": "node /Users/x/.nvm/lib/node_modules/@anthropic-ai/claude-code/cli.js",
			"status": {"state": "done"}
		}
	]`)

	// zellijPaneCwd ignores the focused plugin pane and picks the non-plugin pane.
	if got := zellijPaneCwd(out); got != work {
		t.Fatalf("zellijPaneCwd = %q, want %q", got, work)
	}

	tabs, cwd := zellijTabsParse(zellijPanes(out))
	if cwd != work {
		t.Fatalf("cwd = %q, want %q", cwd, work)
	}
	// Plugin-only tab (tab_id=2) is filtered out.
	if len(tabs) != 3 {
		t.Fatalf("len(tabs) = %d, want 3: %+v", len(tabs), tabs)
	}

	// Tab 0: program_status[] rolls up Blocked/Permission over Working.
	if tabs[0].ID != "0" || !tabs[0].Active {
		t.Errorf("tab 0 = %+v, want id=0 active", tabs[0])
	}
	if tabs[0].Status == nil || tabs[0].Status.State != "blocked" || tabs[0].Status.Kind != "permission" || tabs[0].Status.Msg != "Allow git push?" {
		t.Errorf("tab 0 status = %+v, want blocked/permission", tabs[0].Status)
	}

	// Tab 1: empty program_status -> nil status.
	if tabs[1].ID != "1" || tabs[1].Status != nil {
		t.Errorf("tab 1 = %+v, want id=1 status=nil", tabs[1])
	}

	// Tab 3: rawStatus fallback -> done.
	if tabs[2].ID != "3" {
		t.Errorf("tab 2 = %+v, want id=3", tabs[2])
	}
	if tabs[2].Status == nil || tabs[2].Status.State != "done" {
		t.Errorf("tab 2 status = %+v, want done fallback", tabs[2].Status)
	}
}

// TestSampleMuxerTabsSkipsHerdrPaneCurrent verifies that agentObserver's
// sampleMuxerTabs passes needCwd=false so herdr does not fork `herdr pane
// current` on every 3-second agent poll.
func TestSampleMuxerTabsSkipsHerdrPaneCurrent(t *testing.T) {
	calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
		if name == "herdr" && len(args) >= 2 {
			switch args[0] + " " + args[1] {
			case "pane current":
				t.Errorf("sampleMuxerTabs unexpectedly ran `herdr pane current`")
				return nil, errors.New("should not run")
			case "tab list":
				return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","workspace_id":"w1","label":"agents","focused":true}]}}`), nil
			case "workspace list":
				return []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"api"}]}}`), nil
			case "pane list":
				return []byte(`{"result":{"panes":[{"pane_id":"w1:p1","tab_id":"w1:t1","focused":true,"agent":"claude","status":{"state":"working"}}]}}`), nil
			}
		}
		return nil, errors.New("unexpected " + name)
	})
	tabs, err := sampleMuxerTabs(context.Background(), "herdr")
	if err != nil {
		t.Fatalf("sampleMuxerTabs err = %v", err)
	}
	if len(tabs) != 1 || tabs[0].Status == nil || tabs[0].Status.State != "working" {
		t.Fatalf("tabs = %+v", tabs)
	}
	for _, c := range *calls {
		if c == "herdr pane current" {
			t.Errorf("calls = %q, must not include `herdr pane current`", *calls)
		}
	}
}

func TestZellijTabsPaneCwd(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	dirC := t.TempDir()
	dirD := t.TempDir()

	out := []byte(`[` +
		// Tab 0: unfocused pane first (dirA), focused pane second (dirB) -> focused wins.
		`{"tab_id":0,"tab_name":"focused-second","is_focused":false,"pane_cwd":` + strconv.Quote(dirA) + `},` +
		`{"tab_id":0,"tab_name":"focused-second","is_focused":true,"pane_cwd":` + strconv.Quote(dirB) + `},` +
		// Tab 1: unfocused tab with invalid cwd, then CwdAlt (dirC), then Cwd (dirD) -> first valid wins.
		`{"tab_id":1,"tab_name":"unfocused","is_focused":false,"pane_cwd":"/no/such/path"},` +
		`{"tab_id":1,"tab_name":"unfocused","is_focused":false,"cwd":` + strconv.Quote(dirC) + `},` +
		`{"tab_id":1,"tab_name":"unfocused","is_focused":false,"pane_cwd":` + strconv.Quote(dirD) + `},` +
		// Tab 2: no valid cwd -> paneCwd stays empty.
		`{"tab_id":2,"tab_name":"no-cwd","is_focused":false,"pane_cwd":"/no/such/dir"}]`)

	tabs, cwd := zellijTabsParse(zellijPanes(out))
	if cwd != dirB {
		t.Fatalf("cwd = %q, want %q", cwd, dirB)
	}
	if len(tabs) != 3 {
		t.Fatalf("len(tabs) = %d, want 3", len(tabs))
	}
	if tabs[0].paneCwd != dirB {
		t.Errorf("tab[0].paneCwd = %q, want focused %q", tabs[0].paneCwd, dirB)
	}
	if tabs[1].paneCwd != dirC {
		t.Errorf("tab[1].paneCwd = %q, want first valid %q", tabs[1].paneCwd, dirC)
	}
	if tabs[2].paneCwd != "" {
		t.Errorf("tab[2].paneCwd = %q, want empty", tabs[2].paneCwd)
	}

	// Focused pane first must not be overwritten by a later unfocused pane in the same tab.
	out2 := []byte(`[` +
		`{"tab_id":0,"tab_name":"focused-first","is_focused":true,"pane_cwd":` + strconv.Quote(dirA) + `},` +
		`{"tab_id":0,"tab_name":"focused-first","is_focused":false,"pane_cwd":` + strconv.Quote(dirB) + `}]`)
	tabs2, _ := zellijTabsParse(zellijPanes(out2))
	if len(tabs2) != 1 || tabs2[0].paneCwd != dirA {
		t.Errorf("focused-first paneCwd = %+v, want %q", tabs2, dirA)
	}
}

func TestHerdrNewTabWorkspaceAndCwd(t *testing.T) {
	work := t.TempDir()
	calls := withRunLog(t, func(string, []string) ([]byte, error) {
		return []byte(`{"result":{"root_pane":{"pane_id":"w1F:p9"}}}`), nil
	})
	ctx := context.Background()
	hd := term{shell: "herdr"}

	// Workspace only.
	if _, err := muxerTabAction(ctx, hd, tabRequest{Action: "new", Workspace: "w1F"}); err != nil {
		t.Fatalf("new workspace only: %v", err)
	}
	// Cwd only.
	if _, err := muxerTabAction(ctx, hd, tabRequest{Action: "new", Cwd: work}); err != nil {
		t.Fatalf("new cwd only: %v", err)
	}
	// Both workspace + cwd + harness together.
	if _, err := muxerTabAction(ctx, hd, tabRequest{Action: "new", Workspace: "w1F", Cwd: work, Harness: "claude"}); err != nil {
		t.Fatalf("new workspace+cwd+harness: %v", err)
	}
	// Non-existent or relative cwd is ignored via dir().
	if _, err := muxerTabAction(ctx, hd, tabRequest{Action: "new", Workspace: "w1F", Cwd: "/no/such/directory/for/herdr"}); err != nil {
		t.Fatalf("new missing cwd: %v", err)
	}
	if _, err := muxerTabAction(ctx, hd, tabRequest{Action: "new", Cwd: "relative/path"}); err != nil {
		t.Fatalf("new relative cwd: %v", err)
	}

	want := []string{
		"herdr tab create --focus --workspace w1F",
		"herdr tab create --focus --cwd " + work,
		"herdr tab create --focus --workspace w1F --cwd " + work,
		"herdr pane run w1F:p9 claude",
		"herdr tab create --focus --workspace w1F",
		"herdr tab create --focus",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

func TestZellijNewTabCwd(t *testing.T) {
	work := t.TempDir()
	calls := withRunLog(t, func(string, []string) ([]byte, error) { return nil, nil })
	ctx := context.Background()
	zl := term{shell: "zellij attach -c tunn"}

	// Existing directory cwd passes --cwd for both plain and harness tabs.
	if _, err := muxerTabAction(ctx, zl, tabRequest{Action: "new", Cwd: work}); err != nil {
		t.Fatalf("new plain with cwd: %v", err)
	}
	if _, err := muxerTabAction(ctx, zl, tabRequest{Action: "new", Cwd: work, Harness: "claude"}); err != nil {
		t.Fatalf("new claude with cwd: %v", err)
	}
	// Workspace is ignored by zellij even if it names an existing directory.
	if _, err := muxerTabAction(ctx, zl, tabRequest{Action: "new", Workspace: work}); err != nil {
		t.Fatalf("new workspace ignored: %v", err)
	}
	// Non-path or non-existent cwd omits --cwd.
	if _, err := muxerTabAction(ctx, zl, tabRequest{Action: "new", Cwd: "w1F"}); err != nil {
		t.Fatalf("new non-path cwd: %v", err)
	}
	if _, err := muxerTabAction(ctx, zl, tabRequest{Action: "new", Cwd: "/no/such/directory/for/zellij", Harness: "codex"}); err != nil {
		t.Fatalf("new missing dir cwd: %v", err)
	}

	want := []string{
		"zellij -s tunn action new-tab --cwd " + work,
		"zellij -s tunn action new-tab --cwd " + work + " -- claude",
		"zellij -s tunn action new-tab",
		"zellij -s tunn action new-tab",
		"zellij -s tunn action new-tab -- codex",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

func TestNewTabPromptHerdrAndZellij(t *testing.T) {
	herdrReply := func(string, []string) ([]byte, error) {
		return []byte(`{"result":{"root_pane":{"pane_id":"w1F:p9"}}}`), nil
	}

	t.Run("herdr shell-quotes prompt safely with workspace and cwd", func(t *testing.T) {
		work := t.TempDir()
		var gotArgs [][]string
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotArgs = append(gotArgs, append([]string{name}, args...))
			return herdrReply(name, args)
		})
		if _, err := muxerTabAction(context.Background(), term{shell: "herdr"}, tabRequest{
			Action:    "new",
			Workspace: "w1F",
			Cwd:       work,
			Harness:   "claude",
			Prompt:    "it's a --flag\nline 2",
		}); err != nil {
			t.Fatalf("herdr claude prompt: %v", err)
		}
		if _, err := muxerTabAction(context.Background(), term{shell: "herdr"}, tabRequest{
			Action:    "new",
			Workspace: "w1F",
			Harness:   "antigravity",
			Prompt:    "review PR",
		}); err != nil {
			t.Fatalf("herdr agy prompt: %v", err)
		}
		if len(gotArgs) != 4 {
			t.Fatalf("calls = %#v, want 4", gotArgs)
		}
		wantCreate1 := []string{"herdr", "tab", "create", "--focus", "--workspace", "w1F", "--cwd", work}
		wantRun1 := []string{"herdr", "pane", "run", "w1F:p9", "claude -- 'it'\\''s a --flag\nline 2'"}
		wantRun2 := []string{"herdr", "pane", "run", "w1F:p9", "agy --prompt-interactive 'review PR'"}
		if !slices.Equal(gotArgs[0], wantCreate1) {
			t.Errorf("call[0] = %#v, want %#v", gotArgs[0], wantCreate1)
		}
		if !slices.Equal(gotArgs[1], wantRun1) {
			t.Errorf("call[1] = %#v, want %#v", gotArgs[1], wantRun1)
		}
		if !slices.Equal(gotArgs[3], wantRun2) {
			t.Errorf("call[3] = %#v, want %#v", gotArgs[3], wantRun2)
		}
	})

	t.Run("zellij passes prompt argv verbatim after --", func(t *testing.T) {
		var gotArgs [][]string
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotArgs = append(gotArgs, append([]string{name}, args...))
			return nil, nil
		})
		work := t.TempDir()
		zl := term{shell: "zellij attach -c tunn"}
		if _, err := muxerTabAction(context.Background(), zl, tabRequest{
			Action:  "new",
			Cwd:     work,
			Harness: "opencode",
			Prompt:  "check 'quotes' & spaces",
		}); err != nil {
			t.Fatalf("zellij opencode prompt: %v", err)
		}
		if _, err := muxerTabAction(context.Background(), zl, tabRequest{
			Action:  "new",
			Harness: "pi",
			Prompt:  "--weird-prompt",
		}); err != nil {
			t.Fatalf("zellij pi prompt: %v", err)
		}
		want0 := []string{"zellij", "-s", "tunn", "action", "new-tab", "--cwd", work, "--", "opencode", "--prompt", "check 'quotes' & spaces"}
		want1 := []string{"zellij", "-s", "tunn", "action", "new-tab", "--", "pi", "--", "--weird-prompt"}
		if len(gotArgs) != 2 || !slices.Equal(gotArgs[0], want0) || !slices.Equal(gotArgs[1], want1) {
			t.Fatalf("calls = %#v, want [%#v, %#v]", gotArgs, want0, want1)
		}
	})

	t.Run("prompt without harness fails before running muxer", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, _ ...string) ([]byte, error) {
			t.Fatalf("ran %q unexpectedly", name)
			return nil, nil
		})
		for _, shell := range []string{"herdr", "zellij attach -c tunn"} {
			if _, err := muxerTabAction(context.Background(), term{shell: shell}, tabRequest{
				Action:    "new",
				Workspace: "w1F",
				Prompt:    "fix tests",
			}); err == nil {
				t.Errorf("%s accepted a prompt without harness", shell)
			}
		}
	})
}

func TestApplyWorkspaceFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	tabs := []Tab{
		// Fallback from paneCwd (with trailing slash cleaned).
		{ID: "t1", Title: "api", paneCwd: "/work/repos/api/"},
		// Root path handled cleanly.
		{ID: "t2", Title: "root", paneCwd: "/"},
		// Home directory uses "~" as its human label while keeping the absolute Workspace path.
		{ID: "tHome", Title: "Antigravity", paneCwd: home + "/"},
		// Empty paneCwd leaves Workspace and WorkspaceLabel empty.
		{ID: "t3", Title: "plain"},
		// Native herdr workspace + label preserved.
		{ID: "h1", Title: "herdr", Workspace: "w1", WorkspaceLabel: "backend", paneCwd: "/work/repos/api"},
		// Native tuios workspace (empty label) preserved without overwriting label.
		{ID: "u1", Title: "tuios", Workspace: "1", WorkspaceLabel: "", paneCwd: "/work/repos/api"},
	}
	applyWorkspaceFallback(tabs)

	if tabs[0].Workspace != "/work/repos/api" || tabs[0].WorkspaceLabel != "api" {
		t.Errorf("tab[0] = (%q, %q), want (/work/repos/api, api)", tabs[0].Workspace, tabs[0].WorkspaceLabel)
	}
	if tabs[1].Workspace != "/" || tabs[1].WorkspaceLabel != "/" {
		t.Errorf("tab[1] = (%q, %q), want (/, /)", tabs[1].Workspace, tabs[1].WorkspaceLabel)
	}
	if tabs[2].Workspace != home || tabs[2].WorkspaceLabel != "~" {
		t.Errorf("tab[2] = (%q, %q), want (%q, ~)", tabs[2].Workspace, tabs[2].WorkspaceLabel, home)
	}
	if tabs[3].Workspace != "" || tabs[3].WorkspaceLabel != "" {
		t.Errorf("tab[3] = (%q, %q), want empty", tabs[3].Workspace, tabs[3].WorkspaceLabel)
	}
	if tabs[4].Workspace != "w1" || tabs[4].WorkspaceLabel != "backend" {
		t.Errorf("herdr tab overwritten: (%q, %q)", tabs[4].Workspace, tabs[4].WorkspaceLabel)
	}
	if tabs[5].Workspace != "1" || tabs[5].WorkspaceLabel != "" {
		t.Errorf("tuios tab overwritten: (%q, %q)", tabs[5].Workspace, tabs[5].WorkspaceLabel)
	}
}

func TestTermStateWorkspaceFallback(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()

	t.Run("hc falls back to paneCwd", func(t *testing.T) {
		srv := startFakeHCServer(t,
			hcTerminal{Address: "t1", Name: "api", Cwd: dirA, State: "live"},
			hcTerminal{Address: "t2", Name: "web", Cwd: dirB, State: "live"},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.sockPath})
		st := termState(context.Background(), term{shell: "hc attach", unit: "t1"})
		if len(st.Tabs) != 2 {
			t.Fatalf("len(st.Tabs) = %d, want 2", len(st.Tabs))
		}
		if st.Tabs[0].Workspace != dirA || st.Tabs[0].WorkspaceLabel != filepath.Base(dirA) {
			t.Errorf("tab[0] = (%q, %q), want (%q, %q)", st.Tabs[0].Workspace, st.Tabs[0].WorkspaceLabel, dirA, filepath.Base(dirA))
		}
		if st.Tabs[1].Workspace != dirB || st.Tabs[1].WorkspaceLabel != filepath.Base(dirB) {
			t.Errorf("tab[1] = (%q, %q), want (%q, %q)", st.Tabs[1].Workspace, st.Tabs[1].WorkspaceLabel, dirB, filepath.Base(dirB))
		}
	})

	t.Run("tuios preserves native workspace", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"w1","display_name":"shell","workspace":2,"focused":true,"cwd":` + strconv.Quote(dirA) + `,"agent_state":"none"}]}`), nil
			}
			return nil, errors.New("unexpected " + name)
		})
		st := termState(context.Background(), term{shell: "tuios attach"})
		if len(st.Tabs) != 1 {
			t.Fatalf("len(st.Tabs) = %d, want 1", len(st.Tabs))
		}
		if st.Tabs[0].Workspace != "2" || st.Tabs[0].WorkspaceLabel != "" || st.Tabs[0].CwdLabel != filepath.Base(dirA) {
			t.Errorf("tuios tab = (%q, %q, cwd=%q), want (2, \"\", %q)", st.Tabs[0].Workspace, st.Tabs[0].WorkspaceLabel, st.Tabs[0].CwdLabel, filepath.Base(dirA))
		}
	})
}

func TestZellijProgramStatusTitleAndApp(t *testing.T) {
	work := t.TempDir()
	resetTabStatusMemory()
	t.Cleanup(resetTabStatusMemory)

	payload := `[
		{"tab_id":1,"tab_name":"Tab #1","is_focused":true,"pane_cwd":` + strconv.Quote(work) + `,"pane_command":"/bin/bash","program_status":[
			{"state":"Working","app":"claude","title":"Refactor router","msg":"Editing routes.go"}
		]},
		{"tab_id":2,"tab_name":"ops","is_focused":false,"pane_cwd":` + strconv.Quote(work) + `,"pane_command":"/usr/bin/codex","program_status":[
			{"state":"Working","app":"codex","title":"Ignored by explicit tab name"}
		]}
	]`
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "zellij" {
			return []byte(payload), nil
		}
		return nil, errors.New("unexpected " + name)
	})

	tabs, _, err := muxerTabs(context.Background(), zellijMuxer{}, muxQuery{shell: "zellij attach -c tunn"})
	if err != nil {
		t.Fatalf("muxerTabs err = %v", err)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}
	if tabs[0].Title != "Refactor router" || tabs[0].App != "claude" || tabs[0].CwdLabel != "" {
		t.Errorf("tab[0] = (title=%q app=%q cwdLabel=%q), want (Refactor router, claude, \"\")", tabs[0].Title, tabs[0].App, tabs[0].CwdLabel)
	}
	if tabs[1].Title != "ops" || tabs[1].App != "codex" || tabs[1].CwdLabel != "" {
		t.Errorf("tab[1] = (title=%q app=%q cwdLabel=%q), want (ops, codex, \"\")", tabs[1].Title, tabs[1].App, tabs[1].CwdLabel)
	}
}

func TestHerdrCwdLabelAndApp(t *testing.T) {
	parent := t.TempDir()
	sameDir := filepath.Join(parent, "backend")
	subDir := filepath.Join(parent, "worker")
	if err := os.MkdirAll(sameDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resetTabStatusMemory()
	t.Cleanup(resetTabStatusMemory)

	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "herdr" || len(args) < 2 {
			return nil, errors.New("unexpected " + name)
		}
		switch args[0] + " " + args[1] {
		case "tab list":
			return []byte(`{"result":{"tabs":[` +
				`{"tab_id":"w1:t1","workspace_id":"w1","label":"1","number":1,"focused":true},` +
				`{"tab_id":"w1:t2","workspace_id":"w1","label":"2","number":2}` +
				`]}}`), nil
		case "workspace list":
			return []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"backend"}]}}`), nil
		case "pane list":
			return []byte(`{"result":{"panes":[` +
				`{"pane_id":"p1","tab_id":"w1:t1","focused":true,"agent":"claude","cwd":` + strconv.Quote(sameDir) + `},` +
				`{"pane_id":"p2","tab_id":"w1:t2","agent":"aider","cwd":` + strconv.Quote(subDir) + `}` +
				`]}}`), nil
		}
		return nil, errors.New("unexpected herdr subcommand")
	})

	tabs, _, err := muxerTabs(context.Background(), herdrMuxer{}, muxQuery{})
	if err != nil {
		t.Fatalf("muxerTabs err = %v", err)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}
	// p1 cwd basename matches WorkspaceLabel "backend" -> CwdLabel omitted.
	if tabs[0].App != "claude" || tabs[0].CwdLabel != "" {
		t.Errorf("tab[0] = (app=%q cwdLabel=%q), want (claude, \"\")", tabs[0].App, tabs[0].CwdLabel)
	}
	// p2 cwd basename "worker" differs from WorkspaceLabel "backend" -> CwdLabel populated.
	if tabs[1].App != "aider" || tabs[1].CwdLabel != "worker" {
		t.Errorf("tab[1] = (app=%q cwdLabel=%q), want (aider, worker)", tabs[1].App, tabs[1].CwdLabel)
	}
}

func TestTabStatusMemoryPrevMsgOnlyOnWorkingAndAppChangeGuard(t *testing.T) {
	resetTabStatusMemory()
	t.Cleanup(resetTabStatusMemory)

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	withTabStatusClock(t, func() time.Time { return now })

	// 1. Done with msg seeds lastMsg for antigravity.
	tabs := []Tab{{
		ID:     "t1",
		App:    "antigravity",
		Status: &AgentStatus{State: "done", Msg: "Finished auth refactor"},
	}}
	applyTabStatusMemory("rex", tabs)
	if tabs[0].Status.Msg != "Finished auth refactor" || tabs[0].Status.PrevMsg {
		t.Fatalf("step 1 status = %+v", tabs[0].Status)
	}

	// 2. Working with empty msg carries over previous msg with PrevMsg=true.
	tabs = []Tab{{
		ID:     "t1",
		App:    "antigravity",
		Status: &AgentStatus{State: "working"},
	}}
	applyTabStatusMemory("rex", tabs)
	if tabs[0].Status.Msg != "Finished auth refactor" || !tabs[0].Status.PrevMsg {
		t.Fatalf("step 2 working status = %+v, want carried-over PrevMsg", tabs[0].Status)
	}

	// 3. Blocked with empty msg must NOT inherit stale previous-turn msg so the
	// blocked kind (Needs permission) is never masked.
	tabs = []Tab{{
		ID:     "t1",
		App:    "antigravity",
		Status: &AgentStatus{State: "blocked", Kind: "permission"},
	}}
	applyTabStatusMemory("rex", tabs)
	if tabs[0].Status.Msg != "" || tabs[0].Status.PrevMsg {
		t.Fatalf("step 3 blocked status = %+v, want empty Msg / PrevMsg=false", tabs[0].Status)
	}

	// 4. Transient empty App must NOT erase remembered app; switching to a
	// different app afterwards still clears stale lastMsg.
	tabs = []Tab{{
		ID:     "t1",
		App:    "",
		Status: &AgentStatus{State: "working"},
	}}
	applyTabStatusMemory("rex", tabs)
	if tabs[0].Status.Msg != "Finished auth refactor" || !tabs[0].Status.PrevMsg {
		t.Fatalf("step 4 transient empty-app status = %+v", tabs[0].Status)
	}

	tabs = []Tab{{
		ID:     "t1",
		App:    "claude",
		Status: &AgentStatus{State: "working"},
	}}
	applyTabStatusMemory("rex", tabs)
	if tabs[0].Status.Msg != "" || tabs[0].Status.PrevMsg {
		t.Fatalf("step 5 switched-app status = %+v, want cleared lastMsg", tabs[0].Status)
	}
}
