package node

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

// resolveSession binds an agent process to exactly one transcript via the
// harness registry. resolveFound carries it; resolvePending means the (single,
// proven) agent has not created its transcript yet; resolveAmbiguous means the
// harness is unregistered or the evidence does not name one session.
func resolveSession(ctx context.Context, h string, p paneProc) (transcript, resolveOutcome) {
	drv := harnessByName(h)
	if drv == nil {
		return transcript{}, resolveAmbiguous
	}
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
	return drv.ResolveSession(ctx, home, p)
}

// ── transcript reading ─────────────────────────────────────────────────────

// readTranscript reads a transcript from an opaque cursor via the harness
// registry. It reports the messages the read carries, the latest model, the
// new cursor, and whether the client must reset its list (an initial fetch, a
// session switch, or a file that shrank under the cursor).
func readTranscript(ctx context.Context, tr transcript, cursor, sessionID string) (msgs []convMessage, model, newCursor string, reset, ok bool) {
	drv := harnessByName(tr.harness)
	if drv == nil {
		return nil, "", cursor, false, false
	}
	return drv.ReadTranscript(ctx, tr, cursor, sessionID)
}

// ── shared filesystem & process helpers ────────────────────────────────────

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
