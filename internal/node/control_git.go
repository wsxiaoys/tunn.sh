package node

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"tunn.sh/internal/winconsole"
)

const (
	gitCommandTimeout     = 8 * time.Second
	gitMaxChanges         = 2000
	gitDiffMaxBytes       = 2 * 1024 * 1024 // 2 MiB
	gitStderrMaxBytes     = 64 * 1024
	gitSmallOutputMax     = 64 * 1024
	gitDocsLimit          = 500
	gitDocsEntriesLimit   = 5000
	gitDocsPerFolderLimit = 1000
	gitDocsMaxDepth       = 6
	gitDocsBudget         = 8 * time.Second
)

var (
	gitAheadRe  = regexp.MustCompile(`ahead (\d+)`)
	gitBehindRe = regexp.MustCompile(`behind (\d+)`)

	// docsSkipDirs mirrors _docsSkip in
	// flutter/lib/features/terminal/presentation/terminal_files_cache.dart.
	// Dot-prefixed directories (including .git) are skipped separately.
	docsSkipDirs = map[string]struct{}{
		"node_modules": {},
		"vendor":       {},
		"dist":         {},
		"build":        {},
		"out":          {},
		"target":       {},
		"coverage":     {},
		"__pycache__":  {},
		"venv":         {},
		"Library":      {},
		"Applications": {},
		"Pictures":     {},
		"Movies":       {},
		"Music":        {},
	}

	// tccSkipDirs mirrors _tccFolderSkip in terminal_files_cache.dart so a
	// macOS daemon walk never triggers TCC privacy popups.
	tccSkipDirs = map[string]struct{}{
		"Desktop":   {},
		"Documents": {},
		"Downloads": {},
	}
)

// GitBranch describes the checked-out branch reported by GET /v1/git/status.
type GitBranch struct {
	Name     string `json:"name"`
	Detached bool   `json:"detached"`
	Unborn   bool   `json:"unborn"`
	Upstream string `json:"upstream,omitempty"`
	Ahead    int    `json:"ahead,omitempty"`
	Behind   int    `json:"behind,omitempty"`
}

// GitChange describes one git status --porcelain=v1 -z entry.
type GitChange struct {
	X        string `json:"x"`
	Y        string `json:"y"`
	Path     string `json:"path"`
	OrigPath string `json:"orig_path"`
}

// GitStatusResponse is the JSON payload returned by GET /v1/git/status.
type GitStatusResponse struct {
	IsRepo       bool        `json:"is_repo"`
	GitAvailable bool        `json:"git_available"`
	Repo         string      `json:"repo"`
	Branch       *GitBranch  `json:"branch"`
	Changes      []GitChange `json:"changes"`
}

// GitDiffResponse is the JSON payload returned by GET /v1/git/diff.
type GitDiffResponse struct {
	Diff      string `json:"diff"`
	Truncated bool   `json:"truncated"`
}

// GitDoc describes one markdown document returned by GET /v1/git/docs.
type GitDoc struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Dir  string `json:"dir"`
}

// GitDocsResponse is the JSON payload returned by GET /v1/git/docs.
type GitDocsResponse struct {
	Docs    []GitDoc `json:"docs"`
	Partial bool     `json:"partial"`
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	orig := len(p)
	if rem := b.limit - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = b.buf.Write(p)
	}
	return orig, nil
}

func normalizeControlPath(raw string) (string, error) {
	home, _ := os.UserHomeDir()
	return normalizeControlPathForOS(raw, home, runtime.GOOS)
}

