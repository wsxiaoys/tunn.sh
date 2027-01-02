//go:build windows

package muxer

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// HideWindow configures cmd so spawning a console-subsystem binary from a
// console-less parent does not flash a visible conhost window.
// Because DETACHED_PROCESS and CREATE_NO_WINDOW are mutually exclusive in
// CreateProcess, CREATE_NO_WINDOW is only added when DETACHED_PROCESS is unset.
func HideWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if cmd.SysProcAttr.CreationFlags&windows.DETACHED_PROCESS == 0 {
		cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	}
	cmd.SysProcAttr.HideWindow = true
}
