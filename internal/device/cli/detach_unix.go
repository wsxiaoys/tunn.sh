//go:build unix

package cli

import (
	"os/exec"
	"syscall"

	"tunn.sh/internal/winconsole"
)

func detachChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func hideWindow(cmd *exec.Cmd) {
	winconsole.HideWindow(cmd)
}
