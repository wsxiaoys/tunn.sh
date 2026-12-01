package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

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

	// punchTokenTTL is how long a recorded punch token admits a probe or a
	// QUIC session. Short: it is spent within the race window, and a stale
	// token must not reopen a path.
	punchTokenTTL = 15 * time.Second
	// punchTokenMax bounds a recorded token and a token presented on the wire.
	punchTokenMax = proto.MaxPunchToken
	// punchSprayInterval and punchSprayDuration pace the node's probe spray at
	// the caller's candidates: every 100ms for ~1.5s, stopping early once a
	// probe is answered or the QUIC session lands.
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
)

// StunConfig configures the node's STUN gather/keepalive: Primary is the
// mapping server the node learns its srflx from ("" or "off" disables WAN STUN
// entirely), Secondary a second server compared against Primary to detect a
// symmetric (per-destination) NAT.
type StunConfig struct {
	Primary   string
	Secondary string
}

// disabled reports whether WAN STUN is turned off.
func (c StunConfig) disabled() bool { return c.Primary == "" || c.Primary == "off" }

// directPacket is one datagram the demux routed to a consumer.
type directPacket struct {
	data []byte
	addr net.Addr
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
	stunPC *stunConn // demultiplexed STUN view (reads non-QUIC packets; writes via quicTr)

	stunCh chan directPacket

	quicTr *quic.Transport
	quicLn *quic.EarlyListener

	tokens *tokenTable

	// relays holds the in-room peer-relay pairing slots this node arms as R
	// (rung 3): a slot pairs a caller's leg with a target's leg and splices
	// them. relayIdle bounds a spliced pair that has gone quiet.
	relays    *relayTable
	relayIdle time.Duration

	mu    sync.Mutex
	srflx *proto.Candidate // nil when absent or symmetric NAT
	nat   string           // NAT classification (internal/stun taxonomy); "" until the first gather

	ctrlMu         sync.Mutex
	ctrl           *proto.Conn // active control stream, for a live candidates refresh
	pendingPublish bool        // srflx changed while ctrl was nil (e.g. during hello↔welcome)

	punchMu   sync.Mutex
	punchSeen map[string]chan struct{}

	prefaceTimeout time.Duration
	stun           StunConfig

	// status mirrors this listener's NAT class / UDP port / candidate count
	// into $state/status.json so `tunn status` reflects the live direct path.
	// nil in a bare unit-test listener.
	status *statusWriter

	// newWatch builds the netmon watcher for this listener; nil means a real
	// netmon.Watcher. Tests inject a controllable one.
	newWatch func() netWatch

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
		stunCh:         make(chan directPacket, 32),
		tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
		relays:         newRelayTable(relaySlotTTL, relayMaxPairs),
		relayIdle:      relayIdleTimeout,
		punchSeen:      map[string]chan struct{}{},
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
	d.stunPC = &stunConn{tr: d.quicTr, ch: d.stunCh, closed: d.closed}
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
// call. Nil when the listener is absent.
func (d *directLink) candidates() []proto.Candidate {
	if d == nil {
		return nil
	}
	addrs := netiface.List()
	out := make([]proto.Candidate, 0, len(addrs)+1)
	for _, a := range addrs {
		out = append(out, proto.Candidate{Type: "host", Host: a.IP.String(), Port: d.port})
	}
	d.mu.Lock()
	s := d.srflx
	d.mu.Unlock()
	if s != nil {
		out = append(out, *s)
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
// candidate count into $state/status.json (a no-op while no live connection is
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

// setSrflx records the srflx candidate (nil for none/symmetric) and reports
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

// serve runs the listener until ctx is cancelled, then closes it.
func (d *directLink) serve(ctx context.Context) {
	if d == nil {
		return
	}
	go d.readNonQUIC(ctx)
	go d.acceptQUIC(ctx)
	go d.keepaliveLoop(ctx)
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
			d.enqueue(d.stunCh, directPacket{data: b, addr: addr})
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
func (d *directLink) enqueue(ch chan directPacket, p directPacket) {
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

// startQUIC mints a TLS 1.3 certificate from the node's ed25519 host key and
// starts a QUIC listener on the demultiplexed QUIC view of the shared socket.
func (d *directLink) startQUIC(pc net.PacketConn) error {
	cert, err := selfSignedCert(d.srv.hostPriv)
	if err != nil {
		return err
	}
	// Two server configs, picked per ClientHello. Rung 2 (DirectALPN, the stream
	// preface that carries the token) is the default, so an old caller or a
	// peer-relay leg is served unchanged. Rung 3 (DirectALPN3) is selected only
	// when the ClientHello offers it AND its SNI decodes to a token this node
	// just minted: the handshake auth then replaces the preface, saving a RTT.
	v2 := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN},
		MinVersion:   tls.VersionTLS13,
		// Rung 2 issues no session tickets. Its callers never resume, and a
		// ticket minted here would let the client later offer 0-RTT to a leg
		// that has no GetConfigForClient backstop — keeping tickets exclusively
		// on v3 means a cached ticket always proves the node served rung 3.
		SessionTicketsDisabled: true,
	}
	v3 := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	// One session-ticket key for the whole directLink lifetime, set explicitly so
	// tickets minted on one tunn-direct/3 connection decrypt on the next (a
	// 0-RTT resumption). crypto/tls auto-generates keys lazily per *tls.Config;
	// with a per-connection clone (older quic-go / Go workarounds) that would
	// seed a fresh key per handshake and no ticket would ever resume. Only v3
	// mints tickets, so v2 stays ticket-free.
	var ticketKey [32]byte
	if _, err := rand.Read(ticketKey[:]); err != nil {
		return err
	}
	v3.SetSessionTicketKeys([][32]byte{ticketKey})
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if !offersProto(hello.SupportedProtos, proto.DirectALPN3) {
				return v2, nil
			}
			tok, _, ok := proto.ParseDirectSNI(hello.ServerName)
			// Validate WITHOUT consuming (valid, not use): an unauthenticated
			// spoofed ClientHello must not burn a token before the handshake
			// completes. handleQUIC3 consumes it once the handshake is done.
			if !ok || !d.tokens.valid(tok) {
				return nil, errors.New("direct: unknown or missing punch token in SNI")
			}
			return v3, nil
		},
	}
	qconf := quicListenerConfig()
	d.quicTr = &quic.Transport{Conn: pc}
	// ListenEarly (with Allow0RTT on qconf) lets a repeat caller resume and send
	// its first byte in 0-RTT; Accept still returns an ordinary *quic.Conn, and
	// a 1-RTT connection is served exactly as before.
	ln, err := d.quicTr.ListenEarly(tlsConf, qconf)
	if err != nil {
		return err
	}
	d.quicLn = ln
	return nil
}

// offersProto reports whether ALPN protos contains want.
func offersProto(protos []string, want string) bool {
	for _, p := range protos {
		if p == want {
			return true
		}
	}
	return false
}

// acceptQUIC accepts QUIC connections until ctx is done.
func (d *directLink) acceptQUIC(ctx context.Context) {
	for {
		conn, err := d.quicLn.Accept(ctx)
		if err != nil {
			return
		}
		go d.handleQUIC(ctx, conn)
	}
}

// handleQUIC reads the first bidirectional stream's rung-2 preface, verifies
// and consumes its one-time punch token, answers the ack, and hands the stream
// to the inner SSH server. The stream carries the caller's own end-to-end SSH
// session, tracked by the same setKeys revocation path as a relayed session.
func (d *directLink) handleQUIC(ctx context.Context, conn *quic.Conn) {
	defer func() { _ = conn.CloseWithError(0, "") }()
	// Rung 3 carried the token and flags in the TLS handshake, so there is no
	// stream preface to read: dispatch straight from the negotiated ALPN.
	if conn.ConnectionState().TLS.NegotiatedProtocol == proto.DirectALPN3 {
		d.handleQUIC3(ctx, conn)
		return
	}
	sctx, cancel := context.WithTimeout(ctx, d.prefaceTimeout)
	defer cancel()
	st, err := conn.AcceptStream(sctx)
	if err != nil {
		return
	}
	_ = st.SetDeadline(time.Now().Add(d.prefaceTimeout))
	tok, flags, err := proto.ReadDirectHello(st)
	if err != nil {
		_ = st.Close()
		return
	}
	if !d.tokens.use(tok) {
		// Not a direct token for this node: it may be a peer-relay leg (a
		// caller or a target dialing R for a rung-3 splice).
		if slot, side, ok := d.relays.match(tok); ok {
			d.serveRelayLeg(slot, side, st, conn, flags)
			return
		}
		_ = st.Close()
		return
	}
	if err := proto.WriteDirectAck(st, flags); err != nil {
		_ = st.Close()
		return
	}
	d.signalPunch(tok)
	_ = st.SetDeadline(time.Time{})
	// The hello declares how the caller speaks the inner session: a diagnostic
	// flag routes straight to the diagnostic handler; a resume flag routes to
	// the resume engine (the stream's next bytes are the resume magic) so it
	// can reattach over the relayed leg if the direct link drops; otherwise the
	// raw inner sshd is served. Both the resume and the raw legs share the
	// node's resume manager, which is what makes the cross-transport reattach
	// work.
	qc := &quicStreamConn{Stream: st, conn: conn}
	switch {
	case flags&proto.DirectFlagDiag != 0:
		d.srv.serveDiag(qc)
	case flags&proto.DirectFlagResume != 0:
		d.srv.serveResume(qc, d.srv.resume)
	default:
		d.srv.serveConn(qc)
	}
}

// handleQUIC3 serves a rung-3 direct connection: the punch token and the hello
// flags rode the TLS handshake (ServerName + the tunn-direct/3 ALPN), so there
// is no stream preface and no ack. The handshake only validated the token (see
// startQUIC); we wait for the caller's first stream BEFORE consuming the
// one-time token: ListenEarly.Accept returns before the client completes the
// handshake, and callers race multiple candidates in parallel with the same
// token, so consuming before AcceptStream would let a half-open or losing
// candidate burn the token and reject every working candidate.
func (d *directLink) handleQUIC3(ctx context.Context, conn *quic.Conn) {
	tok, flags, ok := proto.ParseDirectSNI(conn.ConnectionState().TLS.ServerName)
	if !ok {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, d.prefaceTimeout)
	defer cancel()
	st, err := conn.AcceptStream(sctx)
	if err != nil {
		return
	}
	if !d.tokens.use(tok) {
		_ = st.Close()
		return
	}
	d.signalPunch(tok)
	_ = st.SetDeadline(time.Time{})
	qc := &quicStreamConn{Stream: st, conn: conn}
	switch {
	case flags&proto.DirectFlagDiag != 0:
		d.srv.serveDiag(qc)
	case flags&proto.DirectFlagResume != 0:
		d.srv.serveResume(qc, d.srv.resume)
	default:
		d.srv.serveConn(qc)
	}
}

// quicStreamConn adapts a QUIC stream to net.Conn for the inner SSH server: the
// stream's Read/Write/Close/deadlines, plus the connection's addresses.
type quicStreamConn struct {
	*quic.Stream
	conn *quic.Conn
}

func (c *quicStreamConn) LocalAddr() net.Addr  { return c.conn.LocalAddr() }
func (c *quicStreamConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

// CloseWrite half-closes the stream's write side (a QUIC FIN), so the peer
// reads the remaining bytes and its own end while this side's Read still drains
// the peer's direction. It is the splice's half-close; Close resets both.
func (c *quicStreamConn) CloseWrite() error { return c.Stream.Close() }

// Close terminates both directions of the QUIC stream (quic.Stream.Close alone
// only closes the write side, leaving a blocked Read open against a stalled
// revoked peer).
func (c *quicStreamConn) Close() error {
	c.Stream.CancelRead(0)
	return c.Stream.Close()
}

// selfSignedCert builds an in-memory TLS certificate whose key is the node's
// ed25519 host key, so a caller can pin the QUIC cert against the host_key it
// learned over the relay.
func selfSignedCert(priv ed25519.PrivateKey) (tls.Certificate, error) {
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return tls.Certificate{}, errors.New("direct: host key is not ed25519")
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "tunn.sh direct"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, nil
}

// ── punch ───────────────────────────────────────────────────────────────────

// handleProbe answers a valid ping with a pong and signals the punch as seen
// (so its spray can stop). A pong only signals. An invalid/expired token is
// ignored, so the node never answers a scanner or a stale peer.
func (d *directLink) handleProbe(b []byte, addr net.Addr) {
	tok := proto.PunchToken(b)
	if len(tok) == 0 || len(b) > punchProbeMax || (!d.tokens.valid(tok) && !d.relays.valid(tok)) {
		return
	}
	d.signalPunch(tok)
	if proto.PunchKind(b) == proto.PunchKindPing {
		_, _ = d.quicTr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPong, tok), addr)
	}
}

