//go:build windows

package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/windows"
	"tunn.sh/internal/usersvc"
)

var ansiSeqRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

func stripANSI(s string) string {
	return ansiSeqRe.ReplaceAllString(s, "")
}

func waitForOutput(t *testing.T, buf *lockedBuf, substr string, timeout time.Duration) string {
	t.Helper()
	var clean string
	eventually(t, timeout, substr+" in output", func() bool {
		clean = stripANSI(buf.String())
		return strings.Contains(clean, substr)
	})
	return clean
}

func TestWindowsConPTYInteractive(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	key := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(key.PublicKey()))})

	cl, err := dial(t, srv, key)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatalf("RequestPty: %v", err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	var out lockedBuf
	sess.Stdout = &out
	sess.Stderr = &out

	if err := sess.Shell(); err != nil {
		t.Fatalf("Shell: %v", err)
	}

	// 1. Run a command and verify computed output (not just input echo).
	if _, err := io.WriteString(stdin, "Write-Output ('CONPTY_' + (21 * 2))\r\n"); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	waitForOutput(t, &out, "CONPTY_42", 20*time.Second)

	// 2. Resize ConPTY and verify the shell observes the new dimensions.
	if err := sess.WindowChange(40, 120); err != nil {
		t.Fatalf("WindowChange: %v", err)
	}
	if _, err := io.WriteString(stdin, "Write-Output ('WINSIZE_' + [Console]::WindowWidth + 'x' + [Console]::WindowHeight)\r\n"); err != nil {
		t.Fatalf("write resize check: %v", err)
	}
	waitForOutput(t, &out, "WINSIZE_120x40", 15*time.Second)

	// 3. Start a long sleep and interrupt it with Ctrl-C (\x03).
	if _, err := io.WriteString(stdin, "Write-Output ('SLEEP_' + 'STARTED'); Start-Sleep -Seconds 30; Write-Output ('NEVER_' + 'REACHED')\r\n"); err != nil {
		t.Fatalf("write sleep: %v", err)
	}
	waitForOutput(t, &out, "SLEEP_STARTED", 15*time.Second)
	if _, err := stdin.Write([]byte{0x03}); err != nil {
		t.Fatalf("write ctrl-c: %v", err)
	}
	// Wait for PowerShell to finish unwinding Start-Sleep and render a fresh
	// prompt before writing the next command; writing too early races with
	// ConPTY/PowerShell Ctrl-C teardown and can drop the subsequent line.
	promptRe := regexp.MustCompile(`PS [^\r\n>]*>`)
	promptDeadline := time.NewTimer(15 * time.Second)
	promptTicker := time.NewTicker(10 * time.Millisecond)
	for {
		clean := stripANSI(out.String())
		if idx := strings.LastIndex(clean, "SLEEP_STARTED"); idx >= 0 && promptRe.MatchString(clean[idx+len("SLEEP_STARTED"):]) {
			break
		}
		select {
		case <-promptTicker.C:
		case <-promptDeadline.C:
			promptTicker.Stop()
			promptDeadline.Stop()
			t.Fatalf("timed out waiting for PowerShell prompt after Ctrl-C; output:\n%s", stripANSI(out.String()))
		}
	}
	promptTicker.Stop()
	promptDeadline.Stop()
	if _, err := io.WriteString(stdin, "Write-Output ('AFTER_INT_' + (40 + 2))\r\n"); err != nil {
		t.Fatalf("write after-int: %v", err)
	}
	clean := waitForOutput(t, &out, "AFTER_INT_42", 15*time.Second)
	if strings.Contains(clean, "NEVER_REACHED") {
		t.Fatalf("Ctrl-C did not interrupt Start-Sleep; output:\n%s", clean)
	}

	// 4. Exit cleanly.
	if _, err := io.WriteString(stdin, "exit 0\r\n"); err != nil {
		t.Fatalf("write exit: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("sess.Wait: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for shell exit; output:\n%s", stripANSI(out.String()))
	}
}

func TestWindowsConPTYJobObjectCleansOrphans(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	key := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(key.PublicKey()))})

	cl, err := dial(t, srv, key)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatalf("RequestPty: %v", err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	var out lockedBuf
	sess.Stdout = &out
	sess.Stderr = &out

	if err := sess.Shell(); err != nil {
		t.Fatalf("Shell: %v", err)
	}

	// Spawn a grandchild PowerShell sleeping for 120s and print both PIDs.
	sh := userShell()
	cmd := "$p = Start-Process -FilePath '" + sh + "' -ArgumentList '-NoProfile','-NonInteractive','-Command','Start-Sleep -Seconds 120' -NoNewWindow -PassThru; Write-Output ('ORPHAN_PIDS:' + $PID + ':' + $p.Id)\r\n"
	if _, err := io.WriteString(stdin, cmd); err != nil {
		t.Fatalf("write grandchild cmd: %v", err)
	}

	pidRe := regexp.MustCompile(`ORPHAN_PIDS:(\d+):(\d+)`)
	var childPID, grandchildPID int
	eventually(t, 20*time.Second, "child and grandchild PIDs", func() bool {
		m := pidRe.FindStringSubmatch(stripANSI(out.String()))
		if len(m) != 3 {
			return false
		}
		c, err1 := strconv.Atoi(m[1])
		g, err2 := strconv.Atoi(m[2])
		if err1 != nil || err2 != nil || c <= 0 || g <= 0 {
			return false
		}
		childPID, grandchildPID = c, g
		return true
	})

	if !defaultPIDAlive(childPID) {
		t.Fatalf("child PID %d is not alive before disconnect", childPID)
	}
	if !defaultPIDAlive(grandchildPID) {
		t.Fatalf("grandchild PID %d is not alive before disconnect", grandchildPID)
	}

	// Abruptly close the session and connection to trigger hangup + Job Object close.
	_ = sess.Close()
	_ = cl.Close()

	eventually(t, 5*time.Second, "child PID to terminate", func() bool {
		return !defaultPIDAlive(childPID)
	})
	eventually(t, 5*time.Second, "grandchild PID to terminate", func() bool {
		return !defaultPIDAlive(grandchildPID)
	})
}

func TestWindowsExecPowerShell(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	key := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(key.PublicKey()))})

	cl, err := dial(t, srv, key)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	t.Run("stdout_and_stderr", func(t *testing.T) {
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		var stdout, stderr bytes.Buffer
		sess.Stdout = &stdout
		sess.Stderr = &stderr
		if err := sess.Run(`Write-Output "HELLO_STDOUT"; [Console]::Error.WriteLine("HELLO_STDERR")`); err != nil {
			t.Fatalf("Run: %v (stdout=%q stderr=%q)", err, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "HELLO_STDOUT") {
			t.Errorf("stdout = %q, want HELLO_STDOUT", stdout.String())
		}
		if !strings.Contains(stderr.String(), "HELLO_STDERR") {
			t.Errorf("stderr = %q, want HELLO_STDERR", stderr.String())
		}
		if strings.Contains(stderr.String(), "#< CLIXML") {
			t.Errorf("stderr polluted with CLIXML: %q", stderr.String())
		}
	})

	t.Run("nonzero_exit_code", func(t *testing.T) {
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		err = sess.Run(`exit 42`)
		var ee *ssh.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("Run(exit 42) err = %v (%T), want *ssh.ExitError", err, err)
		}
		if ee.ExitStatus() != 42 {
			t.Fatalf("ExitStatus = %d, want 42", ee.ExitStatus())
		}
	})
}

