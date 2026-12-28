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
// sealed AgentsBlob JSON.
//
// recipientKey is either:
//   - a standard-base64-encoded 32-byte Ed25519 private seed (legacy software
//     identity, unsealed via proto.OpenAgentsBlob), or
//   - a JSON hardware key specifier
//     {"hw_key_id":"...","hw_public_key_openssh":"ecdsa-sha2-nistp256 ..."}
//     (hardware NIST P-256 identity, unsealed via proto.OpenAgentsWithP256
//     using the process-wide callback registered via
//     tunn_set_hardware_ecdh_callback).
//
// Returns {"ok":true,"agents":[...]} on success or {"ok":false} on any failure.
func openRoomAgentsBlob(blobJSON, roomID, hostKey, recipientKey string) string {
	var blob proto.AgentsBlob
	if err := json.Unmarshal([]byte(blobJSON), &blob); err != nil {
		return jsonString(openRoomAgentsReply{OK: false})
	}

	var (
		agents []proto.Agent
		ok     bool
	)
	if isHardwareKeySpec(recipientKey) {
		hw, err := parseHardwareKeySpec(recipientKey)
		if err != nil {
			return jsonString(openRoomAgentsReply{OK: false})
		}
		ecdhCB := currentHardwareECDHCallback()
		if ecdhCB == nil {
			return jsonString(openRoomAgentsReply{OK: false})
		}
		dec := &proto.P256Decryptor{
			FP:              hw.fp,
			PubUncompressed: hw.ecdhPub.Bytes(),
			ECDH: func(ephPubUncompressed []byte) ([]byte, error) {
				return ecdhCB(hw.keyID, ephPubUncompressed)
			},
		}
		agents, ok = proto.OpenAgentsWithP256(blob, roomID, hostKey, dec)
	} else {
		seed, err := base64.StdEncoding.DecodeString(recipientKey)
		if err != nil || len(seed) != ed25519.SeedSize {
			return jsonString(openRoomAgentsReply{OK: false})
		}
		agents, ok = proto.OpenAgentsBlob(blob, roomID, hostKey, seed)
	}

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