// signalPunch wakes any spray waiting on tok, non-blocking.
func (d *directLink) signalPunch(tok string) {
	d.punchMu.Lock()
	ch := d.punchSeen[tok]
	d.punchMu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// spray sends punch pings to cands every punchSprayInterval for up to
// punchSprayDuration, stopping early once a probe is answered or the QUIC
// session lands. It runs in its own goroutine (bounded).
func (d *directLink) spray(token string, cands []proto.Candidate) {
	seen := make(chan struct{}, 1)
	d.punchMu.Lock()
	d.punchSeen[token] = seen
	d.punchMu.Unlock()
	defer func() {
		d.punchMu.Lock()
		if d.punchSeen[token] == seen {
			delete(d.punchSeen, token)
		}
		d.punchMu.Unlock()
	}()

	var addrs []*net.UDPAddr
	for _, c := range cands {
		addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
		if err != nil {
			continue
		}
		addrs = append(addrs, addr)
	}
	if len(addrs) == 0 {
		return
	}
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, token)
	fire := func() {
		for _, a := range addrs {
			_, _ = d.quicTr.WriteTo(pkt, a)
		}
	}
	fire()
	ticker := time.NewTicker(punchSprayInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(punchSprayDuration)
	defer deadline.Stop()
	for {
		select {
		case <-seen:
			return
		case <-deadline.C:
			return
		case <-d.closed:
			return
		case <-ticker.C:
			fire()
		}
	}
}

// ── STUN keepalive ──────────────────────────────────────────────────────────

// netWatch is the slice of netmon.Watcher a directLink drives, so a test can
// substitute a controllable source of change events.
type netWatch interface {
	Changes() <-chan netmon.Change
	Start(ctx context.Context)
	Stop()
}

// watch returns the change watcher for this listener: the injected one in
// tests, otherwise a real netmon watcher.
func (d *directLink) watch() netWatch {
	if d.newWatch != nil {
		return d.newWatch()
	}
	return netmon.New(netmon.Config{})
}

// keepaliveLoop maintains the node's advertised candidates for the life of the
// listener: the initial STUN gather, the periodic srflx keepalive, and an
// immediate re-gather + publish whenever a userspace network change or wake is
// detected. It always runs, even with WAN STUN disabled, because a LAN switch
// still changes the host candidates the node advertises to callers, and it is
// the single goroutine that owns a STUN gather so the shared STUN socket never
// sees two overlapping transactions.
func (d *directLink) keepaliveLoop(ctx context.Context) {
	w := d.watch()
	w.Start(ctx)
	defer w.Stop()

	if !d.stun.disabled() {
		d.refreshStun(ctx, true)
	}
	t := time.NewTicker(stunKeepalive)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.refreshStun(ctx, false)
		case <-w.Changes():
			d.networkChanged(ctx)
		}
	}
}

