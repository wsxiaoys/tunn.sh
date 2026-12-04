// Package relayproto defines the relay's (relay.tunn.sh) device protocol: the
// JSON messages on its control WebSocket and the device sign-in message. It is
// what a paired app speaks to pair with a room and then read live room state.
//
// It is the source of truth for the same names in the clients (the Flutter app
// comments reference them); it must stay dependency-free (standard library
// only): it is linked into the relay and tests.
//
// The browser page it was once named for is gone, and with it the web-terminal
// frames (Noise) and the "web" stream kind; only the control handshake and the
// room snapshot remain.
package relayproto

// PathControl is the relay's control WebSocket path: sign-in or pairing, then
// live room state.
const PathControl = "/v1/control"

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

// Message types on the relay control WebSocket (JSON text messages).
const (
	TypeChallenge = "challenge" // relay → device, first message: {nonce}
	TypeHello     = "hello"     // device → relay: {key, sig, [token, label]}
	TypePending   = "pending"   // relay → device: pairing waits for the room {fingerprint}
	TypeWelcome   = "welcome"   // relay → device: signed in {room, name}
	TypeRoom      = "room"      // relay → device (control): full room snapshot
	TypeError     = "error"     // relay → device: fatal {error, code}; the relay closes
)

// Error codes (Msg.Code) the client acts on.
const (
	CodeDenied      = "denied"      // unknown key / not a device / bad signature
	CodeRevoked     = "revoked"     // device removed while connected
	CodePairing     = "pairing"     // bad, expired or used pairing link, or the room said no
	CodeBad         = "bad"         // malformed request
	CodeLimited     = "limited"     // rate limited
	CodeUnavailable = "unavailable" // the relay could not read its rooms (an outage): no answer about the key; retry
)

// Msg is one relay control message. Fields are used depending on Type.
type Msg struct {
	Type string `json:"type"`

	// challenge
	Nonce []byte `json:"nonce,omitempty"` // base64 in JSON

	// hello: Key is the device's public key in authorized_keys form
	// ("ssh-ed25519 AAAA…"); Sig signs SignInMessage(nonce, origin).
	Key   string `json:"key,omitempty"`
	Sig   []byte `json:"sig,omitempty"`
	Token string `json:"token,omitempty"` // pairing secret from the link's #fragment
	Label string `json:"label,omitempty"` // suggested device name, e.g. "iphone"

	// pending
	Fingerprint string `json:"fingerprint,omitempty"` // SHA256:… of Key

	// welcome, room
	Room string `json:"room,omitempty"`
	Name string `json:"name,omitempty"` // welcome: the device's member name

	// room
	Gen   uint64 `json:"gen,omitempty"`
	Me    *Me    `json:"me,omitempty"`
	Jump  string `json:"jump,omitempty"` // `ssh -J` host, e.g. "tunn.sh"
	Nodes []Node `json:"nodes,omitempty"`

	// error
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"`
}

// Me is the signed-in device.
type Me struct {
	Name string `json:"name"`
}

// Node is one node in a room snapshot (metadata only).
type Node struct {
	Name     string   `json:"name"`
	Online   bool     `json:"online"`
	Platform string   `json:"platform,omitempty"`
	Shell    string   `json:"shell,omitempty"`    // --shell command ("" = login shell)
	HostKey  string   `json:"host_key,omitempty"` // inner SSH host key (ssh-ed25519), pinned by the client
	Streams  []string `json:"streams,omitempty"`  // stream kinds the node serves
	Uploads  string   `json:"uploads,omitempty"`  // absolute uploads root (<dataDir>/uploads)
}
