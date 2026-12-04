package node

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The conversation layer resolves a pane's coding agent and its transcript
// without any harness hook, and without ever guessing: a session is bound
// only when the proof names exactly one candidate. Every OS touch (process
// list, home directory, files, sqlite3) sits behind a package variable so the
// resolution rules are unit-testable without a running harness.

// procInfo is one live process as the resolver sees it.
type procInfo struct {
	PID   int
	PPID  int
	Exe   string   // executable basename, "" when unknown
	Argv  []string // command line, possibly empty
	Cwd   string   // working directory, "" when unknown
	Start int64    // start time, Unix seconds; 0 when unknown
}

// Process and filesystem seams, replaced in tests.
var (
	procSnapshot  = snapshotProcs
	convHome      = os.UserHomeDir
	convReadFile  = os.ReadFile
	convReadDir   = os.ReadDir
	convStat      = os.Stat
	convNow       = time.Now
	convOpenFiles = openFilesOf
	convProcStart = procStartTime
	convRun       = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).Output()
	}
)

// ── process snapshot & subtree walk ────────────────────────────────────────

// snapshotProcs lists every process the OS will name, so the walk can find a
// pane shell's descendants. Linux reads /proc; anything else asks ps.
func snapshotProcs(ctx context.Context) []procInfo {
	if isLinux {
		return snapshotProc()
	}
	out, err := convRun(ctx, "ps", "-Ao", "pid=,ppid=,args=")
	if err != nil {
		return nil
	}
	return parsePS(out)
}

// parsePS reads `ps -Ao pid=,ppid=,args=`, folding each command line into an
// argv list so classification reads the same shape on both platforms.
func parsePS(out []byte) []procInfo {
	var list []procInfo
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		list = append(list, procInfo{PID: pid, PPID: ppid, Argv: f[2:]})
	}
	return list
}

// childrenOf indexes the snapshot by parent, so the walk is a plain BFS.
func childrenOf(list []procInfo) map[int][]procInfo {
	kids := make(map[int][]procInfo, len(list))
	for _, p := range list {
		kids[p.PPID] = append(kids[p.PPID], p)
	}
	return kids
}

// findAgent returns the one coding agent among the descendants of roots
// (the roots themselves included). It answers false when there is no agent,
// and false when more than one distinct agent is present: two agents under
// one pane is exactly the ambiguity the "by proof" rule refuses to guess at.
func findAgent(list []procInfo, roots ...int) (string, procInfo, bool) {
	if len(list) == 0 || len(roots) == 0 {
		return "", procInfo{}, false
	}
	kids := childrenOf(list)
	seen := map[int]bool{}
	var queue []int
	for _, r := range roots {
		if r > 0 {
			queue = append(queue, r)
		}
	}
	byPID := make(map[int]procInfo, len(list))
	for _, p := range list {
		byPID[p.PID] = p
	}
	found := map[string]procInfo{}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		if p, ok := byPID[pid]; ok {
			if h := classifyProc(p.Exe, p.Argv); h != "" {
				if _, dup := found[h]; !dup {
					found[h] = p
				}
			}
		}
		for _, k := range kids[pid] {
			queue = append(queue, k.PID)
		}
	}
	if len(found) != 1 {
		return "", procInfo{}, false
	}
	for h, p := range found {
		return h, p, true
	}
	return "", procInfo{}, false
}

// detectHarness is findAgent's harness name alone.
func detectHarness(list []procInfo, roots ...int) string {
	h, _, _ := findAgent(list, roots...)
	return h
}

