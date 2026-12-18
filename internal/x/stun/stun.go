// Package stun is a minimal, stdlib-only subset of RFC 5389 (Session
// Traversal Utilities for NAT), just enough for tunn.sh's rung-2 direct path:
// a node learns the server-reflexive mapping of its peer-to-peer socket by
// Binding to a STUN server, and a caller uses the same codec to detect a
// symmetric (per-destination) NAT before deciding whether punching can work.
//
// It is deliberately a codec, not a traversal engine. The direct-connect PRD
// (§8a) is explicit: "there is no STUN component in tunn.sh", and the punching
// strategy is tunn's own. So this package speaks the wire format — a Binding
// Request (0x0001) and a Binding Success Response (0x0101) carrying an
// XOR-MAPPED-ADDRESS — and nothing else. It is hand-written rather than
// borrowed from github.com/pion/stun so the tiny static `tunn` client grows no
// dependency for it (the same reason internal/x/netiface is stdlib-only).
//
// Only what the mesh needs is implemented: Binding request/response,
// XOR-MAPPED-ADDRESS (0x0020) and the legacy MAPPED-ADDRESS (0x0001) on decode,
// and IsPacket so a single UDP socket can demultiplex STUN from punched data
// (rung 2 binds QUIC to the same socket the puncher used).
package stun

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
)

// MagicCookie is the fixed value RFC 5389 places at bytes 4..8 of every STUN
// message. It separates STUN from the older RFC 3489 format (no cookie) and
// from TURN ChannelData (leading bits 01).
const MagicCookie uint32 = 0x2112A442

// Message types. The leading two bits of a STUN message type must be 00, which
// is how IsPacket tells a STUN datagram from TURN ChannelData (01) on a shared
// socket.
const (
	BindingRequest uint16 = 0x0001
	BindingSuccess uint16 = 0x0101
	BindingError   uint16 = 0x0111 // parsed but unused; kept so Decode names it
)

// Attribute types. XOR-MAPPED-ADDRESS is the RFC 5389 form a server must send;
// MAPPED-ADDRESS is its RFC 3489 predecessor, accepted on decode for old or
// simple servers.
const (
	attrMappedAddress    uint16 = 0x0001
	attrXORMappedAddress uint16 = 0x0020
	familyIPv4           uint8  = 0x01
	familyIPv6           uint8  = 0x02
	headerSize                  = 20
	attributeHeaderSize         = 4
)

// Sentinel errors, so a caller (or the demuxer) can classify a bad packet
// without string matching. Decode never panics: a hostile datagram is data,
// not a crash.
var (
	// ErrNotSTUN: the leading two type bits are not 00.
	ErrNotSTUN = errors.New("stun: not a STUN message")
	// ErrTruncated: fewer bytes than the header, or the declared body, needs.
	ErrTruncated = errors.New("stun: truncated message")
	// ErrBadCookie: the magic cookie is absent or wrong (RFC 3489 or garbage).
	ErrBadCookie = errors.New("stun: bad magic cookie")
	// ErrMalformedAttribute: an attribute is too short for its type, or an
	// address attribute has a length its address family cannot have.
	ErrMalformedAttribute = errors.New("stun: malformed attribute")
	// ErrUnsupportedFamily: an address attribute names an address family other
	// than IPv4 (0x01) or IPv6 (0x02).
	ErrUnsupportedFamily = errors.New("stun: unsupported address family")
)

// Message is a decoded STUN message: the type, the 12-byte transaction ID a
// client matches its response against, and the mapped address when the message
// carries one. HasMapped is false when neither XOR-MAPPED-ADDRESS nor
// MAPPED-ADDRESS is present (e.g. a Binding Request).
type Message struct {
	Type          uint16
	TransactionID [12]byte
	Mapped        netip.AddrPort
	HasMapped     bool
}

// IsPacket reports whether b could be a STUN message: at least the 20-byte
// header, the leading two type bits 00, and the magic cookie in place. It is
// the classifier rung 2's single UDP socket runs before handing a datagram to
// Serve or the codec; a false negative only costs one ignored packet.
func IsPacket(b []byte) bool {
	return len(b) >= headerSize &&
		b[0]&0xc0 == 0 &&
		binary.BigEndian.Uint32(b[4:8]) == MagicCookie
}

