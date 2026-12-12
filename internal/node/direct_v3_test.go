package node

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/geneve"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// ── rung-3 (tunn-direct/3) direct handshake auth ─────────────────────────────

// pinClientTLS builds the caller's QUIC TLS config: it pins the node's host key,
// and — when v3 is set — offers tunn-direct/3 with the token and flags carried
// in the ServerName, exactly as dial.pinTLSDirect does. When v3 is false it
// offers the removed legacy "tunn-direct/2" ALPN with no SNI.
func pinClientTLS(hostPriv ed25519.PrivateKey, v3 bool, token string, flags byte) *tls.Config {
	cfg := &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"tunn-direct/2"},
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("no certificate")
			}
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPriv.Public()) {
				return errors.New("node certificate does not match its host key")
			}
			return nil
		},
	}
	if v3 {
		cfg.NextProtos = []string{proto.DirectALPN3}
		if sni := proto.EncodeDirectSNI(token, flags); sni != "" {
			cfg.ServerName = sni
		}
	}
	return cfg
}

// clientTLS3 is pinClientTLS(t, ..., v3: true) for the common case.
func clientTLS3(t *testing.T, hostPriv ed25519.PrivateKey, token string, flags byte) *tls.Config {
	t.Helper()
	return pinClientTLS(hostPriv, true, token, flags)
}

// loopbackPacketConn binds a loopback UDP socket for one end of a test link.
func loopbackPacketConn(t *testing.T) net.PacketConn {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

// testQUICConfig returns a client QUIC config whose HandshakeIdleTimeout won't
// preempt the test's context deadline (quic-go defaults to 5s when unset, which
// can flake under -race + parallel package load on macOS CI runners).
func testQUICConfig() *quic.Config {
	return &quic.Config{HandshakeIdleTimeout: 15 * time.Second}
}

// dialDirect dials the node's QUIC listener over pc with the given TLS config.
// It fails the test on a dial error and cleans the connection up; the caller
// owns closing pc and tr.
func dialDirect(t *testing.T, pc net.PacketConn, dl *directLink, tlsConf *tls.Config) (*quic.Conn, *quic.Transport) {
	t.Helper()
	tr := &quic.Transport{Conn: pc}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, tlsConf, testQUICConfig())
	if err != nil {
		_ = tr.Close()
		t.Fatalf("quic dial: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.CloseWithError(0, "")
		_ = tr.Close()
	})
	return conn, tr
}

// dialErr dials and returns the error instead of failing, for refusal cases.
func dialErr(t *testing.T, dl *directLink, hostPriv ed25519.PrivateKey, token string, flags byte) error {
	t.Helper()
	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, pinClientTLS(hostPriv, true, token, flags), testQUICConfig())
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		return err
	}
	t.Cleanup(func() {
		_ = conn.CloseWithError(0, "")
		_ = tr.Close()
		_ = pc.Close()
	})
	return nil
}

// startDirectOn serves a direct listener over an injected PacketConn (so a test
// can wrap it with a link delay), mirroring listenDirect's construction.
func startDirectOn(t *testing.T, srv *innerServer, pc net.PacketConn) *directLink {
	t.Helper()
	dl := &directLink{
		srv:            srv,
		log:            io.Discard,
		pc:             pc,
		port:           pc.LocalAddr().(*net.UDPAddr).Port,
		stunCh:         make(chan stun.Datagram, 32),
		tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
		relays:         newRelayTable(relayBindLifetime, relaySteadyStateLifetime, relayMaxPairs),
		punchSeen:      map[string]chan struct{}{},
		prefaceTimeout: directPrefaceTimeout,
		stun:           StunConfig{Primary: "off"},
		closed:         make(chan struct{}),
	}
	if err := dl.startQUIC(pc); err != nil {
		t.Fatalf("startQUIC: %v", err)
	}
	dl.nat = stun.NATDisabled
	dl.stunPC = stun.NewChanConn(dl.quicTr.WriteTo, dl.quicTr.Conn.LocalAddr, dl.stunCh, dl.closed)
	srv.direct = dl
	ctx, cancel := context.WithCancel(context.Background())
	go dl.serve(ctx)
	t.Cleanup(func() {
		cancel()
		_ = dl.Close()
	})
	return dl
}

