package muxer

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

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

const herdrSelectPanes = `{"result":{"panes":[` +
	`{"pane_id":"w1F:pA","termal_id":"term_a","tab_id":"w1F:t1","workspace_id":"w1F","focused":true,"agent":"pi"},` +
	`{"pane_id":"w1F:pB","termal_id":"term_b","tab_id":"w1F:t1","workspace_id":"w1F","focused":false}` +
	`]}}`

const herdrSelectPanesMoved = `{"result":{"panes":[` +
	`{"pane_id":"w1F:pA","termal_id":"term_a","tab_id":"w1F:t1","workspace_id":"w1F","focused":false},` +
	`{"pane_id":"w1F:pB","termal_id":"term_b","tab_id":"w1F:t2","workspace_id":"w1F","focused":true}` +
	`]}}`

// TestHerdrPickDropsWhenHerdrMovesTabs: the remembered pick only counts while it
// names a pane of the tab herdr itself has focused; once herdr's own focus lands
// on another tab, herdr leads again.
func TestHerdrPickDropsWhenHerdrMovesTabs(t *testing.T) {
	t.Parallel()
	panes := herdrPanesParse([]byte(herdrSelectPanes))
	if got := herdrPickInFocus(panes, "w1F:pB"); got != "w1F:pB" {
		t.Error(fmt.Sprintf("pick in the focused tab: got %q, want w1F:pB", got))
	}
	moved := herdrPanesParse([]byte(herdrSelectPanesMoved))
	if got := herdrPickInFocus(moved, "w1F:pA"); got != "" {
		t.Error(fmt.Sprintf("stale pick from another tab: got %q, want empty", got))
	}
	if got := herdrPickInFocus(panes, "w1F:pZ"); got != "" {
		t.Error(fmt.Sprintf("a pane nobody listed: got %q, want empty", got))
	}
}

// TestHerdrSelectTabListsPanesOnce verifies SelectTab resolves both tab and pane
// from a single `herdr pane list` invocation rather than spawning it twice.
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
	if err != nil {
		t.Fatalf("SelectTab: %v", err)
	}
	if picked != "w1F:pB" {
		t.Errorf("picked = %q, want w1F:pB", picked)
	}
	if paneListCalls != 1 {
		t.Errorf("herdr pane list calls = %d, want 1", paneListCalls)
	}
}

// TestHerdrFocusDirection pins the step each pair of rectangles asks for.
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
			t.Error(fmt.Sprintf("%s: got %q, want %q", c.name, got, c.want))
		}
	}
}
