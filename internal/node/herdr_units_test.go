package node

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// TestHerdrAttachArgv pins the attach invocation: the terminal id, then the
// --takeover flag after it (never before).
func TestHerdrAttachArgv(t *testing.T) {
	if got := strings.Join(herdrAttachArgv("term_1", false), " "); got != "terminal attach term_1" {
		t.Errorf("argv = %q, want %q", got, "terminal attach term_1")
	}
	if got := strings.Join(herdrAttachArgv("term_1", true), " "); got != "terminal attach term_1 --takeover" {
		t.Errorf("takeover argv = %q, want %q", got, "terminal attach term_1 --takeover")
	}
}

// TestHerdrHasTerminalAttach: the probe answers yes only when herdr has the
// `terminal attach` verb; an older herdr (whose `terminal` command does not
// exist) fails it, so the session refuses rather than falling back to the TUI.
func TestHerdrHasTerminalAttach(t *testing.T) {
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "herdr" && len(args) == 3 && args[0] == "terminal" && args[1] == "attach" && args[2] == "--help" {
			return []byte("Usage: herdr terminal attach <TERMINAL_ID> [--takeover]\n"), nil
		}
		return nil, errors.New("unexpected " + name)
	})
	if !herdrHasTerminalAttach(context.Background()) {
		t.Error("probe reported no terminal attach for a herdr that has it")
	}
	withRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return nil, errors.New("error: unrecognized subcommand 'terminal'")
	})
	if herdrHasTerminalAttach(context.Background()) {
		t.Error("probe reported terminal attach for a herdr that lacks it")
	}
}

// TestHerdrUnitsBuild pins the flat unit model: one unit per pane, ordered by
// (workspace, tab, pane), an id of the pane's pane id (falling back to its
// terminal id), and the label chain.
func TestHerdrUnitsBuild(t *testing.T) {
	tabs := []Tab{
		{ID: "w1:t1", Title: "agents", Workspace: "w1", Active: true},
		{ID: "w2:t1", Title: "logs", Workspace: "w2"},
		{ID: "w2:t2", Title: "docs", Workspace: "w2"},
	}
	panes := []rawPaneStatus{
		{PaneID: "w2:p1", TerminalID: "term_d", TabID: "w2:t1", Focused: true},
		{PaneID: "w1:p1", TerminalID: "term_a", TabID: "w1:t1"},
		{PaneID: "w1:p2", TerminalID: "term_b", TabID: "w1:t1"},
		{PaneID: "w2:p2", TerminalID: "term_c", TabID: "w2:t2"},
	}
	units := herdrUnitsBuild(tabs, panes, "")
	// The client-visible id is the pane id; the terminal id stays the node's
	// attach target.
	wantIDs := []string{"w1:p1", "w1:p2", "w2:p1", "w2:p2"}
	if len(units) != len(wantIDs) {
		t.Fatalf("units = %+v, want %d", units, len(wantIDs))
	}
	for i, id := range wantIDs {
		if units[i].ID != id {
			t.Errorf("unit %d id = %q, want %q", i, units[i].ID, id)
		}
	}
	// The tab's custom label names each unit, and the split tab suffixes the
	// pane's 1-based index.
	wantTitles := []string{"agents · 1", "agents · 2", "logs", "docs"}
	for i, want := range wantTitles {
		if units[i].Title != want {
			t.Errorf("unit %d title = %q, want %q", i, units[i].Title, want)
		}
	}
	// No selection: the focused pane's unit is the active one.
	if !units[2].Active {
		t.Errorf("focused unit active = false, want true")
	}
	// A selection wins over the focused pane and marks exactly that unit.
	for _, u := range herdrUnitsBuild(tabs, panes, "w1:p2") {
		if got := u.ID == "w1:p2"; got != u.Active {
			t.Errorf("unit %s active = %v with selection w1:p2", u.ID, u.Active)
		}
	}
	// A pane herdr reports without a pane id falls back to its terminal id.
	oneTab := []Tab{{ID: "w1:t1", Title: "agents", Workspace: "w1"}}
	fallback := herdrUnitsBuild(oneTab, []rawPaneStatus{{TerminalID: "term_z", TabID: "w1:t1"}}, "")
	if len(fallback) != 1 || fallback[0].ID != "term_z" {
		t.Errorf("fallback units = %+v, want one unit with id term_z", fallback)
	}
	// A tab whose panes the listing omits still yields one unit.
	tabOnly := herdrUnitsBuild(tabs, nil, "")
	if len(tabOnly) != 3 || tabOnly[0].ID != "w1:t1" {
		t.Errorf("tab-only units = %+v, want one unit per tab", tabOnly)
	}
	// A unit nothing names still has a title: "Tab <place>".
	bare := herdrUnitsBuild([]Tab{{ID: "w9:t9", Workspace: "w9"}}, []rawPaneStatus{{PaneID: "w9:p1", TabID: "w9:t9"}}, "")
	if len(bare) != 1 || bare[0].Title != "Tab 1" {
		t.Errorf("bare unit = %+v, want title Tab 1", bare)
	}
}