// An unknown or empty token is refused during the TLS handshake, and a token
// spent by one rung-3 connect is not admitted again (the node consumes it once).
func TestDirectV3RejectsBadToken(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "v3-good"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	// An empty or unknown token aborts the handshake (GetConfigForClient).
	for _, tok := range []string{"", "v3-unknown"} {
		if err := dialErr(t, dl, srv.hostPriv, tok, 0); err == nil {
			t.Fatalf("rung-3 dial with token %q succeeded; want refusal", tok)
		}
	}

	// A good token admits one stream, then is spent.
	conn, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, srv.hostPriv, "v3-good", proto.DirectFlagDiag))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := diag.NewConn(&quicStreamConn{Stream: st, conn: conn}).Ping([]byte("spend")); err != nil {
		t.Fatalf("diag ping: %v", err)
	}
	_ = conn.CloseWithError(0, "")
	// handleQUIC3 consumes the token once the first stream is accepted; wait
	// for that before asserting the second dial is refused.
	eventually(t, 2*time.Second, "v3-good token to be spent", func() bool {
		return !dl.tokens.valid("v3-good")
	})
	if err := dialErr(t, dl, srv.hostPriv, "v3-good", 0); err == nil {
		t.Fatal("rung-3 dial with a spent token succeeded; want refusal")
	}
}

// A rung-3 connection that completes the handshake (or is half-open via
// ListenEarly) and closes without opening/writing a stream must NOT consume the
// one-time punch token. Callers race multiple LAN/WAN candidates in parallel
// with the same token; burning the token before AcceptStream lets a losing or
// asymmetric candidate kill every working candidate.
func TestDirectV3UnopenedConnDoesNotBurnToken(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "v3-race"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	// Simulate a losing / half-open parallel race candidate: completes QUIC
	// handshake on the node, never writes a stream, and closes.
	loser, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, srv.hostPriv, "v3-race", proto.DirectFlagDiag))
	_ = loser.CloseWithError(0, "")

	// Wait until the node's accept goroutine observes the loser's AcceptStream
	// error; the token must remain valid.
	eventually(t, 2*time.Second, "node to observe unopened loser close", func() bool {
		return dl.acceptStreamErrs.Load() >= 1
	})
	if !dl.tokens.valid("v3-race") {
		t.Fatal("unopened rung-3 connection burned the one-time punch token")
	}

	// The winning parallel candidate with the same token must succeed.
	winner, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, srv.hostPriv, "v3-race", proto.DirectFlagDiag))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := winner.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("winner open stream: %v", err)
	}
	if _, err := diag.NewConn(&quicStreamConn{Stream: st, conn: winner}).Ping([]byte("winner")); err != nil {
		t.Fatalf("winner diag ping: %v", err)
	}
	_ = winner.CloseWithError(0, "")

	// Once the winning stream has been served, the token must be spent.
	eventually(t, 2*time.Second, "v3-race token to be spent", func() bool {
		return !dl.tokens.valid("v3-race")
	})
	if err := dialErr(t, dl, srv.hostPriv, "v3-race", proto.DirectFlagDiag); err == nil {
		t.Fatal("rung-3 dial after winning stream succeeded; want refusal")
	}
}

// A legacy rung-2-only caller (tunn-direct/2) is rejected at the TLS handshake.
func TestDirectV3RejectsV2Caller(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), `printf ok`)
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "v2-tok"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}
	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}
	if _, err := tr.Dial(ctx, addr, pinClientTLS(srv.hostPriv, false, "", 0), testQUICConfig()); err == nil {
		t.Fatal("legacy tunn-direct/2 caller was accepted")
	}
}

