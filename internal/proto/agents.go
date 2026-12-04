package proto

import (
	"strings"
	"time"
)

// Agent is one coding-agent tab reported by a node over the control stream
// (TypeAgents), persisted in Redis (tunn:node:<key>:agents), and surfaced under
// each online node in `info --json`. Msg (AgentStatus.Msg) is explicitly
// omitted: the relay carries only structured status metadata.
type Agent struct {
	Tab            string `json:"tab"`
	Title          string `json:"title,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	WorkspaceLabel string `json:"workspace_label,omitempty"`
	Harness        string `json:"harness,omitempty"`
	State          string `json:"state"`
	Kind           string `json:"kind,omitempty"`
	Since          string `json:"since,omitempty"`
}

// Agent sanitization bounds.
const (
	MaxAgentsPerNode   = 32
	MaxAgentFieldBytes = 120
)

// ValidAgentState reports whether s is one of the five contract agent states.
func ValidAgentState(s string) bool {
	switch s {
	case "idle", "working", "blocked", "done", "error":
		return true
	}
	return false
}

// ValidAgentKind reports whether kind is valid for state: empty is always
// valid; "permission", "question", and "auth" are valid only when state is
// "blocked".
func ValidAgentKind(state, kind string) bool {
	if kind == "" {
		return true
	}
	if state != "blocked" {
		return false
	}
	switch kind {
	case "permission", "question", "auth":
		return true
	}
	return false
}

// ValidAgentSince reports whether since is either empty or a valid RFC3339
// timestamp (within 64 bytes).
func ValidAgentSince(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 64 {
		return false
	}
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}

// SanitizeAgents validates and bounds a node's agent snapshot on the server:
// checks every agent's state, kind, and RFC3339 since BEFORE capping the list
// to MaxAgentsPerNode (32), then strips control bytes from and truncates
// tab/title/workspace/workspace_label/harness to MaxAgentFieldBytes (120 bytes,
// UTF-8 safe). If any entry has an invalid state, kind, or since, ok is false
// and the caller must drop the message.
func SanitizeAgents(in []Agent) ([]Agent, bool) {
	for _, a := range in {
		if !ValidAgentState(a.State) || !ValidAgentKind(a.State, a.Kind) || !ValidAgentSince(a.Since) {
			return nil, false
		}
	}
	n := len(in)
	if n > MaxAgentsPerNode {
		n = MaxAgentsPerNode
	}
	out := make([]Agent, 0, n)
	for _, a := range in[:n] {
		out = append(out, Agent{
			Tab:            cleanAgentField(a.Tab, MaxAgentFieldBytes),
			Title:          cleanAgentField(a.Title, MaxAgentFieldBytes),
			Workspace:      cleanAgentField(a.Workspace, MaxAgentFieldBytes),
			WorkspaceLabel: cleanAgentField(a.WorkspaceLabel, MaxAgentFieldBytes),
			Harness:        cleanAgentField(a.Harness, MaxAgentFieldBytes),
			State:          a.State,
			Kind:           a.Kind,
			Since:          a.Since,
		})
	}
	return out, true
}

// cleanAgentField strips control characters (C0, DEL, C1) from a node-reported
// agent field so a title or harness cannot forge lines or inject terminal
// escapes into the plain-text `info` output, then caps it to maxBytes without
// splitting a multi-byte UTF-8 rune. Printable text (including spaces and
// non-ASCII) is preserved.
func cleanAgentField(s string, maxBytes int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
	return truncateUTF8(s, maxBytes)
}

// truncateUTF8 caps s to at most maxBytes bytes without splitting a multi-byte
// UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// Walk back from maxBytes while on a UTF-8 continuation byte (10xxxxxx).
	i := maxBytes
	for i > 0 && (s[i]&0xc0) == 0x80 {
		i--
	}
	return s[:i]
}
