package node

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// ── conversation wire model ────────────────────────────────────────────────

// convMessage is one conversation message as a client reads it: a clean text
// body with every tool call's detail already dropped. Thinking carries the
// harness's optional reasoning text, kept apart so the UI can collapse it by
// default. Tools names the tool calls that led to this step, one entry per
// call in call order (a call the transcript writes twice counts once; a tool
// called twice is listed twice), so the client can render a quiet
// "Read ×2 · Bash ×1" row. Arguments and results never leave the node.
type convMessage struct {
	ID       string   `json:"id"`
	Role     string   `json:"role"`
	Text     string   `json:"text"`
	Thinking string   `json:"thinking,omitempty"`
	Tools    []string `json:"tools,omitempty"`
	TS       int64    `json:"ts,omitempty"`

	// toolIDs parallels Tools with each call's own id ("" when the harness
	// names none); it is how a repeated call is recognised.
	toolIDs []string
}

// convMessageLimit bounds one reset fetch: the most recent messages only.
const convMessageLimit = 100

// convTextLimit bounds the total text one response carries, so a single JSON
// line stays reasonable (the wire contract caps it at ~512 KiB).
const convTextLimit = 256 << 10

// convByteLimit bounds one reset fetch's transcript read: a long session is
// tailed from its last bytes rather than loaded whole.
const convByteLimit = 4 << 20

// conversation harness names, as they appear on TermState / Tab and on the
// conversation reply.
const (
	harnessClaude   = "claude"
	harnessCodex    = "codex"
	harnessOpencode = "opencode"
	harnessPi       = "pi"
)

// ── XML magic blocks ───────────────────────────────────────────────────────

// magicTags are harness-injected wrapper elements whose content is never
// conversation: prompts, memories, environment notes and command echoes the
// agent's own tooling splices around real user text. They are stripped before
// a message reaches a client, so none of them can render as a fake bubble.
var magicTags = []string{
	"system-reminder",
	"recalled-memory",
	"memory_notice",
	"local-command-caveat",
	"command-name",
	"command-message",
	"task-notification",
	"environment_context",
	"INSTRUCTIONS",
	"permissions instructions",
	"conversation_history",
	"peer_message",
	"goal_stall_check",
	"system-interrupt",
	"ultrawork-mode",
}

// stripMagic removes every known harness-injected wrapper from s — opening /
// closing pair and anything between them, plus a bare opening tag whose close
// tag is missing (only the tag is dropped then, never the text after it).
// A tag name must end at a boundary so "<command-name-x>" is left alone.
func stripMagic(s string) string {
	for _, tag := range magicTags {
		s = stripTag(s, tag)
	}
	return collapseBlank(s)
}

// stripTag removes one tag's wrapper from s. A name that merely starts with
// tag ("<command-name-x>") is not a match.
func stripTag(s, tag string) string {
	open := "<" + tag
	elem := "</" + tag + ">"
	var b strings.Builder
	for {
		i := strings.Index(s, open)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		after := s[i+len(open):]
		if after != "" && !isTagBound(after[0]) {
			b.WriteString(s[:i+len(open)])
			s = after
			continue
		}
		b.WriteString(s[:i])
		gt := strings.IndexByte(after, '>')
		if gt < 0 { // an unterminated tag: nothing more can be safely cut
			return b.String()
		}
		if gt > 0 && after[gt-1] == '/' { // self-closing: drop the tag alone
			s = after[gt+1:]
			continue
		}
		body := after[gt+1:]
		if j := strings.Index(body, elem); j >= 0 {
			s = body[j+len(elem):]
			continue
		}
		s = body // no close tag: keep the body, the wrapper alone was noise
	}
}

