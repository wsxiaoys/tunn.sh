//go:build unix

package node

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	tunndial "tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/listener"
)

// The node itself verifies callers' keys: a compromised tunn.sh relaying a
// stranger still can't get a session.
func TestInnerAuth(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	good, bad := signer(t), signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})

	if _, err := dial(t, srv, bad); err == nil {
		t.Fatal("unauthorized key accepted")
	}
	cl, err := dial(t, srv, good)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := cl.NewSession()
	out, err := s.Output("echo ok")
	if err != nil || string(out) != "ok\n" {
		t.Fatalf("exec: %q %v", out, err)
	}

	// Revocation applies to new connections immediately.
	srv.setKeys(nil)
	if _, err := dial(t, srv, good); err == nil {
		t.Fatal("revoked key accepted")
	}
}

// deadlineSpyConn wraps a net.Conn and records every SetDeadline call so tests
// can verify the handshake deadline is armed before ssh.NewServerConn and
// cleared to the zero time once authentication succeeds, without sleeping.
type deadlineSpyConn struct {
	net.Conn
	mu        sync.Mutex
	deadlines []time.Time
	cleared   chan struct{}
	clearOnce sync.Once
}

func newDeadlineSpyConn(c net.Conn) *deadlineSpyConn {
	return &deadlineSpyConn{
		Conn:    c,
		cleared: make(chan struct{}),
	}
}

func (s *deadlineSpyConn) SetDeadline(t time.Time) error {
	s.mu.Lock()
	s.deadlines = append(s.deadlines, t)
	s.mu.Unlock()
	if t.IsZero() {
		s.clearOnce.Do(func() { close(s.cleared) })
	}
	return s.Conn.SetDeadline(t)
}