// normalizeControlPathForOS validates and normalizes an incoming cwd or repo
// query parameter for the target OS:
//   - rejects empty or NUL-containing paths
//   - expands ~ and ~/... (plus ~\... on Windows) against home
//   - on Windows, accepts SFTP-style /C:/... and native C:/... paths via
//     normalizeWindowsSFTPPath, rejects UNC/device namespaces, and emits a
//     native forward-slash Windows drive path (e.g. C:/Users/Alice/repo).
func normalizeControlPathForOS(raw, home, goos string) (string, error) {
	if raw == "" {
		return "", errors.New("path is required")
	}
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("path contains NUL byte")
	}

	if goos == "windows" {
		expanded := raw
		if expanded == "~" {
			if home == "" {
				return "", errors.New("cannot resolve home directory")
			}
			expanded = home
		} else if strings.HasPrefix(expanded, "~/") || strings.HasPrefix(expanded, `~\`) {
			if home == "" {
				return "", errors.New("cannot resolve home directory")
			}
			suffix := strings.ReplaceAll(expanded[2:], "\\", "/")
			if drive, homeRest, ok := parseWinDrivePath(home); ok {
				expanded = formatWinDrivePath(drive, path.Join(homeRest, suffix))
			} else {
				expanded = strings.TrimRight(home, `/\`) + "/" + suffix
			}
		}

		norm, err := normalizeWindowsSFTPPath(home, expanded)
		if err != nil {
			return "", err
		}
		if drive, rest, ok := parseWinDrivePath(norm); ok {
			return string(drive) + ":" + rest, nil
		}
		return norm, nil
	}

	expanded := raw
	if expanded == "~" {
		if home == "" {
			return "", errors.New("cannot resolve home directory")
		}
		expanded = home
	} else if strings.HasPrefix(expanded, "~/") {
		if home == "" {
			return "", errors.New("cannot resolve home directory")
		}
		expanded = filepath.Join(home, expanded[2:])
	}
	return filepath.Clean(expanded), nil
}

func nativeCleanPath(p string) string {
	if runtime.GOOS == "windows" {
		s := filepath.ToSlash(filepath.Clean(p))
		if len(s) >= 2 && isASCIILetter(s[0]) && s[1] == ':' {
			s = string(upperDrive(s[0])) + s[1:]
		}
		return s
	}
	return filepath.Clean(p)
}

func joinNativePath(base, rel string) string {
	joined := filepath.Join(base, filepath.FromSlash(rel))
	if runtime.GOOS == "windows" {
		return nativeCleanPath(joined)
	}
	return joined
}

func nativeDir(p string) string {
	d := filepath.Dir(p)
	if runtime.GOOS == "windows" {
		return nativeCleanPath(d)
	}
	return d
}

// validateGitRelPath validates the repo-relative path passed to GET /v1/git/diff.
func validateGitRelPath(rel string) error {
	if rel == "" {
		return errors.New("path is required")
	}
	for _, r := range rel {
		if r < 0x20 || r == 0x7f {
			return errors.New("path contains invalid control character")
		}
	}
	if isWinSlash(rel[0]) {
		return errors.New("path must be relative to repo")
	}
	if len(rel) >= 2 && isASCIILetter(rel[0]) && rel[1] == ':' {
		return errors.New("path must be relative to repo")
	}
	for _, seg := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return errors.New("path must not contain parent traversal")
		}
	}
	return nil
}

func newGitCommand(ctx context.Context, dir string, subArgs ...string) *exec.Cmd {
	args := make([]string, 0, 7+len(subArgs))
	args = append(args,
		"-C", dir,
		"--no-pager",
		"--no-optional-locks",
		"--literal-pathspecs",
		"-c", "core.fsmonitor=",
	)
	args = append(args, subArgs...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
		"LC_MESSAGES=C",
		"LANGUAGE=C",
	)
	winconsole.HideWindow(cmd)
	return cmd
}

func runGitLimited(ctx context.Context, dir string, maxBytes int, subArgs ...string) (out []byte, truncated bool, stderr string, err error) {
	cmdCtx, cmdCancel := context.WithCancel(ctx)
	defer cmdCancel()

	cmd := newGitCommand(cmdCtx, dir, subArgs...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, "", err
	}
	errBuf := &limitedBuffer{limit: gitStderrMaxBytes}
	cmd.Stderr = errBuf

	if err := cmd.Start(); err != nil {
		return nil, false, "", err
	}

	raw, readErr := io.ReadAll(io.LimitReader(stdout, int64(maxBytes)+1))
	if len(raw) > maxBytes {
		truncated = true
		raw = raw[:maxBytes]
		cmdCancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		return raw, true, errBuf.buf.String(), nil
	}

	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, false, errBuf.buf.String(), readErr
	}
	return raw, false, errBuf.buf.String(), waitErr
}

func trimTruncatedUTF8(b []byte) []byte {
	for i := 1; i <= 3 && i <= len(b); i++ {
		start := len(b) - i
		if utf8.RuneStart(b[start]) {
			if !utf8.FullRune(b[start:]) {
				return b[:start]
			}
			break
		}
	}
	return b
}

func gitTopLevel(ctx context.Context, cwd string) (root string, gitAvailable bool, isRepo bool, err error) {
	out, _, _, runErr := runGitLimited(ctx, cwd, gitSmallOutputMax, "rev-parse", "--show-toplevel")
	if runErr != nil {
		if errors.Is(runErr, exec.ErrNotFound) {
			return "", false, false, nil
		}
		if ctx.Err() != nil {
			return "", true, false, ctx.Err()
		}
		return "", true, false, nil
	}
	trimmed := strings.TrimRight(string(out), "\r\n")
	if trimmed == "" {
		return "", true, false, nil
	}
	return nativeCleanPath(trimmed), true, true, nil
}

func parseGitBranchHeader(header string) *GitBranch {
	if !strings.HasPrefix(header, "## ") {
		return nil
	}
	name := header[3:]
	unborn := false
	for _, prefix := range []string{"No commits yet on ", "Initial commit on "} {
		if strings.HasPrefix(name, prefix) {
			name = name[len(prefix):]
			unborn = true
			break
		}
	}
	if name == "HEAD (no branch)" {
		return &GitBranch{
			Name:     "HEAD",
			Detached: true,
			Unborn:   unborn,
		}
	}

	var upstream string
	var ahead, behind int
	if dots := strings.Index(name, "..."); dots >= 0 {
		rest := name[dots+3:]
		name = name[:dots]
		var tail string
		if bracket := strings.Index(rest, " ["); bracket >= 0 {
			upstream = rest[:bracket]
			tail = rest[bracket:]
		} else {
			upstream = rest
		}
		if m := gitAheadRe.FindStringSubmatch(tail); len(m) == 2 {
			ahead, _ = strconv.Atoi(m[1])
		}
		if m := gitBehindRe.FindStringSubmatch(tail); len(m) == 2 {
			behind, _ = strconv.Atoi(m[1])
		}
	}
	return &GitBranch{
		Name:     name,
		Detached: false,
		Unborn:   unborn,
		Upstream: upstream,
		Ahead:    ahead,
		Behind:   behind,
	}
}

func readNULRecord(br *bufio.Reader) (string, bool, error) {
	b, err := br.ReadBytes(0)
	if err == nil {
		return string(b[:len(b)-1]), true, nil
	}
	if errors.Is(err, io.EOF) {
		if len(b) > 0 {
			return string(b), true, nil
		}
		return "", false, nil
	}
	return "", false, err
}

func parseGitStatusStream(r io.Reader, maxChanges int) (*GitBranch, []GitChange, bool, error) {
	br := bufio.NewReader(r)
	var branch *GitBranch
	changes := make([]GitChange, 0)
	for {
		rec, ok, err := readNULRecord(br)
		if err != nil {
			return branch, changes, false, err
		}
		if !ok {
			return branch, changes, false, nil
		}
		if rec == "" {
			continue
		}
		if strings.HasPrefix(rec, "## ") {
			if branch == nil {
				branch = parseGitBranchHeader(rec)
			}
			continue
		}
		if strings.HasPrefix(rec, "##") {
			continue
		}
		if len(changes) >= maxChanges {
			return branch, changes, true, nil
		}
		x := " "
		if len(rec) > 0 {
			x = rec[0:1]
		}
		y := " "
		if len(rec) > 1 {
			y = rec[1:2]
		}
		relPath := ""
		if len(rec) > 3 {
			relPath = rec[3:]
		}
		origPath := ""
		if x == "R" || x == "C" {
			orig, hasOrig, origErr := readNULRecord(br)
			if origErr != nil {
				return branch, changes, false, origErr
			}
			if hasOrig {
				origPath = orig
			}
		}
		changes = append(changes, GitChange{
			X:        x,
			Y:        y,
			Path:     relPath,
			OrigPath: origPath,
		})
	}
}

func (h *controlHandler) handleGitStatus(w http.ResponseWriter, r *http.Request) {
	if !requireControlUnixMethod(w, r, http.MethodGet, "git API") {
		return
	}
	cwd, err := normalizeControlPath(r.URL.Query().Get("cwd"))
	if err != nil {
		writeControlJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid cwd: %v", err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), gitCommandTimeout)
	defer cancel()

	root, gitAvailable, isRepo, err := gitTopLevel(ctx, cwd)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			writeControlJSONError(w, http.StatusGatewayTimeout, "git status timed out")
			return
		}
		writeControlJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !gitAvailable || !isRepo {
		writeControlJSON(w, http.StatusOK, GitStatusResponse{
			IsRepo:       false,
			GitAvailable: gitAvailable,
			Repo:         "",
			Branch:       nil,
			Changes:      []GitChange{},
		})
		return
	}

	cmdCtx, cmdCancel := context.WithCancel(ctx)
	defer cmdCancel()
	cmd := newGitCommand(cmdCtx, root, "status", "--porcelain=v1", "-z", "-b")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		writeControlJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	errBuf := &limitedBuffer{limit: gitStderrMaxBytes}
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			writeControlJSON(w, http.StatusOK, GitStatusResponse{
				IsRepo:       false,
				GitAvailable: false,
				Repo:         "",
				Branch:       nil,
				Changes:      []GitChange{},
			})
			return
		}
		writeControlJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	branch, changes, capped, parseErr := parseGitStatusStream(stdout, gitMaxChanges)
	if capped {
		cmdCancel()
		_ = stdout.Close()
		_ = cmd.Wait()
	} else {
		waitErr := cmd.Wait()
		if parseErr != nil {
			writeControlJSONError(w, http.StatusBadGateway, parseErr.Error())
			return
		}
		if waitErr != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				writeControlJSONError(w, http.StatusGatewayTimeout, "git status timed out")
				return
			}
			msg := strings.TrimSpace(errBuf.buf.String())
			if msg == "" {
				msg = waitErr.Error()
			}
			writeControlJSONError(w, http.StatusBadGateway, msg)
			return
		}
	}

	if branch != nil && branch.Detached {
		if shaOut, _, _, shaErr := runGitLimited(ctx, root, gitSmallOutputMax, "rev-parse", "--short", "HEAD"); shaErr == nil {
			if sha := strings.TrimSpace(string(shaOut)); sha != "" {
				branch.Name = sha
			}
		}
	}

	writeControlJSON(w, http.StatusOK, GitStatusResponse{
		IsRepo:       true,
		GitAvailable: true,
		Repo:         root,
		Branch:       branch,
		Changes:      changes,
	})
}

func (h *controlHandler) handleGitDiff(w http.ResponseWriter, r *http.Request) {
	if !requireControlUnixMethod(w, r, http.MethodGet, "git API") {
		return
	}
	q := r.URL.Query()
	repo, err := normalizeControlPath(q.Get("repo"))
	if err != nil {
		writeControlJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid repo: %v", err))
		return
	}
	rel := q.Get("path")
	if err := validateGitRelPath(rel); err != nil {
		writeControlJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid path: %v", err))
		return
	}
	stagedRaw := strings.ToLower(strings.TrimSpace(q.Get("staged")))
	staged := stagedRaw == "1" || stagedRaw == "true"

	args := []string{"diff", "--no-color"}
	if staged {
		args = append(args, "--cached")
	}
	args = append(args, "--", rel)

	ctx, cancel := context.WithTimeout(r.Context(), gitCommandTimeout)
	defer cancel()

	out, truncated, stderr, runErr := runGitLimited(ctx, repo, gitDiffMaxBytes, args...)
	if runErr != nil {
		if errors.Is(runErr, exec.ErrNotFound) {
			writeControlJSONError(w, http.StatusBadGateway, "git is not available")
			return
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			writeControlJSONError(w, http.StatusGatewayTimeout, "git diff timed out")
			return
		}
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = runErr.Error()
		}
		writeControlJSONError(w, http.StatusBadGateway, msg)
		return
	}
	if truncated {
		out = trimTruncatedUTF8(out)
	}

	writeControlJSON(w, http.StatusOK, GitDiffResponse{
		Diff:      string(out),
		Truncated: truncated,
	})
}

// isDocName matches _isDocName in
// flutter/lib/features/terminal/presentation/terminal_files_cache.dart.
func isDocName(name string) bool {
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return false
	}
	switch strings.ToLower(name[dot+1:]) {
	case "md", "markdown":
		return true
	default:
		return false
	}
}

func sortGitDocs(docs []GitDoc) {
	slices.SortFunc(docs, func(a, b GitDoc) int {
		if c := strings.Compare(strings.ToLower(a.Path), strings.ToLower(b.Path)); c != 0 {
			return c
		}
		return strings.Compare(a.Path, b.Path)
	})
}

func gitRepoDocs(ctx context.Context, root string, limit int) (docs []GitDoc, partial bool, ok bool) {
	cmdCtx, cmdCancel := context.WithCancel(ctx)
	defer cmdCancel()

	cmd := newGitCommand(cmdCtx, root, "ls-files", "-z", "-co", "--exclude-standard")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, false
	}
	errBuf := &limitedBuffer{limit: gitStderrMaxBytes}
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		return nil, false, false
	}

	br := bufio.NewReader(stdout)
	docs = make([]GitDoc, 0)
	seen := make(map[string]struct{})
	for {
		rel, hasMore, readErr := readNULRecord(br)
		if readErr != nil {
			cmdCancel()
			_ = stdout.Close()
			_ = cmd.Wait()
			return nil, false, false
		}
		if !hasMore {
			break
		}
		if rel == "" {
			continue
		}
		name := path.Base(rel)
		if !isDocName(name) {
			continue
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		if len(docs) >= limit {
			partial = true
			cmdCancel()
			_ = stdout.Close()
			_ = cmd.Wait()
			sortGitDocs(docs)
			return docs, true, true
		}
		seen[rel] = struct{}{}
		fullPath := joinNativePath(root, rel)
		docs = append(docs, GitDoc{
			Path: fullPath,
			Name: name,
			Dir:  nativeDir(fullPath),
		})
	}

	if err := cmd.Wait(); err != nil {
		return nil, false, false
	}
	sortGitDocs(docs)
	return docs, partial, true
}

type docsWalkOptions struct {
	maxDepth       int
	entriesLimit   int
	perFolderLimit int
	docsLimit      int
	budget         time.Duration
	skipTCC        bool
}

func defaultDocsWalkOptions() docsWalkOptions {
	return docsWalkOptions{
		maxDepth:       gitDocsMaxDepth,
		entriesLimit:   gitDocsEntriesLimit,
		perFolderLimit: gitDocsPerFolderLimit,
		docsLimit:      gitDocsLimit,
		budget:         gitDocsBudget,
		skipTCC:        runtime.GOOS == "darwin",
	}
}

func walkLocalDocs(ctx context.Context, root string, opts docsWalkOptions) ([]GitDoc, bool) {
	docs := make([]GitDoc, 0)
	deadline := time.Now().Add(opts.budget)
	entries := 0
	partial := false

	spent := func() bool {
		return entries >= opts.entriesLimit || !time.Now().Before(deadline) || ctx.Err() != nil
	}

	level := []string{root}
	for depth := 0; depth <= opts.maxDepth && len(level) > 0; depth++ {
		var next []string
		budgetExhausted := false
		for _, dir := range level {
			if spent() {
				partial = true
				budgetExhausted = true
				break
			}
			entries++
			listed, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			taken := 0
			for _, entry := range listed {
				if spent() {
					partial = true
					budgetExhausted = true
					break
				}
				name := entry.Name()
				if strings.HasPrefix(name, ".") {
					continue
				}
				// Never follow symlinks during BFS walk (prevents loops, root escape, and TCC bypass).
				if entry.Type()&os.ModeSymlink != 0 {
					continue
				}
				if entry.IsDir() {
					if _, skip := docsSkipDirs[name]; skip {
						continue
					}
					if opts.skipTCC {
						if _, skip := tccSkipDirs[name]; skip {
							continue
						}
					}
					next = append(next, joinNativePath(dir, name))
					continue
				}
				if !entry.Type().IsRegular() {
					continue
				}
				if !isDocName(name) {
					continue
				}
				if len(docs) >= opts.docsLimit {
					partial = true
					sortGitDocs(docs)
					return docs, true
				}
				if taken >= opts.perFolderLimit {
					partial = true
					continue
				}
				entries++
				taken++
				fullPath := joinNativePath(dir, name)
				docs = append(docs, GitDoc{
					Path: fullPath,
					Name: name,
					Dir:  dir,
				})
			}
			if budgetExhausted {
				break
			}
		}
		if budgetExhausted {
			break
		}
		level = next
	}
	if len(level) > 0 {
		partial = true
	}
	sortGitDocs(docs)
	return docs, partial
}

func (h *controlHandler) handleGitDocs(w http.ResponseWriter, r *http.Request) {
	if !requireControlUnixMethod(w, r, http.MethodGet, "git API") {
		return
	}
	cwd, err := normalizeControlPath(r.URL.Query().Get("cwd"))
	if err != nil {
		writeControlJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid cwd: %v", err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), gitDocsBudget)
	defer cancel()

	root, gitAvailable, isRepo, topErr := gitTopLevel(ctx, cwd)
	if topErr == nil && gitAvailable && isRepo && root != "" {
		if docs, partial, ok := gitRepoDocs(ctx, root, gitDocsLimit); ok {
			writeControlJSON(w, http.StatusOK, GitDocsResponse{
				Docs:    docs,
				Partial: partial,
			})
			return
		}
	}

	docs, partial := walkLocalDocs(ctx, cwd, defaultDocsWalkOptions())
	writeControlJSON(w, http.StatusOK, GitDocsResponse{
		Docs:    docs,
		Partial: partial,
	})
}
