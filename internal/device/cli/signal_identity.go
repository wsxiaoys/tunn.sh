package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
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

// normalizeHome canonicalizes $HOME / %USERPROFILE% for the signal identity
// key. On Windows, PowerShell (USERPROFILE=C:\Users\alice), Git Bash
// (HOME=C:/Users/alice), and differently-cased paths refer to the same profile
// directory and should share one warm `_signal` proxy. Uses slash-based
// path.Clean so Windows canonicalization behaves identically on any host OS.
func normalizeHome(goos, home string) string {
	if goos != "windows" || home == "" {
		return home
	}
	slashed := strings.ReplaceAll(home, `\`, "/")
	unc := strings.HasPrefix(slashed, "//")
	cleaned := path.Clean(slashed)
	if unc && !strings.HasPrefix(cleaned, "//") {
		cleaned = "/" + cleaned
	}
	if len(cleaned) == 2 && cleaned[1] == ':' {
		cleaned += "/"
	}
	return strings.ToLower(strings.ReplaceAll(cleaned, "/", `\`))
}

type signalAgentEnv struct {
	name  string
	value string
}

// formatSignalIdentity produces the canonical descriptor of the authenticated
// principal the upstream `ssh <relay> signal` will run as: the relay, the ssh
// command prefix (which carries an explicit -i / -F / -o), $HOME (which
// anchors ~/.ssh/config and the default identity files), the ssh-agent socket,
// and any custom $VAR / ${VAR} environment variables referenced by an explicit
// -o IdentityAgent option. $HOME is what makes the resolved IdentityFiles part
// of the key without shelling out to `ssh -G` (itself ambient, and a subprocess
// per op): OpenSSH resolves its config and default keys relative to $HOME, and
// any explicit identity override rides in the argv prefix.
func formatSignalIdentity(relay string, sshCmd []string, home, agentSock string, agentEnv []signalAgentEnv) string {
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
	for _, kv := range agentEnv {
		b.WriteString("\nagent_env\x00")
		b.WriteString(kv.name)
		b.WriteString("\x00")
		b.WriteString(kv.value)
	}
	return b.String()
}

const (
	winDefaultSSHAgentPipe   = `\\.\pipe\openssh-ssh-agent`
	winDefaultSSHAgentPipeNT = `\\?\pipe\openssh-ssh-agent`
)

// canonicalWinNamedPipe canonicalizes Windows named pipe spellings
// (`\\.\pipe\...`, `\\?\pipe\...`, `//./pipe/...`, `//?/pipe/...`, and
// single-leading-backslash `\.\pipe\...` / `\?\pipe\...` emitted by
// Win32-OpenSSH `ssh -G`) to lowercased `\\.\pipe\<name>` or `\\?\pipe\<name>`.
func canonicalWinNamedPipe(sock string) (string, bool) {
	replaced := strings.ToLower(strings.ReplaceAll(sock, "/", `\`))
	var canonPrefix, suffix string
	switch {
	case strings.HasPrefix(replaced, `\\.\pipe\`):
		canonPrefix = `\\.\pipe\`
		suffix = replaced[len(`\\.\pipe\`):]
	case strings.HasPrefix(replaced, `\\?\pipe\`):
		canonPrefix = `\\?\pipe\`
		suffix = replaced[len(`\\?\pipe\`):]
	case strings.HasPrefix(replaced, `\.\pipe\`):
		canonPrefix = `\\.\pipe\`
		suffix = replaced[len(`\.\pipe\`):]
	case strings.HasPrefix(replaced, `\?\pipe\`):
		canonPrefix = `\\?\pipe\`
		suffix = replaced[len(`\?\pipe\`):]
	default:
		return "", false
	}
	if strings.TrimSpace(suffix) == "" {
		return "", false
	}
	return canonPrefix + suffix, true
}

// normalizeAgentSock canonicalizes SSH_AUTH_SOCK for the signal identity key.
// On Windows, Win32-OpenSSH injects SSH_AUTH_SOCK=\\.\pipe\openssh-ssh-agent
// into ProxyCommand children, while PowerShell / cmd runs with SSH_AUTH_SOCK=""
// and Git Bash / docs often use forward-slash //./pipe/openssh-ssh-agent — all
// talking to the same default Windows OpenSSH agent pipe. Folding default pipe
// spellings to "" and lowercasing/canonicalizing non-default named pipes ensures
// equivalent spellings share one warm `_signal` proxy.
func normalizeAgentSock(goos, sock string) string {
	if goos != "windows" {
		return sock
	}
	if canon, ok := canonicalWinNamedPipe(sock); ok {
		if canon == winDefaultSSHAgentPipe || canon == winDefaultSSHAgentPipeNT {
			return ""
		}
		return canon
	}
	return sock
}

// normalizeCustomAgentEnvValue canonicalizes a custom IdentityAgent env var
// value on Windows when it names a Windows Named Pipe (without folding the
// default openssh-ssh-agent pipe to "", since an unset custom $VAR does not
// default to openssh-ssh-agent in OpenSSH).
func normalizeCustomAgentEnvValue(goos, val string) string {
	if goos != "windows" {
		return val
	}
	if canon, ok := canonicalWinNamedPipe(val); ok {
		return canon
	}
	return val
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

// explicitIdentityAgentEnvVars returns whether an explicit OpenSSH
// IdentityAgent value consults ambient SSH_AUTH_SOCK and the sorted, unique
// list of any other environment variables referenced via leading `$VAR` or
// embedded `${VAR}` (matching OpenSSH's own IdentityAgent expansion rules;
// OpenSSH does not expand Windows `%VAR%`).
func explicitIdentityAgentEnvVars(val string) (usesAuthSock bool, otherVars []string) {
	if strings.EqualFold(val, "none") {
		return false, nil
	}
	if val == "SSH_AUTH_SOCK" {
		return true, nil
	}
	seen := map[string]struct{}{}
	add := func(name string) {
		if name == "" {
			return
		}
		if name == "SSH_AUTH_SOCK" {
			usesAuthSock = true
			return
		}
		if _, dup := seen[name]; dup {
			return
		}
		seen[name] = struct{}{}
		otherVars = append(otherVars, name)
	}
	if strings.HasPrefix(val, "$") && !strings.HasPrefix(val, "${") {
		add(val[1:])
	}
	for i := 0; i < len(val); {
		if i+2 < len(val) && val[i] == '$' && val[i+1] == '{' {
			if end := strings.IndexByte(val[i+2:], '}'); end > 0 {
				add(val[i+2 : i+2+end])
				i += 2 + end + 1
				continue
			}
		}
		i++
	}
	slices.Sort(otherVars)
	return usesAuthSock, otherVars
}

func (c signalClient) identity(relay string) string {
	sshCmd := c.sshCmd
	if len(sshCmd) == 0 {
		sshCmd = signalSSHCmd()
	}
	goos := c.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	home := c.home
	if !c.hasHome {
		home = envHome()
	}
	home = normalizeHome(goos, home)

	usesAuthSock := true
	var otherVars []string
	if val, ok := firstExplicitIdentityAgent(sshCmd); ok {
		usesAuthSock, otherVars = explicitIdentityAgentEnvVars(val)
	}

	agent := ""
	if usesAuthSock {
		agent = c.agentSock
		if !c.hasAgent {
			agent = os.Getenv("SSH_AUTH_SOCK")
		}
		agent = normalizeAgentSock(goos, agent)
	}
	var agentEnv []signalAgentEnv
	if len(otherVars) > 0 {
		agentEnv = make([]signalAgentEnv, 0, len(otherVars))
		for _, name := range otherVars {
			agentEnv = append(agentEnv, signalAgentEnv{
				name:  name,
				value: normalizeCustomAgentEnvValue(goos, os.Getenv(name)),
			})
		}
	}
	return formatSignalIdentity(relay, sshCmd, home, agent, agentEnv)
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