// delayConn wraps a PacketConn and delays each outgoing datagram by d, so a link
// with one-way latency d shows up as 2*d of round-trip time when both ends are
// wrapped. Reads delegate straight to the socket.
type delayConn struct {
	net.PacketConn
	d    time.Duration
	done chan struct{}
}

func newDelayConn(pc net.PacketConn, d time.Duration) *delayConn {
	return &delayConn{PacketConn: pc, d: d, done: make(chan struct{})}
}

func (c *delayConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	cp := append([]byte(nil), b...)
	time.AfterFunc(c.d, func() {
		select {
		case <-c.done:
		default:
			_, _ = c.PacketConn.WriteTo(cp, addr)
		}
	})
	return len(b), nil
}

func (c *delayConn) Close() error {
	select {
	case <-c.done:
	default:
		close(c.done)
	}
	return c.PacketConn.Close()
}

// TestDirectV3ConnectsInOneRTT proves the rung-3 handshake auth removes a round
// trip: over a link with RTT = 2*d, a rung-3 connect (handshake + local stream
// open, no preface) lands in about one RTT, while a rung-2 connect pays the
// handshake PLUS the preface round trip (about two RTTs). If the node stops
// offering tunn-direct/3, the rung-3 dial negotiates tunn-direct/2 and pays the
// preface, pushing it over the one-RTT bound.
func TestDirectV3ConnectsInOneRTT(t *testing.T) {
	t.Parallel()
	const d = 120 * time.Millisecond
	rtt := 2 * d
	bound := time.Duration(1.6 * float64(rtt))

	srv := newInnerServer(hostKey(t), "")
	dl := startDirectOn(t, srv, newDelayConn(loopbackPacketConn(t), d))
	for _, tok := range []string{"rtt-v3", "rtt-v2"} {
		if r := punch(t, srv, proto.PunchReq{Token: tok}); !r.OK {
			t.Fatalf("punch refused: %+v", r)
		}
	}

	pc := newDelayConn(loopbackPacketConn(t), d)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	// Rung 3: handshake (2*d) + a local stream open (0-RTT) = ~1 RTT.
	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dcancel()
	t3 := time.Now()
	conn3, err := tr.Dial(dctx, addr, clientTLS3(t, srv.hostPriv, "rtt-v3", 0), testQUICConfig())
	if err != nil {
		t.Fatalf("rung-3 dial: %v", err)
	}
	defer conn3.CloseWithError(0, "")
	if got := conn3.ConnectionState().TLS.NegotiatedProtocol; got != proto.DirectALPN3 {
		t.Fatalf("negotiated ALPN = %q; want %q", got, proto.DirectALPN3)
	}
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	st3, err := conn3.OpenStreamSync(sctx)
	scancel()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer st3.Close()
	connect3 := time.Since(t3)

	if connect3 > bound {
		t.Fatalf("rung-3 connect = %v; want < 1.6×RTT (%v) — the preface RTT was not saved", connect3, bound)
	}
	t.Logf("rtt=%v rung3=%v", rtt, connect3)
}

// constSessionCache mirrors dial.ticketCache's host-key binding: it keeps one
// ClientSessionState and ignores the session key, because the node's SNI carries
// a fresh one-time punch token on every dial, so a stdlib cache keyed by the
// ServerName would never resume.
type constSessionCache struct {
	mu sync.Mutex
	cs *tls.ClientSessionState
}

func (c *constSessionCache) Get(string) (*tls.ClientSessionState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cs, c.cs != nil
}

func (c *constSessionCache) Put(_ string, cs *tls.ClientSessionState) {
	if cs == nil {
		return
	}
	c.mu.Lock()
	c.cs = cs
	c.mu.Unlock()
}

func (c *constSessionCache) loaded() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cs != nil
}

