// Package listener implements the callee-side direct-link engine for tunn.sh:
// a single shared UDP socket demultiplexed into STUN keepalive, UDP punch
// probes, QUIC (tunn-direct/3 + tunn-exit/1), and Geneve peer-relay splicing,
// plus mDNS LAN advertising and the session-resume server manager.
package listener

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/link/internal/mdns"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/portmap"
	"tunn.sh/internal/x/stun"
)

const (
	// directPrefaceTimeout bounds how long a direct connection may take to
	// finish its preface exchange before the listener hangs up, so a port
	// scanner or a stray service cannot pin a goroutine.
	directPrefaceTimeout = 5 * time.Second

	// punchTokenTTL is how long a recorded punch token admits a probe or a
	// QUIC session. Short: it is spent within the race window, and a stale
	// token must not reopen a path.
	punchTokenTTL = 15 * time.Second
	// punchTokenMax bounds a recorded token and a token presented on the wire.
	punchTokenMax = link.MaxPunchToken
	// punchSprayInitial and punchSprayInterval pace the listener's probe spray
	// at the caller's candidates: the first retry follows after
	// punchSprayInitial (25ms), then the interval doubles (50ms), then it caps
	// at punchSprayInterval (100ms) for the rest of the ~1.5s window, stopping
	// early once a probe is answered or the QUIC session lands.
	punchSprayInitial  = 25 * time.Millisecond
	punchSprayInterval = 100 * time.Millisecond
	punchSprayDuration = 1500 * time.Millisecond
	// punchProbeMax bounds a received probe datagram (magic + version + kind +
	// token).
	punchProbeMax = len(link.PunchMagic) + 2 + punchTokenMax

	// stunKeepalive is how often the listener re-binds its srflx mapping so the
	// NAT keeps the pinhole open and the lease stays current.
	stunKeepalive = 25 * time.Second
	// stunRefreshTimeout bounds one STUN gather so an unreachable server never
	// wedges the keepalive loop (and never blocks the relay connect).
	stunRefreshTimeout = 4 * time.Second

	// defaultVerifyRate and defaultVerifyBurst bound incoming unvalidated QUIC
	// handshakes before Transport.VerifySourceAddress triggers QUIC Retry.
	defaultVerifyRate  = 32
	defaultVerifyBurst = 64

	// defaultMaxUnauthHandshakes caps concurrent QUIC connections that have not
	// yet completed authentication (AcceptStream + token/ticket/relay match).
	defaultMaxUnauthHandshakes = 64
)

// ExitHandler handles authenticated DirectALPNExit ("tunn-exit/1") QUIC
// connections. The listener validates and consumes the punch/LAN token and
// accepts Stream 0 before invoking ServeExit; the handler must call
// onAuthSuccess once Stream 0 authentication completes so the unauthenticated
// handshake slot is released.
type ExitHandler interface {
	ServeExit(ctx context.Context, conn *quic.Conn, stream0 *quic.Stream, pathKind string, onAuthSuccess func())
}

// ExitHandlerFunc adapts a plain function to ExitHandler.
type ExitHandlerFunc func(ctx context.Context, conn *quic.Conn, stream0 *quic.Stream, pathKind string, onAuthSuccess func())

// ServeExit calls f(ctx, conn, stream0, pathKind, onAuthSuccess).
func (f ExitHandlerFunc) ServeExit(ctx context.Context, conn *quic.Conn, stream0 *quic.Stream, pathKind string, onAuthSuccess func()) {
	f(ctx, conn, stream0, pathKind, onAuthSuccess)
}

// StunConfig configures the listener's STUN gather/keepalive: Primary is leg 0,
// the mapping server the listener learns its srflx from ("" or "off" disables
// WAN STUN entirely); Secondaries is the ordered list of additional STUN
// servers compared against Primary to vote the NAT class.
type StunConfig struct {
	Primary     string
	Secondaries []string
}

// disabled reports whether WAN STUN is turned off.
func (c StunConfig) disabled() bool { return c.Primary == "" || c.Primary == "off" }

