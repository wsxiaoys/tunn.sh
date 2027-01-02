package muxertest

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func waitSocket(t *testing.T, timeout time.Duration, desc, sockPath string) {
	t.Helper()
	isSocket := func() bool {
		info, err := os.Stat(sockPath)
		return err == nil && info.Mode()&os.ModeSocket != 0
	}
	if isSocket() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if isSocket() {
				return
			}
		case <-timer.C:
			if isSocket() {
				return
			}
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		}
	}
}

// StartDisposableRexServer starts an isolated `rex server run --listen
// unix://<tmp>/s.sock --exit-empty` instance for live integration tests and
// kills it on test cleanup. Callers that cache a muxer hub should register
// their hub-close cleanup after calling this function (t.Cleanup runs LIFO).
func StartDisposableRexServer(t *testing.T) (sockPath string, rexCLI func(args ...string) []byte) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("rex Unix domain socket server requires Unix")
	}
	if _, err := exec.LookPath("rex"); err != nil {
		t.Skip("rex binary not in PATH")
	}

	// Keep the Unix socket path short (<104 bytes) by placing it under /tmp.
	sockDir, err := os.MkdirTemp("/tmp", "rex-live-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath = filepath.Join(sockDir, "s.sock")

	serverCmd := exec.Command("rex", "server", "run", "--listen", "unix://"+sockPath, "--exit-empty")
	if err := serverCmd.Start(); err != nil {
		t.Fatalf("start rex server: %v", err)
	}
	t.Cleanup(func() {
		_ = serverCmd.Process.Kill()
		_ = serverCmd.Wait()
	})

	waitSocket(t, 5*time.Second, "rex server socket "+sockPath+" to appear", sockPath)

	rexCLI = func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command("rex", args...)
		cmd.Env = append(os.Environ(), "REX_SERVER=unix://"+sockPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("rex %v failed: %v\n%s", args, err, string(out))
		}
		return out
	}
	return sockPath, rexCLI
}

// RexNewSessionCLI creates a new rex session via the CLI and returns its
// session ID and initial block ID.
func RexNewSessionCLI(t *testing.T, rexCLI func(...string) []byte, command ...string) (sid, bid string) {
	t.Helper()
	args := []string{"new", "--json"}
	if len(command) > 0 {
		args = append(args, "--")
		args = append(args, command...)
	}
	out := rexCLI(args...)
	var created struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := json.Unmarshal(out, &created); err != nil || created.SessionID == "" || len(created.InitialWindows) == 0 || len(created.InitialWindows[0].BlockIDs) == 0 {
		t.Fatalf("parse rex new output: %v\n%s", err, string(out))
	}
	return created.SessionID, created.InitialWindows[0].BlockIDs[0]
}

// RexNewWindowCLI creates a new rex window in session sid via the CLI and
// returns its initial block ID.
func RexNewWindowCLI(t *testing.T, rexCLI func(...string) []byte, sid string, command ...string) string {
	t.Helper()
	args := []string{"window", "new", "-s", sid, "--json", "--focus=false"}
	if len(command) > 0 {
		args = append(args, "--")
		args = append(args, command...)
	}
	out := rexCLI(args...)
	var created struct {
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(out, &created); err != nil || len(created.BlockIDs) == 0 {
		t.Fatalf("parse rex window new output: %v\n%s", err, string(out))
	}
	return created.BlockIDs[0]
}

// FindHCBinary locates the herdr-core (`hc`) binary in PATH or ~/.local/bin/hc,
// skipping the test if it is not installed.
func FindHCBinary(t *testing.T) string {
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

// StartDisposableHCServer starts an isolated herdr-core instance in a scratch
// /tmp directory with its own HC_SESSION, HC_SOCKET, and XDG_* dirs, and stops
// it cleanly in t.Cleanup so the user's real hc session is never touched.
// Callers that cache a muxer hub should register their hub-close cleanup after
// calling this function (t.Cleanup runs LIFO).
func StartDisposableHCServer(t *testing.T) (hcBin, sockPath string, hcEnv []string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("herdr-core Unix domain socket server requires Unix")
	}
	hcBin = FindHCBinary(t)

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
		stopCmd := exec.Command(hcBin, "server", "stop")
		stopCmd.Env = hcEnv
		_ = stopCmd.Run()
		_ = os.RemoveAll(tmpDir)
	})

	waitSocket(t, 5*time.Second, "hc server socket "+sockPath+" to appear", sockPath)
	return hcBin, sockPath, hcEnv
}
