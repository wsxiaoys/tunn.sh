package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"tunn.sh/internal/server"
	"tunn.sh/internal/testport"
)

func envToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestManagedNodeEnvIsolation(t *testing.T) {
	t.Parallel()
	baseEnv := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"HOME=/host/home",
		"XDG_CONFIG_HOME=/host/cfg",
		"XDG_CACHE_HOME=/host/cache",
		"XDG_STATE_HOME=/host/state",
		"XDG_DATA_HOME=/host/data",
		"XDG_RUNTIME_DIR=/host/rt",
		"REX_SERVER=unix:///host/rex.sock",
		"REX_BLOCK=host-block",
	}

	t.Run("without_mux", func(t *testing.T) {
		nodeDir := filepath.Join(t.TempDir(), "node-qa-peer-relay")
		mn := &managedNode{
			name:        "qa-peer-relay",
			scratchDir:  nodeDir,
			nodeState:   filepath.Join(nodeDir, "state"),
			nodeSSHConf: filepath.Join(nodeDir, "node-ssh-config"),
		}
		got := envToMap(mn.env(baseEnv))

		want := map[string]string{
			"HOME":                filepath.Join(nodeDir, "home"),
			"XDG_CONFIG_HOME":     filepath.Join(nodeDir, "cfg"),
			"XDG_CACHE_HOME":      filepath.Join(nodeDir, "cache"),
			"XDG_STATE_HOME":      filepath.Join(nodeDir, "state"),
			"XDG_DATA_HOME":       filepath.Join(nodeDir, "data"),
			"XDG_RUNTIME_DIR":     filepath.Join(nodeDir, "rt"),
			"TUNN_CONFIG":         filepath.Join(nodeDir, "cfg"),
			"TUNN_CACHE":          filepath.Join(nodeDir, "cache"),
			"TUNN_STATE":          filepath.Join(nodeDir, "state"),
			"TUNN_DAEMON_SOCK":    filepath.Join(nodeDir, "state", "daemon.sock"),
			"TUNN_DATA":           filepath.Join(nodeDir, "data"),
			"TUNN_RUNTIME":        filepath.Join(nodeDir, "rt"),
			"TUNN_SYNC":           "false",
			"TUNN_SSH":            "ssh -F " + filepath.Join(nodeDir, "node-ssh-config"),
			"TUNN_STUN":           "off",
			"TUNN_STUN_SECONDARY": "off",
			"TUNN_DEBUG":          "1",
			"PATH":                "/usr/local/bin:/usr/bin",
		}
		for k, w := range want {
			if got[k] != w {
				t.Errorf("%s = %q, want %q", k, got[k], w)
			}
			if strings.HasPrefix(got[k], "/host/") {
				t.Errorf("%s leaked host path: %q", k, got[k])
			}
		}
	})

	t.Run("with_mux", func(t *testing.T) {
		sb, err := newXDGSandbox("test-mux", "tqa-mn-*")
		if err != nil {
			t.Fatalf("newXDGSandbox: %v", err)
		}
		defer sb.remove()

		nodeDir := filepath.Join(t.TempDir(), "node-qa-node")
		mn := &managedNode{
			name:        "qa-node",
			scratchDir:  nodeDir,
			nodeState:   filepath.Join(nodeDir, "state"),
			nodeSSHConf: filepath.Join(nodeDir, "node-ssh-config"),
			mux: &isolatedMuxer{
				Name:             "rex",
				ExtraPath:        "/opt/mux/bin",
				Env:              sb.env("REX_SERVER=unix:///tmp/fake/r.sock"),
				StripEnvPrefixes: []string{"REX_"},
			},
			extraEnv: []string{"TUNN_RESUME_GRACE_TTL=2s"},
		}
		got := envToMap(mn.env(baseEnv))

		if _, leaked := got["REX_BLOCK"]; leaked {
			t.Errorf("REX_BLOCK should be stripped, got %q", got["REX_BLOCK"])
		}
		want := map[string]string{
			"HOME":                  sb.homeDir,
			"XDG_CONFIG_HOME":       sb.cfgDir,
			"XDG_CACHE_HOME":        sb.cacheDir,
			"XDG_STATE_HOME":        sb.stateDir,
			"XDG_DATA_HOME":         sb.dataDir,
			"XDG_RUNTIME_DIR":       sb.rtDir,
			"REX_SERVER":            "unix:///tmp/fake/r.sock",
			"TUNN_CONFIG":           filepath.Join(nodeDir, "cfg"),
			"TUNN_CACHE":            filepath.Join(nodeDir, "cache"),
			"TUNN_STATE":            filepath.Join(nodeDir, "state"),
			"TUNN_DAEMON_SOCK":      filepath.Join(nodeDir, "state", "daemon.sock"),
			"TUNN_DATA":             filepath.Join(nodeDir, "data"),
			"TUNN_RUNTIME":          filepath.Join(nodeDir, "rt"),
			"TUNN_SYNC":             "false",
			"TUNN_RESUME_GRACE_TTL": "2s",
			"PATH":                  "/opt/mux/bin:/usr/local/bin:/usr/bin",
		}
		for k, w := range want {
			if got[k] != w {
				t.Errorf("%s = %q, want %q", k, got[k], w)
			}
			if strings.HasPrefix(got[k], "/host/") {
				t.Errorf("%s leaked host path: %q", k, got[k])
			}
		}
	})
}

