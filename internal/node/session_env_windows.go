//go:build windows

package node

import (
	"os"
	"os/exec"
	"strings"
)

// resolveWindowsShell resolves the default Windows shell in priority order:
// PowerShell 7 (pwsh.exe) -> Windows PowerShell (powershell.exe) -> COMSPEC / cmd.exe.
func resolveWindowsShell() (path string, isPowerShell bool) {
	if p, err := exec.LookPath("pwsh.exe"); err == nil {
		return p, true
	}
	if p, err := exec.LookPath("powershell.exe"); err == nil {
		return p, true
	}
	if comspec := strings.TrimSpace(os.Getenv("COMSPEC")); comspec != "" {
		if _, err := os.Stat(comspec); err == nil {
			return comspec, false
		}
	}
	if p, err := exec.LookPath("cmd.exe"); err == nil {
		return p, false
	}
	return "cmd.exe", false
}

func userShell() string {
	sh, _ := resolveWindowsShell()
	return sh
}

// The shells below back interactive/PTY sessions that the user is meant to see.
// They intentionally do NOT go through winconsole.HideWindow; only background
// daemon subprocesses are hidden.

// loginShell spawns the resolved Windows shell (PowerShell or cmd.exe) directly
// without Unix argv[0] login-shell conventions.
func loginShell() *exec.Cmd {
	return exec.Command(userShell())
}

// customShell runs the node's --shell value on Windows. If c directly names an
// executable on PATH or disk (e.g. pwsh.exe, cmd.exe), it is launched directly;
// otherwise it is executed via the default Windows shell.
func customShell(c string) *exec.Cmd {
	c = strings.TrimSpace(c)
	if c == "" {
		return loginShell()
	}
	if !strings.ContainsAny(c, " \t&|<>^;") {
		if p, err := exec.LookPath(c); err == nil {
			return exec.Command(p)
		}
	}
	sh, isPS := resolveWindowsShell()
	if isPS {
		return exec.Command(sh, "-NoProfile", "-Command", c)
	}
	return exec.Command(sh, "/C", c)
}

// shellCommand runs a non-interactive SSH exec command via the resolved
// PowerShell (-NoProfile -NonInteractive -Command <cmd>), or cmd.exe /C <cmd>
// when PowerShell is unavailable.
func shellCommand(c string) *exec.Cmd {
	sh, isPS := resolveWindowsShell()
	if isPS {
		return exec.Command(sh, "-NoProfile", "-NonInteractive", "-Command", c)
	}
	return exec.Command(sh, "/C", c)
}
