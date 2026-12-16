package exit

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
)

const (
	defaultPrefaceTimeout = 5 * time.Second
	defaultDialTimeout    = 15 * time.Second
	noticeWriteTimeout    = 50 * time.Millisecond
)

// AuthAndRegisterFunc checks whether pubKeyWire (SSH wire-format public key)
// with SHA256 fingerprint fp is authorized, and atomically registers conn with
// its onRevoke hook under the caller's authorization lock (eliminating setKeys
// revocation TOCTOU). Returns true iff the key is authorized and registered.
type AuthAndRegisterFunc func(pubKeyWire []byte, fp string, conn *quic.Conn, onRevoke func()) bool

// ServeOptions configures one exit connection served by Server.ServeConn.
type ServeOptions struct {
	// Enabled reports whether exit forwarding is enabled on this node (--exit).
	// When false, Stream 0 replies [ver=1][StatusErrExitDisabled] and closes.
	Enabled bool

	// PrefaceTimeout bounds Stream 0 hello + SSH auth. Defaults to 5s.
	PrefaceTimeout time.Duration

	// HostPub is the node's ed25519 host public key (32 bytes) bound into the
	// Stream 0 signing transcript.
	HostPub ed25519.PublicKey

	// AuthAndRegister verifies key membership and registers conn atomically.
	AuthAndRegister AuthAndRegisterFunc

	// Unregister is called when the authenticated exit connection terminates.
	Unregister func(fp string, conn *quic.Conn)

	// OnAuthSuccess is called immediately after Stream 0 SSH authentication
	// succeeds (used by the node to release unauthSlot).
	OnAuthSuccess func()

	// PathKind identifies the QUIC path ("direct", "direct-wan", or "peer-relay")
	// so UDP reply fragmentation starts at the appropriate conservative MTU
	// (1140 on direct/direct-wan, 1080 on Geneve peer-relay).
	PathKind string

	// MaxDatagramSize optionally overrides the initial max QUIC datagram payload
	// size derived from PathKind. Used by tests; production leaves it 0.
	MaxDatagramSize int
}

// Server serves authenticated QUIC network exit connections (Stream 0 control,
// Stream 1..N outbound TCP, and RFC 9221 QUIC Datagram outbound UDP).
type Server struct {
	// MaxStreams overrides MaxTCPStreams (512) when > 0.
	MaxStreams int

	// MaxUDPSessions overrides MaxUDPSessions (256) when > 0.
	MaxUDPSessions int

	// DialTimeout bounds outbound TCP dials. Defaults to 15s.
	DialTimeout time.Duration

	// UDPIdleTimeout overrides DefaultUDPIdleTimeout (60s) when > 0.
	UDPIdleTimeout time.Duration

	// UDPDNSCacheTTL overrides DefaultUDPDNSCacheTTL (30s) when > 0.
	UDPDNSCacheTTL time.Duration

	// LookupIP optionally overrides DNS resolution (nil = net.DefaultResolver).
	// Used by tests; production leaves it nil.
	LookupIP func(ctx context.Context, host string) ([]netip.Addr, error)

	// DialTCP optionally overrides outbound TCP dialing (nil = net.Dialer).
	// Called ONLY after IsAllowedExitIP has approved the resolved IP.
	// Used by tests; production leaves it nil.
	DialTCP func(ctx context.Context, addr netip.AddrPort) (net.Conn, error)

	// ListenUDP optionally overrides outbound UDP NAT socket creation
	// (nil = net.ListenUDP("udp", nil)). Used by tests; production leaves it nil.
	ListenUDP func() (net.PacketConn, error)

	// Now optionally overrides time.Now for UDP idle timeout, reassembly TTL,
	// and DNS cache TTL. Used by tests; production leaves it nil.
	Now func() time.Time

	activeUDPSessions atomic.Int64
}

// ActiveUDPSessions returns the number of currently open outbound UDP NAT
// sockets managed by this Server across all active exit connections.
func (s *Server) ActiveUDPSessions() int {
	if s == nil {
		return 0
	}
	return int(s.activeUDPSessions.Load())
}

