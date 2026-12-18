package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/proto"
	tunndial "tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/geneve"
)

type fakeExitRelayTransport struct {
	punchFn func(req proto.PunchReq) (proto.PunchResp, error)
	relayFn func(req proto.RelayReq) (proto.RelayResp, error)
	called  atomic.Bool
}

type fakeExitPunch struct {
	fn func(proto.PunchReq) (proto.PunchResp, error)
}

func (p *fakeExitPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) { return p.fn(req) }
func (p *fakeExitPunch) Close() error                                         { return nil }

func (f *fakeExitRelayTransport) StartPunch(context.Context) (tunndial.RelayPunch, error) {
	if f.punchFn == nil {
		return nil, errors.New("no punchFn")
	}
	return &fakeExitPunch{fn: f.punchFn}, nil
}

func (f *fakeExitRelayTransport) Relay(_ context.Context, req proto.RelayReq) (proto.RelayResp, error) {
	if f.relayFn == nil {
		return proto.RelayResp{OK: false, Code: proto.ErrCodeNoRelay}, nil
	}
	return f.relayFn(req)
}

func (f *fakeExitRelayTransport) DialRelay(context.Context) (tunndial.Duplex, error) {
	f.called.Store(true)
	return nil, errors.New("central relay must never be called")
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

func newTestCallerKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	authLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey())))
	return s, authLine
}

func newTestDirectNode(t *testing.T, echoAddr string, callerAuthLines []string) (*innerServer, *directLink, string, context.CancelFunc) {
	t.Helper()
	return newTestDirectNodeWithExit(t, echoAddr, callerAuthLines, true)
}

func newTestDirectNodeWithExit(t *testing.T, echoAddr string, callerAuthLines []string, exitEnabled bool) (*innerServer, *directLink, string, context.CancelFunc) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srv := newInnerServer(hostPriv, "")
	srv.setKeys(callerAuthLines)
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(srv.hostKey.PublicKey())))

	dl, err := listenDirectWithExit(srv, io.Discard, StunConfig{Primary: "off"}, exitEnabled, 0)
	if err != nil || dl == nil {
		t.Fatalf("listenDirectWithExit returned (%v, %v)", dl, err)
	}
	if echoAddr != "" {
		dl.exitSrv = &exit.Server{
			DialTCP: func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
				// Guard already verified ap is strictly public; redirect to local echo.
				var d net.Dialer
				return d.DialContext(ctx, "tcp", echoAddr)
			},
		}
	}
	srv.direct = dl
	ctx, cancel := context.WithCancel(context.Background())
	go dl.serve(ctx)
	return srv, dl, hostKeyLine, func() {
		cancel()
		_ = dl.Close()
	}
}

func TestExitDirectEchoGuardRevocationAndDisabled(t *testing.T) {
	t.Parallel()
	echoAddr, stopEcho := startLocalTCPEcho(t)
	defer stopEcho()

	callerSigner, callerAuth := newTestCallerKey(t)
	srv, dl, hostKeyLine, stopNode := newTestDirectNode(t, echoAddr, []string{callerAuth})
	defer stopNode()

	rt := &fakeExitRelayTransport{
		punchFn: func(req proto.PunchReq) (proto.PunchResp, error) {
			dl.tokens.add(req.Token)
			return proto.PunchResp{
				OK:         true,
				HostKey:    hostKeyLine,
				Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.port}},
			}, nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ec, err := tunndial.DialExitQUIC(ctx, tunndial.Config{
		Target:         "exit-box.tunn",
		StunPrimary:    "off",
		RelayTransport: rt,
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(direct): %v", err)
	}
	defer ec.Close()
	if ec.PathKind != "direct" {
		t.Fatalf("PathKind = %q, want direct", ec.PathKind)
	}

	signers := func(context.Context) ([]ssh.Signer, func(), error) {
		return []ssh.Signer{callerSigner}, func() {}, nil
	}
	sess, err := exit.DialSession(ctx, ec.Conn, nil, signers)
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()

	// 1. Public-IP echo succeeds through real production guard.
	c, err := sess.DialTCP(ctx, "93.184.216.34", 80)
	if err != nil {
		t.Fatalf("DialTCP(93.184.216.34): %v", err)
	}
	msg := []byte("hello over direct exit")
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

	// 2. Real production guard rejects loopback, RFC1918, metadata, CGNAT, benchmark, multicast.
	for _, bad := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.1", "100.64.0.1", "198.18.0.1", "224.0.0.1"} {
		if _, err := sess.DialTCP(ctx, bad, 80); !errors.Is(err, exit.ErrAddrNotAllowed) {
			t.Errorf("DialTCP(%s) = %v, want ErrAddrNotAllowed", bad, err)
		}
	}

	// 3. Revoking caller key via setKeys closes the live exit conn immediately.
	srv.setKeys(nil)
	select {
	case <-ec.Conn.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("live exit conn was not closed after setKeys revocation")
	}
	if _, err := sess.DialTCP(ctx, "93.184.216.34", 80); err == nil {
		t.Error("DialTCP after revocation succeeded, want error")
	}

	// 4. Non-StreamRelay node (exitEnabled == false, i.e. NoRelay: true / --peer-relay=false)
	// refuses DirectALPNExit at the TLS handshake before Stream 0 is ever opened.
	_, dlDisabled, hostKeyDisabled, stopDisabled := newTestDirectNodeWithExit(t, "", []string{callerAuth}, false)
	defer stopDisabled()
	rtDisabled := &fakeExitRelayTransport{
		punchFn: func(req proto.PunchReq) (proto.PunchResp, error) {
			dlDisabled.tokens.add(req.Token)
			return proto.PunchResp{
				OK:         true,
				HostKey:    hostKeyDisabled,
				Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlDisabled.port}},
			}, nil
		},
	}
	ec2, err := tunndial.DialExitQUIC(ctx, tunndial.Config{
		Target:         "exit-box.tunn",
		StunPrimary:    "off",
		RelayTransport: rtDisabled,
	})
	if err == nil {
		_ = ec2.Close()
		t.Fatal("DialExitQUIC(exitEnabled=false) succeeded, want TLS/ALPN refusal error")
	}
	if rtDisabled.called.Load() {
		t.Fatal("central relay fallback was called")
	}
}

