package ssh443

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// testSigner returns a fresh ed25519 SSH signer.
func testSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// startSSHD starts a real SSH server on a loopback port that accepts any key
// and serves a session channel: `echo <text>`, `cat` (echo stdin), `exit <n>`.
func startSSHD(t *testing.T) (string, ssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return nil, nil
		},
	}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSSHD(c, cfg)
		}
	}()
	return ln.Addr().String(), hostSigner.PublicKey()
}

func serveSSHD(c net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "session only")
			continue
		}
		ch, requests, err := nc.Accept()
		if err != nil {
			continue
		}
		go serveSession(ch, requests)
	}
}

func serveSession(ch ssh.Channel, requests <-chan *ssh.Request) {
	defer ch.Close()
	for req := range requests {
		switch req.Type {
		case "exec":
			cmd := parseExec(req.Payload)
			req.Reply(true, nil)
			runExec(ch, cmd)
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			return
		case "shell", "pty-req", "env", "window-change":
			req.Reply(true, nil)
		default:
			req.Reply(false, nil)
		}
	}
}

func parseExec(p []byte) string {
	if len(p) < 4 {
		return ""
	}
	n := binary.BigEndian.Uint32(p[:4])
	if int(n) > len(p)-4 {
		n = uint32(len(p) - 4)
	}
	return string(p[4 : 4+n])
}

func runExec(ch ssh.Channel, cmd string) {
	switch {
	case strings.HasPrefix(cmd, "echo "):
		_, _ = ch.Write([]byte(strings.TrimPrefix(cmd, "echo ") + "\n"))
	case cmd == "cat":
		_, _ = io.Copy(ch, ch) // echo stdin to stdout until EOF
	default:
		_, _ = ch.Write([]byte("unknown: " + cmd + "\n"))
	}
}

// startRelay builds a real internal/edgehttp.Server wired to a real SSH server, plus
// a room whose admin key is the caller's. It returns the ws:// address and the
// SSH host key the caller must pin.
func startRelay(t *testing.T, admin ssh.Signer) (string, ssh.PublicKey) {
	t.Helper()
	sshAddr, hostKey := startSSHD(t)
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	if _, err := st.CreateRoom(store.KeyString(admin.PublicKey())); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(edgehttp.New(edgehttp.Config{Mesh: m, SSHAddr: sshAddr}).Handler())
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), hostKey
}

// TestDialEndToEnd: a real internal/edgehttp.Server fronting a real SSH server,
// reached with ssh443.Dial, carries a real ssh.NewClientConn, a session exec
// and a multi-MiB bidirectional transfer.
func TestDialEndToEnd(t *testing.T) {
	t.Parallel()
	key := testSigner(t)
	addr, hostKey := startRelay(t, key)

	conn, err := DialWS(context.Background(), addr, key)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	cc, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
	})
	if err != nil {
		t.Fatalf("ssh handshake over :443: %v", err)
	}
	cl := ssh.NewClient(cc, chans, reqs)
	defer cl.Close()

	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := sess.Output("echo hello")
	if err != nil || string(out) != "hello\n" {
		t.Fatalf("exec = %q, %v; want hello", out, err)
	}

	// Multi-MiB transfer both ways through the WebSocket framing.
	payload := bytes.Repeat([]byte("0123456789abcdef"), 256*1024) // 4 MiB
	bs, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := bs.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := bs.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := bs.Start("cat"); err != nil {
		t.Fatal(err)
	}
	go func() {
		_, _ = stdin.Write(payload)
		_ = stdin.Close()
	}()
	got, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("transfer mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	_ = bs.Close()
}

// An unknown caller key is refused by the relay's upgrade auth, and the proxy
// can tell that apart from a transport failure.
func TestDialUnknownKeyRejected(t *testing.T) {
	t.Parallel()
	admin := testSigner(t)
	stranger := testSigner(t)
	addr, _ := startRelay(t, admin)

	if _, err := DialWS(context.Background(), addr, stranger); err == nil {
		t.Fatal("an unauthorized key completed the upgrade")
	} else if !errors.Is(err, errUnauthorized) {
		t.Fatalf("stranger error = %v, want unauthorized", err)
	}
}

// TestDialSingleLargeWrite verifies that a single write larger than
// coder/websocket's 32 KiB default read limit (e.g. > 64 KiB) succeeds cleanly
// through ssh443 <-> edgehttp.serveSSH without triggering 1009 StatusMessageTooBig.
func TestDialSingleLargeWrite(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(c, c)
	}()

	key := testSigner(t)
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRoom(store.KeyString(key.PublicKey())); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(edgehttp.New(edgehttp.Config{
		Mesh:    mesh.New(st),
		SSHAddr: ln.Addr().String(),
	}).Handler())
	t.Cleanup(srv.Close)

	conn, err := DialWS(context.Background(), strings.TrimPrefix(srv.URL, "http://"), key)
	if err != nil {
		t.Fatalf("DialWS: %v", err)
	}
	defer conn.Close()

	payload := bytes.Repeat([]byte("A1B2C3D4"), 12*1024) // 96 KiB in one Write
	if n, err := conn.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("single large Write = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("ReadFull(%d bytes): %v", len(payload), err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("echoed payload mismatch")
	}
}

// TestDialRSAKey verifies that an RSA SSH key (whose Signature.Format can be
// rsa-sha2-256 / rsa-sha2-512 rather than "ssh-rsa") authenticates end-to-end
// through ssh443.DialWS and edgehttp.verifyUpgradeAuth.
func TestDialRSAKey(t *testing.T) {
	t.Parallel()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	addr, hostKey := startRelay(t, rsaKey)

	conn, err := DialWS(context.Background(), addr, rsaKey)
	if err != nil {
		t.Fatalf("DialWS with RSA key: %v", err)
	}
	defer conn.Close()

	cc, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(rsaKey)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
	})
	if err != nil {
		t.Fatalf("ssh handshake over :443 with RSA key: %v", err)
	}
	cl := ssh.NewClient(cc, chans, reqs)
	defer cl.Close()

	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := sess.Output("echo rsa-ok")
	if err != nil || string(out) != "rsa-ok\n" {
		t.Fatalf("exec = %q, %v; want rsa-ok", out, err)
	}
}
