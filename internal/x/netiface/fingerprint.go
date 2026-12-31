package netiface

import (
	"slices"
	"strconv"
	"strings"
)

// Fingerprint returns the canonical, order-stable fingerprint of the host's
// current local network interfaces, addresses, and default-route egress.
func Fingerprint() string {
	return FingerprintFor(ListMonitor(), LookupDefaultRoute())
}

// FingerprintFor computes a canonical, order-stable fingerprint for addrs and
// route: IPv4 addresses keep their full IP and prefix length, while IPv6
// addresses are fingerprinted by their masked network prefix (deduplicated per
// interface) so OS SLAAC temporary privacy address rotations on the same /64 do
// not cause churn. Noisy virtual, peer-to-peer, and loopback interfaces (see
// IsNoisyRoamIface) are excluded unless they carry the active IPv4 or IPv6
// default route. It is pure so callers and tests can drive it without a real
// host.
func FingerprintFor(addrs []Addr, route DefaultRoute) string {
	if len(addrs) == 0 {
		return ""
	}
	entries := make([]string, 0, len(addrs))
	var seenV6 map[string]struct{}
	for _, a := range addrs {
		isDefault := a.Iface != "" && (a.Iface == route.Iface4 || a.Iface == route.Iface6)
		if !isDefault && IsNoisyRoamIface(a.Iface) {
			continue
		}
		ip := a.IP.Unmap()
		if ip.Is6() {
			var pfxStr string
			if a.Prefix.IsValid() {
				pfxStr = a.Prefix.Masked().String()
			} else {
				pfxStr = ip.String() + "/0"
			}
			key := a.Iface + ":" + pfxStr
			if seenV6 == nil {
				seenV6 = make(map[string]struct{})
			}
			if _, dup := seenV6[key]; dup {
				continue
			}
			seenV6[key] = struct{}{}
			if a.Iface != "" {
				entries = append(entries, key)
			} else {
				entries = append(entries, pfxStr)
			}
			continue
		}
		var entry strings.Builder
		if a.Iface != "" {
			entry.WriteString(a.Iface)
			entry.WriteByte(':')
		}
		entry.WriteString(ip.String())
		entry.WriteByte('/')
		entry.WriteString(strconv.Itoa(a.Prefix.Bits()))
		entries = append(entries, entry.String())
	}
	if len(entries) == 0 {
		return ""
	}
	slices.Sort(entries)
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e)
		b.WriteByte(';')
	}
	if route.Iface4 != "" || route.Gateway4.IsValid() {
		b.WriteString("def4=")
		b.WriteString(route.Iface4)
		if route.Gateway4.IsValid() {
			b.WriteByte('/')
			b.WriteString(route.Gateway4.Unmap().String())
		}
		b.WriteByte(';')
	}
	if route.Iface6 != "" || route.Gateway6.IsValid() {
		b.WriteString("def6=")
		b.WriteString(route.Iface6)
		if route.Gateway6.IsValid() {
			b.WriteByte('/')
			b.WriteString(route.Gateway6.Unmap().WithZone("").String())
		}
		b.WriteByte(';')
	}
	return b.String()
}