func TestWindowsStatsDisk(t *testing.T) {
	t.Parallel()
	pct := diskPercent()
	if pct < 0 || pct > 100 {
		t.Fatalf("diskPercent() = %d, want [0, 100]", pct)
	}
	tmpPct := diskPercentPath(t.TempDir())
	if tmpPct < 0 || tmpPct > 100 {
		t.Fatalf("diskPercentPath(TempDir) = %d, want [0, 100]", tmpPct)
	}
}

func TestWindowsDaemonProcessAlive(t *testing.T) {
	t.Parallel()
	if !defaultPIDAlive(os.Getpid()) {
		t.Fatalf("defaultPIDAlive(self=%d) = false, want true", os.Getpid())
	}
	if defaultPIDAlive(0) || defaultPIDAlive(-1) {
		t.Fatal("defaultPIDAlive(0/-1) = true, want false")
	}

	sh, isPS := resolveWindowsShell()
	var cmd *exec.Cmd
	if isPS {
		cmd = exec.Command(sh, "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 30")
	} else {
		cmd = exec.Command(sh, "/C", "ping -n 30 127.0.0.1 >nul")
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = defaultKillPID(pid, sh)
		_ = cmd.Wait()
	})

	if !defaultPIDAlive(pid) {
		t.Fatalf("defaultPIDAlive(child=%d) = false, want true", pid)
	}
	if err := defaultKillPID(pid, sh); err != nil {
		t.Fatalf("defaultKillPID(%d, %q): %v", pid, sh, err)
	}
	_ = cmd.Wait()
	eventually(t, 5*time.Second, "killed child PID to report not alive", func() bool {
		return !defaultPIDAlive(pid)
	})
}

func assertHiddenConsoleNoWindow(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("cmd is nil")
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("cmd.SysProcAttr is nil, want non-nil")
	}
	if cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Errorf("CreationFlags = %#x, want CREATE_NO_WINDOW (%#x) set", cmd.SysProcAttr.CreationFlags, windows.CREATE_NO_WINDOW)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
}

func assertDetachedHiddenConsole(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("cmd is nil")
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("cmd.SysProcAttr is nil, want non-nil")
	}
	wantFlags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS)
	if cmd.SysProcAttr.CreationFlags&wantFlags != wantFlags {
		t.Errorf("CreationFlags = %#x, want CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS (%#x)", cmd.SysProcAttr.CreationFlags, wantFlags)
	}
	if cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW != 0 {
		t.Errorf("CreationFlags = %#x, must not set CREATE_NO_WINDOW alongside DETACHED_PROCESS", cmd.SysProcAttr.CreationFlags)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
}

func TestDaemonSubprocessHideWindowConsole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("relay direct", func(t *testing.T) {
		cfg := Config{
			Server: "tunn.sh",
			SSH:    []string{"ssh.exe"},
		}
		assertHiddenConsoleNoWindow(t, newRelayCmd(ctx, cfg, false))
	})

	t.Run("relay fallback", func(t *testing.T) {
		cfg := Config{
			Server: "tunn.sh",
			SSH:    []string{"ssh.exe"},
		}
		assertHiddenConsoleNoWindow(t, newRelayCmd(ctx, cfg, true))
	})

	t.Run("gpus nvidia-smi", func(t *testing.T) {
		assertHiddenConsoleNoWindow(t, nvidiaSMICmd())
	})

	t.Run("runService schtasks", func(t *testing.T) {
		assertHiddenConsoleNoWindow(t, serviceCmd("schtasks", "/Query", "/TN", windowsTaskName))
	})
}

func TestDaemonDetachedHideWindowConsole(t *testing.T) {
	t.Run("startDetachedCmd uses CREATE_NO_WINDOW", func(t *testing.T) {
		cmd := startDetachedCmd("echo ok")
		assertHiddenConsoleNoWindow(t, cmd)
		if cmd.SysProcAttr.CreationFlags&windows.CREATE_NEW_PROCESS_GROUP == 0 {
			t.Errorf("CreationFlags = %#x, want CREATE_NEW_PROCESS_GROUP", cmd.SysProcAttr.CreationFlags)
		}
		if cmd.SysProcAttr.CreationFlags&windows.DETACHED_PROCESS != 0 {
			t.Errorf("CreationFlags = %#x, startDetachedCmd must not pass DETACHED_PROCESS to PowerShell", cmd.SysProcAttr.CreationFlags)
		}
	})

	t.Run("detachedDaemonCmd uses DETACHED_PROCESS", func(t *testing.T) {
		assertDetachedHiddenConsole(t, detachedDaemonCmd("tunn.exe", []string{"_daemon"}, nil))
	})

	t.Run("defaultExecSelf detached", func(t *testing.T) {
		origExit := winExecExit
		origStart := winExecStart
		t.Cleanup(func() {
			winExecExit = origExit
			winExecStart = origStart
		})

		stateDir := t.TempDir()
		winExecExit = func(int) {}
		var captured *exec.Cmd
		winExecStart = func(cmd *exec.Cmd) error {
			captured = cmd
			return nil
		}

		if err := defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon"}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("defaultExecSelf: %v", err)
		}
		assertDetachedHiddenConsole(t, captured)
	})
}

func TestWindowsStopEventSignalsContext(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ctx, cleanup := watchStopEvent(context.Background(), stateDir)
	defer cleanup()

	if !defaultSignalStopEvent(stateDir) {
		t.Fatal("defaultSignalStopEvent returned false while watcher active")
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("watchStopEvent did not cancel context after signal")
	}
}

func TestWindowsStopEventCleanupWithoutSignal(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ctx, cleanup := watchStopEvent(context.Background(), stateDir)
	cleanup()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("expected child context canceled after cleanup")
	}
}

