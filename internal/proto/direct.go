package proto

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// ── direct-link preface ────────────────────────────────────────────────────

// A direct link (caller → node, bypassing the relay) opens with a fixed
// preface before any inner-SSH byte. Rung 2 carries the link over QUIC, so the
// preface rides the first QUIC stream, in front of the inner SSH bytes: the
// DirectMagic, a version byte, and a one-time punch token (see DirectVersion2
// below). The version byte is what lets a future rung tell endpoints apart and
// extend the framing in place.
const (
	// DirectMagic prefixes every direct-link preface, in both directions. It is
	// long enough that a stray service on a candidate's port is not mistaken
	// for a tunn node.
	DirectMagic = "tunndir!"
)

// ErrDirectPreface is the error for a malformed, mismatched or unsupported
// direct-link preface.
var ErrDirectPreface = errors.New("direct: bad preface")

// ── direct-link preface, rung 2 (QUIC) ──────────────────────────────────────

// DirectVersion2 is the rung-2 direct-link preface version. Rung 2 carries the
// link over QUIC, so the preface rides the first QUIC stream, in front of the
// inner SSH bytes. It extends the rung-1 preface (magic + version byte) with a
// one-time punch token: DirectMagic + version(2) + a 2-byte big-endian token
// length + the token. The token is empty for a LAN dial that did not punch, so
// the framing is the same on both paths; the node admits the stream only when
// the token is one it just handed the caller over the relay (StreamPunch).
const DirectVersion2 = 2

// DirectVersion3 extends the rung-2 preface with a one-byte flags field right
// after the version, so a caller declares explicitly how it will speak the
// inner stream instead of the node sniffing the first bytes against a timer
// (which a high-latency link outpaced). DirectFlagResume means the caller
// writes the ET resume magic as the first bytes after the ack; DirectFlagDiag
// means it writes the internal/diag protocol there instead of an SSH session.
// The flags ride both directions: the node echoes the caller's request in the
// ack, and on the in-room peer-relay path the relay R copies the caller's flags
// into the ack it sends the target B, so B routes the session without a timer
// too. A reader accepts version 2 (no flags) and version 3 alike, so an old
// caller's version-2 preface is served unchanged, and an ack it cannot answer
// carries no flag bit (a pre-diag node or relay echoes 0), so a caller detects
// an unsupported peer immediately.
const DirectVersion3 = 3

// DirectFlagResume is the resume bit in a version-3 hello or ack: the sender's
// peer will speak the ET resume magic as the first inner-stream bytes.
const DirectFlagResume = 1

// DirectFlagDiag is the diagnostic bit in a version-3 hello or ack: the sender
// will speak the internal/diag protocol as the first inner-stream bytes (an
// echo-ping and bandwidth session), so the node routes the stream straight to
// its diagnostic handler and never to the inner sshd. A caller asks with it in
// the hello and learns whether the peer supports diagnostics from the same bit
// in the ack.
const DirectFlagDiag = 1 << 1

// MaxDirectToken bounds the punch token a rung-2 preface may carry (the tokens
// are 16–32 random bytes; the cap is generous, but finite).
const MaxDirectToken = 128

// RelayLegOpen is the single byte a peer-relay leg (caller A or target B) writes
// immediately after opening its QUIC stream, before reading R's DirectAck. QUIC
// does not put an opened stream on the wire until its first write or FIN, so
// without this marker R would never accept the leg's stream and could never pair
// the two legs (nor write their acks). R reads and discards exactly this byte
// before splicing, so it never reaches the spliced session; the token and the
// leg's flags travel in the TLS handshake (EncodeDirectSNI), not here.
const RelayLegOpen = 0x00

// WriteRelayLegOpen writes the one-byte relay leg-open marker.
func WriteRelayLegOpen(w io.Writer) error {
	_, err := w.Write([]byte{RelayLegOpen})
	return err
}

// ReadRelayLegOpen reads and validates the one-byte relay leg-open marker.
func ReadRelayLegOpen(r io.Reader) error {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return err
	}
	if b[0] != RelayLegOpen {
		return ErrDirectPreface
	}
	return nil
}

