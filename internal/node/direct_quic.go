package node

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
	"golang.org/x/time/rate"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/geneve"
)

const (
	hkdfInfoStatelessReset = "tunn.sh/quic/stateless-reset/v1"
	hkdfInfoTokenGenerator = "tunn.sh/quic/token-generator/v1"
)

// deriveQUICKeys derives deterministic 32-byte QUIC StatelessResetKey and
// TokenGeneratorKey values from the node's persistent ed25519 host key seed
// via HKDF-SHA256, so a node restart can still send valid stateless resets for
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

// quicAdmission bounds unvalidated and unauthenticated QUIC handshakes:
// verifyLimiter triggers QUIC Retry via Transport.VerifySourceAddress, and
// maxUnauth / unauth cap concurrent connections that have not yet completed
// authentication.
type quicAdmission struct {
	mu               sync.Mutex
	verifyLimiter    *rate.Limiter
	maxUnauth        int
	unauth           atomic.Int64
	acceptStreamErrs atomic.Int64
}

func (a *quicAdmission) ensureDefaultLimiter() {
	a.mu.Lock()
	if a.verifyLimiter == nil {
		a.verifyLimiter = rate.NewLimiter(defaultVerifyRate, defaultVerifyBurst)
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

func (a *quicAdmission) setVerifyLimiter(lim *rate.Limiter) {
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
func (d *directLink) startQUIC(pc net.PacketConn) error {
	cert, err := selfSignedCert(d.srv.hostPriv)
	if err != nil {
		return err
	}
	// All direct and peer-relay legs speak tunn-direct/3 (DirectALPN3),
	// carrying the one-time punch token (or warm ticket-only name) and hello
	// flags in the TLS 1.3 ServerName.
	v3 := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	// Sibling config for LANAuthToken admission: never mint TLS session tickets
	// before SSH authentication, so an unauthenticated LAN peer cannot bootstrap
	// a resumption ticket and immediately reconnect with DirectFlagDiag.
	v3NoTicket := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{proto.DirectALPN3},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	// One session-ticket key for the whole directLink lifetime, set explicitly so
	// tickets minted on one tunn-direct/3 connection decrypt on the next (a
	// 0-RTT resumption). crypto/tls auto-generates keys lazily per *tls.Config;
	// with a per-connection clone (older quic-go / Go workarounds) that would
	// seed a fresh key per handshake and no ticket would ever resume.
	var ticketKey [32]byte
	if _, err := rand.Read(ticketKey[:]); err != nil {
		return err
	}
	v3.SetSessionTicketKeys([][32]byte{ticketKey})
	// Keep the rung-3 config reachable so a revoked caller key can rotate the
	// ticket key (rotateTicketKey), invalidating every ticket minted under it.
	d.tickets.setConfig(v3)
	// Dedicated TLS config for DirectALPNExit ("tunn-exit/1"): isolated from
	// v3 with SessionTicketsDisabled so 0-RTT tickets can never cross ALPNs or
	// bypass Stream 0 SSH-key challenge-response auth.
	exitTLS := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{proto.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	buildTLSConf := func(allowExit bool) *tls.Config {
		protos := []string{proto.DirectALPN3}
		if allowExit {
			protos = append(protos, proto.DirectALPNExit)
		}
		return &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   protos,
			MinVersion:   tls.VersionTLS13,
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				if offersProto(hello.SupportedProtos, proto.DirectALPNExit) {
					if !allowExit || !d.exitEnabled {
						return nil, errors.New("direct: unsupported ALPN")
					}
					// Exit connections require a valid punch token (or LAN token)
					// in EncodeDirectSNI; ticket-only SNIs are never admitted.
					if tok, _, ok := proto.ParseDirectSNI(hello.ServerName); ok {
						if d.tokens.valid(tok) {
							return exitTLS, nil
						}
						var remote net.Addr
						if hello.Conn != nil {
							remote = hello.Conn.RemoteAddr()
						}
						if d.validLANToken(tok, remote) {
							return exitTLS, nil
						}
					}
					return nil, errors.New("direct: unknown or missing punch token in SNI")
				}
				if !offersProto(hello.SupportedProtos, proto.DirectALPN3) {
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
				if tok, flags, ok := proto.ParseDirectSNI(hello.ServerName); ok {
					if d.tokens.valid(tok) {
						return v3, nil
					}
					var remote net.Addr
					if hello.Conn != nil {
						remote = hello.Conn.RemoteAddr()
					}
					if flags&proto.DirectFlagDiag == 0 && d.validLANToken(tok, remote) {
						return v3NoTicket, nil
					}
				}
				if _, ok := proto.ParseDirectTicketSNI(hello.ServerName); ok {
					return v3, nil
				}
				return nil, errors.New("direct: unknown or missing punch token in SNI")
			},
		}
	}
	tlsConf := buildTLSConf(true)
	relayTLSConf := buildTLSConf(false)
	resetKey, tokenKey, err := deriveQUICKeys(d.srv.hostPriv)
	if err != nil {
		return err
	}
	d.admission.ensureDefaultLimiter()
	qconf := quicListenerConfig()
	d.quicTr = &quic.Transport{
		Conn:              pc,
		StatelessResetKey: &resetKey,
		TokenGeneratorKey: &tokenKey,
		VerifySourceAddress: func(_ net.Addr) bool {
			return d.admission.shouldVerify()
		},
		ConnContext: func(ctx context.Context, _ *quic.ClientInfo) (context.Context, error) {
			return d.admission.acquireUnauthSlot(ctx)
		},
	}
	// ListenEarly (with Allow0RTT on qconf) lets a repeat caller resume and send
	// its first byte in 0-RTT; Accept still returns an ordinary *quic.Conn, and
	// a 1-RTT connection is served exactly as before.
	ln, err := d.quicTr.ListenEarly(tlsConf, qconf)
	if err != nil {
		return err
	}
	d.quicLn = ln

	// Second quic.Transport over the virtual Geneve PacketConn so relayed
	// peers handshake tunn-direct/3 end-to-end with this node (reusing the
	// exact same v3 TLS config / 0-RTT ticket key while refusing
	// DirectALPNExit) while direct paths keep full GSO/ECN/DF on d.quicTr.
	d.genevePC = geneve.NewPacketConn(d.quicTr.WriteTo, d.quicTr.Conn.LocalAddr, d.closed)
	d.geneveBinder = geneve.NewBinder(d.quicTr.WriteTo, d.closed)
	d.relayTr = &quic.Transport{
		Conn:                d.genevePC,
		StatelessResetKey:   &resetKey,
		TokenGeneratorKey:   &tokenKey,
		VerifySourceAddress: d.quicTr.VerifySourceAddress,
		ConnContext:         d.quicTr.ConnContext,
	}
	relayLn, err := d.relayTr.ListenEarly(relayTLSConf, relayQUICListenerConfig())
	if err != nil {
		return err
	}
	d.relayLn = relayLn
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
func (d *directLink) acceptQUIC(ctx context.Context) {
	if d.relayLn != nil {
		go d.acceptQUICListener(ctx, d.relayLn, "peer-relay")
	}
	d.acceptQUICListener(ctx, d.quicLn, "direct")
}

func (d *directLink) acceptQUICListener(ctx context.Context, ln *quic.EarlyListener, pathKind string) {
	for {
		conn, err := ln.Accept(ctx)
		if err != nil {
			return
		}
		go d.handleQUIC(ctx, conn, pathKind)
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
//     ticket the node just invalidated via rotateTicketKey — cannot open a
//     session.
//
// The punch token is validated during the TLS handshake (see startQUIC), so
// there is no stream preface and no ack for direct legs. We wait for the
// caller's first stream BEFORE consuming a one-time token: ListenEarly.Accept
// returns before the client completes the handshake, and callers race multiple
// candidates in parallel with the same token, so consuming before AcceptStream
// would let a half-open or losing candidate burn the token and reject every
// working candidate.
func (d *directLink) handleQUIC(ctx context.Context, conn *quic.Conn, pathKind string) {
	defer func() {
		releaseUnauthSlot(conn.Context())
		_ = conn.CloseWithError(0, "")
	}()
	state := conn.ConnectionState()
	if state.TLS.NegotiatedProtocol == proto.DirectALPNExit {
		d.handleExitQUIC(ctx, conn, state, pathKind)
		return
	}
	tok, flags, ok := proto.ParseDirectSNI(state.TLS.ServerName)
	ticketOnly := false
	if !ok {
		tflags, tok := proto.ParseDirectTicketSNI(state.TLS.ServerName)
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
	sctx, cancel := context.WithTimeout(ctx, d.prefaceTimeout)
	defer cancel()
	stream, err := conn.AcceptStream(sctx)
	if err != nil {
		d.admission.acceptStreamErrs.Add(1)
		return
	}
	if !ticketOnly {
		if d.tokens.use(tok) {
			d.signalPunch(tok)
		} else if flags&proto.DirectFlagDiag == 0 && d.validLANToken(tok, conn.RemoteAddr()) {
			d.signalPunch(tok)
		} else {
			_ = stream.Close()
			return
		}
	}
	// Authentication succeeded: release the unauthenticated handshake slot
	// before serving the live session.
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

	qc := &quicStreamConn{Stream: stream, conn: conn}
	switch {
	case flags&proto.DirectFlagDiag != 0:
		d.srv.serveDiag(qc)
	case flags&proto.DirectFlagResume != 0:
		d.srv.serveResume(qc, d.srv.resume)
		// Allow quic-go to flush any buffered frameInvalid + FIN to the peer
		// before defer conn.CloseWithError(0, "") sends CONNECTION_CLOSE and
		// drops undelivered stream bytes (which would otherwise mask
		// ErrInvalidSession as a transient EOF after a node daemon restart).
		select {
		case <-conn.Context().Done():
		case <-time.After(250 * time.Millisecond):
		}
	default:
		d.srv.serveConn(qc)
	}
}

// handleExitQUIC serves a DirectALPNExit ("tunn-exit/1") QUIC connection:
// accepts ONLY Stream 0 (client-writes-first hello), validates and consumes the
// punch token, keeps unauthSlot held until Stream 0 SSH-key authentication
// succeeds, and only then accepts outbound TCP streams 1..N.
func (d *directLink) handleExitQUIC(ctx context.Context, conn *quic.Conn, state quic.ConnectionState, pathKind string) {
	if !d.exitEnabled || pathKind == "peer-relay" {
		return
	}
	tok, _, ok := proto.ParseDirectSNI(state.TLS.ServerName)
	if !ok {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, d.prefaceTimeout)
	defer cancel()
	stream0, err := conn.AcceptStream(sctx)
	if err != nil {
		d.admission.acceptStreamErrs.Add(1)
		return
	}
	if d.tokens.use(tok) {
		d.signalPunch(tok)
	} else if d.validLANToken(tok, conn.RemoteAddr()) {
		d.signalPunch(tok)
	} else {
		_ = stream0.Close()
		return
	}
	hostPub, _ := d.srv.hostPriv.Public().(ed25519.PublicKey)
	srv := d.exitSrv
	if srv == nil {
		srv = &exit.Server{}
	}
	srv.ServeConn(ctx, conn, stream0, exit.ServeOptions{
		PrefaceTimeout:  d.prefaceTimeout,
		HostPub:         hostPub,
		AuthAndRegister: d.srv.authExitConn,
		Unregister:      d.srv.exitRegistry.Unregister,
		OnAuthSuccess:   func() { releaseUnauthSlot(conn.Context()) },
		PathKind:        pathKind,
	})
}

// rotateTicketKey installs a fresh 32-byte TLS 1.3 session-ticket key on the
// rung-3 listener, immediately invalidating every ticket minted under the
// previous key. It is called from innerServer.setKeys when a previously
// authorized caller key is removed, so a revoked key's warm 0-RTT LAN path
// stops working at once (handleQUIC3 then sees DidResume == false and closes).
// A nil listener or a failed key read is a no-op.
func (d *directLink) rotateTicketKey() {
	if d == nil {
		return
	}
	d.tickets.rotate()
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