func (s *Server) maxStreams() int {
	if s != nil && s.MaxStreams > 0 {
		return s.MaxStreams
	}
	return MaxTCPStreams
}

func (s *Server) maxUDPSessions() int {
	if s != nil && s.MaxUDPSessions > 0 {
		return s.MaxUDPSessions
	}
	return MaxUDPSessions
}

func (s *Server) dialTimeout() time.Duration {
	if s != nil && s.DialTimeout > 0 {
		return s.DialTimeout
	}
	return defaultDialTimeout
}

func (s *Server) udpIdleTimeout() time.Duration {
	if s != nil && s.UDPIdleTimeout > 0 {
		return s.UDPIdleTimeout
	}
	return DefaultUDPIdleTimeout
}

func (s *Server) udpDNSCacheTTL() time.Duration {
	if s != nil && s.UDPDNSCacheTTL > 0 {
		return s.UDPDNSCacheTTL
	}
	return DefaultUDPDNSCacheTTL
}

func (s *Server) listenUDP() (net.PacketConn, error) {
	if s != nil && s.ListenUDP != nil {
		return s.ListenUDP()
	}
	return net.ListenUDP("udp", nil)
}

func (s *Server) nowFunc() func() time.Time {
	if s != nil && s.Now != nil {
		return s.Now
	}
	return time.Now
}

// ServeConn handles an exit QUIC connection whose Stream 0 has already been
// accepted (after punch-token verification). It runs Stream 0 hello + SSH auth
// while refusing any pre-auth extra streams, and upon auth success accepts
// Streams 1..N for outbound public TCP forwarding.
func (s *Server) ServeConn(ctx context.Context, conn *quic.Conn, stream0 *quic.Stream, opts ServeOptions) {
	if conn == nil || stream0 == nil {
		return
	}
	prefaceTimeout := opts.PrefaceTimeout
	if prefaceTimeout <= 0 {
		prefaceTimeout = defaultPrefaceTimeout
	}

	// Stream 0 must be the first client-initiated bidirectional stream (ID 0).
	if stream0.StreamID() != 0 {
		stream0.CancelRead(1)
		stream0.CancelWrite(1)
		_ = conn.CloseWithError(1, "exit: expected stream 0")
		return
	}

	// Refuse any additional stream opened before Stream 0 auth completes.
	authCtx, cancelAuth := context.WithTimeout(ctx, prefaceTimeout)
	preAuthDone := make(chan struct{})
	var preAuthViolated sync.Once
	go func() {
		defer close(preAuthDone)
		extra, err := conn.AcceptStream(authCtx)
		if err == nil {
			preAuthViolated.Do(func() {
				extra.CancelRead(1)
				extra.CancelWrite(1)
				_ = conn.CloseWithError(1, "exit: stream opened before auth")
			})
		}
	}()

	var (
		s0Mu          sync.Mutex
		statusOKSent  bool
		pendingRevoke bool
		noticeSent    bool
	)
	closeWithNotice := func(code byte, reason string) {
		s0Mu.Lock()
		if !statusOKSent || noticeSent {
			s0Mu.Unlock()
			return
		}
		noticeSent = true
		_ = stream0.SetWriteDeadline(time.Now().Add(noticeWriteTimeout))
		_, _ = stream0.Write([]byte{CtrlNotice, code})
		_ = stream0.SetWriteDeadline(time.Time{})
		_ = stream0.Close()
		s0Mu.Unlock()

		// Allow quic-go a brief window to flush the notice + FIN on Stream 0
		// before tearing down the connection.
		select {
		case <-conn.Context().Done():
		case <-time.After(100 * time.Millisecond):
		}
		_ = conn.CloseWithError(0, reason)
	}

	onRevoke := func() {
		s0Mu.Lock()
		if !statusOKSent {
			pendingRevoke = true
			s0Mu.Unlock()
			return
		}
		s0Mu.Unlock()
		go closeWithNotice(NoticeRevoked, "revoked")
	}

	fp, err := s.handleStream0Auth(authCtx, conn, stream0, opts, onRevoke)
	cancelAuth()
	<-preAuthDone
	if err != nil {
		// Allow quic-go a brief window to flush the status byte on Stream 0
		// (e.g. StatusErrExitDisabled or StatusErrAuth) before tearing down
		// the connection.
		_ = stream0.Close()
		select {
		case <-conn.Context().Done():
		case <-time.After(100 * time.Millisecond):
		}
		_ = conn.CloseWithError(0, "")
		return
	}

	if opts.Unregister != nil {
		defer opts.Unregister(fp, conn)
	}

	if opts.OnAuthSuccess != nil {
		opts.OnAuthSuccess()
	}

	// Clear Stream 0 deadlines now that auth succeeded.
	_ = stream0.SetDeadline(time.Time{})

	// Reply [StatusOK] on Stream 0 before any CtrlNotice can be written.
	s0Mu.Lock()
	_, werr := stream0.Write([]byte{StatusOK})
	statusOKSent = werr == nil
	revoked := pendingRevoke
	s0Mu.Unlock()
	if werr != nil {
		_ = conn.CloseWithError(0, "")
		return
	}
	if revoked {
		closeWithNotice(NoticeRevoked, "revoked")
		return
	}

	// Notify client if parent context shuts down cleanly.
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()
	go func() {
		select {
		case <-ctx.Done():
			closeWithNotice(NoticeShuttingDown, "shutting down")
		case <-connCtx.Done():
		}
	}()

	// Start UDP datagram NAT manager ONLY after Stream 0 auth succeeded.
	udpMgr := newUDPNATManager(s, conn, opts)

	// Drain Stream 0 control frames (CtrlCloseUDP) until Stream 0 or conn closes.
	go func() {
		s.serveStream0Control(connCtx, stream0, udpMgr)
	}()

	// Accept outbound TCP streams 1..N, bounded by maxStreams(), and serve
	// outbound UDP datagrams concurrently until conn closes.
	sem := make(chan struct{}, s.maxStreams())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		udpMgr.run(connCtx)
	}()
	defer func() {
		cancelConn()
		wg.Wait()
	}()

	for {
		st, err := conn.AcceptStream(connCtx)
		if err != nil {
			return
		}
		select {
		case sem <- struct{}{}:
			wg.Add(1)
			go func(stream *quic.Stream) {
				defer func() {
					<-sem
					wg.Done()
				}()
				s.handleTCPStream(connCtx, stream)
			}(st)
		default:
			_, _ = st.Write([]byte{StatusErrTooManyStreams})
			_ = st.Close()
			st.CancelRead(0)
		}
	}
}