// ── herdr session attach ───────────────────────────────────────────────────

// fakeBuffer is an io.ReadWriter the session tests collect output in.
type fakeBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (f *fakeBuffer) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.b.Write(p)
}

func (f *fakeBuffer) Read([]byte) (int, error) { return 0, os.ErrClosed }

func (f *fakeBuffer) String() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.b.String()
}

// fakeChannel stands in for the caller's ssh.Channel: writes are recorded,
// reads block until the channel closes (so the pty copy loop parks).
type fakeChannel struct {
	out    fakeBuffer
	err    fakeBuffer
	closed chan struct{}
	once   sync.Once
}

func newFakeChannel() *fakeChannel {
	return &fakeChannel{closed: make(chan struct{})}
}

func (c *fakeChannel) Read([]byte) (int, error) { <-c.closed; return 0, os.ErrClosed }
func (c *fakeChannel) Write(p []byte) (int, error) {
	return c.out.Write(p)
}
func (c *fakeChannel) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}
func (c *fakeChannel) CloseWrite() error                              { return nil }
func (c *fakeChannel) SendRequest(string, bool, []byte) (bool, error) { return true, nil }
func (c *fakeChannel) Stderr() io.ReadWriter                          { return &c.err }

func (c *fakeChannel) output() string { return c.out.String() }
func (c *fakeChannel) stderr() string { return c.err.String() }

// herdrTestSession is a *session wired to runHerdr against a fake channel.
func herdrTestSession(ch *fakeChannel) *session {
	return &session{
		srv:    &innerServer{shell: "herdr"},
		ch:     ch,
		done:   make(chan struct{}),
		status: newOscSniffer(),
		att:    newHerdrAttach(),
		pty:    &ptyRequest{Cols: 80, Rows: 24, Term: "xterm-256color"},
	}
}

// herdrRunContext fakes herdr's CLI for a session test: the attach probe
// answers yes, `pane list` names one pane per the given JSON, and every other
// herdr call is a no-op.
func herdrRunContext(t *testing.T, panes string) {
	t.Helper()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name != "herdr":
			return nil, errors.New("unexpected " + name)
		case len(args) >= 1 && args[0] == "terminal":
			return []byte("Usage: herdr terminal attach <TERMINAL_ID> [--takeover]\n"), nil
		case len(args) >= 2 && args[0] == "pane" && args[1] == "list":
			return []byte(panes), nil
		}
		return nil, nil
	})
}

