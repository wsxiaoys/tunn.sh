//go:build windows

package node

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/usersvc"
)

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
