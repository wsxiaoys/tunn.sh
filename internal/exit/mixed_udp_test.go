package exit

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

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

func socks5UDPAssociate(t *testing.T, proxyAddr string, dstHost string, dstPort uint16) (net.Conn, byte, netip.AddrPort) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", proxyAddr, err)
	}
	if _, err := conn.Write([]byte{socks5Ver, 1, socks5MethodNoAuth}); err != nil {
		conn.Close()
		t.Fatalf("write greeting: %v", err)
	}
	var mresp [2]byte
	if _, err := io.ReadFull(conn, mresp[:]); err != nil {
		conn.Close()
		t.Fatalf("read method resp: %v", err)
	}
	if mresp != [2]byte{socks5Ver, socks5MethodNoAuth} {
		conn.Close()
		t.Fatalf("method resp = %x, want 0500", mresp)
	}

	req := []byte{socks5Ver, socks5CmdUDPAssociate, 0x00}
	if ip, err := netip.ParseAddr(dstHost); err == nil && ip.Zone() == "" {
		if ip.Is4() {
			a4 := ip.As4()
			req = append(req, AtypIPv4)
			req = append(req, a4[:]...)
		} else {
			a16 := ip.As16()
			req = append(req, AtypIPv6)
			req = append(req, a16[:]...)
		}
	} else {
		req = append(req, AtypDomain, byte(len(dstHost)))
		req = append(req, dstHost...)
	}
	req = binary.BigEndian.AppendUint16(req, dstPort)
	if _, err := conn.Write(req); err != nil {
		conn.Close()
		t.Fatalf("write UDP ASSOCIATE req: %v", err)
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		conn.Close()
		t.Fatalf("read reply hdr: %v", err)
	}
	if hdr[0] != socks5Ver {
		conn.Close()
		t.Fatalf("reply ver = 0x%02x, want 0x05", hdr[0])
	}
	var bndIP netip.Addr
	switch hdr[3] {
	case AtypIPv4:
		var raw [4]byte
		if _, err := io.ReadFull(conn, raw[:]); err != nil {
			conn.Close()
			t.Fatalf("read bnd ipv4: %v", err)
		}
		bndIP = netip.AddrFrom4(raw)
	case AtypIPv6:
		var raw [16]byte
		if _, err := io.ReadFull(conn, raw[:]); err != nil {
			conn.Close()
			t.Fatalf("read bnd ipv6: %v", err)
		}
		bndIP = netip.AddrFrom16(raw)
	default:
		conn.Close()
		t.Fatalf("unexpected bnd atyp 0x%02x", hdr[3])
	}
	var pb [2]byte
	if _, err := io.ReadFull(conn, pb[:]); err != nil {
		conn.Close()
		t.Fatalf("read bnd port: %v", err)
	}
	bndPort := binary.BigEndian.Uint16(pb[:])
	return conn, hdr[1], netip.AddrPortFrom(bndIP, bndPort)
}

func buildSOCKS5UDPPacket(t *testing.T, target TargetAddr, payload []byte) []byte {
	t.Helper()
	pkt, err := encodeSOCKS5UDPResponse(target, payload)
	if err != nil {
		t.Fatalf("encodeSOCKS5UDPResponse: %v", err)
	}
	return pkt
}

func TestParseTunnHostStrictSingleLabel(t *testing.T) {
	cases := []struct {
		host     string
		wantNode string
		wantOK   bool
	}{
		{"gpu.tunn", "gpu", true},
		{"My-Box.TUNN.", "my-box", true},
		{"node1.tunn", "node1", true},
		{".tunn", "", false},
		{"a.b.tunn", "", false},
		{"-bad.tunn", "", false},
		{"bad@host.tunn", "", false},
		{"example.com", "", false},
		{"127.0.0.1", "", false},
	}
	for _, tc := range cases {
		got, ok := parseTunnHost(tc.host)
		if ok != tc.wantOK || got != tc.wantNode {
			t.Errorf("parseTunnHost(%q) = (%q, %v), want (%q, %v)", tc.host, got, ok, tc.wantNode, tc.wantOK)
		}
	}
}

