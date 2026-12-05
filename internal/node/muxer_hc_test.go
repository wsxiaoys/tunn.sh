package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// readHCFixture reads a verbatim CLI capture from testdata/hc/.
// Fixtures were captured against real hc 0.1.23 (Debian, x86_64):
//   - hc_ls.json:          `hc ls --json`
//   - hc_get_blocked.json: `hc get t1 --json`
//   - hc_get_working.json: `hc get t4 --json`
func readHCFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "hc", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

// TestHCProviderRegistry pins hc's registration as the first speak-a-core
// provider, its install-picker command, and its nesting-env stripping.
func TestHCProviderRegistry(t *testing.T) {
	var found *muxProvider
	for i := range muxers {
		if muxers[i].Name() == "hc" {
			found = &muxers[i]
			break
		}
	}
	if found == nil {
		t.Fatal("hc provider not registered in muxers")
	}
	if found.kind != kindSpeakCore {
		t.Errorf("hc kind = %q, want %q", found.kind, kindSpeakCore)
	}
	if got := found.AttachCmd(); got != "hc attach" {
		t.Errorf("hc AttachCmd = %q, want %q", got, "hc attach")
	}
	if got := found.ChildEnv(); got != nil {
		t.Errorf("hc ChildEnv = %v, want nil", got)
	}
	if got := found.Cwd(context.Background(), muxQuery{shell: "hc attach"}); got != "" {
		t.Errorf("hc Cwd = %q, want empty", got)
	}
	for _, k := range []string{"HC_TERMINAL_ID", "HC_SCOPE", "HC_ANYTHING"} {
		if !found.StripEnv(k) || !nestingEnv(k) {
			t.Errorf("nestingEnv/StripEnv(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"TERM_PROGRAM", "OSC7577_TOKEN", "PATH", "HOME"} {
		if found.StripEnv(k) {
			t.Errorf("hc.StripEnv(%q) = true, want false", k)
		}
	}
	if m := activeMuxer(context.Background(), muxQuery{shell: "hc attach"}); m == nil || m.Name() != "hc" {
		t.Errorf("activeMuxer(\"hc attach\") = %v, want hc", m)
	}
}

// TestHCTabsFixtures drives hcMuxer.Tabs with the verbatim hc 0.1.23 captures:
//   - `hc ls --json`     -> testdata/hc/hc_ls.json
//   - `hc get t1 --json` -> testdata/hc/hc_get_blocked.json
//
// It verifies unit decoding, title priority (named terminal "worker" over
// address), empty Workspace, Active following q.unit, blocked kind enrichment,
// and the fork gate (no `hc get` for non-blocked terminals).
func TestHCTabsFixtures(t *testing.T) {
	lsBytes := readHCFixture(t, "hc_ls.json")
	getBlockedBytes := readHCFixture(t, "hc_get_blocked.json")

	var calls []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		call := strings.TrimSpace(name + " " + strings.Join(args, " "))
		calls = append(calls, call)
		switch call {
		case "hc ls --json":
			return lsBytes, nil
		case "hc get t1 --json":
			return getBlockedBytes, nil
		default:
			t.Errorf("unexpected command: %s", call)
			return nil, errors.New("unexpected " + call)
		}
	})

	tabs, _, err := (hcMuxer{}).Tabs(context.Background(), muxQuery{shell: "hc attach", unit: "t4"})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if len(tabs) != 3 {
		t.Fatalf("len(tabs) = %d, want 3: %+v", len(tabs), tabs)
	}

	// t1: unnamed sh terminal, blocked with permission kind from hc get.
	if tabs[0].ID != "t1" || tabs[0].Title != "sh" || tabs[0].Workspace != "" || tabs[0].Active {
		t.Errorf("tab[0] = %+v, want id=t1 title=sh workspace=\"\" active=false", tabs[0])
	}
	if tabs[0].Status == nil || tabs[0].Status.State != "blocked" || tabs[0].Status.Kind != "permission" || tabs[0].Status.Msg != "" {
		t.Errorf("tab[0].Status = %+v, want {State:blocked Kind:permission}", tabs[0].Status)
	}

	// t4: named "worker" terminal, remembered pick (Active=true), working with no kind.
	if tabs[1].ID != "t4" || tabs[1].Title != "worker" || tabs[1].Workspace != "" || !tabs[1].Active {
		t.Errorf("tab[1] = %+v, want id=t4 title=worker workspace=\"\" active=true", tabs[1])
	}
	if tabs[1].Status == nil || tabs[1].Status.State != "working" || tabs[1].Status.Kind != "" || tabs[1].Status.Msg != "" {
		t.Errorf("tab[1].Status = %+v, want {State:working}", tabs[1].Status)
	}

	// t5: bash terminal with no reported status -> Status is nil.
	if tabs[2].ID != "t5" || tabs[2].Title != "bash" || tabs[2].Workspace != "" || tabs[2].Active {
		t.Errorf("tab[2] = %+v, want id=t5 title=bash workspace=\"\" active=false", tabs[2])
	}
	if tabs[2].Status != nil {
		t.Errorf("tab[2].Status = %+v, want nil", tabs[2].Status)
	}

	// Fork gate: only `hc ls --json` and `hc get t1 --json` (blocked) ran;
	// neither t4 (working) nor t5 (no status) forked `hc get`.
	wantCalls := []string{"hc ls --json", "hc get t1 --json"}
	if strings.Join(calls, ", ") != strings.Join(wantCalls, ", ") {
		t.Errorf("calls = %q, want %q", calls, wantCalls)
	}

	// Sanity-check hc_get_working.json directly through rawStatus: hc drops msg,
	// so the full record carries state="working" only and would add nothing.
	var raw rawStatus
	if err := json.Unmarshal(readHCFixture(t, "hc_get_working.json"), &raw); err != nil {
		t.Fatalf("unmarshal hc_get_working.json: %v", err)
	}
	if st := raw.status(); st == nil || st.State != "working" || st.Kind != "" || st.Msg != "" {
		t.Errorf("hc_get_working rawStatus = %+v, want {State:working}", st)
	}
}

