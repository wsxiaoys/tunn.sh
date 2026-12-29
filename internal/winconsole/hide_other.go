//go:build !windows

package winconsole

import "os/exec"

// HideWindow is a no-op on non-Windows platforms.
func HideWindow(*exec.Cmd) {}

// HasConsoleWindow reports whether the current process has a Windows console
// window. Always returns false on non-Windows platforms.
func HasConsoleWindow() bool { return false }
