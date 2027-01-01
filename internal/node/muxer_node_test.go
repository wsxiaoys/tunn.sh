package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/muxer/muxertest"
)

// tildeCollapsed mirrors the node's tilde-collapse of the home prefix
// (internal/muxer's tildePath) for the contract's optional cwd field, which
// TestTildePath in the muxer package pins on its own.
func tildeCollapsed(dir string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return dir
	}
	home = filepath.Clean(home)
	if home == "/" {
		return dir
	}
	if dir == home {
		return "~"
	}
	if strings.HasPrefix(dir, home+"/") {
		return "~" + dir[len(home):]
	}
	return dir
}

func mapKeys(m map[string]json.RawMessage) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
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
		t.Fatalf("state keys = %v, want cwd, stats, muxer, tabs, harnesses", mapKeys(got))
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
		t.Fatalf("tabs = %s, want one tab of id/title/cwd/cwd_label/active", got["tabs"])
	}
	if string(tabs[0]["id"]) != `"0"` ||
		string(tabs[0]["title"]) != `"agents"` ||
		string(tabs[0]["cwd"]) != strconv.Quote(tildeCollapsed(work)) ||
		string(tabs[0]["cwd_label"]) != strconv.Quote(filepath.Base(work)) ||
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
	withLookPath(t, func(file string) (string, error) {
		return "/usr/local/bin/" + file, nil
	})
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
		t.Fatalf("state keys = %v, want stats only", mapKeys(got))
	}
	if _, ok := got["stats"]; !ok {
		t.Fatalf("state = %s, want stats", b)
	}
}

// TestTermStateStatusContract pins where a status does and does not appear:
// a muxer carries it per tab. The agent layer is muxer-only, so there is
// never a top-level status.
func TestTermStateStatusContract(t *testing.T) {
	work := t.TempDir()
	fixedNow := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	withTabStatusClock(t, func() time.Time { return fixedNow })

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

// TestSampleMuxerTabsSkipsHerdrPaneCurrent verifies that agentObserver's
// sampleMuxerTabs passes NeedCwd=false so herdr does not fork `herdr pane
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

func TestTermStateWorkspaceAndCwd(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	wantA, wantB := tildeCollapsed(dirA), tildeCollapsed(dirB)

	t.Run("hc exposes space-labeled tabs with workspace/cwd and hides unlabeled workers", func(t *testing.T) {
		srv := muxertest.StartFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", Name: "api", Cwd: dirA, State: "live", Labels: map[string]string{"herdr.space": "sp1"}},
			muxertest.HCTerminal{Address: "t2", Name: "web", Cwd: dirB, State: "live", Labels: map[string]string{"herdr.space": "sp1"}},
			muxertest.HCTerminal{Address: "t-bg", Name: "bg-worker", Cwd: dirB, State: "live"},
		)
		t.Cleanup(muxer.Close)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		st := termState(context.Background(), term{shell: "hc attach", unit: "t1"})
		if len(st.Tabs) != 2 {
			t.Fatalf("len(st.Tabs) = %d, want 2 (unlabeled worker hidden): %+v", len(st.Tabs), st.Tabs)
		}
		// Unnamed Herdr.app space inherits its label from its first live terminal's cwd (dirA);
		// CwdLabel is omitted on tab[0] when identical to WorkspaceLabel and kept on tab[1].
		wantWSLabel := filepath.Base(dirA)
		if st.Tabs[0].Workspace != "sp1" || st.Tabs[0].WorkspaceLabel != wantWSLabel || st.Tabs[0].Cwd != wantA || st.Tabs[0].CwdLabel != "" {
			t.Errorf("tab[0] = (ws=%q wsLbl=%q cwd=%q cwdLbl=%q), want (sp1, %q, %q, \"\")", st.Tabs[0].Workspace, st.Tabs[0].WorkspaceLabel, st.Tabs[0].Cwd, st.Tabs[0].CwdLabel, wantWSLabel, wantA)
		}
		if st.Tabs[1].Workspace != "sp1" || st.Tabs[1].WorkspaceLabel != wantWSLabel || st.Tabs[1].Cwd != wantB || st.Tabs[1].CwdLabel != filepath.Base(dirB) {
			t.Errorf("tab[1] = (ws=%q wsLbl=%q cwd=%q cwdLbl=%q), want (sp1, %q, %q, %q)", st.Tabs[1].Workspace, st.Tabs[1].WorkspaceLabel, st.Tabs[1].Cwd, st.Tabs[1].CwdLabel, wantWSLabel, wantB, filepath.Base(dirB))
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

func TestAgentObserverSampleBudget(t *testing.T) {
	ctx := context.Background()
	rexBudget := newAgentObserver("rex attach", nil, nil).sampleBudget(ctx)
	if rexBudget <= stateTimeout {
		t.Errorf("rex observer sampleBudget = %v, want > %v", rexBudget, stateTimeout)
	}
	if got := newAgentObserver("herdr", nil, nil).sampleBudget(ctx); got != stateTimeout {
		t.Errorf("herdr observer sampleBudget = %v, want %v", got, stateTimeout)
	}
}

func TestAttachCommandTuiosZeroWindows(t *testing.T) {
	calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
		if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
			return []byte(`{"windows":[]}`), nil
		}
		return nil, nil
	})
	s := &session{srv: &innerServer{shell: "tuios attach"}}
	m, got := s.shellAttach()
	if m == nil || m.Name() != "tuios" {
		t.Fatalf("shellAttach muxer = %v, want tuios", m)
	}
	if got != "tuios attach" {
		t.Errorf("shellAttach cmd = %q, want %q", got, "tuios attach")
	}
	want := []string{"tuios list-windows --json", "tuios new-window"}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("calls = %q, want %q", *calls, want)
	}
}

