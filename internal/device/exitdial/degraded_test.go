package exitdial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
)

func TestDegradedIPTracker(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tracker := NewDegradedIPTracker(3 * time.Minute)
	tracker.now = func() time.Time { return now }

	// Nil receiver is safe.
	var nilTracker *DegradedIPTracker
	nilTracker.Mark("node-a", netip.MustParseAddr("198.51.100.1"))
	nilTracker.Clear()
	nilTracker.ClearTarget("node-a")
	if got := nilTracker.SkippedIPs("node-a"); len(got) != 0 {
		t.Fatalf("nilTracker.SkippedIPs = %v, want empty", got)
	}

	// Empty target, invalid IP, and zoned IP are ignored.
	tracker.Mark("", netip.MustParseAddr("198.51.100.1"))
	tracker.Mark("node-a", netip.Addr{})
	tracker.Mark("node-a", netip.MustParseAddr("fe80::1%en0"))
	if got := tracker.SkippedIPs("node-a"); len(got) != 0 {
		t.Fatalf("SkippedIPs after ignored marks = %v, want empty", got)
	}

	// Dual-stack: mark both IPv4-mapped IPv6 and global IPv6 for the same target;
	// neither overwrites the other, and each has its own per-IP TTL.
	tracker.Mark("  Exit-A  ", netip.MustParseAddr("::ffff:198.51.100.42"))
	now = now.Add(time.Minute)
	tracker.Mark("exit-a.tunn", netip.MustParseAddr("2001:db8::42"))

	wantV4 := netip.MustParseAddr("198.51.100.42")
	wantV6 := netip.MustParseAddr("2001:db8::42")
	for _, lookup := range []string{"exit-a", "exit-a.tunn", "EXIT-A.TUNN"} {
		got := tracker.SkippedIPs(lookup)
		if len(got) != 2 || got[0] != wantV4 || got[1] != wantV6 {
			t.Fatalf("SkippedIPs(%q) = %v, want [%v %v]", lookup, got, wantV4, wantV6)
		}
	}

	// Advance 2m: IPv4 expires at 3m while IPv6 still has 1m remaining.
	now = now.Add(2 * time.Minute)
	got := tracker.SkippedIPs("exit-a")
	if len(got) != 1 || got[0] != wantV6 {
		t.Fatalf("SkippedIPs after v4 expiry = %v, want [%v]", got, wantV6)
	}

	// ClearTarget clears only the named target.
	tracker.Mark("exit-b", netip.MustParseAddr("198.51.100.99"))
	tracker.ClearTarget("exit-a")
	if got := tracker.SkippedIPs("exit-a"); len(got) != 0 {
		t.Fatalf("SkippedIPs(exit-a) after ClearTarget = %v, want empty", got)
	}
	if got := tracker.SkippedIPs("exit-b"); len(got) != 1 {
		t.Fatalf("SkippedIPs(exit-b) after ClearTarget(exit-a) = %v, want 1", got)
	}

	// Clear drops all targets.
	tracker.Clear()
	if got := tracker.SkippedIPs("exit-b"); len(got) != 0 {
		t.Fatalf("SkippedIPs(exit-b) after Clear = %v, want empty", got)
	}
}

func TestDegradedRelayTracker(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tracker := NewDegradedRelayTracker(3 * time.Minute)
	tracker.SetNow(func() time.Time { return now })

	var nilTracker *DegradedRelayTracker
	nilTracker.Mark("node-a", "amp-1")
	nilTracker.Clear()
	nilTracker.ClearTarget("node-a")
	if got := nilTracker.Excluded("node-a"); len(got) != 0 {
		t.Fatalf("nilTracker.Excluded = %v, want empty", got)
	}

	tracker.Mark("Exit-A", " AMP-2 ")
	tracker.Mark("exit-a", "amp-2")
	now = now.Add(time.Minute)
	tracker.Mark("exit-a.tunn", "AMP-1")
	tracker.Mark("EXIT-A", " amp-1 ")
	got := tracker.Excluded("exit-a")
	if strings.Join(got, ",") != "amp-1,amp-2" {
		t.Fatalf("Excluded = %v, want [amp-1 amp-2]", got)
	}

	// Advance 2m: amp-2 expires, amp-1 remains.
	now = now.Add(2 * time.Minute)
	got = tracker.Excluded("exit-a")
	if strings.Join(got, ",") != "amp-1" {
		t.Fatalf("Excluded after amp-2 expiry = %v, want [amp-1]", got)
	}

	tracker.Clear()
	if got := tracker.Excluded("exit-a"); len(got) != 0 {
		t.Fatalf("Excluded after Clear = %v, want empty", got)
	}
}

