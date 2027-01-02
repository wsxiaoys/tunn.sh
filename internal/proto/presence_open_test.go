package proto

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/crypto/nacl/box"
	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/x/link"
)

func sealRawAgentsPlaintext(
	t *testing.T,
	hostPriv ed25519.PrivateKey,
	recipFP string,
	recipXPub [32]byte,
	roomID string,
	plaintext []byte,
) PresenceBlob {
	t.Helper()
	var dek [32]byte
	for i := range dek {
		dek[i] = byte(i + 7)
	}
	var nonce [24]byte
	for i := range nonce {
		nonce[i] = byte(i + 0x30)
	}
	ctRaw := make([]byte, len(nonce), len(nonce)+len(plaintext)+secretbox.Overhead)
	copy(ctRaw, nonce[:])
	ctRaw = secretbox.Seal(ctRaw, plaintext, &nonce, &dek)
	ct := base64.StdEncoding.EncodeToString(ctRaw)

	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(hostPriv, []byte(roomID+":"+ct)))
	sealed, err := box.SealAnonymous(nil, dek[:], &recipXPub, bytes.NewReader(seqBytes(0x80, 32)))
	if err != nil {
		t.Fatalf("box.SealAnonymous: %v", err)
	}
	return PresenceBlob{
		CT:   ct,
		Sig:  sig,
		Keys: map[string]string{recipFP: base64.StdEncoding.EncodeToString(sealed)},
	}
}

func loadEnvelopeVectorsFixture(t *testing.T) envelopeVectors {
	t.Helper()
	raw, err := os.ReadFile(envelopeVectorsPath)
	if err != nil {
		t.Fatalf("read %s: %v", envelopeVectorsPath, err)
	}
	var vecs envelopeVectors
	if err := json.Unmarshal(raw, &vecs); err != nil {
		t.Fatalf("unmarshal %s: %v", envelopeVectorsPath, err)
	}
	return vecs
}

func TestOpenAgentsBlobGoldenVectors(t *testing.T) {
	t.Parallel()
	vecs := loadEnvelopeVectorsFixture(t)

	recipSeed, err := hex.DecodeString(vecs.Identities.Recipient.Seed)
	if err != nil {
		t.Fatalf("decode recipient seed: %v", err)
	}
	hostKey := vecs.Identities.Host.SSHPub

	for _, v := range vecs.AgentsEnvelope.Valid {
		t.Run("valid/"+v.Name, func(t *testing.T) {
			got, ok := openPresenceAgents(
				PresenceBlob{CT: v.CT, Sig: v.Sig, Keys: v.Keys},
				v.RoomID,
				hostKey,
				recipSeed,
			)
			if !ok {
				t.Fatalf("openPresenceAgents(%s) returned ok=false", v.Name)
			}
			if !AgentsEqual(got, v.ExpectedAgents) {
				t.Fatalf("openPresenceAgents(%s) mismatch:\ngot:  %+v\nwant: %+v", v.Name, got, v.ExpectedAgents)
			}
		})
	}

	for _, v := range vecs.AgentsEnvelope.Invalid {
		t.Run("invalid/"+v.Name, func(t *testing.T) {
			got, ok := openPresenceAgents(
				PresenceBlob{CT: v.CT, Sig: v.Sig, Keys: v.Keys},
				v.RoomID,
				hostKey,
				recipSeed,
			)
			if ok || got != nil {
				t.Fatalf("openPresenceAgents(%s) (%s) = (%+v, %v), want (nil, false)", v.Name, v.Reason, got, ok)
			}
		})
	}
}

