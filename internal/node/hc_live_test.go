package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func findHCBinary(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("hc"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		cand := filepath.Join(home, ".local", "bin", "hc")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	t.Skip("hc binary not found in PATH or ~/.local/bin/hc")
	return ""
}

// startDisposableHCServer starts an isolated herdr-core instance in a scratch
// /tmp directory with its own HC_SESSION, HC_SOCKET, and XDG_* dirs, and stops
// it cleanly in t.Cleanup so the user's real hc session is never touched.
func startDisposableHCServer(t *testing.T) (sockPath string, hcEnv []string) {
	t.Helper()
	hcBin := findHCBinary(t)

	tmpDir, err := os.MkdirTemp("/tmp", "hc-live-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	runDir := filepath.Join(tmpDir, "run")
	stateDir := filepath.Join(tmpDir, "state")
	cfgDir := filepath.Join(tmpDir, "cfg")
	for _, d := range []string{runDir, stateDir, cfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			_ = os.RemoveAll(tmpDir)
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}
	sockPath = filepath.Join(tmpDir, "s.sock")
	sessName := "tunn-live-" + filepath.Base(tmpDir)

	var baseEnv []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "HC_") || k == "XDG_RUNTIME_DIR" || k == "XDG_STATE_HOME" || k == "XDG_CONFIG_HOME" {
			continue
		}
		baseEnv = append(baseEnv, kv)
	}
	hcEnv = append(baseEnv,
		"HC_SESSION="+sessName,
		"HC_SOCKET="+sockPath,
		"XDG_RUNTIME_DIR="+runDir,
		"XDG_STATE_HOME="+stateDir,
		"XDG_CONFIG_HOME="+cfgDir,
	)

	startCmd := exec.Command(hcBin, "server", "start")
	startCmd.Env = hcEnv
	if out, err := startCmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(tmpDir)
		t.Fatalf("hc server start failed: %v\n%s", err, string(out))
	}

	t.Cleanup(func() {
		closeHCHub(sockPath)
		stopCmd := exec.Command(hcBin, "server", "stop")
		stopCmd.Env = hcEnv
		_ = stopCmd.Run()
		_ = os.RemoveAll(tmpDir)
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if info, err := os.Stat(sockPath); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("hc server socket %s did not appear", sockPath)
	}

	withEnviron(t, hcEnv)
	return sockPath, hcEnv
}

func hcLiveRunTerminal(t *testing.T, sockPath, cwd string, argv []string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := hcConnect(ctx, sockPath, nil)
	if err != nil {
		t.Fatalf("hcConnect: %v", err)
	}
	defer conn.Close()
	params := map[string]any{"cwd": cwd}
	if len(argv) > 0 {
		params["argv"] = argv
	}
	raw, err := conn.Call(ctx, "terminal.run", params)
	if err != nil {
		t.Fatalf("terminal.run: %v", err)
	}
	var res hcTerminal
	if err := json.Unmarshal(raw, &res); err != nil || res.Address == "" {
		t.Fatalf("decode terminal.run: %v (%s)", err, string(raw))
	}
	return res.Address
}

func hcLiveGetSize(t *testing.T, conn *hcConn, tid string) (uint16, uint16) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := conn.Call(ctx, "terminal.get", map[string]any{"terminal": tid})
	if err != nil {
		t.Fatalf("terminal.get(%s): %v", tid, err)
	}
	var res hcTerminal
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode terminal.get: %v", err)
	}
	return res.Cols, res.Rows
}

