package relayssh

import (
	"context"
	"net"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/ssh443"
)

// relaySetupTimeout bounds the relay connection setup — the TCP/SSH handshake
// in connect and the session open that follows it (NewSession, Start,
// OpenChannel). A black-holed path (what an interface change or airplane-mode
// window produces: no RST, just silence) would otherwise stall these on the
// long-lived runner context for the OS timeout, past the resume client's 10 s
// handshake deadline, so its retry loop could never make progress. The
// request/response exchanges keep their own, longer bounds (PunchTimeout &c).
//
// Keep strictly less than dial.fastRedialRelayTimeout (8s) so setup() fires
// before fastRedial cancels its relay context and can retire a stalled pooled
// connection instead of treating the expiry as caller-abandoned.
const relaySetupTimeout = 5 * time.Second

// RelayClientConfig configures the in-process RelayTransport. Relay is an ssh
// host (or host:port) reachable directly — the embedded app resolves it with
// plain DNS, not ~/.ssh/config — and Signer is the app's own SSH key (its
// Ed25519 identity from the Keychain), so the caller authenticates to the relay
// with no exec and no agent.
type RelayClientConfig struct {
	Relay      string              // relay ssh host (or host:port): "tunn.sh"
	User       string              // ssh user; the relay keys off the public key, not the name
	Target     string              // the node as named: "gpu.tunn"
	Port       string              // inner ssh port (default "22")
	Signer     ssh.Signer          // the caller's key
	HostKey    ssh.HostKeyCallback // relay host-key check; nil means "accept any" (the caller must pin)
	HostKeyPin string              // canonical identity of the pinned relay host key (e.g. ssh.FingerprintSHA256); discriminates pool entries

	// Pool supplies the shared relay connections. Nil selects
	// DefaultRelayPool(), so every RelayClient in the process with the same
	// (relay, user, key, pin) shares one warm *ssh.Client. A private pool is
	// for tests that need isolation.
	Pool *RelayPool

	// SocketControl, when non-nil, is passed to net.Dialer.Control when
	// opening direct TCP connections to the relay (for mobile VPN socket
	// protection: Android VpnService.protect / Darwin IP_BOUND_IF).
	SocketControl func(network, address string, c syscall.RawConn) error

	// Resolver, when non-nil, is passed to net.Dialer.Resolver when dialing
	// the relay (:22 and :443 fallback) so VPN extensions bypass Fake-IP DNS.
	Resolver *net.Resolver

	// punchTimeout overrides the per-attempt punch signaling timeout in tests
	// (0 defaults to PunchTimeout).
	punchTimeout time.Duration

	// dialTCP overrides the direct TCP :22 dialer in tests (nil uses net.Dialer).
	dialTCP func(ctx context.Context, addr string) (net.Conn, error)
}

// RelayClient is the embedded (in-process) RelayTransport. It speaks ssh to the
// relay with golang.org/x/crypto/ssh, so it works where there is no stock ssh
// to exec (a mobile/desktop app sandbox). Its connection comes from a
// RelayPool, so concurrent clients for different targets — and the SOCKS dialer
// and the room-info lookup — share one warm relay *ssh.Client instead of a full
// TCP + SSH handshake apiece, and the signaling ops (punch/relay/resolve) ride
// one multiplexed `signal` stream on it. This is the embedded equivalent of the
// desktop ControlMaster plus persistent `_signal` proxy.
//
// The connection is rebuilt when it dies. A network change (interface switch,
// airplane-mode window, relay restart) kills the cached TCP, and every later
// operation on that dead client fails — so without a rebuild the resume loop
// could never reattach. A connection-level failure drops/retires the pooled
// client (see withRelay) and the operation is retried once on a fresh connection. A healthy
// connection is kept, so one client still serves a whole session.
type RelayClient struct {
	cfg     RelayClientConfig
	key     string
	unkeyed bool

	// resumeFallback is set by the runner when the node supports resume, so
	// DialRelay marks the target to open the resume stream kind.
	resumeFallback atomic.Bool
}

// SetResumeFallback implements resumeFallbackTransport.
func (c *RelayClient) SetResumeFallback(v bool) { c.resumeFallback.Store(v) }

// RetireStalePool implements stalePoolRetirer: it retires this client's cached
// pooled connection when it predates before, without cancelling in-flight dials
// or affecting other pool keys. Active streams on the retired connection keep
// running until they close or detach on their own.
func (c *RelayClient) RetireStalePool(before time.Time) {
	if c.cfg.Pool != nil {
		c.cfg.Pool.retireStale(c.key, before)
	}
}

// NewRelayClient builds the in-process transport. A nil HostKey accepts any
// relay host key: the embedded app must supply a pinned callback (it already
// pins the relay as a trusted host) or this leg is unauthenticated.
func NewRelayClient(cfg RelayClientConfig) *RelayClient {
	if cfg.Pool == nil {
		cfg.Pool = DefaultRelayPool()
	}
	return &RelayClient{
		cfg:     cfg,
		key:     relayPoolKey(cfg),
		unkeyed: hasUnkeyedHostKey(cfg),
	}
}

func (c *RelayClient) addr() string {
	host, port := ssh443.SplitRelay(c.cfg.Relay)
	if port == "" {
		port = "22"
	}
	return net.JoinHostPort(host, port)
}

func (c *RelayClient) user() string {
	if c.cfg.User != "" {
		return c.cfg.User
	}
	return "tunn"
}

func (c *RelayClient) innerPort() uint32 {
	if p, err := strconv.Atoi(c.cfg.Port); err == nil && p > 0 {
		return uint32(p)
	}
	return 22
}
