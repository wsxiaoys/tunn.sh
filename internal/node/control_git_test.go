package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func newGitTestMux() *http.ServeMux {
	mux := http.NewServeMux()
	RegisterControlRoutes(mux, ControlConfig{})
	return mux
}

func doGitControlReq(t *testing.T, mux *http.ServeMux, method, rawURL string, unixCtx bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, rawURL, nil)
	rec := httptest.NewRecorder()
	var h http.Handler = mux
	if unixCtx {
		h = WithUnixSocketContext(mux)
	}
	h.ServeHTTP(rec, req)
	return rec
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "config", "user.name", "Test User")
	runGitTest(t, dir, "config", "user.email", "test@example.com")
	// Ensure symlinked /tmp (e.g. macOS /var -> /private/var) matches git rev-parse output.
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return dir
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestGitEndpointsMethodAndUnixGuard(t *testing.T) {
	t.Parallel()
	mux := newGitTestMux()
	endpoints := []string{
		"/v1/git/status?cwd=/tmp",
		"/v1/git/diff?repo=/tmp&path=a.go",
		"/v1/git/docs?cwd=/tmp",
	}

	for _, ep := range endpoints {
		// Non-Unix context -> 403 Forbidden.
		rec := doGitControlReq(t, mux, http.MethodGet, ep, false)
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET %s without unix ctx = %d, want 403 (body=%s)", ep, rec.Code, rec.Body.String())
		}

		// Non-GET methods -> 405 Method Not Allowed with Allow: GET.
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			mrec := doGitControlReq(t, mux, method, ep, true)
			if mrec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405", method, ep, mrec.Code)
			}
			if got := mrec.Header().Get("Allow"); got != http.MethodGet {
				t.Errorf("%s %s Allow = %q, want GET", method, ep, got)
			}
		}
	}
}

func TestNormalizeControlPathForOS(t *testing.T) {
	t.Parallel()

	t.Run("unix_paths", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			raw     string
			home    string
			want    string
			wantErr bool
		}{
			{raw: "/home/dev/repo", home: "/home/dev", want: "/home/dev/repo"},
			{raw: "/home/dev/repo/", home: "/home/dev", want: "/home/dev/repo"},
			{raw: "~", home: "/home/dev", want: "/home/dev"},
			{raw: "~/projects/tunn", home: "/home/dev", want: "/home/dev/projects/tunn"},
			{raw: "", home: "/home/dev", wantErr: true},
			{raw: "/home/dev/\x00bad", home: "/home/dev", wantErr: true},
			{raw: "~", home: "", wantErr: true},
		}
		for _, tc := range cases {
			got, err := normalizeControlPathForOS(tc.raw, tc.home, "linux")
			if tc.wantErr {
				if err == nil {
					t.Errorf("normalizeControlPathForOS(%q, linux) = %q, want error", tc.raw, got)
				}
				continue
			}
			if err != nil {
				t.Errorf("normalizeControlPathForOS(%q, linux) unexpected err: %v", tc.raw, err)
				continue
			}
			want := filepath.Clean(tc.want)
			if got != want {
				t.Errorf("normalizeControlPathForOS(%q, linux) = %q, want %q", tc.raw, got, want)
			}
		}
	})

	t.Run("windows_sftp_and_security", func(t *testing.T) {
		t.Parallel()
		home := `C:\Users\Alice`
		cases := []struct {
			raw     string
			want    string
			wantErr bool
		}{
			{raw: "/C:/Users/Alice/repo", want: "C:/Users/Alice/repo"},
			{raw: "/c:/Users/Alice/repo/", want: "C:/Users/Alice/repo"},
			{raw: `C:\Users\Alice\repo`, want: "C:/Users/Alice/repo"},
			{raw: "C:/Users/Alice/repo", want: "C:/Users/Alice/repo"},
			{raw: "/C:", want: "C:/"},
			{raw: "C:", want: "C:/"},
			{raw: "~", want: "C:/Users/Alice"},
			{raw: "~/repo", want: "C:/Users/Alice/repo"},
			{raw: `~\repo\sub`, want: "C:/Users/Alice/repo/sub"},
			{raw: "/C:/Users/Alice/../Bob/repo", want: "C:/Users/Bob/repo"},
			{raw: "/C:/../../Windows", want: "C:/Windows"},
			// Rejected UNC, Win32 device, NT object manager, drive-relative, NUL, empty:
			{raw: "", wantErr: true},
			{raw: "/C:/Users/\x00bad", wantErr: true},
			{raw: `\\server\share`, wantErr: true},
			{raw: `\\server\share\repo`, wantErr: true},
			{raw: "//server/share/repo", wantErr: true},
			{raw: `/\server\share`, wantErr: true},
			{raw: `\/server/share`, wantErr: true},
			{raw: `\\?\C:\Users\Alice\repo`, wantErr: true},
			{raw: `\\.\pipe\docker_engine`, wantErr: true},
			{raw: `//?/C:/Users/Alice/repo`, wantErr: true},
			{raw: `//./C:/Users/Alice/repo`, wantErr: true},
			{raw: `\??\C:\Users\Alice\repo`, wantErr: true},
			{raw: `/??/C:/Users/Alice/repo`, wantErr: true},
			{raw: "C:relative", wantErr: true},
			{raw: "/C:relative", wantErr: true},
		}
		for _, tc := range cases {
			got, err := normalizeControlPathForOS(tc.raw, home, "windows")
			if tc.wantErr {
				if err == nil {
					t.Errorf("normalizeControlPathForOS(%q, windows) = %q, want error", tc.raw, got)
				}
				continue
			}
			if err != nil {
				t.Errorf("normalizeControlPathForOS(%q, windows) unexpected err: %v", tc.raw, err)
				continue
			}
			if got != tc.want {
				t.Errorf("normalizeControlPathForOS(%q, windows) = %q, want %q", tc.raw, got, tc.want)
			}
		}
	})
}

