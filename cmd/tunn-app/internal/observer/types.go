package observer

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"
)

const (
	MaxAgentsPerNode     = 32
	MaxAgentFieldBytes   = 120
	MaxAlertSnippetBytes = 300
	MaxAlertSnippetLines = 5
	AlertPayloadVersion  = 1
)

// Agent is one coding-agent tab entry serialized inside the "agents" presence
// payload ({"agents":[...]}). Self-contained in tunn-app (zero internal/proto import).
type Agent struct {
	Tab            string `json:"tab"`
	Title          string `json:"title,omitempty"`
	App            string `json:"app,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	WorkspaceLabel string `json:"workspace_label,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	CwdLabel       string `json:"cwd_label,omitempty"`
	State          string `json:"state"`
	Kind           string `json:"kind,omitempty"`
	Msg            string `json:"msg,omitempty"`
	PrevMsg        bool   `json:"prev_msg,omitempty"`
	Progress       *uint8 `json:"progress,omitempty"`
	Since          string `json:"since,omitempty"`
	Snippet        string `json:"snippet,omitempty"`
}

// AlertPayload is the plaintext JSON sent to POST /v1/push for one-shot alerts.
type AlertPayload struct {
	V       int    `json:"v"`
	Agent   Agent  `json:"agent"`
	Snippet string `json:"snippet,omitempty"`
}

// CountAgents summarizes agents into generic presence counters
// ({"working":...,"blocked":...,"error":...,"done":...}).
func CountAgents(agents []Agent) map[string]uint8 {
	c := map[string]uint8{
		"working": 0,
		"blocked": 0,
		"error":   0,
		"done":    0,
	}
	total := 0
	for _, a := range agents {
		if total >= MaxAgentsPerNode {
			break
		}
		switch a.State {
		case "working", "blocked", "error", "done":
			c[a.State]++
			total++
		}
	}
	return c
}

func validAgentState(s string) bool {
	switch s {
	case "idle", "working", "blocked", "done", "error":
		return true
	}
	return false
}

func validAgentKind(state, kind string) bool {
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
	if _, offset := t.Zone(); offset <= -24*3600 || offset >= 24*3600 {
		return time.Time{}, false, false
	}
	return t, true, true
}

func agentSinceTime(s string) (time.Time, bool) {
	t, hasSince, ok := parseAgentSince(s)
	if !ok || !hasSince {
		return time.Time{}, false
	}
	return t, true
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
			c = a.since.Compare(b.since)
		} else {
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

// SanitizeAgents validates, prioritizes, and bounds a node's agent snapshot.
func SanitizeAgents(in []Agent) ([]Agent, bool) {
	ranked := make([]rankedAgent, len(in))
	for i, a := range in {
		t, hasSince, ok := parseAgentSince(a.Since)
		if !validAgentState(a.State) || !validAgentKind(a.State, a.Kind) || !ok {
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
			Cwd:            cleanAgentField(a.Cwd, MaxAgentFieldBytes),
			CwdLabel:       cleanAgentField(a.CwdLabel, MaxAgentFieldBytes),
			State:          a.State,
			Kind:           a.Kind,
			Msg:            msg,
			PrevMsg:        prevMsg,
			Progress:       progress,
			Since:          a.Since,
			Snippet:        CleanAlertSnippet(a.Snippet, MaxAlertSnippetLines, MaxAlertSnippetBytes),
		})
	}
	return out, true
}

// AgentsEqual reports whether a and b hold identical Agent slices.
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
		a.Cwd != b.Cwd ||
		a.CwdLabel != b.CwdLabel ||
		a.State != b.State ||
		a.Kind != b.Kind ||
		a.Msg != b.Msg ||
		a.PrevMsg != b.PrevMsg ||
		a.Since != b.Since ||
		a.Snippet != b.Snippet {
		return false
	}
	if a.Progress == nil || b.Progress == nil {
		return a.Progress == b.Progress
	}
	return *a.Progress == *b.Progress
}

func cleanAgentField(s string, maxBytes int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
	return truncateUTF8(s, maxBytes)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && (s[i]&0xc0) == 0x80 {
		i--
	}
	return s[:i]
}

// CleanAlertSnippet sanitizes a multi-line alert screen-tail snippet.
func CleanAlertSnippet(s string, maxLines, maxBytes int) string {
	if s == "" || maxLines <= 0 || maxBytes <= 0 {
		return ""
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	rawLines := strings.Split(s, "\n")
	lines := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		cleaned := strings.Map(func(r rune) rune {
			if r == '\t' {
				return ' '
			}
			if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
				return -1
			}
			return r
		}, line)
		cleaned = strings.TrimSpace(cleaned)
		if cleaned == "" {
			continue
		}
		lines = append(lines, cleaned)
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	joined := strings.Join(lines, "\n")
	if len(joined) <= maxBytes {
		return joined
	}
	return strings.TrimRight(truncateUTF8(joined, maxBytes), " \t\n")
}

// SanitizeAlertPayload validates and sanitizes an alert plaintext payload.
func SanitizeAlertPayload(p AlertPayload) (AlertPayload, bool) {
	if p.V != AlertPayloadVersion {
		return AlertPayload{}, false
	}
	san, ok := SanitizeAgents([]Agent{p.Agent})
	if !ok || len(san) != 1 {
		return AlertPayload{}, false
	}
	san[0].Snippet = ""
	return AlertPayload{
		V:       AlertPayloadVersion,
		Agent:   san[0],
		Snippet: CleanAlertSnippet(p.Snippet, MaxAlertSnippetLines, MaxAlertSnippetBytes),
	}, true
}

// AlertID derives the opaque 32-char lowercase hex dedup/collapse ID for an
// alert: hex(sha256(roomID+"\x00"+nodeName+"\x00"+tab+"\x00"+state+"\x00"+since)[:16]).
func AlertID(roomID, nodeName, tab, state, since string) string {
	h := sha256.New()
	h.Write([]byte(roomID))
	h.Write([]byte{0})
	h.Write([]byte(nodeName))
	h.Write([]byte{0})
	h.Write([]byte(tab))
	h.Write([]byte{0})
	h.Write([]byte(state))
	h.Write([]byte{0})
	h.Write([]byte(since))
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return hex.EncodeToString(sum[:16])
}