func (s *Server) handleStream0Auth(ctx context.Context, conn *quic.Conn, stream0 *quic.Stream, opts ServeOptions, onRevoke func()) (string, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = stream0.SetDeadline(dl)
	}

	// 1. Read client-writes-first hello: [ver=1][flags=0].
	var hello [2]byte
	if _, err := io.ReadFull(stream0, hello[:]); err != nil {
		return "", err
	}
	if hello[0] != ProtoVersion {
		_, _ = stream0.Write([]byte{ProtoVersion, StatusErrUnsupported})
		return "", ErrUnsupported
	}

	// 2. Check --exit enabled.
	if !opts.Enabled {
		_, _ = stream0.Write([]byte{ProtoVersion, StatusErrExitDisabled})
		return "", ErrExitDisabled
	}

	// 3. Mint 32-byte random nonce and write [ver=1][StatusOK][nonce 32B].
	var challenge [2 + AuthNonceLen]byte
	challenge[0] = ProtoVersion
	challenge[1] = StatusOK
	if _, err := rand.Read(challenge[2:]); err != nil {
		return "", err
	}
	if _, err := stream0.Write(challenge[:]); err != nil {
		return "", err
	}

	// 4. Read up to MaxAuthProofs (16) proofs.
	proofs, err := readAuthProofs(stream0)
	if err != nil {
		_, _ = stream0.Write([]byte{StatusErrAuth})
		return "", ErrAuth
	}

	payload := BuildAuthPayload(opts.HostPub, challenge[2:])

	// 5. Validate each proof and atomically check + register on the first match.
	for _, p := range proofs {
		pk, err := ssh.ParsePublicKey(p.PubKey)
		if err != nil {
			continue
		}
		var sig ssh.Signature
		if err := ssh.Unmarshal(p.Sig, &sig); err != nil {
			continue
		}
		if err := pk.Verify(payload, &sig); err != nil {
			continue
		}
		fp := ssh.FingerprintSHA256(pk)
		if opts.AuthAndRegister != nil && opts.AuthAndRegister(p.PubKey, fp, conn, onRevoke) {
			return fp, nil
		}
	}

	_, _ = stream0.Write([]byte{StatusErrAuth})
	return "", ErrAuth
}

