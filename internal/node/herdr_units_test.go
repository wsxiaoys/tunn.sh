package node

import "testing"

// TestHerdrUnitsBuild pins the flat unit model: one unit per pane, ordered by
// (workspace, tab, pane), an id of the pane's pane id (falling back to its
// terminal id), and the label chain.
func TestHerdrUnitsBuild(t *testing.T) {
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
	// The client-visible id is the pane id; the terminal id stays the node's
	// attach target.
	wantIDs := []string{"w1:p1", "w1:p2", "w2:p1", "w2:p2"}
	if len(units) != len(wantIDs) {
		t.Fatalf("units = %+v, want %d", units, len(wantIDs))
	}
	for i, id := range wantIDs {
		if units[i].ID != id {
			t.Errorf("unit %d id = %q, want %q", i, units[i].ID, id)
		}
	}
	// The tab's custom label names each unit, and the split tab suffixes the
	// pane's 1-based index.
	wantTitles := []string{"agents · 1", "agents · 2", "logs", "docs"}
	for i, want := range wantTitles {
		if units[i].Title != want {
			t.Errorf("unit %d title = %q, want %q", i, units[i].Title, want)
		}
	}
	// No selection: the focused pane's unit is the active one.
	if !units[2].Active {
		t.Errorf("focused unit active = false, want true")
	}
	// A selection wins over the focused pane and marks exactly that unit.
	for _, u := range herdrUnitsBuild(tabs, panes, "w1:p2") {
		if got := u.ID == "w1:p2"; got != u.Active {
			t.Errorf("unit %s active = %v with selection w1:p2", u.ID, u.Active)
		}
	}
	// A pane herdr reports without a pane id falls back to its terminal id.
	oneTab := []herdrParsedTab{{tab: Tab{ID: "w1:t1", Title: "agents", Workspace: "w1"}}}
	fallback := herdrUnitsBuild(oneTab, []rawPaneStatus{{TerminalID: "term_z", TabID: "w1:t1"}}, "")
	if len(fallback) != 1 || fallback[0].ID != "term_z" {
		t.Errorf("fallback units = %+v, want one unit with id term_z", fallback)
	}
	// A tab whose panes the listing omits still yields one unit.
	tabOnly := herdrUnitsBuild(tabs, nil, "")
	if len(tabOnly) != 3 || tabOnly[0].ID != "w1:t1" {
		t.Errorf("tab-only units = %+v, want one unit per tab", tabOnly)
	}
	// A unit nothing names still has a title: its bare place number.
	bare := herdrUnitsBuild([]herdrParsedTab{{tab: Tab{ID: "w9:t9", Workspace: "w9"}}}, []rawPaneStatus{{PaneID: "w9:p1", TabID: "w9:t9"}}, "")
	if len(bare) != 1 || bare[0].Title != "1" {
		t.Errorf("bare unit = %+v, want title 1", bare)
	}
}