// classifyProc names the coding agent a process is, from its executable or
// its command line. An agent launched through a node wrapper (npm / npx /
// bun) carries its own package path in argv, so the argv scan is what finds
// it there. Unknown processes classify as "".
func classifyProc(exe string, argv []string) string {
	switch base(exe) {
	case harnessClaude:
		return harnessClaude
	case harnessCodex:
		return harnessCodex
	case harnessOpencode:
		return harnessOpencode
	case harnessPi:
		return harnessPi
	case "agy": // Antigravity's launcher binary differs from the name.
		return harnessAntigravity
	}
	for _, a := range argv {
		switch base(a) {
		case harnessClaude:
			return harnessClaude
		case harnessCodex:
			return harnessCodex
		case harnessOpencode:
			return harnessOpencode
		case harnessPi:
			return harnessPi
		case "agy":
			return harnessAntigravity
		}
	}
	// Node-wrapped installs: the launcher is `node`, the package path in
	// argv names the harness. The markers are package-scoped so a plain
	// "pi" argument cannot match here.
	for _, a := range argv {
		l := strings.ToLower(a)
		switch {
		case strings.Contains(l, "@anthropic-ai/claude-code"), strings.Contains(l, "/claude-code/"):
			return harnessClaude
		case strings.Contains(l, "@openai/codex"), strings.Contains(l, "/codex/bin/"):
			return harnessCodex
		case strings.Contains(l, "opencode-ai"), strings.Contains(l, "/opencode/"):
			return harnessOpencode
		case strings.Contains(l, "pi-coding-agent"):
			return harnessPi
		}
	}
	return ""
}

func base(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Base(p)
}

// ── "by proof" session binding ─────────────────────────────────────────────

// paneProc is the agent process a conversation is read from.
type paneProc struct {
	pid   int
	argv  []string
	cwd   string
	start int64
}

// resolveOutcome is how a pane's proven agent process maps to a transcript.
// It keeps "transcript not written yet" apart from "genuinely ambiguous":
// the former is a fresh session the client may open empty, the latter must
// never be guessed at.
type resolveOutcome int

const (
	resolveFound     resolveOutcome = iota // exactly one transcript is proven
	resolvePending                         // exactly one agent, transcript not written yet
	resolveAmbiguous                       // more than one candidate: refuse to guess
)

// resolveSession binds an agent process to exactly one transcript. resolveFound
// carries it; resolvePending means the (single, proven) agent has not created
// its transcript yet; resolveAmbiguous means the evidence does not name one
// session and the client must stay in its terminal.
func resolveSession(ctx context.Context, h string, p paneProc) (transcript, resolveOutcome) {
	home, err := convHome()
	if err != nil || home == "" {
		return transcript{}, resolveAmbiguous
	}
	// On non-Linux hosts `ps` omits each process's working directory; resolve
	// it lazily for the single matched agent PID via lsof when still empty.
	if !isLinux && p.cwd == "" && p.pid > 0 {
		p.cwd = procCwd(ctx, p.pid)
	}
	if p.start == 0 && p.pid > 0 {
		p.start = convProcStart(ctx, p.pid)
	}
	switch h {
	case harnessClaude:
		return resolveClaude(home, p)
	case harnessCodex:
		return resolveCodex(home, p)
	case harnessPi:
		return resolvePi(home, p)
	case harnessOpencode:
		return resolveOpencode(ctx, home, p)
	case harnessAntigravity:
		return resolveAntigravity(ctx, home, p)
	}
	return transcript{}, resolveAmbiguous
}

// ── Claude Code ────────────────────────────────────────────────────────────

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

// ── Codex CLI ──────────────────────────────────────────────────────────────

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

// ── Pi ─────────────────────────────────────────────────────────────────────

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

// cwdSlugs are the session-directory spellings a harness may derive from a
// working directory: the folder path with its separators folded, both with and
// without a leading separator, and the bare folder name.
func cwdSlugs(cwd string) []string {
	if cwd == "" {
		return nil
	}
	trimmed := strings.Trim(cwd, "/")
	folded := strings.ReplaceAll(trimmed, "/", "-")
	var out []string
	for _, s := range []string{
		"-" + folded,
		folded,
		filepath.Base(trimmed),
	} {
		if s == "" || s == "." || s == "/" || s == "-" {
			continue
		}
		out = append(out, s)
	}
	return out
}

func modTime(path string) int64 {
	if info, err := convStat(path); err == nil {
		return info.ModTime().Unix()
	}
	return 0
}