// TestHerdrSessionRefusesWithoutTerminalAttach: a herdr too old to have
// `terminal attach` fails with a clear message to the client — it never falls
// back to the TUI.
func TestHerdrSessionRefusesWithoutTerminalAttach(t *testing.T) {
	withRun(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return nil, errors.New("error: unrecognized subcommand 'terminal'")
	})
	ch := newFakeChannel()
	herdrTestSession(ch).runHerdr()
	if msg := ch.stderr(); !strings.Contains(msg, "terminal attach") {
		t.Errorf("stderr = %q, want a clear terminal-attach message", msg)
	}
	if out := ch.output(); out != "" {
		t.Errorf("a fallback ran on the pty: %q", out)
	}
}

// TestHerdrAttachRetriesWithTakeover drives one attach cycle: the first child
// reports herdr's "already has an attached client" diagnostic, so the loop
// retries once with --takeover (the flag after the id) and exports
// HERDR_SOCKET_PATH into the child's environment.
func TestHerdrAttachRetriesWithTakeover(t *testing.T) {
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/herdr-test.sock")
	herdrRunContext(t, `{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true}]}}`)

	type spawned struct {
		unit     string
		takeover bool
		env      []string
	}
	var mu sync.Mutex
	var got []spawned
	restore := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restore })
	herdrAttachSpawn = func(unit string, takeover bool, tty *os.File, env []string, dir string) (*exec.Cmd, error) {
		mu.Lock()
		got = append(got, spawned{unit, takeover, env})
		n := len(got)
		mu.Unlock()
		script := "echo attached"
		if n == 1 {
			script = "echo 'server shut down: terminal attach failed: terminal term_1 already has an attached client; retry with --takeover'"
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		return cmd, nil
	}

	ch := newFakeChannel()
	herdrTestSession(ch).runHerdr()

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("spawns = %+v, want 2 (the takeover retry)", got)
	}
	if got[0].unit != "term_1" || got[0].takeover {
		t.Errorf("first spawn = %+v, want term_1 without --takeover", got[0])
	}
	if got[1].unit != "term_1" || !got[1].takeover {
		t.Errorf("retry spawn = %+v, want term_1 with --takeover", got[1])
	}
	if !envHas(got[0].env, "HERDR_SOCKET_PATH=/tmp/herdr-test.sock") {
		t.Errorf("HERDR_SOCKET_PATH missing from the child env: %v", got[0].env)
	}
	if !envHasPrefix(got[0].env, "SSH_TTY=") {
		t.Errorf("SSH_TTY missing from the child env: %v", got[0].env)
	}
}

// TestHerdrAttachRefusalWhileChildRunsRetriesWithTakeover pins the device bug:
// herdr's refused attach prints its diagnostic and then STAYS ALIVE, so the loop
// must notice the line while the child is still running and hang it up itself —
// otherwise Wait never returns and the --takeover retry (which hangs off Wait)
// is unreachable, and the session sits on the refusal forever. The fake child
// here sleeps after printing the line, unlike the child in
// TestHerdrAttachRetriesWithTakeover, whose own exit is what hid the bug.
func TestHerdrAttachRefusalWhileChildRunsRetriesWithTakeover(t *testing.T) {
	herdrRunContext(t, `{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true}]}}`)

	type spawn struct {
		takeover bool
		cmd      *exec.Cmd
	}
	spawns := make(chan spawn, 8)
	restore := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restore })
	herdrAttachSpawn = func(_ string, takeover bool, tty *os.File, _ []string, _ string) (*exec.Cmd, error) {
		// The refused attach prints herdr's line and then lingers: Wait never
		// returns on its own, so only the loop hanging it up moves things on.
		script := "sleep 30"
		if !takeover {
			script = "printf '%s\\n' 'server shut down: terminal attach failed: terminal term_1 already has an attached client; retry with --takeover'; sleep 30"
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		spawns <- spawn{takeover, cmd}
		return cmd, nil
	}

	ch := newFakeChannel()
	s := herdrTestSession(ch)
	go s.runHerdr()

	var first *exec.Cmd
	select {
	case sp := <-spawns:
		if sp.takeover {
			t.Fatalf("first spawn used --takeover: %+v", sp)
		}
		first = sp.cmd
	case <-time.After(5 * time.Second):
		t.Fatal("no attach child was spawned")
	}

	// The retry must fire while the refused child is still running — well
	// inside the child's own 30s sleep, not after it.
	select {
	case sp := <-spawns:
		if !sp.takeover {
			t.Fatalf("the second spawn did not use --takeover: %+v", sp)
		}
	case <-time.After(time.Second):
		t.Fatal("the refused attach child was not hung up, so the --takeover retry never fired")
	}

	// The refused child was hung up, not left sleeping and holding the pane.
	if err := syscall.Kill(first.Process.Pid, 0); err == nil {
		t.Errorf("the refused attach child %d survived (want it hung up)", first.Process.Pid)
	}

	// End the session by hanging up the current child, as the switch test does.
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case <-s.done:
			return
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the session did not end after its child was killed")
		}
		s.att.kill()
		time.Sleep(20 * time.Millisecond)
	}
}

