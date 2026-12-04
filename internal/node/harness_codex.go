package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

type codexHarness struct{}

func (codexHarness) Name() string      { return harnessCodex }
func (codexHarness) Label() string     { return "Codex" }
func (codexHarness) LaunchCmd() string { return "codex" }

func (codexHarness) MatchesAlias(alias string) bool {
	switch alias {
	case "codex", "codex-cli":
		return true
	}
	return false
}

func (codexHarness) MatchesProc(exe string, argv []string) bool {
	return matchesProcTokens(exe, argv, "codex", "@openai/codex", "/codex/bin/")
}

func (codexHarness) CleanTitle(title string) string {
	return codexThreadTitle(title)
}

func (codexHarness) ResolveSession(_ context.Context, home string, p paneProc) (transcript, resolveOutcome) {
	return resolveCodex(home, p)
}

func (codexHarness) ReadTranscript(_ context.Context, tr transcript, cursor, sessionID string) ([]convMessage, string, string, bool, bool) {
	return readJSONLTranscript(tr, cursor, sessionID, parseCodexLine)
}

func (codexHarness) parseLine(line string) (convMessage, string, bool) {
	return parseCodexLine(line)
}

// codexThreadTitle drops the folder Codex appends after its thread title
// ("Respond to greeting | api"): the row already says where the pane is, in
// full, so only the thread stays. A title that is only the place is left alone.
func codexThreadTitle(title string) string {
	at := strings.LastIndex(title, " | ")
	if at > 0 && strings.TrimSpace(title[:at]) != "" {
		return title[:at]
	}
	return title
}

// codexScanDays bounds the rollout directory scan: only the most recent days
// are opened, so a deep sessions tree never turns a fetch into a crawl.
const codexScanDays = 3

// resolveCodex names a Codex pane's rollout by proof (a resume id, the
// harness's own pid tag, or the newest interactive rollout for the cwd). A
// pane with none of those yet is pending: a fresh session before its first
// turn, not an ambiguity.
func resolveCodex(home string, p paneProc) (transcript, resolveOutcome) {
	base := filepath.Join(home, ".codex")
	if id := codexResumeID(p.argv); id != "" {
		if path := codexRolloutByID(base, id); path != "" {
			return transcript{harness: harnessCodex, path: path, sessionID: id}, resolveFound
		}
	}
	if path, id := codexTagByPID(base, p.pid); path != "" {
		return transcript{harness: harnessCodex, path: path, sessionID: id}, resolveFound
	}
	if path, id := codexNewestRollout(base, p); path != "" {
		return transcript{harness: harnessCodex, path: path, sessionID: id}, resolveFound
	}
	return transcript{}, resolvePending
}

// codexResumeID is `codex resume <id>` or a --resume/-r flag's value.
func codexResumeID(argv []string) string {
	for i, a := range argv {
		if a == "resume" && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
			return argv[i+1]
		}
	}
	return argvValue(argv, "--resume", "-r")
}

// codexRolloutByID finds the rollout a resumed session id was written to.
func codexRolloutByID(base, id string) string {
	root := filepath.Join(base, "sessions")
	var found string
	walkRecentDirs(root, codexScanDays, func(path string, _ os.DirEntry) bool {
		if !strings.HasSuffix(path, ".jsonl") || !strings.Contains(filepath.Base(path), id) {
			return false
		}
		found = path
		return true
	})
	return found
}

// codexTagByPID reads the harness's own pid→session tag file.
func codexTagByPID(base string, pid int) (path, id string) {
	b, err := convReadFile(filepath.Join(base, "session-tags.jsonl"))
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var tag struct {
			PID       int    `json:"pid"`
			SessionID string `json:"session_id"`
			ID        string `json:"id"`
			Rollout   string `json:"rollout_path"`
			Path      string `json:"path"`
		}
		if json.Unmarshal([]byte(line), &tag) != nil || tag.PID != pid {
			continue
		}
		sid := firstNonEmpty(tag.SessionID, tag.ID)
		rp := firstNonEmpty(tag.Rollout, tag.Path)
		if rp == "" || !fileExists(rp) {
			continue
		}
		return rp, sid
	}
	return "", ""
}

// codexNewestRollout is the last-resort proof for a bare `codex` pane: the
// newest interactive rollout whose header names this pane's cwd and started
// no earlier than the process did. Subagent rollouts are never candidates.
func codexNewestRollout(base string, p paneProc) (path, id string) {
	root := filepath.Join(base, "sessions")
	var best string
	var bestID string
	var bestTime int64
	walkRecentDirs(root, codexScanDays, func(full string, d os.DirEntry) bool {
		if d.IsDir() || !strings.HasSuffix(full, ".jsonl") || !strings.HasPrefix(d.Name(), "rollout-") {
			return false
		}
		id, cwd, sub, ts := codexRolloutHeader(full)
		if sub || id == "" {
			return false
		}
		if p.cwd != "" && cwd != "" && cwd != p.cwd {
			return false
		}
		if p.start > 0 && ts > 0 && ts+1 < p.start {
			return false
		}
		if ts >= bestTime {
			best, bestID, bestTime = full, id, ts
		}
		return false
	})
	return best, bestID
}

// codexRolloutHeader reads the first record of a rollout file: the session
// id, the cwd it ran in, whether it is a subagent's, and its start time.
func codexRolloutHeader(path string) (id, cwd string, subagent bool, start int64) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", false, 0
	}
	defer f.Close()
	line, err := firstLine(f)
	if err != nil || line == "" {
		return "", "", false, 0
	}
	var rec struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		Payload   struct {
			ID           string          `json:"id"`
			Cwd          string          `json:"cwd"`
			ThreadSource string          `json:"thread_source"`
			ParentID     string          `json:"parent_thread_id"`
			AgentRole    string          `json:"agent_role"`
			Source       json.RawMessage `json:"source"`
			Timestamp    string          `json:"timestamp"`
		} `json:"payload"`
	}
	if json.Unmarshal([]byte(line), &rec) != nil {
		return "", "", false, 0
	}
	if rec.Type != "session_meta" && rec.Type != "turn_context" {
		return "", "", false, 0
	}
	sub := rec.Payload.ThreadSource == "subagent" ||
		rec.Payload.ParentID != "" || rec.Payload.AgentRole != "" ||
		bytesContain(rec.Payload.Source, "subagent")
	start = parseTS(firstNonEmpty(rec.Payload.Timestamp, rec.Timestamp))
	return rec.Payload.ID, rec.Payload.Cwd, sub, start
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
		// A function_call / custom_tool_call / local_shell_call's call id.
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
		// Codex writes each tool call as a record of its own: it counts as
		// one call, and coalesce folds it into the step it led to.
		calls, ids := addCall(0, nil, firstNonEmpty(p.CallID, p.ID))
		return convMessage{
			ID:        firstNonEmpty(p.ID, hashID(line)),
			Role:      "assistant",
			ToolCalls: calls,
			TS:        parseTS(l.Timestamp),
			toolIDs:   ids,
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
