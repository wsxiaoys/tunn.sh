package main

import (
	"encoding/json"
	"os"
	"testing"
)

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
