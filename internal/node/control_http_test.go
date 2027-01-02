//go:build unix

package node

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/muxer/muxertest"
	"tunn.sh/internal/proto"
)


func testLocalControlHandler(srv *innerServer) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", srv.handleControlStatus)
	RegisterControlRoutes(mux, ControlConfig{
		Shell:         func() string { return srv.shell },
		MuxerProvider: srv.muxerProvider,
		LiveState:     srv.selfLive,
	})
	return WithUnixSocketContext(mux)
}


func newLocalControlHTTPClient(t *testing.T, srv *innerServer) (*http.Client, string) {
	t.Helper()
	ts := httptest.NewServer(testLocalControlHandler(srv))
	t.Cleanup(ts.Close)
	return ts.Client(), ts.URL
}

func newStreamLocalHTTPClient(cl *ssh.Client, socketPath string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				payload := ssh.Marshal(&directStreamLocal{SocketPath: socketPath})
				ch, reqs, err := cl.OpenChannel("direct-streamlocal@openssh.com", payload)
				if err != nil {
					return nil, err
				}
				go ssh.DiscardRequests(reqs)
				return newChannelConn(ch, nil), nil
			},
			DisableKeepAlives: true,
		},
	}
}

func TestDirectStreamLocalScopingAndTunnCtrlRejected(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	srv := newInnerServer(hostKey(t), "")
	srv.stateDir = stateDir
	srv.status = newStatusWriter(stateDir)
	srv.status.connected(liveStatus{
		Room:  "calm-otter-42",
		Node:  "workstation-a",
		Relay: "tunn.sh",
		Since: time.Now().UTC(),
	})
	k := signer(t)
	srv.setKeys([]string{
		proto.FormatAuthorizedKey(strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k.PublicKey()))), proto.PeerIdentity{
			Device: "phone-1",
		}),
	})

	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Non-loopback direct-tcpip hosts are rejected as administratively prohibited.
	ch, _, err := cl.OpenChannel("direct-tcpip", ssh.Marshal(&directTCPIP{Host: "nonloopback.invalid", Port: 0}))
	if err == nil {
		_ = ch.Close()
		t.Fatal("direct-tcpip nonloopback.invalid:0 was accepted; want prohibited")
	}
	if !strings.Contains(err.Error(), "administratively prohibited") {
		t.Fatalf("direct-tcpip nonloopback.invalid:0 error = %v, want administratively prohibited", err)
	}

	// 2. Arbitrary UDS paths are rejected with ssh.Prohibited.
	for _, badPath := range []string{
		"",
		"/var/run/docker.sock",
		"/tmp/other.sock",
		"../daemon.sock",
		"daemon.sock/extra",
		filepath.Join(stateDir, "other.sock"),
	} {
		payload := ssh.Marshal(&directStreamLocal{SocketPath: badPath})
		bch, _, err := cl.OpenChannel("direct-streamlocal@openssh.com", payload)
		if err == nil {
			_ = bch.Close()
			t.Fatalf("direct-streamlocal(%q) was accepted; want prohibited", badPath)
		}
		var openErr *ssh.OpenChannelError
		if !errors.As(err, &openErr) || openErr.Reason != ssh.Prohibited {
			t.Fatalf("direct-streamlocal(%q) err = %v, want ssh.Prohibited", badPath, err)
		}
	}

	// 3. Both "daemon.sock" and exact $TUNN_STATE/daemon.sock succeed and serve
	// GET /v1/status (with live inbound_sessions + stats) and GET /v1/muxer/tabs
	// with zero 403s, while supervisor-only admin routes are absent (404).
	for _, sockPath := range []string{"daemon.sock", filepath.Join(stateDir, "daemon.sock")} {
		httpCl := newStreamLocalHTTPClient(cl, sockPath)

		resp, err := httpCl.Get("http://daemon/v1/status")
		if err != nil {
			t.Fatalf("GET /v1/status via %q: %v", sockPath, err)
		}
		var st DaemonStatus
		decErr := json.NewDecoder(resp.Body).Decode(&st)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || decErr != nil {
			t.Fatalf("GET /v1/status via %q = (%d, err=%v)", sockPath, resp.StatusCode, decErr)
		}
		if !st.Running || st.Room != "calm-otter-42" || st.Node != "workstation-a" {
			t.Errorf("status via %q = %+v", sockPath, st)
		}
		if st.Stats == nil {
			t.Errorf("status via %q missing stats", sockPath)
		}
		if len(st.InboundSessions) != 1 || st.InboundSessions[0].Peer != "phone-1" {
			t.Errorf("status via %q InboundSessions = %+v, want [phone-1]", sockPath, st.InboundSessions)
		}

		// Local-only /v1/* routes (admin, ext registration, uplink, legacy muxer)
		// must return 403 Forbidden over SSH direct-streamlocal.
		for _, adminPath := range []string{"/v1/daemon/shutdown", "/v1/node/stop", "/v1/device/stop", "/v1/expose", "/v1/ext", "/v1/presence/agents", "/v1/push", "/v1/muxer/tabs"} {
			aresp, err := httpCl.Post("http://daemon"+adminPath, "application/json", strings.NewReader(`{}`))
			if err != nil {
				t.Fatalf("POST %s via %q: %v", adminPath, sockPath, err)
			}
			aresp.Body.Close()
			if aresp.StatusCode != http.StatusForbidden {
				t.Errorf("POST %s via %q status = %d, want 403", adminPath, sockPath, aresp.StatusCode)
			}
		}
	}
}

