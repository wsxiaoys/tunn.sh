package muxer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTmuxRegistryPositionAndCapabilities(t *testing.T) {
	t.Parallel()
	all := All()
	if len(all) == 0 {
		t.Fatal("All() returned empty registry")
	}
	last := all[len(all)-1]
	if last.Name() != "tmux" {
		t.Fatalf("last registered muxer = %q, want %q", last.Name(), "tmux")
	}
	if last.AttachCmd() != "tmux new -A -s tunn" {
		t.Errorf("AttachCmd() = %q, want %q", last.AttachCmd(), "tmux new -A -s tunn")
	}
	if last.ChildEnv() != nil {
		t.Errorf("ChildEnv() = %v, want nil", last.ChildEnv())
	}
	if last.SupportsAgentStatus() {
		t.Error("tmux SupportsAgentStatus() = true, want false")
	}
	var nilProvider *Provider
	if nilProvider.SupportsAgentStatus() {
		t.Error("nil Provider SupportsAgentStatus() = true, want false")
	}
	for _, p := range all[:len(all)-1] {
		if !p.SupportsAgentStatus() {
			t.Errorf("provider %q SupportsAgentStatus() = false, want true", p.Name())
		}
	}
	if _, ok := last.Muxer.(SizeQuerier); !ok {
		t.Error("tmuxMuxer does not implement SizeQuerier")
	}
	if _, ok := last.Muxer.(ScreenCapturer); !ok {
		t.Error("tmuxMuxer does not implement ScreenCapturer")
	}
	if _, ok := last.Muxer.(ANSIScreenCapturer); !ok {
		t.Error("tmuxMuxer does not implement ANSIScreenCapturer")
	}
	if _, ok := last.Muxer.(InputSender); !ok {
		t.Error("tmuxMuxer does not implement InputSender")
	}
}

func TestTmuxStripEnv(t *testing.T) {
	t.Parallel()
	m := tmuxMuxer{}
	for _, k := range []string{"TMUX", "TMUX_PANE", "TMUX_TMPDIR", "TMUX_PLUGIN_MANAGER_PATH"} {
		if !m.StripEnv(k) {
			t.Errorf("StripEnv(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"TMUXED", "PATH", "HOME", "TERM", "ZELLIJ"} {
		if m.StripEnv(k) {
			t.Errorf("StripEnv(%q) = true, want false", k)
		}
	}
}

func TestTmuxSessionAndServerArgs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		shell      string
		wantServer []string
		wantSess   string
	}{
		{shell: "tmux new -A -s tunn", wantSess: "tunn"},
		{shell: "tmux new-session -As work", wantSess: "work"},
		{shell: "tmux new-session -Aswork", wantSess: "work"},
		{shell: "tmux new-session -As=work", wantSess: "work"},
		{shell: "tmux new -n editor -s dev", wantSess: "dev"},
		{shell: "tmux new -c /tmp -A -s dev", wantSess: "dev"},
		{shell: "tmux attach -t dev", wantSess: "dev"},
		{shell: "tmux a -t=dev", wantSess: "dev"},
		{shell: "tmux attach-session -dt main", wantSess: "main"},
		{shell: "tmux at -tmain", wantSess: "main"},
		{shell: "tmux -L mysock new -A -s work", wantServer: []string{"-L", "mysock"}, wantSess: "work"},
		{shell: "tmux -Lmysock -u new -s work", wantServer: []string{"-L", "mysock"}, wantSess: "work"},
		{shell: "tmux -2uL=mysock new -A -s dev", wantServer: []string{"-L", "mysock"}, wantSess: "dev"},
		{shell: "tmux -S /tmp/tmux.sock attach -t dev", wantServer: []string{"-S", "/tmp/tmux.sock"}, wantSess: "dev"},
		{shell: "tmux -f /etc/tmux.conf new -s prod", wantSess: "prod"},
		{shell: "/opt/homebrew/bin/tmux new -A -s tunn", wantSess: "tunn"},
		{shell: "tmux -L isolated", wantServer: []string{"-L", "isolated"}, wantSess: ""},
		{shell: "tmux new -A -s", wantSess: ""},
		{shell: "tmux new -s -A", wantSess: ""},
		{shell: "tmux attach -t -d", wantSess: ""},
		{shell: "tmux new -A -- zsh -s nope", wantSess: ""},
		{shell: "tmux new -A zsh -s nope", wantSess: ""},
		{shell: "tmux -c echo -s nope", wantSess: ""},
		{shell: "tmux", wantSess: ""},
		{shell: "zellij attach -c tunn", wantSess: ""},
		{shell: "", wantSess: ""},
	}
	for _, tc := range cases {
		gotServer, gotSess := tmuxParseShell(tc.shell)
		if !slices.Equal(gotServer, tc.wantServer) {
			t.Errorf("tmuxParseShell(%q) serverArgs = %v, want %v", tc.shell, gotServer, tc.wantServer)
		}
		if gotSess != tc.wantSess {
			t.Errorf("tmuxParseShell(%q) session = %q, want %q", tc.shell, gotSess, tc.wantSess)
		}
	}
}