// Config configures a direct-link Listener.
type Config struct {
	// HostKey is the node's persistent ed25519 private key used for the QUIC
	// TLS 1.3 certificate, deterministic QUIC reset/token keys, PunchResp
	// HostKey, and mDNS advertisement.
	HostKey ed25519.PrivateKey

	// Port pins the unified UDP socket to a fixed port (1-65535). Zero binds an
	// ephemeral port and falls back to a non-nil relay-only Listener on bind or
	// QUIC startup failure; non-zero fails New with an error instead.
	Port int

	// StunPrimary, StunSecondary, and RelayHost configure WAN STUN via
	// stun.ResolveLegs. If Stun.Primary is already set directly, Stun takes
	// precedence.
	StunPrimary   string
	StunSecondary string
	RelayHost     string
	Stun          StunConfig

	// Advertise overrides the listener's advertised candidates with a single
	// "host:port", "host:<host:port>", or "srflx:<host:port>" candidate (used
	// by fault-injection harnesses to steer UDP through a proxy). Replaces
	// TUNN_DIRECT_ADVERTISE.
	Advertise string

	// DisablePeerRelay opts out of serving as an in-room Geneve peer relay.
	DisablePeerRelay bool

	// DisableExit refuses DirectALPNExit ("tunn-exit/1") connections. Kept
	// separate from DisablePeerRelay.
	DisableExit bool

	// DisableMDNS disables mDNS LAN peer advertising/discovery. Replaces
	// TUNN_MDNS / NoMDNS.
	DisableMDNS bool

	// DisablePortMap disables automatic router UDP port mapping (PCP, NAT-PMP,
	// UPnP IGD). Port mapping is also disabled automatically when WAN STUN is
	// disabled or Advertise is set.
	DisablePortMap bool

	// PortMap optionally supplies base configuration for the automatic router
	// port mapper (e.g. LookupGateway, GatewayPort, Lifetime, ProbeTimeout).
	// Port, Log, and OnChange are always filled by the listener. Nil uses
	// defaults.
	PortMap *portmap.Config

	// DisableResume disables the session-resume manager. When false (default),
	// New starts the resume.Manager accept loop immediately.
	DisableResume bool

	// ResumeGraceTTL overrides the default resume session grace TTL when > 0.
	// Replaces TUNN_RESUME_GRACE_TTL.
	ResumeGraceTTL time.Duration

	// PrefaceTimeout bounds how long a direct QUIC connection may take to open
	// its first stream (0 defaults to 5s).
	PrefaceTimeout time.Duration

	// NetMonitor observes local network changes (interface switches, wake).
	// Nil disables network-change monitoring.
	NetMonitor link.NetMonitor

	// ListenUDP overrides net.ListenPacket when binding the shared UDP socket
	// (e.g. so the host can tune OS UDP buffers). Nil uses net.ListenPacket.
	ListenUDP func(network, address string) (net.PacketConn, error)

	// Log receives diagnostic messages. Nil discards.
	Log io.Writer

	// OnStream serves an authenticated direct QUIC stream or accepted resumed
	// session.
	OnStream func(ctx context.Context, c net.Conn)

	// OnDiagStream serves a DirectFlagDiag diagnostic stream.
	OnDiagStream func(ctx context.Context, c net.Conn)

	// ExitHandler serves authenticated DirectALPNExit connections.
	ExitHandler ExitHandler

	// OnExitStream is a function-callback alternative to ExitHandler (used when
	// ExitHandler is nil).
	OnExitStream func(ctx context.Context, conn *quic.Conn, stream0 *quic.Stream, pathKind string, onAuthSuccess func())

	// OnStatus mirrors the listener's live NAT class, UDP port, and candidate
	// count whenever they change.
	OnStatus func(natClass string, port int, candCount int)

	// OnUpdate is called whenever the listener's advertised candidates or NAT
	// class change (e.g. STUN refresh or network change).
	OnUpdate func()

	// mdnsTransports injects in-memory mDNS transports for in-package tests.
	mdnsTransports []mdns.Transport

	// newPortMapper injects a mock portMapper for in-package tests.
	newPortMapper func(portmap.Config) portMapper
}

