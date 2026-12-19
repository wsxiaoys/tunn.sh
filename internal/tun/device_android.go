//go:build android

package tun

import (
	"fmt"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/tun"
)

// openTUNFromFD wraps an Android VpnService.Builder.establish() fd using
// wireguard-go's unprivileged constructor. Android apps lack CAP_NET_ADMIN
// and netlink access, and MTU is already configured by VpnService.Builder.setMtu.
//
// Pre-validates fd with SetNonblock before handing it to wireguard-go so invalid
// fds are closed deterministically without wrapping fd in a second os.NewFile
// (which would race with CreateUnmonitoredTUNFromFD's own os.File finalizer).
func openTUNFromFD(fd int, _ int) (tun.Device, error) {
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("tun: SetNonblock(fd=%d): %w", fd, err)
	}
	dev, _, err := tun.CreateUnmonitoredTUNFromFD(fd)
	if err != nil {
		return nil, fmt.Errorf("tun: CreateUnmonitoredTUNFromFD: %w", err)
	}
	return dev, nil
}
