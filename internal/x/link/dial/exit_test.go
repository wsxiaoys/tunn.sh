package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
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

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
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

func TestDialExitQUICExternalPeerRelay(t *testing.T) {
	t.Parallel()
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)
	const punchTok = "exit-ext-relay-punch-tok"

	relayPort, rxPackets := startFakeExitGeneveRelay(t, targetKey, punchTok)

	var (
		mu      sync.Mutex
		gotReqs []link.RelayReq
	)
	rt := newNoRelayTransport()
	rt.RelayFn = func(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
		mu.Lock()
		gotReqs = append(gotReqs, req)
		mu.Unlock()
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "ext-relay-1",
				VNI:           301,
				Token:         "bind-ext-1",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			}},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:          "exit-node.tunn",
		StunPrimary:     "off",
		HeadStart:       20 * time.Millisecond,
		WanWindow:       20 * time.Millisecond,
		PeerRelayWindow: 3 * time.Second,
		RelayTransport:  rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: targetPub, token: "direct-unused-tok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(external peer-relay): %v", err)
	}
	defer ec.Close()

	if ec.PathKind != "peer-relay" {
		t.Errorf("PathKind = %q, want peer-relay", ec.PathKind)
	}
	if got := ec.Conn.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPNExit {
		t.Errorf("NegotiatedProtocol = %q, want %q", got, link.DirectALPNExit)
	}
	if rxPackets.Load() == 0 {
		t.Error("expected packets to reach external relay, got 0")
	}
	if rt.dialRelayCalled.Load() {
		t.Error("central TCP relay fallback must never be called")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotReqs) != 1 {
		t.Fatalf("Relay signaling calls = %d, want 1", len(gotReqs))
	}
	if !gotReqs[0].Exit {
		t.Errorf("RelayReq.Exit = false, want true in exit mode")
	}

	// Peer-relay ExitConn must be treated as non-migratable.
	if rtt, migrated, err := ec.MigrateNow(ctx); rtt != 0 || migrated || err != nil {
		t.Errorf("MigrateNow on peer-relay = (%v, %v, %v), want (0, false, nil)", rtt, migrated, err)
	}
}

func TestDialExitQUICAllowsInRoomRelay(t *testing.T) {
	t.Parallel()
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)
	const punchTok = "exit-inroom-punch-tok"

	inRoomPort, rxPackets := startFakeExitGeneveRelay(t, targetKey, punchTok)

	rt := newNoRelayTransport()
	rt.RelayFn = func(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
		if !req.Exit {
			t.Errorf("RelayReq.Exit = false, want true")
		}
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "inroom-relay-1",
				VNI:           302,
				Token:         "bind-inroom-1",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           false,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: inRoomPort}},
			}},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:          "exit-node.tunn",
		StunPrimary:     "off",
		HeadStart:       20 * time.Millisecond,
		WanWindow:       20 * time.Millisecond,
		PeerRelayWindow: 300 * time.Millisecond,
		RelayTransport:  rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: targetPub, token: "direct-unused-tok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(in-room peer-relay): %v", err)
	}
	defer ec.Close()
	if ec.PathKind != "peer-relay" {
		t.Errorf("PathKind = %q, want peer-relay", ec.PathKind)
	}
	if ec.RelayName != "inroom-relay-1" {
		t.Errorf("RelayName = %q, want inroom-relay-1", ec.RelayName)
	}
	if got := ec.Conn.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPNExit {
		t.Errorf("NegotiatedProtocol = %q, want %q", got, link.DirectALPNExit)
	}
	if rxPackets.Load() == 0 {
		t.Fatal("expected packets to reach in-room relay, got 0")
	}
	if rt.dialRelayCalled.Load() {
		t.Fatal("central TCP relay fallback must never be called in exit mode")
	}
}

