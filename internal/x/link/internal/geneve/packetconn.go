package geneve

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"
	"tunn.sh/internal/x/link"
)

const (
	defaultRxQueueSize = 256
	poolBufCap         = 2048
)

var writeBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, poolBufCap)
		return &b
	},
}

// Addr is a virtual network address identifying a peer reached through a
// Geneve peer relay R on a specific 24-bit VNI.
//
// Both Relay and VNI are encoded in String() so quic.Transport distinguishes
// concurrent sessions multiplexed through the same relay address on different
// VNIs.
type Addr struct {
	Relay netip.AddrPort
	VNI   uint32
}

// NewAddr constructs a normalized Addr with an unmapped Relay IP.
func NewAddr(relay netip.AddrPort, vni uint32) Addr {
	if relay.IsValid() {
		relay = netip.AddrPortFrom(relay.Addr().Unmap(), relay.Port())
	}
	return Addr{Relay: relay, VNI: vni}
}

func (a Addr) Network() string { return "geneve" }

func (a Addr) String() string {
	return fmt.Sprintf("geneve://%s/%d", a.Relay, a.VNI)
}

// RelayUDPAddr returns the underlying relay's *net.UDPAddr.
func (a Addr) RelayUDPAddr() *net.UDPAddr {
	return net.UDPAddrFromAddrPort(a.Relay)
}

// UDPAddrPort extracts a normalized (unmapped) netip.AddrPort from a net.Addr.
func UDPAddrPort(a net.Addr) (netip.AddrPort, bool) {
	ua, ok := a.(*net.UDPAddr)
	if !ok || ua == nil || ua.Port <= 0 || ua.Port > 65535 {
		return netip.AddrPort{}, false
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port)), true
}

type datagram struct {
	data []byte
	addr Addr
}

// PacketConn is a virtual net.PacketConn that encapsulates outgoing QUIC
// datagrams in an 8-byte RFC 8926 Geneve header (GeneveProtoQUIC) and delivers
// incoming stripped Geneve payloads to a dedicated relay quic.Transport.
//
// Closing PacketConn unblocks ReadFrom without closing the underlying shared
// UDP socket.
type PacketConn struct {
	writeTo      func([]byte, net.Addr) (int, error)
	localAddr    func() net.Addr
	rx           chan datagram
	parentClosed <-chan struct{}

	closed    chan struct{}
	closeOnce sync.Once

	dlMu         sync.Mutex
	readDeadline time.Time
	dlChanged    chan struct{}
}

// NewPacketConn creates a virtual Geneve PacketConn backed by writeTo and
// localAddr. parentClosed, if non-nil, closes this view when the underlying
// shared UDP transport shuts down.
func NewPacketConn(
	writeTo func([]byte, net.Addr) (int, error),
	localAddr func() net.Addr,
	parentClosed <-chan struct{},
) *PacketConn {
	return &PacketConn{
		writeTo:      writeTo,
		localAddr:    localAddr,
		rx:           make(chan datagram, defaultRxQueueSize),
		parentClosed: parentClosed,
		closed:       make(chan struct{}),
		dlChanged:    make(chan struct{}),
	}
}

func (c *PacketConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
	}
	if c.parentClosed != nil {
		select {
		case <-c.parentClosed:
			return true
		default:
		}
	}
	return false
}

// Deliver enqueues a stripped QUIC payload received from relay on vni.
// It copies payload so callers may safely reuse their read buffer, and drops
// the datagram without blocking if the receive queue is full or closed.
func (c *PacketConn) Deliver(vni uint32, relay netip.AddrPort, payload []byte) {
	if c == nil || len(payload) == 0 || vni == 0 || vni > link.GeneveMaxVNI || !relay.IsValid() {
		return
	}
	if c.isClosed() {
		return
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)
	d := datagram{
		data: cp,
		addr: NewAddr(relay, vni),
	}
	select {
	case c.rx <- d:
	default:
	}
}