// networkChanged reacts to a netmon event (an interface switch or a wake from
// sleep): it re-gathers the srflx when WAN STUN is on, and always pushes the
// current candidate set even if the srflx is unchanged, because the machine's
// local host addresses are exactly what a LAN move changes. Without this the
// new host candidates would not be published until the next keepalive tick
// (stunKeepalive = 25s) or a relay drop and reconnect.
func (d *directLink) networkChanged(ctx context.Context) {
	if !d.stun.disabled() {
		d.refreshStun(ctx, false)
	}
	d.publish()
	d.refreshStatus()
}

// resolveStunPair resolves the node's primary and secondary STUN UDP addresses
// concurrently, so a slow lookup for one does not serialize the other. primary
// must resolve; secondary is nil when it is unset, "off", or unresolvable.
func resolveStunPair(primary, secondary string) (paddr, saddr *net.UDPAddr, err error) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		paddr, err = net.ResolveUDPAddr("udp", primary)
	}()
	if secondary != "" && secondary != "off" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			saddr, _ = net.ResolveUDPAddr("udp", secondary)
		}()
	}
	wg.Wait()
	if err != nil {
		return nil, nil, err
	}
	return paddr, saddr, nil
}

// refreshStun re-learns the node's srflx mapping and symmetric-NAT verdict and,
// when the srflx candidate changed, pushes a candidates refresh. On a
// symmetric NAT the srflx is dropped (advertise host only), and the caller
// skips WAN punching at no cost.
func (d *directLink) refreshStun(ctx context.Context, initial bool) {
	paddr, secondary, err := resolveStunPair(d.stun.Primary, d.stun.Secondary)
	if err != nil {
		if initial {
			fmt.Fprintf(d.log, "tunn.sh: stun: %v (srflx disabled)\n", err)
		}
		return
	}
	rctx, cancel := context.WithTimeout(ctx, stunRefreshTimeout)
	defer cancel()
	res, err := stun.DetectNAT(rctx, d.stunPC, paddr, secondary)
	if err != nil {
		return
	}
	changed := d.setNAT(res.Class)
	if d.setSrflx(srflxCandidate(res.Mapped, res.Class == stun.NATSymmetric)) {
		changed = true
	}
	if changed {
		d.publish()
	}
	d.refreshStatus()
}

