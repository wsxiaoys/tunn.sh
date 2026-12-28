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
	"encoding/json"
	"errors"
	"io"
	"sync"

	"tunn.sh/internal/x/link"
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

// Captive-portal probe headers exchanged on GET /generate_204: the client sends
// a random nonce in PortalChallengeHeader and the edge echoes it back in
// PortalResponseHeader so a spoofing middlebox returning a bare 204 is caught.
const (
	PortalChallengeHeader = "X-Tunn-Challenge"
	PortalResponseHeader  = "X-Tunn-Response"
)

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
	// agents running in the node's muxer tabs (Msg.Seq, Msg.Blob), sealed end
	// to end for authorized recipients and sent on connect, recipient change,
	// and whenever the snapshot changes. An old server ignores it.
	TypeAgents = "agents"
	// TypeAlert is a node → server one-shot, end-to-end encrypted and
	// host-signed agent alert (Msg.Alert). Node → server only; an old server
	// ignores an unknown type.
	TypeAlert = "alert"
	// TypeAlertDismiss is a node → server one-shot host-signed dismissal of a
	// previously emitted alert (Msg.Dismiss). Node → server only; an old server
	// ignores an unknown type.
	TypeAlertDismiss = "alert_dismiss"
	// TypeNote is a node → server live replacement of the node's short
	// description parsed from ~/.config/tunn.sh/NOTES.md frontmatter (Msg.Note).
	// An empty Note clears the node's description. An old server ignores it.
	TypeNote = "note"
	// TypeRotateKey is a node → server proof-of-possession request to rotate
	// the node's room-member key to Msg.NewKey (signed over RotateKeyTranscript
	// using the per-connection RotateChallenge from TypeWelcome).
	TypeRotateKey = "rotate_key"
	// TypeRotateKeyAck is the server → node reply to TypeRotateKey carrying
	// OK / Error plus the node's IsDevice, Restricted, and NodeName metadata.
	TypeRotateKeyAck = "rotate_key_ack"
	TypeError        = "error" // server → node, fatal; the server hangs up
)

// RotateKeyDomain is the domain-separation prefix for TypeRotateKey
// proof-of-possession signatures.
const RotateKeyDomain = "tunn.sh/node-rotate-key/v1"

// RotateKeyTranscript returns the canonical domain-separated transcript signed
// by newKey's private key to prove possession during TypeRotateKey. Both
// oldKey and newKey must be normalized authorized_keys strings ("type base64",
// no comment or trailing newline).
func RotateKeyTranscript(roomID, oldKey, newKey, challenge string) []byte {
	return []byte(RotateKeyDomain + "\n" + roomID + "\n" + oldKey + "\n" + newKey + "\n" + challenge)
}

// AgentsBlob is an end-to-end encrypted and host-signed agent snapshot carried
// in TypeAgents and `info --json`. The edge relays and stores it without
// reading or validating its contents.
type AgentsBlob struct {
	CT   string            `json:"ct"`
	Sig  string            `json:"sig"`
	Keys map[string]string `json:"keys"`
}

// AlertEnvelope is an end-to-end encrypted, host-signed one-shot alert carried
// in TypeAlert. It mirrors AgentsBlob: the edge relays it without reading it.
type AlertEnvelope struct {
	ID   string            `json:"id"`   // opaque dedup/collapse ID, <= 64 bytes
	CT   string            `json:"ct"`   // base64(nonce || chacha20poly1305(plaintext))
	Sig  string            `json:"sig"`  // base64(ed25519.Sign(hostPriv, "tunn-alert-v1:"+roomID+":"+id+":"+ct))
	Keys map[string]string `json:"keys"` // recipientFP -> base64(ephX25519Pub || nonce || chacha20poly1305(dek))
}

// AlertDismiss is a host-signed dismissal for a previously emitted
// AlertEnvelope. It carries only the opaque alert ID and host signature so
// the relay and APNs never see any tab, cwd, command, or message plaintext.
type AlertDismiss struct {
	ID  string `json:"id"`  // opaque AlertEnvelope.ID, <= MaxAlertIDBytes
	Sig string `json:"sig"` // base64(ed25519.Sign(hostPriv, "tunn-alert-dismiss-v1:"+roomID+":"+id))
}

// ClientBuild identifies the client build a node is RUNNING. Sent in the hello only;
// additive and omitempty, like Candidates and NAT: an old server ignores it, an old
// node omits it.
type ClientBuild struct {
	Version string `json:"version,omitempty"` // release semver; "" = untagged build
	Commit  string `json:"commit,omitempty"`  // buildinfo revision, e.g. "9bc0aad12083"
	SHA256  string `json:"sha256,omitempty"`  // sha256 of the running binary
}

