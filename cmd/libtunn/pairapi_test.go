package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
	"tunn.sh/internal/tnet"
)

func testECDSAP384KeyPEM(t *testing.T) string {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

func TestPairStartValidationErrors(t *testing.T) {
	t.Parallel()
	key, _ := testKeyPEM(t)
	ecdsaP384Key := testECDSAP384KeyPEM(t)

	cases := map[string]struct {
		link string
		key  string
	}{
		"empty link":                 {link: "", key: key},
		"whitespace link":            {link: "   ", key: key},
		"bad key pem":                {link: "https://app.tunn.sh/#t=abc", key: "not-a-key"},
		"unsupported ecdsa-p384 key": {link: "https://app.tunn.sh/#t=abc", key: ecdsaP384Key},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := decodeReply(t, pairStart(tc.link, tc.key, "iphone", nil))
			if got["error"] == nil {
				t.Fatalf("pairStart(%s) = %v, want synchronous error", name, got)
			}
			if got["id"] != nil {
				t.Fatalf("pairStart(%s) returned id on error: %v", name, got)
			}
		})
	}
}

func TestPairStartPendingAndWelcome(t *testing.T) {
	t.Cleanup(resetLibtunnClient)
	resetLibtunnClient()
	key, _ := testKeyPEM(t)

	origRunner := pairRunner
	t.Cleanup(func() { pairRunner = origRunner })

	var gotOpts tnet.PairOptions
	pairRunner = func(ctx context.Context, c *tnet.Client, opts tnet.PairOptions) (tnet.Status, error) {
		gotOpts = opts
		if opts.OnPending != nil {
			opts.OnPending("SHA256:testfp")
		}
		return tnet.Status{
			Room:  "ab12",
			Self:  "iphone",
			Relay: "relay.example.com:2222",
		}, nil
	}

	events := make(chan string, 4)
	reply := decodeReply(t, pairStart("  https://app.tunn.sh/#t=secret123  ", key, "iphone", func(msg string) bool {
		events <- msg
		return true
	}))
	id, _ := reply["id"].(string)
	if !strings.HasPrefix(id, "p") {
		t.Fatalf("pairStart reply = %v, want id starting with p", reply)
	}

	pending := decodeReply(t, <-events)
	if !sameReply(pending, map[string]any{"type": "pending", "fingerprint": "SHA256:testfp"}) {
		t.Fatalf("pending event = %v", pending)
	}

	welcome := decodeReply(t, <-events)
	wantWelcome := map[string]any{
		"type": "welcome",
		"room": "ab12",
		"name": "iphone",
		"jump": "relay.example.com:2222",
	}
	if !sameReply(welcome, wantWelcome) {
		t.Fatalf("welcome event = %v, want %v", welcome, wantWelcome)
	}

	if gotOpts.Link != "https://app.tunn.sh/#t=secret123" || gotOpts.Label != "iphone" {
		t.Fatalf("opts = %+v", gotOpts)
	}
	// Must not mutate the shared libtunnClient.
	if libtunnCurrentClient() != nil {
		t.Fatal("pairStart unexpectedly mutated shared libtunnClient")
	}
}

func TestPairStartWelcomeOmitsEmptyJump(t *testing.T) {
	key, _ := testKeyPEM(t)

	origRunner := pairRunner
	t.Cleanup(func() { pairRunner = origRunner })
	pairRunner = func(ctx context.Context, c *tnet.Client, opts tnet.PairOptions) (tnet.Status, error) {
		return tnet.Status{Room: "ab12", Self: "macos"}, nil
	}

	events := make(chan string, 2)
	reply := decodeReply(t, pairStart("https://app.tunn.sh/#t=secret", key, "macos", func(msg string) bool {
		events <- msg
		return true
	}))
	if reply["id"] == nil {
		t.Fatalf("pairStart reply = %v, want id", reply)
	}

	welcome := decodeReply(t, <-events)
	want := map[string]any{"type": "welcome", "room": "ab12", "name": "macos"}
	if !sameReply(welcome, want) {
		t.Fatalf("welcome event = %v, want %v", welcome, want)
	}
}