func TestWindowsDefaultExecSelfTaskSchedulerAndDetached(t *testing.T) {
	origExit := winExecExit
	origRun := runService
	origStart := winExecStart
	origRunning := isDaemonRunning
	origSchWait := schtasksStartupWait
	origSchPoll := schtasksStartupPoll
	schtasksStartupWait = 50 * time.Millisecond
	schtasksStartupPoll = 5 * time.Millisecond
	t.Cleanup(func() {
		winExecExit = origExit
		runService = origRun
		winExecStart = origStart
		isDaemonRunning = origRunning
		schtasksStartupWait = origSchWait
		schtasksStartupPoll = origSchPoll
	})

	t.Run("Task Scheduler restart succeeds when replacement starts", func(t *testing.T) {
		stateDir := t.TempDir()
		xmlPath := usersvc.TaskXMLPath(stateDir, windowsTaskName)
		if err := os.WriteFile(xmlPath, []byte("xml"), 0o644); err != nil {
			t.Fatal(err)
		}
		var calls []string
		started := false
		runService = func(name string, args ...string) ([]byte, error) {
			calls = append(calls, strings.Join(append([]string{name}, args...), " "))
			started = true
			return nil, nil
		}
		isDaemonRunning = func(string) bool { return started }
		detachedCalled := false
		winExecStart = func(cmd *exec.Cmd) error {
			detachedCalled = true
			return nil
		}
		exited := -1
		winExecExit = func(code int) { exited = code }

		if err := defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon"}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("defaultExecSelf: %v", err)
		}
		if exited != 0 {
			t.Errorf("winExecExit = %d, want 0", exited)
		}
		if detachedCalled {
			t.Errorf("detached fallback should not run when scheduled task started")
		}
		if len(calls) != 1 || calls[0] != "schtasks /Run /TN tunn-node" {
			t.Errorf("calls = %v, want [schtasks /Run /TN tunn-node]", calls)
		}
	})

	t.Run("Task Scheduler silent Session-0 no-op falls back to detached", func(t *testing.T) {
		stateDir := t.TempDir()
		xmlPath := usersvc.TaskXMLPath(stateDir, windowsTaskName)
		if err := os.WriteFile(xmlPath, []byte("xml"), 0o644); err != nil {
			t.Fatal(err)
		}
		lock, err := lockDaemon(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.release()

		var calls []string
		runService = func(name string, args ...string) ([]byte, error) {
			calls = append(calls, strings.Join(append([]string{name}, args...), " "))
			return nil, nil // asynchronous exit 0, but task never starts
		}
		isDaemonRunning = daemonRunning // real flock check: false after our lock is released
		var captured *exec.Cmd
		winExecStart = func(cmd *exec.Cmd) error {
			captured = cmd
			return nil
		}
		exited := -1
		winExecExit = func(code int) { exited = code }

		if err := defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon", "--relay", "tunn.sh"}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("defaultExecSelf: %v", err)
		}
		if len(calls) != 1 || calls[0] != "schtasks /Run /TN tunn-node" {
			t.Errorf("calls = %v, want [schtasks /Run /TN tunn-node]", calls)
		}
		if captured == nil {
			t.Fatal("expected detached fallback spawn when scheduled task did not start")
		}
		assertDetachedHiddenConsole(t, captured)
		if exited != 0 {
			t.Errorf("winExecExit = %d, want 0", exited)
		}
	})

	t.Run("Detached appends --log when missing", func(t *testing.T) {
		stateDir := t.TempDir()
		exited := -1
		winExecExit = func(code int) { exited = code }
		var captured *exec.Cmd
		winExecStart = func(cmd *exec.Cmd) error {
			captured = cmd
			return nil
		}
		t.Cleanup(func() { winExecStart = origStart })

		if err := defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon", "--relay", "tunn.sh"}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("defaultExecSelf: %v", err)
		}
		if exited != 0 {
			t.Errorf("winExecExit = %d, want 0", exited)
		}
		wantArgs := []string{"tunn.exe", "_daemon", "--relay", "tunn.sh", "--log", daemonLogPath(stateDir)}
		if captured == nil || !slices.Equal(captured.Args, wantArgs) {
			t.Fatalf("captured args = %v, want %v", captured.Args, wantArgs)
		}
	})

	t.Run("Detached preserves existing --log", func(t *testing.T) {
		stateDir := t.TempDir()
		exited := -1
		winExecExit = func(code int) { exited = code }
		var captured *exec.Cmd
		winExecStart = func(cmd *exec.Cmd) error {
			captured = cmd
			return nil
		}
		t.Cleanup(func() { winExecStart = origStart })

		customLog := `C:\logs\custom.log`
		if err := defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon", "--log", customLog}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("defaultExecSelf: %v", err)
		}
		if exited != 0 {
			t.Errorf("winExecExit = %d, want 0", exited)
		}
		wantArgs := []string{"tunn.exe", "_daemon", "--log", customLog}
		if captured == nil || !slices.Equal(captured.Args, wantArgs) {
			t.Fatalf("captured args = %v, want %v", captured.Args, wantArgs)
		}
	})

	t.Run("ExecSelf succeeds when supervisor already released daemon lock", func(t *testing.T) {
		stateDir := t.TempDir()
		xmlPath := usersvc.TaskXMLPath(stateDir, windowsTaskName)
		if err := os.WriteFile(xmlPath, []byte("xml"), 0o644); err != nil {
			t.Fatal(err)
		}
		lock, err := LockDaemon(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		// Supervisor releases daemon.pid before invoking ExecSelf.
		lock.Release()

		var calls []string
		started := false
		runService = func(name string, args ...string) ([]byte, error) {
			if DaemonRunning(stateDir) {
				t.Error("daemon.pid lock must already be released before schtasks /Run")
			}
			calls = append(calls, strings.Join(append([]string{name}, args...), " "))
			// Simulate replacement acquiring daemon.pid and recording its new PID.
			if err := os.WriteFile(pidFilePath(stateDir), []byte(fmt.Sprintf("%d\n", os.Getpid()+1)), 0o644); err != nil {
				t.Errorf("write replacement pid: %v", err)
			}
			started = true
			return nil, nil
		}
		isDaemonRunning = func(string) bool { return started }
		detachedCalled := false
		winExecStart = func(*exec.Cmd) error {
			detachedCalled = true
			return nil
		}
		exited := -1
		winExecExit = func(code int) { exited = code }

		if err := ExecSelf("tunn.exe", []string{"tunn.exe", "_daemon"}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("ExecSelf: %v", err)
		}
		if exited != 0 {
			t.Errorf("winExecExit = %d, want 0", exited)
		}
		if detachedCalled {
			t.Error("detached fallback should not run when scheduled task started")
		}
		if len(calls) != 1 || calls[0] != "schtasks /Run /TN tunn-node" {
			t.Errorf("calls = %v, want [schtasks /Run /TN tunn-node]", calls)
		}
	})

	t.Run("Detached spawn fallback", func(t *testing.T) {
		winExecStart = origStart
		stateDir := t.TempDir()
		exited := -1
		winExecExit = func(code int) { exited = code }

		cmdExe, err := exec.LookPath("cmd.exe")
		if err != nil {
			t.Skip("cmd.exe not found")
		}
		if err := defaultExecSelf(cmdExe, []string{cmdExe, "/c", "exit", "0"}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("defaultExecSelf detached: %v", err)
		}
		if exited != 0 {
			t.Errorf("winExecExit = %d, want 0", exited)
		}
	})
}

// withTerminfo is a no-op on Windows because Windows ConPTY does not consult
// /usr/share/terminfo (see terminfo_windows.go). Shared tests in env_test.go
// call withTerminfo so Unix tests stay hermetic while Windows uses its native
// ConPTY TERM rules.
func withTerminfo(t *testing.T, _ ...string) {
	t.Helper()
}

