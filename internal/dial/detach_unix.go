//go:build unix

package dial

import (
	"os/exec"
	"syscall"
)

func detachChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func hideWindow(cmd *exec.Cmd) {}
