package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/node"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/pkg/ext"
)

// updateContractVectors rewrites testdata/contracts/localapi_*.json;
// run `go test ./cmd/tunn -run TestLocalAPIGoldenContracts -update`.
var updateContractVectors = flag.Bool("update", false, "rewrite testdata/contracts/localapi_*.json")

const (
	localAPIStatusContractPath    = "../../testdata/contracts/localapi_status.json"
	localAPIExitContractPath      = "../../testdata/contracts/localapi_exit.json"
	localAPIWebToggleContractPath = "../../testdata/contracts/localapi_web_toggle.json"
)

type contractDoc[T any] struct {
	Version  int               `json:"version"`
	Contract string            `json:"contract"`
	Cases    []contractCase[T] `json:"cases"`
}

type contractCase[T any] struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Wire        T      `json:"wire"`
}

func buildLocalAPIStatusContract() contractDoc[statusReport] {
	since := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	exitNodes := []exitNodeInfo{
		{
			Name:     "exit-box",
			Status:   "online",
			Platform: "linux/amd64",
			Note:     "Primary exit relay in calm-otter-42",
			HostKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExitBoxFixtureKey",
			NAT:      "cone",
			Relay:    true,
		},
		{
			Name:     "backup-exit",
			Status:   "online",
			Platform: "darwin/arm64",
			HostKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBackupExitFixtureKey",
			NAT:      "symmetric",
			Relay:    true,
		},
		{
			Name:     "workstation-b",
			Status:   "online",
			Platform: "linux/arm64",
			Relay:    false,
		},
	}

	return contractDoc[statusReport]{
		Version:  1,
		Contract: "localapi_status",
		Cases: []contractCase[statusReport]{
			{
				Name:        "unified_connected_with_exit_and_sessions",
				Description: "Unified daemon running both connected Node and Device with active PAC, peer-relay exit, rewrite rules, and inbound/outbound sessions",
				Wire: statusReport{
					DaemonStatus: node.DaemonStatus{
						Running:    true,
						PID:        4242,
						Mode:       "systemd",
						UnitPath:   "/home/dev/.config/systemd/user/tunn.service",
						StateDir:   "/home/dev/.local/state/tunn",
						LogPath:    "/home/dev/.local/state/tunn/daemon.log",
						Binary:     "/home/dev/.cache/tunn.sh/tunn",
						State:      "connected",
						Room:       "calm-otter-42",
						Node:       "workstation-a",
						Relay:      "tunn.sh",
						Transport:  ":22",
						NAT:        "cone",
						DirectPort: 41641,
						Candidates: 4,
						Shell:      "rex",
						Since:      &since,
						InboundSessions: []node.InboundSession{
							{
								ID:        "in-ssh-1",
								Service:   "ssh",
								Peer:      "workstation-b",
								PeerKind:  "node",
								FP:        "SHA256:fixtureNodeFP",
								Route:     "direct-lan",
								StartedAt: "2026-04-01T10:05:00Z",
								UpdatedAt: "2026-04-01T10:05:30Z",
							},
							{
								ID:        "in-exit-1",
								Service:   "exit",
								Peer:      "laptop-a",
								PeerKind:  "device",
								Device:    "laptop-a",
								Route:     "peer-relay",
								StartedAt: "2026-04-01T10:06:00Z",
								UpdatedAt: "2026-04-01T10:06:15Z",
							},
						},
						Extensions: map[string]ext.StatusEntry{
							"app": {
								Transport: ext.TransportYamux,
								Meta:      json.RawMessage(`{"mux":"hc"}`),
							},
							"chat": {
								Transport: ext.TransportHTTP,
								Meta:      json.RawMessage(`{"port":7318}`),
							},
						},
					},
					PanelPort:     22879,
					NodeEnabled:   true,
					DeviceEnabled: true,
					RoomRoles:     &roomRoles{Device: true, Node: true},
					NotesPath:     "/home/dev/.config/tunn.sh/NOTES.md",
					Device: deviceStatus{
						Installed:  true,
						Running:    true,
						Mode:       "systemd",
						UnitPath:   "/home/dev/.config/systemd/user/tunn.service",
						Listen:     "127.0.0.1:22879",
						PanelURL:   "http://127.0.0.1:22879/",
						Relay:      "tunn.sh",
						LogPath:    "/home/dev/.local/state/tunn/daemon.log",
						WebEnabled: true,
						Rewrite: map[string]bool{
							"*":                       false,
							"workstation-b.tunn:5173": true,
						},
						RecentOrigins: []recentOriginStatus{
							{
								Origin:         "workstation-b.tunn:5173",
								LastStatus:     403,
								RewriteEnabled: true,
							},
						},
						PAC:      "http://127.0.0.1:22879/proxy.pac",
						PACState: "active",
						Applied:  []string{"Wi-Fi", "Ethernet"},
						Exit: &exitStatus{
							Enabled:      true,
							SelectedNode: "exit-box",
							Status:       string(exit.StatusPeerRelay),
							Listen:       "127.0.0.1:22880",
							SOCKS5URL:    "socks5h://127.0.0.1:22880",
							HTTPURL:      "http://127.0.0.1:22880",
							Nodes:        exitNodes,
						},
						Sessions: []dialSessionRecord{
							{
								PID:       9001,
								Target:    "workstation-b",
								Port:      "22",
								Route:     "direct-wan",
								RTTMs:     15,
								StartedAt: "2026-04-01T10:01:00Z",
								UpdatedAt: "2026-04-01T10:01:30Z",
							},
							{
								PID:       9002,
								Target:    "exit-box",
								Port:      "22",
								Route:     "peer-relay",
								Amp:       true,
								RTTMs:     24,
								StartedAt: "2026-04-01T10:02:00Z",
								UpdatedAt: "2026-04-01T10:02:30Z",
							},
						},
					},
				},
			},
			{
				Name:        "reconnecting_with_pac_conflict_and_udp_blocked_exit",
				Description: "Node reconnecting over :443 fallback while Device reports a system proxy conflict (including kind) and UDP blocked exit",
				Wire: statusReport{
					DaemonStatus: node.DaemonStatus{
						Running:   true,
						PID:       4242,
						Mode:      "launchd",
						UnitPath:  "/Users/dev/Library/LaunchAgents/sh.tunn.node.plist",
						StateDir:  "/Users/dev/Library/Application Support/tunn.sh/state",
						LogPath:   "/Users/dev/Library/Application Support/tunn.sh/state/daemon.log",
						Binary:    "/Users/dev/.cache/tunn.sh/tunn",
						State:     "reconnecting",
						Relay:     "tunn.sh",
						Transport: ":443 fallback",
						LastError: "dial tcp: connection refused",
						RetryIn:   "8s",
					},
					PanelPort:     22879,
					NodeEnabled:   true,
					DeviceEnabled: true,
					RoomRoles:     &roomRoles{Device: true, Node: true},
					NotesPath:     "/Users/dev/.config/tunn.sh/NOTES.md",
					Device: deviceStatus{
						Installed:  true,
						Running:    true,
						Mode:       "launchd",
						UnitPath:   "/Users/dev/Library/LaunchAgents/sh.tunn.node.plist",
						Listen:     "127.0.0.1:22879",
						PanelURL:   "http://127.0.0.1:22879/",
						Relay:      "tunn.sh",
						LogPath:    "/Users/dev/Library/Application Support/tunn.sh/state/daemon.log",
						WebEnabled: true,
						PAC:        "http://127.0.0.1:22879/proxy.pac",
						PACState:   "conflict",
						Conflicts: []sysproxy.Conflict{
							{
								Target: "Wi-Fi",
								Kind:   "http",
								Detail: "HTTP proxy already enabled (127.0.0.1:7890)",
							},
						},
						Exit: &exitStatus{
							Enabled:      true,
							SelectedNode: "exit-box",
							Status:       string(exit.StatusUDPBlocked),
							LastError:    exit.ErrUDPBlocked.Error(),
							Listen:       "127.0.0.1:22880",
							SOCKS5URL:    "socks5h://127.0.0.1:22880",
							HTTPURL:      "http://127.0.0.1:22880",
							Nodes:        exitNodes,
						},
					},
				},
			},
			{
				Name:        "foreground_device_only_node_stopped",
				Description: "Standalone foreground `tunn up -f` with Node stopped and unsupported OS PAC backend",
				Wire: statusReport{
					DaemonStatus: node.DaemonStatus{
						Running:  false,
						PID:      0,
						Mode:     "none",
						StateDir: "/home/dev/.local/state/tunn",
						LogPath:  "/home/dev/.local/state/tunn/daemon.log",
						Binary:   "/usr/local/bin/tunn",
						Relay:    "tunn.sh",
					},
					PanelPort:     23879,
					NodeEnabled:   false,
					DeviceEnabled: true,
					RoomRoles:     &roomRoles{Device: true, Node: false},
					NotesPath:     "/home/dev/.config/tunn.sh/NOTES.md",
					Device: deviceStatus{
						Installed:         false,
						Running:           true,
						Mode:              "foreground",
						Listen:            "127.0.0.1:23879",
						PanelURL:          "http://127.0.0.1:23879/",
						Relay:             "tunn.sh",
						LogPath:           "/home/dev/.local/state/tunn/daemon.log",
						WebEnabled:        true,
						PAC:               "http://127.0.0.1:23879/proxy.pac",
						PACState:          "unsupported",
						Unsupported:       true,
						UnsupportedReason: "Automatic system PAC is unavailable on this desktop",
						Exit: &exitStatus{
							Enabled:   false,
							Status:    string(exit.StatusIdle),
							Listen:    "127.0.0.1:23880",
							SOCKS5URL: "socks5h://127.0.0.1:23880",
							HTTPURL:   "http://127.0.0.1:23880",
						},
					},
				},
			},
			{
				Name:        "pure_node_device_stopped",
				Description: "Unified daemon running Node only with Device subsystem stopped",
				Wire: statusReport{
					DaemonStatus: node.DaemonStatus{
						Running:   true,
						PID:       5150,
						Mode:      "systemd",
						UnitPath:  "/home/dev/.config/systemd/user/tunn.service",
						StateDir:  "/home/dev/.local/state/tunn",
						LogPath:   "/home/dev/.local/state/tunn/daemon.log",
						Binary:    "/home/dev/.cache/tunn.sh/tunn",
						State:     "connected",
						Room:      "calm-otter-42",
						Node:      "workstation-a",
						Relay:     "tunn.sh",
						Transport: ":22",
						Since:     &since,
					},
					PanelPort:     22879,
					NodeEnabled:   true,
					DeviceEnabled: false,
					RoomRoles:     &roomRoles{Device: false, Node: true},
					NotesPath:     "/home/dev/.config/tunn.sh/NOTES.md",
					Device: deviceStatus{
						Installed:  true,
						Running:    false,
						Mode:       "systemd",
						UnitPath:   "/home/dev/.config/systemd/user/tunn.service",
						Listen:     "127.0.0.1:22879",
						PanelURL:   "http://127.0.0.1:22879/",
						Relay:      "tunn.sh",
						LogPath:    "/home/dev/.local/state/tunn/daemon.log",
						WebEnabled: false,
						PAC:        "http://127.0.0.1:22879/proxy.pac",
						PACState:   "off",
						Exit: &exitStatus{
							Enabled:   false,
							Status:    string(exit.StatusIdle),
							Listen:    "127.0.0.1:22880",
							SOCKS5URL: "socks5h://127.0.0.1:22880",
							HTTPURL:   "http://127.0.0.1:22880",
						},
					},
				},
			},
		},
	}
}

