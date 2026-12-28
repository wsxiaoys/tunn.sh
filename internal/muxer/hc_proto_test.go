package muxer

import (
	"bufio"
	"bytes"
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
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"tunn.sh/internal/muxer/muxertest"
)

func startFakeHCServer(t *testing.T, initial ...muxertest.HCTerminal) *muxertest.FakeHCServer {
	t.Helper()
	srv := muxertest.StartFakeHCServer(t, initial...)
	t.Cleanup(func() { closeHCHub(srv.SockPath) })
	return srv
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

func TestHCSocketPath(t *testing.T) {
	t.Run("HC_SOCKET wins directly", func(t *testing.T) {
		withEnviron(t, []string{"HC_SOCKET=/tmp/explicit-hc.sock", "HC_SESSION=ignored"})
		got, err := hcSocketPath()
		if err != nil || got != "/tmp/explicit-hc.sock" {
			t.Fatalf("hcSocketPath() = (%q, %v), want (/tmp/explicit-hc.sock, nil)", got, err)
		}
	})

	t.Run("XDG_RUNTIME_DIR with HC_SESSION", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-sp-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		sock := filepath.Join(tmp, "herdr-core", "work.sock")
		createTempSocket(t, sock)

		withEnviron(t, []string{"XDG_RUNTIME_DIR=" + tmp, "HC_SESSION=work"})
		got, err := hcSocketPath()
		if err != nil || got != sock {
			t.Fatalf("hcSocketPath() = (%q, %v), want (%q, nil)", got, err, sock)
		}
	})

	t.Run("ignores non-socket regular file and falls back to XDG_STATE_HOME", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-sp2-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		runDir := filepath.Join(tmp, "run")
		stateDir := filepath.Join(tmp, "state")
		fakeFile := filepath.Join(runDir, "herdr-core", "alpha.sock")
		if err := os.MkdirAll(filepath.Dir(fakeFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fakeFile, []byte("not-a-socket"), 0o600); err != nil {
			t.Fatal(err)
		}
		stateSock := filepath.Join(stateDir, "herdr-core", "alpha", "alpha.sock")
		createTempSocket(t, stateSock)

		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"XDG_STATE_HOME=" + stateDir,
			"HC_SESSION=alpha",
		})
		got, err := hcSocketPath()
		if err != nil || got != stateSock {
			t.Fatalf("hcSocketPath() = (%q, %v), want (%q, nil)", got, err, stateSock)
		}
	})

	t.Run("missing socket returns error", func(t *testing.T) {
		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + t.TempDir(),
			"XDG_STATE_HOME=" + t.TempDir(),
			"HC_SESSION=nonexistent-session-xyz",
		})
		if got, err := hcSocketPath(); err == nil {
			t.Fatalf("hcSocketPath() = %q, want error", got)
		}
	})

	t.Run("skips stale socket in XDG_STATE_HOME and HOME/.local/state", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-stale-st-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		runDir := filepath.Join(tmp, "run")
		stateDir := filepath.Join(tmp, "state")
		homeDir := filepath.Join(tmp, "home")

		createStaleSocket(t, filepath.Join(stateDir, "herdr-core", "stale-st", "stale-st.sock"))
		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"XDG_STATE_HOME=" + stateDir,
			"HC_SESSION=stale-st",
		})
		if got, err := hcSocketPath(); err == nil {
			t.Fatalf("hcSocketPath() with stale XDG_STATE_HOME socket = %q, want error", got)
		}

		createStaleSocket(t, filepath.Join(homeDir, ".local", "state", "herdr-core", "stale-home", "stale-home.sock"))
		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"HOME=" + homeDir,
			"HC_SESSION=stale-home",
		})
		if got, err := hcSocketPath(); err == nil {
			t.Fatalf("hcSocketPath() with stale HOME/.local/state socket = %q, want error", got)
		}
	})

	t.Run("skips stale socket in XDG_RUNTIME_DIR", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-stale-rt-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		runDir := filepath.Join(tmp, "run")
		stateDir := filepath.Join(tmp, "state")
		createStaleSocket(t, filepath.Join(runDir, "herdr-core", "stale-rt.sock"))

		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"XDG_STATE_HOME=" + stateDir,
			"HC_SESSION=stale-rt",
		})
		if got, err := hcSocketPath(); err == nil {
			t.Fatalf("hcSocketPath() with stale XDG_RUNTIME_DIR socket = %q, want error", got)
		}
	})

	t.Run("skips stale XDG_RUNTIME_DIR socket and falls back to live XDG_STATE_HOME", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-stale-fb-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		runDir := filepath.Join(tmp, "run")
		stateDir := filepath.Join(tmp, "state")
		createStaleSocket(t, filepath.Join(runDir, "herdr-core", "fb.sock"))
		stateSock := filepath.Join(stateDir, "herdr-core", "fb", "fb.sock")
		createTempSocket(t, stateSock)

		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"XDG_STATE_HOME=" + stateDir,
			"HC_SESSION=fb",
		})
		got, err := hcSocketPath()
		if err != nil || got != stateSock {
			t.Fatalf("hcSocketPath() = (%q, %v), want (%q, nil)", got, err, stateSock)
		}
	})

	t.Run("prefers live XDG_RUNTIME_DIR socket over stale XDG_STATE_HOME", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-live-rt-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		runDir := filepath.Join(tmp, "run")
		stateDir := filepath.Join(tmp, "state")
		runSock := filepath.Join(runDir, "herdr-core", "pref.sock")
		createTempSocket(t, runSock)
		createStaleSocket(t, filepath.Join(stateDir, "herdr-core", "pref", "pref.sock"))

		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"XDG_STATE_HOME=" + stateDir,
			"HC_SESSION=pref",
		})
		got, err := hcSocketPath()
		if err != nil || got != runSock {
			t.Fatalf("hcSocketPath() = (%q, %v), want (%q, nil)", got, err, runSock)
		}
	})

	t.Run("HC_SOCKET returned directly even when stale", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-exp-stale-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		stale := filepath.Join(tmp, "explicit.sock")
		createStaleSocket(t, stale)

		withEnviron(t, []string{"HC_SOCKET=" + stale})
		got, err := hcSocketPath()
		if err != nil || got != stale {
			t.Fatalf("hcSocketPath() = (%q, %v), want (%q, nil)", got, err, stale)
		}
	})
}