// srflxCandidate is the server-reflexive candidate for a STUN mapping, or nil
// when there is none to advertise: a symmetric NAT (the mapping is
// per-destination, so punching cannot work) or a mapping that is not a
// globally-routable public address. Pure, so the policy is unit-testable
// without a live STUN server.
func srflxCandidate(mapped netip.AddrPort, symmetric bool) *proto.Candidate {
	if symmetric {
		return nil
	}
	ip := mapped.Addr()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return nil
	}
	return &proto.Candidate{Type: "srflx", Host: ip.String(), Port: int(mapped.Port())}
}

// usableCandidates keeps only the caller candidates a node may dial: a literal
// IP, a real port, and not an address that can never be a peer (unspecified,
// multicast). Loopback is kept: a caller and node on the same host is a real
// case. The list is capped so a hostile PunchReq cannot make the node spray
// wide.
func usableCandidates(in []proto.Candidate) []proto.Candidate {
	const maxPunchCandidates = 16
	out := make([]proto.Candidate, 0, len(in))
	for _, c := range in {
		if len(out) >= maxPunchCandidates {
			break
		}
		ip, err := netip.ParseAddr(c.Host)
		if err != nil || ip.IsUnspecified() || ip.IsMulticast() {
			continue
		}
		if c.Port <= 0 || c.Port > 65535 {
			continue
		}
		if c.Type != "host" && c.Type != "srflx" {
			continue
		}
		out = append(out, c)
	}
	return out
}

