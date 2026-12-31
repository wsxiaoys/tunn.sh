package muxer

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
)

func withLookPath(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	prev := lookPath
	lookPath = fn
	t.Cleanup(func() { lookPath = prev })
}

func TestHarnessRegistryMatchesTunnCtrlContract(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../testdata/contracts/tunn_ctrl.json")
	if err != nil {
		t.Fatalf("read tunn_ctrl.json: %v", err)
	}
	var doc struct {
		Version   int           `json:"version"`
		Contract  string        `json:"contract"`
		Harnesses []HarnessInfo `json:"harnesses"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal tunn_ctrl.json: %v", err)
	}
	if doc.Version != 1 || doc.Contract != "tunn_ctrl" {
		t.Fatalf("unexpected contract header: version=%d contract=%q", doc.Version, doc.Contract)
	}
	got := CanonicalHarnesses()
	if !reflect.DeepEqual(got, doc.Harnesses) || len(got) != 5 {
		t.Fatalf("CanonicalHarnesses() = %+v, want 5 matching %+v", got, doc.Harnesses)
	}
	for _, h := range got {
		if label := harnessDisplayLabel(h.ID); label != h.Label {
			t.Errorf("harnessDisplayLabel(%q) = %q, want %q", h.ID, label, h.Label)
		}
		if argv, err := harnessCommand(h.ID, ""); err != nil || len(argv) != 1 {
			t.Errorf("harnessCommand(%q, %q) = (%v, %v), want 1-arg command", h.ID, "", argv, err)
		}
	}
}

func TestAvailableHarnesses(t *testing.T) {
	cases := []struct {
		name  string
		avail func(string) bool
		want  []HarnessInfo
	}{
		{
			name:  "all installed preserves registry order",
			avail: func(string) bool { return true },
			want: []HarnessInfo{
				{ID: "claude", Label: "Claude Code"},
				{ID: "antigravity", Label: "Antigravity"},
				{ID: "codex", Label: "Codex"},
				{ID: "opencode", Label: "OpenCode"},
				{ID: "pi", Label: "Pi"},
			},
		},
		{
			name:  "subset checks LaunchCmd including agy for antigravity",
			avail: func(file string) bool { return file == "agy" || file == "pi" },
			want: []HarnessInfo{
				{ID: "antigravity", Label: "Antigravity"},
				{ID: "pi", Label: "Pi"},
			},
		},
		{
			name:  "none installed returns nil",
			avail: func(string) bool { return false },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withLookPath(t, func(file string) (string, error) {
				if tc.avail(file) {
					return "/opt/bin/" + file, nil
				}
				return "", errors.New("not found")
			})
			if got := AvailableHarnesses(); !slices.Equal(got, tc.want) {
				t.Fatalf("AvailableHarnesses = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestHarnessCommandAllowlist(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in      string
		prompt  string
		want    []string
		wantErr bool
	}{
		{"", "", nil, false},
		{"", "   \t\n ", nil, false},
		{"", "fix the build", nil, true},
		{"claude", "", []string{"claude"}, false},
		{"claude", "   ", []string{"claude"}, false},
		{"antigravity", "", []string{"agy"}, false},
		{"codex", "", []string{"codex"}, false},
		{"opencode", "", []string{"opencode"}, false},
		{"pi", "", []string{"pi"}, false},
		{"claude", "  explain main.go  ", []string{"claude", "--", "explain main.go"}, false},
		{"antigravity", "explain main.go", []string{"agy", "--prompt-interactive=explain main.go"}, false},
		{"codex", "explain main.go", []string{"codex", "--", "explain main.go"}, false},
		{"opencode", "explain main.go", []string{"opencode", "--prompt=explain main.go"}, false},
		{"pi", "explain main.go", []string{"pi", "--", "explain main.go"}, false},
		{"claude", "--help", []string{"claude", "--", "--help"}, false},
		{"antigravity", "--help", []string{"agy", "--prompt-interactive=--help"}, false},
		{"antigravity", "-v it's \"quoted\"\nline two", []string{"agy", "--prompt-interactive=-v it's \"quoted\"\nline two"}, false},
		{"antigravity", "a=b c\nd", []string{"agy", "--prompt-interactive=a=b c\nd"}, false},
		{"codex", "line 1\nline 2", []string{"codex", "--", "line 1\nline 2"}, false},
		{"opencode", "--help", []string{"opencode", "--prompt=--help"}, false},
		{"opencode", "-p 'hello'", []string{"opencode", "--prompt=-p 'hello'"}, false},
		{"pi", "--model foo", []string{"pi", "--", "--model foo"}, false},
		{"claude", "bad\x00prompt", nil, true},
		{"opencode", "\x00", nil, true},
		{"", " \x00 ", nil, true},
		{"agy", "", nil, true},
		{"claude-code", "", nil, true},
		{"cursor", "", nil, true},
		{"sh -c id", "", nil, true},
		{"cursor", "hello", nil, true},
	}
	for _, tc := range cases {
		got, err := harnessCommand(tc.in, tc.prompt)
		if (err != nil) != tc.wantErr {
			t.Errorf("harnessCommand(%q, %q) err = %v, wantErr %v", tc.in, tc.prompt, err, tc.wantErr)
			continue
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("harnessCommand(%q, %q) = %#v, want %#v", tc.in, tc.prompt, got, tc.want)
		}
	}
}

func TestShellJoinFor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		shell   string
		argv    []string
		want    string
		wantErr bool
	}{
		{"empty_argv", "/bin/sh", nil, "", false},
		{"empty_slice", "powershell.exe", []string{}, "", false},
		{"nul_rejected_posix", "/bin/sh", []string{"claude", "--", "a\x00b"}, "", true},
		{"nul_rejected_ps", "powershell.exe", []string{"claude", "--", "a\x00b"}, "", true},

		// POSIX shells.
		{"posix_bare", "/bin/zsh", []string{"claude"}, "claude", false},
		{"posix_safe_chars", "/bin/bash", []string{"claude", "--", "simple_arg@1%+:=,./-"}, "claude -- simple_arg@1%+:=,./-", false},
		{"posix_spaces", "sh", []string{"claude", "--", "fix the tests"}, "claude -- 'fix the tests'", false},
		{"posix_apostrophe", "/bin/zsh", []string{"agy", "--prompt-interactive=it's broken"}, `agy '--prompt-interactive=it'\''s broken'`, false},
		{"posix_git_bash_windows_path", `C:\Program Files\Git\usr\bin\bash.exe`, []string{"opencode", "--prompt=a \"b\" $HOME `id`"}, `opencode '--prompt=a "b" $HOME ` + "`id`" + `'`, false},
		{"posix_multiline", "sh", []string{"codex", "--", "line 1\nline 2"}, "codex -- 'line 1\nline 2'", false},
		{"posix_empty_arg", "sh", []string{"pi", "--", ""}, "pi -- ''", false},

		// PowerShell (5.1 and 7+).
		{"ps_bare", "powershell.exe", []string{"claude"}, "claude", false},
		{"ps_full_path_with_spaces", `C:\Program Files\PowerShell\7\pwsh.exe -NoLogo`, []string{"claude", "--", "it's broken"}, "claude '--' 'it''s broken'", false},
		{"ps_quoted_path", `"C:\Program Files\PowerShell\7\pwsh.exe" -NoProfile`, []string{"claude", "--", "x'; Write-Output CANARY #"}, "claude '--' 'x''; Write-Output CANARY #'", false},
		{"ps_smart_quotes", "powershell", []string{"claude", "--", "a\u2018b\u2019c\u201ad\u201be"}, "claude '--' 'a\u2018\u2018b\u2019\u2019c\u201a\u201ad\u201b\u201be'", false},
		{"ps_flag_with_comma_and_at", "pwsh", []string{"opencode", "--prompt=@foo,bar"}, "opencode '--prompt=@foo,bar'", false},
		{"ps_non_bare_cmd", "pwsh", []string{`C:\my dir\claude.exe`, "--", "hi"}, `& 'C:\my dir\claude.exe' '--' hi`, false},

		// Windows cmd.exe: bare safe words and benign spaces allowed; metacharacters fail closed.
		{"cmd_bare", `C:\Windows\system32\cmd.exe`, []string{"claude"}, "claude", false},
		{"cmd_benign_spaces_apostrophe", "cmd.exe", []string{"claude", "--", "it's broken"}, `claude -- "it's broken"`, false},
		{"cmd_reject_amp", "cmd.exe", []string{"claude", "--", "fix build & echo CANARY"}, "", true},
		{"cmd_reject_pipe", "cmd.exe", []string{"claude", "--", "a | b"}, "", true},
		{"cmd_reject_redir_gt", "cmd.exe", []string{"claude", "--", "a > out"}, "", true},
		{"cmd_reject_redir_lt", "cmd.exe", []string{"claude", "--", "a < in"}, "", true},
		{"cmd_reject_caret", "cmd.exe", []string{"claude", "--", "a^b"}, "", true},
		{"cmd_reject_percent", "cmd.exe", []string{"claude", "--", "%USERPROFILE%"}, "", true},
		{"cmd_reject_bang", "cmd.exe", []string{"claude", "--", "!PATH!"}, "", true},
		{"cmd_reject_dquote", "cmd.exe", []string{"claude", "--", `say "hi"`}, "", true},
		{"cmd_reject_backslash", "cmd.exe", []string{"claude", "--", `a\b`}, "", true},
		{"cmd_reject_newline", "cmd.exe", []string{"claude", "--", "line 1\nline 2"}, "", true},
		{"cmd_reject_cr", "cmd.exe", []string{"claude", "--", "line 1\rline 2"}, "", true},

		// Unknown shells: allow bare harness only, fail closed on anything needing quoting.
		{"unknown_empty_bare", "", []string{"claude"}, "claude", false},
		{"unknown_empty_with_space_fails_closed", "", []string{"claude", "--", "fix build"}, "", true},
		{"unknown_nu_bare", "nu.exe", []string{"claude"}, "claude", false},
		{"unknown_nu_with_prompt_fails_closed", "nu.exe", []string{"claude", "--", "it's broken"}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := shellJoinFor(tc.argv, tc.shell)
			if (err != nil) != tc.wantErr {
				t.Fatalf("shellJoinFor(%#v, %q) err = %v, wantErr %v", tc.argv, tc.shell, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("shellJoinFor(%#v, %q) = %q, want %q", tc.argv, tc.shell, got, tc.want)
			}
		})
	}
}

