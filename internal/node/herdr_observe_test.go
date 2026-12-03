package node

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// inputFakeChannel wraps fakeChannel so tests can feed client keystrokes into
// s.ch.Read without closing the channel.
type inputFakeChannel struct {
	*fakeChannel
	in chan []byte
}

func newInputFakeChannel() *inputFakeChannel {
	return &inputFakeChannel{
		fakeChannel: newFakeChannel(),
		in:          make(chan []byte, 8),
	}
}

func (c *inputFakeChannel) Read(p []byte) (int, error) {
	select {
	case data := <-c.in:
		return copy(p, data), nil
	case <-c.closed:
		return 0, os.ErrClosed
	}
}

func (c *inputFakeChannel) sendInput(s string) {
	c.in <- []byte(s)
}

func TestHerdrObserveArgv(t *testing.T) {
	got := strings.Join(herdrObserveArgv("w1:p1", 120, 40), " ")
	want := "terminal session observe w1:p1 --cols 120 --rows 40"
	if got != want {
		t.Errorf("argv = %q, want %q", got, want)
	}
}

func TestHerdrCopyObserveFrames(t *testing.T) {
	f1 := base64.StdEncoding.EncodeToString([]byte("hello "))
	f2 := base64.StdEncoding.EncodeToString([]byte("world"))
	f3 := base64.StdEncoding.EncodeToString([]byte("after-close"))
	stream := strings.Join([]string{
		`{"type":"terminal.frame","bytes":"` + f1 + `","full":true}`,
		`not-json`,
		`{"type":"other","bytes":"` + f2 + `"}`,
		`{"type":"terminal.frame","bytes":"` + f2 + `"}`,
		`{"type":"terminal.closed"}`,
		`{"type":"terminal.frame","bytes":"` + f3 + `"}`,
	}, "\n") + "\n"

	var buf bytes.Buffer
	copyObserveFrames(&buf, strings.NewReader(stream))
	if got := buf.String(); got != "hello world" {
		t.Errorf("decoded = %q, want %q", got, "hello world")
	}
}

// TestHerdrDelayTakeoverObservesUntilInput verifies delay takeover: a refused
// attach falls back to read-only observe without preempting the existing owner,
// streams decoded frames, and upgrades to --takeover (forwarding the first
// keystrokes) only once the user types.
func TestHerdrDelayTakeoverObservesUntilInput(t *testing.T) {
	herdrRunContext(t, `{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true}]}}`)

	var mu sync.Mutex
	var attachCalls []bool
	var observeUnits []string

	restoreAttach := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restoreAttach })
	herdrAttachSpawn = func(_ string, takeover bool, tty *os.File, _ []string, _ string) (*exec.Cmd, error) {
		mu.Lock()
		attachCalls = append(attachCalls, takeover)
		mu.Unlock()
		var script string
		if !takeover {
			script = fmt.Sprintf("printf '%%s\\n' %q; exit 1", herdrTerminalAttachDiagnostic)
		} else {
			// Echo back whatever input arrives on stdin so we prove pendingInput was flushed.
			script = "printf 'writable-ready\\n'; IFS= read -r line; printf 'got-input:%s\\n' \"$line\"; sleep 30"
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		return cmd, nil
	}

	restoreObserve := herdrObserveSpawn
	t.Cleanup(func() { herdrObserveSpawn = restoreObserve })
	herdrObserveSpawn = func(unit string, cols, rows int, _ []string, _ string) (*exec.Cmd, io.ReadCloser, error) {
		mu.Lock()
		observeUnits = append(observeUnits, fmt.Sprintf("%s:%dx%d", unit, cols, rows))
		mu.Unlock()
		frame := base64.StdEncoding.EncodeToString([]byte("observed-screen"))
		line := fmt.Sprintf(`{"type":"terminal.frame","bytes":%q,"full":true}`, frame)
		cmd := exec.Command("sh", "-c", fmt.Sprintf("printf '%%s\\n' %q; sleep 30", line))
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, nil, err
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		return cmd, out, nil
	}

	ch := newInputFakeChannel()
	s := herdrTestSession(ch.fakeChannel)
	s.ch = ch
	go s.runHerdr()

	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.output(), "observed-screen")
	})

	// Still observing: must NOT have preempted with --takeover yet.
	mu.Lock()
	if len(attachCalls) != 1 || attachCalls[0] {
		t.Fatalf("attachCalls while observing = %v, want [false]", attachCalls)
	}
	if len(observeUnits) != 1 || observeUnits[0] != "w1:p1:80x24" {
		t.Fatalf("observeUnits = %v, want [w1:p1:80x24]", observeUnits)
	}
	mu.Unlock()

	// User types input -> delay takeover upgrades to --takeover and forwards the bytes.
	ch.sendInput("hi\r")
	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.output(), "got-input:hi")
	})

	mu.Lock()
	if len(attachCalls) != 2 || !attachCalls[1] {
		t.Fatalf("attachCalls after input = %v, want [false true]", attachCalls)
	}
	mu.Unlock()

	_ = ch.Close()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not end after caller closed")
	}
}

