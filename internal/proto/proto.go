// Package proto defines the control messages exchanged between tunn.sh and a
// node over the node's outbound `tunn.sh` SSH subsystem.
//
// The subsystem channel carries a yamux session. The node opens the first
// stream (the control stream) and exchanges newline-delimited JSON messages
// on it. Every later stream is opened by tunn.sh, starts with a one-line JSON
// stream header naming its kind, and then carries one opaque, end-to-end
// encrypted session: an inner SSH connection (a `ssh -J` caller) or a Noise
// session from a paired browser (a web terminal, PLAN-M4 §6).
//
// This package must stay dependency-free: it is linked into the tiny static
// `tunn` client.
package proto

import (
	"bufio"
	"encoding/json"
	"errors"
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
	TypeCaps    = "caps"    // node → server, local apps changed (full replacement)
	TypeError   = "error"   // server → node, fatal; the server hangs up
)

// Msg is one control message. Fields are used depending on Type.
type Msg struct {
	Type string `json:"type"`

	// hello
	Version  int      `json:"version,omitempty"`
	HostKey  string   `json:"host_key,omitempty"` // node's inner SSH host key (authorized_keys format)
	Platform string   `json:"platform,omitempty"` // GOOS/GOARCH, e.g. "linux/amd64"
	Shell    string   `json:"shell,omitempty"`    // --shell command, "" = login shell (display only)
	Hostname string   `json:"hostname,omitempty"` // os.Hostname(), for automatic naming
	Streams  []string `json:"streams,omitempty"`  // stream kinds the node serves

	// hello, caps: local apps the node found (full list).
	Apps []App `json:"apps,omitempty"`

	// welcome
	Room      string `json:"room,omitempty"`
	Name      string `json:"name,omitempty"`
	Reachable bool   `json:"reachable,omitempty"` // other nodes may reach this one

	// welcome, keys: public keys (authorized_keys format) allowed to open an
	// inner SSH session on this node.
	AuthorizedKeys []string `json:"authorized_keys,omitempty"`

	// error
	Error string `json:"error,omitempty"`
}

// App is a local web app found on a node, reachable with `ssh -L` to
// 127.0.0.1:Port on that node.
type App struct {
	ID      string `json:"id"`                // "ovis"
	Port    int    `json:"port"`              // 7317
	Version string `json:"version,omitempty"` // "0.5.4"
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