// ── demux views ─────────────────────────────────────────────────────────────

// stunConn is the STUN client's view of the shared UDP socket. The raw socket
// now belongs to quic.Transport, so reads come from the non-QUIC channel that
// readNonQUIC fills and writes go through the transport (tr.WriteTo); this lets
// the STUN client gather on the same NAT mapping QUIC uses without either
// reading the other's datagrams. It satisfies stun.PacketConn.
type stunConn struct {
	tr     *quic.Transport
	ch     chan directPacket
	closed <-chan struct{}

	mu       sync.Mutex
	deadline time.Time
}

func (c *stunConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.mu.Lock()
	dl := c.deadline
	c.mu.Unlock()
	var timeout <-chan time.Time
	if !dl.IsZero() {
		t := time.NewTimer(time.Until(dl))
		defer t.Stop()
		timeout = t.C
	}
	select {
	case pk := <-c.ch:
		n := copy(p, pk.data)
		return n, pk.addr, nil
	case <-timeout:
		return 0, nil, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, nil, net.ErrClosed
	}
}

func (c *stunConn) WriteTo(p []byte, addr net.Addr) (int, error) { return c.tr.WriteTo(p, addr) }

func (c *stunConn) Close() error { return nil } // the shared socket is closed by directLink

func (c *stunConn) LocalAddr() net.Addr { return c.tr.Conn.LocalAddr() }

