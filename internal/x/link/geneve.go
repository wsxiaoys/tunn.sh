package link

import "encoding/binary"

// ── Geneve (RFC 8926) peer-relay encapsulation ──────────────────────────────
//
// In-room peer relays forward UDP datagrams transparently without terminating
// QUIC or TLS. Every relayed datagram carries a fixed 8-byte RFC 8926 Geneve
// header (OptLen=0):
//
//   b[0]    = 0x00  (Ver=0, OptLen=0)
//   b[1]    = 0x00  (O=0, C=0, Rsvd=0)
//   b[2..3] = EtherType (big-endian: GeneveProtoQUIC or GeneveProtoControl)
//   b[4..6] = 24-bit VNI (big-endian: 1..GeneveMaxVNI; 0 is invalid)
//   b[7]    = 0x00  (Reserved)
//
// On the shared UDP socket this is byte-level orthogonal to:
//   - QUIC:       b[0]&0xc0 != 0 (fixed bit 0x40 set on long and short headers)
//   - STUN:       b[4..7] == 0x2112A442 (b[7] == 0x42 != 0x00)
//   - PunchMagic: "\x00tunnpnc" (b[1] == 't' != 0x00)
//
// Because b[0]&0xc0 == 0, quic.Transport routes Geneve datagrams straight to
// ReadNonQUICPacket, allowing caller A, target B, and relay R to share their
// single NAT-mapped UDP socket.

const (
	// GeneveHeaderLen is the fixed RFC 8926 Geneve header length with OptLen=0.
	GeneveHeaderLen = 8

	// GeneveProtoQUIC is the experimental EtherType for encapsulated QUIC
	// datagrams forwarded transparently through an in-room peer relay.
	GeneveProtoQUIC uint16 = 0x88B5

	// GeneveProtoControl is the experimental EtherType for the 3-way
	// anti-amplification Bind and Unbind control exchange between a peer and relay R.
	GeneveProtoControl uint16 = 0x88B6

	// GeneveMaxVNI is the maximum valid 24-bit Virtual Network Identifier.
	// VNI 0 is reserved/invalid.
	GeneveMaxVNI uint32 = 0xFFFFFF

	// GeneveNonceLen is the byte length of the anti-amplification challenge
	// nonce/cookie exchanged in BindChallenge and BindAnswer.
	GeneveNonceLen = 16

	// GeneveMaxTokenLen is the maximum length of a Geneve BindReq / BindAnswer
	// / Unbind token. The wire length prefix is a single uint8 byte, so up to
	// 255 bytes fit.
	GeneveMaxTokenLen = 255

	// Control payload kind bytes (immediately following the 8-byte Geneve
	// header when EtherType == GeneveProtoControl):
	//   - BindReq:       [kind(1)][token_len(1)][token(N)]
	//   - BindChallenge: [kind(1)][nonce(16)]
	//   - BindAnswer:    [kind(1)][nonce(16)][token_len(1)][token(N)]
	//   - BindAck:       [kind(1)]
	//   - Unbind:        [kind(1)][token_len(1)][token(N)]
	GeneveBindReq       byte = 1
	GeneveBindChallenge byte = 2
	GeneveBindAnswer    byte = 3
	GeneveBindAck       byte = 4
	GeneveUnbind        byte = 5
)

// IsGenevePacket reports whether b begins with a valid 8-byte Geneve header
// carrying one of tunn.sh's EtherTypes and a non-zero VNI.
func IsGenevePacket(b []byte) bool {
	_, _, ok := ParseGeneveHeader(b)
	return ok
}

// ParseGeneveHeader parses the 8-byte Geneve header at the start of b.
// It validates Ver=0, OptLen=0, flags=0, reserved=0, a known EtherType
// (GeneveProtoQUIC or GeneveProtoControl), and a non-zero 24-bit VNI.
func ParseGeneveHeader(b []byte) (etherType uint16, vni uint32, ok bool) {
	if len(b) < GeneveHeaderLen {
		return 0, 0, false
	}
	if b[0] != 0x00 || b[1] != 0x00 || b[7] != 0x00 {
		return 0, 0, false
	}
	et := binary.BigEndian.Uint16(b[2:4])
	if et != GeneveProtoQUIC && et != GeneveProtoControl {
		return 0, 0, false
	}
	v := uint32(b[4])<<16 | uint32(b[5])<<8 | uint32(b[6])
	if v == 0 {
		return 0, 0, false
	}
	return et, v, true
}

// WriteGeneveHeader writes an 8-byte Geneve header into dst[:8].
// It returns false if dst is too short, etherType is unknown, or vni is out of
// range (1..GeneveMaxVNI).
func WriteGeneveHeader(dst []byte, etherType uint16, vni uint32) bool {
	if len(dst) < GeneveHeaderLen || vni == 0 || vni > GeneveMaxVNI {
		return false
	}
	if etherType != GeneveProtoQUIC && etherType != GeneveProtoControl {
		return false
	}
	dst[0] = 0x00
	dst[1] = 0x00
	binary.BigEndian.PutUint16(dst[2:4], etherType)
	dst[4] = byte(vni >> 16)
	dst[5] = byte(vni >> 8)
	dst[6] = byte(vni)
	dst[7] = 0x00
	return true
}

// EncodeGeneveBindReq encodes a full Geneve BindReq datagram:
// [Geneve header (GeneveProtoControl, vni)][GeneveBindReq][token_len][token].
// Returns nil if vni or token is invalid.
func EncodeGeneveBindReq(vni uint32, token string) []byte {
	if vni == 0 || vni > GeneveMaxVNI || len(token) == 0 || len(token) > GeneveMaxTokenLen {
		return nil
	}
	b := make([]byte, GeneveHeaderLen+2+len(token))
	WriteGeneveHeader(b, GeneveProtoControl, vni)
	b[GeneveHeaderLen] = GeneveBindReq
	b[GeneveHeaderLen+1] = byte(len(token))
	copy(b[GeneveHeaderLen+2:], token)
	return b
}