func decodeWinEnvBlock(t *testing.T, block []uint16) []string {
	t.Helper()
	if len(block) < 2 || block[len(block)-1] != 0 || block[len(block)-2] != 0 {
		t.Fatalf("env block is not double-NUL terminated: len=%d tail=%v", len(block), block[max(0, len(block)-4):])
	}
	var out []string
	start := 0
	for i := 0; i < len(block)-1; i++ {
		if block[i] == 0 {
			if i == start {
				break
			}
			out = append(out, string(utf16.Decode(block[start:i])))
			start = i + 1
		}
	}
	return out
}

func TestResolveTermWindows(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"dumb", "dumb"},
		{"xterm", "xterm"},
		{"xterm-256color", "xterm-256color"},
		{"xterm-ghostty", "xterm-256color"},
		{"wezterm", "xterm-256color"},
		{"kitty", "xterm-256color"},
		{"alacritty", "xterm-256color"},
	}
	for _, tc := range cases {
		if got := resolveTerm(tc.in); got != tc.want {
			t.Errorf("resolveTerm(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBuildWinEnvBlockCaseInsensitiveDedup(t *testing.T) {
	t.Parallel()
	in := []string{
		"lang=C",
		`Path=C:\old`,
		"TERM=xterm",
		"COLORTERM=truecolor",
		`=D:=D:\work`,
		`=C:=C:\home`,
		"LANG=en_US.UTF-8",
		`PATH=C:\new`,
		"term=xterm-256color",
		"colorterm=24bit",
	}
	got := decodeWinEnvBlock(t, buildWinEnvBlock(in))

	want := []string{
		`=C:=C:\home`,
		`=D:=D:\work`,
		"colorterm=24bit",
		"LANG=en_US.UTF-8",
		`PATH=C:\new`,
		"term=xterm-256color",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("buildWinEnvBlock() = %q, want %q", got, want)
	}
}

func TestBuildEnvCaseInsensitiveWindowsSSHStrip(t *testing.T) {
	// Ensure original state is restored on cleanup, then seed mixed-case keys.
	for _, k := range []string{"SSH_TTY", "SSH_CLIENT", "SSH_CONNECTION", "SSH_AUTH_SOCK"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	for k, v := range map[string]string{
		"ssh_tty":        "/dev/pts/9",
		"Ssh_Client":     "203.0.113.9 1111 2222",
		"ssh_connection": "203.0.113.9 1111 10.0.0.1 2222",
		"ssh_auth_sock":  "/stale/node/agent.sock",
	} {
		if err := os.Setenv(k, v); err != nil {
			t.Fatalf("Setenv(%s): %v", k, err)
		}
	}

	conn := fakeConn{
		remote: &net.TCPAddr{IP: net.ParseIP("198.51.100.7"), Port: 40000},
		local:  &net.TCPAddr{IP: net.ParseIP("198.51.100.8"), Port: 22},
	}
	env := buildEnv(nil, nil, "/forwarded/agent.sock", conn)

	var clients, conns, socks, ttys []string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(k) {
		case "SSH_TTY":
			ttys = append(ttys, kv)
		case "SSH_CLIENT":
			clients = append(clients, kv)
		case "SSH_CONNECTION":
			conns = append(conns, kv)
		case "SSH_AUTH_SOCK":
			socks = append(socks, kv)
		}
		if strings.Contains(v, "203.0.113.9") || strings.Contains(v, "/stale/node/agent.sock") {
			t.Errorf("stale parent SSH var leaked: %q", kv)
		}
	}
	if len(ttys) != 0 {
		t.Errorf("SSH_TTY leaked: %v", ttys)
	}
	if !slices.Equal(clients, []string{"SSH_CLIENT=198.51.100.7 40000 22"}) {
		t.Errorf("SSH_CLIENT = %v", clients)
	}
	if !slices.Equal(conns, []string{"SSH_CONNECTION=198.51.100.7 40000 198.51.100.8 22"}) {
		t.Errorf("SSH_CONNECTION = %v", conns)
	}
	if !slices.Equal(socks, []string{"SSH_AUTH_SOCK=/forwarded/agent.sock"}) {
		t.Errorf("SSH_AUTH_SOCK = %v", socks)
	}
}

func TestWindowsShellCandidatesMSIXDemoted(t *testing.T) {
	touch := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("stub"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("msix_demoted_below_powershell", func(t *testing.T) {
		root := t.TempDir()
		msixDir := filepath.Join(root, "AppData", "Local", "Microsoft", "WindowsApps")
		winPSDir := filepath.Join(root, "WindowsPowerShell", "v1.0")
		sysDir := filepath.Join(root, "System32")

		msixPwsh := filepath.Join(msixDir, "pwsh.exe")
		winPS := filepath.Join(winPSDir, "powershell.exe")
		cmdExe := filepath.Join(sysDir, "cmd.exe")
		touch(msixPwsh)
		touch(winPS)
		touch(cmdExe)

		t.Setenv("PATH", strings.Join([]string{msixDir, winPSDir, sysDir}, string(os.PathListSeparator)))
		t.Setenv("COMSPEC", cmdExe)

		cands := windowsShellCandidates()
		if len(cands) < 3 {
			t.Fatalf("candidates = %+v, want >= 3", cands)
		}
		if !sameWinPath(cands[0].path, winPS) || !cands[0].isPowerShell || cands[0].isMSIX {
			t.Errorf("cands[0] = %+v, want powershell.exe first", cands[0])
		}
		if !sameWinPath(cands[1].path, msixPwsh) || !cands[1].isPowerShell || !cands[1].isMSIX {
			t.Errorf("cands[1] = %+v, want MSIX pwsh.exe demoted below powershell.exe", cands[1])
		}
		if !sameWinPath(cands[2].path, cmdExe) || cands[2].isPowerShell {
			t.Errorf("cands[2] = %+v, want cmd.exe third", cands[2])
		}

		sh, isPS := resolveWindowsShell()
		if !sameWinPath(sh, winPS) || !isPS {
			t.Errorf("resolveWindowsShell() = (%q, %v), want (%q, true)", sh, isPS, winPS)
		}

		// Explicit --shell pwsh still honors the user's explicit choice.
		explicit := customShell("pwsh")
		if !sameWinPath(explicit.Path, msixPwsh) {
			t.Errorf("customShell(pwsh).Path = %q, want %q", explicit.Path, msixPwsh)
		}
	})

	t.Run("non_msix_pwsh_preferred_over_msix_and_powershell", func(t *testing.T) {
		root := t.TempDir()
		msixDir := filepath.Join(root, "AppData", "Local", "Microsoft", "WindowsApps")
		pwsh7Dir := filepath.Join(root, "Program Files", "PowerShell", "7")
		winPSDir := filepath.Join(root, "WindowsPowerShell", "v1.0")
		sysDir := filepath.Join(root, "System32")

		msixPwsh := filepath.Join(msixDir, "pwsh.exe")
		nonMSIXPwsh := filepath.Join(pwsh7Dir, "pwsh.exe")
		winPS := filepath.Join(winPSDir, "powershell.exe")
		cmdExe := filepath.Join(sysDir, "cmd.exe")
		touch(msixPwsh)
		touch(nonMSIXPwsh)
		touch(winPS)
		touch(cmdExe)

		// Put MSIX dir AHEAD of non-MSIX pwsh on PATH.
		t.Setenv("PATH", strings.Join([]string{msixDir, pwsh7Dir, winPSDir, sysDir}, string(os.PathListSeparator)))
		t.Setenv("COMSPEC", cmdExe)

		cands := windowsShellCandidates()
		if len(cands) < 4 {
			t.Fatalf("candidates = %+v, want >= 4", cands)
		}
		if !sameWinPath(cands[0].path, nonMSIXPwsh) || cands[0].isMSIX {
			t.Errorf("cands[0] = %+v, want non-MSIX pwsh.exe first", cands[0])
		}
		if !sameWinPath(cands[1].path, winPS) {
			t.Errorf("cands[1] = %+v, want powershell.exe second", cands[1])
		}
		if !sameWinPath(cands[2].path, msixPwsh) || !cands[2].isMSIX {
			t.Errorf("cands[2] = %+v, want MSIX pwsh.exe third", cands[2])
		}
	})
}

func TestWindowsToolhelpDescendantSweep(t *testing.T) {
	t.Parallel()
	psPath, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("powershell.exe not found")
	}

	// Start an unrelated sibling process that must NOT be killed by the sweep.
	sibling := exec.Command(psPath, "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 120")
	if err := sibling.Start(); err != nil {
		t.Fatalf("start sibling: %v", err)
	}
	siblingPID := sibling.Process.Pid
	t.Cleanup(func() {
		_ = defaultKillPID(siblingPID, psPath)
		_ = sibling.Wait()
	})

	// Start a parent outside any Job Object that spawns a sleeping grandchild.
	script := "$g = Start-Process -FilePath '" + psPath + "' -ArgumentList '-NoProfile','-NonInteractive','-Command','Start-Sleep -Seconds 120' -WindowStyle Hidden -PassThru; [Console]::Out.WriteLine('SWEEP_PIDS:' + $PID + ':' + $g.Id); [Console]::Out.Flush(); Start-Sleep -Seconds 120"
	parent := exec.Command(psPath, "-NoProfile", "-NonInteractive", "-Command", script)
	var out lockedBuf
	parent.Stdout = &out
	parent.Stderr = &out
	if err := parent.Start(); err != nil {
		t.Fatalf("start parent: %v", err)
	}
	parentPID := parent.Process.Pid
	t.Cleanup(func() {
		_ = defaultKillPID(parentPID, psPath)
		_ = parent.Wait()
	})

	pidRe := regexp.MustCompile(`SWEEP_PIDS:(\d+):(\d+)`)
	var grandchildPID int
	eventually(t, 20*time.Second, "SWEEP_PIDS output", func() bool {
		m := pidRe.FindStringSubmatch(out.String())
		if len(m) != 3 {
			return false
		}
		g, err := strconv.Atoi(m[2])
		if err != nil || g <= 0 {
			return false
		}
		grandchildPID = g
		return true
	})
	t.Cleanup(func() {
		_ = defaultKillPID(grandchildPID, psPath)
	})

	parentCreated, ok := processCreationTime(uint32(parentPID))
	if !ok {
		t.Fatalf("processCreationTime(%d) failed", parentPID)
	}

	// PID-reuse guard: a root creation timestamp newer than the grandchild must
	// not terminate the grandchild.
	futureVal := filetimeToUint64(parentCreated) + uint64(time.Hour/100)
	futureFT := windows.Filetime{
		LowDateTime:  uint32(futureVal),
		HighDateTime: uint32(futureVal >> 32),
	}
	sweepWinDescendants(uint32(parentPID), futureFT, 1)
	if !defaultPIDAlive(grandchildPID) {
		t.Fatalf("grandchild PID %d was killed despite future rootCreated (PID-reuse guard failed)", grandchildPID)
	}

	// With the real parentCreated timestamp, the grandchild is terminated while
	// the unrelated sibling stays alive.
	sweepWinDescendants(uint32(parentPID), parentCreated, 1)
	eventually(t, 5*time.Second, "grandchild PID to terminate", func() bool {
		return !defaultPIDAlive(grandchildPID)
	})
	if !defaultPIDAlive(siblingPID) {
		t.Fatalf("unrelated sibling PID %d was terminated by sweepWinDescendants", siblingPID)
	}
}

func TestWindowsShellFallbackOnCreateProcessFailure(t *testing.T) {
	psPath, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("powershell.exe not found")
	}
	cmdPath, err := exec.LookPath("cmd.exe")
	if err != nil {
		t.Skip("cmd.exe not found")
	}

	t.Run("exec_and_conpty_fallback_to_powershell", func(t *testing.T) {
		fakeDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(fakeDir, "pwsh.exe"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", strings.Join([]string{fakeDir, filepath.Dir(psPath), filepath.Dir(cmdPath)}, string(os.PathListSeparator)))
		t.Setenv("COMSPEC", cmdPath)

		srv := newInnerServer(hostKey(t), "")
		var logBuf lockedBuf
		srv.log = &logBuf
		key := signer(t)
		srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(key.PublicKey()))})

		cl, err := dial(t, srv, key)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}

		// 1. Non-interactive exec falls back to powershell.exe (v5) and logs one warning.
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		out, err := sess.Output(`Write-Output ('FALLBACK_EXEC_PS' + $PSVersionTable.PSVersion.Major)`)
		_ = sess.Close()
		if err != nil {
			t.Fatalf("exec fallback failed: %v (out=%q)", err, string(out))
		}
		if !strings.Contains(string(out), "FALLBACK_EXEC_PS5") {
			t.Fatalf("exec fallback output = %q, want FALLBACK_EXEC_PS5", string(out))
		}
		if got := strings.Count(logBuf.String(), "fell back to"); got != 1 {
			t.Errorf("fallback warning count = %d, want 1; log:\n%s", got, logBuf.String())
		}

		// 2. Non-zero exit from the working fallback shell must NOT trigger further fallback.
		sess2, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		err = sess2.Run(`exit 17`)
		_ = sess2.Close()
		var ee *ssh.ExitError
		if !errors.As(err, &ee) || ee.ExitStatus() != 17 {
			t.Fatalf("Run(exit 17) = %v, want exit 17", err)
		}

		// 3. ConPTY interactive shell falls back to powershell.exe with zero handle leaks.
		ptySess, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer ptySess.Close()
		if err := ptySess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatalf("RequestPty: %v", err)
		}
		stdin, err := ptySess.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		var ptyOut lockedBuf
		ptySess.Stdout = &ptyOut
		ptySess.Stderr = &ptyOut
		if err := ptySess.Shell(); err != nil {
			t.Fatalf("Shell: %v", err)
		}
		if _, err := io.WriteString(stdin, "Write-Output ('FALLBACK_PTY_PS' + $PSVersionTable.PSVersion.Major)\r\n"); err != nil {
			t.Fatalf("write pty cmd: %v", err)
		}
		waitForOutput(t, &ptyOut, "FALLBACK_PTY_PS5", 20*time.Second)
		if _, err := io.WriteString(stdin, "exit 0\r\n"); err != nil {
			t.Fatalf("write exit: %v", err)
		}
		if err := ptySess.Wait(); err != nil {
			t.Fatalf("ptySess.Wait: %v", err)
		}
	})

	t.Run("exec_fallback_to_cmd_exe_rebuilds_args", func(t *testing.T) {
		fakeDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(fakeDir, "pwsh.exe"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fakeDir, "powershell.exe"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", strings.Join([]string{fakeDir, filepath.Dir(cmdPath)}, string(os.PathListSeparator)))
		t.Setenv("COMSPEC", cmdPath)

		srv := newInnerServer(hostKey(t), "")
		key := signer(t)
		srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(key.PublicKey()))})

		cl, err := dial(t, srv, key)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		var stdout, stderr bytes.Buffer
		sess.Stdout = &stdout
		sess.Stderr = &stderr
		err = sess.Run(`echo CMD_FALLBACK_OK & exit 7`)
		var ee *ssh.ExitError
		if !errors.As(err, &ee) || ee.ExitStatus() != 7 {
			t.Fatalf("cmd fallback Run err = %v, want exit 7 (stdout=%q stderr=%q)", err, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "CMD_FALLBACK_OK") {
			t.Errorf("stdout = %q, want CMD_FALLBACK_OK", stdout.String())
		}
	})

	t.Run("explicit_shell_never_falls_back", func(t *testing.T) {
		fakeDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(fakeDir, "pwsh.exe"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", strings.Join([]string{fakeDir, filepath.Dir(psPath), filepath.Dir(cmdPath)}, string(os.PathListSeparator)))
		t.Setenv("COMSPEC", cmdPath)

		srv := newInnerServer(hostKey(t), "pwsh.exe")
		key := signer(t)
		srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(key.PublicKey()))})

		cl, err := dial(t, srv, key)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatalf("RequestPty: %v", err)
		}
		if err := sess.Shell(); err != nil {
			t.Fatalf("Shell: %v", err)
		}
		err = sess.Wait()
		var ee *ssh.ExitError
		if !errors.As(err, &ee) || ee.ExitStatus() != 127 {
			t.Fatalf("explicit broken --shell Wait = %v, want exit 127 (no fallback)", err)
		}
	})
}

