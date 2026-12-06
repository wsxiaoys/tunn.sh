package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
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
// (`hc run --bg --json [--cwd <dir>] [cmd]`, returning the created terminal
// address or falling back to q.unit on unparseable stdout), and CloseTab
// (`hc kill <id>`).
func TestHCTabActions(t *testing.T) {
	work := t.TempDir()
	newOutputs := []string{
		`{"address":"t2","agent":"bash","cwd":"/home/meng","state":"live","turn":0}`,
		`{"address":"t3","agent":"bash","cwd":"` + work + `","state":"live","turn":0}`,
		`{"address":"t4","agent":"claude","cwd":"` + work + `","state":"live","turn":0}`,
		`{"address":"t5","agent":"bash","cwd":"/home/meng","state":"live","turn":0}`,
		`{"address":"t6","agent":"claude","cwd":"/home/meng","state":"live","turn":0}`,
		`{"address":"t7","agent":"agy","cwd":"/home/meng","state":"live","turn":0}`,
		``, // malformed/empty fallback
	}
	newIdx := 0
	calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
		if name == "hc" && len(args) > 0 && args[0] == "run" {
			out := newOutputs[newIdx]
			newIdx++
			return []byte(out), nil
		}
		return nil, nil
	})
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

	// NewTab with empty harness starts the machine's own shell and returns its address;
	// non-path workspace is omitted.
	next, err = muxerTabAction(ctx, hc, "new", "", "w1", "")
	if err != nil {
		t.Fatalf("new plain: %v", err)
	}
	if next != "t2" {
		t.Errorf("new plain nextUnit = %q, want %q", next, "t2")
	}

	// NewTab with an existing directory workspace passes --cwd and returns its address.
	if next, err := muxerTabAction(ctx, hc, "new", "", work, ""); err != nil || next != "t3" {
		t.Fatalf("new plain with cwd = (%q, %v), want (%q, nil)", next, err, "t3")
	}
	if next, err := muxerTabAction(ctx, hc, "new", "", work, "claude"); err != nil || next != "t4" {
		t.Fatalf("new claude with cwd = (%q, %v), want (%q, nil)", next, err, "t4")
	}
	// Non-existent path workspace omits --cwd.
	if next, err := muxerTabAction(ctx, hc, "new", "", "/no/such/directory/for/hc", ""); err != nil || next != "t5" {
		t.Fatalf("new missing dir = (%q, %v), want (%q, nil)", next, err, "t5")
	}

	// NewTab with a harness passes its command as argv to `hc run --bg --json`.
	for _, tc := range []struct{ harness, want, wantUnit string }{
		{"claude", "hc run --bg --json claude", "t6"},
		{"antigravity", "hc run --bg --json agy", "t7"},
	} {
		before := len(*calls)
		next, err = muxerTabAction(ctx, hc, "new", "", "ignored", tc.harness)
		if err != nil {
			t.Fatalf("new %s: %v", tc.harness, err)
		}
		if next != tc.wantUnit {
			t.Errorf("new %s nextUnit = %q, want %q", tc.harness, next, tc.wantUnit)
		}
		if got := (*calls)[before:]; len(got) != 1 || got[0] != tc.want {
			t.Errorf("new %s ran %q, want [%q]", tc.harness, got, tc.want)
		}
	}

	// NewTab falls back to q.unit when stdout carries no terminal address.
	next, err = muxerTabAction(ctx, hc, "new", "", "", "")
	if err != nil {
		t.Fatalf("new fallback: %v", err)
	}
	if next != "t1" {
		t.Errorf("new fallback nextUnit = %q, want %q", next, "t1")
	}

	// CloseTab of a non-active terminal kills it without listing and preserves q.unit.
	next, err = muxerTabAction(ctx, hc, "close", "t4", "", "")
	if err != nil {
		t.Fatalf("close non-active: %v", err)
	}
	if next != "t1" {
		t.Errorf("close non-active nextUnit = %q, want %q", next, "t1")
	}

	// CloseTab of the active (picked) terminal lists terminals to pick a
	// surviving neighbour (empty when none remain) and kills it.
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
		"hc run --bg --json",
		"hc run --bg --json --cwd " + work,
		"hc run --bg --json --cwd " + work + " claude",
		"hc run --bg --json",
		"hc run --bg --json claude",
		"hc run --bg --json agy",
		"hc run --bg --json",
		"hc kill t4",
		"hc ls --json",
		"hc kill t1",
	}
	if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
		t.Errorf("ran %q, want %q", *calls, want)
	}
}