// WriteDirectHello writes the caller's direct-link preface: the magic, version
// 3, the flags byte, and the token (length-prefixed so an empty token is
// unambiguous). flags carries DirectFlagResume and/or DirectFlagDiag, the way
// the caller will speak the inner stream.
func WriteDirectHello(w io.Writer, token string, flags byte) error {
	if len(token) > MaxDirectToken {
		return fmt.Errorf("%w: token too long", ErrDirectPreface)
	}
	b := make([]byte, 0, len(DirectMagic)+4+len(token))
	b = append(b, DirectMagic...)
	b = append(b, DirectVersion3, flags, byte(len(token)>>8), byte(len(token)))
	b = append(b, token...)
	_, err := w.Write(b)
	return err
}

// ReadDirectHello reads and validates a direct-link preface, returning its
// token and the caller's flags (DirectFlagResume / DirectFlagDiag). A
// version-2 preface (an old caller) carries no flags, so flags is 0. A wrong
// magic, an unsupported version, or an over-long token is ErrDirectPreface.
func ReadDirectHello(r io.Reader) (token string, flags byte, err error) {
	var head [len(DirectMagic) + 1]byte
	if _, err = io.ReadFull(r, head[:]); err != nil {
		return "", 0, err
	}
	if string(head[:len(DirectMagic)]) != DirectMagic {
		return "", 0, ErrDirectPreface
	}
	switch v := int(head[len(DirectMagic)]); v {
	case DirectVersion2:
	case DirectVersion3:
		var f [1]byte
		if _, err = io.ReadFull(r, f[:]); err != nil {
			return "", 0, err
		}
		flags = f[0]
	default:
		return "", 0, fmt.Errorf("%w: unsupported version %d", ErrDirectPreface, v)
	}
	var lb [2]byte
	if _, err = io.ReadFull(r, lb[:]); err != nil {
		return "", 0, err
	}
	n := int(lb[0])<<8 | int(lb[1])
	if n > MaxDirectToken {
		return "", 0, fmt.Errorf("%w: token too long", ErrDirectPreface)
	}
	if n > 0 {
		tok := make([]byte, n)
		if _, err = io.ReadFull(r, tok); err != nil {
			return "", 0, err
		}
		token = string(tok)
	}
	return token, flags, nil
}

// WriteDirectAck writes the node's (or the relay's) answer to a direct-link
// preface: the magic, version 3, and the flags byte. flags tells the reader how
// its peer on this leg will speak the inner stream (echoed from the caller's
// request on a plain direct leg; copied from the OTHER leg by the relay R, so
// the target B learns the caller's intent); a peer that cannot serve a flagged
// stream leaves the bit clear.
func WriteDirectAck(w io.Writer, flags byte) error {
	_, err := w.Write(append([]byte(DirectMagic), DirectVersion3, flags))
	return err
}

// ReadDirectAck reads and validates a direct-link ack, returning the peer's
// flags (DirectFlagResume / DirectFlagDiag). A version-2 ack (an old node)
// carries no flags, so the result is 0.
func ReadDirectAck(r io.Reader) (flags byte, err error) {
	var head [len(DirectMagic) + 1]byte
	if _, err = io.ReadFull(r, head[:]); err != nil {
		return 0, err
	}
	if string(head[:len(DirectMagic)]) != DirectMagic {
		return 0, ErrDirectPreface
	}
	switch v := int(head[len(DirectMagic)]); v {
	case DirectVersion2:
	case DirectVersion3:
		var f [1]byte
		if _, err = io.ReadFull(r, f[:]); err != nil {
			return 0, err
		}
		flags = f[0]
	default:
		return 0, fmt.Errorf("%w: unsupported version %d", ErrDirectPreface, v)
	}
	return flags, nil
}

// DirectALPN is the ALPN the rung-2 direct link negotiates, versioned so a
// future rung can tell endpoints apart. Both the node's QUIC listener and the
// caller's QUIC dialer set it, so neither would talk to a foreign QUIC service
// on the shared port.
const DirectALPN = "tunn-direct/2"