func TestExitRefusesPeerRelay(t *testing.T) {
	t.Parallel()
	echoAddr, stopEcho := startLocalTCPEcho(t)
	defer stopEcho()

	_, callerAuth := newTestCallerKey(t)

	// Node R: in-room peer relay.
	_, dlR, _, stopR := newTestDirectNode(t, "", nil)
	defer stopR()

	// Node B: exit target (unreachable directly; reachable only via Geneve peer relay R).
	_, dlB, hostKeyB, stopB := newTestDirectNode(t, echoAddr, []string{callerAuth})
	defer stopB()

	const (
		vni         uint32 = 42
		callerToken        = "caller-bind-token-42"
		targetToken        = "target-bind-token-42"
		punchToken         = "exit-peer-relay-punch-tok"
	)

	// Arm Geneve pair on R and bind B -> R (mirroring server StreamRelay signaling).
	if _, ok := dlR.relays.install(vni, callerToken, targetToken, nil, nil, 0, 0); !ok {
		t.Fatal("dlR.relays.install failed")
	}
	dlB.tokens.add(punchToken)
	go dlB.bindRelay(proto.RelayControl{
		Role:       "target",
		VNI:        vni,
		Token:      targetToken,
		PunchToken: punchToken,
		RelayCands: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.port}},
	})

	// Bind and close a dead port for B's direct candidate so direct fails.
	deadPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	deadPort := deadPC.LocalAddr().(*net.UDPAddr).Port
	_ = deadPC.Close()

	// 1. Client: DialExitQUIC must never attempt peer-relay even when direct fails.
	var relayCalled atomic.Bool
	rt := &fakeExitRelayTransport{
		punchFn: func(req proto.PunchReq) (proto.PunchResp, error) {
			return proto.PunchResp{
				OK:         true,
				HostKey:    hostKeyB,
				Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: deadPort}},
			}, nil
		},
		relayFn: func(req proto.RelayReq) (proto.RelayResp, error) {
			relayCalled.Store(true)
			return proto.RelayResp{
				OK: true,
				Relays: []proto.RelayOffer{{
					Name:          "relay-r",
					VNI:           vni,
					Token:         callerToken,
					PunchToken:    punchToken,
					TargetHostKey: hostKeyB,
					Candidates:    []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.port}},
				}},
			}, nil
		},
	}

	dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelDial()
	ec, err := tunndial.DialExitQUIC(dialCtx, tunndial.Config{
		Target:          "exit-b.tunn",
		StunPrimary:     "off",
		HeadStart:       30 * time.Millisecond,
		WanWindow:       30 * time.Millisecond,
		PeerRelayWindow: 1 * time.Second,
		RelayTransport:  rt,
	})
	if err == nil {
		_ = ec.Close()
		t.Fatal("DialExitQUIC succeeded over peer-relay, want error")
	}
	if relayCalled.Load() {
		t.Fatal("DialExitQUIC called peer-relay signaling, want direct-only")
	}
	if rt.called.Load() {
		t.Fatal("DialExitQUIC called central TCP relay fallback")
	}

	// 2. Server (listener/ALPN): dialing DirectALPNExit over Geneve peer-relay
	// must be refused by B's relayLn TLS handshake.
	cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer cpc.Close()
	cClosed := make(chan struct{})
	defer close(cClosed)
	writeTo := func(b []byte, dst net.Addr) (int, error) {
		return cpc.WriteTo(b, dst)
	}
	gpc := geneve.NewPacketConn(writeTo, cpc.LocalAddr, cClosed)
	defer gpc.Close()
	binder := geneve.NewBinder(writeTo, cClosed)
	go func() {
		buf := make([]byte, 65536)
		for {
			n, from, err := cpc.ReadFrom(buf)
			if err != nil {
				return
			}
			et, v, ok := proto.ParseGeneveHeader(buf[:n])
			if !ok {
				continue
			}
			payload := buf[proto.GeneveHeaderLen:n]
			switch et {
			case proto.GeneveProtoControl:
				binder.HandleControl(v, from, payload)
			case proto.GeneveProtoQUIC:
				if ap, ok := geneve.UDPAddrPort(from); ok {
					gpc.Deliver(v, ap, payload)
				}
			}
		}
	}()

	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dlR.port}
	bindCtx, cancelBind := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelBind()
	if err := binder.Bind(bindCtx, relayAddr, vni, callerToken, true); err != nil {
		t.Fatalf("caller Geneve Bind: %v", err)
	}

	gtr := &quic.Transport{Conn: gpc}
	defer gtr.Close()
	ap, _ := geneve.UDPAddrPort(relayAddr)
	gaddr := geneve.NewAddr(ap, vni)
	gCtx, cancelG := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelG()
	if gc, err := gtr.Dial(gCtx, gaddr, &tls.Config{
		InsecureSkipVerify:     true,
		NextProtos:             []string{proto.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		ServerName:             proto.EncodeDirectSNI(punchToken, 0),
	}, relayQUICListenerConfig()); err == nil {
		_ = gc.CloseWithError(0, "")
		t.Fatal("DirectALPNExit over Geneve peer-relay succeeded, want TLS/ALPN refusal")
	}

	// 3. Server (handleExitQUIC defense-in-depth): pathKind == "peer-relay"
	// returns immediately without consuming the punch token.
	directTok := "exit-handle-peer-relay-reject-tok"
	dlB.tokens.add(directTok)
	dlB.handleExitQUIC(context.Background(), nil, quic.ConnectionState{
		TLS: tls.ConnectionState{ServerName: proto.EncodeDirectSNI(directTok, 0)},
	}, "peer-relay")
	if !dlB.tokens.valid(directTok) {
		t.Fatal("handleExitQUIC(peer-relay) consumed punch token instead of returning immediately")
	}
}

