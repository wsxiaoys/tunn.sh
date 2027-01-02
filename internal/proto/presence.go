package proto

import (
	"cmp"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"math/big"
	"slices"
	"strings"
	"time"
)

// Presence and Push envelope bounds.
const (
	MaxPresenceBlobBytes     = 8 * 1024
	MaxPresenceKeyBytes      = 32
	MaxPresenceKeysPerNode   = 8
	MaxPresenceCounterKeys   = 8
	MaxPresenceCounterKeyLen = 24
	MaxPresenceCounterSum    = 32

	MaxPushEnvelopeBytes = 8 * 1024
	MaxPushDismissBytes  = 512
	MaxPushIDBytes       = 64

	// Legacy coding-agent payload limits (kept until T-658 moves agent logic into cmd/tunn-app).
	MaxAgentsPerNode     = 32
	MaxAgentFieldBytes   = 120
	MaxAlertSnippetBytes = 300
	MaxAlertSnippetLines = 5
)

// ValidPresenceKey reports whether key is a valid topic key matching
// ^[a-z0-9][a-z0-9_-]{0,31}$.
func ValidPresenceKey(key string) bool {
	if len(key) == 0 || len(key) > MaxPresenceKeyBytes {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLower && !isDigit {
				return false
			}
		} else if !isLower && !isDigit && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// validPresenceCounterKey reports whether k matches ^[a-z0-9_-]{1,24}$.
func validPresenceCounterKey(k string) bool {
	if len(k) == 0 || len(k) > MaxPresenceCounterKeyLen {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// PresenceCounters carries opt-in, domain-neutral per-state counters on
// TypePresence (e.g. {"working": 1, "blocked": 0}). The relay sums keys across
// online nodes in a room without knowing any domain-specific key names.
type PresenceCounters map[string]uint8

// Valid reports whether c obeys the wire contract: at most 8 keys, each key
// matching ^[a-z0-9_-]{1,24}$, and total sum <= 32.
func (c PresenceCounters) Valid() bool {
	if len(c) > MaxPresenceCounterKeys {
		return false
	}
	sum := 0
	for k, v := range c {
		if !validPresenceCounterKey(k) {
			return false
		}
		sum += int(v)
		if sum > MaxPresenceCounterSum {
			return false
		}
	}
	return true
}

// Clone returns a copy of c, or nil when c is nil.
func (c *PresenceCounters) Clone() *PresenceCounters {
	if c == nil {
		return nil
	}
	out := make(PresenceCounters, len(*c))
	maps.Copy(out, *c)
	return &out
}

// Equal reports whether c and other hold identical counter key/value pairs
// (treating missing keys and explicit 0 values identically).
func (c PresenceCounters) Equal(other PresenceCounters) bool {
	for k, v := range c {
		if other[k] != v {
			return false
		}
	}
	for k, v := range other {
		if c[k] != v {
			return false
		}
	}
	return true
}

// PresenceBlobWithinCap reports whether b is non-nil and marshals to JSON
// within MaxPresenceBlobBytes (8 KiB).
func PresenceBlobWithinCap(b *PresenceBlob) bool {
	if b == nil {
		return false
	}
	raw, err := json.Marshal(b)
	return err == nil && len(raw) <= MaxPresenceBlobBytes
}

// PushEnvelopeWithinCap reports whether env is non-nil, has a non-empty ID
// within MaxPushIDBytes (64 bytes), and marshals to JSON within
// MaxPushEnvelopeBytes (8 KiB).
func PushEnvelopeWithinCap(env *PushEnvelope) bool {
	if env == nil || env.ID == "" || len(env.ID) > MaxPushIDBytes {
		return false
	}
	raw, err := json.Marshal(env)
	return err == nil && len(raw) <= MaxPushEnvelopeBytes
}

// PushDismissWithinCap reports whether d is non-nil, has a non-empty ID
// within MaxPushIDBytes (64 bytes), a non-empty Sig, and marshals to JSON
// within MaxPushDismissBytes (512 bytes).
func PushDismissWithinCap(d *PushDismiss) bool {
	if d == nil || d.ID == "" || len(d.ID) > MaxPushIDBytes || d.Sig == "" {
		return false
	}
	raw, err := json.Marshal(d)
	return err == nil && len(raw) <= MaxPushDismissBytes
}

// Agent is one coding-agent tab reported inside the "agents" presence payload
// ({"agents":[...]}). Kept here until T-658 extracts it into cmd/tunn-app.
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

// AlertPayloadVersion is the current schema version inside a sealed agent push
// plaintext ({"v":1,"agent":{...},"snippet":"..."}).
const AlertPayloadVersion = 1

// AlertPayload is the plaintext JSON carried inside a sealed agent PushEnvelope.
type AlertPayload struct {
	V       int    `json:"v"`
	Agent   Agent  `json:"agent"`
	Snippet string `json:"snippet,omitempty"`
}

// CountAgents summarizes agents into PresenceCounters ("working", "blocked",
// "error", "done"), ignoring idle and unknown states and capping the total at
// MaxAgentsPerNode.
func CountAgents(agents []Agent) PresenceCounters {
	c := PresenceCounters{}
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

// SanitizeAgents validates, prioritizes, and bounds a node's agent snapshot
// before sealing.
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

var (
	// curve25519P is the Curve25519 prime 2^255 - 19.
	curve25519P = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	bigOne      = big.NewInt(1)
)

// Ed25519PubToX25519 converts an Ed25519 public key to its birationally
// equivalent Curve25519 (X25519) public key via u = (1 + y) / (1 - y) mod p.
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