// DirectALPN3 is the direct-link ALPN that carries the punch token and the
// hello flags inside the TLS 1.3 handshake instead of a stream preface, so a
// direct QUIC connect completes in one RTT rather than two. A caller offers both
// DirectALPN3 and DirectALPN; the node selects DirectALPN3 only when the
// ClientHello's ServerName encodes a token it just minted (see EncodeDirectSNI)
// and otherwise falls back to DirectALPN and the stream preface, so old callers
// and nodes keep working. Peer-relay legs stay on DirectALPN so the in-room
// relay R keeps echoing the caller's flags in the ack.
const DirectALPN3 = "tunn-direct/3"

// MaxDirectSNIToken bounds the token EncodeDirectSNI can carry. The token is
// hex-encoded (two characters per byte) and split across as many DNS labels as
// needed, each up to 63 characters, so a token fits as long as the whole
// ServerName stays within the DNS name limit; this cap is the token length at
// which that limit is reached (126 hex characters). Current punch tokens are 32
// bytes (a 16-byte nonce, hex).
const MaxDirectSNIToken = 63

// directSNIMaxLabel is the DNS label length cap EncodeDirectSNI keeps to when it
// splits a long token across labels.
const directSNIMaxLabel = 63

// directSNISuffix is the final label of a direct-handshake ServerName, so a
// tunn node's SNI is recognizable at a glance and cannot be mistaken for a real
// hostname's. It is not a valid hex run, so it never collides with a token
// label.
const directSNISuffix = "tunn"

// EncodeDirectSNI encodes a punch token and hello flags into a DNS-safe
// ServerName: the hex token (split into ≤63-character labels when it is long),
// a two-hex-digit flags byte, and the "tunn" suffix. It returns "" when the
// token is empty, too long, or would overflow the DNS name limit, so a caller
// with such a token keeps the DirectALPN stream preface instead.
func EncodeDirectSNI(token string, flags byte) string {
	if token == "" || len(token) > MaxDirectSNIToken {
		return ""
	}
	h := hex.EncodeToString([]byte(token))
	var b strings.Builder
	for len(h) > directSNIMaxLabel {
		b.WriteString(h[:directSNIMaxLabel])
		b.WriteByte('.')
		h = h[directSNIMaxLabel:]
	}
	b.WriteString(h)
	b.WriteByte('.')
	b.WriteString(hex.EncodeToString([]byte{flags}))
	b.WriteByte('.')
	b.WriteString(directSNISuffix)
	if b.Len() > 253 {
		return ""
	}
	return b.String()
}

// ParseDirectSNI decodes a ServerName produced by EncodeDirectSNI, returning the
// token and the hello flags. ok is false for any other ServerName: a missing
// "tunn" suffix, an empty/oversized/non-lowercase-hex token (read from the
// joined leading labels), or a malformed flags label.
func ParseDirectSNI(sni string) (token string, flags byte, ok bool) {
	parts := strings.Split(sni, ".")
	if len(parts) < 3 || parts[len(parts)-1] != directSNISuffix {
		return "", 0, false
	}
	fb := parts[len(parts)-2]
	if len(fb) != 2 || !isLowerHex(fb) {
		return "", 0, false
	}
	tokLabels := parts[:len(parts)-2]
	joined := strings.Join(tokLabels, "")
	if joined == "" || len(joined)%2 != 0 || len(joined) > 2*MaxDirectSNIToken || !isLowerHex(joined) {
		return "", 0, false
	}
	for _, l := range tokLabels {
		if l == "" || len(l) > directSNIMaxLabel {
			return "", 0, false
		}
	}
	raw, err := hex.DecodeString(joined)
	if err != nil {
		return "", 0, false
	}
	fv, err := strconv.ParseUint(fb, 16, 8)
	if err != nil {
		return "", 0, false
	}
	return string(raw), byte(fv), true
}

// directTicketLabel is the first label of a ticket-only direct-handshake
// ServerName (see EncodeDirectTicketSNI). It is not a valid run of lowercase
// hex digits, so a ticket-only name can never collide with the token name
// EncodeDirectSNI builds (whose leading labels are always hex).
const directTicketLabel = "t"

