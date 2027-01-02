package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/stun"
)

// updateContractVectors rewrites testdata/contracts/room_info.json;
// run `go test ./internal/server -run TestRoomInfoGolden -update`.
var updateContractVectors = flag.Bool("update", false, "rewrite testdata/contracts/room_info.json")

const roomInfoContractPath = "../../testdata/contracts/room_info.json"

type roomInfoContractDoc struct {
	Version   int                    `json:"version"`
	Contract  string                 `json:"contract"`
	Cases     []roomInfoContractCase `json:"cases"`
	EdgeCases []roomInfoEdgeCase     `json:"edge_cases"`
}

type roomInfoContractCase struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Wire        infoOutput `json:"wire"`
}

type roomInfoEdgeCase struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Wire        map[string]any `json:"wire"`
}

func syntheticSSHKey(t *testing.T, seedStart byte) (authKey string, fingerprint string) {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = seedStart + byte(i)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub, err := gossh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatalf("gossh.NewPublicKey: %v", err)
	}
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pub))), gossh.FingerprintSHA256(pub)
}

func buildRoomInfoContract(t *testing.T) (roomInfoContractDoc, string, string) {
	t.Helper()

	devKey, devFP := syntheticSSHKey(t, 0x10)
	wsHostKey, _ := syntheticSSHKey(t, 0x20)
	relayHostKey, _ := syntheticSSHKey(t, 0x30)
	_, dev2FP := syntheticSSHKey(t, 0x50)

	since := time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)
	added1 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	added2 := time.Date(2026, 12, 6, 8, 15, 0, 0, time.UTC)
	singleDev := []infoDevice{
		{
			Name:        "dev",
			Fingerprint: devFP,
			Self:        true,
		},
	}

	doc := roomInfoContractDoc{
		Version:  1,
		Contract: "room_info",
		Cases: []roomInfoContractCase{
			{
				Name:        "full_online_and_offline_nodes",
				Description: "Room with an offline node, an online legacy plain-shell node, and a full online node with sealed agent blob",
				Wire: infoOutput{
					Room:    "calm-otter-42",
					Self:    "dev",
					Devices: &singleDev,
					Nodes: []infoNode{
						{
							Name:   "build-box",
							Status: nodeStatusOffline,
							Note:   "",
						},
						{
							Name:     "legacy-box",
							Status:   nodeStatusOnline,
							Platform: "darwin/arm64",
							Note:     "plain shell",
						},
						{
							Name:     "workstation-a",
							Status:   nodeStatusOnline,
							Platform: "linux/amd64",
							Note:     "primary dev box",
							HostKey:  wsHostKey,
							NAT:      stun.NATCone,
							Shell:    "herdr",
							Region:   "sjc",
							Client: &infoClient{
								Commit: "c3ce62f339ca",
								SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
							},
							Since: &since,
							Presence: map[string]*proto.PresenceBlob{
								"agents": {
									CT:  "dGVzdC1jaXBoZXJ0ZXh0",
									Sig: "dGVzdC1zaWduYXR1cmU=",
									Keys: map[string]string{
										devFP: "dGVzdC1zZWFsZWQtZGVr",
									},
								},
							},
						},
					},
				},
			},
			{
				Name:        "empty_nodes_list",
				Description: "Room with no reachable nodes serializes an explicit empty array, never null",
				Wire: infoOutput{
					Room:    "calm-otter-42",
					Self:    "dev",
					Devices: &singleDev,
					Nodes:   []infoNode{},
				},
			},
			{
				Name:        "online_node_with_empty_blob_keys",
				Description: "Online node carrying a sealed blob whose recipient keys map is empty",
				Wire: infoOutput{
					Room: "calm-otter-42",
					Self: "dev",
					Nodes: []infoNode{
						{
							Name:     "workstation-a",
							Status:   nodeStatusOnline,
							Platform: "linux/amd64",
							Note:     "",
							HostKey:  wsHostKey,
							NAT:      stun.NATSymmetric,
							Shell:    "zellij attach -c tunn",
							Region:   "fra",
							Presence: map[string]*proto.PresenceBlob{
								"agents": {
									CT:   "dGVzdC1jaXBoZXJ0ZXh0",
									Sig:  "dGVzdC1zaWduYXR1cmU=",
									Keys: map[string]string{},
								},
							},
						},
					},
				},
			},
			{
				Name:        "minimal_room_empty_self",
				Description: "Minimal room with empty self and one offline node carrying a note",
				Wire: infoOutput{
					Room: "calm-otter-42",
					Self: "",
					Nodes: []infoNode{
						{
							Name:   "edge-node",
							Status: nodeStatusOffline,
							Note:   "standby edge",
						},
					},
				},
			},
			{
				Name:        "restricted_node",
				Description: "Room with a restricted node (restricted: true) and an unrestricted node (restricted omitted)",
				Wire: infoOutput{
					Room:    "calm-otter-42",
					Self:    "dev",
					Devices: &singleDev,
					Nodes: []infoNode{
						{
							Name:       "sandbox",
							Status:     nodeStatusOnline,
							Platform:   "linux/amd64",
							Note:       "isolated runner",
							Restricted: true,
						},
						{
							Name:   "worker",
							Status: nodeStatusOffline,
							Note:   "",
						},
					},
				},
			},
			{
				Name:        "sleeping_node",
				Description: "Room with a sleeping upstream-backed node (status: sleeping) and an offline plain node (status: offline)",
				Wire: infoOutput{
					Room:    "calm-otter-42",
					Self:    "dev",
					Devices: &singleDev,
					Nodes: []infoNode{
						{
							Name:   "sb-a1b2",
							Status: nodeStatusSleeping,
							Note:   "on-demand sandbox",
						},
						{
							Name:   "worker",
							Status: nodeStatusOffline,
							Note:   "",
						},
					},
				},
			},
			{
				Name:        "devices_for_device_caller",
				Description: "Device caller receives the room's devices array with self: true on its own entry",
				Wire: infoOutput{
					Room: "calm-otter-42",
					Self: "dev",
					Nodes: []infoNode{
						{
							Name:   "worker",
							Status: nodeStatusOffline,
							Note:   "",
						},
					},
					Devices: &[]infoDevice{
						{
							Name:        "dev",
							Fingerprint: devFP,
							Self:        true,
							Added:       added1,
						},
						{
							Name:        "phone",
							Fingerprint: dev2FP,
							Self:        false,
							Added:       added2,
						},
					},
				},
			},
			{
				Name:        "devices_omitted_for_node_caller",
				Description: "Node-only caller receives no devices field in info --json",
				Wire: infoOutput{
					Room: "calm-otter-42",
					Self: "worker",
					Nodes: []infoNode{
						{
							Name:   "build-box",
							Status: nodeStatusOffline,
							Note:   "",
						},
					},
				},
			},
			{
				Name:        "relay_node",
				Description: "Room with an online exit-relay node (relay: true) and an online non-relay node (relay omitted)",
				Wire: infoOutput{
					Room:    "calm-otter-42",
					Self:    "dev",
					Devices: &singleDev,
					Nodes: []infoNode{
						{
							Name:     "exit-box",
							Status:   nodeStatusOnline,
							Platform: "linux/amd64",
							Note:     "exit relay",
							NAT:      stun.NATCone,
							Relay:    true,
						},
						{
							Name:     "worker",
							Status:   nodeStatusOnline,
							Platform: "linux/amd64",
							Note:     "",
						},
					},
				},
			},
		},
		EdgeCases: []roomInfoEdgeCase{
			{
				Name:        "null_nodes_and_cached_relay_host_key",
				Description: "Null nodes array falls back to empty list and cached relay_host_key is trimmed",
				Wire: map[string]any{
					"room":           "calm-otter-42",
					"self":           "dev",
					"nodes":          nil,
					"relay_host_key": "  " + relayHostKey + " \n",
				},
			},
			{
				Name:        "malformed_blob_and_legacy_agents_ignored",
				Description: "Legacy plaintext agents array is ignored, malformed blob drops cleanly, and wrong-typed fields fall back safely without TypeError",
				Wire: map[string]any{
					"room":           "calm-otter-42",
					"self":           42,
					"relay_host_key": 99,
					"nodes": []any{
						map[string]any{
							"name":   "workstation-a",
							"status": "online",
							"note":   "legacy fields",
							"agents": []any{
								map[string]any{
									"tab":   "pane-1",
									"title": "spoof",
									"state": "working",
								},
							},
							"blob": map[string]any{
								"ct":   123,
								"sig":  "dGVzdC1zaWduYXR1cmU=",
								"keys": map[string]any{},
							},
						},
						map[string]any{
							"name":     123,
							"status":   999,
							"platform": 456,
							"note":     false,
							"host_key": []any{"bad"},
							"shell":    map[string]any{"cmd": "herdr"},
						},
					},
				},
			},
			{
				Name:        "watch_error_envelope",
				Description: "Watch error object is rejected by RoomInfo parsing",
				Wire: map[string]any{
					"error": "unexpected EOF",
				},
			},
			{
				Name:        "missing_room_field",
				Description: "Payload missing required room field is rejected with FormatException",
				Wire: map[string]any{
					"self":  "dev",
					"nodes": []any{},
				},
			},
		},
	}

	return doc, devKey, wsHostKey
}

