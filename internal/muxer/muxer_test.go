package muxer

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

// sameTab compares two tabs by their client-visible fields.
func sameTab(a, b Tab) bool {
	return a.ID == b.ID && a.Title == b.Title && a.Workspace == b.Workspace &&
		a.WorkspaceLabel == b.WorkspaceLabel &&
		a.Active == b.Active && a.Status == b.Status
}

func TestNestingEnv(t *testing.T) {
	t.Parallel()
	drop := []string{"TUNN_SSH", "TUNN_CACHE", "TERM",
		"HERDR_SOCKET_PATH", "HERDR_ANYTHING",
		"ZELLIJ", "ZELLIJ_SESSION_NAME", "ZELLIJ_PANE_ID",
		"TMUX", "TMUX_PANE", "TMUX_TMPDIR"}
	for _, k := range drop {
		if !NestingEnv(k) {
			t.Errorf("NestingEnv(%q) = false, want true", k)
		}
	}
	// GNU screen is gone from the node, so its markers are no longer ours to
	// drop (STY/WINDOW are generic enough to be someone else's anyway).
	keep := []string{"PATH", "HOME", "LANG", "TERM_PROGRAM", "STYLE", "WINDOWS",
		"STY", "WINDOW", "WINDOWNAME", "TMUXED"}
	for _, k := range keep {
		if NestingEnv(k) {
			t.Errorf("NestingEnv(%q) = true, want false", k)
		}
	}
}

// GNU screen is dropped from the node: it is not in the registry, so it is
// neither detected nor offered as a --shell choice. The name is spelled in
// two pieces so this file does not carry the literal the node no longer has.
func TestMuxersDropScreen(t *testing.T) {
	t.Parallel()
	const dropped = "scr" + "een"
	for _, m := range muxers {
		if m.Name() == dropped || ProgramName(m.AttachCmd()) == dropped {
			t.Fatalf("the dropped muxer is still in the registry: %+v", m)
		}
	}
}

// TestMuxerInterfaceRegistry pins which registered providers implement each
// optional muxer interface:
//   - attachUnitEnsurer: hc, tuios, and rex can attach with zero units; zellij
//     (`attach -c`) and herdr already create on attach.
//   - ProtoSource: rex and hc open in-process framed streams; herdr/zellij/tuios
//     exec their interactive TUI clients on a PTY.
//   - UnitFallbacker: rex and hc attach one unit at a time and switch to a
//     surviving unit when the attached one closes; herdr/zellij/tuios manage
//     focus inside their TUI.
func TestMuxerInterfaceRegistry(t *testing.T) {
	t.Parallel()
	type caps struct {
		ensurer  bool
		proto    bool
		fallback bool
	}
	want := map[string]caps{
		"hc":     {ensurer: true, proto: true, fallback: true},
		"rex":    {ensurer: true, proto: true, fallback: true},
		"tuios":  {ensurer: true, proto: false, fallback: false},
		"zellij": {ensurer: false, proto: false, fallback: false},
		"herdr":  {ensurer: false, proto: false, fallback: false},
		"tmux":   {ensurer: false, proto: false, fallback: false},
	}
	seen := make(map[string]bool, len(muxers))
	for _, mp := range muxers {
		name := mp.Name()
		seen[name] = true
		expected, known := want[name]
		if !known {
			t.Errorf("unexpected registered provider %q; update TestMuxerInterfaceRegistry", name)
			continue
		}
		if _, ok := mp.Muxer.(attachUnitEnsurer); ok != expected.ensurer {
			t.Errorf("provider %q implements attachUnitEnsurer = %v, want %v", name, ok, expected.ensurer)
		}
		if _, ok := mp.Muxer.(ProtoSource); ok != expected.proto {
			t.Errorf("provider %q implements ProtoSource = %v, want %v", name, ok, expected.proto)
		}
		if _, ok := mp.Muxer.(UnitFallbacker); ok != expected.fallback {
			t.Errorf("provider %q implements UnitFallbacker = %v, want %v", name, ok, expected.fallback)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("expected provider %q missing from muxers registry", name)
		}
	}
}

