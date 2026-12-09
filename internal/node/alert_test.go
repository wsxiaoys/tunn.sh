package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

// openTestAlert verifies env's host signature and opens it using the
// recipient's unclamped SHA512(seed)[0:32] X25519 scalar, HKDF-SHA256, and
// ChaCha20-Poly1305.
func openTestAlert(t *testing.T, env *proto.AlertEnvelope, hostPub ed25519.PublicKey, roomID string, recipPriv ed25519.PrivateKey, recipFP string) proto.AlertPayload {
	t.Helper()
	if env == nil {
		t.Fatal("alert envelope is nil")
	}
	if !proto.AlertEnvelopeWithinCap(env) {
		t.Fatalf("AlertEnvelopeWithinCap returned false for %+v", env)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(env.Sig)
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	sigMsg := []byte("tunn-alert-v1:" + roomID + ":" + env.ID + ":" + env.CT)
	if !ed25519.Verify(hostPub, sigMsg, sigBytes) {
		t.Fatal("signature verification failed over tunn-alert-v1:roomID:id:ct")
	}

	wrappedB64, ok := env.Keys[recipFP]
	if !ok {
		t.Fatalf("env.Keys missing recipient %q (have %v)", recipFP, env.Keys)
	}
	if len(wrappedB64) != 124 {
		t.Fatalf("wrapped key base64 length = %d, want 124", len(wrappedB64))
	}
	wrapped, err := base64.StdEncoding.DecodeString(wrappedB64)
	if err != nil {
		t.Fatalf("decode wrapped key: %v", err)
	}
	if len(wrapped) != 92 {
		t.Fatalf("wrapped key length = %d, want 92", len(wrapped))
	}
	ephPub := wrapped[:32]
	wrapNonce := wrapped[32 : 32+chacha20poly1305.NonceSize]
	wrapCT := wrapped[32+chacha20poly1305.NonceSize:]

	// Recipient X25519 private scalar = SHA512(seed)[0:32], fed UNCLAMPED.
	h := sha512.Sum512(recipPriv.Seed())
	recipXPrivUnclamped := h[:32]
	recipXPub, err := curve25519.X25519(recipXPrivUnclamped, curve25519.Basepoint)
	if err != nil {
		t.Fatalf("curve25519.X25519(unclamped, Basepoint): %v", err)
	}
	shared, err := curve25519.X25519(recipXPrivUnclamped, ephPub)
	if err != nil {
		t.Fatalf("curve25519.X25519(unclamped, ephPub): %v", err)
	}

	salt := make([]byte, 0, 64)
	salt = append(salt, ephPub...)
	salt = append(salt, recipXPub...)
	wrapKey := make([]byte, chacha20poly1305.KeySize)
	if _, err := io.ReadFull(hkdf.New(sha256.New, shared, salt, []byte("tunn-alert-dek-v1")), wrapKey); err != nil {
		t.Fatalf("hkdf: %v", err)
	}
	wrapAEAD, err := chacha20poly1305.New(wrapKey)
	if err != nil {
		t.Fatalf("chacha20poly1305.New(wrapKey): %v", err)
	}
	dek, err := wrapAEAD.Open(nil, wrapNonce, wrapCT, nil)
	if err != nil {
		t.Fatalf("unwrap DEK: %v", err)
	}

	ctBytes, err := base64.StdEncoding.DecodeString(env.CT)
	if err != nil || len(ctBytes) < chacha20poly1305.NonceSize+chacha20poly1305.Overhead {
		t.Fatalf("decode ct: %v (len %d)", err, len(ctBytes))
	}
	payloadAEAD, err := chacha20poly1305.New(dek)
	if err != nil {
		t.Fatalf("chacha20poly1305.New(dek): %v", err)
	}
	aad := []byte("tunn-alert-v1:" + roomID + ":" + env.ID)
	plain, err := payloadAEAD.Open(nil, ctBytes[:chacha20poly1305.NonceSize], ctBytes[chacha20poly1305.NonceSize:], aad)
	if err != nil {
		t.Fatalf("open ct: %v", err)
	}
	var payload proto.AlertPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		t.Fatalf("unmarshal payload %q: %v", string(plain), err)
	}
	return payload
}

func TestSealAlertEnvelopeRoundTripAndTamper(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	const (
		roomID   = "hazy-gecko-59"
		nodeName = "mac-studio"
	)

	// Degenerate Ed25519 key (y = 1) must be skipped without panicking.
	lowOrder := make(ed25519.PublicKey, ed25519.PublicKeySize)
	lowOrder[0] = 1

	agent := proto.Agent{
		Tab:            "pane-1",
		Title:          "fix\x1b[31m bug",
		App:            "claude",
		Workspace:      "ws-1",
		WorkspaceLabel: "api",
		State:          "blocked",
		Kind:           "permission",
		Msg:            "Allow\n push?",
		Since:          "2026-12-04T12:00:00Z",
	}

	env, ok, err := sealAlertEnvelope(agent, "❯ 1. Yes\n2. No", hostPriv, roomID, nodeName, map[string]ed25519.PublicKey{
		recipFP:      recipPub,
		"SHA256:bad": lowOrder,
	})
	if err != nil || !ok || env == nil {
		t.Fatalf("sealAlertEnvelope = (%+v, %v, %v), want non-nil, true, nil", env, ok, err)
	}
	if len(env.Keys) != 1 {
		t.Fatalf("len(env.Keys) = %d, want 1 (degenerate key skipped)", len(env.Keys))
	}

	wantID := proto.AlertID(roomID, nodeName, agent.Tab, agent.State, agent.Since)
	if env.ID != wantID {
		t.Fatalf("env.ID = %q, want %q", env.ID, wantID)
	}

	got := openTestAlert(t, env, hostPub, roomID, recipPriv, recipFP)
	if got.V != proto.AlertPayloadVersion {
		t.Fatalf("payload.V = %d, want %d", got.V, proto.AlertPayloadVersion)
	}
	if got.Agent.Tab != "pane-1" || got.Agent.Title != "fix[31m bug" ||
		got.Agent.State != "blocked" || got.Agent.Kind != "permission" ||
		got.Agent.Msg != "Allow push?" || got.Agent.Since != "2026-12-04T12:00:00Z" ||
		got.Snippet != "❯ 1. Yes\n2. No" {
		t.Fatalf("recovered payload = %+v", got)
	}

	// Tamper ct -> Ed25519 signature verification must fail.
	ctBytes, err := base64.StdEncoding.DecodeString(env.CT)
	if err != nil {
		t.Fatalf("decode ct: %v", err)
	}
	ctBytes[len(ctBytes)-1] ^= 0xff
	tamperedCT := base64.StdEncoding.EncodeToString(ctBytes)
	sigBytes, err := base64.StdEncoding.DecodeString(env.Sig)
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	if ed25519.Verify(hostPub, []byte("tunn-alert-v1:"+roomID+":"+env.ID+":"+tamperedCT), sigBytes) {
		t.Fatal("ed25519.Verify unexpectedly succeeded over tampered ct")
	}

	// Invalid agent state must be dropped with ok=false, err=nil.
	if badEnv, ok, err := sealAlertEnvelope(proto.Agent{Tab: "p1", State: "bogus"}, "", hostPriv, roomID, nodeName, map[string]ed25519.PublicKey{recipFP: recipPub}); err != nil || ok || badEnv != nil {
		t.Fatalf("invalid agent was not dropped: (%+v, %v, %v)", badEnv, ok, err)
	}
}

