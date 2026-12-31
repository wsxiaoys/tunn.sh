package listener

import (
	"context"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
)

const (
	hkdfInfoStatelessReset = "tunn.sh/quic/stateless-reset/v1"
	hkdfInfoTokenGenerator = "tunn.sh/quic/token-generator/v1"
)

// quicConfig is the QUIC configuration for a direct or peer-relay connection on
// either end of the link. The receive windows are sized for a high-BDP WAN
// link so neither end throttles the other; the listener and the dialer use the
// same values.
func quicConfig() *quic.Config {
	return &quic.Config{
		MaxIdleTimeout:                 link.QUICIdleTimeout,
		KeepAlivePeriod:                link.QUICKeepAlive,
		InitialPacketSize:              link.QUICInitialPacketSize,
		InitialStreamReceiveWindow:     link.QUICStreamWindowInitial,
		MaxStreamReceiveWindow:         link.QUICStreamWindowMax,
		InitialConnectionReceiveWindow: link.QUICConnWindowInitial,
		MaxConnectionReceiveWindow:     link.QUICConnWindowMax,
		EnableDatagrams:                true,
	}
}

// quicListenerConfig is quicConfig plus the incoming-stream caps for the
// QUIC listener. MaxIncomingStreams is set to link.QUICMaxIncomingStreams
// (513 = Stream 0 + 512 outbound exit TCP streams), while handleQUIC still
// enforces at most 1 stream on DirectALPN3 connections and requires Stream 0
// authentication before accepting streams 1..N on DirectALPNExit connections.
//
// Allow0RTT lets a repeat DirectALPN3 caller resume its TLS session and send
// the first byte in 0-RTT. DirectALPNExit uses an isolated TLS config with
// SessionTicketsDisabled so 0-RTT never applies to exit connections.
func quicListenerConfig() *quic.Config {
	c := quicConfig()
	c.MaxIncomingStreams = link.QUICMaxIncomingStreams
	c.MaxIncomingUniStreams = link.QUICMaxIncomingUniStreams
	c.Allow0RTT = true
	return c
}

// relayQUICListenerConfig is quicListenerConfig tuned for the virtual Geneve
// PacketConn (relayTr): the 8-byte Geneve header shrinks path MTU by 8 bytes
// and the virtual PacketConn cannot set DF or run kernel PMTUD, so PMTUD is
// disabled and InitialPacketSize is capped conservatively at 1200 bytes.
func relayQUICListenerConfig() *quic.Config {
	c := quicListenerConfig()
	c.DisablePathMTUDiscovery = true
	c.InitialPacketSize = 1200
	return c
}

// deriveQUICKeys derives deterministic 32-byte QUIC StatelessResetKey and
// TokenGeneratorKey values from the node's persistent ed25519 host key seed
// via HKDF-SHA256, so a restart can still send valid stateless resets for
// pre-restart connections and decrypt prior address-validation tokens.
func deriveQUICKeys(hostPriv ed25519.PrivateKey) (quic.StatelessResetKey, quic.TokenGeneratorKey, error) {
	var (
		resetKey quic.StatelessResetKey
		tokenKey quic.TokenGeneratorKey
	)
	seed := hostPriv.Seed()
	rk, err := hkdf.Key(sha256.New, seed, nil, hkdfInfoStatelessReset, len(resetKey))
	if err != nil {
		return resetKey, tokenKey, err
	}
	copy(resetKey[:], rk)
	tk, err := hkdf.Key(sha256.New, seed, nil, hkdfInfoTokenGenerator, len(tokenKey))
	if err != nil {
		return resetKey, tokenKey, err
	}
	copy(tokenKey[:], tk)
	return resetKey, tokenKey, nil
}

// ticketKeyState owns the rung-3 (tunn-direct/3) TLS config reference so
// rotate can install a fresh session-ticket key when a caller key is revoked,
// off the QUIC accept path.
type ticketKeyState struct {
	mu   sync.Mutex
	conf *tls.Config
}

func (t *ticketKeyState) setConfig(conf *tls.Config) {
	t.mu.Lock()
	t.conf = conf
	t.mu.Unlock()
}

func (t *ticketKeyState) rotate() {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return
	}
	t.mu.Lock()
	conf := t.conf
	t.mu.Unlock()
	if conf == nil {
		return
	}
	conf.SetSessionTicketKeys([][32]byte{key})
}