func TestRoomInfoGolden(t *testing.T) {
	t.Parallel()
	doc, devKey, wsHostKey := buildRoomInfoContract(t)
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal contract doc: %v", err)
	}
	got = append(got, '\n')

	if *updateContractVectors {
		if err := os.MkdirAll(filepath.Dir(roomInfoContractPath), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(roomInfoContractPath), err)
		}
		if err := os.WriteFile(roomInfoContractPath, got, 0o644); err != nil {
			t.Fatalf("write %s: %v", roomInfoContractPath, err)
		}
		return
	}

	want, err := os.ReadFile(roomInfoContractPath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test ./internal/server -run TestRoomInfoGolden -update`)", roomInfoContractPath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("contract vectors drifted from %s; if intended, run `go test ./internal/server -run TestRoomInfoGolden -update` and update Dart tests", roomInfoContractPath)
	}

	// Unmarshal committed golden file and verify every case round-trips through infoOutput.
	var parsed struct {
		Version  int    `json:"version"`
		Contract string `json:"contract"`
		Cases    []struct {
			Name string          `json:"name"`
			Wire json.RawMessage `json:"wire"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(want, &parsed); err != nil {
		t.Fatalf("unmarshal committed contract doc: %v", err)
	}
	if parsed.Version != 1 || parsed.Contract != "room_info" {
		t.Fatalf("unexpected contract header: version=%d contract=%q", parsed.Version, parsed.Contract)
	}
	if len(parsed.Cases) != len(doc.Cases) {
		t.Fatalf("case count = %d, want %d", len(parsed.Cases), len(doc.Cases))
	}

	for i, c := range parsed.Cases {
		var decoded infoOutput
		if err := json.Unmarshal(c.Wire, &decoded); err != nil {
			t.Fatalf("case %q: unmarshal infoOutput: %v", c.Name, err)
		}
		if !reflect.DeepEqual(decoded, doc.Cases[i].Wire) {
			t.Errorf("case %q: decoded struct mismatch:\ngot:  %+v\nwant: %+v", c.Name, decoded, doc.Cases[i].Wire)
		}
		remarshaled, err := json.Marshal(decoded)
		if err != nil {
			t.Fatalf("case %q: remarshal: %v", c.Name, err)
		}
		assertJSONSemanticallyEqual(t, c.Name, remarshaled, c.Wire)

		for _, n := range decoded.Nodes {
			if n.NAT != "" && !stun.ValidNAT(n.NAT) {
				t.Errorf("case %q node %q: invalid NAT %q", c.Name, n.Name, n.NAT)
			}
		}
	}

	// Verify empty_nodes_list explicitly encodes [] rather than null.
	if !bytes.Contains(parsed.Cases[1].Wire, []byte(`"nodes": []`)) {
		t.Errorf("empty_nodes_list wire must encode empty array []: %s", parsed.Cases[1].Wire)
	}

	// Verify marshalInfoJSONWithState produces the exact wire JSON for
	// full_online_and_offline_nodes and empty_nodes_list.
	dev := store.Device{Name: "dev", Key: devKey}
	_, otherFP := syntheticSSHKey(t, 0x40)
	since := time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC)

	fullRoom := store.Room{
		ID:      "calm-otter-42",
		Devices: []store.Device{dev},
		Nodes: []store.Node{
			{Name: "build-box", Key: "k-build"},
			{Name: "legacy-box", Key: "k-legacy"},
			{Name: "workstation-a", Key: "k-ws"},
		},
	}
	const wsSHA = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	fullOnline := []mesh.NodeInfo{
		{
			Name:     "workstation-a",
			Key:      "k-ws",
			Platform: "linux/amd64",
			HostKey:  wsHostKey,
			NAT:      stun.NATCone,
			Note:     "primary dev box",
			Shell:    "herdr",
			Region:   "sjc",
			Client: &proto.ClientBuild{
				Commit: "c3ce62f339ca",
				SHA256: wsSHA,
			},
			Since: since,
		},
		{
			Name:     "legacy-box",
			Key:      "k-legacy",
			Platform: "darwin/arm64",
			Note:     "plain shell",
		},
	}
	fullBlobs := map[string]map[string]*proto.PresenceBlob{
		"k-ws": {
			"agents": {
				CT:  "dGVzdC1jaXBoZXJ0ZXh0",
				Sig: "dGVzdC1zaWduYXR1cmU=",
				Keys: map[string]string{
					dev.Fingerprint(): "dGVzdC1zZWFsZWQtZGVr",
					otherFP:           "dGVzdC1vdGhlci1kZWs=",
				},
			},
		},
		"k-build": {
			"agents": {
				CT:   "c3RhbGUtY3Q=",
				Sig:  "c3RhbGUtc2ln",
				Keys: map[string]string{dev.Fingerprint(): "c3RhbGUtZGVr"},
			},
		},
	}
	fullMe := store.LookupResult{Room: fullRoom, Device: &dev}
	fullWire, err := marshalInfoJSONWithState(fullRoom, fullMe, fullOnline, fullBlobs, nil, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithState(full): %v", err)
	}
	assertJSONSemanticallyEqual(t, "marshalInfoJSONWithState/full_online_and_offline_nodes", fullWire, parsed.Cases[0].Wire)

	emptyRoom := store.Room{
		ID:      "calm-otter-42",
		Devices: []store.Device{dev},
	}
	emptyMe := store.LookupResult{Room: emptyRoom, Device: &dev}
	emptyWire, err := marshalInfoJSONWithState(emptyRoom, emptyMe, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithState(empty): %v", err)
	}
	assertJSONSemanticallyEqual(t, "marshalInfoJSONWithState/empty_nodes_list", emptyWire, parsed.Cases[1].Wire)

	restrictedRoom := store.Room{
		ID:      "calm-otter-42",
		Devices: []store.Device{dev},
		Nodes: []store.Node{
			{Name: "sandbox", Key: "k-sandbox", Restricted: true},
			{Name: "worker", Key: "k-worker"},
		},
	}
	restrictedMe := store.LookupResult{Room: restrictedRoom, Device: &dev}
	restrictedOnline := []mesh.NodeInfo{
		{Name: "sandbox", Key: "k-sandbox", Platform: "linux/amd64", Note: "isolated runner"},
	}
	restrictedWire, err := marshalInfoJSONWithState(restrictedRoom, restrictedMe, restrictedOnline, nil, nil, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithState(restricted): %v", err)
	}
	assertJSONSemanticallyEqual(t, "marshalInfoJSONWithState/restricted_node", restrictedWire, parsed.Cases[4].Wire)

	sleepingRoom := store.Room{
		ID:      "calm-otter-42",
		Devices: []store.Device{dev},
		Nodes: []store.Node{
			{Name: "sb-a1b2", Key: "k-sb", Upstream: "now"},
			{Name: "worker", Key: "k-worker"},
		},
	}
	sleepingMe := store.LookupResult{Room: sleepingRoom, Device: &dev}
	sleepingWire, err := marshalInfoJSONWithState(sleepingRoom, sleepingMe, nil, nil, map[string]string{
		"k-sb": "on-demand sandbox",
	}, func(m store.Node) bool {
		return m.Upstream == "now"
	})
	if err != nil {
		t.Fatalf("marshalInfoJSONWithState(sleeping_node): %v", err)
	}
	assertJSONSemanticallyEqual(t, "marshalInfoJSONWithState/sleeping_node", sleepingWire, parsed.Cases[5].Wire)

	dev2Key, _ := syntheticSSHKey(t, 0x50)
	added1 := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	added2 := time.Date(2026, 12, 6, 8, 15, 0, 0, time.UTC)
	dev1 := store.Device{Name: "dev", Key: devKey, Added: added1}
	dev2 := store.Device{Name: "phone", Key: dev2Key, Added: added2}
	devRoom := store.Room{
		ID:      "calm-otter-42",
		Devices: []store.Device{dev1, dev2},
		Nodes: []store.Node{
			{Name: "worker", Key: "k-worker"},
		},
	}
	devWire, err := marshalInfoJSONWithState(devRoom, store.LookupResult{Room: devRoom, Device: &dev1}, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithState(devices_for_device_caller): %v", err)
	}
	assertJSONSemanticallyEqual(t, "marshalInfoJSONWithState/devices_for_device_caller", devWire, parsed.Cases[6].Wire)

	workerNode := store.Node{Name: "worker", Key: "k-worker"}
	nodeRoom := store.Room{
		ID:      "calm-otter-42",
		Devices: []store.Device{dev1},
		Nodes: []store.Node{
			workerNode,
			{Name: "build-box", Key: "k-build"},
		},
	}
	nodeWire, err := marshalInfoJSONWithState(nodeRoom, store.LookupResult{Room: nodeRoom, Node: &workerNode}, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithState(devices_omitted_for_node_caller): %v", err)
	}
	if bytes.Contains(nodeWire, []byte(`"devices"`)) {
		t.Fatalf("node caller wire unexpectedly contains devices: %s", nodeWire)
	}
	assertJSONSemanticallyEqual(t, "marshalInfoJSONWithState/devices_omitted_for_node_caller", nodeWire, parsed.Cases[7].Wire)

	relayRoom := store.Room{
		ID:      "calm-otter-42",
		Devices: []store.Device{dev},
		Nodes: []store.Node{
			{Name: "exit-box", Key: "k-exit"},
			{Name: "worker", Key: "k-worker"},
		},
	}
	relayOnline := []mesh.NodeInfo{
		{
			Name:     "exit-box",
			Key:      "k-exit",
			Platform: "linux/amd64",
			NAT:      stun.NATCone,
			Note:     "exit relay",
			Kinds:    []string{proto.StreamRelay},
		},
		{
			Name:     "worker",
			Key:      "k-worker",
			Platform: "linux/amd64",
		},
	}
	relayWire, err := marshalInfoJSONWithState(relayRoom, store.LookupResult{Room: relayRoom, Device: &dev}, relayOnline, nil, nil, nil)
	if err != nil {
		t.Fatalf("marshalInfoJSONWithState(relay_node): %v", err)
	}
	assertJSONSemanticallyEqual(t, "marshalInfoJSONWithState/relay_node", relayWire, parsed.Cases[8].Wire)
}

func assertJSONSemanticallyEqual(t *testing.T, label string, got, want []byte) {
	t.Helper()
	var gotDoc, wantDoc any
	if err := json.Unmarshal(got, &gotDoc); err != nil {
		t.Fatalf("%s: unmarshal got JSON: %v", label, err)
	}
	if err := json.Unmarshal(want, &wantDoc); err != nil {
		t.Fatalf("%s: unmarshal want JSON: %v", label, err)
	}
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		t.Errorf("%s: JSON mismatch:\ngot:  %s\nwant: %s", label, got, want)
	}
}
