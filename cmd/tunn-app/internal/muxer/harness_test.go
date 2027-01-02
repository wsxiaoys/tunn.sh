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

func TestHarnessRegistryMatchesTermStateContract(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../../../testdata/contracts/term_state.json")
	if err != nil {
		t.Fatalf("read term_state.json: %v", err)
	}
	var doc struct {
		Version   int           `json:"version"`
		Contract  string        `json:"contract"`
		Harnesses []HarnessInfo `json:"harnesses"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal term_state.json: %v", err)
	}
	if doc.Version != 1 || doc.Contract != "term_state" {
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
		{"antigravity", "explain main.go", []string{"agy", "--prompt-interactive", "explain main.go"}, false},
		{"codex", "explain main.go", []string{"codex", "--", "explain main.go"}, false},
		{"opencode", "explain main.go", []string{"opencode", "--prompt", "explain main.go"}, false},
		{"pi", "explain main.go", []string{"pi", "--", "explain main.go"}, false},
		{"claude", "--help", []string{"claude", "--", "--help"}, false},
		{"antigravity", "-v it's \"quoted\"\nline two", []string{"agy", "--prompt-interactive", "-v it's \"quoted\"\nline two"}, false},
		{"codex", "line 1\nline 2", []string{"codex", "--", "line 1\nline 2"}, false},
		{"opencode", "-p 'hello'", []string{"opencode", "--prompt", "-p 'hello'"}, false},
		{"pi", "--model foo", []string{"pi", "--", "--model foo"}, false},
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
	t.Parallel()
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
