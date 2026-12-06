package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// herdrPickPanes is what the stand-in `herdr pane list` reports: two panes of
// one tab, herdr focused on the left one.
const herdrPickPanes = `{"result":{"panes":[{"pane_id":"w1F:p6M","terminal_id":"term_m","tab_id":"w1F:t4K","workspace_id":"w1F","focused":true,"agent":"pi"},{"pane_id":"w1F:p6N","terminal_id":"term_n","tab_id":"w1F:t4K","workspace_id":"w1F","focused":false,"agent":"pi"}]}}`

// herdrLayoutM6 is `herdr pane layout` while the left pane leads: the walk from
// it to the right pane is one step.
const herdrLayoutM6 = `{"result":{"layout":{"focused_pane_id":"w1F:p6M","panes":[{"focused":true,"pane_id":"w1F:p6M","rect":{"height":50,"width":32,"x":0,"y":0}},{"focused":false,"pane_id":"w1F:p6N","rect":{"height":50,"width":31,"x":32,"y":0}}],"tab_id":"w1F:t4K","workspace_id":"w1F","zoomed":false}}}`

// herdrLayoutN6 is the same layout after the walk: the right pane leads.
const herdrLayoutN6 = `{"result":{"layout":{"focused_pane_id":"w1F:p6N","panes":[{"focused":false,"pane_id":"w1F:p6M","rect":{"height":50,"width":32,"x":0,"y":0}},{"focused":true,"pane_id":"w1F:p6N","rect":{"height":50,"width":31,"x":32,"y":0}}],"tab_id":"w1F:t4K","workspace_id":"w1F","zoomed":false}}}`

// herdrFocusN6 is `herdr pane focus` answering with the whole layout, so the
// walk needs no second read.
const herdrFocusN6 = `{"result":{"focus":{"changed":true,"focused_pane_id":"w1F:p6N","layout":{"focused_pane_id":"w1F:p6N","panes":[{"focused":false,"pane_id":"w1F:p6M","rect":{"height":50,"width":32,"x":0,"y":0}},{"focused":true,"pane_id":"w1F:p6N","rect":{"height":50,"width":31,"x":32,"y":0}}],"tab_id":"w1F:t4K","workspace_id":"w1F","zoomed":false}}}}`

// TestHerdrFocusDirection pins the step each pair of rectangles asks for.
func TestHerdrFocusDirection(t *testing.T) {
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

// herdrPickSession is the CLI stand-in a pick drives, plus the calls it saw.
func herdrPickSession(t *testing.T, layout string) (*session, *[]string) {
	t.Helper()
	calls := []string{}
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(append([]string{name}, args...), " "))
		if name != "herdr" {
			return nil, errors.New("unexpected " + name)
		}
		if len(args) >= 2 {
			switch args[0] + " " + args[1] {
			case "pane list":
				return []byte(herdrPickPanes), nil
			case "pane layout":
				return []byte(layout), nil
			case "pane focus":
				return []byte(herdrFocusN6), nil
			case "tab focus":
				return []byte(`{"result":{}}`), nil
			}
		}
		return nil, nil
	})
	return &session{srv: &innerServer{shell: "herdr"}}, &calls
}

// TestHerdrSelectWalksToThePickedPane: a pick inside the tab herdr already has
// focused still has to move that tab's own pane focus, which the CLI can only
// do one direction at a time.
func TestHerdrSelectWalksToThePickedPane(t *testing.T) {
	s, calls := herdrPickSession(t, herdrLayoutM6)
	if err := s.tabAction(tabRequest{Action: "select", ID: "w1F:p6N"}); err != nil {
		t.Fatal(fmt.Sprintf("select: %v", err))
	}
	focusTab := "herdr tab focus w1F:t4K"
	focusPane := "herdr pane focus --pane w1F:p6M --direction right"
	first, second := -1, -1
	for i, c := range *calls {
		switch c {
		case focusTab:
			first = i
		case focusPane:
			second = i
		}
	}
	if first < 0 || second < 0 {
		t.Error(fmt.Sprintf("calls = %q, want both %q and %q", *calls, focusTab, focusPane))
	} else if second < first {
		t.Error(fmt.Sprintf("calls = %q, want the pane focus after the tab focus", *calls))
	}
}

// TestHerdrSelectLeavesAFocusedPickAlone: nothing to walk when the picked pane
// is the one herdr already has focused.
func TestHerdrSelectLeavesAFocusedPickAlone(t *testing.T) {
	s, calls := herdrPickSession(t, herdrLayoutN6)
	if err := s.tabAction(tabRequest{Action: "select", ID: "w1F:p6N"}); err != nil {
		t.Fatal(fmt.Sprintf("select: %v", err))
	}
	for _, c := range *calls {
		if strings.HasPrefix(c, "pane focus") {
			t.Error(fmt.Sprintf("calls = %q, want no pane focus", *calls))
		}
	}
}