// tokenTable records the short-lived punch tokens handed to callers over the
// relay (StreamPunch) that admit a UDP probe or a QUIC direct session. It is
// bounded and prunes expired entries on every access, so a flood of punch
// requests cannot grow it without limit.
type tokenTable struct {
	mu  sync.Mutex
	m   map[string]time.Time
	ttl time.Duration
	max int
}

func newTokenTable(ttl time.Duration, max int) *tokenTable {
	return &tokenTable{m: map[string]time.Time{}, ttl: ttl, max: max}
}

// add records tok with a fresh TTL, evicting expired entries and, if still at
// the cap, an arbitrary live one.
func (t *tokenTable) add(tok string) {
	if tok == "" || len(tok) > punchTokenMax {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked()
	if len(t.m) >= t.max {
		for k := range t.m {
			delete(t.m, k)
			break
		}
	}
	t.m[tok] = time.Now().Add(t.ttl)
}

// use reports whether tok is live, consuming it (one-time) when it is.
func (t *tokenTable) use(tok string) bool {
	if tok == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	exp, ok := t.m[tok]
	if !ok || time.Now().After(exp) {
		delete(t.m, tok)
		return false
	}
	delete(t.m, tok)
	return true
}

// valid reports whether tok is live without consuming it (for probes, which
// must not spend the token before the QUIC session uses it).
func (t *tokenTable) valid(tok string) bool {
	if tok == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	exp, ok := t.m[tok]
	if !ok || time.Now().After(exp) {
		delete(t.m, tok)
		return false
	}
	return true
}

func (t *tokenTable) pruneLocked() {
	now := time.Now()
	for k, exp := range t.m {
		if now.After(exp) {
			delete(t.m, k)
		}
	}
}

// Listener is the callee-side direct-link engine, bound once for the life of
// the process (so a caller's direct session survives a relay reconnect and
// STUN/punch/QUIC share the exact same NAT mapping):
//
//   - a single UDP socket, demultiplexed by first bytes into Geneve peer-relay
//     datagrams, STUN responses, UDP punch probes, and QUIC packets;
//   - a persistent STUN keepalive that learns/refreshes the srflx candidate and
//     notifies OnUpdate / OnStatus whenever it changes;
//   - an optional mDNS LAN advertiser;
//   - a session-resume manager shared across direct QUIC and central-relay legs.
//
// When Port == 0 and UDP/QUIC bind fails, New returns a non-nil relay-only
// Listener (Port() == 0, Candidates() == nil) so central-relay ServeResume and
// revocation still operate on UDP-restricted hosts.
//
// Concurrency and lock ordering:
//
// Listener holds no mutex of its own; each concurrency domain is encapsulated
// in a sub-component that exclusively guards its own fields:
//   - tokens (*tokenTable): punch token table (tokens.mu, leaf)
//   - relays (*relayTable): Geneve VNI forwarding table (relays.mu -> relaySlot.mu)
//   - punch (punchTable): active sprays & prflx cache (punch.mu -> tokens.mu, relays.mu)
//   - tickets (ticketKeyState): rung-3 TLS ticket key rotation (tickets.mu, leaf)
//   - stun (stunState): STUN transactions & published srflx/NAT state
//     (stun.mu -> stun.stateMu; stun.cancelMu is a leaf)
//   - pm (portmapState): router port-mapping state & lifecycle (pm.mu, leaf)
//   - mdns (mdnsState): room-scoped LAN token & mDNS service (mdns.mu, leaf)
//   - admission (quicAdmission): QUIC Retry rate limiter & unauth handshake cap
//     (admission.mu, leaf)
type Listener struct {
	hostPriv    ed25519.PrivateKey
	hostKeyLine string
	log         io.Writer

	pc           net.PacketConn // unified UDP socket; nil in relay-only mode
	port         int
	quicTr       *quic.Transport
	quicLn       *quic.EarlyListener
	genevePC     *geneve.PacketConn
	geneveBinder *geneve.Binder
	relayTr      *quic.Transport
	relayLn      *quic.EarlyListener

	tokens    *tokenTable
	relays    *relayTable // Geneve VNI forwarding slots this listener arms as R
	punch     punchTable
	tickets   ticketKeyState
	stun      stunState
	pm        portmapState
	mdns      mdnsState
	admission quicAdmission
	resume    *resume.Manager

	advertise        *link.Candidate
	prefaceTimeout   time.Duration
	disablePeerRelay bool
	exitEnabled      bool

	onStream     func(ctx context.Context, c net.Conn)
	onDiagStream func(ctx context.Context, c net.Conn)
	exitHandler  ExitHandler
	onStatus     func(natClass string, port int, candCount int)

	// onUpdate is called whenever candidates or NAT classification change.
	onUpdate func()

	closed    chan struct{}
	closeOnce sync.Once
}

// New constructs a Listener, binding its unified UDP socket and QUIC listeners
// (and starting the session-resume manager unless DisableResume is set).
//
// When cfg.Port == 0, UDP/QUIC bind failures are logged and New returns a
// non-nil relay-only Listener (Port() == 0, Candidates() == nil) with err == nil
// so central-relay ServeResume and revocation still work on UDP-restricted
// hosts. When cfg.Port > 0, bind/QUIC failures return a non-nil error.
// Out-of-range ports (< 0 or > 65535) always return an error.
func New(cfg Config) (*Listener, error) {
	if cfg.Port < 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("direct listener: invalid port %d (must be 0 or 1-65535)", cfg.Port)
	}
	log := cfg.Log
	if log == nil {
		log = io.Discard
	}
	prefaceTimeout := cfg.PrefaceTimeout
	if prefaceTimeout <= 0 {
		prefaceTimeout = directPrefaceTimeout
	}
	exitHandler := cfg.ExitHandler
	if exitHandler == nil && cfg.OnExitStream != nil {
		exitHandler = ExitHandlerFunc(cfg.OnExitStream)
	}
	var adv *link.Candidate
	if c, ok := ParseAdvertise(cfg.Advertise); ok {
		adv = &c
	}

	l := &Listener{
		hostPriv:         cfg.HostKey,
		hostKeyLine:      formatSSHAuthorizedEd25519(cfg.HostKey),
		log:              log,
		tokens:           newTokenTable(punchTokenTTL, punchTokenMax),
		advertise:        adv,
		prefaceTimeout:   prefaceTimeout,
		disablePeerRelay: cfg.DisablePeerRelay,
		exitEnabled:      !cfg.DisableExit,
		onStream:         cfg.OnStream,
		onDiagStream:     cfg.OnDiagStream,
		exitHandler:      exitHandler,
		onStatus:         cfg.OnStatus,
		onUpdate:         cfg.OnUpdate,
		closed:           make(chan struct{}),
	}
	l.mdns.enabled = !cfg.DisableMDNS
	l.mdns.transports = cfg.mdnsTransports
	if cfg.NetMonitor != nil {
		l.stun.subscribeNetmon = cfg.NetMonitor.Subscribe
	}

	if !cfg.DisableResume {
		l.resume = resume.NewManager(resumeServerConfig(cfg.ResumeGraceTTL))
		go l.acceptResumed(l.resume)
	}

	sc := cfg.Stun
	if sc.Primary == "" {
		primary, secondaries := stun.ResolveLegs(stun.LegsConfig{
			Primary:   cfg.StunPrimary,
			Secondary: cfg.StunSecondary,
			RelayHost: cfg.RelayHost,
		})
		sc = StunConfig{Primary: primary, Secondaries: secondaries}
	}

	pc, port, err := bindUDPPort(cfg.Port, cfg.ListenUDP)
	if err != nil {
		if cfg.Port > 0 {
			_ = l.Close()
			return nil, fmt.Errorf("direct listener: bind udp :%d: %w", cfg.Port, err)
		}
		fmt.Fprintf(log, "tunn.sh: direct listener: %v (direct links disabled)\n", err)
		return l, nil
	}
	l.pc = pc
	l.port = port
	l.relays = newRelayTable(relayBindLifetime, relaySteadyStateLifetime, relayMaxPairs)
	l.stun.init(sc)

	if err := l.startQUIC(pc); err != nil {
		l.closeDirectLocked()
		if cfg.Port > 0 {
			_ = l.Close()
			return nil, fmt.Errorf("direct listener: quic on udp :%d: %w", cfg.Port, err)
		}
		fmt.Fprintf(log, "tunn.sh: direct listener: quic: %v (direct links disabled)\n", err)
		return l, nil
	}
	l.stun.pc = stun.NewChanConn(l.quicTr.WriteTo, l.quicTr.Conn.LocalAddr, l.stun.ch, l.closed)
	if !cfg.DisablePortMap && !sc.disabled() && cfg.Advertise == "" {
		var pmCfg portmap.Config
		if cfg.PortMap != nil {
			pmCfg = *cfg.PortMap
		}
		pmCfg.Port = uint16(l.port)
		pmCfg.Log = l.log
		pmCfg.OnChange = l.onPortMapChange
		l.pm.start(pmCfg, cfg.newPortMapper)
	}
	return l, nil
}

