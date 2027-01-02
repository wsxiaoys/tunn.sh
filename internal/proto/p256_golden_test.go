package proto

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/nacl/box"
	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/ssh"
)

const p256EnvelopeVectorsPath = "../../testdata/envelopes/p256_vectors.json"

type p256EnvelopeVectors struct {
	Version        int                       `json:"version"`
	DEKInfo        string                    `json:"dek_info"`
	Identities     p256EnvelopeIdentities    `json:"identities"`
	DEKWrap        []p256DEKWrapVector       `json:"dek_wrap_p256"`
	AlertEnvelope  p256AlertEnvelopeVectors  `json:"alert_envelope"`
	AgentsEnvelope p256AgentsEnvelopeVectors `json:"agents_envelope"`
}

type p256EnvelopeIdentities struct {
	Host               hostIdentity      `json:"host"`
	RecipientP256      p256Identity      `json:"recipient_p256"`
	OtherRecipientP256 p256Identity      `json:"other_recipient_p256"`
	RecipientEd25519   recipientIdentity `json:"recipient_ed25519"`
}

type p256Identity struct {
	PrivScalar      string `json:"priv_scalar"`
	PubUncompressed string `json:"pub_uncompressed"`
	SSHPub          string `json:"ssh_pub"`
	Fingerprint     string `json:"fingerprint"`
}

type p256DEKWrapVector struct {
	Name               string `json:"name"`
	DEK                string `json:"dek"`
	EphPrivScalar      string `json:"eph_priv_scalar"`
	EphPubUncompressed string `json:"eph_pub_uncompressed"`
	RecipPub           string `json:"recip_pub_uncompressed"`
	SharedSecret       string `json:"shared_secret"`
	Salt               string `json:"salt"`
	Info               string `json:"info"`
	WrapKey            string `json:"wrap_key"`
	WrapNonce          string `json:"wrap_nonce"`
	WrappedDEKHex      string `json:"wrapped_dek_hex"`
	WrappedDEKB64      string `json:"wrapped_dek_b64"`
}

type p256AlertEnvelopeVectors struct {
	DomainPrefix string                 `json:"domain_prefix"`
	DEKInfo      string                 `json:"dek_info"`
	Valid        []p256AlertValidVector `json:"valid"`
	Invalid      []alertInvalidVector   `json:"invalid"`
}

type p256AlertValidVector struct {
	Name            string            `json:"name"`
	RoomID          string            `json:"room_id"`
	NodeName        string            `json:"node_name"`
	ID              string            `json:"id"`
	Plaintext       string            `json:"plaintext"`
	DEK             string            `json:"dek"`
	Nonce           string            `json:"nonce"`
	EphPrivScalar   string            `json:"eph_priv_scalar"`
	WrapNonce       string            `json:"wrap_nonce"`
	CT              string            `json:"ct"`
	Sig             string            `json:"sig"`
	Keys            map[string]string `json:"keys"`
	ExpectedAgent   Agent             `json:"expected_agent"`
	ExpectedSnippet string            `json:"expected_snippet,omitempty"`
}

type p256AgentsEnvelopeVectors struct {
	DEKInfo string                  `json:"dek_info"`
	Valid   []p256AgentsValidVector `json:"valid"`
	Invalid []agentsInvalidVector   `json:"invalid"`
}

type p256AgentsValidVector struct {
	Name           string            `json:"name"`
	RoomID         string            `json:"room_id"`
	Plaintext      string            `json:"plaintext"`
	DEK            string            `json:"dek"`
	Nonce          string            `json:"nonce"`
	EphPrivScalar  string            `json:"eph_priv_scalar"`
	WrapNonce      string            `json:"wrap_nonce"`
	CT             string            `json:"ct"`
	Sig            string            `json:"sig"`
	Keys           map[string]string `json:"keys"`
	ExpectedAgents []Agent           `json:"expected_agents"`
}


func openPresenceAgentsP256(blob PresenceBlob, roomID, hostKey string, dec *P256Decryptor) ([]Agent, bool) {
	plain, ok := OpenPresenceWithP256(blob, roomID, hostKey, dec)
	if !ok {
		return nil, false
	}
	return ParseAgentsPayload(plain)
}

func openPushAlertP256(env PushEnvelope, roomID, hostKey string, dec *P256Decryptor) (AlertPayload, bool) {
	plain, ok := OpenPushWithP256(env, roomID, hostKey, dec)
	if !ok {
		return AlertPayload{}, false
	}
	return ParseAlertPayload(plain)
}

func openPushAlertEd(env PushEnvelope, roomID, hostKey string, seed []byte) (AlertPayload, bool) {
	plain, ok := OpenPushEnvelope(env, roomID, hostKey, seed)
	if !ok {
		return AlertPayload{}, false
	}
	return ParseAlertPayload(plain)
}

func openPresenceAgentsEd(blob PresenceBlob, roomID, hostKey string, seed []byte) ([]Agent, bool) {
	plain, ok := OpenPresenceBlob(blob, roomID, hostKey, seed)
	if !ok {
		return nil, false
	}
	return ParseAgentsPayload(plain)
}

