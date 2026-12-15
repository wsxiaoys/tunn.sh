package node

import (
	"bytes"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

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

// directClientTLS builds the QUIC client TLS config for a direct leg: the
// cert's ed25519 public key must equal hostPub (the peer's host key learned
// over the relay), so a foreign QUIC service on the port is refused.
func directClientTLS(hostPub ed25519.PublicKey) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN3},
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("direct: no server certificate")
			}
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPub) {
				return errors.New("direct: peer certificate does not match its host key")
			}
			return nil
		},
	}
}

// directClientTLS3 builds the QUIC client TLS config for a rung-3 leg: it pins
// the peer's host key exactly like directClientTLS and carries the one-time
// token and the leg's flags in the TLS 1.3 ServerName (proto.EncodeDirectSNI)
// while offering tunn-direct/3. cache, when non-nil, enables 0-RTT resumption.
func directClientTLS3(hostPub ed25519.PublicKey, token string, flags byte, cache tls.ClientSessionCache) *tls.Config {
	c := directClientTLS(hostPub)
	sni := proto.EncodeDirectSNI(token, flags)
	if sni == "" {
		return c
	}
	c.ServerName = sni
	if cache != nil {
		c.ClientSessionCache = cache
	}
	return c
}
