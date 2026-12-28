package listener

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
)

type recordingExitHandler struct {
	calls    atomic.Int32
	pathCh   chan string
	payloadC chan []byte
}

func newRecordingExitHandler() *recordingExitHandler {
	return &recordingExitHandler{
		pathCh:   make(chan string, 4),
		payloadC: make(chan []byte, 4),
	}
}

func (h *recordingExitHandler) ServeExit(_ context.Context, _ *quic.Conn, stream0 *quic.Stream, pathKind string, releaseAuth func()) {
	h.calls.Add(1)
	h.pathCh <- pathKind
	buf := make([]byte, 16)
	n, _ := stream0.Read(buf)
	if n > 0 {
		h.payloadC <- append([]byte(nil), buf[:n]...)
	}
	if releaseAuth != nil {
		releaseAuth()
	}
	_ = stream0.Close()
}

// dialRelayedExit completes a Geneve 3-way bind with relayAddr and performs a
// DirectALPNExit ("tunn-exit/1") QUIC handshake to the relayed listener.
func dialRelayedExit(t *testing.T, ctx context.Context, relayAddr *net.UDPAddr, vni uint32, bindTok string, targetPub ed25519.PublicKey, punchTok string) (*quic.Conn, func()) {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	gpc := geneve.NewPacketConn(pc.WriteTo, pc.LocalAddr, stop)
	binder := geneve.NewBinder(pc.WriteTo, stop)
	tr := &quic.Transport{Conn: gpc}

	go func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			raw := buf[:n]
			et, pktVNI, ok := link.ParseGeneveHeader(raw)
			if !ok {
				continue
			}
			switch et {
			case link.GeneveProtoControl:
				binder.HandleControl(pktVNI, from, raw[link.GeneveHeaderLen:])
			case link.GeneveProtoQUIC:
				if ap, ok := geneve.UDPAddrPort(from); ok {
					gpc.Deliver(pktVNI, ap, raw[link.GeneveHeaderLen:])
				}
			}
		}
	}()

	cleanup := func() {
		close(stop)
		_ = tr.Close()
		_ = gpc.Close()
		_ = pc.Close()
	}

	if err := binder.Bind(ctx, relayAddr, vni, bindTok, true); err != nil {
		cleanup()
		t.Fatalf("geneve bind: %v", err)
	}

	ap, ok := geneve.UDPAddrPort(relayAddr)
	if !ok {
		cleanup()
		t.Fatal("invalid relay addr")
	}
	tlsConf := &tls.Config{
		InsecureSkipVerify:     true,
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(targetPub) {
				return errors.New("cert mismatch")
			}
			return nil
		},
	}
	if punchTok != "" {
		tlsConf.ServerName = link.EncodeDirectSNI(punchTok, 0)
	}
	qconn, err := tr.Dial(ctx, geneve.NewAddr(ap, vni), tlsConf, &quic.Config{
		EnableDatagrams:         true,
		DisablePathMTUDiscovery: true,
		InitialPacketSize:       1200,
	})
	if err != nil {
		cleanup()
		return nil, nil
	}
	return qconn, func() {
		_ = qconn.CloseWithError(0, "")
		cleanup()
	}
}

func setupRelayedExitPair(t *testing.T, disableExit bool) (*Listener, *Listener, ed25519.PublicKey, *recordingExitHandler, *net.UDPAddr, uint32, string, string) {
	t.Helper()
	dlR := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	targetKey := hostKey(t)
	targetPub := targetKey.Public().(ed25519.PublicKey)
	handler := newRecordingExitHandler()
	dlB := startListenerCfg(t, Config{
		HostKey:     targetKey,
		Stun:        StunConfig{Primary: "off"},
		DisableMDNS: true,
		DisableExit: disableExit,
		ExitHandler: handler,
		Log:         io.Discard,
	})

	const (
		vni      uint32 = 501
		tokA            = "caller-bind-501"
		tokB            = "target-bind-501"
		punchTok        = "relayed-exit-punch-tok"
	)
	if resp, _ := dlR.HandleRelay(context.Background(), link.RelayControl{
		Role:   "relay",
		VNI:    vni,
		TokenA: tokA,
		TokenB: tokB,
	}); !resp.OK {
		t.Fatalf("dlR.HandleRelay(relay): %+v", resp)
	}
	if resp, _ := dlB.HandleRelay(context.Background(), link.RelayControl{
		Role:       "target",
		VNI:        vni,
		Token:      tokB,
		PunchToken: punchTok,
		RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.Port()}},
	}); !resp.OK {
		t.Fatalf("dlB.HandleRelay(target): %+v", resp)
	}
	relayAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dlR.Port()}
	return dlR, dlB, targetPub, handler, relayAddr, vni, tokA, punchTok
}

