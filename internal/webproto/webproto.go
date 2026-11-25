// Package webproto defines the browser protocol of relay.tunn.sh (PLAN-M4):
// the JSON messages on the relay's WebSockets, the device sign-in message,
// and the frames carried inside a web terminal's Noise session.
//
// It is the source of truth for web/src/proto; testdata/webproto holds
// vectors both sides check. It must stay dependency-free (standard library
// only): it is linked into the server, the tiny `tunn` client and tests.
package webproto

import (
	"encoding/binary"
	"errors"
)

// Version of the relay protocol.
const Version = 1

// WebSocket paths on relay.tunn.sh.
const (
	PathControl = "/v1/control" // sign-in or pairing, then live room state
	PathStream  = "/v1/stream"  // sign-in, open, then one Noise session
)

// SignInContext is the domain separator of the device sign-in signature.
const SignInContext = "tunn-relay-v1\x00"

// SignInMessage is what a device signs to prove its key on one WebSocket:
// SignInContext ‖ nonce ‖ origin ‖ 0x00 ‖ relay host. The origin is the
// page's Origin header; the host is the relay's own (the Host header), so a
// signature can't be replayed by another relay a link pointed the page at.
func SignInMessage(nonce []byte, origin, host string) []byte {
	m := make([]byte, 0, len(SignInContext)+len(nonce)+len(origin)+1+len(host))
	m = append(m, SignInContext...)
	m = append(m, nonce...)
	m = append(m, origin...)
	m = append(m, 0)
	return append(m, host...)
}

// NonceSize is the length of the sign-in challenge nonce.
const NonceSize = 32

// Message types on the relay WebSockets (JSON text messages).
const (
	TypeChallenge = "challenge" // relay → browser, first message: {nonce}
	TypeHello     = "hello"     // browser → relay: {key, sig, [token, label]}
	TypePending   = "pending"   // relay → browser: pairing waits for the admin {fingerprint}
	TypeWelcome   = "welcome"   // relay → browser: signed in {room, name}
	TypeRoom      = "room"      // relay → browser (control): full room snapshot
	TypeOpen      = "open"      // browser → relay (stream): {node}
	TypeReady     = "ready"     // relay → browser (stream): binary Noise bytes follow
	TypeError     = "error"     // relay → browser: fatal {error, code}; the relay closes
)

// Error codes (Msg.Code) the page acts on.
const (
	CodeDenied   = "denied"   // unknown key / not a device / bad signature
	CodeRevoked  = "revoked"  // device removed while connected
	CodePairing  = "pairing"  // bad, expired or used pairing link, or the admin said no
	CodeOffline  = "offline"  // node offline
	CodeOutdated = "outdated" // node's tunn client can't serve web terminals
	CodeBad      = "bad"      // malformed request
	CodeLimited  = "limited"  // rate limited
)

// Msg is one relay message. Fields are used depending on Type.
type Msg struct {
	Type string `json:"type"`

	// challenge
	Nonce []byte `json:"nonce,omitempty"` // base64 in JSON

	// hello: Key is the device's public key in authorized_keys form
	// ("ssh-ed25519 AAAA…"); Sig signs SignInMessage(nonce, origin).
	Key   string `json:"key,omitempty"`
	Sig   []byte `json:"sig,omitempty"`
	Token string `json:"token,omitempty"` // pairing secret from the link's #fragment
	Label string `json:"label,omitempty"` // suggested device name, e.g. "chrome-macos"

	// pending
	Fingerprint string `json:"fingerprint,omitempty"` // SHA256:… of Key

	// welcome, room
	Room string `json:"room,omitempty"`
	Name string `json:"name,omitempty"` // welcome: the device's member name

	// room
	Gen   uint64 `json:"gen,omitempty"`
	Me    *Me    `json:"me,omitempty"`
	Jump  string `json:"jump,omitempty"` // `ssh -J` host, e.g. "tunn.sh"
	Nodes []Node `json:"nodes,omitempty"`

	// open
	Node string `json:"node,omitempty"`

	// error
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"`
}

// Me is the signed-in device.
type Me struct {
	Name string `json:"name"`
}

