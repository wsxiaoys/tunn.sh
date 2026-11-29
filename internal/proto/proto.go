// Package proto defines the control messages exchanged between tunn.sh and a
// node over the node's outbound `tunn.sh` SSH subsystem.
//
// The subsystem channel carries a yamux session. The node opens the first
// stream (the control stream) and exchanges newline-delimited JSON messages
// on it. Every later stream is opened by tunn.sh, starts with a one-line JSON
// stream header naming its kind, and then carries one opaque, end-to-end
// encrypted session: an inner SSH connection (a `ssh -J` caller) or a Noise
// session from a paired browser (a web terminal).
//
// This package must stay dependency-free: it is linked into the tiny static
// `tunn` client.
package proto

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Subsystem is the SSH subsystem name the `tunn` client requests.
const Subsystem = "tunn.sh"

// Version is the control protocol version.
const Version = 1

// Message types.
const (
	TypeHello   = "hello"   // node → server, first message
	TypeWelcome = "welcome" // server → node, reply to hello
	TypeKeys    = "keys"    // server → node, authorized caller keys changed
	// TypeCandidates is a node → server live refresh of its direct-link
	// candidates (Msg.Candidates), sent on the control stream whenever its
	// host/srflx set changes, so a resolve and the shared lease stay current
	// without the node reconnecting. An old server ignores it.
	TypeCandidates = "candidates"
	TypeError      = "error" // server → node, fatal; the server hangs up
)

