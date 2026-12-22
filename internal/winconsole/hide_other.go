//go:build !windows

package winconsole

import "os/exec"

// HideWindow is a no-op on non-Windows platforms.
func HideWindow(*exec.Cmd) {}
