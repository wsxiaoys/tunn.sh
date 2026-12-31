//go:build windows

package cli

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/winconsole"
)

func detachChild(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	winconsole.HideWindow(cmd)
}

// startDetached starts a detached child process that outlives the parent.
// On Windows, it first requests CREATE_BREAKAWAY_FROM_JOB so the child
// survives closure of a parent Job Object configured with KILL_ON_JOB_CLOSE |
// BREAKAWAY_OK (standard in CI runners, IDEs, and ConPTY wrappers). When the
// parent runs inside a strict non-breakaway Job Object (e.g.
// winjob.NewKillOnClose), CreateProcess fails with ERROR_ACCESS_DENIED;
// startDetached then builds a fresh *exec.Cmd without
// CREATE_BREAKAWAY_FROM_JOB and retries once.
func startDetached(buildCmd func() *exec.Cmd) (*exec.Cmd, error) {
	cmd := buildCmd()
	detachChild(cmd)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_BREAKAWAY_FROM_JOB
	err := cmd.Start()
	if err == nil || !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return cmd, err
	}
	cmd = buildCmd()
	detachChild(cmd)
	return cmd, cmd.Start()
}
