// Package webproto defines the browser protocol of relay.tunn.sh:
// the JSON messages on the relay's WebSockets, the device sign-in message,
// and the frames carried inside a web terminal's Noise session.
//
// It is the source of truth for web/app/src/proto; testdata/webproto holds
// vectors both sides check. It must stay dependency-free (standard library
// only): it is linked into the server, the tiny `tunn` client and tests.
package webproto

import (
	"encoding/binary"
	"errors"
	"io"
	"sync"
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

// RegionHeader is the response header the edge sets on GET /healthz to name
// the region it served from (--edge-region); it is absent when the edge has no
// region. It is the one thing `tunn netcheck` reads off the relay over the
// anycast path, so the header name lives here where the server and the tiny
// `tunn` client can share it.
const RegionHeader = "X-Edge-Region"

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
	TypePending   = "pending"   // relay → browser: pairing waits for the room {fingerprint}
	TypeWelcome   = "welcome"   // relay → browser: signed in {room, name}
	TypeRoom      = "room"      // relay → browser (control): full room snapshot
	TypeOpen      = "open"      // browser → relay (stream): {node}
	TypeReady     = "ready"     // relay → browser (stream): binary Noise bytes follow
	TypePush      = "push"      // client → room: {token, prefs}
	TypeHeartbeat = "heartbeat" // client → room: {watching, visible}
	TypeError     = "error"     // relay → browser: fatal {error, code}; the relay closes
)

// Done alert modes in AlertPrefs.Done.
const (
	DoneOff    = "off"
	DoneLong   = "long"
	DoneAlways = "always"
)

// AlertPrefs configures which agent transitions trigger an alert. Shared
// verbatim between connected-state alerts and offline push:
//
//	{"input":bool,"done":"off"|"long"|"always","permission":bool,"error":bool,"muted":["<tab id>"]}
type AlertPrefs struct {
	Input      bool     `json:"input"`
	Done       string   `json:"done"`
	Permission bool     `json:"permission"`
	Error      bool     `json:"error"`
	Muted      []string `json:"muted"`
}

// DefaultAlertPrefs returns the default alert preferences.
func DefaultAlertPrefs() AlertPrefs {
	return AlertPrefs{
		Input:      true,
		Done:       DoneLong,
		Permission: true,
		Error:      true,
		Muted:      []string{},
	}
}

// Normalize returns p with a valid Done mode (defaulting to DoneLong) and a
// non-nil Muted slice so JSON marshals [] rather than null.
func (p AlertPrefs) Normalize() AlertPrefs {
	switch p.Done {
	case DoneOff, DoneLong, DoneAlways:
	default:
		p.Done = DoneLong
	}
	if p.Muted == nil {
		p.Muted = []string{}
	}
	return p
}

// PushRegister is the client → room push registration payload:
//
//	{"token":"<APNs device token>","prefs":{"input":bool,"done":"off"|"long"|"always","permission":bool,"error":bool,"muted":["<tab id>"]}}
type PushRegister struct {
	Token string     `json:"token"`
	Prefs AlertPrefs `json:"prefs"`
}

// WatchingHeartbeat is the client → room liveness/visibility heartbeat, sent at
// most every 30 s:
//
//	{"watching":"<tab id>|null","visible":bool}
type WatchingHeartbeat struct {
	Watching *string `json:"watching"`
	Visible  bool    `json:"visible"`
}