// TestHCTabsCwdAndFallbacks checks picked-unit cwd extraction without an extra
// fork, empty listing handling, ls failure propagation, and graceful fallback
// when `hc get` fails for a blocked terminal.
func TestHCTabsCwdAndFallbacks(t *testing.T) {
	work := t.TempDir()
	other := t.TempDir()

	t.Run("picked unit cwd without extra fork", func(t *testing.T) {
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			return []byte(`{"hidden_finished":0,"terminals":[` +
				`{"address":"t1","agent":"sh","cwd":` + strconv.Quote(other) + `,"state":"live","status":"working"},` +
				`{"address":"t2","cwd":` + strconv.Quote(work) + `,"state":"live"}]}`), nil
		})
		tabs, cwd, err := (hcMuxer{}).Tabs(context.Background(), muxQuery{shell: "hc attach", unit: "t2", needCwd: true})
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		if cwd != work {
			t.Errorf("cwd = %q, want %q", cwd, work)
		}
		// Unnamed terminal with no title or agent falls back to its address.
		if len(tabs) != 2 || tabs[1].Title != "t2" || !tabs[1].Active {
			t.Errorf("tabs = %+v", tabs)
		}
		if tabs[0].paneCwd != other || tabs[1].paneCwd != work {
			t.Errorf("paneCwds = (%q, %q), want (%q, %q)", tabs[0].paneCwd, tabs[1].paneCwd, other, work)
		}
		if len(*calls) != 1 || (*calls)[0] != "hc ls --json" {
			t.Errorf("calls = %v, want only hc ls --json", *calls)
		}
	})

	t.Run("no picked unit returns empty cwd", func(t *testing.T) {
		withRun(t, func(context.Context, string, ...string) ([]byte, error) {
			return []byte(`{"hidden_finished":0,"terminals":[{"address":"t1","agent":"sh","cwd":` + strconv.Quote(work) + `,"state":"live"}]}`), nil
		})
		tabs, cwd, err := (hcMuxer{}).Tabs(context.Background(), muxQuery{shell: "hc attach", needCwd: true})
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		if cwd != "" {
			t.Errorf("cwd = %q, want empty when no unit is picked", cwd)
		}
		if len(tabs) != 1 || tabs[0].Active {
			t.Errorf("tabs = %+v, want one inactive tab", tabs)
		}
	})

	t.Run("empty list is not an error", func(t *testing.T) {
		withRun(t, func(context.Context, string, ...string) ([]byte, error) {
			return []byte(`{"hidden_finished":0,"terminals":[]}`), nil
		})
		tabs, cwd, err := (hcMuxer{}).Tabs(context.Background(), muxQuery{shell: "hc attach"})
		if err != nil || len(tabs) != 0 || cwd != "" {
			t.Errorf("Tabs(empty) = (%+v, %q, %v), want (nil, \"\", nil)", tabs, cwd, err)
		}
	})

	t.Run("ls failure returns error", func(t *testing.T) {
		withRun(t, func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("hc daemon down")
		})
		if _, _, err := (hcMuxer{}).Tabs(context.Background(), muxQuery{shell: "hc attach"}); err == nil {
			t.Fatal("Tabs succeeded on hc ls failure, want error")
		}
	})

	t.Run("blocked get failure keeps blocked state without kind", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "hc" && len(args) > 0 && args[0] == "ls" {
				return []byte(`{"hidden_finished":0,"terminals":[{"address":"t1","agent":"sh","state":"live","status":"blocked"}]}`), nil
			}
			return nil, errors.New("terminal vanished")
		})
		tabs, _, err := (hcMuxer{}).Tabs(context.Background(), muxQuery{shell: "hc attach"})
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		if len(tabs) != 1 || tabs[0].Status == nil || tabs[0].Status.State != "blocked" || tabs[0].Status.Kind != "" {
			t.Errorf("tab[0] = %+v, want blocked with empty kind", tabs)
		}
	})
}

