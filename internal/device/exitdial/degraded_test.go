package exitdial

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
)

func TestDegradedIPTracker(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tracker := NewDegradedIPTracker(3 * time.Minute)
	tracker.SetNow(func() time.Time { return now })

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
	if got := tracker.SkippedIPs("exit-a"); len(got) != 1 || got[0] != wantV6 {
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

func TestDialerDialExitPeerRelay(t *testing.T) {
	t.Parallel()
	callerSigner, _ := testSignerAndHostKey(t)
	targetPriv := linktest.TestHostKey(t)
	targetHostKeyLine := linktest.AuthKeyLine(t, targetPriv)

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
	relayPort := startTestExitServer(t, testExitServerOpts{
		targetPriv:   targetPriv,
		callerSigner: callerSigner,
		wantToken:    punchTok,
		requireSNI:   true,
		geneveVNI:    401,
	})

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
			return newExitStubTransport(
				link.PunchResp{
					OK:      true,
					HostKey: targetHostKeyLine,
					Candidates: []link.Candidate{
						{Type: "host", Host: "127.0.0.1", Port: directPort},
						{Type: "srflx", Host: "127.0.0.1", Port: directPort},
					},
				},
				link.RelayResp{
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
			)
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
	sawLoopback := slices.Contains(bypassIPs, netip.MustParseAddr("127.0.0.1"))
	mu.Unlock()
	if !sawLoopback {
		t.Errorf("OnBypassIP did not receive 127.0.0.1 (got %v)", bypassIPs)
	}
}

func TestDialerDirectExitDoesNotPinBypassIP(t *testing.T) {
	t.Parallel()
	callerSigner, _ := testSignerAndHostKey(t)
	targetPriv := linktest.TestHostKey(t)
	targetHostKeyLine := linktest.AuthKeyLine(t, targetPriv)

	directPort := startTestExitServer(t, testExitServerOpts{
		targetPriv:   targetPriv,
		callerSigner: callerSigner,
		requireSNI:   true,
	})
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
			return newExitStubTransport(
				link.PunchResp{
					OK:      true,
					HostKey: targetHostKeyLine,
					Candidates: []link.Candidate{
						{Type: "host", Host: "127.0.0.1", Port: directPort},
					},
				},
				link.RelayResp{},
			)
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
	if slices.Contains(bypassIPs, res.RemoteIP) {
		t.Fatalf("OnBypassIP must not permanently pin direct exit RemoteIP %s (got %v)", res.RemoteIP, bypassIPs)
	}
	if !slices.Contains(bypassIPs, relayHostIP) {
		t.Fatalf("OnBypassIP did not receive resolved relay host IP %s (got %v)", relayHostIP, bypassIPs)
	}
}

func TestDialExitClearsDegradedTargetAndRetriesOnAutoFailure(t *testing.T) {
	t.Parallel()
	ipA := netip.MustParseAddr("198.51.100.1")
	ipB := netip.MustParseAddr("198.51.100.2")
	sentinelErr := errors.New("retry-reached")

	for _, tc := range []struct {
		name             string
		directOnly       bool
		makeCtx          func() (context.Context, context.CancelFunc)
		dialErrs         []error
		wantErr          error
		wantCalls        int
		wantRetryCleared bool
		wantExitACleared bool
	}{
		{
			// Auto-mode failure while skipping direct IPs clears the target and retries
			// once without SkipDirectIPs, leaving other targets untouched.
			name:             "auto_clears_and_retries",
			dialErrs:         []error{dial.ErrNoDirectPath, sentinelErr},
			wantErr:          sentinelErr,
			wantCalls:        2,
			wantRetryCleared: true,
			wantExitACleared: true,
		},
		{
			// Direct-only probes must NOT clear DegradedIPTracker or retry.
			name:       "direct_only_preserves_tracker",
			directOnly: true,
			dialErrs:   []error{dial.ErrNoDirectPath},
			wantErr:    exit.ErrUDPBlocked,
			wantCalls:  1,
		},
		{
			// Caller-canceled context must NOT clear DegradedIPTracker or retry.
			name: "caller_canceled_preserves_tracker",
			makeCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			dialErrs:  []error{context.Canceled},
			wantErr:   context.Canceled,
			wantCalls: 1,
		},
		{
			// DeadlineExceeded on auto-mode failure while skipping direct IPs MUST clear
			// the target without attempting a second dial on the already-expired context.
			name: "deadline_exceeded_clears_without_retry",
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			dialErrs:         []error{context.DeadlineExceeded},
			wantErr:          context.DeadlineExceeded,
			wantCalls:        1,
			wantExitACleared: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := NewDegradedIPTracker(3 * time.Minute)
			tracker.Mark("exit-a", ipA)
			tracker.Mark("exit-b", ipB)

			ctx := context.Background()
			if tc.makeCtx != nil {
				var cancel context.CancelFunc
				ctx, cancel = tc.makeCtx()
				defer cancel()
			}

			var seenSkips [][]netip.Addr
			_, err := DialExit(ctx, ExitDialConfig{
				BuildDialConfig: func(_ context.Context, target string) dial.Config {
					return dial.Config{
						DirectOnly:    tc.directOnly,
						SkipDirectIPs: tracker.SkippedIPs(target),
					}
				},
				Degraded: tracker,
				dialQUIC: func(_ context.Context, dcfg dial.Config) (*dial.ExitConn, error) {
					idx := len(seenSkips)
					seenSkips = append(seenSkips, append([]netip.Addr(nil), dcfg.SkipDirectIPs...))
					return nil, tc.dialErrs[idx]
				},
			}, exit.ExitNode{Name: "exit-a"})

			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("DialExit err = %v, want %v", err, tc.wantErr)
			}
			if len(seenSkips) != tc.wantCalls {
				t.Fatalf("dialQUIC calls = %d, want %d", len(seenSkips), tc.wantCalls)
			}
			if len(seenSkips[0]) != 1 || seenSkips[0][0] != ipA {
				t.Fatalf("first dial SkipDirectIPs = %v, want [%v]", seenSkips[0], ipA)
			}
			if tc.wantRetryCleared && len(seenSkips[1]) != 0 {
				t.Fatalf("retry dial SkipDirectIPs = %v, want empty", seenSkips[1])
			}
			gotA := tracker.SkippedIPs("exit-a")
			if tc.wantExitACleared && len(gotA) != 0 {
				t.Fatalf("exit-a SkippedIPs = %v, want empty", gotA)
			}
			if !tc.wantExitACleared && (len(gotA) != 1 || gotA[0] != ipA) {
				t.Fatalf("exit-a SkippedIPs = %v, want [%v]", gotA, ipA)
			}
			if gotB := tracker.SkippedIPs("exit-b"); len(gotB) != 1 || gotB[0] != ipB {
				t.Fatalf("exit-b SkippedIPs = %v, want [%v] (other target untouched)", gotB, ipB)
			}
		})
	}
}

func TestDialerAndExitClientShareSingleDegradedRelayLedger(t *testing.T) {
	t.Parallel()
	shared := NewDegradedRelayTracker(3 * time.Minute)
	d := NewDialer(DialerConfig{DegradedRelays: shared})
	if d.DegradedRelays() != shared {
		t.Fatal("Dialer.DegradedRelays() did not return injected shared tracker")
	}

	d.MarkPeerRelayDegraded(exit.ExitNode{Name: "Exit-Box"}, " AMP-1 ")
	if got := d.ExcludedPeerRelays("exit-box.tunn"); strings.Join(got, ",") != "amp-1" {
		t.Fatalf("ExcludedPeerRelays = %v, want [amp-1]", got)
	}
	if got := shared.Excluded("exit-box"); strings.Join(got, ",") != "amp-1" {
		t.Fatalf("shared.Excluded = %v, want [amp-1]", got)
	}

	d.ClearDegraded()
	if got := shared.Excluded("exit-box"); len(got) != 0 {
		t.Fatalf("shared.Excluded after Dialer.ClearDegraded = %v, want empty", got)
	}
}