func TestTmuxTabsParseAndLabeling(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	other := t.TempDir()
	row := func(parts ...string) string {
		return strings.Join(parts, tmuxFieldSep)
	}
	raw := strings.Join([]string{
		// Plain shell with default hostname pane_title -> falls back to shell name.
		row("@0", "0", "bash", other, "bash", "1001", "120", "40", "workstation-a.local", "workstation-a"),
		// Auto-named coding agent with meaningful dynamic pane_title.
		row("@1", "1", "claude", work, "claude", "1002", "132", "42", "workstation-a.local", "✳ Fix auth bug"),
		// Auto-named coding agent with unset hostname pane_title -> harness display label.
		row("@2", "0", "codex", other, "codex", "1003", "80", "24", "workstation-a.local", "workstation-a.local"),
		// Explicitly renamed window -> keeps explicit window name, preserves agent app.
		row("@3", "0", "deploy", other, "pi", "1004", "100", "30", "workstation-a.local", "some title"),
		// Plain shell with explicit meaningful pane title (including embedded tab).
		row("@4", "0", "zsh", other, "-zsh", "1005", "90", "28", "workstation-a.local", "Run\tmigrations"),
		// Plain shell with user@host:<cwd> title -> strips noise, falls back to shell.
		row("@5", "0", "zsh", work, "zsh", "1006", "80", "24", "workstation-a.local", "dev@workstation-a:"+work),
	}, "\n") + "\n"

	tabs, cwd, err := tmuxTabsParseErr([]byte(raw))
	if err != nil {
		t.Fatalf("tmuxTabsParseErr err = %v", err)
	}
	if cwd != work {
		t.Fatalf("cwd = %q, want %q", cwd, work)
	}
	if len(tabs) != 6 {
		t.Fatalf("len(tabs) = %d, want 6: %+v", len(tabs), tabs)
	}

	want := []struct {
		id     string
		title  string
		app    string
		active bool
		cwd    string
	}{
		{id: "@0", title: "bash", app: "", active: false, cwd: other},
		{id: "@1", title: "Fix auth bug", app: "claude", active: true, cwd: work},
		{id: "@2", title: "Codex", app: "codex", active: false, cwd: other},
		{id: "@3", title: "deploy", app: "pi", active: false, cwd: other},
		{id: "@4", title: "Run migrations", app: "", active: false, cwd: other},
		{id: "@5", title: "zsh", app: "", active: false, cwd: work},
	}
	for i, w := range want {
		got := tabs[i]
		if got.ID != w.id || got.Title != w.title || got.App != w.app || got.Active != w.active || got.paneCwd != w.cwd {
			t.Errorf("tab %d = %+v, want %+v", i, got, w)
		}
		if got.Cols <= 0 || got.Rows <= 0 {
			t.Errorf("tab %d missing Cols/Rows: %dx%d", i, got.Cols, got.Rows)
		}
		if got.Status != nil {
			t.Errorf("tab %d Status = %+v, want nil", i, got.Status)
		}
		if got.Workspace != "" || got.WorkspaceLabel != "" {
			t.Errorf("tab %d Workspace/Label = %q/%q, want empty", i, got.Workspace, got.WorkspaceLabel)
		}
		if got.Foreground == nil || got.Foreground.PID != 1001+i || got.Foreground.Name == "" || got.Foreground.Cwd != w.cwd {
			t.Errorf("tab %d Foreground = %+v, want PID=%d Cwd=%q", i, got.Foreground, 1001+i, w.cwd)
		}
	}

	// Empty output yields zero tabs and no error.
	if empty, ecwd, err := tmuxTabsParseErr([]byte(" \n")); err != nil || len(empty) != 0 || ecwd != "" {
		t.Errorf("empty output = (%+v, %q, %v), want (nil, \"\", nil)", empty, ecwd, err)
	}
	// Non-empty malformed output returns an error.
	if bad, _, err := tmuxTabsParseErr([]byte("not-delimited-output\n")); err == nil || len(bad) != 0 {
		t.Errorf("malformed output = (%+v, %v), want (nil, err)", bad, err)
	}
}