func TestDialExitQUICAcceptsOfferWithoutAmpField(t *testing.T) {
	t.Parallel()
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)
	const punchTok = "exit-legacy-punch-tok"

	legacyPort, rxPackets := startFakeExitGeneveRelay(t, targetKey, punchTok)

	// Simulate an offer JSON omitting the "amp" field (Amp == false in-room relay).
	rawOffer, err := json.Marshal(map[string]any{
		"ok": true,
		"relays": []map[string]any{{
			"name":            "legacy-relay",
			"vni":             303,
			"token":           "bind-legacy",
			"target_host_key": authKeyLine(t, targetKey),
			"punch_token":     punchTok,
			"candidates":      []map[string]any{{"type": "host", "host": "127.0.0.1", "port": legacyPort}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var legacyResp link.RelayResp
	if err := json.Unmarshal(rawOffer, &legacyResp); err != nil {
		t.Fatal(err)
	}
	if len(legacyResp.Relays) != 1 || legacyResp.Relays[0].Amp {
		t.Fatalf("legacy unmarshal = %+v, want Amp=false", legacyResp.Relays)
	}

	rt := newNoRelayTransport()
	rt.RelayFn = func(_ context.Context, _ link.RelayReq) (link.RelayResp, error) {
		return legacyResp, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:          "exit-node.tunn",
		StunPrimary:     "off",
		HeadStart:       20 * time.Millisecond,
		WanWindow:       20 * time.Millisecond,
		PeerRelayWindow: 300 * time.Millisecond,
		RelayTransport:  rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: targetPub, token: "direct-unused-tok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(in-room offer without amp field): %v", err)
	}
	defer ec.Close()
	if ec.PathKind != "peer-relay" || ec.RelayName != "legacy-relay" {
		t.Errorf("got (%q, %q), want (peer-relay, legacy-relay)", ec.PathKind, ec.RelayName)
	}
	if rxPackets.Load() == 0 {
		t.Fatal("expected packets to reach relay, got 0")
	}
	if rt.dialRelayCalled.Load() {
		t.Fatal("central TCP relay fallback must never be called in exit mode")
	}
}

func TestSignalPeerRelayExitFlag(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		exitMode bool
	}{
		{name: "normal", exitMode: false},
		{name: "exit", exitMode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got link.RelayReq
			tr := &stubRelayTransport{
				RelayStreamFn: func(_ context.Context, req link.RelayReq, _ func(link.RelayOffer) bool) (link.RelayResp, error) {
					got = req
					return link.RelayResp{OK: false, Code: link.ErrCodeNoRelay}, nil
				},
			}
			r := &runner{transport: tr, exitMode: tc.exitMode}
			stream := r.startPeerRelayStream(context.Background(), nil, nil)
			for range stream.offers {
			}
			<-stream.done
			if got.Exit != tc.exitMode {
				t.Errorf("RelayReq.Exit = %v, want %v", got.Exit, tc.exitMode)
			}
		})
	}
}

func TestDialExitQUICExternalPeerRelayPeerIP(t *testing.T) {
	t.Parallel()

	// Measured case from the CN2 external peer relay: geneve.Addr.String() is
	// "geneve://38.55.96.70:41641/7", which cannot be parsed by SplitHostPort,
	// so ExitConn.PeerIP() must unwrap the underlying relay IP directly.
	measuredRelayIP := netip.MustParseAddr("38.55.96.70")
	measuredAddr := geneve.NewAddr(netip.AddrPortFrom(measuredRelayIP, 41641), 7)
	if got := measuredAddr.String(); got != "geneve://38.55.96.70:41641/7" {
		t.Fatalf("geneve.Addr.String() = %q, want geneve://38.55.96.70:41641/7", got)
	}
	if _, _, err := net.SplitHostPort(measuredAddr.String()); err == nil {
		t.Fatalf("expected net.SplitHostPort(%q) to fail", measuredAddr.String())
	}
	ecMeasured := &ExitConn{remoteAddr: measuredAddr}
	if got := ecMeasured.PeerIP(); got != measuredRelayIP {
		t.Fatalf("ExitConn.PeerIP() = %v, want %v", got, measuredRelayIP)
	}

	// End-to-end external peer-relay DialExitQUIC: verify both ExitConn.PeerIP()
	// and Config.OnPeerEndpoint receive the relay candidate IP.
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)
	const punchTok = "exit-ext-relay-peerip-tok"
	relayPort, _ := startFakeExitGeneveRelay(t, targetKey, punchTok)

	rt := newNoRelayTransport()
	rt.RelayFn = func(_ context.Context, _ link.RelayReq) (link.RelayResp, error) {
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "ext-relay-cn2",
				VNI:           7,
				Token:         "bind-ext-cn2",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates: []link.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: relayPort},
					{Type: "host", Host: measuredRelayIP.String(), Port: 41641},
				},
			}},
		}, nil
	}

	var (
		epMu   sync.Mutex
		seenEP = make(map[netip.Addr]bool)
	)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:          "exit-node.tunn",
		StunPrimary:     "off",
		HeadStart:       20 * time.Millisecond,
		WanWindow:       20 * time.Millisecond,
		PeerRelayWindow: 3 * time.Second,
		RelayTransport:  rt,
		OnPeerEndpoint: func(ip netip.Addr) {
			epMu.Lock()
			seenEP[ip] = true
			epMu.Unlock()
		},
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: targetPub, token: "direct-unused-tok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(external peer-relay): %v", err)
	}
	defer ec.Close()

	if ec.Conn.RemoteAddr().Network() != "geneve" {
		t.Fatalf("Conn.RemoteAddr().Network() = %q, want geneve", ec.Conn.RemoteAddr().Network())
	}
	wantLocal := netip.MustParseAddr("127.0.0.1")
	if got := ec.PeerIP(); got != wantLocal {
		t.Fatalf("ec.PeerIP() = %v, want %v (remote=%q)", got, wantLocal, ec.Conn.RemoteAddr())
	}
	epMu.Lock()
	defer epMu.Unlock()
	if !seenEP[wantLocal] {
		t.Fatalf("OnPeerEndpoint did not receive winning relay IP %v (seen=%v)", wantLocal, seenEP)
	}
	if !seenEP[measuredRelayIP] {
		t.Fatalf("OnPeerEndpoint did not receive external relay offer candidate IP %v (seen=%v)", measuredRelayIP, seenEP)
	}
}

