package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/nacl/box"
	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/muxer/muxertest"
	"tunn.sh/internal/proto"
)

func testEd25519Pair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	fp := ssh.FingerprintSHA256(sshPub)
	authLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	return pub, priv, fp, authLine
}

func openTestBlob(t *testing.T, blob *proto.PresenceBlob, hostPub ed25519.PublicKey, roomID string, recipPriv ed25519.PrivateKey, recipFP string) []proto.Agent {
	t.Helper()
	if blob == nil {
		t.Fatal("blob is nil")
	}
	sigBytes, err := base64.StdEncoding.DecodeString(blob.Sig)
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	if !ed25519.Verify(hostPub, []byte(roomID+":"+blob.CT), sigBytes) {
		t.Fatal("signature verification failed over roomID:ct")
	}
	sealedB64, ok := blob.Keys[recipFP]
	if !ok {
		t.Fatalf("blob.Keys missing recipient %q (have %v)", recipFP, blob.Keys)
	}
	sealed, err := base64.StdEncoding.DecodeString(sealedB64)
	if err != nil {
		t.Fatalf("decode sealed key: %v", err)
	}
	if len(sealed) != 80 {
		t.Fatalf("sealed box length = %d, want 80", len(sealed))
	}

	h := sha512.Sum512(recipPriv.Seed())
	var xPriv [32]byte
	copy(xPriv[:], h[:32])
	xPriv[0] &= 248
	xPriv[31] &= 127
	xPriv[31] |= 64
	xPubSlice, err := curve25519.X25519(xPriv[:], curve25519.Basepoint)
	if err != nil {
		t.Fatalf("curve25519.X25519: %v", err)
	}
	var xPub [32]byte
	copy(xPub[:], xPubSlice)

	dekSlice, ok := box.OpenAnonymous(nil, sealed, &xPub, &xPriv)
	if !ok || len(dekSlice) != 32 {
		t.Fatalf("box.OpenAnonymous failed (ok=%v, len=%d)", ok, len(dekSlice))
	}
	var dek [32]byte
	copy(dek[:], dekSlice)

	ctBytes, err := base64.StdEncoding.DecodeString(blob.CT)
	if err != nil || len(ctBytes) < 24+secretbox.Overhead {
		t.Fatalf("decode ct: %v (len %d)", err, len(ctBytes))
	}
	var nonce [24]byte
	copy(nonce[:], ctBytes[:24])
	plain, ok := secretbox.Open(nil, ctBytes[24:], &nonce, &dek)
	if !ok {
		t.Fatal("secretbox.Open failed")
	}
	var payload struct {
		Agents []proto.Agent `json:"agents"`
	}
	if err := json.Unmarshal(plain, &payload); err != nil {
		t.Fatalf("unmarshal payload %q: %v", string(plain), err)
	}
	return payload.Agents
}

func TestAgentObserverSnapshotAndSince(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	_, hostPriv, _, _ := testEd25519Pair(t)
	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.now = func() time.Time { return now }

	p55 := uint8(55)
	tabs := []Tab{
		// Plain shell (no OSC 7501 status): omitted.
		{ID: "shell-1", Title: "zsh"},
		// OSC 7501 working with App, Msg, PrevMsg, Progress, CwdLabel, and native Since.
		{
			ID:             "p1",
			Title:          "claude-tab",
			App:            "claude",
			Workspace:      "ws-1",
			WorkspaceLabel: "api",
			Cwd:            "~/Projects/worker",
			CwdLabel:       "worker",
			Status: &AgentStatus{
				State:    "working",
				Msg:      "Running tests",
				PrevMsg:  true,
				Progress: &p55,
				Since:    "2026-12-04T11:30:00Z",
			},
		},
		// OSC 7501 blocked/permission without native Since: falls back to obs.now.
		{
			ID:     "p3",
			Title:  "codex-tab",
			App:    "codex",
			Status: &AgentStatus{State: "blocked", Kind: "permission", Msg: "run build?"},
		},
	}

	got := obs.buildSnapshot(tabs)
	if len(got) != 2 {
		t.Fatalf("len(snapshot) = %d, want 2: %+v", len(got), got)
	}
	if got[0].Tab != "p1" || got[0].App != "claude" || got[0].State != "working" || got[0].Kind != "" ||
		got[0].WorkspaceLabel != "api" || got[0].Cwd != "~/Projects/worker" || got[0].CwdLabel != "worker" ||
		got[0].Msg != "Running tests" || !got[0].PrevMsg ||
		got[0].Progress == nil || *got[0].Progress != 55 ||
		got[0].Since != "2026-12-04T11:30:00Z" {
		t.Errorf("got[0] = %+v", got[0])
	}
	if got[1].Tab != "p3" || got[1].App != "codex" || got[1].State != "blocked" || got[1].Kind != "permission" ||
		got[1].Msg != "run build?" || got[1].PrevMsg || got[1].Progress != nil ||
		got[1].Since != "2026-12-04T12:00:00Z" {
		t.Errorf("got[1] = %+v", got[1])
	}

	// Mutating source tab's Progress pointer must not affect snapshot.
	p55 = 99
	if *got[0].Progress != 55 {
		t.Errorf("snapshot aliased Progress pointer: got %d, want 55", *got[0].Progress)
	}

	// Advance clock by 5 minutes; title changes on p1 (native Since kept), kind changes on p3 (fallback Since bumped).
	now = now.Add(5 * time.Minute)
	tabs[1].Title = "claude-renamed"
	tabs[2].Status = &AgentStatus{State: "blocked", Kind: "question"}
	got2 := obs.buildSnapshot(tabs)
	if got2[0].Since != "2026-12-04T11:30:00Z" {
		t.Errorf("p1 native since changed on title-only edit: %s", got2[0].Since)
	}
	if got2[1].Since != "2026-12-04T12:05:00Z" || got2[1].Kind != "question" {
		t.Errorf("p3 since did not update on kind change: %+v", got2[1])
	}
}

