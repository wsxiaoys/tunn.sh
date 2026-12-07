package proto

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/nacl/box"
	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/ssh"
)

// updateEnvelopeVectors rewrites testdata/envelopes/vectors.json;
// run `go test ./internal/proto -run TestEnvelopeGoldenVectors -update`.
var updateEnvelopeVectors = flag.Bool("update", false, "rewrite testdata/envelopes/vectors.json")

const (
	envelopeVectorsPath      = "../../testdata/envelopes/vectors.json"
	alertDomainPrefix        = "tunn-alert-v1:"
	alertDismissDomainPrefix = "tunn-alert-dismiss-v1:"
	alertDEKInfo             = "tunn-alert-dek-v1"
)

type envelopeVectors struct {
	Version        int                   `json:"version"`
	Identities     envelopeIdentities    `json:"identities"`
	AgentsEnvelope agentsEnvelopeVectors `json:"agents_envelope"`
	AlertEnvelope  alertEnvelopeVectors  `json:"alert_envelope"`
	AlertDismiss   alertDismissVectors   `json:"alert_dismiss"`
}

type envelopeIdentities struct {
	Host           hostIdentity      `json:"host"`
	Recipient      recipientIdentity `json:"recipient"`
	OtherRecipient recipientIdentity `json:"other_recipient"`
}

type hostIdentity struct {
	Seed       string `json:"seed"`
	Ed25519Pub string `json:"ed25519_pub"`
	SSHPub     string `json:"ssh_pub"`
}

type recipientIdentity struct {
	Seed                string `json:"seed"`
	Ed25519Pub          string `json:"ed25519_pub"`
	SSHPub              string `json:"ssh_pub"`
	Fingerprint         string `json:"fingerprint"`
	X25519PrivUnclamped string `json:"x25519_priv_unclamped"`
	X25519Pub           string `json:"x25519_pub"`
}

type agentsEnvelopeVectors struct {
	Valid   []agentsValidVector   `json:"valid"`
	Invalid []agentsInvalidVector `json:"invalid"`
}

type agentsValidVector struct {
	Name           string            `json:"name"`
	RoomID         string            `json:"room_id"`
	Plaintext      string            `json:"plaintext"`
	DEK            string            `json:"dek"`
	Nonce          string            `json:"nonce"`
	EphSeed        string            `json:"eph_seed"`
	CT             string            `json:"ct"`
	Sig            string            `json:"sig"`
	Keys           map[string]string `json:"keys"`
	ExpectedAgents []Agent           `json:"expected_agents"`
}

type agentsInvalidVector struct {
	Name   string            `json:"name"`
	Reason string            `json:"reason"`
	RoomID string            `json:"room_id"`
	CT     string            `json:"ct"`
	Sig    string            `json:"sig"`
	Keys   map[string]string `json:"keys"`
}

type alertEnvelopeVectors struct {
	DomainPrefix string               `json:"domain_prefix"`
	DEKInfo      string               `json:"dek_info"`
	Valid        []alertValidVector   `json:"valid"`
	Invalid      []alertInvalidVector `json:"invalid"`
}

type alertValidVector struct {
	Name                 string            `json:"name"`
	RoomID               string            `json:"room_id"`
	NodeName             string            `json:"node_name"`
	ID                   string            `json:"id"`
	Plaintext            string            `json:"plaintext"`
	DEK                  string            `json:"dek"`
	Nonce                string            `json:"nonce"`
	EphSeed              string            `json:"eph_seed"`
	WrapNonce            string            `json:"wrap_nonce"`
	CT                   string            `json:"ct"`
	Sig                  string            `json:"sig"`
	Keys                 map[string]string `json:"keys"`
	ExpectedAgent        Agent             `json:"expected_agent"`
	ExpectedSnippet      string            `json:"expected_snippet,omitempty"`
	ExpectedPresentation alertPresentation `json:"expected_presentation"`
}

type alertPresentation struct {
	Title    string `json:"title"`
	Subtitle string `json:"subtitle"`
	Body     string `json:"body"`
	ThreadID string `json:"thread_id"`
}

type alertInvalidVector struct {
	Name     string            `json:"name"`
	Reason   string            `json:"reason"`
	RoomID   string            `json:"room_id"`
	NodeName string            `json:"node_name"`
	ID       string            `json:"id"`
	CT       string            `json:"ct"`
	Sig      string            `json:"sig"`
	Keys     map[string]string `json:"keys"`
}

type alertDismissVectors struct {
	DomainPrefix string                      `json:"domain_prefix"`
	Valid        []alertDismissValidVector   `json:"valid"`
	Invalid      []alertDismissInvalidVector `json:"invalid"`
}

type alertDismissValidVector struct {
	Name     string `json:"name"`
	RoomID   string `json:"room_id"`
	NodeName string `json:"node_name"`
	ID       string `json:"id"`
	Sig      string `json:"sig"`
}

type alertDismissInvalidVector struct {
	Name     string `json:"name"`
	Reason   string `json:"reason"`
	RoomID   string `json:"room_id"`
	NodeName string `json:"node_name"`
	ID       string `json:"id"`
	Sig      string `json:"sig"`
}

func seqBytes(start byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = start + byte(i)
	}
	return out
}

func deriveHostIdentity(t *testing.T, seed []byte) (hostIdentity, ed25519.PrivateKey) {
	t.Helper()
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey(host): %v", err)
	}
	return hostIdentity{
		Seed:       hex.EncodeToString(seed),
		Ed25519Pub: hex.EncodeToString(pub),
		SSHPub:     strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))),
	}, priv
}

