package node

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/muxer/muxertest"
)

func newProtoTestSession(t *testing.T, shell string, cols, rows uint32) (*session, *fakeSSHChannel) {
	t.Helper()
	srv := newInnerServer(hostKey(t), shell)
	ch := newFakeSSHChannel()
	sess := &session{
		srv:  srv,
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: cols, Rows: rows},
		done: make(chan struct{}),
	}
	return sess, ch
}

func hangupAndWait(t *testing.T, sess *session) {
	t.Helper()
	sess.hangup()
	select {
	case <-sess.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after hangup")
	}
}

func sessionSelectedUnit(sess *session) string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.selectedUnit
}

func TestSessionProtoSourcePumpResizeAndRetarget(t *testing.T) {
	t.Parallel()
	src := &fakeProtoSource{}
	// Drive session.runProto directly over a fake SSH channel so we test the
	// exact pump, resize, retarget, and hangup machinery without touching global muxers.
	sess, ch := newProtoTestSession(t, "rex attach", 90, 30)
	if ps := sess.protoSource(); ps == nil {
		t.Fatal("session.protoSource() with --shell 'rex attach' = nil, want rex")
	}

	// Verify runProto pumps I/O, forwards initial + subsequent resizes, and
	// retargets cleanly when tabAction("select") updates the picked unit.
	go sess.runProto(src)

	// Wait for runProto to attach block:1 before sending input (otherwise the
	// reader goroutine can read "hello" while s.proto is still nil and drop it).
	eventually(t, 2*time.Second, "runProto to attach block:1", func() bool {
		st := src.stream("block:1")
		if st == nil {
			return false
		}
		sess.mu.Lock()
		attached := sess.proto == st
		sess.mu.Unlock()
		return attached
	})

	// Send input to block:1 and verify echoed output.
	ch.feedInput("hello")
	waitOutput(t, ch, "[block:1]hello")

	// Verify initial resize (90x30) and a follow-up resize (120x40).
	sess.resize(120, 40)
	st1 := src.stream("block:1")
	st1.mu.Lock()
	sizes := append([][2]uint16(nil), st1.sizes...)
	st1.mu.Unlock()
	if len(sizes) < 2 || sizes[0] != [2]uint16{90, 30} || sizes[1] != [2]uint16{120, 40} {
		t.Fatalf("block:1 sizes = %v, want [{90 30} {120 40}]", sizes)
	}

	// Retarget to block:2 via tabAction("select").
	if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:2"}); err != nil {
		t.Fatalf("tabAction select: %v", err)
	}
	// Wait for runProto to attach block:2.
	eventually(t, 2*time.Second, "runProto to open block:2", func() bool {
		st := src.stream("block:2")
		if st == nil {
			return false
		}
		sess.mu.Lock()
		attached := sess.proto == st
		sess.mu.Unlock()
		return attached
	})
	ch.feedInput("world")
	waitOutput(t, ch, "[block:2]world")

	// Hang up and verify stream closes and session finishes cleanly.
	hangupAndWait(t, sess)
	if !st1.isClosed() {
		t.Error("block:1 stream was not closed on retarget")
	}
	if !src.stream("block:2").isClosed() {
		t.Error("block:2 stream was not closed on hangup")
	}
}

// TestSessionRunProtoRetargetDuringSource regresses the race where
// tabAction("select") queues a retarget while runProto is blocked in
// src.Source(...) and s.proto is still nil.
func TestSessionRunProtoRetargetDuringSource(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	src := &fakeProtoSource{
		onSource: func(context.Context, muxer.Query, string) error {
			once.Do(func() {
				close(entered)
				<-release
			})
			return nil
		},
	}
	sess, ch := newProtoTestSession(t, "rex attach", 90, 30)

	go sess.runProto(src)

	// Wait until runProto is inside the first src.Source(...) call (s.proto == nil).
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runProto to enter src.source")
	}

	// Queue a retarget to block:2 while s.proto is nil, then let source() return.
	if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:2"}); err != nil {
		t.Fatalf("tabAction select: %v", err)
	}
	close(release)

	// Wait for runProto to discard the stale block:1 stream and attach block:2.
	var st1, st2 *fakeProtoStream
	eventually(t, 2*time.Second, "runProto to retarget to block:2", func() bool {
		st1 = src.stream("block:1")
		st2 = src.stream("block:2")
		if st2 == nil {
			return false
		}
		sess.mu.Lock()
		attached := sess.proto == st2
		sess.mu.Unlock()
		return attached
	})

	ch.feedInput("ping")
	waitOutput(t, ch, "[block:2]ping")

	hangupAndWait(t, sess)

	if st1 != nil && !st1.isClosed() {
		t.Error("stale block:1 stream was not closed when discarded for retarget")
	}
}

