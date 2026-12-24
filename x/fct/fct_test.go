package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type runCall struct {
	kind       string // "run", "pipeline"
	name       string
	args       []string
	env        []string
	secondName string
	secondArgs []string
}

type fakeRunner struct {
	calls      []runCall
	runFn      func(name string, args []string, env []string) (string, string, error)
	pipelineFn func(firstName string, firstArgs []string, secondName string, secondArgs []string) error
}

func (f *fakeRunner) Run(_ context.Context, name string, args []string, env []string) (string, string, error) {
	f.calls = append(f.calls, runCall{kind: "run", name: name, args: append([]string(nil), args...), env: append([]string(nil), env...)})
	if f.runFn != nil {
		return f.runFn(name, args, env)
	}
	return "", "", nil
}

func (f *fakeRunner) RunPipeline(_ context.Context, firstName string, firstArgs []string, secondName string, secondArgs []string) error {
	f.calls = append(f.calls, runCall{
		kind:       "pipeline",
		name:       firstName,
		args:       append([]string(nil), firstArgs...),
		secondName: secondName,
		secondArgs: append([]string(nil), secondArgs...),
	})
	if f.pipelineFn != nil {
		return f.pipelineFn(firstName, firstArgs, secondName, secondArgs)
	}
	return nil
}

type testHarness struct {
	t      *testing.T
	home   string
	env    map[string]string
	now    time.Time
	runner *fakeRunner
}

func newHarness(t *testing.T) *testHarness {
	t.Helper()
	dir := t.TempDir()
	fctHome := filepath.Join(dir, "fct")
	return &testHarness{
		t:    t,
		home: fctHome,
		env: map[string]string{
			"HOME":         dir,
			"FCT_HOME":     fctHome,
			"FCT_PROJECTS": filepath.Join(dir, "projects"),
		},
		now:    time.Date(2026, 12, 25, 1, 4, 0, 0, time.UTC),
		runner: &fakeRunner{},
	}
}

func (h *testHarness) run(args ...string) (string, string, error) {
	h.t.Helper()
	var out, errBuf bytes.Buffer
	app := &App{
		stdout: &out,
		stderr: &errBuf,
		getenv: func(k string) string { return h.env[k] },
		now:    func() time.Time { return h.now },
		runner: h.runner,
	}
	err := app.run(context.Background(), args)
	return out.String(), errBuf.String(), err
}

