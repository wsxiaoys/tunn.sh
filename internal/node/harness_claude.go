package node

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
)

type claudeHarness struct{}

func (claudeHarness) Name() string      { return harnessClaude }
func (claudeHarness) Label() string     { return "Claude Code" }
func (claudeHarness) LaunchCmd() string { return "claude" }

func (claudeHarness) MatchesAlias(alias string) bool {
	switch alias {
	case "claude", "claude-code", "claudecode":
		return true
	}
	return false
}

func (claudeHarness) MatchesProc(exe string, argv []string) bool {
	return matchesProcTokens(exe, argv, "claude", "@anthropic-ai/claude-code", "/claude-code/")
}

func (claudeHarness) CleanTitle(title string) string { return title }

func (claudeHarness) ResolveSession(_ context.Context, home string, p paneProc) (transcript, resolveOutcome) {
	return resolveClaude(home, p)
}

func (claudeHarness) ReadTranscript(_ context.Context, tr transcript, cursor, sessionID string) ([]convMessage, string, string, bool, bool) {
	return readJSONLTranscript(tr, cursor, sessionID, parseClaudeLine)
}

func (claudeHarness) parseLine(line string) (convMessage, string, bool) {
	return parseClaudeLine(line)
}

// resolveClaude reads Claude Code's own PID registry — the deterministic
// proof — and falls back to a session id carried on the command line. A
// registry entry whose transcript file is not on disk yet is pending, never a
// guess: the pane is a fresh session that has not written its first turn.
func resolveClaude(home string, p paneProc) (transcript, resolveOutcome) {
	root := filepath.Join(home, ".claude")
	if b, err := convReadFile(filepath.Join(root, "sessions", fmt.Sprintf("%d.json", p.pid))); err == nil {
		if sid := jsonStringAny(b, "sessionId", "session_id"); sid != "" {
			if path := claudeTranscript(root, p.cwd, sid); path != "" {
				return transcript{harness: harnessClaude, path: path, sessionID: sid}, resolveFound
			}
		}
	}
	if sid := argvValue(p.argv, "--resume", "-r", "--session-id"); sid != "" {
		if path := claudeTranscript(root, p.cwd, sid); path != "" {
			return transcript{harness: harnessClaude, path: path, sessionID: sid}, resolveFound
		}
	}
	return transcript{}, resolvePending
}

// claudeTranscript is the project transcript for a session id: the projects
// directory Claude encodes from the working directory, else a bounded search
// for the id anywhere under projects/.
func claudeTranscript(root, cwd, sid string) string {
	projects := filepath.Join(root, "projects")
	if cwd != "" {
		enc := strings.ReplaceAll(strings.TrimRight(cwd, "/"), "/", "-")
		path := filepath.Join(projects, enc, sid+".jsonl")
		if fileExists(path) {
			return path
		}
	}
	dirs, err := convReadDir(projects)
	if err != nil {
		return ""
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		path := filepath.Join(projects, d.Name(), sid+".jsonl")
		if fileExists(path) {
			return path
		}
	}
	return ""
}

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
	text, thinking, calls, ids := contentText(l.Message.Content)
	calls, ids = assistantTools(role, calls, ids)
	return convMessage{
		ID:        firstNonEmpty(l.UUID, hashID(line)),
		Role:      role,
		Text:      text,
		Thinking:  thinking,
		ToolCalls: calls,
		TS:        parseTS(l.Timestamp),
		toolIDs:   ids,
	}, l.Message.Model, true
}
