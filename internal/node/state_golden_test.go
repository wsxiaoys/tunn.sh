package node

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"tunn.sh/internal/muxer"
)

// checkContractGolden marshals doc, updates path when -update is set, or
// compares against the committed golden JSON (normalizing CRLF) and returns it.
func checkContractGolden(t *testing.T, path, testName string, doc any) ([]byte, bool) {
	t.Helper()
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal contract doc: %v", err)
	}
	got = append(got, '\n')
	if *updateContractVectors {
		seedFile(t, path, string(got))
		return nil, true
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test ./internal/node -run %s -update`)", path, err, testName)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("contract vectors drifted from %s; if intended, run `go test ./internal/node -run %s -update` and update Dart tests", path, testName)
	}
	return want, false
}

// updateContractVectors rewrites testdata/contracts/{term_state,node_stats}.json;
// run `go test ./internal/node -run 'TestTermStateGolden|TestNodeStatsGolden' -update`.
var updateContractVectors = flag.Bool("update", false, "rewrite testdata/contracts/{term_state,node_stats}.json")

const termStateContractPath = "../../testdata/contracts/term_state.json"

type termStateContractDoc struct {
	Version   int                     `json:"version"`
	Contract  string                  `json:"contract"`
	Cases     []termStateContractCase `json:"cases"`
	EdgeCases []contractEdgeCase      `json:"edge_cases"`
}

type termStateContractCase struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Wire        TermState `json:"wire"`
}

type contractEdgeCase struct {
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
				Description: "Active herdr session with blocked permission tab, plain shell tab, stats, all 5 canonical harnesses, and live tunn-sh-chat discovery",
				Wire: TermState{
					Cwd:      "/home/dev/workspace/app",
					Stats:    sysStats{CPU: 24, Mem: 61, Disk: 48},
					Muxer:    "herdr",
					Cols:     180,
					Rows:     48,
					ChatPort: 7318,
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
							Chat:           true,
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
		EdgeCases: []contractEdgeCase{
			{
				Name:        "null_optional_fields_and_malformed_entries",
				Description: "Null optional fields and malformed tab/harness entries are skipped cleanly while valid entries survive",
				Wire: map[string]any{
					"cwd":       nil,
					"stats":     nil,
					"muxer":     nil,
					"chat_port": nil,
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
							"chat":      "yes",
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
			{
				Name:        "chat_port_out_of_range_low",
				Description: "Negative chat_port degrades to 0 while valid boolean tab.chat still parses",
				Wire: map[string]any{
					"chat_port": -1,
					"tabs": []any{
						map[string]any{"id": "pane-1", "title": "claude", "chat": true},
					},
				},
			},
			{
				Name:        "chat_port_out_of_range_high",
				Description: "Overflowing chat_port (above 65535) degrades to 0 and non-bool tab.chat degrades to false",
				Wire: map[string]any{
					"chat_port": 65536,
					"tabs": []any{
						map[string]any{"id": "pane-1", "title": "claude", "chat": "true"},
					},
				},
			},
			{
				Name:        "chat_port_wrong_type",
				Description: "String chat_port degrades to 0",
				Wire: map[string]any{
					"chat_port": "7318",
				},
			},
		},
	}
}

func TestTermStateGolden(t *testing.T) {
	t.Parallel()
	doc := buildTermStateContract()
	want, updated := checkContractGolden(t, termStateContractPath, "TestTermStateGolden", doc)
	if updated {
		return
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
	// 2. plain_shell_minimal omits muxer, tabs, harnesses, and chat_port.
	for _, omitted := range []string{`"muxer"`, `"tabs"`, `"harnesses"`, `"chat_port"`, `"chat"`} {
		if bytes.Contains(parsed.Cases[1].Wire, []byte(omitted)) {
			t.Errorf("plain_shell_minimal unexpectedly contains %s: %s", omitted, parsed.Cases[1].Wire)
		}
	}
	// 2b. full_muxer_state encodes chat_port and marks only the agent tab with chat:true.
	if !bytes.Contains(parsed.Cases[0].Wire, []byte(`"chat_port": 7318`)) {
		t.Errorf("full_muxer_state must serialize chat_port: 7318: %s", parsed.Cases[0].Wire)
	}
	if gotCount := bytes.Count(parsed.Cases[0].Wire, []byte(`"chat": true`)); gotCount != 1 {
		t.Errorf("full_muxer_state chat:true count = %d, want 1 (agent tab only): %s", gotCount, parsed.Cases[0].Wire)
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

const nodeStatsContractPath = "../../testdata/contracts/node_stats.json"

type nodeStatsContractDoc struct {
	Version   int                     `json:"version"`
	Contract  string                  `json:"contract"`
	Cases     []nodeStatsContractCase `json:"cases"`
	EdgeCases []contractEdgeCase      `json:"edge_cases"`
}

type nodeStatsContractCase struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Wire        sysStats `json:"wire"`
}

func buildNodeStatsContract() nodeStatsContractDoc {
	return nodeStatsContractDoc{
		Version:  1,
		Contract: "node_stats",
		Cases: []nodeStatsContractCase{
			{
				Name:        "typical_sample",
				Description: "Typical healthy node resource percentages",
				Wire:        sysStats{CPU: 24, Mem: 61, Disk: 48},
			},
			{
				Name:        "all_unavailable",
				Description: "All metrics unavailable (-1 sentinel)",
				Wire:        sysStats{CPU: -1, Mem: -1, Disk: -1},
			},
			{
				Name:        "partial_metrics",
				Description: "Only memory reported while cpu and disk are unavailable",
				Wire:        sysStats{CPU: -1, Mem: 42, Disk: -1},
			},
			{
				Name:        "zero_boundaries",
				Description: "Lower boundary 0% for all metrics (hasAny is still true)",
				Wire:        sysStats{CPU: 0, Mem: 0, Disk: 0},
			},
			{
				Name:        "max_boundaries",
				Description: "Upper boundary 100% for all metrics",
				Wire:        sysStats{CPU: 100, Mem: 100, Disk: 100},
			},
		},
		EdgeCases: []contractEdgeCase{
			{
				Name:        "missing_all_fields",
				Description: "Empty object defaults all metrics to -1",
				Wire:        map[string]any{},
			},
			{
				Name:        "null_and_wrong_types",
				Description: "Null, string, and floating-point values fall back to -1",
				Wire: map[string]any{
					"cpu":  nil,
					"mem":  "61",
					"disk": 48.5,
				},
			},
			{
				Name:        "partial_missing_fields",
				Description: "Valid zero cpu kept while null mem and missing disk default to -1",
				Wire: map[string]any{
					"cpu": 0,
					"mem": nil,
				},
			},
		},
	}
}

func TestNodeStatsGolden(t *testing.T) {
	t.Parallel()
	doc := buildNodeStatsContract()
	want, updated := checkContractGolden(t, nodeStatsContractPath, "TestNodeStatsGolden", doc)
	if updated {
		return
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
	if parsed.Version != 1 || parsed.Contract != "node_stats" {
		t.Fatalf("unexpected contract header: version=%d contract=%q", parsed.Version, parsed.Contract)
	}
	if len(parsed.Cases) != len(doc.Cases) {
		t.Fatalf("case count = %d, want %d", len(parsed.Cases), len(doc.Cases))
	}

	for i, c := range parsed.Cases {
		var decoded sysStats
		if err := json.Unmarshal(c.Wire, &decoded); err != nil {
			t.Fatalf("case %q: unmarshal sysStats: %v", c.Name, err)
		}
		if !reflect.DeepEqual(decoded, doc.Cases[i].Wire) {
			t.Errorf("case %q: decoded struct mismatch:\ngot:  %+v\nwant: %+v", c.Name, decoded, doc.Cases[i].Wire)
		}
		for metric, v := range map[string]int{"cpu": decoded.CPU, "mem": decoded.Mem, "disk": decoded.Disk} {
			if v != -1 && (v < 0 || v > 100) {
				t.Errorf("case %q: %s = %d out of range (-1 or 0..100)", c.Name, metric, v)
			}
		}
		remarshaled, err := json.Marshal(decoded)
		if err != nil {
			t.Fatalf("case %q: remarshal: %v", c.Name, err)
		}
		assertNodeJSONSemanticallyEqual(t, c.Name, remarshaled, c.Wire)
	}
}

const tunnCtrlContractPath = "../../testdata/contracts/tunn_ctrl.json"

type tunnCtrlContractDoc struct {
	Version        int                          `json:"version"`
	Contract       string                       `json:"contract"`
	Requests       []tunnCtrlRequestCase        `json:"requests"`
	EmptyAck       map[string]any               `json:"empty_ack"`
	ErrorResponses map[string]map[string]string `json:"error_responses"`
	VTSwitchReset  vtSwitchResetContract        `json:"vt_switch_reset"`
	Harnesses      []HarnessInfo                `json:"harnesses"`
}

type tunnCtrlRequestCase struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Wire        map[string]any `json:"wire"`
}

type vtSwitchResetContract struct {
	Marker              string   `json:"marker"`
	SequenceCount       int      `json:"sequence_count"`
	ResetOnSwitchMuxers []string `json:"reset_on_switch_muxers"`
	NonResetMuxers      []string `json:"non_reset_muxers"`
}

func resetOnSwitchMuxerLists() (resetMuxers, nonResetMuxers []string) {
	for _, mp := range muxer.All() {
		_, isProto := mp.Muxer.(muxer.ProtoSource)
		_, isAttach := mp.Muxer.(muxer.AttachRetargeter)
		if isProto || isAttach {
			resetMuxers = append(resetMuxers, mp.Name())
		} else {
			nonResetMuxers = append(nonResetMuxers, mp.Name())
		}
	}
	sort.Strings(resetMuxers)
	sort.Strings(nonResetMuxers)
	return resetMuxers, nonResetMuxers
}

func buildTunnCtrlContract() tunnCtrlContractDoc {
	resetMuxers, nonResetMuxers := resetOnSwitchMuxerLists()
	return tunnCtrlContractDoc{
		Version:  1,
		Contract: "tunn_ctrl",
		Requests: []tunnCtrlRequestCase{
			{
				Name:        "state",
				Description: "Fetch current TermState snapshot",
				Wire: map[string]any{
					"op": "state",
				},
			},
			{
				Name:        "tab_select",
				Description: "Select an existing tab by ID",
				Wire: map[string]any{
					"op":     "tab",
					"action": "select",
					"id":     "pane-2",
				},
			},
			{
				Name:        "tab_new_plain",
				Description: "Open a new plain-shell tab with optional fields omitted",
				Wire: map[string]any{
					"op":     "tab",
					"action": "new",
				},
			},
			{
				Name:        "tab_new_full",
				Description: "Open a new coding-agent tab with cwd, workspace, harness, and initial prompt",
				Wire: map[string]any{
					"op":        "tab",
					"action":    "new",
					"cwd":       "~/workspace/app",
					"workspace": "ws-1",
					"harness":   "claude",
					"prompt":    "Review PR #42",
				},
			},
			{
				Name:        "tab_close",
				Description: "Close an existing tab by ID",
				Wire: map[string]any{
					"op":     "tab",
					"action": "close",
					"id":     "pane-2",
				},
			},
			{
				Name:        "focus",
				Description: "Notify active stream that the client terminal gained focus",
				Wire: map[string]any{
					"op": "focus",
				},
			},
			{
				Name:        "blur",
				Description: "Notify active stream that the client terminal lost focus",
				Wire: map[string]any{
					"op": "blur",
				},
			},
			{
				Name:        "release_size",
				Description: "Enter keep-size mode and release geometry control on the active stream",
				Wire: map[string]any{
					"op": "release_size",
				},
			},
		},
		EmptyAck: map[string]any{},
		ErrorResponses: map[string]map[string]string{
			"bad_request":     {"error": "bad request"},
			"unknown_op":      {"error": "unknown op"},
			"no_active_shell": {"error": "no active shell"},
		},
		VTSwitchReset: vtSwitchResetContract{
			Marker:              protoSwitchReset,
			SequenceCount:       strings.Count(protoSwitchReset, "\x1b["),
			ResetOnSwitchMuxers: resetMuxers,
			NonResetMuxers:      nonResetMuxers,
		},
		Harnesses: muxer.CanonicalHarnesses(),
	}
}

type contractCtrlProvider struct {
	st          TermState
	lastTab     tabRequest
	tabErr      error
	focusCalls  int
	blurCalls   int
	releaseCall int
}

func (p *contractCtrlProvider) state() TermState { return p.st }
func (p *contractCtrlProvider) tabAction(req tabRequest) error {
	p.lastTab = req
	return p.tabErr
}
func (p *contractCtrlProvider) focus() error {
	p.focusCalls++
	return nil
}
func (p *contractCtrlProvider) blur() error {
	p.blurCalls++
	return nil
}
func (p *contractCtrlProvider) releaseSize() error {
	p.releaseCall++
	return nil
}

type pipeRWC struct {
	*io.PipeReader
	*io.PipeWriter
}

func (p pipeRWC) Close() error {
	_ = p.PipeReader.Close()
	return p.PipeWriter.Close()
}

func TestTunnCtrlGolden(t *testing.T) {
	t.Parallel()
	doc := buildTunnCtrlContract()
	_, updated := checkContractGolden(t, tunnCtrlContractPath, "TestTunnCtrlGolden", doc)
	if updated {
		return
	}

	// Verify VT switch reset invariants: 21 ANSI CSI sequences (18 in protoResetModes + 3 in 2J/3J/H) and exact muxer partition.
	if doc.VTSwitchReset.SequenceCount != 21 {
		t.Fatalf("protoSwitchReset CSI sequence count = %d, want 21", doc.VTSwitchReset.SequenceCount)
	}
	if !reflect.DeepEqual(doc.VTSwitchReset.ResetOnSwitchMuxers, []string{"hc", "rex", "tuios"}) {
		t.Fatalf("reset_on_switch_muxers = %v, want [hc rex tuios]", doc.VTSwitchReset.ResetOnSwitchMuxers)
	}
	if !reflect.DeepEqual(doc.VTSwitchReset.NonResetMuxers, []string{"herdr", "tmux", "zellij"}) {
		t.Fatalf("non_reset_muxers = %v, want [herdr tmux zellij]", doc.VTSwitchReset.NonResetMuxers)
	}

	// Drive serveCtrl over an in-memory pipe with every request frame in the contract.
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	prov := &contractCtrlProvider{
		st: TermState{Cwd: "/home/dev/workspace/app", Stats: sysStats{CPU: 10, Mem: 20, Disk: 30}, Muxer: "rex"},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveCtrl(pipeRWC{c2sR, s2cW}, prov)
	}()
	defer func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
		<-done
	}()

	respSc := bufio.NewScanner(s2cR)
	sendRaw := func(line string) string {
		t.Helper()
		if _, err := io.WriteString(c2sW, line+"\n"); err != nil {
			t.Fatalf("write ctrl line: %v", err)
		}
		if !respSc.Scan() {
			t.Fatalf("expected ctrl response line (err=%v)", respSc.Err())
		}
		return respSc.Text()
	}
	sendWire := func(wire map[string]any) string {
		t.Helper()
		b, err := json.Marshal(wire)
		if err != nil {
			t.Fatalf("marshal wire: %v", err)
		}
		return sendRaw(string(b))
	}

	for _, tc := range doc.Requests {
		reply := sendWire(tc.Wire)
		switch tc.Name {
		case "state":
			var st TermState
			if err := json.Unmarshal([]byte(reply), &st); err != nil {
				t.Fatalf("state reply unmarshal: %v", err)
			}
			if !reflect.DeepEqual(st, prov.st) {
				t.Fatalf("state reply = %+v, want %+v", st, prov.st)
			}
		case "tab_select":
			wantReq := tabRequest{Action: "select", ID: "pane-2"}
			if prov.lastTab != wantReq {
				t.Fatalf("tab_select parsed %+v, want %+v", prov.lastTab, wantReq)
			}
		case "tab_new_plain":
			wantReq := tabRequest{Action: "new"}
			if prov.lastTab != wantReq {
				t.Fatalf("tab_new_plain parsed %+v, want %+v", prov.lastTab, wantReq)
			}
		case "tab_new_full":
			wantReq := tabRequest{
				Action:    "new",
				Cwd:       "~/workspace/app",
				Workspace: "ws-1",
				Harness:   "claude",
				Prompt:    "Review PR #42",
			}
			if prov.lastTab != wantReq {
				t.Fatalf("tab_new_full parsed %+v, want %+v", prov.lastTab, wantReq)
			}
		case "tab_close":
			wantReq := tabRequest{Action: "close", ID: "pane-2"}
			if prov.lastTab != wantReq {
				t.Fatalf("tab_close parsed %+v, want %+v", prov.lastTab, wantReq)
			}
		case "focus", "blur", "release_size":
			if reply != "{}" {
				t.Fatalf("%s reply = %q, want {}", tc.Name, reply)
			}
		default:
			t.Fatalf("unhandled request case %q", tc.Name)
		}
	}
	if prov.focusCalls != 1 || prov.blurCalls != 1 || prov.releaseCall != 1 {
		t.Fatalf("ctrl hooks calls = (focus=%d, blur=%d, release=%d), want (1,1,1)", prov.focusCalls, prov.blurCalls, prov.releaseCall)
	}

	// Verify error response envelopes match contract.
	assertErrReply := func(name, gotLine string) {
		t.Helper()
		wantBytes, err := json.Marshal(doc.ErrorResponses[name])
		if err != nil {
			t.Fatalf("marshal want error %s: %v", name, err)
		}
		assertNodeJSONSemanticallyEqual(t, name, []byte(gotLine), wantBytes)
	}
	assertErrReply("bad_request", sendRaw("{not json"))
	assertErrReply("unknown_op", sendRaw(`{"op":"bogus"}`))
	prov.tabErr = errors.New("no active shell")
	assertErrReply("no_active_shell", sendRaw(`{"op":"tab","action":"new"}`))
}
