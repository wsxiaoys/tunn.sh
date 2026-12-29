package muxer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"

	"github.com/coder/websocket"
)

const (
	rexSnapshotMagic     = "GHOSTSNP"
	rexSnapshotVersion   = 1
	rexSnapshotFinishTag = 6
	rexSnapshotMaxBytes  = 256 * 1024 * 1024

	rexAPCMaxBytes = 1024 * 1024
)

// rexHandshakeRejectedError reports a 0x82 rejection frame on /api/data.
type rexHandshakeRejectedError struct {
	Reason byte
}

func (e *rexHandshakeRejectedError) Error() string {
	return fmt.Sprintf("rex: data handshake rejected (reason 0x%02x)", e.Reason)
}

// rexEncodeDataHello builds the 17-byte binary HELLO frame for /api/data:
// [0x01] followed by the raw 16-byte ticket decoded from base64url-no-pad.
func rexEncodeDataHello(ticket string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		return nil, fmt.Errorf("rex: decode data ticket: %w", err)
	}
	if len(raw) != 16 {
		return nil, fmt.Errorf("rex: invalid data ticket length %d (want 16)", len(raw))
	}
	frame := make([]byte, 17)
	frame[0] = 0x01
	copy(frame[1:], raw)
	return frame, nil
}

// rexEncodeDataResume builds the 25-byte binary RESUME frame for /api/data:
// [0x02][16-byte resume token][8-byte little-endian bytesReceived].
func rexEncodeDataResume(token [16]byte, bytesReceived uint64) []byte {
	frame := make([]byte, 25)
	frame[0] = 0x02
	copy(frame[1:17], token[:])
	binary.LittleEndian.PutUint64(frame[17:25], bytesReceived)
	return frame
}

// rexParseDataWelcomeToken validates a binary WELCOME (or 0x82 REJECT) frame
// from /api/data and returns the 16-byte resume token at bytes[1:17] and the
// nonzero little-endian channel nonce at bytes[24:32].
func rexParseDataWelcomeToken(frame []byte) (token [16]byte, nonce uint64, err error) {
	if len(frame) >= 1 && frame[0] == 0x82 {
		var reason byte
		if len(frame) >= 2 {
			reason = frame[1]
		}
		return token, 0, &rexHandshakeRejectedError{Reason: reason}
	}
	if len(frame) != 32 || frame[0] != 0x81 {
		return token, 0, fmt.Errorf("rex: invalid data WELCOME (len=%d)", len(frame))
	}
	copy(token[:], frame[1:17])
	nonce = binary.LittleEndian.Uint64(frame[24:32])
	if nonce == 0 {
		return token, 0, errors.New("rex: invalid zero channel nonce")
	}
	return token, nonce, nil
}

// rexParseDataWelcome validates a binary WELCOME (or 0x82 REJECT) frame from
// /api/data and returns the nonzero little-endian channel nonce at bytes[24:32].
func rexParseDataWelcome(frame []byte) (uint64, error) {
	_, nonce, err := rexParseDataWelcomeToken(frame)
	return nonce, err
}

// rexDataHandshakeFull performs the binary HELLO/WELCOME handshake on /api/data.
func rexDataHandshakeFull(ctx context.Context, conn *websocket.Conn, ticket string) ([16]byte, uint64, error) {
	hello, err := rexEncodeDataHello(ticket)
	if err != nil {
		return [16]byte{}, 0, err
	}
	hsCtx, cancel := context.WithTimeout(ctx, rexDataTimeout)
	defer cancel()
	if err := conn.Write(hsCtx, websocket.MessageBinary, hello); err != nil {
		return [16]byte{}, 0, fmt.Errorf("rex: send data hello: %w", err)
	}
	typ, frame, err := conn.Read(hsCtx)
	if err != nil {
		return [16]byte{}, 0, fmt.Errorf("rex: read data welcome: %w", err)
	}
	if typ != websocket.MessageBinary {
		return [16]byte{}, 0, fmt.Errorf("rex: unexpected data welcome frame type %v", typ)
	}
	return rexParseDataWelcomeToken(frame)
}