func TestValidateGitRelPath(t *testing.T) {
	t.Parallel()
	valid := []string{
		"foo.go",
		"dir/sub/file with spaces.md",
		"-leading-dash.txt",
		"glob*file?.txt",
		"foo..bar.go",
		"dir/日本語/café.md",
	}
	for _, p := range valid {
		if err := validateGitRelPath(p); err != nil {
			t.Errorf("validateGitRelPath(%q) = %v, want nil", p, err)
		}
	}

	invalid := []string{
		"",
		"foo\x00bar",
		"foo\nbar",
		"foo\rbar",
		"foo\tbar",
		"foo\x7fbar",
		"/etc/passwd",
		`\Windows\win.ini`,
		"C:/Windows/win.ini",
		"..",
		"../outside",
		"a/../../outside",
		`..\outside`,
		`a\..\b`,
	}
	for _, p := range invalid {
		if err := validateGitRelPath(p); err == nil {
			t.Errorf("validateGitRelPath(%q) = nil, want error", p)
		}
	}
}

func TestParseGitStatusStreamParity(t *testing.T) {
	t.Parallel()

	t.Run("branch_headers", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			header string
			want   GitBranch
		}{
			{
				header: "## main",
				want:   GitBranch{Name: "main"},
			},
			{
				header: "## main...origin/main",
				want:   GitBranch{Name: "main", Upstream: "origin/main"},
			},
			{
				header: "## main...origin/main [ahead 3]",
				want:   GitBranch{Name: "main", Upstream: "origin/main", Ahead: 3},
			},
			{
				header: "## main...origin/main [behind 2]",
				want:   GitBranch{Name: "main", Upstream: "origin/main", Behind: 2},
			},
			{
				header: "## feat/x...origin/feat/x [ahead 4, behind 7]",
				want:   GitBranch{Name: "feat/x", Upstream: "origin/feat/x", Ahead: 4, Behind: 7},
			},
			{
				header: "## main...origin/main [gone]",
				want:   GitBranch{Name: "main", Upstream: "origin/main"},
			},
			{
				header: "## No commits yet on main",
				want:   GitBranch{Name: "main", Unborn: true},
			},
			{
				header: "## Initial commit on master",
				want:   GitBranch{Name: "master", Unborn: true},
			},
			{
				header: "## HEAD (no branch)",
				want:   GitBranch{Name: "HEAD", Detached: true},
			},
		}
		for _, tc := range cases {
			got := parseGitBranchHeader(tc.header)
			if got == nil {
				t.Fatalf("parseGitBranchHeader(%q) = nil", tc.header)
			}
			if *got != tc.want {
				t.Errorf("parseGitBranchHeader(%q) = %+v, want %+v", tc.header, *got, tc.want)
			}
		}
	})

	t.Run("renames_copies_special_names_and_2000_cap", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		buf.WriteString("## main...origin/main [ahead 1]\x00")
		buf.WriteString("R  new \"name\" café.go\x00old name.go\x00")
		buf.WriteString("C  copy.txt\x00src.txt\x00")
		buf.WriteString("MM both.go\x00")
		buf.WriteString("?? untracked file.md\x00")

		branch, changes, capped, err := parseGitStatusStream(&buf, gitMaxChanges)
		if err != nil {
			t.Fatalf("parseGitStatusStream error: %v", err)
		}
		if capped {
			t.Fatalf("capped = true, want false")
		}
		if branch == nil || branch.Name != "main" || branch.Upstream != "origin/main" || branch.Ahead != 1 {
			t.Fatalf("branch = %+v", branch)
		}
		if len(changes) != 4 {
			t.Fatalf("len(changes) = %d, want 4: %+v", len(changes), changes)
		}
		if changes[0] != (GitChange{X: "R", Y: " ", Path: `new "name" café.go`, OrigPath: "old name.go"}) {
			t.Errorf("changes[0] = %+v", changes[0])
		}
		if changes[1] != (GitChange{X: "C", Y: " ", Path: "copy.txt", OrigPath: "src.txt"}) {
			t.Errorf("changes[1] = %+v", changes[1])
		}
		if changes[2] != (GitChange{X: "M", Y: "M", Path: "both.go", OrigPath: ""}) {
			t.Errorf("changes[2] = %+v", changes[2])
		}
		if changes[3] != (GitChange{X: "?", Y: "?", Path: "untracked file.md", OrigPath: ""}) {
			t.Errorf("changes[3] = %+v", changes[3])
		}

		// Verify 2000-change cap.
		var big bytes.Buffer
		big.WriteString("## main\x00")
		for i := range 2105 {
			fmt.Fprintf(&big, "?? file-%04d.txt\x00", i)
		}
		_, bigChanges, bigCapped, err := parseGitStatusStream(&big, gitMaxChanges)
		if err != nil {
			t.Fatalf("parseGitStatusStream big error: %v", err)
		}
		if !bigCapped {
			t.Errorf("bigCapped = false, want true")
		}
		if len(bigChanges) != gitMaxChanges {
			t.Errorf("len(bigChanges) = %d, want %d", len(bigChanges), gitMaxChanges)
		}
	})
}

