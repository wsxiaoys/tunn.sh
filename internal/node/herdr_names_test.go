package node

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode"
)

// unitTitles builds the units from one tab holding the given panes and returns
// their titles.
func unitTitles(tab Tab, panes ...rawPaneStatus) []string {
	if tab.Workspace == "" {
		tab.Workspace = "w1"
	}
	units := herdrUnitsBuild([]Tab{tab}, panes, "")
	titles := make([]string, len(units))
	for i := range units {
		titles[i] = units[i].Title
	}
	return titles
}

// TestHerdrUnitTitlePaneLabelWins: the pane's own label names the unit before
// any terminal title is considered, trimmed.
func TestHerdrUnitTitlePaneLabelWins(t *testing.T) {
	got := unitTitles(Tab{ID: "w1:t1", Title: "agents", tabNumber: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Label: "  api  ", TerminalTitleStripped: "whatever", Cwd: "/x"})
	if len(got) != 1 || got[0] != "api" {
		t.Errorf("titles = %q, want [api]", got)
	}
}

// TestHerdrUnitTitleCleansTerminalTitle: a terminal title names a unit once the
// shell prefix and the agent's glyph and spinner are stripped.
func TestHerdrUnitTitleCleansTerminalTitle(t *testing.T) {
	got := unitTitles(Tab{ID: "w1:t1", Title: "1", tabNumber: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: "π Fix the build", Cwd: "/Users/x/tunn.sh"})
	if len(got) != 1 || got[0] != "Fix the build" {
		t.Errorf("titles = %q, want [Fix the build]", got)
	}
}

// TestHerdrUnitTitleStripsCodexThreadFolder: Codex titles its terminal
// "<thread> | <folder>"; the folder is dropped and the thread kept, so the row
// does not repeat where the pane is.
func TestHerdrUnitTitleStripsCodexThreadFolder(t *testing.T) {
	got := unitTitles(Tab{ID: "w1:t1", Title: "1", tabNumber: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "codex", TerminalTitleStripped: "Respond to greeting | tunn.sh", Cwd: "/Users/x/tunn.sh"})
	if len(got) != 1 || got[0] != "Respond to greeting" {
		t.Errorf("titles = %q, want [Respond to greeting]", got)
	}
}

// TestHerdrUnitTitleRejectsFolderAndHome: a title that only restates where the
// pane is — its folder, a path to it, or home — is not a name, so the unnamed
// tab's place names the unit instead.
func TestHerdrUnitTitleRejectsFolderAndHome(t *testing.T) {
	for _, title := range []string{"/Users/x/tunn.sh", "~/tunn.sh", "tunn.sh", "~"} {
		got := unitTitles(Tab{ID: "w1:t2", Title: "2", tabNumber: 2},
			rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t2", TerminalTitleStripped: title, Cwd: "/Users/x/tunn.sh"})
		if len(got) != 1 || got[0] != "Tab 2" {
			t.Errorf("title %q -> %q, want [Tab 2]", title, got)
		}
	}
}

// TestHerdrUnitTitleRejectsGenericAgentTitle: a title made only of the agent's
// own words — its name, the name herdr displays, and the folder — names
// nothing, so the unnamed tab's place is used.
func TestHerdrUnitTitleRejectsGenericAgentTitle(t *testing.T) {
	for _, title := range []string{"π", "π - tunn.sh", "pi", "π tunn.sh"} {
		got := unitTitles(Tab{ID: "w1:t1", Title: "1", tabNumber: 1},
			rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: title, Cwd: "/Users/x/tunn.sh"})
		if len(got) != 1 || got[0] != "Tab 1" {
			t.Errorf("generic title %q -> %q, want [Tab 1]", title, got)
		}
	}
	// A title that also says something is kept.
	got := unitTitles(Tab{ID: "w1:t1", Title: "1", tabNumber: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: "π Fix tunn.sh login", Cwd: "/Users/x/tunn.sh"})
	if len(got) != 1 || got[0] != "Fix tunn.sh login" {
		t.Errorf("titles = %q, want [Fix tunn.sh login]", got)
	}
}

