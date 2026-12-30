//go:build unix

package webproxy

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
)

func setProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = execWaitDelay
	}
}

type procController struct {
	cmd  *exec.Cmd
	mu   sync.Mutex
	done bool
}

func attachProcController(cmd *exec.Cmd) *procController {
	return &procController{cmd: cmd}
}

func (c *procController) Kill() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	done := c.done
	c.mu.Unlock()
	if done {
		return nil
	}
	return killProcessGroup(c.cmd)
}

func (c *procController) Finish() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.done {
		c.mu.Unlock()
		return
	}
	c.done = true
	c.mu.Unlock()
	_ = killProcessGroup(c.cmd)
}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	// Kill the whole process group so an ssh ProxyCommand (`tunn dial`) child
	// dies with it. Fall back to the direct kill if the group is gone.
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func isAddrInUseErr(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}