func TestSSHHandshakeTimeout(t *testing.T) {
	t.Parallel()

	t.Run("silent_peer_closed_at_deadline", func(t *testing.T) {
		t.Parallel()
		srv := newInnerServer(hostKey(t), "")
		srv.handshakeTimeout = 100 * time.Millisecond
		k := signer(t)
		srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

		serveStarted := make(chan int, 2)
		serveDone := make(chan struct{}, 2)
		var dl *listener.Listener
		dl = startNodeListener(t, srv, func(cfg *listener.Config) {
			orig := cfg.OnStream
			cfg.OnStream = func(ctx context.Context, c net.Conn) {
				if !listener.IsResumedConn(c) {
					t.Errorf("OnStream received non-resumed conn %T", c)
				}
				serveStarted <- dl.ResumeSessionCount()
				orig(ctx, c)
				serveDone <- struct{}{}
			}
		})

		tr := newResumeTestTransport(srv)
		dialCtx, dialCancel := context.WithCancel(context.Background())
		t.Cleanup(dialCancel)
		clientConn, err := tunndial.Dial(dialCtx, tunndial.Config{
			Relay:          "127.0.0.1:2222",
			Target:         "node.tunn",
			StunPrimary:    "off",
			DisableMDNS:    true,
			Log:            io.Discard,
			RelayTransport: tr,
		})
		if err != nil {
			t.Fatalf("dial.Dial(resume): %v", err)
		}
		defer clientConn.Close()

		// Confirm the resume Manager registered the session before the silent
		// peer times out.
		select {
		case count := <-serveStarted:
			if count != 1 {
				t.Fatalf("ResumeSessionCount on silent peer open = %d, want 1", count)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("OnStream was not invoked for resumed connection")
		}

		// Drain any server SSH banner without ever sending a client response.
		peerClosed := make(chan error, 1)
		go func() {
			_, err := io.Copy(io.Discard, clientConn)
			peerClosed <- err
		}()

		select {
		case <-serveDone:
		case <-time.After(5 * time.Second):
			t.Fatal("serveConn did not close silent resumed peer at handshakeTimeout")
		}
		select {
		case err := <-peerClosed:
			// Depending on transport close ordering, the client either reads
			// frameClose (io.EOF -> io.Copy returns nil) or sees transport EOF
			// and fails its reattach with ErrInvalidSession once the server
			// forgets the session.
			if err != nil && !strings.Contains(err.Error(), "invalid or expired session") {
				t.Fatalf("peer read after server close: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("client side did not observe close after handshake timeout")
		}

		// Closing the resumed VirtualConn sends frameClose and terminates the
		// session in the resume Manager, releasing its slot far sooner than
		// DefaultGraceTTL (15m).
		eventually(t, 2*time.Second, "ResumeSessionCount == 0 after silent peer timeout", func() bool {
			return dl.ResumeSessionCount() == 0
		})

		// Verify the freed resume slot is reusable for a subsequent
		// authenticated SSH session (with the default 30s handshake timeout).
		srv.handshakeTimeout = 0
		cl := dialSSHOverResume(t, srv, tr, k, nil)
		s, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession on reused resume slot: %v", err)
		}
		out, err := s.Output("echo reused")
		if err != nil || string(out) != "reused\n" {
			t.Fatalf("exec on reused resume slot: %q %v", out, err)
		}
	})

	t.Run("successful_handshake_clears_deadline", func(t *testing.T) {
		t.Parallel()
		srv := newInnerServer(hostKey(t), "")
		k := signer(t)
		srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()

		spyCh := make(chan *deadlineSpyConn, 1)
		before := time.Now()
		go func() {
			a, err := l.Accept()
			if err != nil {
				return
			}
			spy := newDeadlineSpyConn(a)
			spyCh <- spy
			srv.serveConn(spy)
		}()

		clientConn, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c, chans, reqs, err := ssh.NewClientConn(clientConn, "test", &ssh.ClientConfig{
			User:            "x",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
			HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
		})
		if err != nil {
			clientConn.Close()
			t.Fatalf("ssh.NewClientConn: %v", err)
		}
		cl := ssh.NewClient(c, chans, reqs)
		t.Cleanup(func() { cl.Close() })

		var spy *deadlineSpyConn
		select {
		case spy = <-spyCh:
		case <-time.After(5 * time.Second):
			t.Fatal("server never accepted connection")
		}
		select {
		case <-spy.cleared:
		case <-time.After(5 * time.Second):
			t.Fatal("SetDeadline(time.Time{}) was not called after successful handshake")
		}

		spy.mu.Lock()
		deadlines := append([]time.Time(nil), spy.deadlines...)
		spy.mu.Unlock()
		if len(deadlines) < 2 {
			t.Fatalf("SetDeadline calls = %v, want at least 2 (arm then clear)", deadlines)
		}
		if deadlines[0].IsZero() || !deadlines[0].After(before) {
			t.Fatalf("initial handshake deadline = %v (before=%v), want future non-zero deadline", deadlines[0], before)
		}
		if !deadlines[len(deadlines)-1].IsZero() {
			t.Fatalf("final deadline = %v, want zero time", deadlines[len(deadlines)-1])
		}

		ok, _, err := cl.SendRequest("keepalive@openssh.com", true, nil)
		if err != nil || !ok {
			t.Fatalf("keepalive after handshake: ok=%v err=%v", ok, err)
		}
		s, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession after handshake: %v", err)
		}
		out, err := s.Output("echo alive")
		if err != nil || string(out) != "alive\n" {
			t.Fatalf("exec after handshake: %q %v", out, err)
		}
	})
}

// Global requests: the node acknowledges OpenSSH's "keepalive@openssh.com"
// probe, so a strict client (x/crypto/ssh SendRequest, VS Code Remote-SSH,
// paramiko) does not read the reply as "unsupported"; every other global
// request is still refused (the node serves no -R forwarding).
func TestGlobalRequests(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}

	ok, _, err := cl.SendRequest("keepalive@openssh.com", true, nil)
	if err != nil {
		t.Fatalf("keepalive@openssh.com: %v", err)
	}
	if !ok {
		t.Fatal("keepalive@openssh.com refused; strict clients read that as unsupported")
	}

	ok, _, err = cl.SendRequest("tcpip-forward", true, nil)
	if err != nil {
		t.Fatalf("tcpip-forward: %v", err)
	}
	if ok {
		t.Fatal("tcpip-forward accepted; the node serves no -R forwarding")
	}
}

