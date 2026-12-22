// Diagnostic-stream end-to-end test: a real caller reaches a real node over the
// central relay's `ssh tunn.sh diag <name>` command and runs the internal/diag
// protocol (echo pings and a bounded bandwidth phase) with no SSH session.
package integration

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/server"
)

// stdioDuplex joins a session's stdin and stdout into one ReadWriteCloser for
// the diag client.
type stdioDuplex struct {
	io.Reader
	io.WriteCloser
}

// relaySSHClient opens a real SSH client to the given edge as the caller whose
// private key is keyPath.
func relaySSHClient(t *testing.T, keyPath string, port int) *gossh.Client {
	t.Helper()
	pem, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.ParsePrivateKey(pem)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &gossh.ClientConfig{
		User:            "x",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	client, err := gossh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port), cfg)
	if err != nil {
		t.Fatalf("ssh to relay: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// A diagnostic session over the central relay: the caller runs `diag gpu`, the
// relay proxies it to the node, and the node answers echo pings and a bounded
// bandwidth download.
func TestDiagCentralRelay(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	client := relaySSHClient(t, m.adminKey, m.callerPort)
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	sess.Stderr = &stderr
	if err := sess.Start("diag gpu"); err != nil {
		t.Fatalf("start diag: %v", err)
	}

	c := diag.NewConn(stdioDuplex{Reader: stdout, WriteCloser: stdin})
	for i := 0; i < 3; i++ {
		if _, err := c.Ping([]byte("e2e-diag")); err != nil {
			t.Fatalf("ping %d over the central relay: %v (stderr: %s)", i, err, stderr.String())
		}
	}
	res, err := c.BwDown(80 * time.Millisecond)
	if err != nil {
		t.Fatalf("bw-down over the central relay: %v (stderr: %s)", err, stderr.String())
	}
	if res.Bytes <= 0 {
		t.Fatalf("bw-down Bytes = %d, want > 0", res.Bytes)
	}
	if _, err := c.BwUp(60 * time.Millisecond); err != nil {
		t.Fatalf("bw-up over the central relay: %v", err)
	}
	if err := c.Bye(); err != nil {
		t.Fatalf("bye: %v", err)
	}
	if err := sess.Wait(); err != nil {
		t.Fatalf("diag session exited non-zero: %v (stderr: %s)", err, stderr.String())
	}
}

// An unknown target fails cleanly: a non-zero exit and a reason on stderr, so a
// caller learns diagnostics are unavailable rather than hanging.
func TestDiagUnknownTarget(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	client := relaySSHClient(t, m.adminKey, m.callerPort)
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	sess.Stderr = &stderr
	err = sess.Run("diag nope")
	if err == nil {
		t.Fatal("diag of an unknown node succeeded")
	}
	if stderr.Len() == 0 {
		t.Fatalf("diag of an unknown node produced no stderr reason")
	}
}