// TestSessionRunProtoConcurrentSelectNoDrop regresses the race where the
// post-io.Copy drain of switchCh read s.protoSwitch outside s.mu. A rapid
// double tabAction("select") leaves the channel momentarily empty between
// tabAction's <-s.protoSwitch and its s.protoSwitch <- next (both under s.mu);
// an unlocked drain could observe that gap, take default:, and call finish,
// dropping the whole live session. The drain must be done under s.mu.
func TestSessionRunProtoConcurrentSelectNoDrop(t *testing.T) {
	t.Parallel()
	src := &fakeProtoSource{}
	sess, _ := newProtoTestSession(t, "rex attach", 90, 30)
	go sess.runProto(src)

	eventually(t, 2*time.Second, "stream block:1", func() bool {
		return src.stream("block:1") != nil
	})

	units := []string{"block:2", "block:3", "block:4"}
	for i := 0; i < 400; i++ {
		a := units[i%len(units)]
		b := units[(i+1)%len(units)]
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = sess.tabAction(muxer.TabRequest{Action: "select", ID: a}) }()
		go func() { defer wg.Done(); _ = sess.tabAction(muxer.TabRequest{Action: "select", ID: b}) }()
		wg.Wait()
		select {
		case <-sess.done:
			t.Fatalf("runProto dropped the session at iteration %d (concurrent select %s/%s)", i, a, b)
		default:
		}
	}

	hangupAndWait(t, sess)
}

func newCtxBlockingProtoSource() (*fakeProtoSource, chan struct{}, chan error) {
	entered := make(chan struct{})
	ctxErr := make(chan error, 1)
	var once sync.Once
	src := &fakeProtoSource{
		onSource: func(ctx context.Context, _ muxer.Query, _ string) error {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			ctxErr <- ctx.Err()
			return ctx.Err()
		},
	}
	return src, entered, ctxErr
}

// TestRunProtoHangupCancelsSourceContext verifies that caller hangup cancels
// the context passed to src.Source(...) so an in-flight Rex WebSocket dial or
// handshake aborts immediately instead of blocking forever.
func TestRunProtoHangupCancelsSourceContext(t *testing.T) {
	t.Parallel()
	t.Run("during_source", func(t *testing.T) {
		t.Parallel()
		src, entered, ctxErr := newCtxBlockingProtoSource()
		sess, _ := newProtoTestSession(t, "rex attach", 90, 30)

		go sess.runProto(src)

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for runProto to enter src.source")
		}

		sess.hangup()

		select {
		case err := <-ctxErr:
			if err != context.Canceled {
				t.Fatalf("src.source ctx.Err() = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("hangup did not cancel src.source context")
		}

		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after hangup cancelled src.source")
		}
	})

	t.Run("before_runProto", func(t *testing.T) {
		t.Parallel()
		src, _, _ := newCtxBlockingProtoSource()
		sess, _ := newProtoTestSession(t, "rex attach", 90, 30)

		sess.hangup()
		go sess.runProto(src)

		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish when hung up before runProto")
		}

		if calls := len(src.openedOrder()); calls != 0 {
			t.Fatalf("src.source called %d times after pre-hangup, want 0", calls)
		}
	})
}

func screenReplay(_ context.Context, st *fakeProtoStream) ([]byte, error) {
	return []byte("SCREEN[" + st.id + "]"), nil
}

