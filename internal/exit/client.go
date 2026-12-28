package exit

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
)

// SignerSource supplies SSH signers for Stream 0 authentication together with
// a cleanup callback (e.g. closing an ssh-agent unix socket) that is invoked
// immediately after the handshake completes.
type SignerSource func(ctx context.Context) (signers []ssh.Signer, cleanup func(), err error)

// Session is an authenticated client-side QUIC exit session (Stream 0 control,
// Stream 1..N outbound TCP, and RFC 9221 QUIC Datagram outbound UDP).
type Session struct {
	conn     *quic.Conn
	stream0  *quic.Stream
	authFP   string
	notices  chan byte
	closeErr func() error
	once     sync.Once

	ctx    context.Context
	cancel context.CancelFunc

	s0WriteMu sync.Mutex
	s0Closed  bool

	udpSender     *datagramSender
	udpMu         sync.Mutex
	udpClosed     bool
	udpNextID     uint16
	udpSessions   map[uint16]*UDPSession
	udpReaderOnce sync.Once
}

// dialSessionAuthTimeout caps the Stream 0 auth handshake in DialSession when
// the caller passes an unbounded or long-lived context, preventing a path that
// blackholes immediately after QUIC handshake from hanging until QUIC idle
// timeout. Tests may lower it temporarily.
var dialSessionAuthTimeout = 5 * time.Second

// DialSession performs 1-flight Stream 0 SSH-key authentication derived from
// TLS 1.3 ExportKeyingMaterial on an already-established DirectALPNExit QUIC
// connection.
//
// If nodeHostPub is nil, it is extracted from the QUIC TLS peer certificate's
// leaf ed25519 public key.
func DialSession(ctx context.Context, conn *quic.Conn, nodeHostPub ed25519.PublicKey, signers SignerSource) (*Session, error) {
	if conn == nil {
		return nil, errors.New("exit: nil QUIC connection")
	}
	if signers == nil {
		return nil, errors.New("exit: nil SignerSource")
	}
	tlsState := conn.ConnectionState().TLS
	if len(nodeHostPub) == 0 {
		certs := tlsState.PeerCertificates
		if len(certs) == 0 {
			return nil, errors.New("exit: missing peer certificate")
		}
		pub, ok := certs[0].PublicKey.(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("exit: peer certificate key is not ed25519")
		}
		nodeHostPub = pub
	}

	challenge, err := ExportAuthChallenge(tlsState)
	if err != nil {
		return nil, err
	}

	authCtx := ctx
	var authCancel context.CancelFunc
	if t := dialSessionAuthTimeout; t > 0 {
		authCtx, authCancel = context.WithTimeout(ctx, t)
		defer authCancel()
	}

	// 1. Discover signers and try the preferred/first signer alone as a
	// 1-proof flight first so hardware keys (Touch ID / YubiKey) never suffer
	// eager multi-popup sign storms. Only on StatusErrAuth do we fall back to
	// remaining signers one-by-one (non-sk-* before sk-*) on Stream 0.
	ss, cleanup, err := signers(authCtx)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return nil, fmt.Errorf("exit: signer source: %w", err)
	}
	ordered := orderExitAuthSigners(ss)
	if len(ordered) == 0 {
		return nil, ErrAuth
	}
	if len(ordered) > MaxAuthProofs {
		ordered = ordered[:MaxAuthProofs]
	}

	payload := BuildAuthPayload(nodeHostPub, challenge)

	var (
		stream0       *quic.Stream
		stopCancel    func() bool
		matchedFP     string
		authenticated bool
		sawAuthErr    bool
	)
	closeStream0 := func() {
		if stopCancel != nil {
			stopCancel()
			stopCancel = nil
		}
		if stream0 != nil {
			_ = stream0.Close()
			stream0 = nil
		}
	}

	for i, signer := range ordered {
		if err := authCtx.Err(); err != nil {
			closeStream0()
			return nil, err
		}
		sig, err := signer.Sign(rand.Reader, payload)
		if err != nil {
			continue
		}
		proof := authProof{
			PubKey: signer.PublicKey().Marshal(),
			Sig:    ssh.Marshal(sig),
		}

		var flight bytes.Buffer
		if stream0 == nil {
			flags := HelloFlagNone
			if i < len(ordered)-1 {
				flags = HelloFlagAuthRetry
			}
			flight.Write([]byte{ProtoVersion, flags})
		}
		if err := writeAuthProofs(&flight, []authProof{proof}); err != nil {
			closeStream0()
			return nil, err
		}

		if stream0 == nil {
			st, err := conn.OpenStreamSync(authCtx)
			if err != nil {
				return nil, err
			}
			stream0 = st
			if dl, ok := authCtx.Deadline(); ok {
				_ = stream0.SetDeadline(dl)
			}
			stopCancel = context.AfterFunc(authCtx, func() {
				st.CancelRead(0)
				st.CancelWrite(0)
			})
		}

		if _, err := stream0.Write(flight.Bytes()); err != nil {
			closeStream0()
			if authCtx.Err() != nil {
				return nil, authCtx.Err()
			}
			if sawAuthErr {
				return nil, ErrAuth
			}
			return nil, err
		}

		var authStatus [1]byte
		if _, err := io.ReadFull(stream0, authStatus[:]); err != nil {
			closeStream0()
			if authCtx.Err() != nil {
				return nil, authCtx.Err()
			}
			if sawAuthErr {
				return nil, ErrAuth
			}
			return nil, err
		}
		if authStatus[0] == StatusOK {
			matchedFP = ssh.FingerprintSHA256(signer.PublicKey())
			authenticated = true
			break
		}
		if authStatus[0] == StatusErrAuth {
			sawAuthErr = true
			continue
		}
		closeStream0()
		return nil, StatusError(authStatus[0])
	}

	if !authenticated {
		closeStream0()
		if authCtx.Err() != nil {
			return nil, authCtx.Err()
		}
		return nil, ErrAuth
	}
	if !stopCancel() {
		_ = stream0.Close()
		return nil, authCtx.Err()
	}

	_ = stream0.SetDeadline(time.Time{})

	sessCtx, sessCancel := context.WithCancel(context.Background())
	sess := &Session{
		conn:        conn,
		stream0:     stream0,
		authFP:      matchedFP,
		notices:     make(chan byte, 4),
		ctx:         sessCtx,
		cancel:      sessCancel,
		udpSender:   newDatagramSender(conn, DefaultUDPMaxDatagramDirect),
		udpSessions: make(map[uint16]*UDPSession),
	}
	go sess.readControlLoop()
	return sess, nil
}