// NewTransactionID returns a random 12-byte transaction ID, the value a client
// puts in its request and matches on the response. Random, not a counter, so
// two processes — or two Bind calls on one socket — never collide.
func NewTransactionID() ([12]byte, error) {
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return id, fmt.Errorf("stun: transaction id: %w", err)
	}
	return id, nil
}

// EncodeBindingRequest returns a Binding Request for txID. A request carries no
// attributes.
func EncodeBindingRequest(txID [12]byte) []byte {
	b := header(BindingRequest, 0, txID)
	return b
}

// EncodeBindingResponse returns a Binding Success Response for txID carrying
// mapped in an XOR-MAPPED-ADDRESS attribute — the reply a STUN server sends so
// the client learns the server-reflexive ip:port the packet appeared to come
// from.
func EncodeBindingResponse(txID [12]byte, mapped netip.AddrPort) []byte {
	attr := appendXORMappedAddress(nil, txID, mapped)
	b := header(BindingSuccess, len(attr), txID)
	return append(b, attr...)
}

// EncodeBindingError returns a Binding Error Response for txID: the reply a
// server sends when it cannot serve a request. errorCode is the 3-digit code
// (e.g. 400), reason the RFC 5389 ERROR-CODE reason phrase's text.
func EncodeBindingError(txID [12]byte, errorCode int, reason string) []byte {
	val := make([]byte, 4+len(reason))
	val[2] = byte(errorCode / 100) // class
	val[3] = byte(errorCode % 100) // number
	copy(val[4:], reason)
	attr := appendAttribute(nil, 0x0009, val) // ERROR-CODE
	b := header(BindingError, len(attr), txID)
	return append(b, attr...)
}

// header builds the 20-byte STUN header for a message of bodyLen bytes.
func header(typ uint16, bodyLen int, txID [12]byte) []byte {
	b := make([]byte, headerSize, headerSize+bodyLen)
	binary.BigEndian.PutUint16(b[0:2], typ)
	binary.BigEndian.PutUint16(b[2:4], uint16(bodyLen))
	binary.BigEndian.PutUint32(b[4:8], MagicCookie)
	copy(b[8:20], txID[:])
	return b
}

// Decode parses a STUN message. It validates the header and every attribute it
// walks; a message it cannot parse is an error, never a partial Message. The
// caller matches msg.TransactionID against its request to reject a stray or
// spoofed reply — Decode itself cannot, as it does not know the expected ID.
func Decode(b []byte) (Message, error) {
	var m Message
	if len(b) < headerSize {
		return m, ErrTruncated
	}
	if b[0]&0xc0 != 0 {
		return m, ErrNotSTUN
	}
	if binary.BigEndian.Uint32(b[4:8]) != MagicCookie {
		return m, ErrBadCookie
	}
	m.Type = binary.BigEndian.Uint16(b[0:2])
	copy(m.TransactionID[:], b[8:20])
	bodyLen := int(binary.BigEndian.Uint16(b[2:4]))
	// The declared length must fit; a datagram that claims more than it
	// carries is malformed (and could be an attempt to read past the buffer).
	if headerSize+bodyLen > len(b) {
		return m, ErrTruncated
	}
	attrs := b[headerSize : headerSize+bodyLen]
	for len(attrs) >= attributeHeaderSize {
		typ := binary.BigEndian.Uint16(attrs[0:2])
		alen := int(binary.BigEndian.Uint16(attrs[2:4]))
		if attributeHeaderSize+alen > len(attrs) {
			return m, ErrMalformedAttribute
		}
		val := attrs[attributeHeaderSize : attributeHeaderSize+alen]
		switch typ {
		case attrXORMappedAddress:
			ap, err := decodeXORMappedAddress(m.TransactionID, val)
			if err != nil {
				return m, err
			}
			m.Mapped, m.HasMapped = ap, true
		case attrMappedAddress:
			// XOR-MAPPED-ADDRESS wins when both are present (RFC 5389 servers
			// always send it); MAPPED-ADDRESS is the fallback for a simple
			// RFC 3489-style server.
			if !m.HasMapped {
				ap, err := decodeMappedAddress(val)
				if err != nil {
					return m, err
				}
				m.Mapped, m.HasMapped = ap, true
			}
		}
		// Attributes are padded to a 4-byte boundary; a final attribute may
		// omit its padding in a hand-built packet, so stop cleanly at the end.
		step := attributeHeaderSize + alen
		if pad := step % 4; pad != 0 {
			step += 4 - pad
		}
		if step > len(attrs) {
			break
		}
		attrs = attrs[step:]
	}
	return m, nil
}

