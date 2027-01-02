package exit

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/x/link"
)

// ── Clock & sync helpers ────────────────────────────────────────────────────

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(at time.Time) *testClock { return &testClock{now: at} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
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

func recvWithin[T any](t *testing.T, ch <-chan T, timeout time.Duration, desc string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		var zero T
		t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		return zero
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, timeout time.Duration, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for %s", timeout, desc)
	}
}

// ── Keys, QUIC pairs & local TCP servers ────────────────────────────────────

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

func testQUICTLSConfigs(t *testing.T) (*tls.Config, *tls.Config, ed25519.PublicKey) {
	t.Helper()
	cert, hostPub := selfSignedEd25519Cert(t)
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
	return srvTLS, cliTLS, hostPub
}

// testQUICRawPair establishes a loopback QUIC pair and hands the accepted
// server *quic.Conn to onConn in a tracked goroutine.
func testQUICRawPair(t *testing.T, onConn func(ctx context.Context, sc *quic.Conn, hostPub ed25519.PublicKey)) (*quic.Conn, ed25519.PublicKey, func()) {
	t.Helper()
	srvTLS, cliTLS, hostPub := testQUICTLSConfigs(t)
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
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc, err := ln.Accept(ctx)
		if err != nil {
			return
		}
		onConn(ctx, sc, hostPub)
	}()

	cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctr := &quic.Transport{Conn: cpc}
	dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
	defer dcancel()
	cc, err := ctr.Dial(dctx, spc.LocalAddr(), cliTLS, &quic.Config{
		EnableDatagrams: true,
		MaxIdleTimeout:  30 * time.Second,
	})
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

func testQUICPair(t *testing.T, srv *Server, optsFn func(hostPub ed25519.PublicKey) ServeOptions) (*quic.Conn, ed25519.PublicKey, func()) {
	t.Helper()
	return testQUICRawPair(t, func(ctx context.Context, sc *quic.Conn, hostPub ed25519.PublicKey) {
		st0, err := sc.AcceptStream(ctx)
		if err != nil {
			_ = sc.CloseWithError(0, "")
			return
		}
		opts := optsFn(hostPub)
		opts.HostPub = hostPub
		srv.ServeConn(ctx, sc, st0, opts)
	})
}

func allowAllServeOpts(ed25519.PublicKey) ServeOptions {
	return ServeOptions{
		PrefaceTimeout:  5 * time.Second,
		AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool { return true },
	}
}

func allowSingleKeyServeOpts(pub ssh.PublicKey) func(ed25519.PublicKey) ServeOptions {
	wantWire := pub.Marshal()
	wantFP := ssh.FingerprintSHA256(pub)
	return func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
				return bytes.Equal(pubKeyWire, wantWire) && fp == wantFP
			},
		}
	}
}

func dialTestSession(t *testing.T, srv *Server, optsFn ...func(ed25519.PublicKey) ServeOptions) (*Session, func()) {
	t.Helper()
	fn := allowAllServeOpts
	if len(optsFn) > 0 && optsFn[0] != nil {
		fn = optsFn[0]
	}
	cc, hostPub, cleanup := testQUICPair(t, srv, fn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := DialSession(ctx, cc, hostPub, staticSigners(newTestSigner(t)))
	if err != nil {
		cleanup()
		t.Fatalf("DialSession: %v", err)
	}
	return sess, func() {
		_ = sess.Close()
		cleanup()
	}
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

// ── MixedServer & HTTP/SOCKS5 proxy test helpers ────────────────────────────

func startMixedServer(t *testing.T, cfg MixedConfig) (*MixedServer, string) {
	t.Helper()
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:0"
	}
	srv, err := NewMixedServer(cfg)
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	return srv, ln.Addr().String()
}

func startTestMixedServer(t *testing.T, client *Client) (*MixedServer, string) {
	t.Helper()
	return startMixedServer(t, MixedConfig{Client: client})
}

func proxyRawHTTP(t *testing.T, proxyAddr, rawReq, reqMethod string) (*http.Response, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", proxyAddr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write request: %v", err)
	}
	var req *http.Request
	if reqMethod != "" {
		req = &http.Request{Method: reqMethod}
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

func socks5Handshake(t *testing.T, proxyAddr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", proxyAddr, err)
	}
	if _, err := conn.Write([]byte{socks5Ver, 1, socks5MethodNoAuth}); err != nil {
		_ = conn.Close()
		t.Fatalf("write greeting: %v", err)
	}
	var mresp [2]byte
	if _, err := io.ReadFull(conn, mresp[:]); err != nil {
		_ = conn.Close()
		t.Fatalf("read method resp: %v", err)
	}
	if mresp != [2]byte{socks5Ver, socks5MethodNoAuth} {
		_ = conn.Close()
		t.Fatalf("method resp = %x, want 0500", mresp)
	}
	return conn
}

