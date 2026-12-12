package node

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"

	"tunn.sh/internal/mdns"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/netwin"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

const (
	// directPrefaceTimeout bounds how long a direct connection may take to
	// finish its preface exchange before the node hangs up, so a port scanner
	// or a stray service cannot pin a goroutine.
	directPrefaceTimeout = 5 * time.Second

	// directRelayArmGrace is how long a rung-3 ClientHello carrying a token
	// that is not (yet) a direct punch token waits for a matching peer-relay
	// pairing slot to appear. The server signals a relay R and its target B in
	// parallel, so B's leg can reach R a few milliseconds before armRelaySlot
	// installs the slot's tokens.
	directRelayArmGrace = 500 * time.Millisecond

	// punchTokenTTL is how long a recorded punch token admits a probe or a
	// QUIC session. Short: it is spent within the race window, and a stale
	// token must not reopen a path.
	punchTokenTTL = 15 * time.Second
	// punchTokenMax bounds a recorded token and a token presented on the wire.
	punchTokenMax = proto.MaxPunchToken
	// punchSprayInitial and punchSprayInterval pace the node's probe spray at
	// the caller's candidates: the first retry follows after punchSprayInitial
	// (25ms), then the interval doubles (50ms), then it caps at
	// punchSprayInterval (100ms) for the rest of the ~1.5s window, stopping
	// early once a probe is answered or the QUIC session lands. The short first
	// retry recovers a first-packet NAT race in 25ms instead of paying a full
	// 100ms.
	punchSprayInitial  = 25 * time.Millisecond
	punchSprayInterval = 100 * time.Millisecond
	punchSprayDuration = 1500 * time.Millisecond
	// punchProbeMax bounds a received probe datagram (magic + version + kind +
	// token).
	punchProbeMax = len(proto.PunchMagic) + 2 + punchTokenMax

	// stunKeepalive is how often the node re-binds its srflx mapping so the NAT
	// keeps the pinhole open and the lease stays current.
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

// StunConfig configures the node's STUN gather/keepalive: Primary is leg 0,
// the mapping server the node learns its srflx from ("" or "off" disables WAN
// STUN entirely); Secondaries is the ordered list of additional STUN servers
// compared against Primary to vote the NAT class.
type StunConfig struct {
	Primary     string
	Secondaries []string
}

// disabled reports whether WAN STUN is turned off.
func (c StunConfig) disabled() bool { return c.Primary == "" || c.Primary == "off" }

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

// directLink is the node's direct listener aggregate, bound once for the life
// of the process (so a caller's direct session survives a relay reconnect and
// STUN/punch/QUIC share the exact same NAT mapping):
//
//   - a single UDP socket, demultiplexed by first bytes into STUN responses,
//     UDP punch probes, and QUIC packets (`quic.Transport`);
//   - a persistent STUN keepalive that learns/refreshes the srflx candidate and
//     pushes a `candidates` control-plane refresh whenever it changes.
//
// LAN and WAN both run over QUIC on this shared port: a caller reaches the
// advertised candidate with a QUIC handshake (LAN direct to a host address,
// WAN to the srflx mapping after a punch).
type directLink struct {
	srv *innerServer
	log io.Writer

	pc     net.PacketConn // the unified UDP socket
	port   int
	stunPC *stun.ChanConn // demultiplexed STUN view (reads non-QUIC packets; writes via quicTr)

	stunCh chan stun.Datagram

	quicTr *quic.Transport
	quicLn *quic.EarlyListener
	// ticketConf is the rung-3 (tunn-direct/3) TLS config, kept so
	// rotateTicketKey can install a fresh session-ticket key when a caller key
	// is revoked. Set in startQUIC before the listener serves; guarded by
	// ticketMu (rotateTicketKey runs from setKeys, off the accept path).
	ticketMu   sync.Mutex
	ticketConf *tls.Config

	tokens *tokenTable

	// relays holds the in-room peer-relay pairing slots this node arms as R
	// (rung 3): a slot pairs a caller's leg with a target's leg and splices
	// them. relayIdle bounds a spliced pair that has gone quiet.
	relays    *relayTable
	relayIdle time.Duration

	// relayTicketMu guards relayTickets: one in-memory TLS session-ticket cache
	// per relay host key R that this node dialed as a target B, so a repeat
	// pairing to the same R resumes its peer-relay leg in 0-RTT (rung 3).
	// Keyed by R's ed25519 public key.
	relayTicketMu sync.Mutex
	relayTickets  map[string]*relaySessionCache

	mu       sync.Mutex
	srflx    *proto.Candidate // IPv4 srflx; nil when absent or symmetric NAT
	srflx6   *proto.Candidate // IPv6 srflx; nil when absent
	nat      string           // NAT classification (internal/stun taxonomy); "" until the first gather
	room     string           // current room ID for mDNS LAN discovery and off-relay admission
	nodeName string           // current node name for mDNS peer tag
	lanToken string           // mdns.LANAuthToken(room), empty when room is unknown
	mdnsSvc  *mdns.Service    // mDNS LAN advertiser/listener (nil when disabled)

	mdnsEnabled    bool
	mdnsTransports []mdns.Transport

	ctrlMu         sync.Mutex
	ctrl           *proto.Conn // active control stream, for a live candidates refresh
	pendingPublish bool        // srflx changed while ctrl was nil (e.g. during hello↔welcome)

	punchMu    sync.Mutex
	punchSeen  map[string]chan struct{}
	punchPrflx map[string]proto.Candidate // observed prflx source per punch token (bounded)

	prefaceTimeout time.Duration
	stun           StunConfig

	// status mirrors this listener's NAT class / UDP port / candidate count
	// into $state/daemon.json so `tunn status` reflects the live direct path.
	// nil in a bare unit-test listener.
	status *statusWriter

	// subscribeNetmon overrides netmon.Subscribe for keepaliveLoop; set by Run
	// from cfg.hooks.netmon() (or directly by tests). Nil falls back to
	// netmon.Subscribe.
	subscribeNetmon func(context.Context) (<-chan netmon.Change, func())

	// acceptStreamErrs counts QUIC connections that closed/timed out before
	// opening a first stream (observable seam for tests).
	acceptStreamErrs atomic.Int64

	// keepaliveInterval overrides stunKeepalive for tests; zero uses stunKeepalive.
	keepaliveInterval time.Duration
	// stunRefreshCount counts refreshStun invocations (observable seam for tests).
	stunRefreshCount atomic.Int64
	// stunKeepaliveCount counts lightweight keepaliveStun probes (observable seam for tests).
	stunKeepaliveCount atomic.Int64

	// Steady-state STUN keepalive state (owned by keepaliveLoop).
	stunPrimaryV4      *net.UDPAddr
	stunPrimaryV6      *net.UDPAddr
	stunLastV4Mapped   netip.AddrPort
	stunLastV6Mapped   netip.AddrPort
	stunKeepaliveFails int

	// verifyLimiter rate-limits unvalidated QUIC handshakes; when Allow()
	// returns false, Transport.VerifySourceAddress triggers QUIC Retry.
	// Guarded by mu so tests can override it safely.
	verifyLimiter *rate.Limiter

	// maxUnauthHandshakes caps concurrent unauthenticated QUIC handshakes via
	// Transport.ConnContext; <= 0 uses defaultMaxUnauthHandshakes. Guarded by mu.
	maxUnauthHandshakes int
	unauthHandshakes    atomic.Int64

	closed    chan struct{}
	closeOnce sync.Once
}

// listenDirect binds the direct listener (a single UDP socket shared by STUN,
// punching and QUIC) and wires the QUIC server. A bind failure is not fatal:
// the node still serves over the relay and just advertises no candidates. It
// returns nil in that case (all methods are nil-safe).
func listenDirect(srv *innerServer, log io.Writer, sc StunConfig) *directLink {
	pc, port, err := bindUDPPort()
	if err != nil {
		fmt.Fprintf(log, "tunn.sh: direct listener: %v (direct links disabled)\n", err)
		return nil
	}
	d := &directLink{
		srv:            srv,
		log:            log,
		pc:             pc,
		port:           port,
		stunCh:         make(chan stun.Datagram, 32),
		tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
		relays:         newRelayTable(relaySlotTTL, relayMaxPairs),
		relayIdle:      relayIdleTimeout,
		punchSeen:      map[string]chan struct{}{},
		punchPrflx:     map[string]proto.Candidate{},
		prefaceTimeout: directPrefaceTimeout,
		stun:           sc,
		closed:         make(chan struct{}),
	}
	if err := d.startQUIC(pc); err != nil {
		fmt.Fprintf(log, "tunn.sh: direct listener: quic: %v (direct links disabled)\n", err)
		_ = d.Close()
		return nil
	}
	if sc.disabled() {
		d.nat = stun.NATDisabled
	}
	d.stunPC = stun.NewChanConn(d.quicTr.WriteTo, d.quicTr.Conn.LocalAddr, d.stunCh, d.closed)
	return d
}

// bindUDPPort binds the node's single direct UDP socket on an ephemeral port.
// STUN, punch probes and QUIC all share this one socket, so a caller that
// learned the advertised port reaches every path on it.
func bindUDPPort() (net.PacketConn, int, error) {
	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		return nil, 0, err
	}
	netwin.TuneUDPBuffers(pc)
	return pc, pc.LocalAddr().(*net.UDPAddr).Port, nil
}