// appendAttribute appends a TLV attribute (type, length, value) padded to a
// 4-byte boundary, per RFC 5389.
func appendAttribute(dst []byte, typ uint16, val []byte) []byte {
	var hdr [attributeHeaderSize]byte
	binary.BigEndian.PutUint16(hdr[0:2], typ)
	binary.BigEndian.PutUint16(hdr[2:4], uint16(len(val)))
	dst = append(dst, hdr[:]...)
	dst = append(dst, val...)
	if pad := len(val) % 4; pad != 0 {
		dst = append(dst, make([]byte, 4-pad)...)
	}
	return dst
}

// appendXORMappedAddress appends an XOR-MAPPED-ADDRESS attribute for ap. The
// port is XORed with the most-significant 16 bits of the magic cookie and the
// address with the cookie (IPv4) or the cookie concatenated with the
// transaction ID (IPv6), so a NAT that rewrites a fixed value cannot make the
// attribute look unaffected.
func appendXORMappedAddress(dst []byte, txID [12]byte, ap netip.AddrPort) []byte {
	ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	var (
		fam  uint8
		addr []byte
		mask [16]byte
	)
	if ap.Addr().Is4() {
		fam = familyIPv4
		a := ap.Addr().As4()
		addr = a[:]
		binary.BigEndian.PutUint32(mask[:4], MagicCookie)
	} else {
		fam = familyIPv6
		a := ap.Addr().As16()
		addr = a[:]
		binary.BigEndian.PutUint32(mask[:4], MagicCookie)
		copy(mask[4:], txID[:])
	}
	val := make([]byte, 4+len(addr))
	val[0] = 0 // reserved
	val[1] = fam
	binary.BigEndian.PutUint16(val[2:4], ap.Port()^uint16(MagicCookie>>16))
	for i := range addr {
		val[4+i] = addr[i] ^ mask[i]
	}
	return appendAttribute(dst, attrXORMappedAddress, val)
}

// decodeXORMappedAddress reverses appendXORMappedAddress for a value of the
// given transaction ID (needed for the IPv6 mask).
func decodeXORMappedAddress(txID [12]byte, val []byte) (netip.AddrPort, error) {
	if len(val) < 4 {
		return netip.AddrPort{}, ErrMalformedAttribute
	}
	port := binary.BigEndian.Uint16(val[2:4]) ^ uint16(MagicCookie>>16)
	var mask [16]byte
	binary.BigEndian.PutUint32(mask[:4], MagicCookie)
	copy(mask[4:], txID[:])
	switch val[1] {
	case familyIPv4:
		if len(val) < 4+4 {
			return netip.AddrPort{}, ErrMalformedAttribute
		}
		var a [4]byte
		for i := 0; i < 4; i++ {
			a[i] = val[4+i] ^ mask[i]
		}
		return netip.AddrPortFrom(netip.AddrFrom4(a), port), nil
	case familyIPv6:
		if len(val) < 4+16 {
			return netip.AddrPort{}, ErrMalformedAttribute
		}
		var a [16]byte
		for i := 0; i < 16; i++ {
			a[i] = val[4+i] ^ mask[i]
		}
		return netip.AddrPortFrom(netip.AddrFrom16(a), port), nil
	default:
		return netip.AddrPort{}, ErrUnsupportedFamily
	}
}

// decodeMappedAddress parses a legacy MAPPED-ADDRESS attribute: same layout as
// XOR-MAPPED-ADDRESS but with the port and address in the clear.
func decodeMappedAddress(val []byte) (netip.AddrPort, error) {
	if len(val) < 4 {
		return netip.AddrPort{}, ErrMalformedAttribute
	}
	port := binary.BigEndian.Uint16(val[2:4])
	switch val[1] {
	case familyIPv4:
		if len(val) < 4+4 {
			return netip.AddrPort{}, ErrMalformedAttribute
		}
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(val[4:8])), port), nil
	case familyIPv6:
		if len(val) < 4+16 {
			return netip.AddrPort{}, ErrMalformedAttribute
		}
		return netip.AddrPortFrom(netip.AddrFrom16([16]byte(val[4:20])), port), nil
	default:
		return netip.AddrPort{}, ErrUnsupportedFamily
	}
}
