package exit

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/x/link"
)

func testQUICPair(t *testing.T, srv *Server, optsFn func(hostPub ed25519.PublicKey) ServeOptions) (*quic.Conn, ed25519.PublicKey, func()) {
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
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: hostPriv}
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
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc, err := ln.Accept(ctx)
		if err != nil {
			return
		}
		st0, err := sc.AcceptStream(ctx)
		if err != nil {
			_ = sc.CloseWithError(0, "")
			return
		}
		opts := optsFn(hostPub)
		opts.HostPub = hostPub
		srv.ServeConn(ctx, sc, st0, opts)
	}()

	cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctr := &quic.Transport{Conn: cpc}
	dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
	defer dcancel()
	cc, err := ctr.Dial(dctx, spc.LocalAddr(), cliTLS, &quic.Config{EnableDatagrams: true})
	if err != nil {
		t.Fatal(err)
	}

	cleanup := func() {
		_ = cc.CloseWithError(0, "")
		cancel()
		_ = ln.Close()
		wg.Wait()
		_ = ctr.Close()
		_ = cpc.Close()
		_ = str.Close()
		_ = spc.Close()
	}
	return cc, hostPub, cleanup
}

func newTestSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func staticSigners(signers ...ssh.Signer) SignerSource {
	return func(context.Context) ([]ssh.Signer, func(), error) {
		return signers, func() {}, nil
	}
}