// candidates returns the node's direct candidates for its hello or a live
// refresh: the machine's usable local addresses paired with the shared port,
// plus the srflx mapping when known and not symmetric. Re-enumerated on every
// call. When TUNN_DIRECT_ADVERTISE is set to a valid host:port (or
// "host:<host:port>" / "srflx:<host:port>") with port > 0, it returns that
// single candidate instead (used by fault-injection test harnesses to steer
// direct QUIC traffic through a userspace UDP proxy). Nil when the listener is
// absent.
func parseDirectAdvertise() (proto.Candidate, bool) {
	adv := strings.TrimSpace(os.Getenv("TUNN_DIRECT_ADVERTISE"))
	if adv == "" {
		return proto.Candidate{}, false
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
		return proto.Candidate{}, false
	}
	return proto.Candidate{
		Type: candType,
		Host: ap.Addr().Unmap().String(),
		Port: int(ap.Port()),
	}, true
}

func (d *directLink) candidates() []proto.Candidate {
	if d == nil {
		return nil
	}
	if cand, ok := parseDirectAdvertise(); ok {
		return []proto.Candidate{cand}
	}
	addrs := netiface.List()
	d.mu.Lock()
	s4 := d.srflx
	s6 := d.srflx6
	d.mu.Unlock()
	return buildCandidates(addrs, d.port, s4, s6)
}