func TestDialExitQUICWaitsForLatePeerRelaySignalAnswer(t *testing.T) {
	t.Parallel()
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)
	const punchTok = "exit-late-signal-punch-tok"

	relayPort, rxPackets := startFakeExitGeneveRelay(t, targetKey, punchTok)

	const (
		peerRelayWindow = 50 * time.Millisecond
		signalDelay     = 300 * time.Millisecond // 6x PeerRelayWindow
	)

	var signalCalls atomic.Int32
	rt := newNoRelayTransport()
	rt.RelayFn = func(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
		signalCalls.Add(1)
		if !req.Exit {
			t.Errorf("RelayReq.Exit = false, want true")
		}
		select {
		case <-time.After(signalDelay):
		case <-ctx.Done():
			return link.RelayResp{}, ctx.Err()
		}
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "ext-relay-late",
				VNI:           310,
				Token:         "bind-ext-late",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			}},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:          "exit-node.tunn",
		StunPrimary:     "off",
		HeadStart:       20 * time.Millisecond,
		WanWindow:       20 * time.Millisecond,
		PeerRelayWindow: peerRelayWindow,
		RelayTransport:  rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: targetPub, token: "direct-unused-tok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(late peer-relay signal): %v", err)
	}
	defer ec.Close()

	if ec.PathKind != "peer-relay" {
		t.Errorf("PathKind = %q, want peer-relay", ec.PathKind)
	}
	if got := ec.Conn.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPNExit {
		t.Errorf("NegotiatedProtocol = %q, want %q", got, link.DirectALPNExit)
	}
	if rxPackets.Load() == 0 {
		t.Error("expected packets to reach external relay, got 0")
	}
	if rt.dialRelayCalled.Load() {
		t.Error("central TCP relay fallback must never be called")
	}
	if got := signalCalls.Load(); got != 1 {
		t.Errorf("Relay signaling calls = %d, want 1", got)
	}
}