func (c *stunConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

func (c *stunConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

func (c *stunConn) SetWriteDeadline(time.Time) error { return nil }

// ── in-room peer relay (rung 3) ─────────────────────────────────────────────

const (
	// relaySlotTTL bounds how long a pairing slot on R waits for its second leg
	// before it is abandoned; it matches the server's relay setup window.
	relaySlotTTL = 15 * time.Second
	// relayMaxPairs bounds concurrently armed (and active) relayed pairs, so a
	// busy or hostile room cannot make a node splice unbounded streams.
	relayMaxPairs = 32
	// relayIdleTimeout closes a spliced pair that has carried no bytes for this
	// long, reclaiming a half-dead pair even if neither leg ever sends FIN.
	relayIdleTimeout = 10 * time.Minute
	// relayDialTimeout bounds the target B's race to dial the relay R.
	relayDialTimeout = 15 * time.Second
	// relayDrainTimeout is how long a splice waits, once one direction has
	// ended, for the other to finish (mirroring the central relay's drain), so
	// the survivor's pending bytes — a resume CLOSE frame included — reach the
	// peer before the leg is torn down.
	relayDrainTimeout = 5 * time.Second
)

// relaySide names which leg of a pairing a token identifies.
type relaySide uint8

const (
	sideA relaySide = iota
	sideB
)

// relayLeg is one dialed-in leg of a relayed pair: its QUIC connection and the
// stream that carries the (end-to-end encrypted) session through R.
type relayLeg struct {
	c    *quicStreamConn
	conn *quic.Conn
	// flags is the leg's declared intent (proto.DirectFlagResume /
	// DirectFlagDiag): how this side will speak the first inner-stream bytes.
	// It is copied into the partner's ack, so the serving side (the target B)
	// routes the session without sniffing — a resumed SSH session to the resume
	// engine, a diagnostic session to the diagnostic handler.
	flags byte
}

// relaySlot is one pairing armed by R for a caller ↔ target pair: the two
// one-time tokens, both peers' candidates (for the punch spray), and the two
// legs as they arrive. Whichever leg arrives second splices the pair; the first
// waits for the pair to resolve.
type relaySlot struct {
	tokenA, tokenB string
	peerACands     []proto.Candidate
	peerBCands     []proto.Candidate

	mu      sync.Mutex
	a, b    *relayLeg // legs as they arrive
	started bool      // pairing resolved (both legs present): rejects a duplicate leg
	expired bool      // the TTL elapsed before the partner arrived
	done    chan struct{}
	once    sync.Once
	timer   *time.Timer
}

// attach records a leg for side. ok is false for a duplicate leg, or a slot
// that already paired/expired. second reports that this leg completed the
// pairing and must run the splice; partner is the other leg when second is true.
func (s *relaySlot) attach(side relaySide, leg *relayLeg) (partner *relayLeg, second, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.expired {
		return nil, false, false
	}
	if side == sideA {
		if s.a != nil {
			return nil, false, false
		}
		s.a = leg
	} else {
		if s.b != nil {
			return nil, false, false
		}
		s.b = leg
	}
	if s.a != nil && s.b != nil {
		s.started = true
		if side == sideA {
			return s.b, true, true
		}
		return s.a, true, true
	}
	return nil, false, true
}

// closeDone wakes the first leg exactly once (pairing finished or TTL elapsed).
func (s *relaySlot) closeDone() { s.once.Do(func() { close(s.done) }) }

// relayTable maps the one-time pairing tokens of armed slots to their slot and
// side, bounded by max live pairs. A slot leaves the table when it pairs (its
// splice owns the legs) or when its TTL timer fires.
type relayTable struct {
	mu      sync.Mutex
	entries map[string]relayEntry
	active  map[*relaySlot]struct{}
	ttl     time.Duration
	max     int
}

// relayEntry is the table's mapping for one token: the slot it belongs to and
// which leg it names.
type relayEntry struct {
	slot *relaySlot
	side relaySide
}

func newRelayTable(ttl time.Duration, max int) *relayTable {
	return &relayTable{
		entries: map[string]relayEntry{},
		active:  map[*relaySlot]struct{}{},
		ttl:     ttl,
		max:     max,
	}
}

// install arms a pairing slot for the token pair (tokA, tokB). It returns false
// when a token is empty, duplicated, or already armed, or when the live-pair cap
// is reached — the caller answers the server "relay busy".
func (t *relayTable) install(tokA, tokB string, aC, bC []proto.Candidate) (*relaySlot, bool) {
	if tokA == "" || tokB == "" || tokA == tokB ||
		len(tokA) > proto.MaxDirectToken || len(tokB) > proto.MaxDirectToken {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.active) >= t.max {
		return nil, false
	}
	if _, ok := t.entries[tokA]; ok {
		return nil, false
	}
	if _, ok := t.entries[tokB]; ok {
		return nil, false
	}
	s := &relaySlot{tokenA: tokA, tokenB: tokB, peerACands: aC, peerBCands: bC, done: make(chan struct{})}
	t.active[s] = struct{}{}
	t.entries[tokA] = relayEntry{s, sideA}
	t.entries[tokB] = relayEntry{s, sideB}
	s.timer = time.AfterFunc(t.ttl, func() { t.expire(s) })
	return s, true
}

// match returns the slot and side a leg carrying tok belongs to.
func (t *relayTable) match(tok string) (*relaySlot, relaySide, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[tok]
	if !ok {
		return nil, 0, false
	}
	return e.slot, e.side, true
}

// valid reports whether tok belongs to an armed slot (for a punch probe, which
// must not consume it before the splice leg uses it).
func (t *relayTable) valid(tok string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.entries[tok]
	return ok
}

// activeCount is the number of armed slots (a test aid).
func (t *relayTable) activeCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.active)
}

// removeLocked detaches a slot: it leaves the table and its timer stops.
func (t *relayTable) removeLocked(s *relaySlot) {
	if _, ok := t.active[s]; !ok {
		return
	}
	delete(t.active, s)
	delete(t.entries, s.tokenA)
	delete(t.entries, s.tokenB)
	if s.timer != nil {
		s.timer.Stop()
	}
}

