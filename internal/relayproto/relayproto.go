// Package relayproto defines the relay's (tunn.sh) pairing protocol: the
// JSON messages on its pairing WebSocket and the device sign-in message. It is
// what a paired app speaks to pair with a room; room state is read over `info`
// elsewhere.
//
// It is the source of truth for the same names in the clients (the Flutter app
// comments reference them); it must stay dependency-free (standard library
// only): it is linked into the relay and tests.
package relayproto

// PathPair is the relay's pairing WebSocket path: device sign-in, and with a
// pairing token the device waits for the room's approval.
const PathPair = "/v1/pair"

// SignInContext is the domain separator of the device sign-in signature.
const SignInContext = "tunn-relay-v1\x00"

// SignInMessage is what a device signs to prove its key on one WebSocket:
// SignInContext ‖ nonce ‖ origin ‖ 0x00 ‖ relay host. The origin is the page's
// Origin header; the host is the relay's own (the Host header), so a signature
// can't be replayed by another relay a link pointed the page at.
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

// Message types on the relay pairing WebSocket (JSON text messages).
const (
	TypeChallenge = "challenge" // relay → device, first message: {nonce}
	TypeHello     = "hello"     // device → relay: {key, sig, [token, label]}
	TypePending   = "pending"   // relay → device: pairing waits for the room {fingerprint}
	TypeWelcome   = "welcome"   // relay → device: paired {room, name, jump}; the relay then closes
	TypeError     = "error"     // relay → device: fatal {error, code}; the relay closes
)

// Error codes (Msg.Code) the client acts on.
const (
	CodeDenied      = "denied"      // unknown key / not a device / bad signature
	CodePairing     = "pairing"     // bad, expired or used pairing link, or the room said no
	CodeBad         = "bad"         // malformed request
	CodeLimited     = "limited"     // rate limited
	CodeUnavailable = "unavailable" // the relay could not read its rooms (an outage): no answer about the key; retry
)

// Msg is one relay pairing message. Fields are used depending on Type.
type Msg struct {
	Type string `json:"type"`

	// challenge
	Nonce []byte `json:"nonce,omitempty"` // base64 in JSON

	// hello: Key is the device's public key in authorized_keys form
	// ("ssh-ed25519 AAAA…" or "ecdsa-sha2-nistp256 AAAA…"); Sig signs
	// SignInMessage(nonce, origin, host). For ssh-ed25519, Sig is the raw
	// 64-byte Ed25519 signature (ssh.Signature.Blob). For ecdsa-sha2-nistp256,
	// Sig is the RFC 5656 SSH signature blob (mpint r || mpint s, i.e.
	// ssh.Signature.Blob from ssh.Signer.Sign); a full SSH wire-encoded
	// ssh.Signature matching the key algorithm is also accepted.
	Key   string `json:"key,omitempty"`
	Sig   []byte `json:"sig,omitempty"`
	Token string `json:"token,omitempty"` // pairing secret from the link's #fragment
	Label string `json:"label,omitempty"` // suggested device name, e.g. "iphone"

	// pending
	Fingerprint string `json:"fingerprint,omitempty"` // SHA256:… of Key

	// welcome
	Room string `json:"room,omitempty"`
	Name string `json:"name,omitempty"` // welcome: the device's member name
	Jump string `json:"jump,omitempty"` // welcome: `ssh -J` host, e.g. "tunn.sh"

	// error
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"`
}