func buildLocalAPIExitContract() contractDoc[exitStatus] {
	nodes := []exitNodeInfo{
		{
			Name:     "exit-box",
			Status:   "online",
			Platform: "linux/amd64",
			Note:     "Primary exit relay",
			HostKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExitBoxFixtureKey",
			NAT:      "cone",
			Relay:    true,
		},
		{
			Name:     "backup-exit",
			Status:   "online",
			Platform: "darwin/arm64",
			HostKey:  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBackupExitFixtureKey",
			NAT:      "symmetric",
			Relay:    true,
		},
		{
			Name:     "offline-exit",
			Status:   "offline",
			Platform: "linux/amd64",
			Relay:    true,
		},
		{
			Name:     "workstation-b",
			Status:   "online",
			Platform: "linux/arm64",
			Relay:    false,
		},
	}

	return contractDoc[exitStatus]{
		Version:  1,
		Contract: "localapi_exit",
		Cases: []contractCase[exitStatus]{
			{
				Name:        "idle_with_sorted_nodes",
				Description: "Idle exit status with relay-capable and non-relay room nodes",
				Wire: exitStatus{
					Enabled:   false,
					Status:    string(exit.StatusIdle),
					Listen:    "127.0.0.1:22880",
					SOCKS5URL: "socks5h://127.0.0.1:22880",
					HTTPURL:   "http://127.0.0.1:22880",
					Nodes:     nodes,
				},
			},
			{
				Name:        "direct_active",
				Description: "Active exit session over direct QUIC",
				Wire: exitStatus{
					Enabled:      true,
					SelectedNode: "exit-box",
					Status:       string(exit.StatusDirect),
					Listen:       "127.0.0.1:22880",
					SOCKS5URL:    "socks5h://127.0.0.1:22880",
					HTTPURL:      "http://127.0.0.1:22880",
					Nodes:        nodes,
				},
			},
			{
				Name:        "direct_wan_active",
				Description: "Active exit session over direct-wan QUIC",
				Wire: exitStatus{
					Enabled:      true,
					SelectedNode: "exit-box",
					Status:       string(exit.StatusDirectWAN),
					Listen:       "127.0.0.1:22880",
					SOCKS5URL:    "socks5h://127.0.0.1:22880",
					HTTPURL:      "http://127.0.0.1:22880",
					Nodes:        nodes,
				},
			},
			{
				Name:        "peer_relay_active",
				Description: "Active exit session over peer-relay (AMP/GENEVE)",
				Wire: exitStatus{
					Enabled:      true,
					SelectedNode: "exit-box",
					Status:       string(exit.StatusPeerRelay),
					Listen:       "127.0.0.1:22880",
					SOCKS5URL:    "socks5h://127.0.0.1:22880",
					HTTPURL:      "http://127.0.0.1:22880",
					Nodes:        nodes,
				},
			},
			{
				Name:        "udp_blocked_with_error",
				Description: "Selected exit node unreachable over UDP",
				Wire: exitStatus{
					Enabled:      true,
					SelectedNode: "backup-exit",
					Status:       string(exit.StatusUDPBlocked),
					LastError:    exit.ErrUDPBlocked.Error(),
					Listen:       "127.0.0.1:22880",
					SOCKS5URL:    "socks5h://127.0.0.1:22880",
					HTTPURL:      "http://127.0.0.1:22880",
					Nodes:        nodes,
				},
			},
			{
				Name:        "nodes_fetch_error",
				Description: "Idle exit status when room node discovery failed",
				Wire: exitStatus{
					Enabled:         false,
					Status:          string(exit.StatusIdle),
					NodesFetchError: "ssh tunn.sh info --json: connection refused",
				},
			},
		},
	}
}