func isTagBound(b byte) bool {
	return b == '>' || b == '/' || b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// collapseBlank trims s and folds runs of blank lines into one, so stripping
// wrappers out of the middle of a message does not leave a hole behind.
func collapseBlank(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return s
}

// ── transcript reading ─────────────────────────────────────────────────────

// transcript is one harness's session: the file to tail (path) or the SQLite
// database to query (db), and the opaque session id used to detect a switch.
// Exactly one of path and db is set.
type transcript struct {
	harness   string
	path      string
	db        string
	sessionID string
}

// parseTranscript reads a harness's transcript bytes into clean messages and
// the latest model it names. Unknown lines are skipped rather than failing the
// whole read, so one new field upstream never blanks a conversation.
func parseTranscript(harness string, data []byte) ([]convMessage, string) {
	var msgs []convMessage
	var model string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m convMessage
		var ok bool
		var lineModel string
		switch harness {
		case harnessClaude:
			m, lineModel, ok = parseClaudeLine(line)
		case harnessCodex:
			m, lineModel, ok = parseCodexLine(line)
		case harnessPi:
			m, lineModel, ok = parsePiLine(line)
		default:
			m, lineModel, ok = parseClaudeLine(line)
		}
		if lineModel != "" {
			model = lineModel
		}
		if !ok {
			continue
		}
		m.Text = stripMagic(m.Text)
		m.Thinking = stripMagic(m.Thinking)
		if m.Role == "user" && m.Text == "" {
			continue // a tool_result-only or wrapper-only user turn
		}
		if m.Text == "" && m.Thinking == "" && len(m.Tools) == 0 {
			continue
		}
		msgs = append(msgs, m)
	}
	return coalesce(msgs), model
}

// coalesce splits a turn's assistant output at its steps. Every fragment that
// carries body text is a message of its own, so "let me look", the tool calls,
// and the answer that follows read as two bubbles — the way the harness's own
// TUI shows them. A fragment with no body text (a codex reasoning record, a
// pi thinking + toolCall record, a Claude tool_use record) is not a step by
// itself: it folds forward into the next text-bearing fragment, whose
// reasoning and tool calls it was, and that message keeps the first
// fragment's id and timestamp. A text-less run with no text after it (the
// read ends while the agent's tools are still running) stands alone.
func coalesce(msgs []convMessage) []convMessage {
	out := msgs[:0]
	var pending *convMessage
	for _, m := range msgs {
		switch {
		case m.Role != "assistant":
			if pending != nil {
				out = append(out, *pending)
				pending = nil
			}
		case m.Text == "":
			if pending == nil {
				p := m
				pending = &p
			} else {
				*pending = mergeMessage(*pending, m)
			}
			continue
		case pending != nil:
			m = mergeMessage(*pending, m)
			pending = nil
		}
		out = append(out, m)
	}
	if pending != nil {
		out = append(out, *pending)
	}
	return out
}

// mergeMessage folds fragment b into a: text and thinking join, tool calls
// append in order (a call whose id a already lists is not counted again), and
// a keeps its id and, when it has one, its timestamp.
func mergeMessage(a, b convMessage) convMessage {
	a.Text = joinText(a.Text, b.Text)
	a.Thinking = joinText(a.Thinking, b.Thinking)
	if a.TS == 0 {
		a.TS = b.TS
	}
	tools := append([]string(nil), a.Tools...)
	ids := append([]string(nil), a.toolIDs...)
	for i, name := range b.Tools {
		id := ""
		if i < len(b.toolIDs) {
			id = b.toolIDs[i]
		}
		tools, ids = addTool(tools, ids, name, id)
	}
	a.Tools, a.toolIDs = tools, ids
	return a
}

// addTool appends one tool call's name unless the call's (non-empty) id is
// already listed: a call is counted once however often it is written.
func addTool(tools, ids []string, name, id string) ([]string, []string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return tools, ids
	}
	if id != "" {
		for _, have := range ids {
			if have == id {
				return tools, ids
			}
		}
	}
	return append(tools, name), append(ids, id)
}

func joinText(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "\n\n" + b
}

// ── content blocks ─────────────────────────────────────────────────────────

