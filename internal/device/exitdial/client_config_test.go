package exitdial

import (
	"context"
	"io"
	"net/netip"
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
		found := false
		for _, got := range base {
			if got == h {
				found = true
				break
			}
		}
		if !found {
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

	got := MergeRelayExcludes(ctx, "exit-a.tunn", tracker)
	if strings.Join(got, ",") != "amp-1,amp-2,amp-3" {
		t.Fatalf("MergeRelayExcludes = %v, want [amp-1 amp-2 amp-3]", got)
	}

	tracker.Clear()
	got = MergeRelayExcludes(context.Background(), "exit-a", tracker)
	if len(got) != 0 {
		t.Fatalf("MergeRelayExcludes after Clear = %v, want empty", got)
	}
}

func TestNewExitClientConfigThreeModesAndSharedLedgers(t *testing.T) {
	t.Parallel()
	degraded := NewDegradedIPTracker(time.Minute)
	degradedRelays := NewDegradedRelayTracker(time.Minute)
	degraded.Mark("exit-a", netip.MustParseAddr("198.51.100.10"))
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
		OnReset: func() {
			extraResetCalled = true
		},
		Log:       io.Discard,
		LogPrefix: "test",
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

	// 1. Auto Dial: auto-migrate enabled, SkipDirectIPs + merged ExcludePeerRelays populated.
	if _, err := cfg.Dial(ctx, node); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if !autoMigrateCalled || capturedDialCfg.OnConnected == nil || autoMigrateOpts.Degraded != degraded || autoMigrateOpts.DegradedRelays != degradedRelays {
		t.Fatalf("auto Dial AutoMigrate mismatch: called=%v opts=%+v", autoMigrateCalled, autoMigrateOpts)
	}
	fullCfg := capturedDialCfg.BuildDialConfig(ctx, "exit-a.tunn")
	if fullCfg.DirectOnly || fullCfg.PeerRelayOnly {
		t.Fatalf("auto Dial flags: DirectOnly=%v PeerRelayOnly=%v", fullCfg.DirectOnly, fullCfg.PeerRelayOnly)
	}
	if len(fullCfg.SkipDirectIPs) != 1 || fullCfg.SkipDirectIPs[0] != netip.MustParseAddr("198.51.100.10") {
		t.Fatalf("auto Dial SkipDirectIPs = %v, want [198.51.100.10]", fullCfg.SkipDirectIPs)
	}
	if strings.Join(fullCfg.ExcludePeerRelays, ",") != "amp-1,amp-2" {
		t.Fatalf("auto Dial ExcludePeerRelays = %v, want [amp-1 amp-2]", fullCfg.ExcludePeerRelays)
	}

	// 2. DirectDial: auto-migrate enabled, DirectOnly=true, SkipDirectIPs populated, ExcludePeerRelays empty.
	autoMigrateCalled = false
	autoMigrateOpts = AutoMigrateOptions{}
	capturedDialCfg = ExitDialConfig{}
	if _, err := cfg.DirectDial(ctx, node); err != nil {
		t.Fatalf("DirectDial: %v", err)
	}
	if !autoMigrateCalled || capturedDialCfg.OnConnected == nil || autoMigrateOpts.DegradedRelays != degradedRelays {
		t.Fatalf("DirectDial AutoMigrate mismatch: called=%v opts=%+v", autoMigrateCalled, autoMigrateOpts)
	}
	directCfg := capturedDialCfg.BuildDialConfig(ctx, "exit-a.tunn")
	if !directCfg.DirectOnly || directCfg.PeerRelayOnly || len(directCfg.ExcludePeerRelays) != 0 {
		t.Fatalf("DirectDial config = %+v, want DirectOnly=true PeerRelayOnly=false empty excludes", directCfg)
	}

	// 3. PeerRelayDial: auto-migrate disabled, PeerRelayOnly=true, ExcludePeerRelays merged, Degraded nil.
	autoMigrateCalled = false
	capturedDialCfg = ExitDialConfig{}
	if _, err := cfg.PeerRelayDial(ctx, node); err != nil {
		t.Fatalf("PeerRelayDial: %v", err)
	}
	if autoMigrateCalled || capturedDialCfg.OnConnected != nil || capturedDialCfg.Degraded != nil {
		t.Fatalf("PeerRelayDial unexpectedly wired AutoMigrate or Degraded")
	}
	peerCfg := capturedDialCfg.BuildDialConfig(ctx, "exit-a.tunn")
	if peerCfg.DirectOnly || !peerCfg.PeerRelayOnly || strings.Join(peerCfg.ExcludePeerRelays, ",") != "amp-1,amp-2" {
		t.Fatalf("PeerRelayDial config = %+v", peerCfg)
	}

	// 4. OnReset clears degraded direct IPs and invokes user OnReset.
	cfg.OnReset()
	if !extraResetCalled {
		t.Fatal("OnReset did not invoke caller OnReset hook")
	}
	if skipped := degraded.SkippedIPs("exit-a"); len(skipped) != 0 {
		t.Fatalf("degraded IPs after OnReset = %v, want empty", skipped)
	}
}
