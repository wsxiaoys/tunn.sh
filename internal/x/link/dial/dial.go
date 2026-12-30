// Package dial implements `tunn dial`, the caller-side ProxyCommand agent for
// direct links. OpenSSH execs it as the `ProxyCommand` of the managed
// `Host *.tunn` block and talks to its stdin/stdout; everything tunn adds on
// the wire is the versioned, UDP/QUIC direct link (proto).
//
// It runs in three steps:
//
//  1. punch — shell out to stock ssh (`ssh <relay> punch <target>`) over a
//     short-lived ControlMaster. The node answers with its current direct
//     candidates and its inner SSH host key, and records a one-time punch token
//     the caller must present on the direct link. In parallel the caller
//     gathers its own server-reflexive mapping with STUN (a dual-STUN check
//     detects a symmetric NAT), so it can offer the node a WAN candidate.
//  2. race — dial the candidates over QUIC on the caller's own UDP socket
//     (shared with STUN and the punch probes, so LAN and WAN use the same NAT
//     mapping). Stage 1 races the node's host (LAN) candidates with a short
//     head start; stage 2 races the srflx (WAN) candidates whenever the node
//     advertises any and the caller has a srflx mapping of its own or is itself
//     symmetric — a symmetric caller has no mapping to offer, so it sprays
//     probes at the node's endpoint-independent mapping instead, which works
//     only when the node does not filter by source port; stage 3
//     asks the relay for in-room peer relays (`ssh <relay> relay <target>`) and
//     races the top ones, which splice the caller to the node without the
//     relay's data plane seeing a byte; the `ssh -W` relay fallback starts once
//     the windows elapse (or at once when WAN punching cannot help, or when the
//     relay names no in-room relay). The first path ready wins, the losers
//     closed. TUNN_PEER_RELAY=false disables stage 3.
//  3. conn — return the winning path as a net.Conn (with CloseWrite) to the
//     caller (for `tunn dial`, cmd/tunn splices OpenSSH's stdin/stdout to it).
//     The bytes are the caller's own end-to-end SSH stream; tunn never parses
//     them.
//
// The node's QUIC certificate is pinned against the host key learned over the
// relay, so a LAN or WAN impostor is rejected without trusting the network.
package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/mdns"
	"tunn.sh/internal/x/netiface"
)

// DefaultHeadStart is how long the direct LAN candidates get before the race
// escalates (to WAN punching, or straight to the relay). On a real LAN
// (1–20ms) a candidate answers well within it, so the relay is never touched.
const DefaultHeadStart = 150 * time.Millisecond

// DefaultWanWindow is how long WAN punching gets (spray + QUIC) before the
// relay fallback starts. It is only spent when the TARGET node advertises srflx
// candidates — a symmetric node advertises none and skips the stage entirely —
// while a symmetric CALLER still spends it against a cone node.
const DefaultWanWindow = 700 * time.Millisecond

// DefaultPeerRelayWindow is how long the in-room peer-relay stage gets (dial the
// top relays in parallel) before the central relay fallback starts. A room with
// no eligible relay answers the signaling after a single round trip, so the
// stage skips the wait entirely and the central relay starts at once.
const DefaultPeerRelayWindow = 600 * time.Millisecond

// DefaultActiveMigrateTimeout is the minimum 1-RTT QUIC path probe deadline
// during make-before-break active connection migration on a network change;
// higher live path RTTs scale the deadline above this floor.
const DefaultActiveMigrateTimeout = 700 * time.Millisecond

// DefaultActiveMigrateCooldown suppresses redundant active migration attempts
// immediately after a direct path was just established or migrated.
const DefaultActiveMigrateCooldown = 5 * time.Second

// DefaultLossyGraceWindow bounds how long runRace holds a QUIC winner that
// experienced handshake packet loss as a fallback while letting other in-flight
// candidates and relay escalation compete for a clean path.
const DefaultLossyGraceWindow = 1500 * time.Millisecond

// minHandshakeLossDegraded is the minimum QUIC handshake PacketsLost count
// treated as a degraded/lossy path. A single dropped Initial packet
// (PacketsLost == 1) can occur under normal transient loss or ML-KEM768
// multi-packet ClientHello fragmentation and is not treated as fatal path
// degradation, whereas >= 2 lost packets indicates sustained handshake loss.
const minHandshakeLossDegraded = 2

// defaultExitPeerRelayDirectHold bounds how long DialExitQUIC holds an early
// peer-relay/AMP winner while in-flight direct LAN/WAN candidates finish
// probing, exiting immediately when all direct candidates settle.
const defaultExitPeerRelayDirectHold = 150 * time.Millisecond

// maxPeerRelays is how many in-room relays the caller races in parallel: the
// server signals up to this many and the first whose leg completes wins.
const maxPeerRelays = 2

