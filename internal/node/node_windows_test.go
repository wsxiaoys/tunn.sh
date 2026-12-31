//go:build windows

package node

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/winjob"
)

func replaceWinEnv(base []string, overrides ...string) []string {
	keys := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if k, _, ok := strings.Cut(kv, "="); ok {
			keys[strings.ToUpper(k)] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, drop := keys[strings.ToUpper(k)]; drop {
				continue
			}
		}
		out = append(out, kv)
	}
	return append(out, overrides...)
}

func writeWinTestPIDFile(path string, pid int) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(pid)), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func waitForWinTestPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n > 0 {
				return n
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pid file %s", path)
	return 0
}

func TestNodeWinExecSelfHelper(t *testing.T) {
	mode := os.Getenv("TUNN_NODE_EXEC_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "sleeper":
		if pidFile := os.Getenv("TUNN_NODE_EXEC_PIDFILE"); pidFile != "" {
			if err := writeWinTestPIDFile(pidFile, os.Getpid()); err != nil {
				os.Exit(20)
			}
		}
		time.Sleep(30 * time.Second)
	case "execself-parent":
		job, err := winjob.AttachCurrentProcess()
		if err != nil {
			os.Exit(21)
		}
		winjob.SetProcessJob(job)
		exe, err := os.Executable()
		if err != nil {
			os.Exit(22)
		}
		childEnv := replaceWinEnv(os.Environ(), "TUNN_NODE_EXEC_HELPER=sleeper")
		// Include "-- --log unused" so Go's test binary ignores the trailing
		// arguments while hasLogFlag sees --log and does not append another.
		if err := defaultExecSelf(exe, []string{exe, "-test.run=^TestNodeWinExecSelfHelper$", "--", "--log", "unused"}, childEnv); err != nil {
			os.Exit(23)
		}
		os.Exit(24)
	case "failed-execself-parent":
		job, err := winjob.AttachCurrentProcess()
		if err != nil {
			os.Exit(31)
		}
		winjob.SetProcessJob(job)
		missing := filepath.Join(os.Getenv("TUNN_STATE"), "missing-replacement-tunn.exe")
		if err := defaultExecSelf(missing, []string{missing, "_daemon"}, os.Environ()); err == nil {
			os.Exit(32)
		}
		exe, err := os.Executable()
		if err != nil {
			os.Exit(33)
		}
		// Spawn a subsequent child after the failed defaultExecSelf; because
		// defaultExecSelf restored KILL_ON_JOB_CLOSE (clearing SILENT_BREAKAWAY_OK),
		// this child must inherit job and be killed when this process exits.
		child := exec.Command(exe, "-test.run=^TestNodeWinExecSelfHelper$")
		child.Env = replaceWinEnv(os.Environ(),
			"TUNN_NODE_EXEC_HELPER=sleeper",
			"TUNN_NODE_EXEC_PIDFILE=",
		)
		if err := child.Start(); err != nil {
			os.Exit(34)
		}
		if err := writeWinTestPIDFile(os.Getenv("TUNN_NODE_EXEC_PIDFILE"), child.Process.Pid); err != nil {
			_ = child.Process.Kill()
			os.Exit(35)
		}
		_, _ = io.ReadAll(os.Stdin)
		os.Exit(0)
	}
	os.Exit(0)
}

func TestDefaultExecSelfBreakawayHooks(t *testing.T) {
	origExit := winExecExit
	origStart := winExecStart
	origBreakaway := winAllowChildBreakaway
	origRun := runService
	origRunning := isDaemonRunning
	origSchWait := schtasksStartupWait
	origSchPoll := schtasksStartupPoll
	schtasksStartupWait = 20 * time.Millisecond
	schtasksStartupPoll = 5 * time.Millisecond
	t.Cleanup(func() {
		winExecExit = origExit
		winExecStart = origStart
		winAllowChildBreakaway = origBreakaway
		runService = origRun
		isDaemonRunning = origRunning
		schtasksStartupWait = origSchWait
		schtasksStartupPoll = origSchPoll
	})

	t.Run("start error restores breakaway and reacquires lock", func(t *testing.T) {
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

		runService = func(string, ...string) ([]byte, error) {
			return nil, errors.New("schtasks failed")
		}
		isDaemonRunning = daemonRunning

		var events []string
		winAllowChildBreakaway = func() (func() error, error) {
			events = append(events, "enable")
			return func() error {
				events = append(events, "restore")
				return nil
			}, nil
		}
		startErr := errors.New("spawn failed")
		winExecStart = func(cmd *exec.Cmd) error {
			events = append(events, "start")
			assertDetachedHiddenConsole(t, cmd)
			return startErr
		}
		exitCalled := false
		winExecExit = func(int) { exitCalled = true }

		err = defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon"}, []string{"TUNN_STATE=" + stateDir})
		if !errors.Is(err, startErr) {
			t.Fatalf("defaultExecSelf err = %v, want %v", err, startErr)
		}
		if exitCalled {
			t.Error("winExecExit must not be called on winExecStart error")
		}
		wantEvents := "enable,start,restore"
		if got := strings.Join(events, ","); got != wantEvents {
			t.Fatalf("events = %q, want %q", got, wantEvents)
		}
		if !daemonRunning(stateDir) {
			t.Error("daemon lock was not reacquired after winExecStart failure")
		}
	})

	t.Run("start success enables and restores breakaway before exit", func(t *testing.T) {
		stateDir := t.TempDir()
		var events []string
		winAllowChildBreakaway = func() (func() error, error) {
			events = append(events, "enable")
			return func() error {
				events = append(events, "restore")
				return nil
			}, nil
		}
		winExecStart = func(cmd *exec.Cmd) error {
			events = append(events, "start")
			assertDetachedHiddenConsole(t, cmd)
			return nil
		}
		winExecExit = func(code int) {
			events = append(events, "exit:"+strconv.Itoa(code))
		}

		if err := defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon"}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("defaultExecSelf: %v", err)
		}
		wantEvents := "enable,start,restore,exit:0"
		if got := strings.Join(events, ","); got != wantEvents {
			t.Fatalf("events = %q, want %q", got, wantEvents)
		}
	})

	t.Run("breakaway error aborts before start and reacquires lock", func(t *testing.T) {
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

		runService = func(string, ...string) ([]byte, error) {
			return nil, errors.New("schtasks failed")
		}
		isDaemonRunning = daemonRunning

		breakErr := errors.New("SetInformationJobObject failed")
		winAllowChildBreakaway = func() (func() error, error) {
			return nil, breakErr
		}
		startCalled := false
		winExecStart = func(*exec.Cmd) error {
			startCalled = true
			return nil
		}
		exitCalled := false
		winExecExit = func(int) { exitCalled = true }

		err = defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon"}, []string{"TUNN_STATE=" + stateDir})
		if !errors.Is(err, breakErr) {
			t.Fatalf("defaultExecSelf err = %v, want %v", err, breakErr)
		}
		if startCalled {
			t.Error("winExecStart must not be called when AllowChildBreakaway fails")
		}
		if exitCalled {
			t.Error("winExecExit must not be called when AllowChildBreakaway fails")
		}
		if !daemonRunning(stateDir) {
			t.Error("daemon lock was not reacquired after AllowChildBreakaway failure")
		}
	})
}

