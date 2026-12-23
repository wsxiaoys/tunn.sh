package sshresolve

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"tunn.sh/internal/env"
	"tunn.sh/internal/winconsole"
)

func resolveCmd(sshCmd []string, host, port string) *exec.Cmd {
	prog := "ssh"
	var args []string
	if len(sshCmd) > 0 {
		prog = sshCmd[0]
		args = append(args, sshCmd[1:]...)
	}
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	args = append(args, "-G", host)
	cmd := exec.Command(prog, args...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	return cmd
}

// ResolveIdentity returns the expanded filesystem path of the private key
// stock ssh would use for host:port, as `ssh -G` reports it: the first
// IdentityFile in its output that exists on disk, else the first one it names,
// else "". sshCmd is the ssh command prefix (e.g. ["ssh", "-i", "/key", "-F",
// "/cfg"]); an empty prefix means plain "ssh". It runs no network I/O: `ssh -G`
// only prints the resolved config.
func ResolveIdentity(sshCmd []string, host, port string) string {
	raw := ResolveIdentityRaw(sshCmd, host, port)
	if raw == "" {
		return ""
	}
	return expandHome(raw)
}

// ResolveIdentityRaw is like ResolveIdentity, but returns the raw token
// reported by `ssh -G` without expanding a leading "~" (while still expanding
// "~" for os.Stat existence checks). Callers writing ssh_config IdentityFile
// directives use this so portable "~/.ssh/..." tokens are preserved.
func ResolveIdentityRaw(sshCmd []string, host, port string) string {
	out, err := resolveCmd(sshCmd, host, port).Output()
	if err != nil {
		return ""
	}
	first := ""
	for _, line := range strings.Split(string(out), "\n") {
		v, ok := strings.CutPrefix(strings.TrimSpace(line), "identityfile ")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if first == "" {
			first = v
		}
		if _, err := os.Stat(expandHome(v)); err == nil {
			return v
		}
	}
	return first
}

func expandHome(p string) string {
	if p != "~" && !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, `~\`) {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if p == "~" {
		return home
	}
	rest := strings.ReplaceAll(p[2:], `\`, "/")
	return filepath.Join(home, filepath.FromSlash(rest))
}
