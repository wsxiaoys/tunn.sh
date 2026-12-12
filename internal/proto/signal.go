package proto

import (
	"encoding/json"
	"errors"
	"io"
)

// ── persistent multiplexed signaling stream ────────────────────────────────
//
// A `tunn dial` caller reaches the relay's signaling commands (`resolve`,
// `punch`, `relay`) over a persistent, multiplexed session instead of forking
// stock ssh once per call. The caller runs a local proxy (`tunn _signal`) that
// keeps one `ssh -T <relay> signal` child open and multiplexes the caller's
// requests onto it; the relay's `signal` command serves those requests in
// parallel and answers out of order, matched by id.
//
// Every line is newline-delimited JSON, bounded by maxPunchLine like the punch
// and relay signaling lines. The relay never parses a punch payload — it stays
// opaque end to end — so the caller's PunchReq and the node's PunchResp travel
// as raw bytes in Payload.

// Signal op names, the value of SignalReq.Op.
const (
	SignalOpResolve = "resolve"
	SignalOpPunch   = "punch"
	SignalOpRelay   = "relay"
)

// SignalReq is one request on a signal stream. Payload is the op's request
// body (a PunchReq or RelayReq as JSON) or empty for resolve; it is opaque to
// the relay's data path.
type SignalReq struct {
	ID      uint64          `json:"id"`
	Op      string          `json:"op"`
	Target  string          `json:"target,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// SignalResp is one response on a signal stream. Responses may be written in
// any order; a caller matches its request by ID. OK is true when the op ran;
// otherwise Error carries the reason (an application error, or the proxy's
// SignalUnavailable marker when the signal path itself failed).
type SignalResp struct {
	ID      uint64          `json:"id"`
	OK      bool            `json:"ok"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Error   string          `json:"error,omitempty"`
	Code    string          `json:"code,omitempty"`
}

// Structured error codes carried on SignalResp, PunchResp, and RelayResp so
// callers classify server refusals without matching English error strings.
const (
	ErrCodeOffline     = "offline"     // target node is not connected
	ErrCodeNotFound    = "not_found"   // target node does not exist in the room
	ErrCodeDenied      = "denied"      // caller is not authorized to reach the target
	ErrCodeNoRoom      = "no_room"     // caller key is not in any room
	ErrCodeDeviceOnly  = "device_only" // browser/device-only key cannot run this op
	ErrCodeBadTarget   = "bad_target"  // malformed target name
	ErrCodeUnsupported = "unsupported" // node client is too old for the requested stream kind
	ErrCodeNoRelay     = "no_relay"    // no eligible in-room peer relay available
)

// IsDefinitiveRefusalCode reports whether code represents a server refusal that
// any alternate path to the same relay (`ssh -W`) would reject identically, so
// the dialer can surface it immediately instead of spending a second relay
// round trip. Transport failures, timeouts, unsupported stream kinds (old
// node), and unavailable peer relays are NOT definitive refusals.
func IsDefinitiveRefusalCode(code string) bool {
	switch code {
	case ErrCodeOffline, ErrCodeNotFound, ErrCodeDenied, ErrCodeNoRoom, ErrCodeDeviceOnly, ErrCodeBadTarget:
		return true
	default:
		return false
	}
}

// SignalError is a structured error returned by the relay on a signaling op
// (resolve, punch, relay). Code is one of the ErrCode* constants (or empty for
// an unclassified error) and Message is the server's human-readable text.
type SignalError struct {
	Code    string
	Message string
}

