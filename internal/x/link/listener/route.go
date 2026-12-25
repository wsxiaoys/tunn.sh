package listener

import (
	"net"
	"net/netip"
)

// ClassifyRoute maps a listener pathKind ("direct", "peer-relay", "relay") and
// remote address into the canonical route vocabulary: "direct-lan",
// "direct-wan", "peer-relay", or "relay".
func ClassifyRoute(pathKind string, remote net.Addr) string {
	switch pathKind {
	case "peer-relay":
		return "peer-relay"
	case "relay":
		return "relay"
	case "direct":
		if isLANAddr(remote) {
			return "direct-lan"
		}
		return "direct-wan"
	default:
		return pathKind
	}
}

func isLANAddr(addr net.Addr) bool {
	if addr == nil {
		return false
	}
	var ip netip.Addr
	switch a := addr.(type) {
	case *net.UDPAddr:
		if a == nil {
			return false
		}
		ip, _ = netip.AddrFromSlice(a.IP)
	case *net.TCPAddr:
		if a == nil {
			return false
		}
		ip, _ = netip.AddrFromSlice(a.IP)
	default:
		if ap, err := netip.ParseAddrPort(addr.String()); err == nil {
			ip = ap.Addr()
		} else if host, _, err := net.SplitHostPort(addr.String()); err == nil {
			ip, _ = netip.ParseAddr(host)
		}
	}
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

type routeTaggedConn struct {
	net.Conn
	route string
}

func (c *routeTaggedConn) RouteKind() string { return c.route }
func (c *routeTaggedConn) Unwrap() net.Conn  { return c.Conn }

// WithRouteKind wraps c so ConnRouteKind reports route. If c is nil or route is
// empty, c is returned unchanged.
func WithRouteKind(c net.Conn, route string) net.Conn {
	if c == nil || route == "" {
		return c
	}
	return &routeTaggedConn{Conn: c, route: route}
}

// ConnRouteKind returns the classified route kind attached to c (direct-lan,
// direct-wan, peer-relay, relay), or "" if none is attached.
func ConnRouteKind(c net.Conn) string {
	for c != nil {
		if rk, ok := c.(interface{ RouteKind() string }); ok {
			return rk.RouteKind()
		}
		if u, ok := c.(interface{ Unwrap() net.Conn }); ok {
			c = u.Unwrap()
			continue
		}
		break
	}
	return ""
}

// OnConnRouteChange registers a route-change observer on c when c is a
// resumable connection whose underlying transport may switch routes on
// reattach. Passing nil clears the observer. For non-resumable connections it
// is a no-op.
func OnConnRouteChange(c net.Conn, f func(route string)) {
	for c != nil {
		if rc, ok := c.(interface{ OnRouteChange(func(string)) }); ok {
			rc.OnRouteChange(f)
			return
		}
		if u, ok := c.(interface{ Unwrap() net.Conn }); ok {
			c = u.Unwrap()
			continue
		}
		break
	}
}