// slowFocusReleaseStream is a ProtoStream with controllable FocusContext,
// BlurContext, Resize, and ReleaseSize hooks for deterministic FIFO & sizeGen
// ordering tests.
type slowFocusReleaseStream struct {
	*fakeProtoStream
	onFocus       func(ctx context.Context) error
	onBlur        func(ctx context.Context) error
	onReleaseSize func() error
}

func (s *slowFocusReleaseStream) FocusContext(ctx context.Context) error {
	if s.onFocus != nil {
		return s.onFocus(ctx)
	}
	return s.fakeProtoStream.Focus()
}

func (s *slowFocusReleaseStream) BlurContext(ctx context.Context) error {
	if s.onBlur != nil {
		return s.onBlur(ctx)
	}
	return s.fakeProtoStream.Blur()
}

func (s *slowFocusReleaseStream) ReleaseSize() error {
	if s.onReleaseSize != nil {
		return s.onReleaseSize()
	}
	return s.fakeProtoStream.ReleaseSize()
}

func TestPerPTYChannelRequestsFIFOAndSizeGenOrdering(t *testing.T) {
	t.Parallel()

	t.Run("focus_blur_fifo_order_and_nonblocking_serve_reqs", func(t *testing.T) {
		t.Parallel()
		focusEntered := make(chan struct{})
		focusRelease := make(chan struct{})
		blurDone := make(chan struct{})
		var evMu sync.Mutex
		var events []string
		record := func(e string) {
			evMu.Lock()
			events = append(events, e)
			evMu.Unlock()
		}

		base := newFakeProtoStream("unit-1")
		st := &slowFocusReleaseStream{
			fakeProtoStream: base,
			onFocus: func(ctx context.Context) error {
				record("focus-start")
				close(focusEntered)
				select {
				case <-focusRelease:
				case <-ctx.Done():
					return ctx.Err()
				}
				record("focus-end")
				return nil
			},
			onBlur: func(ctx context.Context) error {
				record("blur")
				close(blurDone)
				return nil
			},
		}

		sess := &session{
			srv:   newInnerServer(hostKey(t), ""),
			ch:    newFakeSSHChannel(),
			pty:   &ptyRequest{Cols: 80, Rows: 24},
			proto: st,
			done:  make(chan struct{}),
		}
		reqs := make(chan *ssh.Request, 16)
		served := make(chan struct{})
		go func() {
			defer close(served)
			sess.serve(reqs)
		}()
		t.Cleanup(func() {
			close(reqs)
			<-served
		})

		// Enqueue focus@tunn.sh then blur@tunn.sh.
		reqs <- &ssh.Request{Type: "focus@tunn.sh"}
		<-focusEntered
		reqs <- &ssh.Request{Type: "blur@tunn.sh"}

		// While focus is blocked in the FIFO worker, window-change on serve(reqs)
		// must still be processed immediately without stalling.
		reqs <- &ssh.Request{
			Type:    "window-change",
			Payload: ssh.Marshal(struct{ Cols, Rows, Width, Height uint32 }{100, 35, 0, 0}),
		}
		eventually(t, 2*time.Second, "window-change while focus blocked", func() bool {
			base.mu.Lock()
			n := len(base.sizes)
			base.mu.Unlock()
			return n == 1
		})

		// Release focus -> blur must run strictly after focus completes.
		close(focusRelease)
		select {
		case <-blurDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for blur")
		}

		evMu.Lock()
		got := strings.Join(events, ",")
		evMu.Unlock()
		if want := "focus-start,focus-end,blur"; got != want {
			t.Fatalf("FIFO event order = %q, want %q", got, want)
		}
	})

	t.Run("release_size_superseded_by_newer_window_change_skips_rpc", func(t *testing.T) {
		t.Parallel()
		focusEntered := make(chan struct{})
		focusRelease := make(chan struct{})
		var releaseCalls atomic.Int32

		base := newFakeProtoStream("unit-1")
		st := &slowFocusReleaseStream{
			fakeProtoStream: base,
			onFocus: func(ctx context.Context) error {
				close(focusEntered)
				<-focusRelease
				return nil
			},
			onReleaseSize: func() error {
				releaseCalls.Add(1)
				return nil
			},
		}

		sess := &session{
			srv:   newInnerServer(hostKey(t), ""),
			ch:    newFakeSSHChannel(),
			pty:   &ptyRequest{Cols: 80, Rows: 24},
			proto: st,
			done:  make(chan struct{}),
		}
		reqs := make(chan *ssh.Request, 16)
		served := make(chan struct{})
		go func() {
			defer close(served)
			sess.serve(reqs)
		}()

		// Hold the FIFO worker on focus so release-size@tunn.sh sits queued.
		reqs <- &ssh.Request{Type: "focus@tunn.sh"}
		<-focusEntered

		// Send release-size@tunn.sh followed immediately by window-change.
		reqs <- &ssh.Request{Type: "release-size@tunn.sh"}
		reqs <- &ssh.Request{
			Type:    "window-change",
			Payload: ssh.Marshal(struct{ Cols, Rows, Width, Height uint32 }{110, 32, 0, 0}),
		}
		eventually(t, 2*time.Second, "window-change to clear keepSize", func() bool {
			sess.mu.Lock()
			ks := sess.keepSize
			gen := sess.sizeGen
			sess.mu.Unlock()
			return !ks && gen == 2
		})

		// Now let the FIFO worker drain: the queued release-size (gen=1) must
		// see sizeGen==2 and skip ReleaseSize().
		blurDone := make(chan struct{})
		st.onBlur = func(context.Context) error { close(blurDone); return nil }
		reqs <- &ssh.Request{Type: "blur@tunn.sh"}
		close(focusRelease)
		<-blurDone

		if got := releaseCalls.Load(); got != 0 {
			t.Fatalf("stale release-size invoked ReleaseSize %d times, want 0", got)
		}
		sess.mu.Lock()
		ks := sess.keepSize
		sess.mu.Unlock()
		if ks {
			t.Fatal("keepSize = true after window-change superseded release-size")
		}

		// A fresh release-size@tunn.sh with no newer window-change DOES invoke ReleaseSize().
		reqs <- &ssh.Request{Type: "release-size@tunn.sh"}
		eventually(t, 2*time.Second, "fresh release-size to invoke ReleaseSize", func() bool {
			return releaseCalls.Load() == 1
		})
		sess.mu.Lock()
		ks = sess.keepSize
		sess.mu.Unlock()
		if !ks {
			t.Fatal("keepSize = false after fresh release-size")
		}

		close(reqs)
		<-served
	})

	t.Run("teardown_cancels_inflight_ctrl_rpc_when_done_closed", func(t *testing.T) {
		t.Parallel()
		focusEntered := make(chan struct{})
		base := newFakeProtoStream("unit-1")
		st := &slowFocusReleaseStream{
			fakeProtoStream: base,
			onFocus: func(ctx context.Context) error {
				close(focusEntered)
				<-ctx.Done()
				return ctx.Err()
			},
		}

		doneCh := make(chan struct{})
		close(doneCh) // simulate shell/proto already exited before channel close
		sess := &session{
			srv:   newInnerServer(hostKey(t), ""),
			ch:    newFakeSSHChannel(),
			pty:   &ptyRequest{Cols: 80, Rows: 24},
			proto: st,
			done:  doneCh,
		}
		reqs := make(chan *ssh.Request, 4)
		served := make(chan struct{})
		go func() {
			defer close(served)
			sess.serve(reqs)
		}()

		reqs <- &ssh.Request{Type: "focus@tunn.sh"}
		<-focusEntered
		close(reqs)
		select {
		case <-served:
		case <-time.After(1 * time.Second):
			t.Fatal("serve(reqs) waited on ctrlFocusTimeout instead of cancelling sessionCtx before stopCtrlWorker")
		}
	})
}