// TestHerdrAttachChildReapedWhenCallerGoesAway: when the caller's channel ends
// while an attach child is running, the loop hangs the child up itself (not
// merely a SIGHUP it may ignore) and the session ends. An attach child that
// outlives its session keeps holding the terminal for every later client.
func TestHerdrAttachChildReapedWhenCallerGoesAway(t *testing.T) {
	herdrRunContext(t, `{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true}]}}`)

	spawned := make(chan *exec.Cmd, 4)
	restore := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restore })
	herdrAttachSpawn = func(_ string, _ bool, tty *os.File, _ []string, _ string) (*exec.Cmd, error) {
		cmd := exec.Command("sleep", "30")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		spawned <- cmd
		return cmd, nil
	}

	ch := newFakeChannel()
	s := herdrTestSession(ch)
	go s.runHerdr()

	var child *exec.Cmd
	select {
	case child = <-spawned:
	case <-time.After(5 * time.Second):
		t.Fatal("no attach child was spawned")
	}

	// The caller goes away while the child is still running.
	_ = ch.Close()

	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the session did not end after the caller went away")
	}
	if err := syscall.Kill(child.Process.Pid, 0); err == nil {
		t.Errorf("the attach child %d outlived its session", child.Process.Pid)
	}
}

// TestHerdrSwitchKillsChildAndReattaches: a unit select focuses the unit's tab
// and re-attaches the pty to the new unit, killing the previous child. The
// client's unit id is a pane id, resolved to the terminal id attach takes.
func TestHerdrSwitchKillsChildAndReattaches(t *testing.T) {
	herdrRunContext(t, `{"result":{"panes":[`+
		`{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true},`+
		`{"pane_id":"w1:p2","terminal_id":"term_2","tab_id":"w1:t2"}]}}`)

	var mu sync.Mutex
	var units []string
	var cmds []*exec.Cmd
	spawned := make(chan string, 8)
	restore := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restore })
	herdrAttachSpawn = func(unit string, _ bool, tty *os.File, _ []string, _ string) (*exec.Cmd, error) {
		cmd := exec.Command("sleep", "30")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		mu.Lock()
		units = append(units, unit)
		cmds = append(cmds, cmd)
		mu.Unlock()
		spawned <- unit
		return cmd, nil
	}

	ch := newFakeChannel()
	s := herdrTestSession(ch)
	go s.runHerdr()

	select {
	case u := <-spawned:
		if u != "term_1" {
			t.Fatalf("first spawn = %q, want the focused unit term_1", u)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no attach child was spawned")
	}

	if err := s.tabAction("select", "w1:p2", "", ""); err != nil {
		t.Fatalf("select w1:p2: %v", err)
	}
	select {
	case u := <-spawned:
		if u != "term_2" {
			t.Fatalf("re-attach spawned %q, want the terminal id term_2", u)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not re-attach after a unit switch")
	}

	// The previous child was killed, not left running.
	mu.Lock()
	first := cmds[0]
	mu.Unlock()
	if err := syscall.Kill(first.Process.Pid, 0); err == nil {
		t.Errorf("the previous attach child %d survived the switch", first.Process.Pid)
	}

	// End the session by hanging up the current child. Retry across the brief
	// window where the loop is between spawning a child and recording it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case <-s.done:
			return
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the session did not end after its child was killed")
		}
		s.att.kill()
		time.Sleep(20 * time.Millisecond)
	}
}

