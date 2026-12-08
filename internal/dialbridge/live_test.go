package dialbridge

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// sessionConn adapts an in-process dialbridge.Session to net.Conn so
// ssh.NewClientConn can speak SSH directly over it without a loopback socket.
type sessionConn struct {
	sess *Session
	pr   *io.PipeReader
	pw   *io.PipeWriter
}

func (c *sessionConn) Read(b []byte) (int, error)       { return c.pr.Read(b) }
func (c *sessionConn) Write(b []byte) (int, error) {
	if err := c.sess.Write(b); err != nil {
		return 0, err
	}
	return len(b), nil
}
func (c *sessionConn) Close() error                     { _ = c.pr.Close(); _ = c.pw.Close(); return c.sess.Close() }
func (c *sessionConn) LocalAddr() net.Addr              { return sessionAddr("local") }
func (c *sessionConn) RemoteAddr() net.Addr             { return sessionAddr("remote") }
func (c *sessionConn) SetDeadline(time.Time) error      { return nil }
func (c *sessionConn) SetReadDeadline(time.Time) error  { return nil }
func (c *sessionConn) SetWriteDeadline(time.Time) error { return nil }

type sessionAddr string

func (a sessionAddr) Network() string { return "dialbridge" }
func (a sessionAddr) String() string  { return string(a) }

// TestLiveDial is an opt-in end-to-end check against a real tunn.sh relay: it
// starts an in-process Session, connects one SSH session through it to a real
// room node, and runs a command. Set TUNN_LIVE=1 to run it; TUNN_LIVE_KEY /
// TUNN_LIVE_RELAY / TUNN_LIVE_NODE override the defaults.
func TestLiveDial(t *testing.T) {
	t.Parallel()
	if os.Getenv("TUNN_LIVE") == "" {
		t.Skip("set TUNN_LIVE=1 to run the live dial test")
	}
	keyPath := envOr("TUNN_LIVE_KEY", filepath.Join(os.Getenv("HOME"), ".ssh", "id_rsa"))
	relay := envOr("TUNN_LIVE_RELAY", "tunn.sh")
	node := envOr("TUNN_LIVE_NODE", "workstation-a")

	pem, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read key %s: %v", keyPath, err)
	}
	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}

	pr, pw := io.Pipe()
	sess, err := Start(Config{
		Relay: relay, User: os.Getenv("USER"), Target: node + ".tunn", Port: "22",
		Signer: signer,
		OnData: func(chunk []byte) bool {
			_, werr := pw.Write(chunk)
			return werr == nil
		},
		OnClose: func(err error) {
			_ = pw.CloseWithError(err)
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	conn := &sessionConn{sess: sess, pr: pr, pw: pw}
	defer func() { _ = conn.Close() }()

	// A full SSH handshake over the in-process Session proves the whole path:
	// Go dial engine -> relay signaling -> LAN/WAN direct or relay -> node sshd.
	cconn, chans, reqs, err := ssh.NewClientConn(conn, node+".tunn", &ssh.ClientConfig{
		User:            os.Getenv("USER"),
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         25 * time.Second,
	})
	if err != nil {
		t.Fatalf("inner ssh handshake through dial: %v", err)
	}
	cl := ssh.NewClient(cconn, chans, reqs)
	defer cl.Close()
	sshSess, err := cl.NewSession()
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	defer sshSess.Close()
	out, err := sshSess.Output("echo tunn-dial-ok; hostname")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	got := strings.TrimSpace(string(out))
	t.Logf("node %s said: %s", node, got)
	if !strings.Contains(got, "tunn-dial-ok") {
		t.Fatalf("output = %q, want tunn-dial-ok", got)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
