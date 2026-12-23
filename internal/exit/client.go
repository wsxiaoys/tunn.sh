package exit

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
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

// DialSession performs the Stream 0 client-writes-first hello and SSH-key
// challenge-response authentication on an already-established DirectALPNExit
// QUIC connection.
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
	if len(nodeHostPub) == 0 {
		certs := conn.ConnectionState().TLS.PeerCertificates
		if len(certs) == 0 {
			return nil, errors.New("exit: missing peer certificate")
		}
		pub, ok := certs[0].PublicKey.(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("exit: peer certificate key is not ed25519")
		}
		nodeHostPub = pub
	}

	authCtx := ctx
	var authCancel context.CancelFunc
	if t := dialSessionAuthTimeout; t > 0 {
		authCtx, authCancel = context.WithTimeout(ctx, t)
		defer authCancel()
	}

	stream0, err := conn.OpenStreamSync(authCtx)
	if err != nil {
		return nil, err
	}
	if dl, ok := authCtx.Deadline(); ok {
		_ = stream0.SetDeadline(dl)
	}
	stopCancel := context.AfterFunc(authCtx, func() {
		stream0.CancelRead(0)
		stream0.CancelWrite(0)
	})
	defer stopCancel()

	// 1. Client writes first so a STREAM frame wakes AcceptStream on the node.
	if _, err := stream0.Write([]byte{ProtoVersion, HelloFlagNone}); err != nil {
		_ = stream0.Close()
		return nil, ctxOrErr(authCtx, err)
	}

	// 2. Read [ver=1][status].
	var respHdr [2]byte
	if _, err := io.ReadFull(stream0, respHdr[:]); err != nil {
		_ = stream0.Close()
		return nil, ctxOrErr(authCtx, err)
	}
	if respHdr[0] != ProtoVersion {
		_ = stream0.Close()
		return nil, ErrUnsupported
	}
	if respHdr[1] != StatusOK {
		_ = stream0.Close()
		return nil, StatusError(respHdr[1])
	}

	// 3. Read 32-byte server nonce.
	var nonce [AuthNonceLen]byte
	if _, err := io.ReadFull(stream0, nonce[:]); err != nil {
		_ = stream0.Close()
		return nil, ctxOrErr(authCtx, err)
	}

	// 4. Sign payload with up to MaxAuthProofs signers from SignerSource.
	ss, cleanup, err := signers(authCtx)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		_ = stream0.Close()
		return nil, fmt.Errorf("exit: signer source: %w", err)
	}
	if len(ss) == 0 {
		_ = stream0.Close()
		return nil, ErrAuth
	}
	if len(ss) > MaxAuthProofs {
		ss = ss[:MaxAuthProofs]
	}

	payload := BuildAuthPayload(nodeHostPub, nonce[:])
	proofs := make([]authProof, 0, len(ss))
	for _, signer := range ss {
		if signer == nil {
			continue
		}
		sig, err := signer.Sign(rand.Reader, payload)
		if err != nil {
			continue
		}
		proofs = append(proofs, authProof{
			PubKey: signer.PublicKey().Marshal(),
			Sig:    ssh.Marshal(sig),
		})
	}
	if len(proofs) == 0 {
		_ = stream0.Close()
		return nil, ErrAuth
	}

	if err := writeAuthProofs(stream0, proofs); err != nil {
		_ = stream0.Close()
		return nil, ctxOrErr(authCtx, err)
	}

	// 5. Read final auth status byte.
	var authStatus [1]byte
	if _, err := io.ReadFull(stream0, authStatus[:]); err != nil {
		_ = stream0.Close()
		return nil, ctxOrErr(authCtx, err)
	}
	if authStatus[0] != StatusOK {
		_ = stream0.Close()
		return nil, StatusError(authStatus[0])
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
		notices:     make(chan byte, 4),
		ctx:         sessCtx,
		cancel:      sessCancel,
		udpSender:   newDatagramSender(conn, DefaultUDPMaxDatagramDirect),
		udpSessions: make(map[uint16]*UDPSession),
	}
	go sess.readControlLoop()
	return sess, nil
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