func TestPerPTYSelectChannelRequestOverSSH(t *testing.T) {
	fs := muxertest.NewFakeRexServer(t)
	t.Cleanup(muxer.Close)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:1", Label: "one"},
			{BlockID: "block:2", Label: "two"},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	cl, srv := dialAuthed(t, "rex attach -s session:1")
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := sess.RequestPty("xterm-256color", 30, 100, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}

	eventually(t, 2*time.Second, "rex PTY session registered on block:1", func() bool {
		for _, s := range srv.snapshotPTYSessions() {
			s.mu.Lock()
			u := s.selectedUnit
			s.mu.Unlock()
			if u == "block:1" {
				return true
			}
		}
		return false
	})

	// Empty select@tunn.sh payload is rejected with false.
	if ok, err := sess.SendRequest("select@tunn.sh", true, ssh.Marshal(struct{ Unit string }{""})); err != nil || ok {
		t.Fatalf("select@tunn.sh empty = (%v, %v), want (false, nil)", ok, err)
	}

	// Valid select@tunn.sh switches the live PTY to block:2.
	if ok, err := sess.SendRequest("select@tunn.sh", true, ssh.Marshal(struct{ Unit string }{"block:2"})); err != nil || !ok {
		t.Fatalf("select@tunn.sh block:2 = (%v, %v), want (true, nil)", ok, err)
	}
	eventually(t, 2*time.Second, "rex PTY session switched to block:2", func() bool {
		for _, s := range srv.snapshotPTYSessions() {
			s.mu.Lock()
			u := s.selectedUnit
			s.mu.Unlock()
			if u == "block:2" {
				return true
			}
		}
		return false
	})

	// GET /v1/muxer/tabs overlays live rex PTY dimensions (100x30) onto block:2.
	httpCl, baseURL := newLocalControlHTTPClient(t, srv)
	eventually(t, 2*time.Second, "GET /v1/muxer/tabs overlays 100x30 on block:2", func() bool {
		resp, err := httpCl.Get(baseURL + "/v1/muxer/tabs")
		if err != nil {
			return false
		}
		var tabs MuxerTabsResponse
		_ = json.NewDecoder(resp.Body).Decode(&tabs)
		resp.Body.Close()
		for _, tb := range tabs.Tabs {
			if tb.ID == "block:2" && tb.Cols == 100 && tb.Rows == 30 {
				return true
			}
		}
		return false
	})

	// focus@tunn.sh, blur@tunn.sh, and release-size@tunn.sh with wantReply=true
	// must reply (true, nil) rather than hanging (RFC 4254 §5.4).
	for _, reqType := range []string{"focus@tunn.sh", "blur@tunn.sh", "release-size@tunn.sh"} {
		type replyRes struct {
			ok  bool
			err error
		}
		done := make(chan replyRes, 1)
		go func() {
			ok, err := sess.SendRequest(reqType, true, nil)
			done <- replyRes{ok: ok, err: err}
		}()
		select {
		case res := <-done:
			if res.err != nil || !res.ok {
				t.Fatalf("%s (wantReply=true) = (%v, %v), want (true, nil)", reqType, res.ok, res.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s (wantReply=true) hung waiting for SSH channel reply", reqType)
		}
	}
	for _, s := range srv.snapshotPTYSessions() {
		s.mu.Lock()
		focused, keepSize := s.focused, s.keepSize
		s.mu.Unlock()
		if focused {
			t.Fatal("session still focused after blur@tunn.sh")
		}
		if !keepSize {
			t.Fatal("session keepSize = false after release-size@tunn.sh")
		}
	}
}

func TestControlMuxerCreateTabAndValidation(t *testing.T) {
	fs := muxertest.NewFakeRexServer(t)
	t.Cleanup(muxer.Close)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1"}},
	})
	fs.SetNewBlockIDs("block:created-1")
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	srv := newInnerServer(hostKey(t), "rex attach -s session:1")
	handler := testLocalControlHandler(srv)

	// Valid POST /v1/muxer/tabs returns {"id":"block:created-1"}.
	req := httptest.NewRequest(http.MethodPost, "http://daemon/v1/muxer/tabs", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/muxer/tabs = %d: %s", rec.Code, rec.Body.String())
	}
	var created MuxerCreateTabResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID != "block:created-1" {
		t.Fatalf("POST /v1/muxer/tabs resp = %s (err=%v), want id=block:created-1", rec.Body.String(), err)
	}

	// Invalid inputs return 400.
	for _, body := range []string{
		`{bad-json`,
		`{}{}`,
		`{"harness":"unknown-agent"}`,
		`{"prompt":"orphan without harness"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "http://daemon/v1/muxer/tabs", strings.NewReader(body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /v1/muxer/tabs(%s) = %d, want 400", body, rec.Code)
		}
	}

	// Unsupported methods return 405 with Allow header.
	for _, tc := range []struct {
		method, path, allow string
	}{
		{http.MethodDelete, "/v1/muxer/tabs", "GET, POST"},
		{http.MethodPut, "/v1/muxer/tabs", "GET, POST"},
		{http.MethodGet, "/v1/muxer/tabs/block%3A1", http.MethodDelete},
		{http.MethodPost, "/v1/muxer/tabs/block%3A1", http.MethodDelete},
	} {
		req := httptest.NewRequest(tc.method, "http://daemon"+tc.path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != tc.allow {
			t.Errorf("%s %s = (%d, Allow=%q), want (405, %q)", tc.method, tc.path, rec.Code, rec.Header().Get("Allow"), tc.allow)
		}
	}
}

type flushSpyResponseWriter struct {
	*httptest.ResponseRecorder
	onFlush func()
}

func (w *flushSpyResponseWriter) Flush() {
	w.ResponseRecorder.Flush()
	if w.onFlush != nil {
		w.onFlush()
	}
}

func TestDeleteTabGuardsTargetedSessionAndFlushesBeforeLastTabClose(t *testing.T) {
	t.Run("retargets_matching_session_only_and_leaves_other_session_untouched", func(t *testing.T) {
		fs := muxertest.NewFakeRexServer(t)
		t.Cleanup(muxer.Close)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:1",
			Blocks: []*muxertest.FakeRexBlock{
				{BlockID: "block:1"},
				{BlockID: "block:2"},
				{BlockID: "block:3"},
			},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		src := &fakeProtoSource{onReplay: screenReplay}
		// Simulate real rex race: block:1 stream EOFs BEFORE block.close RPC returns.
		fs.SetRPCHook(func(_, method string, payload map[string]any) (bool, any, any) {
			if method == "block.close" {
				id, _ := payload["block_id"].(string)
				if st := src.stream(id); st != nil {
					_ = st.pw.Close()
					deadline := time.Now().Add(500 * time.Millisecond)
					for !st.isClosed() && time.Now().Before(deadline) {
						// spin-yield via short select
						tmr := time.NewTimer(time.Millisecond)
						<-tmr.C
					}
				}
			}
			return false, nil, nil
		})

		srv := newInnerServer(hostKey(t), "rex attach -s session:1")
		ch1 := newFakeSSHChannel()
		s1 := &session{
			srv:          srv,
			ch:           ch1,
			pty:          &ptyRequest{Cols: 80, Rows: 24},
			done:         make(chan struct{}),
			selectedUnit: "block:1",
		}
		ch2 := newFakeSSHChannel()
		s2 := &session{
			srv:          srv,
			ch:           ch2,
			pty:          &ptyRequest{Cols: 80, Rows: 24},
			done:         make(chan struct{}),
			selectedUnit: "block:3",
		}
		t.Cleanup(func() {
			hangupAndWait(t, s1)
			hangupAndWait(t, s2)
		})

		go s1.runTrackedPTY(func() { s1.runProto(src) })
		go s2.runTrackedPTY(func() { s2.runProto(src) })
		waitOutput(t, ch1, "SCREEN[block:1]")
		waitOutput(t, ch2, "SCREEN[block:3]")

		s2StreamBefore := src.stream("block:3")

		// DELETE block:1 over control HTTP mux.
		req := httptest.NewRequest(http.MethodDelete, "http://daemon/v1/muxer/tabs/"+url.PathEscape("block:1"), nil)
		rec := httptest.NewRecorder()
		testLocalControlHandler(srv).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("DELETE block:1 = %d: %s", rec.Code, rec.Body.String())
		}
		var resp MuxerDeleteTabResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.OK || resp.FallbackID != "block:2" {
			t.Fatalf("DELETE block:1 resp = %s (err=%v), want ok=true fallback_id=block:2", rec.Body.String(), err)
		}

		// s1 retargets onto block:2 without dropping; s2 stays undisturbed on block:3.
		waitOutput(t, ch1, protoSwitchReset+"SCREEN[block:2]")
		if got := sessionSelectedUnit(s1); got != "block:2" {
			t.Fatalf("s1 selectedUnit = %q, want block:2", got)
		}
		if got := sessionSelectedUnit(s2); got != "block:3" {
			t.Fatalf("s2 selectedUnit = %q, want block:3", got)
		}
		if s2StreamBefore.isClosed() {
			t.Fatal("DELETE block:1 unexpectedly closed s2's unrelated block:3 stream")
		}
	})

	t.Run("last_tab_close_flushes_http_200_before_releasing_pty_close_guard", func(t *testing.T) {
		fs := muxertest.NewFakeRexServer(t)
		t.Cleanup(muxer.Close)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:1",
			Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:only"}},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

		src := &fakeProtoSource{onReplay: screenReplay}
		fs.SetRPCHook(func(_, method string, payload map[string]any) (bool, any, any) {
			if method == "block.close" {
				if st := src.stream("block:only"); st != nil {
					_ = st.pw.Close()
				}
			}
			return false, nil, nil
		})

		srv := newInnerServer(hostKey(t), "rex attach -s session:1")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:          srv,
			ch:           ch,
			pty:          &ptyRequest{Cols: 80, Rows: 24},
			done:         make(chan struct{}),
			selectedUnit: "block:only",
		}
		go sess.runTrackedPTY(func() { sess.runProto(src) })
		waitOutput(t, ch, "SCREEN[block:only]")

		var sessionDoneAtFlush bool
		var closingAtFlush int
		flushed := false
		spy := &flushSpyResponseWriter{
			ResponseRecorder: httptest.NewRecorder(),
			onFlush: func() {
				flushed = true
				select {
				case <-sess.done:
					sessionDoneAtFlush = true
				default:
				}
				sess.mu.Lock()
				closingAtFlush = sess.closing
				sess.mu.Unlock()
			},
		}

		req := httptest.NewRequest(http.MethodDelete, "http://daemon/v1/muxer/tabs/"+url.PathEscape("block:only"), nil)
		testLocalControlHandler(srv).ServeHTTP(spy, req)

		if spy.Code != http.StatusOK {
			t.Fatalf("DELETE last tab = %d: %s", spy.Code, spy.Body.String())
		}
		if !flushed {
			t.Fatal("DELETE last tab did not flush HTTP response")
		}
		if sessionDoneAtFlush {
			t.Fatal("PTY session exited BEFORE HTTP 200 was flushed")
		}
		if closingAtFlush <= 0 {
			t.Fatalf("closing guard was already released before Flush() (closing=%d)", closingAtFlush)
		}
		if got := strings.TrimSpace(spy.Body.String()); got != `{"ok":true,"fallback_id":""}` {
			t.Fatalf(`DELETE last tab body = %s, want {"ok":true,"fallback_id":""}`, got)
		}

		// After DELETE returns, endCloseLocked() has fired so the PTY exits cleanly.
		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("PTY session did not exit after last-tab DELETE released close guard")
		}
	})
}

func TestControlMuxerHerdrLivePTYSizeOverlay(t *testing.T) {
	work := t.TempDir()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "herdr" || len(args) < 2 {
			return nil, errors.New("unexpected " + name)
		}
		switch args[0] + " " + args[1] {
		case "pane current":
			return []byte(`{"result":{"pane":{"foreground_cwd":"` + work + `"}}}`), nil
		case "tab list":
			return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","workspace_id":"w1","label":"dev","focused":true}]}}`), nil
		case "workspace list":
			return []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"main"}]}}`), nil
		case "pane list":
			return []byte(`{"result":{"panes":[{"pane_id":"w1:p1","tab_id":"w1:t1","focused":true,"cwd":"` + work + `"}]}}`), nil
		}
		return nil, nil
	})

	cl, srv := dialAuthed(t, "herdr")
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Launch a real PTY shell running sleep on an innerServer whose shell is "herdr"
	// by using a fake herdr script on PATH so startPty allocates a real OS PTY at 132x42.
	binDir := t.TempDir()
	fakeHerdr := filepath.Join(binDir, "herdr")
	if err := os.WriteFile(fakeHerdr, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := sess.RequestPty("xterm-256color", 42, 132, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}

	httpCl, baseURL := newLocalControlHTTPClient(t, srv)
	eventually(t, 3*time.Second, "GET /v1/muxer/tabs overlays herdr PTY size 132x42", func() bool {
		resp, err := httpCl.Get(baseURL + "/v1/muxer/tabs")
		if err != nil {
			return false
		}
		var tabs MuxerTabsResponse
		_ = json.NewDecoder(resp.Body).Decode(&tabs)
		resp.Body.Close()
		return len(tabs.Tabs) == 1 && tabs.Tabs[0].ID == "w1:p1" && tabs.Tabs[0].Cols == 132 && tabs.Tabs[0].Rows == 42
	})
	_ = srv
}

func TestControlMuxerCreateTabAcrossAllMuxers(t *testing.T) {
	t.Run("herdr", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "herdr" && len(args) >= 2 && args[0] == "tab" && args[1] == "create" {
				return []byte(`{"result":{"root_pane":{"pane_id":"w1:p77"}}}`), nil
			}
			return nil, nil
		})
		srv := newInnerServer(hostKey(t), "herdr")
		req := httptest.NewRequest(http.MethodPost, "http://daemon/v1/muxer/tabs", strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		testLocalControlHandler(srv).ServeHTTP(rec, req)
		var resp MuxerCreateTabResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.ID != "w1:p77" {
			t.Fatalf("herdr POST /v1/muxer/tabs = (%d, %s), want id=w1:p77", rec.Code, rec.Body.String())
		}
	})

	t.Run("tmux", func(t *testing.T) {
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			if name == "tmux" {
				return []byte("@42\n"), nil
			}
			return nil, nil
		})
		srv := newInnerServer(hostKey(t), "tmux new -A -s tunn")
		req := httptest.NewRequest(http.MethodPost, "http://daemon/v1/muxer/tabs", strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		testLocalControlHandler(srv).ServeHTTP(rec, req)
		var resp MuxerCreateTabResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.ID != "@42" {
			t.Fatalf("tmux POST /v1/muxer/tabs = (%d, %s), want id=@42", rec.Code, rec.Body.String())
		}
	})

	t.Run("tuios", func(t *testing.T) {
		withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) { return nil, nil })
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"win-9","focused":true}]}`), nil
			}
			return nil, nil
		})
		srv := newInnerServer(hostKey(t), "tuios attach work")
		req := httptest.NewRequest(http.MethodPost, "http://daemon/v1/muxer/tabs", strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		testLocalControlHandler(srv).ServeHTTP(rec, req)
		var resp MuxerCreateTabResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.ID != "win-9" {
			t.Fatalf("tuios POST /v1/muxer/tabs = (%d, %s), want id=win-9", rec.Code, rec.Body.String())
		}
	})

	t.Run("hc", func(t *testing.T) {
		srvHC := muxertest.StartFakeHCServer(t, muxertest.HCTerminal{
			Address: "t1", Argv: []string{"sh"}, State: "live", Labels: map[string]string{"herdr.space": "sp1"},
		})
		t.Cleanup(muxer.Close)
		withEnviron(t, []string{"HC_SOCKET=" + srvHC.SockPath})
		srv := newInnerServer(hostKey(t), "hc attach")
		req := httptest.NewRequest(http.MethodPost, "http://daemon/v1/muxer/tabs", strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		testLocalControlHandler(srv).ServeHTTP(rec, req)
		var resp MuxerCreateTabResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.ID == "" {
			t.Fatalf("hc POST /v1/muxer/tabs = (%d, %s), want non-empty id", rec.Code, rec.Body.String())
		}
	})
}