func envHas(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}

func envHasPrefix(env []string, prefix string) bool {
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

// TestHerdrAttachReleasedWhenTransportDetaches pins the device bug: while a
// resumed session's transport is detached (waiting out the reattach grace
// window) the session has no viewer, so its attach child must be hung up — a
// child left holding the pane's exclusive terminal refuses every later client
// for the whole window. The session itself must survive (park), and the child
// must come back when the transport does, so the pane paints again.
func TestHerdrAttachReleasedWhenTransportDetaches(t *testing.T) {
	herdrRunContext(t, `{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true}]}}`)

	// The fake child records its own pid (as its process-group leader) so the
	// test never races the loop's Start() by reading cmd.Process.
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	spawned := make(chan struct{}, 8)
	restore := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restore })
	herdrAttachSpawn = func(_ string, _ bool, tty *os.File, _ []string, _ string) (*exec.Cmd, error) {
		// Linger like a real attached client (the pty owner).
		cmd := exec.Command("sh", "-c", "echo $$ > "+pidFile+"; exec sleep 30")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		spawned <- struct{}{}
		return cmd, nil
	}

	ch := newFakeChannel()
	s := herdrTestSession(ch)
	ts := newTransportState()
	s.ts = ts
	go s.runHerdr()

	select {
	case <-spawned:
	case <-time.After(5 * time.Second):
		t.Fatal("no attach child was spawned")
	}
	pid := readChildPid(t, pidFile)

	// Detach: the child must be hung up, and the session must NOT end.
	ts.set(false)
	waitProcessGone(t, pid, 5*time.Second)
	select {
	case <-s.done:
		t.Fatal("the session ended on detach; it must park and keep the pty")
	default:
	}

	// No child is spawned while detached: nothing may claim the terminal.
	select {
	case <-spawned:
		t.Fatal("a child was spawned while the transport was detached")
	case <-time.After(300 * time.Millisecond):
	}

	// Reattach: the pane is attached again on the same pty.
	ts.set(true)
	select {
	case <-spawned:
	case <-time.After(5 * time.Second):
		t.Fatal("no re-attach after the transport returned; the pane stays dead")
	}

	// End the session by hanging up the caller, as the other tests do.
	_ = ch.Close()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the session did not end after the caller went away")
	}
}

