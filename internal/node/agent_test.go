package node

import (
	"bufio"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// waitGone polls until path no longer exists, failing if it lingers.
func waitGone(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still present after the session closed", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// serveEchoAgent answers every auth-agent@openssh.com channel the node opens
// by echoing the bytes it receives, standing in for the caller's ssh-agent.
func serveEchoAgent(cl *ssh.Client) {
	chans := cl.HandleChannelOpen("auth-agent@openssh.com")
	go func() {
		for nc := range chans {
			ch, reqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go ssh.DiscardRequests(reqs)
			go func() {
				_, _ = io.Copy(ch, ch)
				_ = ch.Close()
			}()
		}
	}()
}

// ssh -A: a session that requests agent forwarding gets an SSH_AUTH_SOCK
// pointing at a private socket, and bytes written to it round-trip to the
// caller's agent over the connection.
func TestAgentForwarding(t *testing.T) {
	const authSock = "SSH_AUTH_SOCK"
	t.Setenv("SHELL", "/bin/sh")
	// The node's own agent must not shadow the forwarded one.
	t.Setenv(authSock, "/node/own/agent.sock")

	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}
	serveEchoAgent(cl)

	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	ok, err := sess.SendRequest("auth-agent-req@openssh.com", true, nil)
	if err != nil || !ok {
		t.Fatalf("auth-agent-req = %v, %v; want accepted", ok, err)
	}
	// A second request on the same session is rejected rather than leaking a
	// second socket.
	if ok, _ := sess.SendRequest("auth-agent-req@openssh.com", true, nil); ok {
		t.Fatal("second auth-agent-req accepted on one session; want rejected")
	}

	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// Print the forwarded socket and stay alive until the test closes stdin,
	// so the socket and temp dir are inspected while the session is running.
	if err := sess.Start(`printf '%s\n' "$SSH_AUTH_SOCK"; read x`); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read %s: %v", authSock, err)
	}
	sock := strings.TrimSpace(line)
	if sock == "" || sock == "/node/own/agent.sock" {
		t.Fatalf("%s = %q; want the forwarded socket", authSock, sock)
	}
	dir := filepath.Dir(sock)

	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("agent dir: %v", err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("agent dir mode = %v; want 0700", fi.Mode().Perm())
	}
	sfi, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("agent socket: %v", err)
	}
	if sfi.Mode().Perm() != 0o600 {
		t.Fatalf("agent socket mode = %v; want 0600", sfi.Mode().Perm())
	}

	// The forwarded bytes must round-trip through the agent channel.
	const payload = "agent-forward-echo-payload"
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial forwarded socket: %v", err)
	}
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil || string(got) != payload {
		t.Fatalf("agent round-trip = %q, %v; want %q", got, err, payload)
	}

	// Closing the session removes the socket and its temp dir.
	_ = stdin.Close()
	_ = sess.Close()
	waitGone(t, dir)
}

// auth-agent-req is refused once the session has started, like OpenSSH.
func TestAgentForwardingRejectedAfterStart(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}

	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	// The session must still be running when the request is refused, so use a
	// long stand-in. This is safe even though the test closes the channel
	// immediately after Start: a close during launch still reaches the
	// command's group (see recordCmd in session_pty.go), so `sleep 30` is hung up
	// with the caller instead of lingering, tracked, for its full 30s and
	// stalling a later test's self-upgrade reapChildren.
	if err := sess.Start("sleep 30"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := sess.SendRequest("auth-agent-req@openssh.com", true, nil); ok {
		t.Fatal("auth-agent-req accepted after the session started; want rejected")
	}
	_ = sess.Close()
}

// Without forwarding the node's own SSH_AUTH_SOCK is left alone; with it, the
// inherited socket is stripped so the forwarded one is the only one exported.
func TestBuildEnvAgentSock(t *testing.T) {
	const authSock = "SSH_AUTH_SOCK"
	t.Setenv(authSock, "/node/own/agent.sock")

	// value reports how many times SSH_AUTH_SOCK appears in env and its last
	// value (os/exec uses the last for a duplicate key).
	value := func(env []string) (int, string) {
		n, last := 0, ""
		for _, kv := range env {
			if k, v, ok := strings.Cut(kv, "="); ok && k == authSock {
				n++
				last = v
			}
		}
		return n, last
	}

	// No forwarding: the node's own value passes through untouched.
	if n, v := value(buildEnv(nil, nil, "", nil)); n != 1 || v != "/node/own/agent.sock" {
		t.Fatalf("without forwarding: %s x%d = %q; want the node's own once", authSock, n, v)
	}

	// Forwarding: exactly one, and it is the forwarded socket.
	if n, v := value(buildEnv(nil, nil, "/forwarded/agent.sock", nil)); n != 1 || v != "/forwarded/agent.sock" {
		t.Fatalf("with forwarding: %s x%d = %q; want the forwarded one once", authSock, n, v)
	}
}