func TestAgentObserverPublishInitialAndDebouncedChange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var mu sync.Mutex
		current := []Tab{}
		hostPub, hostPriv, _, _ := testEd25519Pair(t)
		recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
		const roomID = "test-room-1"

		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		obs.setRoom(roomID, "test-node")
		obs.setRecipients(map[string]proto.RecipientKey{recipFP: proto.Ed25519Recipient(recipPub)})
		obs.interval = 20 * time.Millisecond
		obs.debounce = 40 * time.Millisecond
		obs.sample = func(context.Context) ([]Tab, error) {
			mu.Lock()
			defer mu.Unlock()
			cp := make([]Tab, len(current))
			copy(cp, current)
			return cp, nil
		}
		startObserver(t, ctx, cancel, obs)

		// Connecting sends initial empty snapshot immediately.
		received, _ := attachControlPipe(t, obs)
		m := readCtrlMsg(t, received)
		if m.Type != proto.TypePresence || m.Seq != 1 {
			t.Fatalf("initial msg = %+v, want TypeAgents seq=1", m)
		}
		agents := openTestBlob(t, m.Blob, hostPub, roomID, recipPriv, recipFP)
		if len(agents) != 0 {
			t.Fatalf("initial agents = %+v, want empty", agents)
		}

		// No change -> no message sent.
		expectNoCtrlMsg(t, received, 80*time.Millisecond)

		// Agent appears -> debounced snapshot with seq=2.
		mu.Lock()
		current = []Tab{{ID: "p1", Title: "work", Status: &AgentStatus{State: "working"}}}
		mu.Unlock()

		m = readCtrlMsg(t, received)
		if m.Type != proto.TypePresence || m.Seq != 2 {
			t.Fatalf("change msg = %+v", m)
		}
		agents = openTestBlob(t, m.Blob, hostPub, roomID, recipPriv, recipFP)
		if len(agents) != 1 || agents[0].Tab != "p1" || agents[0].State != "working" {
			t.Fatalf("change agents = %+v", agents)
		}
	})
}

// TestAgentObserverSkipsPollFailure verifies that the observer skips publishing
// and preserves each tab's `since` both when all herdr commands fail transiently
// and when `herdr tab list` succeeds while `herdr pane list` fails (which would
// otherwise leak a tab-only empty snapshot).
// Not parallel: mutates package-global muxer runContext via withRun.
func TestAgentObserverSkipsPollFailure(t *testing.T) {
	cases := []struct {
		name    string
		roomID  string
		failAll bool
	}{
		{name: "all_commands_fail", roomID: "test-room-2", failAll: true},
		{name: "pane_list_only_fails", roomID: "test-room-3", failAll: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				var (
					mu      sync.Mutex
					now     = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
					failing atomic.Bool
					title   = "build"
				)

				withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
					if name != "herdr" || len(args) < 2 {
						return nil, errors.New("unexpected command")
					}
					if tc.failAll && failing.Load() {
						return nil, errors.New("herdr socket busy")
					}
					switch args[0] + " " + args[1] {
					case "tab list":
						return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","workspace_id":"w1","label":"dev","focused":true}]}}`), nil
					case "pane list":
						if !tc.failAll && failing.Load() {
							return nil, errors.New("herdr pane list: socket busy")
						}
						mu.Lock()
						lbl := title
						mu.Unlock()
						return []byte(`{"result":{"panes":[{"pane_id":"w1:p1","terminal_id":"term_1","tab_id":"w1:t1","focused":true,"agent":"claude","label":"` + lbl + `","status":{"state":"working"}}]}}`), nil
					}
					return nil, errors.New("unexpected herdr subcommand")
				})

				hostPub, hostPriv, _, _ := testEd25519Pair(t)
				recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)

				obs := newAgentObserver("herdr", hostPriv, io.Discard)
				obs.setRoom(tc.roomID, "test-node")
				obs.setRecipients(map[string]proto.RecipientKey{recipFP: proto.Ed25519Recipient(recipPub)})
				obs.interval = 20 * time.Millisecond
				obs.debounce = 30 * time.Millisecond
				obs.now = func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					return now
				}
				withTabStatusClock(t, obs.now)
				startObserver(t, ctx, cancel, obs)

				// Initial connect publishes p1 with Since = 12:00:00Z.
				received, _ := attachControlPipe(t, obs)
				m := readCtrlMsg(t, received)
				if m.Type != proto.TypePresence || m.Seq != 1 {
					t.Fatalf("initial msg = %+v", m)
				}
				agents := openTestBlob(t, m.Blob, hostPub, tc.roomID, recipPriv, recipFP)
				if len(agents) != 1 || agents[0].Tab != "w1:p1" || agents[0].Since != "2026-12-04T12:00:00Z" {
					t.Fatalf("initial agents = %+v", agents)
				}

				// Simulate poll failure while clock advances; must NOT publish an empty snapshot.
				mu.Lock()
				now = now.Add(10 * time.Second)
				mu.Unlock()
				failing.Store(true)

				expectNoCtrlMsg(t, received, 120*time.Millisecond)

				// Recovery with a title edit must publish seq=2 and keep the original Since.
				mu.Lock()
				now = now.Add(10 * time.Second)
				title = "build-v2"
				mu.Unlock()
				failing.Store(false)

				m = readCtrlMsg(t, received)
				if m.Seq != 2 {
					t.Fatalf("recovered msg Seq = %d, want 2", m.Seq)
				}
				agents = openTestBlob(t, m.Blob, hostPub, tc.roomID, recipPriv, recipFP)
				if len(agents) != 1 || agents[0].Title != "build-v2" {
					t.Fatalf("recovered msg Agents = %+v", agents)
				}
				if agents[0].Since != "2026-12-04T12:00:00Z" {
					t.Fatalf("Since was reset across poll failure (%s): got %q, want 2026-12-04T12:00:00Z", tc.name, agents[0].Since)
				}
			})
		})
	}
}