// readChildPid waits for the fake attach child to write its pid file.
func readChildPid(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(path); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && p > 0 {
				return p
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the attach child never wrote its pid to %s", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitProcessGone fails unless pid has exited within d.
func waitProcessGone(t *testing.T, pid int, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process %d is still alive after %v", pid, d)
}

// waitUntil fails unless cond reports true within d.
func waitUntil(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v", d)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestHerdrAttachSpawnRejectsBadDir: a working directory that no longer exists
// is refused by name before anything runs — never as Go's `fork/exec <argv[0]>`
// string, which names the binary whatever the real cause.
func TestHerdrAttachSpawnRejectsBadDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	cmd, err := herdrAttachSpawn("term_1", false, nil, nil, missing)
	if err == nil {
		t.Fatalf("spawn with a missing dir = %v, want an error", cmd)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("error = %q, want it to name the missing directory %q", err, missing)
	}
	if strings.Contains(err.Error(), "fork/exec") {
		t.Errorf("error = %q, want no bare fork/exec string", err)
	}
}

// TestHerdrAttachSpawnErrorNamesComponent pins the diagnostic for a Start that
// failed with ENOENT: it names the path component that is actually absent, and
// never carries Go's `fork/exec <argv[0]>` framing (which blames the binary).
func TestHerdrAttachSpawnErrorNamesComponent(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "no-such-herdr")
	cmd := exec.Command(binary, "terminal", "attach", "term_1")
	startErr := cmd.Start()
	if startErr == nil {
		_ = cmd.Wait()
		t.Fatal("Start() with a missing binary = nil, want an error")
	}
	got := herdrAttachSpawnError(cmd, startErr)
	if !strings.Contains(got.Error(), binary) {
		t.Errorf("diagnostic = %q, want it to name the missing binary %q", got, binary)
	}
	if strings.Contains(got.Error(), "fork/exec") {
		t.Errorf("diagnostic = %q, want no bare fork/exec string", got)
	}

	// A missing working directory is named too, even though the binary exists.
	dir := filepath.Join(t.TempDir(), "gone")
	cmd = exec.Command("/bin/sh", "-c", "true")
	cmd.Dir = dir
	startErr = cmd.Start()
	if startErr == nil {
		_ = cmd.Wait()
		t.Fatal("Start() with a missing dir = nil, want an error")
	}
	got = herdrAttachSpawnError(cmd, startErr)
	if !strings.Contains(got.Error(), dir) {
		t.Errorf("diagnostic = %q, want it to name the missing directory %q", got, dir)
	}
	if strings.Contains(got.Error(), "fork/exec") {
		t.Errorf("diagnostic = %q, want no bare fork/exec string", got)
	}
}

// TestHerdrWorkDirFallsBack: the home directory is only a starting cwd, so a
// home that does not exist (or is not a directory) falls back to "/" rather
// than being handed to a child that then cannot start.
func TestHerdrWorkDirFallsBack(t *testing.T) {
	t.Setenv("HOME", filepath.Join(t.TempDir(), "gone"))
	if got := herdrWorkDir(); got != "/" {
		t.Errorf("herdrWorkDir() = %q with a missing HOME, want %q", got, "/")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := herdrWorkDir(); got != home {
		t.Errorf("herdrWorkDir() = %q with an existing HOME, want %q", got, home)
	}
}

// TestHerdrAttachBadHomeFallsBack: with HOME naming a path that does not exist,
// a herdr session still starts its attach child (against "/") rather than
// failing the spawn on a dead working directory. It drives the production spawn
// against a stand-in `herdr` on PATH, so it is the real resolution path.
func TestHerdrAttachBadHomeFallsBack(t *testing.T) {
	herdrRunContext(t, `{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true}]}}`)

	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "herdr"), []byte("#!/bin/sh\necho attached\n"), 0o755); err != nil {
		t.Fatalf("write stand-in herdr: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", filepath.Join(t.TempDir(), "gone"))

	ch := newFakeChannel()
	s := herdrTestSession(ch)
	go s.runHerdr()

	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.output(), "attached")
	})
	_ = ch.Close()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the session did not end after the caller went away")
	}
}

// TestHerdrAttachSpawnFailureParksAndReattaches: an attach child whose Start()
// fails is reported as a pane-level diagnostic naming the path component that
// failed (never Go's bare `fork/exec <argv[0]>`), and the session parks — its
// channel stays open — so a later switch still attaches. Ending the session
// here is what the client renders as "Reconnecting…" on a pane switch.
func TestHerdrAttachSpawnFailureParksAndReattaches(t *testing.T) {
	herdrRunContext(t, `{"result":{"panes":[`+
		`{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true},`+
		`{"pane_id":"w1:p2","terminal_id":"term_2","tab_id":"w1:t2"}]}}`)

	missing := filepath.Join(t.TempDir(), "no-such-herdr")
	var mu sync.Mutex
	calls := 0
	restore := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restore })
	herdrAttachSpawn = func(_ string, _ bool, tty *os.File, _ []string, _ string) (*exec.Cmd, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		var cmd *exec.Cmd
		if n == 1 {
			cmd = exec.Command(missing, "terminal", "attach", "term_1")
		} else {
			cmd = exec.Command("sh", "-c", "echo attached")
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		return cmd, nil
	}

	ch := newFakeChannel()
	s := herdrTestSession(ch)
	go s.runHerdr()

	// The failed spawn is reported by name and does not end the session.
	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.stderr(), missing)
	})
	if msg := ch.stderr(); strings.Contains(msg, "fork/exec") {
		t.Errorf("stderr = %q, want no bare fork/exec string", msg)
	}
	select {
	case <-s.done:
		t.Fatal("the session ended on a failed attach spawn; it must park and keep the pty")
	default:
	}

	// A later switch wakes the loop and it attaches again.
	s.switchUnit("w1:p2")
	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.output(), "attached")
	})

	_ = ch.Close()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the session did not end after the caller went away")
	}
}