func deriveRecipientIdentity(t *testing.T, seed []byte) (recipientIdentity, [32]byte) {
	t.Helper()
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey(recipient): %v", err)
	}
	h := sha512.Sum512(seed)
	xPub, ok := Ed25519PubToX25519(pub)
	if !ok {
		t.Fatal("Ed25519PubToX25519 failed")
	}
	return recipientIdentity{
		Seed:                hex.EncodeToString(seed),
		Ed25519Pub:          hex.EncodeToString(pub),
		SSHPub:              strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))),
		Fingerprint:         ssh.FingerprintSHA256(sshPub),
		X25519PrivUnclamped: hex.EncodeToString(h[:32]),
		X25519Pub:           hex.EncodeToString(xPub[:]),
	}, xPub
}

func sealAgentsVector(
	t *testing.T,
	name, roomID string,
	agents []Agent,
	hostPriv ed25519.PrivateKey,
	recipFP string,
	recipXPub [32]byte,
	dekBytes, nonceBytes, ephSeed []byte,
) agentsValidVector {
	t.Helper()
	san, ok := SanitizeAgents(agents)
	if !ok {
		t.Fatalf("SanitizeAgents rejected %s", name)
	}
	plainBytes, err := json.Marshal(struct {
		Agents []Agent `json:"agents"`
	}{Agents: san})
	if err != nil {
		t.Fatalf("marshal %s plaintext: %v", name, err)
	}
	var dek [32]byte
	copy(dek[:], dekBytes)
	var nonce [24]byte
	copy(nonce[:], nonceBytes)

	ctRaw := make([]byte, len(nonce), len(nonce)+len(plainBytes)+secretbox.Overhead)
	copy(ctRaw, nonce[:])
	ctRaw = secretbox.Seal(ctRaw, plainBytes, &nonce, &dek)
	ct := base64.StdEncoding.EncodeToString(ctRaw)

	sigRaw := ed25519.Sign(hostPriv, []byte(roomID+":"+ct))
	sig := base64.StdEncoding.EncodeToString(sigRaw)

	sealed, err := box.SealAnonymous(nil, dek[:], &recipXPub, bytes.NewReader(ephSeed))
	if err != nil {
		t.Fatalf("box.SealAnonymous(%s): %v", name, err)
	}

	return agentsValidVector{
		Name:           name,
		RoomID:         roomID,
		Plaintext:      string(plainBytes),
		DEK:            hex.EncodeToString(dekBytes),
		Nonce:          hex.EncodeToString(nonceBytes),
		EphSeed:        hex.EncodeToString(ephSeed),
		CT:             ct,
		Sig:            sig,
		Keys:           map[string]string{recipFP: base64.StdEncoding.EncodeToString(sealed)},
		ExpectedAgents: san,
	}
}

func wrapAlertDEK(t *testing.T, dek, ephSeed, wrapNonce []byte, recipXPub [32]byte) string {
	t.Helper()
	ephPub, err := curve25519.X25519(ephSeed, curve25519.Basepoint)
	if err != nil {
		t.Fatalf("curve25519.X25519(ephSeed, Basepoint): %v", err)
	}
	shared, err := curve25519.X25519(ephSeed, recipXPub[:])
	if err != nil {
		t.Fatalf("curve25519.X25519(ephSeed, recipXPub): %v", err)
	}
	salt := make([]byte, 0, 64)
	salt = append(salt, ephPub...)
	salt = append(salt, recipXPub[:]...)
	wrapKey := make([]byte, chacha20poly1305.KeySize)
	if _, err := io.ReadFull(hkdf.New(sha256.New, shared, salt, []byte(alertDEKInfo)), wrapKey); err != nil {
		t.Fatalf("hkdf: %v", err)
	}
	wrapAEAD, err := chacha20poly1305.New(wrapKey)
	if err != nil {
		t.Fatalf("chacha20poly1305.New(wrapKey): %v", err)
	}
	wrapped := make([]byte, 0, 32+chacha20poly1305.NonceSize+len(dek)+wrapAEAD.Overhead())
	wrapped = append(wrapped, ephPub...)
	wrapped = append(wrapped, wrapNonce...)
	wrapped = wrapAEAD.Seal(wrapped, wrapNonce, dek, nil)
	return base64.StdEncoding.EncodeToString(wrapped)
}

func sealAlertVector(
	t *testing.T,
	name, roomID, nodeName string,
	agent Agent,
	snippet string,
	presentation alertPresentation,
	hostPriv ed25519.PrivateKey,
	recipFP string,
	recipXPub [32]byte,
	dekBytes, nonceBytes, ephSeed, wrapNonce []byte,
) alertValidVector {
	t.Helper()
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
		t.Fatalf("marshal %s plaintext: %v", name, err)
	}
	id := AlertID(roomID, nodeName, payload.Agent.Tab, payload.Agent.State, payload.Agent.Since)

	payloadAEAD, err := chacha20poly1305.New(dekBytes)
	if err != nil {
		t.Fatalf("chacha20poly1305.New(dek): %v", err)
	}
	aad := []byte(alertDomainPrefix + roomID + ":" + id)
	ctRaw := make([]byte, len(nonceBytes), len(nonceBytes)+len(plainBytes)+payloadAEAD.Overhead())
	copy(ctRaw, nonceBytes)
	ctRaw = payloadAEAD.Seal(ctRaw, nonceBytes, plainBytes, aad)
	ct := base64.StdEncoding.EncodeToString(ctRaw)

	sigRaw := ed25519.Sign(hostPriv, []byte(alertDomainPrefix+roomID+":"+id+":"+ct))
	sig := base64.StdEncoding.EncodeToString(sigRaw)

	wrappedB64 := wrapAlertDEK(t, dekBytes, ephSeed, wrapNonce, recipXPub)

	return alertValidVector{
		Name:                 name,
		RoomID:               roomID,
		NodeName:             nodeName,
		ID:                   id,
		Plaintext:            string(plainBytes),
		DEK:                  hex.EncodeToString(dekBytes),
		Nonce:                hex.EncodeToString(nonceBytes),
		EphSeed:              hex.EncodeToString(ephSeed),
		WrapNonce:            hex.EncodeToString(wrapNonce),
		CT:                   ct,
		Sig:                  sig,
		Keys:                 map[string]string{recipFP: wrappedB64},
		ExpectedAgent:        payload.Agent,
		ExpectedSnippet:      payload.Snippet,
		ExpectedPresentation: presentation,
	}
}

