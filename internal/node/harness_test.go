package node

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

func withLookPath(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	prev := lookPath
	lookPath = fn
	t.Cleanup(func() { lookPath = prev })
}

func TestAvailableHarnesses(t *testing.T) {
	t.Run("all installed preserves registry order", func(t *testing.T) {
		withLookPath(t, func(file string) (string, error) {
			return "/usr/local/bin/" + file, nil
		})
		got := availableHarnesses()
		want := []HarnessInfo{
			{ID: "claude", Label: "Claude Code"},
			{ID: "antigravity", Label: "Antigravity"},
			{ID: "codex", Label: "Codex"},
			{ID: "opencode", Label: "OpenCode"},
			{ID: "pi", Label: "Pi"},
		}
		if len(got) != len(want) {
			t.Fatalf("availableHarnesses = %+v, want %+v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("availableHarnesses[%d] = %+v, want %+v", i, got[i], want[i])
			}
		}
	})

	t.Run("subset checks LaunchCmd including agy for antigravity", func(t *testing.T) {
		withLookPath(t, func(file string) (string, error) {
			if file == "agy" || file == "pi" {
				return "/opt/bin/" + file, nil
			}
			return "", errors.New("not found")
		})
		got := availableHarnesses()
		want := []HarnessInfo{
			{ID: "antigravity", Label: "Antigravity"},
			{ID: "pi", Label: "Pi"},
		}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("availableHarnesses = %+v, want %+v", got, want)
		}
	})

	t.Run("none installed returns nil", func(t *testing.T) {
		withLookPath(t, func(string) (string, error) {
			return "", errors.New("not found")
		})
		if got := availableHarnesses(); len(got) != 0 {
			t.Fatalf("availableHarnesses = %+v, want empty", got)
		}
	})
}

func TestHarnessCommandAllowlist(t *testing.T) {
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
		// Initial interactive prompts per harness (trimmed).
		{"claude", "  explain main.go  ", []string{"claude", "--", "explain main.go"}, false},
		{"antigravity", "explain main.go", []string{"agy", "--prompt-interactive", "explain main.go"}, false},
		{"codex", "explain main.go", []string{"codex", "--", "explain main.go"}, false},
		{"opencode", "explain main.go", []string{"opencode", "--prompt", "explain main.go"}, false},
		{"pi", "explain main.go", []string{"pi", "--", "explain main.go"}, false},
		// Edge-case prompt content: leading dash, quotes, spaces, multiline.
		{"claude", "--help", []string{"claude", "--", "--help"}, false},
		{"antigravity", "-v it's \"quoted\"\nline two", []string{"agy", "--prompt-interactive", "-v it's \"quoted\"\nline two"}, false},
		{"codex", "line 1\nline 2", []string{"codex", "--", "line 1\nline 2"}, false},
		{"opencode", "-p 'hello'", []string{"opencode", "--prompt", "-p 'hello'"}, false},
		{"pi", "--model foo", []string{"pi", "--", "--model foo"}, false},
		// Aliases and unknown display names must not pass the launch allowlist.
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

func TestShellJoin(t *testing.T) {
	cases := []struct {
		argv []string
		want string
	}{
		{nil, ""},
		{[]string{}, ""},
		{[]string{"claude"}, "claude"},
		{[]string{"claude", "--", "simple_arg@1%+:=,./-"}, "claude -- simple_arg@1%+:=,./-"},
		{[]string{"claude", "--", "fix the tests"}, "claude -- 'fix the tests'"},
		{[]string{"agy", "--prompt-interactive", "it's broken"}, `agy --prompt-interactive 'it'\''s broken'`},
		{[]string{"opencode", "--prompt", "a \"b\" $HOME `id`"}, `opencode --prompt 'a "b" $HOME ` + "`id`" + `'`},
		{[]string{"codex", "--", "line 1\nline 2"}, "codex -- 'line 1\nline 2'"},
		{[]string{"pi", "--", ""}, "pi -- ''"},
	}
	for _, tc := range cases {
		if got := shellJoin(tc.argv); got != tc.want {
			t.Errorf("shellJoin(%#v) = %q, want %q", tc.argv, got, tc.want)
		}
	}
}

func TestDisplayHarnessPassthrough(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"   ", ""},
		{"Claude-Code", "claude"},
		{"AGY", "antigravity"},
		{"codex-cli", "codex"},
		{"open-code", "opencode"},
		{"pi-coding-agent", "pi"},
		// Unknown OSC 7501 app names pass through lowercased for read-only display.
		{"Cursor", "cursor"},
		{"  Aider  ", "aider"},
	}
	for _, tc := range cases {
		if got := displayHarness(tc.in); got != tc.want {
			t.Errorf("displayHarness(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Herdr herdrPaneHarness passes unknown agent names through.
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

func TestHerdrGenericTitleUsesHarnessLabel(t *testing.T) {
	got := unitTitles(herdrParsedTab{tab: Tab{ID: "w1:t1", Title: "1"}, number: 1},
		rawPaneStatus{PaneID: "w1:p1", TabID: "w1:t1", Agent: "claude", TerminalTitleStripped: "Claude Code", Cwd: "/Users/x/tunn.sh"})
	if len(got) != 1 || got[0] != "1" {
		t.Errorf("Claude Code generic title -> %q, want [1]", got)
	}
}
