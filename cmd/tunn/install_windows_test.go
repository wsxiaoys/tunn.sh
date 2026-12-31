//go:build windows

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"tunn.sh/internal/prefs"
)

// TestInWindowsUserPathIsReadOnly verifies that inWindowsUserPath inspects
// HKCU\Environment\Path strictly read-only without creating or mutating it.
func TestInWindowsUserPathIsReadOnly(t *testing.T) {
	readSnap := func() (exists bool, val string, kind uint32) {
		k, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE)
		if err != nil {
			return false, "", 0
		}
		defer k.Close()
		v, vt, err := k.GetStringValue("Path")
		if err != nil {
			return false, "", 0
		}
		return true, v, vt
	}

	beforeExists, beforeVal, beforeKind := readSnap()
	absentDir := filepath.Join(t.TempDir(), "never-in-user-path")
	if inWindowsUserPath(absentDir) {
		t.Fatalf("inWindowsUserPath(%q) = true, want false", absentDir)
	}
	afterExists, afterVal, afterKind := readSnap()
	if beforeExists != afterExists || beforeVal != afterVal || beforeKind != afterKind {
		t.Fatalf("inWindowsUserPath mutated HKCU\\Environment\\Path: before=(%v,%d,%q) after=(%v,%d,%q)",
			beforeExists, beforeKind, beforeVal, afterExists, afterKind, afterVal)
	}
}

// TestWindowsRunInstallNonCacheBinaryLiveOpenSSH verifies that running
// `tunn install` and `tunn _refresh-ssh-config` from a non-cache binary writes
// a valid ProxyCommand that real Win32-OpenSSH resolves to the existing file
// instead of a non-existent $TUNN_CACHE\tunn.exe.
func TestWindowsRunInstallNonCacheBinaryLiveOpenSSH(t *testing.T) {
	sshExe, err := exec.LookPath("ssh")
	if err != nil {
		t.Skipf("ssh not on PATH: %v", err)
	}

	home := t.TempDir()
	cacheDir := filepath.Join(home, "empty-cache")
	dataDir := filepath.Join(home, "data")
	pkgDir := filepath.Join(home, "pkg bin")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nonCacheBin := filepath.Join(pkgDir, "tunn.exe")
	if err := os.WriteFile(nonCacheBin, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TUNN_CACHE", cacheDir)
	t.Setenv("TUNN_DATA", dataDir)

	orig := appDeps
	t.Cleanup(func() { appDeps = orig })
	appDeps.GOOS = "windows"
	appDeps.Executable = func() (string, error) { return nonCacheBin, nil }
	appDeps.ChooseSetup = func(_ prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		return prefs.Prefs{SSHConfig: true}, false, false, nil
	}
	appDeps.WarmSignal = func(context.Context, string) error { return nil }
	appDeps.InWindowsUserPath = func(string) bool { return false }

	var stderr bytes.Buffer
	if code := runInstall([]string{"--relay", "relay.example.com:2222"}, &stderr); code != 0 {
		t.Fatalf("runInstall = %d: %s", code, stderr.String())
	}
	if code := runRefreshSSHConfig([]string{"--relay", "relay.example.com"}, &stderr); code != 0 {
		t.Fatalf("runRefreshSSHConfig = %d: %s", code, stderr.String())
	}

	cfgPath := filepath.Join(home, ".ssh", "config")
	sshG := exec.Command(sshExe, "-F", cfgPath, "-G", "box.tunn")
	sshG.Env = append(os.Environ(), "USERPROFILE="+home, "HOME="+home)
	out, err := sshG.CombinedOutput()
	if err != nil {
		t.Fatalf("ssh -F %s -G box.tunn: %v\n%s", cfgPath, err, out)
	}
	wantSlashBin := strings.ReplaceAll(nonCacheBin, `\`, "/")
	wantPC := strings.ToLower(fmt.Sprintf(`proxycommand "%s" dial --relay relay.example.com -- %%h %%p`, wantSlashBin))
	if !strings.Contains(strings.ToLower(string(out)), wantPC) {
		t.Fatalf("ssh -G missing expected non-cache proxycommand %q:\n%s", wantPC, out)
	}
}

// TestWindowsFetchRoomIDKillsProxyCommandGrandchildPromptly verifies that when
// real Win32-OpenSSH spawns a hanging ProxyCommand grandchild inheriting
// stdout/stderr pipes, canceling fetchRoomID's context terminates the entire
// process tree promptly via winjob instead of hanging until the grandchild exits.
func TestWindowsFetchRoomIDKillsProxyCommandGrandchildPromptly(t *testing.T) {
	sshExe, err := exec.LookPath("ssh")
	if err != nil {
		t.Skipf("ssh not on PATH: %v", err)
	}
	psExe, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skipf("powershell.exe not on PATH: %v", err)
	}

	t.Setenv("TUNN_DATA", t.TempDir())
	t.Setenv("TUNN_SSH_443", "off")

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	proxyCmd := fmt.Sprintf(
		`%s -NoProfile -NonInteractive -Command "[IO.File]::WriteAllText('%s', [string]$PID); Start-Sleep -Seconds 15"`,
		psExe,
		strings.ReplaceAll(pidFile, "'", "''"),
	)
	sshCmd := []string{sshExe, "-F", "NUL", "-o", "ProxyCommand=" + proxyCmd}

	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = fetchRoomID(ctx, sshCmd, "relay.example.com:2222")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("fetchRoomID unexpectedly succeeded against hanging ProxyCommand")
	}
	if elapsed > 4*time.Second {
		t.Fatalf("fetchRoomID hung %v (expected prompt termination well before 15s grandchild sleep)", elapsed)
	}

	// If the grandchild wrote its PID before cancellation, confirm it was
	// terminated by the Job Object (not orphaned and still sleeping).
	if rawPID, readErr := os.ReadFile(pidFile); readErr == nil {
		pid, parseErr := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if parseErr == nil && pid > 0 {
			h, openErr := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
			if openErr == nil {
				var code uint32
				getErr := windows.GetExitCodeProcess(h, &code)
				_ = windows.CloseHandle(h)
				if getErr == nil && code == 259 { // STILL_ACTIVE
					t.Fatalf("ProxyCommand grandchild pid %d is still alive (orphaned) after fetchRoomID returned", pid)
				}
			}
		}
	}
}
