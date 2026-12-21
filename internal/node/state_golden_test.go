package node

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// updateContractVectors rewrites testdata/contracts/{term_state,node_stats}.json;
// run `go test ./internal/node -run 'TestTermStateGolden|TestNodeStatsGolden' -update`.
var updateContractVectors = flag.Bool("update", false, "rewrite testdata/contracts/{term_state,node_stats}.json")

const termStateContractPath = "../../testdata/contracts/term_state.json"

type termStateContractDoc struct {
	Version   int                     `json:"version"`
	Contract  string                  `json:"contract"`
	Cases     []termStateContractCase `json:"cases"`
	EdgeCases []termStateEdgeCase     `json:"edge_cases"`
}

type termStateContractCase struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Wire        TermState `json:"wire"`
}

type termStateEdgeCase struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Wire        map[string]any `json:"wire"`
}

func ptrUint8(v uint8) *uint8 { return &v }

func buildTermStateContract() termStateContractDoc {
	return termStateContractDoc{
		Version:  1,
		Contract: "term_state",
		Cases: []termStateContractCase{
			{
				Name:        "full_muxer_state",
				Description: "Active herdr session with blocked permission tab, plain shell tab, stats, and all 5 canonical harnesses",
				Wire: TermState{
					Cwd:   "/home/dev/workspace/app",
					Stats: sysStats{CPU: 24, Mem: 61, Disk: 48},
					Muxer: "herdr",
					Cols:  180,
					Rows:  48,
					Tabs: []Tab{
						{
							ID:             "pane-1",
							Title:          "Review PR",
							App:            "claude",
							Workspace:      "ws-1",
							WorkspaceLabel: "backend",
							Cwd:            "~/workspace/app",
							CwdLabel:       "app",
							Active:         true,
							Status: &AgentStatus{
								State:    "blocked",
								Kind:     "permission",
								Msg:      "Waiting for approval",
								PrevMsg:  true,
								Progress: ptrUint8(60),
								Since:    "2026-12-06T10:00:00Z",
							},
						},
						{
							ID:     "pane-2",
							Title:  "zsh",
							Active: false,
						},
					},
					Harnesses: []HarnessInfo{
						{ID: "claude", Label: "Claude Code"},
						{ID: "antigravity", Label: "Antigravity"},
						{ID: "codex", Label: "Codex"},
						{ID: "opencode", Label: "OpenCode"},
						{ID: "pi", Label: "Pi"},
					},
				},
			},
			{
				Name:        "plain_shell_minimal",
				Description: "Plain shell with unavailable stats (-1) and omitted muxer, tabs, and harnesses",
				Wire: TermState{
					Cwd:   "/home/dev",
					Stats: sysStats{CPU: -1, Mem: -1, Disk: -1},
				},
			},
			{
				Name:        "all_agent_states_and_blocked_kinds",
				Description: "Tabs covering all 5 valid AgentState values, all 3 AgentBlockedKind values, progress 0/100, and omitted progress",
				Wire: TermState{
					Cwd:   "/home/dev/workspace/app",
					Stats: sysStats{CPU: 12, Mem: 45, Disk: 70},
					Muxer: "herdr",
					Tabs: []Tab{
						{
							ID:     "t-idle",
							Title:  "Idle shell",
							Active: false,
							Status: &AgentStatus{
								State: "idle",
							},
						},
						{
							ID:     "t-working",
							Title:  "Index repo",
							App:    "codex",
							Active: true,
							Status: &AgentStatus{
								State:    "working",
								Msg:      "Indexing repository",
								Progress: ptrUint8(0),
								Since:    "2026-12-06T10:01:00Z",
							},
						},
						{
							ID:     "t-blocked-perm",
							Title:  "Run command",
							App:    "claude",
							Active: false,
							Status: &AgentStatus{
								State: "blocked",
								Kind:  "permission",
								Msg:   "Allow bash command?",
								Since: "2026-12-06T10:02:00Z",
							},
						},
						{
							ID:     "t-blocked-question",
							Title:  "Schema migration",
							App:    "antigravity",
							Active: false,
							Status: &AgentStatus{
								State: "blocked",
								Kind:  "question",
								Msg:   "Pick migration strategy",
								Since: "2026-12-06T10:03:00Z",
							},
						},
						{
							ID:     "t-blocked-auth",
							Title:  "Deploy staging",
							App:    "opencode",
							Active: false,
							Status: &AgentStatus{
								State: "blocked",
								Kind:  "auth",
								Msg:   "Re-authenticate SSO",
								Since: "2026-12-06T10:04:00Z",
							},
						},
						{
							ID:     "t-done",
							Title:  "Run tests",
							App:    "pi",
							Active: false,
							Status: &AgentStatus{
								State:    "done",
								Msg:      "All checks passed",
								Progress: ptrUint8(100),
								Since:    "2026-12-06T10:05:00Z",
							},
						},
						{
							ID:     "t-error",
							Title:  "Build image",
							App:    "codex",
							Active: false,
							Status: &AgentStatus{
								State: "error",
								Msg:   "Command exited with status 1",
								Since: "2026-12-06T10:06:00Z",
							},
						},
					},
				},
			},
			{
				Name:        "unknown_enum_and_edge_status_values",
				Description: "Forward-compatibility and boundary checks: unknown state/kind, non-blocked kind, empty msg with prev_msg, progress over 100, and empty harness label",
				Wire: TermState{
					Cwd:   "/home/dev/workspace/app",
					Stats: sysStats{CPU: 5, Mem: 30, Disk: 50},
					Muxer: "zellij",
					Tabs: []Tab{
						{
							ID:     "t-unknown-state",
							Title:  "Future state",
							Active: false,
							Status: &AgentStatus{
								State: "paused",
								Msg:   "Paused by user",
							},
						},
						{
							ID:     "t-unknown-kind",
							Title:  "Future kind",
							Active: false,
							Status: &AgentStatus{
								State: "blocked",
								Kind:  "captcha",
								Msg:   "Verify challenge",
							},
						},
						{
							ID:     "t-nonblocked-edge",
							Title:  "Working edge",
							Active: true,
							Status: &AgentStatus{
								State:    "working",
								Kind:     "permission",
								Msg:      "",
								PrevMsg:  true,
								Progress: ptrUint8(101),
							},
						},
					},
					Harnesses: []HarnessInfo{
						{ID: "pi", Label: ""},
					},
				},
			},
			{
				Name:        "empty_zero_term_state",
				Description: "Zero-value TermState serializes only stats with 0 values",
				Wire:        TermState{},
			},
		},
		EdgeCases: []termStateEdgeCase{
			{
				Name:        "null_optional_fields_and_malformed_entries",
				Description: "Null optional fields and malformed tab/harness entries are skipped cleanly while valid entries survive",
				Wire: map[string]any{
					"cwd":   nil,
					"stats": nil,
					"muxer": nil,
					"tabs": []any{
						nil,
						map[string]any{"title": "missing-id"},
						map[string]any{"id": "", "title": "empty-id"},
						map[string]any{
							"id":        "pane-valid",
							"title":     "shell",
							"app":       " claude ",
							"cwd":       " ~/workspace/app ",
							"cwd_label": " app ",
							"active":    "yes",
						},
					},
					"harnesses": []any{
						nil,
						map[string]any{"id": "", "label": "Empty"},
						map[string]any{"id": "codex"},
					},
				},
			},
			{
				Name:        "ctrl_error_response",
				Description: "Control channel error response envelope",
				Wire: map[string]any{
					"error": "no active shell",
				},
			},
		},
	}
}