func TestStream0AuthAndTCPEcho(t *testing.T) {
	t.Parallel()

	// Start a local echo server that supports half-close (echoes until client EOF, then closes).
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()

	wrongKey := newTestSigner(t)
	goodKey := newTestSigner(t)
	goodWire := goodKey.PublicKey().Marshal()
	goodFP := ssh.FingerprintSHA256(goodKey.PublicKey())

	reg := NewRegistry()
	var authSuccessCalled atomic.Bool
	srv := &Server{
		DialTCP: func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			// Guard has already validated ap as public; redirect to our local echo server.
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echoLn.Addr().String())
		},
	}

	cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func(pubKeyWire []byte, fp string, conn *quic.Conn, onRevoke func()) bool {
				if !bytes.Equal(pubKeyWire, goodWire) || fp != goodFP {
					return false
				}
				reg.Register(fp, conn, onRevoke)
				return true
			},
			Unregister:    reg.Unregister,
			OnAuthSuccess: func() { authSuccessCalled.Store(true) },
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Present wrongKey first, goodKey second (multi-key proof list).
	sess, err := DialSession(ctx, cc, hostPub, staticSigners(wrongKey, goodKey))
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()
	if !authSuccessCalled.Load() {
		t.Error("OnAuthSuccess was not called")
	}

	// Disallowed addresses must be rejected by the real guard BEFORE DialTCP.
	for _, bad := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "198.18.0.1", "224.0.0.1"} {
		if _, err := sess.DialTCP(ctx, bad, 80); !errors.Is(err, ErrAddrNotAllowed) {
			t.Errorf("DialTCP(%s) = %v, want ErrAddrNotAllowed", bad, err)
		}
	}

	// Allowed public IP passes guard and reaches our echo server with half-close.
	c, err := sess.DialTCP(ctx, "93.184.216.34", 80)
	if err != nil {
		t.Fatalf("DialTCP(93.184.216.34): %v", err)
	}
	payload := []byte("hello exit tcp half-close")
	if _, err := c.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if cw, ok := c.(closeWriter); ok {
		if err := cw.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}
	} else {
		t.Fatal("returned net.Conn does not implement CloseWrite")
	}
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("echo = %q, want %q", got, payload)
	}
	_ = c.Close()

	// Revocation mid-session closes the connection and delivers NoticeRevoked.
	if closed := reg.CloseByOwner(goodFP); closed != 1 {
		t.Fatalf("CloseByOwner = %d, want 1", closed)
	}
	select {
	case code, ok := <-sess.Notices():
		if !ok || code != NoticeRevoked {
			t.Fatalf("Notices() = (0x%02x, %v), want (NoticeRevoked, true)", code, ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive NoticeRevoked after revocation")
	}
	select {
	case <-cc.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("client QUIC conn did not close after revocation")
	}
}

func TestStream0AuthFailures(t *testing.T) {
	t.Parallel()

	t.Run("unauthorized_key", func(t *testing.T) {
		t.Parallel()
		key := newTestSigner(t)
		cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{
				PrefaceTimeout: 5 * time.Second,
				AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
					return false
				},
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := DialSession(ctx, cc, hostPub, staticSigners(key))
		if !errors.Is(err, ErrAuth) {
			t.Fatalf("DialSession(unauthorized) = %v, want ErrAuth", err)
		}
	})

	t.Run("unsupported_version", func(t *testing.T) {
		t.Parallel()
		cc, _, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{
				PrefaceTimeout: 5 * time.Second,
				AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
					return true
				},
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		st0, err := cc.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st0.Write([]byte{0x99, HelloFlagNone}); err != nil {
			t.Fatal(err)
		}
		var status [1]byte
		if _, err := io.ReadFull(st0, status[:]); err != nil {
			t.Fatalf("read status: %v", err)
		}
		if status[0] != StatusErrUnsupported {
			t.Fatalf("status = 0x%02x, want StatusErrUnsupported", status[0])
		}
	})

	t.Run("concurrent_stream1_waits_for_stream0_auth", func(t *testing.T) {
		t.Parallel()
		echoLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer echoLn.Close()
		go func() {
			for {
				c, err := echoLn.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_, _ = io.Copy(c, c)
				}(c)
			}
		}()

		key := newTestSigner(t)
		srv := &Server{
			DialTCP: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", echoLn.Addr().String())
			},
		}
		cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{
				PrefaceTimeout: 5 * time.Second,
				AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
					return true
				},
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Open Stream 0 and write header only (auth not complete yet).
		st0, err := cc.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st0.Write([]byte{ProtoVersion, HelloFlagNone}); err != nil {
			t.Fatal(err)
		}

		// Concurrently open Stream 1 and pipeline TCPRequest + payload BEFORE
		// Stream 0 auth completes — server must NOT kill the connection.
		st1, err := cc.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		req, err := EncodeTCPRequest("93.184.216.34", 80)
		if err != nil {
			t.Fatal(err)
		}
		pipelined := []byte("hello-concurrent-stream1")
		if _, err := st1.Write(append(req, pipelined...)); err != nil {
			t.Fatal(err)
		}
		_ = st1.Close()

		// Now complete Stream 0 EKM auth proofs.
		chal, err := ExportAuthChallenge(cc.ConnectionState().TLS)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := key.Sign(rand.Reader, BuildAuthPayload(hostPub, chal))
		if err != nil {
			t.Fatal(err)
		}
		if err := writeAuthProofs(st0, []authProof{{
			PubKey: key.PublicKey().Marshal(),
			Sig:    ssh.Marshal(sig),
		}}); err != nil {
			t.Fatal(err)
		}
		var s0Status [1]byte
		if _, err := io.ReadFull(st0, s0Status[:]); err != nil {
			t.Fatalf("read stream 0 status: %v", err)
		}
		if s0Status[0] != StatusOK {
			t.Fatalf("stream 0 status = 0x%02x, want StatusOK", s0Status[0])
		}

		// Stream 1 should now proceed and echo the pipelined payload.
		var s1Status [1]byte
		if _, err := io.ReadFull(st1, s1Status[:]); err != nil {
			t.Fatalf("read stream 1 status: %v", err)
		}
		if s1Status[0] != StatusOK {
			t.Fatalf("stream 1 status = 0x%02x, want StatusOK", s1Status[0])
		}
		got, err := io.ReadAll(st1)
		if err != nil {
			t.Fatalf("read stream 1 echo: %v", err)
		}
		if !bytes.Equal(got, pipelined) {
			t.Fatalf("stream 1 echo = %q, want %q", got, pipelined)
		}
	})

	t.Run("pre_auth_stream1_never_served_on_timeout", func(t *testing.T) {
		t.Parallel()
		var dialCalls atomic.Int32
		srv := &Server{
			DialTCP: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
				dialCalls.Add(1)
				return nil, errors.New("should not dial")
			},
		}
		cc, _, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{
				PrefaceTimeout: 150 * time.Millisecond,
				AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
					return true
				},
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		st0, err := cc.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Write header only and never send auth proofs.
		if _, err := st0.Write([]byte{ProtoVersion, HelloFlagNone}); err != nil {
			t.Fatal(err)
		}
		st1, err := cc.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := EncodeTCPRequest("93.184.216.34", 80)
		_, _ = st1.Write(req)

		select {
		case <-cc.Context().Done():
		case <-time.After(2 * time.Second):
			t.Fatal("connection was not closed after PrefaceTimeout without auth")
		}
		if dialCalls.Load() != 0 {
			t.Fatalf("DialTCP called %d times before auth, want 0", dialCalls.Load())
		}
	})
}

