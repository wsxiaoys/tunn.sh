package exit

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
)

func selfSignedEd25519Cert(t *testing.T) (tls.Certificate, ed25519.PublicKey) {
	t.Helper()
	hostPub, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "test-exit"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, hostPub, hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: hostPriv}, hostPub
}

// blackholeUDPProxy forwards loopback UDP packets between a QUIC client and
// server, allowing tests to toggle a silent bidirectional blackhole without
// closing either endpoint socket.
type blackholeUDPProxy struct {
	conn *net.UDPConn
	srv  *net.UDPAddr
	drop atomic.Bool
	done chan struct{}
}

func newBlackholeUDPProxy(t *testing.T, srvAddr *net.UDPAddr) *blackholeUDPProxy {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	p := &blackholeUDPProxy{
		conn: pc,
		srv:  srvAddr,
		done: make(chan struct{}),
	}
	go p.loop()
	return p
}

func (p *blackholeUDPProxy) Addr() *net.UDPAddr {
	return p.conn.LocalAddr().(*net.UDPAddr)
}

func (p *blackholeUDPProxy) loop() {
	defer close(p.done)
	buf := make([]byte, 65536)
	var cliAddr *net.UDPAddr
	for {
		n, from, err := p.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		isServer := from.Port == p.srv.Port && from.IP.Equal(p.srv.IP)
		if !isServer {
			cliAddr = from
		}
		if p.drop.Load() {
			continue
		}
		if isServer {
			if cliAddr != nil {
				_, _ = p.conn.WriteToUDP(buf[:n], cliAddr)
			}
		} else {
			_, _ = p.conn.WriteToUDP(buf[:n], p.srv)
		}
	}
}

func (p *blackholeUDPProxy) Close() {
	_ = p.conn.Close()
	<-p.done
}

type realQUICExitHarness struct {
	client    *Client
	proxy     *blackholeUDPProxy
	dialCount atomic.Int32
	sessMu    sync.Mutex
	lastSess  *Session
	cleanup   func()
}

func (h *realQUICExitHarness) LastSession() *Session {
	h.sessMu.Lock()
	defer h.sessMu.Unlock()
	return h.lastSess
}

func newRealQUICExitHarness(t *testing.T, dialTCPFn func(ctx context.Context, ap netip.AddrPort) (net.Conn, error)) *realQUICExitHarness {
	t.Helper()
	cert, hostPub := selfSignedEd25519Cert(t)
	key := newTestSigner(t)

	srvTLS := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	cliTLS := &tls.Config{
		InsecureSkipVerify:     true,
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}

	spc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	str := &quic.Transport{Conn: spc}
	ln, err := str.Listen(srvTLS, &quic.Config{
		MaxIncomingStreams: 513,
		EnableDatagrams:    true,
		MaxIdleTimeout:     30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		DialTCP: dialTCPFn,
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	var srvWG sync.WaitGroup
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		for {
			sc, err := ln.Accept(srvCtx)
			if err != nil {
				return
			}
			srvWG.Add(1)
			go func(sc *quic.Conn) {
				defer srvWG.Done()
				st0, err := sc.AcceptStream(srvCtx)
				if err != nil {
					_ = sc.CloseWithError(0, "")
					return
				}
				srv.ServeConn(srvCtx, sc, st0, ServeOptions{
					HostPub:        hostPub,
					PrefaceTimeout: 5 * time.Second,
					AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
						return true
					},
				})
			}(sc)
		}
	}()

	proxy := newBlackholeUDPProxy(t, spc.LocalAddr().(*net.UDPAddr))

	var (
		transMu    sync.Mutex
		transports []*quic.Transport
		udpConns   []*net.UDPConn
	)

	h := &realQUICExitHarness{proxy: proxy}
	h.client = NewClient(ClientConfig{
		IdleTimeout:         time.Hour,
		ProbeDelay:          time.Hour,
		HealthCheckInterval: time.Hour,
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			h.dialCount.Add(1)
			cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return DialResult{}, err
			}
			ctr := &quic.Transport{Conn: cpc}
			cc, err := ctr.Dial(ctx, proxy.Addr(), cliTLS, &quic.Config{
				EnableDatagrams: true,
				MaxIdleTimeout:  30 * time.Second,
			})
			if err != nil {
				_ = ctr.Close()
				_ = cpc.Close()
				return DialResult{}, err
			}
			sess, err := DialSession(ctx, cc, hostPub, staticSigners(key))
			if err != nil {
				_ = cc.CloseWithError(0, "")
				_ = ctr.Close()
				_ = cpc.Close()
				return DialResult{}, err
			}
			transMu.Lock()
			transports = append(transports, ctr)
			udpConns = append(udpConns, cpc)
			transMu.Unlock()

			h.sessMu.Lock()
			h.lastSess = sess
			h.sessMu.Unlock()

			return DialResult{Session: sess, PathKind: "direct"}, nil
		},
	})

	h.cleanup = func() {
		h.client.Close()
		proxy.Close()
		srvCancel()
		_ = ln.Close()
		srvWG.Wait()
		transMu.Lock()
		for _, tr := range transports {
			_ = tr.Close()
		}
		for _, pc := range udpConns {
			_ = pc.Close()
		}
		transMu.Unlock()
		_ = str.Close()
		_ = spc.Close()
	}
	return h
}