func flipBase64Byte(t *testing.T, b64 string, index int, mask byte) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	if index < 0 {
		index = len(raw) + index
	}
	raw[index] ^= mask
	return base64.StdEncoding.EncodeToString(raw)
}

func buildEnvelopeVectors(t *testing.T) envelopeVectors {
	t.Helper()

	hostID, hostPriv := deriveHostIdentity(t, seqBytes(0x00, ed25519.SeedSize))
	recipID, recipXPub := deriveRecipientIdentity(t, seqBytes(0x20, ed25519.SeedSize))
	otherID, otherXPub := deriveRecipientIdentity(t, seqBytes(0xa0, ed25519.SeedSize))

	const (
		roomID   = "hazy-gecko-59"
		nodeName = "workstation-a"
	)

	prog65 := uint8(65)
	agentsValid := []agentsValidVector{
		sealAgentsVector(
			t,
			"blocked_permission_minimal",
			roomID,
			[]Agent{{
				Tab:            "pane-1",
				Title:          "fix bug",
				Workspace:      "ws-1",
				WorkspaceLabel: "api",
				State:          "blocked",
				Kind:           "permission",
				Since:          "2026-12-04T12:00:00Z",
			}},
			hostPriv,
			recipID.Fingerprint,
			recipXPub,
			seqBytes(0x40, 32),
			seqBytes(0x60, 24),
			seqBytes(0x70, 32),
		),
		sealAgentsVector(
			t,
			"rich_metadata_multi_agent",
			roomID,
			[]Agent{
				{
					Tab:            "pane-auth",
					Title:          "deploy prod",
					App:            "claude",
					Workspace:      "ws-2",
					WorkspaceLabel: "infra",
					CwdLabel:       "deploy",
					State:          "blocked",
					Kind:           "auth",
					Msg:            "Re-authenticate SSO",
					Since:          "2026-12-05T09:15:00Z",
				},
				{
					Tab:            "pane-work",
					Title:          "run tests",
					App:            "codex",
					Workspace:      "ws-2",
					WorkspaceLabel: "infra",
					CwdLabel:       "srv",
					State:          "working",
					Msg:            "Running integration suite",
					PrevMsg:        true,
					Progress:       &prog65,
					Since:          "2026-12-05T09:20:00Z",
				},
			},
			hostPriv,
			recipID.Fingerprint,
			recipXPub,
			seqBytes(0x41, 32),
			seqBytes(0x61, 24),
			seqBytes(0x71, 32),
		),
	}

	baseAgents := agentsValid[0]
	var baseAgentsDEK [32]byte
	baseAgentsDEKSlice, err := hex.DecodeString(baseAgents.DEK)
	if err != nil {
		t.Fatal(err)
	}
	copy(baseAgentsDEK[:], baseAgentsDEKSlice)
	otherSealedDEK, err := box.SealAnonymous(nil, baseAgentsDEK[:], &otherXPub, bytes.NewReader(seqBytes(0x75, 32)))
	if err != nil {
		t.Fatalf("box.SealAnonymous(other): %v", err)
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
			Reason: "sealed DEK modified",
			RoomID: baseAgents.RoomID,
			CT:     baseAgents.CT,
			Sig:    baseAgents.Sig,
			Keys: map[string]string{
				recipID.Fingerprint: flipBase64Byte(t, baseAgents.Keys[recipID.Fingerprint], -1, 0x01),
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
			Reason: "DEK sealed only to another recipient",
			RoomID: baseAgents.RoomID,
			CT:     baseAgents.CT,
			Sig:    baseAgents.Sig,
			Keys: map[string]string{
				otherID.Fingerprint: base64.StdEncoding.EncodeToString(otherSealedDEK),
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

	permSnippet := "Bash: git push --force origin feat/auth\n❯ 1. Yes\n2. Yes, allow during this session\n3. No, tell Claude what to do"
	questionSnippet := "❯ 1. Zero-downtime dual-write\n2. Maintenance window swap\n3. Skip for now"

	alertValid := []alertValidVector{
		sealAlertVector(
			t,
			"blocked_permission_minimal",
			roomID,
			nodeName,
			Agent{
				Tab:            "pane-1",
				Title:          "fix bug",
				Workspace:      "ws-1",
				WorkspaceLabel: "api",
				State:          "blocked",
				Kind:           "permission",
				Since:          "2026-12-04T12:00:00Z",
			},
			"",
			alertPresentation{
				Title:    "workstation-a",
				Subtitle: "Permission required",
				Body:     "fix bug",
				ThreadID: "workstation-a:pane-1",
			},
			hostPriv,
			recipID.Fingerprint,
			recipXPub,
			seqBytes(0x40, 32),
			seqBytes(0x60, 12),
			seqBytes(0x70, 32),
			seqBytes(0x90, 12),
		),
		sealAlertVector(
			t,
			"blocked_question_with_app_and_msg",
			roomID,
			nodeName,
			Agent{
				Tab:            "pane-2",
				Title:          "db migrate",
				App:            "claude",
				Workspace:      "ws-2",
				WorkspaceLabel: "backend",
				CwdLabel:       "srv",
				State:          "blocked",
				Kind:           "question",
				Msg:            "Approve migration?",
				Since:          "2026-12-04T12:05:00Z",
			},
			"",
			alertPresentation{
				Title:    "workstation-a · claude",
				Subtitle: "Question",
				Body:     "Approve migration?",
				ThreadID: "workstation-a:pane-2",
			},
			hostPriv,
			recipID.Fingerprint,
			recipXPub,
			seqBytes(0x42, 32),
			seqBytes(0x62, 12),
			seqBytes(0x72, 32),
			seqBytes(0x92, 12),
		),
		sealAlertVector(
			t,
			"error_state_fallback_body",
			roomID,
			nodeName,
			Agent{
				Tab:       "pane-3",
				App:       "codex",
				Workspace: "ws-3",
				State:     "error",
				Since:     "2026-12-04T12:10:00Z",
			},
			"",
			alertPresentation{
				Title:    "workstation-a · codex",
				Subtitle: "Error",
				Body:     "ws-3",
				ThreadID: "workstation-a:pane-3",
			},
			hostPriv,
			recipID.Fingerprint,
			recipXPub,
			seqBytes(0x43, 32),
			seqBytes(0x63, 12),
			seqBytes(0x73, 32),
			seqBytes(0x93, 12),
		),
		sealAlertVector(
			t,
			"blocked_permission_with_snippet",
			roomID,
			nodeName,
			Agent{
				Tab:            "pane-4",
				Title:          "fix auth",
				App:            "claude",
				Workspace:      "ws-1",
				WorkspaceLabel: "api",
				State:          "blocked",
				Kind:           "permission",
				Since:          "2026-12-04T12:15:00Z",
			},
			permSnippet,
			alertPresentation{
				Title:    "workstation-a · claude",
				Subtitle: "Permission required",
				Body:     permSnippet,
				ThreadID: "workstation-a:pane-4",
			},
			hostPriv,
			recipID.Fingerprint,
			recipXPub,
			seqBytes(0x45, 32),
			seqBytes(0x65, 12),
			seqBytes(0x76, 32),
			seqBytes(0x96, 12),
		),
		sealAlertVector(
			t,
			"blocked_question_with_msg_and_snippet",
			roomID,
			nodeName,
			Agent{
				Tab:            "pane-5",
				Title:          "db migrate",
				App:            "claude",
				Workspace:      "ws-2",
				WorkspaceLabel: "backend",
				CwdLabel:       "srv",
				State:          "blocked",
				Kind:           "question",
				Msg:            "Approve migration?",
				Since:          "2026-12-04T12:20:00Z",
			},
			questionSnippet,
			alertPresentation{
				Title:    "workstation-a · claude",
				Subtitle: "Question",
				Body:     "Approve migration?\n" + questionSnippet,
				ThreadID: "workstation-a:pane-5",
			},
			hostPriv,
			recipID.Fingerprint,
			recipXPub,
			seqBytes(0x46, 32),
			seqBytes(0x66, 12),
			seqBytes(0x77, 32),
			seqBytes(0x97, 12),
		),
	}

	baseAlert := alertValid[0]
	baseAlertDEK, err := hex.DecodeString(baseAlert.DEK)
	if err != nil {
		t.Fatal(err)
	}
	otherWrappedDEK := wrapAlertDEK(t, baseAlertDEK, seqBytes(0x75, 32), seqBytes(0x95, 12), otherXPub)

	// Build a validly signed & encrypted v=2 payload to verify schema rejection.
	v2Plain, err := json.Marshal(AlertPayload{V: 2, Agent: baseAlert.ExpectedAgent})
	if err != nil {
		t.Fatal(err)
	}
	v2DEK := seqBytes(0x44, 32)
	v2Nonce := seqBytes(0x64, 12)
	v2AEAD, err := chacha20poly1305.New(v2DEK)
	if err != nil {
		t.Fatal(err)
	}
	v2AAD := []byte(alertDomainPrefix + baseAlert.RoomID + ":" + baseAlert.ID)
	v2CTRaw := make([]byte, len(v2Nonce), len(v2Nonce)+len(v2Plain)+v2AEAD.Overhead())
	copy(v2CTRaw, v2Nonce)
	v2CTRaw = v2AEAD.Seal(v2CTRaw, v2Nonce, v2Plain, v2AAD)
	v2CT := base64.StdEncoding.EncodeToString(v2CTRaw)
	v2Sig := base64.StdEncoding.EncodeToString(ed25519.Sign(hostPriv, []byte(alertDomainPrefix+baseAlert.RoomID+":"+baseAlert.ID+":"+v2CT)))
	v2Wrapped := wrapAlertDEK(t, v2DEK, seqBytes(0x74, 32), seqBytes(0x94, 12), recipXPub)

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
			Reason:   "wrapped DEK modified",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       baseAlert.CT,
			Sig:      baseAlert.Sig,
			Keys: map[string]string{
				recipID.Fingerprint: flipBase64Byte(t, baseAlert.Keys[recipID.Fingerprint], -1, 0x01),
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
			Name:     "unknown_node",
			Reason:   "node_name not pinned in recipient keychain",
			RoomID:   baseAlert.RoomID,
			NodeName: "untrusted-host",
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
			Reason:   "DEK wrapped only to another recipient",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       baseAlert.CT,
			Sig:      baseAlert.Sig,
			Keys: map[string]string{
				otherID.Fingerprint: otherWrappedDEK,
			},
		},
		{
			Name:     "unsupported_payload_version",
			Reason:   "valid envelope carrying unsupported payload version v=2",
			RoomID:   baseAlert.RoomID,
			NodeName: baseAlert.NodeName,
			ID:       baseAlert.ID,
			CT:       v2CT,
			Sig:      v2Sig,
			Keys: map[string]string{
				recipID.Fingerprint: v2Wrapped,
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

	alertDismissValid := make([]alertDismissValidVector, 0, len(alertValid))
	for _, v := range alertValid {
		sigRaw := ed25519.Sign(hostPriv, []byte(alertDismissDomainPrefix+v.RoomID+":"+v.ID))
		alertDismissValid = append(alertDismissValid, alertDismissValidVector{
			Name:     v.Name,
			RoomID:   v.RoomID,
			NodeName: v.NodeName,
			ID:       v.ID,
			Sig:      base64.StdEncoding.EncodeToString(sigRaw),
		})
	}
	baseDismiss := alertDismissValid[0]
	otherHostPriv := ed25519.NewKeyFromSeed(seqBytes(0xb0, ed25519.SeedSize))
	wrongHostSig := base64.StdEncoding.EncodeToString(
		ed25519.Sign(otherHostPriv, []byte(alertDismissDomainPrefix+baseDismiss.RoomID+":"+baseDismiss.ID)),
	)
	alertDismissInvalid := []alertDismissInvalidVector{
		{
			Name:     "wrong_room",
			Reason:   "dismissal replayed under a different room_id",
			RoomID:   "other-room-99",
			NodeName: baseDismiss.NodeName,
			ID:       baseDismiss.ID,
			Sig:      baseDismiss.Sig,
		},
		{
			Name:     "unknown_node",
			Reason:   "node_name not pinned in recipient keychain",
			RoomID:   baseDismiss.RoomID,
			NodeName: "untrusted-host",
			ID:       baseDismiss.ID,
			Sig:      baseDismiss.Sig,
		},
		{
			Name:     "tampered_id",
			Reason:   "alert id modified after host signing",
			RoomID:   baseDismiss.RoomID,
			NodeName: baseDismiss.NodeName,
			ID:       "00000000000000000000000000000000",
			Sig:      baseDismiss.Sig,
		},
		{
			Name:     "tampered_sig",
			Reason:   "host signature modified",
			RoomID:   baseDismiss.RoomID,
			NodeName: baseDismiss.NodeName,
			ID:       baseDismiss.ID,
			Sig:      flipBase64Byte(t, baseDismiss.Sig, 0, 0x01),
		},
		{
			Name:     "wrong_host_key",
			Reason:   "signed by a different host key than pinned for node",
			RoomID:   baseDismiss.RoomID,
			NodeName: baseDismiss.NodeName,
			ID:       baseDismiss.ID,
			Sig:      wrongHostSig,
		},
		{
			Name:     "empty_id",
			Reason:   "missing alert id",
			RoomID:   baseDismiss.RoomID,
			NodeName: baseDismiss.NodeName,
			ID:       "",
			Sig:      baseDismiss.Sig,
		},
		{
			Name:     "empty_sig",
			Reason:   "missing host signature",
			RoomID:   baseDismiss.RoomID,
			NodeName: baseDismiss.NodeName,
			ID:       baseDismiss.ID,
			Sig:      "",
		},
	}

	return envelopeVectors{
		Version: 1,
		Identities: envelopeIdentities{
			Host:           hostID,
			Recipient:      recipID,
			OtherRecipient: otherID,
		},
		AgentsEnvelope: agentsEnvelopeVectors{
			Valid:   agentsValid,
			Invalid: agentsInvalid,
		},
		AlertEnvelope: alertEnvelopeVectors{
			DomainPrefix: alertDomainPrefix,
			DEKInfo:      alertDEKInfo,
			Valid:        alertValid,
			Invalid:      alertInvalid,
		},
		AlertDismiss: alertDismissVectors{
			DomainPrefix: alertDismissDomainPrefix,
			Valid:        alertDismissValid,
			Invalid:      alertDismissInvalid,
		},
	}
}

func openAgentsEnvelopeForTest(
	hostPub ed25519.PublicKey,
	roomID, ct, sig string,
	keys map[string]string,
	recipFP string,
	recipXPub, recipXPriv [32]byte,
) ([]Agent, string, bool) {
	if len(keys) == 0 {
		return nil, "", false
	}
	sigRaw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || !ed25519.Verify(hostPub, []byte(roomID+":"+ct), sigRaw) {
		return nil, "", false
	}
	sealedB64, ok := keys[recipFP]
	if !ok {
		return nil, "", false
	}
	sealed, err := base64.StdEncoding.DecodeString(sealedB64)
	if err != nil || len(sealed) != 80 {
		return nil, "", false
	}
	gotDEK, ok := box.OpenAnonymous(nil, sealed, &recipXPub, &recipXPriv)
	if !ok || len(gotDEK) != 32 {
		return nil, "", false
	}
	ctBytes, err := base64.StdEncoding.DecodeString(ct)
	if err != nil || len(ctBytes) < 24+secretbox.Overhead {
		return nil, "", false
	}
	var nonce [24]byte
	copy(nonce[:], ctBytes[:24])
	var dek [32]byte
	copy(dek[:], gotDEK)
	plain, ok := secretbox.Open(nil, ctBytes[24:], &nonce, &dek)
	if !ok {
		return nil, "", false
	}
	var payload struct {
		Agents []Agent `json:"agents"`
	}
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, "", false
	}
	san, ok := SanitizeAgents(payload.Agents)
	if !ok {
		return nil, "", false
	}
	return san, string(plain), true
}

func openAlertEnvelopeForTest(
	pinnedRoom string,
	pinnedNodes map[string]ed25519.PublicKey,
	roomID, nodeName, id, ct, sig string,
	keys map[string]string,
	recipXPrivUnclamped []byte,
) (AlertPayload, string, bool) {
	if roomID != pinnedRoom || len(keys) == 0 {
		return AlertPayload{}, "", false
	}
	hostPub, ok := pinnedNodes[nodeName]
	if !ok {
		return AlertPayload{}, "", false
	}
	sigRaw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || !ed25519.Verify(hostPub, []byte(alertDomainPrefix+roomID+":"+id+":"+ct), sigRaw) {
		return AlertPayload{}, "", false
	}
	recipXPub, err := curve25519.X25519(recipXPrivUnclamped, curve25519.Basepoint)
	if err != nil {
		return AlertPayload{}, "", false
	}
	var recoveredDEK []byte
	for _, wrappedB64 := range keys {
		wrapped, err := base64.StdEncoding.DecodeString(wrappedB64)
		if err != nil || len(wrapped) != 92 {
			continue
		}
		ephPub := wrapped[:32]
		wrapNonce := wrapped[32 : 32+chacha20poly1305.NonceSize]
		wrapCT := wrapped[32+chacha20poly1305.NonceSize:]
		shared, err := curve25519.X25519(recipXPrivUnclamped, ephPub)
		if err != nil {
			continue
		}
		salt := make([]byte, 0, 64)
		salt = append(salt, ephPub...)
		salt = append(salt, recipXPub...)
		wrapKey := make([]byte, chacha20poly1305.KeySize)
		if _, err := io.ReadFull(hkdf.New(sha256.New, shared, salt, []byte(alertDEKInfo)), wrapKey); err != nil {
			continue
		}
		wrapAEAD, err := chacha20poly1305.New(wrapKey)
		if err != nil {
			continue
		}
		dek, err := wrapAEAD.Open(nil, wrapNonce, wrapCT, nil)
		if err != nil || len(dek) != chacha20poly1305.KeySize {
			continue
		}
		recoveredDEK = dek
		break
	}
	if len(recoveredDEK) != chacha20poly1305.KeySize {
		return AlertPayload{}, "", false
	}
	ctBytes, err := base64.StdEncoding.DecodeString(ct)
	if err != nil || len(ctBytes) < chacha20poly1305.NonceSize+chacha20poly1305.Overhead {
		return AlertPayload{}, "", false
	}
	payloadAEAD, err := chacha20poly1305.New(recoveredDEK)
	if err != nil {
		return AlertPayload{}, "", false
	}
	aad := []byte(alertDomainPrefix + roomID + ":" + id)
	plain, err := payloadAEAD.Open(nil, ctBytes[:chacha20poly1305.NonceSize], ctBytes[chacha20poly1305.NonceSize:], aad)
	if err != nil {
		return AlertPayload{}, "", false
	}
	var payload AlertPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return AlertPayload{}, "", false
	}
	san, ok := SanitizeAlertPayload(payload)
	if !ok {
		return AlertPayload{}, "", false
	}
	return san, string(plain), true
}

func verifyAlertDismissForTest(
	pinnedRoom string,
	pinnedNodes map[string]ed25519.PublicKey,
	roomID, nodeName, id, sig string,
) bool {
	if roomID != pinnedRoom || id == "" || len(id) > MaxAlertIDBytes || sig == "" {
		return false
	}
	hostPub, ok := pinnedNodes[nodeName]
	if !ok {
		return false
	}
	sigRaw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return false
	}
	return ed25519.Verify(hostPub, []byte(alertDismissDomainPrefix+roomID+":"+id), sigRaw)
}

func TestEnvelopeGoldenVectors(t *testing.T) {
	built := buildEnvelopeVectors(t)
	gotJSON, err := json.MarshalIndent(built, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	gotJSON = append(gotJSON, '\n')

	if *updateEnvelopeVectors {
		if err := os.MkdirAll(filepath.Dir(envelopeVectorsPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(envelopeVectorsPath, gotJSON, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	raw, err := os.ReadFile(envelopeVectorsPath)
	if err != nil {
		t.Fatalf("read %s: %v (run go test ./internal/proto -run TestEnvelopeGoldenVectors -update)", envelopeVectorsPath, err)
	}
	if !bytes.Equal(gotJSON, raw) {
		t.Fatalf("%s out of sync with Go crypto primitives (run go test ./internal/proto -run TestEnvelopeGoldenVectors -update)", envelopeVectorsPath)
	}

	var vec envelopeVectors
	if err := json.Unmarshal(raw, &vec); err != nil {
		t.Fatalf("unmarshal %s: %v", envelopeVectorsPath, err)
	}

	decodeHex := func(name, s string, wantLen int) []byte {
		t.Helper()
		b, err := hex.DecodeString(s)
		if err != nil || len(b) != wantLen {
			t.Fatalf("bad %s: %v (len %d, want %d)", name, err, len(b), wantLen)
		}
		return b
	}

	// 1) Verify identities derivations.
	hostSeed := decodeHex("host.seed", vec.Identities.Host.Seed, ed25519.SeedSize)
	hostPriv := ed25519.NewKeyFromSeed(hostSeed)
	hostPub := hostPriv.Public().(ed25519.PublicKey)
	if hex.EncodeToString(hostPub) != vec.Identities.Host.Ed25519Pub {
		t.Fatalf("host.ed25519_pub mismatch")
	}
	hostSSHPub, err := ssh.NewPublicKey(hostPub)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostSSHPub))) != vec.Identities.Host.SSHPub {
		t.Fatalf("host.ssh_pub mismatch")
	}

	verifyRecipient := func(label string, id recipientIdentity) ([32]byte, [32]byte, []byte) {
		t.Helper()
		seed := decodeHex(label+".seed", id.Seed, ed25519.SeedSize)
		priv := ed25519.NewKeyFromSeed(seed)
		pub := priv.Public().(ed25519.PublicKey)
		if hex.EncodeToString(pub) != id.Ed25519Pub {
			t.Fatalf("%s.ed25519_pub mismatch", label)
		}
		sshPub, err := ssh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) != id.SSHPub {
			t.Fatalf("%s.ssh_pub mismatch", label)
		}
		if ssh.FingerprintSHA256(sshPub) != id.Fingerprint {
			t.Fatalf("%s.fingerprint mismatch", label)
		}
		h := sha512.Sum512(seed)
		unclamped := append([]byte(nil), h[:32]...)
		if hex.EncodeToString(unclamped) != id.X25519PrivUnclamped {
			t.Fatalf("%s.x25519_priv_unclamped mismatch", label)
		}
		xPubArr, ok := Ed25519PubToX25519(pub)
		if !ok {
			t.Fatalf("%s Ed25519PubToX25519 failed", label)
		}
		if hex.EncodeToString(xPubArr[:]) != id.X25519Pub {
			t.Fatalf("%s.x25519_pub mismatch", label)
		}
		derivedXPub, err := curve25519.X25519(unclamped, curve25519.Basepoint)
		if err != nil || !bytes.Equal(derivedXPub, xPubArr[:]) {
			t.Fatalf("%s unclamped X25519 pub mismatch: %v", label, err)
		}
		var xPrivClamped [32]byte
		copy(xPrivClamped[:], unclamped)
		xPrivClamped[0] &= 248
		xPrivClamped[31] &= 127
		xPrivClamped[31] |= 64
		return xPubArr, xPrivClamped, unclamped
	}

	recipXPub, recipXPrivClamped, recipXPrivUnclamped := verifyRecipient("recipient", vec.Identities.Recipient)
	verifyRecipient("other_recipient", vec.Identities.OtherRecipient)

	// 2) Verify agents_envelope.valid.
	if len(vec.AgentsEnvelope.Valid) < 2 {
		t.Fatalf("agents_envelope.valid count = %d, want >= 2", len(vec.AgentsEnvelope.Valid))
	}
	for _, tc := range vec.AgentsEnvelope.Valid {
		t.Run("agents/valid/"+tc.Name, func(t *testing.T) {
			dekSlice := decodeHex("dek", tc.DEK, 32)
			nonceSlice := decodeHex("nonce", tc.Nonce, 24)
			ephSeed := decodeHex("eph_seed", tc.EphSeed, 32)

			var dek [32]byte
			copy(dek[:], dekSlice)
			var nonce [24]byte
			copy(nonce[:], nonceSlice)

			ctRaw := make([]byte, len(nonce), len(nonce)+len(tc.Plaintext)+secretbox.Overhead)
			copy(ctRaw, nonce[:])
			ctRaw = secretbox.Seal(ctRaw, []byte(tc.Plaintext), &nonce, &dek)
			if got := base64.StdEncoding.EncodeToString(ctRaw); got != tc.CT {
				t.Fatalf("ct mismatch:\ngot:  %s\nwant: %s", got, tc.CT)
			}

			sigRaw := ed25519.Sign(hostPriv, []byte(tc.RoomID+":"+tc.CT))
			if got := base64.StdEncoding.EncodeToString(sigRaw); got != tc.Sig {
				t.Fatalf("sig mismatch:\ngot:  %s\nwant: %s", got, tc.Sig)
			}

			sealed, err := box.SealAnonymous(nil, dek[:], &recipXPub, bytes.NewReader(ephSeed))
			if err != nil {
				t.Fatalf("box.SealAnonymous: %v", err)
			}
			if got := base64.StdEncoding.EncodeToString(sealed); got != tc.Keys[vec.Identities.Recipient.Fingerprint] {
				t.Fatalf("keys[%s] mismatch:\ngot:  %s\nwant: %s", vec.Identities.Recipient.Fingerprint, got, tc.Keys[vec.Identities.Recipient.Fingerprint])
			}

			agents, plain, ok := openAgentsEnvelopeForTest(
				hostPub, tc.RoomID, tc.CT, tc.Sig, tc.Keys,
				vec.Identities.Recipient.Fingerprint, recipXPub, recipXPrivClamped,
			)
			if !ok {
				t.Fatal("openAgentsEnvelopeForTest failed on valid vector")
			}
			if plain != tc.Plaintext {
				t.Fatalf("plaintext mismatch:\ngot:  %s\nwant: %s", plain, tc.Plaintext)
			}
			if !AgentsEqual(agents, tc.ExpectedAgents) {
				t.Fatalf("agents mismatch:\ngot:  %+v\nwant: %+v", agents, tc.ExpectedAgents)
			}
		})
	}

	// 3) Verify agents_envelope.invalid.
	if len(vec.AgentsEnvelope.Invalid) != 6 {
		t.Fatalf("agents_envelope.invalid count = %d, want 6", len(vec.AgentsEnvelope.Invalid))
	}
	for _, tc := range vec.AgentsEnvelope.Invalid {
		t.Run("agents/invalid/"+tc.Name, func(t *testing.T) {
			if agents, _, ok := openAgentsEnvelopeForTest(
				hostPub, tc.RoomID, tc.CT, tc.Sig, tc.Keys,
				vec.Identities.Recipient.Fingerprint, recipXPub, recipXPrivClamped,
			); ok {
				t.Fatalf("invalid agents vector %q unexpectedly opened: %+v", tc.Name, agents)
			}
		})
	}

	// 4) Verify alert_envelope.valid.
	if vec.AlertEnvelope.DomainPrefix != alertDomainPrefix || vec.AlertEnvelope.DEKInfo != alertDEKInfo {
		t.Fatalf("alert_envelope constants mismatch: %q, %q", vec.AlertEnvelope.DomainPrefix, vec.AlertEnvelope.DEKInfo)
	}
	if len(vec.AlertEnvelope.Valid) < 5 {
		t.Fatalf("alert_envelope.valid count = %d, want >= 5", len(vec.AlertEnvelope.Valid))
	}
	pinnedRoom := vec.AlertEnvelope.Valid[0].RoomID
	pinnedNodes := map[string]ed25519.PublicKey{
		vec.AlertEnvelope.Valid[0].NodeName: hostPub,
	}
	for _, tc := range vec.AlertEnvelope.Valid {
		t.Run("alert/valid/"+tc.Name, func(t *testing.T) {
			dek := decodeHex("dek", tc.DEK, chacha20poly1305.KeySize)
			nonce := decodeHex("nonce", tc.Nonce, chacha20poly1305.NonceSize)
			ephSeed := decodeHex("eph_seed", tc.EphSeed, 32)
			wrapNonce := decodeHex("wrap_nonce", tc.WrapNonce, chacha20poly1305.NonceSize)

			wantID := AlertID(tc.RoomID, tc.NodeName, tc.ExpectedAgent.Tab, tc.ExpectedAgent.State, tc.ExpectedAgent.Since)
			if tc.ID != wantID {
				t.Fatalf("id mismatch: got %q, want %q", tc.ID, wantID)
			}

			aead, err := chacha20poly1305.New(dek)
			if err != nil {
				t.Fatal(err)
			}
			aad := []byte(alertDomainPrefix + tc.RoomID + ":" + tc.ID)
			ctRaw := make([]byte, len(nonce), len(nonce)+len(tc.Plaintext)+aead.Overhead())
			copy(ctRaw, nonce)
			ctRaw = aead.Seal(ctRaw, nonce, []byte(tc.Plaintext), aad)
			if got := base64.StdEncoding.EncodeToString(ctRaw); got != tc.CT {
				t.Fatalf("ct mismatch:\ngot:  %s\nwant: %s", got, tc.CT)
			}

			sigRaw := ed25519.Sign(hostPriv, []byte(alertDomainPrefix+tc.RoomID+":"+tc.ID+":"+tc.CT))
			if got := base64.StdEncoding.EncodeToString(sigRaw); got != tc.Sig {
				t.Fatalf("sig mismatch:\ngot:  %s\nwant: %s", got, tc.Sig)
			}

			wantWrapped := wrapAlertDEK(t, dek, ephSeed, wrapNonce, recipXPub)
			if got := tc.Keys[vec.Identities.Recipient.Fingerprint]; got != wantWrapped {
				t.Fatalf("keys[%s] mismatch:\ngot:  %s\nwant: %s", vec.Identities.Recipient.Fingerprint, got, wantWrapped)
			}

			env := &AlertEnvelope{ID: tc.ID, CT: tc.CT, Sig: tc.Sig, Keys: tc.Keys}
			if !AlertEnvelopeWithinCap(env) {
				t.Fatal("AlertEnvelopeWithinCap returned false")
			}

			payload, plain, ok := openAlertEnvelopeForTest(
				pinnedRoom, pinnedNodes, tc.RoomID, tc.NodeName, tc.ID, tc.CT, tc.Sig, tc.Keys,
				recipXPrivUnclamped,
			)
			if !ok {
				t.Fatal("openAlertEnvelopeForTest failed on valid vector")
			}
			if plain != tc.Plaintext {
				t.Fatalf("plaintext mismatch:\ngot:  %s\nwant: %s", plain, tc.Plaintext)
			}
			if payload.V != AlertPayloadVersion || !AgentsEqual([]Agent{payload.Agent}, []Agent{tc.ExpectedAgent}) {
				t.Fatalf("payload mismatch:\ngot:  %+v\nwant: %+v", payload, tc.ExpectedAgent)
			}
			if payload.Snippet != tc.ExpectedSnippet {
				t.Fatalf("snippet mismatch:\ngot:  %q\nwant: %q", payload.Snippet, tc.ExpectedSnippet)
			}
		})
	}

	// 5) Verify alert_envelope.invalid.
	if len(vec.AlertEnvelope.Invalid) != 9 {
		t.Fatalf("alert_envelope.invalid count = %d, want 9", len(vec.AlertEnvelope.Invalid))
	}
	for _, tc := range vec.AlertEnvelope.Invalid {
		t.Run("alert/invalid/"+tc.Name, func(t *testing.T) {
			if payload, _, ok := openAlertEnvelopeForTest(
				pinnedRoom, pinnedNodes, tc.RoomID, tc.NodeName, tc.ID, tc.CT, tc.Sig, tc.Keys,
				recipXPrivUnclamped,
			); ok {
				t.Fatalf("invalid alert vector %q unexpectedly opened: %+v", tc.Name, payload)
			}
		})
	}

	// 6) Verify alert_dismiss.valid.
	if vec.AlertDismiss.DomainPrefix != alertDismissDomainPrefix {
		t.Fatalf("alert_dismiss.domain_prefix = %q, want %q", vec.AlertDismiss.DomainPrefix, alertDismissDomainPrefix)
	}
	if len(vec.AlertDismiss.Valid) != len(vec.AlertEnvelope.Valid) {
		t.Fatalf("alert_dismiss.valid count = %d, want %d", len(vec.AlertDismiss.Valid), len(vec.AlertEnvelope.Valid))
	}
	for i, tc := range vec.AlertDismiss.Valid {
		t.Run("alert_dismiss/valid/"+tc.Name, func(t *testing.T) {
			if tc.ID != vec.AlertEnvelope.Valid[i].ID {
				t.Fatalf("id mismatch with alert_envelope.valid[%d]: got %q, want %q", i, tc.ID, vec.AlertEnvelope.Valid[i].ID)
			}
			sigRaw := ed25519.Sign(hostPriv, []byte(alertDismissDomainPrefix+tc.RoomID+":"+tc.ID))
			if got := base64.StdEncoding.EncodeToString(sigRaw); got != tc.Sig {
				t.Fatalf("sig mismatch:\ngot:  %s\nwant: %s", got, tc.Sig)
			}
			if !AlertDismissWithinCap(&AlertDismiss{ID: tc.ID, Sig: tc.Sig}) {
				t.Fatal("AlertDismissWithinCap returned false")
			}
			if !verifyAlertDismissForTest(pinnedRoom, pinnedNodes, tc.RoomID, tc.NodeName, tc.ID, tc.Sig) {
				t.Fatal("verifyAlertDismissForTest failed on valid vector")
			}
		})
	}

	// 7) Verify alert_dismiss.invalid.
	if len(vec.AlertDismiss.Invalid) != 7 {
		t.Fatalf("alert_dismiss.invalid count = %d, want 7", len(vec.AlertDismiss.Invalid))
	}
	for _, tc := range vec.AlertDismiss.Invalid {
		t.Run("alert_dismiss/invalid/"+tc.Name, func(t *testing.T) {
			if verifyAlertDismissForTest(pinnedRoom, pinnedNodes, tc.RoomID, tc.NodeName, tc.ID, tc.Sig) {
				t.Fatalf("invalid alert_dismiss vector %q (%s) unexpectedly verified", tc.Name, tc.Reason)
			}
		})
	}
}