// TestHCEnsureAttachUnit verifies hcMuxer.ensureAttachUnit and attachCommand:
// when hc has zero terminals, interactive attach creates one and attaches to
// it; when terminals already exist, it lands directly in a concrete terminal
// (never hc's picker), honoring q.unit when listed else the first terminal; on
// failure it falls back to empty; plain shells are returned unchanged with no
// subprocesses.
func TestHCEnsureAttachUnit(t *testing.T) {
	t.Run("zero terminals creates one and attaches to it", func(t *testing.T) {
		lsCalls := 0
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "hc" && len(args) > 0 && args[0] == "ls" {
				lsCalls++
				if lsCalls == 1 {
					return []byte(`{"hidden_finished":0,"terminals":[]}`), nil
				}
				return []byte(`{"hidden_finished":0,"terminals":[{"address":"t1","agent":"sh","state":"live"}]}`), nil
			}
			return nil, nil
		})

		got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach"})
		if err != nil {
			t.Fatalf("ensureAttachUnit err = %v", err)
		}
		if got != "hc attach t1" {
			t.Errorf("ensureAttachUnit = %q, want %q", got, "hc attach t1")
		}
		want := []string{"hc ls --json", "hc run --bg", "hc ls --json"}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})

	t.Run("attachCommand unwraps hcMuxer and returns created attach cmd", func(t *testing.T) {
		lsCalls := 0
		calls := withRunLog(t, func(name string, args []string) ([]byte, error) {
			if name == "hc" && len(args) > 0 && args[0] == "ls" {
				lsCalls++
				if lsCalls == 1 {
					return []byte(`{"hidden_finished":0,"terminals":[]}`), nil
				}
				return []byte(`{"hidden_finished":0,"terminals":[{"address":"t7","agent":"sh","state":"live"}]}`), nil
			}
			return nil, nil
		})

		got := attachCommand(context.Background(), "hc attach")
		if got != "hc attach t7" {
			t.Errorf("attachCommand(\"hc attach\") = %q, want %q", got, "hc attach t7")
		}
		want := []string{"hc ls --json", "hc run --bg", "hc ls --json"}
		if strings.Join(*calls, ", ") != strings.Join(want, ", ") {
			t.Errorf("calls = %q, want %q", *calls, want)
		}
	})

	t.Run("non-empty listing lands in concrete unit without creating", func(t *testing.T) {
		calls := withRunLog(t, func(string, []string) ([]byte, error) {
			return []byte(`{"hidden_finished":0,"terminals":[` +
				`{"address":"t1","agent":"sh","state":"live"},` +
				`{"address":"t4","agent":"bash","state":"live"}]}`), nil
		})

		// No remembered pick -> first listed terminal.
		got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach"})
		if err != nil {
			t.Fatalf("ensureAttachUnit err = %v", err)
		}
		if got != "hc attach t1" {
			t.Errorf("ensureAttachUnit = %q, want %q", got, "hc attach t1")
		}
		if len(*calls) != 1 || (*calls)[0] != "hc ls --json" {
			t.Errorf("calls = %q, want only [\"hc ls --json\"]", *calls)
		}

		// Remembered pick matching a listed terminal is honored.
		got, err = (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach", unit: "t4"})
		if err != nil {
			t.Fatalf("ensureAttachUnit(unit=t4) err = %v", err)
		}
		if got != "hc attach t4" {
			t.Errorf("ensureAttachUnit(unit=t4) = %q, want %q", got, "hc attach t4")
		}

		// Unknown remembered pick falls back to the first listed terminal.
		got, err = (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach", unit: "t99"})
		if err != nil {
			t.Fatalf("ensureAttachUnit(unit=t99) err = %v", err)
		}
		if got != "hc attach t1" {
			t.Errorf("ensureAttachUnit(unit=t99) = %q, want %q", got, "hc attach t1")
		}

		// Through attachCommand, returns the concrete attach command.
		if cmd := attachCommand(context.Background(), "hc attach"); cmd != "hc attach t1" {
			t.Errorf("attachCommand = %q, want %q", cmd, "hc attach t1")
		}
		// Preserves explicit hc path from q.shell.
		if cmd := attachCommand(context.Background(), "/usr/local/bin/hc attach"); cmd != "/usr/local/bin/hc attach t1" {
			t.Errorf("attachCommand(explicit path) = %q, want %q", cmd, "/usr/local/bin/hc attach t1")
		}
	})

	t.Run("failures fall back to empty without error", func(t *testing.T) {
		// Initial ls fails: no create attempted.
		calls := withRunLog(t, func(string, []string) ([]byte, error) {
			return nil, errors.New("hc daemon down")
		})
		if got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach"}); err != nil || got != "" {
			t.Errorf("ensureAttachUnit(ls err) = (%q, %v), want (\"\", nil)", got, err)
		}
		if len(*calls) != 1 || (*calls)[0] != "hc ls --json" {
			t.Errorf("calls = %q, want only [\"hc ls --json\"]", *calls)
		}

		// Create fails: falls back cleanly.
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "hc" && len(args) > 0 && args[0] == "ls" {
				return []byte(`{"hidden_finished":0,"terminals":[]}`), nil
			}
			return nil, errors.New("run failed")
		})
		if got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach"}); err != nil || got != "" {
			t.Errorf("ensureAttachUnit(run err) = (%q, %v), want (\"\", nil)", got, err)
		}

		// Re-list after create still empty: falls back cleanly.
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "hc" && len(args) > 0 && args[0] == "ls" {
				return []byte(`{"hidden_finished":0,"terminals":[]}`), nil
			}
			return nil, nil
		})
		if got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach"}); err != nil || got != "" {
			t.Errorf("ensureAttachUnit(relist empty) = (%q, %v), want (\"\", nil)", got, err)
		}
	})

	t.Run("plain shell returns unchanged and forks nothing", func(t *testing.T) {
		calls := withRunLog(t, func(string, []string) ([]byte, error) {
			t.Error("unexpected subprocess call for plain shell")
			return nil, errors.New("unexpected")
		})
		for _, sh := range []string{"", "bash", "/bin/zsh"} {
			if got := attachCommand(context.Background(), sh); got != sh {
				t.Errorf("attachCommand(%q) = %q, want %q", sh, got, sh)
			}
		}
		if len(*calls) != 0 {
			t.Errorf("calls = %q, want none", *calls)
		}
	})
}