func TestSessionRunProtoReplayAndReset(t *testing.T) {
	t.Parallel()
	t.Run("attach_and_switch_replay_without_notice", func(t *testing.T) {
		t.Parallel()
		var resizeBeforeReplay sync.Map
		src := &fakeProtoSource{
			onReplay: func(_ context.Context, st *fakeProtoStream) ([]byte, error) {
				st.mu.Lock()
				hasResize := len(st.sizes) > 0
				st.mu.Unlock()
				resizeBeforeReplay.Store(st.id, hasResize)
				return []byte("SCREEN[" + st.id + "]\x1b[2;1H"), nil
			},
		}
		sess, ch := newProtoTestSession(t, "rex attach", 80, 24)
		go sess.runProto(src)

		// Initial attach emits protoAttachReset (no CSI 3 J) + block:1 replay, no notice.
		wantFirst := protoAttachReset + "SCREEN[block:1]\x1b[2;1H"
		waitOutput(t, ch, wantFirst)
		got1 := ch.output()
		if !strings.HasPrefix(got1, wantFirst) {
			t.Fatalf("initial attach output = %q, want prefix %q", got1, wantFirst)
		}
		if strings.Contains(got1, "\x1b[3J") {
			t.Errorf("initial attach must not clear pre-SSH scrollback (CSI 3 J): %q", got1)
		}
		if strings.Contains(got1, muxer.RexAttachNotice) {
			t.Errorf("successful replay must not emit fallback attach notice: %q", got1)
		}
		if v, _ := resizeBeforeReplay.Load("block:1"); v != true {
			t.Error("expected Resize before Replay on block:1")
		}

		// Live output arrives after initial replay.
		ch.feedInput("hi")
		waitOutput(t, ch, "[block:1]hi")

		// Switching to block:2 emits protoSwitchReset (including CSI 3 J) + block:2 replay.
		if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:2"}); err != nil {
			t.Fatalf("tabAction select block:2: %v", err)
		}
		wantSwitch := protoSwitchReset + "SCREEN[block:2]\x1b[2;1H"
		waitOutput(t, ch, wantSwitch)
		got2 := ch.output()
		if strings.Contains(got2, muxer.RexAttachNotice) {
			t.Errorf("successful switch replay must not emit fallback notice: %q", got2)
		}
		if v, _ := resizeBeforeReplay.Load("block:2"); v != true {
			t.Error("expected Resize before Replay on block:2")
		}

		hangupAndWait(t, sess)
	})

	t.Run("replay_error_resets_without_dropping_session", func(t *testing.T) {
		t.Parallel()
		src := &fakeProtoSource{
			onReplay: func(context.Context, *fakeProtoStream) ([]byte, error) {
				return nil, errors.New("format unsupported")
			},
		}
		sess, ch := newProtoTestSession(t, "rex attach", 80, 24)
		go sess.runProto(src)

		waitOutput(t, ch, protoAttachReset)

		if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:2"}); err != nil {
			t.Fatalf("tabAction select block:2: %v", err)
		}
		waitOutput(t, ch, protoSwitchReset)

		hangupAndWait(t, sess)
	})

	t.Run("retarget_during_replay_skips_stale_output", func(t *testing.T) {
		t.Parallel()
		enteredB2 := make(chan struct{})
		releaseB2 := make(chan struct{})
		src := &fakeProtoSource{
			onReplay: func(_ context.Context, st *fakeProtoStream) ([]byte, error) {
				if st.id == "block:2" {
					close(enteredB2)
					<-releaseB2
					return nil, context.Canceled
				}
				return []byte("SCREEN[" + st.id + "]"), nil
			},
		}
		sess, ch := newProtoTestSession(t, "rex attach", 80, 24)
		go sess.runProto(src)

		waitOutput(t, ch, "SCREEN[block:1]")

		if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:2"}); err != nil {
			t.Fatalf("select block:2: %v", err)
		}
		select {
		case <-enteredB2:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for block:2 Replay")
		}

		// Queue block:3 while block:2's Replay is still blocked, then unblock block:2.
		if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:3"}); err != nil {
			t.Fatalf("select block:3: %v", err)
		}
		close(releaseB2)

		waitOutput(t, ch, protoSwitchReset+"SCREEN[block:3]")
		got := ch.output()
		if strings.Contains(got, muxer.RexAttachNotice) {
			t.Errorf("aborted block:2 Replay must not emit fallback notice: %q", got)
		}
		if strings.Contains(got, "SCREEN[block:2]") {
			t.Errorf("aborted block:2 Replay must not emit stale screen: %q", got)
		}

		hangupAndWait(t, sess)
	})

	t.Run("reset_modes_disable_synchronized_output", func(t *testing.T) {
		t.Parallel()
		const disableSyncOutput = "\x1b[?2026l"
		if !strings.Contains(protoResetModes, disableSyncOutput) {
			t.Errorf("protoResetModes missing %q: %q", disableSyncOutput, protoResetModes)
		}
		if !strings.Contains(protoAttachReset, disableSyncOutput) {
			t.Errorf("protoAttachReset missing %q: %q", disableSyncOutput, protoAttachReset)
		}
		if !strings.Contains(protoSwitchReset, disableSyncOutput) {
			t.Errorf("protoSwitchReset missing %q: %q", disableSyncOutput, protoSwitchReset)
		}
	})
}

