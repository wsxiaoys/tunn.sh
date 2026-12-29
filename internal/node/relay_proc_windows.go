//go:build windows

package node

import (
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func configureRelayCmd(cmd *exec.Cmd, waitDelay time.Duration) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	cmd.Cancel = func() error {
		return killRelayProcessGroup(cmd)
	}
	cmd.WaitDelay = waitDelay
}

type relayProc struct {
	cmd    *exec.Cmd
	mu     sync.Mutex
	job    *winJob
	killed bool
	done   bool
}

func prepareRelayProc(cmd *exec.Cmd) *relayProc {
	rp := &relayProc{cmd: cmd}
	cmd.Cancel = rp.Kill
	return rp
}

// Attach binds the started ssh process to a kill-on-close Job Object (best
// effort) so closing the job terminates both ssh and any ProxyCommand
// grandchildren.
func (p *relayProc) Attach() {
	if p.cmd == nil || p.cmd.Process == nil {
		return
	}
	j, err := newKillOnCloseJob()
	if err != nil {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(p.cmd.Process.Pid))
	if err != nil {
		_ = j.Close()
		return
	}
	defer windows.CloseHandle(h)
	if err := j.Assign(h); err != nil {
		_ = j.Close()
		return
	}
	p.mu.Lock()
	if p.killed || p.done {
		p.mu.Unlock()
		_ = j.Close()
		return
	}
	p.job = j
	p.mu.Unlock()
}

func (p *relayProc) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.killed = true
	if p.job != nil {
		_ = p.job.Close()
		p.job = nil
	}
	if p.done || p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

func (p *relayProc) Finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.killed = true
	if p.job != nil {
		_ = p.job.Close()
		p.job = nil
	}
	p.done = true
}

func killRelayProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
