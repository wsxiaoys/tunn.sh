// Package resume implements a transport-agnostic, ET-style byte-stream session
// resume engine for tunn.sh.
//
// A tunn.sh session (an inner SSH connection to a node, or the web terminal's
// PTY stream) is a bidirectional byte stream that today dies with its transport:
// the node's dial-out yamux transport reconnects, but the session on top of it
// does not survive a lid-close or a Wi-Fi to 5G roam. This package keeps the
// session alive across transport drops: each side retains the bytes it has sent
// but not yet seen consumed by the peer, and on a reconnect it replays exactly
// the missing tail, so the inner SSH stream (with its strict sequence numbers
// and MAC) survives the gap with zero loss and zero duplication.
//
// It is deliberately stdlib-only and self-contained: the same package is linked
// into the node and into the tiny static `tunn` client (internal/x/link/dial holds the
// client side), and the wire format is fronted by a fixed 8-byte magic so a node
// can peek the first 8 bytes of an incoming stream and hand it here without a
// relay change.
//
// The design follows EternalTerminal's dual-buffer model with consumer
// acknowledgements and in-flight backpressure: each side retains every byte
// not yet acknowledged by the peer's recvOffset (via coalesced frameAck frames
// or the reattach handshake) and bounds unacknowledged in-flight bytes to
// MaxBackup (and total buffered bytes to DisconnectBuf when detached). This
// keeps s.out.start <= peer.recvOffset as a hard protocol invariant even over
// transports with 4-16+ MiB stream windows. Session authentication on reattach
// is a 1-RTT HMAC-SHA256 bound to a client-monotonic epoch and peer_recv_off,
// so the 32-byte session secret never crosses the wire on reattach (the relay
// forwards the bytes). A client may optionally send one leading PING frame
// before OPEN or REATTACH to probe end-to-end RTT without disturbing any live
// session.
package resume

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// Sizes of the fixed-length handshake fields.
const (
	// SidLen is the length of a session id: 16 random bytes.
	SidLen = 16
	// SecretLen is the length of a session secret: 32 random bytes.
	SecretLen = 32
	// HMACLen is the length of an HMAC-SHA256 tag.
	HMACLen = sha256.Size
	// openPayloadLen is the exact byte length of a frameOpen payload:
	// sid (16) || secret (32) || max_inflight (4).
	openPayloadLen = SidLen + SecretLen + 4
	// okPayloadLen is the exact byte length of a frameOK payload:
	// recv_off (8) || max_inflight (4).
	okPayloadLen = 8 + 4
	// ackPayloadLen is the exact byte length of a frameAck payload:
	// recv_off (8).
	ackPayloadLen = 8
	// reattachPayloadLen is the exact byte length of a frameReattach payload:
	// sid (16) || epoch (8) || peer_recv_off (8) || mac (32).
	reattachPayloadLen = SidLen + 8 + 8 + HMACLen
	// maxPreHandshakePingPayload bounds the payload of a leading framePing RTT
	// probe sent before OPEN or REATTACH.
	maxPreHandshakePingPayload = 64
)

// Version is the wire-protocol version. It follows the 8-byte magic.
const Version byte = 3

// Magic is the 8-byte prefix every resume stream starts with. It is chosen so a
// node can 8-byte peek an incoming stream and distinguish a resume stream from a
// bare `ssh` client (which starts "SSH-2.0-") or a Noise handshake, without the
// relay growing any awareness of this protocol.
var Magic = [8]byte{'t', 'u', 'n', 'n', 'r', 'e', 's', '!'}

// magicLen is len(Magic) + 1 for the version byte.
const magicLen = 9