func TestSealAlertEnvelopeMatchesGoldenVectors(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "envelopes", "vectors.json"))
	if err != nil {
		t.Fatalf("read golden vectors: %v", err)
	}
	var doc struct {
		Identities struct {
			Host struct {
				Seed string `json:"seed"`
			} `json:"host"`
			Recipient struct {
				Seed        string `json:"seed"`
				Fingerprint string `json:"fingerprint"`
			} `json:"recipient"`
		} `json:"identities"`
		AlertEnvelope struct {
			Valid []struct {
				Name          string            `json:"name"`
				RoomID        string            `json:"room_id"`
				NodeName      string            `json:"node_name"`
				ID            string            `json:"id"`
				Plaintext     string            `json:"plaintext"`
				DEK           string            `json:"dek"`
				Nonce         string            `json:"nonce"`
				EphSeed       string            `json:"eph_seed"`
				WrapNonce     string            `json:"wrap_nonce"`
				CT            string            `json:"ct"`
				Sig           string            `json:"sig"`
				Keys          map[string]string `json:"keys"`
				ExpectedAgent proto.Agent       `json:"expected_agent"`
			} `json:"valid"`
		} `json:"alert_envelope"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal golden vectors: %v", err)
	}

	mustHex := func(s string) []byte {
		t.Helper()
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatalf("decode hex %q: %v", s, err)
		}
		return b
	}

	hostPriv := ed25519.NewKeyFromSeed(mustHex(doc.Identities.Host.Seed))
	recipPriv := ed25519.NewKeyFromSeed(mustHex(doc.Identities.Recipient.Seed))
	recipPub := recipPriv.Public().(ed25519.PublicKey)
	sshPub, err := ssh.NewPublicKey(recipPub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	fp := ssh.FingerprintSHA256(sshPub)
	if fp != doc.Identities.Recipient.Fingerprint {
		t.Fatalf("recipient fp = %q, want %q", fp, doc.Identities.Recipient.Fingerprint)
	}

	if len(doc.AlertEnvelope.Valid) == 0 {
		t.Fatal("no alert_envelope.valid vectors found")
	}
	for _, vec := range doc.AlertEnvelope.Valid {
		t.Run(vec.Name, func(t *testing.T) {
			var payload proto.AlertPayload
			if err := json.Unmarshal([]byte(vec.Plaintext), &payload); err != nil {
				t.Fatalf("unmarshal golden plaintext: %v", err)
			}

			var rngBuf bytes.Buffer
			rngBuf.Write(mustHex(vec.DEK))
			rngBuf.Write(mustHex(vec.Nonce))
			rngBuf.Write(mustHex(vec.EphSeed))
			rngBuf.Write(mustHex(vec.WrapNonce))

			env, ok, err := sealAlertEnvelopeWithRand(
				payload.Agent,
				payload.Snippet,
				hostPriv,
				vec.RoomID,
				vec.NodeName,
				map[string]ed25519.PublicKey{fp: recipPub},
				&rngBuf,
			)
			if err != nil || !ok || env == nil {
				t.Fatalf("sealAlertEnvelopeWithRand = (%+v, %v, %v)", env, ok, err)
			}
			if env.ID != vec.ID {
				t.Fatalf("id mismatch:\ngot:  %s\nwant: %s", env.ID, vec.ID)
			}
			if env.CT != vec.CT {
				t.Fatalf("ct mismatch:\ngot:  %s\nwant: %s", env.CT, vec.CT)
			}
			if env.Sig != vec.Sig {
				t.Fatalf("sig mismatch:\ngot:  %s\nwant: %s", env.Sig, vec.Sig)
			}
			if env.Keys[fp] != vec.Keys[fp] {
				t.Fatalf("keys[%s] mismatch:\ngot:  %s\nwant: %s", fp, env.Keys[fp], vec.Keys[fp])
			}
		})
	}
}

func TestCollectAlertsColdStartAndTransition(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	obs := newAgentObserver("herdr", hostPriv, io.Discard)

	// Cold start: first snapshot seeds seenAlerts and emits nothing even when
	// a tab is already blocked.
	baseline := []proto.Agent{
		{Tab: "p1", State: "working", Since: "2026-12-04T12:00:00Z"},
		{Tab: "p-existing", State: "blocked", Kind: "permission", Since: "2026-12-04T11:55:00Z"},
	}
	if got := obs.collectAlerts(baseline); got != nil {
		t.Fatalf("cold-start collectAlerts = %+v, want nil", got)
	}

	// p1 transitions to blocked; p-existing stays on its baseline tuple.
	next := []proto.Agent{
		{Tab: "p1", State: "blocked", Kind: "permission", Since: "2026-12-04T12:01:00Z"},
		{Tab: "p-existing", State: "blocked", Kind: "permission", Since: "2026-12-04T11:55:00Z"},
		{Tab: "p-done", State: "done", Since: "2026-12-04T12:01:00Z"},
		{Tab: "p-nosince", State: "error", Since: ""},
	}
	got := obs.collectAlerts(next)
	if len(got) != 1 || got[0].Tab != "p1" || got[0].State != "blocked" || got[0].Since != "2026-12-04T12:01:00Z" {
		t.Fatalf("transition collectAlerts = %+v, want [p1 blocked]", got)
	}

	// Repeating the same tuple emits nothing.
	if dup := obs.collectAlerts(next); dup != nil {
		t.Fatalf("duplicate collectAlerts = %+v, want nil", dup)
	}
}

func TestCollectAlertsReconnectDoesNotRebaseline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu      sync.Mutex
		current = []Tab{
			{ID: "p1", Title: "work", Status: &AgentStatus{State: "working", Since: "2026-12-04T12:00:00Z"}},
			{ID: "p-base", Title: "old-blocked", Status: &AgentStatus{State: "blocked", Kind: "permission", Since: "2026-12-04T11:50:00Z"}},
		}
	)

	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	const (
		roomID   = "reconnect-room-1"
		nodeName = "mac-studio"
	)

	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.captureSnippet = nil
	obs.setRoom(roomID, nodeName)
	obs.setRecipients(map[string]ed25519.PublicKey{recipFP: recipPub})
	obs.interval = 20 * time.Millisecond
	obs.debounce = 30 * time.Millisecond
	obs.sample = func(context.Context) ([]Tab, error) {
		mu.Lock()
		defer mu.Unlock()
		cp := make([]Tab, len(current))
		copy(cp, current)
		return cp, nil
	}
	go obs.serve(ctx)

	// Connection 1: cold start seeds baseline (no TypeAlert emitted).
	c1a, c1b := net.Pipe()
	ctrl1 := proto.NewConn(c1a)
	srv1 := proto.NewConn(c1b)
	recv1 := make(chan proto.Msg, 8)
	go func() {
		for {
			m, err := srv1.Recv()
			if err != nil {
				return
			}
			recv1 <- m
		}
	}()

	obs.setControl(ctrl1)
	select {
	case m := <-recv1:
		if m.Type != proto.TypeAgents {
			t.Fatalf("conn1 first msg = %+v, want TypeAgents", m)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for conn1 initial TypeAgents")
	}
	select {
	case m := <-recv1:
		t.Fatalf("unexpected msg on conn1 cold start: %+v", m)
	case <-time.After(80 * time.Millisecond):
	}

	// Disconnect (drain control stream) and transition p1 to blocked while offline.
	obs.setControl(nil)
	_ = c1a.Close()
	_ = c1b.Close()

	mu.Lock()
	current = []Tab{
		{ID: "p1", Title: "work", Status: &AgentStatus{State: "blocked", Kind: "question", Since: "2026-12-04T12:02:00Z"}},
		{ID: "p-base", Title: "old-blocked", Status: &AgentStatus{State: "blocked", Kind: "permission", Since: "2026-12-04T11:50:00Z"}},
	}
	mu.Unlock()
	// Let a couple poll ticks (interval=20ms) elapse while disconnected to verify nothing is lost.
	time.Sleep(50 * time.Millisecond)

	// Connection 2: reconnect must NOT re-baseline; p1's offline transition
	// must be emitted once, while p-base stays deduplicated.
	c2a, c2b := net.Pipe()
	defer c2a.Close()
	defer c2b.Close()
	ctrl2 := proto.NewConn(c2a)
	srv2 := proto.NewConn(c2b)
	recv2 := make(chan proto.Msg, 8)
	go func() {
		for {
			m, err := srv2.Recv()
			if err != nil {
				return
			}
			recv2 <- m
		}
	}()

	obs.setControl(ctrl2)

	var gotAlert *proto.AlertEnvelope
	deadline := time.After(time.Second)
	for gotAlert == nil {
		select {
		case m := <-recv2:
			if m.Type == proto.TypeAlert {
				gotAlert = m.Alert
			}
		case <-deadline:
			t.Fatal("timed out waiting for TypeAlert after reconnect")
		}
	}
	payload := openTestAlert(t, gotAlert, hostPub, roomID, recipPriv, recipFP)
	if payload.Agent.Tab != "p1" || payload.Agent.State != "blocked" || payload.Agent.Since != "2026-12-04T12:02:00Z" {
		t.Fatalf("reconnect alert payload = %+v, want p1 blocked at 12:02:00Z", payload)
	}

	// No second TypeAlert (neither duplicate p1 nor baseline p-base).
	select {
	case m := <-recv2:
		if m.Type == proto.TypeAlert {
			t.Fatalf("unexpected second TypeAlert after reconnect: %+v", m.Alert)
		}
	case <-time.After(100 * time.Millisecond):
	}
}

func TestCollectAlertsLeaveAlertableClearsMarker(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	obs := newAgentObserver("herdr", hostPriv, io.Discard)

	// Seed empty baseline.
	if got := obs.collectAlerts(nil); got != nil {
		t.Fatalf("baseline = %+v, want nil", got)
	}

	// blocked(T1) -> emit.
	a1 := proto.Agent{Tab: "p1", State: "blocked", Kind: "permission", Since: "2026-12-04T12:00:00Z"}
	if got := obs.collectAlerts([]proto.Agent{a1}); len(got) != 1 || got[0].Since != a1.Since {
		t.Fatalf("first blocked = %+v, want [p1@T1]", got)
	}

	// working -> nil, and clears p1's marker.
	if got := obs.collectAlerts([]proto.Agent{{Tab: "p1", State: "working", Since: "2026-12-04T12:01:00Z"}}); got != nil {
		t.Fatalf("working = %+v, want nil", got)
	}

	// blocked(T2) -> emit again.
	a2 := proto.Agent{Tab: "p1", State: "blocked", Kind: "question", Since: "2026-12-04T12:02:00Z"}
	if got := obs.collectAlerts([]proto.Agent{a2}); len(got) != 1 || got[0].Since != a2.Since {
		t.Fatalf("second blocked = %+v, want [p1@T2]", got)
	}

	// Tab disappears -> nil and clears marker; reappearing with same tuple re-emits.
	if got := obs.collectAlerts(nil); got != nil {
		t.Fatalf("absent = %+v, want nil", got)
	}
	if got := obs.collectAlerts([]proto.Agent{a2}); len(got) != 1 || got[0].Tab != "p1" {
		t.Fatalf("reappeared blocked = %+v, want [p1@T2]", got)
	}
}

func TestAgentObserverEmitsAlertOverPipe(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu      sync.Mutex
		current = []Tab{
			{ID: "p1", Title: "claude-tab", App: "claude", Status: &AgentStatus{State: "working", Since: "2026-12-04T12:00:00Z"}},
		}
	)

	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	const (
		roomID   = "pipe-alert-room"
		nodeName = "dev-box"
	)

	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.captureSnippet = nil
	obs.setRoom(roomID, nodeName)
	obs.setRecipients(map[string]ed25519.PublicKey{recipFP: recipPub})
	obs.interval = 20 * time.Millisecond
	obs.debounce = 40 * time.Millisecond
	obs.sample = func(context.Context) ([]Tab, error) {
		mu.Lock()
		defer mu.Unlock()
		cp := make([]Tab, len(current))
		copy(cp, current)
		return cp, nil
	}
	go obs.serve(ctx)

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	clientCtrl := proto.NewConn(c1)
	serverCtrl := proto.NewConn(c2)

	received := make(chan proto.Msg, 8)
	go func() {
		for {
			m, err := serverCtrl.Recv()
			if err != nil {
				return
			}
			received <- m
		}
	}()

	// Initial connect: TypeAgents arrives, no TypeAlert.
	obs.setControl(clientCtrl)
	select {
	case m := <-received:
		if m.Type != proto.TypeAgents || m.Seq != 1 {
			t.Fatalf("initial msg = %+v, want TypeAgents seq=1", m)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial TypeAgents")
	}

	// Transition p1 to blocked -> TypeAlert reaches peer over the pipe.
	mu.Lock()
	current = []Tab{
		{
			ID:     "p1",
			Title:  "claude-tab",
			App:    "claude",
			Status: &AgentStatus{State: "blocked", Kind: "permission", Msg: "Run tests?", Since: "2026-12-04T12:01:00Z"},
		},
	}
	mu.Unlock()

	var (
		gotAlert  *proto.AlertEnvelope
		gotAgents bool
	)
	deadline := time.After(time.Second)
	for gotAlert == nil || !gotAgents {
		select {
		case m := <-received:
			switch m.Type {
			case proto.TypeAlert:
				if gotAlert != nil {
					t.Fatalf("unexpected duplicate TypeAlert: %+v", m.Alert)
				}
				gotAlert = m.Alert
			case proto.TypeAgents:
				gotAgents = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for TypeAlert (gotAlert=%v, gotAgents=%v)", gotAlert != nil, gotAgents)
		}
	}

	wantID := proto.AlertID(roomID, nodeName, "p1", "blocked", "2026-12-04T12:01:00Z")
	if gotAlert.ID != wantID {
		t.Fatalf("alert.ID = %q, want %q", gotAlert.ID, wantID)
	}
	payload := openTestAlert(t, gotAlert, hostPub, roomID, recipPriv, recipFP)
	if payload.V != proto.AlertPayloadVersion ||
		payload.Agent.Tab != "p1" ||
		payload.Agent.State != "blocked" ||
		payload.Agent.Kind != "permission" ||
		payload.Agent.Msg != "Run tests?" ||
		payload.Agent.Since != "2026-12-04T12:01:00Z" {
		t.Fatalf("opened pipe alert payload = %+v", payload)
	}
}

func TestCollectAlertsCoalescingOrderAndCap(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	obs := newAgentObserver("herdr", hostPriv, io.Discard)

	// Seed empty baseline.
	if got := obs.collectAlerts(nil); got != nil {
		t.Fatalf("baseline = %+v, want nil", got)
	}

	// 5 candidates (exceeding maxAlertsPerTick = 3): 2 errors + 3 blocked in
	// scrambled order. Must emit at most 3: blocked oldest-first before error.
	snap := []proto.Agent{
		{Tab: "err-old", State: "error", Since: "2026-12-04T12:00:00Z"},
		{Tab: "blk-mid", State: "blocked", Kind: "question", Since: "2026-12-04T12:02:00Z"},
		{Tab: "err-new", State: "error", Since: "2026-12-04T12:05:00Z"},
		{Tab: "blk-oldest", State: "blocked", Kind: "permission", Since: "2026-12-04T12:01:00Z"},
		{Tab: "blk-newest", State: "blocked", Kind: "auth", Since: "2026-12-04T12:03:00Z"},
	}

	first := obs.collectAlerts(snap)
	if len(first) != maxAlertsPerTick {
		t.Fatalf("len(first) = %d, want %d: %+v", len(first), maxAlertsPerTick, first)
	}
	wantFirst := []string{"blk-oldest", "blk-mid", "blk-newest"}
	for i, wantTab := range wantFirst {
		if first[i].Tab != wantTab || first[i].State != "blocked" {
			t.Fatalf("first[%d] = (%s, %s), want (%s, blocked)", i, first[i].Tab, first[i].State, wantTab)
		}
	}

	// Next tick with the same snapshot emits the remaining 2 errors (newest first).
	second := obs.collectAlerts(snap)
	if len(second) != 2 || second[0].Tab != "err-new" || second[1].Tab != "err-old" {
		t.Fatalf("second = %+v, want [err-new, err-old]", second)
	}

	// Third tick emits nothing.
	if third := obs.collectAlerts(snap); third != nil {
		t.Fatalf("third = %+v, want nil", third)
	}
}

func TestSendAlertsRollsBackOnFailureAndReconnect(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	const (
		roomID   = "rollback-room"
		nodeName = "mac-studio"
	)

	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.captureSnippet = nil
	obs.setRoom(roomID, nodeName)
	obs.setRecipients(map[string]ed25519.PublicKey{recipFP: recipPub})

	// Seed empty baseline.
	if got := obs.collectAlerts(nil); got != nil {
		t.Fatalf("baseline = %+v, want nil", got)
	}

	snap := []proto.Agent{
		{Tab: "p1", State: "blocked", Kind: "permission", Since: "2026-12-04T12:01:00Z"},
		{Tab: "p2", State: "blocked", Kind: "question", Since: "2026-12-04T12:02:00Z"},
	}

	// 1. No control stream (ctrl == nil): sendAlerts rolls back all markers.
	alerts := obs.collectAlerts(snap)
	if len(alerts) != 2 {
		t.Fatalf("collectAlerts before nil send = %+v, want 2 alerts", alerts)
	}
	obs.sendAlerts(t.Context(), alerts)

	// Next collectAlerts must still return both alerts.
	alerts = obs.collectAlerts(snap)
	if len(alerts) != 2 || alerts[0].Tab != "p1" || alerts[1].Tab != "p2" {
		t.Fatalf("collectAlerts after nil send = %+v, want [p1, p2]", alerts)
	}

	// 2. Closed pipe (Send fails immediately): sendAlerts rolls back all markers.
	deadA, deadB := net.Pipe()
	_ = deadB.Close()
	defer deadA.Close()
	obs.setControl(proto.NewConn(deadA))
	obs.sendAlerts(t.Context(), alerts)

	alerts = obs.collectAlerts(snap)
	if len(alerts) != 2 || alerts[0].Tab != "p1" || alerts[1].Tab != "p2" {
		t.Fatalf("collectAlerts after failed send = %+v, want [p1, p2]", alerts)
	}

	// 3. Partial failure: first alert succeeds, peer closes before second.
	// Marker for p1 must stay; marker for p2 must roll back.
	partA, partB := net.Pipe()
	defer partA.Close()
	partSrv := proto.NewConn(partB)
	firstMsg := make(chan proto.Msg, 1)
	go func() {
		m, err := partSrv.Recv()
		_ = partB.Close()
		if err == nil {
			firstMsg <- m
		}
	}()
	obs.setControl(proto.NewConn(partA))
	obs.sendAlerts(t.Context(), alerts)

	select {
	case m := <-firstMsg:
		if m.Type != proto.TypeAlert {
			t.Fatalf("partial first msg = %+v, want TypeAlert", m)
		}
		got := openTestAlert(t, m.Alert, hostPub, roomID, recipPriv, recipFP)
		if got.Agent.Tab != "p1" {
			t.Fatalf("partial first alert tab = %q, want p1", got.Agent.Tab)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first alert on partial pipe")
	}

	// Next collectAlerts must return only p2 (p1 stayed marked).
	alerts = obs.collectAlerts(snap)
	if len(alerts) != 1 || alerts[0].Tab != "p2" {
		t.Fatalf("collectAlerts after partial send = %+v, want [p2]", alerts)
	}

	// 4. Healthy reconnect: p2 is emitted once and its marker stays.
	okA, okB := net.Pipe()
	defer okA.Close()
	defer okB.Close()
	okSrv := proto.NewConn(okB)
	okMsg := make(chan proto.Msg, 2)
	go func() {
		for {
			m, err := okSrv.Recv()
			if err != nil {
				return
			}
			okMsg <- m
		}
	}()
	obs.setControl(proto.NewConn(okA))
	obs.sendAlerts(t.Context(), alerts)

	select {
	case m := <-okMsg:
		if m.Type != proto.TypeAlert {
			t.Fatalf("reconnect msg = %+v, want TypeAlert", m)
		}
		got := openTestAlert(t, m.Alert, hostPub, roomID, recipPriv, recipFP)
		if got.Agent.Tab != "p2" || got.Agent.Since != "2026-12-04T12:02:00Z" {
			t.Fatalf("reconnect alert payload = %+v, want p2@12:02:00Z", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for p2 alert on healthy reconnect")
	}

	// Marker stayed after successful send: identical snapshot emits nothing.
	if dup := obs.collectAlerts(snap); dup != nil {
		t.Fatalf("collectAlerts after healthy send = %+v, want nil", dup)
	}
}

func TestCollectAlertsSanitizedTabDedupAndPrune(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	obs := newAgentObserver("herdr", hostPriv, io.Discard)

	seedRawTab := "seed\x01-tab"
	ctrlRawTab := "pane\x01-1"
	longRawTab := strings.Repeat("a", proto.MaxAgentFieldBytes+20)
	longSanTab := strings.Repeat("a", proto.MaxAgentFieldBytes)

	// Cold start seeds using sanitized tab key.
	baseline := []proto.Agent{
		{Tab: seedRawTab, State: "blocked", Kind: "permission", Since: "2026-12-04T11:50:00Z"},
	}
	if got := obs.collectAlerts(baseline); got != nil {
		t.Fatalf("cold-start collectAlerts = %+v, want nil", got)
	}

	// Repeating the baseline raw tab must not emit; two new dirty-tab alerts emit once.
	snap := []proto.Agent{
		{Tab: seedRawTab, State: "blocked", Kind: "permission", Since: "2026-12-04T11:50:00Z"},
		{Tab: ctrlRawTab, State: "blocked", Kind: "permission", Since: "2026-12-04T12:01:00Z"},
		{Tab: longRawTab, State: "blocked", Kind: "question", Since: "2026-12-04T12:02:00Z"},
	}
	first := obs.collectAlerts(snap)
	if len(first) != 2 || first[0].Tab != "pane-1" || first[1].Tab != longSanTab {
		t.Fatalf("first collectAlerts = %+v, want [pane-1, 120x'a']", first)
	}

	// Identical snapshot on next tick must be deduplicated (no APNs storm).
	if dup := obs.collectAlerts(snap); dup != nil {
		t.Fatalf("duplicate collectAlerts = %+v, want nil", dup)
	}

	// Leaving alertable state must prune the sanitized markers.
	working := []proto.Agent{
		{Tab: seedRawTab, State: "working", Since: "2026-12-04T12:03:00Z"},
		{Tab: ctrlRawTab, State: "working", Since: "2026-12-04T12:03:00Z"},
		{Tab: longRawTab, State: "working", Since: "2026-12-04T12:03:00Z"},
	}
	if got := obs.collectAlerts(working); got != nil {
		t.Fatalf("working collectAlerts = %+v, want nil", got)
	}
	if len(obs.seenAlerts) != 0 {
		t.Fatalf("seenAlerts after leaving alertable state = %v, want empty", obs.seenAlerts)
	}

	// Re-entering alertable state with the same tuple re-emits (proves pruning worked).
	again := obs.collectAlerts([]proto.Agent{
		{Tab: ctrlRawTab, State: "blocked", Kind: "permission", Since: "2026-12-04T12:01:00Z"},
	})
	if len(again) != 1 || again[0].Tab != "pane-1" {
		t.Fatalf("re-entered collectAlerts = %+v, want [pane-1]", again)
	}
}

func TestCollectAlertsInvalidCandidateDoesNotDropSiblings(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	obs := newAgentObserver("herdr", hostPriv, io.Discard)

	// Cold start with one invalid and one valid baseline agent: valid is seeded, invalid skipped.
	baseline := []proto.Agent{
		{Tab: "seed-bad", State: "blocked", Kind: "bogus", Since: "2026-12-04T11:50:00Z"},
		{Tab: "seed-ok", State: "blocked", Kind: "permission", Since: "2026-12-04T11:50:00Z"},
	}
	if got := obs.collectAlerts(baseline); got != nil {
		t.Fatalf("baseline = %+v, want nil", got)
	}

	// Batch containing invalid candidates alongside valid ones must still emit the valid ones.
	snap := []proto.Agent{
		{Tab: "seed-ok", State: "blocked", Kind: "permission", Since: "2026-12-04T11:50:00Z"},
		{Tab: "bad-kind", State: "blocked", Kind: "bogus", Since: "2026-12-04T12:00:00Z"},
		{Tab: "bad-since", State: "error", Since: "not-a-timestamp"},
		{Tab: "good-err", State: "error", Since: "2026-12-04T12:02:00Z"},
		{Tab: "good-blk", State: "blocked", Kind: "permission", Since: "2026-12-04T12:01:00Z"},
	}
	got := obs.collectAlerts(snap)
	if len(got) != 2 || got[0].Tab != "good-blk" || got[1].Tab != "good-err" {
		t.Fatalf("collectAlerts with invalid siblings = %+v, want [good-blk, good-err]", got)
	}
}

func TestAgentObserverSnippetCaptureOnlyOnNewAlertsAndTimeoutFallback(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	const (
		roomID   = "snippet-room"
		nodeName = "workstation-a"
	)

	var (
		mu       sync.Mutex
		samples  int
		current  = []Tab{{ID: "p-seed", App: "claude", Status: &AgentStatus{State: "blocked", Kind: "permission", Since: "2026-12-04T12:00:00Z"}}}
		captured []string
		slowTab  = ""
	)

	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.captureSnippet = nil
	obs.setRoom(roomID, nodeName)
	obs.setRecipients(map[string]ed25519.PublicKey{recipFP: recipPub})
	obs.interval = 20 * time.Millisecond
	obs.debounce = 40 * time.Millisecond
	obs.captureTimeout = 40 * time.Millisecond
	obs.sample = func(context.Context) ([]Tab, error) {
		mu.Lock()
		defer mu.Unlock()
		samples++
		cp := make([]Tab, len(current))
		copy(cp, current)
		return cp, nil
	}
	obs.captureSnippet = func(cctx context.Context, tabID string) string {
		mu.Lock()
		captured = append(captured, tabID)
		isSlow := tabID == slowTab
		mu.Unlock()
		if isSlow {
			<-cctx.Done()
			return ""
		}
		return "Bash: git push origin main\n❯ 1. Yes\n2. No"
	}
	go obs.serve(ctx)

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	clientCtrl := proto.NewConn(c1)
	serverCtrl := proto.NewConn(c2)

	alertsCh := make(chan *proto.AlertEnvelope, 8)
	agentsCh := make(chan uint64, 8)
	go func() {
		for {
			m, err := serverCtrl.Recv()
			if err != nil {
				return
			}
			switch m.Type {
			case proto.TypeAlert:
				alertsCh <- m.Alert
			case proto.TypeAgents:
				agentsCh <- m.Seq
			}
		}
	}()

	// Initial connect seeds p-seed silently: capture must NOT run.
	obs.setControl(clientCtrl)
	select {
	case <-agentsCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial TypeAgents")
	}
	mu.Lock()
	baseSamples := samples
	mu.Unlock()
	eventually(t, time.Second, "steady polls after cold start", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return samples >= baseSamples+2
	})
	mu.Lock()
	if len(captured) != 0 {
		t.Fatalf("capture ran on cold-start/steady-state: %v", captured)
	}
	// Transition new tab p1 to blocked: capture runs once and seals snippet.
	current = []Tab{
		{ID: "p-seed", App: "claude", Status: &AgentStatus{State: "blocked", Kind: "permission", Since: "2026-12-04T12:00:00Z"}},
		{ID: "p1", App: "claude", Status: &AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow push?", Since: "2026-12-04T12:01:00Z"}},
	}
	mu.Unlock()

	select {
	case env := <-alertsCh:
		payload := openTestAlert(t, env, hostPub, roomID, recipPriv, recipFP)
		if payload.Agent.Tab != "p1" {
			t.Fatalf("alert tab = %q, want p1", payload.Agent.Tab)
		}
		wantSnippet := "Bash: git push origin main\n❯ 1. Yes\n2. No"
		if payload.Snippet != wantSnippet {
			t.Fatalf("snippet = %q, want %q", payload.Snippet, wantSnippet)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for p1 alert")
	}

	// Steady polls must not re-capture p1.
	mu.Lock()
	baseSamples = samples
	mu.Unlock()
	eventually(t, time.Second, "steady polls after p1 alert", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return samples >= baseSamples+2
	})
	mu.Lock()
	if len(captured) != 1 || captured[0] != "p1" {
		t.Fatalf("captured after steady polls = %v, want [p1]", captured)
	}
	// Transition p2 to error with slow capture: must time out at captureTimeout and still send alert with empty snippet.
	slowTab = "p2"
	current = append(current, Tab{
		ID:     "p2",
		App:    "codex",
		Status: &AgentStatus{State: "error", Msg: "build failed", Since: "2026-12-04T12:02:00Z"},
	})
	mu.Unlock()

	select {
	case env := <-alertsCh:
		payload := openTestAlert(t, env, hostPub, roomID, recipPriv, recipFP)
		if payload.Agent.Tab != "p2" || payload.Agent.State != "error" {
			t.Fatalf("p2 payload = %+v", payload)
		}
		if payload.Snippet != "" {
			t.Fatalf("timed-out capture produced snippet %q, want empty", payload.Snippet)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for p2 alert after capture timeout")
	}
}

func TestSendAlertsOversizedEnvelopeRetriesWithoutSnippet(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	const (
		roomID   = "cap-room"
		nodeName = "workstation-a"
	)

	agent := proto.Agent{
		Tab:   "p1",
		Title: "deploy",
		App:   "claude",
		State: "blocked",
		Kind:  "permission",
		Since: "2026-12-04T12:00:00Z",
	}
	bigSnippet := strings.Repeat("x", proto.MaxAlertSnippetBytes)

	// Build a recipient map sized so sealing WITH bigSnippet exceeds
	// MaxAlertEnvelopeBytes while sealing WITHOUT snippet stays within cap.
	recipients := map[string]ed25519.PublicKey{recipFP: recipPub}
	for i := 0; i < 100; i++ {
		pub, _, fp, _ := testEd25519Pair(t)
		recipients[fp] = pub
		_, okWith, errWith := sealAlertEnvelope(agent, bigSnippet, hostPriv, roomID, nodeName, recipients)
		_, okWithout, errWithout := sealAlertEnvelope(agent, "", hostPriv, roomID, nodeName, recipients)
		if errWith != nil && !okWith && errWithout == nil && okWithout {
			break
		}
	}
	if _, _, err := sealAlertEnvelope(agent, bigSnippet, hostPriv, roomID, nodeName, recipients); err == nil {
		t.Fatal("failed to construct recipient count that overflows only with snippet")
	}

	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.setRoom(roomID, nodeName)
	obs.setRecipients(recipients)
	obs.captureSnippet = func(context.Context, string) string { return bigSnippet }

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	obs.setControl(proto.NewConn(c1))

	gotCh := make(chan proto.Msg, 1)
	go func() {
		m, err := proto.NewConn(c2).Recv()
		if err == nil {
			gotCh <- m
		}
	}()

	obs.sendAlerts(t.Context(), []proto.Agent{agent})

	select {
	case m := <-gotCh:
		if m.Type != proto.TypeAlert {
			t.Fatalf("got msg type %q, want TypeAlert", m.Type)
		}
		payload := openTestAlert(t, m.Alert, hostPub, roomID, recipPriv, recipFP)
		if payload.Agent.Tab != "p1" {
			t.Fatalf("alert tab = %q, want p1", payload.Agent.Tab)
		}
		if payload.Snippet != "" {
			t.Fatalf("expected fallback empty snippet, got %q", payload.Snippet)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for fallback alert without snippet")
	}
}

func verifyTestDismiss(t *testing.T, d *proto.AlertDismiss, hostPub ed25519.PublicKey, roomID, wantID string) {
	t.Helper()
	if d == nil {
		t.Fatal("dismiss is nil")
	}
	if !proto.AlertDismissWithinCap(d) {
		t.Fatalf("AlertDismissWithinCap returned false for %+v", d)
	}
	if d.ID != wantID {
		t.Fatalf("dismiss.ID = %q, want %q", d.ID, wantID)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(d.Sig)
	if err != nil {
		t.Fatalf("decode dismiss sig: %v", err)
	}
	if !ed25519.Verify(hostPub, []byte("tunn-alert-dismiss-v1:"+roomID+":"+d.ID), sigBytes) {
		t.Fatal("dismiss signature verification failed")
	}
}

func TestSealAlertDismissRoundTripGoldenAndInvalid(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	const roomID = "dismiss-room-1"
	id := proto.AlertID(roomID, "workstation-a", "pane-1", "blocked", "2026-12-04T12:00:00Z")

	d, ok := sealAlertDismiss(id, hostPriv, roomID)
	if !ok || d == nil {
		t.Fatalf("sealAlertDismiss = (%+v, %v), want non-nil, true", d, ok)
	}
	verifyTestDismiss(t, d, hostPub, roomID, id)

	// Invalid inputs fail closed.
	if got, ok := sealAlertDismiss("", hostPriv, roomID); ok || got != nil {
		t.Fatalf("empty id: got (%+v, %v), want (nil, false)", got, ok)
	}
	if got, ok := sealAlertDismiss(strings.Repeat("a", proto.MaxAlertIDBytes+1), hostPriv, roomID); ok || got != nil {
		t.Fatalf("oversized id: got (%+v, %v), want (nil, false)", got, ok)
	}
	if got, ok := sealAlertDismiss(id, nil, roomID); ok || got != nil {
		t.Fatalf("nil hostPriv: got (%+v, %v), want (nil, false)", got, ok)
	}
	if got, ok := sealAlertDismiss(id, ed25519.PrivateKey{1, 2, 3}, roomID); ok || got != nil {
		t.Fatalf("short hostPriv: got (%+v, %v), want (nil, false)", got, ok)
	}

	// Golden vector verification.
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "envelopes", "vectors.json"))
	if err != nil {
		t.Fatalf("read golden vectors: %v", err)
	}
	var doc struct {
		Identities struct {
			Host struct {
				Seed string `json:"seed"`
			} `json:"host"`
		} `json:"identities"`
		AlertDismiss struct {
			Valid []struct {
				Name   string `json:"name"`
				RoomID string `json:"room_id"`
				ID     string `json:"id"`
				Sig    string `json:"sig"`
			} `json:"valid"`
		} `json:"alert_dismiss"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal golden vectors: %v", err)
	}
	seed, err := hex.DecodeString(doc.Identities.Host.Seed)
	if err != nil {
		t.Fatalf("decode host seed: %v", err)
	}
	goldenPriv := ed25519.NewKeyFromSeed(seed)
	if len(doc.AlertDismiss.Valid) == 0 {
		t.Fatal("no alert_dismiss.valid vectors found")
	}
	for _, vec := range doc.AlertDismiss.Valid {
		got, ok := sealAlertDismiss(vec.ID, goldenPriv, vec.RoomID)
		if !ok || got == nil {
			t.Fatalf("sealAlertDismiss(%s) failed", vec.Name)
		}
		if got.ID != vec.ID || got.Sig != vec.Sig {
			t.Fatalf("%s mismatch: got (%q, %q), want (%q, %q)", vec.Name, got.ID, got.Sig, vec.ID, vec.Sig)
		}
	}
}

