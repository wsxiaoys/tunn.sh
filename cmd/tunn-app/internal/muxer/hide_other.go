//go:build !windows

package muxer

import "os/exec"

// HideWindow is a no-op on non-Windows platforms.
func HideWindow(*exec.Cmd) {}