func TestGitStatusEndpoint(t *testing.T) {
	t.Parallel()
	mux := newGitTestMux()

	t.Run("invalid_cwd_400", func(t *testing.T) {
		t.Parallel()
		for _, q := range []string{"", "?cwd=", "?cwd=%00bad"} {
			rec := doGitControlReq(t, mux, http.MethodGet, "/v1/git/status"+q, true)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("GET /v1/git/status%s = %d, want 400", q, rec.Code)
			}
		}
	})

	t.Run("non_repo_dir", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		rec := doGitControlReq(t, mux, http.MethodGet, "/v1/git/status?cwd="+url.QueryEscape(dir), true)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var resp GitStatusResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.IsRepo || !resp.GitAvailable || resp.Repo != "" || resp.Branch != nil || resp.Changes == nil || len(resp.Changes) != 0 {
			t.Fatalf("non-repo resp = %+v, body=%s", resp, rec.Body.String())
		}
	})

	t.Run("unborn_branch", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		writeTestFile(t, filepath.Join(repo, "hello.txt"), "hi\n")

		rec := doGitControlReq(t, mux, http.MethodGet, "/v1/git/status?cwd="+url.QueryEscape(repo), true)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var resp GitStatusResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.IsRepo || !resp.GitAvailable {
			t.Fatalf("unborn resp flags = %+v", resp)
		}
		if resp.Repo != nativeCleanPath(repo) {
			t.Errorf("repo = %q, want %q", resp.Repo, nativeCleanPath(repo))
		}
		if resp.Branch == nil || resp.Branch.Name != "main" || !resp.Branch.Unborn || resp.Branch.Detached {
			t.Errorf("branch = %+v, want unborn main", resp.Branch)
		}
		if len(resp.Changes) != 1 || resp.Changes[0].X != "?" || resp.Changes[0].Y != "?" || resp.Changes[0].Path != "hello.txt" {
			t.Errorf("changes = %+v", resp.Changes)
		}
	})

	t.Run("normal_repo_renames_special_names_upstream_ahead_behind_and_subfolder", func(t *testing.T) {
		t.Parallel()
		// Create a bare remote so we can test upstream + ahead/behind.
		remote := t.TempDir()
		runGitTest(t, remote, "init", "--bare", "-b", "main")

		repo := initTestRepo(t)
		// Configure a broken fsmonitor to verify -c core.fsmonitor= neutralizes it.
		runGitTest(t, repo, "config", "core.fsmonitor", "/nonexistent/fsmonitor-helper")
		writeTestFile(t, filepath.Join(repo, "keep.txt"), "v1\n")
		writeTestFile(t, filepath.Join(repo, "old name.txt"), "rename me\n")
		writeTestFile(t, filepath.Join(repo, "sub", "nested.txt"), "nested\n")
		runGitTest(t, repo, "add", ".")
		runGitTest(t, repo, "commit", "-m", "init")
		runGitTest(t, repo, "remote", "add", "origin", remote)
		runGitTest(t, repo, "push", "-u", "origin", "main")

		// Push a commit from a second clone so main is behind by 1, then commit locally so main is ahead by 2.
		other := t.TempDir()
		runGitTest(t, other, "clone", remote, ".")
		runGitTest(t, other, "config", "user.name", "Other")
		runGitTest(t, other, "config", "user.email", "other@example.com")
		writeTestFile(t, filepath.Join(other, "remote.txt"), "from remote\n")
		runGitTest(t, other, "add", "remote.txt")
		runGitTest(t, other, "commit", "-m", "remote commit")
		runGitTest(t, other, "push", "origin", "main")

		runGitTest(t, repo, "fetch", "origin")
		writeTestFile(t, filepath.Join(repo, "ahead1.txt"), "1\n")
		runGitTest(t, repo, "add", "ahead1.txt")
		runGitTest(t, repo, "commit", "-m", "ahead 1")
		writeTestFile(t, filepath.Join(repo, "ahead2.txt"), "2\n")
		runGitTest(t, repo, "add", "ahead2.txt")
		runGitTest(t, repo, "commit", "-m", "ahead 2")

		// Stage a rename to a filename with spaces and unicode, modify a tracked file, add untracked file.
		newUnicodeName := `renamed "café" file.txt`
		if runtime.GOOS == "windows" {
			newUnicodeName = "renamed café file.txt"
		}
		runGitTest(t, repo, "mv", "old name.txt", newUnicodeName)
		writeTestFile(t, filepath.Join(repo, "keep.txt"), "v2\n")
		writeTestFile(t, filepath.Join(repo, "untracked space.txt"), "u\n")

		// Query from a subfolder: repo must still resolve to repo root.
		subDir := filepath.Join(repo, "sub")
		rec := doGitControlReq(t, mux, http.MethodGet, "/v1/git/status?cwd="+url.QueryEscape(subDir), true)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var resp GitStatusResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.IsRepo || !resp.GitAvailable {
			t.Fatalf("resp flags = %+v", resp)
		}
		if resp.Repo != nativeCleanPath(repo) {
			t.Errorf("repo = %q, want %q", resp.Repo, nativeCleanPath(repo))
		}
		if resp.Branch == nil {
			t.Fatalf("branch is nil")
		}
		if resp.Branch.Name != "main" || resp.Branch.Upstream != "origin/main" || resp.Branch.Ahead != 2 || resp.Branch.Behind != 1 || resp.Branch.Detached || resp.Branch.Unborn {
			t.Errorf("branch = %+v, want main...origin/main ahead 2 behind 1", resp.Branch)
		}

		byPath := make(map[string]GitChange, len(resp.Changes))
		for _, c := range resp.Changes {
			byPath[c.Path] = c
		}
		if got, ok := byPath[newUnicodeName]; !ok || got.X != "R" || got.OrigPath != "old name.txt" {
			t.Errorf("rename change = %+v (ok=%v), all=%+v", got, ok, resp.Changes)
		}
		if got, ok := byPath["keep.txt"]; !ok || got.X != " " || got.Y != "M" || got.OrigPath != "" {
			t.Errorf("modified change = %+v (ok=%v)", got, ok)
		}
		if got, ok := byPath["untracked space.txt"]; !ok || got.X != "?" || got.Y != "?" {
			t.Errorf("untracked change = %+v (ok=%v)", got, ok)
		}
	})

	t.Run("detached_head_reports_short_sha", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		writeTestFile(t, filepath.Join(repo, "a.txt"), "hello\n")
		runGitTest(t, repo, "add", "a.txt")
		runGitTest(t, repo, "commit", "-m", "initial")
		shortSHA := runGitTest(t, repo, "rev-parse", "--short", "HEAD")
		runGitTest(t, repo, "checkout", "--detach", "HEAD")

		rec := doGitControlReq(t, mux, http.MethodGet, "/v1/git/status?cwd="+url.QueryEscape(repo), true)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var resp GitStatusResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Branch == nil || !resp.Branch.Detached || resp.Branch.Name != shortSHA {
			t.Errorf("detached branch = %+v, want Detached=true Name=%q", resp.Branch, shortSHA)
		}
		if resp.Changes == nil || len(resp.Changes) != 0 {
			t.Errorf("changes = %#v, want empty non-nil slice", resp.Changes)
		}
	})
}