func TestAlertDismissStartupSeededDoesNotEmitDismiss(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, _, recipFP, _ := testEd25519Pair(t)

	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.captureSnippet = nil
	obs.setRoom("room-seed", "workstation-a")
	obs.setRecipients(map[string]ed25519.PublicKey{recipFP: recipPub})

	// Seed already-blocked and already-error tabs on startup.
	if got := obs.collectAlerts([]proto.Agent{
		{Tab: "p-blk", State: "blocked", Kind: "permission", Since: "2026-12-04T11:50:00Z"},
		{Tab: "p-err", State: "error", Since: "2026-12-04T11:51:00Z"},
	}); got != nil {
		t.Fatalf("cold-start collectAlerts = %+v, want nil", got)
	}
	if len(obs.emittedAlerts) != 0 || len(obs.pendingDismisses) != 0 {
		t.Fatalf("cold-start populated emitted/pending: %+v / %+v", obs.emittedAlerts, obs.pendingDismisses)
	}

	// Both tabs resolve/close -> must NOT queue any dismiss.
	if got := obs.collectAlerts([]proto.Agent{
		{Tab: "p-blk", State: "working", Since: "2026-12-04T12:00:00Z"},
	}); got != nil {
		t.Fatalf("resolution collectAlerts = %+v, want nil", got)
	}
	if len(obs.pendingDismisses) != 0 {
		t.Fatalf("startup-seeded resolution queued dismisses: %+v", obs.pendingDismisses)
	}
}

