//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/env"
)

var (
	upKernel32DLL = windows.NewLazySystemDLL("kernel32.dll")
	upFreeConsole = upKernel32DLL.NewProc("FreeConsole")

	// upJobHandle holds the Job Object handle for the process lifetime so
	// Windows closes it only when `tunn.exe _up` exits.
	upJobHandle windows.Handle
)

// detachUpConsole detaches from any inherited console window so a Windows
// Task Scheduler logon task running `tunn _up --log <path>` does not leave a
// visible console window on the user's desktop, and binds the process to a
// kill-on-close Job Object so child ssh.exe/tunn.exe processes are cleaned up
// atomically if Task Scheduler terminates the task via `schtasks /End`.
func detachUpConsole() {
	if err := upFreeConsole.Find(); err == nil {
		_, _, _ = upFreeConsole.Call()
	}
	bindUpJobObject()
}

func bindUpJobObject() {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	upJobHandle = job
}

// statusReport is the Windows device-only counterpart to Unix status.go's
// statusReport (Windows has no node daemon).
type statusReport struct {
	Running  bool         `json:"running"`
	PID      int          `json:"pid"`
	Mode     string       `json:"mode"`
	StateDir string       `json:"state_dir"`
	Device   deviceStatus `json:"device"`
}

func buildStatusReport(dev deviceStatus) statusReport {
	return statusReport{
		Running:  false,
		Mode:     "none",
		StateDir: env.StateDir(),
		Device:   dev,
	}
}

func defaultLocalNodeName() string { return "" }