// buildCandidates merges local host addresses with optional IPv4 and IPv6
// server-reflexive mappings. When srflx6 matches a local host IPv6 (Host, Port),
// that endpoint is emitted once as srflx (STUN-verified) instead of duplicated.
func buildCandidates(addrs []netiface.Addr, port int, srflx4, srflx6 *proto.Candidate) []proto.Candidate {
	out := make([]proto.Candidate, 0, len(addrs)+2)
	for _, a := range addrs {
		h := a.IP.Unmap().String()
		if srflx6 != nil && srflx6.Host == h && srflx6.Port == port {
			continue
		}
		out = append(out, proto.Candidate{Type: "host", Host: h, Port: port})
	}
	if srflx4 != nil {
		out = append(out, *srflx4)
	}
	if srflx6 != nil {
		out = append(out, *srflx6)
	}
	return out
}

// setControl records the active control stream (or clears it on disconnect) so
// a STUN-driven candidate change can be pushed without reconnecting. If a
// refresh happened while ctrl was nil (e.g. during the hello↔welcome RTT), it
// flushes immediately so the new srflx is not lost until the next change.
func (d *directLink) setControl(c *proto.Conn) {
	if d == nil {
		return
	}
	d.ctrlMu.Lock()
	d.ctrl = c
	flush := c != nil && d.pendingPublish
	if flush {
		d.pendingPublish = false
	}
	d.ctrlMu.Unlock()
	if flush {
		d.publish()
	}
}

