package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/tun"
)

// updateTunContractVectors rewrites testdata/contracts/tun_ffi.json;
// run `go test ./cmd/libtunn -run TestTunFFIContractGolden -update`.
var updateTunContractVectors = flag.Bool("update", false, "rewrite testdata/contracts/tun_ffi.json")

const tunFFIContractPath = "../../testdata/contracts/tun_ffi.json"

type tunFFIContractDoc struct {
	Version             int                         `json:"version"`
	Contract            string                      `json:"contract"`
	ValidExitStatuses   []string                    `json:"valid_exit_statuses"`
	NetworkConfig       []tunFFIContractRow         `json:"network_config"`
	StartConfigJSON     []tunFFIStartConfigContract `json:"start_config_json"`
	UpstreamDNSSanitize []tunFFIUpstreamDNSContract `json:"upstream_dns_sanitize"`
	NodesJSON           []tunFFINodesJSONContract   `json:"nodes_json"`
	Start               []tunFFIContractRow         `json:"start"`
	SetExit             []tunFFIContractRow         `json:"set_exit"`
	SetRoutePolicy      []tunFFIContractRow         `json:"set_route_policy"`
	Status              []tunFFIContractRow         `json:"status"`
	Ok                  []tunFFIContractRow         `json:"ok"`
}

type tunFFIStartConfigContract struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Config      tunStartConfig  `json:"config"`
	Wire        json.RawMessage `json:"wire"`
}

type tunFFIUpstreamDNSContract struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	RawCSV      string `json:"raw_csv"`
	Want        string `json:"want"`
}

type tunFFINodesJSONContract struct {
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Nodes       []exitdial.NodeEntry `json:"nodes"`
	Wire        json.RawMessage      `json:"wire"`
}

type tunFFIContractRow struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	ExpectOK    bool            `json:"expect_ok"`
	Wire        json.RawMessage `json:"wire"`
}

func mustRawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return json.RawMessage(b)
}

