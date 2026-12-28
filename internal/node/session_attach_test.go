//go:build unix

package node

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/muxer"
)

// TestHelperAttachChild is not a standalone test; it is re-exec'd as a child
// process by TestSessionTabActionAttachRetarget and
// TestSessionRunAttachRestartsOnSelect. It ignores SIGHUP (matching tuios
// attach, which survives terminal hangup and must be ended with SIGTERM) and
// logs its argv and any stdin lines to GO_ATTACH_HELPER_LOG when set.
func TestHelperAttachChild(t *testing.T) {
	if os.Getenv("GO_WANT_ATTACH_HELPER") != "1" {
		return
	}
	signal.Ignore(syscall.SIGHUP)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	logPath := os.Getenv("GO_ATTACH_HELPER_LOG")
	args := os.Getenv("GO_ATTACH_HELPER_ARGS")
	appendLog := func(line string) {
		if logPath == "" {
			return
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			_, _ = f.WriteString(line + "\n")
			_ = f.Close()
		}
	}
	if args != "" {
		appendLog("start " + args)
	} else {
		appendLog("start")
	}
	_, _ = fmt.Fprintln(os.Stdout, "READY")

	if logPath != "" {
		go func() {
			sc := bufio.NewScanner(os.Stdin)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				appendLog("in " + args + ":" + line)
			}
		}()
	}

	select {
	case <-sigCh:
	case <-time.After(30 * time.Second):
	}
	os.Exit(0)
}

func tuiosRetargeter(t *testing.T) muxer.AttachRetargeter {
	t.Helper()
	r, ok := muxer.Active(context.Background(), muxer.Query{Shell: "tuios attach"}).(muxer.AttachRetargeter)
	if !ok || r == nil {
		t.Fatal("tuios does not implement muxer.AttachRetargeter")
	}
	return r
}

// stubAttachRetargeter lets tests observe locking and control RetargetCmd.
type stubAttachRetargeter struct {
	fn func(ctx context.Context, q muxer.Query) string
}

func (r stubAttachRetargeter) RetargetCmd(ctx context.Context, q muxer.Query) string {
	return r.fn(ctx, q)
}

// startAttachHelperChild spawns TestHelperAttachChild in its own process group,
// waits for its READY line, and registers a SIGKILL cleanup.
func startAttachHelperChild(t *testing.T) (*exec.Cmd, <-chan error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperAttachChild$")
	cmd.Env = append(os.Environ(), "GO_WANT_ATTACH_HELPER=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper child: %v", err)
	}
	ready := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if strings.TrimSpace(sc.Text()) == "READY" {
				close(ready)
				return
			}
		}
	}()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	})
	select {
	case <-ready:
	case err := <-exited:
		t.Fatalf("helper child exited before READY: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for helper child READY")
	}
	return cmd, exited
}