// Frame types. The first byte of every frame is one of these; the next four are
// a big-endian length, then the payload.
const (
	frameOpen     byte = 1  // client -> server: sid || secret || max_inflight        (open a session)
	frameReattach byte = 2  // client -> server: sid || epoch || peer_recv_off || mac (resume a session)
	frameOK       byte = 5  // server -> client: recv_off || max_inflight             (accepted)
	frameInvalid  byte = 6  // server -> client: 1-byte reason                        (rejected)
	frameData     byte = 7  // either: opaque payload bytes
	framePing     byte = 8  // either: liveness / pre-handshake RTT probe
	framePong     byte = 9  // either: liveness / pre-handshake RTT reply
	frameClose    byte = 10 // either: graceful session close
	frameAck      byte = 11 // either: recv_off (8-byte big-endian monotonic consumer ack)
)

// Rejection reasons carried in a frameInvalid payload.
const (
	codeBadFrame   byte = 1 // malformed handshake frame
	codeUnknownSid byte = 2 // no such session
	codeAuthFail   byte = 3 // HMAC verification failed
	codeUnrecov    byte = 4 // peer offset predates our retained replay window
	codeFull       byte = 5 // session table full
	codeBusy       byte = 6 // too many concurrent handshakes
	codeClosed     byte = 7 // session already closed
)

// frameHeaderLen is the 5-byte frame header: 1-byte type + 4-byte big-endian length.
const frameHeaderLen = 5

// maxFramePayload bounds a single frame's payload so a malformed length cannot
// make us allocate without bound. Data is chunked well below this.
const maxFramePayload = 1 << 20

// maxDataChunk is the largest DATA payload the writer emits.
const maxDataChunk = 32 << 10

var (
	errBadMagic   = errors.New("resume: bad magic")
	errBadVersion = errors.New("resume: unsupported version")
	errBadFrame   = errors.New("resume: malformed handshake frame")
	errFrameSize  = errors.New("resume: frame too large")
)

// readMagic consumes and validates the fixed prefix.
func readMagic(r io.Reader) error {
	var b [magicLen]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return err
	}
	if b[0] != Magic[0] || b[1] != Magic[1] || b[2] != Magic[2] || b[3] != Magic[3] ||
		b[4] != Magic[4] || b[5] != Magic[5] || b[6] != Magic[6] || b[7] != Magic[7] {
		return errBadMagic
	}
	if b[8] != Version {
		return errBadVersion
	}
	return nil
}

// IsMagic reports whether b starts with the resume magic and version, i.e.
// whether this stream is for us. b may be shorter than the full prefix, in which
// case it is compared only up to len(b).
func IsMagic(b []byte) bool {
	n := len(b)
	if n == 0 {
		return false
	}
	if n >= len(Magic) {
		if [8]byte(b[:8]) != Magic {
			return false
		}
		return n < magicLen || b[8] == Version
	}
	for i := 0; i < n; i++ {
		if b[i] != Magic[i] {
			return false
		}
	}
	return true
}

// writeAll writes all of b to w, returning any write error or io.ErrShortWrite.
func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

// writeFrame writes one framed message in a single Write call.
func writeFrame(w io.Writer, typ byte, payload []byte) error {
	n := frameHeaderLen + len(payload)
	var stack [128]byte
	var buf []byte
	if n <= len(stack) {
		buf = stack[:n]
	} else {
		buf = make([]byte, n)
	}
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:frameHeaderLen], uint32(len(payload)))
	copy(buf[frameHeaderLen:], payload)
	return writeAll(w, buf)
}

// writeMagicAndFrame writes the fixed prefix (magic + version) and one framed
// message in a single Write call so handshake bytes coalesce into one packet.
func writeMagicAndFrame(w io.Writer, typ byte, payload []byte) error {
	n := magicLen + 5 + len(payload)
	var stack [128]byte
	var buf []byte
	if n <= len(stack) {
		buf = stack[:n]
	} else {
		buf = make([]byte, n)
	}
	copy(buf[:8], Magic[:])
	buf[8] = Version
	buf[magicLen] = typ
	binary.BigEndian.PutUint32(buf[magicLen+1:magicLen+5], uint32(len(payload)))
	copy(buf[magicLen+5:], payload)
	_, err := w.Write(buf)
	return err
}

