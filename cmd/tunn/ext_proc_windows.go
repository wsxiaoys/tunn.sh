//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"

	"tunn.sh/internal/winconsole"
	"tunn.sh/internal/winjob"
)

// Test seams for verifying Windows nested winjob isolation.
var (
	winExtAllowChildBreakaway    = winjob.AllowChildBreakaway
	winExtAttachPIDWithBreakaway = winjob.AttachPIDWithBreakaway
)

// windowsExtProcess wraps a supervised extension child on Windows.
//
// P0 invariant: each extension child is spawned inside
// winjob.AllowChildBreakaway() so it breaks out of tunn _daemon's upJob
// (which lacks BREAKAWAY_OK), then assigned to a dedicated per-extension Job
// Object created with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE |
// JOB_OBJECT_LIMIT_BREAKAWAY_OK. If tunn _daemon dies, Windows still kills the
// extension atomically with zero orphans, while long-lived muxer daemons
// (hc/rex) broken out by the extension survive untouched.
type windowsExtProcess struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	job    *winjob.Job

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
	cmd.WaitDelay = grace
	winconsole.HideWindow(cmd)

	restoreBreakaway, err := winExtAllowChildBreakaway()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("winjob allow child breakaway: %w", err)
	}
	startErr := cmd.Start()
	_ = restoreBreakaway()
	if startErr != nil {
		cancel()
		return nil, startErr
	}

	job, _ := winExtAttachPIDWithBreakaway(cmd.Process.Pid)

	p := &windowsExtProcess{
		cmd:    cmd,
		cancel: cancel,
		job:    job,
		done:   make(chan struct{}),
	}
	go p.reap()
	return p, nil
}

func (p *windowsExtProcess) reap() {
	p.waitOnce.Do(func() {
		p.waitErr = p.cmd.Wait()
		p.cancel()
		if p.job != nil {
			_ = p.job.Close()
		}
		close(p.done)
	})
}

func (p *windowsExtProcess) Wait() error {
	<-p.done
	return p.waitErr
}

func (p *windowsExtProcess) Stop(grace time.Duration) error {
	if grace <= 0 {
		grace = defaultExtStopGrace
	}
	// Terminate the extension child process (and let Wait + job.Close reap).
	p.cancel()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-p.done:
		return nil
	case <-timer.C:
	}
	if p.job != nil {
		_ = p.job.TerminateAndClose(1)
	}
	<-p.done
	return nil
}
