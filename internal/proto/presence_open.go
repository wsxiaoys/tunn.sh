package proto

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/nacl/secretbox"

	"tunn.sh/internal/x/link"
)

// OpenPresenceBlob verifies, unseals, and decrypts a node's sealed
// PresenceBlob for the given roomID, pinned OpenSSH Ed25519 hostKey, and
// 32-byte recipient Ed25519 seed, returning the authentic opaque plaintext bytes.
func OpenPresenceBlob(blob PresenceBlob, roomID, hostKey string, recipientSeed []byte) ([]byte, bool) {
	if len(recipientSeed) != ed25519.SeedSize {
		return nil, false
	}
	return OpenPresenceWithDecryptor(blob, roomID, hostKey, &Ed25519Decryptor{Seed: recipientSeed})
}

// OpenPresenceWithP256 verifies, unseals, and decrypts a node's sealed
// PresenceBlob for a NIST P-256 recipient (125-byte P-256 wrapped DEK).
func OpenPresenceWithP256(blob PresenceBlob, roomID, hostKey string, dec *P256Decryptor) ([]byte, bool) {
	if dec == nil {
		return nil, false
	}
	return OpenPresenceWithDecryptor(blob, roomID, hostKey, dec)
}

// OpenPresenceWithDecryptor verifies, unseals, and decrypts a node's sealed
// PresenceBlob using dec, returning the authentic opaque plaintext bytes.
// Host Ed25519 signature verification runs before dec.UnwrapPresenceDEK is
// invoked so forged envelopes never trigger hardware ECDH operations.
func OpenPresenceWithDecryptor(blob PresenceBlob, roomID, hostKey string, dec RecipientDecryptor) ([]byte, bool) {
	if roomID == "" ||
		dec == nil ||
		blob.CT == "" ||
		blob.Sig == "" {
		return nil, false
	}

	wrappedB64, ok := selectWrappedDEK(blob.Keys, dec.Fingerprint())
	if !ok {
		return nil, false
	}

	hostPub, err := link.ParseEd25519HostKey(hostKey)
	if err != nil {
		return nil, false
	}

	// 1. Verify the node's Ed25519 signature over roomID+":"+blob.CT FIRST.
	sigBytes, err := base64.StdEncoding.DecodeString(blob.Sig)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return nil, false
	}
	if !ed25519.Verify(hostPub, []byte(roomID+":"+blob.CT), sigBytes) {
		return nil, false
	}

	// 2. Unwrap the 32-byte DEK via the recipient decryptor.
	wrappedDEK, err := base64.StdEncoding.DecodeString(wrappedB64)
	if err != nil {
		return nil, false
	}
	dek, ok := dec.UnwrapPresenceDEK(wrappedDEK)
	if !ok {
		return nil, false
	}

	// 3. Decrypt ct = nonce(24) || XSalsa20-Poly1305(payload, DEK).
	ctBytes, err := base64.StdEncoding.DecodeString(blob.CT)
	if err != nil || len(ctBytes) < 24+secretbox.Overhead {
		return nil, false
	}
	var nonce [24]byte
	copy(nonce[:], ctBytes[:24])
	plainBytes, ok := secretbox.Open(nil, ctBytes[24:], &nonce, &dek)
	if !ok {
		return nil, false
	}
	if plainBytes == nil {
		plainBytes = []byte{}
	}
	return plainBytes, true
}

// OpenPushEnvelope verifies, unwraps, and decrypts a v1 PushEnvelope for a
// legacy 32-byte Ed25519 recipient seed, returning the opaque plaintext bytes.
func OpenPushEnvelope(env PushEnvelope, roomID, hostKey string, recipientSeed []byte) ([]byte, bool) {
	if len(recipientSeed) != ed25519.SeedSize {
		return nil, false
	}
	return OpenPushWithDecryptor(env, roomID, hostKey, &Ed25519Decryptor{Seed: recipientSeed})
}

