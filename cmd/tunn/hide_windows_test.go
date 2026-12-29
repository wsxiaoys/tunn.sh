//go:build windows

package main

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestLegacyUpServiceCmdHidesWindow(t *testing.T) {
	cmd := legacyUpServiceCmd("schtasks", "/Delete", "/TN", "tunn-up", "/F")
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