func TestSealAgentsBlobRoundTripAndDegenerateKey(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	const roomID = "calm-otter-42"

	// Low-order / degenerate Ed25519 keys with y == 1 (sign bit 0 and 1):
	// 1 - y == 0 mod p -> ModInverse returns nil; must be skipped without panicking.
	lowOrder0 := make(ed25519.PublicKey, ed25519.PublicKeySize)
	lowOrder0[0] = 1
	lowOrder1 := make(ed25519.PublicKey, ed25519.PublicKeySize)
	lowOrder1[0] = 1
	lowOrder1[31] = 0x80

	if _, ok := ed25519PubToX25519(lowOrder0); ok {
		t.Fatal("ed25519PubToX25519 accepted low-order key (y=1, sign=0)")
	}
	if _, ok := ed25519PubToX25519(lowOrder1); ok {
		t.Fatal("ed25519PubToX25519 accepted low-order key (y=1, sign=1)")
	}

	p75 := uint8(75)
	snap := []proto.Agent{{
		Tab:            "p1",
		Title:          "build\n\x1b[31m",
		App:            "claude\n",
		Workspace:      "ws-1",
		WorkspaceLabel: "api",
		CwdLabel:       "sub\x00dir",
		State:          "blocked",
		Kind:           "permission",
		Msg:            "Allow\x1b[31m push?",
		PrevMsg:        true,
		Progress:       &p75,
		Since:          "2026-12-04T12:00:00Z",
	}}
	recipients := map[string]proto.RecipientKey{
		recipFP:        proto.Ed25519Recipient(recipPub),
		"SHA256:bad-0": proto.Ed25519Recipient(lowOrder0),
		"SHA256:bad-1": proto.Ed25519Recipient(lowOrder1),
	}

	blob, ok, err := sealAgentsBlob(snap, hostPriv, roomID, recipients)
	if err != nil || !ok {
		t.Fatalf("sealAgentsBlob = (%+v, %v, %v)", blob, ok, err)
	}
	if len(blob.Keys) != 1 {
		t.Fatalf("blob.Keys = %v, want only 1 valid recipient (degenerate keys skipped)", blob.Keys)
	}
	got := openTestBlob(t, blob, hostPub, roomID, recipPriv, recipFP)
	if len(got) != 1 || got[0].Title != "build[31m" || got[0].App != "claude" ||
		got[0].CwdLabel != "subdir" || got[0].State != "blocked" || got[0].Kind != "permission" ||
		got[0].Msg != "Allow[31m push?" || !got[0].PrevMsg ||
		got[0].Progress == nil || *got[0].Progress != 75 || got[0].Since != "2026-12-04T12:00:00Z" {
		t.Fatalf("opened agents = %+v", got)
	}

	// Invalid agent state or out-of-range progress must drop the frame on the produce side.
	if b, ok, err := sealAgentsBlob([]proto.Agent{{Tab: "p1", State: "bogus"}}, hostPriv, roomID, recipients); err != nil || ok || b != nil {
		t.Fatalf("invalid snapshot was not dropped: (%+v, %v, %v)", b, ok, err)
	}
	badProg := uint8(101)
	if b, ok, err := sealAgentsBlob([]proto.Agent{{Tab: "p1", State: "working", Progress: &badProg}}, hostPriv, roomID, recipients); err != nil || ok || b != nil {
		t.Fatalf("invalid progress snapshot was not dropped: (%+v, %v, %v)", b, ok, err)
	}
}

func TestSetKeysSkipsNonEd25519AndRepublishesOnChange(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	_, recip1Priv, recip1FP, recip1Line := testEd25519Pair(t)
	_, recip2Priv, recip2FP, recip2Line := testEd25519Pair(t)

	// Generate an RSA key to confirm non-Ed25519 keys are silently skipped.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaPub, err := ssh.NewPublicKey(&rsaKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	rsaLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(rsaPub)))
	rsaFP := ssh.FingerprintSHA256(rsaPub)

	const roomID = "swift-fox-7"
	srv := newInnerServer(hostPriv, "herdr")
	obs := newAgentObserver("herdr", hostPriv, io.Discard)
	obs.interval = time.Hour // only trigger on connect / recipient change
	obs.debounce = 10 * time.Millisecond
	obs.sample = func(context.Context) ([]Tab, error) {
		return []Tab{{ID: "p1", Title: "work", Status: &AgentStatus{State: "working"}}}, nil
	}
	srv.agents = obs
	startObserver(t, ctx, cancel, obs)

	// Handshake order: setRoom + setKeys BEFORE setControl.
	obs.setRoom(roomID, "test-node")
	srv.setKeys([]string{recip1Line, rsaLine})
	received, _ := attachControlPipe(t, obs)

	first := readCtrlMsg(t, received)
	if first.Seq != 1 {
		t.Fatalf("first seq = %d, want 1", first.Seq)
	}
	if _, hasRSA := first.Blob.Keys[rsaFP]; hasRSA {
		t.Fatalf("RSA key %s was unexpectedly included in blob.Keys", rsaFP)
	}
	agents1 := openTestBlob(t, first.Blob, hostPub, roomID, recip1Priv, recip1FP)
	if len(agents1) != 1 || agents1[0].Tab != "p1" {
		t.Fatalf("first agents = %+v", agents1)
	}

	// Live TypeKeys adds recip2: must republish immediately with seq=2 and both recipients.
	srv.setKeys([]string{recip1Line, recip2Line, rsaLine})
	second := readCtrlMsg(t, received)
	if second.Seq != 2 {
		t.Fatalf("second seq = %d, want 2 (must advance for edge CAS)", second.Seq)
	}
	agents2 := openTestBlob(t, second.Blob, hostPub, roomID, recip2Priv, recip2FP)
	if len(agents2) != 1 || agents2[0].Tab != "p1" {
		t.Fatalf("second agents for recip2 = %+v", agents2)
	}
	if _, hasRecip1 := second.Blob.Keys[recip1FP]; !hasRecip1 {
		t.Fatalf("second blob missing recip1 %s", recip1FP)
	}
}

func TestSealAgentsBlobFitsCapAndTrimsPrefix(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	const roomID = "calm-otter-42"

	type recip struct {
		pub  ed25519.PublicKey
		priv ed25519.PrivateKey
		fp   string
	}
	const numRecips = 3
	recips := make([]recip, numRecips)
	recipMap := make(map[string]proto.RecipientKey, numRecips)
	for i := range numRecips {
		pub, priv, fp, _ := testEd25519Pair(t)
		recips[i] = recip{pub: pub, priv: priv, fp: fp}
		recipMap[fp] = proto.Ed25519Recipient(pub)
	}

	pad := func(prefix string, n int) string {
		if len(prefix) >= n {
			return prefix[:n]
		}
		return prefix + strings.Repeat("x", n-len(prefix))
	}

	// Worst-case snapshot: 32 agents with every text field at MaxAgentFieldBytes.
	snap := make([]proto.Agent, proto.MaxAgentsPerNode)
	for i := range snap {
		snap[i] = proto.Agent{
			Tab:            pad(fmt.Sprintf("tab-%02d-", i), proto.MaxAgentFieldBytes),
			Title:          pad(fmt.Sprintf("title-%02d-", i), proto.MaxAgentFieldBytes),
			Workspace:      pad(fmt.Sprintf("ws-%02d-", i), proto.MaxAgentFieldBytes),
			WorkspaceLabel: pad(fmt.Sprintf("label-%02d-", i), proto.MaxAgentFieldBytes),
			State:          "blocked",
			Kind:           "permission",
			Since:          "2026-12-04T12:00:00Z",
		}
	}

	blob, ok, err := sealAgentsBlob(snap, hostPriv, roomID, recipMap)
	if err != nil || !ok || blob == nil {
		t.Fatalf("sealAgentsBlob = (%+v, %v, %v), want non-nil blob, ok=true, err=nil", blob, ok, err)
	}

	raw, err := json.Marshal(blob)
	if err != nil {
		t.Fatalf("json.Marshal(blob): %v", err)
	}
	if len(raw) > proto.MaxPresenceBlobBytes {
		t.Fatalf("marshaled blob size = %d, exceeds MaxAgentsBlobBytes (%d)", len(raw), proto.MaxPresenceBlobBytes)
	}

	// Every recipient must be able to open the sealed blob and observe the exact
	// surviving leading prefix of snap.
	for _, r := range recips {
		got := openTestBlob(t, blob, hostPub, roomID, r.priv, r.fp)
		if len(got) == 0 {
			t.Fatalf("recipient %s opened empty agent list, want non-empty prefix", r.fp)
		}
		if len(got) >= len(snap) {
			t.Fatalf("recipient %s opened %d agents (want trimmed < %d)", r.fp, len(got), len(snap))
		}
		if !proto.AgentsEqual(got, snap[:len(got)]) {
			t.Fatalf("trimmed agents do not match leading prefix of snap: got %d entries, first mismatch", len(got))
		}
	}
}