func buildLocalAPIWebToggleContract() contractDoc[webToggleResp] {
	return contractDoc[webToggleResp]{
		Version:  1,
		Contract: "localapi_web_toggle",
		Cases: []contractCase[webToggleResp]{
			{
				Name:        "enabled_active",
				Description: "POST /v1/web enabled=true applied cleanly to OS proxy interfaces",
				Wire: webToggleResp{
					Enabled:  true,
					PACURL:   "http://127.0.0.1:22879/proxy.pac",
					PACState: "active",
					Applied:  []string{"Wi-Fi", "Ethernet"},
				},
			},
			{
				Name:        "enabled_conflict",
				Description: "POST /v1/web enabled=true encountered existing proxy slot conflict with target, kind, and detail",
				Wire: webToggleResp{
					Enabled:  true,
					PACURL:   "http://127.0.0.1:22879/proxy.pac",
					PACState: "conflict",
					Conflicts: []sysproxy.Conflict{
						{
							Target: "Wi-Fi",
							Kind:   "pac",
							Detail: "Auto Proxy URL already set to http://127.0.0.1:8080/pac",
						},
					},
				},
			},
			{
				Name:        "enabled_unsupported",
				Description: "POST /v1/web enabled=true on a platform without automatic system PAC support",
				Wire: webToggleResp{
					Enabled:           true,
					PACURL:            "http://127.0.0.1:22879/proxy.pac",
					PACState:          "unsupported",
					Unsupported:       true,
					UnsupportedReason: "no supported desktop proxy backend",
				},
			},
			{
				Name:        "disabled_off",
				Description: "POST /v1/web enabled=false restored owned slots and skipped modified ones",
				Wire: webToggleResp{
					Enabled:  false,
					PACURL:   "http://127.0.0.1:22879/proxy.pac",
					PACState: "off",
					Restored: []string{"Wi-Fi"},
					Skipped:  []string{"Ethernet"},
				},
			},
		},
	}
}

