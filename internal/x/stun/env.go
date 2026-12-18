package stun

import (
	"net"
	"net/netip"
	"strings"
)

// Environment variable names that configure the STUN server legs. Callers
// outside internal/x (the node, `tunn dial`, `tunn ping`, `tunn netcheck`) read
// these and pass the resolved values into LegsConfig.
const (
	// EnvPrimary names the variable holding the primary STUN server address
	// (e.g. "203.0.113.7:3478"). "off" (or empty) disables WAN STUN.
	EnvPrimary = "TUNN_STUN"
	// EnvSecondary names the variable holding the secondary STUN servers
	// (comma-separated) compared against the primary to classify the NAT.
	// "off" disables all secondary legs.
	EnvSecondary = "TUNN_STUN_SECONDARY"
)

// DefaultSecondaries is the ordered list of public STUN servers used when
// cfg.Secondary is empty. Alternates such as stun.miwifi.com:3478 can be
// selected via TUNN_STUN_SECONDARY (resolved by the caller into
// LegsConfig.Secondary). The primary has no such constant: it derives from the
// relay host (see PrimaryDefault).
var DefaultSecondaries = []string{
	"stun.chat.bilibili.com:3478",
	"stun.cloudflare.com:3478",
}

// LegsConfig is the input to ResolveLegs: the explicit primary/secondary
// overrides (already resolved from flags, config, or environment by the caller)
// and the relay host the primary derives from.
type LegsConfig struct {
	// Primary is the explicit primary override. A non-empty value wins over
	// PrimaryDefault(RelayHost).
	Primary string
	// Secondary is the explicit secondary override; may be a comma-separated
	// list or "off". A non-empty value wins over DefaultSecondaries.
	Secondary string
	// RelayHost is the relay's host without a port. When Primary is empty it
	// becomes "<RelayHost>:3478" — unless RelayHost is empty or loopback, where
	// the primary resolves to "off" (a local relay serves no STUN and no public
	// mapping exists).
	RelayHost string
}

// ResolveLegs is a pure derivation returning leg 0 (the primary) and the
// ordered secondaries (legs 1..n):
//   - primary: cfg.Primary if non-empty, else PrimaryDefault(cfg.RelayHost).
//   - secondaries: if cfg.Secondary is empty, a copy of DefaultSecondaries; if
//     "off", nil; otherwise split on commas with whitespace trimmed and empty
//     entries dropped.
func ResolveLegs(cfg LegsConfig) (primary string, secondaries []string) {
	primary = cfg.Primary
	if primary == "" {
		primary = PrimaryDefault(cfg.RelayHost)
	}

	raw := cfg.Secondary
	if raw == "" {
		return primary, append([]string(nil), DefaultSecondaries...)
	}
	if strings.TrimSpace(raw) == "off" {
		return primary, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return primary, nil
	}
	return primary, out
}

// PrimaryDefault is the primary STUN server derived from a relay host:
// "<relayHost>:3478", or "off" when the relay host is empty or loopback.
func PrimaryDefault(relayHost string) string {
	if relayHost != "" && !IsLoopbackHost(relayHost) {
		return net.JoinHostPort(relayHost, "3478")
	}
	return "off"
}

// IsLoopbackHost reports whether host names the local machine: "localhost", or
// an IP address in the loopback range (127.0.0.0/8 or ::1).
func IsLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsLoopback()
	}
	return false
}