// TestRunProtoRetargetsOnNewTab verifies that tabAction("new") for rex updates
// selectedUnit to the created block ID, resets and retargets the live
// muxer.ProtoStream onto the new block, and avoids a spurious restart when the
// response carries no block ID.
func TestRunProtoRetargetsOnNewTab(t *testing.T) {
	fs := muxertest.NewFakeRexServer(t)
	t.Cleanup(muxer.Close)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:demo",
		Label:     "demo",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "shell"}},
	})
	fs.SetNewBlockIDs("block:new", "")
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	src := &fakeProtoSource{onReplay: screenReplay}
	sess, ch := newProtoTestSession(t, "rex attach -s session:demo", 80, 24)
	t.Cleanup(func() { hangupAndWait(t, sess) })
	go sess.runProto(src)

	waitOutput(t, ch, protoAttachReset+"SCREEN[block:1]")

	// Creating a new tab should update selectedUnit and retarget runProto.
	if err := sess.tabAction(muxer.TabRequest{Action: "new"}); err != nil {
		t.Fatalf("tabAction new: %v", err)
	}
	waitOutput(t, ch, protoSwitchReset+"SCREEN[block:new]")

	if selected := sessionSelectedUnit(sess); selected != "block:new" {
		t.Errorf("selectedUnit = %q, want %q", selected, "block:new")
	}

	ch.feedInput("hi")
	waitOutput(t, ch, "[block:new]hi")

	st1 := src.stream("block:1")
	stNew := src.stream("block:new")
	if !st1.isClosed() {
		t.Error("block:1 stream was not closed on new-tab retarget")
	}

	// When rex output lacks a block ID, NewTab falls back to q.unit and must
	// not tear down the active stream.
	if err := sess.tabAction(muxer.TabRequest{Action: "new"}); err != nil {
		t.Fatalf("tabAction new (empty id): %v", err)
	}
	if selected := sessionSelectedUnit(sess); selected != "block:new" {
		t.Errorf("selectedUnit after fallback = %q, want %q", selected, "block:new")
	}
	if stNew.isClosed() {
		t.Error("active stream was spuriously closed when new tab returned no block ID")
	}
}