func TestAlertDismissOnResolutionTransitionsAndReplacement(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, _, recipFP, _ := testEd25519Pair(t)
	const (
		roomID   = "room-transitions"
		nodeName = "workstation-a"
	)

	newWiredObs := func(t *testing.T) (*agentObserver, chan proto.Msg) {
		t.Helper()
		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		obs.captureSnippet = nil
		obs.setRoom(roomID, nodeName)
		obs.setRecipients(map[string]ed25519.PublicKey{recipFP: recipPub})
		c1, c2 := net.Pipe()
		t.Cleanup(func() {
			_ = c1.Close()
			_ = c2.Close()
		})
		obs.setControl(proto.NewConn(c1))
		msgs := make(chan proto.Msg, 16)
		go func() {
			srv := proto.NewConn(c2)
			for {
				m, err := srv.Recv()
				if err != nil {
					return
				}
				msgs <- m
			}
		}()
		obs.collectAlerts(nil) // seed empty baseline
		return obs, msgs
	}

	readMsg := func(t *testing.T, ch chan proto.Msg) proto.Msg {
		t.Helper()
		select {
		case m := <-ch:
			return m
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for control message")
			return proto.Msg{}
		}
	}

	// 1. blocked -> working / idle / done / closed; error -> working / idle / closed.
	for _, tc := range []struct {
		name      string
		initAgent proto.Agent
		nextSnap  []proto.Agent
	}{
		{
			name:      "blocked_to_working",
			initAgent: proto.Agent{Tab: "p1", State: "blocked", Kind: "permission", Since: "2026-12-04T12:00:00Z"},
			nextSnap:  []proto.Agent{{Tab: "p1", State: "working", Since: "2026-12-04T12:01:00Z"}},
		},
		{
			name:      "blocked_to_idle",
			initAgent: proto.Agent{Tab: "p1", State: "blocked", Kind: "question", Since: "2026-12-04T12:00:00Z"},
			nextSnap:  []proto.Agent{{Tab: "p1", State: "idle", Since: "2026-12-04T12:01:00Z"}},
		},
		{
			name:      "blocked_to_done",
			initAgent: proto.Agent{Tab: "p1", State: "blocked", Kind: "auth", Since: "2026-12-04T12:00:00Z"},
			nextSnap:  []proto.Agent{{Tab: "p1", State: "done", Since: "2026-12-04T12:01:00Z"}},
		},
		{
			name:      "blocked_to_closed",
			initAgent: proto.Agent{Tab: "p1", State: "blocked", Kind: "permission", Since: "2026-12-04T12:00:00Z"},
			nextSnap:  nil,
		},
		{
			name:      "error_to_working",
			initAgent: proto.Agent{Tab: "p2", State: "error", Since: "2026-12-04T12:00:00Z"},
			nextSnap:  []proto.Agent{{Tab: "p2", State: "working", Since: "2026-12-04T12:01:00Z"}},
		},
		{
			name:      "error_to_idle",
			initAgent: proto.Agent{Tab: "p2", State: "error", Since: "2026-12-04T12:00:00Z"},
			nextSnap:  []proto.Agent{{Tab: "p2", State: "idle", Since: "2026-12-04T12:01:00Z"}},
		},
		{
			name:      "error_to_closed",
			initAgent: proto.Agent{Tab: "p2", State: "error", Since: "2026-12-04T12:00:00Z"},
			nextSnap:  nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs, msgs := newWiredObs(t)

			alerts := obs.collectAlerts([]proto.Agent{tc.initAgent})
			obs.sendDismisses()
			obs.sendAlerts(t.Context(), alerts)

			m1 := readMsg(t, msgs)
			if m1.Type != proto.TypeAlert || m1.Alert == nil {
				t.Fatalf("first msg = %+v, want TypeAlert", m1)
			}
			alertID := m1.Alert.ID

			alerts = obs.collectAlerts(tc.nextSnap)
			obs.sendDismisses()
			obs.sendAlerts(t.Context(), alerts)

			m2 := readMsg(t, msgs)
			if m2.Type != proto.TypeAlertDismiss {
				t.Fatalf("second msg = %+v, want TypeAlertDismiss", m2)
			}
			verifyTestDismiss(t, m2.Dismiss, hostPub, roomID, alertID)

			// Repeating nextSnap must NOT emit a duplicate dismiss.
			alerts = obs.collectAlerts(tc.nextSnap)
			obs.sendDismisses()
			obs.sendAlerts(t.Context(), alerts)
			select {
			case extra := <-msgs:
				t.Fatalf("unexpected duplicate msg: %+v", extra)
			case <-time.After(30 * time.Millisecond):
			}
		})
	}

	// 2. Same tab blocked(T1) -> blocked(T2) -> error(T3): dismiss old ID before sending new ID.
	t.Run("same_tab_replacement", func(t *testing.T) {
		obs, msgs := newWiredObs(t)

		a1 := proto.Agent{Tab: "p1", State: "blocked", Kind: "permission", Since: "2026-12-04T12:00:00Z"}
		alerts := obs.collectAlerts([]proto.Agent{a1})
		obs.sendDismisses()
		obs.sendAlerts(t.Context(), alerts)
		m1 := readMsg(t, msgs)
		if m1.Type != proto.TypeAlert {
			t.Fatalf("msg1 = %+v, want TypeAlert", m1)
		}
		id1 := m1.Alert.ID

		a2 := proto.Agent{Tab: "p1", State: "blocked", Kind: "question", Since: "2026-12-04T12:05:00Z"}
		alerts = obs.collectAlerts([]proto.Agent{a2})
		obs.sendDismisses()
		obs.sendAlerts(t.Context(), alerts)
		d1 := readMsg(t, msgs)
		m2 := readMsg(t, msgs)
		if d1.Type != proto.TypeAlertDismiss {
			t.Fatalf("expected dismiss before new alert, got %+v", d1)
		}
		verifyTestDismiss(t, d1.Dismiss, hostPub, roomID, id1)
		if m2.Type != proto.TypeAlert || m2.Alert.ID == id1 {
			t.Fatalf("expected distinct new alert, got %+v (id1=%s)", m2, id1)
		}
		id2 := m2.Alert.ID

		a3 := proto.Agent{Tab: "p1", State: "error", Since: "2026-12-04T12:10:00Z"}
		alerts = obs.collectAlerts([]proto.Agent{a3})
		obs.sendDismisses()
		obs.sendAlerts(t.Context(), alerts)
		d2 := readMsg(t, msgs)
		m3 := readMsg(t, msgs)
		if d2.Type != proto.TypeAlertDismiss {
			t.Fatalf("expected dismiss for id2 before error alert, got %+v", d2)
		}
		verifyTestDismiss(t, d2.Dismiss, hostPub, roomID, id2)
		if m3.Type != proto.TypeAlert || m3.Alert.ID == id2 {
			t.Fatalf("expected distinct error alert, got %+v", m3)
		}
	})
}

