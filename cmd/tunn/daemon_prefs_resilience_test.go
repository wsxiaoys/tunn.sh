package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/prefs"
)

func TestDaemonSupervisorPrefsCachePreservesSelfHostedConfigOnLoadError(t *testing.T) {
	origLoad := prefsLoadFn
	t.Cleanup(func() { prefsLoadFn = origLoad })

	dataDir := t.TempDir()
	t.Setenv("TUNN_DATA", dataDir)
	seeded := prefs.Default()
	seeded.Relay = "relay.example.internal:2222"
	seeded.PanelPort = 24444
	seeded.Node.Shell = "/opt/pwsh"
	seeded.Device.Enabled = true
	if err := prefs.Save(dataDir, seeded); err != nil {
		t.Fatalf("prefs.Save: %v", err)
	}

	var fetchedMu sync.Mutex
	var fetchedRelays []string
	fetchInfo := func(_ context.Context, relay string) (roomInfo, error) {
		fetchedMu.Lock()
		fetchedRelays = append(fetchedRelays, relay)
		fetchedMu.Unlock()
		if relay == "relay.example.internal:2222" {
			return roomInfo{
				Nodes: []exitNodeInfo{{Name: "corp-exit"}},
			}, nil
		}
		return roomInfo{}, errors.New("unexpected fetch against public relay: " + relay)
	}

	var panelLog bytes.Buffer
	d := &daemonSupervisor{
		ctx:          context.Background(),
		shutdownCh:   make(chan struct{}),
		panelLog:     &panelLog,
		defaultPort:  prefs.DefaultPanelPort,
		lastPrefs:    seeded,
		hasLastPrefs: true,
	}
	d.roomCache = newRoomInfoCache(d.shutdownCh, d.effectiveRelay, fetchInfo, func() string { return "self" })

	// Warm roomInfoCache on the self-hosted relay before simulating an AV lock.
	nodes, errStr := d.roomCache.refreshNodes(context.Background(), d.effectiveRelay(), true)
	if errStr != "" || len(nodes) != 1 || nodes[0].Name != "corp-exit" {
		t.Fatalf("warm refreshNodes = (%+v, %q), want 1 corp-exit node", nodes, errStr)
	}

	// Simulate transient Windows AV exclusive lock on prefs.json.
	prefsLoadFn = func(string) (prefs.Prefs, error) {
		return prefs.Prefs{}, errors.New("sharing violation")
	}

	if got := d.effectiveRelay(); got != "relay.example.internal:2222" {
		t.Fatalf("effectiveRelay() during lock = %q, want self-hosted relay", got)
	}
	if got := d.effectivePanelPort(); got != 24444 {
		t.Fatalf("effectivePanelPort() during lock = %d, want 24444", got)
	}
	ncfg := d.buildNodeConfig(false, context.Background())
	if ncfg.Server != "relay.example.internal:2222" || ncfg.Shell != "/opt/pwsh" {
		t.Fatalf("buildNodeConfig() during lock = (Server=%q, Shell=%q), want self-hosted config", ncfg.Server, ncfg.Shell)
	}
	if !ncfg.HasLocalDevice {
		t.Error("buildNodeConfig() during lock dropped HasLocalDevice=true")
	}
	_ = d.cachedRoomRoles()

	// Warm roomInfoCache must still hold corp-exit and never have probed public "tunn.sh".
	gotNodes, gotErr := d.roomCache.cachedNodes("relay.example.internal:2222")
	if gotErr != "" || len(gotNodes) != 1 || gotNodes[0].Name != "corp-exit" {
		t.Fatalf("roomCache after lock = (%+v, %q), want preserved corp-exit", gotNodes, gotErr)
	}
	fetchedMu.Lock()
	relays := append([]string(nil), fetchedRelays...)
	fetchedMu.Unlock()
	for _, r := range relays {
		if r == prefs.DefaultRelay {
			t.Fatalf("unsolicited fetch fired against public relay %q (all=%v)", r, relays)
		}
	}
	if !strings.Contains(panelLog.String(), "using last-known-good prefs") {
		t.Errorf("expected warning in panelLog, got %q", panelLog.String())
	}

	// persistPrefs must also refresh lastPrefs so a subsequent read error sees updated values.
	prefsLoadFn = prefs.Load
	if err := d.persistPrefs(func(p *prefs.Prefs) { p.PanelPort = 25555 }); err != nil {
		t.Fatalf("persistPrefs: %v", err)
	}
	prefsLoadFn = func(string) (prefs.Prefs, error) {
		return prefs.Prefs{}, errors.New("sharing violation")
	}
	if got := d.effectivePanelPort(); got != 25555 {
		t.Fatalf("effectivePanelPort() after persistPrefs + lock = %d, want 25555", got)
	}
}

func TestLoadStartupPrefsBoundedRetryAndFailClosed(t *testing.T) {
	origLoad := prefsLoadFn
	origMax := startupPrefsWaitMax
	origStep := startupPrefsWaitStep
	t.Cleanup(func() {
		prefsLoadFn = origLoad
		startupPrefsWaitMax = origMax
		startupPrefsWaitStep = origStep
	})
	startupPrefsWaitMax = 200 * time.Millisecond
	startupPrefsWaitStep = 10 * time.Millisecond

	t.Run("recovers_after_transient_lock", func(t *testing.T) {
		var attempts atomic.Int32
		want := prefs.Default()
		want.Relay = "relay.example.internal:2222"
		prefsLoadFn = func(string) (prefs.Prefs, error) {
			if attempts.Add(1) <= 2 {
				return prefs.Prefs{}, errors.New("transient sharing violation")
			}
			return want, nil
		}
		got, err := loadStartupPrefs(context.Background(), t.TempDir())
		if err != nil {
			t.Fatalf("loadStartupPrefs = %v, want nil after transient recovery", err)
		}
		if got.Relay != want.Relay {
			t.Fatalf("Relay = %q, want %q", got.Relay, want.Relay)
		}
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", attempts.Load())
		}
	})

	t.Run("fails_closed_after_retry_budget", func(t *testing.T) {
		prefsLoadFn = func(string) (prefs.Prefs, error) {
			return prefs.Prefs{}, errors.New("persistent AV lock")
		}
		_, err := loadStartupPrefs(context.Background(), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "persistent AV lock") {
			t.Fatalf("loadStartupPrefs = %v, want persistent AV lock error", err)
		}
	})
}
