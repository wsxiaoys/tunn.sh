package proto

import (
	"net/url"
	"strings"
)

// PeerIdentity identifies the caller that owns an authorized SSH public key:
// a room node name, a room device name, or both when the same key is registered
// as both a device and a node.
type PeerIdentity struct {
	Node   string
	Device string
}

// Kind returns "node" when Node is set, else "device" when Device is set,
// else "unknown".
func (id PeerIdentity) Kind() string {
	if id.Node != "" {
		return "node"
	}
	if id.Device != "" {
		return "device"
	}
	return "unknown"
}

// DisplayName returns the preferred human-readable label for the peer:
// Node, then Device, then a short fallback derived from fp (or "unknown").
func (id PeerIdentity) DisplayName(fp string) string {
	if id.Node != "" {
		return id.Node
	}
	if id.Device != "" {
		return id.Device
	}
	short := strings.TrimPrefix(strings.TrimSpace(fp), "SHA256:")
	if len(short) > 12 {
		short = short[:12]
	}
	if short != "" {
		return short
	}
	return "unknown"
}

// FormatAuthorizedKey appends a url.Values-encoded identity comment to a
// canonical authorized_keys line, stripping any existing comment first so the
// result is always canonical and idempotent. When both Node and Device are
// empty (or key is empty), the canonical key is returned unchanged.
func FormatAuthorizedKey(key string, id PeerIdentity) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if fields := strings.Fields(key); len(fields) >= 2 {
		key = fields[0] + " " + fields[1]
	}
	if id.Node == "" && id.Device == "" {
		return key
	}
	v := url.Values{}
	if id.Node != "" {
		v.Set("node", id.Node)
	}
	if id.Device != "" {
		v.Set("device", id.Device)
	}
	return key + " " + v.Encode()
}

// ParseAuthorizedKeyComment decodes a url.Values-encoded authorized_keys
// comment produced by FormatAuthorizedKey. Plain legacy comments and malformed
// query strings safely return a zero PeerIdentity.
func ParseAuthorizedKeyComment(comment string) PeerIdentity {
	comment = strings.TrimSpace(comment)
	if comment == "" {
		return PeerIdentity{}
	}
	v, err := url.ParseQuery(comment)
	if err != nil {
		return PeerIdentity{}
	}
	return PeerIdentity{
		Node:   v.Get("node"),
		Device: v.Get("device"),
	}
}