// contentBlock is one entry of a rich content array. Every harness spells the
// text and thinking fields the same way; a tool call contributes only its
// name (and its id, so it counts once), never its arguments or result.
type contentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Thinking string `json:"thinking"`
	// A tool call: Claude's tool_use and Pi's toolCall name it name / id,
	// OpenCode's tool part tool / callID.
	Name   string `json:"name"`
	ID     string `json:"id"`
	Tool   string `json:"tool"`
	CallID string `json:"callID"`
	// Codex names the reasoning list "summary", each entry a summary_text.
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
}

// contentText folds a message body — a bare string, or an array of blocks —
// into its text and thinking parts, plus the names (and ids) of the tool calls
// it makes, in call order. A tool_result block and every call's arguments
// contribute nothing, which is how tool detail stays out of the conversation.
func contentText(raw json.RawMessage) (text, thinking string, tools, toolIDs []string) {
	if len(raw) == 0 {
		return "", "", nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s), "", nil, nil
	}
	var blocks []contentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return "", "", nil, nil
	}
	var t, th []string
	for _, b := range blocks {
		switch b.Type {
		case "tool_use", "toolCall", "tool_call", "function_call":
			tools, toolIDs = addTool(tools, toolIDs, b.Name, b.ID)
		case "tool":
			tools, toolIDs = addTool(tools, toolIDs, firstNonEmpty(b.Tool, b.Name), firstNonEmpty(b.CallID, b.ID))
		case "text", "input_text", "output_text":
			if v := strings.TrimSpace(b.Text); v != "" {
				t = append(t, v)
			}
		case "thinking", "reasoning":
			if v := strings.TrimSpace(b.Thinking); v != "" {
				th = append(th, v)
			}
			for _, sp := range b.Summary {
				if v := strings.TrimSpace(sp.Text); v != "" {
					th = append(th, v)
				}
			}
		case "summary_text", "summary":
			// Codex writes reasoning as a summary list whose entries carry
			// their text in the ordinary text field.
			if v := strings.TrimSpace(firstNonEmpty(b.Thinking, b.Text)); v != "" {
				th = append(th, v)
			}
			for _, sp := range b.Summary {
				if v := strings.TrimSpace(sp.Text); v != "" {
					th = append(th, v)
				}
			}
		}
	}
	return strings.Join(t, "\n\n"), strings.Join(th, "\n\n"), tools, toolIDs
}

// assistantTools keeps a record's tool calls only on an assistant message: a
// user turn's body never names a call the agent made.
func assistantTools(role string, tools, ids []string) ([]string, []string) {
	if role != "assistant" {
		return nil, nil
	}
	return tools, ids
}

// ── per-harness line parsers ───────────────────────────────────────────────

