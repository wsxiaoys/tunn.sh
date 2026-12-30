//go:build windows

package webproxy

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/winconsole"
	"tunn.sh/internal/winjob"
)

func setProcGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	winconsole.HideWindow(cmd)
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = execWaitDelay
	}
}

type procController struct {
	cmd    *exec.Cmd
	mu     sync.Mutex
	job    *winjob.Job
	killed bool
	done   bool
}

func attachProcController(cmd *exec.Cmd) *procController {
	ctrl := &procController{cmd: cmd}
	if cmd != nil && cmd.Process != nil {
		if j, err := winjob.AttachPID(cmd.Process.Pid); err == nil {
			ctrl.job = j
		}
	}
	return ctrl
}

func (c *procController) Kill() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	c.killed = true
	job := c.job
	c.job = nil
	done := c.done
	c.mu.Unlock()

	if job != nil {
		termErr := job.TerminateAndClose(1)
		if termErr == nil || done {
			return nil
		}
		if c.cmd != nil && c.cmd.Process != nil {
			return c.cmd.Process.Kill()
		}
		return termErr
	}
	if done || c.cmd == nil || c.cmd.Process == nil {
		return nil
	}
	return c.cmd.Process.Kill()
}

func (c *procController) Finish() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.done = true
	job := c.job
	c.job = nil
	c.mu.Unlock()
	if job != nil {
		_ = job.Close()
	}
}

func isAddrInUseErr(err error) bool {
	return errors.Is(err, windows.WSAEADDRINUSE)
}