func TestDialExitQUICStopsImmediatelyOnDeterministicNoRelay(t *testing.T) {
	t.Parallel()
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)

	var signalCalls atomic.Int32
	rt := newNoRelayTransport()
	rt.RelayFn = func(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
		signalCalls.Add(1)
		if !req.Exit {
			t.Errorf("RelayReq.Exit = false, want true")
		}
		return link.RelayResp{OK: false, Code: link.ErrCodeNoRelay, Error: "no peer relay available"}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	ec, err := DialExitQUIC(ctx, Config{
		Target:          "exit-node.tunn",
		StunPrimary:     "off",
		HeadStart:       20 * time.Millisecond,
		WanWindow:       20 * time.Millisecond,
		PeerRelayWindow: 300 * time.Millisecond,
		RelayTransport:  rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: targetPub, token: "direct-unused-tok"}, nil
		},
	})
	elapsed := time.Since(start)
	if err == nil {
		_ = ec.Close()
		t.Fatal("DialExitQUIC succeeded on no_relay, want error")
	}
	if !errors.Is(err, ErrNoDirectPath) {
		t.Errorf("err = %v, want ErrNoDirectPath", err)
	}
	if got := signalCalls.Load(); got != 1 {
		t.Errorf("Relay signaling calls = %d, want 1 (must stop immediately on deterministic no_relay)", got)
	}
	if elapsed >= 200*time.Millisecond {
		t.Errorf("deterministic no_relay took %s, want immediate stop without retry backoff", elapsed)
	}
}

func TestDialExitQUICResignalsOnTransientTransportError(t *testing.T) {
	t.Parallel()
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)
	const punchTok = "exit-resignal-punch-tok"

	relayPort, rxPackets := startFakeExitGeneveRelay(t, targetKey, punchTok)

	var signalCalls atomic.Int32
	rt := newNoRelayTransport()
	rt.RelayFn = func(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
		n := signalCalls.Add(1)
		if !req.Exit {
			t.Errorf("RelayReq.Exit = false, want true on call %d", n)
		}
		if n == 1 {
			return link.RelayResp{}, errors.New("temporary signal transport reset")
		}
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "ext-relay-retry",
				VNI:           311,
				Token:         "bind-ext-retry",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			}},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	ec, err := DialExitQUIC(ctx, Config{
		Target:          "exit-node.tunn",
		StunPrimary:     "off",
		HeadStart:       20 * time.Millisecond,
		WanWindow:       20 * time.Millisecond,
		PeerRelayWindow: 300 * time.Millisecond,
		RelayTransport:  rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: targetPub, token: "direct-unused-tok"}, nil
		},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DialExitQUIC(resignal after transient transport error): %v", err)
	}
	defer ec.Close()

	if ec.PathKind != "peer-relay" {
		t.Errorf("PathKind = %q, want peer-relay", ec.PathKind)
	}
	if got := ec.Conn.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPNExit {
		t.Errorf("NegotiatedProtocol = %q, want %q", got, link.DirectALPNExit)
	}
	if rxPackets.Load() == 0 {
		t.Error("expected packets to reach external relay, got 0")
	}
	if rt.dialRelayCalled.Load() {
		t.Error("central TCP relay fallback must never be called")
	}
	if got := signalCalls.Load(); got != 2 {
		t.Errorf("Relay signaling calls = %d, want 2", got)
	}
	if elapsed > 3*time.Second {
		t.Errorf("resignal dial took %s, want bounded (< 3s)", elapsed)
	}
}