func TestDirectALPN3RefusesSecondStream(t *testing.T) {
	t.Parallel()
	_, dl, _, stopNode := newTestDirectNode(t, "", nil)
	defer stopNode()

	tok := "alpn3-second-stream-tok"
	dl.tokens.add(tok)

	cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer cpc.Close()
	ctr := &quic.Transport{Conn: cpc}
	defer ctr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cc, err := ctr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN3},
		MinVersion:         tls.VersionTLS13,
		ServerName:         proto.EncodeDirectSNI(tok, 0),
	}, quicConfig())
	if err != nil {
		t.Fatalf("Dial(DirectALPN3): %v", err)
	}
	defer cc.CloseWithError(0, "")

	// Open Stream 0 (valid single stream for DirectALPN3) and write a byte so AcceptStream wakes.
	st0, err := cc.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync(0): %v", err)
	}
	if _, err := st0.Write([]byte("SSH-2.0-test\r\n")); err != nil {
		t.Fatalf("Write(st0): %v", err)
	}

	// Open a 2nd stream on DirectALPN3 — node's watchCtx watcher must refuse and close conn.
	st1, err := cc.OpenStreamSync(ctx)
	if err == nil {
		_, _ = st1.Write([]byte("second stream"))
	}

	select {
	case <-cc.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("DirectALPN3 conn was not closed after opening a 2nd stream")
	}
}