func TestTmuxTabsEnrichesCwdViaWrapper(t *testing.T) {
	work := t.TempDir()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "tmux" {
			t.Fatalf("unexpected binary %q", name)
		}
		wantArgs := []string{"list-windows", "-t", "tunn", "-F", tmuxTabFormat}
		if !slices.Equal(args, wantArgs) {
			t.Errorf("args = %q, want %q", args, wantArgs)
		}
		return []byte(strings.Join([]string{"@0", "1", "zsh", work, "zsh", "4242", "120", "36", "box", "box"}, tmuxFieldSep) + "\n"), nil
	})
	tabs, cwd, err := Tabs(context.Background(), tmuxMuxer{}, Query{Shell: "tmux new -A -s tunn", NeedCwd: true})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if cwd != work {
		t.Errorf("cwd = %q, want %q", cwd, work)
	}
	if len(tabs) != 1 || tabs[0].ID != "@0" || tabs[0].Status != nil || tabs[0].Cwd == "" || tabs[0].CwdLabel == "" {
		t.Errorf("tabs = %+v", tabs)
	}
}

func TestTmuxActionsAndArgvPreservation(t *testing.T) {
	work := t.TempDir()
	var ran [][]string
	record := func(_ context.Context, name string, args ...string) ([]byte, error) {
		argv := append([]string{name}, args...)
		ran = append(ran, argv)
		return nil, nil
	}
	withRun(t, record)
	prevDir := runContextDir
	runContextDir = func(ctx context.Context, _ string, name string, args ...string) ([]byte, error) {
		return record(ctx, name, args...)
	}
	t.Cleanup(func() { runContextDir = prevDir })

	ctx := context.Background()
	named := Query{Shell: "tmux new -A -s work"}
	bare := Query{Shell: "tmux"}
	sock := Query{Shell: "tmux -L iso new -A -s lab"}

	cases := []struct {
		q    Query
		req  TabRequest
		want []string
	}{
		{
			q:    named,
			req:  TabRequest{Action: "select", ID: "@2"},
			want: []string{"tmux", "select-window", "-t", "@2"},
		},
		{
			q:    named,
			req:  TabRequest{Action: "new"},
			want: []string{"tmux", "new-window", "-P", "-F", "#{window_id}", "-t", "work"},
		},
		{
			q:    named,
			req:  TabRequest{Action: "new", Cwd: work},
			want: []string{"tmux", "new-window", "-P", "-F", "#{window_id}", "-t", "work", "-c", work},
		},
		{
			q:    named,
			req:  TabRequest{Action: "new", Harness: "claude"},
			want: []string{"tmux", "new-window", "-P", "-F", "#{window_id}", "-t", "work", "--", "claude"},
		},
		{
			q:    named,
			req:  TabRequest{Action: "new", Cwd: work, Harness: "claude", Prompt: "Fix the auth bug; don't break tests"},
			want: []string{"tmux", "new-window", "-P", "-F", "#{window_id}", "-t", "work", "-c", work, "--", "claude", "--", "Fix the auth bug; don't break tests"},
		},
		{
			q:    named,
			req:  TabRequest{Action: "new", Harness: "antigravity", Prompt: "Review PR #42"},
			want: []string{"tmux", "new-window", "-P", "-F", "#{window_id}", "-t", "work", "--", "agy", "--prompt-interactive", "Review PR #42"},
		},
		{
			q:    named,
			req:  TabRequest{Action: "close", ID: "@2"},
			want: []string{"tmux", "kill-window", "-t", "@2"},
		},
		{
			q:    bare,
			req:  TabRequest{Action: "new", Cwd: work},
			want: []string{"tmux", "new-window", "-P", "-F", "#{window_id}", "-c", work},
		},
		{
			q:    sock,
			req:  TabRequest{Action: "new", Harness: "codex"},
			want: []string{"tmux", "-L", "iso", "new-window", "-P", "-F", "#{window_id}", "-t", "lab", "--", "codex"},
		},
		{
			q:    sock,
			req:  TabRequest{Action: "select", ID: "@5"},
			want: []string{"tmux", "-L", "iso", "select-window", "-t", "@5"},
		},
		{
			q:    sock,
			req:  TabRequest{Action: "close", ID: "@5"},
			want: []string{"tmux", "-L", "iso", "kill-window", "-t", "@5"},
		},
	}

	for i, tc := range cases {
		ran = nil
		if _, err := DoTabAction(ctx, tc.q, tc.req); err != nil {
			t.Fatalf("case %d (%+v): err = %v", i, tc.req, err)
		}
		if len(ran) != 1 || !slices.Equal(ran[0], tc.want) {
			t.Errorf("case %d: ran = %q, want [%q]", i, ran, tc.want)
		}
	}
}