func TestShellCommandForCandidateUsesASCIICommand(t *testing.T) {
	t.Parallel()
	psCand := winShellCandidate{path: `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`, isPowerShell: true}
	cmd := shellCommandForCandidate(psCand, `Write-Output '日本語 🚀'`)
	wantPrefix := []string{psCand.path, "-NoProfile", "-NonInteractive", "-Command"}
	if len(cmd.Args) != 5 || !slices.Equal(cmd.Args[:4], wantPrefix) {
		t.Fatalf("Args = %q, want prefix %q + script", cmd.Args, wantPrefix)
	}
	script := cmd.Args[4]
	if strings.Contains(script, "-EncodedCommand") {
		t.Errorf("script unexpectedly references -EncodedCommand: %q", script)
	}
	for i := 0; i < len(script); i++ {
		if script[i] >= 0x80 {
			t.Fatalf("non-ASCII byte 0x%x at index %d in -Command arg: %q", script[i], i, script)
		}
	}
	if strings.ContainsAny(script, `"\`) {
		t.Errorf("-Command arg should avoid double quotes and backslashes to prevent CreateProcess escaping ambiguity: %q", script)
	}

	cmdCand := winShellCandidate{path: `C:\Windows\System32\cmd.exe`, isPowerShell: false}
	cmdCmd := shellCommandForCandidate(cmdCand, `echo hi`)
	if cmdCmd.SysProcAttr == nil || !strings.Contains(cmdCmd.SysProcAttr.CmdLine, `/S /C "echo hi"`) {
		t.Fatalf("cmd.exe CmdLine = %+v, want /S /C", cmdCmd.SysProcAttr)
	}
}

func TestWindowsExecUTF8AndExitCodes(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	key := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(key.PublicKey()))})

	cl, err := dial(t, srv, key)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	t.Run("utf8_without_bom", func(t *testing.T) {
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		var stdout, stderr bytes.Buffer
		sess.Stdout = &stdout
		sess.Stderr = &stderr
		if err := sess.Run(`Write-Output '日本語 café 🚀'`); err != nil {
			t.Fatalf("Run: %v (stdout=%q stderr=%q)", err, stdout.String(), stderr.String())
		}
		out := stdout.Bytes()
		if bytes.HasPrefix(out, []byte{0xef, 0xbb, 0xbf}) {
			t.Fatalf("stdout starts with UTF-8 BOM: %x", out)
		}
		if got := strings.TrimSpace(string(out)); got != "日本語 café 🚀" {
			t.Fatalf("stdout = %q, want %q", got, "日本語 café 🚀")
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
	})

	cases := []struct {
		name        string
		cmd         string
		wantCode    int
		wantOut     string
		wantErr     string
		wantEmptyEr bool
	}{
		{"external_exit_42", `cmd.exe /c exit 42`, 42, "", "", true},
		{"trailing_comment", `cmd.exe /c exit 42 # comment`, 42, "", "", true},
		{"fail_then_succeed", `cmd.exe /c exit 42; Write-Output ok`, 0, "ok", "", true},
		{"explicit_exit_7", `exit 7`, 7, "", "", true},
		{"cmdlet_error", `Get-Item 'C:\definitely_nonexistent_tunn_path_9f8e7d'`, 1, "", "definitely_nonexistent_tunn_path_9f8e7d", false},
		{"write_error", `Write-Error 'boom'`, 1, "", "boom", false},
		{"throw_error", `throw 'boom'`, 1, "", "boom", false},
		{"stale_lastexitcode_cmdlet_error", `cmd.exe /c exit 42; Write-Output ok; Get-Item 'C:\definitely_nonexistent_tunn_path_9f8e7d'`, 1, "ok", "definitely_nonexistent_tunn_path_9f8e7d", false},
		{"using_namespace", `using namespace System.Text; Write-Output ([Encoding]::UTF8.WebName)`, 0, "utf-8", "", true},
		{"param_block", `param($v = 'PARAM_OK'); Write-Output $v`, 0, "PARAM_OK", "", true},
		{"strict_mode_external_exit_42", `Set-StrictMode -Version Latest; cmd.exe /c exit 42`, 42, "", "", true},
		{"empty_command", ``, 0, "", "", true},
		{"external_exit_0", `cmd.exe /c exit 0`, 0, "", "", true},
		{"syntax_error", `if (`, 1, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, err := cl.NewSession()
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			defer sess.Close()
			var stdout, stderr bytes.Buffer
			sess.Stdout = &stdout
			sess.Stderr = &stderr
			err = sess.Run(tc.cmd)
			if tc.wantCode == 0 {
				if err != nil {
					t.Fatalf("Run(%q) err = %v, want nil (stdout=%q stderr=%q)", tc.cmd, err, stdout.String(), stderr.String())
				}
			} else {
				var ee *ssh.ExitError
				if !errors.As(err, &ee) {
					t.Fatalf("Run(%q) err = %v (%T), want *ssh.ExitError(%d)", tc.cmd, err, err, tc.wantCode)
				}
				if ee.ExitStatus() != tc.wantCode {
					t.Fatalf("Run(%q) ExitStatus = %d, want %d (stdout=%q stderr=%q)", tc.cmd, ee.ExitStatus(), tc.wantCode, stdout.String(), stderr.String())
				}
			}
			if tc.wantOut != "" && !strings.Contains(stdout.String(), tc.wantOut) {
				t.Errorf("Run(%q) stdout = %q, want substring %q", tc.cmd, stdout.String(), tc.wantOut)
			}
			if strings.Contains(stderr.String(), "#< CLIXML") {
				t.Errorf("Run(%q) stderr polluted with CLIXML: %q", tc.cmd, stderr.String())
			}
			if tc.wantEmptyEr && stderr.Len() != 0 {
				t.Errorf("Run(%q) stderr = %q, want empty", tc.cmd, stderr.String())
			}
			if tc.wantErr != "" && !strings.Contains(stderr.String(), tc.wantErr) {
				t.Errorf("Run(%q) stderr = %q, want substring %q", tc.cmd, stderr.String(), tc.wantErr)
			}
		})
	}
}

