//go:build windows

package node

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/winconsole"
)

const winStillActive = 259 // STILL_ACTIVE (STATUS_PENDING)

var (
	errPIDImageMismatch     = errors.New("refusing to terminate process: executable image does not match tunn.exe")
	errPIDStartTimeMismatch = errors.New("refusing to terminate process: process creation time does not match daemon.pid")
	errPIDLockNotHeld       = errors.New("refusing to terminate process: daemon.pid lock is no longer held")
)

func startDetachedCmd(line string) *exec.Cmd {
	sh, isPS := resolveWindowsShell()
	var cmd *exec.Cmd
	if isPS {
		cmd = exec.Command(sh, "-NoProfile", "-NonInteractive", "-Command", line)
	} else {
		cmd = exec.Command(sh, "/C", line)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
	}
	winconsole.HideWindow(cmd)
	return cmd
}

func defaultStartDetached(line string) error {
	return startDetachedCmd(line).Start()
}

// detachedDaemonCmd builds an *exec.Cmd that launches bin directly as a
// detached background daemon without invoking PowerShell or cmd.exe.
func detachedDaemonCmd(bin string, args []string, envv []string) *exec.Cmd {
	cmd := exec.Command(bin, args...)
	cmd.Env = envv
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	winconsole.HideWindow(cmd)
	return cmd
}

type winDetachedProc struct {
	cmd      *exec.Cmd
	pid      int
	done     bool
	exitErr  error
	released bool
}

func (p *winDetachedProc) PID() int { return p.pid }

func (p *winDetachedProc) Exited() (bool, error) {
	if p.done {
		return true, p.exitErr
	}
	if p.released || p.cmd == nil || p.cmd.Process == nil {
		return false, nil
	}
	if !winProcessExited(p.pid) {
		return false, nil
	}
	p.exitErr = p.cmd.Wait()
	p.done = true
	p.released = true
	return true, p.exitErr
}

func (p *winDetachedProc) Release() {
	if p.released || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	p.released = true
	_ = p.cmd.Process.Release()
}

func winProcessExited(pid int) bool {
	if pid <= 0 {
		return true
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return true
	}
	defer windows.CloseHandle(h)
	ev, err := windows.WaitForSingleObject(h, 0)
	return err != nil || ev == windows.WAIT_OBJECT_0
}

func defaultStartDetachedDirect(bin string, args []string, envv []string) (detachedProcess, error) {
	cmd := detachedDaemonCmd(bin, args, envv)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &winDetachedProc{
		cmd: cmd,
		pid: cmd.Process.Pid,
	}, nil
}

func defaultPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == winStillActive
}

func queryProcessImagePath(h windows.Handle) (string, error) {
	buf := make([]uint16, windows.MAX_PATH)
	for {
		size := uint32(len(buf))
		err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size)
		if err == nil {
			return windows.UTF16ToString(buf[:size]), nil
		}
		if errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) && len(buf) < 32768 {
			buf = make([]uint16, len(buf)*2)
			continue
		}
		return "", err
	}
}

func normalizeWinImagePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToUpper(p), `\\?\UNC\`) {
		p = `\\` + p[8:]
	} else {
		p = strings.TrimPrefix(p, `\\?\`)
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	} else if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		p = filepath.Join(dir, filepath.Base(p))
	}
	return strings.ToLower(filepath.Clean(p))
}

func matchesDaemonImagePath(actualPath, expectedBin string) bool {
	actual := normalizeWinImagePath(actualPath)
	if actual == "" {
		return false
	}
	if expected := normalizeWinImagePath(expectedBin); expected != "" {
		if actual == expected {
			return true
		}
		// Allow a running binary that was renamed aside to .old* during self-upgrade.
		return filepath.Dir(actual) == filepath.Dir(expected) &&
			strings.HasPrefix(filepath.Base(actual), filepath.Base(expected)+".old")
	}
	base := filepath.Base(actual)
	return base == "tunn.exe" || strings.HasPrefix(base, "tunn.exe.old")
}

func queryProcessStartTimeFT(h windows.Handle) (uint64, error) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0, err
	}
	return uint64(creation.HighDateTime)<<32 | uint64(creation.LowDateTime), nil
}

func currentProcessStartTimeFT() uint64 {
	ft, err := queryProcessStartTimeFT(windows.CurrentProcess())
	if err != nil {
		return 0
	}
	return ft
}

func killWinPIDVerified(pid int, expectedBin string, expectedStartFT uint64, stateDir string) error {
	if pid <= 0 {
		return windows.ERROR_INVALID_PARAMETER
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)

	if expectedStartFT != 0 {
		actualFT, err := queryProcessStartTimeFT(h)
		if err != nil {
			return fmt.Errorf("verify pid %d start time: %w", pid, err)
		}
		if actualFT != expectedStartFT {
			return fmt.Errorf("%w: pid %d start_time_ft=%d, want %d", errPIDStartTimeMismatch, pid, actualFT, expectedStartFT)
		}
	}

	actualPath, err := queryProcessImagePath(h)
	if err != nil {
		return fmt.Errorf("verify pid %d image: %w", pid, err)
	}
	if !matchesDaemonImagePath(actualPath, expectedBin) {
		return fmt.Errorf("%w: pid %d is %q", errPIDImageMismatch, pid, actualPath)
	}

	if stateDir != "" {
		// Re-verify the daemon.pid flock is still held for this exact PID
		// immediately before TerminateProcess so a legacy single-line daemon.pid
		// (without start_time_ft) cannot kill a reused PID after daemon exit.
		if !isDaemonRunning(stateDir) || readPID(pidFilePath(stateDir)) != pid {
			return fmt.Errorf("%w: pid %d", errPIDLockNotHeld, pid)
		}
	}
	return windows.TerminateProcess(h, 1)
}

func defaultKillPID(pid int, expectedBin string) error {
	return killWinPIDVerified(pid, expectedBin, 0, "")
}

func defaultKillDaemonPID(stateDir string, meta pidMeta, expectedBin string) error {
	return killWinPIDVerified(meta.pid, expectedBin, meta.startTimeFT, stateDir)
}

func isNoSuchProcess(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
}

func defaultIsElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// watchStopEvent creates a manual-reset Windows named Event
// (Local\tunn-node-stop-<hash>) for stateDir and cancels the returned context
// when Disconnect or another controller signals it, allowing Run to flush
// lease removal and clean up daemon.json before exiting.
func watchStopEvent(ctx context.Context, stateDir string) (context.Context, func()) {
	if stateDir == "" {
		return ctx, func() {}
	}
	namePtr, err := windows.UTF16PtrFromString(stopEventName(stateDir))
	if err != nil {
		return ctx, func() {}
	}
	stopEv, err := windows.CreateEvent(nil, 1, 0, namePtr)
	if err != nil {
		return ctx, func() {}
	}
	// Reset in case a stale handle in the same session left the event signaled.
	_ = windows.ResetEvent(stopEv)

	wakeEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(stopEv)
		return ctx, func() {}
	}

	childCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handles := []windows.Handle{stopEv, wakeEv}
		ev, err := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
		if err == nil && ev == windows.WAIT_OBJECT_0 {
			cancel()
		}
	}()

	cleanup := func() {
		_ = windows.SetEvent(wakeEv)
		<-done
		cancel()
		_ = windows.CloseHandle(wakeEv)
		_ = windows.CloseHandle(stopEv)
	}
	return childCtx, cleanup
}

// defaultSignalStopEvent opens and signals the daemon's named graceful-stop
// Event for stateDir. Returns true if the event existed and was signaled.
func defaultSignalStopEvent(stateDir string) bool {
	if stateDir == "" {
		return false
	}
	namePtr, err := windows.UTF16PtrFromString(stopEventName(stateDir))
	if err != nil {
		return false
	}
	h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, namePtr)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	return windows.SetEvent(h) == nil
}
