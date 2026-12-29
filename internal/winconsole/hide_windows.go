//go:build windows

package winconsole

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

var (
	kernel32DLL      = windows.NewLazySystemDLL("kernel32.dll")
	getConsoleWindow = kernel32DLL.NewProc("GetConsoleWindow")
)

// HideWindow configures cmd so that spawning a console-subsystem binary from a
// console-less parent (such as a Windows daemon after FreeConsole) does not
// open a visible console window or steal focus.
//
// Because DETACHED_PROCESS and CREATE_NO_WINDOW are mutually exclusive console
// control flags in CreateProcess, CREATE_NO_WINDOW is only added when
// DETACHED_PROCESS is not already set. HideWindow is always set.
func HideWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if cmd.SysProcAttr.CreationFlags&windows.DETACHED_PROCESS == 0 {
		cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	}
	cmd.SysProcAttr.HideWindow = true
}

// HasConsoleWindow reports whether the current process is attached to a
// Windows console window (GetConsoleWindow() != 0). Background daemons after
// FreeConsole, services, and console-less GUI processes return false.
func HasConsoleWindow() bool {
	if err := getConsoleWindow.Find(); err != nil {
		return false
	}
	hwnd, _, _ := getConsoleWindow.Call()
	return hwnd != 0
}
