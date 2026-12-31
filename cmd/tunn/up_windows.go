//go:build windows

package main

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/node"
	"tunn.sh/internal/winjob"
)

var (
	upKernel32DLL = windows.NewLazySystemDLL("kernel32.dll")
	upFreeConsole = upKernel32DLL.NewProc("FreeConsole")

	// upJob holds the process-lifetime Job Object so Windows closes it only
	// when this process exits, atomically reaping any surviving child tree.
	upJobMu sync.Mutex
	upJob   *winjob.Job
)

// detachUpConsole detaches from any inherited console window so a Windows
// Task Scheduler logon task running `tunn _daemon --log <path>` does not leave a
// visible console window on the user's desktop, and binds the process to a
// kill-on-close Job Object so child ssh.exe/tunn.exe processes are cleaned up
// atomically if Task Scheduler terminates the task via `schtasks /End`.
func detachUpConsole() {
	if err := upFreeConsole.Find(); err == nil {
		_, _, _ = upFreeConsole.Call()
	}
	bindUpJobObject()
}

// bindForegroundJobObject binds a foreground `-f` command (`tunn up -f`,
// `tunn expose -f`, `tunn connect -f`) to a kill-on-close Job Object with
// JOB_OBJECT_LIMIT_BREAKAWAY_OK (without calling FreeConsole()), preserving
// Ctrl-C/Ctrl-Break handling and guaranteeing normal child ssh/expose tunnels
// exit immediately if the terminal/IDE tab is closed, while allowing explicit
// CREATE_BREAKAWAY_FROM_JOB spawns (self-upgrade replacement, browser launch)
// to survive parent exit.
func bindForegroundJobObject() {
	bindUpJobObject()
}

func bindUpJobObject() {
	upJobMu.Lock()
	defer upJobMu.Unlock()
	if upJob != nil {
		return
	}
	job, err := winjob.AttachCurrentProcessAllowBreakaway()
	if err != nil {
		return
	}
	upJob = job
	node.SetUpgradeJobDisarm(disarmUpJobObject)
}

func disarmUpJobObject() {
	upJobMu.Lock()
	job := upJob
	upJobMu.Unlock()
	if job != nil {
		_ = job.DisarmKillOnClose()
	}
}

func startDetachedBrowser(build func() *exec.Cmd) error {
	cmd := build()
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_BREAKAWAY_FROM_JOB
	if err := cmd.Start(); err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return build().Start()
		}
		return err
	}
	return nil
}
