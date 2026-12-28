package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// fakeNodeHostKey is the host key a fake node announces in its hello.
const fakeNodeHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeNodeHostKey"

// mintSigner returns a fresh ed25519 SSH signer and its store key string.
func mintSigner(t *testing.T) (gossh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer, store.KeyString(signer.PublicKey())
}

// sessionKeyPair returns a fresh SSH public key and its store key string.
func sessionKeyPair(t *testing.T) (ssh.PublicKey, string) {
	t.Helper()
	signer, key := mintSigner(t)
	return signer.PublicKey(), key
}

// testKey returns a fresh ed25519 public key in store string form.
func testKey(t *testing.T) string {
	t.Helper()
	_, key := mintSigner(t)
	return key
}

// newSSHTestServer creates a Server from cfg (defaulting HostKeyPath and Public
// when empty) and closes it on test cleanup.
func newSSHTestServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	if cfg.HostKeyPath == "" && len(cfg.HostKeyPEM) == 0 {
		cfg.HostKeyPath = filepath.Join(t.TempDir(), "host_ed25519")
	}
	if cfg.Public == "" {
		cfg.Public = "tunn.sh"
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// listenSSHTest binds an ephemeral loopback listener and serves s.SSH on it
// (wrapping with s.WrapSSHListener when wrap is true).
func listenSSHTest(t *testing.T, s *Server, wrap bool) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	serveLn := ln
	if wrap {
		serveLn = s.WrapSSHListener(ln)
	}
	go func() { _ = s.SSH.Serve(serveLn) }()
	return ln
}

// startSSHTestServer starts an in-process SSH server on a loopback ephemeral
// port and returns the server and its listener address.
func startSSHTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := newSSHTestServer(t, Config{})
	return s, listenSSHTest(t, s, false).Addr().String()
}

