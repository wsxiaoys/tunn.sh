//go:build unix

package main

import (
	"os/exec"
	"syscall"
	"time"
)

func setExposeCmdCancel(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 2 * time.Second
}
