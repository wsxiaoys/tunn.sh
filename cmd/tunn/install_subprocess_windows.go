//go:build windows

package main

import (
	"context"
	"os/exec"
	"sync"
	"time"

	"tunn.sh/internal/winjob"
)

// runFetchRoomCmd executes cmd inside a kill-on-close Windows Job Object with
// a bounded WaitDelay so canceling ctx terminates both ssh.exe and any
// ProxyCommand grandchild (e.g. `tunn.exe _ssh443`) that inherited stdout/stderr
// pipes, preventing multi-second hangs and orphaned grandchildren.
func runFetchRoomCmd(ctx context.Context, cmd *exec.Cmd) error {
	var jobMu sync.Mutex
	var job *winjob.Job

	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		jobMu.Lock()
		j := job
		jobMu.Unlock()
		if j != nil {
			_ = j.TerminateAndClose(1)
		}
		if cmd.Process != nil {
			return cmd.Process.Kill()
		}
		return nil
	}

	if err := cmd.Start(); err != nil {
		return err
	}
	if j, err := winjob.AttachPID(cmd.Process.Pid); err == nil {
		jobMu.Lock()
		job = j
		jobMu.Unlock()
		defer func() {
			jobMu.Lock()
			j := job
			job = nil
			jobMu.Unlock()
			if j != nil {
				_ = j.TerminateAndClose(1)
			}
		}()
		if ctx.Err() != nil {
			_ = j.TerminateAndClose(1)
		}
	}
	return cmd.Wait()
}