// TestSessionTabActionAttachRetarget verifies that tabAction ("select", "new",
// and "close") on a session with attachSwitch + attachRetarget queues the
// attach command without holding s.mu during retargetCmd and SIGTERMs the
// running child (which ignores SIGHUP), while a session without attachSwitch
// or a close with no surviving window leaves the child untouched. It also
// verifies that recordCmd signals a child launched while a retarget is already
// queued.
// Not parallel: mutates package-global muxer runContext via withRun.
func TestSessionTabActionAttachRetarget(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  tabRequest
		win  string
	}{
		{"opted-in select queues command and SIGTERMs child", tabRequest{Action: "select", ID: "win-2"}, "win-2"},
		{"opted-in new queues command and SIGTERMs child", tabRequest{Action: "new"}, "win-3"},
		{"opted-in close queues surviving window and SIGTERMs child", tabRequest{Action: "close", ID: "win-2"}, "win-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
				return nil, nil
			})
			withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
					return []byte(fmt.Sprintf(`{"windows":[{"window_id":%q,"focused":true}]}`, tc.win)), nil
				}
				return nil, nil
			})
			cmd, exited := startAttachHelperChild(t)
			switchCh := make(chan string, 1)
			s := &session{
				srv:            &innerServer{shell: "tuios attach work"},
				ch:             &fakeSSHChannel{},
				cmd:            cmd,
				done:           make(chan struct{}),
				attachSwitch:   switchCh,
				attachRetarget: tuiosRetargeter(t),
			}

			if err := s.tabAction(tc.req); err != nil {
				t.Fatalf("tabAction(%s) err = %v", tc.req.Action, err)
			}

			select {
			case got := <-switchCh:
				want := "tuios -s work pane-view -w " + tc.win
				if got != want {
					t.Errorf("queued attachSwitch = %q, want %q", got, want)
				}
			default:
				t.Fatalf("expected attach command queued on attachSwitch for %s, got none", tc.req.Action)
			}

			select {
			case <-exited:
			case <-time.After(3 * time.Second):
				t.Fatalf("child process did not exit after SIGTERM from tabAction(%s)", tc.req.Action)
			}
		})
	}

	t.Run("close with no surviving window leaves queue empty", func(t *testing.T) {
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[]}`), nil
			}
			return nil, nil
		})
		cmd, exited := startAttachHelperChild(t)
		switchCh := make(chan string, 1)
		s := &session{
			srv:            &innerServer{shell: "tuios attach work"},
			ch:             &fakeSSHChannel{},
			cmd:            cmd,
			done:           make(chan struct{}),
			attachSwitch:   switchCh,
			attachRetarget: tuiosRetargeter(t),
		}

		if err := s.tabAction(tabRequest{Action: "close", ID: "win-1"}); err != nil {
			t.Fatalf("tabAction(close) err = %v", err)
		}

		select {
		case got := <-switchCh:
			t.Fatalf("unexpected attachSwitch value when no windows remain: %q", got)
		default:
		}
		select {
		case err := <-exited:
			t.Fatalf("child exited unexpectedly when retargetCmd returned empty: %v", err)
		case <-time.After(150 * time.Millisecond):
		}
	})

	t.Run("non-opted-in select leaves child untouched", func(t *testing.T) {
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		cmd, exited := startAttachHelperChild(t)
		s := &session{
			srv:  &innerServer{shell: "tuios attach work"},
			ch:   &fakeSSHChannel{},
			cmd:  cmd,
			done: make(chan struct{}),
		}

		if err := s.tabAction(tabRequest{Action: "select", ID: "win-2"}); err != nil {
			t.Fatalf("tabAction(select) err = %v", err)
		}

		select {
		case err := <-exited:
			t.Fatalf("child exited unexpectedly when attachSwitch is nil: %v", err)
		case <-time.After(150 * time.Millisecond):
		}
	})

	t.Run("retargetCmd runs without holding s.mu", func(t *testing.T) {
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		switchCh := make(chan string, 1)
		var s *session
		s = &session{
			srv:          &innerServer{shell: "tuios attach work"},
			ch:           &fakeSSHChannel{},
			done:         make(chan struct{}),
			attachSwitch: switchCh,
			attachRetarget: stubAttachRetargeter{fn: func(context.Context, muxer.Query) string {
				// Would deadlock immediately if tabAction held s.mu across retargetCmd.
				s.mu.Lock()
				s.mu.Unlock()
				return "tuios -s work pane-view -w win-9"
			}},
		}
		if err := s.tabAction(tabRequest{Action: "select", ID: "win-9"}); err != nil {
			t.Fatalf("tabAction(select) err = %v", err)
		}
		select {
		case got := <-switchCh:
			if want := "tuios -s work pane-view -w win-9"; got != want {
				t.Errorf("queued attachSwitch = %q, want %q", got, want)
			}
		default:
			t.Fatal("expected attach command queued on attachSwitch")
		}
	})

	t.Run("recordCmd SIGTERMs child when retarget is already queued", func(t *testing.T) {
		cmd, exited := startAttachHelperChild(t)
		switchCh := make(chan string, 1)
		switchCh <- "tuios -s work pane-view -w win-next"
		s := &session{
			srv:            &innerServer{shell: "tuios attach work"},
			ch:             &fakeSSHChannel{},
			done:           make(chan struct{}),
			attachSwitch:   switchCh,
			attachRetarget: tuiosRetargeter(t),
		}
		s.recordCmd(cmd, nil, nil)
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			t.Fatal("child process did not exit after recordCmd observed queued attachSwitch")
		}
	})
}

// TestSessionRunAttachRestartsOnSelect exercises the full runShellAttach ->
// runAttach loop with a fake tuios binary: selecting a tab restarts the attach
// child on the same SSH channel with the pane-view argv, forwards client input
// to the restarted child via the single session-lifetime pump, writes
// protoSwitchReset between starts, keeps the session alive, and shuts down
// cleanly on hangup.
// Not parallel: mutates package-global muxer runContext via withRun.
func TestSessionRunAttachRestartsOnSelect(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "starts.log")
	fakeTuios := filepath.Join(dir, "tuios")
	script := fmt.Sprintf("#!/bin/sh\nexport GO_WANT_ATTACH_HELPER=1\nexport GO_ATTACH_HELPER_LOG=%q\nexport GO_ATTACH_HELPER_ARGS=\"$*\"\nexec %q -test.run=^TestHelperAttachChild$\n", logFile, os.Args[0])
	if err := os.WriteFile(fakeTuios, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake tuios: %v", err)
	}

	var focusedMu sync.Mutex
	focusedWin := "w1"
	// Stub out CLI queries (ensureAttachUnit's list-windows and SelectTab's
	// focus-window) so only runAttach execs the fake tuios binary.
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
			focusedMu.Lock()
			w := focusedWin
			focusedMu.Unlock()
			return []byte(fmt.Sprintf(`{"windows":[{"window_id":%q,"display_name":"sh","workspace":1,"focused":true}]}`, w)), nil
		}
		return nil, nil
	})
	withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
		return nil, nil
	})

	ch := newFakeSSHChannel()
	shellCmd := fakeTuios + " attach"
	s := &session{
		srv:  &innerServer{shell: shellCmd},
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
		done: make(chan struct{}),
	}
	t.Cleanup(func() {
		s.hangup()
		_ = ch.Close()
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
		}
	})

	go s.runShellAttach()

	waitForLog := func(substr string) {
		t.Helper()
		eventually(t, 5*time.Second, "log containing "+substr, func() bool {
			data, err := os.ReadFile(logFile)
			return err == nil && strings.Contains(string(data), substr)
		})
	}

	// Wait for the initial attach child to start and register its input sink.
	waitForLog("start attach\n")
	var firstIn io.WriteCloser
	eventually(t, 2*time.Second, "initial attach child to register attachIn", func() bool {
		s.mu.Lock()
		if s.cmd != nil && s.attachSwitch != nil && s.attachIn != nil {
			firstIn = s.attachIn
		}
		s.mu.Unlock()
		return firstIn != nil
	})

	// Send input to the initial child so the single reader is active before switching.
	ch.feedInput("before-switch\n")
	waitForLog("in attach:before-switch\n")

	// Move focus to w2 and trigger tabAction("select"): should restart the
	// attach child as `pane-view -w w2` on the same session.
	focusedMu.Lock()
	focusedWin = "w2"
	focusedMu.Unlock()
	if err := s.tabAction(tabRequest{Action: "select", ID: "w2"}); err != nil {
		t.Fatalf("tabAction(select) err = %v", err)
	}

	waitForLog("start pane-view -w w2\n")
	var secondIn io.WriteCloser
	eventually(t, 2*time.Second, "restarted attach child to register new attachIn", func() bool {
		s.mu.Lock()
		if s.attachIn != nil && s.attachIn != firstIn && s.attachCmd == fakeTuios+" pane-view -w w2" {
			secondIn = s.attachIn
		}
		s.mu.Unlock()
		return secondIn != nil
	})

	// Deliver scripted input after the restart and verify the restarted child
	// receives it (a leaked per-restart reader on s.ch could swallow it).
	ch.feedInput("after-switch\n")
	waitForLog("in pane-view -w w2:after-switch\n")

	// The session must still be alive (no disconnect).
	select {
	case <-s.done:
		t.Fatal("session exited after tabAction(select); want same SSH session to stay open")
	default:
	}

	// protoSwitchReset must have been written to the channel before the restart.
	if out := ch.output(); !strings.Contains(out, protoSwitchReset) {
		t.Errorf("channel output missing protoSwitchReset; got %q", out)
	}

	// Close non-active w1 and re-select w2 while focus stays on w2: must leave
	// the running pane-view child untouched (no restart, no extra protoSwitchReset).
	if err := s.tabAction(tabRequest{Action: "close", ID: "w1"}); err != nil {
		t.Fatalf("tabAction(close w1) err = %v", err)
	}
	if err := s.tabAction(tabRequest{Action: "select", ID: "w2"}); err != nil {
		t.Fatalf("tabAction(select w2 again) err = %v", err)
	}

	// Input must still reach the exact same w2 child without any restart.
	ch.feedInput("still-alive\n")
	waitForLog("in pane-view -w w2:still-alive\n")

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if got := strings.Count(string(data), "start pane-view -w w2\n"); got != 1 {
		t.Fatalf("pane-view -w w2 started %d times, want 1; log:\n%s", got, string(data))
	}
	s.mu.Lock()
	sameIn := s.attachIn == secondIn
	s.mu.Unlock()
	if !sameIn {
		t.Fatal("attachIn changed across no-op close/select; expected same child to stay running")
	}
	if got := strings.Count(ch.output(), protoSwitchReset); got != 1 {
		t.Fatalf("protoSwitchReset count = %d, want 1", got)
	}

	// Moving focus to w3 must still restart into pane-view -w w3.
	focusedMu.Lock()
	focusedWin = "w3"
	focusedMu.Unlock()
	if err := s.tabAction(tabRequest{Action: "select", ID: "w3"}); err != nil {
		t.Fatalf("tabAction(select w3) err = %v", err)
	}
	waitForLog("start pane-view -w w3\n")

	// Hangup ends the session cleanly.
	s.hangup()
	_ = ch.Close()
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		t.Fatal("session did not finish after hangup")
	}
}

// TestSessionTabActionSkipsNoOpAttachRestart verifies that tabAction does not
// queue a restart or SIGTERM the running attach child when the resolved
// attach command matches the currently running s.attachCmd (e.g. closing a
// non-active tab or selecting the already-focused tab), while still replacing
// an already-queued restart in attachSwitch so a rapid switch back never lands
// on a stale target.
// Not parallel: mutates package-global muxer runContext via withRun.
func TestSessionTabActionSkipsNoOpAttachRestart(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  tabRequest
	}{
		{"close non-active tab keeps child running", tabRequest{Action: "close", ID: "win-2"}},
		{"select already-focused tab keeps child running", tabRequest{Action: "select", ID: "win-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
				return nil, nil
			})
			withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
					return []byte(`{"windows":[{"window_id":"win-1","focused":true}]}`), nil
				}
				return nil, nil
			})
			cmd, exited := startAttachHelperChild(t)
			switchCh := make(chan string, 1)
			s := &session{
				srv:            &innerServer{shell: "tuios attach work"},
				ch:             &fakeSSHChannel{},
				cmd:            cmd,
				done:           make(chan struct{}),
				attachSwitch:   switchCh,
				attachRetarget: tuiosRetargeter(t),
				attachCmd:      "tuios -s work pane-view -w win-1",
			}

			if err := s.tabAction(tc.req); err != nil {
				t.Fatalf("tabAction(%s) err = %v", tc.req.Action, err)
			}

			select {
			case got := <-switchCh:
				t.Fatalf("unexpected attachSwitch restart queued for no-op %s: %q", tc.req.Action, got)
			default:
			}
			select {
			case err := <-exited:
				t.Fatalf("child exited unexpectedly on no-op %s: %v", tc.req.Action, err)
			case <-time.After(150 * time.Millisecond):
			}
		})
	}

	t.Run("pending switch back to current attachCmd replaces stale queued target", func(t *testing.T) {
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"win-1","focused":true}]}`), nil
			}
			return nil, nil
		})
		switchCh := make(chan string, 1)
		switchCh <- "tuios -s work pane-view -w win-2"
		s := &session{
			srv:            &innerServer{shell: "tuios attach work"},
			ch:             &fakeSSHChannel{},
			done:           make(chan struct{}),
			attachSwitch:   switchCh,
			attachRetarget: tuiosRetargeter(t),
			attachCmd:      "tuios -s work pane-view -w win-1",
		}

		if err := s.tabAction(tabRequest{Action: "select", ID: "win-1"}); err != nil {
			t.Fatalf("tabAction(select) err = %v", err)
		}

		select {
		case got := <-switchCh:
			want := "tuios -s work pane-view -w win-1"
			if got != want {
				t.Fatalf("queued attachSwitch = %q, want %q", got, want)
			}
		default:
			t.Fatal("expected attachSwitch to contain replacement target")
		}
	})
}