func TestPairStartErrors(t *testing.T) {
	key, _ := testKeyPEM(t)

	origRunner := pairRunner
	t.Cleanup(func() { pairRunner = origRunner })

	cases := []struct {
		name string
		err  error
		want map[string]any
	}{
		{
			name: "pair error with code",
			err:  &tnet.PairError{Code: "pairing", Message: "pairing link expired"},
			want: map[string]any{"type": "error", "code": "pairing", "error": "pairing link expired"},
		},
		{
			name: "pair error without code",
			err:  &tnet.PairError{Message: "denied"},
			want: map[string]any{"type": "error", "error": "denied"},
		},
		{
			name: "generic error",
			err:  errors.New("dial tcp: refused"),
			want: map[string]any{"type": "error", "error": "dial tcp: refused"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pairRunner = func(ctx context.Context, c *tnet.Client, opts tnet.PairOptions) (tnet.Status, error) {
				return tnet.Status{}, tc.err
			}
			events := make(chan string, 2)
			reply := decodeReply(t, pairStart("https://app.tunn.sh/#t=abc", key, "iphone", func(msg string) bool {
				events <- msg
				return true
			}))
			if reply["id"] == nil {
				t.Fatalf("pairStart reply = %v, want id", reply)
			}
			got := decodeReply(t, <-events)
			if !sameReply(got, tc.want) {
				t.Fatalf("error event = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPairStopCancelsAndIsIdempotent(t *testing.T) {
	key, _ := testKeyPEM(t)

	origRunner := pairRunner
	t.Cleanup(func() { pairRunner = origRunner })

	started := make(chan struct{})
	pairRunner = func(ctx context.Context, c *tnet.Client, opts tnet.PairOptions) (tnet.Status, error) {
		close(started)
		<-ctx.Done()
		return tnet.Status{}, ctx.Err()
	}

	events := make(chan string, 2)
	reply := decodeReply(t, pairStart("https://app.tunn.sh/#t=abc", key, "iphone", func(msg string) bool {
		events <- msg
		return true
	}))
	id, _ := reply["id"].(string)
	if id == "" {
		t.Fatalf("pairStart reply = %v, want id", reply)
	}

	<-started
	pairStop(id)
	// Idempotent second call and unknown id must not panic.
	pairStop(id)
	pairStop("unknown-id")

	select {
	case msg := <-events:
		got := decodeReply(t, msg)
		want := map[string]any{
			"type":      "error",
			"error":     "Pairing cancelled.",
			"cancelled": true,
		}
		if !sameReply(got, want) {
			t.Fatalf("cancel event = %v, want %v", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cancelled error event")
	}

	// Map entry must be cleaned up.
	pairMu.Lock()
	_, exists := pairCancels[id]
	pairMu.Unlock()
	if exists {
		t.Fatalf("pairCancels still contains %q after stop", id)
	}
}

func TestPairStartEndToEndAgainstEdgeHTTP(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	_, adminPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	adminSigner, err := ssh.NewSignerFromKey(adminPriv)
	if err != nil {
		t.Fatal(err)
	}
	room, err := st.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	reg := pair.New()
	srv := httptest.NewServer(edgehttp.New(edgehttp.Config{
		Mesh:    m,
		Pair:    reg,
		Origins: []string{"https://app.tunn.sh"},
		Jump:    "jump.example:2222",
	}).Handler())
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	link := reg.Create(room.ID, pair.KindDevice)
	rawLink := "https://app.tunn.sh/#t=" + url.QueryEscape(link.Secret) + "&relay=" + url.QueryEscape(wsURL)

	keyPEM, _ := testKeyPEM(t)

	var mu sync.Mutex
	var events []map[string]any
	pendingCh := make(chan string, 1)
	welcomeCh := make(chan map[string]any, 1)

	reply := decodeReply(t, pairStart(rawLink, keyPEM, "My iPhone", func(msg string) bool {
		ev := decodeReply(t, msg)
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		switch ev["type"] {
		case "pending":
			fp, _ := ev["fingerprint"].(string)
			pendingCh <- fp
		case "welcome":
			welcomeCh <- ev
		case "error":
			t.Errorf("unexpected error event: %v", ev)
		}
		return true
	}))
	id, _ := reply["id"].(string)
	if id == "" {
		t.Fatalf("pairStart reply = %v, want id", reply)
	}
	t.Cleanup(func() { pairStop(id) })

	select {
	case fp := <-pendingCh:
		if !strings.HasPrefix(fp, "SHA256:") {
			t.Fatalf("pending fingerprint = %q, want SHA256:...", fp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pending event")
	}

	if err := link.Approve(func(cl pair.Claim) (string, error) {
		dev, err := m.EnrollDevice(room.ID, cl.Key, cl.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	select {
	case welcome := <-welcomeCh:
		want := map[string]any{
			"type": "welcome",
			"room": room.ID,
			"name": "my-iphone",
			"jump": "jump.example:2222",
		}
		if !sameReply(welcome, want) {
			t.Fatalf("welcome = %v, want %v", welcome, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for welcome event")
	}
}

func TestPairStartEndToEndOmitsJumpWhenRelayOmitsJump(t *testing.T) {
	t.Parallel()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	_, adminPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	adminSigner, err := ssh.NewSignerFromKey(adminPriv)
	if err != nil {
		t.Fatal(err)
	}
	room, err := st.CreateRoom(store.KeyString(adminSigner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	reg := pair.New()
	srv := httptest.NewServer(edgehttp.New(edgehttp.Config{
		Mesh:    m,
		Pair:    reg,
		Origins: []string{"https://app.tunn.sh"},
		Jump:    "",
	}).Handler())
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	link := reg.Create(room.ID, pair.KindDevice)
	rawLink := "https://app.tunn.sh/#t=" + url.QueryEscape(link.Secret) + "&relay=" + url.QueryEscape(wsURL)

	keyPEM, _ := testKeyPEM(t)
	pendingCh := make(chan string, 1)
	welcomeCh := make(chan map[string]any, 1)

	reply := decodeReply(t, pairStart(rawLink, keyPEM, "My iPhone", func(msg string) bool {
		ev := decodeReply(t, msg)
		switch ev["type"] {
		case "pending":
			fp, _ := ev["fingerprint"].(string)
			pendingCh <- fp
		case "welcome":
			welcomeCh <- ev
		case "error":
			t.Errorf("unexpected error event: %v", ev)
		}
		return true
	}))
	id, _ := reply["id"].(string)
	if id == "" {
		t.Fatalf("pairStart reply = %v, want id", reply)
	}
	t.Cleanup(func() { pairStop(id) })

	select {
	case <-pendingCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pending event")
	}

	if err := link.Approve(func(cl pair.Claim) (string, error) {
		dev, err := m.EnrollDevice(room.ID, cl.Key, cl.Label)
		return dev.Name, err
	}); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	select {
	case welcome := <-welcomeCh:
		want := map[string]any{
			"type": "welcome",
			"room": room.ID,
			"name": "my-iphone",
		}
		if !sameReply(welcome, want) {
			t.Fatalf("welcome = %v, want %v (jump must be omitted when relay omits jump)", welcome, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for welcome event")
	}
}