// TestDirectV30RTT proves the node's direct listener supports QUIC 0-RTT: after
// one connect warms a session ticket, a second connect with a NEW punch token
// (hence a new SNI) resumes from that ticket and the node reports Used0RTT, and
// the whole dial + first echo fits in about one RTT where a 1-RTT connect plus
// echo costs two. It fails if the listener stops calling ListenEarly / Allow0RTT
// or if the session-ticket key is not stable across connections.
func TestDirectV30RTT(t *testing.T) {
	t.Parallel()
	const d = 60 * time.Millisecond
	rtt := 2 * d
	bound := time.Duration(1.5 * float64(rtt))

	srv := newInnerServer(hostKey(t), "")
	dl := startDirectOn(t, srv, newDelayConn(loopbackPacketConn(t), d))
	tokens := []string{"v3-0rtt-a", "v3-0rtt-b"}
	for _, tok := range tokens {
		if r := punch(t, srv, proto.PunchReq{Token: tok}); !r.OK {
			t.Fatalf("punch refused: %+v", r)
		}
	}

	pc := newDelayConn(loopbackPacketConn(t), d)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() {
		_ = tr.Close()
		_ = pc.Close()
	})
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}
	cache := &constSessionCache{}

	dctx, dcancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer dcancel()

	// Warm: a plain 1-RTT rung-3 connect that receives the session ticket.
	warmTLS := clientTLS3(t, srv.hostPriv, tokens[0], proto.DirectFlagDiag)
	warmTLS.ClientSessionCache = cache
	warm, err := tr.Dial(dctx, addr, warmTLS, testQUICConfig())
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	if warm.ConnectionState().Used0RTT {
		t.Fatal("the warm dial used 0-RTT (a ticket cannot exist yet)")
	}
	eventually(t, 3*time.Second, "the node to issue a session ticket", cache.loaded)
	_ = warm.CloseWithError(0, "")

	// 0-RTT: a NEW punch token (new SNI) resumed from the cached ticket.
	earlyTLS := clientTLS3(t, srv.hostPriv, tokens[1], proto.DirectFlagDiag)
	earlyTLS.ClientSessionCache = cache
	t0 := time.Now()
	conn, err := tr.DialEarly(dctx, addr, earlyTLS, testQUICConfig())
	if err != nil {
		t.Fatalf("0-RTT dial: %v", err)
	}
	defer conn.CloseWithError(0, "")
	st, err := conn.OpenStreamSync(dctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := diag.NewConn(&quicStreamConn{Stream: st, conn: conn}).Ping([]byte("0rtt")); err != nil {
		t.Fatalf("0-RTT ping: %v", err)
	}
	elapsed := time.Since(t0)
	select {
	case <-conn.HandshakeComplete():
	case <-time.After(5 * time.Second):
		t.Fatal("the 0-RTT handshake never completed")
	}
	if !conn.ConnectionState().Used0RTT {
		t.Fatal("the node did not accept 0-RTT (Allow0RTT / ListenEarly missing?)")
	}
	if elapsed > bound {
		t.Fatalf("0-RTT dial + first echo = %v; want < 1.5×RTT (%v)", elapsed, bound)
	}
	t.Logf("rtt=%v 0-RTT dial+echo=%v", rtt, elapsed)
}

// ── ticket-only (warm LAN) resumption ────────────────────────────────────────

// ticketClientTLS builds a caller TLS config for a ticket-only dial: the SNI is
// proto.EncodeDirectTicketSNI(flags) (no punch token), the node's host key is
// pinned, and tunn-direct/3 is offered.
func ticketClientTLS(hostPriv ed25519.PrivateKey, flags byte) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN3},
		MinVersion:         tls.VersionTLS13,
		ServerName:         proto.EncodeDirectTicketSNI(flags),
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("no certificate")
			}
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPriv.Public()) {
				return errors.New("node certificate does not match its host key")
			}
			return nil
		},
	}
}