func TestManagedNodeDoesNotTouchOuterHome(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real tunn daemon integration test in -short mode")
	}

	// Build the tunn binary before overriding HOME/XDG_* so `go build` uses
	// the host's Go build/module cache.
	binDir := t.TempDir()
	tunnBin := filepath.Join(binDir, "tunn")
	buildCmd := exec.Command("go", "build", "-o", tunnBin, "../../../cmd/tunn")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/tunn: %v\n%s", err, string(out))
	}

	// Prepare a fake outer HOME containing a sentinel ~/.ssh/config.
	outerHome := t.TempDir()
	outerSSHDir := filepath.Join(outerHome, ".ssh")
	if err := os.MkdirAll(outerSSHDir, 0o700); err != nil {
		t.Fatalf("mkdir outer .ssh: %v", err)
	}
	sentinelPath := filepath.Join(outerSSHDir, "config")
	const sentinelBody = "Host sentinel\n  HostName 192.0.2.1\n  User qa\n"
	if err := os.WriteFile(sentinelPath, []byte(sentinelBody), 0o600); err != nil {
		t.Fatalf("write sentinel ssh config: %v", err)
	}

	t.Setenv("HOME", outerHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(outerHome, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(outerHome, ".cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(outerHome, ".local", "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(outerHome, ".local", "share"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(outerHome, ".runtime"))

	scratchDir := shortScratchDir(t, 40)
	relayPort := testport.FreeTCPPort(t)
	relayAddr := fmt.Sprintf("127.0.0.1:%d", relayPort)

	roomsDir := filepath.Join(scratchDir, "rooms")
	if err := os.MkdirAll(roomsDir, 0o700); err != nil {
		t.Fatalf("mkdir rooms: %v", err)
	}
	relaySrv, err := startRelayServer(server.Config{
		Addr:        relayAddr,
		HostKeyPath: filepath.Join(scratchDir, "relay_host_ed25519"),
		RoomsDir:    roomsDir,
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatalf("startRelayServer: %v", err)
	}
	defer relaySrv.Close()

	adminKey := filepath.Join(scratchDir, "admin_ed25519")
	if err := genSSHKey(adminKey, "admin@qa"); err != nil {
		t.Fatalf("genSSHKey: %v", err)
	}
	adminPub, err := os.ReadFile(adminKey + ".pub")
	if err != nil {
		t.Fatalf("read admin pub: %v", err)
	}
	room, err := relaySrv.Current().Mesh.Store.CreateRoom(strings.TrimSpace(string(adminPub)))
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	// Start a managedNode with Mux == nil (matching qa-peer-relay).
	logPath := filepath.Join(scratchDir, "node-peer-relay.log")
	mn, err := newManagedNode(managedNodeConfig{
		Name:       "qa-peer-relay",
		TunnBin:    tunnBin,
		RelayAddr:  relayAddr,
		PeerRelay:  true,
		Relay:      relaySrv,
		RoomID:     room.ID,
		ScratchDir: scratchDir,
		LogPath:    logPath,
	})
	if err != nil {
		t.Fatalf("newManagedNode: %v", err)
	}
	defer mn.CloseLog()
	defer mn.Stop()

	if err := mn.Start(); err != nil {
		logBytes, _ := os.ReadFile(logPath)
		t.Fatalf("mn.Start: %v\nnode log:\n%s", err, string(logBytes))
	}
	mn.Stop()
	mn.CloseLog()

	// 1. Outer HOME/.ssh/config must be byte-for-byte unchanged.
	gotSentinel, err := os.ReadFile(sentinelPath)
	if err != nil {
		t.Fatalf("read outer sentinel ssh config: %v", err)
	}
	if string(gotSentinel) != sentinelBody {
		t.Fatalf("outer ~/.ssh/config was modified!\ngot:\n%s\nwant:\n%s", string(gotSentinel), sentinelBody)
	}

	// 2. No tunn side-effect files/dirs may exist in outer HOME.
	forbidden := []string{
		filepath.Join(outerHome, ".ssh", "config.tunn.bak"),
		filepath.Join(outerHome, ".agents", "skills"),
		filepath.Join(outerHome, ".local", "bin"),
		filepath.Join(outerHome, ".config", "tunn"),
		filepath.Join(outerHome, ".local", "state", "tunn"),
	}
	for _, p := range forbidden {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("unexpected side effect in outer HOME: %s (stat err=%v)", p, err)
		}
	}

	// 3. The daemon's SSH config should have been written inside the node's
	// isolated sandbox HOME instead.
	sandboxSSHConfig := filepath.Join(mn.scratchDir, "home", ".ssh", "config")
	gotSandbox, err := os.ReadFile(sandboxSSHConfig)
	if err != nil {
		t.Fatalf("expected sandbox ssh config at %s: %v", sandboxSSHConfig, err)
	}
	if !strings.Contains(string(gotSandbox), "Include ") || !strings.Contains(string(gotSandbox), "config.d/tunn.conf") {
		t.Errorf("sandbox ssh config missing Include line:\n%s", string(gotSandbox))
	}
	sandboxIncConfig := filepath.Join(mn.scratchDir, "home", ".ssh", "config.d", "tunn.conf")
	gotSandboxInc, err := os.ReadFile(sandboxIncConfig)
	if err != nil {
		t.Fatalf("expected sandbox include config at %s: %v", sandboxIncConfig, err)
	}
	if !strings.Contains(string(gotSandboxInc), "# >>> tunn.sh connect (managed) >>>") {
		t.Errorf("sandbox include config missing managed block:\n%s", string(gotSandboxInc))
	}
}

// shortScratchDir returns t.TempDir(), or a short unique directory under /tmp
// when t.TempDir() + maxSuffixLen would approach macOS's 104-byte sun_path
// limit for daemon.sock.
func shortScratchDir(t *testing.T, maxSuffixLen int) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" || len(dir)+maxSuffixLen < 100 {
		return dir
	}
	short, err := os.MkdirTemp("/tmp", "tunn-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	return short
}
