package proto

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/nacl/box"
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
	if roomID == "" ||
		len(recipientSeed) != ed25519.SeedSize ||
		blob.CT == "" ||
		blob.Sig == "" ||
		len(blob.Keys) != 1 {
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

	// 2. Unseal the 32-byte DEK with the recipient's X25519 key derived from
	// the Ed25519 seed (SHA-512 first 32 bytes -> scalar base mult).
	h := sha512.Sum512(recipientSeed)
	var recipPriv [32]byte
	copy(recipPriv[:], h[:32])
	recipPubSlice, err := curve25519.X25519(recipPriv[:], curve25519.Basepoint)
	if err != nil || len(recipPubSlice) != 32 {
		return nil, false
	}
	var recipPub [32]byte
	copy(recipPub[:], recipPubSlice)

	var sealedDEKB64 string
	for _, v := range blob.Keys {
		sealedDEKB64 = v
	}
	sealedDEK, err := base64.StdEncoding.DecodeString(sealedDEKB64)
	if err != nil {
		return nil, false
	}
	dekSlice, ok := box.OpenAnonymous(nil, sealedDEK, &recipPub, &recipPriv)
	if !ok || len(dekSlice) != 32 {
		return nil, false
	}
	var dek [32]byte
	copy(dek[:], dekSlice)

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
