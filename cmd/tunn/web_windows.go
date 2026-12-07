//go:build windows

package main

import "golang.org/x/sys/windows"

var (
	webKernel32DLL = windows.NewLazySystemDLL("kernel32.dll")
	webFreeConsole = webKernel32DLL.NewProc("FreeConsole")
)

// detachWebConsole detaches from any inherited console window so a Windows
// Task Scheduler logon task running `tunn _web --log <path>` does not leave a
// visible console window on the user's desktop.
func detachWebConsole() {
	_, _, _ = webFreeConsole.Call()
}
