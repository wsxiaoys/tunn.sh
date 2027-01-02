package workspace

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/cmd/tunn-app/internal/muxer"
	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
	"tunn.sh/pkg/ext"
)

func encodeWindowChange(cols, rows, width, height uint32) string {
	var b [16]byte
	binary.BigEndian.PutUint32(b[0:4], cols)
	binary.BigEndian.PutUint32(b[4:8], rows)
	binary.BigEndian.PutUint32(b[8:12], width)
	binary.BigEndian.PutUint32(b[12:16], height)
	return base64.StdEncoding.EncodeToString(b[:])
}

func encodeSSHString(s string) string {
	b := make([]byte, 4+len(s))
	binary.BigEndian.PutUint32(b[0:4], uint32(len(s)))
	copy(b[4:], s)
	return base64.StdEncoding.EncodeToString(b)
}

func TestConfigLoadSaveAndKnownMuxer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "ext", "app.json")

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig missing: %v", err)
	}
	if cfg.Shell != "" {
		t.Fatalf("Shell = %q, want empty", cfg.Shell)
	}

	if err := SaveConfig(path, AppConfig{Shell: "hc"}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.Shell != "hc" {
		t.Fatalf("Shell = %q, want hc", got.Shell)
	}

	for _, tc := range []struct {
		shell string
		prog  string
		known bool
	}{
		{"hc", "hc", true},
		{"rex attach", "rex", true},
		{"tmux new -A -s main", "tmux", true},
		{"zellij attach -c main", "zellij", true},
		{"tuios attach", "tuios", true},
		{"herdr", "herdr", true},
		{"zsh", "", false},
		{"/bin/bash -l", "", false},
		{"", "", false},
	} {
		prog, _, known := IsKnownMuxerShell(tc.shell)
		if known != tc.known || prog != tc.prog {
			t.Errorf("IsKnownMuxerShell(%q) = (%q, %v), want (%q, %v)", tc.shell, prog, known, tc.prog, tc.known)
		}
	}
}

func TestStatsEndpoint(t *testing.T) {
	t.Parallel()
	srv := NewServer(Config{Shell: func() string { return "" }})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/stats", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var st SysStats
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if st.CPU < -1 || st.CPU > 100 || st.Mem < -1 || st.Mem > 100 || st.Disk < -1 || st.Disk > 100 {
		t.Fatalf("out-of-range stats: %+v", st)
	}
}

func TestTabSupportsChatUnconditionalAndMuxerCRUD(t *testing.T) {
	fakeHC := muxertest.StartFakeHCServer(t,
		muxertest.HCTerminal{
			Address: "t-shell",
			Title:   "bash",
			Argv:    []string{"bash"},
			Cwd:     "/tmp",
			State:   "live",
			Labels:  map[string]string{"herdr.space": "sp1"},
			Cols:    80,
			Rows:    24,
		},
		muxertest.HCTerminal{
			Address: "t-claude",
			Title:   "claude",
			Argv:    []string{"claude"},
			Cwd:     "/tmp",
			State:   "live",
			Labels:  map[string]string{"herdr.space": "sp1"},
			Cols:    80,
			Rows:    24,
			Status:  &muxertest.HCStatus{State: "working", App: "claude", Msg: "editing"},
		},
	)
	t.Cleanup(muxer.Close)
	t.Cleanup(muxer.WithEnvironForTest([]string{"HC_SOCKET=" + fakeHC.SockPath}))

	srv := NewServer(Config{Shell: func() string { return "hc" }})
	h := srv.Handler()

	// GET /v1/muxer/tabs emits tab.chat unconditionally (no chatPort gate).
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/muxer/tabs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/muxer/tabs = %d: %s", rec.Code, rec.Body.String())
	}
	var list MuxerTabsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode tabs: %v", err)
	}
	if list.Muxer != "hc" {
		t.Fatalf("muxer = %q, want hc", list.Muxer)
	}
	chatByID := map[string]bool{}
	for _, tb := range list.Tabs {
		chatByID[tb.ID] = tb.Chat
	}
	if !chatByID["t-claude"] {
		t.Errorf("expected tab.chat=true unconditionally for agent tab t-claude")
	}
	if chatByID["t-shell"] {
		t.Errorf("expected tab.chat=false for plain shell tab t-shell")
	}

	// POST /v1/muxer/tabs creates a tab
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, httptest.NewRequest(http.MethodPost, "/v1/muxer/tabs", strings.NewReader(`{"workspace":"sp1"}`)))
	if createRec.Code != http.StatusOK {
		t.Fatalf("POST /v1/muxer/tabs = %d: %s", createRec.Code, createRec.Body.String())
	}
	var created MuxerCreateTabResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("created = %+v, err = %v", created, err)
	}
	fakeHC.SetScreen(created.ID, "hello screen")

	// GET /v1/muxer/tabs/{id}/screen
	scrRec := httptest.NewRecorder()
	h.ServeHTTP(scrRec, httptest.NewRequest(http.MethodGet, "/v1/muxer/tabs/"+created.ID+"/screen", nil))
	if scrRec.Code != http.StatusOK {
		t.Fatalf("GET screen = %d: %s", scrRec.Code, scrRec.Body.String())
	}
	var scr MuxerScreenResponse
	if err := json.Unmarshal(scrRec.Body.Bytes(), &scr); err != nil || !strings.Contains(scr.Screen, "hello screen") {
		t.Fatalf("screen = %+v, err = %v", scr, err)
	}

	// POST /v1/muxer/tabs/{id}/input
	inRec := httptest.NewRecorder()
	h.ServeHTTP(inRec, httptest.NewRequest(http.MethodPost, "/v1/muxer/tabs/"+created.ID+"/input", strings.NewReader(`{"text":"echo hi","enter":true}`)))
	if inRec.Code != http.StatusOK {
		t.Fatalf("POST input = %d: %s", inRec.Code, inRec.Body.String())
	}

	// DELETE /v1/muxer/tabs/{id}
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/v1/muxer/tabs/"+created.ID, nil))
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE tab = %d: %s", delRec.Code, delRec.Body.String())
	}
}

