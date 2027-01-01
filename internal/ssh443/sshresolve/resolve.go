package sshresolve

import (
	"context"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/winconsole"
)

// DefaultTargetProbeHost is a canonical synthetic hostname matching
// `Host *.tunn` used for `ssh -G` identity lookup when an outbound caller has
// no specific peer hostname (e.g. `tunn up` info polling, Exit Node auth,
// `tunn expose`, `tunn _sync`, or `tunn _signal`).
const DefaultTargetProbeHost = "probe" + naming.TargetSuffix

const targetSSHGTimeout = 3 * time.Second

// TargetIdentityHost returns a hostname matching `Host *.tunn` for `ssh -G`
// identity resolution: target itself (without trailing dot) when it already
// ends with ".tunn", "<target>.tunn" when target is a bare node label, or
// DefaultTargetProbeHost otherwise.
func TargetIdentityHost(target string) string {
	t := strings.TrimSuffix(strings.TrimSpace(target), ".")
	if t == "" {
		return DefaultTargetProbeHost
	}
	if strings.HasSuffix(strings.ToLower(t), naming.TargetSuffix) {
		return t
	}
	if !strings.ContainsAny(t, ".:/ \t") {
		return t + naming.TargetSuffix
	}
	return DefaultTargetProbeHost
}

// ResolveTargetSSH returns an ssh argv prefix carrying the SSH identity options
// (`IdentityFile`, `IdentitiesOnly`, `IdentityAgent`) resolved from `Host *.tunn`
// (via `ssh -G <TargetIdentityHost(target)>`), so outbound relay connections
// made on behalf of `*.tunn` (`_signal`, `resolve`, `punch`, `ssh -W`, `_sync`,
// `info --json`, `expose@<relay>`) authenticate with the `Host *.tunn` identity
// instead of falling through to `Host <relay>`.
//
// When sshCmd already contains explicit identity overrides (-i / -o IdentityFile /
// -o IdentityAgent / -o IdentitiesOnly, e.g. from TUNN_SSH), sshCmd is returned
// unchanged. On `ssh -G` failure, sshCmd is returned unchanged.
func ResolveTargetSSH(ctx context.Context, sshCmd []string, target string) []string {
	return resolveTargetSSHWith(ctx, sshCmd, target, RunSSHG)
}

func resolveTargetSSHWith(ctx context.Context, sshCmd []string, target string, runSSHG ssh443.SSHGRunner) []string {
	base := append([]string(nil), sshCmd...)
	if len(base) == 0 {
		base = []string{"ssh"}
	}
	if ssh443.HasExplicitIdentityArgs(base) {
		return base
	}
	if runSSHG == nil {
		return base
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		ctx, cancel = context.WithTimeout(ctx, targetSSHGTimeout)
		defer cancel()
	}
	out, err := runSSHG(ctx, base, TargetIdentityHost(target))
	if err != nil || len(out) == 0 {
		return base
	}
	extra := FormatSSHIdentityArgs(ssh443.ParseSSHGOutput(string(out)))
	if len(extra) == 0 {
		return base
	}
	return append(base, extra...)
}

// FormatSSHIdentityArgs converts identity directives parsed from `ssh -G` into
// OpenSSH CLI flags (`-i`, `-o IdentitiesOnly=yes|no`, `-o IdentityAgent=...`).
// OpenSSH's built-in default IdentityFile list (emitted when no IdentityFile
// directive was configured) is omitted so callers without custom `Host *.tunn`
// identity settings keep a clean argv.
func FormatSSHIdentityArgs(cfg ssh443.SSHGConfig) []string {
	return formatSSHIdentityArgsFor(runtime.GOOS, cfg)
}