func TestTmuxRejectsInvalidIDsAndHarnessWithoutSubprocess(t *testing.T) {
	forbidSubprocess(t)
	ctx := context.Background()
	q := Query{Shell: "tmux new -A -s tunn"}

	for _, badID := range []string{"", "   ", "-t", "--help", "@1 extra", "@1\n@2"} {
		if _, err := (tmuxMuxer{}).SelectTab(ctx, q, badID); err == nil {
			t.Errorf("SelectTab(%q) succeeded, want error", badID)
		}
		if _, err := (tmuxMuxer{}).CloseTab(ctx, q, badID); err == nil {
			t.Errorf("CloseTab(%q) succeeded, want error", badID)
		}
		if _, err := (tmuxMuxer{}).CaptureScreen(ctx, q, badID); err == nil {
			t.Errorf("CaptureScreen(%q) succeeded, want error", badID)
		}
	}
	if _, err := DoTabAction(ctx, q, TabRequest{Action: "new", Harness: "bogus"}); err == nil {
		t.Error("DoTabAction accepted unknown harness")
	}
	if _, err := DoTabAction(ctx, q, TabRequest{Action: "new", Prompt: "orphan prompt"}); err == nil {
		t.Error("DoTabAction accepted prompt without harness")
	}
}

func TestTmuxCurrentSize(t *testing.T) {
	var ran [][]string
	var reply []byte
	var replyErr error
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, append([]string{name}, args...))
		return reply, replyErr
	})

	ctx := context.Background()
	reply = []byte("132 42\n")
	cols, rows := (tmuxMuxer{}).CurrentSize(ctx, Query{Shell: "tmux new -A -s tunn"})
	if cols != 132 || rows != 42 {
		t.Fatalf("CurrentSize = (%d, %d), want (132, 42)", cols, rows)
	}
	wantNamed := []string{"tmux", "display-message", "-p", "-t", "tunn", "#{window_width} #{window_height}"}
	if len(ran) != 1 || !slices.Equal(ran[0], wantNamed) {
		t.Errorf("ran = %q, want [%q]", ran, wantNamed)
	}

	ran = nil
	cols, rows = (tmuxMuxer{}).CurrentSize(ctx, Query{Shell: "tmux"})
	if cols != 132 || rows != 42 {
		t.Fatalf("bare CurrentSize = (%d, %d), want (132, 42)", cols, rows)
	}
	wantBare := []string{"tmux", "display-message", "-p", "#{window_width} #{window_height}"}
	if len(ran) != 1 || !slices.Equal(ran[0], wantBare) {
		t.Errorf("bare ran = %q, want [%q]", ran, wantBare)
	}

	for _, bad := range []string{"", "80", "0 24", "-1 24", "abc def"} {
		reply = []byte(bad)
		if c, r := (tmuxMuxer{}).CurrentSize(ctx, Query{Shell: "tmux"}); c != 0 || r != 0 {
			t.Errorf("CurrentSize(%q) = (%d, %d), want (0, 0)", bad, c, r)
		}
	}

	replyErr = errors.New("no server running")
	if c, r := (tmuxMuxer{}).CurrentSize(ctx, Query{Shell: "tmux"}); c != 0 || r != 0 {
		t.Errorf("CurrentSize(err) = (%d, %d), want (0, 0)", c, r)
	}
}