const (
	candidateDialTimeout = 4 * time.Second // one QUIC candidate: handshake + preface
	// lanDialTimeout bounds one LAN (host-candidate) dial: a same-LAN peer
	// answers in milliseconds, so a host candidate that does not is unreachable
	// and waiting the full WAN timeout per candidate only stalls the route.
	lanDialTimeout = 1 * time.Second
	// warmHeadStart bounds how long the warm ticket-only LAN dial (learnPeer)
	// runs ahead of the relay punch before the cold start begins: an on-LAN
	// warm hit lands in ~10–20ms, while an off-LAN caller whose cached host
	// candidates are now unreachable must not stall for lanDialTimeout first.
	warmHeadStart = 150 * time.Millisecond
	// warmLanTimeout bounds `tunn ping`'s warm ticket-only LAN dial (routeLAN):
	// an unreachable cached host with a stale ticket then fails fast into the
	// cold start instead of burning two lanDialTimeouts back to back.
	warmLanTimeout = 300 * time.Millisecond
	prefaceTimeout = 5 * time.Second // the direct-link preface exchange (rung 2)
	// rttReportTimeout bounds how long a 0-RTT winner waits for its handshake
	// to settle before the route's RTT is published (see dialWinner); past it
	// the route is reported by the next race instead of a stale sample.
	rttReportTimeout = 10 * time.Second
	// stunGatherTimeout bounds the caller's STUN gather so a slow or
	// unreachable STUN server never delays the LAN race for long: the caller
	// punches with whatever mapping (if any) it has by then.
	stunGatherTimeout = 700 * time.Millisecond
	// stunPunchWait caps how long learnPeerOpts waits on STUN before sending
	// PunchReq and allowing Relay-First Track A to proceed, so a UDP/3478-
	// blocked network never stalls cold dials for the full stunGatherTimeout.
	// Normal STUN answers in 20–150ms (well within this budget); when exceeded,
	// gatherStunClass finishes in the background to populate natCache.
	stunPunchWait = 250 * time.Millisecond
	// v6StunGrace caps how much longer IPv6 STUN may run after IPv4 STUN
	// finishes on the caller connect path, so a blackholed IPv6 path never
	// stalls IPv4 dials.
	v6StunGrace = 150 * time.Millisecond
	// v6CacheStunTimeout bounds the IPv6-only STUN probe on warm natcache hits
	// where IPv4 STUN is skipped (natCacheSymmetric / natCacheBlocked), so a
	// blackholed IPv6 network never waits the full stunGatherTimeout.
	v6CacheStunTimeout = 250 * time.Millisecond
	// punchSprayInterval paces the caller's punch probes at the node's WAN
	// candidates while it tries to open its own NAT pinhole.
	punchSprayInterval = 150 * time.Millisecond
)

