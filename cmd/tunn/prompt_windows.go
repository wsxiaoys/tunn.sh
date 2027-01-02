//go:build windows

package main

// LoginShellName is the default interactive shell label shown by `tunn connect`
// on Windows.
func LoginShellName() string {
	return "PowerShell"
}
