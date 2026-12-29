//go:build windows

package winconsole

import (
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestHideWindowNilSysProcAttr(t *testing.T) {
	cmd := exec.Command("cmd.exe")
	HideWindow(cmd)

	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil, want non-nil")
	}
	if cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Errorf("CreationFlags = %#x, want CREATE_NO_WINDOW (%#x) set", cmd.SysProcAttr.CreationFlags, windows.CREATE_NO_WINDOW)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
}

func TestHideWindowPreservesExistingFlags(t *testing.T) {
	cmd := exec.Command("cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}
	HideWindow(cmd)

	want := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)
	if cmd.SysProcAttr.CreationFlags != want {
		t.Errorf("CreationFlags = %#x, want %#x", cmd.SysProcAttr.CreationFlags, want)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
}

func TestHideWindowDetachedProcessSkipsCreateNoWindow(t *testing.T) {
	cases := []struct {
		name  string
		flags uint32
	}{
		{
			name:  "DETACHED_PROCESS only",
			flags: windows.DETACHED_PROCESS,
		},
		{
			name:  "CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS",
			flags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("cmd.exe")
			cmd.SysProcAttr = &syscall.SysProcAttr{
				CreationFlags: tc.flags,
			}
			HideWindow(cmd)

			if cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW != 0 {
				t.Errorf("CreationFlags = %#x, must not set CREATE_NO_WINDOW when DETACHED_PROCESS is set", cmd.SysProcAttr.CreationFlags)
			}
			if cmd.SysProcAttr.CreationFlags != tc.flags {
				t.Errorf("CreationFlags = %#x, want %#x", cmd.SysProcAttr.CreationFlags, tc.flags)
			}
			if !cmd.SysProcAttr.HideWindow {
				t.Error("HideWindow = false, want true")
			}
		})
	}
}

func TestHasConsoleWindowNoPanic(t *testing.T) {
	_ = HasConsoleWindow()
}
