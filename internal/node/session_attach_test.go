package node

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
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

// TestTuiosAttachRetargeter pins that only tuios opts into attachRetargeter
// (both bare and wrapped as muxProvider), how it builds the single-pane
// retarget command from a session's --shell, and that it resolves the focused
// window before doing so.
func TestTuiosAttachRetargeter(t *testing.T) {
	r := asAttachRetargeter(tuiosMuxer{})
	if r == nil {
		t.Fatal("asAttachRetargeter(tuiosMuxer{}) = nil, want non-nil")
	}
	if r2 := asAttachRetargeter(muxProvider{Muxer: tuiosMuxer{}, kind: kindPipeTUI}); r2 == nil {
		t.Fatal("asAttachRetargeter(muxProvider{tuiosMuxer{}}) = nil, want non-nil")
	}
	for _, m := range []Muxer{
		herdrMuxer{},
		muxProvider{Muxer: herdrMuxer{}, kind: kindPipeTUI},
		zellijMuxer{},
		muxProvider{Muxer: zellijMuxer{}, kind: kindPipeTUI},
		hcMuxer{},
		muxProvider{Muxer: hcMuxer{}, kind: kindSpeakCore},
		rexMuxer{},
		muxProvider{Muxer: rexMuxer{}, kind: kindSpeakCore},
		nil,
	} {
		if got := asAttachRetargeter(m); got != nil {
			t.Errorf("asAttachRetargeter(%T) = %v, want nil", m, got)
		}
	}

	// tuiosPaneViewCmd keeps the leading global flags and the session, and
	// replaces the attach subcommand with `pane-view -w <window>`.
	cases := []struct {
		shell, window, want string
	}{
		{"tuios attach", "w1", "tuios pane-view -w w1"},
		{"tuios --server qa-x attach", "w1", "tuios --server qa-x pane-view -w w1"},
		{"tuios --server qa-x -- attach", "w1", "tuios --server qa-x pane-view -w w1"},
		{"tuios -- attach", "w1", "tuios pane-view -w w1"},
		{"tuios attach work", "w1", "tuios -s work pane-view -w w1"},
		{"tuios -s work new", "w1", "tuios -s work pane-view -w w1"},
		{"tuios", "w1", "tuios pane-view -w w1"},
		{"tuios pane-view -w w0", "w1", "tuios pane-view -w w1"},
		{"tuios attach", "", ""},
		{"herdr", "w1", ""},
	}
	for _, c := range cases {
		if got := tuiosPaneViewCmd(c.shell, c.window); got != c.want {
			t.Errorf("tuiosPaneViewCmd(%q, %q) = %q, want %q", c.shell, c.window, got, c.want)
		}
	}

	// retargetCmd resolves the focused window and returns its pane-view command.
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
			return []byte(`{"windows":[{"window_id":"w-a","focused":false},{"window_id":"w-b","focused":true}]}`), nil
		}
		return nil, nil
	})
	if got := r.retargetCmd(context.Background(), muxQuery{shell: "tuios --server qa-x attach"}); got != "tuios --server qa-x pane-view -w w-b" {
		t.Errorf("retargetCmd = %q, want the focused window's pane-view", got)
	}
}

// stubAttachRetargeter lets tests observe locking and control retargetCmd.
type stubAttachRetargeter struct {
	fn func(ctx context.Context, q muxQuery) string
}

func (r stubAttachRetargeter) retargetCmd(ctx context.Context, q muxQuery) string {
	return r.fn(ctx, q)
}