func TestHCEnsureSocket(t *testing.T) {
	t.Run("auto-starts hc server when only stale HOME/.local/state socket exists", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-ens-st-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		runDir := filepath.Join(tmp, "run")
		homeDir := filepath.Join(tmp, "home")
		createStaleSocket(t, filepath.Join(homeDir, ".local", "state", "herdr-core", "reboot", "reboot.sock"))
		runSock := filepath.Join(runDir, "herdr-core", "reboot.sock")

		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"HOME=" + homeDir,
			"HC_SESSION=reboot",
		})
		var cmds []string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, strings.TrimSpace(name+" "+strings.Join(args, " ")))
			createTempSocket(t, runSock)
			return nil, nil
		})

		got, err := hcEnsureSocket(context.Background())
		if err != nil || got != runSock {
			t.Fatalf("hcEnsureSocket() = (%q, %v), want (%q, nil)", got, err, runSock)
		}
		if len(cmds) != 1 || cmds[0] != "hc server start" {
			t.Fatalf("commands = %v, want [hc server start]", cmds)
		}
	})

	t.Run("auto-starts hc server when only stale XDG_RUNTIME_DIR socket exists", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-ens-rt-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		runDir := filepath.Join(tmp, "run")
		stateDir := filepath.Join(tmp, "state")
		runSock := filepath.Join(runDir, "herdr-core", "crash.sock")
		createStaleSocket(t, runSock)

		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"XDG_STATE_HOME=" + stateDir,
			"HC_SESSION=crash",
		})
		var cmds []string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, strings.TrimSpace(name+" "+strings.Join(args, " ")))
			_ = os.Remove(runSock)
			createTempSocket(t, runSock)
			return nil, nil
		})

		got, err := hcEnsureSocket(context.Background())
		if err != nil || got != runSock {
			t.Fatalf("hcEnsureSocket() = (%q, %v), want (%q, nil)", got, err, runSock)
		}
		if len(cmds) != 1 || cmds[0] != "hc server start" {
			t.Fatalf("commands = %v, want [hc server start]", cmds)
		}
	})

	t.Run("does not start hc server when explicit HC_SOCKET is stale", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-ens-exp-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		stale := filepath.Join(tmp, "explicit.sock")
		createStaleSocket(t, stale)

		withEnviron(t, []string{"HC_SOCKET=" + stale})
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected command: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		got, err := hcEnsureSocket(context.Background())
		if err != nil || got != stale {
			t.Fatalf("hcEnsureSocket() = (%q, %v), want (%q, nil)", got, err, stale)
		}
	})

	t.Run("does not start hc server when live fallback exists behind stale runtime socket", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-ens-fb-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		runDir := filepath.Join(tmp, "run")
		stateDir := filepath.Join(tmp, "state")
		createStaleSocket(t, filepath.Join(runDir, "herdr-core", "fb-live.sock"))
		stateSock := filepath.Join(stateDir, "herdr-core", "fb-live", "fb-live.sock")
		createTempSocket(t, stateSock)

		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"XDG_STATE_HOME=" + stateDir,
			"HC_SESSION=fb-live",
		})
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected command: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		got, err := hcEnsureSocket(context.Background())
		if err != nil || got != stateSock {
			t.Fatalf("hcEnsureSocket() = (%q, %v), want (%q, nil)", got, err, stateSock)
		}
	})
}

func TestHCFrameRoundTrip(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		ch      uint32
		kind    uint8
		payload []byte
	}{
		{"empty close", 7, hcFrameClose, nil},
		{"small data", 0, hcFrameData, []byte(`{"jsonrpc":"2.0"}`)},
		{"large data (>64KiB)", 3, hcFrameData, bytes.Repeat([]byte("A"), 96*1024+13)},
		{"size control", 2, hcFrameSizeControl, []byte{80, 0, 24, 0, 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			if err := hcWriteFrame(&buf, tc.ch, tc.kind, tc.payload); err != nil {
				t.Fatalf("hcWriteFrame: %v", err)
			}
			ch, kind, got, err := hcReadFrame(&buf)
			if err != nil {
				t.Fatalf("hcReadFrame: %v", err)
			}
			if ch != tc.ch || kind != tc.kind || !bytes.Equal(got, tc.payload) {
				t.Fatalf("got (%d, %d, len=%d), want (%d, %d, len=%d)", ch, kind, len(got), tc.ch, tc.kind, len(tc.payload))
			}
		})
	}

	// Oversized payload is rejected on both write and read.
	var hdr [9]byte
	binary.LittleEndian.PutUint32(hdr[5:9], hcMaxFramePayload+1)
	if _, _, _, err := hcReadFrame(bytes.NewReader(hdr[:])); err == nil {
		t.Fatal("hcReadFrame accepted oversized length")
	}
}

