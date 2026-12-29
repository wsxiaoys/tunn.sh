package main

import (
	"encoding/json"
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
		return jsonString(map[string]any{"error": "invalid interfaces json: " + err.Error()})
	}
	netiface.SetPlatformInterfaces(ifaces)
	return jsonString(map[string]any{"ok": true})
}
