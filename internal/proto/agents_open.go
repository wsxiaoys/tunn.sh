package proto

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/nacl/secretbox"
)

const ed25519HostKeyType = "ssh-ed25519"

// OpenAgentsBlob verifies, unseals, decrypts, and validates a node's sealed
// AgentsBlob for the given roomID, pinned OpenSSH Ed25519 hostKey, and 32-byte
// recipient Ed25519 seed.
//
// Fails closed (returning nil, false) on any precondition, host-key parse,
// signature, DEK-unseal, ciphertext decryption, UTF-8, or outer JSON failure so
// callers can distinguish a verified empty agent list ([]Agent{}, true) from an
// unverified/failed blob (nil, false). Once the frame is authenticated and
// decrypted, entries are validated individually (at most MaxAgentsPerNode
// entries; invalid entries are dropped while valid ones are kept in order).
func OpenAgentsBlob(blob AgentsBlob, roomID, hostKey string, recipientSeed []byte) ([]Agent, bool) {
	if len(recipientSeed) != ed25519.SeedSize {
		return nil, false
	}
	return OpenAgentsWithDecryptor(blob, roomID, hostKey, &Ed25519Decryptor{Seed: recipientSeed})
}

// OpenAgentsWithP256 verifies, unseals, decrypts, and validates a node's
// sealed AgentsBlob for a NIST P-256 recipient (125-byte P-256 wrapped DEK).
func OpenAgentsWithP256(blob AgentsBlob, roomID, hostKey string, dec *P256Decryptor) ([]Agent, bool) {
	if dec == nil {
		return nil, false
	}
	return OpenAgentsWithDecryptor(blob, roomID, hostKey, dec)
}

// OpenAgentsWithDecryptor verifies, unseals, decrypts, and validates a node's
// sealed AgentsBlob using dec. Host Ed25519 signature verification runs before
// dec.UnwrapAgentsDEK is invoked so forged envelopes never trigger hardware
// ECDH operations.
func OpenAgentsWithDecryptor(blob AgentsBlob, roomID, hostKey string, dec RecipientDecryptor) ([]Agent, bool) {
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

	hostPub, ok := parseEd25519HostKey(hostKey)
	if !ok {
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
	dek, ok := dec.UnwrapAgentsDEK(wrappedDEK)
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
	if !ok || !utf8.Valid(plainBytes) {
		return nil, false
	}

	// 4. Parse and validate payload entries.
	return parseAndValidateAgentsPayload(plainBytes)
}

// OpenAlertEnvelope verifies, unwraps, decrypts, and validates a v1
// AlertEnvelope for a legacy 32-byte Ed25519 recipient seed.
func OpenAlertEnvelope(env AlertEnvelope, roomID, hostKey string, recipientSeed []byte) (AlertPayload, bool) {
	if len(recipientSeed) != ed25519.SeedSize {
		return AlertPayload{}, false
	}
	return OpenAlertWithDecryptor(env, roomID, hostKey, &Ed25519Decryptor{Seed: recipientSeed})
}

// OpenAlertWithP256 verifies, unwraps, decrypts, and validates a v1
// AlertEnvelope for a NIST P-256 recipient (125-byte P-256 wrapped DEK).
func OpenAlertWithP256(env AlertEnvelope, roomID, hostKey string, dec *P256Decryptor) (AlertPayload, bool) {
	if dec == nil {
		return AlertPayload{}, false
	}
	return OpenAlertWithDecryptor(env, roomID, hostKey, dec)
}

// OpenAlertWithDecryptor verifies, unwraps, decrypts, and validates a v1
// AlertEnvelope using dec. Host Ed25519 signature verification runs before
// dec.UnwrapAlertDEK is invoked so forged envelopes never trigger hardware
// ECDH operations.
func OpenAlertWithDecryptor(env AlertEnvelope, roomID, hostKey string, dec RecipientDecryptor) (AlertPayload, bool) {
	if roomID == "" ||
		dec == nil ||
		env.ID == "" ||
		len(env.ID) > MaxAlertIDBytes ||
		env.CT == "" ||
		env.Sig == "" ||
		!AlertEnvelopeWithinCap(&env) {
		return AlertPayload{}, false
	}

	wrappedB64, ok := selectWrappedDEK(env.Keys, dec.Fingerprint())
	if !ok {
		return AlertPayload{}, false
	}

	hostPub, ok := parseEd25519HostKey(hostKey)
	if !ok {
		return AlertPayload{}, false
	}

	// 1. Verify the node's Ed25519 signature over "tunn-alert-v1:"+roomID+":"+id+":"+ct FIRST.
	sigBytes, err := base64.StdEncoding.DecodeString(env.Sig)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return AlertPayload{}, false
	}
	if !ed25519.Verify(hostPub, []byte(AlertDomainPrefix+roomID+":"+env.ID+":"+env.CT), sigBytes) {
		return AlertPayload{}, false
	}

	// 2. Unwrap the 32-byte DEK via the recipient decryptor.
	wrappedDEK, err := base64.StdEncoding.DecodeString(wrappedB64)
	if err != nil {
		return AlertPayload{}, false
	}
	dek, ok := dec.UnwrapAlertDEK(wrappedDEK)
	if !ok {
		return AlertPayload{}, false
	}

	// 3. Decrypt ct = nonce(12) || ChaCha20-Poly1305(plain, DEK, aad="tunn-alert-v1:"+roomID+":"+id).
	ctBytes, err := base64.StdEncoding.DecodeString(env.CT)
	if err != nil || len(ctBytes) < chacha20poly1305.NonceSize+chacha20poly1305.Overhead {
		return AlertPayload{}, false
	}
	payloadAEAD, err := chacha20poly1305.New(dek[:])
	if err != nil {
		return AlertPayload{}, false
	}
	aad := []byte(AlertDomainPrefix + roomID + ":" + env.ID)
	plainBytes, err := payloadAEAD.Open(nil, ctBytes[:chacha20poly1305.NonceSize], ctBytes[chacha20poly1305.NonceSize:], aad)
	if err != nil || !utf8.Valid(plainBytes) {
		return AlertPayload{}, false
	}

	// 4. Parse and validate the v1 AlertPayload.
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

// parseEd25519HostKey parses an OpenSSH authorized_keys line
// (`ssh-ed25519 <base64> [comment]`) into its raw 32-byte Ed25519 public key.
// Rejects key options, non-ed25519 key types, and malformed/extra wire bytes.
func parseEd25519HostKey(hostKey string) (ed25519.PublicKey, bool) {
	fields := strings.Fields(hostKey)
	if len(fields) < 2 || fields[0] != ed25519HostKeyType {
		return nil, false
	}
	wire, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return nil, false
	}
	// OpenSSH wire blob: uint32(11) || "ssh-ed25519" || uint32(32) || pub(32).
	if len(wire) != 4+len(ed25519HostKeyType)+4+ed25519.PublicKeySize {
		return nil, false
	}
	if binary.BigEndian.Uint32(wire[0:4]) != uint32(len(ed25519HostKeyType)) {
		return nil, false
	}
	if string(wire[4:15]) != ed25519HostKeyType {
		return nil, false
	}
	if binary.BigEndian.Uint32(wire[15:19]) != ed25519.PublicKeySize {
		return nil, false
	}
	pub := make(ed25519.PublicKey, ed25519.PublicKeySize)
	copy(pub, wire[19:51])
	return pub, true
}

func parseAndValidateAgentsPayload(plainBytes []byte) ([]Agent, bool) {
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
