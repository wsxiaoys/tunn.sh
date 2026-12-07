package push

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func newTestP8Key(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return key, pemStr
}

func verifyES256JWT(t *testing.T, tok string, pub *ecdsa.PublicKey, wantKid, wantIss string) int64 {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt parts = %d, want 3", len(parts))
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode jwt header: %v", err)
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("unmarshal jwt header: %v", err)
	}
	if hdr.Alg != "ES256" || hdr.Kid != wantKid || hdr.Typ != "JWT" {
		t.Fatalf("jwt header = %+v, want alg=ES256 kid=%q typ=JWT", hdr, wantKid)
	}

	claimBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode jwt claims: %v", err)
	}
	var claims struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
	}
	if err := json.Unmarshal(claimBytes, &claims); err != nil {
		t.Fatalf("unmarshal jwt claims: %v", err)
	}
	if claims.Iss != wantIss {
		t.Fatalf("jwt iss = %q, want %q", claims.Iss, wantIss)
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigBytes) != 64 {
		t.Fatalf("jwt sig len = %d, err = %v", len(sigBytes), err)
	}
	r := new(big.Int).SetBytes(sigBytes[:32])
	s := new(big.Int).SetBytes(sigBytes[32:])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, digest[:], r, s) {
		t.Fatal("jwt ES256 signature verification failed")
	}
	return claims.Iat
}

type memRegistry struct {
	mu  sync.Mutex
	eps map[string]store.PushEndpoint
}

func newMemRegistry() *memRegistry {
	return &memRegistry{eps: map[string]store.PushEndpoint{}}
}

func (r *memRegistry) PutPushEndpoint(ep store.PushEndpoint) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.eps[ep.FP] = ep
	return nil
}

func (r *memRegistry) GetPushEndpoint(fp string) (store.PushEndpoint, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ep, ok := r.eps[fp]
	return ep, ok, nil
}

func (r *memRegistry) DeletePushEndpoint(fp string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.eps, fp)
	return nil
}

