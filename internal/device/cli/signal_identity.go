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

func (c signalClient) identity(relay string) string {
	sshCmd := c.sshCmd
	if len(sshCmd) == 0 {
		sshCmd = signalSSHCmd()
	}
	home := c.home
	if !c.hasHome {
		home = envHome()
	}
	agent := c.agentSock
	if !c.hasAgent {
		agent = os.Getenv("SSH_AUTH_SOCK")
	}
	goos := c.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	return formatSignalIdentity(relay, sshCmd, home, normalizeAgentSock(goos, agent))
}

// key returns the stable 16-hex-character key of the authenticated principal a
// relay's warm signal proxy serves, used to name its socket and lock file. Two
// clients of one uid that differ in ssh identity — a second $HOME, a second key
// via TUNN_SSH, a different agent — therefore get different sockets and never
// share one authenticated upstream; the same identity across processes gets the
// same key, so the warm proxy is still reused.
func (c signalClient) key(relay string) string {
	sum := sha256.Sum256([]byte(c.identity(relay)))
	return hex.EncodeToString(sum[:8])
}

// socketPath returns the Unix socket a relay's signal proxy listens on for one
// authenticated principal, inside runtimeDir().
func (c signalClient) socketPath(relay string) string {
	return filepath.Join(c.dir(), "signal-"+c.key(relay)+".sock")
}

// lockPath returns the spawn lock guarding one authenticated principal's signal
// proxy (keyed exactly as the socket, so two identities never serialize on one
// lock).
func (c signalClient) lockPath(relay string) string {
	return filepath.Join(c.dir(), "signal-"+c.key(relay)+".lock")
}
