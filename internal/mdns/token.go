package mdns

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const (
	roomTokenDomain = "tunn.sh:mdns:room:v1:"
	peerTagDomain   = "tunn.sh:mdns:peer:v1:"
	lanAuthDomain   = "tunn.sh:mdns:lan-auth:v1:"
)

// NormalizeNode canonicalizes a node or target name for peer-tag hashing by
// trimming spaces, lowercasing, and stripping an optional ".tunn" suffix.
func NormalizeNode(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	return strings.TrimSuffix(s, ".tunn")
}

// RoomToken derives the 128-bit (32 lowercase hex chars) room identifier
// advertised in mDNS TXT records. It never reveals the plaintext room name on
// the wire. Returns "" for an empty room.
func RoomToken(room string) string {
	room = strings.TrimSpace(room)
	if room == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(roomTokenDomain + room))
	return hex.EncodeToString(sum[:16])
}

// PeerTag derives the 128-bit (32 lowercase hex chars) per-node identifier
// scoped to room. It is used as the mDNS instance label and SRV host label so
// neither the room name nor the node name appears in plaintext on the LAN.
// Returns "" if room or node is empty.
func PeerTag(room, node string) string {
	room = strings.TrimSpace(room)
	node = NormalizeNode(node)
	if room == "" || node == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(peerTagDomain + room + "\x00" + node))
	return hex.EncodeToString(sum[:16])
}

// LANAuthToken derives the 128-bit (32 lowercase hex chars) direct-link
// admission token for off-relay LAN dials within room. It uses a separate hash
// domain from RoomToken and is never placed on the mDNS wire, so a passive LAN
// observer who sees RoomToken and PeerTag cannot derive it without knowing the
// room name. Returns "" for an empty room.
func LANAuthToken(room string) string {
	room = strings.TrimSpace(room)
	if room == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(lanAuthDomain + room))
	return hex.EncodeToString(sum[:16])
}