// TestHangupDuringLaunchKillsCommand pins the one window hangup could miss: a
// client that closes its session channel while the command is still being
// launched. hangup runs on the request loop — the same goroutine that spawned
// the command — so a close delivered right after Start can reach it before
// runPipes has recorded the command (s.cmd still nil), and the signal is then
// never sent: the command runs on with nobody attached, and stays in the
// process-global child table for a later reap. Without the recordCmd handshake
// the early close leaks the process; with it, the group is signalled the
// moment the command is recorded.
func TestHangupDuringLaunchKillsCommand(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	// pidOf polls path for the pid the command wrote, giving it up to d to
	// appear; 0 means the command never got as far as writing it.
	pidOf := func(path string, d time.Duration) int {
		readPID := func() int {
			if b, err := os.ReadFile(path); err == nil {
				if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
					return p
				}
			}
			return 0
		}
		if p := readPID(); p != 0 {
			return p
		}
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		timer := time.NewTimer(d)
		defer timer.Stop()
		for {
			select {
			case <-ticker.C:
				if p := readPID(); p != 0 {
					return p
				}
			case <-timer.C:
				return readPID()
			}
		}
	}

	// The window is a race, so try more than once: each attempt closes during
	// launch, and a single surviving process is the bug.
	const attempts = 10
	for i := 0; i < attempts; i++ {
		cl, err := dial(t, srv, k)
		if err != nil {
			t.Fatal(err)
		}
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		pf := filepath.Join(t.TempDir(), "pid")
		// Write the group leader's pid, then stay alive: SIGHUP ends it, but a
		// missed hangup leaves it sleeping for the full 30s.
		if err := sess.Start("echo $$ > " + pf + "; exec sleep 30"); err != nil {
			t.Fatal(err)
		}
		// The caller goes away while the command is still being launched.
		_ = sess.Close()
		_ = cl.Close()

		pid := pidOf(pf, 500*time.Millisecond)
		if pid == 0 {
			continue // killed before it could start, or never launched: no leak
		}
		// A hung-up command dies at once; give the signal a moment to land.
		exited := false
		t.Cleanup(func() {
			if !exited {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		})
		eventually(t, 2*time.Second, "command to exit after hangup", func() bool {
			return syscall.Kill(pid, 0) != nil
		})
		exited = true
	}
}