func TestAlertDismissFailedSendAndRetryAndBurstCap(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, _, recipFP, _ := testEd25519Pair(t)
	const (
		roomID   = "room-retry"
		nodeName = "workstation-a"
	)

	// 1. Failed TypeAlert send does NOT record emittedAlerts -> no bogus dismiss on recovery.
	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.captureSnippet = nil
	obs.setRoom(roomID, nodeName)
	obs.setRecipients(map[string]ed25519.PublicKey{recipFP: recipPub})
	obs.collectAlerts(nil)

	deadA, deadB := net.Pipe()
	_ = deadB.Close()
	defer deadA.Close()
	obs.setControl(proto.NewConn(deadA))

	alerts := obs.collectAlerts([]proto.Agent{
		{Tab: "p1", State: "blocked", Kind: "permission", Since: "2026-12-04T12:00:00Z"},
	})
	obs.sendAlerts(t.Context(), alerts)
	if len(obs.emittedAlerts) != 0 {
		t.Fatalf("failed TypeAlert recorded emittedAlerts: %+v", obs.emittedAlerts)
	}
	// Tab recovers -> no dismiss queued.
	obs.collectAlerts([]proto.Agent{
		{Tab: "p1", State: "working", Since: "2026-12-04T12:01:00Z"},
	})
	if len(obs.pendingDismisses) != 0 {
		t.Fatalf("recovery after failed TypeAlert queued dismiss: %+v", obs.pendingDismisses)
	}

	// 2. Failed TypeAlertDismiss retains pendingDismisses and delivers on reconnect.
	c1, c2 := net.Pipe()
	obs.setControl(proto.NewConn(c1))
	got1 := make(chan proto.Msg, 4)
	go func() {
		srv := proto.NewConn(c2)
		for {
			m, err := srv.Recv()
			if err != nil {
				return
			}
			got1 <- m
		}
	}()
	alerts = obs.collectAlerts([]proto.Agent{
		{Tab: "p1", State: "blocked", Kind: "permission", Since: "2026-12-04T12:02:00Z"},
	})
	obs.sendAlerts(t.Context(), alerts)
	mAlert := <-got1
	alertID := mAlert.Alert.ID
	_ = c1.Close()
	_ = c2.Close()

	// Resolve while pipe is broken -> sendDismisses fails and retains entry.
	obs.collectAlerts([]proto.Agent{
		{Tab: "p1", State: "working", Since: "2026-12-04T12:03:00Z"},
	})
	obs.sendDismisses()
	if len(obs.pendingDismisses) != 1 || obs.pendingDismisses[0].id != alertID {
		t.Fatalf("pendingDismisses after failed send = %+v, want [%s]", obs.pendingDismisses, alertID)
	}

	// Reconnect on healthy pipe -> dismiss is delivered.
	ok1, ok2 := net.Pipe()
	defer ok1.Close()
	defer ok2.Close()
	obs.setControl(proto.NewConn(ok1))
	got2 := make(chan proto.Msg, 16)
	go func() {
		srv := proto.NewConn(ok2)
		for {
			m, err := srv.Recv()
			if err != nil {
				return
			}
			got2 <- m
		}
	}()
	obs.sendDismisses()
	select {
	case m := <-got2:
		if m.Type != proto.TypeAlertDismiss {
			t.Fatalf("reconnect msg = %+v, want TypeAlertDismiss", m)
		}
		verifyTestDismiss(t, m.Dismiss, hostPub, roomID, alertID)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for retried TypeAlertDismiss")
	}
	if len(obs.pendingDismisses) != 0 {
		t.Fatalf("pendingDismisses not cleared after delivery: %+v", obs.pendingDismisses)
	}

	// 3. Cap at maxPendingDismisses drops oldest, and sendDismisses rate-limits to maxDismissesPerTick.
	total := maxPendingDismisses + 4
	for i := range total {
		obs.queueDismiss(fmt.Sprintf("id-%02d", i), roomID)
	}
	// Duplicate queueDismiss is ignored.
	obs.queueDismiss(fmt.Sprintf("id-%02d", total-1), roomID)
	if len(obs.pendingDismisses) != maxPendingDismisses {
		t.Fatalf("len(pendingDismisses) = %d, want %d", len(obs.pendingDismisses), maxPendingDismisses)
	}
	if obs.pendingDismisses[0].id != "id-04" {
		t.Fatalf("oldest retained dismiss = %q, want id-04", obs.pendingDismisses[0].id)
	}

	// Drain in ticks of maxDismissesPerTick.
	var delivered []string
	for len(obs.pendingDismisses) > 0 {
		before := len(obs.pendingDismisses)
		obs.sendDismisses()
		sentThisTick := before - len(obs.pendingDismisses)
		if sentThisTick > maxDismissesPerTick || sentThisTick <= 0 {
			t.Fatalf("sentThisTick = %d, want 1..%d", sentThisTick, maxDismissesPerTick)
		}
		for range sentThisTick {
			m := <-got2
			if m.Type != proto.TypeAlertDismiss {
				t.Fatalf("got %q, want TypeAlertDismiss", m.Type)
			}
			delivered = append(delivered, m.Dismiss.ID)
		}
	}
	if len(delivered) != maxPendingDismisses || delivered[0] != "id-04" || delivered[len(delivered)-1] != fmt.Sprintf("id-%02d", total-1) {
		t.Fatalf("delivered order mismatch: len=%d first=%q last=%q", len(delivered), delivered[0], delivered[len(delivered)-1])
	}
}