// --shell replaces only plain interactive logins: exec, sftp and logins
// without a terminal are unaffected.
func TestCustomShell(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	withTerminfo(t, "xterm-test") // the caller's type is known, so it survives
	srv := newInnerServer(hostKey(t), `echo "CUSTOM $0 $TERM"`)
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}

	// Interactive login with a pty: the --shell command.
	s, _ := cl.NewSession()
	var out bytes.Buffer
	s.Stdout = &out
	if err := s.RequestPty("xterm-test", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	if err := s.Wait(); err != nil || !strings.Contains(out.String(), "CUSTOM") || !strings.Contains(out.String(), "xterm-test") {
		t.Fatalf("pty login: %v %q", err, out.String())
	}

	// exec ignores --shell.
	s, _ = cl.NewSession()
	if o, err := s.Output("echo plain"); err != nil || string(o) != "plain\n" {
		t.Fatalf("exec: %q %v", o, err)
	}

	// A login without a pty gets the plain login shell.
	s, _ = cl.NewSession()
	s.Stdin = strings.NewReader("echo nopty; exit 3\n")
	out.Reset()
	s.Stdout = &out
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	if err := s.Wait(); !strings.Contains(out.String(), "nopty") || strings.Contains(out.String(), "CUSTOM") {
		t.Fatalf("no-pty login: %v %q", err, out.String())
	} else if ee, ok := err.(*ssh.ExitError); !ok || ee.ExitStatus() != 3 {
		t.Fatalf("no-pty exit status: %v", err)
	}

	// sftp works on every node.
	s, _ = cl.NewSession()
	if err := s.RequestSubsystem("sftp"); err != nil {
		t.Fatalf("sftp: %v", err)
	}
	s.Close()

	// A failing --shell command ends that session only.
	bad := newInnerServer(hostKey(t), "/nonexistent/mux")
	bad.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	cl2, err := dial(t, bad, k)
	if err != nil {
		t.Fatal(err)
	}
	s, _ = cl2.NewSession()
	s.RequestPty("xterm", 24, 80, ssh.TerminalModes{})
	s.Shell()
	if err := s.Wait(); err == nil {
		t.Fatal("broken --shell should exit non-zero")
	}
	s, _ = cl2.NewSession()
	if o, err := s.Output("echo rescue"); err != nil || string(o) != "rescue\n" {
		t.Fatalf("exec on broken --shell node: %q %v", o, err)
	}
}

// A pty session exports SSH_TTY as the allocated terminal device, like
// OpenSSH; a non-pty exec inherits none (not even the node's own).
func TestPtySSHTTY(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("SSH_TTY", "/dev/pts/999") // the node's own; must not leak
	srv := newInnerServer(hostKey(t), `printf 'TTY:%s:END\n' "$SSH_TTY"`)
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}

	// Interactive login with a pty: SSH_TTY is the allocated device.
	s, _ := cl.NewSession()
	var out bytes.Buffer
	s.Stdout = &out
	if err := s.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	_ = s.Wait()
	// Allocated pty devices are /dev/pts/N on Linux and /dev/ttysNNN on macOS;
	// also ensure the parent's /dev/pts/999 never leaks through.
	if got := out.String(); !regexp.MustCompile(`TTY:/dev/(?:pts/|ttys)\d+:END`).MatchString(got) || strings.Contains(got, "/dev/pts/999") {
		t.Fatalf("pty SSH_TTY: %q", got)
	}

	// A non-pty exec sees no SSH_TTY, matching OpenSSH.
	out.Reset()
	s, _ = cl.NewSession()
	s.Stdout = &out
	if err := s.Run(`printf 'TTY:%s:END\n' "$SSH_TTY"`); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "TTY::END") {
		t.Fatalf("non-pty SSH_TTY leaked or mangled: %q", got)
	}
}

