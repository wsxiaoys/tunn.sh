package proto

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Agent is one coding-agent tab reported by a node inside the sealed
// TypeAgents payload ({"agents":[...]}).
type Agent struct {
	Tab            string `json:"tab"`
	Title          string `json:"title,omitempty"`
	App            string `json:"app,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	WorkspaceLabel string `json:"workspace_label,omitempty"`
	CwdLabel       string `json:"cwd_label,omitempty"`
	State          string `json:"state"`
	Kind           string `json:"kind,omitempty"`
	Msg            string `json:"msg,omitempty"`
	PrevMsg        bool   `json:"prev_msg,omitempty"`
	Progress       *uint8 `json:"progress,omitempty"`
	Since          string `json:"since,omitempty"`
}

// Agent sanitization and envelope bounds.
const (
	MaxAgentsPerNode   = 32
	MaxAgentFieldBytes = 120
	MaxAgentsBlobBytes = 8 * 1024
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
	_, _, ok := parseAgentSince(s)
	return ok
}

func parseAgentSince(s string) (time.Time, bool, bool) {
	if s == "" {
		return time.Time{}, false, true
	}
	if len(s) > 64 {
		return time.Time{}, false, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false, false
	}
	return t, true, true
}

func agentStateRank(state string) int {
	switch state {
	case "blocked":
		return 0
	case "error":
		return 1
	case "done":
		return 2
	case "working":
		return 3
	case "idle":
		return 4
	default:
		return 5
	}
}

type rankedAgent struct {
	agent    Agent
	rank     int
	since    time.Time
	hasSince bool
}

func compareRankedAgents(a, b rankedAgent) int {
	if c := cmp.Compare(a.rank, b.rank); c != 0 {
		return c
	}
	if a.hasSince != b.hasSince {
		if a.hasSince {
			return -1
		}
		return 1
	}
	if a.hasSince {
		var c int
		if a.agent.State == "blocked" {
			// Oldest first: longest-waiting blocked agent preserved first.
			c = a.since.Compare(b.since)
		} else {
			// Newest first for error, done, working, idle.
			c = b.since.Compare(a.since)
		}
		if c != 0 {
			return c
		}
	}
	if c := cmp.Compare(a.agent.Tab, b.agent.Tab); c != 0 {
		return c
	}
	return cmp.Compare(a.agent.Title, b.agent.Title)
}

// SanitizeAgents validates, prioritizes, and bounds a node's agent snapshot on
// the node before sealing (the edge is a blind relay): checks every agent's
// state, kind, progress (0..100), and RFC3339 since BEFORE sorting and capping
// the list to MaxAgentsPerNode (32), then strips control bytes from and
// truncates tab/title/app/workspace/workspace_label/cwd_label/msg to
// MaxAgentFieldBytes (120 bytes, UTF-8 safe).
//
// Agents are sorted on a copy (the caller's slice is not mutated) by attention
// urgency before capping so urgent agents are never dropped behind less urgent
// tabs when MaxAgentsPerNode or MaxAgentsBlobBytes trims the tail:
//   - State: blocked < error < done < working < idle
//   - Within blocked: oldest Since first (longest waiting preserved first)
//   - Within error, done, working, idle: newest Since first
//   - Empty Since sorts after non-empty Since
//   - Tie-break: Tab ascending, then Title ascending
//
// If any entry has an invalid state, kind, progress, or since, ok is false and
// the caller must drop the message.
func SanitizeAgents(in []Agent) ([]Agent, bool) {
	ranked := make([]rankedAgent, len(in))
	for i, a := range in {
		t, hasSince, ok := parseAgentSince(a.Since)
		if !ValidAgentState(a.State) || !ValidAgentKind(a.State, a.Kind) || !ok {
			return nil, false
		}
		if a.Progress != nil && *a.Progress > 100 {
			return nil, false
		}
		ranked[i] = rankedAgent{
			agent:    a,
			rank:     agentStateRank(a.State),
			since:    t,
			hasSince: hasSince,
		}
	}
	slices.SortStableFunc(ranked, compareRankedAgents)

	n := len(ranked)
	if n > MaxAgentsPerNode {
		n = MaxAgentsPerNode
	}
	out := make([]Agent, 0, n)
	for _, r := range ranked[:n] {
		a := r.agent
		msg := cleanAgentField(a.Msg, MaxAgentFieldBytes)
		prevMsg := a.PrevMsg
		if msg == "" {
			prevMsg = false
		}
		var progress *uint8
		if a.Progress != nil {
			v := *a.Progress
			progress = &v
		}
		out = append(out, Agent{
			Tab:            cleanAgentField(a.Tab, MaxAgentFieldBytes),
			Title:          cleanAgentField(a.Title, MaxAgentFieldBytes),
			App:            cleanAgentField(a.App, MaxAgentFieldBytes),
			Workspace:      cleanAgentField(a.Workspace, MaxAgentFieldBytes),
			WorkspaceLabel: cleanAgentField(a.WorkspaceLabel, MaxAgentFieldBytes),
			CwdLabel:       cleanAgentField(a.CwdLabel, MaxAgentFieldBytes),
			State:          a.State,
			Kind:           a.Kind,
			Msg:            msg,
			PrevMsg:        prevMsg,
			Progress:       progress,
			Since:          a.Since,
		})
	}
	return out, true
}

// AgentsEqual reports whether a and b hold identical Agent slices, comparing
// optional Progress pointers by value rather than pointer address.
func AgentsEqual(a, b []Agent) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !agentEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func agentEqual(a, b Agent) bool {
	if a.Tab != b.Tab ||
		a.Title != b.Title ||
		a.App != b.App ||
		a.Workspace != b.Workspace ||
		a.WorkspaceLabel != b.WorkspaceLabel ||
		a.CwdLabel != b.CwdLabel ||
		a.State != b.State ||
		a.Kind != b.Kind ||
		a.Msg != b.Msg ||
		a.PrevMsg != b.PrevMsg ||
		a.Since != b.Since {
		return false
	}
	if a.Progress == nil || b.Progress == nil {
		return a.Progress == b.Progress
	}
	return *a.Progress == *b.Progress
}

// cleanAgentField strips control characters (C0, DEL, C1) from a node-reported
// agent field before sealing so a title cannot forge lines or inject terminal
// escapes when rendered by a client, then caps it to maxBytes without splitting
// a multi-byte UTF-8 rune. Printable text (including spaces and non-ASCII) is
// preserved.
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
