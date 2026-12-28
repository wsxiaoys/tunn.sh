package exit

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sort"
	"time"

	"tunn.sh/internal/x/link/pathscore"
)

// DefaultIdleTimeout is how long an idle exit transport is kept before being
// reaped, matching webproxy.Config.IdleTimeout.
const DefaultIdleTimeout = 15 * time.Minute

// DefaultPeerRelayRTTThreshold is the minimum direct-wan RTT that triggers a
// background external peer-relay probe when ClientConfig.PeerRelayDial is set.
const DefaultPeerRelayRTTThreshold = pathscore.HighRTTProbeThreshold

// DefaultPeerRelayProbeTimeout bounds a single background path probe launched
// after committing an exit session.
const DefaultPeerRelayProbeTimeout = 10 * time.Second

// DefaultProbeDelay is how long the background path probe loop waits after
// committing a session before issuing its first probe.
const DefaultProbeDelay = 2 * time.Second

// DefaultMinDwell is the minimum time an exit session remains on a switched
// path before non-emergency switching is permitted, matching dial.DefaultMinDwell.
const DefaultMinDwell = pathscore.DefaultMinDwell

// DefaultHealthCheckInterval is how often live QUIC stats are polled on an
// active direct-wan or peer-relay exit session, matching dial.DefaultDegradeCheckInterval.
const DefaultHealthCheckInterval = 1 * time.Second

// DefaultDegradedRelayTTL is how long a degraded peer/amp relay name is
// excluded after sustained degradation.
const DefaultDegradedRelayTTL = 3 * time.Minute

// Packet-loss and degradation thresholds shared with internal/x/link/dial via
// internal/x/link/pathscore.
const (
	DefaultSoftLossRate          = pathscore.SoftLossRate
	DefaultDegradeLossRate       = pathscore.DegradeLossRate
	DefaultDegradeLossMinRTT     = pathscore.DegradeLossMinRTT
	DefaultDegradeSevereLossRate = pathscore.DegradeSevereLossRate
	DefaultDegradeMinPackets     = pathscore.DegradeMinPackets
	DefaultDegradeConfirmWindows = pathscore.DegradeConfirmWindows
)

// DefaultProbeBackoff is the retry schedule after a failed or rejected
// background path probe; the last entry repeats.
var DefaultProbeBackoff = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}

// ShouldSwitchPath reports whether a healthy exit session on curStatus/curRTT
// should switch to a healthy candidate on candStatus/candRTT using the shared
// pathscore effective-cost and hysteresis comparator (direct -75ms,
// direct-wan -45ms, peer-relay -40ms, gain >= 25ms and gain >= 20% of curRTT).
func ShouldSwitchPath(curStatus Status, curRTT time.Duration, candStatus Status, candRTT time.Duration) bool {
	return pathscore.ShouldSwitchKind(string(curStatus), curRTT, string(candStatus), candRTT)
}

// Status describes the current state of an exit.Client transport.
type Status string

const (
	StatusIdle       Status = "idle"
	StatusDirect     Status = "direct"
	StatusDirectWAN  Status = "direct-wan"
	StatusPeerRelay  Status = "peer-relay"
	StatusUDPBlocked Status = "UDP blocked"
)

// StatusFromPathKind maps a dial path kind string to a Status value.
func StatusFromPathKind(kind string) Status {
	switch kind {
	case "", string(StatusIdle):
		return StatusIdle
	case string(StatusDirect):
		return StatusDirect
	case string(StatusDirectWAN):
		return StatusDirectWAN
	case string(StatusPeerRelay):
		return StatusPeerRelay
	case string(StatusUDPBlocked):
		return StatusUDPBlocked
	default:
		return Status(kind)
	}
}

// Lifecycle sentinel errors returned by Client.
var (
	ErrNoExitNode   = errors.New("exit: no exit node selected")
	ErrClientClosed = errors.New("exit: client closed")
	ErrUDPBlocked   = errors.New("exit: UDP blocked")
)

// ExitNode identifies a selected exit node.
type ExitNode struct {
	Name    string
	HostKey string
}

// ExitUDPSession is the logical UDP session interface managed by Client.
// *exit.UDPSession satisfies this interface directly.
type ExitUDPSession interface {
	ID() uint16
	SendTarget(target TargetAddr, payload []byte) error
	Receive(ctx context.Context) (TargetAddr, []byte, error)
	Close() error
}

// ExitSession is the minimal transport interface managed by Client.
// *exit.Session satisfies this interface directly (callers wrapping a
// *dial.ExitConn typically return a thin wrapper whose Close closes both the
// *exit.Session and the *dial.ExitConn).
type ExitSession interface {
	DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error)
	OpenUDPSession() (ExitUDPSession, error)
	Close() error
}

// eagerTCPDialer is an optional interface implemented by ExitSession
// implementations that support optimistic 0-RTT TCP stream opening where the
// 1-byte server status response is consumed lazily on the first Read.
type eagerTCPDialer interface {
	DialTCPEager(ctx context.Context, host string, port uint16) (net.Conn, error)
}

// remoteIPProvider is an optional interface implemented by ExitSession
// wrappers that can report the live remote IP of the underlying QUIC transport.
type remoteIPProvider interface {
	RemoteIP() netip.Addr
}

// SessionStats is a point-in-time transport quality snapshot for an active
// ExitSession, backed by quic.ConnectionStats when available.
type SessionStats = pathscore.ConnStats

// sessionStatsProvider is an optional interface implemented by ExitSession
// wrappers backed by a live QUIC connection (such as *exitdial.ConnSession).
type sessionStatsProvider interface {
	Stats() (SessionStats, bool)
}