func writeSOCKS5Request(t *testing.T, conn net.Conn, cmd byte, host string, port uint16) {
	t.Helper()
	target, err := TargetAddrFromHostPort(host, port)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("TargetAddrFromHostPort(%q, %d): %v", host, port, err)
	}
	encoded, err := encodeTargetAddr(target)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("encodeTargetAddr(%q, %d): %v", host, port, err)
	}
	req := make([]byte, 0, 3+len(encoded))
	req = append(req, socks5Ver, cmd, 0x00)
	req = append(req, encoded...)
	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		t.Fatalf("write SOCKS5 req (cmd=0x%02x): %v", cmd, err)
	}
}

func socks5Connect(t *testing.T, proxyAddr string, cmd byte, host string, port uint16) (net.Conn, byte) {
	t.Helper()
	conn := socks5Handshake(t, proxyAddr)
	writeSOCKS5Request(t, conn, cmd, host, port)
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		_ = conn.Close()
		t.Fatalf("read reply hdr: %v", err)
	}
	if hdr[0] != socks5Ver {
		_ = conn.Close()
		t.Fatalf("reply ver = 0x%02x, want 0x05", hdr[0])
	}
	switch hdr[3] {
	case AtypIPv4:
		var rest [6]byte
		_, _ = io.ReadFull(conn, rest[:])
	case AtypIPv6:
		var rest [18]byte
		_, _ = io.ReadFull(conn, rest[:])
	case AtypDomain:
		var lb [1]byte
		_, _ = io.ReadFull(conn, lb[:])
		rest := make([]byte, int(lb[0])+2)
		_, _ = io.ReadFull(conn, rest)
	}
	return conn, hdr[1]
}

func socks5UDPAssociate(t *testing.T, proxyAddr string, dstHost string, dstPort uint16) (net.Conn, byte, netip.AddrPort) {
	t.Helper()
	conn := socks5Handshake(t, proxyAddr)
	writeSOCKS5Request(t, conn, socks5CmdUDPAssociate, dstHost, dstPort)
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		_ = conn.Close()
		t.Fatalf("read reply hdr: %v", err)
	}
	if hdr[0] != socks5Ver {
		_ = conn.Close()
		t.Fatalf("reply ver = 0x%02x, want 0x05", hdr[0])
	}
	var bndIP netip.Addr
	switch hdr[3] {
	case AtypIPv4:
		var raw [4]byte
		if _, err := io.ReadFull(conn, raw[:]); err != nil {
			_ = conn.Close()
			t.Fatalf("read bnd ipv4: %v", err)
		}
		bndIP = netip.AddrFrom4(raw)
	case AtypIPv6:
		var raw [16]byte
		if _, err := io.ReadFull(conn, raw[:]); err != nil {
			_ = conn.Close()
			t.Fatalf("read bnd ipv6: %v", err)
		}
		bndIP = netip.AddrFrom16(raw)
	default:
		_ = conn.Close()
		t.Fatalf("unexpected bnd atyp 0x%02x", hdr[3])
	}
	var pb [2]byte
	if _, err := io.ReadFull(conn, pb[:]); err != nil {
		_ = conn.Close()
		t.Fatalf("read bnd port: %v", err)
	}
	return conn, hdr[1], netip.AddrPortFrom(bndIP, binary.BigEndian.Uint16(pb[:]))
}

func buildSOCKS5UDPPacket(t *testing.T, target TargetAddr, payload []byte) []byte {
	t.Helper()
	pkt, err := appendSOCKS5UDPResponse(nil, target, payload)
	if err != nil {
		t.Fatalf("appendSOCKS5UDPResponse: %v", err)
	}
	return pkt
}

// ── Client & mock session helpers ───────────────────────────────────────────

func staticDial(res DialResult) DialFunc {
	return func(context.Context, ExitNode) (DialResult, error) {
		return res, nil
	}
}

func newSelectedClient(t *testing.T, nodeName string, res DialResult) *Client {
	t.Helper()
	c := NewClient(ClientConfig{Dial: staticDial(res)})
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Select(context.Background(), ExitNode{Name: nodeName}); err != nil {
		t.Fatalf("Select(%s): %v", nodeName, err)
	}
	return c
}

// fakeExitSession is intentionally minimal (implements ONLY ExitSession, NOT
// sessionStatsProvider or remoteIPProvider) so interface type-assertion paths
// in client_monitor.go and client_manager.go remain faithfully exercised.
type fakeExitSession struct {
	node      string
	dialCalls atomic.Int32
	closed    atomic.Int32
	dialTCPFn func(ctx context.Context, host string, port uint16) (net.Conn, error)
	openUDPFn func() (ExitUDPSession, error)
}

func (f *fakeExitSession) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	f.dialCalls.Add(1)
	if f.dialTCPFn != nil {
		return f.dialTCPFn(ctx, host, port)
	}
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		_, _ = fmt.Fprintf(c2, "%s:%s:%d", f.node, host, port)
	}()
	return c1, nil
}

func (f *fakeExitSession) OpenUDPSession() (ExitUDPSession, error) {
	if f.openUDPFn != nil {
		return f.openUDPFn()
	}
	return nil, ErrDatagramsUnsupported
}