func TestTmuxCaptureScreen(t *testing.T) {
	var ran [][]string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, append([]string{name}, args...))
		return []byte("hello from tmux pane\n$ \n"), nil
	})
	got, err := (tmuxMuxer{}).CaptureScreen(context.Background(), Query{Shell: "tmux -L iso new -A -s tunn"}, "@3")
	if err != nil {
		t.Fatalf("CaptureScreen err = %v", err)
	}
	if got != "hello from tmux pane\n$ \n" {
		t.Errorf("CaptureScreen = %q", got)
	}
	want := []string{"tmux", "-L", "iso", "capture-pane", "-p", "-t", "@3"}
	if len(ran) != 1 || !slices.Equal(ran[0], want) {
		t.Errorf("ran = %q, want [%q]", ran, want)
	}

	ran = nil
	gotANSI, isANSI, err := CaptureScreenWithOptions(context.Background(), tmuxMuxer{}, Query{Shell: "tmux -L iso new -A -s tunn"}, "@3", CaptureScreenOpts{ANSI: true})
	if err != nil || !isANSI || gotANSI != "hello from tmux pane\n$ \n" {
		t.Fatalf("CaptureScreenWithOptions(ANSI=true) = (%q, %v, %v)", gotANSI, isANSI, err)
	}
	wantANSI := []string{"tmux", "-L", "iso", "capture-pane", "-p", "-e", "-t", "@3"}
	if len(ran) != 1 || !slices.Equal(ran[0], wantANSI) {
		t.Errorf("ANSI ran = %q, want [%q]", ran, wantANSI)
	}
}

