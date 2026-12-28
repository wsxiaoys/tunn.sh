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
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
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

func TestAPNsPush200HeadersBodyAndBase64Key(t *testing.T) {
	t.Parallel()
	key, pemStr := newTestP8Key(t)
	b64Key := base64.StdEncoding.EncodeToString([]byte(pemStr))

	var gotPath string
	var gotHeaders http.Header
	var gotBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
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
		FP:       targetFP,
		Platform: "ios",
		Env:      "prod",
		Token:    "deadbeef0123456789abcdef",
		Room:     "hazy-gecko-59",
		Node:     "gpu",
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
	if _, hasAlertSound := alert["sound"]; hasAlertSound {
		t.Fatalf("aps.alert must not include sound: %+v", alert)
	}
	if aps["mutable-content"] != float64(1) || aps["sound"] != "default" || aps["interruption-level"] != "active" {
		t.Fatalf("aps = %+v", aps)
	}
	tunn := decoded["tunn"].(map[string]any)
	if tunn["v"] != float64(1) ||
		tunn["id"] != "alert-id-1" ||
		tunn["room"] != "hazy-gecko-59" ||
		tunn["node"] != "gpu" ||
		tunn["ct"] != "Y2lwaGVydGV4dA==" ||
		tunn["sig"] != "c2lnbmF0dXJl" ||
		tunn["key"] != "target-dek" {
		t.Fatalf("tunn = %+v", tunn)
	}
	if _, hasHostEd := tunn["host_ed25519"]; hasHostEd {
		t.Fatalf("tunn payload must not include removed host_ed25519 field: %+v", tunn)
	}
	if _, hasKeys := tunn["keys"]; hasKeys {
		t.Fatalf("tunn payload must carry singular key, not keys map: %+v", tunn)
	}
}

func TestAPNsErrorMapping(t *testing.T) {
	t.Parallel()
	_, pemStr := newTestP8Key(t)

	var (
		mu         sync.Mutex
		respStatus int
		respBody   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		st, body := respStatus, respBody
		mu.Unlock()
		w.WriteHeader(st)
		_, _ = w.Write([]byte(body))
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
	ep := Endpoint{FP: fp, Platform: "ios", Env: "sandbox", Token: "aaaa1111", Room: "room-1", Node: "gpu"}
	env := &proto.AlertEnvelope{ID: "id-1", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}}
	dismiss := &proto.AlertDismiss{ID: "id-1", Sig: "sig"}

	cases := []struct {
		name       string
		status     int
		body       string
		wantBadTok bool
	}{
		{"410 Unregistered", http.StatusGone, `{"reason":"Unregistered"}`, true},
		{"400 BadDeviceToken", http.StatusBadRequest, `{"reason":"BadDeviceToken"}`, true},
		{"400 BadTopic", http.StatusBadRequest, `{"reason":"BadTopic"}`, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			respStatus, respBody = tc.status, tc.body
			mu.Unlock()

			err := apns.Push(context.Background(), ep, env)
			if err == nil {
				t.Fatal("Push: expected non-nil error")
			}
			if got := errors.Is(err, ErrBadToken); got != tc.wantBadTok {
				t.Fatalf("Push errors.Is(ErrBadToken) = %v, want %v (err=%v)", got, tc.wantBadTok, err)
			}

			err = apns.Dismiss(context.Background(), ep, dismiss)
			if err == nil {
				t.Fatal("Dismiss: expected non-nil error")
			}
			if got := errors.Is(err, ErrBadToken); got != tc.wantBadTok {
				t.Fatalf("Dismiss errors.Is(ErrBadToken) = %v, want %v (err=%v)", got, tc.wantBadTok, err)
			}

			liveEP := ep
			liveEP.TokenKind = TokenKindLiveUpdate
			err = apns.PushLive(context.Background(), liveEP, LiveSummary{Event: LiveEventUpdate, Working: 1})
			if err == nil {
				t.Fatal("PushLive: expected non-nil error")
			}
			if got := errors.Is(err, ErrBadToken); got != tc.wantBadTok {
				t.Fatalf("PushLive errors.Is(ErrBadToken) = %v, want %v (err=%v)", got, tc.wantBadTok, err)
			}
		})
	}
}

