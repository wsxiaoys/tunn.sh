// Package naming holds the room's member-naming rules: what a valid name is
// and how a candidate is normalized into one.
//
// It is a LEAF package on purpose. The rules are needed on both sides of the
// wire: the edge derives and validates member names (internal/store,
// internal/mesh, internal/tui), and the CLIENT turns a `<name>.tunn` host into
// a node name (internal/socks, internal/webproxy). Importing internal/store
// for one regexp would drag Redis and the whole server-side store into
// cmd/tunn and cmd/libtunn, which deps_test.go forbids — so the rules live
// here, where either side can reach them without the other's dependencies.
package naming

import (
	"regexp"
	"strings"
)

// MaxName is the longest member name.
const MaxName = 32

// MaxDNSLabelLen is the RFC 1035/1123 maximum length of a single DNS label.
const MaxDNSLabelLen = 63

// TargetSuffix is the canonical one-token target suffix for room nodes
// (`<name>.tunn`), shared across SSH config, ProxyJump/ProxyCommand resolution,
// and the SOCKS/web proxies.
const TargetSuffix = ".tunn"

// Names are a single DNS label so <name>.tunn.sh stays under one
// wildcard certificate.
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// ValidName reports whether name is a valid member name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// ValidDNSLabel reports whether s is a non-empty lowercase ASCII DNS label of
// at most MaxDNSLabelLen bytes: [a-z0-9] with optional interior -.
func ValidDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > MaxDNSLabelLen {
		return false
	}
	if s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

// ParseTunnHost reports whether host is a valid single-label <node>.tunn
// domain (case-insensitive, ignoring a trailing root dot) and returns the
// lowercased node name. Bare ".tunn", multi-label "a.b.tunn", and invalid
// labels are rejected.
func ParseTunnHost(host string) (string, bool) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if !strings.HasSuffix(h, TargetSuffix) {
		return "", false
	}
	name := strings.TrimSuffix(h, TargetSuffix)
	if !ValidName(name) {
		return "", false
	}
	return name, true
}

// NormalizeName turns a key comment or hostname into a name candidate:
// lowercase, host part of user@host, first DNS label only, other characters
// replaced by "-", repeats collapsed, at most 32 chars, no leading/trailing
// "-". It returns "" when nothing usable is left.
func NormalizeName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.LastIndex(s, "@"); i >= 0 {
		s = s[i+1:]
	}
	s, _, _ = strings.Cut(s, ".")
	var b strings.Builder
	dash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > MaxName {
		out = strings.TrimRight(out[:MaxName], "-")
	}
	return out
}