func TestMixedProxyDialTunnRoutingIndependentOfExit(t *testing.T) {
	// No exit node selected on client: public hosts fail, *.tunn succeeds via DialTunn.
	c := NewClient(ClientConfig{})
	defer c.Close()

	var (
		mu         sync.Mutex
		tunnDialed []string
	)
	srv, err := NewMixedServer(MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: c,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			mu.Lock()
			tunnDialed = append(tunnDialed, node)
			mu.Unlock()
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				br := bufio.NewReader(c2)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
				body := "tunn:" + node
				_, _ = io.WriteString(c2, "HTTP/1.1 200 OK\r\nContent-Length: "+string(rune('0'+len(body)))+"\r\n\r\n"+body)
			}()
			return c1, nil
		},
	})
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
	addr := ln.Addr().String()

	// 1. Plain HTTP to gpu.tunn:8080 succeeds without any exit node selected.
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_, _ = io.WriteString(conn, "GET http://gpu.tunn:8080/ HTTP/1.1\r\nHost: gpu.tunn:8080\r\nConnection: close\r\n\r\n")
	raw, _ := io.ReadAll(conn)
	_ = conn.Close()
	if !strings.Contains(string(raw), "200 OK") || !strings.Contains(string(raw), "tunn:gpu") {
		t.Fatalf("plain HTTP gpu.tunn response = %q, want 200 OK + tunn:gpu", string(raw))
	}

	// 2. Public host fails cleanly with 502 because no exit node is selected.
	conn2, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_, _ = io.WriteString(conn2, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	raw2, _ := io.ReadAll(conn2)
	_ = conn2.Close()
	if !strings.Contains(string(raw2), "502 Bad Gateway") {
		t.Fatalf("public host without exit = %q, want 502", string(raw2))
	}

	// 3. Multi-label a.b.tunn does NOT hit DialTunn (fails with 502 / no exit).
	conn3, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_, _ = io.WriteString(conn3, "GET http://a.b.tunn:8080/ HTTP/1.1\r\nHost: a.b.tunn:8080\r\nConnection: close\r\n\r\n")
	raw3, _ := io.ReadAll(conn3)
	_ = conn3.Close()
	if !strings.Contains(string(raw3), "502 Bad Gateway") {
		t.Fatalf("multi-label a.b.tunn = %q, want 502", string(raw3))
	}

	mu.Lock()
	defer mu.Unlock()
	if len(tunnDialed) != 1 || tunnDialed[0] != "gpu" {
		t.Fatalf("tunnDialed = %v, want [gpu]", tunnDialed)
	}
}

