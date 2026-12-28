package relayssh

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/ssh443"
)

// This file adds the process-wide relay connection pool and the multiplexed
// `signal` stream that rides it. The desktop `tunn dial` reuses a warm
// ControlMaster (ControlPersist=300) plus one persistent `ssh <relay> signal`
// stream; the embedded (Flutter) app has neither, so every terminal open, SOCKS
// node dial and room-info refresh paid a full cold TCP + SSH KEX + pubkey auth
// handshake — and every signaling call paid two extra RTTs (NewSession + exec).
//
// RelayPool shares one *ssh.Client per (relay, user, caller key, host-key pin)
// across every RelayClient in the process, and each pooled connection carries a
// single lazily-opened `signal` session that multiplexes resolve/punch/relay by
// ID (the same NDJSON protocol internal/server/signal.go serves).

// defaultRelayPoolIdle is how long a pooled connection may sit unused before
// the reaper closes it. It matches the desktop ControlMaster's ControlPersist=300.
const defaultRelayPoolIdle = 5 * time.Minute

// relayPoolSweep is how often the reaper checks for idle connections.
const relayPoolSweep = 30 * time.Second

// defaultRelayKeepAliveInterval is how often a pooled relay SSH connection
// sends an application-level "keepalive@openssh.com" global request (and the
// TCP keepalive period when the transport is direct TCP).
const defaultRelayKeepAliveInterval = 30 * time.Second

// defaultRelayKeepAliveTimeout bounds how long a single keepalive global
// request may wait for a reply before the connection is declared dead.
const defaultRelayKeepAliveTimeout = 10 * time.Second

// Signal stream liveness probe defaults, matching internal/device/cli.
const (
	defaultSignalPingThreshold     = 2500 * time.Millisecond
	defaultSignalIdlePingThreshold = 5 * time.Second
	defaultSignalPingTimeout       = 2500 * time.Millisecond
)

// RelayPool shares warm relay SSH connections across RelayClient instances.
//
// The zero value is a usable, empty pool. The process-wide DefaultRelayPool is
// what NewRelayClient uses unless a config names a private pool.
type RelayPool struct {
	mu       sync.Mutex
	entries  map[string]*relayConn
	inflight map[string]*dialCall
	gen      uint64
	closed   bool

	stopReaper chan struct{}
	reaperDone chan struct{}

	// Test seams (zero values fall back to production defaults).
	idleTimeout             time.Duration
	sweepInterval           time.Duration
	setupTimeout            time.Duration
	watchSetupTimeout       time.Duration
	muxSetupTimeout         time.Duration
	keepAliveInterval       time.Duration
	keepAliveTimeout        time.Duration
	signalPingThreshold     time.Duration
	signalIdlePingThreshold time.Duration
	signalPingTimeout       time.Duration
	now                     func() time.Time
	onReaperSweep           func()
	onExecStdout            func(n int)
}

func (p *RelayPool) effectiveIdleTimeout() time.Duration {
	if p != nil && p.idleTimeout > 0 {
		return p.idleTimeout
	}
	return defaultRelayPoolIdle
}

func (p *RelayPool) effectiveSweepInterval() time.Duration {
	if p != nil && p.sweepInterval > 0 {
		return p.sweepInterval
	}
	return relayPoolSweep
}

func (p *RelayPool) effectiveSetupTimeout() time.Duration {
	if p != nil && p.setupTimeout > 0 {
		return p.setupTimeout
	}
	return relaySetupTimeout
}

func (p *RelayPool) effectiveWatchSetupTimeout() time.Duration {
	if p != nil && p.watchSetupTimeout > 0 {
		return p.watchSetupTimeout
	}
	return relaySetupTimeout
}

func (p *RelayPool) effectiveMuxSetupTimeout() time.Duration {
	if p == nil {
		return relaySetupTimeout
	}
	p.mu.Lock()
	d := p.muxSetupTimeout
	p.mu.Unlock()
	if d > 0 {
		return d
	}
	return relaySetupTimeout
}

func (p *RelayPool) setMuxSetupTimeout(d time.Duration) {
	p.mu.Lock()
	p.muxSetupTimeout = d
	p.mu.Unlock()
}

