package muxer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// TestHerdrSocketEnv pins the one thing a herdr session's environment still
// carries from us: the daemon's own socket, re-exported for the TUI child
// (buildEnv drops every HERDR_* as a nesting marker).
func TestHerdrSocketEnv(t *testing.T) {
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/h.sock")
	if got, want := (herdrMuxer{}).ChildEnv(), []string{"HERDR_SOCKET_PATH=/tmp/h.sock"}; !slices.Equal(got, want) {
		t.Errorf("env = %q, want %q", got, want)
	}
	t.Setenv("HERDR_SOCKET_PATH", "")
	if got := (herdrMuxer{}).ChildEnv(); len(got) != 0 {
		t.Errorf("env = %q, want none with no socket to re-export", got)
	}
}

// TestHerdrUnitsBuild pins the flat unit model: one unit per pane, ordered by
// (workspace, tab, pane), an id of the pane's pane id (falling back to its
// terminal id), and the label chain.
func TestHerdrUnitsBuild(t *testing.T) {
	t.Parallel()
	tabs := []herdrParsedTab{
		{tab: Tab{ID: "w1:t1", Title: "agents", Workspace: "w1", Active: true}},
		{tab: Tab{ID: "w2:t1", Title: "logs", Workspace: "w2"}},
		{tab: Tab{ID: "w2:t2", Title: "docs", Workspace: "w2"}},
	}
	panes := []rawPaneStatus{
		{PaneID: "w2:p1", TerminalID: "term_d", TabID: "w2:t1", Focused: true},
		{PaneID: "w1:p1", TerminalID: "term_a", TabID: "w1:t1"},
		{PaneID: "w1:p2", TerminalID: "term_b", TabID: "w1:t1"},
		{PaneID: "w2:p2", TerminalID: "term_c", TabID: "w2:t2"},
	}
	units := herdrUnitsBuild(tabs, panes, "")
	wantIDs := []string{"w1:p1", "w1:p2", "w2:p1", "w2:p2"}
	wantTitles := []string{"agents · 1", "agents · 2", "logs", "docs"}
	if len(units) != len(wantIDs) {
		t.Fatalf("units = %+v, want %d", units, len(wantIDs))
	}
	for i := range wantIDs {
		if units[i].ID != wantIDs[i] || units[i].Title != wantTitles[i] {
			t.Errorf("unit %d = (%q, %q), want (%q, %q)", i, units[i].ID, units[i].Title, wantIDs[i], wantTitles[i])
		}
	}
	if !units[2].Active {
		t.Errorf("focused unit active = false, want true")
	}
	for _, u := range herdrUnitsBuild(tabs, panes, "w1:p2") {
		if got := u.ID == "w1:p2"; got != u.Active {
			t.Errorf("unit %s active = %v with selection w1:p2", u.ID, u.Active)
		}
	}
	oneTab := []herdrParsedTab{{tab: Tab{ID: "w1:t1", Title: "agents", Workspace: "w1"}}}
	if fallback := herdrUnitsBuild(oneTab, []rawPaneStatus{{TerminalID: "term_z", TabID: "w1:t1"}}, ""); len(fallback) != 1 || fallback[0].ID != "term_z" {
		t.Errorf("fallback units = %+v, want one unit with id term_z", fallback)
	}
	if tabOnly := herdrUnitsBuild(tabs, nil, ""); len(tabOnly) != 3 || tabOnly[0].ID != "w1:t1" {
		t.Errorf("tab-only units = %+v, want one unit per tab", tabOnly)
	}
	if bare := herdrUnitsBuild([]herdrParsedTab{{tab: Tab{ID: "w9:t9", Workspace: "w9"}}}, []rawPaneStatus{{PaneID: "w9:p1", TabID: "w9:t9"}}, ""); len(bare) != 1 || bare[0].Title != "1" {
		t.Errorf("bare unit = %+v, want title 1", bare)
	}
}

const herdrSelectPanes = `{"result":{"panes":[` +
	`{"pane_id":"w1F:pA","termal_id":"term_a","tab_id":"w1F:t1","workspace_id":"w1F","focused":true,"agent":"pi"},` +
	`{"pane_id":"w1F:pB","termal_id":"term_b","tab_id":"w1F:t1","workspace_id":"w1F","focused":false}` +
	`]}}`

