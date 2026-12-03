package store

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"

	gossh "golang.org/x/crypto/ssh"
)

// MaxName is the longest member name.
const MaxName = 32

// Names are a single DNS label so <name>.relay.tunn.sh stays under one
// wildcard certificate.
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// ValidName reports whether name is a valid member name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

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

// KeyComment returns the comment of an authorized_keys line, if any.
func KeyComment(line string) string {
	f := strings.Fields(line)
	if len(f) < 3 {
		return ""
	}
	return strings.Join(f[2:], " ")
}

// DeriveName picks a name from the key comment, else "node-<hex>" /
// "device-<hex>" from the key. The prefix is only a name, not a privilege: the
// "device-" branch fires for any key that is not a node (a device). It is
// called once when the key is added; the name never changes on its own
// afterwards.
func DeriveName(keyComment, key string, node bool) string {
	if n := NormalizeName(keyComment); n != "" {
		return n
	}
	prefix := "device-"
	if node {
		prefix = "node-"
	}
	return prefix + shortHash(key)
}

// shortHash is 4 hex digits of the key's SHA256 fingerprint.
func shortHash(key string) string {
	if pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(key)); err == nil {
		h := sha256.Sum256(pk.Marshal())
		return hex.EncodeToString(h[:2])
	}
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:2])
}

// UniqueName returns base, or base-1, base-2, … (trimming base to fit), the
// first one not used by another member of r. exceptKey's own name is free.
func UniqueName(r Room, base, exceptKey string) string { return uniqueName(r, base, exceptKey) }

func uniqueName(r Room, base, exceptKey string) string {
	taken := func(n string) bool {
		m, ok := r.Member(n)
		return ok && m.Key != exceptKey
	}
	if !taken(base) {
		return base
	}
	for i := 1; ; i++ {
		suf := "-" + strconv.Itoa(i)
		b := base
		if len(b)+len(suf) > MaxName {
			b = strings.TrimRight(b[:MaxName-len(suf)], "-")
		}
		if n := b + suf; !taken(n) {
			return n
		}
	}
}