// TestRunProtoRetargetsOnActiveClose covers the close-tab lifecycle for rex:
// initial attach records the resolved unit ID; closing the active tab keeps
// the SSH session alive and retargets onto the surviving neighbour even when
// the dying block's stream hits EOF before `rex block close` exits; closing an
// unrelated tab leaves the active stream untouched; a spontaneous block EOF
// (e.g. `exit` in the shell) falls back to a surviving block; and closing the
// last remaining tab ends the session cleanly.
func TestRunProtoRetargetsOnActiveClose(t *testing.T) {
	t.Run("active_close_retargets_when_stream_eofs_mid_close", func(t *testing.T) {
		fs := muxertest.NewFakeRexServer(t)
		t.Cleanup(muxer.Close)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:demo",
			Label:     "demo",
			Blocks: []*muxertest.FakeRexBlock{
				{BlockID: "block:1"},
				{BlockID: "block:2"},
				{BlockID: "block:3"},
			},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		src := &fakeProtoSource{onReplay: screenReplay}

		// Simulate the real rex race: block.close terminates block:1's data
		// stream BEFORE the RPC response returns.
		fs.SetRPCHook(func(_, method string, payload map[string]any) (bool, any, any) {
			if method == "block.close" {
				closedID, _ := payload["block_id"].(string)
				st := src.stream(closedID)
				if st != nil {
					_ = st.pw.Close()
					// Wait until runProto observes EOF and closes st before
					// returning the RPC reply, deterministically exercising the
					// EOF-before-RPC-response ordering.
					ticker := time.NewTicker(time.Millisecond)
					defer ticker.Stop()
					timer := time.NewTimer(500 * time.Millisecond)
					defer timer.Stop()
					for !st.isClosed() {
						select {
						case <-ticker.C:
						case <-timer.C:
							return false, nil, nil
						}
					}
				}
			}
			return false, nil, nil
		})

		sess, ch := newProtoTestSession(t, "rex attach -s session:demo", 80, 24)
		t.Cleanup(func() { hangupAndWait(t, sess) })
		go sess.runProto(src)

		// Initial attach (with empty selectedUnit) records block:1 via ProtoUnit.
		waitOutput(t, ch, protoAttachReset+"SCREEN[block:1]")
		if initialSelected := sessionSelectedUnit(sess); initialSelected != "block:1" {
			t.Fatalf("initial selectedUnit = %q, want %q", initialSelected, "block:1")
		}

		// Close active block:1 while block:2 and block:3 remain.
		if err := sess.tabAction(muxer.TabRequest{Action: "close", ID: "block:1"}); err != nil {
			t.Fatalf("tabAction close block:1: %v", err)
		}
		waitOutput(t, ch, protoSwitchReset+"SCREEN[block:2]")

		select {
		case <-sess.done:
			t.Fatal("session dropped when closing active tab while other tabs remained")
		default:
		}

		if selected := sessionSelectedUnit(sess); selected != "block:2" {
			t.Errorf("selectedUnit after active close = %q, want %q", selected, "block:2")
		}

		// Verify live I/O now flows on block:2.
		ch.feedInput("ok")
		waitOutput(t, ch, "[block:2]ok")

		// Closing unrelated block:3 preserves block:2 and does not close its stream.
		st2 := src.stream("block:2")
		if err := sess.tabAction(muxer.TabRequest{Action: "close", ID: "block:3"}); err != nil {
			t.Fatalf("tabAction close block:3: %v", err)
		}
		if selected := sessionSelectedUnit(sess); selected != "block:2" {
			t.Errorf("selectedUnit after unrelated close = %q, want %q", selected, "block:2")
		}
		if st2.isClosed() {
			t.Error("unrelated close closed active block:2 stream")
		}
	})

	t.Run("spontaneous_eof_falls_back_to_surviving_block", func(t *testing.T) {
		var blocks []string
		blocks = []string{"block:1", "block:2"}
		src := &fakeProtoSource{
			onReplay: screenReplay,
			onFallback: func(closedUnit string) string {
				for _, b := range blocks {
					if b != closedUnit {
						return b
					}
				}
				return ""
			},
		}

		sess, ch := newProtoTestSession(t, "rex attach -s session:demo", 80, 24)
		t.Cleanup(func() { hangupAndWait(t, sess) })
		go sess.runProto(src)

		waitOutput(t, ch, protoAttachReset+"SCREEN[block:1]")

		// Close block:1's write side so Read returns io.EOF (matching a real
		// rex block closing after `exit` in the shell).
		_ = src.stream("block:1").pw.Close()

		waitOutput(t, ch, protoSwitchReset+"SCREEN[block:2]")
		select {
		case <-sess.done:
			t.Fatal("session dropped on spontaneous EOF while block:2 remained")
		default:
		}
		if selected := sessionSelectedUnit(sess); selected != "block:2" {
			t.Errorf("selectedUnit after spontaneous EOF = %q, want %q", selected, "block:2")
		}

		// Now block:2 is the last block; closing it ends the session cleanly.
		blocks = nil
		_ = src.stream("block:2").pw.Close()

		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after last block exited")
		}
	})
}

