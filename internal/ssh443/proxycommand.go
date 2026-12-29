package ssh443

import (
	"runtime"
	"strings"
)

// IdentityFlags extracts the identity files from an ssh command prefix: the
// value after each -i/-identity, so a ProxyCommand can authenticate the :443
// upgrade with the same key stock ssh would use. An `-i<path>` glued form is
// also recognised.
func IdentityFlags(sshCmd []string) []string {
	var out []string
	for i := 0; i < len(sshCmd); i++ {
		switch {
		case sshCmd[i] == "-i" || sshCmd[i] == "-identity":
			if i+1 < len(sshCmd) {
				out = append(out, sshCmd[i+1])
				i++
			}
		case strings.HasPrefix(sshCmd[i], "-i") && len(sshCmd[i]) > 2:
			out = append(out, sshCmd[i][2:])
		}
	}
	return out
}

// HasExplicitIdentityArgs reports whether sshCmd already carries explicit
// OpenSSH identity overrides (-i / -identity, or -o IdentityFile /
// IdentityAgent / IdentitiesOnly), so callers respect explicit TUNN_SSH
// overrides.
func HasExplicitIdentityArgs(sshCmd []string) bool {
	for i := 0; i < len(sshCmd); i++ {
		arg := sshCmd[i]
		switch {
		case arg == "-i" || arg == "-identity":
			if i+1 < len(sshCmd) && strings.TrimSpace(sshCmd[i+1]) != "" {
				return true
			}
		case strings.HasPrefix(arg, "-i") && len(arg) > 2:
			return true
		case arg == "-o":
			if i+1 < len(sshCmd) {
				if isExplicitIdentityOption(sshCmd[i+1]) {
					return true
				}
				i++
			}
		case strings.HasPrefix(arg, "-o") && len(arg) > 2:
			if isExplicitIdentityOption(arg[2:]) {
				return true
			}
		}
	}
	return false
}

func isExplicitIdentityOption(opt string) bool {
	opt = strings.TrimSpace(opt)
	if opt == "" {
		return false
	}
	idx := strings.IndexAny(opt, "= 	")
	key := opt
	if idx >= 0 {
		key = opt[:idx]
	}
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "identityfile", "identityagent", "identitiesonly":
		return true
	default:
		return false
	}
}

// ProxyCommand renders the ssh ProxyCommand value that tunnels an ssh
// connection through the :443 endpoint: `<exe> _ssh443 [-i <id>]… <url>`, with
// every argument quoted for the platform's OpenSSH ProxyCommand runner.
func ProxyCommand(exe, url string, identities []string) string {
	return proxyCommandFor(runtime.GOOS, exe, url, identities)
}

// ProxyCommandWithRelay renders the ssh ProxyCommand value that tunnels an ssh
// connection directly through the :443 endpoint with an explicit relay target:
// `<exe> _ssh443 --relay <relay> [-i <id>]… <url>`. Passing --relay lets
// `_ssh443` resolve `ssh -G <relay>` (IdentityAgent, IdentityFile,
// and IdentitiesOnly) without locking into strict
// `-i` mode for non-explicit identities.
func ProxyCommandWithRelay(exe, relay, url string, identities []string) string {
	return proxyCommandWithRelayFor(runtime.GOOS, exe, "", "", relay, "", url, identities)
}

// ProxyCommandWithRelayForHost is like ProxyCommandWithRelay with an explicit
// --ssh-host for `ssh -G` identity discovery (e.g. "gpu.tunn" or "probe.tunn")
// so `Host *.tunn` callers never fall back to `Host <relay>`.
func ProxyCommandWithRelayForHost(exe, relay, configHost, url string, identities []string) string {
	return proxyCommandWithRelayFor(runtime.GOOS, exe, "", "", relay, configHost, url, identities)
}

func proxyCommandFor(goos, exe, url string, identities []string) string {
	return proxyCommandWithRelayFor(goos, exe, "", "", "", "", url, identities)
}