func TestSealAgentsBlobPreservesUrgentAgentsWhenTrimmingForCap(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	const roomID = "calm-otter-42"

	pad := func(prefix string, n int) string {
		if len(prefix) >= n {
			return prefix[:n]
		}
		return prefix + strings.Repeat("x", n-len(prefix))
	}

	// Build 32 max-size agents so the 8KB MaxAgentsBlobBytes cap must trim the
	// tail. Put idle and working agents first, and urgent agents at the tail.
	snap := make([]proto.Agent, 0, proto.MaxAgentsPerNode)
	for i := range proto.MaxAgentsPerNode - 4 {
		state := "idle"
		if i%2 == 1 {
			state = "working"
		}
		snap = append(snap, proto.Agent{
			Tab:            pad(fmt.Sprintf("%s-%02d-", state, i), proto.MaxAgentFieldBytes),
			Title:          pad(fmt.Sprintf("title-%02d-", i), proto.MaxAgentFieldBytes),
			Workspace:      pad(fmt.Sprintf("ws-%02d-", i), proto.MaxAgentFieldBytes),
			WorkspaceLabel: pad(fmt.Sprintf("label-%02d-", i), proto.MaxAgentFieldBytes),
			State:          state,
			Since:          "2026-12-05T10:00:00Z",
		})
	}
	urgent := []proto.Agent{
		{
			Tab:            pad("done-latest-", proto.MaxAgentFieldBytes),
			Title:          pad("title-done-", proto.MaxAgentFieldBytes),
			Workspace:      pad("ws-done-", proto.MaxAgentFieldBytes),
			WorkspaceLabel: pad("label-done-", proto.MaxAgentFieldBytes),
			State:          "done",
			Since:          "2026-12-05T10:05:00Z",
		},
		{
			Tab:            pad("err-latest-", proto.MaxAgentFieldBytes),
			Title:          pad("title-err-", proto.MaxAgentFieldBytes),
			Workspace:      pad("ws-err-", proto.MaxAgentFieldBytes),
			WorkspaceLabel: pad("label-err-", proto.MaxAgentFieldBytes),
			State:          "error",
			Since:          "2026-12-05T10:04:00Z",
		},
		{
			Tab:            pad("blk-newer-", proto.MaxAgentFieldBytes),
			Title:          pad("title-blk2-", proto.MaxAgentFieldBytes),
			Workspace:      pad("ws-blk2-", proto.MaxAgentFieldBytes),
			WorkspaceLabel: pad("label-blk2-", proto.MaxAgentFieldBytes),
			State:          "blocked",
			Kind:           "question",
			Since:          "2026-12-05T10:03:00Z",
		},
		{
			Tab:            pad("blk-oldest-", proto.MaxAgentFieldBytes),
			Title:          pad("title-blk1-", proto.MaxAgentFieldBytes),
			Workspace:      pad("ws-blk1-", proto.MaxAgentFieldBytes),
			WorkspaceLabel: pad("label-blk1-", proto.MaxAgentFieldBytes),
			State:          "blocked",
			Kind:           "permission",
			Since:          "2026-12-05T10:01:00Z",
		},
	}
	snap = append(snap, urgent...)

	blob, ok, err := sealAgentsBlob(snap, hostPriv, roomID, map[string]proto.RecipientKey{recipFP: proto.Ed25519Recipient(recipPub)})
	if err != nil || !ok || blob == nil {
		t.Fatalf("sealAgentsBlob = (%+v, %v, %v), want non-nil blob, ok=true, err=nil", blob, ok, err)
	}

	raw, err := json.Marshal(blob)
	if err != nil {
		t.Fatalf("json.Marshal(blob): %v", err)
	}
	if len(raw) > proto.MaxPresenceBlobBytes {
		t.Fatalf("marshaled blob size = %d, exceeds MaxAgentsBlobBytes (%d)", len(raw), proto.MaxPresenceBlobBytes)
	}

	got := openTestBlob(t, blob, hostPub, roomID, recipPriv, recipFP)
	if len(got) < 4 || len(got) >= len(snap) {
		t.Fatalf("len(got) = %d, want trimmed into [4, %d)", len(got), len(snap))
	}

	wantFront := []struct {
		prefix string
		state  string
	}{
		{"blk-oldest-", "blocked"},
		{"blk-newer-", "blocked"},
		{"err-latest-", "error"},
		{"done-latest-", "done"},
	}
	for i, w := range wantFront {
		if !strings.HasPrefix(got[i].Tab, w.prefix) || got[i].State != w.state {
			t.Fatalf("got[%d] = (Tab=%q, State=%q), want prefix %q state %q", i, got[i].Tab, got[i].State, w.prefix, w.state)
		}
	}
	// Remaining surviving entries should be working ahead of idle.
	for i := 4; i < len(got); i++ {
		if got[i].State != "working" && got[i].State != "idle" {
			t.Fatalf("got[%d].State = %q, want working or idle", i, got[i].State)
		}
		if i > 4 && got[i-1].State == "idle" && got[i].State == "working" {
			t.Fatalf("working agent at index %d appeared after idle agent at index %d", i, i-1)
		}
	}
}

