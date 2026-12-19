package tun

import (
	"context"
	"net"
	"sync/atomic"
	"syscall"
	"time"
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

func dialDirectTCP(ctx context.Context, addr string, protectFD func(int) error) (net.Conn, error) {
	d := net.Dialer{
		Timeout: directDialTimeout,
		Control: ProtectControl(protectFD),
	}
	return d.DialContext(ctx, "tcp", addr)
}

func listenDirectUDP(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error) {
	lc := net.ListenConfig{
		Control: ProtectControl(protectFD),
	}
	return lc.ListenPacket(ctx, network, ":0")
}