// publish pushes the current candidate set over the active control stream, if
// any. If called before the control stream is installed, it marks a pending
// flush so setControl sends it once the handshake completes.
func (d *directLink) publish() {
	if d == nil {
		return
	}
	d.ctrlMu.Lock()
	c := d.ctrl
	if c == nil {
		d.pendingPublish = true
		d.ctrlMu.Unlock()
		return
	}
	d.pendingPublish = false
	d.ctrlMu.Unlock()
	if err := c.Send(proto.Msg{Type: proto.TypeCandidates, Candidates: d.candidates(), NAT: d.natClass()}); err != nil {
		fmt.Fprintf(d.log, "tunn.sh: candidates refresh: %v\n", err)
	}
}

// natClass returns the node's current NAT classification ("" until the first
// STUN gather, "disabled" when WAN STUN is off). Nil-safe.
func (d *directLink) natClass() string {
	if d == nil {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nat
}

// refreshStatus mirrors the listener's current NAT class, UDP port and
// candidate count into $state/daemon.json (a no-op while no live connection is
// recorded, or when nothing changed). Nil-safe.
func (d *directLink) refreshStatus() {
	if d == nil || d.status == nil {
		return
	}
	d.status.updateDirect(d.natClass(), d.port, len(d.candidates()))
}

// setNAT records the NAT classification and reports whether it changed.
func (d *directLink) setNAT(class string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.nat == class {
		return false
	}
	d.nat = class
	return true
}

// setSrflx records the IPv4 srflx candidate (nil for none/symmetric) and reports
// whether it changed.
func (d *directLink) setSrflx(c *proto.Candidate) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case d.srflx == nil && c == nil:
		return false
	case d.srflx != nil && c != nil && *d.srflx == *c:
		return false
	}
	d.srflx = c
	return true
}

// setSrflx6 records the IPv6 srflx candidate and reports whether it changed.
func (d *directLink) setSrflx6(c *proto.Candidate) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case d.srflx6 == nil && c == nil:
		return false
	case d.srflx6 != nil && c != nil && *d.srflx6 == *c:
		return false
	}
	d.srflx6 = c
	return true
}

// serve runs the listener until ctx is cancelled, then closes it.
func (d *directLink) serve(ctx context.Context) {
	if d == nil {
		return
	}
	go d.readNonQUIC(ctx)
	go d.acceptQUIC(ctx)
	go d.keepaliveLoop(ctx)
	go d.startMDNS(ctx)
	<-ctx.Done()
	_ = d.Close()
}

// readNonQUIC drains the datagrams quic.Transport classifies as non-QUIC (both
// leading bits of the first byte clear) — STUN messages and punch probes — and
// dispatches them. QUIC packets never reach here: the transport owns the raw
// socket and decodes them itself. The loop ends when the transport is closed.
func (d *directLink) readNonQUIC(ctx context.Context) {
	buf := make([]byte, 65535)
	for {
		n, addr, err := d.quicTr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			return
		}
		b := make([]byte, n)
		copy(b, buf[:n])
		switch classifyNonQUIC(b) {
		case packetSTUN:
			d.enqueue(d.stunCh, stun.Datagram{Data: b, Addr: addr})
		case packetPunch:
			d.handleProbe(b, addr)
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
	case proto.IsPunchProbe(b):
		return packetPunch
	default:
		return packetOther
	}
}

// enqueue never blocks: a full queue drops the datagram (fine for UDP).
func (d *directLink) enqueue(ch chan stun.Datagram, p stun.Datagram) {
	select {
	case ch <- p:
	default:
	}
}

