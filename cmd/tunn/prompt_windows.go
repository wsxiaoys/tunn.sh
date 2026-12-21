//go:build windows

package main

// ChooseShell is not prompted on Windows: `tunn connect` defaults directly to
// PowerShell unless --shell is explicitly passed, keeping the Windows build
// free of the TUI/Charm stack.
func ChooseShell(_ string) (command string, ok bool, err error) {
	return "", false, nil
}

// LoginShellName is the default interactive shell label shown by `tunn connect`
// on Windows.
func LoginShellName() string {
	return "PowerShell"
}
