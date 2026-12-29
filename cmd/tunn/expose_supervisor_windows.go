//go:build windows

package main

import (
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/winjob"
)

type exposeProc struct {
	cmd    *exec.Cmd
	mu     sync.Mutex
	job    *winjob.Job
	killed bool
	done   bool
}

func prepareExposeProc(cmd *exec.Cmd) *exposeProc {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	cmd.WaitDelay = 2 * time.Second
	ep := &exposeProc{cmd: cmd}
	cmd.Cancel = ep.Kill
	return ep
}

// Attach binds the started ssh process to a nested kill-on-close Job Object
// (best effort) so terminating or closing the job immediately reaps both ssh
// and any ProxyCommand (`tunn.exe _ssh443`) grandchildren.
func (p *exposeProc) Attach() {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	j, err := winjob.AttachPID(p.cmd.Process.Pid)
	if err != nil {
		return
	}
	p.mu.Lock()
	if p.killed || p.done {
		p.mu.Unlock()
		_ = j.TerminateAndClose(1)
		return
	}
	p.job = j
	p.mu.Unlock()
}

func (p *exposeProc) Kill() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	p.killed = true
	job := p.job
	p.job = nil
	done := p.done
	p.mu.Unlock()

	if job != nil {
		termErr := job.TerminateAndClose(1)
		if termErr == nil || done {
			return nil
		}
		if p.cmd != nil && p.cmd.Process != nil {
			return p.cmd.Process.Kill()
		}
		return termErr
	}
	if done || p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

func (p *exposeProc) Finish() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.killed = true
	p.done = true
	job := p.job
	p.job = nil
	p.mu.Unlock()
	if job != nil {
		_ = job.TerminateAndClose(1)
	}
}
