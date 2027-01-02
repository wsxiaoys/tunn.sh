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

// openPresenceBlob verifies, unseals, and decrypts a node's sealed
// PresenceBlob JSON for either a 32-byte Ed25519 seed (base64) or a hardware
// NIST P-256 key specifier JSON.
func openPresenceBlob(blobJSON, roomID, hostKey, recipientKey string) ([]byte, bool) {
	var blob proto.PresenceBlob
	if err := json.Unmarshal([]byte(blobJSON), &blob); err != nil {
		return nil, false
	}
	if isHardwareKeySpec(recipientKey) {
		hw, err := parseHardwareKeySpec(recipientKey)
		if err != nil {
			return nil, false
		}
		ecdhCB := currentHardwareECDHCallback()
		if ecdhCB == nil {
			return nil, false
		}
		dec := &proto.P256Decryptor{
			FP:              hw.fp,
			PubUncompressed: hw.ecdhPub.Bytes(),
			ECDH: func(ephPubUncompressed []byte) ([]byte, error) {
				return ecdhCB(hw.keyID, ephPubUncompressed)
			},
		}
		return proto.OpenPresenceWithP256(blob, roomID, hostKey, dec)
	}
	seed, err := base64.StdEncoding.DecodeString(recipientKey)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, false
	}
	return proto.OpenPresenceBlob(blob, roomID, hostKey, seed)
}

// openPushEnvelope verifies, unwraps, and decrypts a node's sealed
// PushEnvelope JSON for either a 32-byte Ed25519 seed (base64) or a hardware
// NIST P-256 key specifier JSON.
func openPushEnvelope(envJSON, roomID, hostKey, recipientKey string) ([]byte, bool) {
	var env proto.PushEnvelope
	if err := json.Unmarshal([]byte(envJSON), &env); err != nil {
		return nil, false
	}
	if isHardwareKeySpec(recipientKey) {
		hw, err := parseHardwareKeySpec(recipientKey)
		if err != nil {
			return nil, false
		}
		ecdhCB := currentHardwareECDHCallback()
		if ecdhCB == nil {
			return nil, false
		}
		dec := &proto.P256Decryptor{
			FP:              hw.fp,
			PubUncompressed: hw.ecdhPub.Bytes(),
			ECDH: func(ephPubUncompressed []byte) ([]byte, error) {
				return ecdhCB(hw.keyID, ephPubUncompressed)
			},
		}
		return proto.OpenPushWithP256(env, roomID, hostKey, dec)
	}
	seed, err := base64.StdEncoding.DecodeString(recipientKey)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, false
	}
	return proto.OpenPushEnvelope(env, roomID, hostKey, seed)
}

// openRoomAgentsBlob verifies, unseals, decrypts, and validates a node's
// sealed PresenceBlob JSON carrying {"agents":[...]}.
func openRoomAgentsBlob(blobJSON, roomID, hostKey, recipientKey string) string {
	plain, ok := openPresenceBlob(blobJSON, roomID, hostKey, recipientKey)
	if !ok {
		return jsonString(openRoomAgentsReply{OK: false})
	}
	agents, ok := proto.ParseAgentsPayload(plain)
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
