//go:build unix

package muxer

import (
	"context"
	"os/exec"
	"syscall"
)

func muxerDaemonCommand(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	HideWindow(cmd)
	return cmd
}

func runDaemonCommand(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return muxerDaemonCommand(ctx, dir, name, args...).Output()
}