func TestInitAndForce(t *testing.T) {
	h := newHarness(t)

	out, _, err := h.run("init")
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if !strings.Contains(out, "7 created, 0 overwritten, 0 skipped") {
		t.Fatalf("unexpected init output: %q", out)
	}

	// Verify expected files exist.
	for _, rel := range []string{
		"SKILL.md",
		"inbox.md",
		"roles/oracle.md",
		"roles/worker.md",
		"roles/reviewer.md",
		"crons/poll-tasks.md",
		"crons/cleanup.md",
	} {
		if _, err := os.Stat(filepath.Join(h.home, rel)); err != nil {
			t.Errorf("missing %s: %v", rel, err)
		}
	}

	// Modify inbox.md and verify init without --force preserves it.
	inboxPath := filepath.Join(h.home, "inbox.md")
	if err := os.WriteFile(inboxPath, []byte("custom inbox\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = h.run("init")
	if err != nil {
		t.Fatalf("second init failed: %v", err)
	}
	if !strings.Contains(out, "0 created, 0 overwritten, 7 skipped") {
		t.Fatalf("unexpected second init output: %q", out)
	}
	got, _ := os.ReadFile(inboxPath)
	if string(got) != "custom inbox\n" {
		t.Fatalf("inbox.md was overwritten without --force: %q", string(got))
	}

	// --force overwrites existing templates.
	out, _, err = h.run("init", "--force")
	if err != nil {
		t.Fatalf("init --force failed: %v", err)
	}
	if !strings.Contains(out, "0 created, 7 overwritten, 0 skipped") {
		t.Fatalf("unexpected init --force output: %q", out)
	}
	got, _ = os.ReadFile(inboxPath)
	if !strings.Contains(string(got), "# FCT Inbox") {
		t.Fatalf("inbox.md was not restored by --force: %q", string(got))
	}
}

func TestCreateUpdateListShow(t *testing.T) {
	h := newHarness(t)
	if _, _, err := h.run("init"); err != nil {
		t.Fatal(err)
	}

	// Create task with flags after positional args.
	if _, _, err := h.run("create", "my-app", "fix-ios-reconnect", "--title", "Fix iOS reconnect on network switch"); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	// Duplicate create must fail.
	if _, _, err := h.run("create", "my-app", "fix-ios-reconnect"); err == nil {
		t.Fatalf("expected error on duplicate create")
	}

	// Verify state.json schema and atomic cleanliness (no leftover temp files).
	taskDir := filepath.Join(h.home, "projects", "my-app", "tasks", "fix-ios-reconnect")
	st, err := readState(filepath.Join(taskDir, "state.json"))
	if err != nil {
		t.Fatalf("readState: %v", err)
	}
	if st.ID != "fix-ios-reconnect" || st.Project != "my-app" || st.Status != StatusQueued || st.Branch != "task/fix-ios-reconnect" || st.UpdatedAt != "2026-12-25T01:04:00Z" {
		t.Fatalf("unexpected initial state: %+v", st)
	}

	// Update fields and advance clock.
	h.now = h.now.Add(5 * time.Minute)
	if _, _, err := h.run("update", "my-app", "fix-ios-reconnect", "--status", "running", "--role", "worker", "--tab", "my-app-fix-ios-reconnect-worker", "--round", "1"); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	st, err = readState(filepath.Join(taskDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != StatusRunning || st.Role != "worker" || st.Tab != "my-app-fix-ios-reconnect-worker" || st.Round != 1 || st.Title != "Fix iOS reconnect on network switch" {
		t.Fatalf("unexpected updated state: %+v", st)
	}

	// Ensure no temp files remain after atomic write.
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".state-") {
			t.Fatalf("leftover temp file found: %s", e.Name())
		}
	}

	// Create a second done task to test --active and --project filtering.
	if _, _, err := h.run("create", "other-app", "old-task", "--title", "Old"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.run("update", "other-app", "old-task", "--status", "done"); err != nil {
		t.Fatal(err)
	}

	// List all (table).
	out, _, err := h.run("list")
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if !strings.Contains(out, "my-app/fix-ios-reconnect") || !strings.Contains(out, "other-app/old-task") {
		t.Fatalf("list missing tasks:\n%s", out)
	}

	// List --active excludes done.
	out, _, err = h.run("list", "--active", "--json")
	if err != nil {
		t.Fatalf("list --active --json failed: %v", err)
	}
	var active []TaskState
	if err := json.Unmarshal([]byte(out), &active); err != nil {
		t.Fatalf("unmarshal list json: %v\n%s", err, out)
	}
	if len(active) != 1 || active[0].ID != "fix-ios-reconnect" {
		t.Fatalf("unexpected active tasks: %+v", active)
	}

	// Add a step file and verify show lists it.
	if err := os.WriteFile(filepath.Join(taskDir, "steps", "01-oracle.md"), []byte("# Plan\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = h.run("show", "my-app", "fix-ios-reconnect")
	if err != nil {
		t.Fatalf("show failed: %v", err)
	}
	if !strings.Contains(out, `"id": "fix-ios-reconnect"`) || !strings.Contains(out, "01-oracle.md") {
		t.Fatalf("unexpected show output:\n%s", out)
	}
}

func TestValidationErrors(t *testing.T) {
	h := newHarness(t)
	if _, _, err := h.run("init"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.run("create", "my-app", "task-1"); err != nil {
		t.Fatal(err)
	}

	badCases := [][]string{
		{"create", "../evil", "task-1"},
		{"create", "my-app", ".."},
		{"create", "my-app", "-leading-dash"},
		{"create", "my-app", "bad/slash"},
		{"create", "my-app", "bad space"},
		{"update", "my-app", "task-1", "--status", "bogus"},
		{"update", "my-app", "task-1", "--role", "../evil"},
		{"update", "my-app", "task-1", "--round", "-1"},
		{"start", "my-app", "task-1", "--role", "nonexistent"},
		{"sync", "my-app", "task-1", "-bad-node", "box-b", "--dry-run"},
		{"sync", "my-app", "task-1", "box-a", "box-b", "--base", "origin/master; rm -rf /", "--dry-run"},
		{"cleanup", "--node", "bad;node"},
	}

	for _, args := range badCases {
		if _, _, err := h.run(args...); err == nil {
			t.Errorf("expected error for args %v, got nil", args)
		}
	}
}

func TestRolesDiscovery(t *testing.T) {
	h := newHarness(t)
	if _, _, err := h.run("init"); err != nil {
		t.Fatal(err)
	}

	// Horizontally add a custom role.
	customRole := "---\ndescription: Automated QA verifier\nmode: read-only\n---\n\n# QA\n"
	if err := os.WriteFile(filepath.Join(h.home, "roles", "qa.md"), []byte(customRole), 0o644); err != nil {
		t.Fatal(err)
	}

	out, _, err := h.run("roles")
	if err != nil {
		t.Fatalf("roles failed: %v", err)
	}
	for _, want := range []string{"oracle", "worker", "reviewer", "qa", "Automated QA verifier", "read-only", "read-write"} {
		if !strings.Contains(out, want) {
			t.Errorf("roles output missing %q:\n%s", want, out)
		}
	}
}

func TestStart(t *testing.T) {
	h := newHarness(t)
	if _, _, err := h.run("init"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.run("create", "my-app", "task-1", "--title", "Test start"); err != nil {
		t.Fatal(err)
	}

	stepsDir := filepath.Join(h.home, "projects", "my-app", "tasks", "task-1", "steps")

	// Start oracle (key=value output): status=running, round stays 0, zero subprocesses.
	out, _, err := h.run("start", "my-app", "task-1", "--role", "oracle")
	if err != nil {
		t.Fatalf("start oracle failed: %v", err)
	}
	for _, want := range []string{
		"project=my-app",
		"id=task-1",
		"branch=task/task-1",
		"role=oracle",
		"tab=my-app-task-1-oracle",
		"round=0",
		"role_file=" + filepath.Join(h.home, "roles", "oracle.md"),
		"brief_file=" + filepath.Join(h.home, "projects", "my-app", "tasks", "task-1", "brief.md"),
		"step_file=" + filepath.Join(stepsDir, "01-oracle.md"),
		"projects_dir=" + h.env["FCT_PROJECTS"],
	} {
		if !strings.Contains(out, want) {
			t.Errorf("start oracle output missing %q:\n%s", want, out)
		}
	}
	if len(h.runner.calls) != 0 {
		t.Fatalf("fct start must not execute subprocesses, got %d calls", len(h.runner.calls))
	}
	st, err := readState(filepath.Join(h.home, "projects", "my-app", "tasks", "task-1", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != StatusRunning || st.Role != "oracle" || st.Round != 0 || st.Tab != "my-app-task-1-oracle" {
		t.Fatalf("unexpected state after oracle start: %+v", st)
	}

	// Simulate oracle writing 01-oracle.md, then start worker with custom --tab and --json.
	if err := os.WriteFile(filepath.Join(stepsDir, "01-oracle.md"), []byte("plan\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = h.run("start", "my-app", "task-1", "--role", "worker", "--tab", "custom-worker-tab", "--json")
	if err != nil {
		t.Fatalf("start worker failed: %v", err)
	}
	var res startOutput
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal start json: %v\n%s", err, out)
	}
	if res.Project != "my-app" || res.ID != "task-1" || res.Branch != "task/task-1" ||
		res.Role != "worker" || res.Tab != "custom-worker-tab" || res.Round != 1 ||
		res.StepFile != filepath.Join(stepsDir, "02-worker.md") || res.ProjectsDir != h.env["FCT_PROJECTS"] {
		t.Fatalf("unexpected start worker json: %+v", res)
	}
	st, _ = readState(filepath.Join(h.home, "projects", "my-app", "tasks", "task-1", "state.json"))
	if st.Status != StatusRunning || st.Role != "worker" || st.Round != 1 || st.Tab != "custom-worker-tab" {
		t.Fatalf("unexpected state after worker start: %+v", st)
	}

	// Simulate 02-worker.md, then start reviewer: status=running, round stays 1.
	if err := os.WriteFile(filepath.Join(stepsDir, "02-worker.md"), []byte("impl\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = h.run("start", "my-app", "task-1", "--role", "reviewer", "--json")
	if err != nil {
		t.Fatalf("start reviewer failed: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal reviewer start json: %v", err)
	}
	if res.StepFile != filepath.Join(stepsDir, "03-reviewer.md") || res.Round != 1 || res.Tab != "my-app-task-1-reviewer" {
		t.Fatalf("unexpected reviewer start json: %+v", res)
	}
	st, _ = readState(filepath.Join(h.home, "projects", "my-app", "tasks", "task-1", "state.json"))
	if st.Status != StatusRunning || st.Role != "reviewer" || st.Round != 1 {
		t.Fatalf("unexpected state after reviewer start: %+v", st)
	}

	// Simulate 03-reviewer.md, then start second worker: round increments to 2.
	if err := os.WriteFile(filepath.Join(stepsDir, "03-reviewer.md"), []byte("changes requested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.run("start", "my-app", "task-1", "--role", "worker"); err != nil {
		t.Fatalf("second start worker failed: %v", err)
	}
	st, _ = readState(filepath.Join(h.home, "projects", "my-app", "tasks", "task-1", "state.json"))
	if st.Status != StatusRunning || st.Role != "worker" || st.Round != 2 {
		t.Fatalf("unexpected state after second worker start: %+v", st)
	}
	if len(h.runner.calls) != 0 {
		t.Fatalf("fct start must never invoke runner, got %d calls", len(h.runner.calls))
	}
}

func TestSyncDryRunAndPipeline(t *testing.T) {
	h := newHarness(t)
	if _, _, err := h.run("init"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.run("create", "my-app", "fix-1"); err != nil {
		t.Fatal(err)
	}

	// Dry-run prints pipeline and does not execute.
	out, _, err := h.run("sync", "my-app", "fix-1", "box-a", "box-b", "--base", "origin/main", "--dry-run")
	if err != nil {
		t.Fatalf("sync --dry-run failed: %v", err)
	}
	for _, want := range []string{
		"ssh box-a.tunn",
		"ssh box-b.tunn",
		"bundle create -",
		"origin/main..task/fix-1",
		"mktemp /tmp/fct-bundle.XXXXXX",
		"worktree add -B",
		"checkout -B",
		"trap",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("sync dry-run output missing %q:\n%s", want, out)
		}
	}
	if len(h.runner.calls) != 0 {
		t.Fatalf("sync --dry-run should not run pipeline")
	}

	// Live sync executes pipeline via Runner.
	out, _, err = h.run("sync", "my-app", "fix-1", "box-a", "box-b")
	if err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	if !strings.Contains(out, "synced my-app/fix-1 (task/fix-1) from box-a to box-b") {
		t.Fatalf("unexpected sync output: %q", out)
	}
	if len(h.runner.calls) != 1 || h.runner.calls[0].kind != "pipeline" {
		t.Fatalf("expected 1 pipeline call, got %+v", h.runner.calls)
	}
	call := h.runner.calls[0]
	if call.name != "ssh" || call.args[0] != "box-a.tunn" || call.secondName != "ssh" || call.secondArgs[0] != "box-b.tunn" {
		t.Fatalf("unexpected pipeline endpoints: %+v", call)
	}
}

func TestCheckQuietAndActionable(t *testing.T) {
	h := newHarness(t)
	if _, _, err := h.run("init"); err != nil {
		t.Fatal(err)
	}

	// Create tasks that should NOT trigger alerts: queued, fresh running, done, abandoned.
	for _, tc := range []struct {
		id     string
		status string
	}{
		{"t-queued", StatusQueued},
		{"t-fresh", StatusRunning},
		{"t-done", StatusDone},
		{"t-abandoned", StatusAbandoned},
	} {
		if _, _, err := h.run("create", "my-app", tc.id); err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.run("update", "my-app", tc.id, "--status", tc.status); err != nil {
			t.Fatal(err)
		}
	}

	// Quiet check must produce empty stdout and nil error.
	out, _, err := h.run("check", "--stale", "30m")
	if err != nil {
		t.Fatalf("quiet check failed: %v", err)
	}
	if out != "" {
		t.Fatalf("expected empty output for quiet check, got:\n%s", out)
	}

	// Advance clock by 45m so t-fresh becomes stale; add review and blocked tasks.
	h.now = h.now.Add(45 * time.Minute)
	if _, _, err := h.run("create", "my-app", "t-review"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.run("update", "my-app", "t-review", "--status", StatusReview); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.run("create", "my-app", "t-blocked"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.run("update", "my-app", "t-blocked", "--status", StatusBlocked); err != nil {
		t.Fatal(err)
	}

	out, _, err = h.run("check", "--stale", "30m", "--json")
	if err != nil {
		t.Fatalf("check --json failed: %v", err)
	}
	var alerts []checkAlert
	if err := json.Unmarshal([]byte(out), &alerts); err != nil {
		t.Fatalf("unmarshal check json: %v\n%s", err, out)
	}
	if len(alerts) != 3 {
		t.Fatalf("expected 3 alerts, got %d: %+v", len(alerts), alerts)
	}
	reasons := map[string]string{}
	for _, al := range alerts {
		reasons[al.ID] = al.Reason
	}
	if reasons["t-fresh"] != "stale" || reasons["t-review"] != "review" || reasons["t-blocked"] != "blocked" {
		t.Fatalf("unexpected alert reasons: %+v", reasons)
	}
}

func TestCleanupDryRunAndApply(t *testing.T) {
	h := newHarness(t)
	if _, _, err := h.run("init"); err != nil {
		t.Fatal(err)
	}

	// Active task (must be kept), done task (remove), abandoned task (remove).
	// "orphan-task" is not in FCT_HOME (missing -> remove).
	for _, tc := range []struct {
		id     string
		status string
	}{
		{"active-task", StatusRunning},
		{"done-task", StatusDone},
		{"abandoned-task", StatusAbandoned},
	} {
		if _, _, err := h.run("create", "my-app", tc.id); err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.run("update", "my-app", tc.id, "--status", tc.status); err != nil {
			t.Fatal(err)
		}
	}

	var listCmds []string
	var removedCmds []string
	h.runner.runFn = func(name string, args []string, _ []string) (string, string, error) {
		if name != "ssh" {
			return "", "", errors.New("unexpected binary: " + name)
		}
		if len(args) >= 2 && args[0] == "tunn.sh" && args[1] == "info" {
			return `{"room":"test-room","self":"agent","nodes":[{"name":"box-a","status":"online"},{"name":"box-b","status":"offline"},{"name":"box-c","status":"online"}]}`, "", nil
		}
		if len(args) == 2 && args[0] == "box-a.tunn" {
			if strings.Contains(args[1], "for d in") {
				listCmds = append(listCmds, args[1])
				return strings.Join([]string{
					"/home/dev/projects/my-app.worktrees/active-task",
					"/home/dev/projects/my-app.worktrees/done-task",
					"/home/dev/projects/my-app.worktrees/abandoned-task",
					"/home/dev/projects/my-app.worktrees/orphan-task",
				}, "\n") + "\n", "", nil
			}
			removedCmds = append(removedCmds, args[1])
			return "", "", nil
		}
		if len(args) == 2 && args[0] == "box-c.tunn" && strings.Contains(args[1], "for d in") {
			listCmds = append(listCmds, args[1])
			return "", "", nil
		}
		return "", "", errors.New("unexpected ssh call: " + strings.Join(args, " "))
	}

	// Dry-run by default: lists done/abandoned only (skips active and missing without --prune-missing).
	out, _, err := h.run("cleanup")
	if err != nil {
		t.Fatalf("cleanup dry-run failed: %v", err)
	}
	if len(listCmds) != 2 {
		t.Fatalf("expected 2 list commands (box-a and empty box-c), got %d", len(listCmds))
	}
	if !strings.HasPrefix(listCmds[0], "sh -c ") || !strings.Contains(listCmds[0], `if [ -d "$d" ]`) {
		t.Fatalf("listCmd must use POSIX sh -c with if [ -d \"$d\" ]: %q", listCmds[0])
	}
	if len(removedCmds) != 0 {
		t.Fatalf("dry-run should not remove anything, got: %v", removedCmds)
	}
	if strings.Contains(out, "active-task") {
		t.Fatalf("cleanup must not touch active-task:\n%s", out)
	}
	if strings.Contains(out, "orphan-task") {
		t.Fatalf("cleanup must not touch orphan-task without --prune-missing:\n%s", out)
	}
	for _, want := range []string{
		"[dry-run] box-a: remove my-app/done-task (done)",
		"[dry-run] box-a: remove my-app/abandoned-task (abandoned)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("cleanup dry-run missing %q:\n%s", want, out)
		}
	}

	// With --apply (no --prune-missing): removes done and abandoned, keeps orphan-task.
	out, _, err = h.run("cleanup", "--apply")
	if err != nil {
		t.Fatalf("cleanup --apply failed: %v", err)
	}
	if len(removedCmds) != 2 {
		t.Fatalf("expected 2 removal commands, got %d: %v", len(removedCmds), removedCmds)
	}
	if !strings.Contains(removedCmds[0], "worktree prune") {
		t.Fatalf("expected worktree prune in rm fallback command: %q", removedCmds[0])
	}
	for _, want := range []string{
		"[removed] box-a: my-app/done-task (done)",
		"[removed] box-a: my-app/abandoned-task (abandoned)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("cleanup --apply missing %q:\n%s", want, out)
		}
	}

	// With --apply --prune-missing: also removes orphan-task (missing).
	removedCmds = nil
	out, _, err = h.run("cleanup", "--apply", "--prune-missing")
	if err != nil {
		t.Fatalf("cleanup --apply --prune-missing failed: %v", err)
	}
	if len(removedCmds) != 3 {
		t.Fatalf("expected 3 removal commands with --prune-missing, got %d: %v", len(removedCmds), removedCmds)
	}
	if !strings.Contains(out, "[removed] box-a: my-app/orphan-task (missing)") {
		t.Fatalf("cleanup --apply --prune-missing missing orphan-task:\n%s", out)
	}
}

func TestSubcommandHelpExitsZero(t *testing.T) {
	h := newHarness(t)
	_, stderr, err := h.run("create", "--help")
	if err != nil {
		t.Fatalf("create --help returned error %v, want nil", err)
	}
	if !strings.Contains(stderr, "Usage of create:") {
		t.Fatalf("expected usage text on stderr, got: %q", stderr)
	}
}

func TestExecRunnerPipelineDownstreamError(t *testing.T) {
	err := (ExecRunner{}).RunPipeline(
		context.Background(),
		"sh", []string{"-c", "while true; do printf '0123456789\\n'; done"},
		"sh", []string{"-c", "echo downstream-boom >&2; exit 42"},
	)
	if err == nil {
		t.Fatalf("expected pipeline error, got nil")
	}
	if !strings.Contains(err.Error(), "downstream-boom") {
		t.Fatalf("pipeline error dropped downstream root cause: %v", err)
	}
}

func TestParseOnlineNodesPlainText(t *testing.T) {
	plain := `room test-room · you are agent (2/3 online)

box-a   linux/amd64   ssh box-a.tunn
box-b   offline
box-c   darwin/arm64  ssh box-c.tunn
`
	nodes, err := parseOnlineNodes(plain)
	if err != nil {
		t.Fatalf("parseOnlineNodes failed: %v", err)
	}
	if len(nodes) != 2 || nodes[0] != "box-a" || nodes[1] != "box-c" {
		t.Fatalf("unexpected online nodes: %v", nodes)
	}
}