// Node is one node in a room snapshot (metadata only).
type Node struct {
	Name     string   `json:"name"`
	Online   bool     `json:"online"`
	Platform string   `json:"platform,omitempty"`
	Shell    string   `json:"shell,omitempty"`    // --shell command ("" = login shell)
	HostKey  string   `json:"host_key,omitempty"` // Noise responder static (ssh-ed25519), pinned by the page
	Streams  []string `json:"streams,omitempty"`  // "web" = web terminals supported
}

// ── web terminal frames (inside Noise) ──────────────────────────────────────

// NoisePrologue binds every web terminal handshake to this protocol.
const NoisePrologue = "tunn-web-v1"

// MaxNoiseMsg is the largest Noise transport message (2-byte length prefix).
const MaxNoiseMsg = 65535

// MaxData is the largest data payload per frame.
const MaxData = 16 * 1024

// Frame types: the first plaintext byte of every Noise transport message.
const (
	FrameOpen   = 1 // browser → node: cols u16, rows u16; starts the shell
	FrameData   = 2 // both: terminal bytes
	FrameResize = 3 // browser → node: cols u16, rows u16
	FrameExit   = 4 // node → browser: exit code i32; then the node closes
	FramePing   = 5 // both: empty
	FramePong   = 6 // both: empty
	FrameError  = 7 // node → browser: UTF-8 message; then the node closes

	// File uploads (an image for an agent, say): the node saves the file and
	// answers with its path, which the page then pastes into the terminal.
	FrameFileStart = 8  // browser → node: id u32, size u64, name (UTF-8)
	FrameFileData  = 9  // browser → node: id u32, bytes
	FrameFileEnd   = 10 // browser → node: id u32
	FrameFileDone  = 11 // node → browser: id u32, saved path (UTF-8)
	FrameFileFail  = 12 // node → browser: id u32, message (UTF-8)
)

// MaxFile is the largest file a browser may upload.
const MaxFile = 64 << 20

// EncodeFileStart is the payload of FrameFileStart.
func EncodeFileStart(id uint32, size uint64, name string) []byte {
	b := make([]byte, 12, 12+len(name))
	binary.BigEndian.PutUint32(b, id)
	binary.BigEndian.PutUint64(b[4:], size)
	return append(b, name...)
}

// DecodeFileStart parses a FrameFileStart payload.
func DecodeFileStart(b []byte) (id uint32, size uint64, name string, err error) {
	if len(b) < 12 {
		return 0, 0, "", errors.New("bad file start frame")
	}
	return binary.BigEndian.Uint32(b), binary.BigEndian.Uint64(b[4:]), string(b[12:]), nil
}

// EncodeFileMsg is the payload of FrameFileData, FrameFileEnd, FrameFileDone
// and FrameFileFail: an upload id, then bytes.
func EncodeFileMsg(id uint32, p []byte) []byte {
	b := make([]byte, 4, 4+len(p))
	binary.BigEndian.PutUint32(b, id)
	return append(b, p...)
}

// DecodeFileMsg splits a FrameFileData / End / Done / Fail payload.
func DecodeFileMsg(b []byte) (uint32, []byte, error) {
	if len(b) < 4 {
		return 0, nil, errors.New("bad file frame")
	}
	return binary.BigEndian.Uint32(b), b[4:], nil
}

// Size is a terminal size.
type Size struct{ Cols, Rows uint16 }

// EncodeSize is the payload of FrameOpen / FrameResize.
func EncodeSize(s Size) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint16(b, s.Cols)
	binary.BigEndian.PutUint16(b[2:], s.Rows)
	return b
}

// DecodeSize parses a FrameOpen / FrameResize payload.
func DecodeSize(b []byte) (Size, error) {
	if len(b) != 4 {
		return Size{}, errors.New("bad size frame")
	}
	s := Size{binary.BigEndian.Uint16(b), binary.BigEndian.Uint16(b[2:])}
	if s.Cols == 0 || s.Rows == 0 {
		return Size{}, errors.New("bad size frame")
	}
	return s, nil
}

// EncodeExit is the payload of FrameExit.
func EncodeExit(code int) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(int32(code)))
	return b
}

// DecodeExit parses a FrameExit payload.
func DecodeExit(b []byte) (int, error) {
	if len(b) != 4 {
		return 0, errors.New("bad exit frame")
	}
	return int(int32(binary.BigEndian.Uint32(b))), nil
}