func startCountingUDPListener(t *testing.T) (*net.UDPAddr, *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	var rx atomic.Int32
	go func() {
		buf := make([]byte, 2048)
		for {
			if _, _, err := pc.ReadFrom(buf); err != nil {
				return
			}
			rx.Add(1)
		}
	}()
	t.Cleanup(func() { _ = pc.Close() })
	return pc.LocalAddr().(*net.UDPAddr), &rx
}

func TestDialExitQUICSkipDirectIPFallsBackToPeerRelay(t *testing.T) {
	t.Parallel()
	const tok = "exit-skip-direct-ip-tok"
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)

	// Bind a UDP socket on 127.0.0.1 to verify zero packets are sent to the skipped direct IP.
	directAddr, directRx := startCountingUDPListener(t)

	// Start an external peer relay on 127.0.0.1.
	const punchTok = "exit-skip-ip-relay-tok"
	relayPort, rxPackets := startFakeExitGeneveRelay(t, targetKey, punchTok)

	rt := newNoRelayTransport()
	rt.RelayFn = func(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
		if !req.Exit {
			t.Errorf("RelayReq.Exit = false, want true")
		}
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "ext-relay-skip-ip",
				VNI:           321,
				Token:         "bind-skip-ip",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			}},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:          "exit-node.tunn",
		StunPrimary:     "off",
		HeadStart:       20 * time.Millisecond,
		WanWindow:       20 * time.Millisecond,
		PeerRelayWindow: 3 * time.Second,
		SkipDirectIPs:   []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1"), netip.MustParseAddr("2001:db8::1")},
		RelayTransport:  rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				hostPub: targetPub,
				token:   tok,
				wan:     true,
				cands: []link.Candidate{
					{Type: "srflx", Host: directAddr.IP.String(), Port: directAddr.Port},
					{Type: "host", Host: "2001:db8::1", Port: directAddr.Port},
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(SkipDirectIPs): %v", err)
	}
	defer ec.Close()

	if ec.PathKind != "peer-relay" {
		t.Errorf("PathKind = %q, want peer-relay", ec.PathKind)
	}
	if ec.RelayName != "ext-relay-skip-ip" {
		t.Errorf("RelayName = %q, want ext-relay-skip-ip", ec.RelayName)
	}
	if got := directRx.Load(); got != 0 {
		t.Errorf("skipped direct candidate received %d packets, want 0", got)
	}
	if rxPackets.Load() == 0 {
		t.Error("expected packets to reach external relay, got 0")
	}
}

func TestDialExitQUICExcludePeerRelaysSendsRelayReqExcludeAndSkipsOffer(t *testing.T) {
	t.Parallel()
	const tok = "exit-exclude-pr-tok"
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)

	const punchTok = "exit-exclude-pr-punch-tok"
	badRelayAddr, badRelayRx := startCountingUDPListener(t)
	goodRelayPort, goodRelayRx := startFakeExitGeneveRelay(t, targetKey, punchTok)

	var (
		mu      sync.Mutex
		gotExcl []string
	)
	rt := newNoRelayTransport()
	rt.RelayFn = func(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
		if !req.Exit {
			t.Errorf("RelayReq.Exit = false, want true")
		}
		mu.Lock()
		gotExcl = append([]string(nil), req.Exclude...)
		mu.Unlock()
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{
				{
					Name:          "amp-bad-1",
					VNI:           401,
					Token:         "bind-bad",
					TargetHostKey: authKeyLine(t, targetKey),
					PunchToken:    punchTok,
					Amp:           true,
					Candidates:    []link.Candidate{{Type: "host", Host: badRelayAddr.IP.String(), Port: badRelayAddr.Port}},
				},
				{
					Name:          "amp-good-2",
					VNI:           402,
					Token:         "bind-good",
					TargetHostKey: authKeyLine(t, targetKey),
					PunchToken:    punchTok,
					Amp:           true,
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: goodRelayPort}},
				},
			},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:            "exit-node.tunn",
		StunPrimary:       "off",
		PeerRelayOnly:     true,
		ExcludePeerRelays: []string{" AMP-Bad-1 ", "Amp-Old-0"},
		RelayTransport:    rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: targetPub, token: tok}, nil
		},
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(ExcludePeerRelays): %v", err)
	}
	defer ec.Close()

	if ec.PathKind != "peer-relay" {
		t.Errorf("PathKind = %q, want peer-relay", ec.PathKind)
	}
	if ec.RelayName != "amp-good-2" {
		t.Errorf("RelayName = %q, want amp-good-2", ec.RelayName)
	}
	mu.Lock()
	exclStr := strings.Join(gotExcl, ",")
	mu.Unlock()
	if exclStr != "amp-bad-1,amp-old-0" {
		t.Errorf("RelayReq.Exclude = %q, want %q", exclStr, "amp-bad-1,amp-old-0")
	}
	if got := badRelayRx.Load(); got != 0 {
		t.Errorf("excluded amp relay received %d packets, want 0", got)
	}
	if goodRelayRx.Load() == 0 {
		t.Error("expected packets to reach amp-good-2, got 0")
	}
}

