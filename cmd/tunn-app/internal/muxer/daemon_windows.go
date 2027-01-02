//go:build windows

package muxer

import (
	"context"
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

func muxerDaemonCommand(ctx context.Context, dir, name string, breakaway bool, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	flags := uint32(windows.CREATE_NEW_PROCESS_GROUP)
	if breakaway {
		flags |= windows.CREATE_BREAKAWAY_FROM_JOB
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: flags,
	}
	HideWindow(cmd)
	return cmd
}

// runDaemonCommand starts a long-lived muxer daemon broken out of tunn-app's
// per-extension Job Object so restarting tunn-app never kills user muxer
// servers or Coding Agents. If an ancestor job forbids breakaway
// (ERROR_ACCESS_DENIED), it retries cleanly without CREATE_BREAKAWAY_FROM_JOB.
func runDaemonCommand(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	out, err := muxerDaemonCommand(ctx, dir, name, true, args...).Output()
	if err != nil && errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return muxerDaemonCommand(ctx, dir, name, false, args...).Output()
	}
	return out, err
}
