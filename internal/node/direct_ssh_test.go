package node

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

// A full direct SSH session over QUIC: the node admits a punched token, the
// caller pins the node's cert, an authorized key is served and a stranger is
// not.
func TestDirectQUICSSHSession(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), `printf ok`)
	good := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dl := startNodeListener(t, srv)

	// Unauthorized key: the punch admits the link, the inner SSH auth refuses.
	r1 := punch(t, srv, link.PunchReq{Token: "tok-bad"})
	if !r1.OK {
		t.Fatalf("punch refused: %+v", r1)
	}
	if _, err := quicSSH(t, quicDial(t, dl, srv.hostPriv, "tok-bad", 0), srv.hostKey.PublicKey(), signer(t)); err == nil {
		t.Fatal("unauthorized key accepted over QUIC direct link")
	}

	// Authorized key: end to end.
	r2 := punch(t, srv, link.PunchReq{Token: "tok-good"})
	if !r2.OK || r2.HostKey != srv.hostKeyString() {
		t.Fatalf("punch resp: %+v (want host key %q)", r2, srv.hostKeyString())
	}
	if len(r2.Candidates) == 0 {
		t.Fatal("punch resp carried no candidates")
	}
	cl, err := quicSSH(t, quicDial(t, dl, srv.hostPriv, "tok-good", 0), srv.hostKey.PublicKey(), good)
	if err != nil {
		t.Fatalf("authorized quic ssh: %v", err)
	}
	s, _ := cl.NewSession()
	out, err := s.Output("echo hi")
	if err != nil || strings.TrimSpace(string(out)) != "hi" {
		t.Fatalf("direct exec over quic: %q %v", out, err)
	}
}

// A direct session is revoked on the node: setKeys closes an active QUIC SSH
// connection whose caller key is no longer authorized.
func TestDirectQUICRevocation(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	dl := startNodeListener(t, srv)

	punch(t, srv, link.PunchReq{Token: "revoke"})
	cl, err := quicSSH(t, quicDial(t, dl, srv.hostPriv, "revoke", 0), srv.hostKey.PublicKey(), k)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := cl.NewSession()
	if out, err := s.Output("echo live"); err != nil || strings.TrimSpace(string(out)) != "live" {
		t.Fatalf("live session: %q %v", out, err)
	}
	done := make(chan error, 1)
	go func() { done <- cl.Wait() }()
	srv.setKeys(nil) // revoke
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("revoked QUIC direct session stayed open")
	}
}

// TestServeStreamBareSSHResumeEnabled proves an ordinary relayed SSH stream (no
// resume preface) is served unchanged when resume is enabled.
func TestServeStreamBareSSHResumeEnabled(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), `printf ok`)
	startNodeListener(t, srv)
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if a, err := l.Accept(); err == nil {
			srv.serveStream(a)
		}
	}()
	b, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.WriteStreamHeader(b, proto.StreamSSH); err != nil {
		t.Fatal(err)
	}
	sc, chans, reqs, err := ssh.NewClientConn(b, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		t.Fatalf("bare ssh with resume enabled: %v", err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	defer cl.Close()
	s, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	out, err := s.Output("echo plain")
	if err != nil || !strings.Contains(string(out), "plain") {
		t.Fatalf("bare ssh output = %q %v", out, err)
	}
}

// TestServeStreamSilentClientServed guards the legacy server-speaks-first path.
func TestServeStreamSilentClientServed(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	startNodeListener(t, srv)
	a, b := net.Pipe()
	go srv.serveStream(b)
	if err := proto.WriteStreamHeader(a, proto.StreamSSH); err != nil {
		t.Fatal(err)
	}
	_ = a.SetReadDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReader(a).ReadString('\n')
	if err != nil {
		t.Fatalf("node sent no banner to a silent legacy client: %v", err)
	}
	if !strings.HasPrefix(line, "SSH-2.0-") {
		t.Fatalf("first server bytes = %q, want an SSH banner", line)
	}
}
