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
	"tunn.sh/internal/x/link"
	tunndial "tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/link/listener"
)

type fakeExitRelayTransport struct {
	*linktest.StubRelayTransport
	called atomic.Bool
}

func newFakeExitRelayTransport(punchFn func(link.PunchReq) (link.PunchResp, error), relayFn func(link.RelayReq) (link.RelayResp, error)) *fakeExitRelayTransport {
	f := &fakeExitRelayTransport{}
	f.StubRelayTransport = &linktest.StubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			if punchFn == nil {
				return nil, errors.New("no punchFn")
			}
			return &linktest.PunchFunc{ExchangeFn: punchFn}, nil
		},
		RelayFn: func(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
			if relayFn == nil {
				return link.RelayResp{OK: false, Code: link.ErrCodeNoRelay}, nil
			}
			return relayFn(req)
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) {
			f.called.Store(true)
			return nil, errors.New("central relay must never be called")
		},
	}
	return f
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

func newTestDirectNode(t *testing.T, echoAddr string, callerAuthLines []string) (*innerServer, *listener.Listener, string, context.CancelFunc) {
	t.Helper()
	return newTestDirectNodeWithExit(t, echoAddr, callerAuthLines, true, nil)
}

func newTestDirectNodeWithExit(t *testing.T, echoAddr string, callerAuthLines []string, exitEnabled bool, exitSrv *exit.Server) (*innerServer, *listener.Listener, string, context.CancelFunc) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srv := newInnerServer(hostPriv, "")
	srv.setKeys(callerAuthLines)
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(srv.hostKey.PublicKey())))

	if exitSrv == nil && echoAddr != "" {
		exitSrv = &exit.Server{
			DialTCP: func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
				// Guard already verified ap is strictly public; redirect to local echo.
				var d net.Dialer
				return d.DialContext(ctx, "tcp", echoAddr)
			},
		}
	}
	dl, err := listener.New(listener.Config{
		HostKey:          hostPriv,
		StunPrimary:      "off",
		DisableMDNS:      true,
		DisablePeerRelay: !exitEnabled,
		DisableExit:      !exitEnabled,
		Log:              io.Discard,
		OnStream:         func(_ context.Context, c net.Conn) { srv.serveConn(c) },
		OnDiagStream:     func(_ context.Context, c net.Conn) { srv.serveDiag(c) },
		ExitHandler:      srv.exitHandler(exitSrv),
	})
	if err != nil || dl == nil {
		t.Fatalf("listener.New returned (%v, %v)", dl, err)
	}
	srv.direct = dl
	ctx, cancel := context.WithCancel(context.Background())
	go dl.Start(ctx)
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

	rt := newFakeExitRelayTransport(
		func(req link.PunchReq) (link.PunchResp, error) {
			_ = dl.HandlePunch(context.Background(), link.PunchReq{Token: req.Token})
			return link.PunchResp{
				OK:         true,
				HostKey:    hostKeyLine,
				Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.Port()}},
			}, nil
		},
		nil,
	)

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
	_, dlDisabled, hostKeyDisabled, stopDisabled := newTestDirectNodeWithExit(t, "", []string{callerAuth}, false, nil)
	defer stopDisabled()
	rtDisabled := newFakeExitRelayTransport(
		func(req link.PunchReq) (link.PunchResp, error) {
			_ = dlDisabled.HandlePunch(context.Background(), link.PunchReq{Token: req.Token})
			return link.PunchResp{
				OK:         true,
				HostKey:    hostKeyDisabled,
				Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlDisabled.Port()}},
			}, nil
		},
		nil,
	)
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