func TestAPNsPush200HeadersBodyAndBase64Key(t *testing.T) {
	key, pemStr := newTestP8Key(t)
	b64Key := base64.StdEncoding.EncodeToString([]byte(pemStr))

	var gotPath string
	var gotHeaders http.Header
	var gotBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		var buf [8192]byte
		n, _ := r.Body.Read(buf[:])
		gotBody = append([]byte(nil), buf[:n]...)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	fixedNow := time.Unix(1700000000, 0)
	apns, err := NewAPNs(Config{
		KeyID:    "KEY1234567",
		TeamID:   "TEAM123456",
		BundleID: "sh.tunn.app",
		KeyP8:    b64Key,
		BaseURL:  srv.URL,
		Now:      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewAPNs(base64 p8): %v", err)
	}

	targetFP := "SHA256:target-fp"
	otherDEK := "other-recipient-wrapped-dek-must-not-appear"
	ep := Endpoint{
		FP:          targetFP,
		Platform:    "ios",
		Env:         "prod",
		Token:       "deadbeef0123456789abcdef",
		Room:        "hazy-gecko-59",
		Node:        "gpu",
		HostEd25519: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey",
	}
	// Untrimmed envelope with 2 keys must be rejected by Push.
	untrimmed := &proto.AlertEnvelope{
		ID:   "alert-id-1",
		CT:   "Y2lwaGVydGV4dA==",
		Sig:  "c2lnbmF0dXJl",
		Keys: map[string]string{targetFP: "target-dek", "SHA256:other": otherDEK},
	}
	if err := apns.Push(context.Background(), ep, untrimmed); err == nil {
		t.Fatal("expected Push to reject untrimmed envelope with 2 keys")
	}

	// Trimmed envelope succeeds.
	trimmed := &proto.AlertEnvelope{
		ID:   "alert-id-1",
		CT:   "Y2lwaGVydGV4dA==",
		Sig:  "c2lnbmF0dXJl",
		Keys: map[string]string{targetFP: "target-dek"},
	}
	if err := apns.Push(context.Background(), ep, trimmed); err != nil {
		t.Fatalf("Push: %v", err)
	}

	if gotPath != "/3/device/"+ep.Token {
		t.Fatalf("path = %q, want %q", gotPath, "/3/device/"+ep.Token)
	}
	auth := gotHeaders.Get("authorization")
	if !strings.HasPrefix(auth, "bearer ") {
		t.Fatalf("authorization = %q, want bearer <jwt>", auth)
	}
	iat := verifyES256JWT(t, strings.TrimPrefix(auth, "bearer "), &key.PublicKey, "KEY1234567", "TEAM123456")
	if iat != fixedNow.Unix() {
		t.Fatalf("jwt iat = %d, want %d", iat, fixedNow.Unix())
	}
	if got := gotHeaders.Get("apns-topic"); got != "sh.tunn.app" {
		t.Fatalf("apns-topic = %q, want sh.tunn.app", got)
	}
	if got := gotHeaders.Get("apns-push-type"); got != "alert" {
		t.Fatalf("apns-push-type = %q, want alert", got)
	}
	if got := gotHeaders.Get("apns-priority"); got != "10" {
		t.Fatalf("apns-priority = %q, want 10", got)
	}
	if got := gotHeaders.Get("apns-collapse-id"); got != "alert-id-1" {
		t.Fatalf("apns-collapse-id = %q, want alert-id-1", got)
	}

	if strings.Contains(string(gotBody), otherDEK) {
		t.Fatalf("other recipient DEK leaked into body: %s", string(gotBody))
	}

	var decoded map[string]any
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	aps := decoded["aps"].(map[string]any)
	alert := aps["alert"].(map[string]any)
	if alert["title"] != "tunn.sh" || alert["body"] != "An agent needs your attention" {
		t.Fatalf("aps.alert = %+v", alert)
	}
	if aps["mutable-content"] != float64(1) || aps["sound"] != "default" || aps["interruption-level"] != "active" {
		t.Fatalf("aps = %+v", aps)
	}
	tunn := decoded["tunn"].(map[string]any)
	if tunn["v"] != float64(1) ||
		tunn["id"] != "alert-id-1" ||
		tunn["room"] != "hazy-gecko-59" ||
		tunn["node"] != "gpu" ||
		tunn["host_ed25519"] != ep.HostEd25519 ||
		tunn["ct"] != "Y2lwaGVydGV4dA==" ||
		tunn["sig"] != "c2lnbmF0dXJl" ||
		tunn["key"] != "target-dek" {
		t.Fatalf("tunn = %+v", tunn)
	}
	if _, hasKeys := tunn["keys"]; hasKeys {
		t.Fatalf("tunn payload must carry singular key, not keys map: %+v", tunn)
	}
}

type doneProvider struct {
	inner Provider
	done  chan struct{}
}

func (d *doneProvider) Push(ctx context.Context, ep Endpoint, env *proto.AlertEnvelope) error {
	err := d.inner.Push(ctx, ep, env)
	d.done <- struct{}{}
	return err
}

func (d *doneProvider) Dismiss(ctx context.Context, ep Endpoint, dismiss *proto.AlertDismiss) error {
	err := d.inner.Dismiss(ctx, ep, dismiss)
	d.done <- struct{}{}
	return err
}

func TestAPNsPruneOn410And400BadDeviceToken(t *testing.T) {
	_, pemStr := newTestP8Key(t)

	cases := []struct {
		name       string
		status     int
		body       string
		reregister bool
		wantRemain bool
	}{
		{
			name:       "410 Unregistered deletes matching token",
			status:     http.StatusGone,
			body:       `{"reason":"Unregistered"}`,
			reregister: false,
			wantRemain: false,
		},
		{
			name:       "400 BadDeviceToken deletes matching token",
			status:     http.StatusBadRequest,
			body:       `{"reason":"BadDeviceToken"}`,
			reregister: false,
			wantRemain: false,
		},
		{
			name:       "410 does NOT delete re-registered newer token",
			status:     http.StatusGone,
			body:       `{"reason":"Unregistered"}`,
			reregister: true,
			wantRemain: true,
		},
		{
			name:       "400 BadDeviceToken does NOT delete re-registered newer token",
			status:     http.StatusBadRequest,
			body:       `{"reason":"BadDeviceToken"}`,
			reregister: true,
			wantRemain: true,
		},
		{
			name:       "400 BadTopic does NOT delete token",
			status:     http.StatusBadRequest,
			body:       `{"reason":"BadTopic"}`,
			reregister: false,
			wantRemain: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := newMemRegistry()
			fp := "SHA256:app-fp"
			oldTok := "aaaa1111"
			newTok := "bbbb2222"

			_ = reg.PutPushEndpoint(store.PushEndpoint{
				FP:       fp,
				RoomID:   "room-1",
				Platform: "ios",
				Env:      "sandbox",
				Token:    oldTok,
			})

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.reregister {
					// Simulate app re-registering a fresh token before APNs responds.
					_ = reg.PutPushEndpoint(store.PushEndpoint{
						FP:       fp,
						RoomID:   "room-1",
						Platform: "ios",
						Env:      "sandbox",
						Token:    newTok,
					})
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			apns, err := NewAPNs(Config{
				KeyID:    "KEY1",
				TeamID:   "TEAM1",
				BundleID: "sh.tunn.app",
				KeyP8:    pemStr,
				BaseURL:  srv.URL,
			})
			if err != nil {
				t.Fatal(err)
			}
			pushDone := make(chan struct{}, 1)
			sender := NewSender(&doneProvider{inner: apns, done: pushDone}, reg, SenderOptions{Workers: 1, QueueSize: 4})
			defer sender.Close()

			ok := sender.Enqueue(Endpoint{
				FP:       fp,
				Platform: "ios",
				Env:      "sandbox",
				Token:    oldTok,
				Room:     "room-1",
				Node:     "gpu",
			}, &proto.AlertEnvelope{
				ID:   "id-1",
				CT:   "ct",
				Sig:  "sig",
				Keys: map[string]string{fp: "dek"},
			})
			if !ok {
				t.Fatal("Enqueue returned false")
			}

			select {
			case <-pushDone:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for APNs push to complete")
			}
			// Wait for worker to finish pruning and exit.
			sender.Close()

			got, found, err := reg.GetPushEndpoint(fp)
			if err != nil {
				t.Fatal(err)
			}
			if found != tc.wantRemain {
				t.Fatalf("found = %v, want %v (record=%+v)", found, tc.wantRemain, got)
			}
			if tc.reregister && got.Token != newTok {
				t.Fatalf("stored token = %q, want %q", got.Token, newTok)
			}
		})
	}
}

func TestSenderPerTokenRateLimitDropsOverBudget(t *testing.T) {
	_, pemStr := newTestP8Key(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	apns, err := NewAPNs(Config{
		KeyID:    "KEY1",
		TeamID:   "TEAM1",
		BundleID: "sh.tunn.app",
		KeyP8:    pemStr,
		BaseURL:  srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	curTime := time.Unix(1700000000, 0)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curTime
	}

	sender := NewSender(apns, nil, SenderOptions{
		Workers:   2,
		QueueSize: 32,
		Now:       nowFn,
	})
	defer sender.Close()

	fp := "SHA256:app-fp"
	ep := Endpoint{FP: fp, Platform: "ios", Env: "prod", Token: "tok-1", Room: "r", Node: "n"}
	env := &proto.AlertEnvelope{ID: "id", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}}

	// Burst is 5: first 5 succeed, next 3 drop immediately.
	for i := range 5 {
		if !sender.Enqueue(ep, env) {
			t.Fatalf("send %d unexpectedly dropped", i)
		}
	}
	for i := range 3 {
		if sender.Enqueue(ep, env) {
			t.Fatalf("over-budget send %d unexpectedly accepted", i)
		}
	}
	_, rateDrops := sender.Dropped()
	if rateDrops != 3 {
		t.Fatalf("rateDrops = %d, want 3", rateDrops)
	}

	// A different token has its own independent bucket.
	ep2 := ep
	ep2.Token = "tok-2"
	if !sender.Enqueue(ep2, env) {
		t.Fatal("different token unexpectedly rate-limited")
	}

	// Advancing clock by 5s refills 1 token for tok-1.
	mu.Lock()
	curTime = curTime.Add(5 * time.Second)
	mu.Unlock()
	if !sender.Enqueue(ep, env) {
		t.Fatal("token did not refill after 5s")
	}
	if sender.Enqueue(ep, env) {
		t.Fatal("second send after 5s unexpectedly accepted")
	}
}

func TestAPNsJWTRotation(t *testing.T) {
	key, pemStr := newTestP8Key(t)

	var mu sync.Mutex
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, strings.TrimPrefix(r.Header.Get("authorization"), "bearer "))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	curTime := time.Unix(1700000000, 0)
	apns, err := NewAPNs(Config{
		KeyID:    "KEYROT",
		TeamID:   "TEAMROT",
		BundleID: "sh.tunn.app",
		KeyP8:    pemStr,
		BaseURL:  srv.URL,
		Now:      func() time.Time { return curTime },
	})
	if err != nil {
		t.Fatal(err)
	}

	fp := "SHA256:app"
	ep := Endpoint{FP: fp, Platform: "ios", Env: "prod", Token: "tok", Room: "r", Node: "n"}
	env := &proto.AlertEnvelope{ID: "id", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}}

	if err := apns.Push(context.Background(), ep, env); err != nil {
		t.Fatal(err)
	}
	// 49 minutes later: cached JWT must be reused.
	curTime = curTime.Add(49 * time.Minute)
	if err := apns.Push(context.Background(), ep, env); err != nil {
		t.Fatal(err)
	}
	// 50 minutes after initial issue: JWT must rotate.
	curTime = curTime.Add(1 * time.Minute)
	if err := apns.Push(context.Background(), ep, env); err != nil {
		t.Fatal(err)
	}

	if len(tokens) != 3 {
		t.Fatalf("got %d tokens, want 3", len(tokens))
	}
	if tokens[0] != tokens[1] {
		t.Fatal("expected JWT to be cached within 50m window")
	}
	if tokens[1] == tokens[2] {
		t.Fatal("expected JWT to rotate after 50m window")
	}
	iat0 := verifyES256JWT(t, tokens[0], &key.PublicKey, "KEYROT", "TEAMROT")
	iat2 := verifyES256JWT(t, tokens[2], &key.PublicKey, "KEYROT", "TEAMROT")
	if iat2 != iat0+int64((50*time.Minute)/time.Second) {
		t.Fatalf("rotated iat = %d, want %d", iat2, iat0+3000)
	}
}

