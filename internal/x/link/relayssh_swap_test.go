package link_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
)

type relayTransportConn struct {
	d link.Duplex
}

func (c *relayTransportConn) Read(p []byte) (int, error)  { return c.d.Read(p) }
func (c *relayTransportConn) Write(p []byte) (int, error) { return c.d.Write(p) }
func (c *relayTransportConn) Close() error                { return c.d.Close() }
func (c *relayTransportConn) LocalAddr() net.Addr         { return dummyAddr("local") }
func (c *relayTransportConn) RemoteAddr() net.Addr        { return dummyAddr("remote") }
func (c *relayTransportConn) SetDeadline(t time.Time) error {
	if dc, ok := c.d.(interface{ SetDeadline(time.Time) error }); ok {
		return dc.SetDeadline(t)
	}
	return nil
}
func (c *relayTransportConn) SetReadDeadline(t time.Time) error {
	if dc, ok := c.d.(interface{ SetReadDeadline(time.Time) error }); ok {
		return dc.SetReadDeadline(t)
	}
	return nil
}
func (c *relayTransportConn) SetWriteDeadline(t time.Time) error {
	if dc, ok := c.d.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return dc.SetWriteDeadline(t)
	}
	return nil
}

type dummyAddr string

func (a dummyAddr) Network() string { return "pipe" }
func (a dummyAddr) String() string  { return string(a) }

type blackholeableSSHChannel struct {
	conn       net.Conn
	blackholed atomic.Bool
	release    chan struct{}
}

func newBlackholeableSSHChannel(t *testing.T, conn net.Conn) *blackholeableSSHChannel {
	t.Helper()
	ch := &blackholeableSSHChannel{
		conn:    conn,
		release: make(chan struct{}),
	}
	t.Cleanup(func() {
		close(ch.release)
		_ = conn.Close()
	})
	return ch
}

func (c *blackholeableSSHChannel) blackhole() { c.blackholed.Store(true) }

func (c *blackholeableSSHChannel) Read(b []byte) (int, error) {
	if c.blackholed.Load() {
		<-c.release
		return 0, io.EOF
	}
	n, err := c.conn.Read(b)
	if c.blackholed.Load() {
		<-c.release
		return 0, io.EOF
	}
	return n, err
}

func (c *blackholeableSSHChannel) Write(b []byte) (int, error) {
	if c.blackholed.Load() {
		<-c.release
		return 0, io.EOF
	}
	return c.conn.Write(b)
}

func (c *blackholeableSSHChannel) Close() error {
	if c.blackholed.Load() {
		<-c.release
		return nil
	}
	return c.conn.Close()
}

func (c *blackholeableSSHChannel) CloseWrite() error { return nil }
func (c *blackholeableSSHChannel) SendRequest(string, bool, []byte) (bool, error) {
	return false, nil
}
func (c *blackholeableSSHChannel) Stderr() io.ReadWriter { return nil }

