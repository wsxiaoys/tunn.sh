//go:build windows

package main

import (
	"sync"

	"golang.org/x/sys/windows"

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
// `tunn expose -f`, `tunn connect -f`) to a kill-on-close Job Object without
// calling FreeConsole() or setting JOB_OBJECT_LIMIT_BREAKAWAY_OK, preserving
// Ctrl-C/Ctrl-Break handling while guaranteeing child ssh/expose tunnels exit
// immediately if the terminal/IDE tab is closed or the process is killed.
func bindForegroundJobObject() {
	bindUpJobObject()
}

func bindUpJobObject() {
	upJobMu.Lock()
	defer upJobMu.Unlock()
	if upJob != nil {
		return
	}
	job, err := winjob.AttachCurrentProcess()
	if err != nil {
		return
	}
	upJob = job
	winjob.SetProcessJob(job)
}