// TestHCTabActions verifies SelectTab (identity, no subprocess), NewTab
// (`hc run --bg [--cwd <dir>] [cmd]`), and CloseTab (`hc kill <id>`).
func TestHCTabActions(t *testing.T) {
	work := t.TempDir()
	calls := withRunLog(t, func(string, []string) ([]byte, error) { return nil, nil })
	ctx := context.Background()
	hc := term{shell: "hc attach", unit: "t1"}

	// SelectTab is identity and forks nothing.
	next, err := muxerTabAction(ctx, hc, "select", "t4", "", "")
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if next != "t4" {
		t.Errorf("select nextUnit = %q, want %q", next, "t4")
	}
	if len(*calls) != 0 {
		t.Errorf("select forked %v, want no subprocess", *calls)
	}

	// NewTab with empty harness starts the machine's own shell; non-path workspace is omitted.
	next, err = muxerTabAction(ctx, hc, "new", "", "w1", "")
	if err != nil {
		t.Fatalf("new plain: %v", err)
	}
	if next != "" {
		t.Errorf("new plain nextUnit = %q, want empty", next)
	}

	// NewTab with an existing directory workspace passes --cwd.
	if _, err := muxerTabAction(ctx, hc, "new", "", work, ""); err != nil {
		t.Fatalf("new plain with cwd: %v", err)
	}
	if _, err := muxerTabAction(ctx, hc, "new", "", work, "claude"); err != nil {
		t.Fatalf("new claude with cwd: %v", err)
	}
	// Non-existent path workspace omits --cwd.
	if _, err := muxerTabAction(ctx, hc, "new", "", "/no/such/directory/for/hc", ""); err != nil {
		t.Fatalf("new missing dir: %v", err)
	}

	// NewTab with a harness passes its command as argv to `hc run --bg`.
	for _, tc := range []struct{ harness, want string }{
		{"claude", "hc run --bg claude"},
		{"antigravity", "hc run --bg agy"},
	} {
		before := len(*calls)
		next, err = muxerTabAction(ctx, hc, "new", "", "ignored", tc.harness)
		if err != nil {
			t.Fatalf("new %s: %v", tc.harness, err)
		}
		if next != "" {
			t.Errorf("new %s nextUnit = %q, want empty", tc.harness, next)
		}
		if got := (*calls)[before:]; len(got) != 1 || got[0] != tc.want {
			t.Errorf("new %s ran %q, want [%q]", tc.harness, got, tc.want)
		}
	}

	// CloseTab of a non-active terminal kills it and preserves the remembered pick.
	next, err = muxerTabAction(ctx, hc, "close", "t4", "", "")
	if err != nil {
		t.Fatalf("close non-active: %v", err)
	}
	if next != "t1" {
		t.Errorf("close non-active nextUnit = %q, want %q", next, "t1")
	}

	// CloseTab of the active (picked) terminal kills it and clears the remembered pick.
	next, err = muxerTabAction(ctx, hc, "close", "t1", "", "")
	if err != nil {
		t.Fatalf("close active: %v", err)
	}
	if next != "" {
		t.Errorf("close active nextUnit = %q, want empty", next)
	}

	// Unknown harness fails before any subprocess is run.
	if _, err := muxerTabAction(ctx, hc, "new", "", "", "gpt"); err == nil {
		t.Error("hc accepted an unknown harness")
	}

	want := []string{
		"hc run --bg",
		"hc run --bg --cwd " + work,
		"hc run --bg --cwd " + work + " claude",
		"hc run --bg",
		"hc run --bg claude",
		"hc run --bg agy",
		"hc kill t4",
		"hc kill t1",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}