func buildTunFFIContract(t *testing.T) tunFFIContractDoc {
	t.Helper()
	sampleStartCfg := tunStartConfig{
		MTU:     iosTUNMTU,
		Relay:   "tunn.sh",
		HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestRelayHostKey",
		Nodes: []exitdial.NodeEntry{
			{Name: "tokyo", HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestTokyoHostKey"},
		},
		ExitNode:              "tokyo",
		RoutePolicy:           "bypass:86",
		UpstreamDNS:           "192.168.1.1,2606:4700:4700::1111",
		InitialInterfaceIndex: 7,
		RewriteHosts:          []string{"laptop.tunn:22879"},
	}
	return tunFFIContractDoc{
		Version:  1,
		Contract: "tun_ffi",
		ValidExitStatuses: []string{
			string(exit.StatusIdle),
			string(exit.StatusDirect),
			string(exit.StatusDirectWAN),
			string(exit.StatusPeerRelay),
			string(exit.StatusUDPBlocked),
		},
		NetworkConfig: []tunFFIContractRow{
			{
				Name:        "default",
				Description: "tunn_tun_network_config on non-iOS platforms (Android/desktop, MTU 1360)",
				ExpectOK:    true,
				Wire:        mustRawJSON(t, tunNetworkConfigForMTU(tun.DefaultMTU)),
			},
			{
				Name:        "ios",
				Description: "tunn_tun_network_config on iOS PacketTunnel (MTU 4064)",
				ExpectOK:    true,
				Wire:        mustRawJSON(t, tunNetworkConfigForMTU(iosTUNMTU)),
			},
		},
		StartConfigJSON: []tunFFIStartConfigContract{
			{
				Name:        "full_ios_atomic_start",
				Description: "tunn_tun_start_json configJSON payload (keyPEM passed separately)",
				Config:      sampleStartCfg,
				Wire:        mustRawJSON(t, sampleStartCfg),
			},
		},
		UpstreamDNSSanitize: []tunFFIUpstreamDNSContract{
			{
				Name:        "mixed_loop_and_dual_stack",
				Description: "filters loop/unusable ranges, unmaps ::ffff:, preserves order and custom ports, appends default",
				RawCSV:      "198.18.0.1:53,198.18.0.2,198.19.10.20,::ffff:198.18.0.1,127.0.0.1,::1,0.0.0.0,::,fe80::1%en0,169.254.1.1,224.0.0.251,ff02::fb,192.168.1.1,::ffff:8.8.8.8,2606:4700:4700::1111,[2001:4860:4860::8888]:5353,192.168.1.1:53,not-an-ip",
				Want:        "192.168.1.1:53,8.8.8.8:53,[2606:4700:4700::1111]:53,[2001:4860:4860::8888]:5353,default",
			},
			{
				Name:        "only_unusable_returns_empty",
				Description: "returns empty string when all OS DNS entries are loop/unusable",
				RawCSV:      "198.18.0.1,127.0.0.1,::1,fe80::1",
				Want:        "",
			},
		},
		NodesJSON: []tunFFINodesJSONContract{
			{
				Name:        "multiple_nodes",
				Description: "tunn_tun_start and tunn_tun_update_nodes nodesJSON input array",
				Nodes: []exitdial.NodeEntry{
					{Name: "tokyo", HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestTokyoHostKey"},
					{Name: "london", HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestLondonHostKey"},
				},
				Wire: mustRawJSON(t, []exitdial.NodeEntry{
					{Name: "tokyo", HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestTokyoHostKey"},
					{Name: "london", HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestLondonHostKey"},
				}),
			},
			{
				Name:        "empty",
				Description: "empty room node list",
				Nodes:       []exitdial.NodeEntry{},
				Wire:        mustRawJSON(t, []exitdial.NodeEntry{}),
			},
		},
		Start: []tunFFIContractRow{
			{
				Name:        "connected_direct_wan",
				Description: "tunn_tun_start / tunn_tun_start_json succeeded with exit node over direct-wan",
				ExpectOK:    true,
				Wire: mustRawJSON(t, tunStartReply{
					OK:     true,
					ID:     "tun-1",
					Node:   "tokyo",
					Status: string(exit.StatusDirectWAN),
					Policy: "bypass:86",
				}),
			},
			{
				Name:        "idle_without_exit",
				Description: "tunn_tun_start / tunn_tun_start_json succeeded with no exit node selected yet",
				ExpectOK:    true,
				Wire: mustRawJSON(t, tunStartReply{
					OK:     true,
					ID:     "tun-2",
					Node:   "",
					Status: string(exit.StatusIdle),
					Policy: "",
				}),
			},
			{
				Name:        "error_dial_failed",
				Description: "tunn_tun_start / tunn_tun_start_json returned an error envelope",
				ExpectOK:    false,
				Wire:        mustRawJSON(t, errorReply{Error: "dial failed"}),
			},
		},
		SetExit: []tunFFIContractRow{
			{
				Name:        "selected_peer_relay",
				Description: "tunn_tun_set_exit switched to exit node over peer-relay",
				ExpectOK:    true,
				Wire: mustRawJSON(t, tunSetExitReply{
					OK:     true,
					Node:   "london",
					Status: string(exit.StatusPeerRelay),
					Policy: "bypass:86",
				}),
			},
			{
				Name:        "selected_direct",
				Description: "tunn_tun_set_exit switched to exit node over direct LAN",
				ExpectOK:    true,
				Wire: mustRawJSON(t, tunSetExitReply{
					OK:     true,
					Node:   "tokyo",
					Status: string(exit.StatusDirect),
					Policy: "",
				}),
			},
			{
				Name:        "cleared_idle",
				Description: "tunn_tun_set_exit cleared the active exit node",
				ExpectOK:    true,
				Wire: mustRawJSON(t, tunSetExitReply{
					OK:     true,
					Node:   "",
					Status: string(exit.StatusIdle),
					Policy: "",
				}),
			},
			{
				Name:        "error_udp_blocked",
				Description: "tunn_tun_set_exit failed because UDP is blocked",
				ExpectOK:    false,
				Wire:        mustRawJSON(t, errorReply{Error: exit.ErrUDPBlocked.Error()}),
			},
		},
		SetRoutePolicy: []tunFFIContractRow{
			{
				Name:        "bypass_cn",
				Description: "tunn_tun_set_route_policy updated policy to bypass:86",
				ExpectOK:    true,
				Wire: mustRawJSON(t, tunSetRoutePolicyReply{
					OK:     true,
					Policy: "bypass:86",
				}),
			},
			{
				Name:        "all",
				Description: "tunn_tun_set_route_policy updated policy to all",
				ExpectOK:    true,
				Wire: mustRawJSON(t, tunSetRoutePolicyReply{
					OK:     true,
					Policy: "all",
				}),
			},
			{
				Name:        "error_invalid_policy",
				Description: "tunn_tun_set_route_policy rejected an invalid policy",
				ExpectOK:    false,
				Wire:        mustRawJSON(t, errorReply{Error: "invalid route policy"}),
			},
		},
		Status: []tunFFIContractRow{
			{
				Name:        "active_direct_wan",
				Description: "tunn_tun_status snapshot on direct-wan with live counters",
				ExpectOK:    true,
				Wire: mustRawJSON(t, tunStatusReply{
					OK:     true,
					Node:   "tokyo",
					Status: string(exit.StatusDirectWAN),
					Policy: "bypass:86",
					Stats: tunStatsReply{
						ActiveTCP:   3,
						TotalTCP:    42,
						ActiveUDP:   1,
						TotalUDP:    12,
						DNSQueries:  95,
						FakeIPAlloc: 18,
						RxBytes:     1048576,
						TxBytes:     262144,
					},
				}),
			},
			{
				Name:        "active_peer_relay",
				Description: "tunn_tun_status snapshot on peer-relay with all policy",
				ExpectOK:    true,
				Wire: mustRawJSON(t, tunStatusReply{
					OK:     true,
					Node:   "london",
					Status: string(exit.StatusPeerRelay),
					Policy: "all",
					Stats: tunStatsReply{
						ActiveTCP:   1,
						TotalTCP:    5,
						ActiveUDP:   0,
						TotalUDP:    2,
						DNSQueries:  10,
						FakeIPAlloc: 4,
						RxBytes:     8192,
						TxBytes:     4096,
					},
				}),
			},
			{
				Name:        "udp_blocked",
				Description: "tunn_tun_status snapshot when exit transport is UDP blocked",
				ExpectOK:    true,
				Wire: mustRawJSON(t, tunStatusReply{
					OK:     true,
					Node:   "london",
					Status: string(exit.StatusUDPBlocked),
					Policy: "all",
					Stats:  tunStatsReply{},
				}),
			},
			{
				Name:        "error_unknown_tun",
				Description: "tunn_tun_status called on an unknown handle",
				ExpectOK:    false,
				Wire:        mustRawJSON(t, errorReply{Error: errUnknownTUN.Error()}),
			},
		},
		Ok: []tunFFIContractRow{
			{
				Name:        "ok",
				Description: "success-only tunn_tun_* reply (stop, update_nodes, set_rewrite_hosts, set_default_interface, notify_network_change)",
				ExpectOK:    true,
				Wire:        mustRawJSON(t, okReply{OK: true}),
			},
			{
				Name:        "error_unknown_tun",
				Description: "error reply when tunnel handle is unknown",
				ExpectOK:    false,
				Wire:        mustRawJSON(t, errorReply{Error: errUnknownTUN.Error()}),
			},
		},
	}
}

func TestTunFFIContractGolden(t *testing.T) {
	t.Parallel()
	doc := buildTunFFIContract(t)
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal tun_ffi contract: %v", err)
	}
	got = append(got, '\n')

	if *updateTunContractVectors {
		if err := os.MkdirAll(filepath.Dir(tunFFIContractPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(tunFFIContractPath), err)
		}
		if err := os.WriteFile(tunFFIContractPath, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", tunFFIContractPath, err)
		}
		return
	}

	want, err := os.ReadFile(tunFFIContractPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test ./cmd/libtunn -run TestTunFFIContractGolden -update`)", tunFFIContractPath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s drifted from Go reply structs (run `go test ./cmd/libtunn -run TestTunFFIContractGolden -update`)", tunFFIContractPath)
	}

	// Verify parseNodes accepts every golden nodes_json wire vector and round-trips exactly.
	for _, row := range doc.NodesJSON {
		parsed, err := parseNodes(string(row.Wire))
		if err != nil {
			t.Fatalf("parseNodes(%s): %v", row.Name, err)
		}
		if len(parsed) != len(row.Nodes) {
			t.Fatalf("parseNodes(%s) len = %d, want %d", row.Name, len(parsed), len(row.Nodes))
		}
		for i := range row.Nodes {
			if parsed[i] != row.Nodes[i] {
				t.Fatalf("parseNodes(%s)[%d] = %+v, want %+v", row.Name, i, parsed[i], row.Nodes[i])
			}
		}
	}

	// Verify start_config_json wire vectors unmarshal cleanly and never carry private key fields.
	for _, row := range doc.StartConfigJSON {
		var rawMap map[string]any
		if err := json.Unmarshal(row.Wire, &rawMap); err != nil {
			t.Fatalf("unmarshal start_config_json(%s) map: %v", row.Name, err)
		}
		for _, forbidden := range []string{"key", "key_pem", "keyPEM", "private_key", "private_key_pem"} {
			if _, exists := rawMap[forbidden]; exists {
				t.Fatalf("start_config_json(%s) must never embed private key field %q", row.Name, forbidden)
			}
		}
		var decoded tunStartConfig
		if err := json.Unmarshal(row.Wire, &decoded); err != nil {
			t.Fatalf("unmarshal start_config_json(%s): %v", row.Name, err)
		}
		if decoded.MTU != row.Config.MTU || decoded.Relay != row.Config.Relay ||
			decoded.HostKey != row.Config.HostKey || decoded.ExitNode != row.Config.ExitNode ||
			decoded.RoutePolicy != row.Config.RoutePolicy || decoded.UpstreamDNS != row.Config.UpstreamDNS ||
			decoded.InitialInterfaceIndex != row.Config.InitialInterfaceIndex ||
			len(decoded.Nodes) != len(row.Config.Nodes) || len(decoded.RewriteHosts) != len(row.Config.RewriteHosts) {
			t.Fatalf("start_config_json(%s) round-trip mismatch: got %+v, want %+v", row.Name, decoded, row.Config)
		}
	}

	// Verify sanitizeOSUpstreamDNS matches every golden vector.
	for _, row := range doc.UpstreamDNSSanitize {
		if got := sanitizeOSUpstreamDNS(row.RawCSV); got != row.Want {
			t.Fatalf("sanitizeOSUpstreamDNS(%s) = %q, want %q", row.Name, got, row.Want)
		}
	}
}
