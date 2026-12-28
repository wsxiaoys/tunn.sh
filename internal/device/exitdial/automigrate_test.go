package exitdial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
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
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
)

// startLoopbackExitConnAndSession spins up a minimal loopback QUIC exit server
// and returns an authenticated *dial.ExitConn + *exit.Session pair.
func startLoopbackExitConnAndSession(t *testing.T, pathKind string) (*dial.ExitConn, *exit.Session) {
	t.Helper()
	callerSigner, _ := testSignerAndHostKey(t)
	targetPriv := linktest.TestHostKey(t)
	pub := targetPriv.Public().(ed25519.PublicKey)
	port := startTestExitServer(t, testExitServerOpts{
		targetPriv:   targetPriv,
		callerSigner: callerSigner,
	})

	cliPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP(client): %v", err)
	}
	cliTR := &quic.Transport{Conn: cliPC}

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dialCancel()
	qc, err := cliTR.Dial(dialCtx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}, &tls.Config{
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

	ec := &dial.ExitConn{Conn: qc, PathKind: pathKind}
	t.Cleanup(func() {
		_ = sess.Close()
		_ = ec.Close()
		_ = cliTR.Close()
		_ = cliPC.Close()
	})
	return ec, sess
}

func TestAutoMigrateOnConnectedCallbacksAndRoamSubscription(t *testing.T) {
	t.Parallel()
	ec, sess := startLoopbackExitConnAndSession(t, "direct-wan")

	degraded := NewDegradedIPTracker(time.Minute)
	degradedRelays := NewDegradedRelayTracker(time.Minute)
	var logBuf bytes.Buffer

	roamCh := make(chan link.NetChange, 1)
	var (
		subCtx     context.Context
		released   atomic.Bool
		captured   dial.ExitMigrateConfig
		configured atomic.Bool
	)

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
	if captured.RoamCh != roamCh || !captured.CloseOnRoamFail || !captured.EnablePortHop || !captured.CloseOnPortHopExhausted {
		t.Fatalf("captured config = %+v, want RoamCh+CloseOnRoamFail+EnablePortHop+CloseOnPortHopExhausted", captured)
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
		Target:    "mobile-exit",
		Configure: func(mcfg *dial.ExitMigrateConfig) { captured = *mcfg },
	})
	if release != nil {
		t.Fatal("expected nil release func when SubscribeRoam is nil")
	}
	if captured.RoamCh != nil || captured.CloseOnRoamFail || captured.EnablePortHop {
		t.Fatalf("captured = %+v, want nil RoamCh, CloseOnRoamFail=false, EnablePortHop=false", captured)
	}
	// Invoking callbacks with nil sess and nil trackers must not panic.
	captured.OnMigrated(5 * time.Millisecond)
	captured.OnPortHopExhausted(100*time.Millisecond, 0.1)
	captured.OnFailed(errors.New("boom"))
}

func TestAutoMigrateOnConnectedSkipsNonDirectAndNilConn(t *testing.T) {
	t.Parallel()
	ecPeerRelay, sess := startLoopbackExitConnAndSession(t, "peer-relay")
	ecRelay, _ := startLoopbackExitConnAndSession(t, "relay")
	ecEmpty, _ := startLoopbackExitConnAndSession(t, "")

	// Peer-relay ExitConn subscribes to RoamCh with EnablePortHop=false and CloseOnRoamFail=true.
	{
		var (
			prSub      atomic.Bool
			prCfg      dial.ExitMigrateConfig
			prReleased atomic.Bool
		)
		roamCh := make(chan link.NetChange, 1)
		release := AutoMigrateOnConnected(AutoMigrateOptions{
			Target: "exit-node",
			SubscribeRoam: func(context.Context) (<-chan link.NetChange, func()) {
				prSub.Store(true)
				return roamCh, func() { prReleased.Store(true) }
			},
			Configure: func(mcfg *dial.ExitMigrateConfig) {
				prCfg = *mcfg
				mcfg.RoamCh = nil
			},
		})(ecPeerRelay, sess)
		if !prSub.Load() || release == nil {
			t.Fatalf("peer-relay: sub=%v release=%v, want true and non-nil", prSub.Load(), release != nil)
		}
		if prCfg.EnablePortHop || !prCfg.CloseOnRoamFail || prCfg.RoamCh != roamCh {
			t.Fatalf("peer-relay: EnablePortHop=%v CloseOnRoamFail=%v RoamCh=%v, want false/true/roamCh", prCfg.EnablePortHop, prCfg.CloseOnRoamFail, prCfg.RoamCh)
		}
		release()
		if !prReleased.Load() {
			t.Fatal("peer-relay: release did not invoke SubscribeRoam release")
		}
	}

	for _, tc := range []struct {
		name string
		ec   *dial.ExitConn
	}{
		{"relay", ecRelay},
		{"empty-pathkind", ecEmpty},
		{"nil-exitconn", nil},
		{"nil-quic-conn", &dial.ExitConn{PathKind: "direct"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var subscribed, configured atomic.Bool
			release := AutoMigrateOnConnected(AutoMigrateOptions{
				Target: "exit-node",
				SubscribeRoam: func(context.Context) (<-chan link.NetChange, func()) {
					subscribed.Store(true)
					return make(chan link.NetChange, 1), func() {}
				},
				Configure: func(*dial.ExitMigrateConfig) { configured.Store(true) },
			})(tc.ec, sess)
			if release != nil || subscribed.Load() || configured.Load() {
				t.Fatalf("%s: release=%v subscribed=%v configured=%v, want nil/false/false", tc.name, release != nil, subscribed.Load(), configured.Load())
			}
		})
	}
}

