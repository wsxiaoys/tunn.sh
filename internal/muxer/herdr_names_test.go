package muxer

import (
	"strings"
	"testing"
)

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

// TestHerdrUnitTitlePaneLabelWins: the pane's own label names the unit before
// any terminal title is considered, trimmed.
func TestHerdrUnitTitlePaneLabelWins(t *testing.T) {
	t.Parallel()
	got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "agents"}, number: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Label: "  api  ", TerminalTitleStripped: "whatever", Cwd: "/x"})
	if len(got) != 1 || got[0] != "api" {
		t.Errorf("titles = %q, want [api]", got)
	}
}

// TestHerdrUnitTitleCleansTerminalTitle: a terminal title names a unit once the
// shell prefix and the agent's glyph and spinner are stripped.
func TestHerdrUnitTitleCleansTerminalTitle(t *testing.T) {
	t.Parallel()
	got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "1"}, number: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: "π Fix the build", Cwd: "/Users/x/tunn.sh"})
	if len(got) != 1 || got[0] != "Fix the build" {
		t.Errorf("titles = %q, want [Fix the build]", got)
	}
}

// TestHerdrUnitTitleStripsCodexThreadFolder: Codex titles its terminal
// "<thread> | <folder>"; the folder is dropped and the thread kept, so the row
// does not repeat where the pane is.
func TestHerdrUnitTitleStripsCodexThreadFolder(t *testing.T) {
	t.Parallel()
	got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "1"}, number: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "codex", TerminalTitleStripped: "Respond to greeting | tunn.sh", Cwd: "/Users/x/tunn.sh"})
	if len(got) != 1 || got[0] != "Respond to greeting" {
		t.Errorf("titles = %q, want [Respond to greeting]", got)
	}
}

// TestHerdrUnitTitleRejectsFolderAndHome: a title that only restates where the
// pane is — its folder, a path to it, or home — is not a name, so the unnamed
// tab's place names the unit instead.
func TestHerdrUnitTitleRejectsFolderAndHome(t *testing.T) {
	t.Parallel()
	for _, title := range []string{"/Users/x/tunn.sh", "~/tunn.sh", "tunn.sh", "~"} {
		got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t2", Title: "2"}, number: 2},
			rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t2", TerminalTitleStripped: title, Cwd: "/Users/x/tunn.sh"})
		if len(got) != 1 || got[0] != "2" {
			t.Errorf("title %q -> %q, want [2]", title, got)
		}
	}
}

// TestHerdrUnitTitleRejectsGenericAgentTitle: a title made only of the agent's
// own words — its name, the name herdr displays, and the folder — names
// nothing, so the unnamed tab's place is used.
func TestHerdrUnitTitleRejectsGenericAgentTitle(t *testing.T) {
	t.Parallel()
	for _, title := range []string{"π", "π - tunn.sh", "pi", "π tunn.sh"} {
		got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "1"}, number: 1},
			rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: title, Cwd: "/Users/x/tunn.sh"})
		if len(got) != 1 || got[0] != "1" {
			t.Errorf("generic title %q -> %q, want [1]", title, got)
		}
	}
	// A title that also says something is kept.
	got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "1"}, number: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "pi", DisplayAgent: "π", TerminalTitleStripped: "π Fix tunn.sh login", Cwd: "/Users/x/tunn.sh"})
	if len(got) != 1 || got[0] != "Fix tunn.sh login" {
		t.Errorf("titles = %q, want [Fix tunn.sh login]", got)
	}
}

// TestHerdrUnitTitleTabPlaceAndName: an unnamed herdr tab (its label is its
// place) shows its bare place number; a renamed tab shows its name.
func TestHerdrUnitTitleTabPlaceAndName(t *testing.T) {
	t.Parallel()
	unnamed := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t2", Title: "2"}, number: 2},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t2"})
	if len(unnamed) != 1 || unnamed[0] != "2" {
		t.Errorf("unnamed tab titles = %q, want [2]", unnamed)
	}
	renamed := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t2", Title: "deploy"}, number: 2},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t2"})
	if len(renamed) != 1 || renamed[0] != "deploy" {
		t.Errorf("renamed tab titles = %q, want [deploy]", renamed)
	}
}

// TestHerdrUnitTitleMultiPaneSuffix: a tab holding more than one pane suffixes
// the pane's 1-based index to whichever label won.
func TestHerdrUnitTitleMultiPaneSuffix(t *testing.T) {
	t.Parallel()
	got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "deploy"}, number: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Label: "api"},
		rawPaneStatus{PaneID: "w1:p2", TabID: "w1:t1"})
	want := []string{"api · 1", "deploy · 2"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("titles = %q, want %q", got, want)
	}
}

// TestHerdrUnitTitlePreservesLongAndWideTitles: the node no longer truncates
// titles at 24 columns — clients truncate to their own available width.
func TestHerdrUnitTitlePreservesLongAndWideTitles(t *testing.T) {
	t.Parallel()
	wide := strings.Repeat("字", 15) // 30 display columns
	got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "1"}, number: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", TerminalTitleStripped: wide, Cwd: "/x"})
	if len(got) != 1 || got[0] != wide {
		t.Errorf("wide title = %q, want untruncated %q", got, wide)
	}

	long := "Fix the login redirect bug in settings page"
	got = unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "1"}, number: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", TerminalTitleStripped: long, Cwd: "/x"})
	if len(got) != 1 || got[0] != long {
		t.Errorf("long title = %q, want untruncated %q", got, long)
	}
}

// TestHerdrUnitTitleNormalizesWhitespace: multi-line titles take the first
// non-blank line with whitespace runs collapsed to a single space.
func TestHerdrUnitTitleNormalizesWhitespace(t *testing.T) {
	t.Parallel()
	got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "1"}, number: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", TerminalTitleStripped: "\n  Fix\t\tthe   build  \nsecond line", Cwd: "/x"})
	if len(got) != 1 || got[0] != "Fix the build" {
		t.Errorf("titles = %q, want [Fix the build]", got)
	}
}

// TestHerdrUnitTitleNeverEmpty: whatever herdr reports, a unit always carries a
// title, so a client never falls back to the opaque id.
func TestHerdrUnitTitleNeverEmpty(t *testing.T) {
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
}