// tokenBucket is a stdlib-only token-bucket rate limiter matching
// x/time/rate.Limiter.Allow semantics.
type tokenBucket struct {
	mu     sync.Mutex
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(ratePerSec float64, burst int) *tokenBucket {
	b := float64(burst)
	if b < 0 {
		b = 0
	}
	return &tokenBucket{
		rate:   ratePerSec,
		burst:  b,
		tokens: b,
		last:   time.Now(),
	}
}

func (tb *tokenBucket) Allow() bool {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	if tb.burst <= 0 {
		return false
	}
	now := time.Now()
	if tb.rate > 0 {
		if elapsed := now.Sub(tb.last).Seconds(); elapsed > 0 {
			tb.tokens += elapsed * tb.rate
			if tb.tokens > tb.burst {
				tb.tokens = tb.burst
			}
			tb.last = now
		}
	}
	if tb.tokens < 1.0 {
		return false
	}
	tb.tokens -= 1.0
	return true
}

// quicAdmission bounds unvalidated and unauthenticated QUIC handshakes:
// verifyLimiter triggers QUIC Retry via Transport.VerifySourceAddress, and
// maxUnauth / unauth cap concurrent connections that have not yet completed
// authentication.
type quicAdmission struct {
	mu               sync.Mutex
	verifyLimiter    *tokenBucket
	maxUnauth        int
	unauth           atomic.Int64
	acceptStreamErrs atomic.Int64
}

func (a *quicAdmission) ensureDefaultLimiter() {
	a.mu.Lock()
	if a.verifyLimiter == nil {
		a.verifyLimiter = newTokenBucket(defaultVerifyRate, defaultVerifyBurst)
	}
	a.mu.Unlock()
}

func (a *quicAdmission) shouldVerify() bool {
	a.mu.Lock()
	lim := a.verifyLimiter
	a.mu.Unlock()
	if lim == nil {
		return false
	}
	return !lim.Allow()
}

func (a *quicAdmission) setVerifyLimiter(lim *tokenBucket) {
	a.mu.Lock()
	a.verifyLimiter = lim
	a.mu.Unlock()
}

func (a *quicAdmission) setMaxUnauth(n int) {
	a.mu.Lock()
	a.maxUnauth = n
	a.mu.Unlock()
}

type unauthReleaseKey struct{}

// acquireUnauthSlot reserves one unauthenticated handshake slot (bounded by
// maxUnauth) and attaches an idempotent release function to ctx, automatically
// releasing via context.AfterFunc when the connection closes or fails before
// authentication completes.
func (a *quicAdmission) acquireUnauthSlot(ctx context.Context) (context.Context, error) {
	a.mu.Lock()
	limit := a.maxUnauth
	a.mu.Unlock()
	if limit <= 0 {
		limit = defaultMaxUnauthHandshakes
	}
	for {
		cur := a.unauth.Load()
		if cur >= int64(limit) {
			return nil, errors.New("direct: too many unauthenticated handshakes")
		}
		if a.unauth.CompareAndSwap(cur, cur+1) {
			break
		}
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			a.unauth.Add(-1)
		})
	}
	context.AfterFunc(ctx, release)
	return context.WithValue(ctx, unauthReleaseKey{}, release), nil
}

func releaseUnauthSlot(ctx context.Context) {
	if fn, ok := ctx.Value(unauthReleaseKey{}).(func()); ok && fn != nil {
		fn()
	}
}