// TestHerdrSwitchUsesFreshPtyAndKeepsSize pins per-child pty allocation across
// unit switches: each attach child gets a fresh slave tty (on macOS, XNU
// revokes a controlling tty when its Setsid+Setctty session leader exits, so
// reusing one slave tty across children makes the next child's TIOCSCTTY fail
// with ENOENT and EOFs the master), carries matching SSH_TTY, and inherits the
// latest resized window dimensions.
func TestHerdrSwitchUsesFreshPtyAndKeepsSize(t *testing.T) {
	herdrRunContext(t, `{"result":{"panes":[`+
		`{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true},`+
		`{"pane_id":"w1:p2","terminal_id":"term_2","tab_id":"w1:t2"}]}}`)

	type spawnRec struct {
		unit   string
		tty    *os.File
		sshTty string
		rows   int
		cols   int
	}
	var mu sync.Mutex
	var spawns []spawnRec
	restore := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restore })
	herdrAttachSpawn = func(unit string, _ bool, tty *os.File, env []string, _ string) (*exec.Cmd, error) {
		rows, cols, err := pty.Getsize(tty)
		if err != nil {
			return nil, err
		}
		var sshTty string
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "SSH_TTY="); ok {
				sshTty = v
			}
		}
		mu.Lock()
		spawns = append(spawns, spawnRec{
			unit:   unit,
			tty:    tty,
			sshTty: sshTty,
			rows:   rows,
			cols:   cols,
		})
		mu.Unlock()
		cmd := exec.Command("sh", "-c", "printf 'attached:%s\\n' \"$1\"; sleep 30", "_", unit)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		return cmd, nil
	}

	ch := newFakeChannel()
	s := herdrTestSession(ch)
	go s.runHerdr()

	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.output(), "attached:term_1")
	})

	// Resize while pane 1 is attached; the next pane's fresh pty must inherit it.
	s.resize(132, 43)
	s.switchUnit("w1:p2")
	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.output(), "attached:term_2")
	})

	// Switch back to pane 1 to verify repeated switches stay on the same session.
	s.switchUnit("w1:p1")
	waitUntil(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(spawns) >= 3
	})

	select {
	case <-s.done:
		t.Fatal("session ended across unit switches; channel must stay open")
	default:
	}

	mu.Lock()
	got := append([]spawnRec(nil), spawns...)
	mu.Unlock()
	if len(got) < 3 {
		t.Fatalf("got %d spawns, want >= 3", len(got))
	}
	if got[0].tty == got[1].tty || got[1].tty == got[2].tty {
		t.Errorf("consecutive attach children reused the same *os.File tty: %p, %p, %p", got[0].tty, got[1].tty, got[2].tty)
	}
	for i, r := range got[:3] {
		if r.sshTty == "" {
			t.Errorf("spawn[%d] missing SSH_TTY env", i)
		}
	}
	if got[1].cols != 132 || got[1].rows != 43 {
		t.Errorf("spawn[1] pty size = %dx%d, want 132x43 (resized during spawn[0])", got[1].cols, got[1].rows)
	}

	_ = ch.Close()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the session did not end after the caller went away")
	}
}