type fakePunchSession struct {
	resp link.PunchResp
}

func (f *fakePunchSession) Exchange(_ link.PunchReq) (link.PunchResp, error) {
	return f.resp, nil
}
func (f *fakePunchSession) Close() error { return nil }

type fakeExitRelayTransport struct {
	punchResp link.PunchResp
	relayResp link.RelayResp
}

func (f *fakeExitRelayTransport) StartPunch(_ context.Context) (link.RelayPunch, error) {
	return &fakePunchSession{resp: f.punchResp}, nil
}

func (f *fakeExitRelayTransport) Relay(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
	if !req.Exit {
		return link.RelayResp{}, errors.New("expected req.Exit == true")
	}
	return f.relayResp, nil
}

func (f *fakeExitRelayTransport) DialRelay(_ context.Context) (link.Duplex, error) {
	return nil, errors.New("central relay must not be called")
}

type fakeGenevePacket struct {
	data []byte
	addr net.Addr
}

type fakeGenevePacketConn struct {
	vni    uint32
	raw    net.PacketConn
	rx     chan fakeGenevePacket
	closed chan struct{}
	once   sync.Once
}

func newFakeGenevePacketConn(vni uint32, raw net.PacketConn) *fakeGenevePacketConn {
	return &fakeGenevePacketConn{
		vni:    vni,
		raw:    raw,
		rx:     make(chan fakeGenevePacket, 128),
		closed: make(chan struct{}),
	}
}

func (c *fakeGenevePacketConn) deliver(addr net.Addr, payload []byte) {
	cp := append([]byte(nil), payload...)
	select {
	case c.rx <- fakeGenevePacket{data: cp, addr: addr}:
	case <-c.closed:
	default:
	}
}

func (c *fakeGenevePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case pkt := <-c.rx:
		n := copy(p, pkt.data)
		return n, pkt.addr, nil
	case <-c.closed:
		return 0, nil, net.ErrClosed
	}
}

func (c *fakeGenevePacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	frame := make([]byte, link.GeneveHeaderLen+len(p))
	link.WriteGeneveHeader(frame, link.GeneveProtoQUIC, c.vni)
	copy(frame[link.GeneveHeaderLen:], p)
	_, err := c.raw.WriteTo(frame, addr)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *fakeGenevePacketConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *fakeGenevePacketConn) LocalAddr() net.Addr              { return c.raw.LocalAddr() }
func (c *fakeGenevePacketConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeGenevePacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeGenevePacketConn) SetWriteDeadline(time.Time) error { return nil }

