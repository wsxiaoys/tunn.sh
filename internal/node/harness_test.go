package node

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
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
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"claude", "claude", false},
		{"antigravity", "agy", false},
		{"codex", "codex", false},
		{"opencode", "opencode", false},
		{"pi", "pi", false},
		// Aliases and unknown display names must not pass the launch allowlist.
		{"agy", "", true},
		{"claude-code", "", true},
		{"cursor", "", true},
		{"sh -c id", "", true},
	}
	for _, tc := range cases {
		got, err := harnessCommand(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("harnessCommand(%q) err = %v, wantErr %v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("harnessCommand(%q) = %q, want %q", tc.in, got, tc.want)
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

	// Zellij paneHarness passes unknown OSC 7501 program_status.app through.
	zp := zellijPane{
		TabID:         1,
		TabName:       "work",
		ProgramStatus: []zellijProgramStatus{{State: "Working", App: "Cursor"}},
	}
	if got := zp.paneHarness(); got != "cursor" {
		t.Errorf("zellijPane.paneHarness() = %q, want %q", got, "cursor")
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

func TestUnknownHarnessFetchConversationUnavailable(t *testing.T) {
	// Even when herdr reports a direct sessionPath for an unknown display-only
	// harness, fetchConversation must refuse it rather than falling back to
	// Claude's parser or returning an available empty snapshot.
	path := filepath.Join(t.TempDir(), "unknown.jsonl")
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "herdr" {
			return nil, errors.New("unexpected " + name)
		}
		if len(args) >= 2 && args[0] == "tab" && args[1] == "list" {
			return []byte(`{"result":{"tabs":[{"tab_id":"t1","workspace_id":"w1","label":"1","number":1,"focused":true}]}}`), nil
		}
		if len(args) >= 2 && args[0] == "workspace" && args[1] == "list" {
			return []byte(`{"result":{"workspaces":[]}}`), nil
		}
		if len(args) >= 2 && args[0] == "pane" && args[1] == "list" {
			b, _ := json.Marshal(map[string]any{
				"result": map[string]any{
					"panes": []map[string]any{
						{
							"pane_id": "p1",
							"tab_id":  "t1",
							"focused": true,
							"agent":   "cursor",
							"agent_session": map[string]any{
								"agent": "cursor",
								"kind":  "path",
								"value": path,
							},
						},
					},
				},
			})
			return b, nil
		}
		return nil, errors.New("unexpected herdr args")
	})

	got := fetchConversation(context.Background(), term{shell: "herdr"}, convReq{TabID: "p1"})
	if got.Available {
		t.Fatalf("fetchConversation(unknown harness) = %+v, want Available=false", got)
	}
	if _, out := resolveSession(context.Background(), "cursor", paneProc{pid: 1}); out != resolveAmbiguous {
		t.Errorf("resolveSession(unknown) = %v, want resolveAmbiguous", out)
	}
	if _, _, _, _, ok := readTranscript(context.Background(), transcript{harness: "cursor", path: path}, "", ""); ok {
		t.Errorf("readTranscript(unknown) ok = true, want false")
	}
	if msgs, model := parseTranscript("cursor", []byte(`{"type":"user","message":{"role":"user","content":"hi"}}`)); len(msgs) != 0 || model != "" {
		t.Errorf("parseTranscript(unknown) = (%+v, %q), want empty", msgs, model)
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
	if len(got) != 1 || got[0] != "Tab 1" {
		t.Errorf("Claude Code generic title -> %q, want [Tab 1]", got)
	}
}