// TestResumeClientSwapTransportFromBlackholedChannelPipe reproduces the VPN-off
// relay->direct upgrade deadlock: a live resume.Client riding a channelPipe has
// its underlying SSH channel blackholed, then SwapTransport installs a healthy
// direct transport. serveTransport must switch promptly without hanging on the
// blackholed channelPipe, and bidirectional data must flow over the new path.
func TestResumeClientSwapTransportFromBlackholedChannelPipe(t *testing.T) {
	t.Parallel()
	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })

	relayClientRaw, relayServer := net.Pipe()
	t.Cleanup(func() { _ = relayServer.Close() })
	go mgr.Serve(relayServer)

	bhCh := newBlackholeableSSHChannel(t, relayClientRaw)
	relayPipe := relayssh.NewChannelPipe(bhCh, nil)
	relayTr := &relayTransportConn{d: relayPipe}

	var dialed atomic.Int32
	client, err := resume.NewClient(func() (net.Conn, error) {
		if dialed.Add(1) == 1 {
			return relayTr, nil
		}
		return nil, errors.New("unexpected redial")
	}, resume.ClientDefaults())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(ctx) }()
	t.Cleanup(func() {
		_ = client.Close()
		cancel()
		select {
		case <-runDone:
		case <-time.After(2 * time.Second):
		}
	})

	var serverConn *resume.VirtualConn
	acceptDone := make(chan error, 1)
	go func() {
		var err error
		serverConn, err = mgr.Accept()
		acceptDone <- err
	}()

	select {
	case <-client.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("resume.Client did not become ready on initial channelPipe")
	}
	select {
	case err := <-acceptDone:
		if err != nil {
			t.Fatalf("mgr.Accept: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("mgr.Accept did not return")
	}
	t.Cleanup(func() { _ = serverConn.Close() })

	clientConn := client.Conn()
	t.Cleanup(func() { _ = clientConn.Close() })

	// Verify the session is live on the relay channelPipe before blackholing.
	if _, err := clientConn.Write([]byte("before-swap")); err != nil {
		t.Fatalf("client Write before swap: %v", err)
	}
	buf := make([]byte, len("before-swap"))
	if _, err := io.ReadFull(serverConn, buf); err != nil {
		t.Fatalf("server Read before swap: %v", err)
	}
	if string(buf) != "before-swap" {
		t.Fatalf("server got %q, want %q", buf, "before-swap")
	}
	// Confirm a server->client frame arrives before blackholing: resume.Client.open
	// pipelines 0-RTT DATA behind frameOpen, so reading server->client data proves
	// readLoopOpen has already consumed frameOK and cleared openPending (otherwise
	// blackholing could swallow frameOK and wedge SwapTransport in waitOpenConfirmed).
	if _, err := serverConn.Write([]byte("before-swap-ack")); err != nil {
		t.Fatalf("server Write before swap: %v", err)
	}
	ackBuf := make([]byte, len("before-swap-ack"))
	if _, err := io.ReadFull(clientConn, ackBuf); err != nil {
		t.Fatalf("client Read before swap: %v", err)
	}
	if string(ackBuf) != "before-swap-ack" {
		t.Fatalf("client got %q, want %q", ackBuf, "before-swap-ack")
	}

	// Blackhole the relay channel (VPN off: Read/Write/Close all hang).
	bhCh.blackhole()

	// Upgrade to a healthy direct transport via SwapTransport.
	directClient, directServer := net.Pipe()
	t.Cleanup(func() {
		_ = directClient.Close()
		_ = directServer.Close()
	})
	go mgr.Serve(directServer)

	swapCtx, swapCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer swapCancel()
	if err := client.SwapTransport(swapCtx, directClient); err != nil {
		t.Fatalf("SwapTransport: %v", err)
	}

	// Bidirectional data must flow promptly over the swapped direct transport;
	// if serveTransport were wedged waiting on the blackholed channelPipe,
	// these reads/writes would hang until timeout.
	ioDone := make(chan error, 1)
	go func() {
		if _, err := clientConn.Write([]byte("after-swap-ping")); err != nil {
			ioDone <- fmt.Errorf("client Write after swap: %w", err)
			return
		}
		gotPing := make([]byte, len("after-swap-ping"))
		if _, err := io.ReadFull(serverConn, gotPing); err != nil {
			ioDone <- fmt.Errorf("server Read after swap: %w", err)
			return
		}
		if string(gotPing) != "after-swap-ping" {
			ioDone <- fmt.Errorf("server got %q, want %q", gotPing, "after-swap-ping")
			return
		}
		if _, err := serverConn.Write([]byte("after-swap-pong")); err != nil {
			ioDone <- fmt.Errorf("server Write after swap: %w", err)
			return
		}
		gotPong := make([]byte, len("after-swap-pong"))
		if _, err := io.ReadFull(clientConn, gotPong); err != nil {
			ioDone <- fmt.Errorf("client Read after swap: %w", err)
			return
		}
		if string(gotPong) != "after-swap-pong" {
			ioDone <- fmt.Errorf("client got %q, want %q", gotPong, "after-swap-pong")
			return
		}
		ioDone <- nil
	}()

	select {
	case err := <-ioDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("bidirectional data stalled after SwapTransport (serveTransport wedged on blackholed channelPipe)")
	}
}
