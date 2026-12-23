//go:build linux

package keepawake

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"time"
)

// Test seams for linux keep-awake.
var (
	linuxInhibitBin          = "systemd-inhibit"
	linuxSysfsRoot           = "/sys/class/power_supply"
	linuxPollInterval        = 30 * time.Second
	linuxInitialBackoff      = 5 * time.Second
	linuxMaxBackoff          = 30 * time.Second
	linuxImmediateFailWindow = 500 * time.Millisecond
)

func startPlatform(ctx context.Context, cfg Config, report func(State)) func() {
	bin := linuxInhibitBin
	sysfsRoot := linuxSysfsRoot
	pollInterval := linuxPollInterval
	initBackoff := linuxInitialBackoff
	maxBackoff := linuxMaxBackoff
	immWindow := linuxImmediateFailWindow

	binPath, err := exec.LookPath(bin)
	if err != nil {
		fmt.Fprintf(cfg.Log, "tunn.sh: keep-awake unavailable (%s not found: %v)\n", bin, err)
		report(StateUnavailable)
		return func() {}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		backoff := initBackoff
		everHeld := false

		for {
			if ctx.Err() != nil {
				return
			}

			// In ModeAC, check battery/AC status before acquiring the inhibitor.
			var pollPower bool
			if cfg.Mode == ModeAC {
				hasBattery, onAC := readLinuxPowerSupply(sysfsRoot)
				pollPower = hasBattery
				if hasBattery && !onAC {
					report(StateBattery)
					if !waitForAC(ctx, sysfsRoot, pollInterval) {
						return
					}
					continue
				}
			}

			cmd := exec.Command(binPath,
				"--what=idle:sleep",
				"--who=tunn.sh",
				"--why=keep node reachable",
				"--mode=block",
				"cat",
			)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				fmt.Fprintf(cfg.Log, "tunn.sh: keep-awake unavailable (stdin pipe: %v)\n", err)
				report(StateUnavailable)
				return
			}

			started := time.Now()
			if err := cmd.Start(); err != nil {
				_ = stdin.Close()
				fmt.Fprintf(cfg.Log, "tunn.sh: keep-awake unavailable (%s start: %v)\n", filepath.Base(binPath), err)
				report(StateUnavailable)
				return
			}

			waitCh := make(chan error, 1)
			go func() { waitCh <- cmd.Wait() }()

			// Wait briefly before reporting StateActive on the very first run so
			// containers without systemd-logind degrade cleanly to StateUnavailable
			// without flapping to active first.
			if !everHeld && immWindow > 0 {
				t := time.NewTimer(immWindow)
				select {
				case <-ctx.Done():
					t.Stop()
					stopInhibitProcess(cmd, stdin, waitCh)
					return
				case err := <-waitCh:
					t.Stop()
					_ = stdin.Close()
					fmt.Fprintf(cfg.Log, "tunn.sh: keep-awake unavailable (%s exited immediately: %v)\n", filepath.Base(binPath), err)
					report(StateUnavailable)
					return
				case <-t.C:
				}
			}

			everHeld = true
			report(StateActive)

			exited, unexpectedErr := holdLinuxInhibit(ctx, cmd, stdin, waitCh, pollPower, sysfsRoot, pollInterval)
			if ctx.Err() != nil {
				return
			}
			if !exited {
				// Released cleanly because power switched to battery.
				report(StateBattery)
				if !waitForAC(ctx, sysfsRoot, pollInterval) {
					return
				}
				continue
			}

			if time.Since(started) > time.Minute {
				backoff = initBackoff
			}
			fmt.Fprintf(cfg.Log, "tunn.sh: keep-awake (%s) exited unexpectedly (%v); restarting in %s\n", filepath.Base(binPath), unexpectedErr, backoff)
			report(StateUnavailable)
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}()

	return func() { <-done }
}

// holdLinuxInhibit waits while the inhibitor process is running. It returns
// exited=true when the process exited on its own, or exited=false when the
// inhibitor was released cleanly due to switching onto battery power.
func holdLinuxInhibit(
	ctx context.Context,
	cmd *exec.Cmd,
	stdin io.WriteCloser,
	waitCh <-chan error,
	pollPower bool,
	sysfsRoot string,
	pollInterval time.Duration,
) (exited bool, err error) {
	if !pollPower {
		select {
		case <-ctx.Done():
			stopInhibitProcess(cmd, stdin, waitCh)
			return false, nil
		case err := <-waitCh:
			_ = stdin.Close()
			return true, err
		}
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			stopInhibitProcess(cmd, stdin, waitCh)
			return false, nil
		case err := <-waitCh:
			_ = stdin.Close()
			return true, err
		case <-ticker.C:
			hasBattery, onAC := readLinuxPowerSupply(sysfsRoot)
			if hasBattery && !onAC {
				stopInhibitProcess(cmd, stdin, waitCh)
				return false, nil
			}
		}
	}
}

func stopInhibitProcess(cmd *exec.Cmd, stdin io.WriteCloser, waitCh <-chan error) {
	_ = stdin.Close()
	t := time.NewTimer(2 * time.Second)
	defer t.Stop()
	select {
	case <-waitCh:
	case <-t.C:
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-waitCh
	}
}

func waitForAC(ctx context.Context, sysfsRoot string, pollInterval time.Duration) bool {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			hasBattery, onAC := readLinuxPowerSupply(sysfsRoot)
			if !hasBattery || onAC {
				return true
			}
		}
	}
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