func TestWindowsNonPTYSignalExitSignal(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	key := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(key.PublicKey()))})

	cl, err := dial(t, srv, key)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	for _, tc := range []struct {
		sig     ssh.Signal
		wantSig string
	}{
		{ssh.SIGINT, "INT"},
		{ssh.SIGTERM, "TERM"},
		{ssh.SIGKILL, "KILL"},
	} {
		t.Run(tc.wantSig, func(t *testing.T) {
			sess, err := cl.NewSession()
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			defer sess.Close()
			var out lockedBuf
			sess.Stdout = &out
			sess.Stderr = &out

			if err := sess.Start(`[Console]::Out.WriteLine('SIGNAL_READY'); [Console]::Out.Flush(); Start-Sleep -Seconds 30`); err != nil {
				t.Fatalf("Start: %v", err)
			}
			eventually(t, 15*time.Second, "SIGNAL_READY", func() bool {
				return strings.Contains(out.String(), "SIGNAL_READY")
			})

			if err := sess.Signal(tc.sig); err != nil {
				t.Fatalf("Signal(%s): %v", tc.sig, err)
			}
			waitDone := make(chan error, 1)
			go func() { waitDone <- sess.Wait() }()
			select {
			case err := <-waitDone:
				var ee *ssh.ExitError
				if !errors.As(err, &ee) {
					t.Fatalf("Wait after %s = %v (%T), want *ssh.ExitError with signal %s", tc.sig, err, err, tc.wantSig)
				}
				if ee.Signal() != tc.wantSig {
					t.Fatalf("Wait after %s: Signal() = %q, ExitStatus() = %d, want Signal() == %q", tc.sig, ee.Signal(), ee.ExitStatus(), tc.wantSig)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for non-PTY process to exit after %s", tc.sig)
			}
		})
	}
}