func TestDialExitQUICPeerRelayOnlySkipsDirectAndWanWindow(t *testing.T) {
	t.Parallel()
	const tok = "exit-peer-relay-only-tok"
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)

	// Bind a UDP socket on 127.0.0.1 to verify zero packets are sent to direct candidates.
	directAddr, directRx := startCountingUDPListener(t)

	const punchTok = "exit-pr-only-relay-tok"
	relayPort, rxPackets := startFakeExitGeneveRelay(t, targetKey, punchTok)

	rt := newNoRelayTransport()
	rt.RelayFn = func(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
		if !req.Exit {
			t.Errorf("RelayReq.Exit = false, want true")
		}
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "ext-relay-only",
				VNI:           322,
				Token:         "bind-pr-only",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			}},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	ec, err := DialExitQUIC(ctx, Config{
		Target:          "exit-node.tunn",
		StunPrimary:     "off",
		HeadStart:       5 * time.Second,
		WanWindow:       5 * time.Second,
		PeerRelayWindow: 3 * time.Second,
		PeerRelayOnly:   true,
		RelayTransport:  rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				hostPub: targetPub,
				token:   tok,
				wan:     true,
				cands: []link.Candidate{
					{Type: "host", Host: directAddr.IP.String(), Port: directAddr.Port},
					{Type: "srflx", Host: directAddr.IP.String(), Port: directAddr.Port},
				},
			}, nil
		},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DialExitQUIC(PeerRelayOnly): %v", err)
	}
	defer ec.Close()

	if ec.PathKind != "peer-relay" {
		t.Errorf("PathKind = %q, want peer-relay", ec.PathKind)
	}
	if got := directRx.Load(); got != 0 {
		t.Errorf("direct candidate received %d packets in PeerRelayOnly mode, want 0", got)
	}
	if rxPackets.Load() == 0 {
		t.Error("expected packets to reach external relay, got 0")
	}
	if elapsed >= 2*time.Second {
		t.Errorf("PeerRelayOnly dial took %s, expected immediate peer-relay without waiting for HeadStart/WanWindow", elapsed)
	}
}

