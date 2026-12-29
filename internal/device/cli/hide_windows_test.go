//go:build windows

package cli

import (
	"context"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func assertHiddenWindow(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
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

func assertNotHiddenWindow(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd.SysProcAttr == nil {
		return
	}
	if cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW != 0 {
		t.Errorf("CreationFlags = %#x, must NOT set CREATE_NO_WINDOW for interactive console caller", cmd.SysProcAttr.CreationFlags)
	}
	if cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = true, want false for interactive console caller")
	}
}

func TestResolveSSHHostnameCmdHidesWindow(t *testing.T) {
	cmd := resolveSSHHostnameCmd([]string{"ssh.exe"}, "tunn.sh")
	assertHiddenWindow(t, cmd)
}

func TestDialDiagCmdHidesWindow(t *testing.T) {
	tr := NewTransport(TransportConfig{
		Relay:  "tunn.sh",
		Target: "gpu.tunn",
		SSH:    []string{"ssh.exe"},
	})
	cmd := tr.dialDiagCmd(context.Background(), "")
	assertHiddenWindow(t, cmd)
}

func TestSyncCmdHidesWindow(t *testing.T) {
	cmd := syncCmdWithSSH("tunn.exe", "tunn.sh", `C:\cache`, `C:\state`, []string{"ssh.exe"})
	assertHiddenWindow(t, cmd)
}

func TestDetachChildHidesWindowAndSetsProcGroup(t *testing.T) {
	cmd := exec.Command("tunn.exe", "_signal")
	detachChild(cmd)
	assertHiddenWindow(t, cmd)
	if cmd.SysProcAttr.CreationFlags&windows.CREATE_NEW_PROCESS_GROUP == 0 {
		t.Errorf("CreationFlags = %#x, want CREATE_NEW_PROCESS_GROUP set", cmd.SysProcAttr.CreationFlags)
	}
}

func TestDialRelayCmdHideWindowGating(t *testing.T) {
	t.Run("interactive_with_console_preserves_console_prompts", func(t *testing.T) {
		tr := NewTransport(TransportConfig{
			Relay:      "tunn.sh",
			Target:     "gpu.tunn",
			SSH:        []string{"ssh.exe"},
			HideWindow: false,
		})
		tr.hasConsoleWindow = func() bool { return true }
		cmd := tr.dialRelayCmd(context.Background(), "")
		assertNotHiddenWindow(t, cmd)
	})

	t.Run("explicit_HideWindow_true_hides_even_with_console", func(t *testing.T) {
		tr := NewTransport(TransportConfig{
			Relay:      "tunn.sh",
			Target:     "gpu.tunn",
			SSH:        []string{"ssh.exe"},
			HideWindow: true,
		})
		tr.hasConsoleWindow = func() bool { return true }
		cmd := tr.dialRelayCmd(context.Background(), "")
		assertHiddenWindow(t, cmd)
	})

	t.Run("consoleless_parent_hides_automatically", func(t *testing.T) {
		tr := NewTransport(TransportConfig{
			Relay:      "tunn.sh",
			Target:     "gpu.tunn",
			SSH:        []string{"ssh.exe"},
			HideWindow: false,
		})
		tr.hasConsoleWindow = func() bool { return false }
		cmd := tr.dialRelayCmd(context.Background(), "")
		assertHiddenWindow(t, cmd)
	})
}