// warmTicket mints a ticket-only-capable session on the node: it dials with a
// fresh token SNI (so the node serves rung 3) and waits for the client cache to
// receive the TLS session ticket.
func warmTicket(t *testing.T, tr *quic.Transport, addr *net.UDPAddr, srv *innerServer, token string, cache tls.ClientSessionCache) {
	t.Helper()
	tlsWarm := pinClientTLS(srv.hostPriv, true, token, proto.DirectFlagDiag)
	tlsWarm.ClientSessionCache = cache
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, addr, tlsWarm, testQUICConfig())
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("warm open stream: %v", err)
	}
	if _, err := diag.NewConn(&quicStreamConn{Stream: st, conn: conn}).Ping([]byte("warm")); err != nil {
		t.Fatalf("warm diag ping: %v", err)
	}
	// The ticket arrives just after the handshake.
	sc, ok := cache.(*constSessionCache)
	if !ok {
		t.Fatal("warmTicket needs a *constSessionCache")
	}
	eventually(t, 3*time.Second, "the node to issue a session ticket", sc.loaded)
	_ = conn.CloseWithError(0, "")
}

// servedDiag dials the node with tlsConf and reports whether a diagnostic
// stream was actually served (a dial + ping both succeed).
func servedDiag(t *testing.T, tr *quic.Transport, addr *net.UDPAddr, tlsConf *tls.Config, early bool) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var (
		conn *quic.Conn
		err  error
	)
	if early {
		qconf := testQUICConfig()
		qconf.Allow0RTT = true
		conn, err = tr.DialEarly(ctx, addr, tlsConf, qconf)
	} else {
		conn, err = tr.Dial(ctx, addr, tlsConf, testQUICConfig())
	}
	if err != nil {
		return false
	}
	defer conn.CloseWithError(0, "")
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return false
	}
	_ = st.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := diag.NewConn(&quicStreamConn{Stream: st, conn: conn}).Ping([]byte("tix")); err != nil {
		return false
	}
	return true
}

// TestDirectV3TicketOnlyResumption: a ticket-only SNI (no punch) is served when
// the handshake resumes a prior rung-3 session, and refused (immediate close) on
// the same connection without a cached ticket.
func TestDirectV3TicketOnlyResumption(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirectOn(t, srv, loopbackPacketConn(t))
	if r := punch(t, srv, proto.PunchReq{Token: "tix-warm"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	cache := &constSessionCache{}
	warmTicket(t, tr, addr, srv, "tix-warm", cache)

	// Warm resume: a cached ticket + a ticket-only SNI → DidResume → served.
	hitTLS := ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag)
	hitTLS.ClientSessionCache = cache
	if !servedDiag(t, tr, addr, hitTLS, false) {
		t.Fatal("ticket-only dial with a cached session was not served")
	}

	// Warm resume in 0-RTT: the same cached ticket dialed with DialEarly is
	// served too — the node's DidResume gate sees the resumption from the
	// ClientHello onward, before the handshake completes.
	earlyTLS := ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag)
	earlyTLS.ClientSessionCache = cache
	if !servedDiag(t, tr, addr, earlyTLS, true) {
		t.Fatal("0-RTT ticket-only dial with a cached session was not served")
	}

	// Cold miss: a ticket-only SNI with NO cached ticket → !DidResume → refused.
	if servedDiag(t, tr, addr, ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag), false) {
		t.Fatal("ticket-only dial without a session ticket was served; want refusal")
	}
}

