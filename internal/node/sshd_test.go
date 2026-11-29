package node

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func hostKey(t *testing.T) ed25519.PrivateKey {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	return priv
}

func signer(t *testing.T) ssh.Signer {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func dial(t *testing.T, srv *innerServer, key ssh.Signer) (*ssh.Client, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if a, err := l.Accept(); err == nil {
			srv.serveConn(a)
		}
	}()
	b, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c, chans, reqs, err := ssh.NewClientConn(b, "test", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		b.Close()
		return nil, err
	}
	cl := ssh.NewClient(c, chans, reqs)
	t.Cleanup(func() { cl.Close() })
	return cl, nil
}

// The node itself verifies callers' keys: a compromised tunn.sh relaying a
// stranger still can't get a session.
func TestInnerAuth(t *testing.T) {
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
	if !regexp.MustCompile(`TTY:/dev/pts/\d+:END`).MatchString(out.String()) {
		t.Fatalf("pty SSH_TTY: %q", out.String())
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
