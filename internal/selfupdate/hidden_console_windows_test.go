//go:build windows

package selfupdate

import (
	"context"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func assertSelfupdateNoWindowConsole(t *testing.T, cmd *exec.Cmd) {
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

func TestSelfupdateHideWindowConsole(t *testing.T) {
	ctx := context.Background()

	t.Run("preflight", func(t *testing.T) {
		assertSelfupdateNoWindowConsole(t, preflightCmd(ctx, `C:\tmp\tunn-new.exe`))
	})

	t.Run("download ssh fallback", func(t *testing.T) {
		assertSelfupdateNoWindowConsole(t, downloadCmd(ctx, []string{"ssh.exe", "-T", "tunn.sh", "download"}))
	})
}