// TestHCAttachCommand verifies program-path preservation, empty-shell fallback,
// and shell quoting of metacharacter terminal IDs.
func TestHCAttachCommand(t *testing.T) {
	cases := []struct {
		shell string
		id    string
		want  string
	}{
		{"hc attach", "t1", "hc attach t1"},
		{"/usr/local/bin/hc attach", "t1", "/usr/local/bin/hc attach t1"},
		{"", "t1", "hc attach t1"},
		{"hc attach", "t1;rm -rf /", "hc attach 't1;rm -rf /'"},
		{"/usr/local/bin/hc attach", "t'1", `/usr/local/bin/hc attach 't'\''1'`},
		{"hc attach", "t 1", "hc attach 't 1'"},
	}
	h := hcMuxer{}
	for _, tc := range cases {
		if got := h.attachCommand(muxQuery{shell: tc.shell}, tc.id); got != tc.want {
			t.Errorf("attachCommand(shell=%q, id=%q) = %q, want %q", tc.shell, tc.id, got, tc.want)
		}
	}
}

// TestHCEnsureAttachUnitRunsInHomeDir verifies that creating a unit on attach
// runs the muxer action with cmd.Dir == $HOME rather than inheriting the daemon
// working directory.
func TestHCEnsureAttachUnitRunsInHomeDir(t *testing.T) {
	wantHome, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("os.UserHomeDir: %v", err)
	}
	lsCalls := 0
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "hc" && len(args) > 0 && args[0] == "ls" {
			lsCalls++
			if lsCalls == 1 {
				return []byte(`{"hidden_finished":0,"terminals":[]}`), nil
			}
			return []byte(`{"hidden_finished":0,"terminals":[{"address":"t1","agent":"sh","state":"live"}]}`), nil
		}
		return nil, nil
	})
	var gotDir, gotCmd string
	withRunDir(t, func(_ context.Context, dir, name string, args ...string) ([]byte, error) {
		gotDir = dir
		gotCmd = strings.TrimSpace(name + " " + strings.Join(args, " "))
		return nil, nil
	})

	cmd, err := (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach"})
	if err != nil {
		t.Fatalf("ensureAttachUnit err = %v", err)
	}
	if cmd != "hc attach t1" {
		t.Errorf("ensureAttachUnit = %q, want %q", cmd, "hc attach t1")
	}
	if gotCmd != "hc run --bg" {
		t.Errorf("action = %q, want %q", gotCmd, "hc run --bg")
	}
	if gotDir != wantHome {
		t.Errorf("runContextDir dir = %q, want %q", gotDir, wantHome)
	}
}