// gateConn holds every write the node makes toward the caller until the test
// releases it. It stands in for a loaded host, where the serving goroutine is
// descheduled between launching a command and acknowledging its start request:
// the acknowledgement then arrives after the command has already exited and
// closed the session channel.
type gateConn struct {
	net.Conn
	mu     sync.Mutex
	opened chan struct{}
}

func newGateConn(c net.Conn) *gateConn {
	g := &gateConn{Conn: c, opened: make(chan struct{})}
	close(g.opened) // starts open: the handshake has to get through
	return g
}

func (g *gateConn) Write(p []byte) (int, error) {
	g.mu.Lock()
	gate := g.opened
	g.mu.Unlock()
	<-gate
	return g.Conn.Write(p)
}

// hold delays every later write; release lets them through again.
func (g *gateConn) hold() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.opened: // open: swap in a closed gate
		g.opened = make(chan struct{})
	default:
	}
}

func (g *gateConn) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.opened:
	default:
		close(g.opened)
	}
}

// TestSessionAcksStartBeforeLaunch pins the order session.serve must keep: a
// start request is acknowledged before the command it starts is launched.
//
// The command runs in its own process, so a command launched first and exiting
// at once can send its exit status and close the session channel ahead of the
// acknowledgement. The caller is still inside ssh.Session.Start waiting for
// that acknowledgement, and x/crypto/ssh then hands it the channel close as a
// bare io.EOF — no output, no exit status (see the comment on session.serve).
// Under load the descheduled serving goroutine loses that race every so often;
// here it loses it every time instead of sometimes.
//
// The caller reads nothing while the gate is held, so the node cannot deliver
// the acknowledgement in that window: a launch there is a hard failure rather
// than a matter of scheduling luck.
func TestSessionAcksStartBeforeLaunch(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "launched")
	shell := filepath.Join(dir, "stub-shell")
	// A stand-in shell that records its own start before answering `echo hi`
	// the way /bin/sh would.
	script := "#!/bin/sh\necho launched >'" + marker + "'\necho hi\nexit 0\n"
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)

	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	// A listener rather than net.Pipe: both ends of an SSH connection write
	// their version banner before reading, which deadlocks an unbuffered pipe.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	nodeSide := make(chan *gateConn, 1)
	go func() {
		a, err := l.Accept()
		if err != nil {
			return
		}
		g := newGateConn(a)
		nodeSide <- g
		srv.serveConn(g)
	}()

	caller, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { caller.Close() })

	sc, chans, reqs, err := ssh.NewClientConn(caller, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	t.Cleanup(func() { cl.Close() })

	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	gated := <-nodeSide

	gated.hold()
	done := make(chan error, 1)
	go func() {
		out, err := sess.Output("echo hi")
		if err == nil && string(out) != "hi\n" {
			err = fmt.Errorf("output %q, want %q", out, "hi\n")
		}
		done <- err
	}()

	// Hold the acknowledgement for long enough that a launch would have shown
	// up: forking and exec'ing the stub shell takes single-digit milliseconds.
	// A command started in this window is one that could have closed the
	// channel before its acknowledgement, which is the bare EOF this guards.
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	for doneWait := false; !doneWait; {
		if _, err := os.Stat(marker); err == nil {
			gated.release()
			t.Fatal("the command was launched before its start request was acknowledged: " +
				"a command that exits at once can then close the session channel ahead of the " +
				"acknowledgement, and the caller reads a bare EOF instead of its output")
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			doneWait = true
		}
	}

	gated.release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exec after the acknowledgement was released: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("exec never returned after the acknowledgement was released")
	}
}