func startLocalTCPEcho(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func verifyEagerEcho(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := c.DialTCPEager(ctx, "93.184.216.34", 443)
	if err != nil {
		t.Fatalf("DialTCPEager(echo): %v", err)
	}
	defer conn.Close()
	msg := []byte("hello-eager-quic")
	if _, err := conn.Write(msg); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
}

func TestClientDialTCPEagerRealQUIC(t *testing.T) {
	t.Parallel()

	t.Run("status_deadline_alive_session_not_evicted", func(t *testing.T) {
		t.Parallel()
		echoAddr, closeEcho := startLocalTCPEcho(t)
		defer closeEcho()

		var hang atomic.Bool
		entered := make(chan struct{}, 1)
		h := newRealQUICExitHarness(t, func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			if hang.Load() {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echoAddr)
		})
		defer h.cleanup()

		selCtx, selCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer selCancel()
		if _, err := h.client.Select(selCtx, ExitNode{Name: "tokyo"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		sess := h.LastSession()

		hang.Store(true)
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer dialCancel()
		conn, err := h.client.DialTCPEager(dialCtx, "93.184.216.34", 443)
		if err != nil {
			t.Fatalf("DialTCPEager: %v", err)
		}

		// Ensure the server received [TCPRequest] (so QUIC ACKs advance PacketsReceived).
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("server DialTCP was not entered")
		}

		var buf [16]byte
		_, rerr := conn.Read(buf[:])
		_ = conn.Close()

		var ne net.Error
		if !errors.Is(rerr, os.ErrDeadlineExceeded) || !errors.As(rerr, &ne) || !ne.Timeout() {
			t.Fatalf("Read err = %v, want os.ErrDeadlineExceeded net.Error timeout", rerr)
		}
		if got := h.client.Status(); got != StatusDirect {
			t.Fatalf("Status = %q, want %q (live session falsely evicted on statusDeadline)", got, StatusDirect)
		}
		if err := sess.Conn().Context().Err(); err != nil {
			t.Fatalf("underlying QUIC conn unexpectedly closed: %v", err)
		}

		hang.Store(false)
		verifyEagerEcho(t, h.client)
		if got := h.dialCount.Load(); got != 1 {
			t.Fatalf("dialCount = %d, want 1 (session should be reused)", got)
		}
	})

	t.Run("user_read_deadline_before_status_not_evicted", func(t *testing.T) {
		t.Parallel()
		echoAddr, closeEcho := startLocalTCPEcho(t)
		defer closeEcho()

		var hang atomic.Bool
		h := newRealQUICExitHarness(t, func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			if hang.Load() {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echoAddr)
		})
		defer h.cleanup()

		selCtx, selCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer selCancel()
		if _, err := h.client.Select(selCtx, ExitNode{Name: "tokyo"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		sess := h.LastSession()
		verifyEagerEcho(t, h.client)

		// 1. Live session with slow target and caller-configured SetReadDeadline.
		hang.Store(true)
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dialCancel()
		conn, err := h.client.DialTCPEager(dialCtx, "93.184.216.34", 443)
		if err != nil {
			t.Fatalf("DialTCPEager: %v", err)
		}
		if err := conn.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		var buf [16]byte
		_, rerr := conn.Read(buf[:])
		_ = conn.Close()

		var ne net.Error
		if !errors.Is(rerr, os.ErrDeadlineExceeded) || !errors.As(rerr, &ne) || !ne.Timeout() {
			t.Fatalf("Read err = %v, want os.ErrDeadlineExceeded timeout", rerr)
		}
		if got := h.client.Status(); got != StatusDirect {
			t.Fatalf("Status = %q, want %q after user SetReadDeadline", got, StatusDirect)
		}
		if err := sess.Conn().Context().Err(); err != nil {
			t.Fatalf("underlying QUIC conn closed after user SetReadDeadline: %v", err)
		}

		// 2. Even if PacketsReceived does not advance during a short caller
		// SetReadDeadline, userDLSet must prevent session eviction.
		h.proxy.drop.Store(true)
		conn2, err := h.client.DialTCPEager(dialCtx, "93.184.216.34", 443)
		if err != nil {
			t.Fatalf("DialTCPEager #2: %v", err)
		}
		if err := conn2.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline #2: %v", err)
		}
		_, rerr2 := conn2.Read(buf[:])
		_ = conn2.Close()
		h.proxy.drop.Store(false)

		if !errors.Is(rerr2, os.ErrDeadlineExceeded) {
			t.Fatalf("Read #2 err = %v, want os.ErrDeadlineExceeded", rerr2)
		}
		if got := h.client.Status(); got != StatusDirect {
			t.Fatalf("Status = %q, want %q (user SetReadDeadline must not evict)", got, StatusDirect)
		}
		if err := sess.Conn().Context().Err(); err != nil {
			t.Fatalf("underlying QUIC conn closed after user SetReadDeadline #2: %v", err)
		}

		hang.Store(false)
		verifyEagerEcho(t, h.client)
		if got := h.dialCount.Load(); got != 1 {
			t.Fatalf("dialCount = %d, want 1 (session should be reused)", got)
		}
	})

	t.Run("local_close_while_waiting_status_not_evicted", func(t *testing.T) {
		t.Parallel()
		echoAddr, closeEcho := startLocalTCPEcho(t)
		defer closeEcho()

		var hang atomic.Bool
		entered := make(chan struct{}, 1)
		h := newRealQUICExitHarness(t, func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			if hang.Load() {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echoAddr)
		})
		defer h.cleanup()

		selCtx, selCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer selCancel()
		if _, err := h.client.Select(selCtx, ExitNode{Name: "tokyo"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		sess := h.LastSession()

		hang.Store(true)
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dialCancel()
		conn, err := h.client.DialTCPEager(dialCtx, "93.184.216.34", 443)
		if err != nil {
			t.Fatalf("DialTCPEager: %v", err)
		}

		readErrCh := make(chan error, 1)
		go func() {
			var buf [16]byte
			_, err := conn.Read(buf[:])
			readErrCh <- err
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("server DialTCP was not entered")
		}
		// Give Read a moment to block inside io.ReadFull on the status byte.
		time.Sleep(25 * time.Millisecond)

		if err := conn.Close(); err != nil {
			t.Fatalf("conn.Close: %v", err)
		}
		select {
		case rerr := <-readErrCh:
			if rerr == nil {
				t.Fatal("Read unexpectedly succeeded after local Close")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Read did not unblock after local Close")
		}

		if got := h.client.Status(); got != StatusDirect {
			t.Fatalf("Status = %q, want %q (local Close falsely evicted live session)", got, StatusDirect)
		}
		if err := sess.Conn().Context().Err(); err != nil {
			t.Fatalf("underlying QUIC conn closed on local stream Close: %v", err)
		}

		hang.Store(false)
		verifyEagerEcho(t, h.client)
		if got := h.dialCount.Load(); got != 1 {
			t.Fatalf("dialCount = %d, want 1 (session should be reused)", got)
		}
	})

	t.Run("silently_dead_session_status_deadline_evicted", func(t *testing.T) {
		t.Parallel()
		echoAddr, closeEcho := startLocalTCPEcho(t)
		defer closeEcho()

		h := newRealQUICExitHarness(t, func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echoAddr)
		})
		defer h.cleanup()

		selCtx, selCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer selCancel()
		if _, err := h.client.Select(selCtx, ExitNode{Name: "tokyo"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		sess := h.LastSession()
		// Prime RTT and verify healthy session before blackholing.
		verifyEagerEcho(t, h.client)

		// Silently blackhole all UDP packets so QUIC stays open (30s idle
		// timeout) while PacketsReceived is completely frozen.
		h.proxy.drop.Store(true)

		dialCtx, dialCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer dialCancel()
		conn, err := h.client.DialTCPEager(dialCtx, "93.184.216.34", 443)
		if err != nil {
			t.Fatalf("DialTCPEager: %v", err)
		}

		var buf [16]byte
		_, rerr := conn.Read(buf[:])
		_ = conn.Close()

		var ne net.Error
		if !errors.Is(rerr, os.ErrDeadlineExceeded) || !errors.As(rerr, &ne) || !ne.Timeout() {
			t.Fatalf("Read err = %v, want os.ErrDeadlineExceeded timeout", rerr)
		}
		if got := h.client.Status(); got != StatusIdle {
			t.Fatalf("Status = %q, want %q (silently dead session should be evicted via shouldEvictOnDeadline)", got, StatusIdle)
		}
		if err := sess.Conn().Context().Err(); err == nil {
			t.Fatal("evicted session QUIC conn was not closed")
		}
	})

	t.Run("single_stream_reset_alive_conn_not_evicted", func(t *testing.T) {
		t.Parallel()
		cert, hostPub := selfSignedEd25519Cert(t)
		key := newTestSigner(t)

		srvTLS := &tls.Config{
			Certificates:           []tls.Certificate{cert},
			NextProtos:             []string{link.DirectALPNExit},
			MinVersion:             tls.VersionTLS13,
			SessionTicketsDisabled: true,
		}
		cliTLS := &tls.Config{
			InsecureSkipVerify:     true,
			NextProtos:             []string{link.DirectALPNExit},
			MinVersion:             tls.VersionTLS13,
			SessionTicketsDisabled: true,
		}

		spc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer spc.Close()
		str := &quic.Transport{Conn: spc}
		defer str.Close()
		ln, err := str.Listen(srvTLS, &quic.Config{
			MaxIncomingStreams: 513,
			EnableDatagrams:    true,
			MaxIdleTimeout:     30 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		srvCtx, srvCancel := context.WithCancel(context.Background())
		var srvWG sync.WaitGroup
		defer func() {
			srvCancel()
			srvWG.Wait()
		}()
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			sc, err := ln.Accept(srvCtx)
			if err != nil {
				return
			}
			st0, err := sc.AcceptStream(srvCtx)
			if err != nil {
				return
			}
			// Complete Stream 0 EKM auth.
			var hdr [2]byte
			if _, err := io.ReadFull(st0, hdr[:]); err != nil {
				return
			}
			if _, err := readAuthProofs(st0); err != nil {
				return
			}
			if _, err := st0.Write([]byte{StatusOK}); err != nil {
				return
			}
			// Accept Stream 1 and reset it with RESET_STREAM while keeping QUIC conn alive.
			st1, err := sc.AcceptStream(srvCtx)
			if err != nil {
				return
			}
			_, _ = ReadTCPRequest(st1)
			st1.CancelWrite(42)
			st1.CancelRead(42)
			<-srvCtx.Done()
			_ = sc.CloseWithError(0, "")
		}()

		cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer cpc.Close()
		ctr := &quic.Transport{Conn: cpc}
		defer ctr.Close()

		var sess *Session
		c := NewClient(ClientConfig{
			IdleTimeout:         time.Hour,
			ProbeDelay:          time.Hour,
			HealthCheckInterval: time.Hour,
			Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
				cc, err := ctr.Dial(ctx, spc.LocalAddr(), cliTLS, &quic.Config{
					EnableDatagrams: true,
					MaxIdleTimeout:  30 * time.Second,
				})
				if err != nil {
					return DialResult{}, err
				}
				s, err := DialSession(ctx, cc, hostPub, staticSigners(key))
				if err != nil {
					_ = cc.CloseWithError(0, "")
					return DialResult{}, err
				}
				sess = s
				return DialResult{Session: s, PathKind: "direct"}, nil
			},
		})
		defer c.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := c.Select(ctx, ExitNode{Name: "tokyo"}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		conn, err := c.DialTCPEager(ctx, "93.184.216.34", 443)
		if err != nil {
			t.Fatalf("DialTCPEager: %v", err)
		}
		var buf [16]byte
		_, rerr := conn.Read(buf[:])
		_ = conn.Close()

		var se *quic.StreamError
		if !errors.As(rerr, &se) {
			t.Fatalf("Read err = %v, want *quic.StreamError", rerr)
		}
		if got := c.Status(); got != StatusDirect {
			t.Fatalf("Status = %q, want %q (single-stream reset must not evict live QUIC session)", got, StatusDirect)
		}
		if err := sess.Conn().Context().Err(); err != nil {
			t.Fatalf("underlying QUIC conn unexpectedly closed: %v", err)
		}
	})
}

type mockTimeoutNetErr struct{}

func (mockTimeoutNetErr) Error() string   { return "mock timeout" }
func (mockTimeoutNetErr) Timeout() bool   { return true }
func (mockTimeoutNetErr) Temporary() bool { return true }

func TestErrorClassificationForEviction(t *testing.T) {
	t.Parallel()

	// Deadlines/timeouts are exempted from isSessionFatalError and routed via isDeadlineError.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"context.DeadlineExceeded", context.DeadlineExceeded},
		{"os.ErrDeadlineExceeded", os.ErrDeadlineExceeded},
		{"net.Error timeout", mockTimeoutNetErr{}},
	} {
		if !isDeadlineError(tc.err) {
			t.Errorf("isDeadlineError(%s) = false, want true", tc.name)
		}
		if isSessionFatalError(tc.err) {
			t.Errorf("isSessionFatalError(%s) = true, want false", tc.name)
		}
	}

	// QUIC connection-level idle/handshake timeouts close the transport and MUST remain fatal.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"quic.IdleTimeoutError", &quic.IdleTimeoutError{}},
		{"quic.HandshakeTimeoutError", &quic.HandshakeTimeoutError{}},
	} {
		if isDeadlineError(tc.err) {
			t.Errorf("isDeadlineError(%s) = true, want false", tc.name)
		}
		if !isSessionFatalError(tc.err) {
			t.Errorf("isSessionFatalError(%s) = false, want true", tc.name)
		}
	}

	// Single-stream resets are only non-fatal when the underlying QUIC conn is alive.
	localReset := &quic.StreamError{StreamID: 4, ErrorCode: 0, Remote: false}
	remoteReset := &quic.StreamError{StreamID: 4, ErrorCode: 42, Remote: true}
	for _, err := range []error{localReset, remoteReset} {
		if isSessionFatalErrorForConn(err, true) {
			t.Errorf("isSessionFatalErrorForConn(%v, connAlive=true) = true, want false", err)
		}
		if !isSessionFatalErrorForConn(err, false) {
			t.Errorf("isSessionFatalErrorForConn(%v, connAlive=false) = false, want true", err)
		}
	}
}