func TestMixedProxySOCKS5UDPAssociateRoundTripAndCleanup(t *testing.T) {
	var (
		nextID   atomic.Uint32
		mu       sync.Mutex
		sessions []*fakeExitUDPSession
		closedID = make(chan uint16, 8)
	)
	fakeSess := &fakeExitSession{
		node: "exit-udp",
		openUDPFn: func() (ExitUDPSession, error) {
			id := uint16(nextID.Add(1))
			u := newFakeExitUDPSession(id, func(cid uint16) {
				closedID <- cid
			})
			mu.Lock()
			sessions = append(sessions, u)
			mu.Unlock()
			return u, nil
		},
	}
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: fakeSess, PathKind: "direct"}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-udp"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	srv, proxyAddr := startTestMixedServer(t, c)
	if srv.UDPAddr() == nil || srv.UDPAddr().String() != proxyAddr {
		t.Fatalf("UDPAddr = %v, want matching TCP addr %s", srv.UDPAddr(), proxyAddr)
	}

	// Open client UDP socket and associate with pinned loopback addr.
	clientPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer clientPC.Close()
	clientAP := clientPC.LocalAddr().(*net.UDPAddr).AddrPort()

	ctrlConn, rep, bndAP := socks5UDPAssociate(t, proxyAddr, clientAP.Addr().String(), clientAP.Port())
	if rep != socks5RepSuccess {
		ctrlConn.Close()
		t.Fatalf("UDP ASSOCIATE rep = 0x%02x, want 0x00", rep)
	}
	if bndAP.String() != proxyAddr {
		ctrlConn.Close()
		t.Fatalf("BND addr = %s, want %s", bndAP, proxyAddr)
	}

	mu.Lock()
	if len(sessions) != 1 {
		mu.Unlock()
		t.Fatalf("opened UDP sessions = %d, want 1", len(sessions))
	}
	u1 := sessions[0]
	mu.Unlock()

	// 1. Send public IPv4 UDP datagram through relay -> fake exit transport sees it.
	wantTarget := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 53}
	pkt := buildSOCKS5UDPPacket(t, wantTarget, []byte("dns-query"))
	if _, err := clientPC.WriteToUDPAddrPort(pkt, bndAP); err != nil {
		t.Fatalf("WriteToUDPAddrPort: %v", err)
	}
	select {
	case got := <-u1.sentCh:
		if got.target != wantTarget || string(got.payload) != "dns-query" {
			t.Fatalf("exit got (%+v, %q), want (%+v, dns-query)", got.target, string(got.payload), wantTarget)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for datagram on fake exit transport")
	}

	// 2. Fake exit transport sends reply -> client receives SOCKS5 UDP response header.
	replySrc := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 53}
	u1.recvCh <- fakeUDPDatagram{target: replySrc, payload: []byte("dns-reply")}

	_ = clientPC.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := clientPC.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("ReadFromUDPAddrPort: %v", err)
	}
	gotSrc, gotPayload, err := parseSOCKS5UDPRequest(buf[:n])
	if err != nil {
		t.Fatalf("parseSOCKS5UDPRequest reply: %v", err)
	}
	if gotSrc != replySrc || string(gotPayload) != "dns-reply" {
		t.Fatalf("client got (%+v, %q), want (%+v, dns-reply)", gotSrc, string(gotPayload), replySrc)
	}

	// 3. Datagrams targeting *.tunn or non-public literals are dropped (never reach exit).
	droppedTargets := []TargetAddr{
		{ATYP: AtypDomain, Domain: "gpu.tunn", Port: 53},
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("127.0.0.1"), Port: 53},
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("10.0.0.1"), Port: 53},
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("192.168.1.1"), Port: 53},
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("169.254.169.254"), Port: 53},
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("100.64.0.1"), Port: 53},
		{ATYP: AtypIPv6, IP: netip.MustParseAddr("::1"), Port: 53},
		{ATYP: AtypIPv6, IP: netip.MustParseAddr("fe80::1"), Port: 53},
		{ATYP: AtypIPv6, IP: netip.MustParseAddr("fc00::1"), Port: 53},
	}
	for _, dt := range droppedTargets {
		dp := buildSOCKS5UDPPacket(t, dt, []byte("drop-me"))
		_, _ = clientPC.WriteToUDPAddrPort(dp, bndAP)
	}
	// Send a valid domain target right after as a fence: only the domain should arrive.
	fenceTarget := TargetAddr{ATYP: AtypDomain, Domain: "dns.example.com", Port: 53}
	_, _ = clientPC.WriteToUDPAddrPort(buildSOCKS5UDPPacket(t, fenceTarget, []byte("fence")), bndAP)
	select {
	case got := <-u1.sentCh:
		if got.target != fenceTarget || string(got.payload) != "fence" {
			t.Fatalf("expected fence target, got disallowed datagram (%+v, %q)", got.target, string(got.payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fence datagram")
	}

	// 4. Datagram from a different unauthorized UDP socket is ignored.
	roguePC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("rogue ListenUDP: %v", err)
	}
	defer roguePC.Close()
	_, _ = roguePC.WriteToUDPAddrPort(buildSOCKS5UDPPacket(t, wantTarget, []byte("rogue")), bndAP)
	select {
	case got := <-u1.sentCh:
		t.Fatalf("rogue datagram was forwarded: %+v", got)
	case <-time.After(80 * time.Millisecond):
	}

	// 5. Concurrent second association (wildcard 0.0.0.0:0) works alongside the first.
	ctrl2, rep2, bnd2 := socks5UDPAssociate(t, proxyAddr, "0.0.0.0", 0)
	if rep2 != socks5RepSuccess {
		ctrl2.Close()
		t.Fatalf("2nd UDP ASSOCIATE rep = 0x%02x, want 0x00", rep2)
	}
	client2PC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("client2 ListenUDP: %v", err)
	}
	defer client2PC.Close()

	mu.Lock()
	u2 := sessions[1]
	mu.Unlock()

	_, _ = client2PC.WriteToUDPAddrPort(buildSOCKS5UDPPacket(t, wantTarget, []byte("from-2")), bnd2)
	select {
	case got := <-u2.sentCh:
		if string(got.payload) != "from-2" {
			t.Fatalf("u2 got %q, want from-2", string(got.payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for u2 datagram")
	}

	// 6. Closing TCP control socket sends CtrlCloseUDP (closes ExitUDPSession).
	_ = ctrlConn.Close()
	select {
	case cid := <-closedID:
		if cid != u1.ID() {
			t.Fatalf("closed SessionID = %d, want %d", cid, u1.ID())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CtrlCloseUDP / ExitUDPSession.Close on control socket close")
	}

	_ = ctrl2.Close()
	select {
	case cid := <-closedID:
		if cid != u2.ID() {
			t.Fatalf("closed 2nd SessionID = %d, want %d", cid, u2.ID())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 2nd ExitUDPSession.Close")
	}
}

func TestMixedProxySOCKS5UDPAssociateRejections(t *testing.T) {
	// 1. No exit node selected -> rejected cleanly.
	noExitClient := NewClient(ClientConfig{})
	defer noExitClient.Close()
	_, noExitAddr := startTestMixedServer(t, noExitClient)

	c0, rep0, _ := socks5UDPAssociate(t, noExitAddr, "0.0.0.0", 0)
	_ = c0.Close()
	if rep0 == socks5RepSuccess {
		t.Fatalf("UDP ASSOCIATE with no exit node succeeded, want failure rep")
	}

	// 2. With exit node selected, *.tunn and non-public literal targets are rejected with 0x02.
	fakeSess := &fakeExitSession{
		node: "exit-a",
		openUDPFn: func() (ExitUDPSession, error) {
			return newFakeExitUDPSession(1, nil), nil
		},
	}
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: fakeSess, PathKind: "direct"}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("Select: %v", err)
	}
	_, addr := startTestMixedServer(t, c)

	badTargets := []struct {
		host string
		port uint16
	}{
		{"gpu.tunn", 53},
		{"a.b.tunn", 53},
		{"10.0.0.1", 53},
		{"192.168.1.1", 53},
		{"169.254.169.254", 53},
		{"100.64.0.1", 53},
		{"fe80::1", 53},
		{"fc00::1", 53},
		{"localhost", 53},
	}
	for _, tc := range badTargets {
		conn, rep, _ := socks5UDPAssociate(t, addr, tc.host, tc.port)
		_ = conn.Close()
		if rep != socks5RepConnectionNotAllowed {
			t.Errorf("UDP ASSOCIATE(%s:%d) rep = 0x%02x, want 0x02", tc.host, tc.port, rep)
		}
	}
}

func TestMixedProxySOCKS5UDPAssociateIdleCleanup(t *testing.T) {
	closedCh := make(chan uint16, 1)
	fakeSess := &fakeExitSession{
		node: "exit-idle",
		openUDPFn: func() (ExitUDPSession, error) {
			return newFakeExitUDPSession(7, func(id uint16) {
				closedCh <- id
			}), nil
		},
	}
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: fakeSess, PathKind: "direct"}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-idle"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	srv, err := NewMixedServer(MixedConfig{
		Addr:           "127.0.0.1:0",
		Client:         c,
		UDPIdleTimeout: 60 * time.Millisecond,
	})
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

	ctrl, rep, _ := socks5UDPAssociate(t, ln.Addr().String(), "0.0.0.0", 0)
	defer ctrl.Close()
	if rep != socks5RepSuccess {
		t.Fatalf("UDP ASSOCIATE rep = 0x%02x, want 0x00", rep)
	}

	select {
	case cid := <-closedCh:
		if cid != 7 {
			t.Fatalf("idle closed SessionID = %d, want 7", cid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for idle UDP association cleanup")
	}
}

func TestMixedProxySOCKS5UDPAssociateUpstreamSessionClose(t *testing.T) {
	u := newFakeExitUDPSession(9, nil)
	fakeSess := &fakeExitSession{
		node: "exit-drop",
		openUDPFn: func() (ExitUDPSession, error) {
			return u, nil
		},
	}
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: fakeSess, PathKind: "direct"}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-drop"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	srv, proxyAddr := startTestMixedServer(t, c)
	ctrl, rep, _ := socks5UDPAssociate(t, proxyAddr, "0.0.0.0", 0)
	defer ctrl.Close()
	if rep != socks5RepSuccess {
		t.Fatalf("UDP ASSOCIATE rep = 0x%02x, want 0x00", rep)
	}

	// Simulate upstream exit UDP session dying (e.g. QUIC conn dropped / Clear).
	_ = u.Close()

	// The SOCKS5 TCP control connection must close promptly.
	_ = ctrl.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	if _, err := ctrl.Read(b[:]); err == nil {
		t.Fatal("expected SOCKS5 TCP control connection to close after upstream UDP session close")
	}

	// Association must be unregistered from MixedServer.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.udpMu.Lock()
		n := len(srv.udpAssocs)
		srv.udpMu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for dead UDP association to be unregistered")
}

func TestListenLoopbackTCPAndUDPRetriesEphemeralUDPBindFailures(t *testing.T) {
	const forcedFailures = 64
	origListenPacket := listenPacket
	t.Cleanup(func() {
		listenPacket = origListenPacket
	})

	var attempts int
	listenPacket = func(network, address string) (net.PacketConn, error) {
		attempts++
		if attempts <= forcedFailures {
			return nil, errors.New("bind: An attempt was made to access a socket in a way forbidden by its access permissions.")
		}
		return origListenPacket(network, address)
	}

	ln, udpConn, err := listenLoopbackTCPAndUDP("127.0.0.1:0")
	if err != nil {
		t.Fatalf("listenLoopbackTCPAndUDP failed after %d attempts: %v", attempts, err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = udpConn.Close()
	})

	_, tcpPort, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort(tcp %q): %v", ln.Addr().String(), err)
	}
	_, udpPort, err := net.SplitHostPort(udpConn.LocalAddr().String())
	if err != nil {
		t.Fatalf("SplitHostPort(udp %q): %v", udpConn.LocalAddr().String(), err)
	}
	if tcpPort != udpPort {
		t.Fatalf("tcp port %s != udp port %s", tcpPort, udpPort)
	}
}
