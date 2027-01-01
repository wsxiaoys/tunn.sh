//go:build unix

package cli

import (
	"os/exec"
	"syscall"
)

func detachChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func startDetached(buildCmd func() *exec.Cmd) (*exec.Cmd, error) {
	cmd := buildCmd()
	detachChild(cmd)
	return cmd, cmd.Start()
}