// complete resolves a slot whose two legs have paired: it leaves the table and
// stops its expiry timer, so the splice owns both legs from here.
func (t *relayTable) complete(s *relaySlot) {
	t.mu.Lock()
	t.removeLocked(s)
	t.mu.Unlock()
}

// expire abandons a slot whose TTL elapsed before its partner arrived. It is
// the time.AfterFunc callback (its own goroutine), so it is written to be safe
// against a pairing that races the timer.
func (t *relayTable) expire(s *relaySlot) {
	s.mu.Lock()
	if s.started || s.expired {
		s.mu.Unlock()
		return
	}
	s.expired = true
	s.mu.Unlock()
	t.mu.Lock()
	t.removeLocked(s)
	t.mu.Unlock()
	s.closeDone()
}

// serveRelayLeg runs one dialed-in leg of a relayed pair on R: it rendezvouses
// with the partner leg and, once both are present, writes DirectAck2 to both and
// splices them. The first leg blocks until the pair resolves (splice done or TTL
// expiry); the second writes both acks and runs the splice. R never inspects the
// bytes, so the inner session stays end to end between the two peers.
func (d *directLink) serveRelayLeg(slot *relaySlot, side relaySide, st *quic.Stream, conn *quic.Conn, flags byte) {
	_ = st.SetDeadline(time.Time{})
	leg := &relayLeg{c: &quicStreamConn{Stream: st, conn: conn}, conn: conn, flags: flags}
	partner, second, ok := slot.attach(side, leg)
	if !ok {
		_ = leg.c.Close()
		return
	}
	if !second {
		// First leg: it does not own closure. The splice (second leg) closes
		// both legs before it closes done; on a TTL expiry, closing here is
		// still safe (the leg is not part of any splice).
		select {
		case <-slot.done:
		case <-d.closed:
		}
		_ = leg.c.Close()
		return
	}
	// Second leg: the pair is complete and owns both legs now. Each ack
	// carries the OTHER leg's flags, so the target B (whichever leg it is)
	// learns how the caller will speak the inner stream — resume magic or a
	// diagnostic session — and routes it straight to the right handler, with
	// no timer and no sniff, at any RTT.
	d.relays.complete(slot)
	if err := proto.WriteDirectAck(leg.c, partner.flags); err != nil {
		_ = leg.c.Close()
		_ = partner.c.Close()
		slot.closeDone()
		return
	}
	if err := proto.WriteDirectAck(partner.c, leg.flags); err != nil {
		_ = leg.c.Close()
		_ = partner.c.Close()
		slot.closeDone()
		return
	}
	d.spliceRelay(leg, partner)
	slot.closeDone()
}

// spliceRelay copies bytes between the two legs in both directions until both
// end (EOF) or the pair is idle for relayIdle, then tears both down. Each
// direction is HALF-closed when it ends (a QUIC stream Close is a FIN, not a
// reset), so the peer reads the survivor's remaining bytes — the resume
// engine's CLOSE frame included — before its side finishes. A hard close the
// instant one direction ended would reset the survivor leg and make an ended
// session look like a dropped transport, sending a resume client into a
// reconnect loop. Closing either side ends both — R holds no session state
// across the copy.
func (d *directLink) spliceRelay(x, y *relayLeg) {
	xa, ya := newActivityConn(x.c), newActivityConn(y.c)
	idle := d.relayIdle
	if idle <= 0 {
		idle = relayIdleTimeout
	}
	tick := idle / 4
	if tick < 10*time.Millisecond {
		tick = 10 * time.Millisecond
	}
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-d.closed:
				return
			case <-t.C:
				if time.Since(xa.lastActive()) > idle || time.Since(ya.lastActive()) > idle {
					_ = x.c.Close()
					_ = y.c.Close()
					return
				}
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(ya, xa) // x → y
		_ = y.c.CloseWrite()   // FIN to y's peer, so it reads the last bytes
		close(done)
	}()
	_, _ = io.Copy(xa, ya) // y → x
	_ = x.c.CloseWrite()   // FIN to x's peer
	// Give the other direction a bounded window to finish (mirroring the
	// central relay's drain) before tearing both legs down.
	select {
	case <-done:
	case <-time.After(relayDrainTimeout):
	case <-d.closed:
	}
	_ = x.c.Close()
	_ = y.c.Close()
	close(stop)
}