func TestDirectALPNExitRefusesPreAuthStream1(t *testing.T) {
	t.Parallel()
	_, callerAuth := newTestCallerKey(t)
	_, dl, _, stopNode := newTestDirectNode(t, "", []string{callerAuth})
	defer stopNode()

	tok := "exit-preauth-stream1-tok"
	dl.tokens.add(tok)

	cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer cpc.Close()
	ctr := &quic.Transport{Conn: cpc}
	defer ctr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cc, err := ctr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, &tls.Config{
		InsecureSkipVerify:     true,
		NextProtos:             []string{proto.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		ServerName:             proto.EncodeDirectSNI(tok, 0),
	}, quicConfig())
	if err != nil {
		t.Fatalf("Dial(DirectALPNExit): %v", err)
	}
	defer cc.CloseWithError(0, "")

	// Open Stream 0, send hello, read challenge, do NOT finish auth.
	st0, err := cc.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync(0): %v", err)
	}
	if _, err := st0.Write([]byte{exit.ProtoVersion, exit.HelloFlagNone}); err != nil {
		t.Fatalf("Write(hello): %v", err)
	}
	var chal [2 + exit.AuthNonceLen]byte
	if _, err := io.ReadFull(st0, chal[:]); err != nil {
		t.Fatalf("ReadFull(challenge): %v", err)
	}

	// Open Stream 1 before Stream 0 auth completes — node must refuse and close conn.
	st1, err := cc.OpenStreamSync(ctx)
	if err == nil {
		req, _ := exit.EncodeTCPRequest("93.184.216.34", 80)
		_, _ = st1.Write(req)
	}

	select {
	case <-cc.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("DirectALPNExit conn was not closed after opening Stream 1 pre-auth")
	}
}

type nodeRedirectUDPConn struct {
	*net.UDPConn
	echoAddr *net.UDPAddr
}

func (c *nodeRedirectUDPConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return c.UDPConn.WriteTo(p, c.echoAddr)
}

func startLocalUDPEcho(t *testing.T) (*net.UDPAddr, func()) {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, raddr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteToUDP(buf[:n], raddr)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr), func() { _ = pc.Close() }
}

func TestExitDirectUDPAndRevocation(t *testing.T) {
	t.Parallel()

	echoAddr, stopEcho := startLocalUDPEcho(t)
	defer stopEcho()

	callerSigner, callerAuth := newTestCallerKey(t)
	srv, dl, hostKeyLine, stopNode := newTestDirectNode(t, "", []string{callerAuth})
	defer stopNode()

	exitSrv := &exit.Server{
		ListenUDP: func() (net.PacketConn, error) {
			pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return nil, err
			}
			return &nodeRedirectUDPConn{UDPConn: pc, echoAddr: echoAddr}, nil
		},
	}
	dl.exitSrv = exitSrv

	rt := &fakeExitRelayTransport{
		punchFn: func(req proto.PunchReq) (proto.PunchResp, error) {
			dl.tokens.add(req.Token)
			return proto.PunchResp{
				OK:         true,
				HostKey:    hostKeyLine,
				Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.port}},
			}, nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ec, err := tunndial.DialExitQUIC(ctx, tunndial.Config{
		Target:         "exit-udp.tunn",
		StunPrimary:    "off",
		RelayTransport: rt,
	})
	if err != nil {
		t.Fatalf("DialExitQUIC: %v", err)
	}
	defer ec.Close()

	sess, err := exit.DialSession(ctx, ec.Conn, nil, func(context.Context) ([]ssh.Signer, func(), error) {
		return []ssh.Signer{callerSigner}, func() {}, nil
	})
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()
	sess.SetPathKind(ec.PathKind)

	u, err := sess.OpenUDP()
	if err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte("NODE-UDP-FRAG-"), 200) // 2800 bytes
	if err := u.SendTo("93.184.216.34", 5353, large); err != nil {
		t.Fatalf("SendTo: %v", err)
	}
	_, got, err := u.Receive(ctx)
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if !bytes.Equal(got, large) {
		t.Fatalf("echo mismatch: len %d vs %d", len(got), len(large))
	}
	if exitSrv.ActiveUDPSessions() != 1 {
		t.Fatalf("ActiveUDPSessions() = %d, want 1", exitSrv.ActiveUDPSessions())
	}

	// Revoking caller key via setKeys must close the QUIC conn and reclaim the UDP socket.
	srv.setKeys(nil)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if exitSrv.ActiveUDPSessions() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if exitSrv.ActiveUDPSessions() != 0 {
		t.Fatalf("ActiveUDPSessions() after setKeys revocation = %d, want 0", exitSrv.ActiveUDPSessions())
	}
}