// Config configures one `tunn dial` run.
type Config struct {
	Relay         string // relay ssh host (or host:port): "tunn.sh"
	Target        string // the node as ProxyCommand named it: "gpu.tunn"
	Port          string // inner ssh port (default "22")
	StunPrimary   string // STUN mapping server; "" derives from Relay, "off" disables
	StunSecondary string // second STUN server(s) for symmetric-NAT detection; "" uses defaults, "off" disables
	// Cache persists NAT, peer, and TLS session-ticket caches across dials.
	// Nil disables all cache persistence.
	Cache link.CacheStore
	// NetMonitor observes local network changes and computes interface
	// fingerprints. Nil disables network-change monitoring (natcache falls
	// back to netiface.ListMonitor()).
	NetMonitor link.NetMonitor
	// ListenUDP binds a local UDP socket (defaults to net.ListenPacket).
	// Callers outside internal/x typically wrap net.ListenPacket with
	// internal/netwin.TuneUDPBuffers.
	ListenUDP func(network, addr string) (net.PacketConn, error)
	// SocketControl, when non-nil, is passed to net.ListenConfig.Control when
	// binding local UDP sockets (when ListenUDP is nil). Intended for mobile
	// VPN socket protection (Android VpnService.protect / Darwin IP_BOUND_IF).
	SocketControl func(network, address string, c syscall.RawConn) error

	// Explicit feature flags (zero value = enabled).
	DisableResume     bool
	DisableUpgrade    bool
	DisableRelayFirst bool
	DisablePeerRelay  bool
	DisableMDNS       bool
	Disable0RTT       bool
	DisablePeerCache  bool
	DisableNATCache   bool
	// SkipDirectIPs, when non-empty, causes DialExitQUIC / runRace to skip any
	// direct candidate (LAN, WANDirect, WANPunch, and dynamic prflx) matching
	// any unmapped IP address in the slice.
	SkipDirectIPs []netip.Addr
	// ExcludePeerRelays, when non-empty in DialExitQUIC, excludes the named
	// peer/amp relays both in RelayReq.Exclude and client-side offer filtering.
	ExcludePeerRelays []string
	// PeerRelayOnly, when true in DialExitQUIC, skips all direct candidates
	// (LAN, WANDirect, WANPunch, and dynamic prflx) and immediately runs the
	// external peer-relay stage without waiting for headStart or wanWindow.
	PeerRelayOnly bool
	// DirectOnly, when true in DialExitQUIC, disables the external peer-relay
	// stage so only direct candidates (LAN, WANDirect, WANPunch, and dynamic
	// prflx) are dialed (still honoring SkipDirectIPs).
	DirectOnly bool
	// Debug enables diagnostic logging on Log (in addition to runtime SetDebug).
	Debug bool

	Log       io.Writer
	HeadStart time.Duration
	WanWindow time.Duration
	// LANDialTimeout bounds one LAN (host-candidate) probe (0 = lanDialTimeout).
	// Intended for tests/probes on loaded runners; leave zero in production.
	LANDialTimeout time.Duration
	// CarryoverTimeout bounds how long the Relay-First race (see relayfirst.go)
	// keeps the in-flight direct-wan attempt alive after the relay wins, so its
	// settled winner can carry the live session over (0 =
	// DefaultCarryoverTimeout).
	CarryoverTimeout time.Duration
	// CarryoverSwapDelay is how long carryoverSwap waits after cl.Ready()
	// before swapping an in-flight direct-wan winner onto the live session, so
	// initial SSH key exchange and auth finish on the relay without a mid-auth
	// freeze (0 = DefaultCarryoverSwapDelay; negative disables the delay).
	CarryoverSwapDelay time.Duration
	// PeerRelayWindow is how long the in-room peer-relay stage gets before the
	// central relay fallback starts (0 = DefaultPeerRelayWindow).
	PeerRelayWindow time.Duration
	// LossyGraceWindow bounds how long runRace holds a QUIC winner that
	// experienced handshake packet loss while letting clean candidates / relay
	// escalation compete (0 = DefaultLossyGraceWindow).
	LossyGraceWindow time.Duration

	// UpgradeDelay is how long the background path upgrade waits after landing
	// on the relay before its first probe (0 = DefaultUpgradeDelay).
	UpgradeDelay time.Duration
	// UpgradeWindow bounds one background upgrade race (0 = DefaultUpgradeWindow).
	UpgradeWindow time.Duration
	// UpgradeBackoff is the retry schedule after a failed upgrade probe; the
	// last entry repeats (0 = DefaultUpgradeBackoff).
	UpgradeBackoff []time.Duration
	// UpgradeCooldown is the re-arm delay after the session is detached when a
	// probe is due (0 = DefaultUpgradeCooldown).
	UpgradeCooldown time.Duration

	// PingInterval overrides the resume keepalive PING interval when > 0 and
	// less than DeadTimeout (0 = resume.ClientDefaults().PingInterval).
	PingInterval time.Duration
	// WriteProbeDelay overrides resume.ClientDefaults().WriteProbeDelay when > 0
	// (0 keeps the production default).
	WriteProbeDelay time.Duration
	// HedgeDelay overrides resume.ClientDefaults().HedgeDelay when > 0
	// (0 keeps the production default). Values >= ProbeTimeout disable hedging.
	HedgeDelay time.Duration
	// DegradeCheckInterval is how often live direct QUIC stats are polled
	// while riding a direct path (0 = DefaultDegradeCheckInterval).
	DegradeCheckInterval time.Duration
	// DegradeConfirmDelay is how long upgradeLoop waits after direct health
	// turns suspect before running a confirming SampleRTT probe (0 =
	// DefaultDegradeConfirmDelay).
	DegradeConfirmDelay time.Duration
	// DegradeBackoff is the retry schedule after a confirmed degradation could
	// not swap to a better relay/peer-relay; the last entry repeats (nil =
	// DefaultDegradeBackoff).
	DegradeBackoff []time.Duration

	// ActiveMigrateTimeout bounds the 1-RTT QUIC path probe during active
	// connection migration on a network change; a non-zero value overrides the
	// RTT-aware default (0 = scales with live RTT, floored at
	// DefaultActiveMigrateTimeout and capped at maxActiveMigrateTimeout).
	ActiveMigrateTimeout time.Duration

	// ActiveMigrateCooldown suppresses active migration on network-change /
	// Probe signals shortly after a direct link was established or migrated
	// (0 = DefaultActiveMigrateCooldown, < 0 disables cooldown).
	ActiveMigrateCooldown time.Duration

	// ColdStartBackoff is the retry schedule for transient cold-start failures
	// before a session is established (nil = defaultColdStartBackoff: 250ms, 1s;
	// an empty non-nil slice disables cold-start retries).
	ColdStartBackoff []time.Duration

	// RelayTransport provides the relay-side signaling and fallback transport.
	// Required: desktop callers pass internal/device/cli.NewTransport(...), and
	// embedded callers pass internal/device/relayssh.NewRelayClient(...).
	RelayTransport link.RelayTransport

	// OnSync, when non-nil, is called after a successful relay punch so the
	// desktop CLI can trigger a best-effort background refresh (`tunn _sync`).
	OnSync func()

	// OnHostKey, when non-nil, is called synchronously with the node's
	// canonical OpenSSH Ed25519 host key ("ssh-ed25519 <base64>") once learned
	// during transport acquisition, before Dial returns the connection.
	OnHostKey func(hostKey string)

	// Room optionally names the room for passive mDNS LAN discovery when the
	// relay is unreachable (fallback: TUNN_ROOM env, then $StateDir/daemon.json).
	Room string

	// MDNSTimeout bounds how long mDNS LAN discovery waits after a fast relay
	// failure (0 = defaultMDNSTimeout).
	MDNSTimeout time.Duration

	// OnRoute is called whenever the session's live path is set or changes: the
	// initial race winner, a resume reattach, and a background path upgrade. It
	// must not block (it runs on the race/upgrade goroutine).
	OnRoute func(link.Route)

	// OnPeerEndpoint, when non-nil, is invoked with the IP of each external
	// peer-relay offer candidate and dialed peer-relay endpoint. Direct exit
	// node IPs are not reported here because callers track the active exit
	// session's RemoteIP dynamically (clearing it on exit switch or disable).
	// Intended for callers (e.g. the TUN engine and MixedServer) that must
	// route relay endpoints directly instead of through the exit tunnel. It
	// must not block.
	OnPeerEndpoint func(netip.Addr)

	// OnLink is called with the resume transport's link state: true once the
	// session is ready on a live transport, false while it is detached and
	// redialing, and true again when it reattaches. It is level-triggered, so
	// only transitions are reported — the session survives the whole time and
	// the caller (the GUI bridge) renders "reconnecting", not "lost". It must
	// not block; nil disables it. It is never called for a session that does
	// not run on the resume engine.
	OnLink func(up bool)

	// OnReconnect, when set, is called with the resume engine's reattach
	// progress while the session's transport is detached ("dial", "reattach",
	// "backoff"), and with a zero ReconnectStatus once reattached. It must not
	// block; nil disables it.
	OnReconnect func(link.ReconnectStatus)

	// Probe, when non-nil, triggers an immediate liveness probe of the live
	// resume transport whenever a signal is received (e.g. mobile foreground
	// wake or connectivity change) and marks the runner's UDP socket for
	// rebinding on the next redial.
	Probe <-chan struct{}

	// Subscribe, when non-nil, overrides Config.NetMonitor.Subscribe for
	// probeOnNetworkChange. It exists so tests can inject link.NetChange events
	// deterministically.
	Subscribe func(context.Context) (<-chan link.NetChange, func())

	// Test seams. Nil in production, where Dial wires the real implementations.
	newSocket          func() (net.PacketConn, error)
	learnPeer          func(ctx context.Context) (peer, error)
	startRelayFn       func(ctx context.Context, ch chan<- *winner)
	hasPublicV6        func() bool
	hasLocalV6         func() bool
	mdnsTransports     []mdns.Transport
	now                func() time.Time
	newTimer           func(time.Duration) (<-chan time.Time, func() bool)
	snapshotFn         func() string
	localAddrsFn       func() []netiface.Addr
	directRemoteAddrFn func() net.Addr
	onActiveMigrate    func(ok bool)
	onRoamHandled      func()
}

