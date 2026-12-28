//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package ssh443

import "io"

// IsTerminalWriter reports whether w is attached to an interactive terminal.
func IsTerminalWriter(io.Writer) bool { return false }