// DecodeGeneveBindReq decodes a BindReq control payload (the bytes after the
// 8-byte Geneve header).
func DecodeGeneveBindReq(payload []byte) (token string, ok bool) {
	if len(payload) < 3 || payload[0] != GeneveBindReq {
		return "", false
	}
	n := int(payload[1])
	if n == 0 || n > GeneveMaxTokenLen || len(payload) != 2+n {
		return "", false
	}
	return string(payload[2:]), true
}

// EncodeGeneveBindChallenge encodes a full Geneve BindChallenge datagram:
// [Geneve header (GeneveProtoControl, vni)][GeneveBindChallenge][nonce(16)].
// Returns nil if vni is invalid.
func EncodeGeneveBindChallenge(vni uint32, nonce [GeneveNonceLen]byte) []byte {
	if vni == 0 || vni > GeneveMaxVNI {
		return nil
	}
	b := make([]byte, GeneveHeaderLen+1+GeneveNonceLen)
	WriteGeneveHeader(b, GeneveProtoControl, vni)
	b[GeneveHeaderLen] = GeneveBindChallenge
	copy(b[GeneveHeaderLen+1:], nonce[:])
	return b
}

// DecodeGeneveBindChallenge decodes a BindChallenge control payload (the bytes
// after the 8-byte Geneve header).
func DecodeGeneveBindChallenge(payload []byte) (nonce [GeneveNonceLen]byte, ok bool) {
	if len(payload) != 1+GeneveNonceLen || payload[0] != GeneveBindChallenge {
		return nonce, false
	}
	copy(nonce[:], payload[1:])
	return nonce, true
}

// EncodeGeneveBindAnswer encodes a full Geneve BindAnswer datagram:
// [Geneve header (GeneveProtoControl, vni)][GeneveBindAnswer][nonce(16)][token_len][token].
// Returns nil if vni or token is invalid.
func EncodeGeneveBindAnswer(vni uint32, nonce [GeneveNonceLen]byte, token string) []byte {
	if vni == 0 || vni > GeneveMaxVNI || len(token) == 0 || len(token) > GeneveMaxTokenLen {
		return nil
	}
	b := make([]byte, GeneveHeaderLen+1+GeneveNonceLen+1+len(token))
	WriteGeneveHeader(b, GeneveProtoControl, vni)
	b[GeneveHeaderLen] = GeneveBindAnswer
	copy(b[GeneveHeaderLen+1:GeneveHeaderLen+1+GeneveNonceLen], nonce[:])
	b[GeneveHeaderLen+1+GeneveNonceLen] = byte(len(token))
	copy(b[GeneveHeaderLen+1+GeneveNonceLen+1:], token)
	return b
}

// DecodeGeneveBindAnswer decodes a BindAnswer control payload (the bytes after
// the 8-byte Geneve header).
func DecodeGeneveBindAnswer(payload []byte) (nonce [GeneveNonceLen]byte, token string, ok bool) {
	const minLen = 1 + GeneveNonceLen + 2
	if len(payload) < minLen || payload[0] != GeneveBindAnswer {
		return nonce, "", false
	}
	n := int(payload[1+GeneveNonceLen])
	if n == 0 || n > GeneveMaxTokenLen || len(payload) != 1+GeneveNonceLen+1+n {
		return nonce, "", false
	}
	copy(nonce[:], payload[1:1+GeneveNonceLen])
	return nonce, string(payload[1+GeneveNonceLen+1:]), true
}

// EncodeGeneveBindAck encodes a full Geneve BindAck datagram (9 bytes total):
// [Geneve header (GeneveProtoControl, vni)][GeneveBindAck].
// Returns nil if vni is invalid.
func EncodeGeneveBindAck(vni uint32) []byte {
	if vni == 0 || vni > GeneveMaxVNI {
		return nil
	}
	b := make([]byte, GeneveHeaderLen+1)
	WriteGeneveHeader(b, GeneveProtoControl, vni)
	b[GeneveHeaderLen] = GeneveBindAck
	return b
}

// IsGeneveBindAck reports whether payload (the bytes after the 8-byte Geneve
// header) is a well-formed BindAck.
func IsGeneveBindAck(payload []byte) bool {
	return len(payload) == 1 && payload[0] == GeneveBindAck
}

// EncodeGeneveUnbind encodes a full Geneve Unbind datagram:
// [Geneve header (GeneveProtoControl, vni)][GeneveUnbind][token_len][token].
// Returns nil if vni or token is invalid.
func EncodeGeneveUnbind(vni uint32, token string) []byte {
	if vni == 0 || vni > GeneveMaxVNI || len(token) == 0 || len(token) > GeneveMaxTokenLen {
		return nil
	}
	b := make([]byte, GeneveHeaderLen+2+len(token))
	WriteGeneveHeader(b, GeneveProtoControl, vni)
	b[GeneveHeaderLen] = GeneveUnbind
	b[GeneveHeaderLen+1] = byte(len(token))
	copy(b[GeneveHeaderLen+2:], token)
	return b
}

// DecodeGeneveUnbind decodes an Unbind control payload (the bytes after the
// 8-byte Geneve header).
func DecodeGeneveUnbind(payload []byte) (token string, ok bool) {
	if len(payload) < 3 || payload[0] != GeneveUnbind {
		return "", false
	}
	n := int(payload[1])
	if n == 0 || n > GeneveMaxTokenLen || len(payload) != 2+n {
		return "", false
	}
	return string(payload[2:]), true
}