func TestValidInitialTab(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{"normal", "tab-7", "tab-7", true},
		{"trimmed", "  block:42 \t ", "block:42", true},
		{"max_len", strings.Repeat("a", 256), strings.Repeat("a", 256), true},
		{"empty", "", "", false},
		{"spaces_only", "   ", "", false},
		{"too_long", strings.Repeat("a", 257), "", false},
		{"nul_char", "tab\x001", "", false},
		{"newline", "tab\n1", "", false},
		{"escape", "tab\x1b[31m", "", false},
		{"del_char", "tab\x7f1", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := validInitialTab(tc.in)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("validInitialTab(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestSessionInitialTabEnvHandling(t *testing.T) {
	t.Parallel()
	_, dialClient := startMultiAcceptSSHServer(t, "")

	t.Run("accepted_before_start_and_not_leaked_to_child_env", func(t *testing.T) {
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if err := sess.Setenv(initialTabEnvName, "  tab-42  "); err != nil {
			t.Fatalf("Setenv(%s) failed: %v", initialTabEnvName, err)
		}
		// Run a command that prints TUNN_INITIAL_TAB if present in child env.
		out, err := sess.Output("printf '%s' \"${TUNN_INITIAL_TAB:-unset}\"")
		if err != nil {
			t.Fatalf("Output: %v", err)
		}
		if string(out) != "unset" {
			t.Fatalf("TUNN_INITIAL_TAB leaked to child env: got %q, want %q", string(out), "unset")
		}
	})

	t.Run("empty_value_clears_earlier_initial_tab_and_rejects_after_start", func(t *testing.T) {
		// Verify empty TUNN_INITIAL_TAB directly clears an earlier selectedUnit
		// before start, and is rejected once started.
		s := &session{
			srv:  newInnerServer(hostKey(t), ""),
			ch:   &fakeSSHChannel{},
			done: make(chan struct{}),
		}
		reqs := make(chan *ssh.Request, 4)
		doneServe := make(chan struct{})
		go func() {
			defer close(doneServe)
			s.serve(reqs)
		}()

		envPayload := func(name, val string) []byte {
			return ssh.Marshal(struct{ Name, Value string }{name, val})
		}

		// Set initial tab -> accepted and stored.
		r1 := &ssh.Request{Type: "env", WantReply: false, Payload: envPayload(initialTabEnvName, "tab-1")}
		reqs <- r1
		// Empty value -> clears selectedUnit.
		r2 := &ssh.Request{Type: "env", WantReply: false, Payload: envPayload(initialTabEnvName, "   ")}
		reqs <- r2
		close(reqs)
		<-doneServe

		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "" {
			t.Fatalf("selectedUnit after empty TUNN_INITIAL_TAB = %q, want empty", selected)
		}

		// Over SSH client: empty value accepted before start and rejected after start.
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if err := sess.Setenv(initialTabEnvName, "tab-first"); err != nil {
			t.Fatalf("Setenv tab-first failed: %v", err)
		}
		if err := sess.Setenv(initialTabEnvName, "   "); err != nil {
			t.Fatalf("Setenv empty %s failed: %v", initialTabEnvName, err)
		}
		if err := sess.Start("sleep 5"); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := sess.Setenv(initialTabEnvName, "   "); err == nil {
			t.Fatal("expected empty TUNN_INITIAL_TAB after start to be rejected")
		}
	})

	t.Run("invalid_values_rejected", func(t *testing.T) {
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if err := sess.Setenv(initialTabEnvName, "bad\x1btab"); err == nil {
			t.Fatal("expected control-char TUNN_INITIAL_TAB to be rejected")
		}
		if err := sess.Setenv(initialTabEnvName, strings.Repeat("x", 257)); err == nil {
			t.Fatal("expected oversized TUNN_INITIAL_TAB to be rejected")
		}
	})

	t.Run("rejected_after_start", func(t *testing.T) {
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if err := sess.Start("sleep 5"); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := sess.Setenv(initialTabEnvName, "tab-late"); err == nil {
			t.Fatal("expected TUNN_INITIAL_TAB after start to be rejected")
		}
	})
}

func replayLabel(_ context.Context, st *fakeProtoStream) ([]byte, error) {
	return []byte("REPLAY[" + st.id + "]"), nil
}

func TestRunProtoInitialTabDirectAttachAndFallback(t *testing.T) {
	t.Parallel()
	t.Run("attaches_directly_to_selectedUnit", func(t *testing.T) {
		t.Parallel()
		src := &fakeProtoSource{defaultID: "block:default", onReplay: replayLabel}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:          srv,
			ch:           ch,
			pty:          &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			selectedUnit: "block:7",
			done:         make(chan struct{}),
		}

		go sess.runProto(src)
		waitOutput(t, ch, protoAttachReset+"REPLAY[block:7]")

		order := src.openedOrder()
		if len(order) != 1 || order[0] != "block:7" {
			t.Fatalf("openedOrder = %v, want [block:7]", order)
		}

		hangupAndWait(t, sess)
	})

	t.Run("stale_initial_tab_falls_back_to_default_unit", func(t *testing.T) {
		t.Parallel()
		src := &fakeProtoSource{
			defaultID: "block:default",
			onSource: func(_ context.Context, _ muxer.Query, id string) error {
				if id == "block:stale" {
					return errors.New("unit not found: " + id)
				}
				return nil
			},
			onReplay: replayLabel,
		}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:          srv,
			ch:           ch,
			pty:          &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			selectedUnit: "block:stale",
			done:         make(chan struct{}),
		}

		go sess.runProto(src)
		waitOutput(t, ch, protoAttachReset+"REPLAY[block:default]")

		order := src.openedOrder()
		if len(order) != 2 || order[0] != "block:stale" || order[1] != "" {
			t.Fatalf("openedOrder = %v, want [block:stale \"\"]", order)
		}

		if selected := sessionSelectedUnit(sess); selected != "block:default" {
			t.Fatalf("selectedUnit after fallback = %q, want %q", selected, "block:default")
		}

		// Session remains alive and interactive on the fallback unit.
		ch.feedInput("ok")
		waitOutput(t, ch, "[block:default]ok")

		hangupAndWait(t, sess)
	})

	t.Run("does_not_fallback_after_explicit_switchCh_retarget_fails", func(t *testing.T) {
		t.Parallel()
		enteredInitial := make(chan struct{})
		releaseInitial := make(chan struct{})
		src := &fakeProtoSource{
			onSource: func(_ context.Context, _ muxer.Query, id string) error {
				if id == "block:init" {
					close(enteredInitial)
					<-releaseInitial
					return errors.New("stale initial")
				}
				if id == "block:bad-retarget" {
					return errors.New("retarget failed: " + id)
				}
				return nil
			},
			onReplay: replayLabel,
		}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:          srv,
			ch:           ch,
			pty:          &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			selectedUnit: "block:init",
			done:         make(chan struct{}),
		}

		go sess.runProto(src)

		select {
		case <-enteredInitial:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial src.Source")
		}

		// Queue an explicit retarget while initial Source is in flight, then let
		// initial Source fail. runProto must switch to block:bad-retarget and
		// MUST NOT fall back to "" when block:bad-retarget fails!
		if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:bad-retarget"}); err != nil {
			t.Fatalf("tabAction select: %v", err)
		}
		close(releaseInitial)

		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after explicit retarget failed")
		}

		order := src.openedOrder()
		if len(order) != 2 || order[0] != "block:init" || order[1] != "block:bad-retarget" {
			t.Fatalf("openedOrder = %v, want [block:init block:bad-retarget] (no default fallback)", order)
		}
	})

	t.Run("early_switchCh_before_first_stream_uses_protoAttachReset", func(t *testing.T) {
		t.Parallel()
		enteredInitial := make(chan struct{})
		releaseInitial := make(chan struct{})
		src := &fakeProtoSource{
			onSource: func(_ context.Context, _ muxer.Query, id string) error {
				if id == "block:init" {
					close(enteredInitial)
					<-releaseInitial
					return errors.New("stale initial")
				}
				return nil
			},
			onReplay: replayLabel,
		}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:          srv,
			ch:           ch,
			pty:          &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			selectedUnit: "block:init",
			done:         make(chan struct{}),
		}

		go sess.runProto(src)

		select {
		case <-enteredInitial:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial src.Source")
		}

		if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:good-retarget"}); err != nil {
			t.Fatalf("tabAction select: %v", err)
		}
		close(releaseInitial)

		waitOutput(t, ch, protoAttachReset+"REPLAY[block:good-retarget]")
		if strings.Contains(ch.output(), "\x1b[3J") {
			t.Fatalf("first stream write after early retarget must use protoAttachReset, not protoSwitchReset: %q", ch.output())
		}

		hangupAndWait(t, sess)
	})
}

