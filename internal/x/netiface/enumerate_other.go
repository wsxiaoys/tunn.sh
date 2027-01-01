//go:build !windows

package netiface

import (
	"net"
	"net/netip"
)

func enumerateRaw() []rawIface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	raw := make([]rawIface, 0, len(ifaces))
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		var prefixes []netip.Prefix
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if p, ok := prefixOf(ipnet); ok {
				prefixes = append(prefixes, p)
			}
		}
		raw = append(raw, rawIface{
			Name:         ifc.Name,
			Up:           true,
			PointToPoint: ifc.Flags&net.FlagPointToPoint != 0,
			Addrs:        prefixes,
		})
	}
	return raw
}
