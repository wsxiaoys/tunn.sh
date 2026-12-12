//go:build windows

package dialcli

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

func detachChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
}

// hideWindow prevents a spawned console subprocess (such as ssh.exe from a
// detached daemon) from flashing a visible console window on Windows.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
}
