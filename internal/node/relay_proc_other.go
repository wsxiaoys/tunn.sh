//go:build !unix && !windows

package node

import (
	"os/exec"
	"sync"
	"time"
)

func configureRelayCmd(cmd *exec.Cmd, waitDelay time.Duration) {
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

func (p *relayProc) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done || p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

func (p *relayProc) Finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done = true
}

func killRelayProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
