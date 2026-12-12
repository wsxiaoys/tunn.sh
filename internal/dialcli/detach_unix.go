//go:build unix

package dialcli

import (
	"os/exec"
	"syscall"
)

func detachChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func hideWindow(cmd *exec.Cmd) {}
