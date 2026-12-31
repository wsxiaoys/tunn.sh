package main

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"

	"tunn.sh/internal/x/netiface"
)

type netifaceEntryJSON struct {
	Name           string   `json:"name"`
	Addrs          []string `json:"addrs"`
	IsDefault      bool     `json:"is_default"`
	IsUp           bool     `json:"is_up"`
	IsLoopback     bool     `json:"is_loopback"`
	IsPointToPoint bool     `json:"is_point_to_point"`
}

// netifaceSet installs or clears the platform-supplied network interface
// snapshot in internal/x/netiface (used on Android 11+ where Go's
// net.Interfaces() fails with SELinux EACCES). An empty string or "null" clears
// the snapshot back to OS enumeration. Returns {"ok":true} or {"error":"..."}.
func parseNetifaceSnapshot(rawJSON string) ([]netiface.PlatformInterface, error) {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var entries []netifaceEntryJSON
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
		return nil, err
	}
	ifaces := make([]netiface.PlatformInterface, 0, len(entries))
	for _, e := range entries {
		var prefixes []netip.Prefix
		for _, a := range e.Addrs {
			s := strings.TrimSpace(a)
			if s == "" {
				continue
			}
			if slash := strings.IndexByte(s, '/'); slash >= 0 {
				host := s[:slash]
				if pct := strings.IndexByte(host, '%'); pct >= 0 {
					s = host[:pct] + s[slash:]
				}
				if p, err := netip.ParsePrefix(s); err == nil {
					addr := p.Addr()
					bits := p.Bits()
					if addr.Is4In6() {
						if bits < 96 {
							continue
						}
						addr = addr.Unmap()
						bits -= 96
					}
					prefixes = append(prefixes, netip.PrefixFrom(addr, bits))
				}
			} else {
				if pct := strings.IndexByte(s, '%'); pct >= 0 {
					s = s[:pct]
				}
				if ip, err := netip.ParseAddr(s); err == nil {
					ip = ip.Unmap()
					prefixes = append(prefixes, netip.PrefixFrom(ip, ip.BitLen()))
				}
			}
		}
		ifaces = append(ifaces, netiface.PlatformInterface{
			Name:           e.Name,
			Addrs:          prefixes,
			IsDefault:      e.IsDefault,
			IsUp:           e.IsUp,
			IsLoopback:     e.IsLoopback,
			IsPointToPoint: e.IsPointToPoint,
		})
	}
	return ifaces, nil
}

func netifaceSet(rawJSON string) string {
	ifaces, err := parseNetifaceSnapshot(rawJSON)
	if err != nil {
		return errorJSON(fmt.Errorf("invalid interfaces json: %w", err))
	}
	netiface.SetPlatformInterfaces(ifaces)
	return okJSON()
}

// netifaceSetNAT64Prefix installs or clears a platform-discovered RFC 6052
// NAT64 prefix in internal/x/netiface. raw may be:
//   - empty / "null": clears any installed platform NAT64 prefix
//   - an RFC 6052 CIDR prefix (e.g. "2001:2:0:aab1::/96", "64:ff9b::/96")
//   - an IPv6 address synthesized for RFC 7050's well-known 192.0.0.170 or
//     192.0.0.171 (e.g. from iOS NWConnection(host: .ipv4("192.0.0.170"))).
//
// Returns {"ok":true} (on clear), {"ok":true,"prefix":"<cidr>"} (on set), or
// {"error":"..."}.
func netifaceSetNAT64Prefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		netiface.ClearPlatformNAT64Prefix()
		return okJSON()
	}
	if len(trimmed) >= 2 && trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']' {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	if slash := strings.IndexByte(trimmed, '/'); slash >= 0 {
		host := trimmed[:slash]
		if pct := strings.IndexByte(host, '%'); pct >= 0 {
			trimmed = host[:pct] + trimmed[slash:]
		}
		p, err := netip.ParsePrefix(trimmed)
		if err != nil {
			return errorJSON(fmt.Errorf("invalid nat64 prefix: %w", err))
		}
		pfx, ok := netiface.NewNAT64Prefix(p)
		if !ok {
			return errorJSON(fmt.Errorf("invalid nat64 prefix %q", raw))
		}
		netiface.SetPlatformNAT64Prefix(pfx.Prefix())
		return jsonString(struct {
			OK     bool   `json:"ok"`
			Prefix string `json:"prefix"`
		}{OK: true, Prefix: pfx.String()})
	}
	if pct := strings.IndexByte(trimmed, '%'); pct >= 0 {
		trimmed = trimmed[:pct]
	}
	ip, err := netip.ParseAddr(trimmed)
	if err != nil {
		return errorJSON(fmt.Errorf("invalid nat64 prefix or synthesized address: %w", err))
	}
	pfx, ok := netiface.ExtractNAT64Prefix(ip)
	if !ok {
		return errorJSON(fmt.Errorf("address %q does not encode an RFC 7050 NAT64 prefix", raw))
	}
	netiface.SetPlatformNAT64Prefix(pfx.Prefix())
	return jsonString(struct {
		OK     bool   `json:"ok"`
		Prefix string `json:"prefix"`
	}{OK: true, Prefix: pfx.String()})
}
