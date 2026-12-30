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

	mu        sync.Mutex
	deadline  time.Time
	dlChanged chan struct{}
}

// NewChanConn returns a PacketConn that reads datagrams from ch and writes them
// through writeTo. localAddr reports the shared socket's local address. Closing
// or closing closed makes a parked ReadFrom return net.ErrClosed. writeTo,
// localAddr and ch must not be nil; closed may be nil (then only ch delivers).
func NewChanConn(writeTo func([]byte, net.Addr) (int, error), localAddr func() net.Addr, ch <-chan Datagram, closed <-chan struct{}) *ChanConn {
	return &ChanConn{
		writeTo:   writeTo,
		localAddr: localAddr,
		ch:        ch,
		closed:    closed,
		dlChanged: make(chan struct{}),
	}
}

// ReadFrom returns the next datagram, blocking until one arrives, the read
// deadline passes (os.ErrDeadlineExceeded) or the conn's closed channel is
// closed (net.ErrClosed). A concurrent SetReadDeadline wakes a parked ReadFrom
// immediately to re-evaluate the new deadline. A datagram longer than p is
// truncated, exactly as a datagram socket would.
func (c *ChanConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		if c.closed != nil {
			select {
			case <-c.closed:
				return 0, nil, net.ErrClosed
			default:
			}
		}

		c.mu.Lock()
		dl := c.deadline
		dlCh := c.dlChanged
		c.mu.Unlock()

		var timer *time.Timer
		var timeout <-chan time.Time
		if !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				return 0, nil, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(wait)
			timeout = timer.C
		}

		select {
		case d, ok := <-c.ch:
			if timer != nil {
				timer.Stop()
			}
			if !ok {
				return 0, nil, net.ErrClosed
			}
			n := copy(p, d.Data)
			return n, d.Addr, nil
		case <-timeout:
			return 0, nil, os.ErrDeadlineExceeded
		case <-c.closed:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-dlCh:
			if timer != nil {
				timer.Stop()
			}
			continue
		}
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

// SetReadDeadline arms the deadline ReadFrom honours and wakes any parked
// ReadFrom immediately. A zero time clears the deadline.
func (c *ChanConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	if c.dlChanged != nil {
		close(c.dlChanged)
	}
	c.dlChanged = make(chan struct{})
	c.mu.Unlock()
	return nil
}

// SetWriteDeadline is a no-op: the transport's write path carries no deadline.
func (c *ChanConn) SetWriteDeadline(time.Time) error { return nil }
