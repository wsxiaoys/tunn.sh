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

	t.Run("pre_auth_stream_refused", func(t *testing.T) {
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

		// Open Stream 0 and send hello, read challenge, but do NOT finish auth.
		st0, err := cc.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st0.Write([]byte{ProtoVersion, HelloFlagNone}); err != nil {
			t.Fatal(err)
		}
		var chal [2 + AuthNonceLen]byte
		if _, err := io.ReadFull(st0, chal[:]); err != nil {
			t.Fatal(err)
		}

		// Open Stream 1 BEFORE Stream 0 auth completes — node must refuse & close conn.
		st1, err := cc.OpenStreamSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := EncodeTCPRequest("93.184.216.34", 80)
		_, _ = st1.Write(req)

		select {
		case <-cc.Context().Done():
		case <-time.After(2 * time.Second):
			t.Fatal("connection was not closed when Stream 1 opened before Stream 0 auth")
		}
	})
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