func verifyOrUpdateContract[T any](t *testing.T, relPath string, doc contractDoc[T]) {
	t.Helper()
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", relPath, err)
	}
	got = append(got, '\n')

	if *updateContractVectors {
		if err := os.MkdirAll(filepath.Dir(relPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(relPath), err)
		}
		if err := os.WriteFile(relPath, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", relPath, err)
		}
	}

	want, err := os.ReadFile(relPath)
	if err != nil {
		t.Fatalf("read %s (run with -update to generate): %v", relPath, err)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("%s out of date; run `go test ./cmd/tunn -run TestLocalAPIGoldenContracts -update`", relPath)
	}

	var parsed contractDoc[T]
	if err := json.Unmarshal(want, &parsed); err != nil {
		t.Fatalf("unmarshal %s: %v", relPath, err)
	}
	roundTrip, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		t.Fatalf("re-marshal %s: %v", relPath, err)
	}
	roundTrip = append(roundTrip, '\n')
	if !bytes.Equal(roundTrip, want) {
		t.Fatalf("round-trip mismatch for %s:\ngot:\n%s\nwant:\n%s", relPath, roundTrip, want)
	}
}

func TestLocalAPIGoldenContracts(t *testing.T) {
	t.Parallel()
	verifyOrUpdateContract(t, localAPIStatusContractPath, buildLocalAPIStatusContract())
	verifyOrUpdateContract(t, localAPIExitContractPath, buildLocalAPIExitContract())
	verifyOrUpdateContract(t, localAPIWebToggleContractPath, buildLocalAPIWebToggleContract())
}

