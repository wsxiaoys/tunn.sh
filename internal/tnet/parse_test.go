package tnet

import (
	"encoding/json"
	"os"
	"testing"
)

func TestParseRoomInfoMatchesContract(t *testing.T) {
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

	byName := make(map[string]roomInfoPayload, len(doc.Cases))
	for _, c := range doc.Cases {
		// parseRoomInfo expects single-line JSON (like `info --json` stdout) and
		// tolerates preceding SSH banner lines.
		compact, err := json.Marshal(c.Wire)
		if err != nil {
			t.Fatalf("case %q: compact wire: %v", c.Name, err)
		}
		withBanner := append([]byte("Welcome to tunn.sh\n"), compact...)
		withBanner = append(withBanner, '\n')

		payload, err := parseRoomInfo(withBanner)
		if err != nil {
			t.Fatalf("case %q: parseRoomInfo failed: %v", c.Name, err)
		}
		if payload.Room != "calm-otter-42" {
			t.Errorf("case %q: Room = %q, want calm-otter-42", c.Name, payload.Room)
		}
		if payload.Nodes == nil {
			t.Errorf("case %q: Nodes must never be nil", c.Name)
		}
		byName[c.Name] = payload
	}

	// Verify all tnet.Node wire fields on full_online_and_offline_nodes.
	full := byName["full_online_and_offline_nodes"]
	if full.Self != "dev" || len(full.Nodes) != 3 {
		t.Fatalf("full_online_and_offline_nodes = %+v", full)
	}
	ws := full.Nodes[2]
	if ws.Name != "workstation-a" || ws.Status != "online" || ws.Platform != "linux/amd64" ||
		ws.Note != "primary dev box" || ws.HostKey == "" || ws.NAT != "cone" || ws.Shell != "herdr" {
		t.Errorf("workstation-a tnet.Node = %+v", ws)
	}

	// Verify restricted, sleeping, and relay flags round-trip accurately.
	restricted := byName["restricted_node"]
	if len(restricted.Nodes) != 2 || !restricted.Nodes[0].Restricted || restricted.Nodes[1].Restricted {
		t.Errorf("restricted_node = %+v", restricted.Nodes)
	}
	sleeping := byName["sleeping_node"]
	if len(sleeping.Nodes) != 2 || sleeping.Nodes[0].Status != "sleeping" {
		t.Errorf("sleeping_node = %+v", sleeping.Nodes)
	}
	relay := byName["relay_node"]
	if len(relay.Nodes) != 2 || !relay.Nodes[0].Relay || relay.Nodes[1].Relay {
		t.Errorf("relay_node = %+v", relay.Nodes)
	}
	empty := byName["empty_nodes_list"]
	if len(empty.Nodes) != 0 || empty.Nodes == nil {
		t.Errorf("empty_nodes_list = %+v", empty)
	}

	// Verify edge cases: null nodes -> empty slice; watch error & missing room -> error.
	for _, ec := range doc.EdgeCases {
		compact, err := json.Marshal(ec.Wire)
		if err != nil {
			t.Fatalf("edge %q: compact wire: %v", ec.Name, err)
		}
		switch ec.Name {
		case "null_nodes_and_cached_relay_host_key":
			payload, err := parseRoomInfo(compact)
			if err != nil {
				t.Fatalf("edge %q: unexpected error: %v", ec.Name, err)
			}
			if payload.Nodes == nil || len(payload.Nodes) != 0 {
				t.Errorf("edge %q: Nodes = %#v, want empty non-nil slice", ec.Name, payload.Nodes)
			}
		case "watch_error_envelope", "missing_room_field":
			if _, err := parseRoomInfo(compact); err == nil {
				t.Errorf("edge %q: expected parseRoomInfo error, got nil", ec.Name)
			}
		}
	}
}