// dialRelay runs the target node's side of a relayed pairing (B): it races R's
// candidates (host and srflx, so a co-located sandbox or VM reaches R over host
// routing even behind a symmetric NAT) with a QUIC dial pinned to R's host key,
// presents the pairing token, and hands the first leg that completes the preface
// to the inner SSH server — so a relayed session inherits ET resume and setKeys
// revocation. Losing dials are cancelled and closed.
func (d *directLink) dialRelay(ctrl proto.RelayControl) {
	hostPub, err := parseEd25519HostKey(ctrl.RelayHostKey)
	if err != nil || ctrl.Token == "" {
		return
	}
	cands := usableCandidates(ctrl.RelayCands)
	if len(cands) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), relayDialTimeout)
	defer cancel()
	// Cancel in-flight candidate dials promptly when the node shuts down, not
	// only at relayDialTimeout: the watcher is stopped on normal return so no
	// goroutine outlives dialRelay.
	stopClosed := make(chan struct{})
	defer close(stopClosed)
	go func() {
		select {
		case <-d.closed:
			cancel()
		case <-stopClosed:
		}
	}()

	// Keep the leg alive across idle stretches of an interactive session: R's
	// listener uses the same idle/keepalive, so neither side drops a quiet
	// splice at the QUIC idle timeout.
	qconf := quicConfig()

	// Spray the token at R's srflx candidates so R's NAT pinhole opens toward
	// this node; best effort and bounded.
	if srflx := filterSrflx(cands); len(srflx) > 0 {
		go d.spray(ctrl.Token, srflx)
	}

	type winner struct {
		c     *quicStreamConn
		conn  *quic.Conn
		flags byte
	}
	win := make(chan winner, 1)
	var once sync.Once
	for _, cand := range cands {
		go func(cand proto.Candidate) {
			addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(cand.Host, strconv.Itoa(cand.Port)))
			if err != nil {
				return
			}
			conn, err := d.quicTr.Dial(ctx, addr, directClientTLS(hostPub), qconf)
			if err != nil {
				return
			}
			// If another candidate wins and cancels ctx (or the node shuts
			// down) while this one is blocked in the preface
			// (OpenStreamSync / WriteDirectHello / ReadDirectAck), close conn
			// immediately so a loser is not leaked for relayDialTimeout.
			stopCancel := context.AfterFunc(ctx, func() { _ = conn.CloseWithError(0, "") })
			st, err := conn.OpenStreamSync(ctx)
			if err != nil {
				stopCancel()
				_ = conn.CloseWithError(0, "")
				return
			}
			_ = st.SetDeadline(time.Now().Add(relayDialTimeout))
			// B declares to R that it serves the diagnostic protocol (its own
			// hello flags are copied into A's ack by R, so the caller learns
			// the path supports diagnostics); it requests nothing itself, and
			// learns the caller's intent from R's ack.
			if err := proto.WriteDirectHello(st, ctrl.Token, proto.DirectFlagDiag); err != nil {
				stopCancel()
				_ = conn.CloseWithError(0, "")
				return
			}
			peerFlags, err := proto.ReadDirectAck(st)
			if err != nil {
				stopCancel()
				_ = conn.CloseWithError(0, "")
				return
			}
			_ = st.SetDeadline(time.Time{})
			won := false
			once.Do(func() {
				// Claim the win only if ctx was not cancelled at the same
				// instant: stopCancel() returns false when the AfterFunc
				// already fired and is closing conn, so never hand a closing
				// conn to the session handler.
				if !stopCancel() {
					return
				}
				won = true
				win <- winner{c: &quicStreamConn{Stream: st, conn: conn}, conn: conn, flags: peerFlags}
			})
			if !won {
				_ = conn.CloseWithError(0, "")
			}
		}(cand)
	}

	var w winner
	select {
	case w = <-win:
	case <-ctx.Done():
		return
	}
	cancel() // abort the losing dials (their AfterFunc closes each conn)
	// The relay ack carried the caller's flags (R copies them from the
	// caller's leg), so route straight to the right handler without a sniff: a
	// diagnostic session to the diagnostic handler, a resumed session to the
	// resume engine, else the raw inner sshd.
	switch {
	case w.flags&proto.DirectFlagDiag != 0:
		d.srv.serveDiag(w.c)
	case w.flags&proto.DirectFlagResume != 0:
		d.srv.serveResume(w.c, d.srv.resume)
	default:
		d.srv.serveConn(w.c)
	}
	_ = w.conn.CloseWithError(0, "")
}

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
		NextProtos:         []string{proto.DirectALPN},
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
