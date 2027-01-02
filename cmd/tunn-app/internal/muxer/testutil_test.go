package muxer

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
)

func TestMain(m *testing.M) {
	// Scrub host muxer environment markers (e.g. REX_SERVER / REX_BLOCK when
	// tests run inside a live Rex terminal) so plain-shell unit tests never
	// pick up the developer's host muxer. Tests that exercise hostEnv
	// detection override environ via withEnviron explicitly.
	for _, p := range muxers {
		for _, k := range p.hostEnv {
			_ = os.Unsetenv(k)
		}
	}
	os.Exit(m.Run())
}

// eventually polls cond until it returns true or timeout elapses, failing the
// test with desc if the condition is not met in time.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.C:
			if cond() {
				return
			}
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		case <-ticker.C:
			if cond() {
				return
			}
		}
	}
}

// shortTempDir creates a short temporary directory under /tmp (for Unix domain
// socket path length limits) and removes it on cleanup. Skips on Windows.
func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix-domain sockets are not supported on windows")
	}
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatalf("MkdirTemp(%s): %v", prefix, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// withEnviron replaces environ for the duration of the test.
func withEnviron(t *testing.T, env []string) {
	t.Helper()
	prev := environ
	environ = func() []string { return env }
	t.Cleanup(func() { environ = prev })
}

// withRun replaces the command runners (both query and action) for one test.
func withRun(t *testing.T, fn func(ctx context.Context, name string, args ...string) ([]byte, error)) {
	t.Helper()
	old := runContext
	oldDir := runContextDir
	oldDaemon := runContextDaemon
	runContext = fn
	runContextDir = func(ctx context.Context, _ string, name string, args ...string) ([]byte, error) {
		return fn(ctx, name, args...)
	}
	runContextDaemon = func(ctx context.Context, _ string, name string, args ...string) ([]byte, error) {
		return fn(ctx, name, args...)
	}
	t.Cleanup(func() {
		runContext = old
		runContextDir = oldDir
		runContextDaemon = oldDaemon
	})
}

// withRunDir replaces runContextDir for one test so callers can inspect the
// working directory passed to muxer actions.
func withRunDir(t *testing.T, fn func(ctx context.Context, dir, name string, args ...string) ([]byte, error)) {
	t.Helper()
	old := runContextDir
	oldDaemon := runContextDaemon
	runContextDir = fn
	runContextDaemon = fn
	t.Cleanup(func() {
		runContextDir = old
		runContextDaemon = oldDaemon
	})
}

// withRunLog replaces the command runner and records every call as
// "name arg arg…".
func withRunLog(t *testing.T, fn func(name string, args []string) ([]byte, error)) *[]string {
	t.Helper()
	var calls []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
		return fn(name, args)
	})
	return &calls
}

// forbidSubprocess fails the test if any CLI subprocess is invoked.
func forbidSubprocess(t *testing.T) {
	t.Helper()
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("unexpected CLI subprocess: %s %v", name, args)
		return nil, errors.New("unexpected subprocess")
	})
}

// withTabStatusClock resets tabStatusMemory, installs fn as its clock for the
// duration of the test, and restores the default clock and empty state on cleanup.
func withTabStatusClock(t *testing.T, fn func() time.Time) {
	t.Helper()
	resetTabStatusMemory()
	setTabStatusClock(fn)
	t.Cleanup(resetTabStatusMemory)
}

func findProvider(t *testing.T, name string) *Provider {
	t.Helper()
	for i := range muxers {
		if muxers[i].Name() == name {
			return &muxers[i]
		}
	}
	t.Fatalf("%s provider not registered in muxers", name)
	return nil
}

// ── Fake HC protocol helpers ─────────────────────────────────────────────────

func startFakeHCServer(t *testing.T, initial ...muxertest.HCTerminal) *muxertest.FakeHCServer {
	t.Helper()
	srv := muxertest.StartFakeHCServer(t, initial...)
	t.Cleanup(func() { closeHCHub(srv.SockPath) })
	return srv
}

