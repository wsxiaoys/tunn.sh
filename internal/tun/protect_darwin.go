//go:build darwin

package tun

import (
	"golang.org/x/sys/unix"
)

// ProtectFD binds fd to the configured Darwin network interface index via
// IP_BOUND_IF (IPv4) or IPV6_BOUND_IF (IPv6). A zero interface index is a no-op.
func (b *InterfaceBinder) ProtectFD(fd int) error {
	if b == nil {
		return nil
	}
	idx := b.ifIndex.Load()
	if idx == 0 {
		return nil
	}
	sa, err := unix.Getsockname(fd)
	if err == nil {
		if _, isV6 := sa.(*unix.SockaddrInet6); isV6 {
			return unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, int(idx))
		}
		return unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_BOUND_IF, int(idx))
	}
	// Fallback when Getsockname is unavailable: try IP_BOUND_IF, then IPV6_BOUND_IF.
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_BOUND_IF, int(idx)); err == nil {
		return nil
	}
	return unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, int(idx))
}