// bindUDPPort binds the listener's single direct UDP socket on port (or an
// ephemeral port when port == 0).
func bindUDPPort(port int, listenUDP func(network, address string) (net.PacketConn, error)) (net.PacketConn, int, error) {
	addr := ":0"
	if port > 0 {
		addr = fmt.Sprintf(":%d", port)
	}
	if listenUDP == nil {
		listenUDP = net.ListenPacket
	}
	pc, err := listenUDP("udp", addr)
	if err != nil {
		return nil, 0, err
	}
	ua, ok := pc.LocalAddr().(*net.UDPAddr)
	if !ok {
		_ = pc.Close()
		return nil, 0, fmt.Errorf("unexpected local addr type %T", pc.LocalAddr())
	}
	return pc, ua.Port, nil
}

// formatSSHAuthorizedEd25519 encodes an ed25519 private key's public half in
// OpenSSH authorized_keys format ("ssh-ed25519 AAAA...") using only the Go
// standard library.
func formatSSHAuthorizedEd25519(priv ed25519.PrivateKey) string {
	if len(priv) != ed25519.PrivateKeySize {
		return ""
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return ""
	}
	const keyType = "ssh-ed25519"
	blob := make([]byte, 4+len(keyType)+4+len(pub))
	binary.BigEndian.PutUint32(blob[0:4], uint32(len(keyType)))
	copy(blob[4:4+len(keyType)], keyType)
	off := 4 + len(keyType)
	binary.BigEndian.PutUint32(blob[off:off+4], uint32(len(pub)))
	copy(blob[off+4:], pub)
	return keyType + " " + base64.StdEncoding.EncodeToString(blob)
}

