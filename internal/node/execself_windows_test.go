//go:build windows

package node

import (
	"errors"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func TestDefaultExecSelfBreakawayAndStrictJobFallback(t *testing.T) {
	origExit := winExecExit
	origStart := winExecStart
	t.Cleanup(func() {
		winExecExit = origExit
		winExecStart = origStart
		SetUpgradeJobDisarm(nil)
	})

	t.Run("sets_CREATE_BREAKAWAY_FROM_JOB_by_default", func(t *testing.T) {
		stateDir := t.TempDir()
		var captured *exec.Cmd
		disarmed := false
		exited := -1
		SetUpgradeJobDisarm(func() { disarmed = true })
		winExecExit = func(code int) { exited = code }
		winExecStart = func(cmd *exec.Cmd) error {
			captured = cmd
			return nil
		}

		if err := defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon"}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("defaultExecSelf: %v", err)
		}
		if exited != 0 {
			t.Fatalf("winExecExit = %d, want 0", exited)
		}
		if disarmed {
			t.Fatal("disarmUpgradeJob should not be called when breakaway succeeds")
		}
		want := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS | windows.CREATE_BREAKAWAY_FROM_JOB)
		if captured == nil || captured.SysProcAttr == nil || captured.SysProcAttr.CreationFlags&want != want {
			t.Fatalf("CreationFlags = %+v, want CREATE_NEW_PROCESS_GROUP|DETACHED_PROCESS|CREATE_BREAKAWAY_FROM_JOB", captured)
		}
	})

	t.Run("disarms_and_retries_without_breakaway_on_ERROR_ACCESS_DENIED", func(t *testing.T) {
		stateDir := t.TempDir()
		var calls []*exec.Cmd
		disarmCount := 0
		exited := -1
		SetUpgradeJobDisarm(func() { disarmCount++ })
		winExecExit = func(code int) { exited = code }
		winExecStart = func(cmd *exec.Cmd) error {
			calls = append(calls, cmd)
			if len(calls) == 1 {
				return windows.ERROR_ACCESS_DENIED
			}
			return nil
		}

		if err := defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon"}, []string{"TUNN_STATE=" + stateDir}); err != nil {
			t.Fatalf("defaultExecSelf fallback: %v", err)
		}
		if exited != 0 {
			t.Fatalf("winExecExit = %d, want 0", exited)
		}
		if disarmCount != 1 {
			t.Fatalf("disarmCount = %d, want 1", disarmCount)
		}
		if len(calls) != 2 {
			t.Fatalf("start calls = %d, want 2", len(calls))
		}
		if calls[0].SysProcAttr.CreationFlags&windows.CREATE_BREAKAWAY_FROM_JOB == 0 {
			t.Error("first attempt missing CREATE_BREAKAWAY_FROM_JOB")
		}
		if calls[1].SysProcAttr.CreationFlags&windows.CREATE_BREAKAWAY_FROM_JOB != 0 {
			t.Error("fallback attempt must omit CREATE_BREAKAWAY_FROM_JOB")
		}
	})

	t.Run("non_access_denied_fails_fast_without_disarm", func(t *testing.T) {
		stateDir := t.TempDir()
		disarmed := false
		startCalls := 0
		SetUpgradeJobDisarm(func() { disarmed = true })
		winExecExit = func(int) { t.Error("unexpected winExecExit on error") }
		winExecStart = func(*exec.Cmd) error {
			startCalls++
			return errors.New("file not found")
		}

		if err := defaultExecSelf("tunn.exe", []string{"tunn.exe", "_daemon"}, []string{"TUNN_STATE=" + stateDir}); err == nil {
			t.Fatal("defaultExecSelf = nil, want error")
		}
		if startCalls != 1 {
			t.Fatalf("startCalls = %d, want 1 (fail fast)", startCalls)
		}
		if disarmed {
			t.Fatal("disarmUpgradeJob must not be called on non-ERROR_ACCESS_DENIED errors")
		}
	})
}