func startFakeExitGeneveServer(t *testing.T, vni uint32, targetPriv ed25519.PrivateKey, wantToken string, callerSigner ssh.Signer) int {
	t.Helper()
	pub := targetPriv.Public().(ed25519.PublicKey)
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "fake-exit-pr"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, targetPriv)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: targetPriv}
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
	gpc := newFakeGenevePacketConn(vni, pc)
	tr := &quic.Transport{Conn: gpc}
	ln, err := tr.Listen(tlsConf, &quic.Config{
		MaxIncomingStreams:      128,
		EnableDatagrams:         true,
		DisablePathMTUDiscovery: true,
		InitialPacketSize:       1200,
	})
	if err != nil {
		_ = tr.Close()
		_ = gpc.Close()
		_ = pc.Close()
		t.Fatal(err)
	}

	callerWire := callerSigner.PublicKey().Marshal()
	callerFP := ssh.FingerprintSHA256(callerSigner.PublicKey())
	exitSrv := &exit.Server{}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = gpc.Close()
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
	})

	go func() {
		for {
			sc, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go func(sc *quic.Conn) {
				st0, err := sc.AcceptStream(ctx)
				if err != nil {
					_ = sc.CloseWithError(0, "")
					return
				}
				exitSrv.ServeConn(ctx, sc, st0, exit.ServeOptions{
					PrefaceTimeout: 5 * time.Second,
					HostPub:        pub,
					AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
						return bytes.Equal(pubKeyWire, callerWire) && fp == callerFP
					},
				})
			}(sc)
		}
	}()

	go func() {
		buf := make([]byte, 65535)
		var nonce [link.GeneveNonceLen]byte
		for i := range nonce {
			nonce[i] = byte(i + 1)
		}
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			raw := buf[:n]
			et, gotVNI, ok := link.ParseGeneveHeader(raw)
			if !ok {
				continue
			}
			switch et {
			case link.GeneveProtoControl:
				payload := raw[link.GeneveHeaderLen:]
				if len(payload) == 0 {
					continue
				}
				switch payload[0] {
				case link.GeneveBindReq:
					if _, ok := link.DecodeGeneveBindReq(payload); ok {
						_, _ = pc.WriteTo(link.EncodeGeneveBindChallenge(gotVNI, nonce), addr)
					}
				case link.GeneveBindAnswer:
					if got, ok := link.DecodeGeneveBindAnswer(payload); ok && got == nonce {
						_, _ = pc.WriteTo(link.EncodeGeneveBindAck(gotVNI), addr)
					}
				}
			case link.GeneveProtoQUIC:
				if gotVNI == vni {
					gpc.deliver(addr, raw[link.GeneveHeaderLen:])
				}
			}
		}
	}()

	return pc.LocalAddr().(*net.UDPAddr).Port
}

func TestDialerDialExitPeerRelay(t *testing.T) {
	callerSigner, _ := testSignerAndHostKey(t)
	_, targetPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	targetSSHPub, err := ssh.NewPublicKey(targetPriv.Public())
	if err != nil {
		t.Fatal(err)
	}
	targetHostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(targetSSHPub)))

	// Direct candidate listener that counts packets to verify DialExitPeerRelay never dials it.
	directPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directPC.Close() })
	var directRx atomic.Int32
	go func() {
		buf := make([]byte, 2048)
		for {
			if _, _, err := directPC.ReadFrom(buf); err != nil {
				return
			}
			directRx.Add(1)
		}
	}()
	directPort := directPC.LocalAddr().(*net.UDPAddr).Port

	const punchTok = "exitdial-pr-punch-tok"
	relayPort := startFakeExitGeneveServer(t, 401, targetPriv, punchTok, callerSigner)

	var (
		mu        sync.Mutex
		bypassIPs []netip.Addr
	)
	d := NewDialer(DialerConfig{
		Relay:  "127.0.0.1:22",
		Signer: callerSigner,
		OnBypassIP: func(ip netip.Addr) {
			mu.Lock()
			bypassIPs = append(bypassIPs, ip)
			mu.Unlock()
		},
		NewTransport: func(_ relayssh.RelayClientConfig) link.RelayTransport {
			return &fakeExitRelayTransport{
				punchResp: link.PunchResp{
					OK:      true,
					HostKey: targetHostKeyLine,
					Candidates: []link.Candidate{
						{Type: "host", Host: "127.0.0.1", Port: directPort},
						{Type: "srflx", Host: "127.0.0.1", Port: directPort},
					},
				},
				relayResp: link.RelayResp{
					OK: true,
					Relays: []link.RelayOffer{{
						Name:          "ext-relay-test",
						VNI:           401,
						Token:         "bind-401",
						TargetHostKey: targetHostKeyLine,
						PunchToken:    punchTok,
						Amp:           true,
						Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
					}},
				},
			}
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Empty node name returns ErrNoExitNode.
	if _, err := d.DialExitPeerRelay(ctx, exit.ExitNode{}); !errors.Is(err, exit.ErrNoExitNode) {
		t.Fatalf("DialExitPeerRelay(empty) = %v, want ErrNoExitNode", err)
	}

	res, err := d.DialExitPeerRelay(ctx, exit.ExitNode{Name: "exit-node", HostKey: targetHostKeyLine})
	if err != nil {
		t.Fatalf("DialExitPeerRelay: %v", err)
	}
	defer res.Session.Close()

	if res.PathKind != "peer-relay" {
		t.Errorf("PathKind = %q, want peer-relay", res.PathKind)
	}
	if res.RemoteIP != netip.MustParseAddr("127.0.0.1") {
		t.Errorf("RemoteIP = %v, want 127.0.0.1", res.RemoteIP)
	}
	if res.RTT <= 0 {
		t.Errorf("RTT = %v, want > 0", res.RTT)
	}
	if got := directRx.Load(); got != 0 {
		t.Errorf("direct candidate received %d packets during DialExitPeerRelay, want 0", got)
	}

	mu.Lock()
	sawLoopback := false
	for _, ip := range bypassIPs {
		if ip == netip.MustParseAddr("127.0.0.1") {
			sawLoopback = true
			break
		}
	}
	mu.Unlock()
	if !sawLoopback {
		t.Errorf("OnBypassIP did not receive 127.0.0.1 (got %v)", bypassIPs)
	}
}

func startFakeDirectExitServer(t *testing.T, targetPriv ed25519.PrivateKey, wantToken string, callerSigner ssh.Signer) int {
	t.Helper()
	pub := targetPriv.Public().(ed25519.PublicKey)
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "fake-exit-direct"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, targetPriv)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: targetPriv}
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
	ln, err := tr.Listen(tlsConf, &quic.Config{
		MaxIncomingStreams:      128,
		EnableDatagrams:         true,
		DisablePathMTUDiscovery: true,
		InitialPacketSize:       1200,
	})
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		t.Fatal(err)
	}

	callerWire := callerSigner.PublicKey().Marshal()
	callerFP := ssh.FingerprintSHA256(callerSigner.PublicKey())
	exitSrv := &exit.Server{}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
	})

	go func() {
		for {
			sc, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go func(sc *quic.Conn) {
				st0, err := sc.AcceptStream(ctx)
				if err != nil {
					_ = sc.CloseWithError(0, "")
					return
				}
				exitSrv.ServeConn(ctx, sc, st0, exit.ServeOptions{
					PrefaceTimeout: 5 * time.Second,
					HostPub:        pub,
					AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
						return bytes.Equal(pubKeyWire, callerWire) && fp == callerFP
					},
				})
			}(sc)
		}
	}()

	return pc.LocalAddr().(*net.UDPAddr).Port
}