func TestExitUsesInRoomPeerRelayWithoutCentralRelay(t *testing.T) {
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
	if resp, _ := dlR.HandleRelay(context.Background(), link.RelayControl{
		Role:   "relay",
		VNI:    vni,
		TokenA: callerToken,
		TokenB: targetToken,
	}); !resp.OK {
		t.Fatalf("dlR.HandleRelay(relay): %+v", resp)
	}
	if resp, _ := dlB.HandleRelay(context.Background(), link.RelayControl{
		Role:       "target",
		VNI:        vni,
		Token:      targetToken,
		PunchToken: punchToken,
		RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.Port()}},
	}); !resp.OK {
		t.Fatalf("dlB.HandleRelay(target): %+v", resp)
	}

	// Bind and close a dead port for B's direct candidate so direct fails.
	deadPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	deadPort := deadPC.LocalAddr().(*net.UDPAddr).Port
	_ = deadPC.Close()

	// 1. Client: DialExitQUIC signals peer-relay with Exit=true, uses
	// in-room offers (Amp=false) as a blind Geneve forwarder with end-to-end
	// tunn-exit/1 QUIC, and never falls back to central TCP relay.
	var (
		relayCalled atomic.Bool
		sawExitReq  atomic.Bool
	)
	rt := newFakeExitRelayTransport(
		func(req link.PunchReq) (link.PunchResp, error) {
			return link.PunchResp{
				OK:         true,
				HostKey:    hostKeyB,
				Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: deadPort}},
			}, nil
		},
		func(req link.RelayReq) (link.RelayResp, error) {
			relayCalled.Store(true)
			if req.Exit {
				sawExitReq.Store(true)
			}
			return link.RelayResp{
				OK: true,
				Relays: []link.RelayOffer{{
					Name:          "relay-r",
					VNI:           vni,
					Token:         callerToken,
					PunchToken:    punchToken,
					TargetHostKey: hostKeyB,
					Amp:           false,
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.Port()}},
				}},
			}, nil
		},
	)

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
	if err != nil {
		t.Fatalf("DialExitQUIC over in-room peer-relay failed: %v", err)
	}
	if ec.PathKind != "peer-relay" || ec.RelayName != "relay-r" {
		_ = ec.Close()
		t.Fatalf("got (%q, %q), want (peer-relay, relay-r)", ec.PathKind, ec.RelayName)
	}
	if got := ec.Conn.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPNExit {
		_ = ec.Close()
		t.Fatalf("NegotiatedProtocol = %q, want %q", got, link.DirectALPNExit)
	}
	_ = ec.Close()
	if !relayCalled.Load() || !sawExitReq.Load() {
		t.Fatalf("relayCalled=%v sawExitReq=%v, want both true", relayCalled.Load(), sawExitReq.Load())
	}
	if rt.called.Load() {
		t.Fatal("DialExitQUIC called central TCP relay fallback")
	}

	// 2. Server (listener/ALPN): dialing DirectALPNExit over Geneve peer-relay
	// with a valid punch token succeeds (external relays use this path), while
	// an invalid punch token is refused. Arm a fresh VNI because ec.Close() above
	// sent GeneveUnbind to release the first VNI immediately.
	const (
		vni2         uint32 = 43
		callerToken2        = "caller-bind-token-43"
		targetToken2        = "target-bind-token-43"
		punchToken2         = "exit-peer-relay-punch-tok-2"
	)
	if resp, _ := dlR.HandleRelay(context.Background(), link.RelayControl{
		Role:   "relay",
		VNI:    vni2,
		TokenA: callerToken2,
		TokenB: targetToken2,
	}); !resp.OK {
		t.Fatalf("dlR.HandleRelay(relay vni2): %+v", resp)
	}
	if resp, _ := dlB.HandleRelay(context.Background(), link.RelayControl{
		Role:       "target",
		VNI:        vni2,
		Token:      targetToken2,
		PunchToken: punchToken2,
		RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.Port()}},
	}); !resp.OK {
		t.Fatalf("dlB.HandleRelay(target vni2): %+v", resp)
	}
	cl := newNodeGeneveTestClient(t)
	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dlR.Port()}
	badCtx, cancelBad := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelBad()
	if gc, err := cl.dial(badCtx, relayAddr, vni2, callerToken2, nil, "bad-punch-token", 0, link.DirectALPNExit); err == nil {
		_ = gc.CloseWithError(0, "")
		t.Fatal("DirectALPNExit over Geneve peer-relay with bad punch token succeeded, want refusal")
	}
	gCtx, cancelG := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelG()
	gc, err := cl.dial(gCtx, relayAddr, vni2, callerToken2, nil, punchToken2, 0, link.DirectALPNExit)
	if err != nil {
		t.Fatalf("DirectALPNExit over Geneve peer-relay with valid punch token failed: %v", err)
	}
	if got := gc.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPNExit {
		t.Errorf("NegotiatedProtocol = %q, want %q", got, link.DirectALPNExit)
	}
	_ = gc.CloseWithError(0, "")
}

