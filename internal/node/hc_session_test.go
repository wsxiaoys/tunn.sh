package node

import (
	"context"
	"errors"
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
		ch:   &fakeSSHChannel{},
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

// TestSessionBoundedCtxCancelsOnHangup verifies that session.boundedCtx caps
// muxer probes at stateTimeout and cancels immediately when the session hangs
// up, and that protoSource() propagates that bounded/cancellable context to
// muxer.Active.
func TestSessionBoundedCtxCancelsOnHangup(t *testing.T) {
	// Direct boundedCtx check: deadline within stateTimeout and cancels on hangup.
	s := &session{done: make(chan struct{})}
	ctx, cancel := s.boundedCtx(stateTimeout)
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("boundedCtx has no deadline; want bounded by stateTimeout")
	}
	if rem := time.Until(deadline); rem <= 0 || rem > stateTimeout+time.Second {
		t.Errorf("boundedCtx deadline remaining = %v, want within (0, %v]", rem, stateTimeout+time.Second)
	}
	s.hangup()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("boundedCtx was not cancelled after s.hangup()")
	}

	// Already-hung-up session returns an immediately cancelled context.
	ctx2, cancel2 := s.boundedCtx(stateTimeout)
	defer cancel2()
	if ctx2.Err() == nil {
		t.Fatal("boundedCtx on already-hung-up session was not cancelled")
	}

	// Verify protoSource() passes a bounded, hangup-cancellable context to muxer.Active.
	entered := make(chan context.Context, 1)
	withEnviron(t, []string{"TMUX=/tmp/tmux-fake,123,0", "ZELLIJ_SESSION_NAME=test"})
	withRun(t, func(rctx context.Context, _ string, _ ...string) ([]byte, error) {
		select {
		case entered <- rctx:
		default:
		}
		<-rctx.Done()
		return nil, rctx.Err()
	})
	ps := &session{
		srv:          &innerServer{},
		done:         make(chan struct{}),
		selectedUnit: "u1",
	}
	done := make(chan struct{})
	go func() {
		_ = ps.protoSource()
		close(done)
	}()

	select {
	case gotCtx := <-entered:
		dl, hasDL := gotCtx.Deadline()
		if !hasDL {
			t.Fatal("protoSource muxer.Active context has no deadline")
		}
		if rem := time.Until(dl); rem <= 0 || rem > stateTimeout+time.Second {
			t.Errorf("protoSource deadline remaining = %v, want within (0, %v]", rem, stateTimeout+time.Second)
		}
		ps.hangup()
	case <-done:
		// If no muxer invoked runContext in this environment, boundedCtx above
		// already verified the session context behavior.
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for protoSource")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("protoSource did not return promptly after s.hangup()")
	}
}
