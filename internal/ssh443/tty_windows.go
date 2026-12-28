//go:build windows

package ssh443

import (
	"io"
	"os"

	"golang.org/x/sys/windows"
)

// IsTerminalWriter reports whether w is an *os.File attached to a Windows
// console. Returns false for pipes, regular files, NUL, and non-*os.File
// writers.
func IsTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}