func TestWindowsJobTerminateNonZeroAndSignalNaturalExitGuard(t *testing.T) {
	t.Parallel()

	t.Run("winJob_Terminate_reports_nonzero_exit_code", func(t *testing.T) {
		psPath, err := exec.LookPath("powershell.exe")
		if err != nil {
			t.Skip("powershell.exe not found")
		}
		var inRead, inWrite, outRead, outWrite, errRead, errWrite windows.Handle
		if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
			t.Fatal(err)
		}
		if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
			t.Fatal(err)
		}
		if err := windows.CreatePipe(&errRead, &errWrite, nil, 0); err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(inWrite)
		defer windows.CloseHandle(outRead)
		defer windows.CloseHandle(errRead)

		cmd := exec.Command(psPath, "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 30")
		proc, err := startWinProcess(cmd, 0, inRead, outWrite, errWrite)
		_ = windows.CloseHandle(inRead)
		_ = windows.CloseHandle(outWrite)
		_ = windows.CloseHandle(errWrite)
		if err != nil {
			t.Fatalf("startWinProcess: %v", err)
		}
		defer func() {
			untrackChild(cmd)
			_ = proc.job.Close()
			proc.closeHandle()
			if cmd.Process != nil {
				_ = cmd.Process.Release()
			}
		}()

		if err := proc.job.Terminate(143); err != nil {
			t.Fatalf("job.Terminate(143): %v", err)
		}
		_ = proc.job.Close()
		code, err := proc.waitExitCode()
		if err != nil {
			t.Fatalf("waitExitCode: %v", err)
		}
		if code != 143 {
			t.Fatalf("exit code after job.Terminate(143) = %d, want 143 (must not be 0)", code)
		}
	})

	t.Run("signal_after_procDone_does_not_record_winTermSig", func(t *testing.T) {
		closedDone := make(chan struct{})
		close(closedDone)
		s := &session{}
		s.winProcDone = closedDone
		s.signal("TERM")
		if s.winTermSig != "" {
			t.Fatalf("winTermSig = %q after procDone closed, want empty", s.winTermSig)
		}
	})
}

func copyTestExeAsTunn(t *testing.T, dir string) string {
	t.Helper()
	src, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read test exe: %v", err)
	}
	dst := filepath.Join(dir, "tunn.exe")
	if err := os.WriteFile(dst, raw, 0o755); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
	return dst
}

