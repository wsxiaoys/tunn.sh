//go:build darwin || freebsd || openbsd || netbsd || dragonfly

package ssh443

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// IsTerminalWriter reports whether w is an *os.File attached to a terminal
// (TTY). Returns false for pipes, regular files, /dev/null, and non-*os.File
// writers.
func IsTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TIOCGETA)
	return err == nil
}
