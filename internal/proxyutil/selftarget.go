// Package proxyutil provides shared loopback proxy safety, bypass IP
// management, and RFC 1928 SOCKS5 address parsing helpers used by
// internal/tnet and internal/exit.
package proxyutil

import (
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// NormalizeHost strips whitespace, trailing root dots, and surrounding IPv6
// brackets, and lowercases host.
func NormalizeHost(host string) string {
	h := strings.TrimRight(strings.TrimSpace(host), ".")
	if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
		h = h[1 : len(h)-1]
	}
	return strings.ToLower(strings.TrimRight(h, "."))
}

// IsLoopbackHost reports whether host (a hostname or IP literal, optionally
// bracketed or carrying trailing dots) refers to a loopback address:
// "localhost", "*.localhost", or a non-zoned loopback IP (including
// IPv4-mapped IPv6 such as "::ffff:127.0.0.1").
func IsLoopbackHost(host string) bool {
	h := NormalizeHost(host)
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip, err := netip.ParseAddr(h)
	if err != nil || ip.Zone() != "" {
		return false
	}
	return ip.Unmap().IsLoopback()
}

// IsSelfTarget reports whether targetHost:targetPort targets a loopback proxy
// bound at boundHost:boundPort. It matches localhost, *.localhost, loopback
// IPs (including IPv4-mapped IPv6), and boundHost when targetPort equals
// boundPort.
func IsSelfTarget(targetHost string, targetPort int, boundHost string, boundPort int) bool {
	if targetPort <= 0 || targetPort > 65535 || boundPort <= 0 || boundPort > 65535 || targetPort != boundPort {
		return false
	}
	h := NormalizeHost(targetHost)
	if h == "" {
		return false
	}
	bh := NormalizeHost(boundHost)
	if IsLoopbackHost(h) || (bh != "" && h == bh) {
		return true
	}
	ip, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	if ip.Unmap().IsLoopback() {
		return true
	}
	if bh != "" {
		if bip, err := netip.ParseAddr(bh); err == nil && ip.Unmap() == bip.Unmap() {
			return true
		}
	}
	return false
}

// IsSelfTargetAddr reports whether targetHost:targetPort targets a proxy bound
// at boundAddr (e.g. ln.Addr().String()). targetPort is parsed as a decimal
// uint16 so non-canonical leading-zero ports (e.g. "08080") match numerically.
func IsSelfTargetAddr(targetHost, targetPort, boundAddr string) bool {
	if targetPort == "" || boundAddr == "" {
		return false
	}
	boundHost, boundPortStr, err := net.SplitHostPort(boundAddr)
	if err != nil {
		return false
	}
	boundPort, err := strconv.ParseUint(boundPortStr, 10, 16)
	if err != nil || boundPort == 0 {
		return false
	}
	reqPort, err := strconv.ParseUint(strings.TrimSpace(targetPort), 10, 16)
	if err != nil || reqPort == 0 {
		return false
	}
	return IsSelfTarget(targetHost, int(reqPort), boundHost, int(boundPort))
}
