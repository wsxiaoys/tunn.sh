package node

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
)

// startDirect binds and serves a direct listener for srv over a cancellable
// context, cleaning both up at test end.
func startDirect(t *testing.T, srv *innerServer) *directLink {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dl := listenDirect(srv, io.Discard, StunConfig{Primary: "off"})
	if dl == nil {
		cancel()
		t.Fatal("listenDirect returned nil")
	}
	go dl.serve(ctx)
	t.Cleanup(func() {
		cancel()
		_ = dl.Close()
	})
	return dl
}

// dialDirect opens a direct connection to the listener, runs the preface, and
// completes the inner SSH handshake. A non-nil error may come from either the
// preface or the SSH auth.
func dialDirect(t *testing.T, dl *directLink, key ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	b, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", dl.port))
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.WriteDirectHello(b, proto.DirectVersion); err != nil {
		b.Close()
		return nil, err
	}
	if v, err := proto.ReadDirectAck(b); err != nil || v != proto.DirectVersion {
		b.Close()
		return nil, fmt.Errorf("ack: %d %v", v, err)
	}
	c, chans, reqs, err := ssh.NewClientConn(b, "test", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(dl.srv.hostKey.PublicKey()),
	})
	if err != nil {
		b.Close()
		return nil, err
	}
	cl := ssh.NewClient(c, chans, reqs)
	t.Cleanup(func() { cl.Close() })
	return cl, nil
}

// A direct SSH session completes end to end over TCP after the preface: an
// authorized key is admitted, a stranger is not.
func TestDirectSSHSession(t *testing.T) {
	srv := newInnerServer(hostKey(t), `printf ok`)
	good := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dl := startDirect(t, srv)

	if _, err := dialDirect(t, dl, signer(t)); err == nil {
		t.Fatal("unauthorized key accepted over direct link")
	}

	cl, err := dialDirect(t, dl, good)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := cl.NewSession()
	out, err := s.Output("echo hi")
	if err != nil || string(out) != "hi\n" {
		t.Fatalf("direct exec: %q %v", out, err)
	}
}

// The direct listener rejects a bad magic and an unsupported version, closing
// the connection instead of handing it to the SSH server.
func TestDirectPrefaceReject(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect(t, srv)

	cases := map[string]string{
		"bad magic":         "XXXXXXXX\x01",
		"unsupported verse": proto.DirectMagic + "\x09",
	}
	for name, in := range cases {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", dl.port))
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := c.Write([]byte(in)); err != nil {
			t.Fatalf("%s: write: %v", name, err)
		}
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Errorf("%s: connection stayed open; want close", name)
		}
		_ = c.Close()
	}
}

// A connection that never sends its preface is closed after the timeout.
func TestDirectPrefaceTimeout(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	ctx, cancel := context.WithCancel(context.Background())
	dl := listenDirect(srv, io.Discard, StunConfig{Primary: "off"})
	if dl == nil {
		cancel()
		t.Fatal("listenDirect returned nil")
	}
	dl.prefaceTimeout = 150 * time.Millisecond
	go dl.serve(ctx)
	t.Cleanup(func() {
		cancel()
		_ = dl.Close()
	})

	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", dl.port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	start := time.Now()
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("idle connection stayed open; want close")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("preface timeout took %s, want ~%s", d, dl.prefaceTimeout)
	}
}

// A direct session is revoked on the node: setKeys closes an active direct SSH
// connection whose caller key is no longer authorized, but a still-authorized
// session survives a key refresh.
func TestDirectRevocation(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	authorized := []string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))}
	srv.setKeys(authorized)
	dl := startDirect(t, srv)

	cl, err := dialDirect(t, dl, k)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := cl.NewSession()
	if out, err := s.Output("echo live"); err != nil || string(out) != "live\n" {
		t.Fatalf("live session: %q %v", out, err)
	}

	// A refresh that still lists the key must not disturb the session.
	srv.setKeys(authorized)
	s, _ = cl.NewSession()
	if out, err := s.Output("echo still"); err != nil || string(out) != "still\n" {
		t.Fatalf("session closed by a no-op key refresh: %q %v", out, err)
	}

	done := make(chan error, 1)
	go func() { done <- cl.Wait() }()
	srv.setKeys(nil) // revoke
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("revoked direct session stayed open")
	}
}

// candidates carry the listener's port and only addresses a peer could dial,
// re-enumerated from the host's interfaces.
func TestDirectCandidates(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect(t, srv)
	for _, c := range dl.candidates() {
		if c.Type != "host" {
			t.Errorf("candidate type = %q, want host", c.Type)
		}
		if c.Port != dl.port {
			t.Errorf("candidate port = %d, want %d", c.Port, dl.port)
		}
		ip, err := netip.ParseAddr(c.Host)
		if err != nil || !netiface.Usable(ip) {
			t.Errorf("candidate host %q is not a usable address (%v)", c.Host, err)
		}
	}
	var nilLink *directLink
	if nilLink.candidates() != nil {
		t.Error("a missing listener must report no candidates")
	}
}