// TestHerdrDelayTakeoverSwitchesUnitWhileObserving verifies that switching tabs
// while observing stops the observer and attaches the new unit without --takeover.
func TestHerdrDelayTakeoverSwitchesUnitWhileObserving(t *testing.T) {
	herdrRunContext(t, `{"result":{"panes":[`+
		`{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true},`+
		`{"pane_id":"w1:p2","terminal_id":"term_2","tab_id":"w1:t2"}]}}`)

	type call struct {
		target   string
		takeover bool
	}
	var mu sync.Mutex
	var calls []call

	restoreAttach := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restoreAttach })
	herdrAttachSpawn = func(target string, takeover bool, tty *os.File, _ []string, _ string) (*exec.Cmd, error) {
		mu.Lock()
		calls = append(calls, call{target, takeover})
		mu.Unlock()
		var script string
		if target == "term_1" {
			script = fmt.Sprintf("printf '%%s\\n' %q; exit 1", herdrTerminalAttachDiagnostic)
		} else {
			script = "printf 'attached-p2\\n'; sleep 30"
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		return cmd, nil
	}

	restoreObserve := herdrObserveSpawn
	t.Cleanup(func() { herdrObserveSpawn = restoreObserve })
	herdrObserveSpawn = func(_ string, _, _ int, _ []string, _ string) (*exec.Cmd, io.ReadCloser, error) {
		frame := base64.StdEncoding.EncodeToString([]byte("observing-p1"))
		line := fmt.Sprintf(`{"type":"terminal.frame","bytes":%q,"full":true}`, frame)
		cmd := exec.Command("sh", "-c", fmt.Sprintf("printf '%%s\\n' %q; sleep 30", line))
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, nil, err
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		return cmd, out, nil
	}

	ch := newFakeChannel()
	s := herdrTestSession(ch)
	go s.runHerdr()

	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.output(), "observing-p1")
	})

	s.switchUnit("w1:p2")
	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.output(), "attached-p2")
	})

	mu.Lock()
	if len(calls) != 2 || calls[1] != (call{"term_2", false}) {
		t.Fatalf("attach calls = %+v, want term_2 with takeover=false", calls)
	}
	mu.Unlock()

	_ = ch.Close()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not end after caller closed")
	}
}

// TestHerdrDelayTakeoverChatPromptTriggersTakeover verifies that requesting a
// takeover programmatically (as conversation.go does when sending a Chat prompt
// while observing) upgrades to --takeover and wakes the caller once s.ptmx is live.
func TestHerdrDelayTakeoverChatPromptTriggersTakeover(t *testing.T) {
	herdrRunContext(t, `{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true}]}}`)

	var mu sync.Mutex
	var attachCalls []bool

	restoreAttach := herdrAttachSpawn
	t.Cleanup(func() { herdrAttachSpawn = restoreAttach })
	herdrAttachSpawn = func(_ string, takeover bool, tty *os.File, _ []string, _ string) (*exec.Cmd, error) {
		mu.Lock()
		attachCalls = append(attachCalls, takeover)
		mu.Unlock()
		var script string
		if !takeover {
			script = fmt.Sprintf("printf '%%s\\n' %q; exit 1", herdrTerminalAttachDiagnostic)
		} else {
			script = "printf 'taken-over\\n'; sleep 30"
		}
		cmd := exec.Command("sh", "-c", script)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		return cmd, nil
	}

	restoreObserve := herdrObserveSpawn
	t.Cleanup(func() { herdrObserveSpawn = restoreObserve })
	herdrObserveSpawn = func(_ string, _, _ int, _ []string, _ string) (*exec.Cmd, io.ReadCloser, error) {
		frame := base64.StdEncoding.EncodeToString([]byte("observing-chat"))
		line := fmt.Sprintf(`{"type":"terminal.frame","bytes":%q,"full":true}`, frame)
		cmd := exec.Command("sh", "-c", fmt.Sprintf("printf '%%s\\n' %q; sleep 30", line))
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, nil, err
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		return cmd, out, nil
	}

	ch := newFakeChannel()
	s := herdrTestSession(ch)
	go s.runHerdr()

	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.output(), "observing-chat")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if !s.requestHerdrTakeover(ctx) {
		t.Fatal("requestHerdrTakeover returned false")
	}

	waitUntil(t, 5*time.Second, func() bool {
		return strings.Contains(ch.output(), "taken-over")
	})

	mu.Lock()
	if len(attachCalls) != 2 || !attachCalls[1] {
		t.Fatalf("attachCalls = %v, want [false true]", attachCalls)
	}
	mu.Unlock()

	_ = ch.Close()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not end after caller closed")
	}
}