func TestDisplayHarnessPassthrough(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"", ""}, {"   ", ""}, {"Claude-Code", "claude"}, {"AGY", "antigravity"},
		{"codex-cli", "codex"}, {"open-code", "opencode"}, {"pi-coding-agent", "pi"},
		{"Cursor", "cursor"}, {"  Aider  ", "aider"},
	} {
		if got := displayHarness(tc.in); got != tc.want {
			t.Errorf("displayHarness(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	hp := rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "Aider"}
	if got := hp.herdrPaneHarness(); got != "aider" {
		t.Errorf("herdrPaneHarness() = %q, want %q", got, "aider")
	}
	hpSess := rawPaneStatus{
		PaneID:       "w1:p2",
		TabID:        "w1:t1",
		AgentSession: &herdrAgentSession{Agent: "Gemini-CLI", Kind: "path", Value: "/tmp/g.jsonl"},
	}
	if got := hpSess.herdrPaneHarness(); got != "gemini-cli" {
		t.Errorf("herdrPaneHarness(session) = %q, want %q", got, "gemini-cli")
	}
}

func TestHerdrGenericTitleUsesHarnessLabel(t *testing.T) {
	t.Parallel()
	got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "1"}, number: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "claude", TerminalTitleStripped: "Claude Code", Cwd: "/Users/x/tunn.sh"})
	if len(got) != 1 || got[0] != "1" {
		t.Errorf("Claude Code generic title -> %q, want [1]", got)
	}
}
