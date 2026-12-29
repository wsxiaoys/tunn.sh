package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// The warm signal proxy is an *authenticated* stream — every op funnelled onto
// it is performed as the principal the upstream `ssh <relay> signal` child
// authenticated as. Its Unix socket and spawn lock are therefore keyed on the
// identity tuple (relay, ssh command prefix, $HOME, ssh-agent socket) rather
// than on the relay alone, so two identities of the same uid never share one
// authenticated upstream.
//
// Upgrade note: a client of this build computes a name that includes the
// identity, so it never dials the legacy relay-only socket a still-running
// proxy from an older build is listening on; that proxy is simply unreferenced,
// and it idles out (SignalIdleDefault) or exits on upstream EOF. Nothing
// unlinks the legacy name on purpose — it may still be serving an older client,
// and once unreferenced it is harmless.

// signalSSHCmd is the ssh command prefix the upstream `ssh <relay> signal` runs
// with: $TUNN_SSH when set, else ["ssh"]. The caller passes it and `tunn
// _signal` re-derives it from the same environment, so both halves key on the
// same argv.
func signalSSHCmd() []string {
	if f := strings.Fields(os.Getenv("TUNN_SSH")); len(f) > 0 {
		return f
	}
	return []string{"ssh"}
}

func envHome() string {
	if home := os.Getenv("HOME"); home != "" {
		return home
	}
	return os.Getenv("USERPROFILE")
}

// formatSignalIdentity produces the canonical descriptor of the authenticated
// principal the upstream `ssh <relay> signal` will run as: the relay, the ssh
// command prefix (which carries an explicit -i / -F / -o), $HOME (which
// anchors ~/.ssh/config and the default identity files) and the ssh-agent
// socket. $HOME is what makes the resolved IdentityFiles part of the key
// without shelling out to `ssh -G` (itself ambient, and a subprocess per op):
// OpenSSH resolves its config and default keys relative to $HOME, and any
// explicit identity override rides in the argv prefix.
func formatSignalIdentity(relay string, sshCmd []string, home, agentSock string) string {
	var b strings.Builder
	b.WriteString("relay\x00")
	b.WriteString(relay)
	b.WriteString("\nssh")
	for _, a := range sshCmd {
		b.WriteString("\x00")
		b.WriteString(a)
	}
	b.WriteString("\nhome\x00")
	b.WriteString(home)
	b.WriteString("\nagent\x00")
	b.WriteString(agentSock)
	return b.String()
}

const winDefaultSSHAgentPipe = `\\.\pipe\openssh-ssh-agent`

// normalizeAgentSock canonicalizes SSH_AUTH_SOCK for the signal identity key.
// On Windows, Win32-OpenSSH injects SSH_AUTH_SOCK=\\.\pipe\openssh-ssh-agent
// into ProxyCommand children, while PowerShell / cmd runs with SSH_AUTH_SOCK=""
// and still talks to that same default Windows OpenSSH agent pipe. Treating the
// default pipe as "" on Windows ensures both environments compute the same
// identity key and share one warm `_signal` proxy.
func normalizeAgentSock(goos, sock string) string {
	if goos == "windows" && strings.EqualFold(sock, winDefaultSSHAgentPipe) {
		return ""
	}
	return sock
}

func (c signalClient) dir() string {
	if c.runtimeDir != "" {
		return c.runtimeDir
	}
	return runtimeDir()
}

