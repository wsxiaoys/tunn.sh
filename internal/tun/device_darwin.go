//go:build darwin

package tun

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/tun"
)

// openTUNFromFD wraps a Darwin/iOS utun file descriptor (e.g. from
// NEPacketTunnelProvider) using mtu=0 so wireguard-go skips ioctl(SIOCSIFMTU),
// which fails with EPERM inside iOS's sandboxed PacketTunnel extension.
// iOS already applies the MTU via NEPacketTunnelNetworkSettings.mtu, and
// gVisor's link endpoint still receives the configured MTU via tun.Config.MTU.
func openTUNFromFD(fd int, _ int) (tun.Device, error) {
	// Ensure non-blocking mode before os.NewFile so Go registers the utun fd
	// with kqueue netpoller instead of falling back to blocking OS-thread I/O.
	_ = unix.SetNonblock(fd, true)
	f := os.NewFile(uintptr(fd), "tun")
	if f == nil {
		return nil, fmt.Errorf("tun: os.NewFile failed for fd %d", fd)
	}
	dev, err := tun.CreateTUNFromFile(f, 0)
	if err != nil {
		// os.File.Close is idempotent via poll.FD even if CreateTUNFromFile
		// already closed f on its error path.
		_ = f.Close()
		return nil, fmt.Errorf("tun: CreateTUNFromFile: %w", err)
	}
	return dev, nil
}