func TestAgentObserverEmitsAlertThenDismissOverPipe(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu      sync.Mutex
		current = []Tab{
			{ID: "p1", Title: "claude-tab", App: "claude", Status: &AgentStatus{State: "working", Since: "2026-12-04T12:00:00Z"}},
		}
	)

	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	const (
		roomID   = "pipe-dismiss-room"
		nodeName = "workstation-a"
	)

	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.captureSnippet = nil
	obs.setRoom(roomID, nodeName)
	obs.setRecipients(map[string]ed25519.PublicKey{recipFP: recipPub})
	obs.interval = 20 * time.Millisecond
	obs.debounce = 40 * time.Millisecond
	obs.sample = func(context.Context) ([]Tab, error) {
		mu.Lock()
		defer mu.Unlock()
		cp := make([]Tab, len(current))
		copy(cp, current)
		return cp, nil
	}
	go obs.serve(ctx)

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	obs.setControl(proto.NewConn(c1))

	received := make(chan proto.Msg, 16)
	go func() {
		srv := proto.NewConn(c2)
		for {
			m, err := srv.Recv()
			if err != nil {
				return
			}
			received <- m
		}
	}()

	// Wait for initial TypeAgents.
	select {
	case m := <-received:
		if m.Type != proto.TypeAgents {
			t.Fatalf("initial msg = %+v, want TypeAgents", m)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial TypeAgents")
	}

	// Transition p1 to blocked -> TypeAlert arrives.
	mu.Lock()
	current = []Tab{
		{ID: "p1", Title: "claude-tab", App: "claude", Status: &AgentStatus{State: "blocked", Kind: "permission", Msg: "Approve?", Since: "2026-12-04T12:01:00Z"}},
	}
	mu.Unlock()

	var alertID string
	deadline := time.After(time.Second)
	for alertID == "" {
		select {
		case m := <-received:
			if m.Type == proto.TypeAlert {
				_ = openTestAlert(t, m.Alert, hostPub, roomID, recipPriv, recipFP)
				alertID = m.Alert.ID
			}
		case <-deadline:
			t.Fatal("timed out waiting for TypeAlert")
		}
	}

	// Resolve p1 on desktop -> TypeAlertDismiss arrives with matching ID & valid host signature.
	mu.Lock()
	current = []Tab{
		{ID: "p1", Title: "claude-tab", App: "claude", Status: &AgentStatus{State: "working", Since: "2026-12-04T12:02:00Z"}},
	}
	mu.Unlock()

	var gotDismiss *proto.AlertDismiss
	deadline = time.After(time.Second)
	for gotDismiss == nil {
		select {
		case m := <-received:
			if m.Type == proto.TypeAlertDismiss {
				gotDismiss = m.Dismiss
			}
		case <-deadline:
			t.Fatal("timed out waiting for TypeAlertDismiss")
		}
	}
	verifyTestDismiss(t, gotDismiss, hostPub, roomID, alertID)
}

