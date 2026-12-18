package dial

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
)

func startFakeExitListener(t *testing.T, wantToken string) (ed25519.PublicKey, *net.UDPAddr, func()) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "fake-exit"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	exitTLS := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{link.DirectALPNExit},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			tok, _, ok := link.ParseDirectSNI(hello.ServerName)
			if !ok || (wantToken != "" && tok != wantToken) {
				return nil, errors.New("bad token")
			}
			return exitTLS, nil
		},
	}

	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.Listen(tlsConf, &quic.Config{EnableDatagrams: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			c, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go func(c *quic.Conn) {
				<-ctx.Done()
				_ = c.CloseWithError(0, "")
			}(c)
		}
	}()
	return pub, pc.LocalAddr().(*net.UDPAddr), func() {
		cancel()
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
	}
}

type noRelayTransport struct {
	*stubRelayTransport
	dialRelayCalled atomic.Bool
}

func newNoRelayTransport() *noRelayTransport {
	n := &noRelayTransport{}
	n.stubRelayTransport = &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return nil, errors.New("unused")
		},
		RelayFn: func(context.Context, link.RelayReq) (link.RelayResp, error) {
			return link.RelayResp{OK: false, Code: link.ErrCodeNoRelay}, nil
		},
		DialRelayFn: func(context.Context) (duplex, error) {
			n.dialRelayCalled.Store(true)
			return nil, errors.New("central relay must never be called for exit")
		},
	}
	return n
}

func TestQUICConfigEnableDatagrams(t *testing.T) {
	t.Parallel()
	if !quicConfig().EnableDatagrams {
		t.Error("quicConfig().EnableDatagrams = false, want true")
	}
	if !relayQUICConfig().EnableDatagrams {
		t.Error("relayQUICConfig().EnableDatagrams = false, want true")
	}
}

func TestDialExitQUICDirect(t *testing.T) {
	t.Parallel()
	const tok = "exit-direct-tok-1234567890"
	pub, addr, cleanup := startFakeExitListener(t, tok)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:         "node.tunn",
		RelayTransport: newNoRelayTransport(),
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				hostPub: pub,
				token:   tok,
				cands:   []link.Candidate{{Type: "host", Host: addr.IP.String(), Port: addr.Port}},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(direct): %v", err)
	}
	defer ec.Close()

	if ec.PathKind != "direct" {
		t.Errorf("PathKind = %q, want direct", ec.PathKind)
	}
	if got := ec.Conn.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPNExit {
		t.Errorf("NegotiatedProtocol = %q, want %q", got, link.DirectALPNExit)
	}
	if err := ec.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	// Idempotent close.
	if err := ec.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestDialExitQUICDirectWAN(t *testing.T) {
	t.Parallel()
	const tok = "exit-direct-wan-tok-12345"

	// Local TCP echo server to verify end-to-end TCP echo over direct-wan.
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

	_, callerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	callerSigner, err := ssh.NewSignerFromKey(callerPriv)
	if err != nil {
		t.Fatal(err)
	}
	callerWire := callerSigner.PublicKey().Marshal()
	callerFP := ssh.FingerprintSHA256(callerSigner.PublicKey())

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "wan-exit"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	exitTLS := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{link.DirectALPNExit},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			gotTok, _, ok := link.ParseDirectSNI(hello.ServerName)
			if !ok || gotTok != tok {
				return nil, errors.New("bad token")
			}
			return exitTLS, nil
		},
	}

	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	tr := &quic.Transport{Conn: pc}
	defer tr.Close()
	ln, err := tr.Listen(tlsConf, &quic.Config{
		MaxIncomingStreams: 513,
		EnableDatagrams:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srvCtx, cancelSrv := context.WithCancel(context.Background())
	defer cancelSrv()
	exitSrv := &exit.Server{
		DialTCP: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echoLn.Addr().String())
		},
	}
	go func() {
		for {
			sc, err := ln.Accept(srvCtx)
			if err != nil {
				return
			}
			go func(sc *quic.Conn) {
				st0, err := sc.AcceptStream(srvCtx)
				if err != nil {
					_ = sc.CloseWithError(0, "")
					return
				}
				exitSrv.ServeConn(srvCtx, sc, st0, exit.ServeOptions{
					PrefaceTimeout: 5 * time.Second,
					HostPub:        pub,
					AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
						return bytes.Equal(pubKeyWire, callerWire) && fp == callerFP
					},
				})
			}(sc)
		}
	}()

	addr := pc.LocalAddr().(*net.UDPAddr)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:         "wan-node.tunn",
		HeadStart:      10 * time.Millisecond,
		WanWindow:      2 * time.Second,
		RelayTransport: newNoRelayTransport(),
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				hostPub: pub,
				token:   tok,
				wan:     true,
				cands:   []link.Candidate{{Type: "srflx", Host: addr.IP.String(), Port: addr.Port}},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(direct-wan): %v", err)
	}
	defer ec.Close()

	if ec.PathKind != "direct-wan" {
		t.Errorf("PathKind = %q, want direct-wan", ec.PathKind)
	}
	if got := ec.Conn.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPNExit {
		t.Errorf("NegotiatedProtocol = %q, want %q", got, link.DirectALPNExit)
	}

	signers := func(context.Context) ([]ssh.Signer, func(), error) {
		return []ssh.Signer{callerSigner}, func() {}, nil
	}
	sess, err := exit.DialSession(ctx, ec.Conn, nil, signers)
	if err != nil {
		t.Fatalf("DialSession(direct-wan): %v", err)
	}
	defer sess.Close()

	c, err := sess.DialTCP(ctx, "93.184.216.34", 80)
	if err != nil {
		t.Fatalf("DialTCP(direct-wan): %v", err)
	}
	msg := []byte("hello over direct-wan exit")
	if _, err := c.Write(msg); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
	_ = c.Close()
}

func TestDialExitQUICNoCentralRelayFallback(t *testing.T) {
	t.Parallel()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rt := newNoRelayTransport()

	// Bind and immediately close a UDP port so probes fail cleanly with no listener.
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	deadPort := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	_, err = DialExitQUIC(ctx, Config{
		Target:          "unreachable.tunn",
		HeadStart:       50 * time.Millisecond,
		WanWindow:       50 * time.Millisecond,
		PeerRelayWindow: 50 * time.Millisecond,
		RelayTransport:  rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				hostPub: pub,
				token:   "unreachable-tok-1234",
				cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: deadPort}},
			}, nil
		},
	})
	if err == nil {
		t.Fatal("DialExitQUIC succeeded on unreachable target, want error")
	}
	if rt.dialRelayCalled.Load() {
		t.Fatal("DialExitQUIC invoked central TCP DialRelay fallback!")
	}
}