// Candidate is one way to reach a node directly, as the node reports it in
// its hello (and refreshes on a "candidates" control message) so that a
// `tunn`-installed caller can dial it without the relay. Type uses ICE naming:
// "host" (a local interface address) and "srflx" (a server-reflexive, i.e.
// STUN-discovered, public mapping); "relay" is a later rung. Host is a literal
// IP address (never a name) and Port the listening socket's port, so a
// candidate always names the ip:port a peer must reach.
type Candidate struct {
	Type string `json:"type"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

// Msg is one control message. Fields are used depending on Type.
type Msg struct {
	Type string `json:"type"`

	// hello
	Version  int      `json:"version,omitempty"`
	HostKey  string   `json:"host_key,omitempty"` // node's inner SSH host key (authorized_keys format)
	Platform string   `json:"platform,omitempty"` // GOOS/GOARCH, e.g. "linux/amd64"
	Shell    string   `json:"shell,omitempty"`    // --shell command, "" = login shell (display only)
	Streams  []string `json:"streams,omitempty"`  // stream kinds the node serves
	// Candidates are the node's direct-link candidates (ip:port), for a
	// caller to reach it without the relay. In a hello they are the node's
	// initial set; in a "candidates" control message they replace it. Empty
	// when the node reports none; the server sanitizes them before storing.
	// Additive: an old node omits it and an old server ignores it.
	Candidates []Candidate `json:"candidates,omitempty"`

	// welcome
	Room      string `json:"room,omitempty"`
	Name      string `json:"name,omitempty"`
	Reachable bool   `json:"reachable,omitempty"` // other nodes may reach this one
	// Build is the sha256 of the tunn client the server serves for this
	// node's platform, so the node can replace itself when the server
	// publishes a newer build. "" when the server has none for the platform.
	Build string `json:"build,omitempty"`
	// Skill is the room's agent skill (markdown), which the node installs on
	// every connect (M12). The server is its single source of truth.
	Skill string `json:"skill,omitempty"`

	// welcome, keys: public keys (authorized_keys format) allowed to open an
	// inner SSH session on this node.
	AuthorizedKeys []string `json:"authorized_keys,omitempty"`

	// error
	Error string `json:"error,omitempty"`
}

// Stream kinds (the header of every server-opened stream).
const (
	StreamSSH   = "ssh"   // inner SSH connection (ssh -J)
	StreamWeb   = "web"   // Noise IK session from a paired browser
	StreamPunch = "punch" // punch signaling: one JSON line each way (PunchReq / PunchResp)
)

// StreamHeader is the first line of a server-opened stream.
type StreamHeader struct {
	Kind string `json:"kind"`
}

// maxHeader bounds the stream header line.
const maxHeader = 256

// WriteStreamHeader writes the header line for kind.
func WriteStreamHeader(w io.Writer, kind string) error {
	b, err := json.Marshal(StreamHeader{Kind: kind})
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// ReadStreamHeader reads the header line byte by byte, so nothing after it
// is consumed from r.
func ReadStreamHeader(r io.Reader) (StreamHeader, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(r, b); err != nil {
			return StreamHeader{}, err
		}
		if b[0] == '\n' {
			break
		}
		if len(line) >= maxHeader {
			return StreamHeader{}, errors.New("stream header too long")
		}
		line = append(line, b[0])
	}
	var h StreamHeader
	if err := json.Unmarshal(line, &h); err != nil {
		return StreamHeader{}, err
	}
	return h, nil
}

// ── punch signaling ────────────────────────────────────────────────────────

// A punch stream (StreamPunch) is the relay-authenticated signaling channel
// between a `tunn dial` caller and a node: one JSON line each way. The caller
// sends a PunchReq (a one-time token plus its own candidates) and the node
// answers a PunchResp (ok/error, its host key, and its current candidates).
//
// Neither line carries key material. The token only proves the punch was
// authorized over the relay-authenticated path, the caller's final auth stays
// the inner SSH session, and the node's host key is for pinning the node's
// QUIC certificate on the direct leg. The relay never parses these lines — it
// proxies the stream's bytes (internal/server's punch command) — so the
// signaling stays end to end.

// PunchReq is the caller's line on a punch stream.
type PunchReq struct {
	// Token is a one-time, unpredictable punch token (16–32 random bytes,
	// base64 or hex), exchanged over the relay so the node can require it on
	// the UDP probes and the QUIC session it accepts.
	Token string `json:"token"`
	// Candidates are the caller's own candidates (its srflx mapping and any
	// host candidates), sanitized, so the node can spray its probes at them.
	Candidates []Candidate `json:"candidates,omitempty"`
	// Version is the punch protocol version the caller speaks; 0 = version 1.
	Version int `json:"version,omitempty"`
}

// PunchResp is the node's line on a punch stream.
type PunchResp struct {
	// OK is true when the node accepted the punch and will listen for it.
	OK bool `json:"ok"`
	// Error is the reason when OK is false.
	Error string `json:"error,omitempty"`
	// HostKey is the node's inner SSH host key (authorized_keys format), for
	// the caller to pin the node's QUIC certificate.
	HostKey string `json:"host_key,omitempty"`
	// Candidates are the node's current candidates (host + srflx), so the
	// caller can spray its probes back.
	Candidates []Candidate `json:"candidates,omitempty"`
}

// maxPunchLine bounds one punch signaling line.
const maxPunchLine = 8192

// WritePunchLine writes v as one JSON line.
func WritePunchLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxPunchLine {
		return errors.New("punch: line too long")
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// ReadPunchLine reads one JSON line into v, bounded by maxPunchLine. Like
// ReadStreamHeader it reads byte by byte, so nothing after the line is
// consumed from r.
func ReadPunchLine(r io.Reader, v any) error {
	var line []byte
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(r, b); err != nil {
			return err
		}
		if b[0] == '\n' {
			break
		}
		if len(line) >= maxPunchLine {
			return errors.New("punch: line too long")
		}
		line = append(line, b[0])
	}
	return json.Unmarshal(line, v)
}

// ── direct-link preface ────────────────────────────────────────────────────

// A direct link (caller → node, bypassing the relay) opens with this fixed
// handshake before any inner-SSH byte, so the same preface frames rung 1 (TCP)
// and a later rung 2 (QUIC, where SSH rides inside a QUIC stream and there is
// no transport-level banner to key a "hit" on). The caller writes the hello
// (magic + version) and the node answers with the ack (the same bytes today);
// the version byte is what lets a rung-1 and a rung-2 endpoint tell each other
// apart, and what rung 2 extends in place with link auth.
const (
	// DirectMagic prefixes every direct-link preface, in both directions. It is
	// long enough that a stray service on a candidate's port is not mistaken
	// for a tunn node.
	DirectMagic = "tunndir!"
	// DirectVersion is the direct-link preface version this build speaks.
	DirectVersion = 1
)

// ErrDirectPreface is the error for a malformed, mismatched or unsupported
// direct-link preface.
var ErrDirectPreface = errors.New("direct: bad preface")

// WriteDirectHello writes the caller's direct-link preface: the magic followed
// by one version byte.
func WriteDirectHello(w io.Writer, version int) error { return writeDirectFrame(w, version) }

// ReadDirectHello reads and validates a caller's direct-link preface and
// returns its version. A wrong magic or an unsupported version is
// ErrDirectPreface; a short read is io.ErrUnexpectedEOF (io.EOF when nothing
// arrived), so a caller can tell "not a tunn node" from "gone".
func ReadDirectHello(r io.Reader) (int, error) { return readDirectFrame(r) }

// WriteDirectAck writes the node's answer to a direct-link preface. Today it
// is the same magic + version shape as the hello; rung 2 grows it with link
// auth, which is why the two directions have their own names now.
func WriteDirectAck(w io.Writer, version int) error { return writeDirectFrame(w, version) }

// ReadDirectAck reads and validates a node's direct-link ack.
func ReadDirectAck(r io.Reader) (int, error) { return readDirectFrame(r) }

func writeDirectFrame(w io.Writer, version int) error {
	b := make([]byte, len(DirectMagic)+1)
	copy(b, DirectMagic)
	b[len(DirectMagic)] = byte(version)
	_, err := w.Write(b)
	return err
}

func readDirectFrame(r io.Reader) (int, error) {
	b := make([]byte, len(DirectMagic)+1)
	if _, err := io.ReadFull(r, b); err != nil {
		return 0, err
	}
	if string(b[:len(DirectMagic)]) != DirectMagic {
		return 0, ErrDirectPreface
	}
	v := int(b[len(DirectMagic)])
	if v != DirectVersion {
		return 0, fmt.Errorf("%w: unsupported version %d", ErrDirectPreface, v)
	}
	return v, nil
}

// ── direct-link preface, rung 2 (QUIC) ──────────────────────────────────────

// DirectVersion2 is the rung-2 direct-link preface version. Rung 2 carries the
// link over QUIC, so the preface rides the first QUIC stream, in front of the
// inner SSH bytes. It extends the rung-1 preface (magic + version byte) with a
// one-time punch token: DirectMagic + version(2) + a 2-byte big-endian token
// length + the token. The token is empty for a LAN dial that did not punch, so
// the framing is the same on both paths; the node admits the stream only when
// the token is one it just handed the caller over the relay (StreamPunch).
const DirectVersion2 = 2

// MaxDirectToken bounds the punch token a rung-2 preface may carry (the tokens
// are 16–32 random bytes; the cap is generous, but finite).
const MaxDirectToken = 128

// WriteDirectHello2 writes the caller's rung-2 direct-link preface: the magic,
// version 2, and the token (length-prefixed so an empty token is unambiguous).
func WriteDirectHello2(w io.Writer, token string) error {
	if len(token) > MaxDirectToken {
		return fmt.Errorf("%w: token too long", ErrDirectPreface)
	}
	b := make([]byte, 0, len(DirectMagic)+3+len(token))
	b = append(b, DirectMagic...)
	b = append(b, DirectVersion2, byte(len(token)>>8), byte(len(token)))
	b = append(b, token...)
	_, err := w.Write(b)
	return err
}

// ReadDirectHello2 reads and validates a rung-2 direct-link preface, returning
// its token. A wrong magic, an unsupported version, or an over-long token is
// ErrDirectPreface.
func ReadDirectHello2(r io.Reader) (string, error) {
	var hdr [len(DirectMagic) + 3]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return "", err
	}
	if string(hdr[:len(DirectMagic)]) != DirectMagic {
		return "", ErrDirectPreface
	}
	if v := int(hdr[len(DirectMagic)]); v != DirectVersion2 {
		return "", fmt.Errorf("%w: unsupported version %d", ErrDirectPreface, v)
	}
	n := int(hdr[len(DirectMagic)+1])<<8 | int(hdr[len(DirectMagic)+2])
	if n > MaxDirectToken {
		return "", fmt.Errorf("%w: token too long", ErrDirectPreface)
	}
	if n == 0 {
		return "", nil
	}
	tok := make([]byte, n)
	if _, err := io.ReadFull(r, tok); err != nil {
		return "", err
	}
	return string(tok), nil
}

// WriteDirectAck2 writes the node's answer to a rung-2 direct-link preface:
// the magic and version 2, no token.
func WriteDirectAck2(w io.Writer) error {
	_, err := w.Write(append([]byte(DirectMagic), DirectVersion2))
	return err
}

// ReadDirectAck2 reads and validates a node's rung-2 direct-link ack.
func ReadDirectAck2(r io.Reader) error {
	b := make([]byte, len(DirectMagic)+1)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	if string(b[:len(DirectMagic)]) != DirectMagic {
		return ErrDirectPreface
	}
	if v := int(b[len(DirectMagic)]); v != DirectVersion2 {
		return fmt.Errorf("%w: unsupported version %d", ErrDirectPreface, v)
	}
	return nil
}

// Conn reads and writes control messages. Send is safe for concurrent use.
type Conn struct {
	r   *bufio.Reader
	mu  sync.Mutex
	enc *json.Encoder
	c   io.Closer
}

// NewConn wraps a control stream.
func NewConn(rwc io.ReadWriteCloser) *Conn {
	return &Conn{r: bufio.NewReader(rwc), enc: json.NewEncoder(rwc), c: rwc}
}

// Send writes one message.
func (c *Conn) Send(m Msg) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.enc.Encode(m)
}

// Recv reads one message.
func (c *Conn) Recv() (Msg, error) {
	line, err := c.r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return Msg{}, err
	}
	var m Msg
	if err := json.Unmarshal(line, &m); err != nil {
		return Msg{}, err
	}
	return m, nil
}

// Close closes the underlying stream.
func (c *Conn) Close() error { return c.c.Close() }