// Error codes (Msg.Code) the page acts on.
const (
	CodeDenied      = "denied"      // unknown key / not a device / bad signature
	CodeRevoked     = "revoked"     // device removed while connected
	CodePairing     = "pairing"     // bad, expired or used pairing link, or the room said no
	CodeOffline     = "offline"     // node offline
	CodeOutdated    = "outdated"    // node's tunn client can't serve web terminals
	CodeBad         = "bad"         // malformed request
	CodeLimited     = "limited"     // rate limited
	CodeUnavailable = "unavailable" // the relay could not read its rooms (an outage): no answer about the key; retry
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

	// push (Token is shared with hello)
	Prefs *AlertPrefs `json:"prefs,omitempty"`

	// heartbeat
	Watching *string `json:"watching,omitempty"`
	Visible  *bool   `json:"visible,omitempty"`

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
	Uploads  string   `json:"uploads,omitempty"`  // absolute uploads root (<dataDir>/uploads)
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

	// FrameSFTP, sent first instead of FrameOpen, makes the stream a file
	// session: FrameData then carries SFTP (v3) both ways, served like
	// `sftp -J tunn.sh <node>` (home directory, the node user's rights). A
	// node from before it closes the stream. (9–12 were an upload protocol
	// for a day; 13 and 15 were a cwd / stats poll pair. Don't reuse them.)
	FrameSFTP = 8 // browser → node: empty

	// FrameExec, sent first instead of FrameOpen, runs one command: the
	// payload is the command line; FrameData then carries its stdout and
	// stderr, and FrameExit its exit code. A node from before it closes the
	// stream. It is what `ssh <node> <command>` runs, without a PTY.
	FrameExec = 14 // browser → node: command line

	// FrameExecMux, sent first instead of FrameOpen, makes the stream a
	// multiplexed exec session: many commands share it, each named by a u32
	// id, so the files panel reads git without a Noise handshake per command.
	// A node from before it closes the stream.
	FrameExecMux = 16 // browser → node: empty

	// FrameExecRun starts one command on an exec mux: id u32, then the
	// command line. Its output comes back as FrameExecData and ends with
	// FrameExecExit (same id).
	FrameExecRun = 17 // browser → node: id u32, command line

	// FrameExecData carries a command's stdout and stderr (id u32, bytes).
	FrameExecData = 18 // node → browser

	// FrameExecExit ends one command (id u32, exit code i32).
	FrameExecExit = 19 // node → browser

	// FrameExecCancel stops a command (id u32); its FrameExecExit follows.
	FrameExecCancel = 20 // browser → node

	// FrameMux, sent as the browser's very first frame, makes the session a
	// nested yamux session: FrameData then carries raw yamux bytes both ways,
	// so many logical streams share one Noise session. Each yamux stream is an
	// independent frame stream, opened with FrameOpen / FrameSFTP / FrameExec /
	// FrameExecMux. It is the only way in: a node that predates it drops the
	// session, and a client that omits it is dropped.
	FrameMux = 21 // browser → node: empty

	// FrameState asks a terminal for its whole state (browser → node, empty);
	// the answer is a UTF-8 TermState JSON object (node → browser):
	// {"cwd":…,"stats":{…},"muxer":…,"tabs":[…]}. It replaces the retired
	// cwd / stats poll pair (frame IDs 13 and 15). A node from before it stays
	// silent.
	FrameState = 22 // browser → node: empty; node → browser: TermState JSON

	// FrameTabAction drives the terminal's muxer tabs (browser → node, UTF-8
	// JSON): {"action":"select"|"new"|"close","id":…,"workspace":…}. The node
	// runs it and answers with one FrameState carrying the updated TermState.
	FrameTabAction = 23 // browser → node: tab action JSON

	// FramePush registers the client's offline push token and alert prefs
	// (client → node, UTF-8 PushRegister JSON).
	FramePush = 24 // client → node: PushRegister JSON

	// FrameHeartbeat reports which tab the client is watching and whether the
	// app is visible (client → node, UTF-8 WatchingHeartbeat JSON), sent at
	// most every 30 s.
	FrameHeartbeat = 25 // client → node: WatchingHeartbeat JSON
)

// FrameConn is a frame codec: the Noise session that carries the yamux
// transport, or one yamux stream inside it. Both the node (against a browser's
// stream) and a client (against a node's) implement and consume it.
type FrameConn interface {
	ReadFrame() (typ byte, payload []byte, err error)
	WriteFrame(typ byte, payload []byte) error
}

// ByteStream adapts a FrameConn to the raw byte stream a yamux session runs on
// (the io.ReadWriter yamux needs): FrameData carries the bytes both ways, pings
// are answered on the way.
type ByteStream struct {
	FC  FrameConn
	buf []byte
}