// TestHCSelectRetargetsLivePTY verifies that runMuxAttach runs hc attach on a
// real PTY, re-execs to the newly selected unit on tabAction("select", ...),
// delivers subsequent input undropped to the new unit, and exits cleanly on
// hangup.
func TestHCSelectRetargetsLivePTY(t *testing.T) {
	if !isAttachRetargeter(hcMuxer{}) {
		t.Fatal("isAttachRetargeter(hcMuxer{}) = false, want true")
	}

	stubAbs := filepath.Join(t.TempDir(), "hc")
	stub := "#!/bin/sh\necho \"[unit:${2}]\"\nwhile IFS= read -r line; do echo \"[unit:${2}]$line\"; done\n"
	if err := os.WriteFile(stubAbs, []byte(stub), 0o755); err != nil {
		t.Fatalf("write stub hc: %v", err)
	}

	ch := newFakeSSHChannel()
	s := &session{
		srv:  &innerServer{shell: stubAbs + " attach"},
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
		done: make(chan struct{}),
	}
	t.Cleanup(func() {
		s.hangup()
		_ = ch.Close()
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
		}
	})

	first := customShell(stubAbs + " attach t1")
	go s.runMuxAttach(hcMuxer{}, first)

	waitOutput(t, ch, "[unit:t1]")
	if err := s.tabAction("select", "t4", "", ""); err != nil {
		t.Fatalf("tabAction(select, t4): %v", err)
	}
	waitOutput(t, ch, "[unit:t4]")

	ch.feedInput("ping\n")
	waitOutput(t, ch, "[unit:t4]ping")

	s.mu.Lock()
	selected := s.selectedUnit
	s.mu.Unlock()
	if selected != "t4" {
		t.Errorf("selectedUnit = %q, want %q", selected, "t4")
	}

	s.hangup()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after hangup")
	}
}

