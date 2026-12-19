//go:build !android && !darwin

package tun

import (
	"fmt"
	"os"

	"golang.zx2c4.com/wireguard/tun"
)

func openTUNFromFD(fd int, mtu int) (tun.Device, error) {
	f := os.NewFile(uintptr(fd), "tun")
	if f == nil {
		return nil, fmt.Errorf("tun: os.NewFile failed for fd %d", fd)
	}
	dev, err := tun.CreateTUNFromFile(f, mtu)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("tun: CreateTUNFromFile: %w", err)
	}
	return dev, nil
}
