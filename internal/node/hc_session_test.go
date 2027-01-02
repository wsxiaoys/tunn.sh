package node

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
		muxertest.HCTerminal{Address: "t1", Argv: []string{"sh"}, State: "live", Labels: map[string]string{"herdr.space": "sp1"}},
		muxertest.HCTerminal{Address: "t2", Argv: []string{"sh"}, State: "live", Labels: map[string]string{"herdr.space": "sp1"}},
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

// startStuckHCServer listens on a Unix socket, completes the framed hc hello
// and terminal.attach handshake on each accepted connection, and then stops
// reading so subsequent writes fill the kernel send buffer and block.
func startStuckHCServer(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("herdr-core Unix domain socket server requires Unix")
	}
	dir, err := os.MkdirTemp("/tmp", "hc-stuck-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "hc.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		_ = ln.Close()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				if _, err := br.ReadBytes('\n'); err != nil {
					return
				}
				_, _ = c.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"generation":1,"version":"test","framed":true,"features":["size_control"]}}` + "\n"))
				// Read the framed terminal.attach RPC on channel 0.
				var hdr [9]byte
				if _, err := io.ReadFull(br, hdr[:]); err != nil {
					return
				}
				length := binary.LittleEndian.Uint32(hdr[5:9])
				payload := make([]byte, length)
				if _, err := io.ReadFull(br, payload); err != nil {
					return
				}
				var req struct {
					ID json.RawMessage `json:"id"`
				}
				_ = json.Unmarshal(payload, &req)
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"channel":      1,
						"size_control": true,
						"terminal":     map[string]any{"address": "t1", "cols": 80, "rows": 24},
					},
				})
				var outHdr [9]byte
				binary.LittleEndian.PutUint32(outHdr[0:4], 0)
				outHdr[4] = 0
				binary.LittleEndian.PutUint32(outHdr[5:9], uint32(len(resp)))
				_, _ = c.Write(append(outHdr[:], resp...))
				// Stop reading while keeping the socket open until test cleanup.
				<-stop
			}(conn)
		}
	}()
	return sock
}

// TestHCSessionFocusBlurTimeoutReleasesFocusMu verifies that a stuck hcStream
// (socket send buffer full, peer not reading) does not wedge session.focus() or
// session.blur() past ctrlFocusTimeout and releases focusMu on return.
func TestHCSessionFocusBlurTimeoutReleasesFocusMu(t *testing.T) {
	origTimeout := ctrlFocusTimeout
	ctrlFocusTimeout = 50 * time.Millisecond
	t.Cleanup(func() { ctrlFocusTimeout = origTimeout })

	sock := startStuckHCServer(t)
	t.Cleanup(muxer.Close)
	withEnviron(t, []string{"HC_SOCKET=" + sock})

	openStuck := func() (muxer.ProtoStream, <-chan error) {
		q := muxer.Query{Shell: "hc attach", Cols: 80, Rows: 24}
		m := muxer.Active(context.Background(), q)
		src, ok := m.(muxer.ProtoSource)
		if !ok {
			t.Fatalf("muxer.Active returned %T, want ProtoSource", m)
		}
		ps, err := src.Source(context.Background(), q, "t1")
		if err != nil {
			t.Fatalf("Source: %v", err)
		}
		t.Cleanup(func() { _ = ps.Close() })
		if _, ok := ps.(muxer.ProtoContextFocuser); !ok {
			t.Fatalf("hc stream %T does not implement muxer.ProtoContextFocuser", ps)
		}
		// Fill the Unix socket send buffer until Write blocks.
		chunk := make([]byte, 32*1024)
		progress := make(chan struct{}, 1)
		writeDone := make(chan error, 1)
		go func() {
			for {
				if _, err := ps.Write(chunk); err != nil {
					writeDone <- err
					return
				}
				select {
				case progress <- struct{}{}:
				default:
				}
			}
		}()
		// Wait until no write completes for 25ms, meaning Write is blocked on the full socket.
		idle := time.NewTimer(25 * time.Millisecond)
		defer idle.Stop()
		deadline := time.After(2 * time.Second)
	waitBlocked:
		for {
			select {
			case <-progress:
				if !idle.Stop() {
					select {
					case <-idle.C:
					default:
					}
				}
				idle.Reset(25 * time.Millisecond)
			case <-idle.C:
				break waitBlocked
			case err := <-writeDone:
				t.Fatalf("Write exited early while filling socket buffer: %v", err)
			case <-deadline:
				t.Fatal("timed out filling hc Unix socket send buffer")
			}
		}
		return ps, writeDone
	}

	for _, tc := range []struct {
		name string
		call func(*session) error
	}{
		{"focus", (*session).focus},
		{"blur", (*session).blur},
	} {
		ps, writeDone := openStuck()
		sess := &session{srv: newInnerServer(hostKey(t), ""), proto: ps}

		t0 := time.Now()
		err := tc.call(sess)
		elapsed := time.Since(t0)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("session.%s() err = %v, want context.DeadlineExceeded", tc.name, err)
		}
		if elapsed > time.Second {
			t.Fatalf("session.%s() blocked for %v, want ~%v", tc.name, elapsed, ctrlFocusTimeout)
		}
		if !sess.focusMu.TryLock() {
			t.Fatalf("session.%s() did not release focusMu", tc.name)
		}
		sess.focusMu.Unlock()
		select {
		case <-writeDone:
		case <-time.After(time.Second):
			t.Fatalf("blocked writer did not unblock after session.%s() timed out", tc.name)
		}
	}
}

func TestParseKeepSize(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in     string
		want   bool
		wantOK bool
	}{
		{"1", true, true},
		{" 1 ", true, true},
		{"true", true, true},
		{"TRUE", true, true},
		{"0", false, true},
		{"false", false, true},
		{"", false, true},
		{"   ", false, true},
		{"yes", false, false},
		{"2", false, false},
		{"invalid", false, false},
	}
	for _, tc := range cases {
		got, ok := parseKeepSize(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("parseKeepSize(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestSessionKeepSizeEnvHandling(t *testing.T) {
	t.Parallel()
	_, dialClient := startMultiAcceptSSHServer(t, "")

	t.Run("accepted_before_start_and_not_leaked_to_child_env", func(t *testing.T) {
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if err := sess.Setenv(keepSizeEnvName, "1"); err != nil {
			t.Fatalf("Setenv(%s=1) failed: %v", keepSizeEnvName, err)
		}
		checkCmd := "printf '%s' \"${TUNN_KEEP_SIZE:-unset}\""
		if runtime.GOOS == "windows" {
			checkCmd = `if ($env:TUNN_KEEP_SIZE) { Write-Output $env:TUNN_KEEP_SIZE } else { Write-Output unset }`
		}
		out, err := sess.Output(checkCmd)
		if err != nil {
			t.Fatalf("Output: %v", err)
		}
		if strings.TrimSpace(string(out)) != "unset" {
			t.Fatalf("TUNN_KEEP_SIZE leaked to child env: got %q, want %q", string(out), "unset")
		}
	})

	t.Run("invalid_value_rejected_and_rejected_after_start", func(t *testing.T) {
		client := dialClient(t)
		sess, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if err := sess.Setenv(keepSizeEnvName, "bogus"); err == nil {
			t.Fatal("expected invalid TUNN_KEEP_SIZE to be rejected")
		}
		if err := sess.Setenv(keepSizeEnvName, "1"); err != nil {
			t.Fatalf("Setenv(1): %v", err)
		}
		if err := sess.Setenv(keepSizeEnvName, "0"); err != nil {
			t.Fatalf("Setenv(0): %v", err)
		}
		sleepCmd := "sleep 5"
		if runtime.GOOS == "windows" {
			sleepCmd = "Start-Sleep -Seconds 5"
		}
		if err := sess.Start(sleepCmd); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := sess.Setenv(keepSizeEnvName, "1"); err == nil {
			t.Fatal("expected TUNN_KEEP_SIZE after start to be rejected")
		}
	})
}

func TestRunProtoKeepSizeSkipsInitialResizeAndResumesOnWindowChange(t *testing.T) {
	t.Parallel()
	st := newFakeProtoStream("unit-1")
	st.curCols, st.curRows = 180, 48
	src := &fakeProtoSource{fixedStream: st}

	ch := newFakeSSHChannel()
	defer ch.Close()
	sess := &session{
		srv:      newInnerServer(hostKey(t), ""),
		ch:       ch,
		done:     make(chan struct{}),
		pty:      &ptyRequest{Term: "xterm-256color", Cols: 120, Rows: 24},
		keepSize: true,
	}
	go sess.runProto(src)

	eventually(t, 2*time.Second, "stream to be attached to session", func() bool {
		sess.mu.Lock()
		attached := sess.proto == st
		sess.mu.Unlock()
		return attached
	})

	src.mu.Lock()
	if len(src.queries) != 1 || !src.queries[0].KeepSize {
		src.mu.Unlock()
		t.Fatalf("Source queries = %+v, want KeepSize=true", src.queries)
	}
	src.mu.Unlock()

	// Initial attach must NOT have called Resize on the stream.
	st.mu.Lock()
	if len(st.sizes) != 0 {
		st.mu.Unlock()
		t.Fatalf("unexpected initial Resize in keepSize mode: %+v", st.sizes)
	}
	st.mu.Unlock()

	// Live PTY size overlay must report Cols/Rows from ProtoSizer.
	sess.srv.registerPTYSession(sess)
	t.Cleanup(func() { sess.srv.unregisterPTYSession(sess) })
	h := &controlHandler{cfg: ControlConfig{LiveState: sess.srv.selfLive}}
	overlay := []MuxerTabResponse{{ID: "unit-1"}}
	h.overlayLiveTabSizes(overlay)
	if overlay[0].Cols != 180 || overlay[0].Rows != 48 {
		t.Fatalf("overlay geometry = %dx%d, want 180x48", overlay[0].Cols, overlay[0].Rows)
	}

	// Explicit window-change clears keepSize and forwards Resize.
	sess.resizePixels(90, 30, 0, 0)
	sess.mu.Lock()
	ks := sess.keepSize
	sess.mu.Unlock()
	if ks {
		t.Fatal("keepSize still true after explicit window-change")
	}
	st.mu.Lock()
	if len(st.sizes) != 1 || st.sizes[0] != [2]uint16{90, 30} {
		st.mu.Unlock()
		t.Fatalf("resizes after window-change = %+v, want [[90 30]]", st.sizes)
	}
	st.mu.Unlock()

	// releaseSize re-enables keepSize and calls ProtoSizeReleaser.ReleaseSize.
	if err := sess.releaseSize(); err != nil {
		t.Fatalf("releaseSize: %v", err)
	}
	sess.mu.Lock()
	ks = sess.keepSize
	sess.mu.Unlock()
	if !ks {
		t.Fatal("keepSize false after releaseSize")
	}
	st.mu.Lock()
	rc := st.releaseCount
	st.mu.Unlock()
	if rc != 1 {
		t.Fatalf("releaseCount = %d, want 1", rc)
	}

	sess.hangup()
	<-sess.done
}
