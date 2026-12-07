//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	webKernel32DLL = windows.NewLazySystemDLL("kernel32.dll")
	webFreeConsole = webKernel32DLL.NewProc("FreeConsole")

	// webJobHandle holds the Job Object handle for the process lifetime so
	// Windows closes it only when `tunn.exe _web` exits.
	webJobHandle windows.Handle
)

// detachWebConsole detaches from any inherited console window so a Windows
// Task Scheduler logon task running `tunn _web --log <path>` does not leave a
// visible console window on the user's desktop, and binds the process to a
// kill-on-close Job Object so child ssh.exe/tunn.exe processes are cleaned up
// atomically if Task Scheduler terminates the task via `schtasks /End`.
func detachWebConsole() {
	if err := webFreeConsole.Find(); err == nil {
		_, _, _ = webFreeConsole.Call()
	}
	bindWebJobObject()
}

func bindWebJobObject() {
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
	webJobHandle = job
}