func TestDialExitQUICDirectOnlySkipsPeerRelay(t *testing.T) {
	t.Parallel()
	targetKey := testHostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)
	const punchTok = "exit-direct-only-pr-tok"

	relayPort, rxPackets := startFakeExitGeneveRelay(t, targetKey, punchTok)

	var signalCalls atomic.Int32
	rt := newNoRelayTransport()
	rt.RelayFn = func(_ context.Context, _ link.RelayReq) (link.RelayResp, error) {
		signalCalls.Add(1)
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "ext-relay-unused",
				VNI:           323,
				Token:         "bind-unused",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			}},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ec, err := DialExitQUIC(ctx, Config{
		Target:          "exit-node.tunn",
		StunPrimary:     "off",
		HeadStart:       20 * time.Millisecond,
		WanWindow:       20 * time.Millisecond,
		PeerRelayWindow: 200 * time.Millisecond,
		DirectOnly:      true,
		RelayTransport:  rt,
		learnPeer: func(context.Context) (peer, error) {
			return peer{hostPub: targetPub, token: "direct-only-tok"}, nil
		},
	})
	if err == nil {
		_ = ec.Close()
		t.Fatal("DialExitQUIC(DirectOnly) succeeded via peer-relay, want error")
	}
	if !errors.Is(err, ErrNoDirectPath) {
		t.Errorf("err = %v, want ErrNoDirectPath", err)
	}
	if got := signalCalls.Load(); got != 0 {
		t.Errorf("peer-relay signaling called %d times in DirectOnly mode, want 0", got)
	}
	if got := rxPackets.Load(); got != 0 {
		t.Errorf("external relay received %d packets in DirectOnly mode, want 0", got)
	}
}