// AuthFingerprint returns the SHA-256 SSH public-key fingerprint of the signer
// that authenticated Stream 0 (e.g. "SHA256:..."), or "" if unavailable.
func (s *Session) AuthFingerprint() string {
	if s == nil {
		return ""
	}
	return s.authFP
}

// orderExitAuthSigners filters nil signers and keeps the first signer (the
// preferred/cached key) at index 0 while ordering any remaining fallback
// signers with non-sk-* keys before sk-* hardware keys.
func orderExitAuthSigners(ss []ssh.Signer) []ssh.Signer {
	valid := make([]ssh.Signer, 0, len(ss))
	for _, s := range ss {
		if s == nil || s.PublicKey() == nil {
			continue
		}
		valid = append(valid, s)
	}
	if len(valid) <= 2 {
		return valid
	}
	out := make([]ssh.Signer, 0, len(valid))
	out = append(out, valid[0])
	var skRest []ssh.Signer
	for _, s := range valid[1:] {
		if strings.HasPrefix(s.PublicKey().Type(), "sk-") {
			skRest = append(skRest, s)
		} else {
			out = append(out, s)
		}
	}
	out = append(out, skRest...)
	return out
}

func (s *Session) readControlLoop() {
	defer close(s.notices)
	var buf [2]byte
	for {
		if _, err := io.ReadFull(s.stream0, buf[:1]); err != nil {
			return
		}
		switch buf[0] {
		case CtrlNotice:
			if _, err := io.ReadFull(s.stream0, buf[1:2]); err != nil {
				return
			}
			select {
			case s.notices <- buf[1]:
			default:
			}
		default:
			return
		}
	}
}