func (f *fakeExitSession) Close() error {
	f.closed.Add(1)
	return nil
}

// fakeRemoteIPSession adds only RemoteIP() without Stats().
type fakeRemoteIPSession struct {
	fakeExitSession
	mu       sync.Mutex
	remoteIP netip.Addr
}

func (f *fakeRemoteIPSession) RemoteIP() netip.Addr {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.remoteIP
}

func (f *fakeRemoteIPSession) setRemoteIP(ip netip.Addr) {
	f.mu.Lock()
	f.remoteIP = ip
	f.mu.Unlock()
}

// fakeStatsExitSession implements sessionStatsProvider, Closed(), DialTCPEager,
// and optional ClosedByRoam() for health-monitor, eviction, and roam tests.
type fakeStatsExitSession struct {
	fakeExitSession
	mu             sync.Mutex
	stats          SessionStats
	hasStats       bool
	statsFn        func() (SessionStats, bool)
	dialEagerFn    func(ctx context.Context, host string, port uint16) (net.Conn, error)
	statsCalls     atomic.Int32
	closedCh       chan struct{}
	chOnce         sync.Once
	closeSignalsCh bool
	roamClosed     atomic.Bool
}

func newFakeStatsExitSession(node string, st SessionStats) *fakeStatsExitSession {
	return &fakeStatsExitSession{
		fakeExitSession: fakeExitSession{node: node},
		stats:           st,
		hasStats:        true,
		closedCh:        make(chan struct{}),
	}
}

func (f *fakeStatsExitSession) setStats(st SessionStats) int32 {
	f.mu.Lock()
	f.stats = st
	n := f.statsCalls.Load()
	f.mu.Unlock()
	return n
}

func (f *fakeStatsExitSession) Stats() (SessionStats, bool) {
	if f.statsFn != nil {
		f.statsCalls.Add(1)
		return f.statsFn()
	}
	f.mu.Lock()
	st, hasStats := f.stats, f.hasStats
	f.statsCalls.Add(1)
	f.mu.Unlock()
	return st, hasStats
}

func (f *fakeStatsExitSession) DialTCPEager(ctx context.Context, host string, port uint16) (net.Conn, error) {
	if f.dialEagerFn != nil {
		return f.dialEagerFn(ctx, host, port)
	}
	return f.DialTCP(ctx, host, port)
}

func (f *fakeStatsExitSession) Closed() <-chan struct{} { return f.closedCh }
func (f *fakeStatsExitSession) ClosedByRoam() bool      { return f.roamClosed.Load() }

func (f *fakeStatsExitSession) signalClosed() {
	f.chOnce.Do(func() {
		if f.closedCh != nil {
			close(f.closedCh)
		}
	})
}

func (f *fakeStatsExitSession) Close() error {
	if f.closeSignalsCh {
		f.signalClosed()
	}
	return f.fakeExitSession.Close()
}

type fakeUDPDatagram struct {
	target  TargetAddr
	payload []byte
}

type fakeExitUDPSession struct {
	id       uint16
	sentCh   chan fakeUDPDatagram
	recvCh   chan fakeUDPDatagram
	closedCh chan struct{}
	closed   atomic.Bool
	onClose  func(id uint16)
	once     sync.Once
}

func newFakeExitUDPSession(id uint16, onClose func(uint16)) *fakeExitUDPSession {
	return &fakeExitUDPSession{
		id:       id,
		sentCh:   make(chan fakeUDPDatagram, 32),
		recvCh:   make(chan fakeUDPDatagram, 32),
		closedCh: make(chan struct{}),
		onClose:  onClose,
	}
}

func (f *fakeExitUDPSession) ID() uint16 { return f.id }

func (f *fakeExitUDPSession) SendTarget(target TargetAddr, payload []byte) error {
	if f.closed.Load() {
		return ErrSessionClosed
	}
	cp := append([]byte(nil), payload...)
	select {
	case f.sentCh <- fakeUDPDatagram{target: target, payload: cp}:
		return nil
	case <-f.closedCh:
		return ErrSessionClosed
	}
}

func (f *fakeExitUDPSession) Receive(ctx context.Context) (TargetAddr, []byte, error) {
	select {
	case msg := <-f.recvCh:
		return msg.target, msg.payload, nil
	case <-f.closedCh:
		return TargetAddr{}, nil, ErrSessionClosed
	case <-ctx.Done():
		return TargetAddr{}, nil, ctx.Err()
	}
}

func (f *fakeExitUDPSession) Close() error {
	f.once.Do(func() {
		f.closed.Store(true)
		close(f.closedCh)
		if f.onClose != nil {
			f.onClose(f.id)
		}
	})
	return nil
}

type closeTrackingConn struct {
	net.Conn
	closed  atomic.Bool
	onClose func()
	once    sync.Once
}

func (c *closeTrackingConn) Close() error {
	c.closed.Store(true)
	c.once.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return c.Conn.Close()
}