func TestOpenAgentsBlobPreconditionsAndHostKey(t *testing.T) {
	t.Parallel()
	vecs := loadEnvelopeVectorsFixture(t)
	recipSeed, err := hex.DecodeString(vecs.Identities.Recipient.Seed)
	if err != nil {
		t.Fatal(err)
	}
	hostKey := vecs.Identities.Host.SSHPub
	base := vecs.AgentsEnvelope.Valid[0]
	baseBlob := PresenceBlob{CT: base.CT, Sig: base.Sig, Keys: base.Keys}

	t.Run("empty_room", func(t *testing.T) {
		if got, ok := openPresenceAgents(baseBlob, "", hostKey, recipSeed); ok || got != nil {
			t.Fatalf("want fail closed, got (%+v, %v)", got, ok)
		}
	})
	t.Run("short_seed", func(t *testing.T) {
		if got, ok := openPresenceAgents(baseBlob, base.RoomID, hostKey, recipSeed[:31]); ok || got != nil {
			t.Fatalf("want fail closed, got (%+v, %v)", got, ok)
		}
	})
	t.Run("empty_ct", func(t *testing.T) {
		b := baseBlob
		b.CT = ""
		if got, ok := openPresenceAgents(b, base.RoomID, hostKey, recipSeed); ok || got != nil {
			t.Fatalf("want fail closed, got (%+v, %v)", got, ok)
		}
	})
	t.Run("empty_sig", func(t *testing.T) {
		b := baseBlob
		b.Sig = ""
		if got, ok := openPresenceAgents(b, base.RoomID, hostKey, recipSeed); ok || got != nil {
			t.Fatalf("want fail closed, got (%+v, %v)", got, ok)
		}
	})
	t.Run("two_keys", func(t *testing.T) {
		two := make(map[string]string, 2)
		for k, v := range base.Keys {
			two[k] = v
			two["SHA256:second"] = v
		}
		b := PresenceBlob{CT: base.CT, Sig: base.Sig, Keys: two}
		if got, ok := openPresenceAgents(b, base.RoomID, hostKey, recipSeed); ok || got != nil {
			t.Fatalf("want fail closed, got (%+v, %v)", got, ok)
		}
	})
	t.Run("host_key_with_comment_accepted", func(t *testing.T) {
		got, ok := openPresenceAgents(baseBlob, base.RoomID, "  "+hostKey+" workstation-a@host  ", recipSeed)
		if !ok || !AgentsEqual(got, base.ExpectedAgents) {
			t.Fatalf("host key with comment failed: (%+v, %v)", got, ok)
		}
	})
	t.Run("malformed_host_keys_rejected", func(t *testing.T) {
		badKeys := []string{
			"",
			"ssh-ed25519",
			"ssh-ed25519 not-base64!!",
			`no-pty ` + hostKey,
			"ssh-rsa " + strings.Fields(hostKey)[1],
			"ssh-ed25519 " + base64.StdEncoding.EncodeToString([]byte("short")),
		}
		for _, k := range badKeys {
			if got, ok := openPresenceAgents(baseBlob, base.RoomID, k, recipSeed); ok || got != nil {
				t.Fatalf("bad host key %q unexpectedly accepted: (%+v, %v)", k, got, ok)
			}
		}
	})
}