func TestAPNsJWTRotation(t *testing.T) {
	t.Parallel()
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

func TestAPNsDismissHeadersBodyCollapseIDAndNoPlaintext(t *testing.T) {
	t.Parallel()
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
		gotBody, _ = io.ReadAll(r.Body)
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

func TestAPNsPushLiveStartUpdateEndPayloadsAndHeaders(t *testing.T) {
	t.Parallel()
	_, pemStr := newTestP8Key(t)
	now := time.Unix(1770000000, 0).UTC()

	var (
		mu      sync.Mutex
		gotPath string
		gotHdr  http.Header
		gotBody []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath = r.URL.Path
		gotHdr = r.Header.Clone()
		gotBody = b
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	apns, err := NewAPNs(Config{
		KeyID:    "KEY1234567",
		TeamID:   "TEAM123456",
		BundleID: "sh.tunn.app",
		KeyP8:    pemStr,
		BaseURL:  srv.URL,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	epStart := Endpoint{FP: "SHA256:app1", Platform: "ios", Env: "prod", Token: "starthex01", TokenKind: TokenKindLiveStart, Room: "r1"}
	epUpdate := Endpoint{FP: "SHA256:app1", Platform: "ios", Env: "prod", Token: "updatehex02", TokenKind: TokenKindLiveUpdate, Room: "r1"}

	// 1. Start push
	if err := apns.PushLive(context.Background(), epStart, LiveSummary{
		Event:   LiveEventStart,
		Working: 2,
		Blocked: 1,
	}); err != nil {
		t.Fatalf("PushLive(start): %v", err)
	}
	if gotPath != "/3/device/starthex01" {
		t.Fatalf("start path = %q, want /3/device/starthex01", gotPath)
	}
	if gotHdr.Get("apns-topic") != "sh.tunn.app.push-type.liveactivity" {
		t.Fatalf("start apns-topic = %q", gotHdr.Get("apns-topic"))
	}
	if gotHdr.Get("apns-push-type") != "liveactivity" {
		t.Fatalf("start apns-push-type = %q", gotHdr.Get("apns-push-type"))
	}
	if gotHdr.Get("apns-priority") != "10" {
		t.Fatalf("start apns-priority = %q, want 10", gotHdr.Get("apns-priority"))
	}
	if gotHdr.Get("apns-collapse-id") != "" {
		t.Fatalf("start apns-collapse-id = %q, want empty", gotHdr.Get("apns-collapse-id"))
	}
	var startDoc map[string]any
	if err := json.Unmarshal(gotBody, &startDoc); err != nil {
		t.Fatal(err)
	}
	aps := startDoc["aps"].(map[string]any)
	if aps["event"] != "start" || int64(aps["timestamp"].(float64)) != now.Unix() {
		t.Fatalf("start aps = %+v", aps)
	}
	if aps["attributes-type"] != "TunnAgentsAttributes" {
		t.Fatalf("start attributes-type = %v", aps["attributes-type"])
	}
	attrs, ok := aps["attributes"].(map[string]any)
	if !ok || len(attrs) != 0 {
		t.Fatalf("start attributes = %#v, want {}", aps["attributes"])
	}
	if int64(aps["stale-date"].(float64)) != now.Add(15*time.Minute).Unix() {
		t.Fatalf("start stale-date = %v, want %d", aps["stale-date"], now.Add(15*time.Minute).Unix())
	}
	if _, hasDismissal := aps["dismissal-date"]; hasDismissal {
		t.Fatalf("start should not include dismissal-date: %+v", aps)
	}
	if _, hasSound := aps["sound"]; hasSound {
		t.Fatalf("start must not include sound: %+v", aps)
	}
	alert := aps["alert"].(map[string]any)
	if alert["title"] != "tunn.sh" || alert["body"] != "1 blocked  2 working" || alert["sound"] != "silent.caf" {
		t.Fatalf("start alert = %+v", alert)
	}
	cs := aps["content-state"].(map[string]any)
	if int(cs["working"].(float64)) != 2 || int(cs["blocked"].(float64)) != 1 || int(cs["error"].(float64)) != 0 || int(cs["done"].(float64)) != 0 {
		t.Fatalf("start content-state = %+v", cs)
	}

	// 2. Normal-priority update push
	if err := apns.PushLive(context.Background(), epUpdate, LiveSummary{
		Event:        LiveEventUpdate,
		Working:      2,
		HighPriority: false,
	}); err != nil {
		t.Fatalf("PushLive(update normal): %v", err)
	}
	if gotPath != "/3/device/updatehex02" || gotHdr.Get("apns-priority") != "5" {
		t.Fatalf("update normal path=%q priority=%q", gotPath, gotHdr.Get("apns-priority"))
	}
	var updDoc map[string]any
	if err := json.Unmarshal(gotBody, &updDoc); err != nil {
		t.Fatal(err)
	}
	aps = updDoc["aps"].(map[string]any)
	if aps["event"] != "update" || int64(aps["stale-date"].(float64)) != now.Add(15*time.Minute).Unix() {
		t.Fatalf("update aps = %+v", aps)
	}
	for _, forbidden := range []string{"alert", "attributes", "attributes-type", "dismissal-date", "sound"} {
		if _, has := aps[forbidden]; has {
			t.Fatalf("update must omit %q: %+v", forbidden, aps)
		}
	}

	// 3. High-priority update push with custom StaleAfter (e.g. active "All done" linger).
	if err := apns.PushLive(context.Background(), epUpdate, LiveSummary{
		Event:        LiveEventUpdate,
		Working:      1,
		Error:        1,
		HighPriority: true,
		StaleAfter:   90 * time.Second,
	}); err != nil {
		t.Fatalf("PushLive(update high): %v", err)
	}
	if gotHdr.Get("apns-priority") != "10" {
		t.Fatalf("update high apns-priority = %q, want 10", gotHdr.Get("apns-priority"))
	}
	var updHighDoc map[string]any
	if err := json.Unmarshal(gotBody, &updHighDoc); err != nil {
		t.Fatal(err)
	}
	aps = updHighDoc["aps"].(map[string]any)
	if int64(aps["stale-date"].(float64)) != now.Add(90*time.Second).Unix() {
		t.Fatalf("update custom stale-date = %v, want %d", aps["stale-date"], now.Add(90*time.Second).Unix())
	}

	// 4. End push uses a past dismissal-date so iOS dismisses immediately without
	// leaving a 90s `.ended` ghost card on the Lock Screen.
	if err := apns.PushLive(context.Background(), epUpdate, LiveSummary{
		Event: LiveEventEnd,
		Done:  1,
	}); err != nil {
		t.Fatalf("PushLive(end): %v", err)
	}
	if gotHdr.Get("apns-priority") != "10" {
		t.Fatalf("end apns-priority = %q, want 10", gotHdr.Get("apns-priority"))
	}
	var endDoc map[string]any
	if err := json.Unmarshal(gotBody, &endDoc); err != nil {
		t.Fatal(err)
	}
	aps = endDoc["aps"].(map[string]any)
	wantDismissal := now.Add(-time.Hour).Unix()
	if aps["event"] != "end" || int64(aps["dismissal-date"].(float64)) != wantDismissal {
		t.Fatalf("end aps = %+v, want dismissal-date=%d", aps, wantDismissal)
	}
	for _, forbidden := range []string{"alert", "attributes", "attributes-type", "stale-date", "sound"} {
		if _, has := aps[forbidden]; has {
			t.Fatalf("end must omit %q: %+v", forbidden, aps)
		}
	}
	cs = aps["content-state"].(map[string]any)
	if int(cs["done"].(float64)) != 1 || int(cs["working"].(float64)) != 0 {
		t.Fatalf("end content-state = %+v", cs)
	}
}

func TestFormatLiveSummaryBodyIncludesDoneWithoutMiddleDots(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		s    LiveSummary
		want string
	}{
		{"all_four", LiveSummary{Blocked: 1, Error: 2, Working: 3, Done: 4}, "1 blocked  2 error  4 done  3 working"},
		{"working_and_done", LiveSummary{Working: 2, Done: 1}, "1 done  2 working"},
		{"done_only", LiveSummary{Done: 3}, "All done"},
		{"all_zero", LiveSummary{}, "Agents active"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatLiveSummaryBody(tc.s)
			if got != tc.want {
				t.Fatalf("formatLiveSummaryBody(%+v) = %q, want %q", tc.s, got, tc.want)
			}
			if strings.Contains(got, "·") {
				t.Fatalf("formatLiveSummaryBody(%+v) contains middle dot: %q", tc.s, got)
			}
		})
	}
}