func startFakeHCServerAt(t *testing.T, sockPath string, initial ...muxertest.HCTerminal) *muxertest.FakeHCServer {
	t.Helper()
	srv := muxertest.StartFakeHCServerAt(t, sockPath, initial...)
	t.Cleanup(func() { closeHCHub(sockPath) })
	return srv
}

func withHCRunUserDir(t *testing.T, dir string) {
	t.Helper()
	prev := hcRunUserDir
	hcRunUserDir = func() string { return dir }
	t.Cleanup(func() { hcRunUserDir = prev })
}

func createTempSocket(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix-domain sockets are not supported on windows")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("Listen(%s): %v", path, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
}

func createStaleSocket(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix-domain sockets are not supported on windows")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("Listen(%s): %v", path, err)
	}
	ul, ok := ln.(*net.UnixListener)
	if !ok {
		_ = ln.Close()
		t.Fatalf("expected *net.UnixListener for %s", path)
	}
	ul.SetUnlinkOnClose(false)
	if err := ul.Close(); err != nil {
		t.Fatalf("Close(%s): %v", path, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("stale socket %s missing after close: info=%v err=%v", path, info, err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
}

func hcSizeControlPayload(cols, rows uint16, flags byte) []byte {
	sc := make([]byte, 5)
	binary.LittleEndian.PutUint16(sc[0:2], cols)
	binary.LittleEndian.PutUint16(sc[2:4], rows)
	sc[4] = flags
	return sc
}

type hcFactsPayload struct {
	Cell []uint16 `json:"cell"`
	Size struct {
		Cols uint16 `json:"cols"`
		Rows uint16 `json:"rows"`
	} `json:"size"`
}

func hcParseFacts(payload []byte) (hcFactsPayload, error) {
	var fp hcFactsPayload
	return fp, json.Unmarshal(payload, &fp)
}

func hcHasFactsSize(srv *muxertest.FakeHCServer, cols, rows uint16) bool {
	for _, f := range srv.FramesFor(hcFrameFacts) {
		if fp, err := hcParseFacts(f.Payload); err == nil && fp.Size.Cols == cols && fp.Size.Rows == rows {
			return true
		}
	}
	return false
}

// ── Fake Rex protocol helpers ────────────────────────────────────────────────

func newFakeRexServer(t *testing.T) *muxertest.FakeRexServer {
	t.Helper()
	fs := muxertest.NewFakeRexServer(t)
	t.Cleanup(func() { closeRexHub(fs.SockPath) })
	return fs
}

func newFakeRexServerAt(t *testing.T, sockPath string) *muxertest.FakeRexServer {
	t.Helper()
	fs := muxertest.NewFakeRexServerAt(t, sockPath)
	t.Cleanup(func() { closeRexHub(sockPath) })
	return fs
}

func rexWelcomeFrame(nonce uint64) []byte {
	welcome := make([]byte, 32)
	welcome[0] = 0x81
	binary.LittleEndian.PutUint64(welcome[24:32], nonce)
	return welcome
}

func rexFinishSnapshot(trailing ...byte) []byte {
	snap := make([]byte, 20, 20+len(trailing))
	copy(snap[:8], rexSnapshotMagic)
	binary.LittleEndian.PutUint16(snap[8:10], rexSnapshotVersion)
	binary.LittleEndian.PutUint16(snap[10:12], rexSnapshotFinishTag)
	return append(snap, trailing...)
}

func rexResizeAPC(nonce uint64, cols, rows int, owner string) string {
	ownerJSON := "null"
	if owner != "" {
		ownerJSON = strconv.Quote(owner)
	}
	return fmt.Sprintf("\x1b_rex1;%d;{\"type\":\"resize\",\"cols\":%d,\"rows\":%d,\"owner\":%s}\x1b\\", nonce, cols, rows, ownerJSON)
}

func setRexAPCDataHandler(t *testing.T, fs *muxertest.FakeRexServer, nonce uint64, initialPayload string) chan<- string {
	t.Helper()
	apcCh := make(chan string, 4)
	fs.SetDataHandler(func(c *websocket.Conn) {
		ctx := context.Background()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		_ = c.Write(ctx, websocket.MessageBinary, rexWelcomeFrame(nonce))
		_ = c.Write(ctx, websocket.MessageBinary, rexFinishSnapshot([]byte(initialPayload)...))
		for msg := range apcCh {
			if err := c.Write(ctx, websocket.MessageBinary, []byte(msg)); err != nil {
				return
			}
		}
	})
	t.Cleanup(func() { close(apcCh) })
	return apcCh
}

// openFakeRexStream creates a fake Rex server with one session/block, wires an
// APC data handler, opens a rexStream, and waits for initDone.
func openFakeRexStream(t *testing.T, blk *muxertest.FakeRexBlock, nonce uint64, initPayload string) (*muxertest.FakeRexServer, *rexStream, chan<- string) {
	t.Helper()
	fs := newFakeRexServer(t)
	if blk.BlockID == "" {
		blk.BlockID = "block:1"
	}
	if blk.Label == "" {
		blk.Label = "shell"
	}
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks:    []*muxertest.FakeRexBlock{blk},
	})
	apcCh := setRexAPCDataHandler(t, fs, nonce, initPayload)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := openRexStream(ctx, fs.SockPath, "session:1", blk.BlockID)
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	select {
	case <-stream.initDone:
	case <-time.After(2 * time.Second):
		t.Fatal("initDone did not close after GHOSTSNP FINISH + resize APC")
	}
	return fs, stream, apcCh
}

