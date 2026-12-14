package store

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/naming"
)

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
	if n := naming.NormalizeName(keyComment); n != "" {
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
		if d, ok := r.Device(n); ok && d.Key != exceptKey {
			return true
		}
		if nd, ok := r.Node(n); ok && nd.Key != exceptKey {
			return true
		}
		return false
	}
	if !taken(base) {
		return base
	}
	for i := 1; ; i++ {
		suf := "-" + strconv.Itoa(i)
		b := base
		if len(b)+len(suf) > naming.MaxName {
			b = strings.TrimRight(b[:naming.MaxName-len(suf)], "-")
		}
		if n := b + suf; !taken(n) {
			return n
		}
	}
}