// TestForegroundDeviceStatusAndRelayRoundTrip verifies that `tunn up -f` runs
// through daemonSupervisor's unified /v1/status handler (exposing room_roles,
// live panel_port, foreground device.mode) and that statusReport unmarshals
// Relay directly into DaemonStatus.Relay without shadowing.
func TestForegroundDeviceStatusAndRelayRoundTrip(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	readyCh := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: "127.0.0.1:0",
			RelayOverride:   "relay.example.test:2222",
			RelaySet:        true,
			LogPath:         daemonLogFilePath(),
			Deps: daemonDeps{
				RunSignal: func(ctx context.Context, _ cli.SignalProxyConfig) error {
					<-ctx.Done()
					return ctx.Err()
				},
				ExitListenAddr: func(int) string { return "127.0.0.1:0" },
				FetchRoomInfo: func(context.Context, string) (roomInfo, error) {
					return roomInfo{
						Roles: &roomRoles{Device: true, Node: false},
						Nodes: []exitNodeInfo{{Name: "exit-box", Status: "online", Relay: true}},
					}, nil
				},
				RestorePAC: func(string) ([]string, []string, error) { return nil, nil, nil },
			},
			OnReady: func(bound, _ string) { readyCh <- bound },
		}, &strings.Builder{})
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("foreground device supervisor did not become ready")
	}
	t.Cleanup(func() {
		cancel()
		<-doneCh
	})

	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		resp, err := http.Get("http://" + addr + "/v1/status")
		if err != nil {
			t.Fatalf("GET /v1/status: %v", err)
		}
		var rep statusReport
		err = json.NewDecoder(resp.Body).Decode(&rep)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("decode /v1/status: %v", err)
		}
		if rep.RoomRoles != nil {
			if rep.DaemonStatus.Relay != "relay.example.test:2222" {
				t.Fatalf("DaemonStatus.Relay = %q, want relay.example.test:2222", rep.DaemonStatus.Relay)
			}
			if rep.PanelPort == 0 {
				t.Fatal("PanelPort = 0, want live bound port")
			}
			if !rep.DeviceEnabled || rep.NodeEnabled {
				t.Fatalf("DeviceEnabled=%v NodeEnabled=%v, want true/false", rep.DeviceEnabled, rep.NodeEnabled)
			}
			if rep.Device.Mode != "foreground" {
				t.Fatalf("Device.Mode = %q, want foreground", rep.Device.Mode)
			}
			if !rep.RoomRoles.Device || rep.RoomRoles.Node {
				t.Fatalf("RoomRoles = %+v, want {Device:true Node:false}", *rep.RoomRoles)
			}
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("GET /v1/status never populated room_roles in foreground device mode")
		}
	}
}