// TestHCNewTabRetargetsLivePTY verifies that tabAction("new") for hc updates
// selectedUnit to the created terminal's address and re-execs runMuxAttach
// onto it, while closing an unrelated tab preserves the live attach child.
func TestHCNewTabRetargetsLivePTY(t *testing.T) {
	stubAbs := filepath.Join(t.TempDir(), "hc")
	stub := "#!/bin/sh\necho \"[unit:${2}:pid:$$]\"\nwhile IFS= read -r line; do echo \"[unit:${2}]$line\"; done\n"
	if err := os.WriteFile(stubAbs, []byte(stub), 0o755); err != nil {
		t.Fatalf("write stub hc: %v", err)
	}

	withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
		if name == "hc" && len(args) > 0 && args[0] == "run" {
			return []byte(`{"address":"t5","agent":"bash","state":"live","turn":0}`), nil
		}
		return nil, nil
	})

	ch := newFakeSSHChannel()
	s := &session{
		srv:  &innerServer{shell: stubAbs + " attach"},
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
		done: make(chan struct{}),
	}
	t.Cleanup(func() {
		s.hangup()
		_ = ch.Close()
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
		}
	})

	first := customShell(stubAbs + " attach t1")
	go s.runMuxAttach(hcMuxer{}, first)

	waitOutput(t, ch, "[unit:t1:")
	if err := s.tabAction("new", "", "", ""); err != nil {
		t.Fatalf("tabAction(new): %v", err)
	}
	waitOutput(t, ch, "[unit:t5:")

	ch.feedInput("hello\n")
	waitOutput(t, ch, "[unit:t5]hello")

	s.mu.Lock()
	selected := s.selectedUnit
	pidBeforeClose := s.cmd.Process.Pid
	s.mu.Unlock()
	if selected != "t5" {
		t.Errorf("selectedUnit = %q, want %q", selected, "t5")
	}

	// Closing an unrelated tab preserves selectedUnit and must not restart the child.
	if err := s.tabAction("close", "t9", "", ""); err != nil {
		t.Fatalf("tabAction(close, t9): %v", err)
	}
	ch.feedInput("still-here\n")
	waitOutput(t, ch, "[unit:t5]still-here")

	s.mu.Lock()
	selected = s.selectedUnit
	pidAfterClose := s.cmd.Process.Pid
	s.mu.Unlock()
	if selected != "t5" {
		t.Errorf("selectedUnit after unrelated close = %q, want %q", selected, "t5")
	}
	if pidAfterClose != pidBeforeClose {
		t.Errorf("unrelated close restarted attach child (pid %d -> %d)", pidBeforeClose, pidAfterClose)
	}
}

// TestShellAttachBoundedContext verifies that session.shellAttach runs the
// muxer ensure step under a context with a deadline bounded by stateTimeout.
func TestShellAttachBoundedContext(t *testing.T) {
	var gotCtx context.Context
	withRun(t, func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		gotCtx = ctx
		return []byte(`{"hidden_finished":0,"terminals":[{"address":"t1","agent":"sh","state":"live"}]}`), nil
	})

	s := &session{srv: &innerServer{shell: "hc attach"}}
	m, cmd := s.shellAttach()
	if m == nil || m.Name() != "hc" {
		t.Fatalf("shellAttach muxer = %v, want hc", m)
	}
	if cmd != "hc attach t1" {
		t.Errorf("shellAttach cmd = %q, want %q", cmd, "hc attach t1")
	}
	if gotCtx == nil {
		t.Fatal("runContext was not called")
	}
	deadline, ok := gotCtx.Deadline()
	if !ok {
		t.Fatal("ensure context has no deadline; want bounded by stateTimeout")
	}
	if rem := time.Until(deadline); rem <= 0 || rem > stateTimeout+time.Second {
		t.Errorf("ensure deadline remaining = %v, want within (0, %v]", rem, stateTimeout+time.Second)
	}
}

// discardSSHChannel is a minimal ssh.Channel stub for unit tests that only need
// session.launch to run off-goroutine without a real SSH transport.
type discardSSHChannel struct{}

func (discardSSHChannel) Read([]byte) (int, error)                       { return 0, io.EOF }
func (discardSSHChannel) Write(p []byte) (int, error)                    { return len(p), nil }
func (discardSSHChannel) Close() error                                   { return nil }
func (discardSSHChannel) CloseWrite() error                              { return nil }
func (discardSSHChannel) SendRequest(string, bool, []byte) (bool, error) { return true, nil }
func (discardSSHChannel) Stderr() io.ReadWriter                          { return discardRW{} }

