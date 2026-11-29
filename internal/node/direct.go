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
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

const (
	// directPrefaceTimeout bounds how long a direct connection may take to
	// finish its preface exchange before the node hangs up, so a port scanner
	// or a stray service cannot pin a goroutine.
	directPrefaceTimeout = 5 * time.Second

	// directALPN is the ALPN the rung-2 direct link negotiates, versioned so a
	// future rung can tell endpoints apart.
	directALPN = "tunn-direct/2"

	// punchMagic prefixes a UDP punch probe/pong, so the single UDP socket can
	// tell a probe from a STUN message or a QUIC packet by its first bytes.
	punchMagic     = "tunnpnc!"
	punchVersion   = 1
	punchKindPing  = 'p' // ask the peer to open / confirm the path
	punchKindPong  = 'q' // the answer; never itself answered
	punchPrefixLen = len(punchMagic) + 2
	// punchTokenTTL is how long a recorded punch token admits a probe or a
	// QUIC session. Short: it is spent within the race window, and a stale
	// token must not reopen a path.
	punchTokenTTL = 15 * time.Second
	// punchTokenMax bounds a recorded token and a token presented on the wire.
	punchTokenMax = 256
	// punchSprayInterval and punchSprayDuration pace the node's probe spray at
	// the caller's candidates: every 100ms for ~1.5s, stopping early once a
	// probe is answered or the QUIC session lands.
	punchSprayInterval = 100 * time.Millisecond
	punchSprayDuration = 1500 * time.Millisecond
	// punchProbeMax bounds a received probe datagram (magic + token).
	punchProbeMax = punchPrefixLen + punchTokenMax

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
//   - a rung-1 TCP listener on the same port number, kept as a compatibility
//     shim so the shipped rung-1 `tunn dial` keeps working until rung 2's
//     caller replaces it (then the TCP listener is removed and the UDP socket
//     stands alone);
//   - a persistent STUN keepalive that learns/refreshes the srflx candidate and
//     pushes a `candidates` control-plane refresh whenever it changes.
//
// The advertised candidate port is therefore the shared port: a rung-1 caller
// reaches it over TCP, a rung-2 caller over QUIC.
type directLink struct {
	srv *innerServer
	log io.Writer

	pc     net.PacketConn // the unified UDP socket
	port   int
	tcpLn  net.Listener // rung-1 compat listener on the same port (may be nil)
	tcpOK  bool
	stunPC *chanConn // demultiplexed STUN view

	stunCh chan directPacket
	quicCh chan directPacket

	quicTr *quic.Transport
	quicLn *quic.Listener

	tokens *tokenTable

	mu    sync.Mutex
	srflx *proto.Candidate // nil when absent or symmetric NAT

	ctrlMu         sync.Mutex
	ctrl           *proto.Conn // active control stream, for a live candidates refresh
	pendingPublish bool        // srflx changed while ctrl was nil (e.g. during hello↔welcome)

	punchMu   sync.Mutex
	punchSeen map[string]chan struct{}

	prefaceTimeout time.Duration
	stun           StunConfig

	closed    chan struct{}
	closeOnce sync.Once
}

// listenDirect binds the direct listeners (UDP always, TCP as a rung-1 shim) on
// one shared port and wires the QUIC server. A bind failure is not fatal: the
// node still serves over the relay and just advertises no candidates. It
// returns nil in that case (all methods are nil-safe).
func listenDirect(srv *innerServer, log io.Writer, sc StunConfig) *directLink {
	pc, tcpLn, port, err := bindPairedPort()
	if err != nil {
		fmt.Fprintf(log, "tunn.sh: direct listener: %v (direct links disabled)\n", err)
		return nil
	}
	if tcpLn == nil {
		fmt.Fprintf(log, "tunn.sh: direct listener: no free TCP port for the rung-1 shim; direct TCP disabled\n")
	}
	d := &directLink{
		srv:            srv,
		log:            log,
		pc:             pc,
		tcpLn:          tcpLn,
		tcpOK:          tcpLn != nil,
		port:           port,
		stunCh:         make(chan directPacket, 32),
		quicCh:         make(chan directPacket, 256),
		tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
		punchSeen:      map[string]chan struct{}{},
		prefaceTimeout: directPrefaceTimeout,
		stun:           sc,
		closed:         make(chan struct{}),
	}
	d.stunPC = &chanConn{pc: pc, ch: d.stunCh, closed: d.closed}
	if err := d.startQUIC(pc); err != nil {
		fmt.Fprintf(log, "tunn.sh: direct listener: quic: %v (direct links disabled)\n", err)
		_ = d.Close()
		return nil
	}
	return d
}

// bindPairedPort binds a UDP socket and a TCP listener on the same port number,
// so one advertised candidate answers both a rung-1 TCP dial and a rung-2 QUIC
// dial. It retries a few times because the OS may hand out an ephemeral UDP
// port already taken by another process's TCP socket. If no shared port is
// found it returns a UDP-only binding (tcpLn nil).
func bindPairedPort() (net.PacketConn, net.Listener, int, error) {
	for i := 0; i < 25; i++ {
		pc, err := net.ListenPacket("udp", ":0")
		if err != nil {
			return nil, nil, 0, err
		}
		port := pc.LocalAddr().(*net.UDPAddr).Port
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			_ = pc.Close()
			continue
		}
		return pc, ln, port, nil
	}
	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		return nil, nil, 0, err
	}
	return pc, nil, pc.LocalAddr().(*net.UDPAddr).Port, nil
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
	if err := c.Send(proto.Msg{Type: proto.TypeCandidates, Candidates: d.candidates()}); err != nil {
		fmt.Fprintf(d.log, "tunn.sh: candidates refresh: %v\n", err)
	}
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
	go d.readLoop(ctx)
	if d.tcpLn != nil {
		go d.serveTCP(ctx)
	}
	go d.acceptQUIC(ctx)
	if !d.stun.disabled() {
		go d.stunLoop(ctx)
	}
	<-ctx.Done()
	_ = d.Close()
}