func TestDialTCPEagerPipeliningAndNonOKStatus(t *testing.T) {
	t.Parallel()

	t.Run("pipelines_initial_bytes_before_status_ok", func(t *testing.T) {
		t.Parallel()
		echoLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer echoLn.Close()
		go func() {
			for {
				c, err := echoLn.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_, _ = io.Copy(c, c)
				}(c)
			}
		}()

		dialStarted := make(chan struct{})
		releaseDial := make(chan struct{})
		srv := &Server{
			DialTCP: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
				close(dialStarted)
				select {
				case <-releaseDial:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				var d net.Dialer
				return d.DialContext(ctx, "tcp", echoLn.Addr().String())
			},
		}

		cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{
				PrefaceTimeout:  5 * time.Second,
				AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool { return true },
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sess, err := DialSession(ctx, cc, hostPub, staticSigners(newTestSigner(t)))
		if err != nil {
			t.Fatalf("DialSession: %v", err)
		}
		defer sess.Close()

		// DialTCPEager must return immediately while server's DialTCP is still blocked.
		c, err := sess.DialTCPEager(ctx, "93.184.216.34", 443)
		if err != nil {
			t.Fatalf("DialTCPEager: %v", err)
		}
		defer c.Close()

		select {
		case <-dialStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("server never started DialTCP")
		}

		// Pipeline initial bytes + half-close while server is STILL dialing.
		payload := []byte("pipelined-tls-client-hello")
		if _, err := c.Write(payload); err != nil {
			t.Fatalf("Write pipelined payload: %v", err)
		}
		if cw, ok := c.(closeWriter); ok {
			_ = cw.CloseWrite()
		}

		// Release server dial; first Read consumes StatusOK and receives echo.
		close(releaseDial)
		got, err := io.ReadAll(c)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("echo = %q, want %q", got, payload)
		}
	})

	t.Run("non_ok_status_surfaces_on_first_read", func(t *testing.T) {
		t.Parallel()
		srv := &Server{
			DialTCP: func(context.Context, netip.AddrPort) (net.Conn, error) {
				return nil, errors.New("connection refused")
			},
		}
		cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{
				PrefaceTimeout:  5 * time.Second,
				AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool { return true },
			}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sess, err := DialSession(ctx, cc, hostPub, staticSigners(newTestSigner(t)))
		if err != nil {
			t.Fatalf("DialSession: %v", err)
		}
		defer sess.Close()

		c, err := sess.DialTCPEager(ctx, "93.184.216.34", 443)
		if err != nil {
			t.Fatalf("DialTCPEager: %v", err)
		}
		defer c.Close()

		var buf [64]byte
		if _, err := c.Read(buf[:]); !errors.Is(err, ErrDialFailed) {
			t.Fatalf("first Read err = %v, want ErrDialFailed", err)
		}
		// Blocked address returns ErrAddrNotAllowed lazily on first Read.
		c2, err := sess.DialTCPEager(ctx, "127.0.0.1", 80)
		if err != nil {
			t.Fatalf("DialTCPEager(loopback): %v", err)
		}
		defer c2.Close()
		if _, err := c2.Read(buf[:]); !errors.Is(err, ErrAddrNotAllowed) {
			t.Fatalf("first Read(loopback) err = %v, want ErrAddrNotAllowed", err)
		}
	})
}

