package relayssh

import (
	"io"
	"net"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
)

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

// transportConn adapts link.Duplex to net.Conn for channelPipe / resume tests.
type transportConn struct{ d link.Duplex }

func newTransportConn(d link.Duplex) *transportConn { return &transportConn{d: d} }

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