// peer is what the caller learned about the node over the relay (or mDNS on the
// LAN): its direct candidates, its pinned host key, whether WAN punching is
// worth trying, and an optional off-relay LAN admission token.
type peer struct {
	cands   []link.Candidate
	hostPub ed25519.PublicKey
	wan     bool
	// resume is true when the node accepts a resume-magic preface on its
	// StreamSSH and direct-QUIC legs, so the caller may hold its session in a
	// resume.Client and survive a transport drop.
	resume bool
	// token, when non-empty, overrides r.token for direct dials (used by
	// off-relay mDNS LAN discovery to carry mdns.LANAuthToken(room)).
	token string
	// untrustedHostKey is true when hostPub was learned over an
	// unauthenticated channel (such as LAN multicast mDNS) rather than
	// relay-authenticated signaling; callers must never auto-pin such keys in
	// known_hosts.
	untrustedHostKey bool
}

// duplex is an internal alias for link.Duplex.
type duplex = link.Duplex

// Dial resolves the target, races a direct (QUIC) link against the relay
// fallback, and returns the live path as a net.Conn (with CloseWrite() error).
//
// ctx governs only setup (punch, race, and resume readiness). Once Dial returns
// a conn, the session's background loops (resume client, network-change
// watcher, path upgrade, Probe, and UDP transport) run under an internal
// session context torn down synchronously by conn.Close().
func Dial(ctx context.Context, cfg Config) (net.Conn, error) {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.RelayTransport == nil && (cfg.learnPeer == nil || cfg.startRelayFn == nil) {
		return nil, errors.New("tunn.sh: RelayTransport is required")
	}
	port := cfg.Port
	if port == "" {
		port = "22"
	}
	r := &runner{
		cfg:          cfg,
		transport:    cfg.RelayTransport,
		port:         port,
		upgradeKick:  make(chan struct{}, 1),
		degradeWake:  make(chan struct{}, 1),
		udpTransport: udpTransport{newSocket: cfg.newSocket, listenUDP: cfg.ListenUDP, socketControl: cfg.SocketControl, hasPublicV6: cfg.hasPublicV6, hasLocalV6: cfg.hasLocalV6},
	}
	return r.dial(ctx)
}