const herdrSelectPanesMoved = `{"result":{"panes":[` +
	`{"pane_id":"w1F:pA","termal_id":"term_a","tab_id":"w1F:t1","workspace_id":"w1F","focused":false},` +
	`{"pane_id":"w1F:pB","termal_id":"term_b","tab_id":"w1F:t2","workspace_id":"w1F","focused":true}` +
	`]}}`

func TestHerdrPickDropsWhenHerdrMovesTabs(t *testing.T) {
	t.Parallel()
	panes := herdrPanesParse([]byte(herdrSelectPanes))
	if got := herdrPickInFocus(panes, "w1F:pB"); got != "w1F:pB" {
		t.Errorf("pick in the focused tab: got %q, want w1F:pB", got)
	}
	moved := herdrPanesParse([]byte(herdrSelectPanesMoved))
	if got := herdrPickInFocus(moved, "w1F:pA"); got != "" {
		t.Errorf("stale pick from another tab: got %q, want empty", got)
	}
	if got := herdrPickInFocus(panes, "w1F:pZ"); got != "" {
		t.Errorf("a pane nobody listed: got %q, want empty", got)
	}
}

func TestHerdrSelectTabListsPanesOnce(t *testing.T) {
	var paneListCalls int
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "herdr" {
			return nil, errors.New("unexpected " + name)
		}
		if len(args) >= 2 && args[0] == "pane" && args[1] == "list" {
			paneListCalls++
			return []byte(herdrSelectPanes), nil
		}
		return []byte(`{"result":{}}`), nil
	})
	picked, err := (herdrMuxer{}).SelectTab(context.Background(), Query{}, "w1F:pB")
	if err != nil || picked != "w1F:pB" || paneListCalls != 1 {
		t.Fatalf("SelectTab = (%q, %v) paneListCalls=%d, want (w1F:pB, nil, 1)", picked, err, paneListCalls)
	}
}