func TestAPNsNoPlaintextLeakInRequest(t *testing.T) {
	_, pemStr := newTestP8Key(t)

	// Seal a realistic alert payload containing sensitive title/tab/workspace/msg.
	secretTitle := "SUPER-SECRET-AGENT-TITLE"
	secretTab := "secret-tmux-tab-42"
	secretWorkspace := "/home/alice/secret-workspace"
	secretMsg := "Approve rm -rf production database?"

	plaintext, err := json.Marshal(proto.AlertPayload{
		V: proto.AlertPayloadVersion,
		Agent: proto.Agent{
			Tab:       secretTab,
			Title:     secretTitle,
			Workspace: secretWorkspace,
			Kind:      "claude",
			State:     "waiting",
			Msg:       secretMsg,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var dek [chacha20poly1305.KeySize]byte
	if _, err := rand.Read(dek[:]); err != nil {
		t.Fatal(err)
	}
	aead, err := chacha20poly1305.New(dek[:])
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	sealed := aead.Seal(nonce, nonce, plaintext, nil)

	var dumped string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := httputil.DumpRequest(r, true)
		if err != nil {
			t.Errorf("DumpRequest: %v", err)
		}
		dumped = string(raw)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	apns, err := NewAPNs(Config{
		KeyID:    "KEY1",
		TeamID:   "TEAM1",
		BundleID: "sh.tunn.app",
		KeyP8:    pemStr,
		BaseURL:  srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	fp := "SHA256:app-fp"
	ep := Endpoint{
		FP:          fp,
		Platform:    "ios",
		Env:         "prod",
		Token:       "deadbeef",
		Room:        "hazy-gecko-59",
		Node:        "gpu",
		HostEd25519: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest",
	}
	env := &proto.AlertEnvelope{
		ID:   proto.AlertID("hazy-gecko-59", "gpu", secretTab, "waiting", "2026-01-01T00:00:00Z"),
		CT:   base64.StdEncoding.EncodeToString(sealed),
		Sig:  "c2ln",
		Keys: map[string]string{fp: "wrapped-dek"},
	}
	if err := apns.Push(context.Background(), ep, env); err != nil {
		t.Fatal(err)
	}

	for _, forbidden := range []string{secretTitle, secretTab, secretWorkspace, secretMsg, "claude"} {
		if strings.Contains(dumped, forbidden) {
			t.Fatalf("plaintext %q leaked into outgoing APNs request:\n%s", forbidden, dumped)
		}
	}
}

func TestNewFromEnvUnsetReturnsRealNilProvider(t *testing.T) {
	t.Setenv("TUNN_APNS_KEY_ID", "")
	t.Setenv("TUNN_APNS_TEAM_ID", "")
	t.Setenv("TUNN_APNS_BUNDLE_ID", "")
	t.Setenv("TUNN_APNS_KEY_P8", "")
	t.Setenv("TUNN_FCM_SERVICE_ACCOUNT_JSON", "")
	t.Setenv("TUNN_FCM_PROJECT_ID", "")

	prov, err := NewFromEnv()
	if err != nil {
		t.Fatalf("NewFromEnv() error = %v, want nil", err)
	}
	if prov != nil {
		t.Fatalf("NewFromEnv() = %#v, want real nil interface", prov)
	}
	if sender := NewSender(prov, nil, SenderOptions{}); sender != nil {
		t.Fatalf("NewSender(nil) = %#v, want nil", sender)
	}

	// Partial env (one missing) also disables push cleanly.
	t.Setenv("TUNN_APNS_KEY_ID", "KEY1")
	t.Setenv("TUNN_APNS_TEAM_ID", "TEAM1")
	t.Setenv("TUNN_APNS_BUNDLE_ID", "sh.tunn.app")
	prov, err = NewFromEnv()
	if err != nil || prov != nil {
		t.Fatalf("partial env NewFromEnv() = (%#v, %v), want (nil, nil)", prov, err)
	}
}

type blockingProvider struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingProvider) Push(ctx context.Context, _ Endpoint, _ *proto.AlertEnvelope) error {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *blockingProvider) Dismiss(ctx context.Context, _ Endpoint, _ *proto.AlertDismiss) error {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestSenderBoundedQueueBackpressure(t *testing.T) {
	bp := &blockingProvider{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	sender := NewSender(bp, nil, SenderOptions{Workers: 1, QueueSize: 2, Burst: 100})
	defer func() {
		close(bp.release)
		sender.Close()
	}()

	fp := "SHA256:app"
	env := &proto.AlertEnvelope{ID: "id", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}}
	ep := Endpoint{FP: fp, Platform: "ios", Env: "prod", Token: "tok-1", Room: "r", Node: "n"}

	// First job is picked up by the single worker and blocks inside Push.
	if !sender.Enqueue(ep, env) {
		t.Fatal("first Enqueue failed")
	}
	select {
	case <-bp.started:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	// Next 2 jobs fill the bounded queue of size 2.
	if !sender.Enqueue(ep, env) || !sender.Enqueue(ep, env) {
		t.Fatal("expected queue to accept 2 buffered jobs")
	}
	// Next 2 jobs must drop immediately without blocking.
	if sender.Enqueue(ep, env) || sender.Enqueue(ep, env) {
		t.Fatal("expected full queue to drop overflow jobs")
	}
	qDrops, rDrops := sender.Dropped()
	if qDrops != 2 || rDrops != 0 {
		t.Fatalf("Dropped() = (queue=%d, rate=%d), want (2, 0)", qDrops, rDrops)
	}
}

func TestAPNsDismissHeadersBodyCollapseIDAndNoPlaintext(t *testing.T) {
	key, pemStr := newTestP8Key(t)

	var gotPath string
	var gotHeaders http.Header
	var gotBody []byte
	var dumped string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		raw, err := httputil.DumpRequest(r, true)
		if err != nil {
			t.Errorf("DumpRequest: %v", err)
		}
		dumped = string(raw)
		var buf [4096]byte
		n, _ := r.Body.Read(buf[:])
		gotBody = append([]byte(nil), buf[:n]...)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	fixedNow := time.Unix(1700000100, 0)
	apns, err := NewAPNs(Config{
		KeyID:    "KEY1234567",
		TeamID:   "TEAM123456",
		BundleID: "sh.tunn.app",
		KeyP8:    pemStr,
		BaseURL:  srv.URL,
		Now:      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatal(err)
	}

	ep := Endpoint{
		FP:       "SHA256:app-fp",
		Platform: "ios",
		Env:      "prod",
		Token:    "deadbeef0123456789abcdef",
		Room:     "hazy-gecko-59",
		Node:     "workstation-a",
	}

	// Invalid dismisses are rejected without hitting APNs.
	if err := apns.Dismiss(context.Background(), ep, nil); err == nil {
		t.Fatal("expected Dismiss(nil) error")
	}
	if err := apns.Dismiss(context.Background(), ep, &proto.AlertDismiss{ID: "id-1", Sig: ""}); err == nil {
		t.Fatal("expected Dismiss(empty sig) error")
	}

	d := &proto.AlertDismiss{
		ID:  "bd17c39f99982252eeb5cc7202ea81e8",
		Sig: "c2lnbmF0dXJl",
	}
	if err := apns.Dismiss(context.Background(), ep, d); err != nil {
		t.Fatalf("Dismiss: %v", err)
	}

	if gotPath != "/3/device/"+ep.Token {
		t.Fatalf("path = %q, want %q", gotPath, "/3/device/"+ep.Token)
	}
	auth := gotHeaders.Get("authorization")
	if !strings.HasPrefix(auth, "bearer ") {
		t.Fatalf("authorization = %q, want bearer <jwt>", auth)
	}
	_ = verifyES256JWT(t, strings.TrimPrefix(auth, "bearer "), &key.PublicKey, "KEY1234567", "TEAM123456")
	if got := gotHeaders.Get("apns-topic"); got != "sh.tunn.app" {
		t.Fatalf("apns-topic = %q, want sh.tunn.app", got)
	}
	if got := gotHeaders.Get("apns-push-type"); got != "background" {
		t.Fatalf("apns-push-type = %q, want background", got)
	}
	if got := gotHeaders.Get("apns-priority"); got != "5" {
		t.Fatalf("apns-priority = %q, want 5", got)
	}
	if got := gotHeaders.Get("apns-collapse-id"); got != "dismiss:"+d.ID {
		t.Fatalf("apns-collapse-id = %q, want dismiss:%s", got, d.ID)
	}

	var decoded map[string]any
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	aps := decoded["aps"].(map[string]any)
	if aps["content-available"] != float64(1) {
		t.Fatalf("aps = %+v, want content-available=1", aps)
	}
	for _, forbidden := range []string{"alert", "sound", "badge", "mutable-content"} {
		if _, exists := aps[forbidden]; exists {
			t.Fatalf("background dismiss aps must not contain %q: %+v", forbidden, aps)
		}
	}
	tunn := decoded["tunn"].(map[string]any)
	if tunn["v"] != float64(1) ||
		tunn["action"] != "dismiss" ||
		tunn["id"] != d.ID ||
		tunn["room"] != ep.Room ||
		tunn["node"] != ep.Node ||
		tunn["sig"] != d.Sig {
		t.Fatalf("tunn = %+v", tunn)
	}
	if len(tunn) != 6 {
		t.Fatalf("unexpected extra fields in dismiss tunn payload: %+v", tunn)
	}
	for _, forbidden := range []string{"ct", "key", "keys", "tab", "cwd", "title"} {
		if strings.Contains(string(gotBody), `"`+forbidden+`"`) {
			t.Fatalf("dismiss body leaked field %q: %s", forbidden, dumped)
		}
	}

	// 64-byte alert ID: "dismiss:" + id would exceed APNs 64-byte collapse-id cap,
	// so Dismiss must fall back to raw d.ID.
	longID := strings.Repeat("a", proto.MaxAlertIDBytes)
	if err := apns.Dismiss(context.Background(), ep, &proto.AlertDismiss{ID: longID, Sig: "c2ln"}); err != nil {
		t.Fatalf("Dismiss(64B id): %v", err)
	}
	if got := gotHeaders.Get("apns-collapse-id"); got != longID || len(got) > 64 {
		t.Fatalf("apns-collapse-id for 64B id = %q (len %d), want %q", got, len(got), longID)
	}
}

func TestSenderDismissPruneAndIndependentRateLimit(t *testing.T) {
	_, pemStr := newTestP8Key(t)

	// 1. 410 Unregistered on Dismiss prunes the stale token.
	reg := newMemRegistry()
	fp := "SHA256:app-dismiss"
	_ = reg.PutPushEndpoint(store.PushEndpoint{
		FP:       fp,
		RoomID:   "room-1",
		Platform: "ios",
		Env:      "sandbox",
		Token:    "stale-tok",
	})
	srv410 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"reason":"Unregistered"}`))
	}))
	defer srv410.Close()

	apns410, err := NewAPNs(Config{
		KeyID:    "KEY1",
		TeamID:   "TEAM1",
		BundleID: "sh.tunn.app",
		KeyP8:    pemStr,
		BaseURL:  srv410.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 1)
	sender410 := NewSender(&doneProvider{inner: apns410, done: done}, reg, SenderOptions{Workers: 1, QueueSize: 4})
	if !sender410.EnqueueDismiss(Endpoint{
		FP: fp, Platform: "ios", Env: "sandbox", Token: "stale-tok", Room: "room-1", Node: "workstation-a",
	}, &proto.AlertDismiss{ID: "id-1", Sig: "sig-1"}) {
		t.Fatal("EnqueueDismiss returned false")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Dismiss delivery")
	}
	sender410.Close()
	if _, found, _ := reg.GetPushEndpoint(fp); found {
		t.Fatal("expected 410 on Dismiss to prune stale token")
	}

	// 2. Alert and Dismiss buckets are independent (exhausting one does not starve the other).
	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srvOK.Close()
	apnsOK, err := NewAPNs(Config{
		KeyID:    "KEY1",
		TeamID:   "TEAM1",
		BundleID: "sh.tunn.app",
		KeyP8:    pemStr,
		BaseURL:  srvOK.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	curTime := time.Unix(1700000000, 0)
	sender := NewSender(apnsOK, nil, SenderOptions{
		Workers:   2,
		QueueSize: 64,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return curTime
		},
	})
	defer sender.Close()

	ep := Endpoint{FP: fp, Platform: "ios", Env: "prod", Token: "tok-shared", Room: "r", Node: "n"}
	env := &proto.AlertEnvelope{ID: "id", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}}
	dismiss := &proto.AlertDismiss{ID: "id", Sig: "sig"}

	// Exhaust alert burst (5).
	for range DefaultTokenBurst {
		if !sender.Enqueue(ep, env) {
			t.Fatal("alert within burst unexpectedly dropped")
		}
	}
	if sender.Enqueue(ep, env) {
		t.Fatal("alert over burst unexpectedly accepted")
	}

	// Dismiss burst (10) must still be completely available.
	for i := range DefaultDismissTokenBurst {
		if !sender.EnqueueDismiss(ep, dismiss) {
			t.Fatalf("dismiss %d unexpectedly starved by exhausted alert bucket", i)
		}
	}
	if sender.EnqueueDismiss(ep, dismiss) {
		t.Fatal("dismiss over burst unexpectedly accepted")
	}

	// Invalid dismiss returns false without consuming or panicking.
	if sender.EnqueueDismiss(ep, nil) || sender.EnqueueDismiss(ep, &proto.AlertDismiss{ID: "x"}) {
		t.Fatal("invalid dismiss unexpectedly enqueued")
	}

	// Advance 2s -> 1 dismiss token refills, while alert (5s interval) is still empty.
	mu.Lock()
	curTime = curTime.Add(DefaultDismissTokenInterval)
	mu.Unlock()
	if !sender.EnqueueDismiss(ep, dismiss) {
		t.Fatal("dismiss token did not refill after 2s")
	}
	if sender.Enqueue(ep, env) {
		t.Fatal("alert token refilled prematurely at 2s")
	}
}