func TestSealAgentsBlobExceedsCapWithManyRecipients(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	const roomID = "crowded-room-9"

	// Enough recipients (~164 B each in JSON) that even an empty agent list
	// cannot fit within MaxAgentsBlobBytes (8192 B).
	manyRecips := make(map[string]proto.RecipientKey, 64)
	for range 64 {
		pub, _, fp, _ := testEd25519Pair(t)
		manyRecips[fp] = proto.Ed25519Recipient(pub)
	}

	blob, ok, err := sealAgentsBlob(nil, hostPriv, roomID, manyRecips)
	if err == nil || ok || blob != nil {
		t.Fatalf("sealAgentsBlob(empty, 64 recipients) = (%+v, %v, %v), want nil, false, error", blob, ok, err)
	}

	// Verify agentObserver logs the seal error and does NOT mark haveSent/lastSent,
	// so a later tick retries the same unchanged snapshot once recipients fit.
	logW := &lockedBuf{}

	obs := newAgentObserver("herdr", hostPriv, logW)
	obs.setRoom(roomID, "test-node")
	obs.setRecipients(manyRecips)
	obs.interval = 20 * time.Millisecond
	obs.debounce = 20 * time.Millisecond
	obs.sample = func(context.Context) ([]Tab, error) {
		return []Tab{{ID: "p1", Title: "work", Status: &AgentStatus{State: "working"}}}, nil
	}
	startObserver(t, ctx, cancel, obs)

	received, _ := attachControlPipe(t, obs)

	// Wait (bounded) for the observer's first publish attempt: it must log the
	// seal error and deliver no TypeAgents message, because even an empty agent
	// list cannot fit with 64 recipients. Poll rather than assume a fixed
	// interval is enough (the first seal is 64 SealAnonymous calls, slow under -race).
	var logged string
	deadline := time.After(5 * time.Second)
	for logged == "" {
		select {
		case m := <-received:
			t.Fatalf("unexpected TypeAgents sent when blob exceeded cap: %+v", m)
		case <-time.After(20 * time.Millisecond):
			logged = logW.String()
		case <-deadline:
			t.Fatalf("expected seal error in observer log, got %q", logged)
		}
	}
	if !strings.Contains(logged, "agents seal:") {
		t.Fatalf("expected seal error in observer log, got %q", logged)
	}

	// Swap recipients directly (without nudging connectCh) and leave the snapshot
	// unchanged: if the failed send had marked haveSent/lastSent, the ticker would
	// suppress retries forever.
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	obs.ctrlMu.Lock()
	obs.recipients = map[string]proto.RecipientKey{recipFP: proto.Ed25519Recipient(recipPub)}
	obs.ctrlMu.Unlock()

	m := readCtrlMsg(t, received)
	if m.Type != proto.TypePresence || m.Seq != 1 {
		t.Fatalf("retried msg = %+v, want TypeAgents seq=1", m)
	}
	agents := openTestBlob(t, m.Blob, hostPub, roomID, recipPriv, recipFP)
	if len(agents) != 1 || agents[0].Tab != "p1" || agents[0].State != "working" {
		t.Fatalf("retried agents = %+v", agents)
	}
}

