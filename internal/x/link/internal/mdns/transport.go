package mdns

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

var (
	// IPv4GroupAddr is the standard IPv4 mDNS multicast group (224.0.0.251:5353).
	IPv4GroupAddr = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	// IPv6GroupAddr is the standard IPv6 mDNS multicast group ([ff02::fb]:5353).
	IPv6GroupAddr = &net.UDPAddr{IP: net.ParseIP("ff02::fb"), Port: 5353}
)

// Transport is the injectable multicast packet seam used by Service. Production
// constructs real UDP multicast sockets joined to 224.0.0.251:5353 (IPv4) and
// [ff02::fb]:5353 (IPv6); tests inject an in-process Hub via NewHub().Join().
type Transport interface {
	ReadFrom(p []byte) (n int, addr net.Addr, err error)
	WriteTo(p []byte, addr net.Addr) (n int, err error)
	SetReadDeadline(t time.Time) error
	Close() error
	GroupAddr() net.Addr
}

type packetTransport struct {
	net.PacketConn
	group net.Addr
}

// PacketTransport adapts a net.PacketConn and multicast group address into a
// Transport.
func PacketTransport(pc net.PacketConn, group net.Addr) Transport {
	return &packetTransport{PacketConn: pc, group: group}
}

func (p *packetTransport) GroupAddr() net.Addr { return p.group }

// multicastIface is one active LAN interface eligible for mDNS multicast joins
// along with the address families present on it.
type multicastIface struct {
	Iface net.Interface
	IPv4  bool
	IPv6  bool
}

// selectMulticastIfaces filters network interfaces to active, up,
// multicast-capable, non-loopback, non-point-to-point LAN interfaces and
// determines which address families (IPv4/IPv6) each interface supports.
func selectMulticastIfaces(ifaces []net.Interface, addrsFn func(net.Interface) ([]net.Addr, error)) []multicastIface {
	var out []multicastIface
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 ||
			ifc.Flags&net.FlagMulticast == 0 ||
			ifc.Flags&net.FlagLoopback != 0 ||
			ifc.Flags&net.FlagPointToPoint != 0 {
			continue
		}
		addrs, err := addrsFn(ifc)
		if err != nil || len(addrs) == 0 {
			continue
		}
		var hasV4, hasV6 bool
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			if ip.To4() != nil {
				hasV4 = true
			} else if len(ip) == net.IPv6len {
				hasV6 = true
			}
		}
		if hasV4 || hasV6 {
			out = append(out, multicastIface{Iface: ifc, IPv4: hasV4, IPv6: hasV6})
		}
	}
	return out
}

