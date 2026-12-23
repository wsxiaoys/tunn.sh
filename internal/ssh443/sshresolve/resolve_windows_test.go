//go:build windows

package sshresolve

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestResolveCmdHidesConsoleWindow(t *testing.T) {
	cmd := resolveCmd([]string{"ssh.exe"}, "tunn.sh", "2222")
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