// ReadFrom reads the next delivered QUIC payload into p, returning its length
// and the virtual geneve.Addr. Respects SetReadDeadline / SetDeadline.
func (c *PacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		if c.isClosed() {
			return 0, nil, net.ErrClosed
		}

		c.dlMu.Lock()
		dl := c.readDeadline
		dlCh := c.dlChanged
		c.dlMu.Unlock()

		var timer *time.Timer
		var timeoutCh <-chan time.Time
		if !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				return 0, nil, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(wait)
			timeoutCh = timer.C
		}

		select {
		case d := <-c.rx:
			if timer != nil {
				timer.Stop()
			}
			n := copy(p, d.data)
			return n, d.addr, nil
		case <-c.closed:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-c.parentClosed:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-timeoutCh:
			return 0, nil, os.ErrDeadlineExceeded
		case <-dlCh:
			if timer != nil {
				timer.Stop()
			}
			continue
		}
	}
}

// WriteTo prepends an 8-byte Geneve header (GeneveProtoQUIC, addr.VNI) to p
// and writes the encapsulated datagram to addr.Relay via the shared socket.
func (c *PacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.isClosed() {
		return 0, net.ErrClosed
	}
	var ga Addr
	switch a := addr.(type) {
	case Addr:
		ga = a
	case *Addr:
		if a == nil {
			return 0, errors.New("geneve: nil address")
		}
		ga = *a
	default:
		return 0, fmt.Errorf("geneve: unsupported address type %T", addr)
	}
	if ga.VNI == 0 || ga.VNI > link.GeneveMaxVNI || !ga.Relay.IsValid() {
		return 0, errors.New("geneve: invalid address")
	}

	total := link.GeneveHeaderLen + len(p)
	bp := writeBufPool.Get().(*[]byte)
	buf := *bp
	var pooled bool
	if cap(buf) >= total {
		buf = buf[:total]
		pooled = true
	} else {
		writeBufPool.Put(bp)
		buf = make([]byte, total)
	}

	link.WriteGeneveHeader(buf, link.GeneveProtoQUIC, ga.VNI)
	copy(buf[link.GeneveHeaderLen:], p)

	_, err := c.writeTo(buf, ga.RelayUDPAddr())
	if pooled {
		writeBufPool.Put(bp)
	}
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close closes this virtual PacketConn without closing the underlying UDP
// socket. Idempotent.
func (c *PacketConn) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		close(c.closed)
	})
	return nil
}

func (c *PacketConn) LocalAddr() net.Addr {
	if c.localAddr == nil {
		return &net.UDPAddr{}
	}
	return c.localAddr()
}

func (c *PacketConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *PacketConn) SetReadDeadline(t time.Time) error {
	c.dlMu.Lock()
	c.readDeadline = t
	close(c.dlChanged)
	c.dlChanged = make(chan struct{})
	c.dlMu.Unlock()
	return nil
}

func (c *PacketConn) SetWriteDeadline(time.Time) error {
	return nil
}

// SetReadBuffer is a no-op because PacketConn is a virtual muxed view over an
// underlying shared UDP socket whose OS receive buffer is tuned independently
// (via netiface.TuneUDPBuffers and the direct quic.Transport). Implementing this
// method keeps quic-go from logging a spurious non-*net.UDPConn warning and
// consuming its process-global setBufferWarningOnce.
func (c *PacketConn) SetReadBuffer(int) error {
	return nil
}

// SetWriteBuffer is a no-op because PacketConn is a virtual muxed view over an
// underlying shared UDP socket whose OS send buffer is tuned independently
// (via netiface.TuneUDPBuffers and the direct quic.Transport). Implementing this
// method keeps quic-go from logging a spurious non-*net.UDPConn warning and
// consuming its process-global setBufferWarningOnce.
func (c *PacketConn) SetWriteBuffer(int) error {
	return nil
}
