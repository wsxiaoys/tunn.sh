package node

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
)

type piHarness struct{}

func (piHarness) Name() string      { return harnessPi }
func (piHarness) Label() string     { return "Pi" }
func (piHarness) LaunchCmd() string { return "pi" }

func (piHarness) MatchesAlias(alias string) bool {
	switch alias {
	case "pi", "pi-coding-agent":
		return true
	}
	return false
}

func (piHarness) MatchesProc(exe string, argv []string) bool {
	return matchesProcTokens(exe, argv, "pi", "pi-coding-agent")
}

func (piHarness) CleanTitle(title string) string { return title }

func (piHarness) ResolveSession(_ context.Context, home string, p paneProc) (transcript, resolveOutcome) {
	return resolvePi(home, p)
}

func (piHarness) ReadTranscript(_ context.Context, tr transcript, cursor, sessionID string) ([]convMessage, string, string, bool, bool) {
	return readJSONLTranscript(tr, cursor, sessionID, parsePiLine)
}

func (piHarness) parseLine(line string) (convMessage, string, bool) {
	return parsePiLine(line)
}

// resolvePi binds a Pi pane to a session file under the cwd's own slug
// directory, matching by start time. Two sessions that match equally are
// ambiguity; a directory with none yet is pending (a fresh session before its
// first turn).
func resolvePi(home string, p paneProc) (transcript, resolveOutcome) {
	if id := argvValue(p.argv, "--session", "-s"); id != "" {
		if path := piSessionByID(home, p.cwd, id); path != "" {
			return transcript{harness: harnessPi, path: path, sessionID: id}, resolveFound
		}
	}
	dir := filepath.Join(home, ".pi", "agent", "sessions")
	var cands []string
	for _, slug := range cwdSlugs(p.cwd) {
		entries, err := convReadDir(filepath.Join(dir, slug))
		if err != nil {
			continue
		}
		for _, d := range entries {
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
				continue
			}
			full := filepath.Join(dir, slug, d.Name())
			info, err := d.Info()
			if err != nil {
				continue
			}
			if p.start > 0 && info.ModTime().Unix()+1 < p.start {
				continue
			}
			if claimedBy(full, p.pid) {
				continue
			}
			cands = append(cands, full)
		}
	}
	sort.Slice(cands, func(i, j int) bool { return modTime(cands[i]) > modTime(cands[j]) })
	if len(cands) == 0 {
		return transcript{}, resolvePending
	}
	if len(cands) > 1 && modTime(cands[0])-modTime(cands[1]) <= 5 {
		return transcript{}, resolveAmbiguous // two sessions match equally: refuse to guess
	}
	claim(cands[0], p.pid)
	return transcript{harness: harnessPi, path: cands[0], sessionID: sessionIDFromPath(cands[0])}, resolveFound
}

func piSessionByID(home, cwd, id string) string {
	dir := filepath.Join(home, ".pi", "agent", "sessions")
	for _, slug := range cwdSlugs(cwd) {
		path := filepath.Join(dir, slug, id+".jsonl")
		if fileExists(path) {
			return path
		}
	}
	return ""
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
	text, thinking, calls, ids := contentText(body)
	calls, ids = assistantTools(role, calls, ids)
	return convMessage{
		ID:        hashID(line),
		Role:      role,
		Text:      text,
		Thinking:  thinking,
		ToolCalls: calls,
		TS:        parseTS(l.Timestamp),
		toolIDs:   ids,
	}, model, true
}