// readLoop demultiplexes every inbound datagram on the shared UDP socket by its
// first bytes: a STUN message to the STUN client view, a punch probe to the
// probe handler, and everything else to the QUIC transport.
func (d *directLink) readLoop(_ context.Context) {
	buf := make([]byte, 65535)
	for {
		n, addr, err := d.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		b := make([]byte, n)
		copy(b, buf[:n])
		switch classifyPacket(b) {
		case packetSTUN:
			d.enqueue(d.stunCh, directPacket{b, addr})
		case packetPunch:
			d.handleProbe(b, addr)
		default:
			d.enqueue(d.quicCh, directPacket{b, addr})
		}
	}
}

// packetClass names what the demux does with a datagram.
type packetClass int

const (
	packetSTUN  packetClass = iota // a STUN message → the STUN client view
	packetPunch                    // a punch probe/pong → handled inline
	packetQUIC                     // everything else → the QUIC transport
)

// classifyPacket routes a datagram by its leading bytes: STUN is magic-cookie
// framed, a punch probe carries the punch magic, and the rest is QUIC.
func classifyPacket(b []byte) packetClass {
	switch {
	case stun.IsPacket(b):
		return packetSTUN
	case isPunchProbe(b):
		return packetPunch
	default:
		return packetQUIC
	}
}

// enqueue never blocks: a full queue drops the datagram (fine for UDP).
func (d *directLink) enqueue(ch chan directPacket, p directPacket) {
	select {
	case ch <- p:
	default:
	}
}

// serveTCP accepts rung-1 TCP dials (the compatibility shim) until ctx is done.
func (d *directLink) serveTCP(_ context.Context) {
	for {
		c, err := d.tcpLn.Accept()
		if err != nil {
			return
		}
		go d.handle(c)
	}
}

// handle validates the rung-1 direct-link preface, answers the ack, then hands
// the socket to the inner SSH server. Both preface read and ack write are
// bounded; the deadline is cleared before the hand-off so the SSH handshake is
// not rushed.
func (d *directLink) handle(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(d.prefaceTimeout))
	if _, err := proto.ReadDirectHello(c); err != nil {
		_ = c.Close()
		return
	}
	if err := proto.WriteDirectAck(c, proto.DirectVersion); err != nil {
		_ = c.Close()
		return
	}
	_ = c.SetDeadline(time.Time{})
	d.srv.serveConn(c)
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
		if d.tcpLn != nil {
			_ = d.tcpLn.Close()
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
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{directALPN},
		MinVersion:   tls.VersionTLS13,
	}
	qconf := &quic.Config{
		MaxIdleTimeout:  60 * time.Second,
		KeepAlivePeriod: 25 * time.Second,
	}
	d.quicTr = &quic.Transport{Conn: &chanConn{pc: pc, ch: d.quicCh, closed: d.closed}}
	ln, err := d.quicTr.Listen(tlsConf, qconf)
	if err != nil {
		return err
	}
	d.quicLn = ln
	return nil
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
	sctx, cancel := context.WithTimeout(ctx, d.prefaceTimeout)
	defer cancel()
	st, err := conn.AcceptStream(sctx)
	if err != nil {
		return
	}
	_ = st.SetDeadline(time.Now().Add(d.prefaceTimeout))
	tok, err := proto.ReadDirectHello2(st)
	if err != nil {
		_ = st.Close()
		return
	}
	if !d.tokens.use(tok) {
		_ = st.Close()
		return
	}
	if err := proto.WriteDirectAck2(st); err != nil {
		_ = st.Close()
		return
	}
	d.signalPunch(tok)
	_ = st.SetDeadline(time.Time{})
	d.srv.serveConn(&quicStreamConn{Stream: st, conn: conn})
}