// TestSessionRunProtoFocusLifecycle verifies that session.focus() before
// runProto opens the stream applies Resize -> Focus -> Replay on open, that tab
// switches while focused also focus the new stream, and that tab switches after
// blur do not focus the new stream.
func TestSessionRunProtoFocusLifecycle(t *testing.T) {
	t.Parallel()
	src := &fakeProtoSource{onReplay: screenReplay}
	sess, ch := newProtoTestSession(t, "rex attach", 80, 24)
	t.Cleanup(func() { hangupAndWait(t, sess) })

	// 1. focus() called BEFORE runProto opens the stream.
	if err := sess.focus(); err != nil {
		t.Fatalf("pre-open focus(): %v", err)
	}
	go sess.runProto(src)

	waitOutput(t, ch, protoAttachReset+"SCREEN[block:1]")
	events1, focus1, _ := src.stream("block:1").snapshotEvents()
	wantEvents1 := []string{"resize", "focus", "replay"}
	if strings.Join(events1, ",") != strings.Join(wantEvents1, ",") || focus1 != 1 {
		t.Fatalf("block:1 events=%v focusCount=%d, want %v (focusCount=1)", events1, focus1, wantEvents1)
	}

	// 2. Tab switch while focused applies Resize -> Focus -> Replay on block:2.
	if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:2"}); err != nil {
		t.Fatalf("tabAction select block:2: %v", err)
	}
	waitOutput(t, ch, protoSwitchReset+"SCREEN[block:2]")
	st2 := src.stream("block:2")
	events2, focus2, _ := st2.snapshotEvents()
	if strings.Join(events2, ",") != strings.Join(wantEvents1, ",") || focus2 != 1 {
		t.Fatalf("block:2 events=%v focusCount=%d, want %v (focusCount=1)", events2, focus2, wantEvents1)
	}

	// 3. After blur(), a subsequent tab switch must NOT call Focus() on block:3.
	if err := sess.blur(); err != nil {
		t.Fatalf("blur(): %v", err)
	}
	_, _, blur2 := st2.snapshotEvents()
	if blur2 != 1 {
		t.Fatalf("block:2 blurCount = %d, want 1", blur2)
	}

	if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:3"}); err != nil {
		t.Fatalf("tabAction select block:3: %v", err)
	}
	waitOutput(t, ch, protoSwitchReset+"SCREEN[block:3]")
	events3, focus3, _ := src.stream("block:3").snapshotEvents()
	wantEvents3 := []string{"resize", "replay"}
	if strings.Join(events3, ",") != strings.Join(wantEvents3, ",") || focus3 != 0 {
		t.Fatalf("block:3 events=%v focusCount=%d, want %v (focusCount=0)", events3, focus3, wantEvents3)
	}
}

// TestSessionRunProtoBlurDuringInitialResizePreventsFocus verifies that
// session.blur() landing while runProto is inside initial Resize prevents
// runProto from calling Focus() after Blur().
func TestSessionRunProtoBlurDuringInitialResizePreventsFocus(t *testing.T) {
	t.Parallel()
	resizeEntered := make(chan struct{})
	resizeRelease := make(chan struct{})
	var resizeOnce sync.Once
	st := newFakeProtoStream("block:1")
	st.onReplay = screenReplay
	st.onResize = func(uint16, uint16) error {
		resizeOnce.Do(func() {
			close(resizeEntered)
			<-resizeRelease
		})
		return nil
	}
	src := &fakeProtoSource{fixedStream: st}
	sess, ch := newProtoTestSession(t, "rex attach", 80, 24)
	t.Cleanup(func() { hangupAndWait(t, sess) })

	if err := sess.focus(); err != nil {
		t.Fatalf("pre-open focus(): %v", err)
	}
	go sess.runProto(src)

	select {
	case <-resizeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runProto to enter initial Resize")
	}

	// Blur while runProto is blocked in initial Resize, then let Resize finish.
	if err := sess.blur(); err != nil {
		t.Fatalf("blur() during Resize: %v", err)
	}
	close(resizeRelease)

	waitOutput(t, ch, protoAttachReset+"SCREEN[block:1]")
	events, focusCount, blurCount := st.snapshotEvents()
	if focusCount != 0 {
		t.Fatalf("focusCount = %d (events=%v), want 0 after blur during initial Resize", focusCount, events)
	}
	if blurCount != 1 {
		t.Fatalf("blurCount = %d (events=%v), want 1", blurCount, events)
	}
}