// ── room_info contract (folded from room_info_contract_test.go) ──────────

func TestCmdTunnRoomInfoMatchesContract(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../../testdata/contracts/room_info.json")
	if err != nil {
		t.Fatalf("read room_info.json: %v", err)
	}
	var doc struct {
		Version  int    `json:"version"`
		Contract string `json:"contract"`
		Cases    []struct {
			Name string          `json:"name"`
			Wire json.RawMessage `json:"wire"`
		} `json:"cases"`
		EdgeCases []struct {
			Name string          `json:"name"`
			Wire json.RawMessage `json:"wire"`
		} `json:"edge_cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal room_info.json: %v", err)
	}
	if doc.Version != 1 || doc.Contract != "room_info" {
		t.Fatalf("unexpected contract header: version=%d contract=%q", doc.Version, doc.Contract)
	}
	if len(doc.Cases) < 9 {
		t.Fatalf("expected >= 9 room_info cases, got %d", len(doc.Cases))
	}

	byName := make(map[string]json.RawMessage, len(doc.Cases))
	for _, c := range doc.Cases {
		byName[c.Name] = c.Wire
		info, err := parseRoomInfo(c.Wire)
		if err != nil {
			t.Fatalf("case %q: parseRoomInfo failed: %v", c.Name, err)
		}

		var wireMap map[string]any
		if err := json.Unmarshal(c.Wire, &wireMap); err != nil {
			t.Fatalf("case %q: unmarshal wire: %v", c.Name, err)
		}
		wantNodes, _ := wireMap["nodes"].([]any)
		if len(info.Nodes) != len(wantNodes) {
			t.Errorf("case %q: len(Nodes) = %d, want %d", c.Name, len(info.Nodes), len(wantNodes))
		}

		_, hasDevices := wireMap["devices"]
		if hasDevices {
			if info.Roles == nil || !info.Roles.Device {
				t.Errorf("case %q: expected Roles.Device=true when devices array is present, got %+v", c.Name, info.Roles)
			}
		}
	}

	// Verify detailed exitNodeInfo field extraction on key vectors.
	full, err := parseRoomInfo(byName["full_online_and_offline_nodes"])
	if err != nil {
		t.Fatalf("full_online_and_offline_nodes: %v", err)
	}
	nodeByName := map[string]exitNodeInfo{}
	for _, n := range full.Nodes {
		nodeByName[n.Name] = n
	}
	ws, ok := nodeByName["workstation-a"]
	if !ok {
		t.Fatalf("missing workstation-a in %+v", full.Nodes)
	}
	if ws.Status != "online" || ws.Platform != "linux/amd64" || ws.Note != "primary dev box" ||
		ws.NAT != "cone" || ws.HostKey == "" || ws.Relay {
		t.Errorf("workstation-a exitNodeInfo = %+v", ws)
	}

	// Verify relay_node sets Relay=true and sorts exit-capable online node first.
	relayCase, err := parseRoomInfo(byName["relay_node"])
	if err != nil {
		t.Fatalf("relay_node: %v", err)
	}
	if len(relayCase.Nodes) != 2 || relayCase.Nodes[0].Name != "exit-box" || !relayCase.Nodes[0].Relay {
		t.Fatalf("relay_node sorted nodes = %+v, want exit-box with Relay=true first", relayCase.Nodes)
	}

	// Verify devices_omitted_for_node_caller detects Roles.Device=false cleanly.
	nodeOnly, err := parseRoomInfo(byName["devices_omitted_for_node_caller"])
	if err != nil {
		t.Fatalf("devices_omitted_for_node_caller: %v", err)
	}
	if nodeOnly.Roles != nil && nodeOnly.Roles.Device {
		t.Errorf("devices_omitted_for_node_caller: expected Device=false, got %+v", nodeOnly.Roles)
	}

	// Verify edge case null_nodes_and_cached_relay_host_key parses without error.
	for _, ec := range doc.EdgeCases {
		if ec.Name == "null_nodes_and_cached_relay_host_key" {
			info, err := parseRoomInfo(ec.Wire)
			if err != nil {
				t.Fatalf("edge %q: parseRoomInfo failed: %v", ec.Name, err)
			}
			if len(info.Nodes) != 0 {
				t.Errorf("edge %q: len(Nodes) = %d, want 0", ec.Name, len(info.Nodes))
			}
		}
	}
}