func waitHCSize(t *testing.T, conn *hcConn, tid string, wantCols, wantRows uint16) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, r := hcLiveGetSize(t, conn, tid)
		if c == wantCols && r == wantRows {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal %s size = %dx%d, want %dx%d", tid, c, r, wantCols, wantRows)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func TestHCLiveHubAndEvents(t *testing.T) {
	if os.Getenv("TUNN_HC_LIVE") != "1" {
		t.Skip("set TUNN_HC_LIVE=1 to run live hc integration tests")
	}
	sockPath, _ := startDisposableHCServer(t)
	ctx := context.Background()

	workDir := t.TempDir()
	subDir := filepath.Join(workDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Verify NewTab creates a terminal in workDir via RPC and appears in Tabs.
	tNew, err := (hcMuxer{}).NewTab(ctx, muxQuery{shell: "hc attach"}, NewTabOpts{Cwd: workDir})
	if err != nil || tNew == "" {
		t.Fatalf("NewTab = (%q, %v)", tNew, err)
	}

	// Spawn a second terminal that sets OSC 0 title, OSC 7501 blocked/permission
	// status, and cd's into subDir so foreground.cwd updates live.
	cmd := fmt.Sprintf(
		`cd %q && printf '\033]0;live-title\007\033]7501;state=blocked:kind=permission:msg=Allow tool?\007' && sleep 30`,
		subDir,
	)
	tEv := hcLiveRunTerminal(t, sockPath, workDir, []string{"/bin/sh", "-c", cmd})

	deadline := time.Now().Add(5 * time.Second)
	var gotTab *Tab
	var gotCwd string
	for {
		tabs, cwd, err := (hcMuxer{}).Tabs(ctx, muxQuery{shell: "hc attach", unit: tEv, needCwd: true})
		if err != nil {
			t.Fatalf("Tabs: %v", err)
		}
		gotTab = nil
		for i := range tabs {
			if tabs[i].ID == tEv {
				cp := tabs[i]
				gotTab = &cp
				break
			}
		}
		gotCwd = cwd
		if gotTab != nil && gotTab.Title == "live-title" &&
			gotTab.Status != nil && gotTab.Status.State == "blocked" && gotTab.Status.Kind == "permission" &&
			gotCwd == subDir {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for live events on %s: tab=%+v cwd=%q (want title=live-title blocked/permission cwd=%q)", tEv, gotTab, gotCwd, subDir)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// CloseTab kills tEv and returns surviving neighbour tNew.
	next, err := (hcMuxer{}).CloseTab(ctx, muxQuery{shell: "hc attach", unit: tEv}, tEv)
	if err != nil || next != tNew {
		t.Fatalf("CloseTab(%s) = (%q, %v), want (%q, nil)", tEv, next, err, tNew)
	}

	// Finished terminal disappears from Tabs.
	tabs, _, err := (hcMuxer{}).Tabs(ctx, muxQuery{shell: "hc attach", unit: tNew})
	if err != nil {
		t.Fatalf("Tabs after close: %v", err)
	}
	if len(tabs) != 1 || tabs[0].ID != tNew {
		t.Fatalf("Tabs after close = %+v, want only %s", tabs, tNew)
	}
}

func TestHCLiveStreamAndRunProto(t *testing.T) {
	if os.Getenv("TUNN_HC_LIVE") != "1" {
		t.Skip("set TUNN_HC_LIVE=1 to run live hc integration tests")
	}
	sockPath, _ := startDisposableHCServer(t)
	workDir := t.TempDir()

	// t1 emits 40 lines into scrollback (>24 rows) then starts an interactive sh.
	t1 := hcLiveRunTerminal(t, sockPath, workDir, []string{
		"/bin/sh", "-c",
		`i=1; while [ "$i" -le 40 ]; do printf "SB_LINE_%02d\n" "$i"; i=$((i+1)); done; echo T1_READY; exec /bin/sh`,
	})
	t2 := hcLiveRunTerminal(t, sockPath, workDir, []string{
		"/bin/sh", "-c",
		`echo T2_READY; exec /bin/sh`,
	})
	// Give both shells a moment to print their initial banners into the screen/scrollback.
	time.Sleep(300 * time.Millisecond)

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
		case <-time.After(3 * time.Second):
		}
	})

	go s.runProto(hcMuxer{})

	// First attach replays scrollback (SB_LINE_01) and current screen (T1_READY)
	// and records initial selectedUnit.
	waitOutput(t, ch, "SB_LINE_01")
	waitOutput(t, ch, "T1_READY")
	s.mu.Lock()
	selected := s.selectedUnit
	s.mu.Unlock()
	if selected != t1 {
		t.Fatalf("initial selectedUnit = %q, want %q", selected, t1)
	}

	// Bidirectional live I/O on t1.
	ch.feedInput("echo LIVE_PING_1\n")
	waitOutput(t, ch, "LIVE_PING_1")

	// Switch to t2: emits protoSwitchReset and delivers t2 output & input.
	if err := s.tabAction(tabRequest{Action: "select", ID: t2}); err != nil {
		t.Fatalf("tabAction(select, %s): %v", t2, err)
	}
	waitOutput(t, ch, protoSwitchReset)
	waitOutput(t, ch, "T2_READY")
	ch.feedInput("echo LIVE_PING_2\n")
	waitOutput(t, ch, "LIVE_PING_2")

	// Close active t2 -> retargets seamlessly to t1 without dropping SSH session.
	if err := s.tabAction(tabRequest{Action: "close", ID: t2}); err != nil {
		t.Fatalf("tabAction(close, %s): %v", t2, err)
	}
	waitAttachedUnit := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			s.mu.Lock()
			cur := s.proto
			sel := s.selectedUnit
			s.mu.Unlock()
			if cur != nil && sel == want {
				if u, ok := cur.(protoUnit); ok && u.UnitID() == want {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for runProto to attach to %s (selected=%q)", want, sel)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitAttachedUnit(t1)
	ch.feedInput("echo BACK_ON_T1\n")
	waitOutput(t, ch, "BACK_ON_T1")
	select {
	case <-s.done:
		t.Fatal("session dropped after closing active tab while t1 survived")
	default:
	}

	// Create a new tab via tabAction("new"), then exit it spontaneously:
	// unitFallbacker must keep the SSH session alive by falling back to t1.
	if err := s.tabAction(tabRequest{Action: "new", Cwd: workDir}); err != nil {
		t.Fatalf("tabAction(new): %v", err)
	}
	s.mu.Lock()
	t3 := s.selectedUnit
	s.mu.Unlock()
	if t3 == "" || t3 == t1 || t3 == t2 {
		t.Fatalf("tabAction(new) selectedUnit = %q, want fresh terminal id", t3)
	}
	waitAttachedUnit(t3)
	ch.feedInput("exit\n")
	waitAttachedUnit(t1)
	ch.feedInput("echo AFTER_FALLBACK\n")
	waitOutput(t, ch, "AFTER_FALLBACK")

	// Exiting the last remaining shell finishes the session cleanly.
	ch.feedInput("exit\n")
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not exit cleanly after last shell exited")
	}
}

func TestHCLiveMultiViewerFocusOwnership(t *testing.T) {
	if os.Getenv("TUNN_HC_LIVE") != "1" {
		t.Skip("set TUNN_HC_LIVE=1 to run live hc integration tests")
	}
	sockPath, _ := startDisposableHCServer(t)
	ctx := context.Background()
	workDir := t.TempDir()

	tid := hcLiveRunTerminal(t, sockPath, workDir, []string{"/bin/sh", "-c", "sleep 60"})

	// Competing viewer V1 (simulating a desktop client) attaches at 100x30 and focuses.
	v1, err := hcConnect(ctx, sockPath, nil)
	if err != nil {
		t.Fatalf("v1 connect: %v", err)
	}
	defer v1.Close()
	raw, err := v1.Call(ctx, "terminal.attach", map[string]any{
		"terminal": tid,
		"cols":     100,
		"rows":     30,
	})
	if err != nil {
		t.Fatalf("v1 attach: %v", err)
	}
	var ar struct {
		Channel uint32 `json:"channel"`
	}
	if err := json.Unmarshal(raw, &ar); err != nil || ar.Channel == 0 {
		t.Fatalf("v1 decode attach: %v (%s)", err, string(raw))
	}
	if err := v1.SendFrame(ar.Channel, hcFrameFocus, []byte{1}); err != nil {
		t.Fatalf("v1 FOCUS(1): %v", err)
	}
	waitHCSize(t, v1, tid, 100, 30)

	// hcStream V2 attaches passively at 60x20 (resumed=true) -> must NOT hijack V1!
	v2, err := openHCStream(ctx, sockPath, tid, 60, 20, 8, 16)
	if err != nil {
		t.Fatalf("v2 openHCStream: %v", err)
	}
	defer v2.Close()

	// Matching initial ResizePixels (as runProto calls right after source) is a no-op.
	if err := v2.ResizePixels(60, 20, 8, 16); err != nil {
		t.Fatalf("v2 ResizePixels(same): %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if c, r := hcLiveGetSize(t, v1, tid); c != 100 || r != 30 {
		t.Fatalf("passive attach + same-dims ResizePixels disrupted V1: got %dx%d, want 100x30", c, r)
	}

	// V2 Focus() claims 60x20.
	if err := v2.Focus(); err != nil {
		t.Fatalf("v2 Focus: %v", err)
	}
	waitHCSize(t, v1, tid, 60, 20)

	// V2 Blur() + V1 FOCUS(1) restores 100x30.
	if err := v2.Blur(); err != nil {
		t.Fatalf("v2 Blur: %v", err)
	}
	if err := v1.SendFrame(ar.Channel, hcFrameFocus, []byte{1}); err != nil {
		t.Fatalf("v1 FOCUS(1) reclaim: %v", err)
	}
	waitHCSize(t, v1, tid, 100, 30)

	// V2 typing DATA dynamically reclaims 60x20.
	if _, err := v2.Write([]byte(" ")); err != nil {
		t.Fatalf("v2 Write: %v", err)
	}
	waitHCSize(t, v1, tid, 60, 20)

	// V2 Close() sends empty CLOSE and immediately restores V1's 100x30.
	if err := v2.Close(); err != nil {
		t.Fatalf("v2 Close: %v", err)
	}
	waitHCSize(t, v1, tid, 100, 30)
}
