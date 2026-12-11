package node

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"tunn.sh/internal/muxer"
)

// initialTabEnvName is the SSH "env" request variable a client may send before
// starting a shell to attach directly to a specific muxer tab/unit without a
// follow-up control-channel selectTab round-trip. It is consumed by the session
// and never exported to child shells.
const initialTabEnvName = "TUNN_INITIAL_TAB"

// keepSizeEnvName is the SSH "env" request variable a client may send before
// starting a shell to attach in non-fit (keep-size) mode so the remote muxer's
// terminal geometry is preserved without resizing. Consumed by the session and
// never exported to child shells.
const keepSizeEnvName = "TUNN_KEEP_SIZE"

func parseKeepSize(v string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true":
		return true, true
	case "0", "false", "":
		return false, true
	default:
		return false, false
	}
}

func validInitialTab(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if len(v) == 0 || len(v) > 256 {
		return "", false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return "", false
		}
	}
	return v, true
}

// allowedEnv mirrors sshd's usual AcceptEnv: locale and terminal hints only.
func allowedEnv(name string) bool {
	return name == "LANG" || strings.HasPrefix(name, "LC_") ||
		name == "COLORTERM" || strings.HasPrefix(name, "TERM_PROGRAM")
}

// addrConn is the address information buildEnv needs from a session's owning
// connection: the caller's endpoint (RemoteAddr) and the node's (LocalAddr).
// A closed *ssh.ServerConn and the TCP/UDP/yamux net.Addr carriers all satisfy
// it.
type addrConn interface {
	RemoteAddr() net.Addr
	LocalAddr() net.Addr
}

func (s *session) addrConn() addrConn {
	if s.sc == nil {
		return nil
	}
	return s.sc
}

// sshEnv returns the standard OpenSSH SSH_CLIENT and SSH_CONNECTION variables
// for a session's owning connection. Both are exported on every session —
// interactive shell and non-interactive exec alike — so remote-aware tools
// (shell prompts, editors, clipboards) recognize the session. The values come
// from the connection's own endpoints; when they are not a routable IP:port
// (a relayed yamux stream carries no host:port, an in-memory pipe none at
// all), a valid OpenSSH-format sentinel stands in, so the variables are still
// set and non-empty wherever `if [ -n "$SSH_CONNECTION" ]` is the check. A nil
// conn (no SSH session, e.g. a browser terminal) exports neither.
func sshEnv(conn addrConn) []string {
	if conn == nil {
		return nil
	}
	clientIP, clientPort := sshEndpoint(conn.RemoteAddr(), "127.0.0.1", "0")
	serverIP, serverPort := sshEndpoint(conn.LocalAddr(), "127.0.0.1", "22")
	return []string{
		"SSH_CLIENT=" + clientIP + " " + clientPort + " " + serverPort,
		"SSH_CONNECTION=" + clientIP + " " + clientPort + " " + serverIP + " " + serverPort,
	}
}

// sshEndpoint returns the IP and port of a net.Addr, unmapping a v4-in-v6
// address, or (defIP, defPort) when the address is absent or is not an IP:port
// (a yamux stream, an in-memory pipe).
func sshEndpoint(a net.Addr, defIP, defPort string) (string, string) {
	if a != nil {
		if host, port, err := net.SplitHostPort(a.String()); err == nil {
			if ip := net.ParseIP(host); ip != nil {
				return ip.String(), port
			}
		}
	}
	return defIP, defPort
}

// buildEnv starts from the node's environment (minus our own, nesting, and
// session-scoped SSH markers) and applies the caller's accepted variables and
// terminal type, resolving an unknown type to one the node can drive
// (resolveTerm). When agentSock is non-empty the session forwards the caller's
// SSH agent: the node's own SSH_AUTH_SOCK is dropped so the forwarded socket
// wins unambiguously, and agentSock is exported as SSH_AUTH_SOCK. conn is the
// session's owning connection, from which SSH_CLIENT and SSH_CONNECTION are
// derived (nil for a non-SSH session such as a browser terminal).
func buildEnv(extra []string, p *ptyRequest, agentSock string, conn addrConn) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		// SSH_TTY is set per-session: startPty adds it when a PTY is
		// allocated, and a non-PTY exec must not inherit the node's own
		// (as with OpenSSH). SSH_CLIENT/SSH_CONNECTION are likewise
		// re-derived below: a daemon started from an SSH shell must never
		// leak its own parent's endpoints into a child session.
		if k == "SSH_TTY" || k == "SSH_CLIENT" || k == "SSH_CONNECTION" || muxer.NestingEnv(k) {
			continue
		}
		// ssh -A: the forwarded socket must be the only SSH_AUTH_SOCK the
		// child sees, so the node's own agent never shadows it.
		if k == "SSH_AUTH_SOCK" && agentSock != "" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, extra...)
	if agentSock != "" {
		env = append(env, "SSH_AUTH_SOCK="+agentSock)
	}
	if p != nil && p.Term != "" {
		env = append(env, "TERM="+resolveTerm(p.Term))
	}
	env = append(env, sshEnv(conn)...)
	return env
}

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
