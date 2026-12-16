package exit

import (
	"context"
	"net"
	"net/netip"
	"strings"

	"tunn.sh/internal/netiface"
)

var (
	// Extra IPv4 special-purpose prefixes excluded beyond netiface.IsPublic.
	denyV4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "this network"
		netip.MustParsePrefix("192.0.0.0/24"),    // RFC 6890 IETF protocol assignments
		netip.MustParsePrefix("192.88.99.0/24"),  // RFC 7526 deprecated 6to4 relay anycast
		netip.MustParsePrefix("240.0.0.0/4"),     // RFC 1112 reserved / future use
	}

	// Global unicast IPv6 allocation prefix required for non-4-in-6 IPv6.
	allowV6Global = netip.MustParsePrefix("2000::/3")

	// Special-purpose IPv6 prefixes inside 2000::/3 excluded from exit egress.
	denyV6Prefixes = []netip.Prefix{
		netip.MustParsePrefix("2002::/16"),    // RFC 3056 6to4
		netip.MustParsePrefix("2001::/32"),    // RFC 4380 Teredo
		netip.MustParsePrefix("2001:2::/48"),  // RFC 5180 benchmarking
		netip.MustParsePrefix("2001:10::/28"), // RFC 4843 ORCHID
		netip.MustParsePrefix("2001:20::/28"), // RFC 7343 ORCHIDv2
	}
)

// IsAllowedExitIP reports whether ip is a strictly public, globally routable
// unicast destination allowed for outbound exit traffic.
//
// Rules:
//   - Reject invalid addresses.
//   - Reject any zoned address (ip.Zone() != "") BEFORE calling ip.Unmap().
//   - Unmap 4-in-6 addresses and require netiface.IsPublic(ip) (which excludes
//     loopback, link-local, multicast, unspecified, RFC1918, ULA fc00::/7,
//     CGNAT 100.64.0.0/10, and RFC 2544 benchmarking 198.18.0.0/15).
//   - For IPv4, additionally reject 0.0.0.0/8, 192.0.0.0/24, 192.88.99.0/24,
//     and 240.0.0.0/4.
//   - For non-4-in-6 IPv6, require 2000::/3 and exclude 2002::/16, 2001::/32,
//     2001:2::/48, 2001:10::/28, and 2001:20::/28.
func IsAllowedExitIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !netiface.IsPublic(ip) {
		return false
	}
	if ip.Is4() {
		for _, p := range denyV4Prefixes {
			if p.Contains(ip) {
				return false
			}
		}
		return true
	}
	if !allowV6Global.Contains(ip) {
		return false
	}
	for _, p := range denyV6Prefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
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