func TestSendDismissesDropsRoomMismatchAndClearsWhenNoRecipients(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, _, recipFP, _ := testEd25519Pair(t)

	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.setRoom("room-new", "workstation-a")
	obs.setRecipients(map[string]ed25519.PublicKey{recipFP: recipPub})

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	obs.setControl(proto.NewConn(c1))

	got := make(chan proto.Msg, 4)
	go func() {
		srv := proto.NewConn(c2)
		for {
			m, err := srv.Recv()
			if err != nil {
				return
			}
			got <- m
		}
	}()

	// Queue one dismiss for an old room and one for the current room.
	obs.queueDismiss("id-old-room", "room-old")
	obs.queueDismiss("id-new-room", "room-new")
	obs.sendDismisses()

	select {
	case m := <-got:
		if m.Type != proto.TypeAlertDismiss {
			t.Fatalf("got %q, want TypeAlertDismiss", m.Type)
		}
		verifyTestDismiss(t, m.Dismiss, hostPub, "room-new", "id-new-room")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for room-new dismiss")
	}
	select {
	case extra := <-got:
		t.Fatalf("unexpected dismiss for mismatched room: %+v", extra)
	case <-time.After(30 * time.Millisecond):
	}
	if len(obs.pendingDismisses) != 0 {
		t.Fatalf("pendingDismisses not drained: %+v", obs.pendingDismisses)
	}

	// When recipients become empty, pending dismisses are cleared without sending.
	obs.setRecipients(nil)
	obs.queueDismiss("id-no-recip", "room-new")
	obs.sendDismisses()
	if len(obs.pendingDismisses) != 0 {
		t.Fatalf("pendingDismisses not cleared when len(recipients)==0: %+v", obs.pendingDismisses)
	}
	select {
	case extra := <-got:
		t.Fatalf("unexpected dismiss when len(recipients)==0: %+v", extra)
	case <-time.After(30 * time.Millisecond):
	}
}

func TestCollectAlertsDwellBaseWindow(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)

	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := base
	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.now = func() time.Time { return now }
	obs.hostActive = func() bool { return false }

	// Seed empty baseline.
	if got := obs.collectAlerts(nil); got != nil {
		t.Fatalf("baseline = %+v, want nil", got)
	}

	since := base.Format(time.RFC3339)
	snap := []proto.Agent{
		{Tab: "p1", State: "blocked", Kind: "permission", Since: since},
	}

	// Inside dwell window (elapsed = 3s) -> held, not written to seenAlerts.
	now = base.Add(3 * time.Second)
	if got := obs.collectAlerts(snap); got != nil {
		t.Fatalf("collectAlerts at 3s = %+v, want nil", got)
	}
	if _, seen := obs.seenAlerts["p1"]; seen {
		t.Fatalf("held candidate leaked into seenAlerts: %+v", obs.seenAlerts)
	}

	// Still inside dwell window (elapsed = 9s) -> still held.
	now = base.Add(9 * time.Second)
	if got := obs.collectAlerts(snap); got != nil {
		t.Fatalf("collectAlerts at 9s = %+v, want nil", got)
	}

	// Advance to alertDwell (10s) -> emitted once.
	now = base.Add(alertDwell)
	got := obs.collectAlerts(snap)
	if len(got) != 1 || got[0].Tab != "p1" || got[0].Since != since {
		t.Fatalf("collectAlerts at %v = %+v, want [p1]", alertDwell, got)
	}

	// Repeating after emission is deduplicated.
	now = base.Add(alertDwell + 3*time.Second)
	if dup := obs.collectAlerts(snap); dup != nil {
		t.Fatalf("duplicate collectAlerts = %+v, want nil", dup)
	}
}