// runner holds the state for one `tunn dial` invocation.
//
// Lock hierarchy:
//   - Outer lock: raceMu (serializes transport races, upgrades, migrations, and
//     downgrades).
//   - Leaf locks (never nested with each other, never call back into runner or
//     resume.Client): logMu, udpTransport.udpMu, waiter.mu, health.mu,
//     upgradeProbeMu, activeMigrateMu, carryoverMu, redialMu, stunMu, pathCtrl.mu.
//   - Per-race lock: raceRun.mu (independent per-race state).
//   - Lock-free atomics: activeDirect, activePeerRelayPipe, portHops,
//     detachAt, curRun, no0RTT, noHairpin.
type runner struct {
	cfg       Config
	transport link.RelayTransport
	port      string
	token     string

	udpTransport
	// activeDirect holds the live pathDirect *quicPipe (nil when the session is
	// on relay/peer-relay or detached).
	activeDirect atomic.Pointer[quicPipe]
	// activePeerRelayPipe holds the live pathPeerRelay *quicPipe (nil when the
	// session is on direct/relay or detached). Kept separate from activeDirect
	// so direct-only operations (tryActiveMigrate, tryPortHop,
	// bind0RTTRouteReport) never touch a peer-relay connection.
	activePeerRelayPipe atomic.Pointer[quicPipe]
	// portHops counts source-port hops attempted on the current direct-path
	// lifetime, bounding the degrade-time hop before the relay downgrade.
	portHops atomic.Int32
	// pathCtrl owns path tier, routeKind, parkedRoute, linkDown, strategic cooldowns,
	// roam epoch dedup, and single route publication exit (leaf lock pathCtrl.mu).
	pathCtrl pathController
	// detachAt holds the UnixNano timestamp when the current detached reconnect
	// cycle began (0 while connected), so repeated backoff redials against an
	// offline node do not retire a healthy relay connection dialed after the
	// detach.
	detachAt atomic.Int64
	// waiter signals a route's goroutine when the node's direct PunchPing
	// arrives on the shared socket, before the relay's PunchResp returns.
	waiter punchWaiter
	tlsx   *tls.Config
	// dialFn overrides the QUIC dial in probeQUIC; nil uses tr.Dial. It exists
	// so a test can inject a slow handshake and pin the RTT measurement window
	// to the preface exchange that follows it.
	dialFn func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error)
	// now, newTimer, snapshotFn, localAddrsFn, directRemoteAddrFn,
	// onStunGather, and invalidateNAT64 are optional test seams (default
	// time.Now, time.NewTimer, netmon.Fingerprint, netiface.ListMonitor, nil,
	// nil, netiface.InvalidateNAT64).
	now                func() time.Time
	newTimer           func(time.Duration) (<-chan time.Time, func() bool)
	snapshotFn         func() string
	localAddrsFn       func() []netiface.Addr
	directRemoteAddrFn func() net.Addr
	onStunGather       func(context.Context)
	invalidateNAT64    func()
	onCarryoverAccept  func(candRTT, liveRTT time.Duration, hasLoss bool, packetsLost, lostBefore uint64)

	// curRun is the active raceRun, replaced whenever a race (or early-winner
	// adoption) starts. Late goroutines from an earlier race keep their own
	// *raceRun pointer and never touch curRun.
	curRun atomic.Pointer[raceRun]

	// raceMu serializes transport races (the resume reconnect and the
	// background path upgrade) so they never overlap on runner state.
	raceMu sync.Mutex
	// logMu serializes writes to cfg.Log: several probe/relay goroutines call
	// dbg concurrently, and cfg.Log may be a non-thread-safe writer (a test's
	// *bytes.Buffer).
	logMu sync.Mutex
	// upgradeKick wakes the background upgrade loop immediately (buffered 1)
	// when the live path falls back to a slower tier, so the re-probe does not
	// wait out the loop's current backoff or cooldown. Nil when no loop is
	// running; kickUpgrade tolerates that.
	upgradeKick chan struct{}
	// degradeWake wakes upgradeLoop immediately (buffered 1) when
	// observeDirectRTT sees a degraded RTT sample on pathDirect. Nil-safe.
	degradeWake chan struct{}
	// health tracks transient direct link liveness and packet-loss sampling
	// (internally guarded by health.mu, strictly a leaf lock).
	health directHealth

	// upgradeProbeMu guards the active probeUpgrade's cancel func (leaf lock)
	// so a transport detach or foreground redial can abort an in-flight
	// background upgrade probe immediately instead of blocking on raceMu.
	upgradeProbeMu     sync.Mutex
	upgradeProbeSeq    uint64
	upgradeProbeCancel context.CancelFunc

	// activeMigrateMu guards the in-flight background active migration's
	// cancel func and completion channel (leaf lock) so a new roam epoch,
	// foreground redial, or shutdown can preempt path.Probe immediately and
	// release raceMu.
	activeMigrateMu     sync.Mutex
	activeMigrateSeq    uint64
	activeMigrateCancel context.CancelFunc
	activeMigrateDone   chan struct{}

	// carryoverMu guards the active Relay-First carryover directTracker's
	// cancel func (leaf lock) so a foreground redial can abort obsolete
	// background carryover tracks immediately without blocking.
	carryoverMu     sync.Mutex
	carryoverSeq    uint64
	carryoverCancel context.CancelFunc

	// redialMu guards the active redialWithReason's cancel func (leaf lock) so
	// a new non-empty roamEpoch can abort a stale redial immediately instead
	// of waiting out learn/race timeouts on a dead network.
	redialMu     sync.Mutex
	redialSeq    uint64
	redialCancel context.CancelFunc

	// stunMu guards the active or detached background gatherStunClass's cancel
	// func and completion channel (leaf lock) so a subsequent learnPeerOpts,
	// rebind, or UDP teardown cancels and awaits any prior gather before
	// starting a new stunReader on the same udpBundle.
	stunMu     sync.Mutex
	stunSeq    uint64
	stunCancel context.CancelFunc
	stunDone   chan struct{}

	// resumeMode is set once the punch has confirmed the node supports the
	// resume engine: the caller then holds its stdio with a resume.Client and
	// re-races on every transport drop.
	resumeMode bool
	// exitMode is set by DialExitQUIC: dials use DirectALPNExit with
	// SessionTicketsDisabled, skip openDirectRung3, and return the raw
	// *quic.Conn on winner.qconn without central relay or resume.
	exitMode bool
	// lastPeer is the most recently learned peer, kept so a resume reconnect can
	// still try its known candidates when a re-punch fails (a transient relay
	// outage, or the caller having been revoked) rather than retrying the relay
	// until the grace window expires.
	lastPeer peer
	// earlyW is a winner learnPeer established from the local peer cache: the
	// node's direct PunchPing proved the path open before the relay's PunchResp
	// returned. run() takes it and skips the race; nil otherwise.
	earlyW *winner
	// no0RTT disables 0-RTT DialEarly for subsequent dials in this runner once
	// an unsettled 0-RTT winner failed to complete its handshake within
	// wanWindow (e.g. a VPN/MTU blackhole that passes small PunchPing packets
	// but drops QUIC handshake datagrams), so redial does not repeat the false
	// win.
	no0RTT atomic.Bool
	// srflx and srflx6 are the caller's own server-reflexive mappings (IPv4 and
	// IPv6), learned with the punch, so punch signaling and peer-relay signaling
	// can offer them to the node / R for bidirectional punch spray.
	srflx  *link.Candidate
	srflx6 *link.Candidate
	// noHairpin is true when natCache reported NoHairpin for this network,
	// meaning same-public-IPv4 WAN punches cannot loop back through the NAT
	// and should be skipped.
	noHairpin atomic.Bool
	// carryoverEpoch captures the roamEpoch at the start of relayFirstRace so
	// carryoverSwap can abort immediately if a network roam occurred before the
	// carryover swap lands.
	carryoverEpoch    atomic.Uint64
	carryoverEpochSet atomic.Bool

	// sessCtx and sessCancel govern long-lived session background work (UDP
	// transport, resume client, network-change watcher, upgrade loop, carryover
	// direct tracks, 0-RTT watchdog) independently of the setup ctx passed to
	// Dial. Cancelled synchronously by conn.Close() or on setup failure.
	sessCtx    context.Context
	sessCancel context.CancelFunc
}

