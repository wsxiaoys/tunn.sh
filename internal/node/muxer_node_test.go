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

func TestTermStateHarnessesOmittedWithoutMuxer(t *testing.T) {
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
	if _, ok := got["harnesses"]; ok {
		t.Fatalf("plain-shell TermState unexpectedly included harnesses: %s", b)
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

	t.Run("hc keeps workspace empty and populates cwd/cwd_label", func(t *testing.T) {
		srv := muxertest.StartFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", Name: "api", Cwd: dirA, State: "live"},
			muxertest.HCTerminal{Address: "t2", Name: "web", Cwd: dirB, State: "live"},
		)
		t.Cleanup(muxer.Close)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		st := termState(context.Background(), term{shell: "hc attach", unit: "t1"})
		if len(st.Tabs) != 2 {
			t.Fatalf("len(st.Tabs) = %d, want 2", len(st.Tabs))
		}
		if st.Tabs[0].Workspace != "" || st.Tabs[0].WorkspaceLabel != "" || st.Tabs[0].Cwd != dirA || st.Tabs[0].CwdLabel != filepath.Base(dirA) {
			t.Errorf("tab[0] = (ws=%q wsLbl=%q cwd=%q cwdLbl=%q), want empty ws and cwd=(%q, %q)", st.Tabs[0].Workspace, st.Tabs[0].WorkspaceLabel, st.Tabs[0].Cwd, st.Tabs[0].CwdLabel, dirA, filepath.Base(dirA))
		}
		if st.Tabs[1].Workspace != "" || st.Tabs[1].WorkspaceLabel != "" || st.Tabs[1].Cwd != dirB || st.Tabs[1].CwdLabel != filepath.Base(dirB) {
			t.Errorf("tab[1] = (ws=%q wsLbl=%q cwd=%q cwdLbl=%q), want empty ws and cwd=(%q, %q)", st.Tabs[1].Workspace, st.Tabs[1].WorkspaceLabel, st.Tabs[1].Cwd, st.Tabs[1].CwdLabel, dirB, filepath.Base(dirB))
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
	got := attachCommand(context.Background(), "tuios attach")
	if got != "tuios attach" {
		t.Errorf("attachCommand = %q, want %q", got, "tuios attach")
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