// readFrame reads one framed message, allocating the payload.
func readFrame(r io.Reader) (typ byte, payload []byte, err error) {
	var hdr [5]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	typ = hdr[0]
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > maxFramePayload {
		return 0, nil, errFrameSize
	}
	if n > 0 {
		payload = make([]byte, n)
		if _, err = io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return typ, payload, nil
}

// readFrameInto reads one framed message, reusing buf for the 5-byte header
// and for payloads that fit within len(buf)-frameHeaderLen. The returned
// payload may alias buf and is only valid until the next call with the same
// buf. Oversized payloads (larger than len(buf)-frameHeaderLen, up to
// maxFramePayload) are read into a one-off allocation without growing buf.
func readFrameInto(r io.Reader, buf []byte) (typ byte, payload []byte, err error) {
	if len(buf) < frameHeaderLen {
		buf = make([]byte, frameHeaderLen+maxDataChunk)
	}
	if _, err = io.ReadFull(r, buf[:frameHeaderLen]); err != nil {
		return 0, nil, err
	}
	typ = buf[0]
	n := binary.BigEndian.Uint32(buf[1:frameHeaderLen])
	if n > maxFramePayload {
		return 0, nil, errFrameSize
	}
	if n == 0 {
		return typ, nil, nil
	}
	if int(n) <= len(buf)-frameHeaderLen {
		payload = buf[frameHeaderLen : frameHeaderLen+int(n)]
	} else {
		payload = make([]byte, n)
	}
	if _, err = io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return typ, payload, nil
}

const reattachMACDomain = "tunnres-reattach-v3"

// encodeOpenPayload encodes a frameOpen payload: sid || secret || max_inflight.
func encodeOpenPayload(sid SID, secret []byte, maxInflight int) []byte {
	pl := make([]byte, openPayloadLen)
	copy(pl[:SidLen], sid[:])
	copy(pl[SidLen:SidLen+SecretLen], secret)
	if maxInflight < 0 {
		maxInflight = 0
	}
	binary.BigEndian.PutUint32(pl[SidLen+SecretLen:], uint32(maxInflight))
	return pl
}

// encodeOKPayload encodes a frameOK payload: recv_off || max_inflight.
func encodeOKPayload(recvOff uint64, maxInflight int) [okPayloadLen]byte {
	var pl [okPayloadLen]byte
	binary.BigEndian.PutUint64(pl[:8], recvOff)
	if maxInflight < 0 {
		maxInflight = 0
	}
	binary.BigEndian.PutUint32(pl[8:], uint32(maxInflight))
	return pl
}

// reattachMAC computes the 1-RTT reattach authenticator:
// HMAC-SHA256(secret, "tunnres-reattach-v3" || sid || epoch || peer_recv_off).
// The secret is never sent on the wire on reattach; epoch is strictly monotonic
// per session to prevent replay.
func reattachMAC(secret, sid []byte, epoch, peerRecv uint64) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(reattachMACDomain))
	mac.Write(sid)
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], epoch)
	binary.BigEndian.PutUint64(b[8:], peerRecv)
	mac.Write(b[:])
	return mac.Sum(nil)
}

// SID is a 16-byte session id, usable as a map key.
type SID [SidLen]byte

// newSID returns a fresh random session id.
func newSID() (SID, error) {
	var s SID
	_, err := rand.Read(s[:])
	return s, err
}

// ParseSID parses a hex-encoded session id.
func ParseSID(s string) (SID, error) {
	var id SID
	b, err := hex.DecodeString(s)
	if err != nil {
		return id, err
	}
	if len(b) != SidLen {
		return id, fmt.Errorf("resume: session id must be %d bytes, got %d", SidLen, len(b))
	}
	copy(id[:], b)
	return id, nil
}

// newSecret returns a fresh random 32-byte session secret.
func newSecret() ([]byte, error) {
	s := make([]byte, SecretLen)
	_, err := rand.Read(s)
	return s, err
}

// String renders a SID in hex for logs.
func (s SID) String() string {
	return fmt.Sprintf("%x", s[:])
}