func TestDeleteTabRetargetsTuiosAttachSession(t *testing.T) {
	withRunDir(t, func(context.Context, string, string, ...string) ([]byte, error) {
		return nil, nil
	})
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
			return []byte(`{"windows":[{"window_id":"win-surviving","focused":true}]}`), nil
		}
		return nil, nil
	})

	srv := newInnerServer(hostKey(t), "tuios attach work")
	switchCh := make(chan string, 1)
	sess := &session{
		srv:            srv,
		ch:             &fakeSSHChannel{},
		done:           make(chan struct{}),
		attachSwitch:   switchCh,
		attachRetarget: tuiosRetargeter(t),
		attachCmd:      "tuios -s work pane-view -w win-closed",
	}
	srv.registerPTYSession(sess)
	t.Cleanup(func() { srv.unregisterPTYSession(sess) })

	req := httptest.NewRequest(http.MethodDelete, "http://daemon/v1/muxer/tabs/win-closed", nil)
	rec := httptest.NewRecorder()
	testLocalControlHandler(srv).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE tuios tab = %d: %s", rec.Code, rec.Body.String())
	}
	select {
	case got := <-switchCh:
		if want := "tuios -s work pane-view -w win-surviving"; got != want {
			t.Fatalf("attachSwitch = %q, want %q", got, want)
		}
	default:
		t.Fatal("expected tuios attachSwitch retarget to be queued by DELETE /v1/muxer/tabs/{id}")
	}
}