// sessionClosedProvider is an optional interface implemented by ExitSession
// wrappers that can signal when the underlying transport closes proactively
// (for example on port-hop exhaustion or roam failure).
type sessionClosedProvider interface {
	Closed() <-chan struct{}
}

type excludePeerRelaysKey struct{}

// CleanRelayNames normalizes peer/amp relay names (trim + lowercase), removes
// empty entries, deduplicates case-insensitively, and returns a
// deterministically sorted slice (or nil when empty).
func CleanRelayNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		name := normalizeRelayName(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

// WithExcludePeerRelays attaches peer/amp relay names to exclude during an
// exit dial or lateral peer-relay probe.
func WithExcludePeerRelays(ctx context.Context, names []string) context.Context {
	cleaned := CleanRelayNames(names)
	if len(cleaned) == 0 {
		return ctx
	}
	return context.WithValue(ctx, excludePeerRelaysKey{}, cleaned)
}

// ExcludePeerRelaysFromContext returns any peer/amp relay names attached via
// WithExcludePeerRelays, or nil if none were set.
func ExcludePeerRelaysFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	names, _ := ctx.Value(excludePeerRelaysKey{}).([]string)
	if len(names) == 0 {
		return nil
	}
	return append([]string(nil), names...)
}

// DialResult is returned by DialFunc when establishing a transport to an exit node.
type DialResult struct {
	Session       ExitSession
	PathKind      string
	RelayName     string
	RemoteIP      netip.Addr
	RTT           time.Duration
	HandshakeLost uint64
	// AuthFP optionally records the SHA-256 SSH public-key fingerprint that
	// authenticated the exit session, forwarded to ClientConfig.OnAuthSuccess.
	AuthFP string
}

// DialFunc establishes an authenticated exit session to node.
type DialFunc func(ctx context.Context, node ExitNode) (DialResult, error)

// ClientState is a point-in-time snapshot of Client's selection and transport status.
type ClientState struct {
	Node      ExitNode
	Status    Status
	LastError string
}

// ClientConfig configures a Client.
type ClientConfig struct {
	// Dial establishes an exit session for the selected node. Required.
	Dial DialFunc
	// PeerRelayDial optionally establishes a peer-relay-only exit session for
	// background high-RTT fallback when a direct-wan dial lands with RTT >=
	// PeerRelayRTTThreshold. Nil disables direct-wan -> peer-relay probing.
	PeerRelayDial DialFunc
	// DirectDial optionally establishes a direct-only exit session for
	// background recovery when riding peer-relay. Nil disables
	// peer-relay -> direct probing.
	DirectDial DialFunc
	// PeerRelayRTTThreshold is the minimum direct-wan RTT that triggers a
	// background peer-relay probe. Defaults to DefaultPeerRelayRTTThreshold (100ms).
	PeerRelayRTTThreshold time.Duration
	// PeerRelayProbeTimeout bounds a single background path probe. Defaults to
	// DefaultPeerRelayProbeTimeout (10s).
	PeerRelayProbeTimeout time.Duration
	// ProbeDelay is how long the background probe loop waits after committing a
	// session before its first probe. Defaults to DefaultProbeDelay (2s).
	ProbeDelay time.Duration
	// ProbeBackoff is the retry schedule after a failed or rejected background
	// probe; the last entry repeats. Defaults to DefaultProbeBackoff.
	ProbeBackoff []time.Duration
	// MinDwell is the minimum time a session stays on a switched path before
	// non-emergency switching is permitted. Defaults to DefaultMinDwell (5s),
	// or ProbeDelay when ProbeDelay > 0 && ProbeDelay < DefaultMinDwell.
	MinDwell time.Duration
	// HealthCheckInterval is how often live QUIC stats are polled on an active
	// direct-wan or peer-relay session. Defaults to DefaultHealthCheckInterval (1s),
	// or ProbeDelay when ProbeDelay > 0 && ProbeDelay < DefaultHealthCheckInterval.
	HealthCheckInterval time.Duration
	// DegradedRelays optionally supplies a shared degraded-relay tracker so
	// Client, the exit dialer, and roam/auto-migrate callbacks operate on a
	// single ledger. When nil, NewClient constructs an internal tracker using
	// DegradedRelayTTL and Now.
	DegradedRelays *DegradedRelayTracker
	// DegradedRelayTTL bounds how long a degraded peer/amp relay name is
	// excluded per target when DegradedRelays is nil. Defaults to
	// DefaultDegradedRelayTTL (3m).
	DegradedRelayTTL time.Duration
	// OnReset is optionally invoked by Client.Reset so callers can clear
	// associated degraded IP / peer-relay caches on roam or transport reset.
	OnReset func()
	// OnPeerRelayDegraded is optionally invoked when sustained degradation is
	// confirmed on an active peer-relay session.
	OnPeerRelayDegraded func(node ExitNode, relayName string)
	// IdleTimeout bounds how long an idle transport is kept before reaping.
	// Defaults to DefaultIdleTimeout (15m).
	IdleTimeout time.Duration
	// ReapInterval optionally overrides the reaper polling cadence (for tests).
	ReapInterval time.Duration
	// Now optionally overrides time.Now (for tests).
	Now func() time.Time
	// OnAuthSuccess is optionally invoked outside c.mu when an exit dial
	// authenticates with a non-empty DialResult.AuthFP (e.g. to persist the
	// matched caller key fingerprint for subsequent 1-key fast-path reconnects).
	OnAuthSuccess func(fp string)
	// OnStatusChange is called outside c.mu whenever (node.Name, status) changes.
	OnStatusChange func(node ExitNode, status Status)
	// Log receives optional diagnostic lines; nil discards them.
	Log io.Writer
}
