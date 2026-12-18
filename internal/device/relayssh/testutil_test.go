package relayssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/dial"
)

// eventually polls cond until it returns true or timeout elapses, using a
// ticker rather than time.Sleep.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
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
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
	}
}

// fakeTimer is a single timer or AfterFunc callback registered on fakeClock.
type fakeTimer struct {
	deadline time.Time
	dur      time.Duration
	ch       chan time.Time
	fn       func()
	stopped  bool
}

// fakeClock is a goroutine-safe controllable clock for deterministic tests
// without wall-clock sleeps.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeTimer
	armed   chan struct{}
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{
		now:   start,
		armed: make(chan struct{}, 1),
	}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) notifyArmed() {
	select {
	case c.armed <- struct{}{}:
	default:
	}
}

func (c *fakeClock) removeLocked(target *fakeTimer) {
	for i, ft := range c.waiters {
		if ft == target {
			c.waiters[i] = c.waiters[len(c.waiters)-1]
			c.waiters[len(c.waiters)-1] = nil
			c.waiters = c.waiters[:len(c.waiters)-1]
			return
		}
	}
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	if d <= 0 {
		c.mu.Unlock()
		go f()
		return func() bool { return false }
	}
	ft := &fakeTimer{
		deadline: c.now.Add(d),
		dur:      d,
		fn:       f,
	}
	c.waiters = append(c.waiters, ft)
	c.mu.Unlock()
	c.notifyArmed()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ft.stopped {
			return false
		}
		ft.stopped = true
		c.removeLocked(ft)
		return true
	}
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var due []*fakeTimer
	kept := c.waiters[:0]
	for _, ft := range c.waiters {
		if ft.stopped {
			continue
		}
		if !ft.deadline.After(now) {
			ft.stopped = true
			due = append(due, ft)
		} else {
			kept = append(kept, ft)
		}
	}
	c.waiters = kept
	c.mu.Unlock()

	for _, ft := range due {
		if ft.ch != nil {
			ft.ch <- now
		}
		if ft.fn != nil {
			ft.fn()
		}
	}
}

// newTestPool returns an isolated RelayPool and closes it on test cleanup so
// parallel tests never share defaultRelayPool or leak reaper goroutines.
func newTestPool(t *testing.T) *RelayPool {
	t.Helper()
	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

// deadPort returns a loopback port nothing is listening on.
func deadPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// dialAndSplice returns a HandleSSH callback that forwards each incoming
// WebSocket net.Conn to a test TCP listener at addr.
func dialAndSplice(addr string) func(net.Conn) {
	return func(c net.Conn) {
		defer c.Close()
		back, err := net.Dial("tcp", addr)
		if err != nil {
			return
		}
		defer back.Close()
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(back, c)
			_ = back.Close()
			_ = c.Close()
			close(done)
		}()
		_, _ = io.Copy(c, back)
		_ = back.Close()
		_ = c.Close()
		<-done
	}
}

// testHostKey generates an ed25519 host key for tests.
func testHostKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

// authKeyLine renders priv's public key in authorized_keys form.
func authKeyLine(t *testing.T, priv ed25519.PrivateKey) string {
	t.Helper()
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

// echoBackend echoes whatever the caller sends, then half-closes its write side.
func echoBackend(c net.Conn) {
	_, _ = io.Copy(c, c)
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

type testNode struct {
	hostKeyLine string
	port        int
}

func startTestNode(t *testing.T, key ed25519.PrivateKey, token string, backend func(net.Conn)) *testNode {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	v3 := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if token != "" {
				tok, _, ok := proto.ParseDirectSNI(h.ServerName)
				if !ok || tok != token {
					return nil, errors.New("sim: bad token")
				}
			}
			return v3, nil
		},
	}
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.Listen(tlsConf, &quic.Config{})
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
	})
	go func() {
		for {
			conn, err := ln.Accept(context.Background())
			if err != nil {
				return
			}
			go func(conn *quic.Conn) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				st, err := conn.AcceptStream(ctx)
				if err != nil {
					return
				}
				backend(&testQUICStreamConn{st: st, conn: conn})
			}(conn)
		}
	}()
	return &testNode{
		hostKeyLine: authKeyLine(t, key),
		port:        pc.LocalAddr().(*net.UDPAddr).Port,
	}
}

type testQUICStreamConn struct {
	st   *quic.Stream
	conn *quic.Conn
}

func (c *testQUICStreamConn) Read(b []byte) (int, error)         { return c.st.Read(b) }
func (c *testQUICStreamConn) Write(b []byte) (int, error)        { return c.st.Write(b) }
func (c *testQUICStreamConn) Close() error                       { return c.st.Close() }
func (c *testQUICStreamConn) CloseWrite() error                  { return c.st.Close() }
func (c *testQUICStreamConn) LocalAddr() net.Addr                { return c.conn.LocalAddr() }
func (c *testQUICStreamConn) RemoteAddr() net.Addr               { return c.conn.RemoteAddr() }
func (c *testQUICStreamConn) SetDeadline(t time.Time) error      { return c.st.SetDeadline(t) }
func (c *testQUICStreamConn) SetReadDeadline(t time.Time) error  { return c.st.SetReadDeadline(t) }
func (c *testQUICStreamConn) SetWriteDeadline(t time.Time) error { return c.st.SetWriteDeadline(t) }

// transportConn adapts dial.Duplex to net.Conn for channelPipe / resume tests.
type transportConn struct{ d dial.Duplex }

func newTransportConn(d dial.Duplex) *transportConn { return &transportConn{d: d} }

func (c *transportConn) Read(b []byte) (int, error)  { return c.d.Read(b) }
func (c *transportConn) Write(b []byte) (int, error) { return c.d.Write(b) }
func (c *transportConn) Close() error                { return c.d.Close() }
func (c *transportConn) CloseWrite() error           { return c.d.CloseWrite() }
func (c *transportConn) LocalAddr() net.Addr         { return dummyAddr{} }
func (c *transportConn) RemoteAddr() net.Addr        { return dummyAddr{} }
func (c *transportConn) SetDeadline(t time.Time) error {
	if ds, ok := c.d.(interface{ SetDeadline(time.Time) error }); ok {
		return ds.SetDeadline(t)
	}
	return nil
}
func (c *transportConn) SetReadDeadline(t time.Time) error {
	if ds, ok := c.d.(interface{ SetReadDeadline(time.Time) error }); ok {
		return ds.SetReadDeadline(t)
	}
	return nil
}
func (c *transportConn) SetWriteDeadline(t time.Time) error {
	if ds, ok := c.d.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return ds.SetWriteDeadline(t)
	}
	return nil
}

type dummyAddr struct{}

func (dummyAddr) Network() string { return "tunn" }
func (dummyAddr) String() string  { return "tunn" }
