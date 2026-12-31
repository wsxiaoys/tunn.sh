package device

import (
	"os"
	"path/filepath"
	"testing"

	"tunn.sh/internal/x/link/dial"
)

func TestResolveRoomPrecedence(t *testing.T) {
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stateDir, "daemon.json"), []byte(`{"room":"from-daemon"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Explicit wins over env and daemon.json.
	t.Setenv("TUNN_ROOM", "from-env")
	if got := ResolveRoom("from-explicit", stateDir); got != "from-explicit" {
		t.Fatalf("explicit: got %q, want from-explicit", got)
	}
	// Env wins over daemon.json.
	if got := ResolveRoom("", stateDir); got != "from-env" {
		t.Fatalf("env: got %q, want from-env", got)
	}
	// daemon.json fallback when env unset.
	t.Setenv("TUNN_ROOM", "")
	if got := ResolveRoom("", stateDir); got != "from-daemon" {
		t.Fatalf("daemon.json: got %q, want from-daemon", got)
	}
	// Empty when stateDir has no daemon.json.
	if got := ResolveRoom("", t.TempDir()); got != "" {
		t.Fatalf("missing daemon.json: got %q, want empty", got)
	}
}

func TestApplyDialEnvMapsAllKnobs(t *testing.T) {
	t.Setenv("TUNN_STUN", "1.2.3.4:3478")
	t.Setenv("TUNN_STUN_SECONDARY", "off")
	t.Setenv("TUNN_ROOM", "room-a")
	t.Setenv("TUNN_RESUME", "0")
	t.Setenv("TUNN_UPGRADE", "false")
	t.Setenv("TUNN_RELAY_FIRST", "off")
	t.Setenv("TUNN_PEER_RELAY", "no")
	t.Setenv("TUNN_MDNS", "0")
	t.Setenv("TUNN_0RTT", "false")
	t.Setenv("TUNN_PEER_CACHE", "off")
	t.Setenv("TUNN_NAT_CACHE", "0")
	t.Setenv("TUNN_DEBUG", "1")

	var cfg dial.Config
	ApplyDialEnv(&cfg, t.TempDir(), t.TempDir())

	if cfg.StunPrimary != "1.2.3.4:3478" || cfg.StunSecondary != "off" {
		t.Fatalf("STUN = (%q, %q)", cfg.StunPrimary, cfg.StunSecondary)
	}
	if cfg.Room != "room-a" {
		t.Fatalf("Room = %q, want room-a", cfg.Room)
	}
	if cfg.Cache == nil || cfg.NetMonitor == nil {
		t.Fatalf("expected Cache and NetMonitor populated: %+v", cfg)
	}
	if cfg.ListenUDP != nil {
		t.Fatalf("expected ListenUDP to remain nil so dial uses its tuned default binder")
	}
	if !cfg.DisableResume || !cfg.DisableUpgrade || !cfg.DisableRelayFirst ||
		!cfg.DisablePeerRelay || !cfg.DisableMDNS || !cfg.Disable0RTT ||
		!cfg.DisablePeerCache || !cfg.DisableNATCache || !cfg.Debug {
		t.Fatalf("expected all Disable* and Debug flags true: %+v", cfg)
	}
}

func TestApplyDialEnvPreservesExplicitRoom(t *testing.T) {
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stateDir, "daemon.json"), []byte(`{"room":"from-daemon"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TUNN_ROOM", "from-env")

	cfg := dial.Config{Room: "explicit-room"}
	ApplyDialEnv(&cfg, "", stateDir)
	if cfg.Room != "explicit-room" {
		t.Fatalf("Room = %q, want explicit-room (ApplyDialEnv must not clobber explicit Room)", cfg.Room)
	}
}