// Every inner session exports the standard OpenSSH SSH_CLIENT and
// SSH_CONNECTION from the connection's own endpoints — the interactive shell
// (with a pty) and a non-interactive exec alike. A daemon started from an SSH
// shell inherits its parent's values; those must be replaced, not leaked.
func TestSSHClientEnv(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("SSH_CLIENT", "203.0.113.9 1111 2222") // the node's own; must not leak
	t.Setenv("SSH_CONNECTION", "203.0.113.9 1111 10.0.0.1 2222")

	const printEnv = `printf 'C:%s\nCF:%s\nE\n' "$SSH_CLIENT" "$SSH_CONNECTION"`
	srv := newInnerServer(hostKey(t), printEnv)
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	// A listener of our own, so both real endpoints (the caller's and the
	// node's) are known and can be compared verbatim.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	server := l.Addr().String()
	conns := make(chan net.Addr, 1)
	go func() {
		a, err := l.Accept()
		if err != nil {
			conns <- nil
			return
		}
		conns <- a.RemoteAddr()
		srv.serveConn(a)
	}()
	b, err := net.Dial("tcp", server)
	if err != nil {
		t.Fatal(err)
	}
	c, chans, reqs, err := ssh.NewClientConn(b, "test", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	cl := ssh.NewClient(c, chans, reqs)
	t.Cleanup(func() { cl.Close() })

	client := <-conns
	if client == nil {
		t.Fatal("no accepted connection")
	}
	cHost, cPort, err := net.SplitHostPort(client.String())
	if err != nil {
		t.Fatalf("caller addr %q: %v", client, err)
	}
	sHost, sPort, err := net.SplitHostPort(server)
	if err != nil {
		t.Fatalf("node addr %q: %v", server, err)
	}
	wantClient := cHost + " " + cPort + " " + sPort
	wantConn := cHost + " " + cPort + " " + sHost + " " + sPort

	check := func(t *testing.T, out string) {
		var sc, sq string
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimRight(line, "\r")
			switch {
			case strings.HasPrefix(line, "C:"):
				sc = strings.TrimPrefix(line, "C:")
			case strings.HasPrefix(line, "CF:"):
				sq = strings.TrimPrefix(line, "CF:")
			}
		}
		if sc != wantClient {
			t.Errorf("SSH_CLIENT = %q, want %q", sc, wantClient)
		}
		if sq != wantConn {
			t.Errorf("SSH_CONNECTION = %q, want %q", sq, wantConn)
		}
	}

	// Interactive login with a pty.
	s, _ := cl.NewSession()
	var out bytes.Buffer
	s.Stdout = &out
	if err := s.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	_ = s.Wait()
	check(t, out.String())

	// Non-interactive exec, no pty.
	out.Reset()
	s, _ = cl.NewSession()
	s.Stdout = &out
	if err := s.Run(printEnv); err != nil {
		t.Fatal(err)
	}
	check(t, out.String())
}

// forwardTestServer is an inner server with one authorized caller.
func forwardTestServer(t *testing.T) *ssh.Client {
	t.Helper()
	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

// serveLoop writes tag to every accepted connection until the listener closes,
// so one listener can back several `ssh -L` requests.
func serveLoop(l net.Listener, tag string) {
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				_, _ = c.Write([]byte(tag))
				_ = c.Close()
			}(c)
		}
	}()
}

// forwardTag opens a direct-tcpip channel (what `ssh -L` sends) the way the
// ssh client parses a forward target, and returns what the target wrote.
func forwardTag(t *testing.T, cl *ssh.Client, host string, port int) (string, error) {
	t.Helper()
	c, err := cl.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	b, err := io.ReadAll(c)
	return string(b), err
}