// Clone returns a shallow copy of c, or nil when c is nil.
func (c *ClientBuild) Clone() *ClientBuild {
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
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
	Candidates []link.Candidate `json:"candidates,omitempty"`
	// NAT is the node's NAT classification for its direct socket, from the
	// internal/x/stun taxonomy ("cone", "symmetric", "udp-blocked",
	// "stun-timeout", "disabled", "unknown"), so the server and `info` can
	// say why a node cannot WAN-punch instead of only showing an empty srflx.
	// Additive and omitempty: an old node omits it (the server shows none)
	// and an old server ignores it.
	NAT string `json:"nat,omitempty"`
	// Client identifies the client build the node is running. Sent in the hello
	// only; additive and omitempty so an old server ignores it and an old node
	// omits it.
	Client *ClientBuild `json:"client,omitempty"`
	// Note is the node's short single-line description parsed from its local
	// ~/.config/tunn.sh/NOTES.md YAML frontmatter (`description:`). Sent in
	// TypeHello on connect and in TypeNote on live updates ("" clears it).
	Note string `json:"note,omitempty"`

	// welcome
	Room string `json:"room,omitempty"`
	Name string `json:"name,omitempty"`
	// NodeKey is the normalized authorized_keys public key the node authenticated
	// with on this connection. Additive and omitempty: an old node ignores it and
	// an old server omits it. Needed by nodes computing RotateKeyTranscript
	// without inspecting OpenSSH's negotiated identity.
	NodeKey string `json:"node_key,omitempty"`
	// Build is the sha256 of the tunn client the server serves for this
	// node's platform, so the node can replace itself when the server
	// publishes a newer build. "" when the server has none for the platform.
	Build string `json:"build,omitempty"`
	// DownloadURL is the HTTPS URL for downloading the client binary matching
	// Build (e.g. a GitHub Release asset). "" when the server serves binaries
	// over SSH download instead (local dev/tests).
	DownloadURL string `json:"download_url,omitempty"`
	// SignalStream is true when the server accepts client-initiated
	// StreamSignal yamux streams on this node's tunnel (non-restricted nodes
	// only). Additive and omitempty: an old server omits it.
	SignalStream bool `json:"signal_stream,omitempty"`
	// RotateChallenge is a per-connection random nonce advertised by servers
	// that support TypeRotateKey proof-of-possession key rotation. Additive
	// and omitempty: an old node ignores it and an old server omits it.
	RotateChallenge string `json:"rotate_challenge,omitempty"`

	// welcome, keys: public keys (authorized_keys format) allowed to open an
	// inner SSH session on this node.
	AuthorizedKeys []string `json:"authorized_keys,omitempty"`
	// LiveCounts is true when at least one paired app in the room has opted
	// into Live Activity / Live Status summaries, instructing the node to
	// attach desensitized AgentCounts on TypeAgents.
	LiveCounts bool `json:"live_counts,omitempty"`
	// SelfRestricted reports the receiving node's own Restricted state in
	// TypeWelcome and TypeKeys so persistent host_ed25519 daemons can keep
	// ~/.ssh/config.d/tunn.conf in sync live when Restricted is toggled.
	// Pointer so old servers omitting it are distinguishable from explicit false.
	SelfRestricted *bool `json:"self_restricted,omitempty"`
	// SelfIsDevice reports whether the receiving node's authenticated key is
	// also a registered room Device in TypeWelcome and TypeKeys.
	SelfIsDevice *bool `json:"self_is_device,omitempty"`

	// agents (node → server live sealed agent snapshot and one-shot alerts)
	Seq     uint64         `json:"seq,omitempty"`
	Blob    *AgentsBlob    `json:"blob,omitempty"`
	Counts  *AgentCounts   `json:"counts,omitempty"`
	Alert   *AlertEnvelope `json:"alert,omitempty"`
	Dismiss *AlertDismiss  `json:"dismiss,omitempty"`

	// rotate_key (node → server)
	NewKey    string `json:"new_key,omitempty"`
	Sig       string `json:"sig,omitempty"`
	Challenge string `json:"challenge,omitempty"`

	// rotate_key_ack (server → node)
	OK         bool   `json:"ok,omitempty"`
	IsDevice   bool   `json:"is_device,omitempty"`
	Restricted bool   `json:"restricted,omitempty"`
	NodeName   string `json:"node_name,omitempty"`

	// error (and rotate_key_ack failure reason)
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
	// StreamRelay is peer-relay and AMP relay signaling: the server opens one
	// to an eligible in-room relay node R (RelayControl Role "relay") and one
	// to the target node B (Role "target"), each carrying one JSON line and
	// expecting one back (RelayControlResp). Advertising StreamRelay in hello
	// means the node is willing to serve as an in-room peer relay R (and exit
	// node) and is omitted when its direct listener is disabled or it opts out
	// (--peer-relay=false). Every node advertising StreamPunch still accepts
	// StreamRelay with Role "target" so callers can reach it via AMP or an
	// in-room peer relay.
	StreamRelay = "relay"
	// StreamDiag is an active diagnostic session: the server opens one to a
	// node and proxies the caller's bytes to it, and the node serves the
	// internal/diag protocol (echo pings and bounded bandwidth phases) on it —
	// no inner SSH session. It is served identically over the central relay
	// (this stream), a direct QUIC leg (DirectFlagDiag) and a peer-relay leg,
	// so one node handler gives uniform diagnostics on every route.
	StreamDiag = "diag"
	// StreamSignal is a client-initiated multiplexed signaling stream over the
	// node's existing yamux uplink: the node opens the stream, writes a
	// StreamHeader{Kind: StreamSignal} line, and then speaks the same NDJSON
	// SignalReq / SignalResp protocol as `ssh -T <relay> signal`. Accepted
	// only for non-restricted nodes when the server advertised SignalStream in
	// TypeWelcome.
	StreamSignal = "signal"
)