// claudeLine is one Claude Code transcript record. The role and body live
// under "message", everything else is metadata.
type claudeLine struct {
	Type      string `json:"type"`
	UUID      string `json:"uuid"`
	Timestamp string `json:"timestamp"`
	IsMeta    bool   `json:"isMeta"`
	SessionID string `json:"sessionId"`
	Message   *struct {
		Role    string          `json:"role"`
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

func parseClaudeLine(line string) (convMessage, string, bool) {
	var l claudeLine
	if json.Unmarshal([]byte(line), &l) != nil || l.Message == nil {
		return convMessage{}, "", false
	}
	if l.IsMeta {
		return convMessage{}, "", false
	}
	role := l.Message.Role
	if role == "" {
		role = l.Type
	}
	if role != "user" && role != "assistant" {
		return convMessage{}, "", false
	}
	text, thinking, tools, ids := contentText(l.Message.Content)
	tools, ids = assistantTools(role, tools, ids)
	return convMessage{
		ID:       firstNonEmpty(l.UUID, hashID(line)),
		Role:     role,
		Text:     text,
		Thinking: thinking,
		Tools:    tools,
		TS:       parseTS(l.Timestamp),
		toolIDs:  ids,
	}, l.Message.Model, true
}

// codexLine is one Codex CLI rollout record: the interesting material is in
// the payload, discriminated by its own "type".
type codexLine struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   *struct {
		Type string `json:"type"`
		Role string `json:"role"`
		// A message's body, and a reasoning turn's list of summaries.
		Content json.RawMessage   `json:"content"`
		Summary json.RawMessage   `json:"summary"`
		Model   string            `json:"model"`
		ID      string            `json:"id"`
		Meta    map[string]string `json:"-"`
		// A function_call / custom_tool_call's tool name and call id.
		Name   string `json:"name"`
		CallID string `json:"call_id"`
	} `json:"payload"`
}

func parseCodexLine(line string) (convMessage, string, bool) {
	var l codexLine
	if json.Unmarshal([]byte(line), &l) != nil || l.Payload == nil {
		return convMessage{}, "", false
	}
	p := l.Payload
	// Some records put their discriminator on the payload, some on the
	// record itself; read whichever names one.
	pt := p.Type
	if pt == "" {
		pt = l.Type
	}
	switch pt {
	case "message":
		if p.Role != "user" && p.Role != "assistant" {
			return convMessage{}, "", false
		}
		text, thinking, _, _ := contentText(p.Content)
		return convMessage{
			ID:       firstNonEmpty(p.ID, hashID(line)),
			Role:     p.Role,
			Text:     text,
			Thinking: thinking,
			TS:       parseTS(l.Timestamp),
		}, "", true
	case "function_call", "custom_tool_call", "local_shell_call":
		// Codex writes each tool call as a record of its own: only its name
		// reaches the client, and coalesce folds it into the step it led to.
		name := p.Name
		if name == "" && pt == "local_shell_call" {
			name = "shell"
		}
		tools, ids := addTool(nil, nil, name, firstNonEmpty(p.CallID, p.ID))
		if len(tools) == 0 {
			return convMessage{}, "", false
		}
		return convMessage{
			ID:      firstNonEmpty(p.ID, hashID(line)),
			Role:    "assistant",
			Tools:   tools,
			TS:      parseTS(l.Timestamp),
			toolIDs: ids,
		}, "", true
	case "reasoning":
		_, thinking, _, _ := contentText(p.Summary)
		if thinking == "" {
			return convMessage{}, "", false
		}
		return convMessage{
			ID:       firstNonEmpty(p.ID, hashID(line)),
			Role:     "assistant",
			Thinking: thinking,
			TS:       parseTS(l.Timestamp),
		}, "", true
	case "turn_context":
		return convMessage{}, p.Model, false
	}
	return convMessage{}, "", false
}

// piLine is one Pi session record. Pi writes a role-tagged object whose body
// is either a bare string or the same block array the other harnesses use.
type piLine struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Timestamp string          `json:"timestamp"`
	Content   json.RawMessage `json:"content"`
	Message   json.RawMessage `json:"message"`
	Model     string          `json:"model"`
}

