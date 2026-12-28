package muxer

import (
	"strings"
	"time"
)

// OSC 7501 is the agent-status escape sequence: a program announces what it is
// doing (and whether it needs a human) without any harness hook. The form is
//
//	ESC ] 7501 ; key=value:key=value ( BEL | ESC \ )
//
// with colon-separated pairs:
//
//   - state (required): idle | working | done | blocked | error. A report with
//     an unrecognized state is ignored whole.
//   - kind (optional): permission | question | auth, honored only for blocked.
//   - msg (optional): a one-line human status message.
//
// The muxer's own per-tab records are the only source (see rawStatus in
// muxer.go); the node no longer taps a plain shell's PTY output for it.

// oscMaxMsgRunes caps a status message after it is made one line.
const oscMaxMsgRunes = 200

// State precedence, highest last: idle < done < working < error < blocked.
var stateRank = map[string]int{
	"idle": 0, "done": 1, "working": 2, "error": 3, "blocked": 4,
}

// newAgentStatus builds a validated AgentStatus: the state must be one of the
// five the contract names, and kind is honored only for blocked.
func newAgentStatus(state, kind, msg string) (AgentStatus, bool) {
	if _, ok := stateRank[state]; !ok {
		return AgentStatus{}, false
	}
	st := AgentStatus{State: state, Msg: clampMsg(msg)}
	if state == "blocked" {
		switch kind {
		case "permission", "question", "auth":
			st.Kind = kind
		}
	}
	return st, true
}

// clampMsg makes a status message one line and caps it at oscMaxMsgRunes runes.
func clampMsg(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > oscMaxMsgRunes {
		s = strings.TrimSpace(string(r[:oscMaxMsgRunes]))
	}
	return s
}

// higherStatus is the one of a and b with the higher state precedence (blocked
// > error > working > done > idle), nil-safe.
func higherStatus(a, b *AgentStatus) *AgentStatus {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case stateRank[b.State] > stateRank[a.State]:
		return b
	}
	return a
}

// statusAccumulator rolls up multiple OSC 7501 status records (and their
// optional app/title metadata) by state precedence (blocked > error > working
// > done > idle).
//
// When a record wins with a strictly higher-priority status (or sets the first
// valid status), its non-empty app and title overwrite the accumulated values.
// When a record ties, loses, or carries no valid status, its non-empty app and
// title only fill in empty accumulated fields as a fallback.
type statusAccumulator struct {
	status *AgentStatus
	app    string
	title  string
}

func (a *statusAccumulator) add(st *AgentStatus, app, title string) {
	app = strings.TrimSpace(app)
	title = strings.TrimSpace(title)
	if st != nil {
		next := higherStatus(a.status, st)
		if next != a.status {
			if app != "" {
				a.app = app
			}
			if title != "" {
				a.title = title
			}
		} else {
			if a.app == "" && app != "" {
				a.app = app
			}
			if a.title == "" && title != "" {
				a.title = title
			}
		}
		a.status = next
		return
	}
	if a.app == "" && app != "" {
		a.app = app
	}
	if a.title == "" && title != "" {
		a.title = title
	}
}

// normalizeProgress validates and clones an optional 0..100 progress value,
// returning nil when p is nil or out of range.
func normalizeProgress(p *uint8) *uint8 {
	if p == nil || *p > 100 {
		return nil
	}
	v := *p
	return &v
}

// CloneUint8 returns a copy of p, or nil when p is nil.
func CloneUint8(p *uint8) *uint8 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// NormalizeStatusSince parses an RFC 3339 timestamp (with or without
// fractional seconds) and formats it as UTC RFC 3339 with whole-second
// precision so it always satisfies proto.ValidAgentSince. Returns "" when s
// is empty or invalid.
func NormalizeStatusSince(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return ""
		}
	}
	return t.UTC().Format(time.RFC3339)
}