func TestDialExitQUICEagerPeerRelayDialsImmediatelyAndHoldsBrieflyForDirect(t *testing.T) {
	t.Parallel()

	t.Run("blackholed_direct_dials_amp_eagerly_without_waiting_windows", func(t *testing.T) {
		t.Parallel()
		targetKey := testHostKey(t)
		targetPub := targetKey.Public().(ed25519.PublicKey)
		const punchTok = "exit-eager-amp-tok"
		relayPort, rxPackets := startFakeExitGeneveRelay(t, targetKey, punchTok)

		// Direct candidate is blackholed (never answers), with huge HeadStart/WanWindow.
		bhAddr, _ := startCountingUDPListener(t)
		rt := newNoRelayTransport()
		rt.RelayStreamFn = func(_ context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
			if !req.Exit {
				t.Errorf("RelayReq.Exit = false, want true")
			}
			onOffer(link.RelayOffer{
				Name:          "amp-eager-1",
				VNI:           501,
				Token:         "bind-eager-1",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			})
			return link.RelayResp{OK: true}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		ec, err := DialExitQUIC(ctx, Config{
			Target:         "exit-eager.tunn",
			StunPrimary:    "off",
			HeadStart:      2 * time.Second,
			WanWindow:      2 * time.Second,
			RelayTransport: rt,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					hostPub: targetPub,
					token:   "unused-direct-tok",
					wan:     true,
					cands: []link.Candidate{
						{Type: "host", Host: bhAddr.IP.String(), Port: bhAddr.Port},
						{Type: "srflx", Host: bhAddr.IP.String(), Port: bhAddr.Port},
					},
				}, nil
			},
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("DialExitQUIC: %v", err)
		}
		defer ec.Close()
		if ec.PathKind != "peer-relay" || ec.RelayName != "amp-eager-1" {
			t.Fatalf("got (%q, %q), want (peer-relay, amp-eager-1)", ec.PathKind, ec.RelayName)
		}
		if rxPackets.Load() == 0 {
			t.Fatal("expected Geneve packets on AMP relay")
		}
		if elapsed >= 1500*time.Millisecond {
			t.Fatalf("DialExitQUIC took %s; expected eager AMP dial + brief hold (<< 2s+2s windows)", elapsed)
		}
	})

	t.Run("fast_direct_still_beats_briefly_held_amp_winner", func(t *testing.T) {
		t.Parallel()
		const tok = "exit-direct-beats-amp-tok"
		pub, directAddr, stopSrv := startEchoQUICServer(t, tok)
		defer stopSrv()

		relayKey := testHostKey(t)
		relayPort, _ := startFakeExitGeneveRelay(t, relayKey, "amp-tok")

		rt := newNoRelayTransport()
		rt.RelayStreamFn = func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
			onOffer(link.RelayOffer{
				Name:          "amp-fast",
				VNI:           502,
				Token:         "bind-fast",
				TargetHostKey: authKeyLine(t, relayKey),
				PunchToken:    "amp-tok",
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			})
			return link.RelayResp{OK: true}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ec, err := DialExitQUIC(ctx, Config{
			Target:         "exit-direct-pref.tunn",
			StunPrimary:    "off",
			HeadStart:      150 * time.Millisecond,
			WanWindow:      700 * time.Millisecond,
			RelayTransport: rt,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					hostPub: pub,
					token:   tok,
					cands:   []link.Candidate{{Type: "host", Host: directAddr.IP.String(), Port: directAddr.Port}},
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("DialExitQUIC: %v", err)
		}
		defer ec.Close()
		if ec.PathKind != "direct" {
			t.Fatalf("PathKind = %q, want direct (brief hold should let fast direct win)", ec.PathKind)
		}
	})
}

func TestPeerRelayOnlyAndProbePeerRelayOnlySkipPunchReq(t *testing.T) {
	t.Parallel()

	t.Run("DialExitQUIC_PeerRelayOnly_skips_PunchReq", func(t *testing.T) {
		t.Parallel()
		targetKey := testHostKey(t)
		const punchTok = "pr-only-nopunch-tok"
		relayPort, _ := startFakeExitGeneveRelay(t, targetKey, punchTok)

		var punchCalls atomic.Int32
		rt := newNoRelayTransport()
		rt.StartPunchFn = func(context.Context) (link.RelayPunch, error) {
			punchCalls.Add(1)
			return nil, errors.New("StartPunch must not be called in PeerRelayOnly")
		}
		rt.RelayStreamFn = func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
			onOffer(link.RelayOffer{
				Name:          "amp-nopunch",
				VNI:           511,
				Token:         "bind-nopunch",
				TargetHostKey: authKeyLine(t, targetKey),
				PunchToken:    punchTok,
				Amp:           true,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relayPort}},
			})
			return link.RelayResp{OK: true}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ec, err := DialExitQUIC(ctx, Config{
			Target:         "exit-nopunch.tunn",
			StunPrimary:    "off",
			PeerRelayOnly:  true,
			RelayTransport: rt,
		})
		if err != nil {
			t.Fatalf("DialExitQUIC(PeerRelayOnly): %v", err)
		}
		defer ec.Close()
		if ec.PathKind != "peer-relay" || ec.RelayName != "amp-nopunch" {
			t.Fatalf("got (%q, %q), want (peer-relay, amp-nopunch)", ec.PathKind, ec.RelayName)
		}
		if got := punchCalls.Load(); got != 0 {
			t.Fatalf("StartPunch called %d times, want 0", got)
		}
	})

	t.Run("probePeerRelayOnly_skips_PunchReq", func(t *testing.T) {
		t.Parallel()
		node := startTestNode(t, testHostKey(t), "tok-pr-only", echoBackend)
		var punchCalls atomic.Int32
		tr := &stubRelayTransport{
			StartPunchFn: func(context.Context) (link.RelayPunch, error) {
				punchCalls.Add(1)
				return nil, errors.New("StartPunch must not be called in probePeerRelayOnly")
			},
			RelayStreamFn: func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				onOffer(peerRelayOffer("amp-direct-wan", "tok-pr-only", node))
				return link.RelayResp{OK: true}, nil
			},
		}
		r := newPeerRelayRunner(t, Config{
			Target:        "x",
			StunPrimary:   "off",
			UpgradeWindow: 2 * time.Second,
		}, tr)
		r.setPathTier(pathDirect)
		r.setRouteKind("direct-wan")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w, err := r.probePeerRelayOnly(ctx)
		if err != nil || w == nil {
			t.Fatalf("probePeerRelayOnly = (%v, %v), want winner", w, err)
		}
		defer w.close()
		if w.kind != "peer-relay" || w.relayName != "amp-direct-wan" {
			t.Fatalf("winner = (%q, %q), want (peer-relay, amp-direct-wan)", w.kind, w.relayName)
		}
		if got := punchCalls.Load(); got != 0 {
			t.Fatalf("StartPunch called %d times, want 0", got)
		}
	})
}