func (e *SignalError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

// Is matches another *SignalError that carries the same non-empty Code, so
// callers can classify structured refusals with errors.Is (for example
// errors.Is(err, proto.ErrTargetDenied)) without inspecting English text.
func (e *SignalError) Is(target error) bool {
	t, ok := target.(*SignalError)
	if !ok {
		return false
	}
	return e.Code != "" && e.Code == t.Code
}

// NewSignalError builds a *SignalError from a wire code and human-readable
// message.
func NewSignalError(code, msg string) error {
	return &SignalError{Code: code, Message: msg}
}

// ErrorCode returns the structured ErrCode* carried by err, or "" if err does
// not wrap a *SignalError.
func ErrorCode(err error) string {
	var se *SignalError
	if errors.As(err, &se) {
		return se.Code
	}
	return ""
}

// ErrTargetDenied is the sentinel *SignalError for ErrCodeDenied, matched via
// errors.Is(err, proto.ErrTargetDenied).
var ErrTargetDenied = &SignalError{Code: ErrCodeDenied, Message: ErrDenied}

// SignalUnavailable is the error a local signal proxy reports when the signal
// path itself failed — it could not reach the server, its upstream died, or it
// never started. It is distinct from an application error (which carries the
// server's own message).
const SignalUnavailable = "signal: unavailable"

// ErrDenied is the relay's answer to an op it refuses on authorization grounds:
// the caller's key is in no room, or the target is not one that caller may
// reach (mesh.ErrDenied is this text, in a SignalResp.Error). A caller matches
// it to report the fallback it has to make, instead of relaying in silence.
const ErrDenied = "permission denied"

// WriteSignalReq writes req as one NDJSON line.
func WriteSignalReq(w io.Writer, req SignalReq) error { return writeLine(w, req) }

// ReadSignalReq reads one SignalReq line, bounded by maxPunchLine. Like
// ReadStreamHeader it reads byte by byte, so nothing after the line is consumed
// from r.
func ReadSignalReq(r io.Reader, req *SignalReq) error { return readLine(r, req) }

// WriteSignalResp writes resp as one NDJSON line.
func WriteSignalResp(w io.Writer, resp SignalResp) error { return writeLine(w, resp) }

// ReadSignalResp reads one SignalResp line, bounded by maxPunchLine.
func ReadSignalResp(r io.Reader, resp *SignalResp) error { return readLine(r, resp) }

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
	// Code is the structured ErrCode* classifying Error when OK is false.
	Code string `json:"code,omitempty"`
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

// ── in-room peer relay signaling ────────────────────────────────────────────

// Peer relay is a three-party control exchange over the relay-authenticated
// paths, all blind to the relay's data plane:
//
//   - Caller ↔ server (`ssh tunn.sh relay <target>`, a RelayReq and RelayResp
//     on the command session): the caller names its target and offers its own
//     candidates; the server answers with the in-room relays it picked, each
//     with R's candidates, the 24-bit Geneve VNI, caller's Geneve bind token,
//     target B's host key for end-to-end TLS pinning, and a one-time punch
//     token admitted by B.
//   - Server → relay node R (a StreamRelay stream, RelayControl Role "relay"):
//     the VNI, the two one-time Geneve bind tokens, both peers' candidates,
//     and slot lifetimes, so R can open NAT pinholes, run the 3-way bind, and
//     forward Geneve-encapsulated UDP datagrams in place without terminating QUIC.
//   - Server → target node B (a StreamRelay stream, RelayControl Role
//     "target"): the VNI, R's candidates, B's Geneve bind token, and the
//     one-time punch token B admits for A's end-to-end tunn-direct/3 QUIC
//     handshake over the Geneve virtual transport.
//
// No line carries key material. The tokens only prove the pairing was
// authorized over the relay-authenticated path; R stays a blind UDP forwarder
// and both QUIC+TLS and the inner SSH session stay end to end between A and B.

// RelayReq is the caller's line on a relay command session.
type RelayReq struct {
	// Candidates are the caller's own candidates (host + srflx), sanitized, so
	// the server can rank relays by proximity and R can spray its probes.
	Candidates []Candidate `json:"candidates,omitempty"`
	// Version is the relay protocol version the caller speaks; 0 = version 1.
	Version int `json:"version,omitempty"`
}

// RelayOffer is one picked in-room relay R: how the caller reaches R, the
// Geneve VNI and bind token for R, and the target B's host key + punch token
// for the end-to-end tunn-direct/3 QUIC handshake through R.
type RelayOffer struct {
	Name          string      `json:"name"`
	Candidates    []Candidate `json:"candidates,omitempty"`
	VNI           uint32      `json:"vni"`
	Token         string      `json:"token"`
	TargetHostKey string      `json:"target_host_key,omitempty"`
	PunchToken    string      `json:"punch_token,omitempty"`
}

// RelayResp is the server's line on a relay command session.
type RelayResp struct {
	OK     bool         `json:"ok"`
	Error  string       `json:"error,omitempty"`
	Code   string       `json:"code,omitempty"`
	Relays []RelayOffer `json:"relays,omitempty"`
}

// RelayControl is the server's line on a StreamRelay stream it opens to a
// node. Role is "relay" for R or "target" for B; the fields used depend on it.
type RelayControl struct {
	Role string `json:"role"`

	// VNI is the 24-bit Geneve Virtual Network Identifier (1..GeneveMaxVNI)
	// shared by A, R, and B for this relayed session.
	VNI uint32 `json:"vni,omitempty"`

	// Role "relay" (R): the two one-time Geneve bind tokens, both peers'
	// candidates, and slot lifetime bounds.
	TokenA                string      `json:"token_a,omitempty"`
	TokenB                string      `json:"token_b,omitempty"`
	PeerACands            []Candidate `json:"peer_a_candidates,omitempty"`
	PeerBCands            []Candidate `json:"peer_b_candidates,omitempty"`
	BindLifetimeMs        int         `json:"bind_lifetime_ms,omitempty"`
	SteadyStateLifetimeMs int         `json:"steady_state_lifetime_ms,omitempty"`

	// Role "target" (B): R's candidates, B's Geneve bind token (tokB), and
	// the one-time tunn-direct/3 punch token B admits from A.
	RelayCands []Candidate `json:"relay_candidates,omitempty"`
	Token      string      `json:"token,omitempty"`       // tok_b
	PunchToken string      `json:"punch_token,omitempty"` // admitted by B for A's QUIC handshake
}

// RelayControlResp is the node's answer to a RelayControl: whether the pairing
// slot is armed (R) or the target accepted and started dialing R (B).
type RelayControlResp struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}
