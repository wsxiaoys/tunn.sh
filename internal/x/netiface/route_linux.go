//go:build linux

package netiface

import (
	"encoding/binary"
	"os"
)

func osDefaultRoute() DefaultRoute {
	var r DefaultRoute
	if f, err := os.Open("/proc/net/route"); err == nil {
		r.Iface4, r.Gateway4 = parseLinuxProcRoute(f, binary.NativeEndian)
		_ = f.Close()
	}
	if f, err := os.Open("/proc/net/ipv6_route"); err == nil {
		r.Iface6, r.Gateway6 = parseLinuxProcIPv6Route(f)
		_ = f.Close()
	}
	return r
}
