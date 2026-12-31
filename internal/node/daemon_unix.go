//go:build unix

package node

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func defaultStartDetached(line string) error {
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

func defaultStartDetachedDirect(_ string, _ []string, _ []string) (detachedProcess, error) {
	return nil, errors.New("direct detached daemon launch is only supported on Windows")
}

func defaultPIDAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func currentProcessStartTimeFT() uint64 { return 0 }

func defaultKillPID(pid int, _ string) error {
	return syscall.Kill(pid, syscall.SIGTERM)
}

func defaultKillDaemonPID(_ string, meta pidMeta, expectedBin string) error {
	return defaultKillPID(meta.pid, expectedBin)
}

func isNoSuchProcess(err error) bool {
	return errors.Is(err, syscall.ESRCH)
}

func defaultIsElevated() bool {
	return os.Geteuid() == 0
}

func watchStopEvent(ctx context.Context, _ string) (context.Context, func()) {
	return ctx, func() {}
}

func defaultSignalStopEvent(_ string) bool {
	return false
}
