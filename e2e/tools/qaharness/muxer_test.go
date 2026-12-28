package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriteHerdrNoOnboardingConfig(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	if err := writeHerdrNoOnboardingConfig(cfgDir); err != nil {
		t.Fatalf("writeHerdrNoOnboardingConfig: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(cfgDir, "herdr", "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	want := "onboarding = false\n\n[ui]\nsidebar_start_collapsed = true\nsidebar_collapsed_mode = \"hidden\"\npane_scrollbars = false\n"
	if string(got) != want {
		t.Fatalf("config.toml = %q, want %q", string(got), want)
	}
}

func TestWriteTuiosTerminalModeConfig(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	if err := writeTuiosTerminalModeConfig(cfgDir); err != nil {
		t.Fatalf("writeTuiosTerminalModeConfig: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(cfgDir, "tuios", "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	want := "[startup]\nstart_in_terminal_mode = true\ntiled = false\n\n[appearance]\nborder_style = \"hidden\"\nhide_scrollbar = true\nhide_window_buttons = true\ndockbar_position = \"hidden\"\nwindow_title_position = \"hidden\"\n"
	if string(got) != want {
		t.Fatalf("config.toml = %q, want %q", string(got), want)
	}
}

func TestParseTuiosWindowTotal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		want    int
		wantErr bool
	}{
		{name: "empty", raw: `{"panes": [], "total": 0}`, want: 0},
		{name: "one", raw: `{"panes": [{"id": "0"}], "total": 1}`, want: 1},
		{name: "invalid", raw: `not json`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseTuiosWindowTotal([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (total=%d)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("total = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestStripEnvPrefixes(t *testing.T) {
	t.Parallel()
	base := []string{
		"PATH=/usr/bin",
		"HC_SCOPE=abc",
		"HC_TERMINAL_ID=t3",
		"HC_TERMINAL_SOCKET=/tmp/host.sock",
		"REX_SERVER=unix:///tmp/host.sock",
		"REX_BLOCK=block:host",
		"REX_BIN_DIR=/usr/local/bin",
		"HOME=/Users/dev",
	}
	got := stripEnvPrefixes(base, "HC_", "REX_")
	if len(got) != 2 || got[0] != "PATH=/usr/bin" || got[1] != "HOME=/Users/dev" {
		t.Fatalf("stripEnvPrefixes = %v, want [PATH=/usr/bin HOME=/Users/dev]", got)
	}
}

func TestXDGSandbox(t *testing.T) {
	t.Parallel()
	sb, err := newXDGSandbox("test", "tqa-test-*")
	if err != nil {
		t.Fatalf("newXDGSandbox: %v", err)
	}
	defer sb.remove()

	for _, d := range []string{sb.rtDir, sb.stateDir, sb.cfgDir, sb.cacheDir, sb.dataDir, sb.homeDir} {
		info, err := os.Stat(d)
		if err != nil {
			t.Fatalf("stat %s: %v", d, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", d)
		}
	}

	env := sb.env("EXTRA=1")
	want := []string{
		"HOME=" + sb.homeDir,
		"XDG_RUNTIME_DIR=" + sb.rtDir,
		"XDG_STATE_HOME=" + sb.stateDir,
		"XDG_CONFIG_HOME=" + sb.cfgDir,
		"XDG_CACHE_HOME=" + sb.cacheDir,
		"XDG_DATA_HOME=" + sb.dataDir,
		"EXTRA=1",
	}
	if len(env) != len(want) {
		t.Fatalf("env len = %d, want %d: %v", len(env), len(want), env)
	}
	for i := range want {
		if env[i] != want[i] {
			t.Fatalf("env[%d] = %q, want %q", i, env[i], want[i])
		}
	}

	sb.remove()
	if _, err := os.Stat(sb.baseDir); !os.IsNotExist(err) {
		t.Fatalf("baseDir %s still exists after remove: %v", sb.baseDir, err)
	}
}

func TestDaemonProcPrematureExit(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("/tmp", "tqa-dp-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	logPath := filepath.Join(dir, "test.log")
	proc, err := startDaemon("test", "test daemon", dir, logPath, os.Environ(), "sh", "-c", "echo boom; exit 1")
	if err != nil {
		t.Fatalf("startDaemon: %v", err)
	}
	start := time.Now()
	err = proc.waitReady(5*time.Second, func() bool { return false })
	elapsed := time.Since(start)
	if err == nil {
		proc.abort()
		t.Fatal("waitReady succeeded for exiting process")
	}
	var exitErr daemonExitError
	if !errors.As(err, &exitErr) {
		proc.abort()
		t.Fatalf("waitReady err = %T (%v), want daemonExitError", err, err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("waitReady took %v on premature exit, expected fast return", elapsed)
	}
	proc.abort()
	if proc.logFile != nil {
		t.Fatal("logFile not closed on abort")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("dir %s not removed on abort: %v", dir, err)
	}
}

func TestDaemonProcTimeoutAndStop(t *testing.T) {
	t.Parallel()
	// Timeout path: kills process, closes logFile, removes dir.
	dir, err := os.MkdirTemp("/tmp", "tqa-dp-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	proc, err := startDaemon("test", "test daemon", dir, filepath.Join(dir, "test.log"), os.Environ(), "sh", "-c", "echo alive; sleep 30")
	if err != nil {
		t.Fatalf("startDaemon: %v", err)
	}
	err = proc.waitReady(120*time.Millisecond, func() bool { return false })
	if !errors.Is(err, errDaemonTimeout) {
		proc.abort()
		t.Fatalf("waitReady err = %v, want errDaemonTimeout", err)
	}
	proc.abort()
	if proc.logFile != nil {
		t.Fatal("logFile not closed on timeout abort")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("dir %s not removed on timeout abort: %v", dir, err)
	}

	// Ready + stop path: graceful hook runs, process stops, logFile closed, dir removed.
	dir2, err := os.MkdirTemp("/tmp", "tqa-dp-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	proc2, err := startDaemon("test", "test daemon", dir2, filepath.Join(dir2, "test.log"), os.Environ(), "sh", "-c", "echo ready-line; sleep 30")
	if err != nil {
		t.Fatalf("startDaemon: %v", err)
	}
	if err := proc2.waitReady(2*time.Second, func() bool {
		return len(proc2.logLines()) > 0
	}); err != nil {
		proc2.abort()
		t.Fatalf("waitReady: %v", err)
	}
	if lines := proc2.logLines(); len(lines) != 1 || lines[0] != "[muxer-log] ready-line" {
		proc2.abort()
		t.Fatalf("logLines = %v, want [[muxer-log] ready-line]", lines)
	}
	gracefulCalled := false
	proc2.stop(func() { gracefulCalled = true })
	if !gracefulCalled {
		t.Fatal("graceful shutdown hook was not called")
	}
	if proc2.logFile != nil {
		t.Fatal("logFile not closed on stop")
	}
	if _, err := os.Stat(dir2); !os.IsNotExist(err) {
		t.Fatalf("dir %s not removed on stop: %v", dir2, err)
	}
}

func TestUDPControlNilMessages(t *testing.T) {
	t.Parallel()
	for _, msg := range []string{"udp fault proxy not attached", "wan node not started"} {
		h := udpControl(func() *UDPFaultProxy { return nil }, msg, (*UDPFaultProxy).handleStatus)
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("msg=%q status = %d, want 503", msg, rec.Code)
		}
		if got := strings.TrimSpace(rec.Body.String()); got != msg {
			t.Fatalf("body = %q, want %q", got, msg)
		}
	}
}