func formatSSHIdentityArgsFor(goos string, cfg ssh443.SSHGConfig) []string {
	var args []string
	if len(cfg.IdentityFiles) > 0 && !isDefaultOpenSSHIdentityFiles(cfg.IdentityFiles) {
		seen := make(map[string]struct{}, len(cfg.IdentityFiles))
		for _, raw := range cfg.IdentityFiles {
			f := strings.TrimSpace(raw)
			if f == "" || strings.EqualFold(f, "none") {
				continue
			}
			if _, dup := seen[f]; dup {
				continue
			}
			seen[f] = struct{}{}
			args = append(args, "-i", f)
		}
	}
	agent := ""
	if cfg.IdentityAgentSet {
		agent = strings.TrimSpace(cfg.IdentityAgent)
	}
	if len(args) == 0 && !cfg.IdentitiesOnly && agent == "" {
		return nil
	}
	if cfg.IdentitiesOnly {
		args = append(args, "-o", "IdentitiesOnly=yes")
	} else {
		// Explicitly clear IdentitiesOnly whenever Host *.tunn emits identity
		// overrides without IdentitiesOnly yes (e.g. an agent-only config), so
		// a Host <relay> block's `IdentitiesOnly yes` cannot leak in.
		args = append(args, "-o", "IdentitiesOnly=no")
	}
	if agent != "" {
		args = append(args, "-o", "IdentityAgent="+formatIdentityAgentArg(goos, agent))
	} else {
		// Host *.tunn pinned IdentityFile/IdentitiesOnly without setting an
		// explicit IdentityAgent. Pass IdentityAgent=SSH_AUTH_SOCK explicitly
		// on all platforms (Win32-OpenSSH leaves SSH_AUTH_SOCK—defaulting to
		// \\.\pipe\openssh-ssh-agent—untouched when IdentityAgent=SSH_AUTH_SOCK)
		// so connecting to <relay> never inherits a hardware-key IdentityAgent
		// from Host <relay>.
		args = append(args, "-o", "IdentityAgent=SSH_AUTH_SOCK")
	}
	return args
}

// formatIdentityAgentArg normalizes Windows named pipe and Windows filesystem
// agent paths to forward slashes before quoting for `-o IdentityAgent=...`.
// Win32-OpenSSH unescapes backslashes in `-o` options, which otherwise turns
// `\\.\pipe\...` into `\.\pipe\...` (ERROR_PATH_NOT_FOUND). On non-Windows
// hosts, POSIX paths (including literal backslashes) are left untouched unless
// they carry an explicit backslash Windows named-pipe prefix.
func formatIdentityAgentArg(goos, agent string) string {
	if goos == "windows" || strings.Contains(agent, `\`) {
		if canon, ok := ssh443.NormalizeWindowsNamedPipe(agent); ok {
			agent = strings.ReplaceAll(canon, `\`, "/")
		} else if goos == "windows" {
			agent = strings.ReplaceAll(agent, `\`, "/")
		}
	}
	return quoteSSHOptionValue(agent)
}

func quoteSSHOptionValue(val string) string {
	if !strings.ContainsAny(val, " \t") {
		return val
	}
	return `"` + strings.ReplaceAll(val, `"`, `\"`) + `"`
}

var defaultOpenSSHIdentityNames = map[string]bool{
	"id_rsa":        true,
	"id_dsa":        true,
	"id_ecdsa":      true,
	"id_ecdsa_sk":   true,
	"id_ed25519":    true,
	"id_ed25519_sk": true,
	"id_xmss":       true,
}

func isDefaultOpenSSHIdentityFiles(files []string) bool {
	if len(files) < 3 {
		return false
	}
	for _, raw := range files {
		p := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
		idx := strings.LastIndex(p, "/.ssh/")
		if idx < 0 {
			return false
		}
		name := p[idx+len("/.ssh/"):]
		if !defaultOpenSSHIdentityNames[name] {
			return false
		}
	}
	return true
}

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
	relay = strings.TrimSpace(relay)
	if relay == "" {
		relay = "tunn.sh"
	}
	host, port := ssh443.SplitRelay(relay)
	args = append(args, "-G")
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	args = append(args, host)
	return prog, args
}

func resolveCmd(sshCmd []string, host, port string) *exec.Cmd {
	relay := host
	if port != "" && port != "22" {
		relay = net.JoinHostPort(host, port)
	}
	return runSSHGCmd(context.Background(), sshCmd, relay)
}

func runSSHGCmd(ctx context.Context, sshCmd []string, relay string) *exec.Cmd {
	prog, args := BuildSSHGArgs(sshCmd, relay)
	cmd := exec.CommandContext(ctx, prog, args...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	return cmd
}

// RunSSHG executes `ssh -G` for relay (no network I/O) and returns its stdout.
func RunSSHG(ctx context.Context, sshCmd []string, relay string) ([]byte, error) {
	return runSSHGCmd(ctx, sshCmd, relay).Output()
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
	home, _ := os.UserHomeDir()
	return ssh443.ExpandSSHPath(p, home)
}
