package proto

import (
	"encoding/json"
	"errors"
	"io"

	"tunn.sh/internal/x/link"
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
//
// SignalOpPing is a zero-I/O liveness probe answered immediately with OK: true
// so callers can distinguish a silently half-open relay TCP stream from a
// healthy relay waiting on a slow cold wake. SignalOpCancel is a one-way
// control frame carrying the target request ID in SignalReq.ID; the server
// cancels that in-flight handler's context immediately (releasing its
// maxSignalInflight slot) without writing a response frame.
const (
	SignalOpResolve = "resolve"
	SignalOpPunch   = "punch"
	SignalOpRelay   = "relay"
	SignalOpPing    = "ping"
	SignalOpCancel  = "cancel"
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

// SignalResp is one response frame on a signal stream. Responses may be written
// in any order; a caller matches its request by ID. OK is true when the op ran;
// otherwise Error carries the reason (an application error, or the proxy's
// SignalUnavailable marker when the signal path itself failed). More is true on
// intermediate streaming frames (e.g. trickle peer-relay offers) and false on
// the terminal frame that closes the request.
type SignalResp struct {
	ID      uint64          `json:"id"`
	OK      bool            `json:"ok"`
	More    bool            `json:"more,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Error   string          `json:"error,omitempty"`
	Code    string          `json:"code,omitempty"`
}

// SignalUnavailable is the error a local signal proxy reports when the signal
// path itself failed — it could not reach the server, its upstream died, or it
// never started. It is distinct from an application error (which carries the
// server's own message).
const SignalUnavailable = "signal: unavailable"

// WriteSignalReq writes req as one NDJSON line.
func WriteSignalReq(w io.Writer, req SignalReq) error { return writeLine(w, req) }

// ReadSignalReq reads one SignalReq line, bounded by maxPunchLine. Like
// ReadStreamHeader it reads byte by byte, so nothing after the line is consumed
// from r.
func ReadSignalReq(r io.Reader, req *SignalReq) error { return readLine(r, req) }

// MarshalSignalRespLine encodes resp as a single newline-terminated JSON line
// bounded by maxPunchLine (8192 bytes before '\n').
func MarshalSignalRespLine(resp SignalResp) ([]byte, error) {
	b, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	if len(b) > maxPunchLine {
		return nil, errors.New("signaling: line too long")
	}
	return append(b, '\n'), nil
}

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
	Name       string           `json:"name"`
	Candidates []link.Candidate `json:"candidates"`
	HostKey    string           `json:"host_key,omitempty"`
	// NAT is the node's NAT classification (internal/x/stun taxonomy), so a
	// caller can tell why WAN punching is unavailable. Omitted when the node
	// reported none (an old node).
	NAT string `json:"nat,omitempty"`
	// Region is the region of the edge holding the node's tunnel ("" on a
	// local mesh or an edge given none).
	Region string `json:"region,omitempty"`
	// Streams are the stream kinds the node serves (e.g. "diag"), so a caller
	// can tell an old node from a current one without a wire break.
	Streams []string `json:"streams,omitempty"`
	// CallerFP is the SHA-256 fingerprint of the SSH key the caller
	// authenticated to the relay with (e.g. "SHA256:..."), so desktop callers
	// can seed the per-relay caller-key cache before their first Exit Node or
	// :443 connect. Additive: omitted by older relays.
	CallerFP string `json:"caller_fp,omitempty"`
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