// sessionCtx returns r.sessCtx when set (during Dial), or fallback otherwise
// (e.g. unit tests constructing a runner directly).
func (r *runner) sessionCtx(fallback context.Context) context.Context {
	if r.sessCtx != nil {
		return r.sessCtx
	}
	return fallback
}

// directFlags is the flags byte this caller writes in a direct-link hello:
// DirectFlagResume when it holds its stdio with the resume engine.
func (r *runner) directFlags() byte {
	var flags byte
	if r.resumeMode {
		flags = link.DirectFlagResume
	}
	return flags
}

// counter tracks launched vs finished attempts and whether the relay fallback
// has been reached, so the race can report "no path to the node" instead of
// blocking forever when every candidate and the relay fail.
type counter struct {
	mu        sync.Mutex
	launched  int
	finished  int
	relayDone bool
	closed    bool
	done      chan struct{}
}

func newCounter() *counter { return &counter{done: make(chan struct{})} }

func (c *counter) launch() {
	c.mu.Lock()
	c.launched++
	c.mu.Unlock()
}

func (c *counter) finish() {
	c.mu.Lock()
	c.finished++
	c.maybeDone()
	c.mu.Unlock()
}

func (c *counter) relayStarted() {
	c.mu.Lock()
	c.relayDone = true
	c.maybeDone()
	c.mu.Unlock()
}

func (c *counter) maybeDone() {
	if !c.closed && c.relayDone && c.finished >= c.launched {
		c.closed = true
		close(c.done)
	}
}