func TestShellAttachInitialTabAndFallback(t *testing.T) {
	t.Run("selects_initial_tab_and_retargets_attach_retargeter", func(t *testing.T) {
		var focusedCalls [][]string
		focusedWin := "win-1"
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "focus-window" {
				focusedCalls = append(focusedCalls, append([]string{name}, args...))
				focusedWin = args[len(args)-1]
				return nil, nil
			}
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"` + focusedWin + `","focused":true}]}`), nil
			}
			return nil, nil
		})

		s := &session{
			srv:          &innerServer{shell: "tuios attach work"},
			ch:           &fakeSSHChannel{},
			selectedUnit: "win-2",
			done:         make(chan struct{}),
		}
		m, cmd := s.shellAttach()
		if m == nil || m.Name() != "tuios" {
			t.Fatalf("muxer = %v, want tuios", m)
		}
		if want := "tuios -s work pane-view -w win-2"; cmd != want {
			t.Fatalf("shellAttach cmd = %q, want %q", cmd, want)
		}
		if len(focusedCalls) != 1 || focusedCalls[0][len(focusedCalls[0])-1] != "win-2" {
			t.Fatalf("expected focus-window call for win-2, got %v", focusedCalls)
		}
		// tuios uses native focus: shellAttach must clear s.selectedUnit back to ""
		// instead of pinning the initial tab forever.
		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "" {
			t.Fatalf("tuios selectedUnit after shellAttach = %q, want empty", selected)
		}
	})

	t.Run("zellij_selects_initial_tab_and_leaves_selectedUnit_empty", func(t *testing.T) {
		var cliCalls [][]string
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			cliCalls = append(cliCalls, append([]string{name}, args...))
			return nil, nil
		})

		s := &session{
			srv:          &innerServer{shell: "zellij attach work"},
			ch:           &fakeSSHChannel{},
			selectedUnit: "2",
			done:         make(chan struct{}),
		}
		m, cmd := s.shellAttach()
		if m == nil || m.Name() != "zellij" {
			t.Fatalf("muxer = %v, want zellij", m)
		}
		if want := "zellij attach work"; cmd != want {
			t.Fatalf("shellAttach cmd = %q, want %q", cmd, want)
		}
		if len(cliCalls) == 0 {
			t.Fatal("expected zellij SelectTab CLI call")
		}
		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "" {
			t.Fatalf("zellij selectedUnit after shellAttach = %q, want empty", selected)
		}
	})

	t.Run("concurrent_tabAction_modifying_selectedUnit_is_not_clobbered", func(t *testing.T) {
		enteredSelect := make(chan struct{})
		releaseSelect := make(chan struct{})
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "focus-window" {
				close(enteredSelect)
				<-releaseSelect
				return nil, nil
			}
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"win-2","focused":true}]}`), nil
			}
			return nil, nil
		})

		s := &session{
			srv:          &innerServer{shell: "tuios attach work"},
			ch:           &fakeSSHChannel{},
			selectedUnit: "win-2",
			done:         make(chan struct{}),
		}
		doneAttach := make(chan struct{})
		go func() {
			defer close(doneAttach)
			_, _ = s.shellAttach()
		}()

		select {
		case <-enteredSelect:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for SelectTab during shellAttach")
		}

		// Simulate a concurrent tabAction updating s.selectedUnit while
		// shellAttach is inside m.SelectTab.
		s.mu.Lock()
		s.selectedUnit = "win-concurrent"
		s.mu.Unlock()
		close(releaseSelect)

		select {
		case <-doneAttach:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for shellAttach to return")
		}

		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "win-concurrent" {
			t.Fatalf("shellAttach clobbered concurrent selectedUnit: got %q, want %q", selected, "win-concurrent")
		}
	})

	t.Run("no_active_muxer_clears_selectedUnit", func(t *testing.T) {
		s := &session{
			srv:          &innerServer{shell: "/bin/sh"},
			ch:           &fakeSSHChannel{},
			selectedUnit: "orphan-tab",
			done:         make(chan struct{}),
		}
		m, cmd := s.shellAttach()
		if m != nil {
			t.Fatalf("muxer = %v, want nil", m)
		}
		if cmd != "/bin/sh" {
			t.Fatalf("cmd = %q, want /bin/sh", cmd)
		}
		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "" {
			t.Fatalf("selectedUnit when m == nil = %q, want empty", selected)
		}
	})

	t.Run("stale_initial_tab_clears_selectedUnit_and_falls_back_to_default_attach", func(t *testing.T) {
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "focus-window" {
				return nil, errors.New("window not found")
			}
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"win-1","focused":true}]}`), nil
			}
			return nil, nil
		})

		s := &session{
			srv:          &innerServer{shell: "tuios attach work"},
			ch:           &fakeSSHChannel{},
			selectedUnit: "win-stale",
			done:         make(chan struct{}),
		}
		m, cmd := s.shellAttach()
		if m == nil || m.Name() != "tuios" {
			t.Fatalf("muxer = %v, want tuios", m)
		}
		if want := "tuios attach work"; cmd != want {
			t.Fatalf("shellAttach fallback cmd = %q, want %q", cmd, want)
		}
		s.mu.Lock()
		selected := s.selectedUnit
		s.mu.Unlock()
		if selected != "" {
			t.Fatalf("selectedUnit after stale fallback = %q, want empty", selected)
		}
	})
}
