//go:build windows

package node

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
		_ = defaultKillPID(pid)
		_ = cmd.Wait()
	})

	if !defaultPIDAlive(pid) {
		t.Fatalf("defaultPIDAlive(child=%d) = false, want true", pid)
	}
	if err := defaultKillPID(pid); err != nil {
		t.Fatalf("defaultKillPID(%d): %v", pid, err)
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
	t.Run("startDetachedCmd", func(t *testing.T) {
		assertDetachedHiddenConsole(t, startDetachedCmd("echo ok"))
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
	t.Cleanup(func() {
		winExecExit = origExit
		runService = origRun
		winExecStart = origStart
	})

	t.Run("Task Scheduler restart", func(t *testing.T) {
		stateDir := t.TempDir()
		xmlPath := usersvc.TaskXMLPath(stateDir, windowsTaskName)
		if err := os.WriteFile(xmlPath, []byte("xml"), 0o644); err != nil {
			t.Fatal(err)
		}
		var calls []string
		runService = func(name string, args ...string) ([]byte, error) {
			calls = append(calls, strings.Join(append([]string{name}, args...), " "))
			return nil, nil
		}
		exited := -1
		winExecExit = func(code int) { exited = code }

		if err := defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon"}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("defaultExecSelf: %v", err)
		}
		if exited != 0 {
			t.Errorf("winExecExit = %d, want 0", exited)
		}
		if len(calls) != 1 || calls[0] != "schtasks /Run /TN tunn-node" {
			t.Errorf("calls = %v, want [schtasks /Run /TN tunn-node]", calls)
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