func TestTmuxSendInputSafetyAndKeyMapping(t *testing.T) {
	var ran [][]string
	prevDir := runContextDir
	runContextDir = func(_ context.Context, _ string, name string, args ...string) ([]byte, error) {
		ran = append(ran, append([]string{name}, args...))
		return nil, nil
	}
	t.Cleanup(func() { runContextDir = prevDir })

	ctx := context.Background()
	q := Query{Shell: "tmux -L iso new -A -s tunn"}

	// Literal text with leading dashes, semicolons, and tmux key names must use -l and --.
	if err := SendInput(ctx, tmuxMuxer{}, q, "@7", InputRequest{
		Interrupt: true,
		Text:      "-l Enter; kill-server",
		Keys: []string{
			"Enter", "Escape", "Up", "Down", "Left", "Right",
			"Tab", "Backspace", "Space", "Ctrl-C", "Ctrl-D", "Ctrl-U", "Ctrl-K",
		},
		Submit: true,
	}); err != nil {
		t.Fatalf("SendInput err = %v", err)
	}
	want := [][]string{
		{"tmux", "-L", "iso", "send-keys", "-t", "@7", "C-c"},
		{"tmux", "-L", "iso", "send-keys", "-l", "-t", "@7", "--", "-l Enter; kill-server"},
		{
			"tmux", "-L", "iso", "send-keys", "-t", "@7",
			"Enter", "Escape", "Up", "Down", "Left", "Right",
			"Tab", "BSpace", "Space", "C-c", "C-d", "C-u", "C-k",
		},
		{"tmux", "-L", "iso", "send-keys", "-t", "@7", "Enter"},
	}
	if len(ran) != len(want) {
		t.Fatalf("ran %d commands (%q), want %d (%q)", len(ran), ran, len(want), want)
	}
	for i := range want {
		if !slices.Equal(ran[i], want[i]) {
			t.Errorf("cmd[%d] = %q, want %q", i, ran[i], want[i])
		}
	}

	// Invalid key and invalid window ID must fail before spawning tmux.
	ran = nil
	if err := SendInput(ctx, tmuxMuxer{}, q, "@7", InputRequest{Keys: []string{"C-c; kill-server"}}); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("invalid key err = %v, want ErrInvalidKey", err)
	}
	if err := SendInput(ctx, tmuxMuxer{}, q, "-bad", InputRequest{Text: "hi"}); err == nil {
		t.Fatal("invalid window id succeeded, want error")
	}
	if len(ran) != 0 {
		t.Fatalf("invalid input spawned tmux: %q", ran)
	}
}

