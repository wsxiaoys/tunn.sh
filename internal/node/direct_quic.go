package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/proto"
)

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
