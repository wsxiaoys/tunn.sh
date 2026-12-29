//go:build unix

package main

import (
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type exposeProc struct {
	cmd  *exec.Cmd
	mu   sync.Mutex
	done bool
}

func prepareExposeProc(cmd *exec.Cmd) *exposeProc {
	setExposeCmdCancel(cmd)
	return &exposeProc{cmd: cmd}
}

func (*exposeProc) Attach() {}

func (p *exposeProc) Finish() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.done {
		p.mu.Unlock()
		return
	}
	p.done = true
	p.mu.Unlock()
	_ = killExposeProcessGroup(p.cmd)
}

func setExposeCmdCancel(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err == nil {
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 2 * time.Second
}

func killExposeProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if cmd.SysProcAttr != nil && (cmd.SysProcAttr.Setpgid || cmd.SysProcAttr.Setsid) {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err == nil {
			return nil
		}
	}
	return cmd.Process.Kill()
}