// startQUIC mints a TLS 1.3 certificate from the node's ed25519 host key and
// starts a QUIC listener on the demultiplexed QUIC view of the shared socket.
func (l *Listener) startQUIC(pc net.PacketConn) error {
	cert, err := selfSignedCert(l.hostPriv)
	if err != nil {
		return err
	}
	// All direct and peer-relay legs speak tunn-direct/3 (DirectALPN3),
	// carrying the one-time punch token (or warm ticket-only name) and hello
	// flags in the TLS 1.3 ServerName.
	v3 := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{link.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	// Sibling config for LANAuthToken admission: never mint TLS session tickets
	// before SSH authentication, so an unauthenticated LAN peer cannot bootstrap
	// a resumption ticket and immediately reconnect with DirectFlagDiag.
	v3NoTicket := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{link.DirectALPN3},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	// One session-ticket key for the whole Listener lifetime, set explicitly so
	// tickets minted on one tunn-direct/3 connection decrypt on the next (a
	// 0-RTT resumption).
	var ticketKey [32]byte
	if _, err := rand.Read(ticketKey[:]); err != nil {
		return err
	}
	v3.SetSessionTicketKeys([][32]byte{ticketKey})
	// Keep the rung-3 config reachable so a revoked caller key can rotate the
	// ticket key (RotateTicketKey), invalidating every ticket minted under it.
	l.tickets.setConfig(v3)
	// Dedicated TLS config for DirectALPNExit ("tunn-exit/1"): isolated from
	// v3 with SessionTicketsDisabled so 0-RTT tickets can never cross ALPNs or
	// bypass Stream 0 SSH-key challenge-response auth.
	exitTLS := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	buildTLSConf := func(allowExit bool) *tls.Config {
		protos := []string{link.DirectALPN3}
		if allowExit {
			protos = append(protos, link.DirectALPNExit)
		}
		return &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   protos,
			MinVersion:   tls.VersionTLS13,
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				if offersProto(hello.SupportedProtos, link.DirectALPNExit) {
					if !allowExit || !l.exitEnabled {
						return nil, errors.New("direct: unsupported ALPN")
					}
					// Exit connections require a valid punch token (or LAN token)
					// in EncodeDirectSNI; ticket-only SNIs are never admitted.
					if tok, _, ok := link.ParseDirectSNI(hello.ServerName); ok {
						if l.tokens.valid(tok) {
							return exitTLS, nil
						}
						var remote net.Addr
						if hello.Conn != nil {
							remote = hello.Conn.RemoteAddr()
						}
						if l.validLANToken(tok, remote) {
							return exitTLS, nil
						}
					}
					return nil, errors.New("direct: unknown or missing punch token in SNI")
				}
				if !offersProto(hello.SupportedProtos, link.DirectALPN3) {
					return nil, errors.New("direct: unsupported ALPN")
				}
				// A token SNI (EncodeDirectSNI) authorizes a fresh punch — a
				// caller's direct or peer-relay leg, or a target B's peer-relay
				// leg — and a ticket-only SNI (EncodeDirectTicketSNI) authorizes
				// a warm resumption. Validate WITHOUT consuming (valid, not use):
				// an unauthenticated spoofed ClientHello must not burn a token
				// before the handshake completes. handleQUIC consumes a direct
				// token once the handshake is done, matches a relay token to its
				// pairing slot, and enforces DidResume for the ticket-only name.
				if tok, flags, ok := link.ParseDirectSNI(hello.ServerName); ok {
					if l.tokens.valid(tok) {
						return v3, nil
					}
					var remote net.Addr
					if hello.Conn != nil {
						remote = hello.Conn.RemoteAddr()
					}
					if flags&link.DirectFlagDiag == 0 && l.validLANToken(tok, remote) {
						return v3NoTicket, nil
					}
				}
				if _, ok := link.ParseDirectTicketSNI(hello.ServerName); ok {
					return v3, nil
				}
				return nil, errors.New("direct: unknown or missing punch token in SNI")
			},
		}
	}
	tlsConf := buildTLSConf(true)
	relayTLSConf := buildTLSConf(true)
	resetKey, tokenKey, err := deriveQUICKeys(l.hostPriv)
	if err != nil {
		return err
	}
	l.admission.ensureDefaultLimiter()
	qconf := quicListenerConfig()
	l.quicTr = &quic.Transport{
		Conn:              pc,
		StatelessResetKey: &resetKey,
		TokenGeneratorKey: &tokenKey,
		VerifySourceAddress: func(_ net.Addr) bool {
			return l.admission.shouldVerify()
		},
		ConnContext: func(ctx context.Context, _ *quic.ClientInfo) (context.Context, error) {
			return l.admission.acquireUnauthSlot(ctx)
		},
	}
	// ListenEarly (with Allow0RTT on qconf) lets a repeat caller resume and send
	// its first byte in 0-RTT; Accept still returns an ordinary *quic.Conn, and
	// a 1-RTT connection is served exactly as before.
	ln, err := l.quicTr.ListenEarly(tlsConf, qconf)
	if err != nil {
		return err
	}
	l.quicLn = ln

	// Arm quic.Transport's non-QUIC packet queue synchronously before returning.
	// ListenEarly has already started the socket read loop, and quic-go's
	// handleNonQUICPacket silently drops non-QUIC datagrams arriving before the
	// first ReadNonQUICPacket call allocates its queue, so early STUN replies,
	// PunchPings, or Geneve BindReqs arriving before Start schedules readNonQUIC
	// would otherwise be lost. Arm ONLY l.quicTr (l.relayTr sits on virtual
	// l.genevePC and never reads non-QUIC packets).
	armCtx, armCancel := context.WithCancel(context.Background())
	armCancel()
	_, _, _ = l.quicTr.ReadNonQUICPacket(armCtx, nil)

	// Second quic.Transport over the virtual Geneve PacketConn so relayed
	// peers handshake tunn-direct/3 or tunn-exit/1 end-to-end with this
	// listener (reusing the exact same v3 TLS config / 0-RTT ticket key and
	// punch-token-gated exitTLS config) while direct paths keep full
	// GSO/ECN/DF on l.quicTr.
	l.genevePC = geneve.NewPacketConn(l.quicTr.WriteTo, l.quicTr.Conn.LocalAddr, l.closed)
	l.geneveBinder = geneve.NewBinder(l.quicTr.WriteTo, l.closed)
	l.relayTr = &quic.Transport{
		Conn:                l.genevePC,
		StatelessResetKey:   &resetKey,
		TokenGeneratorKey:   &tokenKey,
		VerifySourceAddress: l.quicTr.VerifySourceAddress,
		ConnContext:         l.quicTr.ConnContext,
	}
	relayLn, err := l.relayTr.ListenEarly(relayTLSConf, relayQUICListenerConfig())
	if err != nil {
		return err
	}
	l.relayLn = relayLn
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

