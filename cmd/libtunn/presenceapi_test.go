package main

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"tunn.sh/internal/proto"
)

func TestOpenRoomAgentsBlobGoldenVectors(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../testdata/envelopes/vectors.json")
	if err != nil {
		t.Fatalf("read vectors.json: %v", err)
	}
	var fixture struct {
		Identities struct {
			Host struct {
				SSHPub string `json:"ssh_pub"`
			} `json:"host"`
			Recipient struct {
				Seed string `json:"seed"`
			} `json:"recipient"`
		} `json:"identities"`
		AgentsEnvelope struct {
			Valid []struct {
				Name           string            `json:"name"`
				RoomID         string            `json:"room_id"`
				CT             string            `json:"ct"`
				Sig            string            `json:"sig"`
				Keys           map[string]string `json:"keys"`
				ExpectedAgents []proto.Agent     `json:"expected_agents"`
			} `json:"valid"`
			Invalid []struct {
				Name   string            `json:"name"`
				Reason string            `json:"reason"`
				RoomID string            `json:"room_id"`
				CT     string            `json:"ct"`
				Sig    string            `json:"sig"`
				Keys   map[string]string `json:"keys"`
			} `json:"invalid"`
		} `json:"agents_envelope"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("unmarshal vectors.json: %v", err)
	}

	seedBytes, err := hex.DecodeString(fixture.Identities.Recipient.Seed)
	if err != nil {
		t.Fatalf("decode seed: %v", err)
	}
	seedB64 := base64.StdEncoding.EncodeToString(seedBytes)
	hostKey := fixture.Identities.Host.SSHPub

	for _, v := range fixture.AgentsEnvelope.Valid {
		t.Run("valid/"+v.Name, func(t *testing.T) {
			blobBytes, err := json.Marshal(proto.PresenceBlob{CT: v.CT, Sig: v.Sig, Keys: v.Keys})
			if err != nil {
				t.Fatal(err)
			}
			replyStr := openRoomAgentsBlob(string(blobBytes), v.RoomID, hostKey, seedB64)
			var reply struct {
				OK     bool          `json:"ok"`
				Agents []proto.Agent `json:"agents"`
			}
			if err := json.Unmarshal([]byte(replyStr), &reply); err != nil {
				t.Fatalf("unmarshal reply %q: %v", replyStr, err)
			}
			if !reply.OK {
				t.Fatalf("openRoomAgentsBlob(%s) ok=false, reply=%s", v.Name, replyStr)
			}
			if !proto.AgentsEqual(reply.Agents, v.ExpectedAgents) {
				t.Fatalf("openRoomAgentsBlob(%s) mismatch:\ngot:  %+v\nwant: %+v", v.Name, reply.Agents, v.ExpectedAgents)
			}
		})
	}

	for _, v := range fixture.AgentsEnvelope.Invalid {
		t.Run("invalid/"+v.Name, func(t *testing.T) {
			blobBytes, err := json.Marshal(proto.PresenceBlob{CT: v.CT, Sig: v.Sig, Keys: v.Keys})
			if err != nil {
				t.Fatal(err)
			}
			replyStr := openRoomAgentsBlob(string(blobBytes), v.RoomID, hostKey, seedB64)
			var reply struct {
				OK bool `json:"ok"`
			}
			if err := json.Unmarshal([]byte(replyStr), &reply); err != nil {
				t.Fatalf("unmarshal reply %q: %v", replyStr, err)
			}
			if reply.OK {
				t.Fatalf("openRoomAgentsBlob(%s) (%s) returned ok=true: %s", v.Name, v.Reason, replyStr)
			}
		})
	}
}

func TestOpenRoomAgentsBlobEdgeCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		blobJSON string
		roomID   string
		hostKey  string
		seedB64  string
	}{
		{"empty_inputs", "", "", "", ""},
		{"bad_blob_json", "{not json", "room-1", "ssh-ed25519 AAAA", base64.StdEncoding.EncodeToString(make([]byte, 32))},
		{"bad_seed_b64", `{"ct":"a","sig":"b","keys":{"k":"v"}}`, "room-1", "ssh-ed25519 AAAA", "!!!not-base64!!!"},
		{"short_seed", `{"ct":"a","sig":"b","keys":{"k":"v"}}`, "room-1", "ssh-ed25519 AAAA", base64.StdEncoding.EncodeToString(make([]byte, 16))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			replyStr := openRoomAgentsBlob(tc.blobJSON, tc.roomID, tc.hostKey, tc.seedB64)
			var reply struct {
				OK bool `json:"ok"`
			}
			if err := json.Unmarshal([]byte(replyStr), &reply); err != nil {
				t.Fatalf("unmarshal reply %q: %v", replyStr, err)
			}
			if reply.OK {
				t.Fatalf("%s unexpectedly returned ok=true: %s", tc.name, replyStr)
			}
		})
	}
}
