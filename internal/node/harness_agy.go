package node

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
)

type antigravityHarness struct{}

func (antigravityHarness) Name() string      { return harnessAntigravity }
func (antigravityHarness) Label() string     { return "Antigravity" }
func (antigravityHarness) LaunchCmd() string { return "agy" }

func (antigravityHarness) MatchesAlias(alias string) bool {
	switch alias {
	case "antigravity", "agy":
		return true
	}
	return false
}

func (antigravityHarness) MatchesProc(exe string, argv []string) bool {
	return matchesProcTokens(exe, argv, "agy")
}

func (antigravityHarness) CleanTitle(title string) string { return title }

func (antigravityHarness) ResolveSession(ctx context.Context, home string, p paneProc) (transcript, resolveOutcome) {
	return resolveAntigravity(ctx, home, p)
}

func (antigravityHarness) ReadTranscript(_ context.Context, tr transcript, cursor, sessionID string) ([]convMessage, string, string, bool, bool) {
	return readJSONLTranscript(tr, cursor, sessionID, parseAgyLine)
}

func (antigravityHarness) parseLine(line string) (convMessage, string, bool) {
	return parseAgyLine(line)
}

// agyRoot is Antigravity's data directory under the user's home: one SQLite
// summary row per conversation, and each conversation's step log under
// brain/<id>/.system_generated/logs/.
func agyRoot(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

// agySummariesSQL reads a window of the conversation index, newest first: the
// bound keeps a large history from turning a fetch into a full table scan, and
// the pane's own conversation is by construction among the most recent rows.
const agySummariesSQL = "SELECT conversation_id, last_modified_time, workspace_uris, parent_conversation_id" +
	" FROM conversation_summaries ORDER BY last_modified_time DESC LIMIT 50"

// resolveAntigravity binds an agy pane to its conversation.
//
// Proof order (strongest first):
//  1. Explicit CLI flag (--conversation / --resume / -r).
//  2. Open file descriptors of the agy process itself:
//     a. `presence/<id>.lock`: held exclusively for the pane's active
//        conversation even when idle (after `conversations/<id>.db` closes) and
//        updated when the pane switches conversations.
//     b. `conversations/<id>.db` (plus -wal/-shm): active SQLite handle.
//     c. `brain/<id>` directories: fallback when neither lock nor db is open.
//  3. Fallback to conversation_summaries.db: a single root row whose workspace
//     holds the pane's cwd and whose last write is not older than the pane.
func resolveAntigravity(ctx context.Context, home string, p paneProc) (transcript, resolveOutcome) {
	root := agyRoot(home)
	if id := argvValue(p.argv, "--conversation", "--resume", "-r"); id != "" {
		return agyBind(root, id)
	}
	var summaryOut []byte
	summaryLoaded := false
	loadSummaries := func() []byte {
		if summaryLoaded {
			return summaryOut
		}
		summaryLoaded = true
		db := filepath.Join(root, "conversation_summaries.db")
		if !fileExists(db) {
			return nil
		}
		// conversation_summaries.db uses WAL mode. Opening a WAL database with
		// sqlite3 -readonly fails with SQLITE_CANTOPEN (14) whenever no -shm
		// file exists on disk (e.g. after agy checkpoints on idle); use
		// PRAGMA query_only = ON instead so reads never mutate the database.
		out, err := convRun(ctx, "sqlite3", "-json", "-cmd", ".timeout 1000", "-cmd", "PRAGMA query_only = ON;", db, agySummariesSQL)
		if err != nil {
			return nil
		}
		summaryOut = out
		return summaryOut
	}
	if p.pid > 0 {
		lockIDs, dbIDs, brainIDs := agyOpenConversationIDs(root, convOpenFiles(ctx, p.pid))
		if id := agyPickOpenID(lockIDs, true, loadSummaries); id != "" {
			return agyBind(root, id)
		}
		if len(lockIDs) == 0 {
			if id := agyPickOpenID(dbIDs, true, loadSummaries); id != "" {
				return agyBind(root, id)
			}
			if len(dbIDs) == 0 {
				if id := agyPickOpenID(brainIDs, false, loadSummaries); id != "" {
					return agyBind(root, id)
				}
			}
		}
	}
	out := loadSummaries()
	if len(out) == 0 {
		return transcript{}, resolvePending
	}
	id := agyConversation(out, p)
	if id == "" {
		return transcript{}, resolvePending
	}
	return agyBind(root, id)
}

func agyBind(root, id string) (transcript, resolveOutcome) {
	if path := agyTranscript(root, id); path != "" {
		return transcript{harness: harnessAntigravity, path: path, sessionID: id}, resolveFound
	}
	// The conversation is proven, its step log is just not on disk yet: a
	// fresh session before its first turn is written, not a guess.
	return transcript{}, resolvePending
}

// agyOpenConversationIDs extracts the conversation ids an agy process holds
// open: `presence/<id>.lock` in lockIDs, `conversations/<id>.db` (including
// -wal/-shm) in dbIDs, and `brain/<id>` directories/files in brainIDs.
func agyOpenConversationIDs(root string, paths []string) (lockIDs, dbIDs, brainIDs []string) {
	if len(paths) == 0 {
		return nil, nil, nil
	}
	roots := []string{filepath.Clean(root)}
	if resolved, err := filepath.EvalSymlinks(root); err == nil && resolved != roots[0] {
		roots = append(roots, resolved)
	}
	seenLock := map[string]bool{}
	seenDB := map[string]bool{}
	seenBrain := map[string]bool{}
	for _, path := range paths {
		clean := filepath.Clean(path)
		for _, r := range roots {
			if rel, ok := strings.CutPrefix(clean, r+string(filepath.Separator)); ok {
				if rest, ok := strings.CutPrefix(rel, "presence"+string(filepath.Separator)); ok {
					if !strings.ContainsRune(rest, filepath.Separator) {
						if id, ok := strings.CutSuffix(rest, ".lock"); ok && id != "" && !seenLock[id] {
							seenLock[id] = true
							lockIDs = append(lockIDs, id)
						}
					}
					break
				}
				if rest, ok := strings.CutPrefix(rel, "conversations"+string(filepath.Separator)); ok {
					if !strings.ContainsRune(rest, filepath.Separator) {
						if id := agyDBNameID(rest); id != "" && !seenDB[id] {
							seenDB[id] = true
							dbIDs = append(dbIDs, id)
						}
					}
					break
				}
				if rest, ok := strings.CutPrefix(rel, "brain"+string(filepath.Separator)); ok {
					id := rest
					if i := strings.IndexRune(rest, filepath.Separator); i >= 0 {
						id = rest[:i]
					}
					if id != "" && id != "." && id != ".." && !seenBrain[id] {
						seenBrain[id] = true
						brainIDs = append(brainIDs, id)
					}
					break
				}
			}
		}
	}
	return lockIDs, dbIDs, brainIDs
}

// agyDBNameID strips SQLite's .db / .db-wal / .db-shm suffixes from a file
// under conversations/ to recover its conversation id.
func agyDBNameID(name string) string {
	for _, suf := range []string{".db-wal", ".db-shm", ".db"} {
		if id, ok := strings.CutSuffix(name, suf); ok {
			return id
		}
	}
	return ""
}

// agyPickOpenID selects the conversation id from the set a single agy PID has
// open. A single id needs no database query. When multiple ids are open,
// cascade children (parent_conversation_id set) are filtered out via
// conversation_summaries.db; if allowNewest is true (conversations/*.db opened
// directly by this PID), the most recently modified root wins when this PID
// switched conversations and left an older handle open.
func agyPickOpenID(ids []string, allowNewest bool, loadSummaries func() []byte) string {
	if len(ids) == 0 {
		return ""
	}
	if len(ids) == 1 {
		return ids[0]
	}
	out := loadSummaries()
	if len(out) == 0 {
		return ""
	}
	var rows []struct {
		ID     string `json:"conversation_id"`
		Mod    string `json:"last_modified_time"`
		Parent string `json:"parent_conversation_id"`
	}
	if json.Unmarshal(out, &rows) != nil {
		return ""
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	isChild := map[string]bool{}
	modByID := map[string]int64{}
	for _, r := range rows {
		if !want[r.ID] {
			continue
		}
		if r.Parent != "" {
			isChild[r.ID] = true
			continue
		}
		modByID[r.ID] = agyTime(r.Mod)
	}
	var roots []string
	for _, id := range ids {
		if !isChild[id] {
			roots = append(roots, id)
		}
	}
	if len(roots) == 1 {
		return roots[0]
	}
	if !allowNewest || len(roots) == 0 {
		return ""
	}
	best := ""
	var bestTime int64
	for _, id := range roots {
		if t := modByID[id]; t > bestTime {
			best, bestTime = id, t
		}
	}
	return best
}

// agyConversation picks the one conversation a pane owns out of the summary
// rows. A row is a candidate when its recorded workspace contains the pane's
// cwd and it was last written no earlier than the pane started; a single
// candidate is the proof, and anything else (none, or a tie) is not.
//
// Antigravity records a conversation TREE: the user's session is the root row
// and every subagent it launches is a child row (parent_conversation_id set)
// that inherits the same workspace_uris. A pane therefore almost never has
// exactly one matching row in a workspace it has worked in — it has one per
// subagent it spawned — so any row naming a parent is skipped: a child is the
// pane's OWN session's subagent run, never the session itself. Two ROOT rows
// in one workspace remain a tie, still pending.
func agyConversation(out []byte, p paneProc) string {
	var rows []struct {
		ID     string `json:"conversation_id"`
		Mod    string `json:"last_modified_time"`
		WS     string `json:"workspace_uris"`
		Parent string `json:"parent_conversation_id"`
	}
	if json.Unmarshal(out, &rows) != nil {
		return ""
	}
	var exact, ancestor string
	nExact, nAncestor := 0, 0
	for _, r := range rows {
		if r.ID == "" {
			continue
		}
		if r.Parent != "" {
			continue // a cascade child of this pane's session, not the session
		}
		if p.start > 0 {
			if t := agyTime(r.Mod); t > 0 && t+1 < p.start {
				continue // the conversation predates this pane
			}
		}
		switch agyWorkspaceMatch(r.WS, p.cwd) {
		case 2:
			nExact++
			exact = r.ID
		case 1:
			nAncestor++
			ancestor = r.ID
		}
	}
	// A row naming the cwd itself is the pane's own session; an ancestor-only
	// row may be a peer's, so it stands in only when nothing matches exactly.
	// Either way a tie is not a proof.
	if nExact == 1 {
		return exact
	}
	if nExact == 0 && nAncestor == 1 {
		return ancestor
	}
	return "" // no candidates, or more than one in the deciding class: never guess
}

// agyWorkspaceMatch grades how a row's workspace list — a JSON array of
// file:// URIs — relates to the pane's working directory: 2 when a URI IS the
// cwd, 1 when a URI is a directory the cwd sits under, 0 when neither.
//
// The grade matters because Antigravity records the workspace CHAIN it was
// handed, not just its cwd (a run in /opt/data/tunn.sh is recorded as
// ["file:///opt/data","file:///opt/data/tunn.sh"]), and because sibling panes
// and unrelated sessions routinely share that ancestor. The exact hit is the
// pane's own conversation; the ancestor hit is a weaker fallback.
func agyWorkspaceMatch(uris, cwd string) int {
	if cwd == "" {
		return 0
	}
	var list []string
	if json.Unmarshal([]byte(uris), &list) != nil {
		return 0
	}
	cwd = strings.TrimRight(cwd, "/")
	best := 0
	for _, u := range list {
		p := strings.TrimRight(strings.TrimPrefix(u, "file://"), "/")
		if p == "" {
			continue
		}
		switch {
		case p == cwd:
			return 2
		case strings.HasPrefix(cwd, p+"/"):
			best = 1
		}
	}
	return best
}

// agyWorkspaceHas reports whether a row's workspace list names the pane's cwd,
// exactly or as an ancestor directory.
func agyWorkspaceHas(uris, cwd string) bool { return agyWorkspaceMatch(uris, cwd) > 0 }

// agyTranscript is the step log a conversation's brain directory holds.
// Prefer transcript_full.jsonl over transcript.jsonl: the compact log
// truncates long PLANNER_RESPONSE bodies (marking them in truncated_fields),
// whereas transcript_full.jsonl carries the complete prose.
func agyTranscript(root, id string) string {
	dir := filepath.Join(root, "brain", id, ".system_generated", "logs")
	for _, name := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
		if path := filepath.Join(dir, name); fileExists(path) {
			return path
		}
	}
	return ""
}

// agyTime reads a summary row's last_modified_time: the database prints an
// RFC3339 instant with a space separator and a variable fractional part, so a
// space/T swap is tried after the plain parse.
func agyTime(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if t := parseTS(s); t != 0 {
		return t
	}
	return parseTS(strings.Replace(s, " ", "T", 1))
}

// agyLine is one Antigravity CLI transcript record. Each step is one JSON
// object: the operator's prompt is a USER_INPUT, the model's own turns are
// PLANNER_RESPONSE records (reasoning, tool calls, and — once it stops calling
// tools — the answer text), and a step's tool output comes back as GENERIC.
// Only the prompt and the model's turns are conversation: a GENERIC record is a
// tool's raw output, which no reader surfaces.
type agyLine struct {
	Type      string          `json:"type"`
	Source    string          `json:"source"`
	CreatedAt string          `json:"created_at"`
	Model     string          `json:"model"`
	Content   json.RawMessage `json:"content"`
	Thinking  string          `json:"thinking"`
	ToolCalls []struct {
		Name string `json:"name"`
	} `json:"tool_calls"`
}

func parseAgyLine(line string) (convMessage, string, bool) {
	var l agyLine
	if json.Unmarshal([]byte(line), &l) != nil {
		return convMessage{}, "", false
	}
	switch l.Type {
	case "USER_INPUT":
		text, _, _, _ := contentText(l.Content)
		if text = agyUserText(text); text == "" {
			return convMessage{}, "", false
		}
		return convMessage{
			ID:   hashID(line),
			Role: "user",
			Text: text,
			TS:   parseTS(l.CreatedAt),
		}, "", true
	case "PLANNER_RESPONSE":
		text, thinking, _, _ := contentText(l.Content)
		if th := strings.TrimSpace(l.Thinking); th != "" {
			thinking = joinText(thinking, th)
		}
		return convMessage{
			ID:        hashID(line),
			Role:      "assistant",
			Text:      text,
			Thinking:  thinking,
			ToolCalls: len(l.ToolCalls),
			TS:        parseTS(l.CreatedAt),
		}, l.Model, true
	}
	return convMessage{}, "", false
}

// agyUserText recovers the operator's own prompt from a USER_INPUT step: the
// real text is wrapped in USER_REQUEST, and every envelope outside it
// (additional metadata, settings changes) is not conversation.
func agyUserText(s string) string {
	const open, close = "<USER_REQUEST>", "</USER_REQUEST>"
	s = strings.TrimSpace(s)
	if i := strings.Index(s, open); i >= 0 {
		s = s[i+len(open):]
		if j := strings.Index(s, close); j >= 0 {
			s = s[:j]
		}
	}
	return strings.TrimSpace(s)
}
