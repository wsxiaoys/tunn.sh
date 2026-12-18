package netiface

import "net/netip"

// DefaultRoute describes the host's primary default-route egress (interface
// name and optional gateway IP) for IPv4 and IPv6. Zero fields mean no
// default route was found for that address family.
type DefaultRoute struct {
	Iface4   string
	Gateway4 netip.Addr
	Iface6   string
	Gateway6 netip.Addr
}

// IsZero reports whether no default route was found for either IPv4 or IPv6.
func (r DefaultRoute) IsZero() bool {
	return r.Iface4 == "" && !r.Gateway4.IsValid() && r.Iface6 == "" && !r.Gateway6.IsValid()
}

// LookupDefaultRoute returns the host's primary default-route egress for IPv4
// and IPv6. When a platform-supplied interface snapshot is active (see
// SetPlatformInterfaces), it derives the default route solely from that
// snapshot without touching OS routing tables.
func LookupDefaultRoute() DefaultRoute {
	if raw, def, ok := platformSnapshot(); ok {
		return platformDefaultRoute(raw, def)
	}
	r := osDefaultRoute()
	if r.Iface4 == "" || r.Iface6 == "" {
		// Fallback for policy-routed hosts (e.g. Linux non-main tables) or
		// sandboxed environments where the main routing table has no default
		// entry: a UDP route lookup (no packets sent) resolves the egress
		// interface for whichever family is missing.
		var raw []rawIface
		var rawLoaded bool
		loadRaw := func() []rawIface {
			if !rawLoaded {
				raw = enumerateRaw()
				rawLoaded = true
			}
			return raw
		}
		if r.Iface4 == "" {
			if want, ok := udpRouteLocalIP("8.8.8.8:53"); ok {
				if name := matchRawIface(loadRaw(), want); name != "" {
					r.Iface4 = name
				}
			}
		}
		if r.Iface6 == "" {
			if want, ok := udpRouteLocalIP("[2001:4860:4860::8888]:53"); ok {
				if name := matchRawIface(loadRaw(), want); name != "" {
					r.Iface6 = name
				}
			}
		}
	}
	return r
}

func platformDefaultRoute(raw []rawIface, def string) DefaultRoute {
	if def == "" {
		return DefaultRoute{}
	}
	var has4, has6 bool
	for _, ifc := range raw {
		if !ifc.Up || ifc.Name != def {
			continue
		}
		for _, p := range ifc.Addrs {
			ip := p.Addr().Unmap()
			if !usableAddr(ip, true) {
				continue
			}
			if ip.Is4() {
				has4 = true
			} else if ip.Is6() {
				has6 = true
			}
		}
	}
	var r DefaultRoute
	if has4 {
		r.Iface4 = def
	}
	if has6 {
		r.Iface6 = def
	}
	if !has4 && !has6 {
		r.Iface4 = def
	}
	return r
}