func TestSampleMuxerTabsWorkspaceAndCwd(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	wantA, wantB := tildeCollapsed(dirA), tildeCollapsed(dirB)
	_, hostPriv, _, _ := testEd25519Pair(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	withTabStatusClock(t, func() time.Time { return now })

	t.Run("hc propagates space workspace and cwd to proto.Agent and hides unlabeled workers", func(t *testing.T) {
		srv := muxertest.StartFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", Name: "api", Cwd: dirA, State: "live", Labels: map[string]string{"herdr.space": "sp1"}, Status: &muxertest.HCStatus{State: "working"}},
			muxertest.HCTerminal{Address: "t2", Name: "web", Cwd: dirB, State: "live", Labels: map[string]string{"herdr.space": "sp1"}, Status: &muxertest.HCStatus{State: "done"}},
			muxertest.HCTerminal{Address: "t-bg", Name: "bg-worker", Cwd: dirB, State: "live", Status: &muxertest.HCStatus{State: "working"}},
		)
		t.Cleanup(muxer.Close)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		tabs, err := sampleMuxerTabs(context.Background(), "hc attach")
		if err != nil {
			t.Fatalf("sampleMuxerTabs err = %v", err)
		}
		obs := newAgentObserver("hc attach", hostPriv, io.Discard)
		obs.now = func() time.Time { return now }
		snap := obs.buildSnapshot(tabs)
		if len(snap) != 2 {
			t.Fatalf("len(snap) = %d, want 2 (unlabeled worker hidden): %+v", len(snap), snap)
		}
		wantWSLabel := filepath.Base(dirA)
		if snap[0].Workspace != "sp1" || snap[0].WorkspaceLabel != wantWSLabel || snap[0].Cwd != wantA || snap[0].CwdLabel != "" {
			t.Errorf("snap[0] = %+v, want workspace=(sp1, %q) and cwd=(%q, \"\")", snap[0], wantWSLabel, wantA)
		}
		if snap[1].Workspace != "sp1" || snap[1].WorkspaceLabel != wantWSLabel || snap[1].Cwd != wantB || snap[1].CwdLabel != filepath.Base(dirB) {
			t.Errorf("snap[1] = %+v, want workspace=(sp1, %q) and cwd=(%q, %q)", snap[1], wantWSLabel, wantB, filepath.Base(dirB))
		}
	})

	t.Run("zellij keeps workspace empty and propagates cwd to proto.Agent", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "zellij" {
				return []byte(`[{"tab_id":1,"tab_name":"agents","is_focused":true,"pane_cwd":` + strconv.Quote(dirA) + `,"status":{"state":"working"}}]`), nil
			}
			return nil, errors.New("unexpected " + name)
		})
		tabs, err := sampleMuxerTabs(context.Background(), "zellij attach -c tunn")
		if err != nil {
			t.Fatalf("sampleMuxerTabs err = %v", err)
		}
		obs := newAgentObserver("zellij attach -c tunn", hostPriv, io.Discard)
		obs.now = func() time.Time { return now }
		snap := obs.buildSnapshot(tabs)
		if len(snap) != 1 {
			t.Fatalf("len(snap) = %d, want 1: %+v", len(snap), snap)
		}
		if snap[0].Workspace != "" || snap[0].WorkspaceLabel != "" || snap[0].Cwd != wantA || snap[0].CwdLabel != filepath.Base(dirA) {
			t.Errorf("snap[0] = %+v, want empty workspace and cwd=(%q, %q)", snap[0], wantA, filepath.Base(dirA))
		}
	})

	t.Run("multi-session rex propagates native workspace and cwd to proto.Agent", func(t *testing.T) {
		fs := muxertest.NewFakeRexServer(t)
		t.Cleanup(muxer.Close)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:main",
			Label:     "main",
			Blocks: []*muxertest.FakeRexBlock{{
				BlockID: "b1",
				Label:   "api",
				Child:   map[string]any{"name": "bash", "cwd": dirA},
				Records: []map[string]any{{"state": "working", "app": "claude"}},
			}},
		})
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:ci",
			Label:     "ci-jobs",
			Blocks: []*muxertest.FakeRexBlock{{
				BlockID: "b2",
				Label:   "runner",
				Child:   map[string]any{"name": "bash", "cwd": dirB},
				Records: []map[string]any{{"state": "blocked", "kind": "permission", "app": "codex"}},
			}},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})
		tabs, err := sampleMuxerTabs(context.Background(), "rex attach")
		if err != nil {
			t.Fatalf("sampleMuxerTabs err = %v", err)
		}
		obs := newAgentObserver("rex attach", hostPriv, io.Discard)
		obs.now = func() time.Time { return now }
		snap := obs.buildSnapshot(tabs)
		if len(snap) != 2 {
			t.Fatalf("len(snap) = %d, want 2: %+v", len(snap), snap)
		}
		if snap[0].Workspace != "session:main" || snap[0].WorkspaceLabel != "main" || snap[0].Cwd != wantA || snap[0].CwdLabel != filepath.Base(dirA) {
			t.Errorf("snap[0] = %+v, want workspace=(session:main, main) and cwd=(%q, %q)", snap[0], wantA, filepath.Base(dirA))
		}
		if snap[1].Workspace != "session:ci" || snap[1].WorkspaceLabel != "ci-jobs" || snap[1].Cwd != wantB || snap[1].CwdLabel != filepath.Base(dirB) {
			t.Errorf("snap[1] = %+v, want workspace=(session:ci, ci-jobs) and cwd=(%q, %q)", snap[1], wantB, filepath.Base(dirB))
		}
	})

	t.Run("herdr preserves native workspace in proto.Agent", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "herdr" && len(args) >= 2 {
				switch args[0] + " " + args[1] {
				case "tab list":
					return []byte(`{"result":{"tabs":[{"tab_id":"w1:t1","workspace_id":"w1","label":"agents","focused":true}]}}`), nil
				case "workspace list":
					return []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"backend"}]}}`), nil
				case "pane list":
					return []byte(`{"result":{"panes":[{"pane_id":"w1:p1","tab_id":"w1:t1","focused":true,"cwd":` + strconv.Quote(dirA) + `,"status":{"state":"working"}}]}}`), nil
				}
			}
			return nil, errors.New("unexpected " + name)
		})
		tabs, err := sampleMuxerTabs(context.Background(), "herdr")
		if err != nil {
			t.Fatalf("sampleMuxerTabs err = %v", err)
		}
		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		obs.now = func() time.Time { return now }
		snap := obs.buildSnapshot(tabs)
		if len(snap) != 1 || snap[0].Workspace != "w1" || snap[0].WorkspaceLabel != "backend" || snap[0].CwdLabel != filepath.Base(dirA) {
			t.Errorf("herdr snap = %+v, want workspace=w1 label=backend cwdLabel=%q", snap, filepath.Base(dirA))
		}
	})
}

func TestAgentObserverProgressDeduplication(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var progress atomic.Uint32
		progress.Store(40)

		hostPub, hostPriv, _, _ := testEd25519Pair(t)
		recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
		const roomID = "prog-room-1"

		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		obs.setRoom(roomID, "test-node")
		obs.setRecipients(map[string]proto.RecipientKey{recipFP: proto.Ed25519Recipient(recipPub)})
		obs.interval = 20 * time.Millisecond
		obs.debounce = 30 * time.Millisecond
		obs.sample = func(context.Context) ([]Tab, error) {
			// Allocate a fresh *uint8 pointer on every poll to ensure value comparison.
			v := uint8(progress.Load())
			return []Tab{{
				ID:     "p1",
				Title:  "build",
				App:    "claude",
				Status: &AgentStatus{State: "working", Msg: "Compiling", Progress: &v},
			}}, nil
		}
		startObserver(t, ctx, cancel, obs)

		received, _ := attachControlPipe(t, obs)
		m := readCtrlMsg(t, received)
		agents := openTestBlob(t, m.Blob, hostPub, roomID, recipPriv, recipFP)
		if len(agents) != 1 || agents[0].Progress == nil || *agents[0].Progress != 40 {
			t.Fatalf("initial agents = %+v, want progress=40", agents)
		}

		// Same progress value with fresh pointers must NOT trigger a duplicate publish.
		expectNoCtrlMsg(t, received, 90*time.Millisecond)

		// Changing progress value MUST trigger a debounced publish.
		progress.Store(85)
		m = readCtrlMsg(t, received)
		agents = openTestBlob(t, m.Blob, hostPub, roomID, recipPriv, recipFP)
		if len(agents) != 1 || agents[0].Progress == nil || *agents[0].Progress != 85 {
			t.Fatalf("updated agents = %+v, want progress=85", agents)
		}
	})
}

func TestSealAgentsBlobMatchesGoldenVectors(t *testing.T) {
	t.Parallel()
	gv := loadGoldenVectors(t)

	if len(gv.AgentsEnvelope.Valid) == 0 {
		t.Fatal("no agents_envelope.valid vectors found")
	}
	for _, vec := range gv.AgentsEnvelope.Valid {
		t.Run(vec.Name, func(t *testing.T) {
			var rngBuf bytes.Buffer
			rngBuf.Write(mustDecodeHex(t, vec.DEK))
			rngBuf.Write(mustDecodeHex(t, vec.EphSeed))
			rngBuf.Write(mustDecodeHex(t, vec.Nonce))

			blob, ok, err := sealAgentsBlobWithRand(
				vec.ExpectedAgents,
				gv.HostPriv,
				vec.RoomID,
				map[string]proto.RecipientKey{gv.RecipFP: proto.Ed25519Recipient(gv.RecipPub)},
				&rngBuf,
			)
			if err != nil || !ok || blob == nil {
				t.Fatalf("sealAgentsBlobWithRand = (%+v, %v, %v)", blob, ok, err)
			}
			if blob.CT != vec.CT {
				t.Fatalf("ct mismatch:\ngot:  %s\nwant: %s", blob.CT, vec.CT)
			}
			if blob.Sig != vec.Sig {
				t.Fatalf("sig mismatch:\ngot:  %s\nwant: %s", blob.Sig, vec.Sig)
			}
			if blob.Keys[gv.RecipFP] != vec.Keys[gv.RecipFP] {
				t.Fatalf("keys[%s] mismatch:\ngot:  %s\nwant: %s", gv.RecipFP, blob.Keys[gv.RecipFP], vec.Keys[gv.RecipFP])
			}
		})
	}
}

func TestAgentObserverLiveCountsOptInAndToggle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		_, hostPriv, _, _ := testEd25519Pair(t)
		recipPub, _, recipFP, _ := testEd25519Pair(t)

		obs := newAgentObserver("herdr", hostPriv, io.Discard)
		obs.interval = time.Hour // drive publishes via connect/toggle nudges
		obs.debounce = 20 * time.Millisecond
		obs.sample = func(context.Context) ([]Tab, error) {
			return []Tab{
				{ID: "p1", Title: "work-1", Status: &AgentStatus{State: "working"}},
				{ID: "p2", Title: "work-2", Status: &AgentStatus{State: "working"}},
				{ID: "p3", Title: "blk-1", Status: &AgentStatus{State: "blocked", Kind: "permission"}},
				{ID: "p4", Title: "err-1", Status: &AgentStatus{State: "error"}},
				{ID: "p5", Title: "done-1", Status: &AgentStatus{State: "done"}},
				{ID: "p6", Title: "idle-1", Status: &AgentStatus{State: "idle"}},
			}, nil
		}
		startObserver(t, ctx, cancel, obs)

		obs.setRoom("hazy-gecko-59", "gpu")
		obs.setRecipients(map[string]proto.RecipientKey{recipFP: proto.Ed25519Recipient(recipPub)})
		received, _ := attachControlPipe(t, obs)

		// Default off: Counts must be nil.
		m := readCtrlMsg(t, received)
		if m.Type != proto.TypePresence || m.Seq != 1 {
			t.Fatalf("first msg = %+v, want TypeAgents seq=1", m)
		}
		if m.Counters != nil {
			t.Fatalf("default liveCounts off sent non-nil Counts = %+v, want nil", m.Counters)
		}

		// Toggle false -> true: immediately nudges and publishes accurate Counts.
		obs.setLiveCounts(true)
		m = readCtrlMsg(t, received)
		if m.Type != proto.TypePresence || m.Seq != 2 {
			t.Fatalf("second msg = %+v, want TypeAgents seq=2", m)
		}
		want := proto.PresenceCounters{"working": 2, "blocked": 1, "error": 1, "done": 1}
		if m.Counters == nil || !m.Counters.Equal(want) {
			t.Fatalf("liveCounts on sent Counts = %+v, want %+v", m.Counters, want)
		}

		// Setting true again when already true must not spuriously republish.
		obs.setLiveCounts(true)
		expectNoCtrlMsg(t, received, 80*time.Millisecond)

		// Toggle true -> false: immediately nudges and publishes Counts == nil.
		obs.setLiveCounts(false)
		m = readCtrlMsg(t, received)
		if m.Type != proto.TypePresence || m.Seq != 3 {
			t.Fatalf("third msg = %+v, want TypeAgents seq=3", m)
		}
		if m.Counters != nil {
			t.Fatalf("liveCounts off sent non-nil Counts = %+v, want nil", m.Counters)
		}
	})
}

func TestAttachSnippetsStatesCachingPruningAndPerTickBound(t *testing.T) {
	t.Parallel()
	_, hostPriv, _, _ := testEd25519Pair(t)
	obs := newAgentObserver("herdr", hostPriv, io.Discard)

	captures := map[string]int{}
	snippets := map[string]string{
		"blk-1": "Allow rm -rf?\n> Yes",
		"err-1": "exit status 1\nbuild failed",
		"blk-2": "Choose option:\n> 1. Proceed",
		"err-2": "panic: nil pointer dereference",
		"don-1": "All 42 tests passed",
	}
	obs.captureSnippet = func(_ context.Context, tabID string) string {
		captures[tabID]++
		return snippets[tabID]
	}

	// 1. Captures blocked and error; skips working, idle, and done; bounds to
	// maxAlertsPerTick (3) per poll tick and leaves the 4th uncached.
	snap1 := []proto.Agent{
		{Tab: "wrk-1", State: "working", Since: "2026-12-10T10:00:00Z"},
		{Tab: "idl-1", State: "idle", Since: "2026-12-10T10:00:00Z"},
		{Tab: "don-1", State: "done", Since: "2026-12-10T10:00:30Z"},
		{Tab: "blk-1", State: "blocked", Kind: "permission", Since: "2026-12-10T10:01:00Z"},
		{Tab: "err-1", State: "error", Since: "2026-12-10T10:02:00Z"},
		{Tab: "blk-2", State: "blocked", Kind: "question", Since: "2026-12-10T10:03:00Z"},
		{Tab: "err-2", State: "error", Since: "2026-12-10T10:04:00Z"},
	}
	obs.attachSnippets(t.Context(), snap1)

	if snap1[0].Snippet != "" || snap1[1].Snippet != "" || snap1[2].Snippet != "" {
		t.Fatalf("working/idle/done got unexpected snippets: %+v", snap1[:3])
	}
	if snap1[3].Snippet != "Allow rm -rf?\n> Yes" ||
		snap1[4].Snippet != "exit status 1\nbuild failed" ||
		snap1[5].Snippet != "Choose option:\n> 1. Proceed" {
		t.Fatalf("first 3 snippet states = %+v", snap1[3:6])
	}
	if snap1[6].Snippet != "" {
		t.Fatalf("4th tab should be deferred on tick 1, got %q", snap1[6].Snippet)
	}
	if captures["wrk-1"] != 0 || captures["idl-1"] != 0 || captures["don-1"] != 0 || captures["err-2"] != 0 {
		t.Fatalf("unexpected capture counts on tick 1: %+v", captures)
	}

	// 2. Second poll reuses cached snippets for the first 3 and captures the
	// deferred 4th tab; done remains skipped.
	snap2 := []proto.Agent{
		{Tab: "don-1", State: "done", Since: "2026-12-10T10:00:30Z"},
		{Tab: "blk-1", State: "blocked", Kind: "permission", Since: "2026-12-10T10:01:00Z"},
		{Tab: "err-1", State: "error", Since: "2026-12-10T10:02:00Z"},
		{Tab: "blk-2", State: "blocked", Kind: "question", Since: "2026-12-10T10:03:00Z"},
		{Tab: "err-2", State: "error", Since: "2026-12-10T10:04:00Z"},
	}
	obs.attachSnippets(t.Context(), snap2)
	if snap2[0].Snippet != "" || captures["don-1"] != 0 {
		t.Fatalf("done tab unexpectedly captured on tick 2: snippet=%q captures=%d", snap2[0].Snippet, captures["don-1"])
	}
	if snap2[4].Snippet != "panic: nil pointer dereference" {
		t.Fatalf("deferred err-2 snippet on tick 2 = %q, want %q", snap2[4].Snippet, "panic: nil pointer dereference")
	}
	for _, tab := range []string{"blk-1", "err-1", "blk-2", "err-2"} {
		if captures[tab] != 1 {
			t.Fatalf("captures[%s] = %d, want 1", tab, captures[tab])
		}
	}

	// 3. Changing (state, since) re-captures; leaving snippet state (including
	// transitioning to done) or closing a tab prunes its cache entry.
	snippets["blk-1"] = "New question?"
	snap3 := []proto.Agent{
		{Tab: "blk-1", State: "blocked", Kind: "question", Since: "2026-12-10T10:05:00Z"},
		{Tab: "err-1", State: "done", Since: "2026-12-10T10:06:00Z"},
		// blk-2 and err-2 closed
	}
	obs.attachSnippets(t.Context(), snap3)
	if snap3[0].Snippet != "New question?" || captures["blk-1"] != 2 {
		t.Fatalf("updated blk-1 = (%q, captures=%d), want (New question?, 2)", snap3[0].Snippet, captures["blk-1"])
	}
	if snap3[1].Snippet != "" || captures["err-1"] != 1 {
		t.Fatalf("err-1 transitioned to done got snippet=%q captures=%d", snap3[1].Snippet, captures["err-1"])
	}
	if len(obs.snippetCache) != 1 {
		t.Fatalf("snippetCache not pruned: %+v", obs.snippetCache)
	}
	if _, ok := obs.snippetCache["blk-1"]; !ok {
		t.Fatalf("blk-1 missing from snippetCache: %+v", obs.snippetCache)
	}
}

func TestSealAgentsBlobStripsSnippetsBeforeDroppingAgents(t *testing.T) {
	t.Parallel()
	hostPub, hostPriv, _, _ := testEd25519Pair(t)
	recipPub, recipPriv, recipFP, _ := testEd25519Pair(t)
	const roomID = "snippet-cap-room"

	// Build 28 agents, each with a full 300B snippet: with snippets the
	// marshaled blob exceeds MaxAgentsBlobBytes (8 KiB), whereas stripping
	// optional snippets lets all 28 agents fit without dropping a single tab.
	bigSnippet := strings.Repeat("a", proto.MaxAlertSnippetBytes)
	agents := make([]proto.Agent, 28)
	for i := range agents {
		agents[i] = proto.Agent{
			Tab:     fmt.Sprintf("tab-%02d", i),
			Title:   fmt.Sprintf("Agent %02d", i),
			App:     "claude",
			State:   "error",
			Since:   fmt.Sprintf("2026-12-10T10:%02d:00Z", i),
			Snippet: bigSnippet,
		}
	}

	blob, ok, err := sealAgentsBlob(agents, hostPriv, roomID, map[string]proto.RecipientKey{recipFP: proto.Ed25519Recipient(recipPub)})
	if err != nil || !ok || blob == nil {
		t.Fatalf("sealAgentsBlob = (%+v, %v, %v), want ok", blob, ok, err)
	}
	raw, err := json.Marshal(blob)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > proto.MaxPresenceBlobBytes {
		t.Fatalf("marshaled blob = %d bytes, exceeds %d cap", len(raw), proto.MaxPresenceBlobBytes)
	}

	got := openTestBlob(t, blob, hostPub, roomID, recipPriv, recipFP)
	if len(got) != len(agents) {
		t.Fatalf("len(got) = %d, want all %d agents preserved (snippets should be stripped before dropping agents)", len(got), len(agents))
	}
	// Front (highest-urgency) agents should still keep their snippets while
	// tail agents had their snippets stripped to fit the cap.
	if got[0].Snippet == "" {
		t.Fatalf("front agent snippet was unexpectedly stripped")
	}
	if got[len(got)-1].Snippet != "" {
		t.Fatalf("tail agent snippet was not stripped under 8KiB cap")
	}
}

// startObserver runs obs.serve(ctx) in a goroutine and waits for it to exit on
// cleanup before earlier t.Cleanup hooks (such as muxer seam restorations) run.
func startObserver(t *testing.T, ctx context.Context, cancel context.CancelFunc, obs *agentObserver) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		obs.serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// attachControlPipe wires an in-memory net.Pipe control connection to obs,
// spawns a reader goroutine forwarding server-side messages to the returned
// channel, and closes the pipe and joins the reader on test cleanup.
func attachControlPipe(t *testing.T, obs *agentObserver) (<-chan proto.Msg, func()) {
	t.Helper()
	c1, c2 := net.Pipe()
	var closeOnce sync.Once
	closePipe := func() {
		closeOnce.Do(func() {
			_ = c1.Close()
			_ = c2.Close()
		})
	}
	received := make(chan proto.Msg, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv := proto.NewConn(c2)
		for {
			m, err := srv.Recv()
			if err != nil {
				return
			}
			received <- m
		}
	}()
	t.Cleanup(func() {
		closePipe()
		<-done
	})
	obs.setControl(proto.NewConn(c1))
	return received, closePipe
}

func readCtrlMsg(t *testing.T, ch <-chan proto.Msg) proto.Msg {
	t.Helper()
	select {
	case m := <-ch:
		return m
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for control message")
		return proto.Msg{}
	}
}

func expectNoCtrlMsg(t *testing.T, ch <-chan proto.Msg, d time.Duration) {
	t.Helper()
	select {
	case m := <-ch:
		t.Fatalf("unexpected control message: %+v", m)
	case <-time.After(d):
	}
}

type goldenVectors struct {
	HostPriv  ed25519.PrivateKey
	RecipPriv ed25519.PrivateKey
	RecipPub  ed25519.PublicKey
	RecipFP   string

	Identities struct {
		Host struct {
			Seed string `json:"seed"`
		} `json:"host"`
		Recipient struct {
			Seed        string `json:"seed"`
			Fingerprint string `json:"fingerprint"`
		} `json:"recipient"`
	} `json:"identities"`
	AgentsEnvelope struct {
		Valid []struct {
			Name           string            `json:"name"`
			RoomID         string            `json:"room_id"`
			DEK            string            `json:"dek"`
			Nonce          string            `json:"nonce"`
			EphSeed        string            `json:"eph_seed"`
			CT             string            `json:"ct"`
			Sig            string            `json:"sig"`
			Keys           map[string]string `json:"keys"`
			ExpectedAgents []proto.Agent     `json:"expected_agents"`
		} `json:"valid"`
	} `json:"agents_envelope"`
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
	AlertDismiss struct {
		Valid []struct {
			Name   string `json:"name"`
			RoomID string `json:"room_id"`
			ID     string `json:"id"`
			Sig    string `json:"sig"`
		} `json:"valid"`
	} `json:"alert_dismiss"`
}

func mustDecodeHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("decode hex %q: %v", s, err)
	}
	return b
}

func loadGoldenVectors(t *testing.T) goldenVectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "envelopes", "vectors.json"))
	if err != nil {
		t.Fatalf("read golden vectors: %v", err)
	}
	var gv goldenVectors
	if err := json.Unmarshal(raw, &gv); err != nil {
		t.Fatalf("unmarshal golden vectors: %v", err)
	}
	gv.HostPriv = ed25519.NewKeyFromSeed(mustDecodeHex(t, gv.Identities.Host.Seed))
	gv.RecipPriv = ed25519.NewKeyFromSeed(mustDecodeHex(t, gv.Identities.Recipient.Seed))
	gv.RecipPub = gv.RecipPriv.Public().(ed25519.PublicKey)
	sshPub, err := ssh.NewPublicKey(gv.RecipPub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	gv.RecipFP = ssh.FingerprintSHA256(sshPub)
	if gv.RecipFP != gv.Identities.Recipient.Fingerprint {
		t.Fatalf("recipient fp = %q, want %q", gv.RecipFP, gv.Identities.Recipient.Fingerprint)
	}
	return gv
}