// TestRunProtoRexAttachNoticeEmittedOnce verifies that when rex VT replay fails
// on initial attach and on subsequent tab retargets, the fallback attach notice
// is emitted at most once per SSH session rather than stacking on every switch.
func TestRunProtoRexAttachNoticeEmittedOnce(t *testing.T) {
	fs := muxertest.NewFakeRexServer(t)
	t.Cleanup(muxer.Close)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:demo",
		Label:     "demo",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:1", Label: "shell-1"},
			{BlockID: "block:2", Label: "shell-2"},
		},
	})
	fs.SetRPCHook(func(_ string, method string, _ map[string]any) (bool, any, any) {
		if method == "com.superlogical.terminal.format" {
			return true, nil, map[string]any{"code": "unsupported", "message": "format unavailable"}
		}
		return false, nil, nil
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	sess, ch := newProtoTestSession(t, "rex attach -s session:demo", 80, 24)
	sess.selectedUnit = "block:1"
	t.Cleanup(func() { hangupAndWait(t, sess) })
	src := sess.protoSource()
	if src == nil {
		t.Fatal("session.protoSource() = nil for rex attach")
	}
	go sess.runProto(src)

	waitOutput(t, ch, protoAttachReset+muxer.RexAttachNotice)

	if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:2"}); err != nil {
		t.Fatalf("tabAction select block:2: %v", err)
	}
	eventually(t, 2*time.Second, "first switch reset", func() bool {
		return strings.Count(ch.output(), protoSwitchReset) >= 1
	})

	if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:1"}); err != nil {
		t.Fatalf("tabAction select block:1: %v", err)
	}
	eventually(t, 2*time.Second, "second switch reset", func() bool {
		return strings.Count(ch.output(), protoSwitchReset) >= 2
	})

	out := ch.output()
	if got := strings.Count(out, muxer.RexAttachNotice); got != 1 {
		t.Fatalf("attach notice count = %d, want 1; output = %q", got, out)
	}
	if got := strings.Count(out, "[tunn.sh]"); got != 1 {
		t.Fatalf("[tunn.sh] notice count = %d, want 1; output = %q", got, out)
	}
}

// TestRunProtoInputBufferedAcrossRetarget verifies that client keystrokes read
// from the SSH channel while runProto is switching streams (s.proto == nil or
// switchCh non-empty) wait for the new stream instead of being silently dropped,
// and that hangup unblocks a waiting stdin reader cleanly.
func TestRunProtoInputBufferedAcrossRetarget(t *testing.T) {
	t.Parallel()

	t.Run("delivers_to_new_stream_after_retarget", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		src := &fakeProtoSource{
			onSource: func(ctx context.Context, _ muxer.Query, id string) error {
				if id == "block:2" {
					once.Do(func() {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
						}
					})
					return ctx.Err()
				}
				return nil
			},
		}
		sess, ch := newProtoTestSession(t, "rex attach", 80, 24)
		t.Cleanup(func() { hangupAndWait(t, sess) })
		go sess.runProto(src)

		// Initial input can arrive right away and must land on block:1.
		ch.feedInput("one")
		waitOutput(t, ch, "[block:1]one")

		// Retarget to block:2; Source("block:2") blocks until release is closed.
		if err := sess.tabAction(muxer.TabRequest{Action: "select", ID: "block:2"}); err != nil {
			t.Fatalf("tabAction select block:2: %v", err)
		}
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for runProto to enter Source(block:2)")
		}

		// feedInput writes to an unbuffered io.Pipe, so returning proves the
		// stdin reader goroutine read the bytes while s.proto == nil.
		ch.feedInput("during-switch")

		// Unblock block:2 and verify the buffered keystrokes land on block:2.
		close(release)
		waitOutput(t, ch, "[block:2]during-switch")

		st1 := src.stream("block:1")
		st1.mu.Lock()
		writes1 := append([]string(nil), st1.writes...)
		st1.mu.Unlock()
		for _, w := range writes1 {
			if strings.Contains(w, "during-switch") {
				t.Fatalf("block:1 unexpectedly received retarget input: %q", w)
			}
		}
	})

	t.Run("hangup_unblocks_waiting_stdin_reader", func(t *testing.T) {
		t.Parallel()
		src, entered, _ := newCtxBlockingProtoSource()
		sess, ch := newProtoTestSession(t, "rex attach", 80, 24)
		go sess.runProto(src)

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for runProto to enter Source")
		}

		// Feed input so the reader goroutine blocks on inputCond.Wait().
		ch.feedInput("queued-before-hangup")

		hangupAndWait(t, sess)
	})
}