func TestDialAllowedTCPHappyEyeballs(t *testing.T) {
	t.Parallel()

	v6a := netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946")
	v6b := netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1947")
	v4a := netip.MustParseAddr("93.184.216.34")
	v4b := netip.MustParseAddr("93.184.216.35")

	t.Run("interleave_and_guard_filter", func(t *testing.T) {
		t.Parallel()
		got := interleaveAllowedIPs([]netip.Addr{
			netip.MustParseAddr("127.0.0.1"),
			v6a, v6b,
			netip.MustParseAddr("::1"),
			v4a, v4b, v6a,
		})
		want := []netip.Addr{v6a, v4a, v6b, v4b}
		if len(got) != len(want) {
			t.Fatalf("interleaveAllowedIPs = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("interleaveAllowedIPs[%d] = %v, want %v (full=%v)", i, got[i], want[i], got)
			}
		}
	})

	t.Run("ipv6_blackhole_falls_back_to_ipv4_under_350ms_and_cancels_loser", func(t *testing.T) {
		t.Parallel()
		var (
			mu         sync.Mutex
			dialOrder  []netip.Addr
			v6Canceled = make(chan struct{})
			cancelOnce sync.Once
		)
		srv := &Server{
			DialTCP: func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
				mu.Lock()
				dialOrder = append(dialOrder, ap.Addr())
				mu.Unlock()
				if ap.Addr().Is6() {
					<-ctx.Done()
					cancelOnce.Do(func() { close(v6Canceled) })
					return nil, ctx.Err()
				}
				c1, c2 := net.Pipe()
				_ = c2.Close()
				return c1, nil
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		start := time.Now()
		conn, err := srv.dialAllowedTCP(ctx, []netip.Addr{v6a, v6b, v4a}, 443)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("dialAllowedTCP: %v", err)
		}
		_ = conn.Close()

		if elapsed > 350*time.Millisecond {
			t.Fatalf("dialAllowedTCP took %v, want <= 350ms", elapsed)
		}
		if elapsed < 200*time.Millisecond {
			t.Fatalf("dialAllowedTCP took %v, expected ~250ms RFC 8305 stagger before IPv4", elapsed)
		}
		select {
		case <-v6Canceled:
		case <-time.After(time.Second):
			t.Fatal("losing IPv6 dial context was not canceled after IPv4 won")
		}
		mu.Lock()
		gotOrder := append([]netip.Addr(nil), dialOrder...)
		mu.Unlock()
		if len(gotOrder) != 2 || gotOrder[0] != v6a || gotOrder[1] != v4a {
			t.Fatalf("dial order = %v, want [%v %v] (interleaved v6 then v4)", gotOrder, v6a, v4a)
		}
	})

	t.Run("fast_advance_on_immediate_error", func(t *testing.T) {
		t.Parallel()
		srv := &Server{
			DialTCP: func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
				if ap.Addr().Is6() {
					return nil, errors.New("network is unreachable")
				}
				c1, c2 := net.Pipe()
				_ = c2.Close()
				return c1, nil
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		start := time.Now()
		conn, err := srv.dialAllowedTCP(ctx, []netip.Addr{v6a, v4a}, 443)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("dialAllowedTCP: %v", err)
		}
		_ = conn.Close()
		if elapsed > 100*time.Millisecond {
			t.Fatalf("fast-advance took %v, want < 100ms", elapsed)
		}
	})

	t.Run("late_winning_socket_is_closed", func(t *testing.T) {
		t.Parallel()
		lateClosed := make(chan struct{})
		releaseLate := make(chan struct{})
		srv := &Server{
			HappyEyeballsDelay: 20 * time.Millisecond,
			DialTCP: func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
				if ap.Addr() == v6a {
					<-releaseLate
					c1, c2 := net.Pipe()
					_ = c2.Close()
					return &closeNotifyConn{Conn: c1, onClose: func() { close(lateClosed) }}, nil
				}
				c1, c2 := net.Pipe()
				_ = c2.Close()
				return c1, nil
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		conn, err := srv.dialAllowedTCP(ctx, []netip.Addr{v6a, v4a}, 443)
		if err != nil {
			t.Fatalf("dialAllowedTCP: %v", err)
		}
		_ = conn.Close()
		close(releaseLate)

		select {
		case <-lateClosed:
		case <-time.After(time.Second):
			t.Fatal("late-winning losing socket was not closed")
		}
	})
}

type closeNotifyConn struct {
	net.Conn
	once    sync.Once
	onClose func()
}

func (c *closeNotifyConn) Close() error {
	c.once.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return c.Conn.Close()
}

func TestMaxTCPStreamsCap(t *testing.T) {
	t.Parallel()

	// Local TCP listener that holds each connection open until client EOF.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(io.Discard, c)
			}(c)
		}
	}()

	key := newTestSigner(t)
	srv := &Server{
		MaxStreams: 2,
		DialTCP: func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", ln.Addr().String())
		},
	}

	cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
				return true
			},
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := DialSession(ctx, cc, hostPub, staticSigners(key))
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()

	c1, err := sess.DialTCP(ctx, "93.184.216.34", 80)
	if err != nil {
		t.Fatalf("DialTCP #1: %v", err)
	}
	defer c1.Close()

	c2, err := sess.DialTCP(ctx, "93.184.216.34", 80)
	if err != nil {
		t.Fatalf("DialTCP #2: %v", err)
	}
	defer c2.Close()

	// 3rd concurrent stream exceeds MaxStreams=2 and must return ErrTooManyStreams.
	if c3, err := sess.DialTCP(ctx, "93.184.216.34", 80); !errors.Is(err, ErrTooManyStreams) {
		if c3 != nil {
			_ = c3.Close()
		}
		t.Fatalf("DialTCP #3 = %v, want ErrTooManyStreams", err)
	}

	// Closing one active stream frees a slot for a new DialTCP.
	_ = c1.Close()
	eventually(t, 2*time.Second, "DialTCP succeeds after closing c1", func() bool {
		c4, err := sess.DialTCP(ctx, "93.184.216.34", 80)
		if err == nil {
			_ = c4.Close()
			return true
		}
		if !errors.Is(err, ErrTooManyStreams) {
			t.Fatalf("DialTCP after closing c1: %v", err)
		}
		return false
	})
}