// TestHerdrUnitTitleTabPlaceAndName: an unnamed herdr tab (its label is its
// place) shows "Tab <place>"; a renamed tab shows its name.
func TestHerdrUnitTitleTabPlaceAndName(t *testing.T) {
	unnamed := unitTitles(Tab{ID: "w1:t2", Title: "2", tabNumber: 2},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t2"})
	if len(unnamed) != 1 || unnamed[0] != "Tab 2" {
		t.Errorf("unnamed tab titles = %q, want [Tab 2]", unnamed)
	}
	renamed := unitTitles(Tab{ID: "w1:t2", Title: "deploy", tabNumber: 2},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t2"})
	if len(renamed) != 1 || renamed[0] != "deploy" {
		t.Errorf("renamed tab titles = %q, want [deploy]", renamed)
	}
}

// TestHerdrUnitTitleMultiPaneSuffix: a tab holding more than one pane suffixes
// the pane's 1-based index to whichever label won.
func TestHerdrUnitTitleMultiPaneSuffix(t *testing.T) {
	got := unitTitles(Tab{ID: "w1:t1", Title: "deploy", tabNumber: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Label: "api"},
		rawPaneStatus{PaneID: "w1:p2", TabID: "w1:t1"})
	want := []string{"api · 1", "deploy · 2"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("titles = %q, want %q", got, want)
	}
}

// TestHerdrUnitTitleCapsWideTitle: a 30-column title (fifteen wide characters)
// is cut to 24 columns plus the ellipsis, with each wide character counted as
// two columns.
func TestHerdrUnitTitleCapsWideTitle(t *testing.T) {
	wide := strings.Repeat("字", 15) // 15 * 2 = 30 columns
	got := unitTitles(Tab{ID: "w1:t1", Title: "1", tabNumber: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", TerminalTitleStripped: wide, Cwd: "/x"})
	if len(got) != 1 {
		t.Fatalf("titles = %q", got)
	}
	title := got[0]
	if title == wide || !strings.HasSuffix(title, "…") {
		t.Fatalf("title = %q, want a capped title ending in …", title)
	}
	body := strings.TrimSuffix(title, "…")
	if w := testDisplayWidth(body); w > shortTabLabelColumns {
		t.Errorf("kept %d columns, want <= %d (%q)", w, shortTabLabelColumns, body)
	}
	if body != strings.Repeat("字", 12) {
		t.Errorf("kept %q, want 12 wide characters (24 columns)", body)
	}
}

// TestHerdrUnitTitleCutsAtSpace: an over-long title is cut at its last space
// when that space sits past halfway, so a phone row does not break mid-word.
func TestHerdrUnitTitleCutsAtSpace(t *testing.T) {
	got := unitTitles(Tab{ID: "w1:t1", Title: "1", tabNumber: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", TerminalTitleStripped: "Fix the login redirect bug in settings page", Cwd: "/x"})
	if len(got) != 1 || got[0] != "Fix the login redirect…" {
		t.Errorf("titles = %q, want [Fix the login redirect…]", got)
	}
}

// TestHerdrUnitTitleNeverEmpty: whatever herdr reports, a unit always carries a
// title, so a client never falls back to the opaque id.
func TestHerdrUnitTitleNeverEmpty(t *testing.T) {
	panes := []rawPaneStatus{
		{PaneID: "w1:p1", TabID: "w1:t1"},
		{PaneID: "w1:p2", TabID: "w1:t1", TerminalTitleStripped: "~", Cwd: "/Users/x"},
		{PaneID: "w1:p3", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: "π", Cwd: "/Users/x/tunn.sh"},
	}
	units := herdrUnitsBuild([]Tab{{ID: "w1:t1", Workspace: "w1", tabNumber: 1}}, panes, "")
	if len(units) != 3 {
		t.Fatalf("units = %+v", units)
	}
	for _, u := range units {
		if strings.TrimSpace(u.Title) == "" {
			t.Errorf("unit %s has an empty title", u.ID)
		}
	}
}

// TestHerdrUnitIDRoundTrip: the client-visible id is the pane id, and every
// lookup the ctrl ops use resolves it — the tab, the pane, and the terminal id
// `herdr terminal attach` takes.
func TestHerdrUnitIDRoundTrip(t *testing.T) {
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "herdr" && len(args) >= 2 && args[0] == "pane" && args[1] == "list" {
			return []byte(`{"result":{"panes":[` +
				`{"pane_id":"w1F:p4N","terminal_id":"term_661ad92ebd2a51","tab_id":"w1F:t7","focused":true}]}}`), nil
		}
		return nil, errors.New("unexpected " + name)
	})
	ctx := context.Background()
	if got := herdrUnitID(rawPaneStatus{PaneID: "w1F:p4N", TerminalID: "term_661ad92ebd2a51"}); got != "w1F:p4N" {
		t.Errorf("herdrUnitID = %q, want the pane id w1F:p4N", got)
	}
	if got := herdrUnitTab(ctx, "w1F:p4N"); got != "w1F:t7" {
		t.Errorf("herdrUnitTab = %q, want w1F:t7", got)
	}
	if got := herdrUnitPaneID(ctx, "w1F:p4N"); got != "w1F:p4N" {
		t.Errorf("herdrUnitPaneID = %q, want w1F:p4N", got)
	}
	if got := herdrFocusedUnit(ctx); got != "w1F:p4N" {
		t.Errorf("herdrFocusedUnit = %q, want the pane id w1F:p4N", got)
	}
	// The attach target is the terminal id, not the client-visible pane id.
	if got := herdrAttachTarget(ctx, "w1F:p4N"); got != "term_661ad92ebd2a51" {
		t.Errorf("herdrAttachTarget = %q, want term_661ad92ebd2a51", got)
	}
}

// testDisplayWidth is an independent column count for the test fixtures: a Han
// character is two columns, everything else one.
func testDisplayWidth(s string) int {
	w := 0
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			w += 2
		} else {
			w++
		}
	}
	return w
}
