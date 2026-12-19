package exit

import (
	"context"
	"net"
	"net/netip"
	"strings"

	"tunn.sh/internal/x/netiface"
)

// IsAllowedExitIP reports whether ip is a strictly public, globally routable
// unicast destination allowed for outbound exit traffic.
// Delegates to netiface.IsAllowedExitIP so exit server egress guards and
// client-side exitroute classification share a single source of truth.
func IsAllowedExitIP(ip netip.Addr) bool {
	return netiface.IsAllowedExitIP(ip)
}

// resolveAndFilter resolves target to concrete allowed public IPs.
// For literal IP targets it checks IsAllowedExitIP directly.
// For domain targets it first checks if the string is an IP literal (to catch
// zoned or bracketed IP literals sent as ATYP=Domain), then resolves via lookup
// and filters through IsAllowedExitIP (DNS-rebinding safe).
func resolveAndFilter(ctx context.Context, target TargetAddr, lookup func(context.Context, string) ([]netip.Addr, error)) ([]netip.Addr, error) {
	if target.Port == 0 {
		return nil, ErrAddrNotAllowed
	}
	switch target.ATYP {
	case AtypIPv4, AtypIPv6:
		if !IsAllowedExitIP(target.IP) {
			return nil, ErrAddrNotAllowed
		}
		return []netip.Addr{target.IP.Unmap()}, nil
	case AtypDomain:
		host := strings.TrimSpace(target.Domain)
		if host == "" {
			return nil, ErrAddrNotAllowed
		}
		// Strip optional IPv6 brackets if a caller sent "[::1]" as a domain.
		unbracketed := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
		if ip, err := netip.ParseAddr(unbracketed); err == nil {
			if !IsAllowedExitIP(ip) {
				return nil, ErrAddrNotAllowed
			}
			return []netip.Addr{ip.Unmap()}, nil
		}
		if lookup == nil {
			lookup = defaultLookupIP
		}
		ips, err := lookup(ctx, host)
		if err != nil {
			return nil, ErrDialFailed
		}
		if len(ips) == 0 {
			return nil, ErrDialFailed
		}
		allowed := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			if IsAllowedExitIP(ip) {
				allowed = append(allowed, ip.Unmap())
			}
		}
		if len(allowed) == 0 {
			return nil, ErrAddrNotAllowed
		}
		return allowed, nil
	default:
		return nil, ErrUnsupported
	}
}

func defaultLookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}
