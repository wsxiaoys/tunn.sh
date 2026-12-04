// Package proto defines the control messages exchanged between tunn.sh and a
// node over the node's outbound `tunn.sh` SSH subsystem.
//
// The subsystem channel carries a yamux session. The node opens the first
// stream (the control stream) and exchanges newline-delimited JSON messages
// on it. Every later stream is opened by tunn.sh, starts with a one-line JSON
// stream header naming its kind, and then carries one opaque, end-to-end
// encrypted session (an inner SSH connection, punch/relay signaling, or a
// diagnostic session).
//
// This package must stay dependency-free: it is linked into the tiny static
// `tunn` client.
package proto

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Subsystem is the SSH subsystem name the `tunn` client requests.
const Subsystem = "tunn.sh"

// Version is the control protocol version.
const Version = 1

// RegionHeader is the response header the edge sets on GET /healthz to name
// the region it served from (--edge-region); it is absent when the edge has no
// region. It is the one thing `tunn netcheck` reads off the relay over the
// anycast path, so the header name lives here where the server and the tiny
// `tunn` client can share it.
const RegionHeader = "X-Edge-Region"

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
	// TypeAgents is a node → server full replacement snapshot of the coding
	// agents running in the node's muxer tabs (Msg.Seq, Msg.Agents), sent on
	// connect and whenever the snapshot changes. An old server ignores it.
	TypeAgents = "agents"
	TypeError  = "error" // server → node, fatal; the server hangs up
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

