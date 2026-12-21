package node

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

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

// eventually polls cond until it returns true or timeout elapses, using a
// ticker + select instead of time.Sleep.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		}
	}
}

// lockedBuf is a concurrency-safe bytes.Buffer for capturing log output in tests.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// fakeSSHChannel is a minimal ssh.Channel for unit tests.
// Its zero value (&fakeSSHChannel{}) acts as a discard/EOF stub (Read returns
// io.EOF, Close is a no-op). Construct with newFakeSSHChannel() for a pipe-backed
// channel that supports feedInput and records writes for output().
type fakeSSHChannel struct {
	inR      *io.PipeReader
	inWriter *io.PipeWriter

	mu  sync.Mutex
	out bytes.Buffer
}

func newFakeSSHChannel() *fakeSSHChannel {
	r, w := io.Pipe()
	return &fakeSSHChannel{inR: r, inWriter: w}
}

func (c *fakeSSHChannel) feedInput(s string) {
	_, _ = c.inWriter.Write([]byte(s))
}

func (c *fakeSSHChannel) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *fakeSSHChannel) Read(p []byte) (int, error) {
	if c.inR == nil {
		return 0, io.EOF
	}
	return c.inR.Read(p)
}

func (c *fakeSSHChannel) Write(p []byte) (int, error) {
	if c.inR == nil {
		return len(p), nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.Write(p)
}

func (c *fakeSSHChannel) Close() error {
	if c.inWriter != nil {
		_ = c.inWriter.Close()
	}
	if c.inR != nil {
		return c.inR.Close()
	}
	return nil
}

func (c *fakeSSHChannel) CloseWrite() error                              { return nil }
func (c *fakeSSHChannel) SendRequest(string, bool, []byte) (bool, error) { return true, nil }

func (c *fakeSSHChannel) Stderr() io.ReadWriter {
	return struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(nil), io.Discard}
}

func waitOutput(t *testing.T, ch *fakeSSHChannel, want string) {
	t.Helper()
	eventually(t, 2*time.Second, "output containing "+want, func() bool {
		return strings.Contains(ch.output(), want)
	})
}
