package node

import (
	"strings"
	"testing"
)

// esc is the OSC 7501 introducer, st the string terminator, bel the bell
// terminator. The muxer's own records carry the sequence (see rawStatus in
// muxer.go); the node no longer parses it off a plain shell's PTY.
const (
	esc = "\x1b]7501;"
	st  = "\x1b\\"
	bel = "\a"
)

// TestOsc7501Terminators pins the escape framing.
func TestOsc7501Terminators(t *testing.T) {
	if esc != "\x1b]7501;" || st != "\x1b\\" || bel != "\a" {
		t.Fatalf("esc=%q st=%q bel=%q", esc, st, bel)
	}
}

// TestNewAgentStatus pins the validation a muxer record's status goes through:
// the state must be one of the five the contract names, and kind is honored
// only for blocked.
func TestNewAgentStatus(t *testing.T) {
	if _, ok := newAgentStatus("thinking", "", ""); ok {
		t.Error("an unknown state was accepted")
	}
	if _, ok := newAgentStatus("", "", ""); ok {
		t.Error("an empty state was accepted")
	}
	for _, state := range []string{"idle", "working", "done", "error"} {
		got, ok := newAgentStatus(state, "permission", "")
		if !ok || got.State != state || got.Kind != "" {
			t.Errorf("newAgentStatus(%q, permission) = %+v ok=%v, want the state with no kind", state, got, ok)
		}
	}
	if got, ok := newAgentStatus("blocked", "question", ""); !ok || got.Kind != "question" {
		t.Errorf("blocked/question = %+v ok=%v", got, ok)
	}
	if got, _ := newAgentStatus("blocked", "nonsense", ""); got.Kind != "" {
		t.Errorf("an unknown kind was kept: %+v", got)
	}
}

// TestClampMsg pins the one-line, rune-capped normalisation a status message
// goes through.
func TestClampMsg(t *testing.T) {
	if got := clampMsg(""); got != "" {
		t.Errorf("clampMsg(\"\") = %q", got)
	}
	if got := clampMsg("line one\nline two\r"); got != "line one line two" {
		t.Errorf("clampMsg(newlines) = %q", got)
	}
	if got := clampMsg("  padded  "); got != "padded" {
		t.Errorf("clampMsg(padding) = %q", got)
	}
	if got := clampMsg(strings.Repeat("x", 300)); len([]rune(got)) != oscMaxMsgRunes {
		t.Errorf("clampMsg(long) = %d runes, want %d", len([]rune(got)), oscMaxMsgRunes)
	}
}

// TestHigherStatus pins the precedence order: blocked > error > working >
// done > idle, nil-safe.
func TestHigherStatus(t *testing.T) {
	order := []string{"idle", "done", "working", "error", "blocked"}
	for i := range order {
		a := &AgentStatus{State: order[0]}
		b := &AgentStatus{State: order[i]}
		if got := higherStatus(a, b); got.State != order[i] {
			t.Errorf("higherStatus(%s, %s) = %s", order[0], order[i], got.State)
		}
		if got := higherStatus(b, a); got.State != order[i] {
			t.Errorf("higherStatus(%s, %s) = %s", order[i], order[0], got.State)
		}
	}
	if got := higherStatus(nil, &AgentStatus{State: "idle"}); got == nil || got.State != "idle" {
		t.Errorf("higherStatus(nil, x) = %+v", got)
	}
	if got := higherStatus(&AgentStatus{State: "idle"}, nil); got == nil || got.State != "idle" {
		t.Errorf("higherStatus(x, nil) = %+v", got)
	}
	if got := higherStatus(nil, nil); got != nil {
		t.Errorf("higherStatus(nil, nil) = %+v", got)
	}
}