func (p *RelayPool) effectiveKeepAliveInterval() time.Duration {
	if p == nil {
		return defaultRelayKeepAliveInterval
	}
	p.mu.Lock()
	d := p.keepAliveInterval
	p.mu.Unlock()
	if d > 0 {
		return d
	}
	return defaultRelayKeepAliveInterval
}

func (p *RelayPool) effectiveKeepAliveTimeout() time.Duration {
	if p == nil {
		return defaultRelayKeepAliveTimeout
	}
	p.mu.Lock()
	d := p.keepAliveTimeout
	p.mu.Unlock()
	if d > 0 {
		return d
	}
	return defaultRelayKeepAliveTimeout
}

func (p *RelayPool) effectiveSignalPingThreshold() time.Duration {
	if p == nil {
		return defaultSignalPingThreshold
	}
	p.mu.Lock()
	d := p.signalPingThreshold
	p.mu.Unlock()
	if d < 0 {
		return 0
	}
	if d > 0 {
		return d
	}
	return defaultSignalPingThreshold
}

func (p *RelayPool) effectiveSignalIdlePingThreshold() time.Duration {
	if p == nil {
		return defaultSignalIdlePingThreshold
	}
	p.mu.Lock()
	d := p.signalIdlePingThreshold
	p.mu.Unlock()
	if d < 0 {
		return 0
	}
	if d > 0 {
		return d
	}
	return defaultSignalIdlePingThreshold
}

func (p *RelayPool) effectiveSignalPingTimeout() time.Duration {
	if p == nil {
		return defaultSignalPingTimeout
	}
	p.mu.Lock()
	d := p.signalPingTimeout
	p.mu.Unlock()
	if d > 0 {
		return d
	}
	return defaultSignalPingTimeout
}

func (p *RelayPool) clockNow() time.Time {
	if p != nil && p.now != nil {
		return p.now()
	}
	return time.Now()
}

// DefaultRelayPool returns the process-wide shared pool.
func DefaultRelayPool() *RelayPool { return &defaultRelayPool }

var defaultRelayPool RelayPool

var unkeyedHostKeySeq atomic.Uint64

// hasUnkeyedHostKey reports whether cfg supplies a custom HostKey callback
// without a canonical HostKeyPin. Such callers cannot safely share a pooled
// connection because distinct closures (such as ssh.FixedHostKey for different
// keys) share the same function code pointer.
func hasUnkeyedHostKey(cfg RelayClientConfig) bool {
	return cfg.HostKeyPin == "" && cfg.HostKey != nil
}

// relayPoolKey identifies a pooled connection. Two clients that would
// authenticate to the same relay as the same principal and pin the same host key
// share one connection; anything else (a second relay, a second caller key, a
// different host-key pin, or an unkeyed custom HostKey callback) gets its own.
//
// The relay address and username are normalized to the SAME form RelayClient
// actually dials and authenticates with (see RelayClient.addr / user): a default
// port is `22` and a default user is `tunn`. Without that, a room-info call that
// names the relay as "host:22" and a terminal open that names it "host" (the
// production pair on the default port) would key to two different entries and
// miss the pool, paying a second cold handshake.
func relayPoolKey(cfg RelayClientConfig) string {
	host, port := ssh443.SplitRelay(cfg.Relay)
	if port == "" {
		port = "22"
	}
	user := cfg.User
	if user == "" {
		user = "tunn"
	}
	var pin string
	switch {
	case cfg.HostKeyPin != "":
		pin = "pin:" + cfg.HostKeyPin
	case cfg.HostKey != nil:
		// No canonical pin was provided for this custom HostKey callback:
		// mint a unique key so this caller never collides with another caller's
		// callback (e.g. two ssh.FixedHostKey closures for different keys).
		pin = "unkeyed:" + strconv.FormatUint(unkeyedHostKeySeq.Add(1), 10)
	default:
		pin = "any"
	}
	return strings.Join([]string{
		net.JoinHostPort(host, port),
		user,
		signerFingerprint(cfg.Signer),
		pin,
	}, "\x00")
}

// signerFingerprint is a short stable digest of the caller's public key, so two
// different callers never share one authenticated connection.
func signerFingerprint(s ssh.Signer) string {
	if s == nil {
		return ""
	}
	sum := sha256.Sum256(s.PublicKey().Marshal())
	return hex.EncodeToString(sum[:8])
}