// quicStreamConn adapts a QUIC stream to net.Conn for the inner SSH server: the
// stream's Read/Write/Close/deadlines, plus the connection's addresses.
type quicStreamConn struct {
	*quic.Stream
	conn *quic.Conn
}

func (c *quicStreamConn) LocalAddr() net.Addr  { return c.conn.LocalAddr() }
func (c *quicStreamConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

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

// encodeProbe builds a punch probe/pong: magic, version, kind, token.
func encodeProbe(kind byte, token string) []byte {
	b := make([]byte, 0, punchPrefixLen+len(token))
	b = append(b, punchMagic...)
	b = append(b, punchVersion, kind)
	return append(b, token...)
}

// isPunchProbe reports whether b is a well-formed punch probe or pong.
func isPunchProbe(b []byte) bool {
	return len(b) >= punchPrefixLen &&
		string(b[:len(punchMagic)]) == punchMagic &&
		b[len(punchMagic)] == punchVersion &&
		(b[len(punchMagic)+1] == punchKindPing || b[len(punchMagic)+1] == punchKindPong)
}

// punchKind returns the kind byte of a probe (valid only when isPunchProbe).
func punchKind(b []byte) byte { return b[len(punchMagic)+1] }

// handleProbe answers a valid ping with a pong and signals the punch as seen
// (so its spray can stop). A pong only signals. An invalid/expired token is
// ignored, so the node never answers a scanner or a stale peer.
func (d *directLink) handleProbe(b []byte, addr net.Addr) {
	tok := string(b[punchPrefixLen:])
	if len(tok) == 0 || len(b) > punchProbeMax || !d.tokens.valid(tok) {
		return
	}
	d.signalPunch(tok)
	if punchKind(b) == punchKindPing {
		_, _ = d.pc.WriteTo(encodeProbe(punchKindPong, tok), addr)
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
	pkt := encodeProbe(punchKindPing, token)
	fire := func() {
		for _, a := range addrs {
			_, _ = d.pc.WriteTo(pkt, a)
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

// stunLoop runs the initial dual-STUN gather and the periodic keepalive until
// ctx is done. Every gather is bounded and failure-tolerant: an unreachable
// STUN server leaves the node relay-only, it never blocks the relay connect.
func (d *directLink) stunLoop(ctx context.Context) {
	d.refreshStun(ctx, true)
	t := time.NewTicker(stunKeepalive)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.refreshStun(ctx, false)
		}
	}
}

// refreshStun re-learns the node's srflx mapping and symmetric-NAT verdict and,
// when the srflx candidate changed, pushes a candidates refresh. On a
// symmetric NAT the srflx is dropped (advertise host only), and the caller
// skips WAN punching at no cost.
func (d *directLink) refreshStun(ctx context.Context, initial bool) {
	primary, err := net.ResolveUDPAddr("udp", d.stun.Primary)
	if err != nil {
		if initial {
			fmt.Fprintf(d.log, "tunn.sh: stun: %v (srflx disabled)\n", err)
		}
		return
	}
	var secondary *net.UDPAddr
	if d.stun.Secondary != "" && d.stun.Secondary != "off" {
		secondary, _ = net.ResolveUDPAddr("udp", d.stun.Secondary)
	}
	rctx, cancel := context.WithTimeout(ctx, stunRefreshTimeout)
	defer cancel()
	mapped, symmetric, err := stun.DetectSymmetric(rctx, d.stunPC, primary, secondary)
	if err != nil {
		return
	}
	if d.setSrflx(srflxCandidate(mapped, symmetric)) {
		d.publish()
	}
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

// chanConn is a net.PacketConn view over a demultiplexed packet channel: reads
// come from ch, writes go to the shared real socket pc. It lets the node hand
// the same UDP socket to two consumers (the STUN client and the QUIC
// transport) without either reading the other's datagrams.
type chanConn struct {
	pc     net.PacketConn
	ch     chan directPacket
	closed <-chan struct{}

	mu       sync.Mutex
	deadline time.Time
}

func (c *chanConn) ReadFrom(p []byte) (int, net.Addr, error) {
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

func (c *chanConn) WriteTo(p []byte, addr net.Addr) (int, error) { return c.pc.WriteTo(p, addr) }

func (c *chanConn) Close() error { return nil } // the shared socket is closed by directLink

func (c *chanConn) LocalAddr() net.Addr { return c.pc.LocalAddr() }

func (c *chanConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

func (c *chanConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

func (c *chanConn) SetWriteDeadline(time.Time) error { return nil }