func TestTmuxLiveSmoke(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux live smoke test is Unix-only")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed on PATH")
	}

	// Clear any inherited tmux nesting env so the isolated server is independent.
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	// Install a fake `claude` launcher on PATH before starting the isolated tmux
	// server so we can verify real tmux preserves harness argv + spaced prompts.
	fakeBin := t.TempDir()
	fakeClaude := filepath.Join(fakeBin, "claude")
	script := "#!/bin/sh\nprintf 'HARNESS_OK:%s:%s\\n' \"$1\" \"$2\"\nsleep 30\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	dir1, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir2, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sock := fmt.Sprintf("tunn-smoke-%d-%d", os.Getpid(), time.Now().UnixNano()%1_000_000)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	start := exec.CommandContext(ctx, "tmux", "-L", sock, "-f", "/dev/null",
		"new-session", "-d", "-s", "tunn", "-x", "100", "-y", "30", "-c", dir1, "sh")
	if out, err := start.CombinedOutput(); err != nil {
		t.Fatalf("start isolated tmux server: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("tmux", "-L", sock, "kill-server").Run()
	})

	m := tmuxMuxer{}
	q := Query{Shell: fmt.Sprintf("tmux -L %s new -A -s tunn", sock), NeedCwd: true}

	// tmux <= 3.6a calls chdir() in the pane child after forkpty() (and on
	// systemd-enabled builds such as Ubuntu 26.04's tmux 3.6a, completes
	// systemd cgroup setup before chdir; see tmux/tmux#4719), so an immediate
	// #{pane_current_path} query can briefly observe the tmux server's cwd.
	waitTabsCwd := func(label, wantDir string) []Tab {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			tabs, cwd, err := Tabs(ctx, m, q)
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			if gotCwd, _ := filepath.EvalSymlinks(cwd); gotCwd == wantDir {
				return tabs
			}
			if time.Now().After(deadline) {
				gotCwd, _ := filepath.EvalSymlinks(cwd)
				t.Errorf("%s: cwd = %q (resolved %q), want %q", label, cwd, gotCwd, wantDir)
				return tabs
			}
			time.Sleep(25 * time.Millisecond)
		}
	}

	// 1. Initial Tabs + CurrentSize.
	tabs := waitTabsCwd("initial Tabs", dir1)
	if len(tabs) != 1 || !strings.HasPrefix(tabs[0].ID, "@") || !tabs[0].Active || tabs[0].Status != nil {
		t.Fatalf("initial tabs = %+v, want 1 active status-nil tab with @id", tabs)
	}
	if cols, rows := m.CurrentSize(ctx, q); cols != 100 || rows != 30 {
		t.Errorf("CurrentSize = (%d, %d), want (100, 30)", cols, rows)
	}
	win0 := tabs[0].ID

	// 2. NewTab (plain shell in dir2).
	if _, err := m.NewTab(ctx, q, NewTabOpts{Cwd: dir2}); err != nil {
		t.Fatalf("NewTab plain: %v", err)
	}
	tabs = waitTabsCwd("Tabs after plain NewTab", dir2)
	if len(tabs) != 2 || tabs[0].ID != win0 || tabs[0].Active || !tabs[1].Active {
		t.Fatalf("tabs after plain NewTab = %+v", tabs)
	}
	win1 := tabs[1].ID

	// 3. NewTab with harness + prompt containing spaces (verifies real tmux argv preservation).
	if _, err := m.NewTab(ctx, q, NewTabOpts{Cwd: dir2, Harness: "claude", Prompt: "hello world with spaces"}); err != nil {
		t.Fatalf("NewTab harness: %v", err)
	}
	tabs, _, err = Tabs(ctx, m, q)
	if err != nil {
		t.Fatalf("Tabs after harness NewTab: %v", err)
	}
	if len(tabs) != 3 {
		t.Fatalf("len(tabs) after harness NewTab = %d, want 3: %+v", len(tabs), tabs)
	}
	win2 := tabs[2].ID
	for _, tb := range tabs {
		if tb.Status != nil {
			t.Errorf("tab %s unexpectedly has non-nil Status: %+v", tb.ID, tb.Status)
		}
	}

	// CaptureScreen on win2 should observe the exact unmangled prompt argument.
	deadline := time.Now().Add(3 * time.Second)
	var captured string
	for {
		captured, err = m.CaptureScreen(ctx, q, win2)
		if err == nil && strings.Contains(captured, "HARNESS_OK:--:hello world with spaces") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("CaptureScreen(%s) never observed harness output (err=%v):\n%s", win2, err, captured)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 4. SelectTab back to win0.
	if _, err := m.SelectTab(ctx, q, win0); err != nil {
		t.Fatalf("SelectTab(%s): %v", win0, err)
	}
	tabs, _, err = Tabs(ctx, m, q)
	if err != nil {
		t.Fatalf("Tabs after SelectTab: %v", err)
	}
	if len(tabs) != 3 || !tabs[0].Active || tabs[1].Active || tabs[2].Active {
		t.Fatalf("tabs after SelectTab(%s) = %+v", win0, tabs)
	}

	// 5. CloseTab on win2 and win1, leaving only win0.
	for _, id := range []string{win2, win1} {
		if _, err := m.CloseTab(ctx, q, id); err != nil {
			t.Fatalf("CloseTab(%s): %v", id, err)
		}
	}
	tabs, _, err = Tabs(ctx, m, q)
	if err != nil {
		t.Fatalf("Tabs after CloseTab: %v", err)
	}
	if len(tabs) != 1 || tabs[0].ID != win0 || !tabs[0].Active {
		t.Fatalf("final tabs = %+v, want only %s active", tabs, win0)
	}
}
