package tun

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
	"golang.org/x/net/dns/dnsmessage"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/x/link"
)

func startTestExitClient(t *testing.T, srv *exit.Server) (*exit.Client, func()) {
	t.Helper()

	hostPub, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "tun-exit-test"},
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
	str := &quic.Transport{Conn: spc}
	ln, err := str.Listen(&tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}, &quic.Config{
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
		for {
			sc, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			wg.Add(1)
			go func(sc *quic.Conn) {
				defer wg.Done()
				st0, err := sc.AcceptStream(ctx)
				if err != nil {
					_ = sc.CloseWithError(0, "")
					return
				}
				srv.ServeConn(ctx, sc, st0, exit.ServeOptions{
					PrefaceTimeout:  5 * time.Second,
					HostPub:         hostPub,
					AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool { return true },
				})
			}(sc)
		}
	}()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctr := &quic.Transport{Conn: cpc}

	client := exit.NewClient(exit.ClientConfig{
		Dial: func(dctx context.Context, _ exit.ExitNode) (exit.DialResult, error) {
			cc, err := ctr.Dial(dctx, spc.LocalAddr(), &tls.Config{
				InsecureSkipVerify:     true,
				NextProtos:             []string{link.DirectALPNExit},
				MinVersion:             tls.VersionTLS13,
				SessionTicketsDisabled: true,
			}, &quic.Config{EnableDatagrams: true})
			if err != nil {
				return exit.DialResult{}, err
			}
			sess, err := exit.DialSession(dctx, cc, hostPub, func(context.Context) ([]ssh.Signer, func(), error) {
				return []ssh.Signer{signer}, func() {}, nil
			})
			if err != nil {
				_ = cc.CloseWithError(0, "")
				return exit.DialResult{}, err
			}
			return exit.DialResult{Session: sess, PathKind: "direct-wan"}, nil
		},
	})
	if _, err := client.Select(ctx, exit.ExitNode{Name: "test-exit"}); err != nil {
		t.Fatalf("client.Select: %v", err)
	}

	cleanup := func() {
		_ = client.Close()
		cancel()
		_ = ln.Close()
		wg.Wait()
		_ = ctr.Close()
		_ = cpc.Close()
		_ = str.Close()
		_ = spc.Close()
	}
	return client, cleanup
}

func extractFirstA(t *testing.T, msg dnsmessage.Message) netip.Addr {
	t.Helper()
	if msg.RCode != dnsmessage.RCodeSuccess || len(msg.Answers) == 0 {
		t.Fatalf("DNS A response: rcode=%v answers=%d", msg.RCode, len(msg.Answers))
	}
	ar, ok := msg.Answers[0].Body.(*dnsmessage.AResource)
	if !ok {
		t.Fatalf("expected AResource, got %T", msg.Answers[0].Body)
	}
	return netip.AddrFrom4(ar.A)
}

