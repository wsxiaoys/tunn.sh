package stun

import (
	"net"
	"net/netip"
	"os"
	"strings"
)

// Environment variable names that configure the STUN server legs. The node,
// `tunn dial` and `tunn netcheck` all read the same two words; keeping the
// names here means a rename reaches every caller at once.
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
// neither an explicit value nor EnvSecondary names one. Alternates such as
// stun.miwifi.com:3478 can be selected via TUNN_STUN_SECONDARY. The primary
// has no such constant: it derives from the relay host (see PrimaryDefault).
var DefaultSecondaries = []string{
	"stun.chat.bilibili.com:3478",
	"stun.cloudflare.com:3478",
}

// LegsConfig is the input to ResolveLegs: the explicit primary/secondary
// overrides (from a flag or config file) and the relay host the primary derives
// from.
type LegsConfig struct {
	// Primary is the explicit primary override. A non-empty value wins over
	// EnvPrimary and the derived default.
	Primary string
	// Secondary is the explicit secondary override; may be a comma-separated
	// list or "off". A non-empty value wins over EnvSecondary and
	// DefaultSecondaries.
	Secondary string
	// RelayHost is the relay's host without a port. When nothing else names the
	// primary it becomes "<RelayHost>:3478" — unless RelayHost is empty or
	// loopback, where the primary resolves to "off" (a local relay serves no
	// STUN and no public mapping exists).
	RelayHost string
}

// ResolveLegs returns leg 0 (the primary) and the ordered secondaries
// (legs 1..n). It is the one derivation the node, `tunn dial` and
// `tunn netcheck` share, so their NAT views cannot drift:
//   - primary: explicit cfg.Primary, else TUNN_STUN, else PrimaryDefault(cfg.RelayHost).
//   - secondaries: explicit cfg.Secondary, else TUNN_STUN_SECONDARY, else
//     DefaultSecondaries. When an explicit or env value is chosen, a whole
//     value of "off" disables secondaries (nil); otherwise it is split on
//     commas with whitespace trimmed and empty entries dropped.
func ResolveLegs(cfg LegsConfig) (primary string, secondaries []string) {
	primary = ResolveEnv(cfg.Primary, EnvPrimary, PrimaryDefault(cfg.RelayHost))

	raw := ResolveEnv(cfg.Secondary, EnvSecondary, "")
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

// ResolveEnv resolves a single STUN server address: explicit wins, else the
// variable named by envKey, else def. An empty def is returned unchanged, so a
// caller with no fallback gets "" (which every disabled check treats as off).
func ResolveEnv(explicit, envKey, def string) string {
	if explicit != "" {
		return explicit
	}
	if v := os.Getenv(envKey); v != "" {
		return v
	}
	return def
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