func (c signalClient) ensureDir() (string, error) {
	dir := c.dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// sshCmdUsesAmbientAuthSock reports whether an upstream ssh invocation with
// sshCmd can consult the ambient SSH_AUTH_SOCK environment variable.
//
// OpenSSH evaluates -o options first-match-wins. When sshCmd carries an
// explicit IdentityAgent override that does not reference SSH_AUTH_SOCK (such
// as IdentityAgent=none or a literal socket/pipe path), OpenSSH ignores
// $SSH_AUTH_SOCK completely, so varying per-tab SSH_AUTH_SOCK values do not
// change the authenticated upstream principal and should share one warm proxy.
func sshCmdUsesAmbientAuthSock(sshCmd []string) bool {
	val, ok := firstExplicitIdentityAgent(sshCmd)
	if !ok {
		return true
	}
	return identityAgentUsesAuthSock(val)
}

// firstExplicitIdentityAgent scans sshCmd[1:] using OpenSSH getopt rules and
// returns the first explicit -o IdentityAgent value (first-match-wins). It
// stops at "--", at the first positional argument, or at any unknown option
// (failing closed so ambient SSH_AUTH_SOCK stays part of the identity key).
func firstExplicitIdentityAgent(sshCmd []string) (string, bool) {
	for i := 1; i < len(sshCmd); i++ {
		arg := sshCmd[i]
		if arg == "--" || len(arg) < 2 || arg[0] != '-' {
			break
		}
		if strings.HasPrefix(arg, "--") {
			break
		}
		if arg == "-identity" {
			i++
			continue
		}
		for j := 1; j < len(arg); j++ {
			ch := arg[j]
			if ch == 'o' {
				var opt string
				if j+1 < len(arg) {
					opt = arg[j+1:]
				} else if i+1 < len(sshCmd) {
					i++
					opt = sshCmd[i]
				} else {
					return "", false
				}
				if val, matched := parseIdentityAgentOption(opt); matched {
					if val == "" {
						return "", false
					}
					return val, true
				}
				break
			}
			if sshOptionTakesArg(ch) {
				if j+1 == len(arg) {
					i++
				}
				break
			}
			if !sshBoolOption(ch) {
				return "", false
			}
		}
	}
	return "", false
}

// sshOptionTakesArg reports whether OpenSSH short option ch consumes an argument.
func sshOptionTakesArg(ch byte) bool {
	return strings.IndexByte("BbcDEeFIiJLlmOoPpQRSWw", ch) >= 0
}

// sshBoolOption reports whether OpenSSH short option ch is a boolean flag.
func sshBoolOption(ch byte) bool {
	return strings.IndexByte("1246AaCfGgKkMNnqsTtVvXxYy", ch) >= 0
}

// parseIdentityAgentOption parses an OpenSSH -o option string and reports
// whether it names IdentityAgent, returning its unquoted value when present.
func parseIdentityAgentOption(opt string) (val string, matched bool) {
	opt = strings.TrimSpace(opt)
	if opt == "" {
		return "", false
	}
	idx := strings.IndexAny(opt, "= \t")
	if idx < 0 {
		if strings.EqualFold(opt, "identityagent") {
			return "", true
		}
		return "", false
	}
	if !strings.EqualFold(opt[:idx], "identityagent") {
		return "", false
	}
	rest := strings.TrimLeft(opt[idx:], " \t")
	if strings.HasPrefix(rest, "=") {
		rest = strings.TrimLeft(rest[1:], " \t")
	}
	val = trimMatchingIdentityQuotes(strings.TrimSpace(rest))
	return val, true
}

func trimMatchingIdentityQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

// identityAgentUsesAuthSock reports whether an explicit OpenSSH IdentityAgent
// value consults the ambient SSH_AUTH_SOCK environment variable.
func identityAgentUsesAuthSock(val string) bool {
	if strings.EqualFold(val, "none") {
		return false
	}
	if val == "SSH_AUTH_SOCK" || val == "$SSH_AUTH_SOCK" {
		return true
	}
	return strings.Contains(val, "${SSH_AUTH_SOCK}")
}

func (c signalClient) identity(relay string) string {
	sshCmd := c.sshCmd
	if len(sshCmd) == 0 {
		sshCmd = signalSSHCmd()
	}
	home := c.home
	if !c.hasHome {
		home = envHome()
	}
	agent := ""
	if sshCmdUsesAmbientAuthSock(sshCmd) {
		agent = c.agentSock
		if !c.hasAgent {
			agent = os.Getenv("SSH_AUTH_SOCK")
		}
		goos := c.goos
		if goos == "" {
			goos = runtime.GOOS
		}
		agent = normalizeAgentSock(goos, agent)
	}
	return formatSignalIdentity(relay, sshCmd, home, agent)
}

// key returns the stable 12-hex-character (48-bit SHA-256 prefix) key of the
// authenticated principal a relay's warm signal proxy serves, used to name its
// socket and lock file. Two clients of one uid that differ in ssh identity — a
// second $HOME, a second key via TUNN_SSH, a different agent — therefore get
// different sockets and never share one authenticated upstream; the same
// identity across processes gets the same key, so the warm proxy is still
// reused.
func (c signalClient) key(relay string) string {
	sum := sha256.Sum256([]byte(c.identity(relay)))
	return hex.EncodeToString(sum[:6])
}

// socketPath returns the Unix socket a relay's signal proxy listens on for one
// authenticated principal, inside runtimeDir(). The compact suffixless
// `s-<12hex>` filename (14 bytes, matching the sibling `%C` ControlMaster
// convention) keeps paths well inside macOS (103-byte) and Windows (107-byte)
// sun_path limits.
func (c signalClient) socketPath(relay string) string {
	return filepath.Join(c.dir(), "s-"+c.key(relay))
}

// lockPath returns the spawn lock guarding one authenticated principal's signal
// proxy (keyed exactly as the socket, so two identities never serialize on one
// lock).
func (c signalClient) lockPath(relay string) string {
	return filepath.Join(c.dir(), "s-"+c.key(relay)+".l")
}
