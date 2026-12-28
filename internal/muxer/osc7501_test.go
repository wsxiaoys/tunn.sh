package muxer

import (
	"strings"
	"testing"
)

// esc is the OSC 7501 introducer and st is the string terminator. The muxer's
// own records carry the sequence (see rawStatus in muxer.go); the node no
// longer parses it off a plain shell's PTY.
const (
	esc = "\x1b]7501;"
	st  = "\x1b\\"
)

// TestNewAgentStatus pins the validation a muxer record's status goes through:
// the state must be one of the five the contract names, and kind is honored
// only for blocked.
func TestNewAgentStatus(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestStatusAccumulator(t *testing.T) {
	t.Parallel()

	t.Run("higher priority overwrites app and title", func(t *testing.T) {
		var acc statusAccumulator
		acc.add(&AgentStatus{State: "working", Msg: "building"}, " aider ", " Build ")
		acc.add(&AgentStatus{State: "blocked", Kind: "permission", Msg: "allow?"}, " claude ", " Approve ")
		if acc.status == nil || acc.status.State != "blocked" || acc.status.Kind != "permission" {
			t.Fatalf("status = %+v, want blocked/permission", acc.status)
		}
		if acc.app != "claude" || acc.title != "Approve" {
			t.Fatalf("meta = (%q, %q), want (claude, Approve)", acc.app, acc.title)
		}
	})

	t.Run("higher priority with empty metadata preserves prior metadata", func(t *testing.T) {
		var acc statusAccumulator
		acc.add(&AgentStatus{State: "working"}, "aider", "Work")
		acc.add(&AgentStatus{State: "error", Msg: "boom"}, "", "  ")
		if acc.status == nil || acc.status.State != "error" {
			t.Fatalf("status = %+v, want error", acc.status)
		}
		if acc.app != "aider" || acc.title != "Work" {
			t.Fatalf("meta = (%q, %q), want (aider, Work)", acc.app, acc.title)
		}
	})

	t.Run("tie or lower priority does not overwrite existing metadata but fills blanks", func(t *testing.T) {
		var acc statusAccumulator
		acc.add(&AgentStatus{State: "blocked", Kind: "question", Msg: "first"}, "", "FirstTitle")
		// Tie: keeps first status and title, fills empty app.
		acc.add(&AgentStatus{State: "blocked", Kind: "auth", Msg: "second"}, "codex", "SecondTitle")
		// Lower priority: cannot overwrite either app or title.
		acc.add(&AgentStatus{State: "working", Msg: "third"}, "aider", "ThirdTitle")
		if acc.status == nil || acc.status.Msg != "first" || acc.status.Kind != "question" {
			t.Fatalf("status = %+v, want first blocked/question", acc.status)
		}
		if acc.app != "codex" || acc.title != "FirstTitle" {
			t.Fatalf("meta = (%q, %q), want (codex, FirstTitle)", acc.app, acc.title)
		}
	})

	t.Run("nil status still provides fallback metadata and is overwritten by first valid status", func(t *testing.T) {
		var acc statusAccumulator
		acc.add(nil, "fallback-app", "fallback-title")
		acc.add(nil, "ignored-app", "ignored-title")
		if acc.status != nil || acc.app != "fallback-app" || acc.title != "fallback-title" {
			t.Fatalf("after nil adds: status=%+v app=%q title=%q", acc.status, acc.app, acc.title)
		}
		acc.add(&AgentStatus{State: "idle"}, "real-app", "")
		if acc.status == nil || acc.status.State != "idle" || acc.app != "real-app" || acc.title != "fallback-title" {
			t.Fatalf("after valid add: status=%+v app=%q title=%q", acc.status, acc.app, acc.title)
		}
	})
}
