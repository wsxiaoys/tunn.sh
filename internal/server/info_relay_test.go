package server

import (
	"encoding/json"
	"testing"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func TestInfoJSONRelayField(t *testing.T) {
	t.Parallel()
	devKey, _ := syntheticSSHKey(t, 0x50)
	dev := store.Device{Name: "dev", Key: devKey, Kind: store.KindSSH}
	room := store.Room{
		ID:      "relay-room-1",
		Devices: []store.Device{dev},
		Nodes: []store.Node{
			{Name: "exit-node", Key: "k-exit"},
			{Name: "plain-node", Key: "k-plain"},
			{Name: "offline-node", Key: "k-off"},
		},
	}
	me := store.LookupResult{Room: room, Device: &dev}
	online := []mesh.NodeInfo{
		{
			Name:     "exit-node",
			Key:      "k-exit",
			Platform: "linux/amd64",
			Kinds:    []string{proto.StreamSSH, proto.StreamRelay},
		},
		{
			Name:     "plain-node",
			Key:      "k-plain",
			Platform: "linux/amd64",
			Kinds:    []string{proto.StreamSSH},
		},
	}

	raw, err := marshalInfoJSONWithAgents(room, me, online, nil, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithAgents: %v", err)
	}

	var parsed struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(parsed.Nodes) != 3 {
		t.Fatalf("nodes = %d, want 3", len(parsed.Nodes))
	}

	byName := map[string]map[string]any{}
	for _, n := range parsed.Nodes {
		byName[n["name"].(string)] = n
	}

	if v, ok := byName["exit-node"]["relay"]; !ok || v != true {
		t.Errorf("exit-node relay = %v (present=%v), want true", v, ok)
	}
	if v, ok := byName["plain-node"]["relay"]; ok {
		t.Errorf("plain-node relay should be omitted, got %v", v)
	}
	if v, ok := byName["offline-node"]["relay"]; ok {
		t.Errorf("offline-node relay should be omitted, got %v", v)
	}
}