// AutoProxyCommand renders the ssh ProxyCommand value for CLI auto Happy
// Eyeballs mode: `<exe> _ssh443 --tcp-host %h --tcp-port %p --relay <relay> [-i <id>]… <url>`.
// OpenSSH expands %h and %p to the resolved relay host and port so `_ssh443`
// can race direct TCP against the :443 WebSocket concurrently with zero
// throwaway TCP probes and zero `ssh -G` overhead on the direct :22 fast path.
func AutoProxyCommand(exe, relay, url string, identities []string) string {
	return autoProxyCommandFor(runtime.GOOS, exe, relay, "", url, identities)
}

// AutoProxyCommandForHost is like AutoProxyCommand with an explicit --ssh-host
// for `ssh -G` identity discovery (e.g. "gpu.tunn" or "probe.tunn") so
// `Host *.tunn` callers never fall back to `Host <relay>`.
func AutoProxyCommandForHost(exe, relay, configHost, url string, identities []string) string {
	return autoProxyCommandFor(runtime.GOOS, exe, relay, configHost, url, identities)
}

func autoProxyCommandFor(goos, exe, relay, configHost, url string, identities []string) string {
	return proxyCommandWithRelayFor(goos, exe, "%h", "%p", relay, configHost, url, identities)
}

func proxyCommandWithRelayFor(goos, exe, tcpHost, tcpPort, relay, configHost, url string, identities []string) string {
	if goos == "windows" {
		parts := []string{winQuoteExe(escapeSSHTokens(strings.ReplaceAll(exe, `\`, "/"))), "_ssh443"}
		if tcpHost != "" && tcpPort != "" {
			parts = append(parts, "--tcp-host", winQuote(tcpHost), "--tcp-port", winQuote(tcpPort))
		}
		if relay != "" {
			parts = append(parts, "--relay", winQuote(escapeSSHTokens(relay)))
		}
		if configHost != "" {
			parts = append(parts, "--ssh-host", winQuote(escapeSSHTokens(configHost)))
		}
		for _, id := range identities {
			parts = append(parts, "-i", winQuote(escapeSSHTokens(strings.ReplaceAll(id, `\`, "/"))))
		}
		parts = append(parts, winQuote(escapeSSHTokens(url)))
		return strings.Join(parts, " ")
	}
	parts := []string{shellQuote(escapeSSHTokens(exe)), "_ssh443"}
	if tcpHost != "" && tcpPort != "" {
		parts = append(parts, "--tcp-host", shellQuote(tcpHost), "--tcp-port", shellQuote(tcpPort))
	}
	if relay != "" {
		parts = append(parts, "--relay", shellQuote(escapeSSHTokens(relay)))
	}
	if configHost != "" {
		parts = append(parts, "--ssh-host", shellQuote(escapeSSHTokens(configHost)))
	}
	for _, id := range identities {
		parts = append(parts, "-i", shellQuote(escapeSSHTokens(id)))
	}
	parts = append(parts, shellQuote(escapeSSHTokens(url)))
	return strings.Join(parts, " ")
}

// escapeSSHTokens doubles literal "%" characters so OpenSSH ProxyCommand token
// expansion (ssh_config(5)) passes them through literally while leaving
// OpenSSH tokens such as %h and %p untouched where intended.
func escapeSSHTokens(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

// shellQuote quotes s for /bin/sh when it contains anything that would
// otherwise be interpreted.
func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`&|;<>()*?[]{}~!#") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// winQuoteExe always double-quotes the executable path for Win32-OpenSSH
// ProxyCommand (which executes via `cmd.exe /c`). cmd.exe treats '/' in an
// unquoted command name as a switch delimiter, so a forward-slash path like
// C:/Users/.../tunn.exe fails unless wrapped in double quotes.
func winQuoteExe(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// winQuote quotes s for Win32-OpenSSH ProxyCommand using double quotes when
// needed (no POSIX single quotes).
func winQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n\"&|<>^()%!;'") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}