func sessionIDFromPath(path string) string {
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

// ── OpenCode ───────────────────────────────────────────────────────────────

// resolveOpencode binds an OpenCode pane to its session through the sqlite3
// CLI: zero new Go dependencies and no CGO. When an explicit session id is on
// the command line it is the proof (even before the first row is written); with
// no such flag, exactly one session id among the rows is the only proof, zero
// rows is a fresh session not yet written (pending), and rows spanning more
// than one session are ambiguity. When sqlite3 is absent or the query fails,
// the conversation is unavailable rather than wrong.
func resolveOpencode(ctx context.Context, home string, p paneProc) (transcript, resolveOutcome) {
	db := opencodeDB(home)
	sid := argvValue(p.argv, "-s", "--session")
	out, err := convRun(ctx, "sqlite3", "-readonly", "-json", db, opencodeSQL(sid, ""))
	if err != nil {
		return transcript{}, resolveAmbiguous
	}
	var rows []map[string]json.RawMessage
	if s := strings.TrimSpace(string(out)); s != "" && s != "[]" {
		if json.Unmarshal(out, &rows) != nil {
			return transcript{}, resolveAmbiguous
		}
	}
	if sid == "" {
		// No command line names the session: exactly one session id among
		// the rows is the only proof available.
		seen := map[string]bool{}
		for _, r := range rows {
			if s := rawString(r, "session_id", "sessionID"); s != "" {
				seen[s] = true
			}
		}
		switch len(seen) {
		case 0:
			return transcript{}, resolvePending // a fresh session, no rows yet
		case 1:
			for s := range seen {
				sid = s
			}
		default:
			return transcript{}, resolveAmbiguous
		}
	}
	return transcript{harness: harnessOpencode, db: db, sessionID: sid}, resolveFound
}

// opencodeDB is the database the harness uses: the one it names in the
// environment, else the conventional data path.
func opencodeDB(home string) string {
	if v := os.Getenv("OPENCODE_DB"); v != "" {
		return v
	}
	return filepath.Join(home, ".local", "share", "opencode", "opencode.db")
}

// opencodeSQL is the message query: one session's rows, in time order, past
// the cursor's row time when the client supplies one.
func opencodeSQL(sid, cursor string) string {
	q := "SELECT id, session_id, role, content, time_created FROM message"
	if sid != "" {
		q += " WHERE session_id = '" + sqlQuote(sid) + "'"
	}
	if n, err := strconv.ParseInt(cursor, 10, 64); cursor != "" && err == nil {
		if sid == "" {
			q += " WHERE"
		} else {
			q += " AND"
		}
		q += " time_created > " + strconv.FormatInt(n, 10)
	}
	return q + " ORDER BY time_created LIMIT " + strconv.Itoa(convMessageLimit)
}

func sqlQuote(s string) string { return strings.ReplaceAll(s, "'", "''") }

// ── Antigravity (agy) ──────────────────────────────────────────────────────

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
//  2. Open file descriptors of the agy process itself: each running agy opens
//     its active `conversations/<id>.db` (plus -wal/-shm) and `brain/<id>`
//     directories, which binds a pane 1-to-1 even when several agy panes share
//     the same workspace.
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
		out, err := convRun(ctx, "sqlite3", "-readonly", "-json", db, agySummariesSQL)
		if err != nil {
			return nil
		}
		summaryOut = out
		return summaryOut
	}
	if p.pid > 0 {
		dbIDs, brainIDs := agyOpenConversationIDs(root, convOpenFiles(ctx, p.pid))
		if id := agyPickOpenID(dbIDs, true, loadSummaries); id != "" {
			return agyBind(root, id)
		}
		if len(dbIDs) == 0 {
			if id := agyPickOpenID(brainIDs, false, loadSummaries); id != "" {
				return agyBind(root, id)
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
// open: `conversations/<id>.db` (including -wal/-shm) in dbIDs, and
// `brain/<id>` directories/files in brainIDs.
func agyOpenConversationIDs(root string, paths []string) (dbIDs, brainIDs []string) {
	if len(paths) == 0 {
		return nil, nil
	}
	roots := []string{filepath.Clean(root)}
	if resolved, err := filepath.EvalSymlinks(root); err == nil && resolved != roots[0] {
		roots = append(roots, resolved)
	}
	seenDB := map[string]bool{}
	seenBrain := map[string]bool{}
	for _, path := range paths {
		clean := filepath.Clean(path)
		for _, r := range roots {
			if rel, ok := strings.CutPrefix(clean, r+string(filepath.Separator)); ok {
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
	return dbIDs, brainIDs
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

// openFilesOf returns the absolute paths currently opened by pid.
func openFilesOf(ctx context.Context, pid int) []string {
	if pid <= 0 {
		return nil
	}
	if isLinux {
		return procOpenFiles(pid)
	}
	out, err := exec.CommandContext(ctx, "lsof", "-a", "-p", strconv.Itoa(pid), "-Fn").Output()
	if err != nil {
		return nil
	}
	return parseLsofNames(out)
}

// parseLsofNames extracts absolute file paths from `lsof -Fn` output.
func parseLsofNames(out []byte) []string {
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "n/") {
			paths = append(paths, line[1:])
		}
	}
	return paths
}

// procStartTime returns pid's start time as Unix seconds, or 0 when unknown.
func procStartTime(ctx context.Context, pid int) int64 {
	if pid <= 0 {
		return 0
	}
	if isLinux {
		return procStart(pid)
	}
	out, err := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	return parseLstart(string(out), time.Local)
}

// parseLstart parses `ps -o lstart=` output (e.g. "Fri Dec  4 17:25:42 2026").
func parseLstart(s string, loc *time.Location) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if loc == nil {
		loc = time.Local
	}
	if t, err := time.ParseInLocation(time.ANSIC, s, loc); err == nil {
		return t.Unix()
	}
	return 0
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

// ── transcript reading ─────────────────────────────────────────────────────

// readTranscript reads a transcript from an opaque cursor. It reports the
// messages the read carries, the latest model, the new cursor, and whether
// the client must reset its list (an initial fetch, a session switch, or a
// file that shrank under the cursor).
func readTranscript(ctx context.Context, tr transcript, cursor, sessionID string) (msgs []convMessage, model, newCursor string, reset, ok bool) {
	if tr.db != "" {
		return readOpencode(ctx, tr, cursor, sessionID)
	}
	info, err := convStat(tr.path)
	if err != nil {
		return nil, "", cursor, false, false
	}
	size := info.Size()
	off := int64(0)
	if n, err := strconv.ParseInt(cursor, 10, 64); err == nil && n > 0 {
		off = n
	}
	reset = off == 0 || off > size || (sessionID != "" && sessionID != tr.sessionID)
	if reset {
		off = 0
		if size > convByteLimit {
			off = size - convByteLimit
		}
	}
	data, err := readRange(tr.path, off, size)
	if err != nil {
		return nil, "", cursor, false, false
	}
	// Only complete lines count: a trailing partial line is left for the
	// next read, and a tail read's leading partial line is dropped.
	if reset && off > 0 {
		if i := indexByte(data, '\n'); i >= 0 {
			off += int64(i + 1)
			data = data[i+1:]
		}
	}
	consumed := data
	if i := lastIndexByte(data, '\n'); i >= 0 {
		consumed = data[:i+1]
	} else {
		consumed = nil
	}
	msgs, model = parseTranscript(tr.harness, consumed)
	if reset {
		msgs = boundMessages(msgs)
	}
	return msgs, model, strconv.FormatInt(off+int64(len(consumed)), 10), reset, true
}

// readOpencode reads OpenCode's rows for a bound session. The cursor is the
// last row's time, so a poll asks only for what is newer; the first read (and
// a session switch) resets the client's list.
func readOpencode(ctx context.Context, tr transcript, cursor, sessionID string) (msgs []convMessage, model, newCursor string, reset, ok bool) {
	if sessionID != "" && sessionID != tr.sessionID {
		cursor = ""
	}
	out, err := convRun(ctx, "sqlite3", "-readonly", "-json", tr.db, opencodeSQL(tr.sessionID, cursor))
	if err != nil {
		return nil, "", cursor, false, false
	}
	msgs, model = opencodeRows(out)
	reset = cursor == ""
	if reset {
		msgs = boundMessages(msgs)
	}
	newCursor = cursor
	if n := opencodeMaxRaw(out); n > 0 {
		newCursor = strconv.FormatInt(n, 10)
	}
	return msgs, model, newCursor, reset, true
}

// opencodeMaxRaw is the newest row time in a `sqlite3 -json` reply, in the
// database's own units, so it can be fed straight back as a cursor.
func opencodeMaxRaw(out []byte) int64 {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(out, &rows) != nil {
		return 0
	}
	var max int64
	for _, r := range rows {
		for _, k := range []string{"time_created", "ts", "time", "created"} {
			v, ok := r[k]
			if !ok {
				continue
			}
			var n json.Number
			if json.Unmarshal(v, &n) == nil {
				if i, err := n.Int64(); err == nil && i > max {
					max = i
				}
			}
			break
		}
	}
	return max
}

// readRange reads [off, end) from path.
func readRange(path string, off, end int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if off > 0 {
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(f, end-off))
}

// firstLine reads the first line of a file, capped so a file that is one huge
// line cannot exhaust memory.
func firstLine(r io.Reader) (string, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	line, err := br.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	if len(line) > 1<<20 {
		return "", io.ErrShortBuffer
	}
	return strings.TrimSpace(line), nil
}

func indexByte(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}

func lastIndexByte(b []byte, c byte) int {
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] == c {
			return i
		}
	}
	return -1
}

func bytesContain(raw json.RawMessage, sub string) bool {
	return len(raw) > 0 && strings.Contains(string(raw), sub)
}

// walkRecentDirs visits the dated leaf entries under root (root/YYYY/MM/DD),
// newest day first, for at most days days back. fn returns true to stop.
func walkRecentDirs(root string, days int, fn func(path string, d os.DirEntry) bool) {
	now := convNow()
	for i := 0; i < days; i++ {
		t := now.AddDate(0, 0, -i)
		day := filepath.Join(root, t.Format("2006"), t.Format("01"), t.Format("02"))
		entries, err := convReadDir(day)
		if err != nil {
			continue
		}
		for _, d := range entries {
			if fn(filepath.Join(day, d.Name()), d) {
				return
			}
		}
	}
}

// ── claimed-session registry ───────────────────────────────────────────────

// claimedSessions remembers which transcript each pane already claimed, so two
// panes in one cwd never tail the same file. It is advisory (a claim expires),
// never a correctness gate.
var claimedSessions = struct {
	sync.Mutex
	m map[string]claimedSession
}{m: map[string]claimedSession{}}

type claimedSession struct {
	pid  int
	when time.Time
}

const claimTTL = 10 * time.Minute

func claimedBy(path string, pid int) bool {
	claimedSessions.Lock()
	defer claimedSessions.Unlock()
	c, ok := claimedSessions.m[path]
	if !ok {
		return false
	}
	if convNow().Sub(c.when) > claimTTL {
		delete(claimedSessions.m, path)
		return false
	}
	return c.pid != pid
}

func claim(path string, pid int) {
	claimedSessions.Lock()
	defer claimedSessions.Unlock()
	if len(claimedSessions.m) > 256 {
		for k, c := range claimedSessions.m {
			if convNow().Sub(c.when) > claimTTL {
				delete(claimedSessions.m, k)
			}
		}
	}
	claimedSessions.m[path] = claimedSession{pid: pid, when: convNow()}
}

// ── misc ───────────────────────────────────────────────────────────────────

// argvValue is the value a flag carries, in either "--flag value" or
// "--flag=value" form.
func argvValue(argv []string, names ...string) string {
	for i, a := range argv {
		for _, n := range names {
			if a == n && i+1 < len(argv) {
				return argv[i+1]
			}
			if v, ok := strings.CutPrefix(a, n+"="); ok {
				return v
			}
		}
	}
	return ""
}

// jsonStringAny is the first non-empty value among a JSON object's keys.
func jsonStringAny(b []byte, keys ...string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	return rawString(m, keys...)
}

func fileExists(path string) bool {
	info, err := convStat(path)
	return err == nil && !info.IsDir()
}
