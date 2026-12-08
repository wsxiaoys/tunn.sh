package node

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/muxer/muxertest"
)

// TestHCRunProtoRetargetAndFallback drives session.runProto end-to-end with
// hc against a fake framed hc server, verifying initial unit resolution,
// select/new/close retargeting with protoSwitchReset, unrelated close
// preservation, and spontaneous exit fallback via UnitFallbacker.
func TestHCRunProtoRetargetAndFallback(t *testing.T) {
	srv := muxertest.StartFakeHCServer(t,
		muxertest.HCTerminal{Address: "t1", Argv: []string{"sh"}, State: "live"},
		muxertest.HCTerminal{Address: "t2", Argv: []string{"sh"}, State: "live"},
	)
	t.Cleanup(muxer.Close)
	withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})

	ch := newFakeSSHChannel()
	s := &session{
		srv:  &innerServer{shell: "hc attach"},
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24, Width: 640, H: 384},
		done: make(chan struct{}),
	}
	t.Cleanup(func() {
		s.hangup()
		_ = ch.Close()
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
		}
	})

	src := s.protoSource()
	if src == nil {
		t.Fatal("session.protoSource() = nil for hc attach, want hc")
	}

	go s.runProto(src)

	waitOutput(t, ch, "[unit:t1]")
	s.mu.Lock()
	selected := s.selectedUnit
	s.mu.Unlock()
	if selected != "t1" {
		t.Fatalf("initial selectedUnit = %q, want t1", selected)
	}

	// Select t2 -> switches stream, emits protoSwitchReset, routes input to t2.
	if err := s.tabAction(muxer.TabRequest{Action: "select", ID: "t2"}); err != nil {
		t.Fatalf("tabAction(select, t2): %v", err)
	}
	waitOutput(t, ch, protoSwitchReset)
	waitOutput(t, ch, "[unit:t2]")
	ch.feedInput("ping\n")
	waitOutput(t, ch, "[unit:t2]ping")

	// New tab creates t3 and retargets onto it.
	if err := s.tabAction(muxer.TabRequest{Action: "new"}); err != nil {
		t.Fatalf("tabAction(new): %v", err)
	}
	waitOutput(t, ch, "[unit:t3]")
	ch.feedInput("hello\n")
	waitOutput(t, ch, "[unit:t3]hello")

	// Closing unrelated t1 keeps active t3 stream intact.
	s.mu.Lock()
	psBefore := s.proto
	s.mu.Unlock()
	if err := s.tabAction(muxer.TabRequest{Action: "close", ID: "t1"}); err != nil {
		t.Fatalf("tabAction(close, t1): %v", err)
	}
	s.mu.Lock()
	psAfter := s.proto
	selected = s.selectedUnit
	s.mu.Unlock()
	if psAfter != psBefore || selected != "t3" {
		t.Fatalf("unrelated close disturbed stream or selection (selected=%q)", selected)
	}

	// Closing active t3 retargets to surviving neighbour t2 without ending session.
	if err := s.tabAction(muxer.TabRequest{Action: "close", ID: "t3"}); err != nil {
		t.Fatalf("tabAction(close, t3): %v", err)
	}
	waitOutput(t, ch, "[unit:t2]")
	select {
	case <-s.done:
		t.Fatal("session ended after closing active tab while t2 remained")
	default:
	}

	// Spontaneous exit on last remaining t2 (finished + CLOSE frame) ends cleanly.
	srv.FinishTerminal("t2")

	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after last terminal exited")
	}
}

// TestShellAttachBoundedContext verifies that session.shellAttach runs a TUI
// muxer's ensure step under a context with a deadline bounded by stateTimeout.
func TestShellAttachBoundedContext(t *testing.T) {
	var gotCtx context.Context
	withRun(t, func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		gotCtx = ctx
		return []byte(`{"windows":[]}`), nil
	})

	s := &session{srv: &innerServer{shell: "tuios attach"}}
	m, cmd := s.shellAttach()
	if m == nil || m.Name() != "tuios" {
		t.Fatalf("shellAttach muxer = %v, want tuios", m)
	}
	if cmd != "tuios attach" {
		t.Errorf("shellAttach cmd = %q, want %q", cmd, "tuios attach")
	}
	if gotCtx == nil {
		t.Fatal("runContext was not called")
	}
	deadline, ok := gotCtx.Deadline()
	if !ok {
		t.Fatal("ensure context has no deadline; want bounded by stateTimeout")
	}
	if rem := time.Until(deadline); rem <= 0 || rem > stateTimeout+time.Second {
		t.Errorf("ensure deadline remaining = %v, want within (0, %v]", rem, stateTimeout+time.Second)
	}
}

// discardSSHChannel is a minimal ssh.Channel stub for unit tests that only need
// session.launch to run off-goroutine without a real SSH transport.
type discardSSHChannel struct{}

func (discardSSHChannel) Read([]byte) (int, error)                       { return 0, io.EOF }
func (discardSSHChannel) Write(p []byte) (int, error)                    { return len(p), nil }
func (discardSSHChannel) Close() error                                   { return nil }
func (discardSSHChannel) CloseWrite() error                              { return nil }
func (discardSSHChannel) SendRequest(string, bool, []byte) (bool, error) { return true, nil }
func (discardSSHChannel) Stderr() io.ReadWriter                          { return discardRW{} }

type discardRW struct{}

func (discardRW) Read([]byte) (int, error)    { return 0, io.EOF }
func (discardRW) Write(p []byte) (int, error) { return len(p), nil }

// TestLaunchDoesNotBlockOnEnsure verifies that session.launch returns
// immediately instead of running hc's attach-time ensure on the serve(reqs)
// goroutine.
func TestLaunchDoesNotBlockOnEnsure(t *testing.T) {
	withEnviron(t, []string{
		"XDG_RUNTIME_DIR=" + t.TempDir(),
		"XDG_STATE_HOME=" + t.TempDir(),
		"HC_SESSION=launch-nonblock",
	})
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	withRunDir(t, func(ctx context.Context, _, _ string, _ ...string) ([]byte, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil, errors.New("released")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	s := &session{
		srv:  &innerServer{shell: "hc attach"},
		ch:   discardSSHChannel{},
		kind: "shell",
		pty:  &ptyRequest{Cols: 80, Rows: 24},
		done: make(chan struct{}),
	}
	t.Cleanup(func() {
		close(release)
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
		}
	})

	launched := make(chan struct{})
	go func() {
		s.launch()
		close(launched)
	}()

	select {
	case <-launched:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("launch() blocked on muxer ensure instead of running it in the launched goroutine")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("ensure never ran in the launched goroutine")
	}
}