// acceptQUIC accepts QUIC connections from both the direct and Geneve relay
// listeners until ctx is done.
func (l *Listener) acceptQUIC(ctx context.Context) {
	if l.relayLn != nil {
		go l.acceptQUICListener(ctx, l.relayLn, "peer-relay")
	}
	l.acceptQUICListener(ctx, l.quicLn, "direct")
}

func (l *Listener) acceptQUICListener(ctx context.Context, ln *quic.EarlyListener, pathKind string) {
	for {
		conn, err := ln.Accept(ctx)
		if err != nil {
			return
		}
		go l.handleQUIC(ctx, conn, pathKind)
	}
}

// handleQUIC serves a tunn-direct/3 connection. There are two SNI forms:
//
//   - a token SNI (EncodeDirectSNI): the handshake authenticated a fresh punch
//     token; the hello flags rode the same name.
//   - a ticket-only SNI (EncodeDirectTicketSNI): a warm LAN dial with no punch
//     at all. It is admitted ONLY when the TLS handshake resumed a prior
//     tunn-direct/3 session (TLS.DidResume); otherwise the connection is closed
//     without serving anything, so a caller with no ticket — or one whose
//     ticket the listener just invalidated via RotateTicketKey — cannot open a
//     session.
//
// The punch token is validated during the TLS handshake (see startQUIC), so
// there is no stream preface and no ack for direct legs. We wait for the
// caller's first stream BEFORE consuming a one-time token: ListenEarly.Accept
// returns before the client completes the handshake, and callers race multiple
// candidates in parallel with the same token, so consuming before AcceptStream
// would let a half-open or losing candidate burn the token and reject every
// working candidate.
func (l *Listener) handleQUIC(ctx context.Context, conn *quic.Conn, pathKind string) {
	var authenticated bool
	defer func() {
		releaseUnauthSlot(conn.Context())
		_ = conn.CloseWithError(0, "")
		if authenticated {
			l.unbindTargetConn(conn.RemoteAddr())
		}
	}()
	state := conn.ConnectionState()
	if state.TLS.NegotiatedProtocol == link.DirectALPNExit {
		l.handleExitQUIC(ctx, conn, state, pathKind, &authenticated)
		return
	}
	tok, flags, ok := link.ParseDirectSNI(state.TLS.ServerName)
	ticketOnly := false
	if !ok {
		tflags, tok := link.ParseDirectTicketSNI(state.TLS.ServerName)
		if !tok {
			return
		}
		if !state.TLS.DidResume {
			// A ticket-only SNI that did not resume proves the caller holds no
			// valid session ticket: refuse without serving anything.
			return
		}
		flags = tflags
		ticketOnly = true
	}
	sctx, cancel := context.WithTimeout(ctx, l.prefaceTimeout)
	defer cancel()
	stream, err := conn.AcceptStream(sctx)
	if err != nil {
		l.admission.acceptStreamErrs.Add(1)
		return
	}
	if !ticketOnly {
		if l.tokens.use(tok) {
			l.signalPunch(tok)
		} else if flags&link.DirectFlagDiag == 0 && l.validLANToken(tok, conn.RemoteAddr()) {
			l.signalPunch(tok)
		} else {
			_ = stream.Close()
			return
		}
	}
	// Authentication succeeded: claim target-role GeneveUnbind ownership and
	// release the unauthenticated handshake slot before serving the live session.
	authenticated = true
	releaseUnauthSlot(conn.Context())
	_ = stream.SetDeadline(time.Time{})

	// DirectALPN3 connections carry at most one bidirectional stream; since the
	// shared QUIC listener raises MaxIncomingStreams for exit connections,
	// actively refuse any 2nd stream opened on a DirectALPN3 connection.
	watchCtx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()
	go func() {
		extra, err := conn.AcceptStream(watchCtx)
		if err == nil {
			extra.CancelRead(1)
			extra.CancelWrite(1)
			_ = conn.CloseWithError(1, "direct: second stream not allowed")
		}
	}()

	qc := &quicStreamConn{
		Stream: stream,
		conn:   conn,
		route:  ClassifyRoute(pathKind, conn.RemoteAddr()),
	}
	switch {
	case flags&link.DirectFlagDiag != 0:
		if l.onDiagStream != nil {
			l.onDiagStream(ctx, qc)
		} else {
			_ = qc.Close()
		}
	case flags&link.DirectFlagResume != 0:
		l.ServeResume(qc)
		// Allow quic-go to flush any buffered frameInvalid + FIN to the peer
		// before defer conn.CloseWithError(0, "") sends CONNECTION_CLOSE and
		// drops undelivered stream bytes (which would otherwise mask
		// ErrInvalidSession as a transient EOF after a node daemon restart).
		select {
		case <-conn.Context().Done():
		case <-time.After(250 * time.Millisecond):
		}
	default:
		if l.onStream != nil {
			l.onStream(ctx, qc)
		} else {
			_ = qc.Close()
		}
	}
}

