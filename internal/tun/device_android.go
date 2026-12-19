//go:build android

package tun

import (
	"fmt"
	"os"

	"golang.zx2c4.com/wireguard/tun"
)

// openTUNFromFD wraps an Android VpnService.Builder.establish() fd using
// wireguard-go's unprivileged constructor. Android apps lack CAP_NET_ADMIN
// and netlink access, and MTU is already configured by VpnService.Builder.setMtu.
func openTUNFromFD(fd int, _ int) (tun.Device, error) {
	dev, _, err := tun.CreateUnmonitoredTUNFromFD(fd)
	if err != nil {
		if f := os.NewFile(uintptr(fd), "tun"); f != nil {
			_ = f.Close()
		}
		return nil, fmt.Errorf("tun: CreateUnmonitoredTUNFromFD: %w", err)
	}
	return dev, nil
}