// openRexStream opens a rex control + data WebSocket stream for (sessionID,
// blockID), requests block ownership (mode="request"), and returns a rexStream.
func openRexStream(ctx context.Context, sockPath, sessionID, blockID string) (*rexStream, error) {
	ctrl, err := rexConnectControl(ctx, sockPath)
	if err != nil {
		return nil, err
	}
	return openRexStreamOnControl(ctx, ctrl, sockPath, sessionID, blockID)
}

// dialFakeRexControlWS starts an httptest WebSocket server that accepts the
// rex control subprotocol, validates the HELLO frame, sends welcomeJSON, and
// invokes onConn. It dials and completes rexControlHandshakeWithEvents.
func dialFakeRexControlWS(t *testing.T, welcomeJSON string, onConn func(ctx context.Context, c *websocket.Conn)) *rexControl {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{rexControlSubprotocol},
		})
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		_, raw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var hello rexControlHelloMsg
		if json.Unmarshal(raw, &hello) != nil || hello.Type != "hello" {
			return
		}
		_ = c.Write(ctx, websocket.MessageText, []byte(welcomeJSON))
		onConn(ctx, c)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{rexControlSubprotocol},
	})
	if err != nil {
		t.Fatalf("dial fake rex control: %v", err)
	}
	ctrl, err := rexControlHandshakeWithEvents(ctx, conn, nil)
	if err != nil {
		t.Fatalf("handshake fake rex control: %v", err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })
	return ctrl
}

func dialFakeRexControl(t *testing.T, handler func(method string, payload map[string]any) (any, any)) *rexControl {
	t.Helper()
	return dialFakeRexControlWS(t, `{"type":"welcome","api_revision":11}`, func(ctx context.Context, c *websocket.Conn) {
		for {
			_, raw, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID      string         `json:"id"`
				Method  string         `json:"method"`
				Payload map[string]any `json:"payload"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return
			}
			res, rpcErr := handler(req.Method, req.Payload)
			resp, _ := json.Marshal(map[string]any{
				"type":    "response",
				"id":      req.ID,
				"payload": res,
				"error":   rpcErr,
			})
			if err := c.Write(ctx, websocket.MessageText, resp); err != nil {
				return
			}
		}
	})
}