// ListenMulticast joins the standard IPv4 (224.0.0.251:5353) and IPv6
// ([ff02::fb]:5353) mDNS multicast groups on each eligible active LAN
// interface. If per-interface enumeration or all per-interface joins fail
// (e.g. in a sandboxed environment), it falls back to joining on the OS default
// multicast interface. It succeeds as long as at least one socket joins cleanly.
func ListenMulticast() ([]Transport, error) {
	if ifaces, err := net.Interfaces(); err == nil {
		selected := selectMulticastIfaces(ifaces, func(i net.Interface) ([]net.Addr, error) {
			return i.Addrs()
		})
		var out []Transport
		for _, mi := range selected {
			ifc := mi.Iface
			trs, err := ListenMulticastOn(&ifc, mi.IPv4, mi.IPv6)
			if err == nil {
				out = append(out, trs...)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return ListenMulticastOn(nil, true, true)
}

// ListenMulticastOn joins the IPv4 and/or IPv6 mDNS multicast groups on ifi
// (nil selects the OS default multicast interface).
func ListenMulticastOn(ifi *net.Interface, ipv4, ipv6 bool) ([]Transport, error) {
	var out []Transport
	var errs []error
	if ipv4 {
		c4, err := net.ListenMulticastUDP("udp4", ifi, IPv4GroupAddr)
		if err != nil {
			errs = append(errs, fmt.Errorf("ipv4 multicast: %w", err))
		} else {
			out = append(out, PacketTransport(c4, IPv4GroupAddr))
		}
	}
	if ipv6 {
		c6, err := net.ListenMulticastUDP("udp6", ifi, IPv6GroupAddr)
		if err != nil {
			errs = append(errs, fmt.Errorf("ipv6 multicast: %w", err))
		} else {
			out = append(out, PacketTransport(c6, IPv6GroupAddr))
		}
	}
	if len(out) == 0 {
		if len(errs) == 0 {
			return nil, errors.New("mdns: no address family enabled")
		}
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// ── in-process deterministic multicast Hub (test seam) ──────────────────────

// Hub is a deterministic in-process multicast group for tests (modeled on
// internal/x/link/internal/natlab). Each member created by Join receives every datagram
// written to the hub by other members, with no OS sockets or root privileges.
type Hub struct {
	mu      sync.Mutex
	members map[*hubConn]struct{}
	nextID  int
}

// NewHub returns an empty in-process multicast hub.
func NewHub() *Hub {
	return &Hub{members: map[*hubConn]struct{}{}}
}

// Join attaches a new member to the hub and returns its Transport.
func (h *Hub) Join() Transport {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	c := &hubConn{
		hub:    h,
		local:  &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5353 + id},
		inbox:  make(chan hubDatagram, 128),
		closed: make(chan struct{}),
		ddl:    make(chan struct{}, 1),
	}
	h.members[c] = struct{}{}
	h.mu.Unlock()
	return PacketTransport(c, IPv4GroupAddr)
}

func (h *Hub) broadcast(sender *hubConn, p []byte) {
	pkt := make([]byte, len(p))
	copy(pkt, p)
	h.mu.Lock()
	targets := make([]*hubConn, 0, len(h.members))
	for m := range h.members {
		if m != sender {
			targets = append(targets, m)
		}
	}
	h.mu.Unlock()
	for _, m := range targets {
		select {
		case m.inbox <- hubDatagram{data: pkt, from: sender.local}:
		default:
		}
	}
}

func (h *Hub) leave(c *hubConn) {
	h.mu.Lock()
	delete(h.members, c)
	h.mu.Unlock()
}

type hubDatagram struct {
	data []byte
	from net.Addr
}

type hubConn struct {
	hub    *Hub
	local  net.Addr
	inbox  chan hubDatagram
	closed chan struct{}
	ddl    chan struct{}
	once   sync.Once

	mu       sync.Mutex
	deadline time.Time
}

func (c *hubConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		c.mu.Lock()
		dl := c.deadline
		c.mu.Unlock()

		var timer *time.Timer
		var timerCh <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, nil, &timeoutError{}
			}
			timer = time.NewTimer(d)
			timerCh = timer.C
		}

		select {
		case d := <-c.inbox:
			if timer != nil {
				timer.Stop()
			}
			n := copy(p, d.data)
			return n, d.from, nil
		case <-c.closed:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-c.ddl:
			if timer != nil {
				timer.Stop()
			}
			continue
		case <-timerCh:
			return 0, nil, &timeoutError{}
		}
	}
}

func (c *hubConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	c.hub.broadcast(c, p)
	return len(p), nil
}

func (c *hubConn) Close() error {
	c.once.Do(func() {
		c.hub.leave(c)
		close(c.closed)
	})
	return nil
}

func (c *hubConn) LocalAddr() net.Addr { return c.local }

func (c *hubConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

func (c *hubConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	select {
	case c.ddl <- struct{}{}:
	default:
	}
	return nil
}

func (c *hubConn) SetWriteDeadline(time.Time) error { return nil }

type timeoutError struct{}

func (*timeoutError) Error() string   { return "i/o timeout" }
func (*timeoutError) Timeout() bool   { return true }
func (*timeoutError) Temporary() bool { return true }