// Notices returns a channel receiving CtrlNotice code bytes (NoticeRevoked /
// NoticeShuttingDown) sent by the node on Stream 0. Closed when Stream 0 ends.
func (s *Session) Notices() <-chan byte {
	return s.notices
}

// Conn returns the underlying QUIC connection.
func (s *Session) Conn() *quic.Conn {
	return s.conn
}

// Closed returns a channel that is closed when the underlying QUIC connection closes.
func (s *Session) Closed() <-chan struct{} {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.Context().Done()
}

// Stats returns live QUIC connection statistics for the underlying QUIC conn.
func (s *Session) Stats() (SessionStats, bool) {
	if s == nil || s.conn == nil {
		return SessionStats{}, false
	}
	st := s.conn.ConnectionStats()
	return SessionStats{
		SmoothedRTT:     st.SmoothedRTT,
		LatestRTT:       st.LatestRTT,
		MinRTT:          st.MinRTT,
		PacketsSent:     st.PacketsSent,
		PacketsLost:     st.PacketsLost,
		PacketsReceived: st.PacketsReceived,
	}, true
}

// DialTCP opens a new outbound TCP stream (Stream 1..N) to host:port through
// the exit node.
func (s *Session) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	req, err := EncodeTCPRequest(host, port)
	if err != nil {
		return nil, err
	}
	st, err := s.conn.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = st.SetDeadline(dl)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		st.CancelRead(0)
		st.CancelWrite(0)
	})
	defer stopCancel()

	if _, err := st.Write(req); err != nil {
		st.CancelRead(0)
		_ = st.Close()
		return nil, ctxOrErr(ctx, err)
	}
	var status [1]byte
	if _, err := io.ReadFull(st, status[:]); err != nil {
		st.CancelRead(0)
		_ = st.Close()
		return nil, ctxOrErr(ctx, err)
	}
	if status[0] != StatusOK {
		st.CancelRead(0)
		_ = st.Close()
		return nil, StatusError(status[0])
	}
	if !stopCancel() {
		st.CancelRead(0)
		_ = st.Close()
		return nil, ctx.Err()
	}
	_ = st.SetDeadline(time.Time{})
	return &streamNetConn{Stream: st, conn: s.conn}, nil
}

// DialTCPEager opens an outbound TCP stream (Stream 1..N) and sends the
// [TCPRequest] header immediately without waiting for the 1-byte server status
// reply. Callers can pipeline initial payload bytes in the same QUIC flight;
// the 1-byte server status is consumed lazily on the first Read (translating
// any non-StatusOK byte into an immediate read error).
func (s *Session) DialTCPEager(ctx context.Context, host string, port uint16) (net.Conn, error) {
	req, err := EncodeTCPRequest(host, port)
	if err != nil {
		return nil, err
	}
	st, err := s.conn.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = st.SetDeadline(dl)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		st.CancelRead(0)
		st.CancelWrite(0)
	})
	if _, err := st.Write(req); err != nil {
		stopCancel()
		st.CancelRead(0)
		_ = st.Close()
		return nil, ctxOrErr(ctx, err)
	}
	if !stopCancel() {
		st.CancelRead(0)
		_ = st.Close()
		return nil, ctx.Err()
	}
	_ = st.SetDeadline(time.Time{})
	statusDeadline, _ := ctx.Deadline()
	return &eagerStreamNetConn{
		streamNetConn:  streamNetConn{Stream: st, conn: s.conn},
		statusDeadline: statusDeadline,
	}, nil
}

func ctxOrErr(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Close closes Stream 0, all open UDP sessions, and the underlying QUIC connection.
func (s *Session) Close() error {
	var err error
	s.once.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		s.closeAllUDPSessions()
		s.s0WriteMu.Lock()
		s.s0Closed = true
		if s.stream0 != nil {
			s.stream0.CancelRead(0)
			_ = s.stream0.Close()
		}
		s.s0WriteMu.Unlock()
		if s.closeErr != nil {
			err = s.closeErr()
		} else if s.conn != nil {
			err = s.conn.CloseWithError(0, "")
		}
	})
	return err
}