// forwardHost sends a direct-tcpip channel naming host verbatim, so the server
// sees exactly what a caller who wrote `-L 3000:[::1]:3000` puts on the wire
// (the client's own address parser normalizes the bracketed form away).
func forwardHost(t *testing.T, cl *ssh.Client, host string, port int) (string, error) {
	t.Helper()
	payload := ssh.Marshal(&directTCPIP{Host: host, Port: uint32(port), OrigHost: "127.0.0.1"})
	ch, _, err := cl.OpenChannel("direct-tcpip", payload)
	if err != nil {
		return "", err
	}
	defer ch.Close()
	type readResult struct {
		s   string
		err error
	}
	done := make(chan readResult, 1)
	go func() {
		b, err := io.ReadAll(ch)
		done <- readResult{string(b), err}
	}()
	select {
	case r := <-done:
		return r.s, r.err
	case <-time.After(10 * time.Second):
		return "", fmt.Errorf("forward to %s:%d timed out", host, port)
	}
}

// `ssh -L` must reach whatever the dev server actually bound. A server on an
// IPv6-only ::1 was previously dialed at a hardcoded 127.0.0.1 and came back
// "connection refused" however the caller spelled the target.
func TestForwardLoopbackDualStack(t *testing.T) {
	t.Parallel()
	cl := forwardTestServer(t)

	l6, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	t.Cleanup(func() { l6.Close() })
	serveLoop(l6, "v6")
	p6 := l6.Addr().(*net.TCPAddr).Port

	// An explicit v6 literal, bracketed or not, and bare localhost all reach
	// the IPv6-only listener.
	for _, host := range []string{"::1", "[::1]"} {
		got, err := forwardHost(t, cl, host, p6)
		if err != nil || got != "v6" {
			t.Fatalf("forward to %q (IPv6-only listener) = %q, %v; want \"v6\"", host, got, err)
		}
	}
	if got, err := forwardTag(t, cl, "localhost", p6); err != nil || got != "v6" {
		t.Fatalf("forward to localhost (IPv6-only listener) = %q, %v; want \"v6\"", got, err)
	}

	l4, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l4.Close() })
	serveLoop(l4, "v4")
	p4 := l4.Addr().(*net.TCPAddr).Port

	// localhost prefers IPv4, so an IPv4-only listener still works.
	for _, host := range []string{"127.0.0.1"} {
		got, err := forwardHost(t, cl, host, p4)
		if err != nil || got != "v4" {
			t.Fatalf("forward to %q (IPv4 listener) = %q, %v; want \"v4\"", host, got, err)
		}
	}
	if got, err := forwardTag(t, cl, "localhost", p4); err != nil || got != "v4" {
		t.Fatalf("forward to localhost (IPv4 listener) = %q, %v; want \"v4\"", got, err)
	}
}

// A loopback-only forward must still refuse every non-loopback target without
// dialing it: this is the security boundary the dual-stack dial sits behind.
func TestForwardRejectsNonLoopback(t *testing.T) {
	t.Parallel()
	cl := forwardTestServer(t)
	for _, host := range []string{"192.168.1.1", "10.0.0.1", "203.0.113.7", "example.com", "0.0.0.0"} {
		ch, _, err := cl.OpenChannel("direct-tcpip", ssh.Marshal(&directTCPIP{Host: host, Port: 80}))
		if err == nil {
			ch.Close()
			t.Fatalf("forward to %q was accepted; want prohibited", host)
		}
		if !strings.Contains(err.Error(), "administratively prohibited") {
			t.Fatalf("forward to %q error = %v; want administratively prohibited", host, err)
		}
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

	cl, _ := dialAuthed(t, "")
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
	eventually(t, 5*time.Second, dir+" to be removed after session closed", func() bool {
		_, err := os.Stat(dir)
		return os.IsNotExist(err)
	})
}

// auth-agent-req is refused once the session has started, like OpenSSH.
func TestAgentForwardingRejectedAfterStart(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	cl, _ := dialAuthed(t, "")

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

func TestControlHandlerRejectsExtLifecycleOverSSH(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	h := srv.controlHandler()
	for _, path := range []string{
		"/v1/ext/app/start",
		"/v1/ext/app/stop",
		"/v1/ext/app/restart",
		"/v1/ext",
	} {
		req := httptest.NewRequest(http.MethodPost, "http://daemon"+path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("SSH controlHandler POST %s = %d, want 403", path, rec.Code)
		}
	}
}