// OpenPushWithP256 verifies, unwraps, and decrypts a v1 PushEnvelope for a
// NIST P-256 recipient (125-byte P-256 wrapped DEK).
func OpenPushWithP256(env PushEnvelope, roomID, hostKey string, dec *P256Decryptor) ([]byte, bool) {
	if dec == nil {
		return nil, false
	}
	return OpenPushWithDecryptor(env, roomID, hostKey, dec)
}

// OpenPushWithDecryptor verifies, unwraps, and decrypts a v1 PushEnvelope
// using dec, returning the authentic opaque plaintext bytes. Host Ed25519
// signature verification runs before dec.UnwrapPushDEK is invoked so forged
// envelopes never trigger hardware ECDH operations.
func OpenPushWithDecryptor(env PushEnvelope, roomID, hostKey string, dec RecipientDecryptor) ([]byte, bool) {
	if roomID == "" ||
		dec == nil ||
		env.ID == "" ||
		len(env.ID) > MaxPushIDBytes ||
		env.CT == "" ||
		env.Sig == "" ||
		!PushEnvelopeWithinCap(&env) {
		return nil, false
	}

	wrappedB64, ok := selectWrappedDEK(env.Keys, dec.Fingerprint())
	if !ok {
		return nil, false
	}

	hostPub, err := link.ParseEd25519HostKey(hostKey)
	if err != nil {
		return nil, false
	}

	// 1. Verify the node's Ed25519 signature over "tunn-push-v1:"+roomID+":"+id+":"+ct FIRST.
	sigBytes, err := base64.StdEncoding.DecodeString(env.Sig)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return nil, false
	}
	if !ed25519.Verify(hostPub, []byte(PushDomainPrefix+roomID+":"+env.ID+":"+env.CT), sigBytes) {
		return nil, false
	}

	// 2. Unwrap the 32-byte DEK via the recipient decryptor.
	wrappedDEK, err := base64.StdEncoding.DecodeString(wrappedB64)
	if err != nil {
		return nil, false
	}
	dek, ok := dec.UnwrapPushDEK(wrappedDEK)
	if !ok {
		return nil, false
	}

	// 3. Decrypt ct = nonce(12) || ChaCha20-Poly1305(plain, DEK, aad="tunn-push-v1:"+roomID+":"+id).
	ctBytes, err := base64.StdEncoding.DecodeString(env.CT)
	if err != nil || len(ctBytes) < chacha20poly1305.NonceSize+chacha20poly1305.Overhead {
		return nil, false
	}
	payloadAEAD, err := chacha20poly1305.New(dek[:])
	if err != nil {
		return nil, false
	}
	aad := []byte(PushDomainPrefix + roomID + ":" + env.ID)
	plainBytes, err := payloadAEAD.Open(nil, ctBytes[:chacha20poly1305.NonceSize], ctBytes[chacha20poly1305.NonceSize:], aad)
	if err != nil {
		return nil, false
	}
	if plainBytes == nil {
		plainBytes = []byte{}
	}
	return plainBytes, true
}

func selectWrappedDEK(keys map[string]string, fp string) (string, bool) {
	if len(keys) == 0 {
		return "", false
	}
	if fp != "" {
		v, ok := keys[fp]
		if !ok || v == "" {
			return "", false
		}
		return v, true
	}
	if len(keys) != 1 {
		return "", false
	}
	for _, v := range keys {
		if v == "" {
			return "", false
		}
		return v, true
	}
	return "", false
}

// ParseAgentsPayload validates and parses a decrypted {"agents":[...]} payload.
func ParseAgentsPayload(plainBytes []byte) ([]Agent, bool) {
	if !utf8.Valid(plainBytes) {
		return nil, false
	}
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(plainBytes, &outer); err != nil || outer == nil {
		return nil, false
	}
	rawAgents, exists := outer["agents"]
	if !exists {
		return nil, false
	}
	var rawEntries []json.RawMessage
	if err := json.Unmarshal(rawAgents, &rawEntries); err != nil || rawEntries == nil {
		return nil, false
	}

	agents := make([]Agent, 0, min(len(rawEntries), MaxAgentsPerNode))
	for _, rawEntry := range rawEntries {
		if len(agents) >= MaxAgentsPerNode {
			break
		}
		if agent, ok := validateAgentEntryJSON(rawEntry); ok {
			agents = append(agents, agent)
		}
	}
	return agents, true
}