func TestDefaultExecSelfDetachedChildSurvivesUpJobClose(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(tmpDir, "replacement.pid")

	parent := exec.Command(exe, "-test.run=^TestNodeWinExecSelfHelper$")
	parent.Env = replaceWinEnv(os.Environ(),
		"TUNN_NODE_EXEC_HELPER=execself-parent",
		"TUNN_NODE_EXEC_PIDFILE="+pidFile,
		"TUNN_STATE="+stateDir,
	)
	if err := parent.Start(); err != nil {
		t.Fatalf("Start parent: %v", err)
	}
	parentDone := make(chan struct{})
	var parentErr error
	go func() {
		parentErr = parent.Wait()
		close(parentDone)
	}()
	t.Cleanup(func() {
		if parent.Process != nil {
			_ = parent.Process.Kill()
		}
		<-parentDone
	})

	select {
	case <-parentDone:
		if parentErr != nil {
			t.Fatalf("parent exited with error: %v", parentErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent did not exit within 5s after defaultExecSelf")
	}

	childPID := waitForWinTestPIDFile(t, pidFile, 5*time.Second)
	childH, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(childPID))
	if err != nil {
		t.Fatalf("OpenProcess(replacement %d): %v", childPID, err)
	}
	t.Cleanup(func() {
		_ = windows.TerminateProcess(childH, 1)
		_, _ = windows.WaitForSingleObject(childH, 2000)
		_ = windows.CloseHandle(childH)
	})

	ev, err := windows.WaitForSingleObject(childH, 300)
	if err != nil {
		t.Fatalf("WaitForSingleObject(replacement %d): %v", childPID, err)
	}
	if ev != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("replacement child pid %d died after parent upJob closed (event=%d)", childPID, ev)
	}
}

func TestDefaultExecSelfFailedStartRestoresKillOnClose(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(tmpDir, "subsequent.pid")

	parent := exec.Command(exe, "-test.run=^TestNodeWinExecSelfHelper$")
	parent.Env = replaceWinEnv(os.Environ(),
		"TUNN_NODE_EXEC_HELPER=failed-execself-parent",
		"TUNN_NODE_EXEC_PIDFILE="+pidFile,
		"TUNN_STATE="+stateDir,
	)
	stdin, err := parent.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := parent.Start(); err != nil {
		t.Fatalf("Start parent: %v", err)
	}
	parentDone := make(chan struct{})
	var parentErr error
	go func() {
		parentErr = parent.Wait()
		close(parentDone)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		if parent.Process != nil {
			_ = parent.Process.Kill()
		}
		<-parentDone
	})

	childPID := waitForWinTestPIDFile(t, pidFile, 5*time.Second)
	childH, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(childPID))
	if err != nil {
		t.Fatalf("OpenProcess(subsequent %d): %v", childPID, err)
	}
	t.Cleanup(func() {
		_ = windows.TerminateProcess(childH, 1)
		_, _ = windows.WaitForSingleObject(childH, 2000)
		_ = windows.CloseHandle(childH)
	})

	if ev, err := windows.WaitForSingleObject(childH, 0); err != nil || ev != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("subsequent child pid %d not running before parent exit (ev=%d, err=%v)", childPID, ev, err)
	}

	if err := stdin.Close(); err != nil {
		t.Fatalf("close parent stdin: %v", err)
	}
	select {
	case <-parentDone:
		if parentErr != nil {
			t.Fatalf("parent exited with error: %v", parentErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent did not exit within 5s")
	}

	ev, err := windows.WaitForSingleObject(childH, 2000)
	if err != nil {
		t.Fatalf("WaitForSingleObject(subsequent %d): %v", childPID, err)
	}
	if ev != windows.WAIT_OBJECT_0 {
		t.Fatalf("subsequent child pid %d survived upJob close after failed defaultExecSelf (event=%d)", childPID, ev)
	}
}