func TestTUNFakeIPActionExitEagerPipeliningAndRST(t *testing.T) {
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

	dialStarted := make(chan struct{}, 4)
	releaseDial := make(chan struct{})
	refusedDialStarted := make(chan struct{}, 4)
	releaseRefusedDial := make(chan struct{})
	var failDial atomic.Bool

	srv := &exit.Server{
		LookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		DialTCP: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			if failDial.Load() {
				select {
				case refusedDialStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseRefusedDial:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return nil, errors.New("outbound refused")
			}
			select {
			case dialStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseDial:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echoLn.Addr().String())
		},
	}

	exitClient, stopExit := startTestExitClient(t, srv)
	defer stopExit()

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:   exitClient,
	})

	// 1. Eager handshake + pipelining: client TCP connect completes BEFORE the
	// exit server's outbound DialTCP finishes, and initial bytes pipeline cleanly.
	msg := h.queryDNSUDP(t, "eager.example.com", dnsmessage.TypeA)
	fakeIP := extractFirstA(t, msg)

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer dialCancel()
	conn, err := h.dialTCP(dialCtx, fakeIP, 443)
	if err != nil {
		t.Fatalf("eager Fake-IP dialTCP failed while server DialTCP blocked: %v", err)
	}
	defer conn.Close()

	select {
	case <-dialStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("exit server never received pipelined TCPRequest")
	}

	// Write initial payload + half-close while server is still dialing upstream.
	want := []byte("eager-client-hello-payload")
	if _, err := conn.Write(want); err != nil {
		t.Fatalf("Write pipelined payload: %v", err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	// Now allow server's outbound TCP dial to succeed; client reads echoed bytes.
	close(releaseDial)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("ReadAll after eager pipeline: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("echo = %q, want %q", got, want)
	}

	// 2. Non-OK status (StatusErrDialFailed) on eager Fake-IP flow sends a local
	// TCP RST (NOT a clean EOF) to the client app.
	failDial.Store(true)
	msg2 := h.queryDNSUDP(t, "refused.example.com", dnsmessage.TypeA)
	fakeIP2 := extractFirstA(t, msg2)

	conn2, err := h.dialTCP(dialCtx, fakeIP2, 443)
	if err != nil {
		t.Fatalf("eager dialTCP(refused): %v", err)
	}
	defer conn2.Close()

	select {
	case <-refusedDialStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("exit server never received refused pipelined TCPRequest")
	}

	// Pipeline the initial request before StatusErrDialFailed fires so the
	// Write cannot race with the incoming TCP RST and consume gVisor's
	// one-shot Endpoint.hardError (which would leave the subsequent Read
	// observing io.EOF instead of ECONNRESET).
	if _, err := conn2.Write([]byte("GET / HTTP/1.1\r\n\r\n")); err != nil {
		t.Fatalf("Write pipelined payload before StatusErrDialFailed: %v", err)
	}
	close(releaseRefusedDial)

	_ = conn2.SetReadDeadline(time.Now().Add(3 * time.Second))
	var buf [64]byte
	_, rerr := conn2.Read(buf[:])
	if rerr == nil || errors.Is(rerr, io.EOF) {
		t.Fatalf("Read after StatusErrDialFailed = %v, want non-EOF TCP RST error", rerr)
	}
}

type datagramTooLargeUDPSession struct {
	id         uint16
	maxPayload int
	recvCh     chan struct {
		src     exit.TargetAddr
		payload []byte
	}
	closedCh   chan struct{}
	closeOnce  sync.Once
	closeCount *atomic.Int32
}

func (u *datagramTooLargeUDPSession) ID() uint16 { return u.id }

func (u *datagramTooLargeUDPSession) SendTarget(target exit.TargetAddr, payload []byte) error {
	if len(payload) > u.maxPayload {
		return exit.ErrDatagramTooLarge
	}
	cp := append([]byte(nil), payload...)
	select {
	case u.recvCh <- struct {
		src     exit.TargetAddr
		payload []byte
	}{src: target, payload: cp}:
	case <-u.closedCh:
		return exit.ErrSessionClosed
	}
	return nil
}

func (u *datagramTooLargeUDPSession) Receive(ctx context.Context) (exit.TargetAddr, []byte, error) {
	select {
	case msg := <-u.recvCh:
		return msg.src, msg.payload, nil
	case <-u.closedCh:
		return exit.TargetAddr{}, nil, exit.ErrSessionClosed
	case <-ctx.Done():
		return exit.TargetAddr{}, nil, ctx.Err()
	}
}

func (u *datagramTooLargeUDPSession) Close() error {
	u.closeOnce.Do(func() {
		u.closeCount.Add(1)
		close(u.closedCh)
	})
	return nil
}

type datagramTooLargeExitDialer struct {
	openCount  atomic.Int32
	closeCount atomic.Int32
}

func (d *datagramTooLargeExitDialer) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, errors.New("unused")
}

func (d *datagramTooLargeExitDialer) OpenUDP(context.Context) (exit.ExitUDPSession, error) {
	id := uint16(d.openCount.Add(1))
	return &datagramTooLargeUDPSession{
		id:         id,
		maxPayload: 900,
		recvCh: make(chan struct {
			src     exit.TargetAddr
			payload []byte
		}, 16),
		closedCh:   make(chan struct{}),
		closeCount: &d.closeCount,
	}, nil
}

func TestTUNExitUDPSurvivesDatagramTooLarge(t *testing.T) {
	t.Parallel()

	mockExit := &datagramTooLargeExitDialer{}
	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:   mockExit,
	})

	dst := netip.MustParseAddr("93.184.216.34")
	conn, err := h.dialUDP(dst, 443)
	if err != nil {
		t.Fatalf("dialUDP: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	buf := make([]byte, 2048)

	// 1. Small packet establishes the exit UDP session and echoes.
	if _, err := conn.Write([]byte("before-oversize")); err != nil {
		t.Fatalf("Write #1: %v", err)
	}
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("Read #1: %v", err)
	}
	if string(buf[:n]) != "before-oversize" {
		t.Fatalf("echo #1 = %q, want before-oversize", buf[:n])
	}

	// 2. Oversized packet triggers exit.ErrDatagramTooLarge (dropped silently).
	oversized := bytes.Repeat([]byte("O"), 1200)
	if _, err := conn.Write(oversized); err != nil {
		t.Fatalf("Write oversize: %v", err)
	}

	// 3. Subsequent normal packet must succeed on the SAME exit UDP session
	// without tearing down or reopening it.
	if _, err := conn.Write([]byte("after-oversize")); err != nil {
		t.Fatalf("Write #2: %v", err)
	}
	n, err = conn.Read(buf)
	if err != nil {
		t.Fatalf("Read #2 after ErrDatagramTooLarge: %v", err)
	}
	if string(buf[:n]) != "after-oversize" {
		t.Fatalf("echo #2 = %q, want after-oversize", buf[:n])
	}

	if got := mockExit.openCount.Load(); got != 1 {
		t.Fatalf("OpenUDP count = %d, want 1 (session must not tear down)", got)
	}
	if got := mockExit.closeCount.Load(); got != 0 {
		t.Fatalf("Close count = %d, want 0 (session must stay alive)", got)
	}
}
