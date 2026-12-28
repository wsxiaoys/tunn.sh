package exitdial

import (
	"context"
	"io"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/stun"
)

func TestDirectHostsNormalizationAndDedup(t *testing.T) {
	t.Parallel()
	base := DirectHosts()
	if len(base) == 0 {
		t.Fatal("DirectHosts() = empty, want STUN secondary hosts")
	}
	for _, raw := range stun.DefaultSecondaries {
		h := strings.ToLower(strings.Split(raw, ":")[0])
		if !slices.Contains(base, h) {
			t.Errorf("DirectHosts() missing STUN host %q: %v", h, base)
		}
	}

	withExtra := DirectHosts("RELAY.Example.Test.:443", "relay.example.test", "[2001:db8::1]:443", "  ")
	if withExtra[0] != "relay.example.test" || withExtra[1] != "2001:db8::1" {
		t.Fatalf("DirectHosts(extra) prefix = %v, want [relay.example.test 2001:db8::1 ...]", withExtra[:2])
	}
	if len(withExtra) != len(base)+2 {
		t.Fatalf("len(DirectHosts(extra)) = %d, want %d (deduplicated)", len(withExtra), len(base)+2)
	}
}

func TestMergeRelayExcludesCaseInsensitiveDedup(t *testing.T) {
	t.Parallel()
	tracker := NewDegradedRelayTracker(time.Minute)
	tracker.Mark("Exit-A", " AMP-2 ")
	tracker.Mark("exit-a.tunn", "AMP-1")
	ctx := exit.WithExcludePeerRelays(context.Background(), []string{"amp-1", " Amp-3 ", "AMP-2", ""})

	if got := MergeRelayExcludes(ctx, "exit-a.tunn", tracker); strings.Join(got, ",") != "amp-1,amp-2,amp-3" {
		t.Fatalf("MergeRelayExcludes = %v, want [amp-1 amp-2 amp-3]", got)
	}

	tracker.Clear()
	if got := MergeRelayExcludes(context.Background(), "exit-a", tracker); len(got) != 0 {
		t.Fatalf("MergeRelayExcludes after Clear = %v, want empty", got)
	}
}

func TestNewExitClientConfigThreeModesAndSharedLedgers(t *testing.T) {
	t.Parallel()
	degraded := NewDegradedIPTracker(time.Minute)
	degradedRelays := NewDegradedRelayTracker(time.Minute)
	skipIP := netip.MustParseAddr("198.51.100.10")
	degraded.Mark("exit-a", skipIP)
	degradedRelays.Mark("exit-a", "AMP-1")

	var (
		autoMigrateCalled bool
		autoMigrateOpts   AutoMigrateOptions
		capturedDialCfg   ExitDialConfig
		extraResetCalled  bool
	)

	cfg := NewExitClientConfig(ExitClientOptions{
		BuildDialConfig: func(_ context.Context, target string) dial.Config {
			return dial.Config{Target: target}
		},
		Degraded:       degraded,
		DegradedRelays: degradedRelays,
		OnReset:        func() { extraResetCalled = true },
		Log:            io.Discard,
		LogPrefix:      "test",
		AutoMigrateOnConnectedFn: func(opts AutoMigrateOptions) func(*dial.ExitConn, *exit.Session) func() {
			autoMigrateCalled = true
			autoMigrateOpts = opts
			return func(*dial.ExitConn, *exit.Session) func() { return nil }
		},
		DialExitFn: func(_ context.Context, dcfg ExitDialConfig, _ exit.ExitNode) (exit.DialResult, error) {
			capturedDialCfg = dcfg
			return exit.DialResult{}, nil
		},
	})

	if cfg.DegradedRelays != degradedRelays {
		t.Fatalf("DegradedRelays = %p, want %p", cfg.DegradedRelays, degradedRelays)
	}

	ctx := exit.WithExcludePeerRelays(context.Background(), []string{"amp-2"})
	node := exit.ExitNode{Name: "exit-a"}

	for _, tc := range []struct {
		name              string
		call              func(context.Context, exit.ExitNode) (exit.DialResult, error)
		wantAutoMigrate   bool
		wantDegraded      bool
		wantDirectOnly    bool
		wantPeerRelayOnly bool
		wantSkipIP        bool
		wantExcludes      string
	}{
		{"auto", cfg.Dial, true, true, false, false, true, "amp-1,amp-2"},
		{"direct", cfg.DirectDial, true, true, true, false, true, ""},
		{"peer_relay", cfg.PeerRelayDial, false, false, false, true, false, "amp-1,amp-2"},
	} {
		autoMigrateCalled = false
		autoMigrateOpts = AutoMigrateOptions{}
		capturedDialCfg = ExitDialConfig{}

		if _, err := tc.call(ctx, node); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if autoMigrateCalled != tc.wantAutoMigrate || (capturedDialCfg.OnConnected != nil) != tc.wantAutoMigrate {
			t.Fatalf("%s: autoMigrate called=%v onConnected=%v, want %v", tc.name, autoMigrateCalled, capturedDialCfg.OnConnected != nil, tc.wantAutoMigrate)
		}
		if tc.wantAutoMigrate && (autoMigrateOpts.Degraded != degraded || autoMigrateOpts.DegradedRelays != degradedRelays) {
			t.Fatalf("%s: AutoMigrate opts=%+v, want shared ledgers", tc.name, autoMigrateOpts)
		}
		if !tc.wantDegraded && capturedDialCfg.Degraded != nil {
			t.Fatalf("%s: unexpectedly wired Degraded", tc.name)
		}
		dcfg := capturedDialCfg.BuildDialConfig(ctx, "exit-a.tunn")
		if dcfg.DirectOnly != tc.wantDirectOnly || dcfg.PeerRelayOnly != tc.wantPeerRelayOnly {
			t.Fatalf("%s: flags DirectOnly=%v PeerRelayOnly=%v, want %v/%v", tc.name, dcfg.DirectOnly, dcfg.PeerRelayOnly, tc.wantDirectOnly, tc.wantPeerRelayOnly)
		}
		if tc.wantSkipIP && (len(dcfg.SkipDirectIPs) != 1 || dcfg.SkipDirectIPs[0] != skipIP) {
			t.Fatalf("%s: SkipDirectIPs = %v, want [%v]", tc.name, dcfg.SkipDirectIPs, skipIP)
		}
		if got := strings.Join(dcfg.ExcludePeerRelays, ","); got != tc.wantExcludes {
			t.Fatalf("%s: ExcludePeerRelays = %q, want %q", tc.name, got, tc.wantExcludes)
		}
	}

	// OnReset clears degraded direct IPs and invokes user OnReset.
	cfg.OnReset()
	if !extraResetCalled {
		t.Fatal("OnReset did not invoke caller OnReset hook")
	}
	if skipped := degraded.SkippedIPs("exit-a"); len(skipped) != 0 {
		t.Fatalf("degraded IPs after OnReset = %v, want empty", skipped)
	}
}