// TestDirectV3TicketOnlyRefusedAfterKeyRotation: removing a previously
// authorized caller key rotates the node's ticket key (setKeys), so a ticket
// minted before the removal no longer resumes and the ticket-only dial is
// refused at once.
func TestDirectV3TicketOnlyRefusedAfterKeyRotation(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	good := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dl := startDirectOn(t, srv, loopbackPacketConn(t))
	if r := punch(t, srv, proto.PunchReq{Token: "tix-rot"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	cache := &constSessionCache{}
	warmTicket(t, tr, addr, srv, "tix-rot", cache)

	// Sanity: the ticket resumes before rotation.
	preTLS := ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag)
	preTLS.ClientSessionCache = cache
	if !servedDiag(t, tr, addr, preTLS, false) {
		t.Fatal("ticket-only dial was not served before rotation")
	}

	// Drop the authorized key (add an unrelated one): setKeys rotates the key.
	other := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(other.PublicKey()))})

	postTLS := ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag)
	postTLS.ClientSessionCache = cache
	if servedDiag(t, tr, addr, postTLS, false) {
		t.Fatal("a ticket minted before the key was revoked still resumes; want refusal")
	}
}

// ── Geneve peer-relay test client helpers ────────────────────────────────────

// geneveTestClient is a lightweight caller A endpoint with a raw UDP socket,
// Geneve Binder, virtual geneve.PacketConn, and relay quic.Transport.
type geneveTestClient struct {
	pc      net.PacketConn
	tr      *quic.Transport
	gpc     *geneve.PacketConn
	binder  *geneve.Binder
	relayTr *quic.Transport
	closed  chan struct{}
}

func newGeneveTestClient(t *testing.T, pc net.PacketConn) *geneveTestClient {
	t.Helper()
	if pc == nil {
		pc = loopbackPacketConn(t)
	}
	closed := make(chan struct{})
	tr := &quic.Transport{Conn: pc}
	gpc := geneve.NewPacketConn(tr.WriteTo, pc.LocalAddr, closed)
	binder := geneve.NewBinder(tr.WriteTo, closed)
	relayTr := &quic.Transport{Conn: gpc}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		buf := make([]byte, 65535)
		for {
			n, addr, err := tr.ReadNonQUICPacket(ctx, buf)
			if err != nil {
				return
			}
			raw := buf[:n]
			et, vni, ok := proto.ParseGeneveHeader(raw)
			if !ok {
				continue
			}
			switch et {
			case proto.GeneveProtoControl:
				binder.HandleControl(vni, addr, raw[proto.GeneveHeaderLen:])
			case proto.GeneveProtoQUIC:
				if ap, ok := geneve.UDPAddrPort(addr); ok {
					gpc.Deliver(vni, ap, raw[proto.GeneveHeaderLen:])
				}
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		close(closed)
		_ = relayTr.Close()
		_ = gpc.Close()
		_ = tr.Close()
		_ = pc.Close()
	})
	return &geneveTestClient{
		pc:      pc,
		tr:      tr,
		gpc:     gpc,
		binder:  binder,
		relayTr: relayTr,
		closed:  closed,
	}
}

// dialGeneveRelay binds caller A with R on (vni, tokA) and dials target B
// end-to-end over Geneve with B's host key, punchTok, and flags.
func (c *geneveTestClient) dial(ctx context.Context, rAddr *net.UDPAddr, vni uint32, tokA string, targetPriv ed25519.PrivateKey, punchTok string, flags byte, cache tls.ClientSessionCache, early bool) (*quic.Conn, error) {
	if err := c.binder.Bind(ctx, rAddr, vni, tokA, false); err != nil {
		return nil, err
	}
	ap, _ := geneve.UDPAddrPort(rAddr)
	gaddr := geneve.NewAddr(ap, vni)
	tlsx := directClientTLS3(targetPriv.Public().(ed25519.PublicKey), punchTok, flags, cache)
	qconf := relayQUICListenerConfig()
	if early && cache != nil {
		return c.relayTr.DialEarly(ctx, gaddr, tlsx, qconf)
	}
	return c.relayTr.Dial(ctx, gaddr, tlsx, qconf)
}

