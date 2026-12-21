//go:build unix

package node

import (
	"os"
	"os/exec"
	"path/filepath"
)

func userShell() string {
	if sh := os.Getenv("SHELL"); sh != "" {
		if _, err := os.Stat(sh); err == nil {
			return sh
		}
	}
	return "/bin/sh"
}

// loginShell is the user's shell as a login shell ("-bash").
func loginShell() *exec.Cmd {
	sh := userShell()
	cmd := exec.Command(sh)
	cmd.Args = []string{"-" + filepath.Base(sh)}
	return cmd
}

// customShell runs the node's --shell command through a login shell, so the
// login PATH applies (~/.local/bin/herdr resolves): $SHELL -l -c 'exec <cmd>'.
func customShell(c string) *exec.Cmd {
	return exec.Command(userShell(), "-l", "-c", "exec "+c)
}

// shellCommand runs a caller's command through the user's shell, like sshd.
func shellCommand(c string) *exec.Cmd {
	return exec.Command(userShell(), "-c", c)
}