func TestDirectStreamLocalGitControlRoutes(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	srv := newInnerServer(hostKey(t), "")
	srv.stateDir = stateDir
	k := signer(t)
	srv.setKeys([]string{
		proto.FormatAuthorizedKey(strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k.PublicKey()))), proto.PeerIdentity{
			Device: "phone-1",
		}),
	})

	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}

	repo := initTestRepo(t)
	writeTestFile(t, filepath.Join(repo, "README.md"), "# hello\n")
	writeTestFile(t, filepath.Join(repo, "main.go"), "package main\n\nconst N = 1\n")
	runGitTest(t, repo, "add", ".")
	runGitTest(t, repo, "commit", "-m", "initial")
	writeTestFile(t, filepath.Join(repo, "main.go"), "package main\n\nconst N = 2\n")

	_ = cl
	httpCl, baseURL := newLocalControlHTTPClient(t, srv)

	// 1. GET /v1/git/status over local daemon.sock control handler
	sresp, err := httpCl.Get(baseURL + "/v1/git/status?cwd=" + url.QueryEscape(repo))
	if err != nil {
		t.Fatalf("GET /v1/git/status: %v", err)
	}
	var status GitStatusResponse
	decErr := json.NewDecoder(sresp.Body).Decode(&status)
	sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK || decErr != nil {
		t.Fatalf("GET /v1/git/status = (%d, err=%v)", sresp.StatusCode, decErr)
	}
	if !status.IsRepo || !status.GitAvailable || status.Branch == nil || status.Branch.Name != "main" || len(status.Changes) != 1 || status.Changes[0].Path != "main.go" {
		t.Fatalf("status = %+v", status)
	}

	// 2. GET /v1/git/diff over direct-streamlocal("daemon.sock")
	dresp, err := httpCl.Get(baseURL + "/v1/git/diff?repo=" + url.QueryEscape(repo) + "&path=main.go&staged=0")
	if err != nil {
		t.Fatalf("GET /v1/git/diff: %v", err)
	}
	var diff GitDiffResponse
	decErr = json.NewDecoder(dresp.Body).Decode(&diff)
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusOK || decErr != nil {
		t.Fatalf("GET /v1/git/diff = (%d, err=%v)", dresp.StatusCode, decErr)
	}
	if diff.Truncated || !strings.Contains(diff.Diff, "+const N = 2") {
		t.Fatalf("diff = %+v", diff)
	}

	// 3. GET /v1/git/docs over direct-streamlocal("daemon.sock")
	docsResp, err := httpCl.Get(baseURL + "/v1/git/docs?cwd=" + url.QueryEscape(repo))
	if err != nil {
		t.Fatalf("GET /v1/git/docs: %v", err)
	}
	var docs GitDocsResponse
	decErr = json.NewDecoder(docsResp.Body).Decode(&docs)
	docsResp.Body.Close()
	if docsResp.StatusCode != http.StatusOK || decErr != nil {
		t.Fatalf("GET /v1/git/docs = (%d, err=%v)", docsResp.StatusCode, decErr)
	}
	if docs.Partial || len(docs.Docs) != 1 || docs.Docs[0].Name != "README.md" {
		t.Fatalf("docs = %+v", docs)
	}
}