func TestOpenAgentsBlobPayloadValidation(t *testing.T) {
	t.Parallel()
	hostID, hostPriv := deriveHostIdentity(t, seqBytes(0x00, ed25519.SeedSize))
	recipSeed := seqBytes(0x20, ed25519.SeedSize)
	recipID, recipXPub := deriveRecipientIdentity(t, recipSeed)
	const roomID = "hazy-gecko-59"

	openRaw := func(plaintext []byte) ([]Agent, bool) {
		blob := sealRawAgentsPlaintext(t, hostPriv, recipID.Fingerprint, recipXPub, roomID, plaintext)
		return openPresenceAgents(blob, roomID, hostID.SSHPub, recipSeed)
	}
	openEntries := func(entries []map[string]any) ([]Agent, bool) {
		raw, err := json.Marshal(map[string]any{"agents": entries})
		if err != nil {
			t.Fatal(err)
		}
		return openRaw(raw)
	}

	t.Run("empty_agents_returns_non_nil_slice", func(t *testing.T) {
		got, ok := openRaw([]byte(`{"agents":[]}`))
		if !ok {
			t.Fatal("expected ok=true")
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("got %#v, want non-nil empty slice", got)
		}
		b, err := json.Marshal(got)
		if err != nil || string(b) != "[]" {
			t.Fatalf("json.Marshal(got) = %q, %v; want []", string(b), err)
		}
	})

	t.Run("invalid_outer_json_or_utf8_fails_closed", func(t *testing.T) {
		badPayloads := [][]byte{
			[]byte("not json at all"),
			[]byte("null"),
			[]byte("[]"),
			[]byte(`{}`),
			[]byte(`{"agents":null}`),
			[]byte(`{"agents":"nope"}`),
			[]byte(`{"agents":{}}`),
			{0xff, 0xfe, 0xfd}, // invalid UTF-8
		}
		for _, p := range badPayloads {
			if got, ok := openRaw(p); ok || got != nil {
				t.Fatalf("payload %q unexpectedly accepted: (%+v, %v)", string(p), got, ok)
			}
		}
	})

	t.Run("drops_invalid_entries_strips_control_bytes_truncates_utf8_caps_32", func(t *testing.T) {
		longUtf8 := strings.Repeat("€", 45) // 45 * 3 = 135 bytes -> truncates to 40 * 3 = 120 bytes
		entries := []map[string]any{
			{
				"tab":             "tab\x00-\x1f1\x7f\u0085",
				"title":           "\x07" + longUtf8,
				"workspace":       "ws\n1",
				"workspace_label": "lbl\t1",
				"state":           "working",
				"since":           "2026-12-04T12:00:00Z",
			},
			{"tab": "", "title": "no-tab", "state": "working"},
			{"tab": "bad-state", "state": "exploding"},
			{"tab": "bad-since", "state": "idle", "since": "yesterday"},
		}
		for i := range 35 {
			entries = append(entries, map[string]any{
				"tab":   "extra-" + string(rune('a'+i%26)),
				"title": "t",
				"state": "idle",
			})
		}

		got, ok := openEntries(entries)
		if !ok {
			t.Fatal("expected ok=true")
		}
		if len(got) != MaxAgentsPerNode {
			t.Fatalf("len(got) = %d, want %d", len(got), MaxAgentsPerNode)
		}
		first := got[0]
		if first.Tab != "tab-1" {
			t.Fatalf("first.Tab = %q, want tab-1", first.Tab)
		}
		if len(first.Title) > MaxAgentFieldBytes || !utf8.ValidString(first.Title) {
			t.Fatalf("first.Title invalid/oversized: len=%d valid=%v", len(first.Title), utf8.ValidString(first.Title))
		}
		if first.Title != strings.Repeat("€", 40) {
			t.Fatalf("first.Title = %q, want 40 euros", first.Title)
		}
		if first.Workspace != "ws1" || first.WorkspaceLabel != "lbl1" {
			t.Fatalf("workspace=%q label=%q", first.Workspace, first.WorkspaceLabel)
		}
		if first.State != "working" || first.Kind != "" {
			t.Fatalf("state=%q kind=%q", first.State, first.Kind)
		}
	})

	t.Run("since_validation_matches_rfc3339_bounds", func(t *testing.T) {
		validSince := []string{
			"2026-12-04T12:00:00Z",
			"2026-12-04T12:00:00.123456789Z",
			"2026-12-04T12:00:00+07:00",
			"2026-12-04T12:00:00-00:00",
			"2024-02-29T12:00:00Z",
		}
		for _, s := range validSince {
			got, ok := openEntries([]map[string]any{{"tab": "p1", "state": "idle", "since": s}})
			if !ok || len(got) != 1 || got[0].Since != s {
				t.Fatalf("valid since %q rejected: (%+v, %v)", s, got, ok)
			}
		}

		invalidSince := []string{
			"2026-02-31T12:00:00Z",
			"2026-13-45T25:61:61+99:99",
			"2026-00-00T00:00:00Z",
			"2026-12-04T12:00:60Z",
			"2026-12-04T12:00:00+99:99",
			"2026-12-04T12:00:00+24:00",
			"yesterday",
			"2026-12-04T12:00:00",
			"2026-12-04T12:00:00.Z",
			"2026-12-04t12:00:00z",
			"2026-12-04T12:00:00." + strings.Repeat("0", 500) + "Z",
		}
		for _, s := range invalidSince {
			got, ok := openEntries([]map[string]any{{"tab": "p1", "state": "idle", "since": s}})
			if !ok || len(got) != 0 {
				t.Fatalf("invalid since %q accepted: (%+v, %v)", s, got, ok)
			}
		}
	})

	t.Run("kind_validation", func(t *testing.T) {
		if got, ok := openEntries([]map[string]any{{"tab": "p1", "state": "working", "kind": "permission"}}); !ok || len(got) != 0 {
			t.Fatalf("non-empty kind on working accepted: (%+v, %v)", got, ok)
		}
		if got, ok := openEntries([]map[string]any{{"tab": "p1", "state": "blocked", "kind": "bogus"}}); !ok || len(got) != 0 {
			t.Fatalf("unknown kind on blocked accepted: (%+v, %v)", got, ok)
		}
		got, ok := openEntries([]map[string]any{{"tab": "p1", "state": "blocked", "kind": "auth"}})
		if !ok || len(got) != 1 || got[0].Kind != "auth" {
			t.Fatalf("valid kind on blocked failed: (%+v, %v)", got, ok)
		}
	})

	t.Run("rich_metadata_and_invalid_progress_or_prev_msg", func(t *testing.T) {
		got, ok := openEntries([]map[string]any{
			{
				"tab":             "t-1",
				"title":           "Antigravity",
				"app":             "antigravity\x07",
				"workspace":       "/home/dev/app",
				"workspace_label": "app",
				"cwd":             "  ~/Projects/app\x1b  ",
				"cwd_label":       "app\x1b",
				"state":           "working",
				"msg":             "  Investigating\nreconnect  ",
				"prev_msg":        true,
				"progress":        45,
				"since":           "2026-12-06T08:01:00Z",
			},
			{
				"tab":      "t-2",
				"title":    "Done tab",
				"app":      "claude",
				"state":    "done",
				"msg":      "",
				"prev_msg": true,
				"progress": 100,
				"since":    "2026-12-06T07:50:00Z",
			},
			{
				"tab":      "t-3",
				"title":    "Zero progress",
				"state":    "working",
				"progress": 0,
			},
			{"tab": "bad-high", "state": "working", "progress": 101},
			{"tab": "bad-neg", "state": "working", "progress": -1},
			{"tab": "bad-float", "state": "working", "progress": 50.5},
			{"tab": "bad-str", "state": "working", "progress": "50"},
			{"tab": "bad-bool", "state": "working", "progress": true},
			{"tab": "bad-prev", "state": "working", "prev_msg": "yes"},
		})
		if !ok || len(got) != 3 {
			t.Fatalf("got (%+v, %v), want 3 valid entries", got, ok)
		}
		if got[0].App != "antigravity" || got[0].Cwd != "~/Projects/app" || got[0].CwdLabel != "app" {
			t.Fatalf("got[0] metadata mismatch: %+v", got[0])
		}
		if got[0].Msg != "Investigatingreconnect" || !got[0].PrevMsg || got[0].Progress == nil || *got[0].Progress != 45 {
			t.Fatalf("got[0] status mismatch: %+v", got[0])
		}
		if got[1].Msg != "" || got[1].PrevMsg || got[1].Progress == nil || *got[1].Progress != 100 {
			t.Fatalf("got[1] mismatch: %+v", got[1])
		}
		if got[2].Progress == nil || *got[2].Progress != 0 {
			t.Fatalf("got[2] progress mismatch: %+v", got[2])
		}
	})

	t.Run("non_object_entries_dropped", func(t *testing.T) {
		got, ok := openRaw([]byte(`{"agents":[null, 123, "str", [], {"tab":"ok","state":"idle"}]}`))
		if !ok || len(got) != 1 || got[0].Tab != "ok" {
			t.Fatalf("got (%+v, %v), want 1 valid entry", got, ok)
		}
	})

	t.Run("multiline_snippet_preserved_and_bounded", func(t *testing.T) {
		got, ok := openEntries([]map[string]any{
			{
				"tab":     "t1",
				"state":   "blocked",
				"kind":    "permission",
				"snippet": "drop0\r\n  line1\x00  \n\tline2\x7f\nline3\nline4\nline5\n",
			},
			{
				"tab":     "t2",
				"state":   "done",
				"snippet": 12345,
			},
		})
		if !ok || len(got) != 2 {
			t.Fatalf("got (%+v, %v), want 2 entries", got, ok)
		}
		if want := "line1\nline2\nline3\nline4\nline5"; got[0].Snippet != want {
			t.Fatalf("got[0].Snippet = %q, want %q", got[0].Snippet, want)
		}
		if got[1].Snippet != "" {
			t.Fatalf("non-string snippet = %q, want empty", got[1].Snippet)
		}
	})
}

