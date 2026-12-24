package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testHarness struct {
	t    *testing.T
	home string
	env  map[string]string
	now  time.Time
}

func newHarness(t *testing.T) *testHarness {
	t.Helper()
	dir := t.TempDir()
	fctHome := filepath.Join(dir, "fct")
	return &testHarness{
		t:    t,
		home: fctHome,
		env: map[string]string{
			"HOME":     dir,
			"FCT_HOME": fctHome,
		},
		now: time.Date(2026, 12, 25, 1, 4, 0, 0, time.UTC),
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
	}
	err := app.run(args)
	return out.String(), errBuf.String(), err
}

func TestInitAndForce(t *testing.T) {
	h := newHarness(t)

	out, _, err := h.run("init")
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if !strings.Contains(out, "4 created, 0 overwritten, 0 skipped") {
		t.Fatalf("unexpected init output: %q", out)
	}

	// Verify expected directories exist.
	for _, rel := range []string{"crons", "tasks", "projects"} {
		info, err := os.Stat(filepath.Join(h.home, rel))
		if err != nil || !info.IsDir() {
			t.Errorf("missing dir %s: %v", rel, err)
		}
	}

	// Verify expected files exist.
	for _, rel := range []string{
		"SKILL.md",
		"inbox.md",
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
	if !strings.Contains(out, "0 created, 0 overwritten, 4 skipped") {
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
	if !strings.Contains(out, "0 created, 4 overwritten, 0 skipped") {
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
	taskDir := filepath.Join(h.home, "tasks", "my-app", "fix-ios-reconnect")
	st, err := readState(filepath.Join(taskDir, "state.json"))
	if err != nil {
		t.Fatalf("readState: %v", err)
	}
	if st.ID != "fix-ios-reconnect" || st.Project != "my-app" || st.Status != StatusTodo || st.Branch != "task/fix-ios-reconnect" || st.UpdatedAt != "2026-12-25T01:04:00Z" {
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

	// Create backlog, need-human, and done tasks to test --status and --active filtering.
	if _, _, err := h.run("create", "other-app", "parked-task", "--title", "Parked", "--status", "backlog"); err != nil {
		t.Fatalf("create --status backlog failed: %v", err)
	}
	if _, _, err := h.run("create", "other-app", "human-task", "--title", "Needs human", "--status", "need-human"); err != nil {
		t.Fatalf("create --status need-human failed: %v", err)
	}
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
	if !strings.Contains(out, "my-app/fix-ios-reconnect") || !strings.Contains(out, "other-app/old-task") || !strings.Contains(out, "other-app/parked-task") {
		t.Fatalf("list missing tasks:\n%s", out)
	}

	// List --active excludes backlog and done, includes running and need-human.
	out, _, err = h.run("list", "--active", "--json")
	if err != nil {
		t.Fatalf("list --active --json failed: %v", err)
	}
	var active []TaskState
	if err := json.Unmarshal([]byte(out), &active); err != nil {
		t.Fatalf("unmarshal list json: %v\n%s", err, out)
	}
	if len(active) != 2 || active[0].ID != "fix-ios-reconnect" || active[1].ID != "human-task" {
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
		{"create", "my-app", "task-bad-status", "--status", "bogus"},
		{"update", "my-app", "task-1", "--status", "bogus"},
		{"update", "my-app", "task-1", "--role", "../evil"},
		{"update", "my-app", "task-1", "--round", "-1"},
		{"start", "my-app", "task-1", "--role", "../evil"},
		{"start", "my-app", "task-1", "--role", "-bad"},
	}

	for _, args := range badCases {
		if _, _, err := h.run(args...); err == nil {
			t.Errorf("expected error for args %v, got nil", args)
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

	stepsDir := filepath.Join(h.home, "tasks", "my-app", "task-1", "steps")
	projectsDir := filepath.Join(h.home, "projects")

	// Start oracle (key=value output): status=running, round stays 0.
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
		"brief_file=" + filepath.Join(h.home, "tasks", "my-app", "task-1", "brief.md"),
		"step_file=" + filepath.Join(stepsDir, "01-oracle.md"),
		"projects_dir=" + projectsDir,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("start oracle output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "role_file=") {
		t.Errorf("start output should not contain role_file:\n%s", out)
	}
	st, err := readState(filepath.Join(h.home, "tasks", "my-app", "task-1", "state.json"))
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
		res.StepFile != filepath.Join(stepsDir, "02-worker.md") || res.ProjectsDir != projectsDir {
		t.Fatalf("unexpected start worker json: %+v", res)
	}
	st, _ = readState(filepath.Join(h.home, "tasks", "my-app", "task-1", "state.json"))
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
	st, _ = readState(filepath.Join(h.home, "tasks", "my-app", "task-1", "state.json"))
	if st.Status != StatusRunning || st.Role != "reviewer" || st.Round != 1 {
		t.Fatalf("unexpected state after reviewer start: %+v", st)
	}

	// Simulate 03-reviewer.md, then start an arbitrary custom role (--role qa) without any role file.
	if err := os.WriteFile(filepath.Join(stepsDir, "03-reviewer.md"), []byte("changes requested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = h.run("start", "my-app", "task-1", "--role", "qa", "--json")
	if err != nil {
		t.Fatalf("start custom role qa failed: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal qa start json: %v", err)
	}
	if res.Role != "qa" || res.Tab != "my-app-task-1-qa" || res.StepFile != filepath.Join(stepsDir, "04-qa.md") || res.Round != 1 {
		t.Fatalf("unexpected custom role qa json: %+v", res)
	}

	// Start second worker: round increments to 2.
	if err := os.WriteFile(filepath.Join(stepsDir, "04-qa.md"), []byte("qa report\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.run("start", "my-app", "task-1", "--role", "worker"); err != nil {
		t.Fatalf("second start worker failed: %v", err)
	}
	st, _ = readState(filepath.Join(h.home, "tasks", "my-app", "task-1", "state.json"))
	if st.Status != StatusRunning || st.Role != "worker" || st.Round != 2 {
		t.Fatalf("unexpected state after second worker start: %+v", st)
	}
}

func TestCheckQuietAndActionable(t *testing.T) {
	h := newHarness(t)
	if _, _, err := h.run("init"); err != nil {
		t.Fatal(err)
	}

	// Create tasks that should NOT trigger alerts: backlog, fresh running, need-human, done.
	for _, tc := range []struct {
		id     string
		status string
	}{
		{"t-backlog", StatusBacklog},
		{"t-fresh", StatusRunning},
		{"t-need-human", StatusNeedHuman},
		{"t-done", StatusDone},
	} {
		if _, _, err := h.run("create", "my-app", tc.id, "--status", tc.status); err != nil {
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

	// Advance clock by 45m so t-fresh becomes stale; add todo and review tasks.
	h.now = h.now.Add(45 * time.Minute)
	if _, _, err := h.run("create", "my-app", "t-todo"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.run("create", "my-app", "t-review", "--status", StatusReview); err != nil {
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
	if reasons["t-fresh"] != "stale" || reasons["t-todo"] != "todo" || reasons["t-review"] != "review" {
		t.Fatalf("unexpected alert reasons: %+v", reasons)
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