func ecdhP256PubToSSH(t *testing.T, pub *ecdh.PublicKey) ssh.PublicKey {
	t.Helper()
	raw := pub.Bytes()
	if len(raw) != P256UncompressedPubSize || raw[0] != 0x04 {
		t.Fatalf("unexpected P-256 pub bytes len=%d prefix=%#x", len(raw), raw[0])
	}
	ecPub := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(raw[1:33]),
		Y:     new(big.Int).SetBytes(raw[33:65]),
	}
	sshPub, err := ssh.NewPublicKey(ecPub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey(P-256): %v", err)
	}
	return sshPub
}

func deriveP256Identity(t *testing.T, scalar []byte) (p256Identity, *ecdh.PrivateKey) {
	t.Helper()
	priv, err := ecdh.P256().NewPrivateKey(scalar)
	if err != nil {
		t.Fatalf("ecdh.P256().NewPrivateKey: %v", err)
	}
	sshPub := ecdhP256PubToSSH(t, priv.PublicKey())
	return p256Identity{
		PrivScalar:      hex.EncodeToString(scalar),
		PubUncompressed: hex.EncodeToString(priv.PublicKey().Bytes()),
		SSHPub:          strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))),
		Fingerprint:     ssh.FingerprintSHA256(sshPub),
	}, priv
}

func buildDEKWrapP256Vector(t *testing.T, name string, dek, ephScalar, wrapNonce []byte, recipPub *ecdh.PublicKey) p256DEKWrapVector {
	t.Helper()
	ephPriv, err := ecdh.P256().NewPrivateKey(ephScalar)
	if err != nil {
		t.Fatalf("NewPrivateKey(eph): %v", err)
	}
	shared, err := ephPriv.ECDH(recipPub)
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}
	ephPubBytes := ephPriv.PublicKey().Bytes()
	recipPubBytes := recipPub.Bytes()
	salt := make([]byte, 0, 2*P256UncompressedPubSize)
	salt = append(salt, ephPubBytes...)
	salt = append(salt, recipPubBytes...)
	wrapKey, err := hkdf.Key(sha256.New, shared, salt, DEKWrapP256Info, chacha20poly1305.KeySize)
	if err != nil {
		t.Fatalf("hkdf.Key: %v", err)
	}
	wrapped, err := WrapDEKP256WithEphemeral(dek, recipPub, ephPriv, wrapNonce)
	if err != nil {
		t.Fatalf("WrapDEKP256WithEphemeral: %v", err)
	}
	return p256DEKWrapVector{
		Name:               name,
		DEK:                hex.EncodeToString(dek),
		EphPrivScalar:      hex.EncodeToString(ephScalar),
		EphPubUncompressed: hex.EncodeToString(ephPubBytes),
		RecipPub:           hex.EncodeToString(recipPubBytes),
		SharedSecret:       hex.EncodeToString(shared),
		Salt:               hex.EncodeToString(salt),
		Info:               DEKWrapP256Info,
		WrapKey:            hex.EncodeToString(wrapKey),
		WrapNonce:          hex.EncodeToString(wrapNonce),
		WrappedDEKHex:      hex.EncodeToString(wrapped),
		WrappedDEKB64:      base64.StdEncoding.EncodeToString(wrapped),
	}
}