// TestSessionTabActionAttachRetarget verifies that tabAction ("select", "new",
// and "close") on a session with attachSwitch + attachRetarget queues the
// attach command without holding s.mu during retargetCmd and SIGTERMs the
// running child (which ignores SIGHUP), while a session without attachSwitch
// or a close with no surviving window leaves the child untouched. It also
// verifies that recordCmd signals a child launched while a retarget is already
// queued.
func TestSessionTabActionAttachRetarget(t *testing.T) {
	startChild := func(t *testing.T) (*exec.Cmd, <-chan error) {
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
			cmd, exited := startChild(t)
			switchCh := make(chan string, 1)
			s := &session{
				srv:            &innerServer{shell: "tuios attach work"},
				ch:             discardSSHChannel{},
				cmd:            cmd,
				done:           make(chan struct{}),
				attachSwitch:   switchCh,
				attachRetarget: tuiosMuxer{},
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
		cmd, exited := startChild(t)
		switchCh := make(chan string, 1)
		s := &session{
			srv:            &innerServer{shell: "tuios attach work"},
			ch:             discardSSHChannel{},
			cmd:            cmd,
			done:           make(chan struct{}),
			attachSwitch:   switchCh,
			attachRetarget: tuiosMuxer{},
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
		cmd, exited := startChild(t)
		s := &session{
			srv:  &innerServer{shell: "tuios attach work"},
			ch:   discardSSHChannel{},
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
			ch:           discardSSHChannel{},
			done:         make(chan struct{}),
			attachSwitch: switchCh,
			attachRetarget: stubAttachRetargeter{fn: func(context.Context, muxQuery) string {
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
		cmd, exited := startChild(t)
		switchCh := make(chan string, 1)
		switchCh <- "tuios -s work pane-view -w win-next"
		s := &session{
			srv:            &innerServer{shell: "tuios attach work"},
			ch:             discardSSHChannel{},
			done:           make(chan struct{}),
			attachSwitch:   switchCh,
			attachRetarget: tuiosMuxer{},
		}
		s.recordCmd(cmd, nil, nil)
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			t.Fatal("child process did not exit after recordCmd observed queued attachSwitch")
		}
	})
}

// recordingSSHChannel is an ssh.Channel stub that records writes and delivers
// scripted input from inCh on Read until closed, for testing runAttach on a
// real PTY without a full SSH transport.
type recordingSSHChannel struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	inCh    chan []byte
	closed  chan struct{}
	once    sync.Once
	wroteCh chan struct{}
}

func newRecordingSSHChannel() *recordingSSHChannel {
	return &recordingSSHChannel{
		inCh:    make(chan []byte, 4),
		closed:  make(chan struct{}),
		wroteCh: make(chan struct{}, 1),
	}
}

func (c *recordingSSHChannel) feedInput(s string) {
	c.inCh <- []byte(s)
}

func (c *recordingSSHChannel) Read(p []byte) (int, error) {
	select {
	case data := <-c.inCh:
		return copy(p, data), nil
	case <-c.closed:
		return 0, io.EOF
	}
}

func (c *recordingSSHChannel) Write(p []byte) (int, error) {
	c.mu.Lock()
	n, err := c.buf.Write(p)
	c.mu.Unlock()
	select {
	case c.wroteCh <- struct{}{}:
	default:
	}
	return n, err
}

func (c *recordingSSHChannel) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *recordingSSHChannel) CloseWrite() error                              { return nil }
func (c *recordingSSHChannel) SendRequest(string, bool, []byte) (bool, error) { return true, nil }
func (c *recordingSSHChannel) Stderr() io.ReadWriter                          { return discardRW{} }

func (c *recordingSSHChannel) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// TestSessionRunAttachRestartsOnSelect exercises the full runShellAttach ->
// runAttach loop with a fake tuios binary: selecting a tab restarts the attach
// child on the same SSH channel with the pane-view argv, forwards client input
// to the restarted child via the single session-lifetime pump, writes
// protoSwitchReset between starts, keeps the session alive, and shuts down
// cleanly on hangup.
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

	ch := newRecordingSSHChannel()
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
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(logFile); err == nil {
				if strings.Contains(string(data), substr) {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		data, _ := os.ReadFile(logFile)
		t.Fatalf("timed out waiting for %q in log; got %q", substr, string(data))
	}

	// Wait for the initial attach child to start and register its input sink.
	waitForLog("start attach\n")
	var firstIn io.WriteCloser
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		if s.cmd != nil && s.attachSwitch != nil && s.attachIn != nil {
			firstIn = s.attachIn
		}
		s.mu.Unlock()
		if firstIn != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if firstIn == nil {
		t.Fatal("timed out waiting for initial attach child to register attachIn")
	}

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
	deadline = time.Now().Add(2 * time.Second)
	var secondIn io.WriteCloser
	for time.Now().Before(deadline) {
		s.mu.Lock()
		if s.attachIn != nil && s.attachIn != firstIn {
			secondIn = s.attachIn
		}
		s.mu.Unlock()
		if secondIn != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if secondIn == nil {
		t.Fatal("timed out waiting for restarted attach child to register new attachIn")
	}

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
func TestSessionTabActionSkipsNoOpAttachRestart(t *testing.T) {
	startChild := func(t *testing.T) (*exec.Cmd, <-chan error) {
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
			cmd, exited := startChild(t)
			switchCh := make(chan string, 1)
			s := &session{
				srv:            &innerServer{shell: "tuios attach work"},
				ch:             discardSSHChannel{},
				cmd:            cmd,
				done:           make(chan struct{}),
				attachSwitch:   switchCh,
				attachRetarget: tuiosMuxer{},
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
			ch:             discardSSHChannel{},
			done:           make(chan struct{}),
			attachSwitch:   switchCh,
			attachRetarget: tuiosMuxer{},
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

// TestSessionRunAttachSkipsNoOpRestart exercises runShellAttach -> runAttach
// end-to-end: after retargeting to pane-view -w w2, closing a non-active tab
// and re-selecting w2 must leave the running pane-view child untouched (no
// restart, no extra protoSwitchReset), while selecting w3 still restarts it.
func TestSessionRunAttachSkipsNoOpRestart(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "starts.log")
	fakeTuios := filepath.Join(dir, "tuios")
	script := fmt.Sprintf("#!/bin/sh\nexport GO_WANT_ATTACH_HELPER=1\nexport GO_ATTACH_HELPER_LOG=%q\nexport GO_ATTACH_HELPER_ARGS=\"$*\"\nexec %q -test.run=^TestHelperAttachChild$\n", logFile, os.Args[0])
	if err := os.WriteFile(fakeTuios, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake tuios: %v", err)
	}

	var focusedMu sync.Mutex
	focusedWin := "w1"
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

	ch := newRecordingSSHChannel()
	s := &session{
		srv:  &innerServer{shell: fakeTuios + " attach"},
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
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(logFile); err == nil {
				if strings.Contains(string(data), substr) {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		data, _ := os.ReadFile(logFile)
		t.Fatalf("timed out waiting for %q in log; got %q", substr, string(data))
	}

	waitForLog("start attach\n")

	// Switch to w2 so runAttach transitions to `pane-view -w w2`.
	focusedMu.Lock()
	focusedWin = "w2"
	focusedMu.Unlock()
	if err := s.tabAction(tabRequest{Action: "select", ID: "w2"}); err != nil {
		t.Fatalf("tabAction(select w2) err = %v", err)
	}
	waitForLog("start pane-view -w w2\n")

	var w2In io.WriteCloser
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		if s.attachIn != nil && s.attachCmd == fakeTuios+" pane-view -w w2" {
			w2In = s.attachIn
		}
		s.mu.Unlock()
		if w2In != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if w2In == nil {
		t.Fatal("timed out waiting for w2 attach child")
	}

	// Close non-active w1 and re-select w2 while focus stays on w2.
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
	sameIn := s.attachIn == w2In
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
}
