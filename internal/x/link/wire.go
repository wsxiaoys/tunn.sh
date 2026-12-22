package link

import "errors"

// Candidate is one way to reach a node directly, as the node reports it in
// its hello (and refreshes on a "candidates" control message) so that a
// `tunn`-installed caller can dial it without the relay. Type uses ICE naming:
// "host" (a local interface address), "srflx" (a server-reflexive, i.e.
// STUN-discovered, public mapping), and CandidateSRFLXAlt ("srflx-alt", a
// symmetric caller's secondary dual-STUN mapping so the node can estimate the
// caller's port stride); "relay" is a later rung. Host is a literal IP address
// (never a name) and Port the listening socket's port, so a candidate always
// names the ip:port a peer must reach.
type Candidate struct {
	Type string `json:"type"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

// CandidateSRFLXAlt is the Candidate.Type for a symmetric caller's secondary
// dual-STUN mapping. Paired with the caller's primary "srflx" candidate on the
// same host, it lets a cone node estimate the caller's NAT port stride and
// spray a small bounded window around the predicted next port.
const CandidateSRFLXAlt = "srflx-alt"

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

// ErrDenied is the relay's answer to an op it refuses on authorization grounds:
// the caller's key is in no room, or the target is not one that caller may
// reach (mesh.ErrDenied is this text, in a SignalResp.Error). A caller matches
// it to report the fallback it has to make, instead of relaying in silence.
const ErrDenied = "permission denied"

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
// errors.Is(err, link.ErrTargetDenied)) without inspecting English text.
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
// errors.Is(err, link.ErrTargetDenied).
var ErrTargetDenied = &SignalError{Code: ErrCodeDenied, Message: ErrDenied}

// ── punch signaling ────────────────────────────────────────────────────────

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

// ── in-room peer relay signaling ────────────────────────────────────────────

// RelayReq is the caller's line on a relay command session.
type RelayReq struct {
	// Candidates are the caller's own candidates (host + srflx), sanitized, so
	// the server can rank relays by proximity and R can spray its probes.
	Candidates []Candidate `json:"candidates,omitempty"`
	// Version is the relay protocol version the caller speaks; 0 = version 1.
	Version int `json:"version,omitempty"`
	// RelayTokenMax is the max Geneve bind-token length this peer can encode;
	// absent/0 means 63 (old builds).
	RelayTokenMax int `json:"relay_token_max,omitempty"`
	// Exit marks a caller dialing for the network-exit path: the server must
	// not offer in-room peer relays (external relays only); omitempty so old
	// servers ignore it.
	Exit bool `json:"exit,omitempty"`
	// Exclude names relays (in-room node names or amp relay names) the caller
	// does not want offered (e.g. the currently active peer relay or recently
	// degraded relays in cooldown); omitempty so old servers ignore it.
	Exclude []string `json:"exclude,omitempty"`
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
	// Amp reports that the relay is an amp (operator-run) relay returned by an
	// exec upstream advertising cap "amp", not an in-room node; omitempty.
	Amp bool `json:"amp,omitempty"`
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