type rexSnapshotPhase int

const (
	rexSnapEnvelope rexSnapshotPhase = iota
	rexSnapRecordHeader
	rexSnapRecordBody
	rexSnapDone
)

// rexSnapshotSkipper consumes the GHOSTSNP snapshot envelope at the start of a
// rex.data.terminal.v1 stream, skipping opaque records until FINISH (tag == 6)
// and retaining any trailing live VT bytes across message boundaries.
//
// Initial screen state is reconstructed separately via rexStream.Replay using
// rex's com.superlogical.terminal.format (format="vt") RPC; rexStream.AttachNotice
// supplies RexAttachNotice as a once-per-session fallback if formatting fails.
type rexSnapshotSkipper struct {
	buf       []byte
	phase     rexSnapshotPhase
	offset    int
	bodyEnd   int
	isFinish  bool
	totalRead int
}

// Done reports whether the FINISH record has been consumed.
func (s *rexSnapshotSkipper) Done() bool {
	return s.phase == rexSnapDone
}

// Push feeds incoming binary bytes from /api/data. While still inside the
// snapshot it returns (nil, false, nil). On completing the FINISH record it
// returns (trailing, true, nil), where trailing holds any live VT bytes that
// arrived in the same message after FINISH.
func (s *rexSnapshotSkipper) Push(incoming []byte) (trailing []byte, done bool, err error) {
	if s.phase == rexSnapDone {
		return incoming, true, nil
	}
	if len(incoming) > rexSnapshotMaxBytes-s.totalRead {
		return nil, false, errors.New("rex: snapshot exceeds 256 MiB")
	}
	s.totalRead += len(incoming)
	s.buf = append(s.buf, incoming...)

	for {
		switch s.phase {
		case rexSnapEnvelope:
			if len(s.buf) < 10 {
				return nil, false, nil
			}
			if string(s.buf[:8]) != rexSnapshotMagic || binary.LittleEndian.Uint16(s.buf[8:10]) != rexSnapshotVersion {
				return nil, false, errors.New("rex: unsupported GHOSTSNP snapshot envelope")
			}
			s.offset = 10
			s.phase = rexSnapRecordHeader
		case rexSnapRecordHeader:
			if len(s.buf) < s.offset+10 {
				return nil, false, nil
			}
			hdr := s.buf[s.offset : s.offset+10]
			tag := binary.LittleEndian.Uint16(hdr[0:2])
			payloadLen := binary.LittleEndian.Uint32(hdr[2:6])
			end := s.offset + 10 + int(payloadLen)
			if end < s.offset+10 || end > rexSnapshotMaxBytes {
				return nil, false, errors.New("rex: snapshot record exceeds limit")
			}
			s.bodyEnd = end
			s.isFinish = tag == rexSnapshotFinishTag
			s.phase = rexSnapRecordBody
		case rexSnapRecordBody:
			if len(s.buf) < s.bodyEnd {
				return nil, false, nil
			}
			if !s.isFinish {
				s.offset = s.bodyEnd
				s.phase = rexSnapRecordHeader
				continue
			}
			var rest []byte
			if s.bodyEnd < len(s.buf) {
				rest = make([]byte, len(s.buf)-s.bodyEnd)
				copy(rest, s.buf[s.bodyEnd:])
			}
			s.buf = nil
			s.phase = rexSnapDone
			return rest, true, nil
		}
	}
}

// rexAPCStripper removes Rex APC metadata records (`ESC _` ... `ESC \`) whose
// payload starts with this channel's nonce, invoking onAPC with the metadata
// JSON payload while passing all other VT bytes and unrelated APC sequences
// through unchanged across arbitrary chunk splits.
type rexAPCStripper struct {
	prefixes [][]byte
	onAPC    func(payload []byte)

	state int // 0 = normal, 1 = saw ESC in normal, 2 = in APC, 3 = saw ESC in APC
	buf   []byte
}

