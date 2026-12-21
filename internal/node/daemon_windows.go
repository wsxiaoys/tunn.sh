//go:build windows

package node

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

const winStillActive = 259 // STILL_ACTIVE (STATUS_PENDING)

func defaultStartDetached(line string) error {
	sh, isPS := resolveWindowsShell()
	var cmd *exec.Cmd
	if isPS {
		cmd = exec.Command(sh, "-NoProfile", "-NonInteractive", "-Command", line)
	} else {
		cmd = exec.Command(sh, "/C", line)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	return cmd.Start()
}

func defaultPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == winStillActive
}

func defaultKillPID(pid int) error {
	if pid <= 0 {
		return windows.ERROR_INVALID_PARAMETER
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, 1)
}

func isNoSuchProcess(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
}
