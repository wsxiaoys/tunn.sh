package node

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// herdrSelectPanes is what the stand-in `herdr pane list` reports: two panes in
// one tab; herdr itself has pane A focused, and only A runs an agent.
const herdrSelectPanes = `{"result":{"panes":[` +
	`{"pane_id":"w1F:pA","termal_id":"term_a","tab_id":"w1F:t1","workspace_id":"w1F","focused":true,"agent":"pi"},` +
	`{"pane_id":"w1F:pB","termal_id":"term_b","tab_id":"w1F:t1","workspace_id":"w1F","focused":false}` +
	`]}}`

// herdrSelectPanesMoved is the same listing after herdr's own focus lands on the
// other tab (the person driving the TUI with its own keys).
const herdrSelectPanesMoved = `{"result":{"panes":[` +
	`{"pane_id":"w1F:pA","termal_id":"term_a","tab_id":"w1F:t1","workspace_id":"w1F","focused":false},` +
	`{"pane_id":"w1F:pB","termal_id":"term_b","tab_id":"w1F:t2","workspace_id":"w1F","focused":true}` +
	`]}}`

const herdrSelectTabs = `{"result":{"tabs":[{"tab_id":"w1F:t1","workspace_id":"w1F","label":"1","number":1,"focused":true}]}}`

// activeUnitOf is the unit the muxer query marks active — what a client's tab
// strip highlights, and what its Chat view follows.
func activeUnitOf(ctx context.Context, s *session) string {
	q := s.term().muxQuery(false)
	m := activeMuxer(ctx, q)
	if m == nil {
		return ""
	}
	tabs, _, _ := m.Tabs(ctx, q)
	for _, u := range tabs {
		if u.Active {
			return u.ID
		}
	}
	return ""
}

// TestHerdrStateFollowsTheClientPick: with herdr's TUI the node has no per-pane
// focus verb, so the active unit must follow what the CLIENT picked (the app's
// [N] tab strip), not herdr's own focus — otherwise the app's Chat view snaps to
// whichever pane of the tab happens to run an agent.
func TestHerdrStateFollowsTheClientPick(t *testing.T) {
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "herdr" {
			return nil, errors.New("unexpected " + name)
		}
		if len(args) >= 2 {
			switch args[0] + " " + args[1] {
			case "pane list":
				return []byte(herdrSelectPanes), nil
			case "tab list":
				return []byte(herdrSelectTabs), nil
			}
			if args[0] == "tab" || args[0] == "pane" {
				return []byte(`{"result":{}}`), nil
			}
		}
		return nil, nil
	})
	ctx := context.Background()
	s := &session{srv: &innerServer{shell: "herdr"}}

	if got := activeUnitOf(ctx, s); got != "w1F:pA" {
		t.Error(fmt.Sprintf("no pick yet: active unit = %q, want herdr's focused pane w1F:pA", got))
	}
	if err := s.tabAction(tabRequest{Action: "select", ID: "w1F:pB"}); err != nil {
		t.Fatal(fmt.Sprintf("select: %v", err))
	}
	if got := activeUnitOf(ctx, s); got != "w1F:pB" {
		t.Error(fmt.Sprintf("after the pick: active unit = %q, want w1F:pB", got))
	}
	if err := s.tabAction(tabRequest{Action: "close", ID: "w1F:pB"}); err != nil {
		t.Fatal(fmt.Sprintf("close: %v", err))
	}
	if got := activeUnitOf(ctx, s); got != "w1F:pA" {
		t.Error(fmt.Sprintf("after a close: active unit = %q, want herdr's focus again", got))
	}
}

// TestHerdrPickDropsWhenHerdrMovesTabs: the remembered pick only counts while it
// names a pane of the tab herdr itself has focused; once herdr's own focus lands
// on another tab, herdr leads again.
func TestHerdrPickDropsWhenHerdrMovesTabs(t *testing.T) {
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
	picked, err := (herdrMuxer{}).SelectTab(context.Background(), muxQuery{}, "w1F:pB")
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
