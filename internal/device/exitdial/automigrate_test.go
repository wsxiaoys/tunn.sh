package exitdial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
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
	"tunn.sh/internal/x/link/dial"
)

// startLoopbackExitConnAndSession spins up a minimal loopback QUIC exit server
// and returns an authenticated *dial.ExitConn + *exit.Session pair.
func startLoopbackExitConnAndSession(t *testing.T, pathKind string) (*dial.ExitConn, *exit.Session) {
	t.Helper()
	callerSigner, _ := testSignerAndHostKey(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	srvTLS := &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
		NextProtos:   []string{link.DirectALPNExit},
	}

	srvPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP(server): %v", err)
	}
	srvTR := &quic.Transport{Conn: srvPC}
	ln, err := srvTR.Listen(srvTLS, &quic.Config{
		MaxIncomingStreams:      64,
		EnableDatagrams:         true,
		DisablePathMTUDiscovery: true,
		InitialPacketSize:       1200,
	})
	if err != nil {
		_ = srvTR.Close()
		_ = srvPC.Close()
		t.Fatalf("quic Listen: %v", err)
	}

	callerWire := callerSigner.PublicKey().Marshal()
	callerFP := ssh.FingerprintSHA256(callerSigner.PublicKey())
	exitSrv := &exit.Server{}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		srvCancel()
		_ = ln.Close()
		_ = srvTR.Close()
		_ = srvPC.Close()
	})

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

	cliPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP(client): %v", err)
	}
	cliTR := &quic.Transport{Conn: cliPC}

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	qc, err := cliTR.Dial(dialCtx, srvPC.LocalAddr(), &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{link.DirectALPNExit},
	}, &quic.Config{
		EnableDatagrams:         true,
		DisablePathMTUDiscovery: true,
		InitialPacketSize:       1200,
	})
	if err != nil {
		_ = cliTR.Close()
		_ = cliPC.Close()
		t.Fatalf("quic Dial: %v", err)
	}

	sess, err := exit.DialSession(dialCtx, qc, pub, func(context.Context) ([]ssh.Signer, func(), error) {
		return []ssh.Signer{callerSigner}, nil, nil
	})
	if err != nil {
		_ = qc.CloseWithError(0, "")
		_ = cliTR.Close()
		_ = cliPC.Close()
		t.Fatalf("exit.DialSession: %v", err)
	}

	ec := &dial.ExitConn{
		Conn:     qc,
		PathKind: pathKind,
	}
	t.Cleanup(func() {
		_ = sess.Close()
		_ = ec.Close()
		_ = cliTR.Close()
		_ = cliPC.Close()
	})
	return ec, sess
}

func TestAutoMigrateOnConnectedCallbacksAndRoamSubscription(t *testing.T) {
	ec, sess := startLoopbackExitConnAndSession(t, "direct-wan")

	degraded := NewDegradedIPTracker(time.Minute)
	degradedRelays := NewDegradedRelayTracker(time.Minute)
	var logBuf bytes.Buffer

	roamCh := make(chan link.NetChange, 1)
	var (
		subCtx   context.Context
		released atomic.Bool
	)
	var captured dial.ExitMigrateConfig
	var configured atomic.Bool

	onConnected := AutoMigrateOnConnected(AutoMigrateOptions{
		Target:         "home-exit",
		Degraded:       degraded,
		DegradedRelays: degradedRelays,
		SubscribeRoam: func(ctx context.Context) (<-chan link.NetChange, func()) {
			subCtx = ctx
			return roamCh, func() { released.Store(true) }
		},
		Configure: func(mcfg *dial.ExitMigrateConfig) {
			configured.Store(true)
			captured = *mcfg
			// Prevent background polling from interfering with direct callback assertions.
			mcfg.EnablePortHop = false
			mcfg.RoamCh = nil
		},
		Log:       &logBuf,
		LogPrefix: "tunn up",
	})

	release := onConnected(ec, sess)
	if !configured.Load() {
		t.Fatal("expected Configure to be called")
	}
	if subCtx != ec.Conn.Context() {
		t.Fatalf("SubscribeRoam received ctx %v, want ec.Conn.Context()", subCtx)
	}
	if release == nil {
		t.Fatal("expected non-nil release func when SubscribeRoam is set")
	}
	if captured.RoamCh != roamCh {
		t.Fatal("expected RoamCh to be wired from SubscribeRoam")
	}
	if !captured.CloseOnRoamFail {
		t.Fatal("expected CloseOnRoamFail=true when SubscribeRoam is set")
	}
	if !captured.EnablePortHop {
		t.Fatal("expected EnablePortHop=true by default")
	}
	if !captured.CloseOnPortHopExhausted {
		t.Fatal("expected CloseOnPortHopExhausted=true")
	}

	// OnMigrated updates sess.SetPathKind(ec.PathKind) and logs.
	sess.SetMaxDatagramSize(500)
	if got := sess.MaxDatagramSize(); got != 500 {
		t.Fatalf("precondition MaxDatagramSize = %d, want 500", got)
	}
	captured.OnMigrated(12 * time.Millisecond)
	if want := exit.InitialMaxDatagramSize("direct-wan"); sess.MaxDatagramSize() != want {
		t.Fatalf("after OnMigrated MaxDatagramSize = %d, want %d", sess.MaxDatagramSize(), want)
	}

	// OnPortHopExhausted marks ec.PeerIP() degraded for the normalized target.
	captured.OnPortHopExhausted(250*time.Millisecond, 0.25)
	gotSkipped := degraded.SkippedIPs("home-exit.tunn")
	wantIP := netip.MustParseAddr("127.0.0.1")
	if len(gotSkipped) != 1 || gotSkipped[0] != wantIP {
		t.Fatalf("after OnPortHopExhausted SkippedIPs = %v, want [%v]", gotSkipped, wantIP)
	}

	// OnFailed clears both Degraded and DegradedRelays.
	degradedRelays.Mark("home-exit.tunn", "relay-a")
	if got := degradedRelays.Excluded("home-exit.tunn"); len(got) != 1 {
		t.Fatalf("precondition Excluded = %v, want 1 relay", got)
	}
	captured.OnFailed(errors.New("probe timed out"))
	if got := degraded.SkippedIPs("home-exit.tunn"); len(got) != 0 {
		t.Fatalf("after OnFailed SkippedIPs = %v, want empty", got)
	}
	if got := degradedRelays.Excluded("home-exit.tunn"); len(got) != 0 {
		t.Fatalf("after OnFailed Excluded = %v, want empty", got)
	}

	// Release callback delegates to SubscribeRoam's release func.
	release()
	if !released.Load() {
		t.Fatal("expected returned release func to invoke SubscribeRoam release")
	}

	logs := logBuf.String()
	for _, wantSub := range []string{
		"tunn up: exit QUIC migrated target=home-exit.tunn",
		"tunn up: exit QUIC port-hop exhausted target=home-exit.tunn ip=127.0.0.1",
		"tunn up: exit QUIC roam migrate failed target=home-exit.tunn",
	} {
		if !strings.Contains(logs, wantSub) {
			t.Errorf("logs missing %q; got:\n%s", wantSub, logs)
		}
	}
}

