package muxer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
)

func TestResolveTabTitlePipeline(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "dev")
	repo := filepath.Join(home, "projects", "api")

	cases := []struct {
		name string
		in   tabLabelInput
		want string
	}{
		{
			name: "explicit name beats status title and terminal title",
			in: tabLabelInput{
				ExplicitName:  "deploy",
				StatusTitle:   "Refactor auth",
				TerminalTitle: "Fix login",
				GroupName:     "backend",
				Agent:         "claude",
				Foreground:    "claude",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "1",
			},
			want: "deploy",
		},
		{
			name: "status title beats terminal title and group name",
			in: tabLabelInput{
				StatusTitle:   "⠐ Refactor auth | api",
				TerminalTitle: "Fix login",
				GroupName:     "backend",
				Agent:         "claude",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "Refactor auth",
		},
		{
			name: "status title is used even when terminal title is stale",
			in: tabLabelInput{
				StatusTitle:        "Migrate schema",
				TerminalTitle:      "dev@workstation-a: ~",
				TerminalTitleStale: true,
				Agent:              "codex",
				Cwd:                repo,
				HomeDir:            home,
				Fallback:           "shell",
			},
			want: "Migrate schema",
		},
		{
			name: "generic status title falls through to terminal title",
			in: tabLabelInput{
				StatusTitle:   "Claude Code",
				TerminalTitle: "Fix login race",
				Agent:         "claude",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "Fix login race",
		},
		{
			name: "folder or home status title falls through to group name",
			in: tabLabelInput{
				StatusTitle: "~/projects/api",
				GroupName:   "backend",
				Cwd:         repo,
				HomeDir:     home,
				Fallback:    "shell",
			},
			want: "backend",
		},
		{
			name: "strips Claude sparkle and Braille spinner prefixes",
			in: tabLabelInput{
				TerminalTitle: "⠐ Fix login race",
				Agent:         "claude",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "Fix login race",
		},
		{
			name: "strips lone Claude idle sparkle and falls back to canonical harness",
			in: tabLabelInput{
				TerminalTitle: "✳",
				Agent:         "claude",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "Claude Code",
		},
		{
			name: "strips Pi glyph and spinner prefix",
			in: tabLabelInput{
				TerminalTitle: "π ⠋ Fix build",
				Agent:         "pi",
				DisplayAgent:  "π",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "Fix build",
		},
		{
			name: "strips Codex trailing folder separator",
			in: tabLabelInput{
				TerminalTitle: "Refactor auth | api",
				Foreground:    "codex",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "Refactor auth",
		},
		{
			name: "strips generic trailing dash folder matching cwd",
			in: tabLabelInput{
				TerminalTitle: "Review PR - api",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "Review PR",
		},
		{
			name: "drops shell user@host home title and resolves canonical agent",
			in: tabLabelInput{
				TerminalTitle: "dev@workstation-a: ~",
				Agent:         "antigravity",
				Foreground:    "agy",
				Shell:         "bash",
				Cwd:           home,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "Antigravity",
		},
		{
			name: "drops explicit absolute home directory title",
			in: tabLabelInput{
				TerminalTitle: "dev@workstation-a: " + home,
				Foreground:    "bash",
				Shell:         "bash",
				Cwd:           home,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "bash",
		},
		{
			name: "drops shell user@host cwd path title when it restates cwd",
			in: tabLabelInput{
				TerminalTitle: "dev@workstation-a: ~/projects/api",
				Foreground:    "zsh",
				Shell:         "zsh",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "zsh",
		},
		{
			name: "stale terminal title is skipped even if non-path",
			in: tabLabelInput{
				TerminalTitle:      "old prompt label",
				TerminalTitleStale: true,
				Agent:              "antigravity",
				Foreground:         "agy",
				Shell:              "bash",
				Cwd:                home,
				HomeDir:            home,
				Fallback:           "shell",
			},
			want: "Antigravity",
		},
		{
			name: "generic agent and folder title yields to canonical harness",
			in: tabLabelInput{
				TerminalTitle: "π - api",
				Agent:         "pi",
				DisplayAgent:  "π",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "Pi",
		},
		{
			name: "bare agent command line yields to canonical harness",
			in: tabLabelInput{
				TerminalTitle: "/usr/local/bin/claude --resume",
				Foreground:    "claude",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "Claude Code",
		},
		{
			name: "meaningful editor command title with filename is preserved",
			in: tabLabelInput{
				TerminalTitle: "vim main.go",
				Foreground:    "vim",
				Shell:         "bash",
				Cwd:           repo,
				HomeDir:       home,
				Fallback:      "shell",
			},
			want: "vim main.go",
		},
		{
			name: "non-shell foreground process wins over shell when title is empty",
			in: tabLabelInput{
				Foreground: "nvim",
				Shell:      "zsh",
				Cwd:        repo,
				HomeDir:    home,
				Fallback:   "shell",
			},
			want: "nvim",
		},
		{
			name: "unregistered non-shell OSC 7501 app wins over generic foreground",
			in: tabLabelInput{
				Agent:      "aider",
				Foreground: "python3",
				Shell:      "bash",
				Cwd:        repo,
				HomeDir:    home,
				Fallback:   "shell",
			},
			want: "aider",
		},
		{
			name: "herdr SkipProcessFallback preserves numbered tab fallback",
			in: tabLabelInput{
				TerminalTitle:       "dev@workstation-a: ~",
				Agent:               "antigravity",
				Foreground:          "agy",
				Cwd:                 home,
				HomeDir:             home,
				SkipProcessFallback: true,
				Fallback:            "2",
			},
			want: "2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveTabTitle(tc.in); got != tc.want {
				t.Errorf("resolveTabTitle = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveTabApp(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   tabLabelInput
		want string
	}{
		{
			name: "registered harness from agent alias",
			in:   tabLabelInput{Agent: "claude-code", Foreground: "node", Shell: "bash"},
			want: "claude",
		},
		{
			name: "registered harness from foreground when agent empty",
			in:   tabLabelInput{Foreground: "agy", Shell: "bash"},
			want: "antigravity",
		},
		{
			name: "registered harness from shell",
			in:   tabLabelInput{Shell: "codex"},
			want: "codex",
		},
		{
			name: "opencode and pi aliases",
			in:   tabLabelInput{Agent: "pi-coding-agent"},
			want: "pi",
		},
		{
			name: "opencode alias",
			in:   tabLabelInput{Foreground: "open-code"},
			want: "opencode",
		},
		{
			name: "explicit non-shell osc 7501 app passes through lowercased",
			in:   tabLabelInput{Agent: "Aider", Foreground: "python3", Shell: "bash"},
			want: "aider",
		},
		{
			name: "shell agent name is ignored",
			in:   tabLabelInput{Agent: "bash", Foreground: "bash", Shell: "bash"},
			want: "",
		},
		{
			name: "plain shell with non-agent foreground returns empty",
			in:   tabLabelInput{Foreground: "nvim", Shell: "zsh"},
			want: "",
		},
		{
			name: "empty input returns empty",
			in:   tabLabelInput{},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveTabApp(tc.in); got != tc.want {
				t.Errorf("resolveTabApp = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRexTitleStaleness(t *testing.T) {
	t.Parallel()
	// Shell (pid 100) wrote the title before launching agy (pid 200) -> stale.
	shellToAgent := rexSnapshotBlock{
		BlockID:    "block:1",
		Label:      "shell",
		Title:      "custom shell prompt",
		TitleOwner: &rexTitleOwner{PID: 100, Name: "bash"},
		Child:      &rexSnapshotProcess{PID: 100, Name: "bash", Argv0: "-bash"},
		Foreground: &rexSnapshotProcess{PID: 200, Name: "agy", Argv0: "agy"},
	}
	if !rexTitleIsStale(shellToAgent) {
		t.Fatalf("expected shell-owned title to be stale when agy is foreground")
	}
	if got := rexBlockTitle(shellToAgent); got != "Antigravity" {
		t.Errorf("shell->agy title = %q, want Antigravity", got)
	}

	// Agent (pid 200) wrote a task title, then spawned a tool subprocess (pid 300) -> NOT stale.
	agentToSubproc := rexSnapshotBlock{
		BlockID:    "block:2",
		Label:      "shell",
		Title:      "Fix auth race",
		TitleOwner: &rexTitleOwner{PID: 200, Name: "claude"},
		Child:      &rexSnapshotProcess{PID: 100, Name: "bash", Argv0: "-bash"},
		Foreground: &rexSnapshotProcess{PID: 300, Name: "go", Argv0: "go"},
	}
	if rexTitleIsStale(agentToSubproc) {
		t.Fatalf("expected agent-owned title not to be marked stale during tool subprocess")
	}
	if got := rexBlockTitle(agentToSubproc); got != "Fix auth race" {
		t.Errorf("agent->subproc title = %q, want Fix auth race", got)
	}
}

// TestCrossMuxerLabelSimulation drives all five muxers through Tabs across
// a shared matrix of realistic terminal states (agent launched from bash in ~,
// direct agent launch in ~, plain shell in a project folder, Codex/Claude task
// titles with chrome, generic agent titles, and explicit user renames).
func TestCrossMuxerLabelSimulation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "dev")
	repo := filepath.Join(home, "projects", "tunn.sh")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	resetTabStatusMemory()
	t.Cleanup(resetTabStatusMemory)
	ctx := context.Background()

	type wantTab struct {
		wsLabel  string
		cwdLabel string
		app      string
		title    string
	}
	check := func(t *testing.T, muxName string, got []Tab, want []wantTab) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: len(tabs) = %d, want %d: %+v", muxName, len(got), len(want), got)
		}
		for i := range want {
			if got[i].WorkspaceLabel != want[i].wsLabel ||
				got[i].CwdLabel != want[i].cwdLabel ||
				got[i].App != want[i].app ||
				got[i].Title != want[i].title {
				t.Errorf("%s tab[%d] = (wsLabel=%q, cwdLabel=%q, app=%q, title=%q), want (wsLabel=%q, cwdLabel=%q, app=%q, title=%q)",
					muxName, i, got[i].WorkspaceLabel, got[i].CwdLabel, got[i].App, got[i].Title,
					want[i].wsLabel, want[i].cwdLabel, want[i].app, want[i].title)
			}
		}
	}

	t.Run("rex", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:sim",
			Blocks: []*muxertest.FakeRexBlock{
				{
					BlockID:     "b1",
					Label:       "shell",
					WindowLabel: "Window 11111111",
					Title:       "dev@workstation-a: ~",
					TitleOwner:  &rexTitleOwner{PID: 10, Name: "bash"},
					Child:       &rexSnapshotProcess{PID: 10, Name: "bash", Argv0: "-bash", Cwd: home},
					Foreground:  &rexSnapshotProcess{PID: 20, Name: "agy", Argv0: "agy", Cwd: home},
					Records: []map[string]any{{
						"state":         "working",
						"app":           "antigravity",
						"effective_app": "antigravity",
						"msg":           "private task detail must not become title",
					}},
				},
				{
					BlockID:     "b2",
					Label:       "shell",
					WindowLabel: "Window 22222222",
					Child:       &rexSnapshotProcess{PID: 30, Name: "agy", Argv0: "agy", Cwd: home},
					Foreground:  &rexSnapshotProcess{PID: 30, Name: "agy", Argv0: "agy", Cwd: home},
				},
				{
					BlockID:     "b3",
					Label:       "shell",
					WindowLabel: "Window 33333333",
					Title:       "dev@workstation-a: ~/projects/tunn.sh",
					TitleOwner:  &rexTitleOwner{PID: 40, Name: "bash"},
					Child:       &rexSnapshotProcess{PID: 40, Name: "bash", Argv0: "-bash", Cwd: repo},
					Foreground:  &rexSnapshotProcess{PID: 40, Name: "bash", Argv0: "-bash", Cwd: repo},
				},
				{
					BlockID:     "b4",
					Label:       "shell",
					WindowLabel: "Window 44444444",
					Title:       "Fix auth | tunn.sh",
					Foreground:  &rexSnapshotProcess{PID: 50, Name: "codex", Argv0: "codex", Cwd: repo},
				},
				{
					BlockID:     "b5",
					Label:       "shell",
					WindowLabel: "Window 55555555",
					Title:       "⠐ Fix login",
					Foreground:  &rexSnapshotProcess{PID: 60, Name: "claude", Argv0: "claude", Cwd: repo},
				},
				{
					BlockID:     "b6",
					Label:       "shell",
					WindowLabel: "Window 66666666",
					Title:       "π - tunn.sh",
					Foreground:  &rexSnapshotProcess{PID: 70, Name: "pi", Argv0: "pi", Cwd: repo},
				},
				{
					BlockID:     "b7",
					Label:       "deploy",
					WindowLabel: "Window 77777777",
					Title:       "dev@workstation-a: ~/projects/tunn.sh",
					Foreground:  &rexSnapshotProcess{PID: 80, Name: "bash", Argv0: "-bash", Cwd: repo},
				},
			},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		tabs, _, err := Tabs(ctx, rexMuxer{}, Query{})
		if err != nil {
			t.Fatalf("rex Tabs: %v", err)
		}
		check(t, "rex", tabs, []wantTab{
			{wsLabel: "", cwdLabel: "~", app: "antigravity", title: "Antigravity"},
			{wsLabel: "", cwdLabel: "~", app: "antigravity", title: "Antigravity"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "", title: "bash"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "codex", title: "Fix auth"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "claude", title: "Fix login"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "pi", title: "Pi"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "", title: "deploy"},
		})
	})

	t.Run("hc", func(t *testing.T) {
		sp := map[string]string{"herdr.space": "sp1"}
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", State: "live", Title: "dev@workstation-a: ~", Agent: "agy", Cwd: home, Labels: sp, Status: &muxertest.HCStatus{State: "working"}},
			muxertest.HCTerminal{Address: "t2", State: "live", Agent: "agy", Cwd: home, Labels: sp, Status: &muxertest.HCStatus{State: "working"}},
			muxertest.HCTerminal{Address: "t3", State: "live", Title: "dev@workstation-a: ~/projects/tunn.sh", Agent: "bash", Cwd: repo, Labels: sp},
			muxertest.HCTerminal{Address: "t4", State: "live", Title: "Fix auth | tunn.sh", Agent: "codex", Cwd: repo, Labels: sp, Status: &muxertest.HCStatus{State: "working"}},
			muxertest.HCTerminal{Address: "t5", State: "live", Title: "⠐ Fix login", Agent: "claude", Cwd: repo, Labels: sp, Status: &muxertest.HCStatus{State: "working"}},
			muxertest.HCTerminal{Address: "t6", State: "live", Title: "π - tunn.sh", Agent: "pi", Cwd: repo, Labels: sp, Status: &muxertest.HCStatus{State: "working"}},
			muxertest.HCTerminal{Address: "t7", State: "live", Name: "deploy", Title: "dev@workstation-a: ~/projects/tunn.sh", Agent: "bash", Cwd: repo, Labels: sp},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})

		tabs, _, err := Tabs(ctx, hcMuxer{}, Query{})
		if err != nil {
			t.Fatalf("hc Tabs: %v", err)
		}
		// Unnamed Herdr.app space takes its label from its first live terminal's
		// cwd ("~"); CwdLabel is populated when a tab's folder differs from "~".
		check(t, "hc", tabs, []wantTab{
			{wsLabel: "~", cwdLabel: "", app: "antigravity", title: "Antigravity"},
			{wsLabel: "~", cwdLabel: "", app: "antigravity", title: "Antigravity"},
			{wsLabel: "~", cwdLabel: "tunn.sh", app: "", title: "bash"},
			{wsLabel: "~", cwdLabel: "tunn.sh", app: "codex", title: "Fix auth"},
			{wsLabel: "~", cwdLabel: "tunn.sh", app: "claude", title: "Fix login"},
			{wsLabel: "~", cwdLabel: "tunn.sh", app: "pi", title: "Pi"},
			{wsLabel: "~", cwdLabel: "tunn.sh", app: "", title: "deploy"},
		})
	})

	t.Run("tuios", func(t *testing.T) {
		listPayload, err := json.Marshal(map[string]any{
			"shell": "bash",
			"windows": []tuiosWindow{
				{WindowID: "w1", DisplayName: "dev@workstation-a: ~", Title: "dev@workstation-a: ~", Workspace: 1, Cwd: home, AgentState: "needs_input"},
				{WindowID: "w2", DisplayName: "dev@workstation-a: ~/projects/tunn.sh", Title: "dev@workstation-a: ~/projects/tunn.sh", Workspace: 1, Cwd: repo, AgentState: "none"},
				{WindowID: "w3", DisplayName: "Fix auth | tunn.sh", Title: "Fix auth | tunn.sh", Workspace: 1, Cwd: repo, AgentState: "working"},
				{WindowID: "w4", DisplayName: "⠐ Fix login", Title: "⠐ Fix login", Workspace: 1, Cwd: repo, AgentState: "working"},
				{WindowID: "w5", CustomName: "deploy", DisplayName: "deploy", Title: "dev@workstation-a: ~/projects/tunn.sh", Workspace: 2, Cwd: repo, AgentState: "none"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) >= 1 && args[0] == "list-windows" {
				return listPayload, nil
			}
			if name == "tuios" && len(args) >= 1 && args[0] == "get-agent-state" {
				return []byte(`{"state":"needs_input","blocked_by":"approval","program_status":[{"state":"blocked","kind":"permission","app":"antigravity"}]}`), nil
			}
			return nil, errors.New("unexpected " + name)
		})

		tabs, _, err := Tabs(ctx, tuiosMuxer{}, Query{})
		if err != nil {
			t.Fatalf("tuios Tabs: %v", err)
		}
		// tuios preserves its native numeric Workspace with empty WorkspaceLabel
		// and populates CwdLabel from paneCwd.
		check(t, "tuios", tabs, []wantTab{
			{wsLabel: "", cwdLabel: "~", app: "antigravity", title: "Antigravity"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "", title: "bash"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "", title: "Fix auth"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "", title: "Fix login"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "", title: "deploy"},
		})
	})

	t.Run("herdr", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name != "herdr" || len(args) < 2 {
				return nil, errors.New("unexpected " + name)
			}
			switch args[0] + " " + args[1] {
			case "tab list":
				return []byte(`{"result":{"tabs":[` +
					`{"tab_id":"w1:t1","workspace_id":"w1","label":"1","number":1,"focused":true},` +
					`{"tab_id":"w1:t2","workspace_id":"w1","label":"2","number":2},` +
					`{"tab_id":"w1:t3","workspace_id":"w1","label":"3","number":3},` +
					`{"tab_id":"w1:t4","workspace_id":"w1","label":"4","number":4},` +
					`{"tab_id":"w1:t5","workspace_id":"w1","label":"deploy","number":5}]}}`), nil
			case "workspace list":
				return []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"tunn.sh"}]}}`), nil
			case "pane list":
				return json.Marshal(map[string]any{
					"result": map[string]any{
						"panes": []rawPaneStatus{
							{PaneID: "p1", TabID: "w1:t1", Agent: "antigravity", TerminalTitle: "dev@workstation-a: ~", Cwd: home, Focused: true},
							{PaneID: "p2", TabID: "w1:t2", Agent: "codex", TerminalTitle: "Fix auth | tunn.sh", Cwd: repo},
							{PaneID: "p3", TabID: "w1:t3", Agent: "claude", TerminalTitle: "⠐ Fix login", Cwd: repo},
							{PaneID: "p4", TabID: "w1:t4", Agent: "pi", DisplayAgent: "π", TerminalTitle: "π - tunn.sh", Cwd: repo},
							{PaneID: "p5", TabID: "w1:t5", TerminalTitle: "dev@workstation-a: ~/projects/tunn.sh", Cwd: repo},
						},
					},
				})
			}
			return nil, errors.New("unexpected herdr subcommand")
		})

		tabs, _, err := Tabs(ctx, herdrMuxer{}, Query{})
		if err != nil {
			t.Fatalf("herdr Tabs: %v", err)
		}
		// herdr keeps its native workspace label and bare tab-place fallback;
		// CwdLabel is populated only when the pane's folder differs from WorkspaceLabel.
		check(t, "herdr", tabs, []wantTab{
			{wsLabel: "tunn.sh", cwdLabel: "~", app: "antigravity", title: "1"},
			{wsLabel: "tunn.sh", cwdLabel: "", app: "codex", title: "Fix auth"},
			{wsLabel: "tunn.sh", cwdLabel: "", app: "claude", title: "Fix login"},
			{wsLabel: "tunn.sh", cwdLabel: "", app: "pi", title: "4"},
			{wsLabel: "tunn.sh", cwdLabel: "", app: "", title: "deploy"},
		})
	})

	t.Run("zellij", func(t *testing.T) {
		payload, err := json.Marshal([]zellijPane{
			{
				TabID: 1, TabName: "Tab #1", Focused: true, Cwd: home, PaneCommand: "/bin/bash",
				ProgramStatus: []zellijProgramStatus{{State: "Working", App: "antigravity"}},
			},
			{TabID: 2, TabName: "Tab #2", Cwd: repo, PaneCommand: "/bin/zsh"},
			{TabID: 3, TabName: "Tab #3", Cwd: repo, PaneCommand: "/usr/local/bin/codex --full-auto"},
			{TabID: 4, TabName: "deploy", Cwd: repo, PaneCommand: "/bin/bash"},
		})
		if err != nil {
			t.Fatal(err)
		}
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "zellij" {
				return payload, nil
			}
			return nil, errors.New("unexpected " + name)
		})

		tabs, _, err := Tabs(ctx, zellijMuxer{}, Query{})
		if err != nil {
			t.Fatalf("zellij Tabs: %v", err)
		}
		check(t, "zellij", tabs, []wantTab{
			{wsLabel: "", cwdLabel: "~", app: "antigravity", title: "Antigravity"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "", title: "zsh"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "codex", title: "Codex"},
			{wsLabel: "", cwdLabel: "tunn.sh", app: "", title: "deploy"},
		})
	})
}