// handleExitQUIC serves a DirectALPNExit ("tunn-exit/1") QUIC connection:
// accepts ONLY Stream 0 (client-writes-first hello), validates and consumes the
// punch token, keeps unauthSlot held until Stream 0 authentication succeeds,
// and dispatches to the injected ExitHandler.
func (l *Listener) handleExitQUIC(ctx context.Context, conn *quic.Conn, state quic.ConnectionState, pathKind string, authenticated *bool) {
	if !l.exitEnabled {
		return
	}
	tok, _, ok := link.ParseDirectSNI(state.TLS.ServerName)
	if !ok {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, l.prefaceTimeout)
	defer cancel()
	stream0, err := conn.AcceptStream(sctx)
	if err != nil {
		l.admission.acceptStreamErrs.Add(1)
		return
	}
	if l.tokens.use(tok) {
		l.signalPunch(tok)
	} else if l.validLANToken(tok, conn.RemoteAddr()) {
		l.signalPunch(tok)
	} else {
		_ = stream0.Close()
		return
	}
	if l.exitHandler == nil {
		_ = stream0.Close()
		return
	}
	*authenticated = true
	l.exitHandler.ServeExit(ctx, conn, stream0, pathKind, func() {
		releaseUnauthSlot(conn.Context())
	})
}

// RotateTicketKey installs a fresh 32-byte TLS 1.3 session-ticket key on the
// rung-3 listener, immediately invalidating every ticket minted under the
// previous key. A nil listener or a failed key read is a no-op.
func (l *Listener) RotateTicketKey() {
	if l == nil {
		return
	}
	l.tickets.rotate()
}

// quicStreamConn adapts a QUIC stream to net.Conn: the stream's
// Read/Write/Close/deadlines, plus the connection's addresses and route kind.
type quicStreamConn struct {
	*quic.Stream
	conn  *quic.Conn
	route string
}

func (c *quicStreamConn) LocalAddr() net.Addr  { return c.conn.LocalAddr() }
func (c *quicStreamConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }
func (c *quicStreamConn) RouteKind() string    { return c.route }

// CloseWrite half-closes the stream's write side (a QUIC FIN), so the peer
// reads the remaining bytes and its own end while this side's Read still drains
// the peer's direction. It is the splice's half-close; Close resets both.
func (c *quicStreamConn) CloseWrite() error { return c.Stream.Close() }

// Close terminates both directions of the QUIC stream. quic.Stream.Close alone
// only closes the write side (leaving a blocked Read open against a stalled
// revoked peer) and does not wake a goroutine blocked in Write waiting on flow
// control against a dead peer. Setting an expired write deadline wakes
// SendStream.writeChan immediately without sending RESET_STREAM, so
// already-buffered bytes (such as frameInvalid + FIN) are still delivered
// cleanly on live connections.
func (c *quicStreamConn) Close() error {
	c.Stream.CancelRead(0)
	_ = c.Stream.SetWriteDeadline(time.Now())
	return c.Stream.Close()
}

// selfSignedCert builds an in-memory TLS certificate whose key is the node's
// ed25519 host key, so a caller can pin the QUIC cert against the host_key it
// learned over the relay.
func selfSignedCert(priv ed25519.PrivateKey) (tls.Certificate, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return tls.Certificate{}, errors.New("direct: host key is not ed25519")
	}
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