func TestDialerDirectExitDoesNotPinBypassIP(t *testing.T) {
	callerSigner, _ := testSignerAndHostKey(t)
	_, targetPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	targetSSHPub, err := ssh.NewPublicKey(targetPriv.Public())
	if err != nil {
		t.Fatal(err)
	}
	targetHostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(targetSSHPub)))

	directPort := startFakeDirectExitServer(t, targetPriv, "", callerSigner)
	relayHostIP := netip.MustParseAddr("198.51.100.10")

	var (
		mu        sync.Mutex
		bypassIPs []netip.Addr
	)
	d := NewDialer(DialerConfig{
		Relay:  "relay.example.test:22",
		Signer: callerSigner,
		ResolveDirect: func(_ context.Context, host string) (netip.Addr, error) {
			if host == "relay.example.test" {
				return relayHostIP, nil
			}
			return netip.Addr{}, errors.New("unexpected host")
		},
		OnBypassIP: func(ip netip.Addr) {
			mu.Lock()
			bypassIPs = append(bypassIPs, ip)
			mu.Unlock()
		},
		NewTransport: func(_ relayssh.RelayClientConfig) link.RelayTransport {
			return &fakeExitRelayTransport{
				punchResp: link.PunchResp{
					OK:      true,
					HostKey: targetHostKeyLine,
					Candidates: []link.Candidate{
						{Type: "host", Host: "127.0.0.1", Port: directPort},
					},
				},
			}
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := d.DialExitDirect(ctx, exit.ExitNode{Name: "exit-node", HostKey: targetHostKeyLine})
	if err != nil {
		t.Fatalf("DialExitDirect: %v", err)
	}
	defer res.Session.Close()

	if res.RemoteIP != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("RemoteIP = %v, want 127.0.0.1", res.RemoteIP)
	}

	mu.Lock()
	defer mu.Unlock()
	sawRelay := false
	for _, ip := range bypassIPs {
		if ip == relayHostIP {
			sawRelay = true
		}
		if ip == res.RemoteIP {
			t.Fatalf("OnBypassIP must not permanently pin direct exit RemoteIP %s (got %v)", res.RemoteIP, bypassIPs)
		}
	}
	if !sawRelay {
		t.Fatalf("OnBypassIP did not receive resolved relay host IP %s (got %v)", relayHostIP, bypassIPs)
	}
}

func TestShouldSwitchPathParityBetweenExitAndDial(t *testing.T) {
	if exit.DefaultPeerRelayRTTThreshold != dial.DirectHighRTTProbeThreshold {
		t.Fatalf("DefaultPeerRelayRTTThreshold = %s, dial.DirectHighRTTProbeThreshold = %s",
			exit.DefaultPeerRelayRTTThreshold, dial.DirectHighRTTProbeThreshold)
	}
	if exit.DefaultProbeDelay != dial.DefaultUpgradeDelay {
		t.Fatalf("DefaultProbeDelay = %s, dial.DefaultUpgradeDelay = %s",
			exit.DefaultProbeDelay, dial.DefaultUpgradeDelay)
	}

	kinds := []string{"direct", "direct-wan", "peer-relay", "relay"}
	rtts := []time.Duration{
		0,
		10 * time.Millisecond,
		25 * time.Millisecond,
		60 * time.Millisecond,
		90 * time.Millisecond,
		100 * time.Millisecond,
		110 * time.Millisecond,
		120 * time.Millisecond,
		150 * time.Millisecond,
		160 * time.Millisecond,
		199 * time.Millisecond,
		200 * time.Millisecond,
		240 * time.Millisecond,
		299 * time.Millisecond,
		300 * time.Millisecond,
		499 * time.Millisecond,
		500 * time.Millisecond,
		600 * time.Millisecond,
	}

	for _, curKind := range kinds {
		for _, candKind := range kinds {
			for _, curRTT := range rtts {
				for _, candRTT := range rtts {
					gotExit := exit.ShouldSwitchPath(exit.StatusFromPathKind(curKind), curRTT, exit.StatusFromPathKind(candKind), candRTT)
					gotDial := dial.ShouldSwitchPath(curKind, curRTT, candKind, candRTT)
					if gotExit != gotDial {
						t.Fatalf("parity mismatch for (%s, %s) -> (%s, %s): exit=%v dial=%v",
							curKind, curRTT, candKind, candRTT, gotExit, gotDial)
					}
					if curRTT > 0 && candRTT > 0 && gotExit {
						if exit.ShouldSwitchPath(exit.StatusFromPathKind(candKind), candRTT, exit.StatusFromPathKind(curKind), curRTT) {
							t.Fatalf("reversibility violated for (%s, %s) <-> (%s, %s)", curKind, curRTT, candKind, candRTT)
						}
					}
				}
			}
		}
	}
}

func TestDialExitClearsDegradedTargetAndRetriesOnAutoFailure(t *testing.T) {
	tracker := NewDegradedIPTracker(3 * time.Minute)
	ipA := netip.MustParseAddr("198.51.100.1")
	ipB := netip.MustParseAddr("198.51.100.2")

	// Auto-mode failure while skipping direct IPs clears the target and retries
	// once without SkipDirectIPs, leaving other targets untouched.
	tracker.Mark("exit-a", ipA)
	tracker.Mark("exit-b", ipB)

	var seenSkips [][]netip.Addr
	sentinelErr := errors.New("retry-reached")
	_, err := DialExit(context.Background(), ExitDialConfig{
		BuildDialConfig: func(_ context.Context, target string) dial.Config {
			return dial.Config{SkipDirectIPs: tracker.SkippedIPs(target)}
		},
		Degraded: tracker,
		dialQUIC: func(_ context.Context, dcfg dial.Config) (*dial.ExitConn, error) {
			seenSkips = append(seenSkips, append([]netip.Addr(nil), dcfg.SkipDirectIPs...))
			if len(seenSkips) == 1 {
				return nil, dial.ErrNoDirectPath
			}
			return nil, sentinelErr
		},
	}, exit.ExitNode{Name: "exit-a"})
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("auto-mode DialExit err = %v, want %v", err, sentinelErr)
	}
	if len(seenSkips) != 2 {
		t.Fatalf("auto-mode dialQUIC calls = %d, want 2", len(seenSkips))
	}
	if len(seenSkips[0]) != 1 || seenSkips[0][0] != ipA {
		t.Fatalf("first dial SkipDirectIPs = %v, want [%v]", seenSkips[0], ipA)
	}
	if len(seenSkips[1]) != 0 {
		t.Fatalf("retry dial SkipDirectIPs = %v, want empty", seenSkips[1])
	}
	if got := tracker.SkippedIPs("exit-a"); len(got) != 0 {
		t.Fatalf("exit-a SkippedIPs after retry = %v, want empty", got)
	}
	if got := tracker.SkippedIPs("exit-b"); len(got) != 1 || got[0] != ipB {
		t.Fatalf("exit-b SkippedIPs = %v, want [%v]", got, ipB)
	}

	// Direct-only probes must NOT clear DegradedIPTracker or retry.
	tracker.Mark("exit-a", ipA)
	directCalls := 0
	_, err = DialExit(context.Background(), ExitDialConfig{
		BuildDialConfig: func(_ context.Context, target string) dial.Config {
			return dial.Config{
				DirectOnly:    true,
				SkipDirectIPs: tracker.SkippedIPs(target),
			}
		},
		Degraded: tracker,
		dialQUIC: func(_ context.Context, _ dial.Config) (*dial.ExitConn, error) {
			directCalls++
			return nil, dial.ErrNoDirectPath
		},
	}, exit.ExitNode{Name: "exit-a"})
	if !errors.Is(err, exit.ErrUDPBlocked) {
		t.Fatalf("direct-only DialExit err = %v, want ErrUDPBlocked", err)
	}
	if directCalls != 1 {
		t.Fatalf("direct-only dialQUIC calls = %d, want 1", directCalls)
	}
	if got := tracker.SkippedIPs("exit-a"); len(got) != 1 || got[0] != ipA {
		t.Fatalf("exit-a SkippedIPs after direct-only failure = %v, want [%v]", got, ipA)
	}

	// Caller-canceled context must NOT clear DegradedIPTracker or retry.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledCalls := 0
	_, err = DialExit(cctx, ExitDialConfig{
		BuildDialConfig: func(_ context.Context, target string) dial.Config {
			return dial.Config{SkipDirectIPs: tracker.SkippedIPs(target)}
		},
		Degraded: tracker,
		dialQUIC: func(_ context.Context, _ dial.Config) (*dial.ExitConn, error) {
			canceledCalls++
			return nil, context.Canceled
		},
	}, exit.ExitNode{Name: "exit-a"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled DialExit err = %v, want context.Canceled", err)
	}
	if canceledCalls != 1 {
		t.Fatalf("canceled dialQUIC calls = %d, want 1", canceledCalls)
	}
	if got := tracker.SkippedIPs("exit-a"); len(got) != 1 || got[0] != ipA {
		t.Fatalf("exit-a SkippedIPs after canceled failure = %v, want [%v]", got, ipA)
	}

	// DeadlineExceeded on auto-mode failure while skipping direct IPs MUST clear
	// the target so subsequent redials are not trapped for the full 3-minute TTL
	// (without attempting a second dial on the already-expired context).
	dctx, dcancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer dcancel()
	deadlineCalls := 0
	_, err = DialExit(dctx, ExitDialConfig{
		BuildDialConfig: func(_ context.Context, target string) dial.Config {
			return dial.Config{SkipDirectIPs: tracker.SkippedIPs(target)}
		},
		Degraded: tracker,
		dialQUIC: func(_ context.Context, _ dial.Config) (*dial.ExitConn, error) {
			deadlineCalls++
			return nil, context.DeadlineExceeded
		},
	}, exit.ExitNode{Name: "exit-a"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline DialExit err = %v, want context.DeadlineExceeded", err)
	}
	if deadlineCalls != 1 {
		t.Fatalf("deadline dialQUIC calls = %d, want 1", deadlineCalls)
	}
	if got := tracker.SkippedIPs("exit-a"); len(got) != 0 {
		t.Fatalf("exit-a SkippedIPs after DeadlineExceeded = %v, want empty", got)
	}
	if got := tracker.SkippedIPs("exit-b"); len(got) != 1 || got[0] != ipB {
		t.Fatalf("exit-b SkippedIPs = %v, want [%v] (other target untouched)", got, ipB)
	}
}

func TestMergeRelayExcludesCaseInsensitiveDedup(t *testing.T) {
	got := mergeRelayExcludes([]string{" AMP-2 ", "amp-1", ""}, []string{"AMP-1", "Amp-2", "  amp-3  "})
	if strings.Join(got, ",") != "amp-1,amp-2,amp-3" {
		t.Fatalf("mergeRelayExcludes = %v, want [amp-1 amp-2 amp-3]", got)
	}
	if got := mergeRelayExcludes(nil, []string{"", "   "}); len(got) != 0 {
		t.Fatalf("mergeRelayExcludes(empty) = %v, want nil", got)
	}
}

func TestDialerAndExitClientShareSingleDegradedRelayLedger(t *testing.T) {
	shared := NewDegradedRelayTracker(3 * time.Minute)
	d := NewDialer(DialerConfig{
		DegradedRelays: shared,
	})
	if d.DegradedRelays() != shared {
		t.Fatal("Dialer.DegradedRelays() did not return injected shared tracker")
	}

	var (
		mu           sync.Mutex
		lastExcludes []string
	)
	c := exit.NewClient(exit.ClientConfig{
		DegradedRelays: d.DegradedRelays(),
		Dial: func(ctx context.Context, _ exit.ExitNode) (exit.DialResult, error) {
			mu.Lock()
			lastExcludes = exit.ExcludePeerRelaysFromContext(ctx)
			mu.Unlock()
			return exit.DialResult{
				Session:  &closableTestExitSession{closedCh: make(chan struct{})},
				PathKind: "direct",
			}, nil
		},
	})
	defer c.Close()

	d.MarkPeerRelayDegraded(exit.ExitNode{Name: "Exit-Box"}, " AMP-1 ")
	if got := d.ExcludedPeerRelays("exit-box.tunn"); strings.Join(got, ",") != "amp-1" {
		t.Fatalf("ExcludedPeerRelays = %v, want [amp-1]", got)
	}

	// exit.Client sees the mark immediately.
	if _, err := c.Select(context.Background(), exit.ExitNode{Name: "exit-box"}); err != nil {
		t.Fatalf("Select: %v", err)
	}
	mu.Lock()
	gotExcl := append([]string(nil), lastExcludes...)
	mu.Unlock()
	if strings.Join(gotExcl, ",") != "amp-1" {
		t.Fatalf("exit.Client dial ExcludePeerRelays = %v, want [amp-1]", gotExcl)
	}

	// Dialer.ClearDegraded clears what exit.Client sees.
	d.ClearDegraded()
	if _, err := c.Select(context.Background(), exit.ExitNode{Name: "exit-box"}); err != nil {
		t.Fatalf("Select after ClearDegraded: %v", err)
	}
	mu.Lock()
	gotExcl = append([]string(nil), lastExcludes...)
	mu.Unlock()
	if len(gotExcl) != 0 {
		t.Fatalf("exit.Client dial ExcludePeerRelays after Dialer.ClearDegraded = %v, want empty", gotExcl)
	}

	// exit.Client.Clear() and Reset() clear what Dialer sees.
	d.MarkPeerRelayDegraded(exit.ExitNode{Name: "exit-box"}, "AMP-2")
	c.Clear()
	if got := d.ExcludedPeerRelays("exit-box"); len(got) != 0 {
		t.Fatalf("Dialer.ExcludedPeerRelays after Client.Clear = %v, want empty", got)
	}

	d.MarkPeerRelayDegraded(exit.ExitNode{Name: "exit-box"}, "AMP-3")
	c.Reset()
	if got := d.ExcludedPeerRelays("exit-box"); len(got) != 0 {
		t.Fatalf("Dialer.ExcludedPeerRelays after Client.Reset = %v, want empty", got)
	}
}