// ParseAlertPayload validates and parses a decrypted v1 AlertPayload JSON.
func ParseAlertPayload(plainBytes []byte) (AlertPayload, bool) {
	if !utf8.Valid(plainBytes) {
		return AlertPayload{}, false
	}
	var payload AlertPayload
	if err := json.Unmarshal(plainBytes, &payload); err != nil {
		return AlertPayload{}, false
	}
	san, ok := SanitizeAlertPayload(payload)
	if !ok || san.Agent.Tab == "" {
		return AlertPayload{}, false
	}
	return san, true
}

func validateAgentEntryJSON(rawEntry json.RawMessage) (Agent, bool) {
	dec := json.NewDecoder(bytes.NewReader(rawEntry))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return Agent{}, false
	}

	rawTab, ok := m["tab"].(string)
	if !ok {
		return Agent{}, false
	}
	tab := cleanAgentField(rawTab, MaxAgentFieldBytes)
	if tab == "" {
		return Agent{}, false
	}

	state, ok := m["state"].(string)
	if !ok || !ValidAgentState(state) {
		return Agent{}, false
	}

	var kind string
	if rawKind, exists := m["kind"]; exists && rawKind != nil {
		s, ok := rawKind.(string)
		if !ok {
			return Agent{}, false
		}
		kind = s
	}
	if !ValidAgentKind(state, kind) {
		return Agent{}, false
	}

	var since string
	if rawSince, exists := m["since"]; exists && rawSince != nil {
		s, ok := rawSince.(string)
		if !ok || !ValidAgentSince(s) {
			return Agent{}, false
		}
		since = s
	}

	var rawPrevMsg bool
	if v, exists := m["prev_msg"]; exists && v != nil {
		b, ok := v.(bool)
		if !ok {
			return Agent{}, false
		}
		rawPrevMsg = b
	}

	var progress *uint8
	if v, exists := m["progress"]; exists && v != nil {
		num, ok := v.(json.Number)
		if !ok {
			return Agent{}, false
		}
		n, err := strconv.ParseInt(num.String(), 10, 64)
		if err != nil || n < 0 || n > 100 {
			return Agent{}, false
		}
		p := uint8(n)
		progress = &p
	}

	title := cleanOptionalString(m["title"])
	workspace := cleanOptionalString(m["workspace"])
	workspaceLabel := cleanOptionalString(m["workspace_label"])
	app := strings.TrimSpace(cleanOptionalString(m["app"]))
	msg := strings.TrimSpace(cleanOptionalString(m["msg"]))
	cwd := strings.TrimSpace(cleanOptionalString(m["cwd"]))
	cwdLabel := strings.TrimSpace(cleanOptionalString(m["cwd_label"]))
	prevMsg := msg != "" && rawPrevMsg
	var snippet string
	if rawSnippet, ok := m["snippet"].(string); ok {
		snippet = CleanAlertSnippet(rawSnippet, MaxAlertSnippetLines, MaxAlertSnippetBytes)
	}

	return Agent{
		Tab:            tab,
		Title:          title,
		App:            app,
		Workspace:      workspace,
		WorkspaceLabel: workspaceLabel,
		Cwd:            cwd,
		CwdLabel:       cwdLabel,
		State:          state,
		Kind:           kind,
		Msg:            msg,
		PrevMsg:        prevMsg,
		Progress:       progress,
		Since:          since,
		Snippet:        snippet,
	}, true
}

func cleanOptionalString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return cleanAgentField(s, MaxAgentFieldBytes)
}