func TestAutoMigrateOnConnectedWithoutSubscribeRoamAndNilSession(t *testing.T) {
	t.Setenv("TUNN_EXIT_PORT_HOP", "0")
	ec, _ := startLoopbackExitConnAndSession(t, "direct")

	var captured dial.ExitMigrateConfig
	release := AttachAutoMigrate(ec, nil, AutoMigrateOptions{
		Target: "mobile-exit",
		Configure: func(mcfg *dial.ExitMigrateConfig) {
			captured = *mcfg
		},
	})
	if release != nil {
		t.Fatal("expected nil release func when SubscribeRoam is nil")
	}
	if captured.RoamCh != nil {
		t.Fatal("expected nil RoamCh when SubscribeRoam is nil")
	}
	if captured.CloseOnRoamFail {
		t.Fatal("expected CloseOnRoamFail=false when SubscribeRoam is nil")
	}
	if captured.EnablePortHop {
		t.Fatal("expected EnablePortHop=false when TUNN_EXIT_PORT_HOP=0")
	}
	// Invoking callbacks with nil sess and nil trackers must not panic.
	captured.OnMigrated(5 * time.Millisecond)
	captured.OnPortHopExhausted(100*time.Millisecond, 0.1)
	captured.OnFailed(errors.New("boom"))
}

func TestAutoMigrateOnConnectedSkipsNonDirectAndNilConn(t *testing.T) {
	ecPeerRelay, sess := startLoopbackExitConnAndSession(t, "peer-relay")
	ecRelay, _ := startLoopbackExitConnAndSession(t, "relay")
	ecEmpty, _ := startLoopbackExitConnAndSession(t, "")

	cases := []struct {
		name string
		ec   *dial.ExitConn
	}{
		{name: "peer-relay", ec: ecPeerRelay},
		{name: "relay", ec: ecRelay},
		{name: "empty-pathkind", ec: ecEmpty},
		{name: "nil-exitconn", ec: nil},
		{name: "nil-quic-conn", ec: &dial.ExitConn{PathKind: "direct"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var subscribed, configured atomic.Bool
			release := AutoMigrateOnConnected(AutoMigrateOptions{
				Target: "exit-node",
				SubscribeRoam: func(context.Context) (<-chan link.NetChange, func()) {
					subscribed.Store(true)
					return make(chan link.NetChange, 1), func() {}
				},
				Configure: func(*dial.ExitMigrateConfig) {
					configured.Store(true)
				},
			})(tc.ec, sess)
			if release != nil {
				t.Fatalf("%s: expected nil release func", tc.name)
			}
			if subscribed.Load() {
				t.Fatalf("%s: SubscribeRoam must not be called", tc.name)
			}
			if configured.Load() {
				t.Fatalf("%s: Configure must not be called", tc.name)
			}
		})
	}
}
