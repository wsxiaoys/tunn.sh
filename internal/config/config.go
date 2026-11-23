// Package config holds runtime configuration for tunn.sh.
package config

import (
	"fmt"
	"strconv"
	"strings"
)

// Config is the fully-resolved server configuration.
type Config struct {
	// Addr is the TCP address the SSH server listens on.
	Addr string
	// HostKeyPath is the private host key; generated on first run if absent.
	HostKeyPath string
	// AllowedKeys is an authorized_keys-style allowlist. Empty means accept
	// any key (open proxy, dev only).
	AllowedKeys string
	// DownBytesPerSec caps aggregate server -> client throughput per key.
	DownBytesPerSec float64
	// UpBytesPerSec caps aggregate client -> server throughput per key.
	UpBytesPerSec float64
	// Burst is the token-bucket burst size in bytes for both directions.
	Burst int
	// MaxConns is the max concurrent authenticated connections per key.
	MaxConns int
	// TUI enables the Bubble Tea session experience.
	TUI bool
}

// ParseRate parses a human-readable bandwidth string into bytes per second.
//
// Bit units are interpreted as network rates (1 byte = 8 bits); byte units are
// interpreted as file transfer rates. Examples:
//
//	"100Mbps" -> 12_500_000
//	"1MB/s"   -> 1_000_000
//	"512KiB/s"-> 524_288
//	"1048576" -> 1_048_576
func ParseRate(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty rate")
	}

	i := 0
	for i < len(s) {
		c := s[i]
		if (c >= '0' && c <= '9') || c == '.' || c == '+' || c == '-' {
			i++
			continue
		}
		break
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid rate %q: missing number", s)
	}

	v, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid rate %q: %w", s, err)
	}
	if v < 0 {
		return 0, fmt.Errorf("invalid rate %q: must be non-negative", s)
	}

	mult, err := unitMultiplier(strings.TrimSpace(s[i:]))
	if err != nil {
		return 0, fmt.Errorf("invalid rate %q: %w", s, err)
	}
	return v * mult, nil
}

// FormatRate renders bytes per second in a compact human form.
func FormatRate(bps float64) string {
	if bps <= 0 {
		return "unlimited"
	}
	switch {
	case bps >= 1e9:
		return trimFloat(bps/1e9) + " GB/s"
	case bps >= 1e6:
		return trimFloat(bps/1e6) + " MB/s"
	case bps >= 1e3:
		return trimFloat(bps/1e3) + " KB/s"
	default:
		return fmt.Sprintf("%.0f B/s", bps)
	}
}

// trimFloat renders v with up to two decimals, dropping trailing zeros
// ("64", "1.5", "2.05").
func trimFloat(v float64) string {
	s := strconv.FormatFloat(v, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

func unitMultiplier(unit string) (float64, error) {
	const bit = 1.0 / 8.0
	switch unit {
	case "", "B", "B/s", "Bps", "BpS":
		return 1, nil
	case "K", "KB", "kB", "K/s", "KB/s", "kB/s":
		return 1e3, nil
	case "KiB", "KiB/s", "Kib", "Kib/s":
		return 1 << 10, nil
	case "M", "MB", "mB", "M/s", "MB/s", "mB/s":
		return 1e6, nil
	case "MiB", "MiB/s", "Mib", "Mib/s":
		return 1 << 20, nil
	case "G", "GB", "G/s", "GB/s":
		return 1e9, nil
	case "GiB", "GiB/s":
		return 1 << 30, nil
	case "b", "bps", "b/s", "bit/s":
		return bit, nil
	case "kb", "kbps", "kb/s", "Kb", "Kbps", "Kb/s":
		return 1e3 * bit, nil
	case "mb", "mbps", "mb/s", "Mb", "Mbps", "Mb/s":
		return 1e6 * bit, nil
	case "gb", "gbps", "gb/s", "Gb", "Gbps", "Gb/s":
		return 1e9 * bit, nil
	default:
		return 0, fmt.Errorf("unknown unit %q", unit)
	}
}
