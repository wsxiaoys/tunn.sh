package tun

import (
	"context"
	"net"
	"net/netip"
	"sync/atomic"
	"syscall"
	"time"

	"tunn.sh/internal/x/netiface"
)

const directDialTimeout = 15 * time.Second

// ProtectControl adapts a ProtectFD(fd int) error callback into a
// net.Dialer.Control / net.ListenConfig.Control function.
// Returns nil when protectFD is nil.
func ProtectControl(protectFD func(int) error) func(network, address string, c syscall.RawConn) error {
	if protectFD == nil {
		return nil
	}
	return func(network, address string, c syscall.RawConn) error {
		var ctrlErr error
		if err := c.Control(func(fd uintptr) {
			ctrlErr = protectFD(int(fd))
		}); err != nil {
			return err
		}
		return ctrlErr
	}
}

// InterfaceBinder binds outbound sockets to a specific OS network interface
// index (e.g. Darwin IP_BOUND_IF / IPV6_BOUND_IF) so direct traffic bypasses
// the TUN interface. On non-Darwin platforms ProtectFD is a no-op.
type InterfaceBinder struct {
	ifIndex atomic.Uint32
}

// SetInterfaceIndex atomically updates the target interface index.
// Passing 0 disables binding.
func (b *InterfaceBinder) SetInterfaceIndex(idx uint32) {
	if b == nil {
		return
	}
	b.ifIndex.Store(idx)
}

// InterfaceIndex returns the currently configured interface index.
func (b *InterfaceBinder) InterfaceIndex() uint32 {
	if b == nil {
		return 0
	}
	return b.ifIndex.Load()
}

func resolveDirectTCPTarget(ctx context.Context, addr string) (network, dialAddr string) {
	network = "tcp"
	dialAddr = addr
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return network, dialAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return network, dialAddr
	}
	ip = ip.Unmap()
	if ip.Is4() && netiface.IsPublic(ip) {
		if pfx, ok := netiface.NAT64(ctx); ok {
			if v6, ok := pfx.Synthesize(ip); ok {
				return "tcp6", net.JoinHostPort(v6.String(), port)
			}
		}
	}
	return network, dialAddr
}

func dialDirectTCPRaw(ctx context.Context, network, addr string, protectFD func(int) error) (net.Conn, error) {
	d := net.Dialer{
		Timeout: directDialTimeout,
		Control: ProtectControl(protectFD),
	}
	return d.DialContext(ctx, network, addr)
}

func dialDirectTCP(ctx context.Context, addr string, protectFD func(int) error) (net.Conn, error) {
	network, dialAddr := resolveDirectTCPTarget(ctx, addr)
	return dialDirectTCPRaw(ctx, network, dialAddr, protectFD)
}

func listenDirectUDP(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
	lc := net.ListenConfig{
		Control: ProtectControl(protectFD),
	}
	return lc.ListenPacket(ctx, network, ":0")
}
