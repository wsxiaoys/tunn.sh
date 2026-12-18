package dial

import (
	"bytes"
	"context"
	"sync"
	"time"

	"tunn.sh/internal/proto"
)

const (
	// PunchTimeout bounds one punch signaling exchange over the relay.
	PunchTimeout = 8 * time.Second
	// RelaySignalTimeout bounds the peer-relay signaling exchange.
	RelaySignalTimeout = 8 * time.Second
)

// RelayTransport is the relay-side half of `tunn dial`: the punch signaling
// channel and the relay fallback stream. The desktop client implements it by
// shelling out to stock ssh (internal/dialcli.Transport), which inherits
// ssh-agent, the Keychain, 1Password, FIDO2 and ~/.ssh/config; the embedded app
// bridge implements it in-process with golang.org/x/crypto/ssh (RelayClient),
// which cannot exec.
//
// It is a three-method seam on purpose: everything the race needs from the
// relay is "open the signaling channel", "open the fallback stream" and "ask
// the relay to pair me with an in-room peer". The direct link itself (STUN,
// punch probes, the QUIC race) stays entirely in this package, so the transport
// never sees candidate addresses or the pinned node host key.
type RelayTransport interface {
	// StartPunch begins the relay-authenticated punch signaling channel to the
	// target. It returns once the channel is opening, without sending the
	// request, so the caller can overlap the connection handshake with its own
	// local STUN gather.
	StartPunch(ctx context.Context) (RelayPunch, error)
	// DialRelay opens the relay fallback byte stream to the target's inner ssh
	// port and blocks until the path is ready, or fails.
	DialRelay(ctx context.Context) (duplex, error)
	// Relay runs the in-room peer-relay signaling (`ssh <relay> relay <target>`)
	// on the relay-authenticated path: the caller offers its own candidates and
	// the relay answers the in-room relays it may race (their candidates, host
	// keys and one-time tokens). A room with no eligible relay answers with
	// !OK after a single round trip, so the caller can skip its peer-relay
	// window and fall straight back to the central relay. It carries no key
	// material and never touches the relay's data plane.
	Relay(ctx context.Context, req proto.RelayReq) (proto.RelayResp, error)
}

// resumeFallbackTransport is implemented by a RelayTransport that can open its
// fallback stream marked as a resume stream without first reading the node's
// banner. A resume caller speaks first (its engine writes the resume magic), and
// the node never speaks first on a resume stream, so a banner-readiness wait
// would block: dialcli.Transport honors this switch, and the embedded
// RelayClient marks the target directly.
type resumeFallbackTransport interface{ SetResumeFallback(bool) }

// stalePoolRetirer is implemented by RelayClient (to retire its cached
// RelayPool connection if it predates the current detach cutoff without
// cancelling in-flight dials or touching other pool keys, so a resume redial
// after a network switch dials fresh instead of stalling on a half-open TCP
// socket while concurrent reconnects coalesce onto one fresh dial) and by
// dialcli.Transport (to re-evaluate :22 vs :443 ProxyCommand reachability on
// roam and tear down any stale ControlMaster).
type stalePoolRetirer interface{ RetireStalePool(before time.Time) }

// RelayPunch is one live punch signaling channel: the caller writes a PunchReq
// (its one-time token and its own candidates) and reads the node's PunchResp.
type RelayPunch interface {
	Exchange(req proto.PunchReq) (proto.PunchResp, error)
	Close() error
}

// syncBuffer is an io.Writer over a bytes.Buffer guarded by a mutex. The
// x/crypto/ssh session stderr copier writes to it from a goroutine, so reading
// the captured diagnostics back while the session may still be live needs
// synchronization.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
