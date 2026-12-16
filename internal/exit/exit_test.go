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
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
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
		NextProtos:             []string{proto.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	cliTLS := &tls.Config{
		InsecureSkipVerify:     true,
		NextProtos:             []string{proto.DirectALPNExit},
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
	var authSuccessCalled bool
	srv := &Server{
		DialTCP: func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
			// Guard has already validated ap as public; redirect to our local echo server.
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echoLn.Addr().String())
		},
	}

	cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			Enabled:        true,
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func(pubKeyWire []byte, fp string, conn *quic.Conn, onRevoke func()) bool {
				if !bytes.Equal(pubKeyWire, goodWire) || fp != goodFP {
					return false
				}
				reg.Register(fp, conn, onRevoke)
				return true
			},
			Unregister:    reg.Unregister,
			OnAuthSuccess: func() { authSuccessCalled = true },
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
	if !authSuccessCalled {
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
	case <-cc.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("client QUIC conn did not close after revocation")
	}
}

func TestStream0AuthFailures(t *testing.T) {
	t.Parallel()

	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		key := newTestSigner(t)
		cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{Enabled: false, PrefaceTimeout: 5 * time.Second}
		})
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := DialSession(ctx, cc, hostPub, staticSigners(key))
		if !errors.Is(err, ErrExitDisabled) {
			t.Fatalf("DialSession(disabled) = %v, want ErrExitDisabled", err)
		}
	})

	t.Run("unauthorized_key", func(t *testing.T) {
		t.Parallel()
		key := newTestSigner(t)
		cc, hostPub, cleanup := testQUICPair(t, &Server{}, func(ed25519.PublicKey) ServeOptions {
			return ServeOptions{
				Enabled:        true,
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
				Enabled:        true,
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
