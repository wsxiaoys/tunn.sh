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
// TestSessionRunAttachRestartsOnSelect so the child explicitly handles SIGHUP
// regardless of whether the parent test runner ignored SIGHUP.
func TestHelperAttachChild(t *testing.T) {
	if os.Getenv("GO_WANT_ATTACH_HELPER") != "1" {
		return
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)

	if logPath := os.Getenv("GO_ATTACH_HELPER_LOG"); logPath != "" {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			_, _ = f.WriteString("start\n")
			_ = f.Close()
		}
	}
	_, _ = fmt.Fprintln(os.Stdout, "READY")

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

// TestSessionTabActionAttachRetarget verifies that tabAction("select") on a
// session with attachSwitch + attachRetarget queues the attach command and
// SIGHUPs the running child process group, while a session without
// attachSwitch (or a non-select action) leaves the child untouched.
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

	t.Run("opted-in select queues command and SIGHUPs child", func(t *testing.T) {
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
			return nil, nil
		})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"win-2","focused":true}]}`), nil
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

		if err := s.tabAction(tabRequest{Action: "select", ID: "win-2"}); err != nil {
			t.Fatalf("tabAction(select) err = %v", err)
		}

		select {
		case got := <-switchCh:
			if want := "tuios -s work pane-view -w win-2"; got != want {
				t.Errorf("queued attachSwitch = %q, want %q", got, want)
			}
		default:
			t.Fatal("expected attach command queued on attachSwitch, got none")
		}

		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			t.Fatal("child process did not exit after SIGTERM from tabAction(select)")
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

	t.Run("non-select action does not retarget", func(t *testing.T) {
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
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

		if err := s.tabAction(tabRequest{Action: "new"}); err != nil {
			t.Fatalf("tabAction(new) err = %v", err)
		}

		select {
		case got := <-switchCh:
			t.Fatalf("unexpected attachSwitch value on new: %q", got)
		default:
		}
		select {
		case err := <-exited:
			t.Fatalf("child exited unexpectedly on new: %v", err)
		case <-time.After(150 * time.Millisecond):
		}
	})
}

// recordingSSHChannel is an ssh.Channel stub that records writes and blocks
// Read until closed, for testing runAttach on a real PTY without a full SSH
// transport.
type recordingSSHChannel struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	closed  chan struct{}
	once    sync.Once
	wroteCh chan struct{}
}

func newRecordingSSHChannel() *recordingSSHChannel {
	return &recordingSSHChannel{
		closed:  make(chan struct{}),
		wroteCh: make(chan struct{}, 1),
	}
}

func (c *recordingSSHChannel) Read([]byte) (int, error) {
	<-c.closed
	return 0, io.EOF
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
// child on the same SSH channel, writes protoSwitchReset between starts, keeps
// the session alive, and shuts down cleanly on hangup.
func TestSessionRunAttachRestartsOnSelect(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "starts.log")
	fakeTuios := filepath.Join(dir, "tuios")
	script := fmt.Sprintf("#!/bin/sh\nexport GO_WANT_ATTACH_HELPER=1\nexport GO_ATTACH_HELPER_LOG=%q\nexec %q -test.run=^TestHelperAttachChild$\n", logFile, os.Args[0])
	if err := os.WriteFile(fakeTuios, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake tuios: %v", err)
	}

	// Stub out CLI queries (ensureAttachUnit's list-windows and SelectTab's
	// focus-window) so only runAttach execs the fake tuios binary.
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
			return []byte(`{"windows":[{"window_id":"w1","display_name":"sh","workspace":1,"focused":true}]}`), nil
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

	waitForStarts := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(logFile); err == nil {
				if strings.Count(string(data), "start\n") >= want {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		data, _ := os.ReadFile(logFile)
		t.Fatalf("timed out waiting for %d attach starts; log=%q", want, string(data))
	}

	// Wait for the initial attach child to start and be recorded on s.cmd.
	waitForStarts(1)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		ready := s.cmd != nil && s.attachSwitch != nil
		s.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Trigger tabAction("select"): should restart the attach child on the same session.
	if err := s.tabAction(tabRequest{Action: "select", ID: "w2"}); err != nil {
		t.Fatalf("tabAction(select) err = %v", err)
	}

	waitForStarts(2)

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