func TestCollectAlertsDwellExtendedWindow(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	t.Run("host_active_extends_window", func(t *testing.T) {
		t.Parallel()
		now := base.Add(15 * time.Second)
		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		obs.now = func() time.Time { return now }
		obs.hostActive = func() bool { return true }
		obs.collectAlerts(nil)

		snap := []proto.Agent{
			{Tab: "p-15s", State: "blocked", Kind: "permission", Since: base.Format(time.RFC3339)},
			{Tab: "p-30s", State: "blocked", Kind: "question", Since: base.Add(-15 * time.Second).Format(time.RFC3339)},
		}
		got := obs.collectAlerts(snap)
		if len(got) != 1 || got[0].Tab != "p-30s" {
			t.Fatalf("collectAlerts(hostActive=true) = %+v, want [p-30s]", got)
		}
		if _, seen := obs.seenAlerts["p-15s"]; seen {
			t.Fatalf("held p-15s leaked into seenAlerts: %+v", obs.seenAlerts)
		}

		// Once p-15s reaches alertDwellActive (30s), it is emitted.
		now = base.Add(alertDwellActive)
		got = obs.collectAlerts(snap)
		if len(got) != 1 || got[0].Tab != "p-15s" {
			t.Fatalf("collectAlerts at %v = %+v, want [p-15s]", alertDwellActive, got)
		}
	})

	t.Run("host_inactive_uses_base_floor", func(t *testing.T) {
		t.Parallel()
		now := base.Add(15 * time.Second)
		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		obs.now = func() time.Time { return now }
		obs.hostActive = func() bool { return false }
		obs.collectAlerts(nil)

		got := obs.collectAlerts([]proto.Agent{
			{Tab: "p-15s", State: "blocked", Kind: "permission", Since: base.Format(time.RFC3339)},
		})
		if len(got) != 1 || got[0].Tab != "p-15s" {
			t.Fatalf("collectAlerts(hostActive=false) at 15s = %+v, want [p-15s]", got)
		}
	})

	t.Run("nil_probe_uses_base_floor", func(t *testing.T) {
		t.Parallel()
		now := base.Add(15 * time.Second)
		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		obs.now = func() time.Time { return now }
		obs.hostActive = nil
		obs.collectAlerts(nil)

		got := obs.collectAlerts([]proto.Agent{
			{Tab: "p-15s", State: "blocked", Kind: "permission", Since: base.Format(time.RFC3339)},
		})
		if len(got) != 1 || got[0].Tab != "p-15s" {
			t.Fatalf("collectAlerts(hostActive=nil) at 15s = %+v, want [p-15s]", got)
		}
	})
}

func TestCollectAlertsDwellApprovalNoAlertNoDismiss(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	t.Run("leaves_blocked_inside_window", func(t *testing.T) {
		t.Parallel()
		now := base.Add(15 * time.Second)
		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		obs.now = func() time.Time { return now }
		obs.hostActive = func() bool { return true }
		obs.collectAlerts(nil)

		// Held under active window.
		if got := obs.collectAlerts([]proto.Agent{
			{Tab: "p1", State: "blocked", Kind: "permission", Since: base.Format(time.RFC3339)},
		}); got != nil {
			t.Fatalf("held collectAlerts = %+v, want nil", got)
		}
		if _, seen := obs.seenAlerts["p1"]; seen {
			t.Fatalf("held p1 in seenAlerts: %+v", obs.seenAlerts)
		}

		// User approves prompt -> agent leaves blocked.
		now = base.Add(18 * time.Second)
		if got := obs.collectAlerts([]proto.Agent{
			{Tab: "p1", State: "working", Since: now.Format(time.RFC3339)},
		}); got != nil {
			t.Fatalf("resolved collectAlerts = %+v, want nil", got)
		}
		if len(obs.pendingDismisses) != 0 {
			t.Fatalf("pendingDismisses = %+v, want empty", obs.pendingDismisses)
		}
		if len(obs.emittedAlerts) != 0 {
			t.Fatalf("emittedAlerts = %+v, want empty", obs.emittedAlerts)
		}
	})

	t.Run("moves_to_new_tuple_inside_window", func(t *testing.T) {
		t.Parallel()
		now := base.Add(15 * time.Second)
		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		obs.now = func() time.Time { return now }
		obs.hostActive = func() bool { return true }
		obs.collectAlerts(nil)

		// Held under active window.
		if got := obs.collectAlerts([]proto.Agent{
			{Tab: "p1", State: "blocked", Kind: "permission", Since: base.Format(time.RFC3339)},
		}); got != nil {
			t.Fatalf("held collectAlerts = %+v, want nil", got)
		}
		if _, seen := obs.seenAlerts["p1"]; seen {
			t.Fatalf("held p1 in seenAlerts: %+v", obs.seenAlerts)
		}

		// Tab transitions to a new (state, since) tuple that is also inside the window.
		now = base.Add(18 * time.Second)
		if got := obs.collectAlerts([]proto.Agent{
			{Tab: "p1", State: "error", Since: base.Add(16 * time.Second).Format(time.RFC3339)},
		}); got != nil {
			t.Fatalf("replacement collectAlerts = %+v, want nil", got)
		}
		if len(obs.pendingDismisses) != 0 {
			t.Fatalf("pendingDismisses = %+v, want empty", obs.pendingDismisses)
		}
		if len(obs.emittedAlerts) != 0 {
			t.Fatalf("emittedAlerts = %+v, want empty", obs.emittedAlerts)
		}
	})
}

func TestCollectAlertsHostActiveProbeCallCount(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	now := base.Add(40 * time.Second)
	calls := 0
	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.now = func() time.Time { return now }
	obs.hostActive = func() bool {
		calls++
		return true
	}
	obs.collectAlerts(nil)

	// Candidate has elapsed >= alertDwellActive: probe must NOT be called.
	got := obs.collectAlerts([]proto.Agent{
		{Tab: "p-old", State: "blocked", Kind: "permission", Since: base.Format(time.RFC3339)},
	})
	if len(got) != 1 || got[0].Tab != "p-old" {
		t.Fatalf("old candidate collectAlerts = %+v, want [p-old]", got)
	}
	if calls != 0 {
		t.Fatalf("hostActive calls for old candidate = %d, want 0", calls)
	}

	// Multiple sub-window candidates on one tick: probe is called at most once.
	got = obs.collectAlerts([]proto.Agent{
		{Tab: "p-old", State: "blocked", Kind: "permission", Since: base.Format(time.RFC3339)},
		{Tab: "p-sub1", State: "blocked", Kind: "permission", Since: now.Add(-15 * time.Second).Format(time.RFC3339)},
		{Tab: "p-sub2", State: "error", Since: now.Add(-20 * time.Second).Format(time.RFC3339)},
	})
	if got != nil {
		t.Fatalf("sub-window collectAlerts = %+v, want nil", got)
	}
	if calls > 1 {
		t.Fatalf("hostActive calls for 2 sub-window candidates = %d, want <= 1", calls)
	}
	if calls != 1 {
		t.Fatalf("hostActive calls for [10s,30s) candidates = %d, want 1", calls)
	}
}

func TestCollectAlertsDwellHeldDoesNotConsumeBurstBudget(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	now := base.Add(40 * time.Second)
	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.now = func() time.Time { return now }
	obs.hostActive = func() bool { return false }
	obs.collectAlerts(nil)

	// 3 young blocked candidates (would otherwise fill maxAlertsPerTick=3 ahead
	// of error) + 1 ready error candidate: young ones are filtered out first so
	// the ready error is emitted immediately.
	snap := []proto.Agent{
		{Tab: "blk-1", State: "blocked", Kind: "permission", Since: now.Add(-2 * time.Second).Format(time.RFC3339)},
		{Tab: "blk-2", State: "blocked", Kind: "permission", Since: now.Add(-3 * time.Second).Format(time.RFC3339)},
		{Tab: "blk-3", State: "blocked", Kind: "permission", Since: now.Add(-4 * time.Second).Format(time.RFC3339)},
		{Tab: "err-ready", State: "error", Since: base.Format(time.RFC3339)},
	}
	got := obs.collectAlerts(snap)
	if len(got) != 1 || got[0].Tab != "err-ready" {
		t.Fatalf("collectAlerts = %+v, want [err-ready]", got)
	}
}
