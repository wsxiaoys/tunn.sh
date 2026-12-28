package muxer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/muxer/muxertest"
)

func startDisposableHCServer(t *testing.T) (sockPath string, hcEnv []string) {
	t.Helper()
	_, sockPath, hcEnv = muxertest.StartDisposableHCServer(t)
	t.Cleanup(func() { closeHCHub(sockPath) })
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
	eventually(t, 3*time.Second, fmt.Sprintf("terminal %s size %dx%d", tid, wantCols, wantRows), func() bool {
		c, r := hcLiveGetSize(t, conn, tid)
		return c == wantCols && r == wantRows
	})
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
	tNew, err := (hcMuxer{}).NewTab(ctx, Query{Shell: "hc attach"}, NewTabOpts{Cwd: workDir})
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

	eventually(t, 5*time.Second, fmt.Sprintf("live events on %s (title=live-title blocked/permission cwd=%q)", tEv, subDir), func() bool {
		tabs, cwd, err := (hcMuxer{}).Tabs(ctx, Query{Shell: "hc attach", Unit: tEv, NeedCwd: true})
		if err != nil {
			t.Fatalf("Tabs: %v", err)
		}
		for i := range tabs {
			if tabs[i].ID == tEv {
				return tabs[i].Title == "live-title" &&
					tabs[i].Status != nil && tabs[i].Status.State == "blocked" && tabs[i].Status.Kind == "permission" &&
					cwd == subDir
			}
		}
		return false
	})

	// CloseTab kills tEv and returns surviving neighbour tNew.
	next, err := (hcMuxer{}).CloseTab(ctx, Query{Shell: "hc attach", Unit: tEv}, tEv)
	if err != nil || next != tNew {
		t.Fatalf("CloseTab(%s) = (%q, %v), want (%q, nil)", tEv, next, err, tNew)
	}

	// Finished terminal disappears from Tabs.
	tabs, _, err := (hcMuxer{}).Tabs(ctx, Query{Shell: "hc attach", Unit: tNew})
	if err != nil {
		t.Fatalf("Tabs after close: %v", err)
	}
	if len(tabs) != 1 || tabs[0].ID != tNew {
		t.Fatalf("Tabs after close = %+v, want only %s", tabs, tNew)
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

func TestHCLiveStaleSocketAutostart(t *testing.T) {
	if os.Getenv("TUNN_HC_LIVE") != "1" {
		t.Skip("set TUNN_HC_LIVE=1 to run live hc integration tests")
	}
	if runtime.GOOS == "windows" {
		t.Skip("herdr-core Unix domain socket server requires Unix")
	}
	hcBin := muxertest.FindHCBinary(t)

	tmpDir, err := os.MkdirTemp("/tmp", "hc-s-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	runDir := filepath.Join(tmpDir, "r")
	stateDir := filepath.Join(tmpDir, "s")
	cfgDir := filepath.Join(tmpDir, "c")
	for _, d := range []string{runDir, stateDir, cfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			_ = os.RemoveAll(tmpDir)
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}
	sessName := "sl-" + strings.TrimPrefix(filepath.Base(tmpDir), "hc-s-")
	staleStateSock := filepath.Join(stateDir, "herdr-core", sessName, sessName+".sock")
	wantRunSock := filepath.Join(runDir, "herdr-core", sessName+".sock")
	createStaleSocket(t, staleStateSock)

	var baseEnv []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "HC_") || k == "XDG_RUNTIME_DIR" || k == "XDG_STATE_HOME" || k == "XDG_CONFIG_HOME" {
			continue
		}
		baseEnv = append(baseEnv, kv)
	}
	hcEnv := append(baseEnv,
		"HC_SESSION="+sessName,
		"XDG_RUNTIME_DIR="+runDir,
		"XDG_STATE_HOME="+stateDir,
		"XDG_CONFIG_HOME="+cfgDir,
	)
	t.Cleanup(func() {
		closeHCHub(wantRunSock)
		closeHCHub(staleStateSock)
		stopCmd := exec.Command(hcBin, "server", "stop")
		stopCmd.Env = hcEnv
		_ = stopCmd.Run()
		_ = os.RemoveAll(tmpDir)
	})

	withEnviron(t, hcEnv)
	withRunDir(t, func(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
		if name == "hc" {
			name = hcBin
		}
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = hcEnv
		if dir != "" {
			cmd.Dir = dir
		}
		return cmd.Output()
	})

	// Before autostart, hcSocketPath must ignore the stale state socket.
	if got, err := hcSocketPath(); err == nil {
		t.Fatalf("hcSocketPath() before start = %q, want error", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sock, err := hcEnsureSocket(ctx)
	if err != nil {
		t.Fatalf("hcEnsureSocket() error = %v", err)
	}
	if sock != wantRunSock {
		t.Fatalf("hcEnsureSocket() = %q, want %q", sock, wantRunSock)
	}

	// Repeated liveness probes and hub operations succeed cleanly on real herdr-core.
	if got, err := (hcMuxer{}).ensureAttachUnit(ctx, Query{Shell: "hc attach"}); err != nil || got != "" {
		t.Fatalf("ensureAttachUnit = (%q, %v)", got, err)
	}
	tabs, _, err := (hcMuxer{}).Tabs(ctx, Query{Shell: "hc attach"})
	if err != nil || len(tabs) == 0 {
		t.Fatalf("Tabs after live autostart = (%+v, %v), want >= 1 live terminal", tabs, err)
	}
	for i := 0; i < 3; i++ {
		if p, err := hcSocketPath(); err != nil || p != wantRunSock {
			t.Fatalf("probe %d hcSocketPath() = (%q, %v), want (%q, nil)", i, p, err, wantRunSock)
		}
	}
}