func TestGitStatusMissingGitBinary(t *testing.T) {
	// Not parallel: mutates PATH for this process via t.Setenv.
	t.Setenv("PATH", t.TempDir())
	mux := newGitTestMux()
	dir := t.TempDir()

	rec := doGitControlReq(t, mux, http.MethodGet, "/v1/git/status?cwd="+url.QueryEscape(dir), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp GitStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.IsRepo || resp.GitAvailable || resp.Repo != "" || resp.Branch != nil || resp.Changes == nil || len(resp.Changes) != 0 {
		t.Fatalf("missing-git resp = %+v, body=%s", resp, rec.Body.String())
	}
}

func TestGitDiffEndpoint(t *testing.T) {
	t.Parallel()
	mux := newGitTestMux()
	repo := initTestRepo(t)
	// Force color.diff=always to verify --no-color overrides user config.
	runGitTest(t, repo, "config", "color.diff", "always")

	writeTestFile(t, filepath.Join(repo, "app.go"), "package app\n\nconst V = 1\n")
	specialName := "-glob*file?.txt"
	if runtime.GOOS == "windows" {
		specialName = "-dash-file.txt"
	}
	writeTestFile(t, filepath.Join(repo, specialName), "orig\n")
	runGitTest(t, repo, "add", ".")
	runGitTest(t, repo, "commit", "-m", "initial")

	// Stage one change to app.go, then make an unstaged edit on top.
	writeTestFile(t, filepath.Join(repo, "app.go"), "package app\n\nconst V = 2\n")
	runGitTest(t, repo, "add", "app.go")
	writeTestFile(t, filepath.Join(repo, "app.go"), "package app\n\nconst V = 3\n")
	writeTestFile(t, filepath.Join(repo, specialName), "changed\n")

	t.Run("unstaged_and_staged_and_no_color", func(t *testing.T) {
		t.Parallel()
		u := fmt.Sprintf("/v1/git/diff?repo=%s&path=%s&staged=0", url.QueryEscape(repo), url.QueryEscape("app.go"))
		rec := doGitControlReq(t, mux, http.MethodGet, u, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("unstaged status = %d (body=%s)", rec.Code, rec.Body.String())
		}
		var unstaged GitDiffResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &unstaged); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if unstaged.Truncated {
			t.Errorf("unstaged truncated = true, want false")
		}
		if !strings.Contains(unstaged.Diff, "-const V = 2") || !strings.Contains(unstaged.Diff, "+const V = 3") {
			t.Errorf("unstaged diff unexpected:\n%s", unstaged.Diff)
		}
		if strings.Contains(unstaged.Diff, "\x1b[") {
			t.Errorf("unstaged diff contains ANSI color codes")
		}

		for _, stagedVal := range []string{"1", "true"} {
			su := fmt.Sprintf("/v1/git/diff?repo=%s&path=%s&staged=%s", url.QueryEscape(repo), url.QueryEscape("app.go"), stagedVal)
			srec := doGitControlReq(t, mux, http.MethodGet, su, true)
			if srec.Code != http.StatusOK {
				t.Fatalf("staged=%s status = %d (body=%s)", stagedVal, srec.Code, srec.Body.String())
			}
			var staged GitDiffResponse
			if err := json.Unmarshal(srec.Body.Bytes(), &staged); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !strings.Contains(staged.Diff, "-const V = 1") || !strings.Contains(staged.Diff, "+const V = 2") {
				t.Errorf("staged=%s diff unexpected:\n%s", stagedVal, staged.Diff)
			}
			if strings.Contains(staged.Diff, "\x1b[") {
				t.Errorf("staged=%s diff contains ANSI color codes", stagedVal)
			}
		}
	})

	t.Run("literal_pathspecs_special_filename", func(t *testing.T) {
		t.Parallel()
		u := fmt.Sprintf("/v1/git/diff?repo=%s&path=%s&staged=0", url.QueryEscape(repo), url.QueryEscape(specialName))
		rec := doGitControlReq(t, mux, http.MethodGet, u, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("special status = %d (body=%s)", rec.Code, rec.Body.String())
		}
		var resp GitDiffResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !strings.Contains(resp.Diff, "-orig") || !strings.Contains(resp.Diff, "+changed") {
			t.Errorf("special diff unexpected:\n%s", resp.Diff)
		}
	})

	t.Run("invalid_params_return_400", func(t *testing.T) {
		t.Parallel()
		badURLs := []string{
			"/v1/git/diff?path=app.go",
			"/v1/git/diff?repo=" + url.QueryEscape(repo),
			"/v1/git/diff?repo=" + url.QueryEscape(repo) + "&path=",
			"/v1/git/diff?repo=" + url.QueryEscape(repo) + "&path=foo%00bar",
			"/v1/git/diff?repo=" + url.QueryEscape(repo) + "&path=../outside",
			"/v1/git/diff?repo=" + url.QueryEscape(repo) + "&path=/etc/passwd",
			"/v1/git/diff?repo=" + url.QueryEscape(repo) + "&path=foo%0abar",
		}
		for _, bu := range badURLs {
			rec := doGitControlReq(t, mux, http.MethodGet, bu, true)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("GET %s = %d, want 400 (body=%s)", bu, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("truncates_at_2mib", func(t *testing.T) {
		t.Parallel()
		bigRepo := initTestRepo(t)
		bigPath := filepath.Join(bigRepo, "big.txt")
		writeTestFile(t, bigPath, "seed\n")
		runGitTest(t, bigRepo, "add", "big.txt")
		runGitTest(t, bigRepo, "commit", "-m", "seed")

		// Write ~3 MiB of distinct lines so git diff exceeds the 2 MiB cap.
		var sb strings.Builder
		sb.Grow(3 * 1024 * 1024)
		line := strings.Repeat("x", 100) + "\n"
		for range 31000 {
			sb.WriteString(line)
		}
		writeTestFile(t, bigPath, sb.String())

		u := fmt.Sprintf("/v1/git/diff?repo=%s&path=big.txt&staged=0", url.QueryEscape(bigRepo))
		rec := doGitControlReq(t, mux, http.MethodGet, u, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("big diff status = %d (body=%s)", rec.Code, rec.Body.String())
		}
		var resp GitDiffResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.Truncated {
			t.Fatalf("truncated = false, want true")
		}
		if len(resp.Diff) != gitDiffMaxBytes {
			t.Errorf("len(diff) = %d, want %d", len(resp.Diff), gitDiffMaxBytes)
		}
	})
}

func TestIsDocNameParity(t *testing.T) {
	t.Parallel()
	yes := []string{"README.md", "notes.MD", "guide.markdown", "GUIDE.MARKDOWN", "a.b.md"}
	for _, n := range yes {
		if !isDocName(n) {
			t.Errorf("isDocName(%q) = false, want true", n)
		}
	}
	no := []string{"", ".md", ".markdown", "README", "README.txt", "notes.mdx", "md"}
	for _, n := range no {
		if isDocName(n) {
			t.Errorf("isDocName(%q) = true, want false", n)
		}
	}
}

func TestGitDocsEndpointGitRepo(t *testing.T) {
	t.Parallel()
	mux := newGitTestMux()

	t.Run("respects_gitignore_includes_untracked_and_sorts_case_insensitively", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		writeTestFile(t, filepath.Join(repo, ".gitignore"), "ignored/\nsecret.md\n")
		writeTestFile(t, filepath.Join(repo, "README.md"), "# root\n")
		writeTestFile(t, filepath.Join(repo, "docs", "Alpha.markdown"), "# alpha\n")
		writeTestFile(t, filepath.Join(repo, "docs", "beta.MD"), "# beta\n")
		writeTestFile(t, filepath.Join(repo, "docs", "code.go"), "package docs\n")
		writeTestFile(t, filepath.Join(repo, "ignored", "nope.md"), "# ignored\n")
		writeTestFile(t, filepath.Join(repo, "secret.md"), "# secret\n")
		runGitTest(t, repo, "add", ".gitignore", "README.md", "docs/Alpha.markdown", "docs/code.go")
		runGitTest(t, repo, "commit", "-m", "init")
		// Leave docs/beta.MD untracked (not ignored) — must be included.

		// Query from subfolder: still lists the whole repo.
		sub := filepath.Join(repo, "docs")
		rec := doGitControlReq(t, mux, http.MethodGet, "/v1/git/docs?cwd="+url.QueryEscape(sub), true)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
		}
		var resp GitDocsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Partial {
			t.Errorf("partial = true, want false")
		}
		want := []GitDoc{
			{Path: joinNativePath(repo, "docs/Alpha.markdown"), Name: "Alpha.markdown", Dir: joinNativePath(repo, "docs")},
			{Path: joinNativePath(repo, "docs/beta.MD"), Name: "beta.MD", Dir: joinNativePath(repo, "docs")},
			{Path: joinNativePath(repo, "README.md"), Name: "README.md", Dir: nativeCleanPath(repo)},
		}
		if len(resp.Docs) != len(want) {
			t.Fatalf("docs = %+v, want %+v", resp.Docs, want)
		}
		for i := range want {
			if resp.Docs[i] != want[i] {
				t.Errorf("docs[%d] = %+v, want %+v", i, resp.Docs[i], want[i])
			}
		}
	})

	t.Run("caps_at_500_docs_and_sets_partial", func(t *testing.T) {
		t.Parallel()
		repo := initTestRepo(t)
		for i := range 505 {
			writeTestFile(t, filepath.Join(repo, fmt.Sprintf("doc-%04d.md", i)), "# doc\n")
		}
		rec := doGitControlReq(t, mux, http.MethodGet, "/v1/git/docs?cwd="+url.QueryEscape(repo), true)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
		}
		var resp GitDocsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.Partial {
			t.Errorf("partial = false, want true")
		}
		if len(resp.Docs) != gitDocsLimit {
			t.Errorf("len(docs) = %d, want %d", len(resp.Docs), gitDocsLimit)
		}
	})
}

func TestWalkLocalDocsNonGit(t *testing.T) {
	t.Parallel()

	t.Run("skips_docsSkip_dotfiles_symlinks_and_tcc_on_darwin", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, "README.md"), "# root\n")
		writeTestFile(t, filepath.Join(root, "notes", "guide.markdown"), "# guide\n")
		writeTestFile(t, filepath.Join(root, ".hidden", "secret.md"), "# hidden\n")
		writeTestFile(t, filepath.Join(root, ".dotfile.md"), "# dot\n")
		writeTestFile(t, filepath.Join(root, "node_modules", "pkg", "README.md"), "# nm\n")
		writeTestFile(t, filepath.Join(root, "vendor", "README.md"), "# vendor\n")
		writeTestFile(t, filepath.Join(root, "dist", "README.md"), "# dist\n")
		writeTestFile(t, filepath.Join(root, "build", "README.md"), "# build\n")
		writeTestFile(t, filepath.Join(root, "Library", "README.md"), "# lib\n")
		writeTestFile(t, filepath.Join(root, "Desktop", "desk.md"), "# desk\n")
		writeTestFile(t, filepath.Join(root, "Documents", "doc.md"), "# doc\n")
		writeTestFile(t, filepath.Join(root, "Downloads", "dl.md"), "# dl\n")

		// Symlink loop and file symlink must never be followed.
		outside := t.TempDir()
		writeTestFile(t, filepath.Join(outside, "escaped.md"), "# escape\n")
		if err := os.Symlink(root, filepath.Join(root, "loop")); err != nil && runtime.GOOS != "windows" {
			t.Fatalf("symlink loop: %v", err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "ext")); err != nil && runtime.GOOS != "windows" {
			t.Fatalf("symlink ext: %v", err)
		}
		if err := os.Symlink(filepath.Join(outside, "escaped.md"), filepath.Join(root, "link.md")); err != nil && runtime.GOOS != "windows" {
			t.Fatalf("symlink file: %v", err)
		}

		// Darwin mode skips Desktop/Documents/Downloads.
		darwinOpts := defaultDocsWalkOptions()
		darwinOpts.skipTCC = true
		darwinDocs, partial := walkLocalDocs(context.Background(), root, darwinOpts)
		if partial {
			t.Errorf("darwin partial = true, want false")
		}
		gotDarwin := make([]string, len(darwinDocs))
		for i, d := range darwinDocs {
			gotDarwin[i] = d.Name
		}
		if strings.Join(gotDarwin, ",") != "guide.markdown,README.md" {
			t.Errorf("darwin docs = %v, want [guide.markdown README.md]", gotDarwin)
		}

		// Non-darwin mode includes Desktop/Documents/Downloads (still skips _docsSkip, dotfiles, symlinks).
		linuxOpts := defaultDocsWalkOptions()
		linuxOpts.skipTCC = false
		linuxDocs, partial := walkLocalDocs(context.Background(), root, linuxOpts)
		if partial {
			t.Errorf("linux partial = true, want false")
		}
		gotLinux := make([]string, len(linuxDocs))
		for i, d := range linuxDocs {
			gotLinux[i] = d.Name
		}
		if strings.Join(gotLinux, ",") != "desk.md,doc.md,dl.md,guide.markdown,README.md" {
			t.Errorf("linux docs = %v, want [desk.md doc.md dl.md guide.markdown README.md]", gotLinux)
		}
	})

	t.Run("depth_entry_perFolder_and_docsLimit_caps", func(t *testing.T) {
		t.Parallel()

		// Depth cap (maxDepth = 2).
		depthRoot := t.TempDir()
		writeTestFile(t, filepath.Join(depthRoot, "d0.md"), "# 0")
		writeTestFile(t, filepath.Join(depthRoot, "a", "d1.md"), "# 1")
		writeTestFile(t, filepath.Join(depthRoot, "a", "b", "d2.md"), "# 2")
		writeTestFile(t, filepath.Join(depthRoot, "a", "b", "c", "d3.md"), "# 3")
		opts := defaultDocsWalkOptions()
		opts.maxDepth = 2
		docs, partial := walkLocalDocs(context.Background(), depthRoot, opts)
		if !partial {
			t.Errorf("depth partial = false, want true")
		}
		if len(docs) != 3 {
			t.Errorf("depth docs = %+v, want 3 (d0, d1, d2)", docs)
		}

		// Entries limit cap.
		entriesOpts := defaultDocsWalkOptions()
		entriesOpts.entriesLimit = 2
		_, ePartial := walkLocalDocs(context.Background(), depthRoot, entriesOpts)
		if !ePartial {
			t.Errorf("entries cap partial = false, want true")
		}

		// Per-folder limit cap (still descends into subdirs).
		pfRoot := t.TempDir()
		writeTestFile(t, filepath.Join(pfRoot, "a.md"), "# a")
		writeTestFile(t, filepath.Join(pfRoot, "b.md"), "# b")
		writeTestFile(t, filepath.Join(pfRoot, "c.md"), "# c")
		writeTestFile(t, filepath.Join(pfRoot, "sub", "z.md"), "# z")
		pfOpts := defaultDocsWalkOptions()
		pfOpts.perFolderLimit = 2
		pfDocs, pfPartial := walkLocalDocs(context.Background(), pfRoot, pfOpts)
		if !pfPartial {
			t.Errorf("perFolder partial = false, want true")
		}
		if len(pfDocs) != 3 {
			t.Errorf("perFolder docs = %+v, want 3 (2 from root + 1 from sub)", pfDocs)
		}

		// Global docs limit cap.
		dlOpts := defaultDocsWalkOptions()
		dlOpts.docsLimit = 2
		dlDocs, dlPartial := walkLocalDocs(context.Background(), pfRoot, dlOpts)
		if !dlPartial {
			t.Errorf("docsLimit partial = false, want true")
		}
		if len(dlDocs) != 2 {
			t.Errorf("docsLimit docs = %+v, want 2", dlDocs)
		}
	})

	t.Run("http_endpoint_non_git_fallback", func(t *testing.T) {
		t.Parallel()
		mux := newGitTestMux()
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "NOTES.md"), "# notes\n")
		writeTestFile(t, filepath.Join(dir, "node_modules", "ignored.md"), "# skip\n")

		rec := doGitControlReq(t, mux, http.MethodGet, "/v1/git/docs?cwd="+url.QueryEscape(dir), true)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
		}
		var resp GitDocsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Partial || len(resp.Docs) != 1 || resp.Docs[0].Name != "NOTES.md" || resp.Docs[0].Dir != nativeCleanPath(dir) {
			t.Fatalf("non-git http docs = %+v", resp)
		}
	})
}