func TestStream0AuthNonEd25519Keys(t *testing.T) {
	t.Parallel()

	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecdsaSigner, err := ssh.NewSignerFromKey(ecdsaKey)
	if err != nil {
		t.Fatal(err)
	}

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaSigner, err := ssh.NewSignerFromKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		signer ssh.Signer
	}{
		{name: "ecdsa_p256", signer: ecdsaSigner},
		{name: "rsa_2048", signer: rsaSigner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wantWire := tc.signer.PublicKey().Marshal()
			wantFP := ssh.FingerprintSHA256(tc.signer.PublicKey())

			cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
				return ServeOptions{
					PrefaceTimeout: 5 * time.Second,
					AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
						return bytes.Equal(pubKeyWire, wantWire) && fp == wantFP
					},
				}
			})
			defer cleanup()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			sess, err := DialSession(ctx, cc, hostPub, staticSigners(tc.signer))
			if err != nil {
				t.Fatalf("DialSession(%s): %v", tc.name, err)
			}
			_ = sess.Close()
		})
	}
}

func TestCtxCancelWithoutDeadline(t *testing.T) {
	t.Parallel()

	t.Run("DialSession", func(t *testing.T) {
		t.Parallel()
		hostPub, hostPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
		tmpl := &x509.Certificate{
			SerialNumber: serial,
			Subject:      pkix.Name{CommonName: "stalled-exit"},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, hostPub, hostPriv)
		if err != nil {
			t.Fatal(err)
		}
		cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: hostPriv}
		spc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer spc.Close()
		str := &quic.Transport{Conn: spc}
		defer str.Close()
		ln, err := str.Listen(&tls.Config{
			Certificates:           []tls.Certificate{cert},
			NextProtos:             []string{link.DirectALPNExit},
			MinVersion:             tls.VersionTLS13,
			SessionTicketsDisabled: true,
		}, &quic.Config{EnableDatagrams: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		srvCtx, cancelSrv := context.WithCancel(context.Background())
		defer cancelSrv()
		helloRead := make(chan struct{})
		go func() {
			sc, err := ln.Accept(srvCtx)
			if err != nil {
				return
			}
			st0, err := sc.AcceptStream(srvCtx)
			if err != nil {
				return
			}
			// Read hello and stall without replying.
			var hello [2]byte
			_, _ = io.ReadFull(st0, hello[:])
			close(helloRead)
			<-srvCtx.Done()
		}()

		cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer cpc.Close()
		ctr := &quic.Transport{Conn: cpc}
		defer ctr.Close()

		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		cc, err := ctr.Dial(dctx, spc.LocalAddr(), &tls.Config{
			InsecureSkipVerify:     true,
			NextProtos:             []string{link.DirectALPNExit},
			MinVersion:             tls.VersionTLS13,
			SessionTicketsDisabled: true,
		}, &quic.Config{EnableDatagrams: true})
		if err != nil {
			t.Fatal(err)
		}
		defer cc.CloseWithError(0, "")

		// Cancelable context WITHOUT a deadline; cancel once the server has
		// received the client hello and is stalling on the reply.
		reqCtx, reqCancel := context.WithCancel(context.Background())
		defer reqCancel()

		errCh := make(chan error, 1)
		go func() {
			_, err := DialSession(reqCtx, cc, hostPub, staticSigners(newTestSigner(t)))
			errCh <- err
		}()
		select {
		case <-helloRead:
			reqCancel()
		case <-time.After(2 * time.Second):
			t.Fatal("server never received DialSession hello")
		}
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("DialSession = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DialSession did not abort on context cancellation without deadline")
		}
	})

	t.Run("DialTCP", func(t *testing.T) {
		t.Parallel()
		key := newTestSigner(t)
		dialEntered := make(chan struct{})
		srv := &Server{
			DialTCP: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
				close(dialEntered)
				// Stall until server context ends.
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{
				PrefaceTimeout: 5 * time.Second,
				AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
					return true
				},
			}
		})
		defer cleanup()

		authCtx, authCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer authCancel()
		sess, err := DialSession(authCtx, cc, hostPub, staticSigners(key))
		if err != nil {
			t.Fatalf("DialSession: %v", err)
		}
		defer sess.Close()

		// Cancelable context WITHOUT a deadline; cancel once the server's
		// DialTCP handler is blocked.
		dialCtx, dialCancel := context.WithCancel(context.Background())
		defer dialCancel()

		errCh := make(chan error, 1)
		go func() {
			_, err := sess.DialTCP(dialCtx, "93.184.216.34", 80)
			errCh <- err
		}()
		select {
		case <-dialEntered:
			dialCancel()
		case <-time.After(2 * time.Second):
			t.Fatal("server DialTCP was never entered")
		}
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("DialTCP = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DialTCP did not abort on context cancellation without deadline")
		}
	})
}

func TestDialSessionAuthHandshakeBoundedOnUnboundedContext(t *testing.T) {
	prev := dialSessionAuthTimeout
	dialSessionAuthTimeout = 120 * time.Millisecond
	t.Cleanup(func() { dialSessionAuthTimeout = prev })

	key := newTestSigner(t)
	done := make(chan struct{})
	// Server stalls during auth handshake (simulates blackhole right after QUIC handshake).
	cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
				<-done
				return false
			},
		}
	})
	defer cleanup()
	defer close(done)

	start := time.Now()
	_, err := DialSession(context.Background(), cc, hostPub, staticSigners(key))
	elapsed := time.Since(start)
	var ne net.Error
	if !errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("DialSession err = %v, want timeout / context.DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("DialSession took %s, want fast bounded auth timeout", elapsed)
	}
}

func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-deadline.C:
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		}
	}
}