func sshClientConfigForUser(user string, signer gossh.Signer) *gossh.ClientConfig {
	return &gossh.ClientConfig{
		User:            user,
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
}

func sshClientConfig(signer gossh.Signer) *gossh.ClientConfig {
	return sshClientConfigForUser("tunn", signer)
}

// dialSSHAs connects an SSH client to addr as user using signer and closes it
// on cleanup.
func dialSSHAs(t *testing.T, addr, user string, signer gossh.Signer) *gossh.Client {
	t.Helper()
	c, err := gossh.Dial("tcp", addr, sshClientConfigForUser(user, signer))
	if err != nil {
		t.Fatalf("ssh dial %s@%s: %v", user, addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dialSSH connects an SSH client to addr as "tunn" using signer and closes it
// on cleanup.
func dialSSH(t *testing.T, addr string, signer gossh.Signer) *gossh.Client {
	t.Helper()
	return dialSSHAs(t, addr, "tunn", signer)
}

// dialSSHWithPrefix connects TCP to addr, writes prefix (e.g. a PROXY v1
// header) before the SSH handshake, and returns the resulting SSH client.
func dialSSHWithPrefix(t *testing.T, addr, prefix string, signer gossh.Signer) (*gossh.Client, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if prefix != "" {
		if _, err := io.WriteString(conn, prefix); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	cc, chans, reqs, err := gossh.NewClientConn(conn, addr, sshClientConfig(signer))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = cc.Close()
		return nil, err
	}
	return gossh.NewClient(cc, chans, reqs), nil
}

// runSSH runs cmd (or a non-PTY shell when cmd == "") on c and returns stdout,
// stderr, and the exit code.
func runSSH(t *testing.T, c *gossh.Client, cmd string) (string, string, int) {
	t.Helper()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var out, errb bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errb
	if cmd == "" {
		err = sess.Shell()
		if err == nil {
			err = sess.Wait()
		}
	} else {
		err = sess.Run(cmd)
	}
	code := 0
	if err != nil {
		var ee *gossh.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("%q: %v", cmd, err)
		}
		code = ee.ExitStatus()
	}
	return out.String(), errb.String(), code
}

func runSSHShell(t *testing.T, addr string, signer gossh.Signer, withPTY bool) (string, string, int) {
	t.Helper()
	c := dialSSH(t, addr, signer)
	defer c.Close()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if withPTY {
		if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
			t.Fatal(err)
		}
	}
	var out, errb bytes.Buffer
	sess.Stdout, sess.Stderr = &out, &errb
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	code := 0
	if err := sess.Wait(); err != nil {
		var ee *gossh.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitStatus()
	}
	return out.String(), errb.String(), code
}

// openTUIShell dials the front door as signer and opens a shell (no PTY),
// returning stdout, stderr and the exit code.
func openTUIShell(t *testing.T, addr string, signer gossh.Signer) (string, string, int) {
	t.Helper()
	return runSSHShell(t, addr, signer, false)
}

// openTUIShellWithPTY dials the front door as signer, requests a PTY, and opens
// a shell, returning stdout, stderr and the exit code.
func openTUIShellWithPTY(t *testing.T, addr string, signer gossh.Signer) (string, string, int) {
	t.Helper()
	return runSSHShell(t, addr, signer, true)
}

// openNodeYamux starts a yamux client session on rw, opens the control stream,
// sends hello, and waits for the welcome response.
func openNodeYamux(t *testing.T, rw io.ReadWriteCloser, hello proto.Msg) (*yamux.Session, *proto.Conn) {
	t.Helper()
	hello.Type = proto.TypeHello
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(rw, cfg)
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	ctrl := proto.NewConn(st)
	if err := ctrl.Send(hello); err != nil {
		t.Fatalf("send hello: %v", err)
	}
	if w, err := ctrl.Recv(); err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("welcome = (%+v, %v)", w, err)
	}
	return sess, ctrl
}

// connectNodeTunnel runs a node tunnel for key on s's mesh with the given hello
// over an in-memory pipe and returns its yamux session and control connection,
// the welcome already read. The node registers a moment after the welcome.
func connectNodeTunnel(t *testing.T, s *Server, key string, hello proto.Msg) (*yamux.Session, *proto.Conn) {
	t.Helper()
	a, b := net.Pipe()
	go func() { _ = s.Mesh.Serve(a, key, "") }()
	return openNodeYamux(t, b, hello)
}

// connectNodeHello runs a node tunnel for key on s's mesh with the given hello
// and waits for the welcome.
func connectNodeHello(t *testing.T, s *Server, key string, hello proto.Msg) {
	t.Helper()
	connectNodeTunnel(t, s, key, hello)
}

// connectFakeNode runs a node tunnel for key on s's mesh over an in-memory
// pipe with a default SSH-capable hello and returns the node's yamux session.
func connectFakeNode(t *testing.T, s *Server, key string) *yamux.Session {
	t.Helper()
	sess, _ := connectNodeTunnel(t, s, key, proto.Msg{
		Platform: "linux/amd64",
		HostKey:  fakeNodeHostKey,
		Streams:  []string{proto.StreamSSH},
	})
	return sess
}

// connectSSHNodeTunnel opens the node subsystem over an SSH client connection,
// starts yamux, sends hello, and waits for the welcome.
func connectSSHNodeTunnel(t *testing.T, cl *gossh.Client, hello proto.Msg) (*yamux.Session, *proto.Conn) {
	t.Helper()
	ch, chReqs, err := cl.OpenChannel("session", nil)
	if err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	go gossh.DiscardRequests(chReqs)
	ok, err := ch.SendRequest("subsystem", true, gossh.Marshal(struct{ Name string }{proto.Subsystem}))
	if err != nil || !ok {
		t.Fatalf("subsystem request = (%v, %v), want (true, nil)", ok, err)
	}
	if hello.Version == 0 {
		hello.Version = proto.Version
	}
	return openNodeYamux(t, ch, hello)
}
