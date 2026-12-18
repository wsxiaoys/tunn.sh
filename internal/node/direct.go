package node

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/netwin"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/geneve"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

const (
	// directPrefaceTimeout bounds how long a direct connection may take to
	// finish its preface exchange before the node hangs up, so a port scanner
	// or a stray service cannot pin a goroutine.
	directPrefaceTimeout = 5 * time.Second

	// punchTokenTTL is how long a recorded punch token admits a probe or a
	// QUIC session. Short: it is spent within the race window, and a stale
	// token must not reopen a path.
	punchTokenTTL = 15 * time.Second
	// punchTokenMax bounds a recorded token and a token presented on the wire.
	punchTokenMax = link.MaxPunchToken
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
	punchProbeMax = len(link.PunchMagic) + 2 + punchTokenMax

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

// controlPublisher coordinates the active relay control stream and coalesces
// candidate refreshes that occur while no control stream is installed (e.g.
// during the hello↔welcome RTT).
type controlPublisher struct {
	mu      sync.Mutex
	conn    *proto.Conn
	pending bool
}

// set installs c (or clears it when nil) and reports whether a deferred
// candidate publish must be flushed now.
func (p *controlPublisher) set(c *proto.Conn) (flush bool) {
	p.mu.Lock()
	p.conn = c
	flush = c != nil && p.pending
	if flush {
		p.pending = false
	}
	p.mu.Unlock()
	return flush
}

// takeForPublish returns the active control stream if one is installed;
// otherwise it records a pending publish so the next non-nil set flushes it.
func (p *controlPublisher) takeForPublish() *proto.Conn {
	p.mu.Lock()
	c := p.conn
	if c == nil {
		p.pending = true
		p.mu.Unlock()
		return nil
	}
	p.pending = false
	p.mu.Unlock()
	return c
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
//
// Concurrency and lock ordering:
//
// directLink holds no mutex of its own; each concurrency domain is encapsulated
// in a sub-component that exclusively guards its own fields:
//   - tokens (*tokenTable): punch token table (tokens.mu, leaf)
//   - relays (*relayTable): Geneve VNI forwarding table (relays.mu -> relaySlot.mu)
//   - punch (punchTable): active sprays & prflx cache (punch.mu -> tokens.mu, relays.mu)
//   - tickets (ticketKeyState): rung-3 TLS ticket key rotation (tickets.mu, leaf)
//   - ctrl (controlPublisher): active control stream & pending publish flag (ctrl.mu, leaf)
//   - stun (stunState): STUN transactions & published srflx/NAT state
//     (stun.mu -> stun.stateMu; stun.mu -> ctrl.mu via publish;
//     stun.mu -> status.mu via refreshStatus; stun.cancelMu is a leaf)
//   - mdns (mdnsState): room-scoped LAN token & mDNS service (mdns.mu, leaf)
//   - admission (quicAdmission): QUIC Retry rate limiter & unauth handshake cap
//     (admission.mu, leaf)
type directLink struct {
	srv *innerServer
	log io.Writer

	pc           net.PacketConn // the unified UDP socket
	port         int
	quicTr       *quic.Transport
	quicLn       *quic.EarlyListener
	genevePC     *geneve.PacketConn
	geneveBinder *geneve.Binder
	relayTr      *quic.Transport
	relayLn      *quic.EarlyListener

	tokens    *tokenTable
	relays    *relayTable // Geneve VNI forwarding slots this node arms as R
	punch     punchTable
	tickets   ticketKeyState
	ctrl      controlPublisher
	stun      stunState
	mdns      mdnsState
	admission quicAdmission

	prefaceTimeout time.Duration
	// exitEnabled is true iff the node advertises StreamRelay (peer-relay enabled).
	// Immutable after construction in listenDirectWithExit.
	exitEnabled bool
	// exitSrv handles authenticated DirectALPNExit connections (nil uses a
	// default production exit.Server). Injectable for tests.
	exitSrv *exit.Server
	// status mirrors this listener's NAT class / UDP port / candidate count
	// into $state/daemon.json so `tunn status` reflects the live direct path.
	// nil in a bare unit-test listener.
	status *statusWriter

	closed    chan struct{}
	closeOnce sync.Once
}

// listenDirect binds the direct listener (a single UDP socket shared by STUN,
// punching and QUIC) on an ephemeral port and wires the QUIC server. A bind
// failure is not fatal: the node still serves over the relay and just
// advertises no candidates. It returns nil in that case (all methods are
// nil-safe).
func listenDirect(srv *innerServer, log io.Writer, sc StunConfig) *directLink {
	d, _ := listenDirectWithExit(srv, log, sc, true, 0)
	return d
}

// listenDirectWithExit is like listenDirect, with exitEnabled fixed at
// construction so it is never mutated concurrently with QUIC handshakes, and
// an optional fixed UDP listen port (0 = ephemeral, 1-65535 = fixed).
//
// When directPort == 0, bind/QUIC failures are logged and return (nil, nil) so
// the node still serves over the relay. When directPort > 0, bind/QUIC
// failures return a non-nil error so startup fails instead of silently falling
// back to a random port. Out-of-range ports (< 0 or > 65535) always return an
// error.
func listenDirectWithExit(srv *innerServer, log io.Writer, sc StunConfig, exitEnabled bool, directPort int) (*directLink, error) {
	if directPort < 0 || directPort > 65535 {
		return nil, fmt.Errorf("direct listener: invalid port %d (must be 0 or 1-65535)", directPort)
	}
	pc, port, err := bindUDPPort(directPort)
	if err != nil {
		if directPort > 0 {
			return nil, fmt.Errorf("direct listener: bind udp :%d: %w", directPort, err)
		}
		fmt.Fprintf(log, "tunn.sh: direct listener: %v (direct links disabled)\n", err)
		return nil, nil
	}
	d := &directLink{
		srv:            srv,
		log:            log,
		pc:             pc,
		port:           port,
		tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
		relays:         newRelayTable(relayBindLifetime, relaySteadyStateLifetime, relayMaxPairs),
		prefaceTimeout: directPrefaceTimeout,
		exitEnabled:    exitEnabled,
		closed:         make(chan struct{}),
	}
	d.stun.init(sc)
	if err := d.startQUIC(pc); err != nil {
		_ = d.Close()
		if directPort > 0 {
			return nil, fmt.Errorf("direct listener: quic on udp :%d: %w", directPort, err)
		}
		fmt.Fprintf(log, "tunn.sh: direct listener: quic: %v (direct links disabled)\n", err)
		return nil, nil
	}
	d.stun.pc = stun.NewChanConn(d.quicTr.WriteTo, d.quicTr.Conn.LocalAddr, d.stun.ch, d.closed)
	return d, nil
}

// bindUDPPort binds the node's single direct UDP socket on directPort (or an
// ephemeral port when directPort == 0). STUN, punch probes and QUIC all share
// this one socket, so a caller that learned the advertised port reaches every
// path on it.
func bindUDPPort(directPort int) (net.PacketConn, int, error) {
	addr := ":0"
	if directPort > 0 {
		addr = fmt.Sprintf(":%d", directPort)
	}
	pc, err := net.ListenPacket("udp", addr)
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
func parseDirectAdvertise() (link.Candidate, bool) {
	adv := strings.TrimSpace(os.Getenv("TUNN_DIRECT_ADVERTISE"))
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

func (d *directLink) candidates() []link.Candidate {
	if d == nil {
		return nil
	}
	if cand, ok := parseDirectAdvertise(); ok {
		return []link.Candidate{cand}
	}
	addrs := netiface.List()
	s4, s6 := d.stun.srflxPair()
	return buildCandidates(addrs, d.port, s4, s6)
}

// buildCandidates merges local host addresses with optional IPv4 and IPv6
// server-reflexive mappings. When srflx6 matches a local host IPv6 (Host, Port),
// that endpoint is emitted once as srflx (STUN-verified) instead of duplicated.
func buildCandidates(addrs []netiface.Addr, port int, srflx4, srflx6 *link.Candidate) []link.Candidate {
	out := make([]link.Candidate, 0, len(addrs)+2)
	for _, a := range addrs {
		h := a.IP.Unmap().String()
		if srflx6 != nil && srflx6.Host == h && srflx6.Port == port {
			continue
		}
		out = append(out, link.Candidate{Type: "host", Host: h, Port: port})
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
	if d.ctrl.set(c) {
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
	c := d.ctrl.takeForPublish()
	if c == nil {
		return
	}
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
	return d.stun.natClass()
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
	return d.stun.setNAT(class)
}

// setSrflx records the IPv4 srflx candidate (nil for none/symmetric) and reports
// whether it changed.
func (d *directLink) setSrflx(c *link.Candidate) bool {
	return d.stun.setSrflx(c)
}

// setSrflx6 records the IPv6 srflx candidate and reports whether it changed.
func (d *directLink) setSrflx6(c *link.Candidate) bool {
	return d.stun.setSrflx6(c)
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
// leading bits of the first byte clear) — Geneve relay datagrams, STUN
// messages, and punch probes — and dispatches them. QUIC packets never reach
// here: the transport owns the raw socket and decodes them itself. The loop
// ends when the transport is closed.
func (d *directLink) readNonQUIC(ctx context.Context) {
	buf := make([]byte, 65535)
	for {
		n, addr, err := d.quicTr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			return
		}
		raw := buf[:n]
		if et, vni, ok := link.ParseGeneveHeader(raw); ok {
			switch et {
			case link.GeneveProtoQUIC:
				// Hot path on R: forward in place without copying or rewriting
				// the 8-byte Geneve header.
				if d.relays != nil && d.relays.forward(vni, addr, raw, d.quicTr.WriteTo) {
					continue
				}
				// Target B role: strip the 8-byte Geneve header and deliver to
				// the virtual Geneve PacketConn feeding d.relayTr.
				if d.genevePC != nil {
					if ap, ok := geneve.UDPAddrPort(addr); ok {
						d.genevePC.Deliver(vni, ap, raw[link.GeneveHeaderLen:])
					}
				}
			case link.GeneveProtoControl:
				payload := raw[link.GeneveHeaderLen:]
				if len(payload) > 0 {
					switch payload[0] {
					case link.GeneveBindReq, link.GeneveBindAnswer:
						if d.relays != nil {
							d.relays.handleControl(vni, addr, payload, d.quicTr.WriteTo)
						}
					case link.GeneveBindChallenge, link.GeneveBindAck:
						if d.geneveBinder != nil {
							d.geneveBinder.HandleControl(vni, addr, payload)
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
			d.stun.enqueue(stun.Datagram{Data: b, Addr: addr})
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
	case link.IsPunchProbe(b):
		return packetPunch
	default:
		return packetOther
	}
}

// Close stops the listener and every goroutine it owns. Idempotent.
func (d *directLink) Close() error {
	if d == nil {
		return nil
	}
	d.closeOnce.Do(func() {
		d.stun.cancelRefresh()
		d.mdns.close()
		close(d.closed)
		if d.relays != nil {
			d.relays.Close()
		}
		if d.relayLn != nil {
			_ = d.relayLn.Close()
		}
		if d.relayTr != nil {
			_ = d.relayTr.Close()
		}
		if d.genevePC != nil {
			_ = d.genevePC.Close()
		}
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
