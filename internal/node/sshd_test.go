package node

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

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
	c, chans, reqs, err := ssh.NewClientConn(b, "box+test", &ssh.ClientConfig{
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
	srv := newInnerServer(signer(t), muxSpec{Name: "shell"})
	srv.setRole(proto.RoleBox)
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

func TestAgentOnlyAttaches(t *testing.T) {
	srv := newInnerServer(signer(t), muxSpec{Name: "shell"})
	srv.setRole(proto.RoleAgent)
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}

	s, _ := cl.NewSession()
	var stderr bytes.Buffer
	s.Stderr = &stderr
	if err := s.Run("id"); err == nil || !strings.Contains(stderr.String(), "only the terminal attach") {
		t.Fatalf("agent exec: %v %q", err, stderr.String())
	}
	s, _ = cl.NewSession()
	if err := s.RequestSubsystem("sftp"); err == nil {
		t.Fatal("agent sftp should be refused")
	}
	s, _ = cl.NewSession()
	stderr.Reset()
	s.Stderr = &stderr
	if err := s.Shell(); err != nil {
		t.Fatal(err)
	}
	if err := s.Wait(); err == nil || !strings.Contains(stderr.String(), "terminal is required") {
		t.Fatalf("agent shell without pty: %v %q", err, stderr.String())
	}
}
