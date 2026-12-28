// Package link defines the wire types, QUIC flow-control constants, and
// transport/cache/network-monitor contracts shared by tunn.sh's link stack
// (internal/x/link/...). It depends only on the Go standard library.
package link

import (
	"context"
	"errors"
	"io"
	"time"
)

const (
	// PunchTimeout bounds one punch signaling exchange over the relay. It must
	// exceed the server's wake wait (defaultWakeTimeout = 20s) with headroom
	// for the punch exchange itself so a cold-waking node is not aborted
	// mid-wake.
	PunchTimeout = 25 * time.Second
	// RelaySignalTimeout bounds the peer-relay signaling exchange. Because the
	// relay signal op also triggers a server-side wake for sleeping nodes, it
	// must exceed the server's wake wait (defaultWakeTimeout = 20s).
	RelaySignalTimeout = 25 * time.Second
)

// ErrRelayRefused marks an error returned when the relay itself was reachable
// and explicitly refused to open a channel (e.g. target node offline).
var ErrRelayRefused = errors.New("tunn.sh: relay refused channel")

// Duplex is one live path: a byte stream to the node's inner sshd with a
// half-close (OpenSSH's channel CloseWrite).
type Duplex interface {
	io.Reader
	io.Writer
	io.Closer
	CloseWrite() error
}

// RelayTransport is the relay-side half of dialing: the punch signaling
// channel, the relay fallback stream, and the in-room peer-relay signaling op.
type RelayTransport interface {
	// StartPunch begins the relay-authenticated punch signaling channel to the
	// target. It returns once the channel is opening, without sending the
	// request, so the caller can overlap the connection handshake with its own
	// local STUN gather.
	StartPunch(ctx context.Context) (RelayPunch, error)
	// DialRelay opens the relay fallback byte stream to the target's inner ssh
	// port and blocks until the path is ready, or fails.
	DialRelay(ctx context.Context) (Duplex, error)
	// Relay runs the in-room peer-relay signaling on the relay-authenticated
	// path: the caller offers its own candidates and the relay answers the
	// in-room relays it may race.
	Relay(ctx context.Context, req RelayReq) (RelayResp, error)
}

// RelayStreamTransport is an optional interface implemented by a RelayTransport
// that streams peer-relay and external AMP offers incrementally as the server
// arms them.
//
// RelayStream sends req and invokes onOffer for each RelayOffer as it arrives.
// Returning false from onOffer stops streaming early without treating the stop
// as an error. When the server finishes streaming, RelayStream returns the
// terminal RelayResp (for example, OK:false with Code:ErrCodeNoRelay when zero
// offers arrived, or OK:true when at least one offer was streamed).
type RelayStreamTransport interface {
	RelayStream(ctx context.Context, req RelayReq, onOffer func(RelayOffer) bool) (RelayResp, error)
}

// RelayPunch is one live punch signaling channel: the caller writes a PunchReq
// (its one-time token and its own candidates) and reads the node's PunchResp.
type RelayPunch interface {
	Exchange(req PunchReq) (PunchResp, error)
	Close() error
}

// ResumeFallbackTransport is implemented by a RelayTransport that can open its
// fallback stream marked as a resume stream without first reading the node's
// banner.
type ResumeFallbackTransport interface {
	SetResumeFallback(bool)
}

// StalePoolRetirer is implemented by a RelayTransport that can retire cached
// relay connections predating a detach cutoff so a resume redial after a
// network switch dials fresh instead of stalling on a half-open socket.
type StalePoolRetirer interface {
	RetireStalePool(before time.Time)
}

// CacheStore persists opaque per-namespace blobs (e.g. "nat", "peers",
// "ticket"). A nil CacheStore disables persistence.
//
// Load returns the stored bytes for namespace, or (nil, nil) if absent.
// Update atomically reads the current bytes (nil if absent), passes them to fn,
// and writes back the returned bytes when fn returns a nil error (returning
// (nil, nil) is a no-op that leaves the stored value untouched).
type CacheStore interface {
	Load(namespace string) ([]byte, error)
	Update(namespace string, fn func(cur []byte) ([]byte, error)) error
}

// NetChangeReason names why a NetChange was reported.
type NetChangeReason string

const (
	// NetChangeIface is a change in the local interface/address fingerprint (a
	// Wi-Fi<->5G roam, a new subnet, a link coming up or going down).
	NetChangeIface NetChangeReason = "iface"
	// NetChangeWake is a wall-clock jump that the monotonic clock did not
	// follow, i.e. the host slept and resumed.
	NetChangeWake NetChangeReason = "wake"
)

// NetChange is one detected network event. Fingerprint is the canonical local
// interface/address fingerprint observed when the event was published.
type NetChange struct {
	Reason      NetChangeReason
	Fingerprint string
}

// NetMonitor observes local network changes and computes a canonical interface
// fingerprint. A nil NetMonitor disables network-change monitoring.
type NetMonitor interface {
	Subscribe(ctx context.Context) (<-chan NetChange, func())
	Fingerprint() string
}

// Route is the live path a dial session settled on. Kind is the UI vocabulary
// the race assigns to a winner ("direct", "direct-wan", "peer-relay", "relay");
// RTT is the candidate path's measured latency, 0 when unknown; Amp is true
// when Kind is "peer-relay" and the relay is an amp relay.
type Route struct {
	Kind string
	RTT  time.Duration
	Amp  bool
}

// ReconnectStatus describes the resume engine's reattach progress while a
// session's transport is detached and redialing. All fields are zero when
// connected.
type ReconnectStatus struct {
	Phase   string
	Attempt int
	LastErr string
}