// ParseAdvertise parses a TUNN_DIRECT_ADVERTISE override string ("host:port",
// "host:<host:port>", or "srflx:<host:port>") into a Candidate.
func ParseAdvertise(raw string) (link.Candidate, bool) {
	adv := strings.TrimSpace(raw)
	if adv == "" {
		return link.Candidate{}, false
	}
	candType := "host"
	if rest, ok := strings.CutPrefix(adv, "srflx:"); ok {
		candType = "srflx"
		adv = strings.TrimSpace(rest)
	} else if rest, ok := strings.CutPrefix(adv, "host:"); ok {
		adv = strings.TrimSpace(rest)
	}
	ap, err := netip.ParseAddrPort(adv)
	if err != nil || ap.Port() == 0 {
		return link.Candidate{}, false
	}
	return link.Candidate{
		Type: candType,
		Host: ap.Addr().Unmap().String(),
		Port: int(ap.Port()),
	}, true
}

// Port returns the bound UDP port, or 0 when the listener is nil or running in
// relay-only mode.
func (l *Listener) Port() int {
	if l == nil {
		return 0
	}
	return l.port
}

// Candidates returns the listener's direct candidates: the machine's usable
// local addresses paired with the shared port, plus the srflx mapping when
// known and not symmetric. Re-enumerated on every call. When Config.Advertise
// was configured to a valid candidate, it returns that single candidate
// instead. Returns nil when the listener is nil or in relay-only mode.
func (l *Listener) Candidates() []link.Candidate {
	if l == nil || l.port == 0 {
		return nil
	}
	if l.advertise != nil {
		return []link.Candidate{*l.advertise}
	}
	addrs := netiface.List()
	s4, s6 := l.stun.srflxPair()
	pm := l.pm.candidate()
	return buildCandidatesWithPortMap(addrs, l.port, s4, s6, pm)
}

