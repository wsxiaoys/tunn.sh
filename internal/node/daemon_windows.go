//go:build windows

package node

import (
	"context"
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/winconsole"
)

const winStillActive = 259 // STILL_ACTIVE (STATUS_PENDING)

func startDetachedCmd(line string) *exec.Cmd {
	sh, isPS := resolveWindowsShell()
	var cmd *exec.Cmd
	if isPS {
		cmd = exec.Command(sh, "-NoProfile", "-NonInteractive", "-Command", line)
	} else {
		cmd = exec.Command(sh, "/C", line)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	winconsole.HideWindow(cmd)
	return cmd
}

func defaultStartDetached(line string) error {
	return startDetachedCmd(line).Start()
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

func defaultKillPID(pid int) error {
	if pid <= 0 {
		return windows.ERROR_INVALID_PARAMETER
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, 1)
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
