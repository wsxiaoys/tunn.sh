package proto

import (
	"cmp"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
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

// Agent sanitization and envelope bounds.
const (
	MaxAgentsPerNode      = 32
	MaxAgentFieldBytes    = 120
	MaxAgentsBlobBytes    = 8 * 1024
	MaxAlertEnvelopeBytes = 8 * 1024
	MaxAlertDismissBytes  = 512
	MaxAlertIDBytes       = 64
	MaxAlertSnippetBytes  = 300
	MaxAlertSnippetLines  = 5
)

// AlertPayloadVersion is the current schema version inside a sealed
// AlertEnvelope plaintext ({"v":1,"agent":{...},"snippet":"..."}).
const AlertPayloadVersion = 1

// AlertPayload is the plaintext JSON carried inside a sealed AlertEnvelope.
type AlertPayload struct {
	V       int    `json:"v"`
	Agent   Agent  `json:"agent"`
	Snippet string `json:"snippet,omitempty"`
}

// AgentCounts carries opt-in, desensitized per-state agent counts for Live
// Activity / Live Status updates. Attached on TypeAgents only when a room has
// at least one opted-in live subscriber (Msg.LiveCounts on TypeWelcome /
// TypeKeys).
type AgentCounts struct {
	Working uint8 `json:"working,omitempty"`
	Blocked uint8 `json:"blocked,omitempty"`
	Error   uint8 `json:"error,omitempty"`
	Done    uint8 `json:"done,omitempty"`
}

// CountAgents summarizes agents into working, blocked, error, and done counts,
// ignoring idle and unknown states and capping the total at MaxAgentsPerNode.
func CountAgents(agents []Agent) AgentCounts {
	var c AgentCounts
	total := 0
	for _, a := range agents {
		if total >= MaxAgentsPerNode {
			break
		}
		switch a.State {
		case "working":
			c.Working++
			total++
		case "blocked":
			c.Blocked++
			total++
		case "error":
			c.Error++
			total++
		case "done":
			c.Done++
			total++
		}
	}
	return c
}

// Valid reports whether the sum of counts stays within MaxAgentsPerNode.
func (c AgentCounts) Valid() bool {
	return int(c.Working)+int(c.Blocked)+int(c.Error)+int(c.Done) <= MaxAgentsPerNode
}

// Active returns the number of active (working, blocked, or error) agents.
func (c AgentCounts) Active() int {
	return int(c.Working) + int(c.Blocked) + int(c.Error)
}

// Equal reports whether c and other hold identical counts.
func (c AgentCounts) Equal(other AgentCounts) bool {
	return c == other
}

// Clone returns a shallow copy of c, or nil when c is nil.
func (c *AgentCounts) Clone() *AgentCounts {
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}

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

// AgentSinceTime parses a non-empty RFC3339 Agent.Since timestamp (within 64
// bytes). Returns (zero, false) when s is empty or invalid.
func AgentSinceTime(s string) (time.Time, bool) {
	t, hasSince, ok := parseAgentSince(s)
	if !ok || !hasSince {
		return time.Time{}, false
	}
	return t, true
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
	// RFC 3339 restricts timezone offset hours to 00..23; Go's time.Parse
	// accepts +24:00 / -24:00, so reject out-of-range offsets explicitly.
	if _, offset := t.Zone(); offset <= -24*3600 || offset >= 24*3600 {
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
// truncates tab/title/app/workspace/workspace_label/cwd/cwd_label/msg to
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

// CleanAlertSnippet sanitizes a multi-line alert screen-tail snippet: it
// normalizes line endings, strips C0/DEL/C1 control characters (preserving
// '\n'), trims each line and drops blank lines, keeps at most the last
// maxLines lines, and caps the result to maxBytes UTF-8 bytes without splitting
// a multi-byte rune.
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

// SanitizeAlertPayload validates and sanitizes an alert plaintext payload
// ({"v":1,"agent":{...},"snippet":"..."}) using SanitizeAgents (which enforces
// ValidAgentState, ValidAgentKind, ValidAgentSince, progress bounds,
// control-byte stripping, and MaxAgentFieldBytes truncation) and
// CleanAlertSnippet (preserving '\n', capping to MaxAlertSnippetLines and
// MaxAlertSnippetBytes). Returns ok=false if the version is unsupported or the
// agent fails validation.
func SanitizeAlertPayload(p AlertPayload) (AlertPayload, bool) {
	if p.V != AlertPayloadVersion {
		return AlertPayload{}, false
	}
	san, ok := SanitizeAgents([]Agent{p.Agent})
	if !ok || len(san) != 1 {
		return AlertPayload{}, false
	}
	// Keep top-level AlertPayload.Snippet as the single source of truth so
	// sealed push envelopes never duplicate the snippet inside agent.snippet.
	san[0].Snippet = ""
	return AlertPayload{
		V:       AlertPayloadVersion,
		Agent:   san[0],
		Snippet: CleanAlertSnippet(p.Snippet, MaxAlertSnippetLines, MaxAlertSnippetBytes),
	}, true
}

// AlertEnvelopeWithinCap reports whether env is non-nil, has a non-empty ID
// within MaxAlertIDBytes (64 bytes), and marshals to JSON within
// MaxAlertEnvelopeBytes (8 KiB).
func AlertEnvelopeWithinCap(env *AlertEnvelope) bool {
	if env == nil || env.ID == "" || len(env.ID) > MaxAlertIDBytes {
		return false
	}
	raw, err := json.Marshal(env)
	return err == nil && len(raw) <= MaxAlertEnvelopeBytes
}

// AlertDismissWithinCap reports whether d is non-nil, has a non-empty ID
// within MaxAlertIDBytes (64 bytes), a non-empty Sig, and marshals to JSON
// within MaxAlertDismissBytes (512 bytes).
func AlertDismissWithinCap(d *AlertDismiss) bool {
	if d == nil || d.ID == "" || len(d.ID) > MaxAlertIDBytes || d.Sig == "" {
		return false
	}
	raw, err := json.Marshal(d)
	return err == nil && len(raw) <= MaxAlertDismissBytes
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

var (
	// curve25519P is the Curve25519 prime 2^255 - 19.
	curve25519P = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	bigOne      = big.NewInt(1)
)

// Ed25519PubToX25519 converts an Ed25519 public key to its birationally
// equivalent Curve25519 (X25519) public key via u = (1 + y) / (1 - y) mod p.
// Returns false for invalid lengths or degenerate/low-order keys (y ≡ 1 mod p,
// where 1 - y has no modular inverse) instead of panicking.
func Ed25519PubToX25519(pub ed25519.PublicKey) ([32]byte, bool) {
	if len(pub) != ed25519.PublicKeySize {
		return [32]byte{}, false
	}
	var yLE [32]byte
	copy(yLE[:], pub)
	yLE[31] &^= 0x80 // clear sign bit

	var yBE [32]byte
	for i := range 32 {
		yBE[i] = yLE[31-i]
	}
	y := new(big.Int).SetBytes(yBE[:])

	den := new(big.Int).Sub(bigOne, y)
	den.Mod(den, curve25519P)
	inv := new(big.Int).ModInverse(den, curve25519P)
	if inv == nil {
		return [32]byte{}, false
	}
	num := new(big.Int).Add(bigOne, y)
	num.Mod(num, curve25519P)

	u := new(big.Int).Mul(num, inv)
	u.Mod(u, curve25519P)

	var uBE, uLE [32]byte
	u.FillBytes(uBE[:])
	for i := range 32 {
		uLE[i] = uBE[31-i]
	}
	return uLE, true
}
