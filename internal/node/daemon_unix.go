//go:build unix

package node

import (
	"errors"
	"os/exec"
	"syscall"
)

func defaultStartDetached(line string) error {
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

func defaultPIDAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func defaultKillPID(pid int) error {
	return syscall.Kill(pid, syscall.SIGTERM)
}

func isNoSuchProcess(err error) bool {
	return errors.Is(err, syscall.ESRCH)
}