func TestBehaviorVectorsFixtureProtoConsistency(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../testdata/envelopes/behavior_vectors.json")
	if err != nil {
		t.Fatalf("read behavior_vectors.json: %v", err)
	}
	var doc struct {
		Version           int `json:"version"`
		AlertPresentation []struct {
			Name    string `json:"name"`
			Agent   Agent  `json:"agent"`
			Snippet string `json:"snippet"`
		} `json:"alert_presentation"`
		LiveSummary []struct {
			Name            string `json:"name"`
			Working         int    `json:"working"`
			Blocked         int    `json:"blocked"`
			Error           int    `json:"error"`
			Done            int    `json:"done"`
			ExpectedOngoing bool   `json:"expected_ongoing"`
		} `json:"live_summary"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal behavior_vectors.json: %v", err)
	}
	if doc.Version != 1 {
		t.Fatalf("behavior_vectors version = %d, want 1", doc.Version)
	}
	for _, tc := range doc.AlertPresentation {
		if !ValidAgentState(tc.Agent.State) {
			t.Errorf("alert_presentation/%s: invalid state %q", tc.Name, tc.Agent.State)
		}
		if !ValidAgentSince(tc.Agent.Since) {
			t.Errorf("alert_presentation/%s: invalid since %q", tc.Name, tc.Agent.Since)
		}
		// Ensure CleanAlertSnippet succeeds without panicking and preserves bounds.
		cleaned := CleanAlertSnippet(tc.Snippet, MaxAlertSnippetLines, MaxAlertSnippetBytes)
		if len(cleaned) > MaxAlertSnippetBytes {
			t.Errorf("alert_presentation/%s: cleaned snippet exceeds %d bytes", tc.Name, MaxAlertSnippetBytes)
		}
	}
	for _, tc := range doc.LiveSummary {
		clamp := func(v int) uint8 {
			if v <= 0 {
				return 0
			}
			return uint8(v)
		}
		counters := PresenceCounters{
			"working": clamp(tc.Working),
			"blocked": clamp(tc.Blocked),
			"error":   clamp(tc.Error),
			"done":    clamp(tc.Done),
		}
		active := int(counters["working"]) + int(counters["blocked"]) + int(counters["error"])
		if gotOngoing := active > 0; gotOngoing != tc.ExpectedOngoing {
			t.Errorf("live_summary/%s: active>0 = %v, want %v", tc.Name, gotOngoing, tc.ExpectedOngoing)
		}
	}

	// Verify ssh.MarshalAuthorizedKey round-trip matches link.ParseEd25519HostKey.
	_, hostPriv := deriveHostIdentity(t, seqBytes(0x01, ed25519.SeedSize))
	pub := hostPriv.Public().(ed25519.PublicKey)
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := link.ParseEd25519HostKey(string(ssh.MarshalAuthorizedKey(sshPub)))
	if err != nil || !bytes.Equal(parsed, pub) {
		t.Fatalf("link.ParseEd25519HostKey round-trip failed: err=%v", err)
	}
}


func openPresenceAgents(blob PresenceBlob, roomID, hostKey string, recipientSeed []byte) ([]Agent, bool) {
	plain, ok := OpenPresenceBlob(blob, roomID, hostKey, recipientSeed)
	if !ok {
		return nil, false
	}
	return ParseAgentsPayload(plain)
}