func parsePiLine(line string) (convMessage, string, bool) {
	var l piLine
	if json.Unmarshal([]byte(line), &l) != nil {
		return convMessage{}, "", false
	}
	body := l.Content
	role := l.Role
	model := l.Model
	if len(l.Message) > 0 {
		var inner struct {
			Role    string          `json:"role"`
			Model   string          `json:"model"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(l.Message, &inner) == nil {
			body = inner.Content
			if inner.Role != "" {
				role = inner.Role
			}
			if inner.Model != "" {
				model = inner.Model
			}
		}
	}
	if role != "user" && role != "assistant" {
		return convMessage{}, "", false
	}
	text, thinking, tools, ids := contentText(body)
	tools, ids = assistantTools(role, tools, ids)
	return convMessage{
		ID:       hashID(line),
		Role:     role,
		Text:     text,
		Thinking: thinking,
		Tools:    tools,
		TS:       parseTS(l.Timestamp),
		toolIDs:  ids,
	}, model, true
}

// opencodeRows reads the JSON array `sqlite3 -json` prints: one object per
// message row, tolerant of the column spellings the harness's schema uses.
func opencodeRows(data []byte) ([]convMessage, string) {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(data, &rows) != nil {
		return nil, ""
	}
	var msgs []convMessage
	var model string
	for _, row := range rows {
		role := rawString(row, "role")
		if role != "user" && role != "assistant" {
			continue
		}
		body := firstRaw(row, "content", "text", "body", "parts")
		text, thinking, tools, ids := contentText(body)
		tools, ids = assistantTools(role, tools, ids)
		m := convMessage{
			ID:       firstNonEmpty(rawString(row, "id"), hashID(string(body))),
			Role:     role,
			Text:     text,
			Thinking: thinking,
			Tools:    tools,
			TS:       rawTS(row, "time_created", "ts", "time", "created"),
			toolIDs:  ids,
		}
		if s := rawString(row, "model"); s != "" {
			model = s
		}
		if m.Text == "" && m.Thinking == "" && len(m.Tools) == 0 {
			continue
		}
		msgs = append(msgs, m)
	}
	return coalesce(msgs), model
}

// ── small helpers ──────────────────────────────────────────────────────────

func firstRaw(row map[string]json.RawMessage, keys ...string) json.RawMessage {
	for _, k := range keys {
		if v, ok := row[k]; ok && len(v) > 0 && string(v) != "null" {
			return v
		}
	}
	return nil
}

func rawString(row map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		if v, ok := row[k]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil && s != "" {
				return s
			}
		}
	}
	return ""
}

func rawTS(row map[string]json.RawMessage, keys ...string) int64 {
	for _, k := range keys {
		if v, ok := row[k]; ok {
			if ts := parseTSJSON(v); ts != 0 {
				return ts
			}
		}
	}
	return 0
}

// parseTS reads a transcript record's timestamp: an RFC3339 string, or a Unix
// number (seconds, or milliseconds when it is plainly too large).
func parseTS(v string) int64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t.Unix()
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return normUnix(n)
	}
	return 0
}

func parseTSJSON(v json.RawMessage) int64 {
	v = trimJSON(v)
	if len(v) == 0 {
		return 0
	}
	if v[0] == '"' {
		var s string
		if json.Unmarshal(v, &s) == nil {
			return parseTS(s)
		}
		return 0
	}
	var n json.Number
	if json.Unmarshal(v, &n) != nil {
		return 0
	}
	i, err := n.Int64()
	if err != nil {
		return 0
	}
	return normUnix(i)
}

// normUnix resolves a Unix timestamp that may be seconds, milliseconds or
// microseconds, by magnitude.
func normUnix(n int64) int64 {
	switch {
	case n > 1e15:
		return n / 1e6
	case n > 1e12:
		return n / 1e3
	}
	return n
}

func trimJSON(v json.RawMessage) json.RawMessage {
	return json.RawMessage(strings.TrimSpace(string(v)))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// hashID is a stable short identifier for a record that names none, derived
// from its own bytes so a re-read of the same line yields the same id.
func hashID(s string) string {
	var h uint64 = 1469598103934665603
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	const hex = "0123456789abcdef"
	var b [16]byte
	for i := 0; i < 16; i++ {
		b[15-i] = hex[h&0xf]
		h >>= 4
	}
	return string(b[:])
}

// boundMessages trims a reset fetch's message list to the contract's size:
// the most recent convMessageLimit messages, and no more total text than
// convTextLimit (oldest first out).
func boundMessages(msgs []convMessage) []convMessage {
	if len(msgs) > convMessageLimit {
		msgs = msgs[len(msgs)-convMessageLimit:]
	}
	total := 0
	for _, m := range msgs {
		total += len(m.Text) + len(m.Thinking)
	}
	for len(msgs) > 0 && total > convTextLimit {
		total -= len(msgs[0].Text) + len(msgs[0].Thinking)
		msgs = msgs[1:]
	}
	return msgs
}