// Agent is one coding-agent tab reported by a node over the control stream
// (TypeAgents), persisted in Redis (tunn:node:<key>:agents), and surfaced under
// each online node in `info --json`. Msg (AgentStatus.Msg) is explicitly
// omitted: the relay carries only structured status metadata.
type Agent struct {
	Tab            string `json:"tab"`
	Title          string `json:"title,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	WorkspaceLabel string `json:"workspace_label,omitempty"`
	Harness        string `json:"harness,omitempty"`
	State          string `json:"state"`
	Kind           string `json:"kind,omitempty"`
	Since          string `json:"since,omitempty"`
}

// Agent sanitization bounds.
const (
	MaxAgentsPerNode   = 32
	MaxAgentFieldBytes = 120
)

// ValidAgentState reports whether s is one of the five contract agent states.
func ValidAgentState(s string) bool {
	switch s {
	case "idle", "working", "blocked", "done", "error":
		return true
	}
	return false
}

// ValidAgentKind reports whether kind is valid for state: empty is always
// valid; "permission", "question", and "auth" are valid only when state is
// "blocked".
func ValidAgentKind(state, kind string) bool {
	if kind == "" {
		return true
	}
	if state != "blocked" {
		return false
	}
	switch kind {
	case "permission", "question", "auth":
		return true
	}
	return false
}

// ValidAgentSince reports whether since is either empty or a valid RFC3339
// timestamp (within 64 bytes).
func ValidAgentSince(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 64 {
		return false
	}
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}

// SanitizeAgents validates and bounds a node's agent snapshot on the server:
// checks every agent's state, kind, and RFC3339 since BEFORE capping the list
// to MaxAgentsPerNode (32), then strips control bytes from and truncates
// tab/title/workspace/workspace_label/harness to MaxAgentFieldBytes (120 bytes,
// UTF-8 safe). If any entry has an invalid state, kind, or since, ok is false
// and the caller must drop the message.
func SanitizeAgents(in []Agent) ([]Agent, bool) {
	for _, a := range in {
		if !ValidAgentState(a.State) || !ValidAgentKind(a.State, a.Kind) || !ValidAgentSince(a.Since) {
			return nil, false
		}
	}
	n := len(in)
	if n > MaxAgentsPerNode {
		n = MaxAgentsPerNode
	}
	out := make([]Agent, 0, n)
	for _, a := range in[:n] {
		out = append(out, Agent{
			Tab:            cleanAgentField(a.Tab, MaxAgentFieldBytes),
			Title:          cleanAgentField(a.Title, MaxAgentFieldBytes),
			Workspace:      cleanAgentField(a.Workspace, MaxAgentFieldBytes),
			WorkspaceLabel: cleanAgentField(a.WorkspaceLabel, MaxAgentFieldBytes),
			Harness:        cleanAgentField(a.Harness, MaxAgentFieldBytes),
			State:          a.State,
			Kind:           a.Kind,
			Since:          a.Since,
		})
	}
	return out, true
}

// cleanAgentField strips control characters (C0, DEL, C1) from a node-reported
// agent field so a title or harness cannot forge lines or inject terminal
// escapes into the plain-text `info` output, then caps it to maxBytes without
// splitting a multi-byte UTF-8 rune. Printable text (including spaces and
// non-ASCII) is preserved.
func cleanAgentField(s string, maxBytes int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
	return truncateUTF8(s, maxBytes)
}

// truncateUTF8 caps s to at most maxBytes bytes without splitting a multi-byte
// UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// Walk back from maxBytes while on a UTF-8 continuation byte (10xxxxxx).
	i := maxBytes
	for i > 0 && (s[i]&0xc0) == 0x80 {
		i--
	}
	return s[:i]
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
	// NAT is the node's NAT classification for its direct socket, from the
	// internal/stun taxonomy ("cone", "symmetric", "udp-blocked",
	// "stun-timeout", "disabled", "unknown"), so the server and `info` can
	// say why a node cannot WAN-punch instead of only showing an empty srflx.
	// Additive and omitempty: an old node omits it (the server shows none)
	// and an old server ignores it.
	NAT string `json:"nat,omitempty"`
	// Uploads is the node's absolute uploads root (<dataDir>/uploads), so a
	// client that cannot see the node's environment (a browser or a phone)
	// knows where its uploads land. Empty when the node resolved no data dir.
	// Additive and omitempty: an old node omits it and an old server ignores
	// it.
	Uploads string `json:"uploads,omitempty"`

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

	// agents (node → server live agent snapshot)
	Seq    uint64  `json:"seq,omitempty"`
	Agents []Agent `json:"agents,omitempty"`

	// error
	Error string `json:"error,omitempty"`
}

// Stream kinds (the header of every server-opened stream).
//
// Retired stream kind: "web" (formerly StreamWeb, Noise IK browser sessions,
// which carried the retired browser frame numbers 1–24 including 22/23
// FrameState/FrameTabAction and 24 FrameCtrl). Do not reuse "web" or those
// frame numbers.
const (
	StreamSSH   = "ssh"   // inner SSH connection (ssh -J)
	StreamPunch = "punch" // punch signaling: one JSON line each way (PunchReq / PunchResp)
	// StreamSSHResume is an inner SSH connection spoken through the ET session-
	// resume engine. It carries the same bytes as StreamSSH, but the node routes
	// it straight to the resume manager instead of sniffing the first bytes for
	// the resume magic — so a resumed session works at any RTT (the old sniff
	// used a short timer that a high-latency link outpaced). A node advertises
	// it only when resume is enabled. The caller requests it with the
	// ResumeTargetPrefix marker on the relay's `ssh -W` target.
	StreamSSHResume = "ssh-resume"
	// StreamRelay is in-room peer-relay signaling: the server opens one to an
	// eligible relay node R (RelayControl Role "relay") and one to the target
	// node B (Role "target"), each carrying one JSON line and expecting one
	// back (RelayControlResp). A node advertises it in its hello only when its
	// direct listener is enabled and it did not opt out (--peer-relay=false).
	StreamRelay = "relay"
	// StreamDiag is an active diagnostic session: the server opens one to a
	// node and proxies the caller's bytes to it, and the node serves the
	// internal/diag protocol (echo pings and bounded bandwidth phases) on it —
	// no inner SSH session. It is served identically over the central relay
	// (this stream), a direct QUIC leg (DirectFlagDiag) and a peer-relay leg,
	// so one node handler gives uniform diagnostics on every route.
	StreamDiag = "diag"
)

// ResumeTargetPrefix marks a relayed `ssh -W` target whose node stream must be
// opened as StreamSSHResume: the caller writes it in front of the node name in
// the direct-tcpip DestAddr ("resume+tunn.sh+gpu"), and the relay strips it
// before resolving the node and opens the resume stream kind. Keep the relay a
// blind forwarder the same way a bare target does (it names the kind; the
// resume magic still stays end to end).
const ResumeTargetPrefix = "resume+"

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

// ── resolve ────────────────────────────────────────────────────────────────

// ResolveInfo is the one JSON line `resolve <name>` prints on the
// relay-authenticated path: a node's direct-link candidates and inner SSH host
// key (what `tunn dial` needs before it can punch) plus the diagnostic metadata
// `tunn ping` reports — the node's NAT classification and the served stream
// kinds, and the region of the edge holding the node's tunnel when one is known.
// Candidates is never null in the output, so a caller always parses a list; the
// remaining fields are omitempty so a caller can tell "absent" from "empty".
// Additive: an old caller ignores the new fields, and a single-edge mesh omits
// Region.
type ResolveInfo struct {
	Name       string      `json:"name"`
	Candidates []Candidate `json:"candidates"`
	HostKey    string      `json:"host_key,omitempty"`
	// NAT is the node's NAT classification (internal/stun taxonomy), so a
	// caller can tell why WAN punching is unavailable. Omitted when the node
	// reported none (an old node).
	NAT string `json:"nat,omitempty"`
	// Region is the region of the edge holding the node's tunnel ("" on a
	// local mesh or an edge given none).
	Region string `json:"region,omitempty"`
	// Streams are the stream kinds the node serves (e.g. "diag"), so a caller
	// can tell an old node from a current one without a wire break.
	Streams []string `json:"streams,omitempty"`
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
	// Resume is true when the node supports ET-style session resume (its
	// StreamSSH and direct-QUIC legs accept a resume-magic preface), so a
	// `tunn dial` caller may open its session through the resume engine and
	// survive a transport drop. Additive: an old node omits it (false) and an
	// old caller ignores it.
	Resume bool `json:"resume,omitempty"`
}

// maxPunchLine bounds one punch or relay signaling line.
const maxPunchLine = 8192

// WritePunchLine writes v as one JSON line.
func WritePunchLine(w io.Writer, v any) error { return writeLine(w, v) }

// ReadPunchLine reads one JSON line into v, bounded by maxPunchLine. Like
// ReadStreamHeader it reads byte by byte, so nothing after the line is
// consumed from r.
func ReadPunchLine(r io.Reader, v any) error { return readLine(r, v) }

// WriteRelayLine writes v as one JSON line (relay signaling uses the same
// bounded line framing as punch).
func WriteRelayLine(w io.Writer, v any) error { return writeLine(w, v) }

// ReadRelayLine reads one relay signaling line into v, bounded by maxPunchLine.
func ReadRelayLine(r io.Reader, v any) error { return readLine(r, v) }

// writeLine writes v as one JSON line, bounded by maxPunchLine.
func writeLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxPunchLine {
		return errors.New("signaling: line too long")
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// ReadRawLine reads one '\n'-terminated line from r without parsing it and
// without consuming anything after the line, bounded by maxPunchLine. Like
// ReadStreamHeader it reads byte by byte. The relay uses it to forward a
// signaling line blind: it must never parse the bytes it carries.
func ReadRawLine(r io.Reader) ([]byte, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		if b[0] == '\n' {
			return line, nil
		}
		if len(line) >= maxPunchLine {
			return nil, errors.New("signaling: line too long")
		}
		line = append(line, b[0])
	}
}

// readLine reads one JSON line into v, bounded by maxPunchLine. Like
// ReadStreamHeader it reads byte by byte, so nothing after the line is
// consumed from r.
func readLine(r io.Reader, v any) error {
	line, err := ReadRawLine(r)
	if err != nil {
		return err
	}
	return json.Unmarshal(line, v)
}

// ── in-room peer relay signaling ────────────────────────────────────────────

// Peer relay is a three-party control exchange over the relay-authenticated
// paths, all blind to the relay's data plane:
//
//   - Caller ↔ server (`ssh tunn.sh relay <target>`, a RelayReq and RelayResp
//     on the command session): the caller names its target and offers its own
//     candidates; the server answers with the in-room relays it picked, each
//     with its full candidates, its host key and a one-time token.
//   - Server → relay node R (a StreamRelay stream, RelayControl Role "relay"):
//     the two one-time tokens and both peers' candidates, so R can spray punch
//     probes and later splice the two callers onto each other.
//   - Server → target node B (a StreamRelay stream, RelayControl Role
//     "target"): R's host key and candidates and B's token, so B dials R.
//
// No line carries key material. The tokens only prove the pairing was
// authorized over the relay-authenticated path; R stays a blind forwarder and
// the inner SSH session stays end to end.

// RelayReq is the caller's line on a relay command session.
type RelayReq struct {
	// Candidates are the caller's own candidates (host + srflx), sanitized, so
	// the server can rank relays by proximity and R can spray its probes.
	Candidates []Candidate `json:"candidates,omitempty"`
	// Version is the relay protocol version the caller speaks; 0 = version 1.
	Version int `json:"version,omitempty"`
}

// RelayOffer is one picked in-room relay R: how the caller reaches it and the
// one-time token it presents to R.
type RelayOffer struct {
	Name       string      `json:"name"`
	HostKey    string      `json:"host_key,omitempty"`
	Candidates []Candidate `json:"candidates,omitempty"`
	Token      string      `json:"token"`
}

// RelayResp is the server's line on a relay command session.
type RelayResp struct {
	OK     bool         `json:"ok"`
	Error  string       `json:"error,omitempty"`
	Relays []RelayOffer `json:"relays,omitempty"`
}

// RelayControl is the server's line on a StreamRelay stream it opens to a
// node. Role is "relay" for R or "target" for B; the fields used depend on it.
type RelayControl struct {
	Role string `json:"role"`

	// Role "relay" (R): the two one-time tokens and both peers' candidates.
	TokenA     string      `json:"token_a,omitempty"`
	TokenB     string      `json:"token_b,omitempty"`
	PeerACands []Candidate `json:"peer_a_candidates,omitempty"`
	PeerBCands []Candidate `json:"peer_b_candidates,omitempty"`

	// Role "target" (B): R's host key and candidates, and B's token.
	RelayHostKey string      `json:"relay_host_key,omitempty"`
	RelayCands   []Candidate `json:"relay_candidates,omitempty"`
	Token        string      `json:"token,omitempty"` // tok_b
}

// RelayControlResp is the node's answer to a RelayControl: whether the pairing
// slot is armed (R) or the target accepted and started dialing R (B).
type RelayControlResp struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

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
