//go:build windows

package main

import (
	"io"

	"tunn.sh/internal/x/link/listener"
)

type resumeGraceSignal struct{}

func newResumeGraceSignal(_ io.Writer) *resumeGraceSignal { return &resumeGraceSignal{} }

func (*resumeGraceSignal) attach(*listener.Listener) {}

func (*resumeGraceSignal) Stop() {}

// detachDaemonConsole detaches `tunn.exe _daemon --log <path>` from any
// inherited console window so a Windows Task Scheduler task does not leave a
// visible console window on the desktop.
func detachDaemonConsole() {
	if err := upFreeConsole.Find(); err == nil {
		_, _, _ = upFreeConsole.Call()
	}
}