// serveStream0Control reads post-auth control frames sent by the client on Stream 0.
// CtrlCloseUDP (0x01) + SessionID (2B) immediately closes the remote UDP NAT socket;
// any unknown opcode terminates the control reader.
func (s *Server) serveStream0Control(ctx context.Context, stream0 *quic.Stream, udpMgr *udpNATManager) {
	var op [1]byte
	for {
		if ctx.Err() != nil {
			return
		}
		if _, err := io.ReadFull(stream0, op[:]); err != nil {
			return
		}
		switch op[0] {
		case CtrlCloseUDP:
			var sid [2]byte
			if _, err := io.ReadFull(stream0, sid[:]); err != nil {
				return
			}
			if udpMgr != nil {
				udpMgr.CloseSession(binary.BigEndian.Uint16(sid[:]))
			}
		default:
			return
		}
	}
}

func (s *Server) handleTCPStream(ctx context.Context, stream *quic.Stream) {
	defer func() {
		stream.CancelRead(0)
		_ = stream.Close()
	}()

	_ = stream.SetReadDeadline(time.Now().Add(defaultPrefaceTimeout))
	target, err := ReadTCPRequest(stream)
	_ = stream.SetReadDeadline(time.Time{})
	if err != nil {
		if errors.Is(err, ErrUnsupported) || errors.Is(err, ErrAddrNotAllowed) {
			_, _ = stream.Write([]byte{ErrorStatus(err)})
		}
		return
	}

	dialCtx, cancelDial := context.WithTimeout(ctx, s.dialTimeout())
	ips, err := resolveAndFilter(dialCtx, target, s.LookupIP)
	if err != nil {
		cancelDial()
		_, _ = stream.Write([]byte{ErrorStatus(err)})
		return
	}

	tcpConn, err := s.dialAllowedTCP(dialCtx, ips, target.Port)
	cancelDial()
	if err != nil {
		_, _ = stream.Write([]byte{StatusErrDialFailed})
		return
	}
	defer tcpConn.Close()

	if _, err := stream.Write([]byte{StatusOK}); err != nil {
		return
	}

	spliceBidirectional(ctx, stream, tcpConn)
}

func (s *Server) dialAllowedTCP(ctx context.Context, ips []netip.Addr, port uint16) (net.Conn, error) {
	dialFn := s.DialTCP
	if dialFn == nil {
		var d net.Dialer
		dialFn = func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", ap.String())
		}
	}
	var lastErr error
	for _, ip := range ips {
		ap := netip.AddrPortFrom(ip, port)
		c, err := dialFn(ctx, ap)
		if err == nil {
			return c, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = ErrDialFailed
	}
	return nil, lastErr
}

type closeWriter interface {
	CloseWrite() error
}

// spliceBidirectional copies bytes between a QUIC stream and an outbound TCP
// connection, propagating half-close (CloseWrite / QUIC FIN) in both directions.
func spliceBidirectional(ctx context.Context, stream *quic.Stream, tcpConn net.Conn) {
	done := make(chan struct{})
	stopCtx := context.AfterFunc(ctx, func() {
		_ = tcpConn.Close()
		stream.CancelRead(0)
		_ = stream.Close()
	})
	defer stopCtx()

	go func() {
		defer close(done)
		_, _ = io.Copy(tcpConn, stream)
		if cw, ok := tcpConn.(closeWriter); ok {
			_ = cw.CloseWrite()
		}
	}()

	_, _ = io.Copy(stream, tcpConn)
	// Half-close QUIC write side (sends FIN while keeping Read open).
	_ = stream.Close()

	<-done
}
