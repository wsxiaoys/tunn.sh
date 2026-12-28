package sshresolve

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"tunn.sh/internal/env"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/winconsole"
)

func init() {
	ssh443.RegisterSSHG(RunSSHG)
}

// BuildSSHGArgs builds the executable and argument list for `ssh -G` targeting
// relay (host or host:port), honoring multi-token sshCmd prefixes (such as
// TUNN_SSH) and omitting -p for default port 22.
func BuildSSHGArgs(sshCmd []string, relay string) (string, []string) {
	prog := "ssh"
	var args []string
	if len(sshCmd) > 0 {
		prog = sshCmd[0]
		args = append(args, sshCmd[1:]...)
	}
	host, port := splitRelayHostPort(relay)
	args = append(args, "-G")
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	args = append(args, host)
	return prog, args
}

func splitRelayHostPort(relay string) (host, port string) {
	relay = strings.TrimSpace(relay)
	if relay == "" {
		return "tunn.sh", ""
	}
	if h, p, err := net.SplitHostPort(relay); err == nil {
		return h, p
	}
	if len(relay) >= 2 && relay[0] == '[' && relay[len(relay)-1] == ']' {
		return relay[1 : len(relay)-1], ""
	}
	return relay, ""
}

func resolveCmd(sshCmd []string, host, port string) *exec.Cmd {
	return resolveCmdContext(context.Background(), sshCmd, host, port)
}

func resolveCmdContext(ctx context.Context, sshCmd []string, host, port string) *exec.Cmd {
	relay := host
	if port != "" && port != "22" {
		relay = net.JoinHostPort(host, port)
	}
	prog, args := BuildSSHGArgs(sshCmd, relay)
	cmd := exec.CommandContext(ctx, prog, args...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	return cmd
}

// RunSSHG executes `ssh -G` for relay (no network I/O) and returns its stdout.
func RunSSHG(ctx context.Context, sshCmd []string, relay string) ([]byte, error) {
	host, port := splitRelayHostPort(relay)
	return resolveCmdContext(ctx, sshCmd, host, port).Output()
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
	cfg := ssh443.ParseSSHGOutput(string(out))
	first := ""
	for _, v := range cfg.IdentityFiles {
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