// EncodeDirectTicketSNI encodes hello flags into a ticket-only direct-handshake
// ServerName: "t.<hex(flags)>.tunn". A caller with a cached TLS 1.3 session
// ticket but no fresh punch token (a warm LAN dial) uses it to negotiate
// tunn-direct/3 and resume in 0-RTT without any relay round trip. The name is
// recognized by ParseDirectTicketSNI; the node admits it only when the TLS
// handshake actually resumed (see handleQUIC3).
func EncodeDirectTicketSNI(flags byte) string {
	return directTicketLabel + "." + hex.EncodeToString([]byte{flags}) + "." + directSNISuffix
}

// ParseDirectTicketSNI decodes a ServerName produced by EncodeDirectTicketSNI,
// returning the hello flags. ok is false for any other ServerName: a token SNI
// (whose first label is hex, never "t"), a missing "tunn" suffix, or a
// malformed flags label. Because directTicketLabel ("t") is not valid
// even-length lowercase hex, this never matches a name ParseDirectSNI accepts.
func ParseDirectTicketSNI(sni string) (flags byte, ok bool) {
	parts := strings.Split(sni, ".")
	if len(parts) != 3 || parts[0] != directTicketLabel || parts[2] != directSNISuffix {
		return 0, false
	}
	fb := parts[1]
	if len(fb) != 2 || !isLowerHex(fb) {
		return 0, false
	}
	fv, err := strconv.ParseUint(fb, 16, 8)
	if err != nil {
		return 0, false
	}
	return byte(fv), true
}

// isLowerHex reports whether s is a non-empty run of lowercase hex digits.
func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ── UDP punch probes ────────────────────────────────────────────────────────

// A punch probe is a small datagram sent at a peer's candidate to open a NAT
// pinhole before the QUIC handshake: the peer's demultiplexed UDP socket tells
// a probe from a STUN message or a QUIC packet by its leading bytes. It is
// magic + one version byte + one kind byte + the one-time punch token that
// authorized the punch over the relay. Both the node (spray) and the caller
// (spray) speak it, so the codec lives here, not in either end.
const (
	// PunchMagic prefixes a UDP punch probe/pong. Its first byte must have its
	// two leading bits clear (00) — the same shape RFC 9443 reserves for
	// non-QUIC datagrams: rung 2 hands the raw UDP socket to quic.Transport,
	// whose native demux (ReadNonQUICPacket) routes only packets with
	// b[0]&0xc0 == 0 here (STUN and punch probes); everything else is QUIC.
	// Bytes 4..8 are also deliberately not STUN's 0x2112A442 magic cookie, so
	// a probe is never mistaken for a STUN message.
	PunchMagic = "\x00tunnpnc"
	// PunchVersion is the punch-probe wire version.
	PunchVersion = 1
	// PunchKindPing asks the peer to open / confirm the path.
	PunchKindPing byte = 'p'
	// PunchKindPong answers a ping; it is never itself answered.
	PunchKindPong byte = 'q'
	// MaxPunchToken bounds a token carried on a probe or in a PunchReq.
	MaxPunchToken = 256
)

// punchProbePrefixLen is the fixed part of a probe: magic + version + kind.
const punchProbePrefixLen = len(PunchMagic) + 2

// EncodePunchProbe builds a punch probe: magic, version, kind, token.
func EncodePunchProbe(kind byte, token string) []byte {
	b := make([]byte, 0, punchProbePrefixLen+len(token))
	b = append(b, PunchMagic...)
	b = append(b, PunchVersion, kind)
	return append(b, token...)
}

// IsPunchProbe reports whether b is a well-formed punch probe or pong.
func IsPunchProbe(b []byte) bool {
	return len(b) >= punchProbePrefixLen &&
		string(b[:len(PunchMagic)]) == PunchMagic &&
		b[len(PunchMagic)] == PunchVersion &&
		(b[len(PunchMagic)+1] == PunchKindPing || b[len(PunchMagic)+1] == PunchKindPong)
}

// PunchKind returns the kind byte of a well-formed probe.
func PunchKind(b []byte) byte { return b[len(PunchMagic)+1] }

// PunchToken returns the token of a well-formed probe.
func PunchToken(b []byte) string { return string(b[punchProbePrefixLen:]) }