func (f *ByteStream) Read(p []byte) (int, error) {
	for len(f.buf) == 0 {
		typ, b, err := f.FC.ReadFrame()
		if err != nil {
			return 0, io.EOF // the far side went away
		}
		switch typ {
		case FrameData:
			f.buf = b
		case FramePing:
			_ = f.FC.WriteFrame(FramePong, nil)
		}
	}
	n := copy(p, f.buf)
	f.buf = f.buf[n:]
	return n, nil
}

func (f *ByteStream) Write(p []byte) (int, error) {
	for i := 0; i < len(p); i += MaxData {
		if err := f.FC.WriteFrame(FrameData, p[i:min(i+MaxData, len(p))]); err != nil {
			return i, err
		}
	}
	return len(p), nil
}

func (f *ByteStream) Close() error { return nil }

// StreamFrames is the frame codec of one yamux stream: a 2-byte big-endian
// length, the type byte, then the payload — the same shape as the Noise wire,
// without encryption. Writes are serialized, so many commands on one exec mux
// can answer at once.
type StreamFrames struct {
	RW  io.ReadWriter
	wmu sync.Mutex
}

func (s *StreamFrames) ReadFrame() (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(s.RW, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint16(hdr[:]))
	if n < 1 {
		return 0, nil, errors.New("webproto: empty frame")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(s.RW, b); err != nil {
		return 0, nil, err
	}
	return b[0], b[1:], nil
}

func (s *StreamFrames) WriteFrame(typ byte, payload []byte) error {
	if 1+len(payload) > MaxNoiseMsg {
		return errors.New("webproto: frame too large")
	}
	buf := make([]byte, 3+len(payload))
	binary.BigEndian.PutUint16(buf, uint16(1+len(payload)))
	buf[2] = typ
	copy(buf[3:], payload)
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, err := s.RW.Write(buf)
	return err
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

// EncodeExecRun is the payload of FrameExecRun: a u32 id, then the command.
func EncodeExecRun(id uint32, cmd string) []byte {
	b := make([]byte, 4+len(cmd))
	binary.BigEndian.PutUint32(b, id)
	copy(b[4:], cmd)
	return b
}

// DecodeExecRun parses a FrameExecRun payload.
func DecodeExecRun(b []byte) (uint32, string, error) {
	if len(b) < 4 {
		return 0, "", errors.New("bad exec run frame")
	}
	return binary.BigEndian.Uint32(b), string(b[4:]), nil
}

// EncodeExecID is the payload of FrameExecCancel.
func EncodeExecID(id uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, id)
	return b
}

// DecodeExecID parses a FrameExecCancel payload.
func DecodeExecID(b []byte) (uint32, error) {
	if len(b) != 4 {
		return 0, errors.New("bad exec id frame")
	}
	return binary.BigEndian.Uint32(b), nil
}

// EncodeExecData is the payload of FrameExecData: a u32 id, then bytes.
func EncodeExecData(id uint32, p []byte) []byte {
	b := make([]byte, 4+len(p))
	binary.BigEndian.PutUint32(b, id)
	copy(b[4:], p)
	return b
}

// DecodeExecData parses a FrameExecData payload.
func DecodeExecData(b []byte) (uint32, []byte, error) {
	if len(b) < 4 {
		return 0, nil, errors.New("bad exec data frame")
	}
	return binary.BigEndian.Uint32(b), b[4:], nil
}

// EncodeExecExit is the payload of FrameExecExit: a u32 id, then the code.
func EncodeExecExit(id uint32, code int) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b, id)
	binary.BigEndian.PutUint32(b[4:], uint32(int32(code)))
	return b
}

// DecodeExecExit parses a FrameExecExit payload.
func DecodeExecExit(b []byte) (uint32, int, error) {
	if len(b) != 8 {
		return 0, 0, errors.New("bad exec exit frame")
	}
	return binary.BigEndian.Uint32(b), int(int32(binary.BigEndian.Uint32(b[4:]))), nil
}
