//go:build unix

package node

import (
	"os/exec"
	"sync"
	"syscall"
	"time"
)

func configureRelayCmd(cmd *exec.Cmd, waitDelay time.Duration) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		return killRelayProcessGroup(cmd)
	}
	cmd.WaitDelay = waitDelay
}

type relayProc struct {
	cmd  *exec.Cmd
	mu   sync.Mutex
	done bool
}

func prepareRelayProc(cmd *exec.Cmd) *relayProc {
	rp := &relayProc{cmd: cmd}
	cmd.Cancel = rp.Kill
	return rp
}

func (p *relayProc) Attach() {}

// Kill terminates the ssh child and its entire process group so orphaned
// ProxyCommand grandchildren (such as `tunn _ssh443`) cannot survive teardown.
func (p *relayProc) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return nil
	}
	return killRelayProcessGroup(p.cmd)
}

// Finish kills any process still lingering in the child's process group right
// after cmd.Wait returns, then marks the handle done so subsequent Close calls
// cannot signal a reused PID.
func (p *relayProc) Finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return
	}
	_ = killRelayProcessGroup(p.cmd)
	p.done = true
}

func killRelayProcessGroup(cmd *exec.Cmd) error {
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