// buildCandidates merges local host addresses with optional IPv4 and IPv6
// server-reflexive mappings. When srflx6 matches a local host IPv6 (Host, Port),
// that endpoint is emitted once as srflx (STUN-verified) instead of duplicated.
func buildCandidates(addrs []netiface.Addr, port int, srflx4, srflx6 *link.Candidate) []link.Candidate {
	return buildCandidatesWithPortMap(addrs, port, srflx4, srflx6, nil)
}

func buildCandidatesWithPortMap(addrs []netiface.Addr, port int, srflx4, srflx6, pmSrflx *link.Candidate) []link.Candidate {
	out := make([]link.Candidate, 0, len(addrs)+3)
	for _, a := range addrs {
		h := a.IP.Unmap().String()
		if srflx6 != nil && srflx6.Host == h && srflx6.Port == port {
			continue
		}
		if pmSrflx != nil && pmSrflx.Host == h && pmSrflx.Port == port {
			continue
		}
		out = append(out, link.Candidate{Type: "host", Host: h, Port: port})
	}
	if srflx4 != nil {
		out = append(out, *srflx4)
	}
	if pmSrflx != nil && (srflx4 == nil || srflx4.Host != pmSrflx.Host || srflx4.Port != pmSrflx.Port) {
		out = append(out, *pmSrflx)
	}
	if srflx6 != nil {
		out = append(out, *srflx6)
	}
	return out
}

// NATClass returns the listener's current NAT classification ("" until the
// first STUN gather or in relay-only mode, "disabled" when WAN STUN is off).
// When an active public router port mapping is present, an otherwise symmetric
// or unknown/uncompleted NAT classification is elevated to stun.NATCone because
// the gateway holds an explicit endpoint-independent UDP pinhole. Nil-safe.
func (l *Listener) NATClass() string {
	if l == nil || l.port == 0 {
		return ""
	}
	nat := l.stun.natClass()
	if nat == stun.NATDisabled {
		return nat
	}
	if l.pm.candidate() != nil {
		switch nat {
		case "", stun.NATSymmetric, stun.NATUnknown, stun.NATStunTimeout, stun.NATUDPBlocked:
			return stun.NATCone
		}
	}
	return nat
}

// publish notifies the caller that candidates or NAT classification changed.
func (l *Listener) publish() {
	if l == nil {
		return
	}
	if fn := l.onUpdate; fn != nil {
		fn()
	}
}

// refreshStatus mirrors the listener's current NAT class, UDP port, and
// candidate count to Config.OnStatus. Nil-safe.
func (l *Listener) refreshStatus() {
	if l == nil || l.onStatus == nil {
		return
	}
	l.onStatus(l.NATClass(), l.port, len(l.Candidates()))
}

// setNAT records the NAT classification and reports whether it changed.
func (l *Listener) setNAT(class string) bool {
	return l.stun.setNAT(class)
}

// setSrflx records the IPv4 srflx candidate (nil for none/symmetric) and
// reports whether it changed.
func (l *Listener) setSrflx(c *link.Candidate) bool {
	return l.stun.setSrflx(c)
}

// setSrflx6 records the IPv6 srflx candidate and reports whether it changed.
func (l *Listener) setSrflx6(c *link.Candidate) bool {
	return l.stun.setSrflx6(c)
}