// winner is a ready path.
type winner struct {
	kind      string
	relayName string
	amp       bool
	rw        duplex
	// qconn holds the raw QUIC connection when runner.exitMode is true (rw is
	// nil in that case).
	qconn *quic.Conn
	// peerIP is the underlying peer IP targeted by this path (the relay
	// candidate IP for a peer-relay winner, or the UDP remote IP for a direct
	// winner).
	peerIP netip.Addr
	// rtt is the candidate path's measured latency: the post-handshake direct
	// preface round trip (WriteDirectHello → ReadDirectAck) on the already
	// established QUIC connection, i.e. one end-to-end RTT. It deliberately
	// excludes the QUIC + TLS handshake so it is comparable to the live relay's
	// 1-RTT resume PING/PONG sample (resume.Client.SampleRTT), which the
	// background upgrade's speed-selection policy compares it against.
	rtt time.Duration
	// rttPending marks a winner whose rtt is not a latency sample yet: a 0-RTT
	// dial returns before the handshake settles, so its elapsed time is not the
	// path's RTT. The connect itself is done — the caller's first byte rode the
	// 0-RTT flight — so reportRoute defers the route report until the handshake
	// finishes and the real value is known (see bind0RTTRouteReport).
	rttPending bool
	// dialStart records when the QUIC handshake started for an unsettled 0-RTT
	// winner so bind0RTTRouteReport can compute the settled handshake RTT once
	// the winner is actually adopted as the active direct transport.
	dialStart time.Time
	// handshakeDone and earlySettled are set on an unsettled 0-RTT winner so a
	// caller can bound how long it waits for the peer's QUIC handshake (or a
	// 0-RTT-rejected 1-RTT recovery) before closing the dead link and falling
	// back to the relay. Both are nil once the handshake is already complete.
	handshakeDone <-chan struct{}
	earlySettled  <-chan struct{}
	// handshakeLost records qconn.ConnectionStats().PacketsLost observed
	// immediately after a completed 1-RTT QUIC handshake (0 for 0-RTT unsettled
	// winners or non-QUIC paths).
	handshakeLost uint64
	// onClose runs best-effort teardown (such as sending GeneveUnbind) when a
	// qconn-backed exit winner loses a race or is closed before ExitConn handoff.
	onClose func()
}

func (w *winner) close() {
	if w == nil {
		return
	}
	if w.rw != nil {
		_ = w.rw.Close()
		return
	}
	if w.qconn != nil {
		_ = w.qconn.CloseWithError(0, "")
	}
	if w.onClose != nil {
		w.onClose()
	}
}

// isHandshakeLossy reports whether the winner suffered multi-packet QUIC
// handshake loss (>= minHandshakeLossDegraded). A single lost Initial packet
// (handshakeLost == 1) is tolerated as transient loss.
func (w *winner) isHandshakeLossy() bool {
	return w != nil && w.handshakeLost >= minHandshakeLossDegraded
}

type attempt struct {
	cancel context.CancelFunc
	w      atomic.Pointer[winner]
	quic   atomic.Pointer[quic.Conn]
}

// debugEnabled is a process-wide dynamic debug switch (controlled via SetDebug)
// that enables runner.dbg output alongside the TUNN_DEBUG environment variable.
var debugEnabled atomic.Bool

// SetDebug dynamically enables or disables diagnostic logging in runner.dbg
// without requiring the TUNN_DEBUG environment variable.
func SetDebug(on bool) {
	debugEnabled.Store(on)
}

// DebugEnabled reports whether dynamic diagnostic logging is enabled.
func DebugEnabled() bool {
	return debugEnabled.Load()
}

// dbg logs a diagnostic when Config.Debug or SetDebug(true) is set (never on stdout).
func (r *runner) dbg(format string, args ...any) {
	if !r.cfg.Debug && !DebugEnabled() {
		return
	}
	r.logMu.Lock()
	defer r.logMu.Unlock()
	fmt.Fprintf(r.cfg.Log, "tunn.sh: "+format+"\n", args...)
}

// warn logs a line unconditionally (never on stdout): for the few fallbacks
// whose reason a user has to see without TUNN_DEBUG.
func (r *runner) warn(format string, args ...any) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	fmt.Fprintf(r.cfg.Log, "tunn.sh: "+format+"\n", args...)
}

// warnPunchDenied reports a punch the relay refused for authorization. The dial
// falls back to the relay either way, but a denial says this caller may not
// reach that node at all (link.ErrCodeDenied: the key is in no room, or the
// target is not one it may reach) — a configuration fact, not a direct path
// that merely lost a race — so it is worth one visible line at default
// verbosity. Every other punch failure stays a dbg line, since a direct-path
// miss is routine. Without this, a denied punch relays in total silence and
// looks exactly like a slow direct path.
func (r *runner) warnPunchDenied(err error) {
	if !errors.Is(err, link.ErrTargetDenied) {
		return
	}
	r.warn("punch denied by the relay (%v); using the relay", err)
}