func buildP256EnvelopeVectors(t *testing.T) p256EnvelopeVectors {
	t.Helper()

	hostID, hostPriv := deriveHostIdentity(t, seqBytes(0x00, ed25519.SeedSize))
	recipP256ID, recipP256Priv := deriveP256Identity(t, seqBytes(0x31, 32))
	otherP256ID, otherP256Priv := deriveP256Identity(t, seqBytes(0x51, 32))
	recipEdID, recipEdXPub := deriveRecipientIdentity(t, seqBytes(0x20, ed25519.SeedSize))

	const (
		roomID   = "hazy-gecko-59"
		nodeName = "workstation-a"
	)

	dekWrapVectors := []p256DEKWrapVector{
		buildDEKWrapP256Vector(t, "primary_dek_wrap", seqBytes(0x40, 32), seqBytes(0x71, 32), seqBytes(0x91, 12), recipP256Priv.PublicKey()),
		buildDEKWrapP256Vector(t, "secondary_dek_wrap", seqBytes(0x4a, 32), seqBytes(0x79, 32), seqBytes(0x99, 12), recipP256Priv.PublicKey()),
	}

	sealAlertP256 := func(name string, agent Agent, snippet string, dekBytes, nonceBytes, ephScalar, wrapNonce []byte, includeEd bool, edEphSeed, edWrapNonce []byte) p256AlertValidVector {
		payload, ok := SanitizeAlertPayload(AlertPayload{
			V:       AlertPayloadVersion,
			Agent:   agent,
			Snippet: snippet,
		})
		if !ok {
			t.Fatalf("SanitizeAlertPayload rejected %s", name)
		}
		plainBytes, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		id := AlertID(roomID, nodeName, payload.Agent.Tab, payload.Agent.State, payload.Agent.Since)
		payloadAEAD, err := chacha20poly1305.New(dekBytes)
		if err != nil {
			t.Fatal(err)
		}
		aad := []byte(PushDomainPrefix + roomID + ":" + id)
		ctRaw := make([]byte, len(nonceBytes), len(nonceBytes)+len(plainBytes)+payloadAEAD.Overhead())
		copy(ctRaw, nonceBytes)
		ctRaw = payloadAEAD.Seal(ctRaw, nonceBytes, plainBytes, aad)
		ct := base64.StdEncoding.EncodeToString(ctRaw)
		sig := base64.StdEncoding.EncodeToString(ed25519.Sign(hostPriv, []byte(PushDomainPrefix+roomID+":"+id+":"+ct)))

		ephPriv, err := ecdh.P256().NewPrivateKey(ephScalar)
		if err != nil {
			t.Fatal(err)
		}
		wrappedP256, err := WrapDEKP256WithEphemeral(dekBytes, recipP256Priv.PublicKey(), ephPriv, wrapNonce)
		if err != nil {
			t.Fatal(err)
		}
		keys := map[string]string{
			recipP256ID.Fingerprint: base64.StdEncoding.EncodeToString(wrappedP256),
		}
		if includeEd {
			keys[recipEdID.Fingerprint] = wrapAlertDEK(t, dekBytes, edEphSeed, edWrapNonce, recipEdXPub)
		}
		return p256AlertValidVector{
			Name:            name,
			RoomID:          roomID,
			NodeName:        nodeName,
			ID:              id,
			Plaintext:       string(plainBytes),
			DEK:             hex.EncodeToString(dekBytes),
			Nonce:           hex.EncodeToString(nonceBytes),
			EphPrivScalar:   hex.EncodeToString(ephScalar),
			WrapNonce:       hex.EncodeToString(wrapNonce),
			CT:              ct,
			Sig:             sig,
			Keys:            keys,
			ExpectedAgent:   payload.Agent,
			ExpectedSnippet: payload.Snippet,
		}
	}

	alertValid := []p256AlertValidVector{
		sealAlertP256(
			"p256_blocked_permission",
			Agent{
				Tab:            "pane-1",
				Title:          "fix bug",
				App:            "claude",
				Workspace:      "ws-1",
				WorkspaceLabel: "api",
				State:          "blocked",
				Kind:           "permission",
				Msg:            "Allow git push?",
				Since:          "2026-12-04T12:00:00Z",
			},
			"❯ 1. Yes\n2. No",
			seqBytes(0x40, 32),
			seqBytes(0x60, 12),
			seqBytes(0x71, 32),
			seqBytes(0x91, 12),
			false, nil, nil,
		),
		sealAlertP256(
			"mixed_room_ed25519_and_p256",
			Agent{
				Tab:            "pane-2",
				Title:          "deploy prod",
				App:            "codex",
				Workspace:      "ws-2",
				WorkspaceLabel: "infra",
				State:          "error",
				Msg:            "Build failed",
				Since:          "2026-12-04T12:05:00Z",
			},
			"FAIL internal/proto",
			seqBytes(0x42, 32),
			seqBytes(0x62, 12),
			seqBytes(0x72, 32),
			seqBytes(0x92, 12),
			true, seqBytes(0x73, 32), seqBytes(0x93, 12),
		),
	}

	baseAlert := alertValid[0]
	baseAlertDEK, err := hex.DecodeString(baseAlert.DEK)
	if err != nil {
		t.Fatal(err)
	}
	otherEphPriv, err := ecdh.P256().NewPrivateKey(seqBytes(0x75, 32))
	if err != nil {
		t.Fatal(err)
	}
	otherWrappedAlert, err := WrapDEKP256WithEphemeral(baseAlertDEK, otherP256Priv.PublicKey(), otherEphPriv, seqBytes(0x95, 12))
	if err != nil {
		t.Fatal(err)
	}

	// Build an invalid wrapped DEK with an off-curve ephemeral point (0x04 || 0x00... || 0x00...).
	badPointWrapped, err := base64.StdEncoding.DecodeString(baseAlert.Keys[recipP256ID.Fingerprint])
	if err != nil {
		t.Fatal(err)
	}
	offCurveWrapped := append([]byte(nil), badPointWrapped...)
	for i := 1; i < P256UncompressedPubSize; i++ {
		offCurveWrapped[i] = 0
	}
	wrongPrefixWrapped := append([]byte(nil), badPointWrapped...)
	wrongPrefixWrapped[0] = 0x02

	alertInvalid := []alertInvalidVector{
		{
			Name:     "tampered_ct",
			Reason:   "ciphertext modified after host signing",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       flipBase64Byte(t, baseAlert.CT, -1, 0x01),
			Sig:      baseAlert.Sig,
			Keys:     baseAlert.Keys,
		},
		{
			Name:     "tampered_sig",
			Reason:   "host signature modified",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       baseAlert.CT,
			Sig:      flipBase64Byte(t, baseAlert.Sig, 0, 0x01),
			Keys:     baseAlert.Keys,
		},
		{
			Name:     "tampered_wrapped_dek",
			Reason:   "P-256 wrapped DEK tag modified",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       baseAlert.CT,
			Sig:      baseAlert.Sig,
			Keys: map[string]string{
				recipP256ID.Fingerprint: flipBase64Byte(t, baseAlert.Keys[recipP256ID.Fingerprint], -1, 0x01),
			},
		},
		{
			Name:     "off_curve_ephemeral_point",
			Reason:   "ephemeral P-256 point is not on curve",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       baseAlert.CT,
			Sig:      baseAlert.Sig,
			Keys: map[string]string{
				recipP256ID.Fingerprint: base64.StdEncoding.EncodeToString(offCurveWrapped),
			},
		},
		{
			Name:     "compressed_ephemeral_prefix",
			Reason:   "ephemeral P-256 point does not start with 0x04",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       baseAlert.CT,
			Sig:      baseAlert.Sig,
			Keys: map[string]string{
				recipP256ID.Fingerprint: base64.StdEncoding.EncodeToString(wrongPrefixWrapped),
			},
		},
		{
			Name:     "truncated_wrapped_dek",
			Reason:   "wrapped DEK shorter than 125 bytes",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       baseAlert.CT,
			Sig:      baseAlert.Sig,
			Keys: map[string]string{
				recipP256ID.Fingerprint: base64.StdEncoding.EncodeToString(badPointWrapped[:124]),
			},
		},
		{
			Name:     "wrong_room",
			Reason:   "envelope replayed under a different room_id",
			RoomID:   "other-room-99",
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       baseAlert.CT,
			Sig:      baseAlert.Sig,
			Keys:     baseAlert.Keys,
		},
		{
			Name:     "wrong_id",
			Reason:   "envelope id modified after signing and AAD binding",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       "00000000000000000000000000000000",
			CT:       baseAlert.CT,
			Sig:      baseAlert.Sig,
			Keys:     baseAlert.Keys,
		},
		{
			Name:     "wrong_recipient",
			Reason:   "DEK wrapped only to another P-256 recipient",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       baseAlert.CT,
			Sig:      baseAlert.Sig,
			Keys: map[string]string{
				otherP256ID.Fingerprint: base64.StdEncoding.EncodeToString(otherWrappedAlert),
			},
		},
		{
			Name:     "empty_keys",
			Reason:   "no wrapped DEK entries",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       baseAlert.CT,
			Sig:      baseAlert.Sig,
			Keys:     map[string]string{},
		},
	}

	sealAgentsP256 := func(name string, agents []Agent, dekBytes, nonceBytes, ephScalar, wrapNonce []byte, includeEd bool, edEphSeed []byte) p256AgentsValidVector {
		san, ok := SanitizeAgents(agents)
		if !ok {
			t.Fatalf("SanitizeAgents rejected %s", name)
		}
		plainBytes, err := json.Marshal(struct {
			Agents []Agent `json:"agents"`
		}{Agents: san})
		if err != nil {
			t.Fatal(err)
		}
		var dek [32]byte
		copy(dek[:], dekBytes)
		var nonce [24]byte
		copy(nonce[:], nonceBytes)
		ctRaw := make([]byte, len(nonce), len(nonce)+len(plainBytes)+secretbox.Overhead)
		copy(ctRaw, nonce[:])
		ctRaw = secretbox.Seal(ctRaw, plainBytes, &nonce, &dek)
		ct := base64.StdEncoding.EncodeToString(ctRaw)
		sig := base64.StdEncoding.EncodeToString(ed25519.Sign(hostPriv, []byte(roomID+":"+ct)))

		ephPriv, err := ecdh.P256().NewPrivateKey(ephScalar)
		if err != nil {
			t.Fatal(err)
		}
		wrappedP256, err := WrapDEKP256WithEphemeral(dek[:], recipP256Priv.PublicKey(), ephPriv, wrapNonce)
		if err != nil {
			t.Fatal(err)
		}
		keys := map[string]string{
			recipP256ID.Fingerprint: base64.StdEncoding.EncodeToString(wrappedP256),
		}
		if includeEd {
			sealedEd, err := box.SealAnonymous(nil, dek[:], &recipEdXPub, bytes.NewReader(edEphSeed))
			if err != nil {
				t.Fatal(err)
			}
			keys[recipEdID.Fingerprint] = base64.StdEncoding.EncodeToString(sealedEd)
		}
		return p256AgentsValidVector{
			Name:           name,
			RoomID:         roomID,
			Plaintext:      string(plainBytes),
			DEK:            hex.EncodeToString(dekBytes),
			Nonce:          hex.EncodeToString(nonceBytes),
			EphPrivScalar:  hex.EncodeToString(ephScalar),
			WrapNonce:      hex.EncodeToString(wrapNonce),
			CT:             ct,
			Sig:            sig,
			Keys:           keys,
			ExpectedAgents: san,
		}
	}

	prog80 := uint8(80)
	agentsValid := []p256AgentsValidVector{
		sealAgentsP256(
			"p256_single_agent",
			[]Agent{{
				Tab:            "pane-1",
				Title:          "fix bug",
				App:            "claude",
				Workspace:      "ws-1",
				WorkspaceLabel: "api",
				State:          "blocked",
				Kind:           "permission",
				Since:          "2026-12-04T12:00:00Z",
			}},
			seqBytes(0x40, 32),
			seqBytes(0x60, 24),
			seqBytes(0x74, 32),
			seqBytes(0x94, 12),
			false, nil,
		),
		sealAgentsP256(
			"mixed_room_ed25519_and_p256",
			[]Agent{
				{
					Tab:            "pane-1",
					Title:          "run tests",
					App:            "codex",
					Workspace:      "ws-2",
					WorkspaceLabel: "srv",
					State:          "working",
					Msg:            "Running suite",
					Progress:       &prog80,
					Since:          "2026-12-05T09:20:00Z",
				},
			},
			seqBytes(0x43, 32),
			seqBytes(0x63, 24),
			seqBytes(0x76, 32),
			seqBytes(0x96, 12),
			true, seqBytes(0x77, 32),
		),
	}

	baseAgents := agentsValid[0]
	baseAgentsDEK, err := hex.DecodeString(baseAgents.DEK)
	if err != nil {
		t.Fatal(err)
	}
	otherAgentsWrapped, err := WrapDEKP256WithEphemeral(baseAgentsDEK, otherP256Priv.PublicKey(), otherEphPriv, seqBytes(0x98, 12))
	if err != nil {
		t.Fatal(err)
	}
	baseAgentsWrapped, err := base64.StdEncoding.DecodeString(baseAgents.Keys[recipP256ID.Fingerprint])
	if err != nil {
		t.Fatal(err)
	}
	offCurveAgents := append([]byte(nil), baseAgentsWrapped...)
	for i := 1; i < P256UncompressedPubSize; i++ {
		offCurveAgents[i] = 0
	}

	agentsInvalid := []agentsInvalidVector{
		{
			Name:   "tampered_ct",
			Reason: "ciphertext modified after host signing",
			RoomID: baseAgents.RoomID,
			CT:     flipBase64Byte(t, baseAgents.CT, -1, 0xff),
			Sig:    baseAgents.Sig,
			Keys:   baseAgents.Keys,
		},
		{
			Name:   "tampered_sig",
			Reason: "host signature modified",
			RoomID: baseAgents.RoomID,
			CT:     baseAgents.CT,
			Sig:    flipBase64Byte(t, baseAgents.Sig, 0, 0x01),
			Keys:   baseAgents.Keys,
		},
		{
			Name:   "tampered_wrapped_dek",
			Reason: "P-256 wrapped DEK modified",
			RoomID: baseAgents.RoomID,
			CT:     baseAgents.CT,
			Sig:    baseAgents.Sig,
			Keys: map[string]string{
				recipP256ID.Fingerprint: flipBase64Byte(t, baseAgents.Keys[recipP256ID.Fingerprint], -1, 0x01),
			},
		},
		{
			Name:   "off_curve_ephemeral_point",
			Reason: "ephemeral P-256 point is not on curve",
			RoomID: baseAgents.RoomID,
			CT:     baseAgents.CT,
			Sig:    baseAgents.Sig,
			Keys: map[string]string{
				recipP256ID.Fingerprint: base64.StdEncoding.EncodeToString(offCurveAgents),
			},
		},
		{
			Name:   "wrong_room",
			Reason: "envelope replayed under a different room_id",
			RoomID: "other-room-99",
			CT:     baseAgents.CT,
			Sig:    baseAgents.Sig,
			Keys:   baseAgents.Keys,
		},
		{
			Name:   "wrong_recipient",
			Reason: "DEK wrapped only to another P-256 recipient",
			RoomID: baseAgents.RoomID,
			CT:     baseAgents.CT,
			Sig:    baseAgents.Sig,
			Keys: map[string]string{
				otherP256ID.Fingerprint: base64.StdEncoding.EncodeToString(otherAgentsWrapped),
			},
		},
		{
			Name:   "empty_keys",
			Reason: "no wrapped DEK entries",
			RoomID: baseAgents.RoomID,
			CT:     baseAgents.CT,
			Sig:    baseAgents.Sig,
			Keys:   map[string]string{},
		},
	}

	return p256EnvelopeVectors{
		Version: 1,
		DEKInfo: DEKWrapP256Info,
		Identities: p256EnvelopeIdentities{
			Host:               hostID,
			RecipientP256:      recipP256ID,
			OtherRecipientP256: otherP256ID,
			RecipientEd25519:   recipEdID,
		},
		DEKWrap: dekWrapVectors,
		AlertEnvelope: p256AlertEnvelopeVectors{
			DomainPrefix: PushDomainPrefix,
			DEKInfo:      DEKWrapP256Info,
			Valid:        alertValid,
			Invalid:      alertInvalid,
		},
		AgentsEnvelope: p256AgentsEnvelopeVectors{
			DEKInfo: DEKWrapP256Info,
			Valid:   agentsValid,
			Invalid: agentsInvalid,
		},
	}
}