func TestHerdrFocusDirection(t *testing.T) {
	t.Parallel()
	left := herdrRect{X: 0, Y: 0, W: 32, H: 50}
	right := herdrRect{X: 32, Y: 0, W: 31, H: 50}
	below := herdrRect{X: 0, Y: 50, W: 63, H: 20}
	for _, c := range []struct {
		name     string
		from, to herdrRect
		want     string
	}{
		{"to the right", left, right, "right"},
		{"to the left", right, left, "left"},
		{"below", left, below, "down"},
		{"above", below, left, "up"},
		{"the same pane", left, left, ""},
	} {
		if got := herdrFocusDirection(c.from, c.to); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// unitTitles builds the units from one tab holding the given panes and returns
// their titles.
func unitTitles(tab herdrParsedTab, panes ...rawPaneStatus) []string {
	if tab.tab.Workspace == "" {
		tab.tab.Workspace = "w1"
	}
	units := herdrUnitsBuild([]herdrParsedTab{tab}, panes, "")
	titles := make([]string, len(units))
	for i := range units {
		titles[i] = units[i].Title
	}
	return titles
}

func TestHerdrUnitTitles(t *testing.T) {
	t.Parallel()
	wide := strings.Repeat("字", 15) // 30 display columns
	long := "Fix the login redirect bug in settings page"

	tab1 := herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "1"}, number: 1}
	tab2 := herdrParsedTab{tab: Tab{ID: "w1:t2", Title: "2"}, number: 2}

	cases := []struct {
		name  string
		tab   herdrParsedTab
		panes []rawPaneStatus
		want  []string
	}{
		{
			name:  "pane label wins over terminal title",
			tab:   herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "agents"}, number: 1},
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t1", Label: "  api  ", TerminalTitleStripped: "whatever", Cwd: "/x"}},
			want:  []string{"api"},
		},
		{
			name:  "cleans terminal title",
			tab:   tab1,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: "π Fix the build", Cwd: "/Users/x/tunn.sh"}},
			want:  []string{"Fix the build"},
		},
		{
			name:  "strips codex thread folder",
			tab:   tab1,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t1", Agent: "codex", TerminalTitleStripped: "Respond to greeting | tunn.sh", Cwd: "/Users/x/tunn.sh"}},
			want:  []string{"Respond to greeting"},
		},
		{
			name:  "rejects folder and home titles",
			tab:   tab2,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t2", TerminalTitleStripped: "/Users/x/tunn.sh", Cwd: "/Users/x/tunn.sh"}},
			want:  []string{"2"},
		},
		{
			name:  "rejects tilde path title",
			tab:   tab2,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t2", TerminalTitleStripped: "~/tunn.sh", Cwd: "/Users/x/tunn.sh"}},
			want:  []string{"2"},
		},
		{
			name:  "rejects folder basename title",
			tab:   tab2,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t2", TerminalTitleStripped: "tunn.sh", Cwd: "/Users/x/tunn.sh"}},
			want:  []string{"2"},
		},
		{
			name:  "rejects bare tilde title",
			tab:   tab2,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t2", TerminalTitleStripped: "~", Cwd: "/Users/x/tunn.sh"}},
			want:  []string{"2"},
		},
		{
			name:  "keeps meaningful agent title",
			tab:   tab1,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: "π Fix tunn.sh login", Cwd: "/Users/x/tunn.sh"}},
			want:  []string{"Fix tunn.sh login"},
		},
		{
			name:  "unnamed tab uses place number",
			tab:   tab2,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t2"}},
			want:  []string{"2"},
		},
		{
			name:  "renamed tab uses name",
			tab:   herdrParsedTab{tab: Tab{ID: "w1:t2", Title: "deploy"}, number: 2},
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t2"}},
			want:  []string{"deploy"},
		},
		{
			name: "multi-pane suffix",
			tab:  herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "deploy"}, number: 1},
			panes: []rawPaneStatus{
				{PaneID: "w1:p1", TabID: "w1:t1", Label: "api"},
				{PaneID: "w1:p2", TabID: "w1:t1"},
			},
			want: []string{"api · 1", "deploy · 2"},
		},
		{
			name:  "preserves wide CJK title",
			tab:   tab1,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t1", TerminalTitleStripped: wide, Cwd: "/x"}},
			want:  []string{wide},
		},
		{
			name:  "preserves long title",
			tab:   tab1,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t1", TerminalTitleStripped: long, Cwd: "/x"}},
			want:  []string{long},
		},
		{
			name:  "normalizes multiline whitespace",
			tab:   tab1,
			panes: []rawPaneStatus{{PaneID: "w1:p1", TabID: "w1:t1", TerminalTitleStripped: "\n  Fix\t\tthe   build  \nsecond line", Cwd: "/x"}},
			want:  []string{"Fix the build"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := unitTitles(tc.tab, tc.panes...); !slices.Equal(got, tc.want) {
				t.Errorf("titles = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("rejects generic agent titles", func(t *testing.T) {
		t.Parallel()
		for _, title := range []string{"π", "π - tunn.sh", "pi", "π tunn.sh"} {
			got := unitTitles(tab1, rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: title, Cwd: "/Users/x/tunn.sh"})
			if !slices.Equal(got, []string{"1"}) {
				t.Errorf("generic title %q -> %q, want [1]", title, got)
			}
		}
	})

	t.Run("never empty", func(t *testing.T) {
		t.Parallel()
		panes := []rawPaneStatus{
			{PaneID: "w1:p1", TabID: "w1:t1"},
			{PaneID: "w1:p2", TabID: "w1:t1", TerminalTitleStripped: "~", Cwd: "/Users/x"},
			{PaneID: "w1:p3", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: "π", Cwd: "/Users/x/tunn.sh"},
		}
		units := herdrUnitsBuild([]herdrParsedTab{{tab: Tab{ID: "w1:t1", Workspace: "w1"}, number: 1}}, panes, "")
		if len(units) != 3 {
			t.Fatalf("units = %+v", units)
		}
		for _, u := range units {
			if strings.TrimSpace(u.Title) == "" {
				t.Errorf("unit %s has an empty title", u.ID)
			}
		}
	})
}
