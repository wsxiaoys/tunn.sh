//go:build unix

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// unixExtProcess wraps a supervised extension child on Unix.
//
// P0 invariant: termination signals ONLY cmd.Process.Pid (NEVER -pgid) so
// detached muxer daemons and user Coding Agents spawned by an extension are
// never killed when the extension stops, upgrades, or restarts.
type unixExtProcess struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc

	waitOnce sync.Once
	waitErr  error
	done     chan struct{}
}

func startExtProcessOS(_ context.Context, binPath string, envv []string, stdout, stderr io.Writer, grace time.Duration) (extProcess, error) {
	if grace <= 0 {
		grace = defaultExtStopGrace
	}
	procCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, binPath)
	cmd.Env = envv
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// Strictly PID-only SIGTERM via os.Process.Signal (guarded by os.Process
	// sigMu against PID reuse after Wait, never -pgid).
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := cmd.Process.Signal(syscall.SIGTERM)
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	// If the process ignores SIGTERM or a descendant inherited a pipe fd,
	// os/exec sends PID-only SIGKILL and unblocks Wait after grace.
	cmd.WaitDelay = grace

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}

	p := &unixExtProcess{
		cmd:    cmd,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go p.reap()
	return p, nil
}

func (p *unixExtProcess) reap() {
	p.waitOnce.Do(func() {
		p.waitErr = p.cmd.Wait()
		p.cancel()
		close(p.done)
	})
}

func (p *unixExtProcess) Wait() error {
	<-p.done
	return p.waitErr
}

func (p *unixExtProcess) Stop(grace time.Duration) error {
	if grace <= 0 {
		grace = defaultExtStopGrace
	}
	// Signal PID-only SIGTERM via cmd.Cancel.
	p.cancel()

	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-p.done:
		return nil
	case <-timer.C:
	}

	// Escalate to PID-only SIGKILL via os.Process.Kill (guarded by os.Process
	// sigMu against PID reuse after Wait, NEVER -pgid) and Wait() to reap.
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	<-p.done
	return nil
}