func TestNeighbourUnit(t *testing.T) {
	t.Parallel()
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
		if got := ProgramName(in); got != want {
			t.Errorf("ProgramName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHerdrPaneCwd(t *testing.T) {
	t.Parallel()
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

func mustParseZellijPanes(t *testing.T, out []byte) []zellijPane {
	t.Helper()
	panes, err := zellijPanesErr(out)
	if err != nil {
		t.Fatalf("zellijPanesErr: %v", err)
	}
	return panes
}

func TestHerdrTabsParse(t *testing.T) {
	t.Parallel()
	out := []byte(`{"result":{"tabs":[` +
		`{"tab_id":"w1:t1","workspace_id":"w1","number":1,"label":"agents","focused":true,"pane_count":1},` +
		`{"tab_id":"w1:t2","workspace_id":"w1","number":2,"label":"logs","focused":false,"pane_count":1}]}}`)
	parsed, err := herdrTabsParseErr(out)
	if err != nil {
		t.Fatalf("herdrTabsParseErr err = %v", err)
	}
	if len(parsed) != 2 {
		t.Fatalf("tabs = %+v, want 2", parsed)
	}
	if !sameTab(parsed[0].tab, Tab{ID: "w1:t1", Title: "agents", Workspace: "w1", Active: true}) || parsed[0].number != 1 {
		t.Errorf("tab 0 = %+v", parsed[0])
	}
	if !sameTab(parsed[1].tab, Tab{ID: "w1:t2", Title: "logs", Workspace: "w1", Active: false}) || parsed[1].number != 2 {
		t.Errorf("tab 1 = %+v", parsed[1])
	}
	if got, err := herdrTabsParseErr([]byte("not json")); err == nil || got != nil {
		t.Errorf("herdrTabsParseErr(bad) = (%+v, %v), want (nil, err)", got, err)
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
	tabs, cwd, err := (herdrMuxer{}).Tabs(context.Background(), Query{Shell: "herdr", NeedCwd: true})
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
	t.Parallel()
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
	hd := Query{Shell: "herdr"}
	for _, tc := range []TabRequest{
		{Action: "select", ID: "w1:p2"},
		{Action: "new"},
		{Action: "close", ID: "w1:p1"},
	} {
		if _, err := DoTabAction(ctx, hd, tc); err != nil {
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
		"herdr tab create --focus",
		"herdr pane list",
		"herdr pane close w1:p1",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

// TestNewTabHarness drives {"action":"new","harness":<h>}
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
		{"herdr plain", "herdr", herdrReply, "", []string{"herdr tab create --focus"}},
		{"herdr claude", "herdr", herdrReply, "claude", []string{"herdr tab create --focus", "herdr pane run w1F:p9 claude"}},
		{"herdr codex", "herdr", herdrReply, "codex", []string{"herdr tab create --focus", "herdr pane run w1F:p9 codex"}},
		{"herdr opencode", "herdr", herdrReply, "opencode", []string{"herdr tab create --focus", "herdr pane run w1F:p9 opencode"}},
		{"herdr pi", "herdr", herdrReply, "pi", []string{"herdr tab create --focus", "herdr pane run w1F:p9 pi"}},
		{"herdr antigravity", "herdr", herdrReply, "antigravity", []string{"herdr tab create --focus", "herdr pane run w1F:p9 agy"}},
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
			if _, err := DoTabAction(context.Background(), Query{Shell: tc.shell}, TabRequest{Action: "new", Harness: tc.harness}); err != nil {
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
	t.Parallel()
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
	t.Parallel()
	work := t.TempDir()
	// A bare array (current zellij): panes of two tabs, the focused one in the
	// second; tab order follows first sighting, panes collapse into one tab.
	out := []byte(`[` +
		`{"tab_id":0,"tab_name":"Tab #1","is_focused":false,"pane_cwd":"/nope"},` +
		`{"tab_id":1,"tab_name":"editor","is_focused":true,"pane_cwd":` + strconv.Quote(work) + `},` +
		`{"tab_id":1,"tab_name":"editor","is_focused":false,"pane_cwd":"/nope"}]`)
	tabs, cwd := zellijTabsParse(mustParseZellijPanes(t, out))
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
	if got, _ := zellijTabsParse(mustParseZellijPanes(t, wrapped)); len(got) != 1 || got[0].Title != "logs" {
		t.Errorf("wrapped listing = %+v", got)
	}
	if got, err := zellijPanesErr([]byte("not json")); err == nil || got != nil {
		t.Errorf("zellijPanesErr(bad) = (%+v, %v), want (nil, err)", got, err)
	}
}

func TestZellijTabActions(t *testing.T) {
	calls := withRunLog(t, func(string, []string) ([]byte, error) { return nil, nil })
	ctx := context.Background()
	zl := Query{Shell: "zellij attach -c tunn"}
	for _, tc := range []TabRequest{
		{Action: "select", ID: "2"},
		{Action: "new"},
		{Action: "close", ID: "2"},
	} {
		if _, err := DoTabAction(ctx, zl, tc); err != nil {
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
	if _, err := DoTabAction(ctx, Query{Shell: "bash -l"}, TabRequest{Action: "select", ID: "0"}); err == nil {
		t.Error("a plain shell accepted a tab action")
	}
	if _, err := DoTabAction(ctx, Query{Shell: "zellij"}, TabRequest{Action: "select"}); err == nil {
		t.Error("select without an id was accepted")
	}
	if _, err := DoTabAction(ctx, Query{Shell: "zellij"}, TabRequest{Action: "nope", ID: "0"}); err == nil {
		t.Error("an unknown action was accepted")
	}
	// An unknown harness must fail before any tab is created, whatever the
	// muxer, so a mistyped name never leaves a dead tab behind.
	for _, shell := range []string{"herdr", "zellij attach -c tunn"} {
		if _, err := DoTabAction(ctx, Query{Shell: shell}, TabRequest{Action: "new", Harness: "gpt"}); err == nil {
			t.Errorf("%s accepted an unknown harness", shell)
		}
	}
}

// TestTabWireFields pins the wire names shared with the Flutter tab selector:
// a herdr tab carries its workspace_label, an unlabelled tab omits it, and a
// tab action request reads harness off both control channels.
func TestTabWireFields(t *testing.T) {
	t.Parallel()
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
	// The tab action request reads cwd and harness.
	var req TabRequest
	if err := json.Unmarshal([]byte(`{"action":"new","cwd":"/tmp/work","harness":"claude"}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.Action != "new" || req.Cwd != "/tmp/work" || req.Harness != "claude" {
		t.Errorf("TabRequest = %+v", req)
	}
}

// ── OSC 7501 agent status ──────────────────────────────────────────────────

// TestHerdrTabStatusParse reads herdr's per-tab status in each shape it is
// seen in: a nested status object, flat fields, a bare agent_status string,
// and per-pane records nested in the tab (rolled up by priority).
func TestHerdrTabStatusParse(t *testing.T) {
	t.Parallel()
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
	parsed, err := herdrTabsParseErr(out)
	if err != nil {
		t.Fatalf("herdrTabsParseErr err = %v", err)
	}
	if len(parsed) != 5 {
		t.Fatalf("tabs = %+v, want 5", parsed)
	}
	want := []*AgentStatus{
		{State: "blocked", Kind: "permission", Msg: "Allow git push?"},
		{State: "working"},
		{State: "done"},
		nil, // w1:t4 reports no status (w1:t5 is checked below)
	}
	for i, w := range want {
		if w == nil {
			if parsed[i].tab.Status != nil {
				t.Errorf("tab %d status = %+v, want none", i, parsed[i].tab.Status)
			}
			continue
		}
		if parsed[i].tab.Status == nil || *parsed[i].tab.Status != *w {
			t.Errorf("tab %d status = %+v, want %+v", i, parsed[i].tab.Status, w)
		}
	}
	// The pane rollup picks blocked over done.
	if got := parsed[4].tab.Status; got == nil || got.State != "blocked" || got.Kind != "question" || got.Msg != "Which branch?" {
		t.Errorf("rolled-up pane status = %+v", got)
	}
}

// TestHerdrStatusTolerantShapes: an unknown state, or an unknown agent_status,
// yields no status rather than a guessed one.
func TestHerdrStatusTolerantShapes(t *testing.T) {
	t.Parallel()
	out := []byte(`{"result":{"tabs":[` +
		`{"tab_id":"w1:t1","label":"unknown","agent_status":"unknown"},` +
		`{"tab_id":"w1:t2","label":"bogus","status":{"state":"thinking"}},` +
		`{"tab_id":"w1:t3","label":"pending","agent_status":"pending"}]}}`)
	parsed, err := herdrTabsParseErr(out)
	if err != nil {
		t.Fatalf("herdrTabsParseErr err = %v", err)
	}
	if len(parsed) != 3 {
		t.Fatalf("tabs = %+v, want 3", parsed)
	}
	for _, p := range parsed {
		if p.tab.Status != nil {
			t.Errorf("tab %s status = %+v, want none", p.tab.ID, p.tab.Status)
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
	tabs, cwd, err := (herdrMuxer{}).Tabs(context.Background(), Query{Shell: "herdr", NeedCwd: true})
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
	t.Parallel()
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
	tabs, cwd := zellijTabsParse(mustParseZellijPanes(t, out))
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
	qt, _ := zellijTabsParse(mustParseZellijPanes(t, quiet))
	if len(qt) != 1 || qt[0].Status != nil {
		t.Errorf("quiet zellij tabs = %+v, want one status-less tab", qt)
	}
}

// ── Zellij 0.46+ alignment & session targeting ───────────────────────────────

func TestZellijSession(t *testing.T) {
	t.Parallel()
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
	named := Query{Shell: "zellij attach -c work"}
	namedWithCwd := named
	namedWithCwd.NeedCwd = true
	_, _, _ = (zellijMuxer{}).Tabs(ctx, namedWithCwd)
	_, _ = DoTabAction(ctx, named, TabRequest{Action: "select", ID: "1"})
	_, _ = DoTabAction(ctx, named, TabRequest{Action: "new", Harness: "claude"})
	_, _ = DoTabAction(ctx, named, TabRequest{Action: "close", ID: "1"})

	// Bare zellij (no session in --shell) omits -s.
	bare := Query{Shell: "zellij"}
	_, _, _ = (zellijMuxer{}).Tabs(ctx, bare)
	_, _ = DoTabAction(ctx, bare, TabRequest{Action: "select", ID: "2"})

	want := []string{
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
// plugin panes are skipped in Tabs, PascalCase program_status[]
// entries roll up by priority, and harness detection uses program_status[].app
// first, falling back to pane_command when no PID is reported.
func TestZellij046Fixture(t *testing.T) {
	t.Parallel()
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

	tabs, cwd := zellijTabsParse(mustParseZellijPanes(t, out))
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

func TestZellijTabsPaneCwd(t *testing.T) {
	t.Parallel()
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

	tabs, cwd := zellijTabsParse(mustParseZellijPanes(t, out))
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
	tabs2, _ := zellijTabsParse(mustParseZellijPanes(t, out2))
	if len(tabs2) != 1 || tabs2[0].paneCwd != dirA {
		t.Errorf("focused-first paneCwd = %+v, want %q", tabs2, dirA)
	}
}

func TestHerdrNewTabCwd(t *testing.T) {
	work := t.TempDir()
	calls := withRunLog(t, func(string, []string) ([]byte, error) {
		return []byte(`{"result":{"root_pane":{"pane_id":"w1F:p9"}}}`), nil
	})
	ctx := context.Background()
	hd := Query{Shell: "herdr"}

	// Plain new tab.
	if _, err := DoTabAction(ctx, hd, TabRequest{Action: "new"}); err != nil {
		t.Fatalf("new plain: %v", err)
	}
	// Cwd only.
	if _, err := DoTabAction(ctx, hd, TabRequest{Action: "new", Cwd: work}); err != nil {
		t.Fatalf("new cwd only: %v", err)
	}
	// Cwd + harness together.
	if _, err := DoTabAction(ctx, hd, TabRequest{Action: "new", Cwd: work, Harness: "claude"}); err != nil {
		t.Fatalf("new cwd+harness: %v", err)
	}
	// Non-existent or relative cwd is ignored via dir().
	if _, err := DoTabAction(ctx, hd, TabRequest{Action: "new", Cwd: "/no/such/directory/for/herdr"}); err != nil {
		t.Fatalf("new missing cwd: %v", err)
	}
	if _, err := DoTabAction(ctx, hd, TabRequest{Action: "new", Cwd: "relative/path"}); err != nil {
		t.Fatalf("new relative cwd: %v", err)
	}

	want := []string{
		"herdr tab create --focus",
		"herdr tab create --focus --cwd " + work,
		"herdr tab create --focus --cwd " + work,
		"herdr pane run w1F:p9 claude",
		"herdr tab create --focus",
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
	zl := Query{Shell: "zellij attach -c tunn"}

	// Existing directory cwd passes --cwd for both plain and harness tabs.
	if _, err := DoTabAction(ctx, zl, TabRequest{Action: "new", Cwd: work}); err != nil {
		t.Fatalf("new plain with cwd: %v", err)
	}
	if _, err := DoTabAction(ctx, zl, TabRequest{Action: "new", Cwd: work, Harness: "claude"}); err != nil {
		t.Fatalf("new claude with cwd: %v", err)
	}
	// Non-path or non-existent cwd omits --cwd.
	if _, err := DoTabAction(ctx, zl, TabRequest{Action: "new", Cwd: "w1F"}); err != nil {
		t.Fatalf("new non-path cwd: %v", err)
	}
	if _, err := DoTabAction(ctx, zl, TabRequest{Action: "new", Cwd: "/no/such/directory/for/zellij", Harness: "codex"}); err != nil {
		t.Fatalf("new missing dir cwd: %v", err)
	}

	want := []string{
		"zellij -s tunn action new-tab --cwd " + work,
		"zellij -s tunn action new-tab --cwd " + work + " -- claude",
		"zellij -s tunn action new-tab",
		"zellij -s tunn action new-tab -- codex",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

func TestNewTabPromptHerdrAndZellij(t *testing.T) {
	herdrReplyFor := func(shell string) func(string, []string) ([]byte, error) {
		return func(string, []string) ([]byte, error) {
			if shell == "" {
				return []byte(`{"result":{"root_pane":{"pane_id":"w1F:p9"}}}`), nil
			}
			return []byte(`{"result":{"root_pane":{"pane_id":"w1F:p9","shell":` + strconv.Quote(shell) + `}}}`), nil
		}
	}

	t.Run("herdr posix shell-quotes prompt safely with cwd", func(t *testing.T) {
		work := t.TempDir()
		var gotArgs [][]string
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotArgs = append(gotArgs, append([]string{name}, args...))
			return herdrReplyFor("/bin/sh")(name, args)
		})
		if _, err := DoTabAction(context.Background(), Query{Shell: "herdr"}, TabRequest{
			Action:  "new",
			Cwd:     work,
			Harness: "claude",
			Prompt:  "it's a --flag\nline 2",
		}); err != nil {
			t.Fatalf("herdr claude prompt: %v", err)
		}
		if _, err := DoTabAction(context.Background(), Query{Shell: "herdr"}, TabRequest{
			Action:  "new",
			Harness: "antigravity",
			Prompt:  "review PR",
		}); err != nil {
			t.Fatalf("herdr agy prompt: %v", err)
		}
		if len(gotArgs) != 4 {
			t.Fatalf("calls = %#v, want 4", gotArgs)
		}
		wantCreate1 := []string{"herdr", "tab", "create", "--focus", "--cwd", work}
		wantRun1 := []string{"herdr", "pane", "run", "w1F:p9", "claude -- 'it'\\''s a --flag\nline 2'"}
		wantRun2 := []string{"herdr", "pane", "run", "w1F:p9", "agy '--prompt-interactive=review PR'"}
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

	t.Run("herdr powershell quotes apostrophes and smart quotes safely", func(t *testing.T) {
		var gotArgs [][]string
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotArgs = append(gotArgs, append([]string{name}, args...))
			return herdrReplyFor("powershell.exe")(name, args)
		})
		if _, err := DoTabAction(context.Background(), Query{Shell: "herdr"}, TabRequest{
			Action:  "new",
			Harness: "claude",
			Prompt:  "x'; Write-Output RCE #",
		}); err != nil {
			t.Fatalf("herdr ps claude prompt: %v", err)
		}
		wantRun := []string{"herdr", "pane", "run", "w1F:p9", "claude '--' 'x''; Write-Output RCE #'"}
		if len(gotArgs) != 2 || !slices.Equal(gotArgs[1], wantRun) {
			t.Fatalf("calls = %#v, want pane run %#v", gotArgs, wantRun)
		}
	})

	t.Run("herdr cmd.exe fails closed without calling pane run on metacharacters", func(t *testing.T) {
		var gotArgs [][]string
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotArgs = append(gotArgs, append([]string{name}, args...))
			return herdrReplyFor(`C:\Windows\system32\cmd.exe`)(name, args)
		})
		if _, err := DoTabAction(context.Background(), Query{Shell: "herdr"}, TabRequest{
			Action:  "new",
			Harness: "claude",
			Prompt:  "fix build & echo RCE",
		}); err == nil {
			t.Fatal("expected cmd.exe metacharacter prompt to fail closed")
		}
		if len(gotArgs) != 1 {
			t.Fatalf("calls = %#v, must not invoke herdr pane run after quoting failure", gotArgs)
		}
	})

	t.Run("herdr windows defaults to COMSPEC fail-closed when pane shell omitted", func(t *testing.T) {
		prevGOOS := hostGOOS
		hostGOOS = "windows"
		t.Cleanup(func() { hostGOOS = prevGOOS })
		withEnviron(t, []string{`COMSPEC=C:\Windows\system32\cmd.exe`})

		var gotArgs [][]string
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotArgs = append(gotArgs, append([]string{name}, args...))
			return herdrReplyFor("")(name, args)
		})
		if _, err := DoTabAction(context.Background(), Query{Shell: "herdr"}, TabRequest{
			Action:  "new",
			Harness: "claude",
			Prompt:  "fix build & echo RCE",
		}); err == nil {
			t.Fatal("expected windows COMSPEC cmd.exe fallback to fail closed")
		}
		if len(gotArgs) != 1 {
			t.Fatalf("calls = %#v, must not invoke herdr pane run after quoting failure", gotArgs)
		}
	})

	t.Run("zellij passes prompt argv verbatim after --", func(t *testing.T) {
		var gotArgs [][]string
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotArgs = append(gotArgs, append([]string{name}, args...))
			return nil, nil
		})
		work := t.TempDir()
		zl := Query{Shell: "zellij attach -c tunn"}
		if _, err := DoTabAction(context.Background(), zl, TabRequest{
			Action:  "new",
			Cwd:     work,
			Harness: "opencode",
			Prompt:  "check 'quotes' & spaces",
		}); err != nil {
			t.Fatalf("zellij opencode prompt: %v", err)
		}
		if _, err := DoTabAction(context.Background(), zl, TabRequest{
			Action:  "new",
			Harness: "pi",
			Prompt:  "--weird-prompt",
		}); err != nil {
			t.Fatalf("zellij pi prompt: %v", err)
		}
		want0 := []string{"zellij", "-s", "tunn", "action", "new-tab", "--cwd", work, "--", "opencode", "--prompt=check 'quotes' & spaces"}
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
			if _, err := DoTabAction(context.Background(), Query{Shell: shell}, TabRequest{
				Action: "new",
				Prompt: "fix tests",
			}); err == nil {
				t.Errorf("%s accepted a prompt without harness", shell)
			}
		}
	})
}

func TestApplyCwdLabelAndDirExpansion(t *testing.T) {
	home := t.TempDir()
	subDir := filepath.Join(home, "Projects", "api")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	tabs := []Tab{
		// Single-session muxer (empty Workspace) populates Cwd & CwdLabel without fabricating Workspace.
		{ID: "t1", Title: "api", paneCwd: subDir + "/"},
		// Root path handled cleanly.
		{ID: "t2", Title: "root", paneCwd: "/"},
		// Home directory uses "~" for both Cwd and CwdLabel.
		{ID: "tHome", Title: "Antigravity", paneCwd: home + "/"},
		// Empty paneCwd leaves Workspace, Cwd, and CwdLabel empty.
		{ID: "t3", Title: "plain"},
		// Native herdr workspace + label preserved; distinct folder populates CwdLabel.
		{ID: "h1", Title: "herdr", Workspace: "w1", WorkspaceLabel: "backend", paneCwd: subDir},
		// Native workspace label matching folder basename omits redundant CwdLabel.
		{ID: "h2", Title: "herdr-same", Workspace: "w2", WorkspaceLabel: "api", paneCwd: subDir},
		// Native tuios workspace preserved and CwdLabel populated.
		{ID: "u1", Title: "tuios", Workspace: "1", WorkspaceLabel: "", paneCwd: subDir},
	}
	applyCwdLabel(tabs)
	wantCwd := filepath.FromSlash("~/Projects/api")

	if tabs[0].Workspace != "" || tabs[0].WorkspaceLabel != "" || tabs[0].Cwd != wantCwd || tabs[0].CwdLabel != "api" {
		t.Errorf("tab[0] = (ws=%q wsLbl=%q cwd=%q cwdLbl=%q)", tabs[0].Workspace, tabs[0].WorkspaceLabel, tabs[0].Cwd, tabs[0].CwdLabel)
	}
	wantRoot := filepath.FromSlash("/")
	if tabs[1].Workspace != "" || tabs[1].Cwd != wantRoot || tabs[1].CwdLabel != wantRoot {
		t.Errorf("tab[1] = (ws=%q cwd=%q cwdLbl=%q)", tabs[1].Workspace, tabs[1].Cwd, tabs[1].CwdLabel)
	}
	if tabs[2].Workspace != "" || tabs[2].Cwd != "~" || tabs[2].CwdLabel != "~" {
		t.Errorf("tab[2] = (ws=%q cwd=%q cwdLbl=%q)", tabs[2].Workspace, tabs[2].Cwd, tabs[2].CwdLabel)
	}
	if tabs[3].Workspace != "" || tabs[3].Cwd != "" || tabs[3].CwdLabel != "" {
		t.Errorf("tab[3] = (ws=%q cwd=%q cwdLbl=%q)", tabs[3].Workspace, tabs[3].Cwd, tabs[3].CwdLabel)
	}
	if tabs[4].Workspace != "w1" || tabs[4].WorkspaceLabel != "backend" || tabs[4].Cwd != wantCwd || tabs[4].CwdLabel != "api" {
		t.Errorf("tab[4] = (ws=%q wsLbl=%q cwd=%q cwdLbl=%q)", tabs[4].Workspace, tabs[4].WorkspaceLabel, tabs[4].Cwd, tabs[4].CwdLabel)
	}
	if tabs[5].Workspace != "w2" || tabs[5].WorkspaceLabel != "api" || tabs[5].Cwd != wantCwd || tabs[5].CwdLabel != "" {
		t.Errorf("tab[5] = (ws=%q wsLbl=%q cwd=%q cwdLbl=%q)", tabs[5].Workspace, tabs[5].WorkspaceLabel, tabs[5].Cwd, tabs[5].CwdLabel)
	}
	if tabs[6].Workspace != "1" || tabs[6].WorkspaceLabel != "" || tabs[6].Cwd != wantCwd || tabs[6].CwdLabel != "api" {
		t.Errorf("tab[6] = (ws=%q wsLbl=%q cwd=%q cwdLbl=%q)", tabs[6].Workspace, tabs[6].WorkspaceLabel, tabs[6].Cwd, tabs[6].CwdLabel)
	}

	// dir() tilde expansion
	if got := dir("~"); got != home {
		t.Errorf("dir(~) = %q, want %q", got, home)
	}
	if got := dir("~/Projects/api"); got != subDir {
		t.Errorf("dir(~/Projects/api) = %q, want %q", got, subDir)
	}
	if got := dir("~/nonexistent-dir"); got != "" {
		t.Errorf("dir(~/nonexistent-dir) = %q, want empty", got)
	}
	if got := dir("~otheruser/Projects/api"); got != "" {
		t.Errorf("dir(~otheruser/...) = %q, want empty", got)
	}
	if got := dir("relative/path"); got != "" {
		t.Errorf("dir(relative) = %q, want empty", got)
	}
}

func TestHerdrNewTabWorkspaceAndTildeCwd(t *testing.T) {
	home := t.TempDir()
	workDir := filepath.Join(home, "Projects", "api")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	var gotArgs []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "herdr" {
			gotArgs = append([]string(nil), args...)
			return []byte(`{"result":{"root_pane":{"pane_id":"w2:p1","terminal_id":"w2:t1"}}}`), nil
		}
		return nil, errors.New("unexpected " + name)
	})

	if _, err := DoTabAction(context.Background(), Query{Shell: "herdr"}, TabRequest{
		Action:    "new",
		Workspace: "w2",
		Cwd:       "~/Projects/api",
	}); err != nil {
		t.Fatalf("DoTabAction err = %v", err)
	}
	want := []string{"tab", "create", "--focus", "--workspace", "w2", "--cwd", workDir}
	if len(gotArgs) != len(want) {
		t.Fatalf("herdr args = %v, want %v", gotArgs, want)
	}
	for i := range want {
		if gotArgs[i] != want[i] {
			t.Errorf("herdr args[%d] = %q, want %q", i, gotArgs[i], want[i])
		}
	}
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

	tabs, _, err := Tabs(context.Background(), zellijMuxer{}, Query{Shell: "zellij attach -c tunn"})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}
	wantBase := filepath.Base(work)
	if tabs[0].Title != "Refactor router" || tabs[0].App != "claude" || tabs[0].Workspace != "" || tabs[0].CwdLabel != wantBase {
		t.Errorf("tab[0] = (title=%q app=%q ws=%q cwdLabel=%q), want (Refactor router, claude, \"\", %q)", tabs[0].Title, tabs[0].App, tabs[0].Workspace, tabs[0].CwdLabel, wantBase)
	}
	if tabs[1].Title != "ops" || tabs[1].App != "codex" || tabs[1].Workspace != "" || tabs[1].CwdLabel != wantBase {
		t.Errorf("tab[1] = (title=%q app=%q ws=%q cwdLabel=%q), want (ops, codex, \"\", %q)", tabs[1].Title, tabs[1].App, tabs[1].Workspace, tabs[1].CwdLabel, wantBase)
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

	tabs, _, err := Tabs(context.Background(), herdrMuxer{}, Query{})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}
	// p1 cwd basename matches WorkspaceLabel "backend" -> CwdLabel omitted, Cwd populated.
	if tabs[0].App != "claude" || tabs[0].CwdLabel != "" || tabs[0].Cwd == "" {
		t.Errorf("tab[0] = (app=%q cwd=%q cwdLabel=%q), want (claude, non-empty, \"\")", tabs[0].App, tabs[0].Cwd, tabs[0].CwdLabel)
	}
	// p2 cwd basename "worker" differs from WorkspaceLabel "backend" -> CwdLabel and Cwd populated.
	if tabs[1].App != "aider" || tabs[1].CwdLabel != "worker" || tabs[1].Cwd == "" {
		t.Errorf("tab[1] = (app=%q cwd=%q cwdLabel=%q), want (aider, non-empty, worker)", tabs[1].App, tabs[1].Cwd, tabs[1].CwdLabel)
	}
}

func TestTildePath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		dir  string
		home string
		want string
	}{
		{"", "/home/dev", ""},
		{"/home/dev", "/home/dev", "~"},
		{"/home/dev/", "/home/dev/", "~"},
		{"/home/dev/Projects/api", "/home/dev", "~/Projects/api"},
		{"/home/dev/Projects/api/", "/home/dev/", "~/Projects/api"},
		{"/home/developer/api", "/home/dev", "/home/developer/api"},
		{"/var/log", "/home/dev", "/var/log"},
		{"/", "/home/dev", "/"},
		{"/home/dev/Projects/api", "", "/home/dev/Projects/api"},
		{"/home/dev/Projects/api", "/", "/home/dev/Projects/api"},
	}
	for _, tc := range cases {
		if got := tildePath(tc.dir, tc.home); filepath.ToSlash(got) != tc.want {
			t.Errorf("tildePath(%q, %q) = %q, want %q", tc.dir, tc.home, got, tc.want)
		}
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

func TestHerdrCurrentSize(t *testing.T) {
	sq, ok := Muxer(herdrMuxer{}).(SizeQuerier)
	if !ok {
		t.Fatal("herdrMuxer does not implement SizeQuerier")
	}

	t.Run("single pane returns pane rect dimensions", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "herdr" && len(args) >= 2 && args[0] == "pane" && args[1] == "list" {
				return []byte(`{"result":{"panes":[{"pane_id":"p1","tab_id":"t1","focused":true}]}}`), nil
			}
			if name == "herdr" && len(args) >= 2 && args[0] == "pane" && args[1] == "layout" {
				return []byte(`{"result":{"layout":{"focused_pane_id":"p1","panes":[{"pane_id":"p1","rect":{"x":0,"y":1,"width":180,"height":48}}]}}}`), nil
			}
			return nil, errors.New("unexpected " + name)
		})
		cols, rows := sq.CurrentSize(context.Background(), Query{Shell: "herdr", Unit: "p1"})
		if cols != 180 || rows != 48 {
			t.Fatalf("CurrentSize() = %dx%d, want 180x48", cols, rows)
		}
	})

	t.Run("split tab returns bounding box", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "herdr" && len(args) >= 2 && args[0] == "pane" && args[1] == "list" {
				return []byte(`{"result":{"panes":[{"pane_id":"p1","tab_id":"t1","focused":true},{"pane_id":"p2","tab_id":"t1","focused":false}]}}`), nil
			}
			if name == "herdr" && len(args) >= 2 && args[0] == "pane" && args[1] == "layout" {
				return []byte(`{"result":{"layout":{"focused_pane_id":"p1","panes":[{"pane_id":"p1","rect":{"x":0,"y":0,"width":90,"height":48}},{"pane_id":"p2","rect":{"x":91,"y":0,"width":89,"height":48}}]}}}`), nil
			}
			return nil, errors.New("unexpected " + name)
		})
		cols, rows := sq.CurrentSize(context.Background(), Query{Shell: "herdr"})
		if cols != 180 || rows != 48 {
			t.Fatalf("CurrentSize() = %dx%d, want 180x48", cols, rows)
		}
	})
}

func TestZellijCurrentSize(t *testing.T) {
	sq, ok := Muxer(zellijMuxer{}).(SizeQuerier)
	if !ok {
		t.Fatal("zellijMuxer does not implement SizeQuerier")
	}

	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "zellij" {
			return []byte(`[
				{"id":1,"tab_id":1,"is_focused":false,"is_plugin":true,"pane_x":0,"pane_y":0,"pane_columns":200,"pane_rows":2},
				{"id":2,"tab_id":1,"is_focused":true,"is_plugin":false,"pane_x":0,"pane_y":1,"pane_columns":90,"pane_rows":47},
				{"id":3,"tab_id":1,"is_focused":false,"is_plugin":false,"pane_x":90,"pane_y":1,"pane_columns":90,"pane_rows":47},
				{"id":4,"tab_id":2,"is_focused":false,"is_plugin":false,"pane_x":0,"pane_y":0,"pane_columns":80,"pane_rows":24}
			]`), nil
		}
		return nil, errors.New("unexpected " + name)
	})
	cols, rows := sq.CurrentSize(context.Background(), Query{Shell: "zellij attach -c tunn"})
	if cols != 180 || rows != 48 {
		t.Fatalf("CurrentSize() = %dx%d, want 180x48", cols, rows)
	}
}

// ── OSC 7501 status helpers (folded from osc7501_test.go) ────────────────────

// TestNewAgentStatus pins the validation a muxer record's status goes through:
// the state must be one of the five the contract names, and kind is honored
// only for blocked.
func TestNewAgentStatus(t *testing.T) {
	t.Parallel()
	if _, ok := newAgentStatus("thinking", "", ""); ok {
		t.Error("an unknown state was accepted")
	}
	if _, ok := newAgentStatus("", "", ""); ok {
		t.Error("an empty state was accepted")
	}
	for _, state := range []string{"idle", "working", "done", "error"} {
		got, ok := newAgentStatus(state, "permission", "")
		if !ok || got.State != state || got.Kind != "" {
			t.Errorf("newAgentStatus(%q, permission) = %+v ok=%v, want the state with no kind", state, got, ok)
		}
	}
	if got, ok := newAgentStatus("blocked", "question", ""); !ok || got.Kind != "question" {
		t.Errorf("blocked/question = %+v ok=%v", got, ok)
	}
	if got, _ := newAgentStatus("blocked", "nonsense", ""); got.Kind != "" {
		t.Errorf("an unknown kind was kept: %+v", got)
	}
}

// TestClampMsg pins the one-line, rune-capped normalisation a status message
// goes through.
func TestClampMsg(t *testing.T) {
	t.Parallel()
	if got := clampMsg(""); got != "" {
		t.Errorf("clampMsg(\"\") = %q", got)
	}
	if got := clampMsg("line one\nline two\r"); got != "line one line two" {
		t.Errorf("clampMsg(newlines) = %q", got)
	}
	if got := clampMsg("  padded  "); got != "padded" {
		t.Errorf("clampMsg(padding) = %q", got)
	}
	if got := clampMsg(strings.Repeat("x", 300)); len([]rune(got)) != oscMaxMsgRunes {
		t.Errorf("clampMsg(long) = %d runes, want %d", len([]rune(got)), oscMaxMsgRunes)
	}
}

// TestHigherStatus pins the precedence order: blocked > error > working >
// done > idle, nil-safe.
func TestHigherStatus(t *testing.T) {
	t.Parallel()
	order := []string{"idle", "done", "working", "error", "blocked"}
	for i := range order {
		a := &AgentStatus{State: order[0]}
		b := &AgentStatus{State: order[i]}
		if got := higherStatus(a, b); got.State != order[i] {
			t.Errorf("higherStatus(%s, %s) = %s", order[0], order[i], got.State)
		}
		if got := higherStatus(b, a); got.State != order[i] {
			t.Errorf("higherStatus(%s, %s) = %s", order[i], order[0], got.State)
		}
	}
	if got := higherStatus(nil, &AgentStatus{State: "idle"}); got == nil || got.State != "idle" {
		t.Errorf("higherStatus(nil, x) = %+v", got)
	}
	if got := higherStatus(&AgentStatus{State: "idle"}, nil); got == nil || got.State != "idle" {
		t.Errorf("higherStatus(x, nil) = %+v", got)
	}
	if got := higherStatus(nil, nil); got != nil {
		t.Errorf("higherStatus(nil, nil) = %+v", got)
	}
}

func TestStatusAccumulator(t *testing.T) {
	t.Parallel()

	t.Run("higher priority overwrites app and title", func(t *testing.T) {
		var acc statusAccumulator
		acc.add(&AgentStatus{State: "working", Msg: "building"}, " aider ", " Build ")
		acc.add(&AgentStatus{State: "blocked", Kind: "permission", Msg: "allow?"}, " claude ", " Approve ")
		if acc.status == nil || acc.status.State != "blocked" || acc.status.Kind != "permission" {
			t.Fatalf("status = %+v, want blocked/permission", acc.status)
		}
		if acc.app != "claude" || acc.title != "Approve" {
			t.Fatalf("meta = (%q, %q), want (claude, Approve)", acc.app, acc.title)
		}
	})

	t.Run("higher priority with empty metadata preserves prior metadata", func(t *testing.T) {
		var acc statusAccumulator
		acc.add(&AgentStatus{State: "working"}, "aider", "Work")
		acc.add(&AgentStatus{State: "error", Msg: "boom"}, "", "  ")
		if acc.status == nil || acc.status.State != "error" {
			t.Fatalf("status = %+v, want error", acc.status)
		}
		if acc.app != "aider" || acc.title != "Work" {
			t.Fatalf("meta = (%q, %q), want (aider, Work)", acc.app, acc.title)
		}
	})

	t.Run("tie or lower priority does not overwrite existing metadata but fills blanks", func(t *testing.T) {
		var acc statusAccumulator
		acc.add(&AgentStatus{State: "blocked", Kind: "question", Msg: "first"}, "", "FirstTitle")
		// Tie: keeps first status and title, fills empty app.
		acc.add(&AgentStatus{State: "blocked", Kind: "auth", Msg: "second"}, "codex", "SecondTitle")
		// Lower priority: cannot overwrite either app or title.
		acc.add(&AgentStatus{State: "working", Msg: "third"}, "aider", "ThirdTitle")
		if acc.status == nil || acc.status.Msg != "first" || acc.status.Kind != "question" {
			t.Fatalf("status = %+v, want first blocked/question", acc.status)
		}
		if acc.app != "codex" || acc.title != "FirstTitle" {
			t.Fatalf("meta = (%q, %q), want (codex, FirstTitle)", acc.app, acc.title)
		}
	})

	t.Run("nil status still provides fallback metadata and is overwritten by first valid status", func(t *testing.T) {
		var acc statusAccumulator
		acc.add(nil, "fallback-app", "fallback-title")
		acc.add(nil, "ignored-app", "ignored-title")
		if acc.status != nil || acc.app != "fallback-app" || acc.title != "fallback-title" {
			t.Fatalf("after nil adds: status=%+v app=%q title=%q", acc.status, acc.app, acc.title)
		}
		acc.add(&AgentStatus{State: "idle"}, "real-app", "")
		if acc.status == nil || acc.status.State != "idle" || acc.app != "real-app" || acc.title != "fallback-title" {
			t.Fatalf("after valid add: status=%+v app=%q title=%q", acc.status, acc.app, acc.title)
		}
	})
}

func TestNormalizeDirInput(t *testing.T) {
	t.Parallel()

	t.Run("windows", func(t *testing.T) {
		const home = `C:\Users\Alice`
		cases := []struct {
			name   string
			path   string
			home   string
			want   string
			wantOK bool
		}{
			// Canonical SFTP drive paths
			{name: "sftp_drive_path", path: "/C:/Users/Alice/repo", home: home, want: `C:\Users\Alice\repo`, wantOK: true},
			{name: "sftp_secondary_drive", path: "/D:/work/repo", home: home, want: `D:\work\repo`, wantOK: true},
			{name: "sftp_lowercase_drive", path: "/c:/Users/Alice/repo", home: home, want: `C:\Users\Alice\repo`, wantOK: true},
			{name: "sftp_mixed_slashes", path: `/C:\Users\Alice/repo/`, home: home, want: `C:\Users\Alice\repo`, wantOK: true},
			{name: "sftp_dotdot_clamps_at_root", path: "/C:/Users/Alice/../../../repo", home: home, want: `C:\repo`, wantOK: true},

			// Drive root canonicalization
			{name: "root_sftp_bare", path: "/C:", home: home, want: `C:\`, wantOK: true},
			{name: "root_sftp_slash", path: "/C:/", home: home, want: `C:\`, wantOK: true},
			{name: "root_sftp_backslash", path: `/C:\`, home: home, want: `C:\`, wantOK: true},
			{name: "root_sftp_d_bare", path: "/D:", home: home, want: `D:\`, wantOK: true},
			{name: "root_sftp_d_slash", path: "/D:/", home: home, want: `D:\`, wantOK: true},
			{name: "root_native_bare", path: "C:", home: home, want: `C:\`, wantOK: true},
			{name: "root_native_slash", path: "C:/", home: home, want: `C:\`, wantOK: true},
			{name: "root_native_backslash", path: `C:\`, home: home, want: `C:\`, wantOK: true},
			{name: "root_native_d_bare", path: "D:", home: home, want: `D:\`, wantOK: true},
			{name: "root_native_lowercase", path: "d:", home: home, want: `D:\`, wantOK: true},

			// Native Windows paths
			{name: "native_backslash", path: `C:\Users\Alice\repo`, home: home, want: `C:\Users\Alice\repo`, wantOK: true},
			{name: "native_forward_slash", path: "C:/Users/Alice/repo", home: home, want: `C:\Users\Alice\repo`, wantOK: true},
			{name: "native_trailing_slash", path: `C:\Users\Alice\repo\`, home: home, want: `C:\Users\Alice\repo`, wantOK: true},

			// Tilde expansion (~, ~/..., ~\...)
			{name: "tilde_home", path: "~", home: home, want: `C:\Users\Alice`, wantOK: true},
			{name: "tilde_forward_root", path: "~/", home: home, want: `C:\Users\Alice`, wantOK: true},
			{name: "tilde_backslash_root", path: `~\`, home: home, want: `C:\Users\Alice`, wantOK: true},
			{name: "tilde_forward_sub", path: "~/proj", home: home, want: `C:\Users\Alice\proj`, wantOK: true},
			{name: "tilde_backslash_sub", path: `~\proj`, home: home, want: `C:\Users\Alice\proj`, wantOK: true},
			{name: "tilde_nested_mixed", path: `~/Projects\api/`, home: home, want: `C:\Users\Alice\Projects\api`, wantOK: true},
			{name: "tilde_parent_clamps_to_drive_root", path: `~\..\..\..\repo`, home: home, want: `C:\repo`, wantOK: true},
			{name: "tilde_home_drive_root", path: `~\proj`, home: `C:\`, want: `C:\proj`, wantOK: true},
			{name: "tilde_home_sftp_form", path: "~/proj", home: "/C:/Users/Alice", want: `C:\Users\Alice\proj`, wantOK: true},
			{name: "tilde_empty_home_rejected", path: "~/proj", home: "", want: "", wantOK: false},
			{name: "tilde_unc_home_rejected", path: "~", home: `\\server\share`, want: "", wantOK: false},
			{name: "tilde_posix_home_rejected", path: "~/proj", home: "/home/alice", want: "", wantOK: false},
			{name: "tilde_otheruser_forward_rejected", path: "~otheruser/proj", home: home, want: "", wantOK: false},
			{name: "tilde_otheruser_backslash_rejected", path: `~otheruser\proj`, home: home, want: "", wantOK: false},

			// Generic POSIX and relative paths rejected (preserves muxer_tuios_test.go:104)
			{name: "empty_rejected", path: "", home: home, want: "", wantOK: false},
			{name: "posix_tmp_rejected", path: "/tmp", home: home, want: "", wantOK: false},
			{name: "posix_root_rejected", path: "/", home: home, want: "", wantOK: false},
			{name: "posix_abs_rejected", path: "/Users/Alice", home: home, want: "", wantOK: false},
			{name: "root_backslash_rejected", path: `\tmp`, home: home, want: "", wantOK: false},
			{name: "leading_backslash_drive_rejected", path: `\C:\Users\Alice`, home: home, want: "", wantOK: false},
			{name: "relative_rejected", path: "relative/path", home: home, want: "", wantOK: false},
			{name: "drive_relative_rejected", path: "C:foo", home: home, want: "", wantOK: false},
			{name: "sftp_drive_relative_rejected", path: "/C:foo", home: home, want: "", wantOK: false},
			{name: "nul_byte_rejected", path: "/C:/Users/Alice\x00repo", home: home, want: "", wantOK: false},

			// UNC and Win32/NT device paths rejected before os.Stat
			{name: "unc_backslash", path: `\\server\share`, home: home, want: "", wantOK: false},
			{name: "unc_backslash_sub", path: `\\server\share\dir`, home: home, want: "", wantOK: false},
			{name: "unc_forward", path: "//server/share", home: home, want: "", wantOK: false},
			{name: "unc_forward_sub", path: "//server/share/dir", home: home, want: "", wantOK: false},
			{name: "unc_slash_two_backslashes", path: `/\\server\share`, home: home, want: "", wantOK: false},
			{name: "unc_slash_backslash", path: `/\server\share`, home: home, want: "", wantOK: false},
			{name: "unc_backslash_slash", path: `\/server/share`, home: home, want: "", wantOK: false},
			{name: "unc_bare_double_backslash", path: `\\`, home: home, want: "", wantOK: false},
			{name: "unc_bare_double_slash", path: "//", home: home, want: "", wantOK: false},
			{name: "device_extended_backslash", path: `\\?\C:\foo`, home: home, want: "", wantOK: false},
			{name: "device_extended_unc", path: `\\?\UNC\server\share`, home: home, want: "", wantOK: false},
			{name: "device_dot_pipe", path: `\\.\pipe\foo`, home: home, want: "", wantOK: false},
			{name: "device_forward_extended", path: "//?/C:/foo", home: home, want: "", wantOK: false},
			{name: "device_forward_dot", path: "//./NUL", home: home, want: "", wantOK: false},
			{name: "device_mixed_extended", path: `/\?\C:\foo`, home: home, want: "", wantOK: false},
			{name: "nt_object_backslash", path: `\??\C:\foo`, home: home, want: "", wantOK: false},
			{name: "nt_object_forward", path: "/??/C:/foo", home: home, want: "", wantOK: false},
			{name: "nt_object_bare", path: `\??`, home: home, want: "", wantOK: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := normalizeDirInput(tc.path, tc.home, true)
				if ok != tc.wantOK || got != tc.want {
					t.Fatalf("normalizeDirInput(%q, %q, true) = (%q, %v), want (%q, %v)",
						tc.path, tc.home, got, ok, tc.want, tc.wantOK)
				}
			})
		}
	})

	t.Run("posix", func(t *testing.T) {
		const home = "/home/alice"
		cases := []struct {
			name   string
			path   string
			home   string
			want   string
			wantOK bool
		}{
			{name: "tmp", path: "/tmp", home: home, want: "/tmp", wantOK: true},
			{name: "root", path: "/", home: home, want: "/", wantOK: true},
			{name: "trailing_slash_preserved", path: "/tmp/", home: home, want: "/tmp/", wantOK: true},
			// Leading slash on drive-like paths MUST NOT be stripped on POSIX.
			{name: "literal_drive_like_path", path: "/C:/Users/Alice/repo", home: home, want: "/C:/Users/Alice/repo", wantOK: true},
			{name: "literal_drive_root_like", path: "/C:", home: home, want: "/C:", wantOK: true},
			// Backslash is a valid literal filename character on POSIX.
			{name: "literal_backslash_in_path", path: `/tmp/foo\bar`, home: home, want: `/tmp/foo\bar`, wantOK: true},
			// Tilde expansion works for ~ and ~/... only.
			{name: "tilde_home", path: "~", home: home, want: "/home/alice", wantOK: true},
			{name: "tilde_slash_only", path: "~/", home: home, want: "/home/alice", wantOK: true},
			{name: "tilde_sub", path: "~/Projects/api", home: home, want: "/home/alice/Projects/api", wantOK: true},
			// ~\ MUST NOT be treated as tilde expansion on POSIX.
			{name: "tilde_backslash_not_expanded", path: `~\Projects\api`, home: home, want: "", wantOK: false},
			{name: "tilde_otheruser_rejected", path: "~otheruser/proj", home: home, want: "", wantOK: false},
			{name: "tilde_empty_home_rejected", path: "~", home: "", want: "", wantOK: false},
			{name: "tilde_relative_home_rejected", path: "~/proj", home: "relative/home", want: "", wantOK: false},
			// Native Windows drive paths and relative paths are not absolute on POSIX.
			{name: "windows_drive_not_abs", path: `C:\Users\Alice\repo`, home: home, want: "", wantOK: false},
			{name: "relative_rejected", path: "relative/path", home: home, want: "", wantOK: false},
			{name: "empty_rejected", path: "", home: home, want: "", wantOK: false},
			{name: "nul_byte_rejected", path: "/tmp/foo\x00bar", home: home, want: "", wantOK: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := normalizeDirInput(tc.path, tc.home, false)
				if ok != tc.wantOK || got != tc.want {
					t.Fatalf("normalizeDirInput(%q, %q, false) = (%q, %v), want (%q, %v)",
						tc.path, tc.home, got, ok, tc.want, tc.wantOK)
				}
			})
		}
	})
}