type discardRW struct{}

func (discardRW) Read([]byte) (int, error)    { return 0, io.EOF }
func (discardRW) Write(p []byte) (int, error) { return len(p), nil }

// TestLaunchDoesNotBlockOnEnsure verifies that session.launch returns
// immediately instead of running the muxer ensure step on the serve(reqs)
// goroutine.
func TestLaunchDoesNotBlockOnEnsure(t *testing.T) {
	t.Setenv("SHELL", "/bin/true")
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	withRun(t, func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil, errors.New("released")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	s := &session{
		srv:  &innerServer{shell: "hc attach"},
		ch:   discardSSHChannel{},
		kind: "shell",
		pty:  &ptyRequest{Cols: 80, Rows: 24},
		done: make(chan struct{}),
	}
	t.Cleanup(func() {
		close(release)
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
		}
	})

	launched := make(chan struct{})
	go func() {
		s.launch()
		close(launched)
	}()

	select {
	case <-launched:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("launch() blocked on muxer ensure instead of running it in the launched goroutine")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("ensure never ran in the launched goroutine")
	}
}

// TestHCCloseTabRetargetsLivePTY verifies that closing the active hc terminal
// switches runMuxAttach onto a surviving neighbour instead of ending the SSH
// session, and that closing the last terminal finishes cleanly.
func TestHCCloseTabRetargetsLivePTY(t *testing.T) {
	stubAbs := filepath.Join(t.TempDir(), "hc")
	stub := "#!/bin/sh\necho \"[unit:${2}]\"\nwhile IFS= read -r line; do echo \"[unit:${2}]$line\"; done\n"
	if err := os.WriteFile(stubAbs, []byte(stub), 0o755); err != nil {
		t.Fatalf("write stub hc: %v", err)
	}

	var terminalsJSON string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "hc" && len(args) > 0 && args[0] == "ls" {
			return []byte(terminalsJSON), nil
		}
		return nil, nil
	})

	terminalsJSON = `{"terminals":[{"address":"t1"},{"address":"t2"}]}`
	ch := newFakeSSHChannel()
	s := &session{
		srv:          &innerServer{shell: stubAbs + " attach"},
		ch:           ch,
		pty:          &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
		done:         make(chan struct{}),
		selectedUnit: "t1",
	}
	t.Cleanup(func() {
		s.hangup()
		_ = ch.Close()
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
		}
	})

	go s.runMuxAttach(hcMuxer{}, customShell(stubAbs+" attach t1"))
	waitOutput(t, ch, "[unit:t1]")

	// Closing active t1 while t2 remains retargets onto t2 without ending the session.
	if err := s.tabAction("close", "t1", "", ""); err != nil {
		t.Fatalf("tabAction(close, t1): %v", err)
	}
	waitOutput(t, ch, "[unit:t2]")
	select {
	case <-s.done:
		t.Fatal("session ended after closing active tab while another tab remained")
	default:
	}

	ch.feedInput("alive\n")
	waitOutput(t, ch, "[unit:t2]alive")

	s.mu.Lock()
	selected := s.selectedUnit
	s.mu.Unlock()
	if selected != "t2" {
		t.Errorf("selectedUnit = %q, want %q", selected, "t2")
	}

	// Closing the last remaining terminal clears selectedUnit and lets the session end.
	terminalsJSON = `{"terminals":[{"address":"t2"}]}`
	if err := s.tabAction("close", "t2", "", ""); err != nil {
		t.Fatalf("tabAction(close, t2): %v", err)
	}
	s.mu.Lock()
	selected = s.selectedUnit
	cmd := s.cmd
	s.mu.Unlock()
	if selected != "" {
		t.Errorf("selectedUnit after last close = %q, want empty", selected)
	}
	// Simulate the killed terminal's attach process exiting (no terminals left).
	terminalsJSON = `{"terminals":[]}`
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after last terminal closed")
	}
}