// streamNetConn adapts an exit QUIC stream to net.Conn with CloseWrite support.
type streamNetConn struct {
	*quic.Stream
	conn *quic.Conn
}

func (c *streamNetConn) LocalAddr() net.Addr  { return c.conn.LocalAddr() }
func (c *streamNetConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

func (c *streamNetConn) CloseWrite() error { return c.Stream.Close() }

func (c *streamNetConn) Close() error {
	c.Stream.CancelRead(0)
	_ = c.Stream.SetWriteDeadline(time.Now())
	return c.Stream.Close()
}

// eagerStreamNetConn adapts an optimistically opened exit TCP QUIC stream to
// net.Conn. Writes pipeline immediately behind [TCPRequest], while the first
// Read lazily consumes the 1-byte server status reply.
type eagerStreamNetConn struct {
	streamNetConn
	statusDeadline time.Time
	onStatusErr    func(err error, userDeadlineSet bool, connAlive bool)

	closed     atomic.Bool
	statusOnce sync.Once
	statusErr  error

	dlMu             sync.Mutex
	statusDone       bool
	userReadDeadline time.Time
}

func (c *eagerStreamNetConn) setOnStatusError(fn func(err error, userDeadlineSet bool, connAlive bool)) {
	c.onStatusErr = fn
}

func (c *eagerStreamNetConn) Close() error {
	c.closed.Store(true)
	return c.streamNetConn.Close()
}

func (c *eagerStreamNetConn) effectiveStatusDeadlineLocked() (time.Time, bool) {
	eff := c.userReadDeadline
	if !c.statusDeadline.IsZero() && (eff.IsZero() || c.statusDeadline.Before(eff)) {
		return c.statusDeadline, true
	}
	return eff, false
}

func (c *eagerStreamNetConn) SetReadDeadline(t time.Time) error {
	c.dlMu.Lock()
	c.userReadDeadline = t
	dl := t
	if !c.statusDone {
		dl, _ = c.effectiveStatusDeadlineLocked()
	}
	err := c.Stream.SetReadDeadline(dl)
	c.dlMu.Unlock()
	return err
}

func (c *eagerStreamNetConn) SetDeadline(t time.Time) error {
	c.dlMu.Lock()
	c.userReadDeadline = t
	rdl := t
	if !c.statusDone {
		rdl, _ = c.effectiveStatusDeadlineLocked()
	}
	rerr := c.Stream.SetReadDeadline(rdl)
	werr := c.Stream.SetWriteDeadline(t)
	c.dlMu.Unlock()
	if rerr != nil {
		return rerr
	}
	return werr
}

func (c *eagerStreamNetConn) Read(p []byte) (int, error) {
	c.statusOnce.Do(func() {
		c.dlMu.Lock()
		effDL, useStatusDL := c.effectiveStatusDeadlineLocked()
		if useStatusDL {
			_ = c.Stream.SetReadDeadline(effDL)
		}
		c.dlMu.Unlock()

		var status [1]byte
		_, err := io.ReadFull(c.Stream, status[:])

		c.dlMu.Lock()
		c.statusDone = true
		_, usedStatusDL := c.effectiveStatusDeadlineLocked()
		userDLSet := !c.userReadDeadline.IsZero() && !usedStatusDL
		if useStatusDL || usedStatusDL {
			_ = c.Stream.SetReadDeadline(c.userReadDeadline)
		}
		c.dlMu.Unlock()
		if err != nil {
			c.statusErr = err
			c.Stream.CancelRead(0)
			_ = c.Stream.Close()
			if !c.closed.Load() && c.onStatusErr != nil {
				connAlive := c.conn != nil && c.conn.Context().Err() == nil
				c.onStatusErr(err, userDLSet, connAlive)
			}
			return
		}
		if status[0] != StatusOK {
			c.statusErr = StatusError(status[0])
			c.Stream.CancelRead(0)
			_ = c.Stream.Close()
		}
	})
	if c.statusErr != nil {
		return 0, c.statusErr
	}
	return c.Stream.Read(p)
}