// Close stops the listener and every goroutine it owns. Idempotent.
func (d *directLink) Close() error {
	if d == nil {
		return nil
	}
	d.closeOnce.Do(func() {
		d.mu.Lock()
		svc := d.mdnsSvc
		d.mu.Unlock()
		if svc != nil {
			_ = svc.Close()
		}
		close(d.closed)
		if d.quicLn != nil {
			_ = d.quicLn.Close()
		}
		if d.quicTr != nil {
			_ = d.quicTr.Close()
		}
		_ = d.pc.Close()
	})
	return nil
}

// ── QUIC server ─────────────────────────────────────────────────────────────

// filterSrflx returns only the server-reflexive candidates of cands.
func filterSrflx(cands []proto.Candidate) []proto.Candidate {
	var out []proto.Candidate
	for _, c := range cands {
		if c.Type == "srflx" {
			out = append(out, c)
		}
	}
	return out
}

// directClientTLS builds the QUIC client TLS config for a direct or relayed
// leg: the cert's ed25519 public key must equal hostPub (the peer's host key
// learned over the relay), so a foreign QUIC service on the port is refused.
func directClientTLS(hostPub ed25519.PublicKey) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN3},
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("direct: no server certificate")
			}
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPub) {
				return errors.New("direct: peer certificate does not match its host key")
			}
			return nil
		},
	}
}

// directClientTLS3 builds the QUIC client TLS config for a rung-3 leg: it pins
// the peer's host key exactly like directClientTLS and carries the one-time
// token and the leg's flags in the TLS 1.3 ServerName (proto.EncodeDirectSNI)
// while offering tunn-direct/3. cache, when non-nil, enables 0-RTT resumption.
func directClientTLS3(hostPub ed25519.PublicKey, token string, flags byte, cache tls.ClientSessionCache) *tls.Config {
	c := directClientTLS(hostPub)
	sni := proto.EncodeDirectSNI(token, flags)
	if sni == "" {
		return c
	}
	c.ServerName = sni
	if cache != nil {
		c.ClientSessionCache = cache
	}
	return c
}

// relayTicketCache returns the in-memory session-ticket cache this node uses
// when dialing relay R (hostPub) as a target B, creating it on first use. One
// cache per R, so 0-RTT resumption works across repeat pairings through the
// same relay.
func (d *directLink) relayTicketCache(hostPub ed25519.PublicKey) *relaySessionCache {
	key := string(hostPub)
	d.relayTicketMu.Lock()
	defer d.relayTicketMu.Unlock()
	if d.relayTickets == nil {
		d.relayTickets = map[string]*relaySessionCache{}
	}
	c := d.relayTickets[key]
	if c == nil {
		c = &relaySessionCache{}
		d.relayTickets[key] = c
	}
	return c
}

// parseEd25519HostKey parses an authorized_keys line into its ed25519 public key.
func parseEd25519HostKey(line string) (ed25519.PublicKey, error) {
	pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return nil, err
	}
	cp, ok := pk.(ssh.CryptoPublicKey)
	if !ok {
		return nil, errors.New("relay host key is not a crypto key")
	}
	pub, ok := cp.CryptoPublicKey().(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("relay host key is not ed25519")
	}
	return pub, nil
}

// activityConn stamps the last read/write time on a wrapped conn, so a spliced
// relayed pair can be reclaimed after an idle period.
type activityConn struct {
	net.Conn
	last atomic.Int64
}

func newActivityConn(c net.Conn) *activityConn {
	a := &activityConn{Conn: c}
	a.touch()
	return a
}

func (a *activityConn) Read(b []byte) (int, error) {
	n, err := a.Conn.Read(b)
	if n > 0 {
		a.touch()
	}
	return n, err
}

func (a *activityConn) Write(b []byte) (int, error) {
	n, err := a.Conn.Write(b)
	if n > 0 {
		a.touch()
	}
	return n, err
}

func (a *activityConn) touch()                { a.last.Store(time.Now().UnixNano()) }
func (a *activityConn) lastActive() time.Time { return time.Unix(0, a.last.Load()) }
