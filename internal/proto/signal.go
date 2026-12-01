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
}

// SignalUnavailable is the error a local signal proxy reports when the signal
// path itself failed — it could not reach a signal-capable server, its upstream
// died, or it never started. It is distinct from an application error (which
// carries the server's own message), so a caller can tell "this op failed" from
// "the signal path is unusable; fall back to the legacy per-call ssh".
const SignalUnavailable = "signal: unavailable"

// ErrDenied is the relay's answer to an op it refuses on authorization grounds:
// the caller's key is in no room, or the target is not one that caller may
// reach (mesh.ErrDenied is this text, on the legacy stderr path and in a
// SignalResp.Error). A caller matches it to report the fallback it has to make,
// instead of relaying in silence.
const ErrDenied = "permission denied"

// ErrSignalUnsupported is the typed error a caller returns when the signal path
// is not usable: the remote server has no `signal` command (an old server), the
// proxy could not be spawned, or the upstream signal stream died before it
// answered. The caller then falls back to the legacy single-shot ssh commands.
var ErrSignalUnsupported = errors.New("signal: unsupported")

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