// dialGeneveSSH binds A with R, dials B end-to-end over Geneve, opens a stream,
// and completes the inner SSH handshake with key.
func dialGeneveSSH(t *testing.T, dlR *directLink, vni uint32, tokA string, b *innerServer, punchTok string, flags byte, key ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	cl := newGeneveTestClient(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	rAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dlR.port}
	conn, err := cl.dial(ctx, rAddr, vni, tokA, b.hostPriv, punchTok, flags, nil, false)
	if err != nil {
		return nil, err
	}
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(0, "")
		return nil, err
	}
	sc, chans, reqs, err := ssh.NewClientConn(&quicStreamConn{Stream: st, conn: conn}, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(b.hostKey.PublicKey()),
	})
	if err != nil {
		_ = st.Close()
		_ = conn.CloseWithError(0, "")
		return nil, err
	}
	sshCl := ssh.NewClient(sc, chans, reqs)
	t.Cleanup(func() { _ = sshCl.Close() })
	return sshCl, nil
}

// TestRelayLeg0RTTResume proves that end-to-end tunn-direct/3 over the Geneve
// peer relay resumes in 0-RTT directly with target B: after one Geneve-relayed
// handshake warms B's session ticket, a second Geneve-relayed connection on a
// fresh VNI + punch token resumes from that ticket and B accepts 0-RTT early
// data on its virtual Geneve listener.
func TestRelayLeg0RTTResume(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	b := newInnerServer(hostKey(t), "")
	dlB := startDirect2(t, b, StunConfig{Primary: "off"})

	armPair := func(vni uint32, tokA, tokB, punchTok string) {
		if _, ok := dlR.relays.install(vni, tokA, tokB, nil, nil, 0, 0); !ok {
			t.Fatalf("install relay slot vni=%d", vni)
		}
		dlB.tokens.add(punchTok)
		go dlB.bindRelay(proto.RelayControl{
			Role:       "target",
			VNI:        vni,
			RelayCands: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.port}},
			Token:      tokB,
			PunchToken: punchTok,
		})
	}

	armPair(101, "rl0warmA", "rl0warmB", "rl0punch1")
	armPair(102, "rl0earlyA", "rl0earlyB", "rl0punch2")

	cl := newGeneveTestClient(t, nil)
	rAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dlR.port}
	cache := &constSessionCache{}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Warm: 1-RTT end-to-end QUIC handshake with B through R that receives B's ticket.
	warm, err := cl.dial(ctx, rAddr, 101, "rl0warmA", b.hostPriv, "rl0punch1", proto.DirectFlagDiag, cache, false)
	if err != nil {
		t.Fatalf("warm geneve relay dial: %v", err)
	}
	if got := warm.ConnectionState().TLS.NegotiatedProtocol; got != proto.DirectALPN3 {
		t.Fatalf("warm relay leg negotiated %q; want tunn-direct/3", got)
	}
	if warm.ConnectionState().Used0RTT {
		t.Fatal("the warm relay leg used 0-RTT (a ticket cannot exist yet)")
	}
	eventually(t, 3*time.Second, "B to issue a session ticket over Geneve", cache.loaded)
	_ = warm.CloseWithError(0, "")

	// 0-RTT: a NEW VNI + punch token resumed from B's cached ticket.
	conn, err := cl.dial(ctx, rAddr, 102, "rl0earlyA", b.hostPriv, "rl0punch2", proto.DirectFlagDiag, cache, true)
	if err != nil {
		t.Fatalf("0-RTT geneve relay dial: %v", err)
	}
	defer conn.CloseWithError(0, "")
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	_, _ = st.Write([]byte{0}) // trigger 0-RTT early data on the wire
	select {
	case <-conn.HandshakeComplete():
	case <-time.After(5 * time.Second):
		t.Fatal("the 0-RTT geneve relay handshake never completed")
	}
	if !conn.ConnectionState().TLS.DidResume {
		t.Fatal("the geneve relay leg did not resume B's cached session")
	}
	if !conn.ConnectionState().Used0RTT {
		t.Fatal("B did not accept 0-RTT early data over Geneve")
	}
}
