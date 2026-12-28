package node

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"tunn.sh/internal/muxer"
)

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
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal tunn_ctrl contract: %v", err)
	}
	got = append(got, '\n')

	if *updateContractVectors {
		if err := os.MkdirAll(filepath.Dir(tunnCtrlContractPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(tunnCtrlContractPath), err)
		}
		if err := os.WriteFile(tunnCtrlContractPath, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", tunnCtrlContractPath, err)
		}
		return
	}

	want, err := os.ReadFile(tunnCtrlContractPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test ./internal/node -run TestTunnCtrlGolden -update`)", tunnCtrlContractPath, err)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("contract vectors drifted from %s; run `go test ./internal/node -run TestTunnCtrlGolden -update` and update Dart tests", tunnCtrlContractPath)
	}

	// Verify VT switch reset invariants: 21 ANSI CSI sequences (18 in protoResetModes + 3 in 2J/3J/H) and exact muxer partition.
	if doc.VTSwitchReset.SequenceCount != 21 {
		t.Fatalf("protoSwitchReset CSI sequence count = %d, want 21", doc.VTSwitchReset.SequenceCount)
	}
	if !reflect.DeepEqual(doc.VTSwitchReset.ResetOnSwitchMuxers, []string{"hc", "rex", "tuios"}) {
		t.Fatalf("reset_on_switch_muxers = %v, want [hc rex tuios]", doc.VTSwitchReset.ResetOnSwitchMuxers)
	}
	if !reflect.DeepEqual(doc.VTSwitchReset.NonResetMuxers, []string{"herdr", "zellij"}) {
		t.Fatalf("non_reset_muxers = %v, want [herdr zellij]", doc.VTSwitchReset.NonResetMuxers)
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