// ResumeTargetPrefix marks a relayed `ssh -W` target whose node stream must be
// opened as StreamSSHResume: the caller writes it in front of the node name in
// the direct-tcpip DestAddr ("resume+gpu.tunn"), and the relay strips it
// before resolving the node and opens the resume stream kind. Keep the relay a
// blind forwarder the same way a bare target does (it names the kind; the
// resume magic still stays end to end).
const ResumeTargetPrefix = "resume+"

// StreamHeader is the first line of a non-control yamux stream.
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

// maxPunchLine bounds one punch or relay signaling line.
const maxPunchLine = 8192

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
// without consuming anything after the line, bounded by maxPunchLine. When r
// is a *bufio.Reader it uses ReadSlice('\n') to avoid 1-byte Read calls while
// returning an independent copy; otherwise it reads byte by byte so nothing
// after the line is consumed from r. The relay uses it to forward a signaling
// line blind: it must never parse the bytes it carries.
func ReadRawLine(r io.Reader) ([]byte, error) {
	if br, ok := r.(*bufio.Reader); ok {
		var line []byte
		for {
			frag, err := br.ReadSlice('\n')
			if err == nil {
				frag = frag[:len(frag)-1]
				if len(line)+len(frag) > maxPunchLine {
					return nil, errors.New("signaling: line too long")
				}
				if len(line) == 0 {
					if len(frag) == 0 {
						return nil, nil
					}
					out := make([]byte, len(frag))
					copy(out, frag)
					return out, nil
				}
				return append(line, frag...), nil
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				if len(line)+len(frag) > maxPunchLine {
					return nil, errors.New("signaling: line too long")
				}
				line = append(line, frag...)
				continue
			}
			if len(line)+len(frag) > maxPunchLine {
				return nil, errors.New("signaling: line too long")
			}
			return nil, err
		}
	}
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

// maxControlLine bounds one control-stream JSON line read by Conn.Recv. It is
// generous enough for large TypeWelcome/TypeKeys AuthorizedKeys lists and
// oversized TypeAgents envelopes (which the mesh soft-drops past
// MaxAgentsBlobBytes) while preventing unbounded memory growth from a hostile
// peer sending a line without '\n'.
const maxControlLine = 512 << 10

// Recv reads one message.
func (c *Conn) Recv() (Msg, error) {
	var line []byte
	for {
		frag, err := c.r.ReadSlice('\n')
		if err == nil {
			if len(line)+len(frag) > maxControlLine {
				return Msg{}, errors.New("control: line too long")
			}
			if len(line) == 0 {
				line = frag
			} else {
				line = append(line, frag...)
			}
			break
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(line)+len(frag) > maxControlLine {
				return Msg{}, errors.New("control: line too long")
			}
			line = append(line, frag...)
			continue
		}
		if len(line)+len(frag) > maxControlLine {
			return Msg{}, errors.New("control: line too long")
		}
		if len(line) == 0 && len(frag) == 0 {
			return Msg{}, err
		}
		line = append(line, frag...)
		break
	}
	var m Msg
	if err := json.Unmarshal(line, &m); err != nil {
		return Msg{}, err
	}
	return m, nil
}

// Close closes the underlying stream.
func (c *Conn) Close() error { return c.c.Close() }