// HandlePunch processes one StreamPunch request: records the one-time token,
// starts spraying UDP punch probes at the caller's usable candidates, and
// returns the PunchResp to write back over the relay.
func (l *Listener) HandlePunch(_ context.Context, req link.PunchReq) link.PunchResp {
	if l == nil || l.port == 0 || req.Token == "" || len(req.Token) > punchTokenMax {
		return link.PunchResp{OK: false, Error: "direct links unavailable"}
	}
	l.tokens.add(req.Token)
	// Start the spray before answering: the first punch ping then races the
	// caller's PunchResp read instead of trailing it, and startSpray registers
	// the token's seen channel synchronously so a probe answered the moment it
	// arrives is never lost.
	if cands := usableCandidates(req.Candidates); len(cands) > 0 {
		l.startSpray(req.Token, cands)
	}
	return link.PunchResp{
		OK:         true,
		HostKey:    l.hostKeyLine,
		Candidates: l.Candidates(),
		Resume:     l.resume != nil,
	}
}

// HandleRelay processes one StreamRelay control message (role "relay" or
// "target"). On success it returns the RelayControlResp to write to the relay
// and an optional cleanup function that the caller must invoke if writing the
// response fails (so an armed relay slot is never orphaned and an in-flight
// target bind is aborted).
func (l *Listener) HandleRelay(_ context.Context, ctrl link.RelayControl) (link.RelayControlResp, func()) {
	if l == nil || l.port == 0 {
		return link.RelayControlResp{OK: false, Error: "direct links unavailable"}, nil
	}
	switch ctrl.Role {
	case "relay":
		if l.disablePeerRelay || l.relays == nil {
			return link.RelayControlResp{OK: false, Error: "relay disabled"}, nil
		}
		bindTTL := time.Duration(ctrl.BindLifetimeMs) * time.Millisecond
		steadyTTL := time.Duration(ctrl.SteadyStateLifetimeMs) * time.Millisecond
		slot, ok := l.relays.install(ctrl.VNI, ctrl.TokenA, ctrl.TokenB,
			usableCandidates(ctrl.PeerACands), usableCandidates(ctrl.PeerBCands),
			bindTTL, steadyTTL)
		if !ok {
			return link.RelayControlResp{OK: false, Error: "relay busy"}, nil
		}
		stopA := l.startSpray(ctrl.TokenA, slot.peerACands)
		stopB := l.startSpray(ctrl.TokenB, slot.peerBCands)
		cleanup := func() {
			stopA()
			stopB()
			l.relays.remove(slot.vni)
		}
		return link.RelayControlResp{OK: true}, cleanup

	case "target":
		if ctrl.VNI == 0 || ctrl.VNI > link.GeneveMaxVNI || ctrl.Token == "" || ctrl.PunchToken == "" {
			return link.RelayControlResp{OK: false, Error: "bad target request"}, nil
		}
		l.tokens.add(ctrl.PunchToken)
		bindCtx, cancel := context.WithCancel(context.Background())
		go l.bindRelayCtx(bindCtx, ctrl)
		return link.RelayControlResp{OK: true}, cancel

	default:
		return link.RelayControlResp{OK: false, Error: "unknown role"}, nil
	}
}

// Start runs the listener until ctx is cancelled, then closes it.
func (l *Listener) Start(ctx context.Context) {
	if l == nil {
		return
	}
	if l.port > 0 {
		go l.readNonQUIC(ctx)
		go l.acceptQUIC(ctx)
		go l.keepaliveLoop(ctx)
		go l.startMDNS(ctx)
	}
	<-ctx.Done()
	_ = l.Close()
}