// TestWindowsDirectDetachedLaunchCmdOnlyPath verifies on real Windows that
// installDetached spawns tunn.exe directly without relying on powershell.exe
// (even with a stripped cmd.exe-only PATH), confirms startup liveness via the
// daemon.pid flock, and surfaces immediate exit failures cleanly.
func TestWindowsDirectDetachedLaunchCmdOnlyPath(t *testing.T) {
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	// System32 contains cmd.exe but NOT powershell.exe (which lives under
	// System32\WindowsPowerShell\v1.0) or pwsh.exe.
	cmdOnlyPath := filepath.Join(sysRoot, "System32")
	t.Setenv("PATH", cmdOnlyPath)
	if _, err := exec.LookPath("cmd.exe"); err != nil {
		t.Skipf("cmd.exe not found in %s: %v", cmdOnlyPath, err)
	}
	if p, err := exec.LookPath("powershell.exe"); err == nil {
		t.Fatalf("expected powershell.exe absent from stripped PATH, found %s", p)
	}

	cacheDir := t.TempDir()
	stateDir := t.TempDir()
	tunnBin := copyTestExeAsTunn(t, cacheDir)
	markerOut := filepath.Join(t.TempDir(), "launched.txt")

	t.Setenv("TUNN_WIN_DETACHED_HELPER", "hold")
	t.Setenv("TUNN_WIN_DETACHED_STATE", stateDir)
	t.Setenv("TUNN_WIN_DETACHED_OUT", markerOut)

	var log bytes.Buffer
	cfg := Config{
		Server:     "tunn.sh",
		SSH:        []string{"ssh"},
		CacheDir:   cacheDir,
		StateDir:   stateDir,
		DataDir:    t.TempDir(),
		DirectPort: 41234,
		Log:        &log,
	}
	t.Cleanup(func() {
		_ = defaultSignalStopEvent(stateDir)
		eventually(t, 5*time.Second, "detached helper to stop", func() bool {
			return !daemonRunning(stateDir)
		})
	})

	res, err := installDetached(cfg, tunnBin, &log)
	if err != nil {
		t.Fatalf("installDetached with cmd-only PATH failed: %v", err)
	}
	if !res.Fallback {
		t.Fatalf("expected Fallback=true, got %+v", res)
	}
	if !daemonRunning(stateDir) {
		t.Fatalf("daemonRunning(stateDir) = false after installDetached returned nil")
	}
	launched, err := os.ReadFile(markerOut)
	if err != nil {
		t.Fatalf("read launched marker: %v", err)
	}
	if !strings.Contains(string(launched), "_daemon|--relay|tunn.sh|--log|"+daemonLogPath(stateDir)) {
		t.Errorf("unexpected detached argv: %q", string(launched))
	}
	if !strings.Contains(string(launched), "TUNN_DIRECT_PORT=41234") {
		t.Errorf("detached child missing TUNN_DIRECT_PORT=41234: %q", string(launched))
	}

	// Immediate exit must fail loudly rather than returning success.
	t.Run("immediate exit surfaces error", func(t *testing.T) {
		failState := t.TempDir()
		t.Setenv("TUNN_WIN_DETACHED_HELPER", "exit0")
		t.Setenv("TUNN_WIN_DETACHED_STATE", failState)
		failCfg := cfg
		failCfg.StateDir = failState
		if _, err := installDetached(failCfg, tunnBin, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "exited immediately") {
			t.Fatalf("installDetached(exit0) err = %v, want immediate exit error", err)
		}
	})
}

// TestWindowsPIDReuseGuardLive verifies on real Windows that:
//  1. A stale daemon.pid pointing to an unrelated live process (without flock
//     held) is never killed by installDetached.
//  2. defaultKillPID refuses to terminate an unrelated live process (or a
//     tunn.exe at a different path) via QueryFullProcessImageName verification.
//  3. defaultKillPID terminates a real tunn.exe when the normalized path matches.
func TestWindowsPIDReuseGuardLive(t *testing.T) {
	cmdExe, err := exec.LookPath("cmd.exe")
	if err != nil {
		t.Skipf("cmd.exe not found: %v", err)
	}
	// Start a harmless unrelated live process (cmd.exe waiting on stdin).
	unrelated := exec.Command(cmdExe, "/c", "more")
	inPipe, err := unrelated.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := unrelated.Start(); err != nil {
		t.Fatalf("start unrelated cmd.exe: %v", err)
	}
	t.Cleanup(func() {
		_ = inPipe.Close()
		if unrelated.Process != nil {
			_ = unrelated.Process.Kill()
		}
		_ = unrelated.Wait()
	})
	unrelatedPID := unrelated.Process.Pid
	if !defaultPIDAlive(unrelatedPID) {
		t.Fatalf("unrelated pid %d is not alive", unrelatedPID)
	}

	// 1. defaultKillPID must refuse to kill unrelated cmd.exe (both with and without expectedBin).
	cacheDir := t.TempDir()
	tunnBin := copyTestExeAsTunn(t, cacheDir)
	for _, wantBin := range []string{tunnBin, ""} {
		if err := defaultKillPID(unrelatedPID, wantBin); !errors.Is(err, errPIDImageMismatch) {
			t.Fatalf("defaultKillPID(cmd.exe, %q) = %v, want errPIDImageMismatch", wantBin, err)
		}
		if !defaultPIDAlive(unrelatedPID) {
			t.Fatalf("unrelated cmd.exe (pid %d) was killed despite mismatch", unrelatedPID)
		}
	}

	// 2. Stale daemon.pid (no flock held) pointing to unrelatedPID must not be killed by installDetached.
	stateDir := t.TempDir()
	if err := os.WriteFile(pidFilePath(stateDir), []byte(strconv.Itoa(unrelatedPID)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TUNN_WIN_DETACHED_HELPER", "hold")
	t.Setenv("TUNN_WIN_DETACHED_STATE", stateDir)
	t.Setenv("TUNN_WIN_DETACHED_OUT", "")
	cfg := Config{
		Server:   "tunn.sh",
		SSH:      []string{"ssh"},
		CacheDir: cacheDir,
		StateDir: stateDir,
		DataDir:  t.TempDir(),
		Log:      &bytes.Buffer{},
	}
	t.Cleanup(func() {
		_ = defaultSignalStopEvent(stateDir)
		eventually(t, 5*time.Second, "tunn helper to exit", func() bool {
			return !daemonRunning(stateDir)
		})
	})

	if _, err := installDetached(cfg, tunnBin, &bytes.Buffer{}); err != nil {
		t.Fatalf("installDetached with stale unrelated PID: %v", err)
	}
	if !defaultPIDAlive(unrelatedPID) {
		t.Fatalf("installDetached killed unrelated process (pid %d) from stale daemon.pid", unrelatedPID)
	}

	// 3. Running tunn.exe helper: wrong expectedBin path refuses; matching path terminates cleanly.
	tunnPID := readPID(pidFilePath(stateDir))
	if tunnPID <= 0 || !defaultPIDAlive(tunnPID) {
		t.Fatalf("expected live tunn helper PID, got %d", tunnPID)
	}
	wrongBin := filepath.Join(t.TempDir(), "tunn.exe")
	if err := defaultKillPID(tunnPID, wrongBin); !errors.Is(err, errPIDImageMismatch) {
		t.Fatalf("defaultKillPID(tunnPID, wrongBin) = %v, want errPIDImageMismatch", err)
	}
	if !defaultPIDAlive(tunnPID) {
		t.Fatalf("tunn helper was killed despite wrong expected path")
	}
	if err := defaultKillPID(tunnPID, tunnBin); err != nil {
		t.Fatalf("defaultKillPID(tunnPID, matching tunnBin): %v", err)
	}
	eventually(t, 5*time.Second, "matching tunn helper to terminate", func() bool {
		return !defaultPIDAlive(tunnPID)
	})
}