func newRexAPCStripper(nonce uint64) *rexAPCStripper {
	return newRexAPCStripperWithCallback(nonce, nil)
}

func newRexAPCStripperWithCallback(nonce uint64, onAPC func(payload []byte)) *rexAPCStripper {
	// Rex wraps terminal stream metadata (resize/theme/exit) in APC records of
	// the form `ESC _ rex1;<decimal_nonce>;<json> ESC \`. Also accept bare
	// decimal/hex nonce prefixes so any future minor framing variant is stripped.
	dec := strconv.FormatUint(nonce, 10)
	hexLower := fmt.Sprintf("%016x", nonce)
	prefixes := [][]byte{
		[]byte("rex1;" + dec),
		[]byte("rex:" + dec),
		[]byte(dec),
		[]byte(hexLower),
	}
	return &rexAPCStripper{prefixes: prefixes, onAPC: onAPC}
}

func (a *rexAPCStripper) matchNoncePayload(body []byte) ([]byte, bool) {
	for _, p := range a.prefixes {
		if bytes.HasPrefix(body, p) {
			// Require either exact match or a delimiter after the nonce.
			if len(body) == len(p) {
				return nil, true
			}
			switch body[len(p)] {
			case ':', ';', ' ', ',', '=', '\t', '|', '/':
				return body[len(p)+1:], true
			}
		}
	}
	return nil, false
}

// Feed processes incoming live VT bytes and returns the bytes to forward to the
// client terminal.
func (a *rexAPCStripper) Feed(in []byte) []byte {
	if len(in) == 0 {
		return nil
	}
	out := make([]byte, 0, len(in))
	for _, b := range in {
		switch a.state {
		case 0: // normal
			if b == 0x1b {
				a.state = 1
			} else {
				out = append(out, b)
			}
		case 1: // saw ESC in normal
			if b == '_' {
				a.buf = a.buf[:0]
				a.state = 2
			} else if b == 0x1b {
				out = append(out, 0x1b)
				// stay in state 1
			} else {
				out = append(out, 0x1b, b)
				a.state = 0
			}
		case 2: // inside APC body
			if b == 0x1b {
				a.state = 3
			} else if len(a.buf) >= rexAPCMaxBytes {
				// Exceeded metadata limit: pass through and return to normal.
				out = append(out, 0x1b, '_')
				out = append(out, a.buf...)
				out = append(out, b)
				a.buf = a.buf[:0]
				a.state = 0
			} else {
				a.buf = append(a.buf, b)
			}
		case 3: // saw ESC inside APC body
			if b == '\\' {
				// Complete APC: strip if it carries our channel nonce, else forward.
				if payload, matched := a.matchNoncePayload(a.buf); matched {
					if a.onAPC != nil && len(payload) > 0 {
						cp := append([]byte(nil), payload...)
						a.onAPC(cp)
					}
				} else {
					out = append(out, 0x1b, '_')
					out = append(out, a.buf...)
					out = append(out, 0x1b, '\\')
				}
				a.buf = a.buf[:0]
				a.state = 0
			} else if b == 0x1b {
				if len(a.buf) >= rexAPCMaxBytes {
					// Exceeded metadata limit: pass through both ESC bytes and return to normal.
					out = append(out, 0x1b, '_')
					out = append(out, a.buf...)
					out = append(out, 0x1b, 0x1b)
					a.buf = a.buf[:0]
					a.state = 0
				} else {
					a.buf = append(a.buf, 0x1b)
					// stay in state 3
				}
			} else {
				if len(a.buf)+2 > rexAPCMaxBytes {
					// Exceeded metadata limit: pass through and return to normal.
					out = append(out, 0x1b, '_')
					out = append(out, a.buf...)
					out = append(out, 0x1b, b)
					a.buf = a.buf[:0]
					a.state = 0
				} else {
					a.buf = append(a.buf, 0x1b, b)
					a.state = 2
				}
			}
		}
	}
	return out
}
