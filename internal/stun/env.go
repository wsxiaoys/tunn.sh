package stun

import (
	"net"
	"net/netip"
	"os"
)

// Environment variable names that configure the STUN server pair. The node,
// `tunn dial` and `tunn netcheck` all read the same two words; keeping the
// names here means a rename reaches every caller at once.
const (
	// EnvPrimary names the variable holding the primary STUN server address
	// (e.g. "203.0.113.7:3478"). "off" (or empty) disables WAN STUN.
	EnvPrimary = "TUNN_STUN"
	// EnvSecondary names the variable holding the secondary STUN server, the
	// second address compared against the primary to detect a symmetric NAT.
	EnvSecondary = "TUNN_STUN_SECONDARY"
)

// DefaultSecondary is the public STUN server a secondary falls back to when
// neither an explicit value nor EnvSecondary names one. The primary has no such
// constant: it derives from the relay host (see PrimaryDefault).
const DefaultSecondary = "stun.cloudflare.com:3478"

// PairConfig is the input to ResolvePair: the explicit primary/secondary
// overrides (from a flag or config file) and the relay host the primary derives
// from.
type PairConfig struct {
	// Primary and Secondary are the explicit overrides. A non-empty value wins
	// over the environment and the derived default.
	Primary, Secondary string
	// RelayHost is the relay's host without a port. When nothing else names the
	// primary it becomes "<RelayHost>:3478" — unless RelayHost is empty or
	// loopback, where the primary resolves to "off" (a local relay serves no
	// STUN and no public mapping exists).
	RelayHost string
}

// ResolvePair resolves the primary and secondary STUN servers from cfg. It is
// the one derivation the node, `tunn dial` and `tunn netcheck` share, so their
// NAT views cannot drift: an explicit value first, else TUNN_STUN /
// TUNN_STUN_SECONDARY, else the derived default (the relay host at :3478 for
// the primary, DefaultSecondary for the secondary).
func ResolvePair(cfg PairConfig) (primary, secondary string) {
	return Server(cfg.Primary, EnvPrimary, cfg.RelayHost),
		Server(cfg.Secondary, EnvSecondary, cfg.RelayHost)
}

// Server resolves one of the pair: the explicit value, else the variable named
// by envKey, else the derived default — DefaultSecondary for EnvSecondary, else
// the relay host at :3478 (or "off" for an empty or loopback relay).
//
// An environment value wins even when it is a disable sentinel ("off"), so a
// user can turn a derived default off without also clearing the relay.
func Server(explicit, envKey, relayHost string) string {
	def := PrimaryDefault(relayHost)
	if envKey == EnvSecondary {
		def = DefaultSecondary
	}
	return ResolveEnv(explicit, envKey, def)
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