func TestAutoMigrateOnFailedClearsSharedExitClientDegradedRelays(t *testing.T) {
	t.Parallel()
	ec, sess := startLoopbackExitConnAndSession(t, "direct-wan")

	degradedRelays := NewDegradedRelayTracker(time.Minute)
	var captured dial.ExitMigrateConfig
	AutoMigrateOnConnected(AutoMigrateOptions{
		Target:         "home-exit",
		DegradedRelays: degradedRelays,
		Configure: func(mcfg *dial.ExitMigrateConfig) {
			captured = *mcfg
			mcfg.EnablePortHop = false
			mcfg.RoamCh = nil
		},
	})(ec, sess)

	var (
		mu       sync.Mutex
		excludes [][]string
		sess1    = newStubExitSession()
		dialNum  atomic.Int32
	)
	exitClient := exit.NewClient(exit.ClientConfig{
		DegradedRelays: degradedRelays,
		Dial: func(ctx context.Context, _ exit.ExitNode) (exit.DialResult, error) {
			mu.Lock()
			excludes = append(excludes, exit.ExcludePeerRelaysFromContext(ctx))
			mu.Unlock()
			if dialNum.Add(1) == 1 {
				return exit.DialResult{Session: sess1, PathKind: "peer-relay", RelayName: "AMP-1"}, nil
			}
			return exit.DialResult{Session: newStubExitSession(), PathKind: "peer-relay", RelayName: "amp-2"}, nil
		},
	})
	defer exitClient.Close()

	if _, err := exitClient.Select(context.Background(), exit.ExitNode{Name: "home-exit"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	// Trigger peer-relay unexpected close so exit.Client marks AMP-1 degraded.
	_ = sess1.Close()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		if got := degradedRelays.Excluded("home-exit.tunn"); len(got) == 1 && got[0] == "amp-1" && exitClient.Status() == exit.StatusIdle {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("timed out waiting for amp-1 degraded mark; excluded=%v status=%s", degradedRelays.Excluded("home-exit.tunn"), exitClient.Status())
		}
	}

	// Before roam failure, a redial sees ["amp-1"] excluded.
	if _, err := exitClient.Select(context.Background(), exit.ExitNode{Name: "home-exit"}); err != nil {
		t.Fatalf("second Select: %v", err)
	}
	mu.Lock()
	beforeOnFailed := append([]string(nil), excludes[1]...)
	mu.Unlock()
	if strings.Join(beforeOnFailed, ",") != "amp-1" {
		t.Fatalf("dial before OnFailed ExcludePeerRelays = %v, want [amp-1]", beforeOnFailed)
	}

	// automigrate.OnFailed clears the shared ledger; the very next exit.Client
	// dial must NOT carry stale ["amp-1"] exclusions.
	captured.OnFailed(errors.New("roam probe timed out"))
	if got := degradedRelays.Excluded("home-exit"); len(got) != 0 {
		t.Fatalf("Excluded after OnFailed = %v, want empty", got)
	}
	if _, err := exitClient.Select(context.Background(), exit.ExitNode{Name: "home-exit"}); err != nil {
		t.Fatalf("third Select after OnFailed: %v", err)
	}
	mu.Lock()
	afterOnFailed := append([]string(nil), excludes[2]...)
	mu.Unlock()
	if len(afterOnFailed) != 0 {
		t.Fatalf("dial after OnFailed ExcludePeerRelays = %v, want empty (stale ledger left behind)", afterOnFailed)
	}
}