func TestRelayedExitQUICServedWithValidPunchToken(t *testing.T) {
	t.Parallel()
	_, _, targetPub, handler, relayAddr, vni, tokA, punchTok := setupRelayedExitPair(t, false)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	qconn, cleanup := dialRelayedExit(t, ctx, relayAddr, vni, tokA, targetPub, punchTok)
	if qconn == nil {
		t.Fatal("dialRelayedExit failed with valid punch token")
	}
	defer cleanup()

	if got := qconn.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPNExit {
		t.Fatalf("NegotiatedProtocol = %q, want %q", got, link.DirectALPNExit)
	}
	st0, err := qconn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	if _, err := st0.Write([]byte("hi")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	select {
	case gotPath := <-handler.pathCh:
		if gotPath != "peer-relay" {
			t.Errorf("ServeExit pathKind = %q, want peer-relay", gotPath)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ExitHandler.ServeExit")
	}
	select {
	case payload := <-handler.payloadC:
		if string(payload) != "hi" {
			t.Errorf("Stream 0 payload = %q, want %q", payload, "hi")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Stream 0 payload")
	}
}

func TestRelayedExitQUICRefusesBadAndSpentTokens(t *testing.T) {
	t.Parallel()
	dlR, dlB, targetPub, handler, relayAddr, vni, tokA, punchTok := setupRelayedExitPair(t, false)

	// 1. Missing punch token must be refused at TLS handshake.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel1()
	if qconn, cleanup := dialRelayedExit(t, ctx1, relayAddr, vni, tokA, targetPub, ""); qconn != nil {
		cleanup()
		t.Fatal("dialRelayedExit without punch token succeeded, want refusal")
	}
	if handler.calls.Load() != 0 {
		t.Fatalf("ExitHandler called %d times without token, want 0", handler.calls.Load())
	}

	// 2. Wrong punch token must be refused at TLS handshake.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if qconn, cleanup := dialRelayedExit(t, ctx2, relayAddr, vni, tokA, targetPub, "wrong-token"); qconn != nil {
		cleanup()
		t.Fatal("dialRelayedExit with wrong punch token succeeded, want refusal")
	}
	if handler.calls.Load() != 0 {
		t.Fatalf("ExitHandler called %d times with wrong token, want 0", handler.calls.Load())
	}

	// 3. Valid punch token succeeds once and burns the token on Stream 0.
	ctx3, cancel3 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel3()
	qconn, cleanup := dialRelayedExit(t, ctx3, relayAddr, vni, tokA, targetPub, punchTok)
	if qconn == nil {
		t.Fatal("dialRelayedExit failed with valid punch token")
	}
	st0, err := qconn.OpenStreamSync(ctx3)
	if err != nil {
		cleanup()
		t.Fatalf("OpenStreamSync: %v", err)
	}
	_, _ = st0.Write([]byte("ok"))
	select {
	case <-handler.pathCh:
	case <-time.After(3 * time.Second):
		cleanup()
		t.Fatal("timed out waiting for first ServeExit")
	}
	cleanup()

	// 4. Reusing the spent punch token must be refused (over a fresh VNI since
	// closing step 3'''s connection unbound the original VNI via GeneveUnbind).
	const vni2 uint32 = 0x778898
	const tokA2, tokB2 = "exit-relay-token-a-2", "exit-relay-token-b-2"
	if resp, _ := dlR.HandleRelay(context.Background(), link.RelayControl{
		Role:   "relay",
		VNI:    vni2,
		TokenA: tokA2,
		TokenB: tokB2,
	}); !resp.OK {
		t.Fatalf("dlR.HandleRelay(relay vni2): %+v", resp)
	}
	if resp, _ := dlB.HandleRelay(context.Background(), link.RelayControl{
		Role:       "target",
		VNI:        vni2,
		Token:      tokB2,
		PunchToken: "unused-fresh-token",
		RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.Port()}},
	}); !resp.OK {
		t.Fatalf("dlB.HandleRelay(target vni2): %+v", resp)
	}
	ctx4, cancel4 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel4()
	if qconn2, cleanup2 := dialRelayedExit(t, ctx4, relayAddr, vni2, tokA2, targetPub, punchTok); qconn2 != nil {
		cleanup2()
		t.Fatal("dialRelayedExit with spent punch token succeeded, want refusal")
	}
	if handler.calls.Load() != 1 {
		t.Fatalf("ExitHandler called %d times after spent token, want 1", handler.calls.Load())
	}
}

func TestRelayedExitQUICRefusesWhenDisableExit(t *testing.T) {
	t.Parallel()
	_, _, targetPub, handler, relayAddr, vni, tokA, punchTok := setupRelayedExitPair(t, true)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if qconn, cleanup := dialRelayedExit(t, ctx, relayAddr, vni, tokA, targetPub, punchTok); qconn != nil {
		cleanup()
		t.Fatal("dialRelayedExit succeeded with DisableExit=true, want refusal")
	}
	if handler.calls.Load() != 0 {
		t.Fatalf("ExitHandler called %d times with DisableExit=true, want 0", handler.calls.Load())
	}
}