func TestHCConnHandshakeAndEarlyFrames(t *testing.T) {
	t.Parallel()
	c1, c2 := net.Pipe()
	t.Cleanup(func() {
		_ = c1.Close()
		_ = c2.Close()
	})

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		br := bufio.NewReader(c2)
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		if !bytes.Contains(line, []byte(`"method":"hello"`)) || !bytes.Contains(line, []byte(`"framed":true`)) {
			return
		}
		_, _ = c2.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"generation":1,"version":"0.1.23","framed":true,"features":["size_control","automatic_input"]}}` + "\n"))

		// Read two concurrent RPCs, answer in reverse order, and push early
		// frames on channel 9 BEFORE the client registers channel 9.
		var reqs []struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
		}
		for i := 0; i < 2; i++ {
			ch, kind, payload, err := hcReadFrame(br)
			if err != nil || ch != 0 || kind != hcFrameData {
				return
			}
			var r struct {
				ID     uint64 `json:"id"`
				Method string `json:"method"`
			}
			_ = json.Unmarshal(payload, &r)
			reqs = append(reqs, r)
		}
		// Send channel 9 early frames BEFORE RPC replies so they must be buffered.
		_ = hcWriteFrame(c2, 9, hcFrameData, []byte("early-1|"))
		_ = hcWriteFrame(c2, 9, hcFrameData, []byte("early-2|"))
		for i := len(reqs) - 1; i >= 0; i-- {
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      reqs[i].ID,
				"result":  map[string]any{"echo": reqs[i].Method},
			})
			_ = hcWriteFrame(c2, 0, hcFrameData, resp)
		}
		_ = hcWriteFrame(c2, 9, hcFrameData, []byte("late-3"))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := hcHandshake(ctx, c1, nil)
	if err != nil {
		t.Fatalf("hcHandshake: %v", err)
	}
	defer conn.Close()

	if !conn.hasFeature("size_control") || !conn.hasFeature("automatic_input") {
		t.Fatalf("features = %v, want size_control & automatic_input", conn.features)
	}

	var wg sync.WaitGroup
	results := make([]string, 2)
	for i, method := range []string{"first.call", "second.call"} {
		wg.Add(1)
		go func(idx int, m string) {
			defer wg.Done()
			raw, err := conn.Call(ctx, m, nil)
			if err != nil {
				t.Errorf("Call(%s): %v", m, err)
				return
			}
			var r struct{ Echo string }
			_ = json.Unmarshal(raw, &r)
			results[idx] = r.Echo
		}(i, method)
	}
	wg.Wait()
	if results[0] != "first.call" || results[1] != "second.call" {
		t.Fatalf("concurrent RPC results = %v, want [first.call second.call]", results)
	}

	got := make(chan string, 1)
	var buf bytes.Buffer
	conn.RegisterChannel(9, hcChannelHandler{
		onFrame: func(kind uint8, payload []byte) {
			if kind == hcFrameData {
				buf.Write(payload)
				if strings.HasSuffix(buf.String(), "late-3") {
					select {
					case got <- buf.String():
					default:
					}
				}
			}
		},
	})
	select {
	case s := <-got:
		if s != "early-1|early-2|late-3" {
			t.Fatalf("channel 9 bytes = %q, want %q", s, "early-1|early-2|late-3")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for channel 9 frames; got %q", buf.String())
	}
	<-serverDone
}

func TestHCHubEventsAndMissed(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	dirC := t.TempDir()
	pid := uint32(4242)

	srv := startFakeHCServer(t, muxertest.HCTerminal{
		Address: "t1",
		Argv:    []string{"/bin/sh"},
		Cwd:     dirA,
		State:   "live",
		PID:     &pid,
		Cols:    80,
		Rows:    24,
	})
	hub := hcHubFor(srv.SockPath)
	ctx := context.Background()

	tabs, cwd, err := hub.Tabs(ctx, Query{Unit: "t1", NeedCwd: true})
	if err != nil {
		t.Fatalf("Tabs: %v", err)
	}
	if len(tabs) != 1 || tabs[0].ID != "t1" || tabs[0].Title != "sh" || !tabs[0].Active || cwd != dirA {
		t.Fatalf("initial Tabs = (%+v, %q)", tabs, cwd)
	}

	// Batch multiple JSON lines in one DATA frame: status (root + higher-precedence
	// record with kind & msg), title, foreground (live cwd beats initial cwd),
	// turn, size, labels, keep, heartbeat.
	var batch bytes.Buffer
	writeEV := func(seq uint64, typ, term string, data any) {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "event",
			"params":  map[string]any{"seq": seq, "type": typ, "terminal": term, "data": data},
		})
		batch.Write(raw)
		batch.WriteByte('\n')
	}
	writeEV(1, "status", "t1", map[string]any{
		"status":    map[string]any{"state": "working", "msg": "compiling"},
		"records":   map[string]any{"sub": map[string]any{"state": "blocked", "kind": "permission", "msg": "Allow deploy?"}},
		"reported":  true,
		"status_ms": 12345,
	})
	writeEV(2, "title", "t1", map[string]any{"title": "deploy-shell"})
	writeEV(3, "foreground", "t1", map[string]any{"pid": 999, "name": "claude", "argv": []string{"claude"}, "cwd": dirB})
	writeEV(4, "turn", "t1", map[string]any{"turn": 3})
	writeEV(5, "size", "t1", map[string]any{"cols": 120, "rows": 40})
	writeEV(6, "labels", "t1", map[string]any{"labels": map[string]string{"role": "ci"}})
	writeEV(7, "keep", "t1", map[string]any{"keep": true})
	batch.WriteString(`{"jsonrpc":"2.0","method":"heartbeat","params":{}}` + "\n")
	srv.BroadcastLine(batch.Bytes())

	// Wait for reader -> hub event queue, then sync via Tabs.
	eventually(t, 2*time.Second, "batched events to apply", func() bool {
		tabs, cwd, err = hub.Tabs(ctx, Query{Unit: "t1", NeedCwd: true})
		if err != nil {
			t.Fatalf("Tabs: %v", err)
		}
		return len(tabs) == 1 && tabs[0].Title == "deploy-shell" && cwd == dirB
	})
	if tabs[0].Status == nil || tabs[0].Status.State != "blocked" || tabs[0].Status.Kind != "permission" || tabs[0].Status.Msg != "Allow deploy?" {
		t.Fatalf("folded status = %+v, want blocked/permission/'Allow deploy?'", tabs[0].Status)
	}

	// Verify lost clears pid & foreground while keeping terminal live, then restarted restores it.
	srv.BroadcastEvent(8, "lost", "t1", map[string]any{"reason": "holder_lost", "exit_code": nil, "signal": 9})
	eventually(t, 2*time.Second, "lost event to clear foreground cwd", func() bool {
		tabs, cwd, _ = hub.Tabs(ctx, Query{Unit: "t1", NeedCwd: true})
		return len(tabs) == 1 && cwd == dirA
	})
	hub.mu.Lock()
	if hub.terms["t1"].PID != nil || hub.terms["t1"].State != "live" || !hub.terms["t1"].Keep || hub.terms["t1"].Turn != 3 || hub.terms["t1"].Cols != 120 || hub.terms["t1"].Labels["role"] != "ci" {
		t.Fatalf("unexpected t1 state after events: %+v", hub.terms["t1"])
	}
	hub.mu.Unlock()

	// Created + finished + removed events.
	srv.BroadcastEvent(9, "created", "t2", muxertest.HCTerminal{Address: "t2", Name: "worker", Cwd: dirC, State: "live"})
	srv.BroadcastEvent(10, "restarted", "t1", muxertest.HCTerminal{Address: "t1", Name: "primary", Cwd: dirA, State: "live"})
	eventually(t, 2*time.Second, "created and restarted events", func() bool {
		tabs, _, _ = hub.Tabs(ctx, Query{})
		return len(tabs) == 2 && tabs[0].Title == "primary" && tabs[1].Title == "worker"
	})

	srv.BroadcastEvent(11, "finished", "t2", map[string]any{"reason": "exited", "exit_code": 0})
	eventually(t, 2*time.Second, "finished terminal to be unlisted", func() bool {
		tabs, _, _ = hub.Tabs(ctx, Query{})
		return len(tabs) == 1 && tabs[0].ID == "t1"
	})
	srv.BroadcastEvent(12, "removed", "t2", map[string]any{})

	// Missed event replaces full snapshot and ignores stale seq <= missed.seq.
	srv.BroadcastMissed(50, []muxertest.HCTerminal{
		{Address: "t9", Name: "fresh", Cwd: dirC, State: "live"},
	})
	// Stale seq 40 must be ignored; seq 51 must apply.
	srv.BroadcastEvent(40, "title", "t9", map[string]any{"title": "stale-title"})
	srv.BroadcastEvent(51, "status", "t9", map[string]any{
		"status":   map[string]any{"state": "done", "msg": "finished task"},
		"reported": true,
	})
	eventually(t, 2*time.Second, "missed snapshot and seq 51 status", func() bool {
		tabs, _, _ = hub.Tabs(ctx, Query{})
		return len(tabs) == 1 && tabs[0].ID == "t9" && tabs[0].Status != nil && tabs[0].Status.State == "done"
	})
	if tabs[0].Title != "fresh" || tabs[0].Status.Msg != "finished task" {
		t.Fatalf("stale event mutated title or lost msg: %+v", tabs[0])
	}

	// Dropping the hub connection triggers transparent auto-reconnect on next Tabs.
	hub.mu.Lock()
	oldConn := hub.conn
	hub.mu.Unlock()
	srv.DropAllConns()
	if oldConn != nil {
		select {
		case <-oldConn.done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for hub to observe dropped connection")
		}
	}
	tabs, _, err = hub.Tabs(ctx, Query{})
	if err != nil || len(tabs) != 1 || tabs[0].ID != "t1" {
		t.Fatalf("Tabs after reconnect = (%+v, %v), want live t1 from server", tabs, err)
	}
}

func TestHCStreamProtocol(t *testing.T) {
	t.Parallel()
	srv := startFakeHCServer(t, muxertest.HCTerminal{
		Address: "t1",
		Argv:    []string{"/bin/sh"},
		State:   "live",
		Cols:    100,
		Rows:    30,
	})
	ctx := context.Background()

	stream, err := openHCStream(ctx, srv.SockPath, "t1", 60, 20, 8, 16)
	if err != nil {
		t.Fatalf("openHCStream: %v", err)
	}
	defer stream.Close()

	if stream.UnitID() != "t1" {
		t.Fatalf("UnitID = %q, want t1", stream.UnitID())
	}

	// Verify terminal.attach params: resumed=true, history=2000, cols/rows, display.cell=[8,16].
	attachReqs := srv.AttachReqs()
	if len(attachReqs) != 1 {
		t.Fatalf("attachReqs len = %d, want 1", len(attachReqs))
	}
	ar := attachReqs[0]
	if ar.Terminal != "t1" || ar.Cols != 60 || ar.Rows != 20 || ar.History != hcAttachHistoryLines || !ar.Resumed {
		t.Fatalf("attach req = %+v", ar)
	}
	cellRaw, _ := json.Marshal(ar.Display["cell"])
	if string(cellRaw) != "[8,16]" {
		t.Fatalf("attach display.cell = %s, want [8,16]", cellRaw)
	}

	// Read initial first-paint marker (wrapped in DEC Mode 2026 sync output).
	gotInit := readStreamUntil(t, stream, syncOutputEnd, 2*time.Second)
	wantInit := syncOutputBegin + "[unit:t1]" + syncOutputEnd
	if gotInit != wantInit {
		t.Fatalf("initial burst = %q, want %q", gotInit, wantInit)
	}

	// Initial ResizePixels matching attach dims must be a no-op (no RESIZE or FACTS).
	if err := stream.ResizePixels(60, 20, 8, 16); err != nil {
		t.Fatalf("ResizePixels(same): %v", err)
	}
	if got := len(srv.FramesFor(hcFrameResize)) + len(srv.FramesFor(hcFrameFacts)); got != 0 {
		t.Fatalf("same-dims ResizePixels sent %d frames, want 0", got)
	}

	// With size_control negotiated and not yet leading, new dims flow via FACTS (not RESIZE).
	if err := stream.ResizePixels(72, 24, 9, 18); err != nil {
		t.Fatalf("ResizePixels(passive): %v", err)
	}
	eventually(t, 2*time.Second, "passive ResizePixels FACTS frame", func() bool {
		return len(srv.FramesFor(hcFrameFacts)) > 0
	})
	facts := srv.FramesFor(hcFrameFacts)
	if len(facts) != 1 {
		t.Fatalf("passive ResizePixels facts frames = %d, want 1", len(facts))
	}
	if len(srv.FramesFor(hcFrameResize)) != 0 {
		t.Fatalf("passive ResizePixels unexpectedly sent RESIZE frame")
	}
	var fp struct {
		Cell []uint16 `json:"cell"`
		Size struct {
			Cols uint16 `json:"cols"`
			Rows uint16 `json:"rows"`
		} `json:"size"`
	}
	if err := json.Unmarshal(facts[0].Payload, &fp); err != nil {
		t.Fatalf("unmarshal FACTS: %v", err)
	}
	if fp.Size.Cols != 72 || fp.Size.Rows != 24 || len(fp.Cell) != 2 || fp.Cell[0] != 9 || fp.Cell[1] != 18 {
		t.Fatalf("FACTS payload = %s, want size=72x24 cell=[9,18]", facts[0].Payload)
	}

	// Server grants leadership via SIZE_CONTROL(flags=1); subsequent resize sends RESIZE + FACTS.
	sc := make([]byte, 5)
	binary.LittleEndian.PutUint16(sc[0:2], 72)
	binary.LittleEndian.PutUint16(sc[2:4], 24)
	sc[4] = 1
	srv.SendToTerminal("t1", hcFrameSizeControl, sc)
	eventually(t, 2*time.Second, "stream to become leader", func() bool {
		stream.sizeMu.Lock()
		defer stream.sizeMu.Unlock()
		return stream.leading
	})
	if err := stream.ResizePixels(90, 30, 10, 20); err != nil {
		t.Fatalf("ResizePixels(leading): %v", err)
	}
	eventually(t, 2*time.Second, "leading ResizePixels RESIZE frame", func() bool {
		return len(srv.FramesFor(hcFrameResize)) > 0
	})
	resizes := srv.FramesFor(hcFrameResize)
	if len(resizes) != 1 || binary.LittleEndian.Uint16(resizes[0].Payload[0:2]) != 90 || binary.LittleEndian.Uint16(resizes[0].Payload[2:4]) != 30 {
		t.Fatalf("RESIZE frames = %+v, want 90x30", resizes)
	}

	// Focus / Blur send FOCUS([1]) and FOCUS([0]).
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if err := stream.Blur(); err != nil {
		t.Fatalf("Blur: %v", err)
	}
	eventually(t, 2*time.Second, "FOCUS frames", func() bool {
		return len(srv.FramesFor(hcFrameFocus)) >= 2
	})
	focuses := srv.FramesFor(hcFrameFocus)
	if len(focuses) < 2 || !bytes.Equal(focuses[0].Payload, []byte{1}) || !bytes.Equal(focuses[1].Payload, []byte{0}) {
		t.Fatalf("FOCUS payloads = %+v, want [1] then [0]", focuses)
	}

	// High-throughput output (> hcCreditBatchBytes) triggers CREDIT frames back to server.
	const totalBytes = 96 * 1024
	chunk := bytes.Repeat([]byte("X"), 16*1024)
	go func() {
		for sent := 0; sent < totalBytes; sent += len(chunk) {
			srv.SendToTerminal("t1", hcFrameData, chunk)
		}
	}()
	readTotal := 0
	rb := make([]byte, 8*1024)
	for readTotal < totalBytes {
		n, err := stream.Read(rb)
		if err != nil {
			t.Fatalf("Read during throughput test: %v", err)
		}
		readTotal += n
	}
	eventually(t, 2*time.Second, "CREDIT frames >= 64 KiB", func() bool {
		var credited uint64
		for _, f := range srv.FramesFor(hcFrameCredit) {
			if len(f.Payload) == 4 {
				credited += uint64(binary.LittleEndian.Uint32(f.Payload))
			}
		}
		return credited >= 64*1024
	})

	// Core CLOSE frame produces clean io.EOF on Read.
	srv.SendToTerminal("t1", hcFrameClose, []byte(`{"reason":"exited","exit_code":0,"signal":null}`))
	if _, err := stream.Read(rb); err != io.EOF {
		t.Fatalf("Read after core CLOSE = %v, want io.EOF", err)
	}
}

func TestHCStreamKeepSizeAndReleaseSize(t *testing.T) {
	srv := startFakeHCServer(t, muxertest.HCTerminal{
		Address: "t1",
		State:   "live",
		Cols:    180,
		Rows:    48,
	})
	withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Attach in keep-size mode with a smaller client geometry (120x24):
	// hcMuxer.Source must query the terminal's existing size (180x48) and
	// attach with it rather than the client's 120x24.
	ps, err := (hcMuxer{}).Source(ctx, Query{
		Shell:    "hc attach",
		Cols:     120,
		Rows:     24,
		CellW:    8,
		CellH:    16,
		KeepSize: true,
	}, "t1")
	if err != nil {
		t.Fatalf("hcMuxer.Source(KeepSize): %v", err)
	}
	defer ps.Close()

	attachReqs := srv.AttachReqs()
	if len(attachReqs) != 1 {
		t.Fatalf("attach reqs = %d, want 1", len(attachReqs))
	}
	if attachReqs[0].Cols != 180 || attachReqs[0].Rows != 48 {
		t.Fatalf("terminal.attach dims = %dx%d, want 180x48", attachReqs[0].Cols, attachReqs[0].Rows)
	}

	sizer, ok := ps.(ProtoSizer)
	if !ok {
		t.Fatal("hcStream does not implement ProtoSizer")
	}
	if cols, rows := sizer.CurrentSize(); cols != 180 || rows != 48 {
		t.Fatalf("CurrentSize() = %dx%d, want 180x48", cols, rows)
	}

	// Core resizes (e.g. desktop resized to 200x50) and emits SIZE_CONTROL:
	// while keepSize is true, hcStream must mirror the core's new size back
	// via FACTS so Focus/Write never trigger a resize back to old dims.
	sc := make([]byte, 5)
	binary.LittleEndian.PutUint16(sc[0:2], 200)
	binary.LittleEndian.PutUint16(sc[2:4], 50)
	sc[4] = 0
	srv.SendToTerminal("t1", hcFrameSizeControl, sc)

	eventually(t, 2*time.Second, "keepSize FACTS mirror of 200x50", func() bool {
		for _, f := range srv.FramesFor(hcFrameFacts) {
			var fp struct {
				Size struct {
					Cols uint16 `json:"cols"`
					Rows uint16 `json:"rows"`
				} `json:"size"`
			}
			if json.Unmarshal(f.Payload, &fp) == nil && fp.Size.Cols == 200 && fp.Size.Rows == 50 {
				return true
			}
		}
		return false
	})
	if cols, rows := sizer.CurrentSize(); cols != 200 || rows != 50 {
		t.Fatalf("CurrentSize() after SIZE_CONTROL = %dx%d, want 200x50", cols, rows)
	}

	// Focus and Write in keep-size mode must send zero RESIZE frames.
	if err := ps.(ProtoFocuser).Focus(); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if _, err := ps.Write([]byte("ls\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := srv.FramesFor(hcFrameResize); len(got) != 0 {
		t.Fatalf("unexpected RESIZE frames in keep-size mode: %+v", got)
	}

	// Explicit ResizePixels exits keep-size mode and announces 80x24.
	if err := ps.(ProtoPixelResizer).ResizePixels(80, 24, 9, 18); err != nil {
		t.Fatalf("ResizePixels: %v", err)
	}
	eventually(t, 2*time.Second, "FACTS with 80x24 after ResizePixels", func() bool {
		for _, f := range srv.FramesFor(hcFrameFacts) {
			var fp struct {
				Size struct {
					Cols uint16 `json:"cols"`
					Rows uint16 `json:"rows"`
				} `json:"size"`
			}
			if json.Unmarshal(f.Payload, &fp) == nil && fp.Size.Cols == 80 && fp.Size.Rows == 24 {
				return true
			}
		}
		return false
	})

	// ReleaseSize re-enables keep-size mode, syncs FACTS back to coreCols/coreRows (200x50),
	// and sends FOCUS([0]) (Blur).
	releaser, ok := ps.(ProtoSizeReleaser)
	if !ok {
		t.Fatal("hcStream does not implement ProtoSizeReleaser")
	}
	factsBefore := len(srv.FramesFor(hcFrameFacts))
	if err := releaser.ReleaseSize(); err != nil {
		t.Fatalf("ReleaseSize: %v", err)
	}
	eventually(t, 2*time.Second, "ReleaseSize FACTS sync and Blur", func() bool {
		facts := srv.FramesFor(hcFrameFacts)
		if len(facts) <= factsBefore {
			return false
		}
		last := facts[len(facts)-1]
		var fp struct {
			Size struct {
				Cols uint16 `json:"cols"`
				Rows uint16 `json:"rows"`
			} `json:"size"`
		}
		if json.Unmarshal(last.Payload, &fp) != nil || fp.Size.Cols != 200 || fp.Size.Rows != 50 {
			return false
		}
		focuses := srv.FramesFor(hcFrameFocus)
		return len(focuses) >= 2 && bytes.Equal(focuses[len(focuses)-1].Payload, []byte{0})
	})
}

func newTestHCStreamForSync(quietGap, hardCap time.Duration) *hcStream {
	s := &hcStream{
		initSyncQuietGap: quietGap,
		initSyncHardCap:  hardCap,
	}
	s.bufCond = sync.NewCond(&s.bufMu)
	return s
}

func readStreamUntil(t *testing.T, s *hcStream, wantSuffix string, timeout time.Duration) string {
	t.Helper()
	return readStreamUntilMatch(t, s, wantSuffix, strings.HasSuffix, "suffix", timeout)
}

func readStreamUntilContains(t *testing.T, s *hcStream, wantSubstr string, timeout time.Duration) string {
	t.Helper()
	return readStreamUntilMatch(t, s, wantSubstr, strings.Contains, "substring", timeout)
}

func readStreamUntilMatch(t *testing.T, s *hcStream, want string, match func(string, string) bool, kind string, timeout time.Duration) string {
	t.Helper()
	type res struct {
		data string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		var out bytes.Buffer
		buf := make([]byte, 256)
		for {
			n, err := s.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
				if want != "" && match(out.String(), want) {
					ch <- res{data: out.String()}
					return
				}
			}
			if err != nil {
				ch <- res{data: out.String(), err: err}
				return
			}
		}
	}()
	select {
	case r := <-ch:
		if r.err != nil && want != "" && !match(r.data, want) {
			t.Fatalf("readStreamUntil(%q) err=%v, got=%q", want, r.err, r.data)
		}
		return r.data
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s %q", kind, want)
		return ""
	}
}

func TestHCStreamInitSyncOutput(t *testing.T) {
	t.Parallel()

	t.Run("single-chunk burst wraps after quiet gap", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := newTestHCStreamForSync(20*time.Millisecond, 200*time.Millisecond)
			defer s.setReadErr(io.EOF)

			s.handleFrame(hcFrameData, []byte("history line 1\r\n"))
			got := readStreamUntil(t, s, syncOutputEnd, 2*time.Second)
			want := syncOutputBegin + "history line 1\r\n" + syncOutputEnd
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}

			// Subsequent live data passes through unwrapped (including its own ?2026 toggles).
			live := "\x1b[?2026hlive\x1b[?2026l"
			s.handleFrame(hcFrameData, []byte(live))
			gotLive := readStreamUntil(t, s, live, 2*time.Second)
			if gotLive != live {
				t.Fatalf("post-burst live = %q, want %q", gotLive, live)
			}
		})
	})

	t.Run("multi-chunk burst uses single outer sync bracket", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := newTestHCStreamForSync(30*time.Millisecond, 300*time.Millisecond)
			defer s.setReadErr(io.EOF)

			s.handleFrame(hcFrameData, []byte("chunk1-"))
			time.Sleep(10 * time.Millisecond)
			s.handleFrame(hcFrameData, []byte("chunk2-"))
			time.Sleep(10 * time.Millisecond)
			s.handleFrame(hcFrameData, []byte("chunk3"))

			got := readStreamUntil(t, s, syncOutputEnd, 2*time.Second)
			want := syncOutputBegin + "chunk1-chunk2-chunk3" + syncOutputEnd
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	})

	t.Run("embedded 2026 toggles stripped across chunk boundaries", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := newTestHCStreamForSync(25*time.Millisecond, 300*time.Millisecond)
			defer s.setReadErr(io.EOF)

			s.handleFrame(hcFrameData, []byte("a\x1b[?202"))
			s.handleFrame(hcFrameData, []byte("6lb\x1b[?25;2026lc\x1b[?2026hd"))

			got := readStreamUntil(t, s, syncOutputEnd, 2*time.Second)
			want := syncOutputBegin + "ab\x1b[?25lcd" + syncOutputEnd
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	})

	t.Run("hard cap closes bracket under continuous output", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := newTestHCStreamForSync(40*time.Millisecond, 70*time.Millisecond)
			defer s.setReadErr(io.EOF)

			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				tick := time.NewTicker(10 * time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-stop:
						return
					case <-tick.C:
						s.handleFrame(hcFrameData, []byte("x"))
					}
				}
			}()

			got := readStreamUntilContains(t, s, syncOutputEnd, 2*time.Second)
			close(stop)
			<-done

			endIdx := strings.Index(got, syncOutputEnd)
			if !strings.HasPrefix(got, syncOutputBegin) || endIdx <= len(syncOutputBegin) {
				t.Fatalf("hard-cap output = %q, want outer sync markers around payload", got)
			}
		})
	})

	t.Run("idle empty pane emits nothing and close cleans up timers", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := newTestHCStreamForSync(20*time.Millisecond, 100*time.Millisecond)
			time.Sleep(40 * time.Millisecond)
			synctest.Wait()
			s.bufMu.Lock()
			n := len(s.liveBuf)
			s.bufMu.Unlock()
			if n != 0 {
				t.Fatalf("idle stream buffered %d bytes, want 0", n)
			}

			// Close mid-burst closes the bracket cleanly before EOF and stops timers.
			s.handleFrame(hcFrameData, []byte("partial"))
			s.handleFrame(hcFrameClose, nil)
			got := readStreamUntil(t, s, "", 2*time.Second)
			want := syncOutputBegin + "partial" + syncOutputEnd
			if got != want {
				t.Fatalf("mid-burst close got %q, want %q", got, want)
			}
			s.bufMu.Lock()
			hasTimers := s.initSyncQuietTimer != nil || s.initSyncCapTimer != nil
			s.bufMu.Unlock()
			if hasTimers {
				t.Fatal("timers still active after stream close")
			}
		})
	})
}

func TestHCStreamFocusBlurContextBounded(t *testing.T) {
	newPipeStream := func(t *testing.T) (*hcStream, net.Conn) {
		t.Helper()
		clientConn, peerConn := net.Pipe()
		t.Cleanup(func() {
			_ = clientConn.Close()
			_ = peerConn.Close()
		})
		s := &hcStream{
			conn:       &hcConn{conn: clientConn},
			channel:    1,
			terminalID: "t1",
		}
		return s, peerConn
	}

	t.Run("FocusContext and BlurContext deliver frames", func(t *testing.T) {
		s, peer := newPipeStream(t)
		gotCh := make(chan []byte, 2)
		go func() {
			br := bufio.NewReader(peer)
			for i := 0; i < 2; i++ {
				ch, kind, payload, err := hcReadFrame(br)
				if err != nil || ch != 1 || kind != hcFrameFocus {
					gotCh <- nil
					return
				}
				gotCh <- payload
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := s.FocusContext(ctx); err != nil {
			t.Fatalf("FocusContext: %v", err)
		}
		if err := s.BlurContext(ctx); err != nil {
			t.Fatalf("BlurContext: %v", err)
		}
		if p := <-gotCh; !bytes.Equal(p, []byte{1}) {
			t.Fatalf("FocusContext payload = %v, want [1]", p)
		}
		if p := <-gotCh; !bytes.Equal(p, []byte{0}) {
			t.Fatalf("BlurContext payload = %v, want [0]", p)
		}
	})

	t.Run("FocusContext and BlurContext time out on stuck socket", func(t *testing.T) {
		for _, op := range []struct {
			name string
			fn   func(*hcStream, context.Context) error
		}{
			{"focus", (*hcStream).FocusContext},
			{"blur", (*hcStream).BlurContext},
		} {
			s, _ := newPipeStream(t)
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			start := time.Now()
			err := op.fn(s, ctx)
			elapsed := time.Since(start)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s err = %v, want context.DeadlineExceeded", op.name, err)
			}
			if elapsed > time.Second {
				t.Fatalf("%s blocked for %v, want ~50ms", op.name, elapsed)
			}
		}
	})

	t.Run("FocusContext unblocks when another writer holds writeMu", func(t *testing.T) {
		s, _ := newPipeStream(t)
		writeDone := make(chan error, 1)
		go func() {
			_, err := s.Write([]byte("blocked-write"))
			writeDone <- err
		}()
		// Wait until Write has acquired writeMu and is blocked on net.Pipe().
		eventually(t, 2*time.Second, "Write holds writeMu", func() bool {
			if s.conn.writeMu.TryLock() {
				s.conn.writeMu.Unlock()
				return false
			}
			return true
		})

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := s.FocusContext(ctx)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("FocusContext err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > time.Second {
			t.Fatalf("FocusContext blocked for %v, want ~50ms", elapsed)
		}
		select {
		case werr := <-writeDone:
			if werr == nil {
				t.Fatal("blocked Write unexpectedly succeeded")
			}
		case <-time.After(time.Second):
			t.Fatal("blocked Write did not unblock after FocusContext timed out")
		}
	})

	t.Run("Focus and Blur delegate to bounded hcFocusTimeout", func(t *testing.T) {
		orig := hcFocusTimeout
		hcFocusTimeout = 50 * time.Millisecond
		t.Cleanup(func() { hcFocusTimeout = orig })

		s1, _ := newPipeStream(t)
		start := time.Now()
		if err := s1.Focus(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Focus() err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("Focus() blocked for %v, want ~50ms", elapsed)
		}

		s2, _ := newPipeStream(t)
		start = time.Now()
		if err := s2.Blur(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Blur() err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("Blur() blocked for %v, want ~50ms", elapsed)
		}
	})
}