func TestP256EnvelopeGoldenVectors(t *testing.T) {
	built := buildP256EnvelopeVectors(t)
	gotJSON, err := json.MarshalIndent(built, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	gotJSON = append(gotJSON, '\n')

	if *updateEnvelopeVectors {
		if err := os.MkdirAll(filepath.Dir(p256EnvelopeVectorsPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p256EnvelopeVectorsPath, gotJSON, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	raw, err := os.ReadFile(p256EnvelopeVectorsPath)
	if err != nil {
		t.Fatalf("read %s: %v (run go test ./internal/proto -run TestP256EnvelopeGoldenVectors -update)", p256EnvelopeVectorsPath, err)
	}
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(gotJSON, raw) {
		t.Fatalf("%s out of sync with Go crypto primitives (run go test ./internal/proto -run TestP256EnvelopeGoldenVectors -update)", p256EnvelopeVectorsPath)
	}

	for _, tc := range built.AlertEnvelope.Valid {
		if !PushEnvelopeWithinCap(&PushEnvelope{ID: tc.ID, CT: tc.CT, Sig: tc.Sig, Keys: tc.Keys}) {
			t.Fatalf("alert_envelope.valid[%s]: AlertEnvelopeWithinCap returned false", tc.Name)
		}
	}
}

func TestOpenP256GoldenVectors(t *testing.T) {
	raw, err := os.ReadFile(p256EnvelopeVectorsPath)
	if err != nil {
		t.Fatalf("read %s: %v", p256EnvelopeVectorsPath, err)
	}
	var vecs p256EnvelopeVectors
	if err := json.Unmarshal(raw, &vecs); err != nil {
		t.Fatalf("unmarshal %s: %v", p256EnvelopeVectorsPath, err)
	}

	p256Scalar, err := hex.DecodeString(vecs.Identities.RecipientP256.PrivScalar)
	if err != nil {
		t.Fatal(err)
	}
	p256Priv, err := ecdh.P256().NewPrivateKey(p256Scalar)
	if err != nil {
		t.Fatal(err)
	}
	edSeed, err := hex.DecodeString(vecs.Identities.RecipientEd25519.Seed)
	if err != nil {
		t.Fatal(err)
	}
	hostKey := vecs.Identities.Host.SSHPub
	p256FP := vecs.Identities.RecipientP256.Fingerprint
	edFP := vecs.Identities.RecipientEd25519.Fingerprint

	// 1. Direct P-256 DEK wrap/unwrap primitive vectors.
	for _, v := range vecs.DEKWrap {
		t.Run("dek_wrap/"+v.Name, func(t *testing.T) {
			wantDEK, err := hex.DecodeString(v.DEK)
			if err != nil {
				t.Fatal(err)
			}
			wrapped, err := base64.StdEncoding.DecodeString(v.WrappedDEKB64)
			if err != nil {
				t.Fatal(err)
			}
			if len(wrapped) != P256WrappedDEKSize {
				t.Fatalf("wrapped len = %d, want %d", len(wrapped), P256WrappedDEKSize)
			}
			dec := NewSoftwareP256Decryptor(p256Priv, p256FP)
			gotDEK, ok := dec.UnwrapPushDEK(wrapped)
			if !ok {
				t.Fatal("UnwrapAlertDEK returned false")
			}
			if !bytes.Equal(gotDEK[:], wantDEK) {
				t.Fatalf("unwrapped DEK = %x, want %x", gotDEK, wantDEK)
			}
		})
	}

	// 2. Valid P-256 alert envelopes (both trimmed single-key and multi-recipient).
	for _, v := range vecs.AlertEnvelope.Valid {
		t.Run("alert/valid/"+v.Name, func(t *testing.T) {
			env := PushEnvelope{ID: v.ID, CT: v.CT, Sig: v.Sig, Keys: v.Keys}

			// Multi-recipient lookup via explicit FP.
			decWithFP := NewSoftwareP256Decryptor(p256Priv, p256FP)
			got, ok := openPushAlertP256(env, v.RoomID, hostKey, decWithFP)
			if !ok {
				t.Fatalf("openPushAlertP256(%s) failed", v.Name)
			}
			if got.V != AlertPayloadVersion || !AgentsEqual([]Agent{got.Agent}, []Agent{v.ExpectedAgent}) || got.Snippet != v.ExpectedSnippet {
				t.Fatalf("alert payload mismatch:\ngot:  %+v\nwant: agent=%+v snippet=%q", got, v.ExpectedAgent, v.ExpectedSnippet)
			}

			// Trimmed single-key form (FP == "").
			trimmed := PushEnvelope{
				ID:   v.ID,
				CT:   v.CT,
				Sig:  v.Sig,
				Keys: map[string]string{p256FP: v.Keys[p256FP]},
			}
			decTrimmed := NewSoftwareP256Decryptor(p256Priv, "")
			gotTrimmed, ok := openPushAlertP256(trimmed, v.RoomID, hostKey, decTrimmed)
			if !ok || gotTrimmed.Snippet != v.ExpectedSnippet {
				t.Fatalf("trimmed openPushAlertP256(%s) failed: ok=%v got=%+v", v.Name, ok, gotTrimmed)
			}

			// If mixed room, Ed25519 recipient also opens the exact same envelope.
			if edWrapped, hasEd := v.Keys[edFP]; hasEd {
				edTrimmed := PushEnvelope{
					ID:   v.ID,
					CT:   v.CT,
					Sig:  v.Sig,
					Keys: map[string]string{edFP: edWrapped},
				}
				gotEd, ok := openPushAlertEd(edTrimmed, v.RoomID, hostKey, edSeed)
				if !ok || !AgentsEqual([]Agent{gotEd.Agent}, []Agent{v.ExpectedAgent}) || gotEd.Snippet != v.ExpectedSnippet {
					t.Fatalf("mixed-room Ed25519 openPushAlertEd(%s) failed: ok=%v got=%+v", v.Name, ok, gotEd)
				}
			}
		})
	}

	// 3. Invalid P-256 alert envelopes must fail closed, and bad sigs/points must
	//    never invoke hardware ECDH.
	for _, v := range vecs.AlertEnvelope.Invalid {
		t.Run("alert/invalid/"+v.Name, func(t *testing.T) {
			var ecdhCalls atomic.Int32
			dec := &P256Decryptor{
				PubUncompressed: p256Priv.PublicKey().Bytes(),
				ECDH: func(ephPub []byte) ([]byte, error) {
					ecdhCalls.Add(1)
					ep, err := ecdh.P256().NewPublicKey(ephPub)
					if err != nil {
						return nil, err
					}
					return p256Priv.ECDH(ep)
				},
			}
			env := PushEnvelope{ID: v.ID, CT: v.CT, Sig: v.Sig, Keys: v.Keys}
			if got, ok := openPushAlertP256(env, v.RoomID, hostKey, dec); ok {
				t.Fatalf("openPushAlertP256(%s) (%s) unexpectedly succeeded: %+v", v.Name, v.Reason, got)
			}
			switch v.Name {
			case "tampered_ct", "tampered_sig", "wrong_room", "wrong_id", "off_curve_ephemeral_point", "compressed_ephemeral_prefix", "truncated_wrapped_dek", "empty_keys":
				if ecdhCalls.Load() != 0 {
					t.Fatalf("case %s invoked hardware ECDH %d times, want 0", v.Name, ecdhCalls.Load())
				}
			}
		})
	}

	// 4. Valid P-256 agents blobs (both trimmed single-key and multi-recipient).
	for _, v := range vecs.AgentsEnvelope.Valid {
		t.Run("agents/valid/"+v.Name, func(t *testing.T) {
			blob := PresenceBlob{CT: v.CT, Sig: v.Sig, Keys: v.Keys}
			decWithFP := NewSoftwareP256Decryptor(p256Priv, p256FP)
			got, ok := openPresenceAgentsP256(blob, v.RoomID, hostKey, decWithFP)
			if !ok || !AgentsEqual(got, v.ExpectedAgents) {
				t.Fatalf("openPresenceAgentsP256(%s) mismatch: ok=%v got=%+v want=%+v", v.Name, ok, got, v.ExpectedAgents)
			}

			trimmed := PresenceBlob{
				CT:   v.CT,
				Sig:  v.Sig,
				Keys: map[string]string{p256FP: v.Keys[p256FP]},
			}
			decTrimmed := NewSoftwareP256Decryptor(p256Priv, "")
			gotTrimmed, ok := openPresenceAgentsP256(trimmed, v.RoomID, hostKey, decTrimmed)
			if !ok || !AgentsEqual(gotTrimmed, v.ExpectedAgents) {
				t.Fatalf("trimmed openPresenceAgentsP256(%s) failed: ok=%v got=%+v", v.Name, ok, gotTrimmed)
			}

			if edWrapped, hasEd := v.Keys[edFP]; hasEd {
				edTrimmed := PresenceBlob{
					CT:   v.CT,
					Sig:  v.Sig,
					Keys: map[string]string{edFP: edWrapped},
				}
				gotEd, ok := openPresenceAgentsEd(edTrimmed, v.RoomID, hostKey, edSeed)
				if !ok || !AgentsEqual(gotEd, v.ExpectedAgents) {
					t.Fatalf("mixed-room Ed25519 openPresenceAgentsEd(%s) failed: ok=%v got=%+v", v.Name, ok, gotEd)
				}
			}
		})
	}

	// 5. Invalid P-256 agents blobs fail closed.
	for _, v := range vecs.AgentsEnvelope.Invalid {
		t.Run("agents/invalid/"+v.Name, func(t *testing.T) {
			var ecdhCalls atomic.Int32
			dec := &P256Decryptor{
				PubUncompressed: p256Priv.PublicKey().Bytes(),
				ECDH: func(ephPub []byte) ([]byte, error) {
					ecdhCalls.Add(1)
					ep, err := ecdh.P256().NewPublicKey(ephPub)
					if err != nil {
						return nil, err
					}
					return p256Priv.ECDH(ep)
				},
			}
			blob := PresenceBlob{CT: v.CT, Sig: v.Sig, Keys: v.Keys}
			if got, ok := openPresenceAgentsP256(blob, v.RoomID, hostKey, dec); ok || got != nil {
				t.Fatalf("openPresenceAgentsP256(%s) (%s) unexpectedly succeeded: (%+v, %v)", v.Name, v.Reason, got, ok)
			}
			switch v.Name {
			case "tampered_ct", "tampered_sig", "wrong_room", "off_curve_ephemeral_point", "empty_keys":
				if ecdhCalls.Load() != 0 {
					t.Fatalf("case %s invoked hardware ECDH %d times, want 0", v.Name, ecdhCalls.Load())
				}
			}
		})
	}
}

func TestOpenAlertEnvelopeExistingEd25519GoldenVectors(t *testing.T) {
	vecs := loadEnvelopeVectorsFixture(t)
	recipSeed, err := hex.DecodeString(vecs.Identities.Recipient.Seed)
	if err != nil {
		t.Fatal(err)
	}
	hostKey := vecs.Identities.Host.SSHPub

	for _, v := range vecs.AlertEnvelope.Valid {
		t.Run("valid/"+v.Name, func(t *testing.T) {
			got, ok := openPushAlertEd(
				PushEnvelope{ID: v.ID, CT: v.CT, Sig: v.Sig, Keys: v.Keys},
				v.RoomID,
				hostKey,
				recipSeed,
			)
			if !ok {
				t.Fatalf("openPushAlertEd(%s) returned ok=false", v.Name)
			}
			if got.V != AlertPayloadVersion || !AgentsEqual([]Agent{got.Agent}, []Agent{v.ExpectedAgent}) || got.Snippet != v.ExpectedSnippet {
				t.Fatalf("openPushAlertEd(%s) mismatch:\ngot:  %+v\nwant: agent=%+v snippet=%q", v.Name, got, v.ExpectedAgent, v.ExpectedSnippet)
			}
		})
	}

	for _, v := range vecs.AlertEnvelope.Invalid {
		if v.Name == "unknown_node" {
			// Node-pinning lookup happens above OpenAlertEnvelope (caller passes pinned hostKey).
			continue
		}
		t.Run("invalid/"+v.Name, func(t *testing.T) {
			if got, ok := openPushAlertEd(
				PushEnvelope{ID: v.ID, CT: v.CT, Sig: v.Sig, Keys: v.Keys},
				v.RoomID,
				hostKey,
				recipSeed,
			); ok {
				t.Fatalf("openPushAlertEd(%s) (%s) unexpectedly succeeded: %+v", v.Name, v.Reason, got)
			}
		})
	}
}

func TestWrapUnwrapDEKP256EdgeCases(t *testing.T) {
	t.Parallel()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	xPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384Priv, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dek := seqBytes(0x11, 32)

	// Random wrap + unwrap round trip.
	wrapped, err := WrapDEKP256(dek, priv.PublicKey(), rand.Reader)
	if err != nil {
		t.Fatalf("WrapDEKP256: %v", err)
	}
	if len(wrapped) != P256WrappedDEKSize || wrapped[0] != 0x04 {
		t.Fatalf("wrapped len=%d prefix=%#x", len(wrapped), wrapped[0])
	}
	dec := NewSoftwareP256Decryptor(priv, "")
	got, ok := dec.UnwrapPushDEK(wrapped)
	if !ok || !bytes.Equal(got[:], dek) {
		t.Fatalf("round trip failed: ok=%v got=%x want=%x", ok, got, dek)
	}

	// Wrong curve rejected.
	if _, err := WrapDEKP256(dek, xPriv.PublicKey(), rand.Reader); err == nil {
		t.Fatal("WrapDEKP256 accepted X25519 key")
	}
	if _, err := WrapDEKP256(dek, p384Priv.PublicKey(), rand.Reader); err == nil {
		t.Fatal("WrapDEKP256 accepted P-384 key")
	}
	if _, err := WrapDEKP256(dek[:31], priv.PublicKey(), rand.Reader); err == nil {
		t.Fatal("WrapDEKP256 accepted 31-byte DEK")
	}
	if NewSoftwareP256Decryptor(p384Priv, "") != nil {
		t.Fatal("NewSoftwareP256Decryptor accepted P-384 key")
	}
	if NewSoftwareP256Decryptor(nil, "") != nil {
		t.Fatal("NewSoftwareP256Decryptor accepted nil key")
	}

	// Nil decryptor guards (no typed-nil panic).
	if got, ok := openPresenceAgentsP256(PresenceBlob{CT: "a", Sig: "b"}, "r", "k", nil); ok || got != nil {
		t.Fatal("openPresenceAgentsP256(nil) succeeded")
	}
	if _, ok := openPushAlertP256(PushEnvelope{ID: "i", CT: "a", Sig: "b"}, "r", "k", nil); ok {
		t.Fatal("openPushAlertP256(nil) succeeded")
	}

	// Hardware ECDH callback error / short secret fails closed.
	if _, ok := UnwrapDEKP256(wrapped, priv.PublicKey().Bytes(), func([]byte) ([]byte, error) {
		return nil, errors.New("hardware locked")
	}); ok {
		t.Fatal("UnwrapDEKP256 succeeded when ECDH errored")
	}
	if _, ok := UnwrapDEKP256(wrapped, priv.PublicKey().Bytes(), func([]byte) ([]byte, error) {
		return make([]byte, 31), nil
	}); ok {
		t.Fatal("UnwrapDEKP256 succeeded on 31-byte shared secret")
	}
}
