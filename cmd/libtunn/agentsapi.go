package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"

	"tunn.sh/internal/proto"
)

type openRoomAgentsReply struct {
	OK     bool          `json:"ok"`
	Agents []proto.Agent `json:"agents,omitempty"`
}

// openRoomAgentsBlob verifies, unseals, decrypts, and validates a node's
// sealed AgentsBlob JSON using proto.OpenAgentsBlob. Returns
// {"ok":true,"agents":[...]} on success or {"ok":false} on any failure.
func openRoomAgentsBlob(blobJSON, roomID, hostKey, recipientSeedB64 string) string {
	var blob proto.AgentsBlob
	if err := json.Unmarshal([]byte(blobJSON), &blob); err != nil {
		return jsonString(openRoomAgentsReply{OK: false})
	}
	seed, err := base64.StdEncoding.DecodeString(recipientSeedB64)
	if err != nil || len(seed) != ed25519.SeedSize {
		return jsonString(openRoomAgentsReply{OK: false})
	}
	agents, ok := proto.OpenAgentsBlob(blob, roomID, hostKey, seed)
	if !ok {
		return jsonString(openRoomAgentsReply{OK: false})
	}
	if agents == nil {
		agents = []proto.Agent{}
	}
	return jsonString(struct {
		OK     bool          `json:"ok"`
		Agents []proto.Agent `json:"agents"`
	}{
		OK:     true,
		Agents: agents,
	})
}