// raceRun holds the per-race mutable state for a single transport race. Each
// race creates a fresh raceRun so late goroutines from an earlier race (probes,
// relay fallback, or Relay-First direct tracks) only ever touch their own dead
// run and can never disturb a later race.
type raceRun struct {
	mu       sync.Mutex
	attempts []*attempt
	aborted  bool
	chosen   atomic.Pointer[winner]
	// relayErr is the relay fallback's own failure for this race, so a race
	// that ends with no winner can surface the server's real message
	// (unknown/offline/denied target) instead of a generic "no path" line.
	// Guarded by mu (set from the relay goroutine, read on the race goroutine).
	relayErr error
	// allowRelay records whether this race has a central-relay fallback so
	// peer-relay failure logs only append "(using the relay)" when true.
	allowRelay bool
	// rejected counts candidates that answered during this race but were
	// rejected in-race (e.g. by acceptDirect or handshake packet loss).
	rejected atomic.Int32
	// acceptDirect is an optional immutable filter set by runRace before any
	// probe goroutine starts; when non-nil, direct/direct-wan probes that fail
	// it are discarded without claiming chosen or aborting in-flight peers.
	acceptDirect func(*winner) bool
	// onPeerRelayRejected is an optional callback invoked when an in-race
	// peer-relay/AMP candidate is rejected by acceptDirect so its relay name can
	// enter cooldown instead of starving subsequent probes.
	onPeerRelayRejected func(relayName string)
	// allowBlindPeerRelaySRFLX permits dialing peer-relay/AMP srflx candidates
	// even when the caller skipped STUN (e.g. PeerRelayOnly / skipLearn).
	allowBlindPeerRelaySRFLX bool
	// callerSrflx is an immutable snapshot of runner.srflx taken when the race
	// starts so background carryover tracks (e.g. Relay-First Track C) never
	// read runner.srflx concurrently with a later redial's learnPeerOpts.
	callerSrflx *link.Candidate
	// carryBundle holds the UDP bundle used by a Relay-First race's in-flight
	// carryover tracks. Detached from runner.udpTransport when relay/peer-relay
	// wins so a subsequent redialWithReason cannot disturb or be retained by a
	// late carryover winner.
	carryBundle *udpBundle
	// skipPeerRelays, when non-empty, names peer relays to omit (the active
	// peer relay plus any recently degraded peer relays still in cooldown).
	skipPeerRelays map[string]bool
	// lossyFallback holds the first QUIC winner that completed with
	// handshakeLost > 0 while no clean winner has claimed chosen yet. Guarded
	// by mu. When populated, lossyNotify is signaled so runRace can arm a
	// bounded grace window while letting clean candidates / relay compete.
	lossyFallback *winner
	lossyNotify   chan struct{}
	// deferPeerRelay holds an early peer-relay winner while direct candidates
	// finish (bounded by defaultExitPeerRelayDirectHold), guarded by mu.
	deferPeerRelay    bool
	directStageDone   <-chan struct{}
	deferredPeerRelay *winner
	peerRelayNotify   chan struct{}
}

func normalizePeerRelayName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func normalizePeerRelaySet(in map[string]bool) map[string]bool {
	if len(in) == 0 {
		return nil
	}
	var out map[string]bool
	for raw, skip := range in {
		if !skip {
			continue
		}
		name := normalizePeerRelayName(raw)
		if name == "" {
			continue
		}
		if out == nil {
			out = make(map[string]bool, len(in))
		}
		out[name] = true
	}
	return out
}

func (run *raceRun) shouldSkipPeerRelay(name string) bool {
	if run == nil || len(run.skipPeerRelays) == 0 {
		return false
	}
	norm := normalizePeerRelayName(name)
	if norm == "" {
		return false
	}
	if run.skipPeerRelays[norm] {
		return true
	}
	for raw, skip := range run.skipPeerRelays {
		if skip && normalizePeerRelayName(raw) == norm {
			return true
		}
	}
	return false
}

func (run *raceRun) excludedPeerRelays() []string {
	if run == nil || len(run.skipPeerRelays) == 0 {
		return nil
	}
	var seen map[string]struct{}
	for raw, skip := range run.skipPeerRelays {
		if !skip {
			continue
		}
		name := normalizePeerRelayName(raw)
		if name == "" {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(run.skipPeerRelays))
		}
		seen[name] = struct{}{}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (r *runner) setCarryoverCancel(cancel context.CancelFunc) uint64 {
	r.carryoverMu.Lock()
	r.carryoverSeq++
	seq := r.carryoverSeq
	prev := r.carryoverCancel
	r.carryoverCancel = cancel
	r.carryoverMu.Unlock()
	if prev != nil {
		prev()
	}
	return seq
}

func (r *runner) clearCarryoverCancel(seq uint64) {
	r.carryoverMu.Lock()
	if r.carryoverSeq == seq {
		r.carryoverCancel = nil
	}
	r.carryoverMu.Unlock()
}

func (r *runner) cancelCarryover() {
	r.carryoverMu.Lock()
	cancel := r.carryoverCancel
	r.carryoverCancel = nil
	r.carryoverMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// newRace installs a fresh raceRun as the runner's active run and returns it.
func (r *runner) newRace() *raceRun {
	run := &raceRun{callerSrflx: r.srflx}
	r.curRun.Store(run)
	return run
}

// relayFailure returns the relay fallback's own error when it carries a message
// worth surfacing, and nil when it says nothing more than "the relay did not
// answer" (bare io.EOF, a canceled/expired context, or an empty message). The
// race uses a non-nil result in place of its generic "no path" error, so the
// server's real refusal (unknown/offline/denied target) reaches the user.
func (run *raceRun) relayFailure() error {
	run.mu.Lock()
	err := run.relayErr
	run.mu.Unlock()
	if err == nil || strings.TrimSpace(err.Error()) == "" {
		return nil
	}
	if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}
