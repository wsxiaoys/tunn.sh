//go:build darwin

package keepawake

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// Test seams for darwin keep-awake.
var (
	darwinCaffeinateBin  = "/usr/bin/caffeinate"
	darwinInitialBackoff = 5 * time.Second
	darwinMaxBackoff     = 30 * time.Second
)

func startPlatform(ctx context.Context, cfg Config, report func(State)) func() {
	bin := darwinCaffeinateBin
	initBackoff := darwinInitialBackoff
	maxBackoff := darwinMaxBackoff

	binPath, err := exec.LookPath(bin)
	if err != nil {
		fmt.Fprintf(cfg.Log, "tunn.sh: keep-awake unavailable (%s not found: %v)\n", bin, err)
		report(StateUnavailable)
		return func() {}
	}

	args := caffeinateArgs(cfg.Mode, os.Getpid())
	done := make(chan struct{})

	go func() {
		defer close(done)
		backoff := initBackoff
		for {
			if ctx.Err() != nil {
				return
			}

			cmd := exec.Command(binPath, args...)
			started := time.Now()
			if err := cmd.Start(); err != nil {
				fmt.Fprintf(cfg.Log, "tunn.sh: keep-awake failed to start %s (%v); retrying in %s\n", filepath.Base(binPath), err, backoff)
				report(StateUnavailable)
				if !sleepContext(ctx, backoff) {
					return
				}
				backoff = min(backoff*2, maxBackoff)
				continue
			}

			report(StateActive)

			waitCh := make(chan error, 1)
			go func() { waitCh <- cmd.Wait() }()

			select {
			case <-ctx.Done():
				_ = cmd.Process.Kill()
				<-waitCh
				return
			case err := <-waitCh:
				if ctx.Err() != nil {
					return
				}
				if time.Since(started) > time.Minute {
					backoff = initBackoff
				}
				fmt.Fprintf(cfg.Log, "tunn.sh: keep-awake (%s) exited unexpectedly (%v); restarting in %s\n", filepath.Base(binPath), err, backoff)
				report(StateUnavailable)
				if !sleepContext(ctx, backoff) {
					return
				}
				backoff = min(backoff*2, maxBackoff)
			}
		}
	}()

	return func() { <-done }
}

func caffeinateArgs(mode Mode, pid int) []string {
	flag := "-s"
	if mode == ModeAlways {
		flag = "-i"
	}
	return []string{flag, "-w", strconv.Itoa(pid)}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