func TestTermStateGolden(t *testing.T) {
	t.Parallel()
	doc := buildTermStateContract()
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal contract doc: %v", err)
	}
	got = append(got, '\n')

	if *updateContractVectors {
		if err := os.MkdirAll(filepath.Dir(termStateContractPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(termStateContractPath), err)
		}
		if err := os.WriteFile(termStateContractPath, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", termStateContractPath, err)
		}
		return
	}

	want, err := os.ReadFile(termStateContractPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test ./internal/node -run TestTermStateGolden -update`)", termStateContractPath, err)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("contract vectors drifted from %s; if intended, run `go test ./internal/node -run TestTermStateGolden -update` and update Dart tests", termStateContractPath)
	}

	var parsed struct {
		Version  int    `json:"version"`
		Contract string `json:"contract"`
		Cases    []struct {
			Name string          `json:"name"`
			Wire json.RawMessage `json:"wire"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(want, &parsed); err != nil {
		t.Fatalf("unmarshal committed contract doc: %v", err)
	}
	if parsed.Version != 1 || parsed.Contract != "term_state" {
		t.Fatalf("unexpected contract header: version=%d contract=%q", parsed.Version, parsed.Contract)
	}
	if len(parsed.Cases) != len(doc.Cases) {
		t.Fatalf("case count = %d, want %d", len(parsed.Cases), len(doc.Cases))
	}

	for i, c := range parsed.Cases {
		var decoded TermState
		if err := json.Unmarshal(c.Wire, &decoded); err != nil {
			t.Fatalf("case %q: unmarshal TermState: %v", c.Name, err)
		}
		if !reflect.DeepEqual(decoded, doc.Cases[i].Wire) {
			t.Errorf("case %q: decoded struct mismatch:\ngot:  %+v\nwant: %+v", c.Name, decoded, doc.Cases[i].Wire)
		}
		remarshaled, err := json.Marshal(decoded)
		if err != nil {
			t.Fatalf("case %q: remarshal: %v", c.Name, err)
		}
		assertNodeJSONSemanticallyEqual(t, c.Name, remarshaled, c.Wire)
	}

	// Domain invariants on wire encoding:
	// 1. progress: 0 must NOT be omitted when pointer is non-nil.
	if !bytes.Contains(parsed.Cases[2].Wire, []byte(`"progress": 0`)) {
		t.Errorf("all_agent_states_and_blocked_kinds must serialize progress 0 explicitly: %s", parsed.Cases[2].Wire)
	}
	// 2. plain_shell_minimal omits muxer, tabs, harnesses.
	for _, omitted := range []string{`"muxer"`, `"tabs"`, `"harnesses"`} {
		if bytes.Contains(parsed.Cases[1].Wire, []byte(omitted)) {
			t.Errorf("plain_shell_minimal unexpectedly contains %s: %s", omitted, parsed.Cases[1].Wire)
		}
	}
	// 3. empty_zero_term_state serializes to exact zero stats object.
	zeroCompact, err := json.Marshal(doc.Cases[4].Wire)
	if err != nil {
		t.Fatalf("marshal zero TermState: %v", err)
	}
	if string(zeroCompact) != `{"stats":{"cpu":0,"mem":0,"disk":0}}` {
		t.Errorf("empty_zero_term_state = %s, want {\"stats\":{\"cpu\":0,\"mem\":0,\"disk\":0}}", zeroCompact)
	}
}

func assertNodeJSONSemanticallyEqual(t *testing.T, label string, got, want []byte) {
	t.Helper()
	var gotDoc, wantDoc any
	if err := json.Unmarshal(got, &gotDoc); err != nil {
		t.Fatalf("%s: unmarshal got JSON: %v", label, err)
	}
	if err := json.Unmarshal(want, &wantDoc); err != nil {
		t.Fatalf("%s: unmarshal want JSON: %v", label, err)
	}
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		t.Errorf("%s: JSON mismatch:\ngot:  %s\nwant: %s", label, got, want)
	}
}
