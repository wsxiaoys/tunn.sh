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
	TypeError   = "error"   // server → node, fatal; the server hangs up
)

// Candidate is one way to reach a node directly, as the node reports it in
// its hello so that a `tunn`-installed caller can dial it without the relay.
// Type uses ICE naming: "host" today; "srflx" / "relay" later. Host is a
// literal IP address (never a name) and Port the listening socket's port, so a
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
	// Candidates are the node's direct-link host candidates (ip:port), for a
	// caller to reach it without the relay. Empty when the node reports none;
	// the server sanitizes them before storing. Additive: an old node omits it
	// and an old server ignores it.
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
	StreamSSH = "ssh" // inner SSH connection (ssh -J)
	StreamWeb = "web" // Noise IK session from a paired browser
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
