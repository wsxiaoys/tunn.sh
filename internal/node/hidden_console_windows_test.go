//go:build windows

package node

import (
	"context"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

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

	t.Run("identityFile ssh -G", func(t *testing.T) {
		assertHiddenConsoleNoWindow(t, identityCmd([]string{"ssh.exe"}, "tunn.sh", "2222"))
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