func TestSessionResizePixelsComputesCellDimensions(t *testing.T) {
	if cw, ch := cellPixelSize(80, 24, 80*9, 24*18); cw != 9 || ch != 18 {
		t.Fatalf("cellPixelSize(80, 24, 720, 432) = (%d, %d), want (9, 18)", cw, ch)
	}
	// Regression pin: a single-cell width/height (instead of whole-window
	// pixels per RFC 4254) integer-divides to 0x0 and drops pixel dimensions.
	if cw, ch := cellPixelSize(80, 24, 8, 16); cw != 0 || ch != 0 {
		t.Fatalf("cellPixelSize(80, 24, 8, 16) = (%d, %d), want (0, 0)", cw, ch)
	}

	fs := muxertest.NewFakeRexServer(t)
	t.Cleanup(muxer.Close)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "sh"}},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})
	m := muxer.Active(context.Background(), muxer.Query{Shell: "rex attach"})
	ps, ok := m.(muxer.ProtoSource)
	if !ok {
		t.Fatal("rex does not implement muxer.ProtoSource")
	}
	stream, err := ps.Source(context.Background(), muxer.Query{Shell: "rex attach"}, "block:1")
	if err != nil {
		t.Fatalf("Source: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })

	fs.ClearCalls()
	sess := &session{
		pty:   &ptyRequest{Cols: 80, Rows: 24},
		proto: stream,
	}
	sess.resizePixels(80, 24, 800, 480)
	var gotArgs map[string]any
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			gotArgs, _ = c.Payload["args"].(map[string]any)
		}
	}
	if gotArgs["cell_width_px"] != float64(10) || gotArgs["cell_height_px"] != float64(20) {
		t.Fatalf("session resizePixels args = %+v, want cell 10x20", gotArgs)
	}

	// Second whole-window geometry (e.g. mobile Retina physical pixels):
	// resize args must carry the per-cell dimensions, not the whole-window size.
	const cols, rows, cellW, cellH uint32 = 60, 32, 24, 48
	wholeW, wholeH := cols*cellW, rows*cellH
	fs.ClearCalls()
	sess.resizePixels(cols, rows, wholeW, wholeH)
	gotArgs = nil
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			gotArgs, _ = c.Payload["args"].(map[string]any)
		}
	}
	if gotArgs["columns"] != float64(cols) || gotArgs["rows"] != float64(rows) ||
		gotArgs["cell_width_px"] != float64(cellW) || gotArgs["cell_height_px"] != float64(cellH) {
		t.Fatalf("session resizePixels(%d, %d, %d, %d) args = %+v, want %dx%d cell %dx%d",
			cols, rows, wholeW, wholeH, gotArgs, cols, rows, cellW, cellH)
	}
	if gotArgs["cell_width_px"] == float64(wholeW) || gotArgs["cell_height_px"] == float64(wholeH) {
		t.Fatalf("session resizePixels leaked whole-window pixels into cell dims: %+v", gotArgs)
	}
}

// herdrSelectPanes is what the stand-in `herdr pane list` reports: two panes in
// one tab; herdr itself has pane A focused, and only A runs an agent.
const herdrSelectPanes = `{"result":{"panes":[` +
	`{"pane_id":"w1F:pA","termal_id":"term_a","tab_id":"w1F:t1","workspace_id":"w1F","focused":true,"agent":"pi"},` +
	`{"pane_id":"w1F:pB","termal_id":"term_b","tab_id":"w1F:t1","workspace_id":"w1F","focused":false}` +
	`]}}`

const herdrSelectTabs = `{"result":{"tabs":[{"tab_id":"w1F:t1","workspace_id":"w1F","label":"1","number":1,"focused":true}]}}`

// activeUnitOf is the unit the muxer query marks active — what a client's tab
// strip highlights, and what its Chat view follows.
func activeUnitOf(ctx context.Context, s *session) string {
	q := s.term().muxQuery(false)
	m := muxer.Active(ctx, q)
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
		if strings.HasPrefix(c, "herdr pane focus") {
			t.Error(fmt.Sprintf("calls = %q, want no pane focus", *calls))
		}
	}
}

// TestSampleMuxerTabsSkipsNonAgentStatusMuxers verifies agentObserver's
// 3-second polling path skips tabs-only providers (tmux) immediately without
// spawning a subprocess.
func TestSampleMuxerTabsSkipsNonAgentStatusMuxers(t *testing.T) {
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("sampleMuxerTabs unexpectedly spawned %s %v", name, args)
		return nil, nil
	})
	withRunDir(t, func(_ context.Context, _ string, name string, args ...string) ([]byte, error) {
		t.Fatalf("sampleMuxerTabs unexpectedly spawned (dir) %s %v", name, args)
		return nil, nil
	})
	for _, shell := range []string{"tmux new -A -s tunn", "tmux"} {
		tabs, err := sampleMuxerTabs(context.Background(), shell)
		if err != nil {
			t.Fatalf("sampleMuxerTabs(%q) err = %v, want nil", shell, err)
		}
		if tabs != nil {
			t.Fatalf("sampleMuxerTabs(%q) tabs = %+v, want nil", shell, tabs)
		}
	}
}