// readNonQUIC drains the datagrams quic.Transport classifies as non-QUIC (both
// leading bits of the first byte clear) — Geneve relay datagrams, STUN
// messages, and punch probes — and dispatches them. QUIC packets never reach
// here: the transport owns the raw socket and decodes them itself. The loop
// ends when the transport is closed.
func (l *Listener) readNonQUIC(ctx context.Context) {
	buf := make([]byte, 65535)
	for {
		n, addr, err := l.quicTr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			return
		}
		raw := buf[:n]
		if et, vni, ok := link.ParseGeneveHeader(raw); ok {
			switch et {
			case link.GeneveProtoQUIC:
				// Hot path on R: forward in place without copying or rewriting
				// the 8-byte Geneve header.
				if l.relays != nil && l.relays.forward(vni, addr, raw, l.quicTr.WriteTo) {
					continue
				}
				// Target B role: strip the 8-byte Geneve header and deliver to
				// the virtual Geneve PacketConn feeding l.relayTr.
				if l.genevePC != nil {
					if ap, ok := geneve.UDPAddrPort(addr); ok {
						l.genevePC.Deliver(vni, ap, raw[link.GeneveHeaderLen:])
					}
				}
			case link.GeneveProtoControl:
				payload := raw[link.GeneveHeaderLen:]
				if len(payload) > 0 {
					switch payload[0] {
					case link.GeneveBindReq, link.GeneveBindAnswer:
						if l.relays != nil {
							l.relays.handleControl(vni, addr, payload, l.quicTr.WriteTo)
						}
					case link.GeneveBindChallenge, link.GeneveBindAck:
						if l.geneveBinder != nil {
							l.geneveBinder.HandleControl(vni, addr, payload)
						}
					}
				}
			}
			continue
		}
		b := make([]byte, n)
		copy(b, raw)
		switch classifyNonQUIC(b) {
		case packetSTUN:
			l.stun.enqueue(stun.Datagram{Data: b, Addr: addr})
		case packetPunch:
			l.handleProbe(b, addr)
		}
	}
}

// packetClass names what the non-QUIC demux does with a datagram.
type packetClass int

const (
	packetOther packetClass = iota // neither STUN nor a punch probe: ignored
	packetSTUN                     // a STUN message → the STUN client view
	packetPunch                    // a punch probe/pong → handled inline
)

// classifyNonQUIC routes a non-QUIC datagram by its leading bytes: STUN is
// magic-cookie framed and a punch probe carries the punch magic; anything else
// is ignored. A QUIC packet is never seen here — quic.Transport consumes it.
func classifyNonQUIC(b []byte) packetClass {
	switch {
	case stun.IsPacket(b):
		return packetSTUN
	case link.IsPunchProbe(b):
		return packetPunch
	default:
		return packetOther
	}
}

// closeDirectLocked tears down UDP/QUIC/relay resources during a partial startup
// failure (when Port == 0 falls back to relay-only mode).
func (l *Listener) closeDirectLocked() {
	if l.relays != nil {
		l.relays.Close()
		l.relays = nil
	}
	if l.relayLn != nil {
		_ = l.relayLn.Close()
		l.relayLn = nil
	}
	if l.relayTr != nil {
		_ = l.relayTr.Close()
		l.relayTr = nil
	}
	if l.genevePC != nil {
		_ = l.genevePC.Close()
		l.genevePC = nil
	}
	l.geneveBinder = nil
	if l.quicLn != nil {
		_ = l.quicLn.Close()
		l.quicLn = nil
	}
	if l.quicTr != nil {
		_ = l.quicTr.Close()
		l.quicTr = nil
	}
	if l.pc != nil {
		_ = l.pc.Close()
		l.pc = nil
	}
	l.port = 0
}

// Close stops the listener, its resume manager, and every goroutine it owns.
// Idempotent and nil-safe.
func (l *Listener) Close() error {
	if l == nil {
		return nil
	}
	l.closeOnce.Do(func() {
		l.stun.cancelRefresh()
		l.pm.close()
		l.mdns.close()
		close(l.closed)
		if l.resume != nil {
			_ = l.resume.Close()
		}
		if l.relays != nil {
			l.relays.Close()
		}
		if l.relayLn != nil {
			_ = l.relayLn.Close()
		}
		if l.relayTr != nil {
			_ = l.relayTr.Close()
		}
		if l.genevePC != nil {
			_ = l.genevePC.Close()
		}
		if l.quicLn != nil {
			_ = l.quicLn.Close()
		}
		if l.quicTr != nil {
			_ = l.quicTr.Close()
		}
		if l.pc != nil {
			_ = l.pc.Close()
		}
	})
	return nil
}