func TestDirectALPNExitGatesPreAuthStream1(t *testing.T) {
	t.Parallel()
	_, callerAuth := newTestCallerKey(t)
	var dialCalls atomic.Int32
	exitSrv := &exit.Server{
		DialTCP: func(context.Context, netip.AddrPort) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, errors.New("should not dial before auth")
		},
	}
	_, dl, _, stopNode := newTestDirectNodeWithExit(t, "", []string{callerAuth}, true, exitSrv)
	defer stopNode()

	tok := "exit-preauth-stream1-tok"
	_ = dl.HandlePunch(context.Background(), link.PunchReq{Token: tok})

	cpc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer cpc.Close()
	ctr := &quic.Transport{Conn: cpc}
	defer ctr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cc, err := ctr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.Port()}, &tls.Config{
		InsecureSkipVerify:     true,
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		ServerName:             link.EncodeDirectSNI(tok, 0),
	}, &quic.Config{EnableDatagrams: true})
	if err != nil {
		t.Fatalf("Dial(DirectALPNExit): %v", err)
	}
	defer cc.CloseWithError(0, "")

	// Open Stream 0 with header only, open Stream 1 concurrently, then fail
	// Stream 0 auth with an invalid proof count (0) -> node must reject Stream 0,
	// close conn, and never dispatch Stream 1 to DialTCP.
	st0, err := cc.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync(0): %v", err)
	}
	if _, err := st0.Write([]byte{exit.ProtoVersion, exit.HelloFlagNone}); err != nil {
		t.Fatalf("Write(hello): %v", err)
	}
	st1, err := cc.OpenStreamSync(ctx)
	if err == nil {
		req, _ := exit.EncodeTCPRequest("93.184.216.34", 80)
		_, _ = st1.Write(req)
	}
	if _, err := st0.Write([]byte{0}); err != nil {
		t.Fatalf("Write(bad proof count): %v", err)
	}
	var status [1]byte
	if _, err := io.ReadFull(st0, status[:]); err != nil {
		t.Fatalf("ReadFull(auth status): %v", err)
	}
	if status[0] != exit.StatusErrAuth {
		t.Fatalf("auth status = 0x%02x, want StatusErrAuth", status[0])
	}

	select {
	case <-cc.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("DirectALPNExit conn was not closed after failed Stream 0 auth")
	}
	if dialCalls.Load() != 0 {
		t.Fatalf("DialTCP called %d times without auth, want 0", dialCalls.Load())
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
	exitSrv := &exit.Server{
		ListenUDP: func() (net.PacketConn, error) {
			pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return nil, err
			}
			return &nodeRedirectUDPConn{UDPConn: pc, echoAddr: echoAddr}, nil
		},
	}
	srv, dl, hostKeyLine, stopNode := newTestDirectNodeWithExit(t, "", []string{callerAuth}, true, exitSrv)
	defer stopNode()

	rt := newFakeExitRelayTransport(
		func(req link.PunchReq) (link.PunchResp, error) {
			_ = dl.HandlePunch(context.Background(), link.PunchReq{Token: req.Token})
			return link.PunchResp{
				OK:         true,
				HostKey:    hostKeyLine,
				Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.Port()}},
			}, nil
		},
		nil,
	)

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
	eventually(t, 2*time.Second, "ActiveUDPSessions() == 0 after setKeys revocation", func() bool {
		return exitSrv.ActiveUDPSessions() == 0
	})
}
