package stun

import (
	"net"
	"os"
	"sync"
	"time"
)

// Datagram is one datagram the demultiplexer routed to a ChanConn: the payload
// and the address it arrived from.
type Datagram struct {
	Data []byte
	Addr net.Addr
}

// ChanConn is a PacketConn view of a datagram channel. Both direct-path owners
// (the dial runner and the node's direct listener) hand their single UDP socket
// to a quic.Transport, which then owns every read: it decodes QUIC packets
// itself and hands the rest back through ReadNonQUICPacket, which the owner
// enqueues as Datagrams. ChanConn makes that channel the STUN client's view of
// the same socket — reads come from the channel, writes go through the
// transport's WriteTo — so the STUN gather and the punch spray run on the same
// NAT mapping QUIC uses without either side stealing the other's datagrams.
//
// Close is a no-op: the shared socket belongs to the caller (the runner /
// direct listener), which closes the transport and then the socket.
//
// This file is deliberately stdlib-only: internal/x/stun must not gain a quic-go
// dependency. The transport is reached through the writeTo/localAddr closures.
type ChanConn struct {
	writeTo   func([]byte, net.Addr) (int, error)
	localAddr func() net.Addr
	ch        <-chan Datagram
	closed    <-chan struct{}

	mu       sync.Mutex
	deadline time.Time
}

// NewChanConn returns a PacketConn that reads datagrams from ch and writes them
// through writeTo. localAddr reports the shared socket's local address. Closing
// or closing closed makes a parked ReadFrom return net.ErrClosed. writeTo,
// localAddr and ch must not be nil; closed may be nil (then only ch delivers).
func NewChanConn(writeTo func([]byte, net.Addr) (int, error), localAddr func() net.Addr, ch <-chan Datagram, closed <-chan struct{}) *ChanConn {
	return &ChanConn{writeTo: writeTo, localAddr: localAddr, ch: ch, closed: closed}
}

// ReadFrom returns the next datagram, blocking until one arrives, the read
// deadline passes (os.ErrDeadlineExceeded) or the conn's closed channel is
// closed (net.ErrClosed). A datagram longer than p is truncated, exactly as a
// datagram socket would.
func (c *ChanConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.mu.Lock()
	dl := c.deadline
	c.mu.Unlock()
	var timeout <-chan time.Time
	if !dl.IsZero() {
		t := time.NewTimer(time.Until(dl))
		defer t.Stop()
		timeout = t.C
	}
	select {
	case d := <-c.ch:
		n := copy(p, d.Data)
		return n, d.Addr, nil
	case <-timeout:
		return 0, nil, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, nil, net.ErrClosed
	}
}

// WriteTo sends p to addr through the shared transport.
func (c *ChanConn) WriteTo(p []byte, addr net.Addr) (int, error) { return c.writeTo(p, addr) }

// Close is a no-op: the shared socket is owned by the caller.
func (c *ChanConn) Close() error { return nil }

// LocalAddr reports the shared socket's local address.
func (c *ChanConn) LocalAddr() net.Addr { return c.localAddr() }

// SetDeadline sets the read deadline; the write path never blocks.
func (c *ChanConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

// SetReadDeadline arms the deadline ReadFrom honours. A zero time clears it.
func (c *ChanConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

// SetWriteDeadline is a no-op: the transport's write path carries no deadline.
func (c *ChanConn) SetWriteDeadline(time.Time) error { return nil }