type pipeRWC struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (p *pipeRWC) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeRWC) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeRWC) Close() error {
	_ = p.r.Close()
	return p.w.Close()
}

func newShellStreamPair() (*ext.ShellStream, *ext.ShellStream) {
	r1, w1 := io.Pipe()
	r2, w2 := io.Pipe()
	return ext.NewShellStream(&pipeRWC{r: r1, w: w2}, nil),
		ext.NewShellStream(&pipeRWC{r: r2, w: w1}, nil)
}

func TestHandleShellDeclinesWithoutMuxer(t *testing.T) {
	t.Parallel()
	srv := NewServer(Config{Shell: func() string { return "" }})
	calledAccept := false
	srv.HandleShell(context.Background(), ext.ShellRequest{Term: "xterm-256color", Cols: 80, Rows: 24}, func() (*ext.ShellStream, error) {
		calledAccept = true
		return nil, nil
	})
	if calledAccept {
		t.Fatal("HandleShell called accept() with no configured muxer; want 204 decline")
	}
}

func TestHandleShellProtoAttachCtrlOverlayAndDeleteCloseGuard(t *testing.T) {
	fakeHC := muxertest.StartFakeHCServer(t,
		muxertest.HCTerminal{
			Address: "t-1",
			Title:   "tab1",
			Argv:    []string{"sh"},
			Cwd:     "/tmp",
			State:   "live",
			Labels:  map[string]string{"herdr.space": "sp1"},
		},
		muxertest.HCTerminal{
			Address: "t-2",
			Title:   "tab2",
			Argv:    []string{"sh"},
			Cwd:     "/tmp",
			State:   "live",
			Labels:  map[string]string{"herdr.space": "sp1"},
			Cols:    80,
			Rows:    24,
		},
	)
	t.Cleanup(muxer.Close)
	t.Cleanup(muxer.WithEnvironForTest([]string{"HC_SOCKET=" + fakeHC.SockPath}))

	srv := NewServer(Config{Shell: func() string { return "hc" }})
	clientSide, serverSide := newShellStreamPair()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		srv.HandleShell(ctx, ext.ShellRequest{
			Term: "xterm-256color",
			Cols: 100,
			Rows: 30,
			TunnEnv: map[string]string{
				"TUNN_INITIAL_TAB": "t-1",
			},
		}, func() (*ext.ShellStream, error) {
			return serverSide, nil
		})
	}()

	replyCh := make(chan ext.ShellCtrl, 16)
	exitCh := make(chan int, 1)
	var outBuf bytes.Buffer
	var outMu sync.Mutex
	go func() {
		for {
			ft, payload, err := clientSide.ReadFrame()
			if err != nil {
				return
			}
			if ft == ext.FrameData {
				outMu.Lock()
				outBuf.Write(payload)
				outMu.Unlock()
			} else if ft == ext.FrameCtrl {
				ctrl, err := ext.DecodeCtrl(payload)
				if err != nil {
					continue
				}
				switch ctrl.Op {
				case ext.ShellCtrlOpReply:
					replyCh <- ctrl
				case ext.ShellCtrlOpExit:
					exitCh <- ctrl.Code
					return
				}
			}
		}
	}()

	// Wait for hc attach to establish before testing live window-change + overlay.
	attachDeadline := time.NewTimer(3 * time.Second)
	defer attachDeadline.Stop()
	attachTick := time.NewTicker(10 * time.Millisecond)
	defer attachTick.Stop()
	for len(fakeHC.AttachReqs()) == 0 {
		select {
		case <-attachDeadline.C:
			t.Fatal("timed out waiting for hc terminal.attach")
		case <-attachTick.C:
		}
	}

	// Send window-change (120x40) and verify reply + hc resize frame.
	if err := clientSide.WriteCtrl(ext.ShellCtrl{
		Op:         ext.ShellCtrlOpReq,
		ID:         1,
		Type:       "window-change",
		PayloadB64: encodeWindowChange(120, 40, 1200, 800),
		WantReply:  true,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case rep := <-replyCh:
		if rep.ID != 1 || !rep.OK {
			t.Fatalf("window-change reply = %+v, want id=1 ok=true", rep)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for window-change reply")
	}

	// Push live grid update (120x40) on the hc stream while static terminal.list
	// stays 80x24 to prove GET /v1/muxer/tabs overlays O(1) ProtoSizer dims.
	var rbuf [4]byte
	binary.LittleEndian.PutUint16(rbuf[0:2], 120)
	binary.LittleEndian.PutUint16(rbuf[2:4], 40)
	fakeHC.SendToTerminal("t-1", muxertest.HCFrameResize, rbuf[:])

	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/muxer/tabs", nil))
		var list MuxerTabsResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &list)
		found := false
		for _, tb := range list.Tabs {
			if tb.ID == "t-1" && tb.Cols == 120 && tb.Rows == 40 {
				found = true
				break
			}
		}
		if found {
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("live cols/rows overlay did not report 120x40 for t-1: %s", rec.Body.String())
		case <-tick.C:
		}
	}

	// Send select@tunn.sh -> t-2 and focus/blur/release-size.
	for i, tc := range []ext.ShellCtrl{
		{Op: ext.ShellCtrlOpReq, ID: 2, Type: "select@tunn.sh", PayloadB64: encodeSSHString("t-2"), WantReply: true},
		{Op: ext.ShellCtrlOpReq, ID: 3, Type: "focus@tunn.sh", WantReply: true},
		{Op: ext.ShellCtrlOpReq, ID: 4, Type: "blur@tunn.sh", WantReply: true},
		{Op: ext.ShellCtrlOpReq, ID: 5, Type: "release-size@tunn.sh", WantReply: true},
	} {
		if err := clientSide.WriteCtrl(tc); err != nil {
			t.Fatalf("ctrl %d: %v", i, err)
		}
		select {
		case rep := <-replyCh:
			if rep.ID != tc.ID || !rep.OK {
				t.Fatalf("ctrl %s reply = %+v, want ok=true", tc.Type, rep)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s reply", tc.Type)
		}
	}

	// DELETE active tab t-2 -> close-guard keeps session alive and falls back to t-1.
	delRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/v1/muxer/tabs/t-2", nil))
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE t-2 = %d: %s", delRec.Code, delRec.Body.String())
	}
	var delResp MuxerDeleteTabResponse
	if err := json.Unmarshal(delRec.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("decode delete: %v", err)
	}
	if !delResp.OK || delResp.FallbackID != "t-1" {
		t.Fatalf("delete resp = %+v, want ok=true fallback_id=t-1", delResp)
	}

	select {
	case code := <-exitCh:
		t.Fatalf("session exited unexpectedly with code %d after deleting active tab with surviving neighbour", code)
	case <-time.After(100 * time.Millisecond):
	}

	_ = clientSide.Close()
	wg.Wait()
}
