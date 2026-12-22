package push

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

var (
	sharedRSAKeyOnce sync.Once
	sharedRSAKey     *rsa.PrivateKey
	sharedRSAKeyErr  error
)

func sharedTestRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	sharedRSAKeyOnce.Do(func() {
		sharedRSAKey, sharedRSAKeyErr = rsa.GenerateKey(rand.Reader, 2048)
	})
	if sharedRSAKeyErr != nil {
		t.Fatal(sharedRSAKeyErr)
	}
	return sharedRSAKey
}

func newTestRSAKeyPKCS8(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key := sharedTestRSAKey(t)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return key, pemStr
}

func newTestRSAKeyPKCS1(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key := sharedTestRSAKey(t)
	der := x509.MarshalPKCS1PrivateKey(key)
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der}))
	return key, pemStr
}

func makeServiceAccountJSON(t *testing.T, projectID, clientEmail, privateKeyPEM, tokenURI string) string {
	t.Helper()
	doc := map[string]string{
		"type":         "service_account",
		"project_id":   projectID,
		"client_email": clientEmail,
		"private_key":  privateKeyPEM,
	}
	if tokenURI != "" {
		doc["token_uri"] = tokenURI
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func verifyRS256JWT(t *testing.T, tok string, pub *rsa.PublicKey, wantEmail, wantAud string) (iat, exp int64) {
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
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("unmarshal jwt header: %v", err)
	}
	if hdr.Alg != "RS256" || hdr.Typ != "JWT" {
		t.Fatalf("jwt header = %+v, want alg=RS256 typ=JWT", hdr)
	}

	claimBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode jwt claims: %v", err)
	}
	var claims struct {
		Iss   string `json:"iss"`
		Sub   string `json:"sub"`
		Aud   string `json:"aud"`
		Scope string `json:"scope"`
		Iat   int64  `json:"iat"`
		Exp   int64  `json:"exp"`
	}
	if err := json.Unmarshal(claimBytes, &claims); err != nil {
		t.Fatalf("unmarshal jwt claims: %v", err)
	}
	if claims.Iss != wantEmail || claims.Sub != wantEmail {
		t.Fatalf("jwt iss=%q sub=%q, want %q", claims.Iss, claims.Sub, wantEmail)
	}
	if claims.Aud != wantAud {
		t.Fatalf("jwt aud=%q, want %q", claims.Aud, wantAud)
	}
	if claims.Scope != fcmMessagingScope {
		t.Fatalf("jwt scope=%q, want %q", claims.Scope, fcmMessagingScope)
	}
	if claims.Exp-claims.Iat != 3600 {
		t.Fatalf("jwt exp-iat = %d, want 3600", claims.Exp-claims.Iat)
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode jwt sig: %v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sigBytes); err != nil {
		t.Fatalf("jwt RS256 signature verification failed: %v", err)
	}
	return claims.Iat, claims.Exp
}

func TestFCMPush200DataOnlyPayloadAndOAuthJWT(t *testing.T) {
	t.Parallel()
	key, pemStr := newTestRSAKeyPKCS8(t)
	clientEmail := "fcm-sender@tunn-prod.iam.gserviceaccount.com"

	var gotGrantType, gotAssertion, gotOAuthCT string
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotOAuthCT = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		vals, err := url.ParseQuery(string(raw))
		if err != nil {
			t.Errorf("parse oauth form: %v", err)
		}
		gotGrantType = vals.Get("grant_type")
		gotAssertion = vals.Get("assertion")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"ya29.test-access-token","expires_in":3600}`))
	}))
	defer oauthSrv.Close()

	var gotPath, gotAuth, gotCT string
	var gotBody []byte
	fcmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"projects/tunn-prod/messages/123"}`))
	}))
	defer fcmSrv.Close()

	saJSON := makeServiceAccountJSON(t, "tunn-prod", clientEmail, pemStr, oauthSrv.URL)
	fixedNow := time.Unix(1700000000, 0)

	fcm, err := NewFCM(FCMConfig{
		ServiceAccountJSON: base64.StdEncoding.EncodeToString([]byte(saJSON)),
		BaseURL:            fcmSrv.URL,
		Now:                func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewFCM: %v", err)
	}

	targetFP := "SHA256:android-fp"
	otherDEK := "other-recipient-wrapped-dek-must-not-appear"
	ep := Endpoint{
		FP:          targetFP,
		Platform:    "android",
		Env:         "prod",
		Token:       "fCm_Tok-123:APA91bMixedCaseToken",
		Room:        "hazy-gecko-59",
		Node:        "gpu",
		HostEd25519: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestHostKey",
	}

	// Untrimmed envelope with 2 keys must be rejected.
	untrimmed := &proto.AlertEnvelope{
		ID:   "alert-id-1",
		CT:   "Y2lwaGVydGV4dA==",
		Sig:  "c2lnbmF0dXJl",
		Keys: map[string]string{targetFP: "target-dek", "SHA256:other": otherDEK},
	}
	if err := fcm.Push(context.Background(), ep, untrimmed); err == nil {
		t.Fatal("expected Push to reject untrimmed envelope with 2 keys")
	}

	trimmed := &proto.AlertEnvelope{
		ID:   "alert-id-1",
		CT:   "Y2lwaGVydGV4dA==",
		Sig:  "c2lnbmF0dXJl",
		Keys: map[string]string{targetFP: "target-dek"},
	}
	if err := fcm.Push(context.Background(), ep, trimmed); err != nil {
		t.Fatalf("Push: %v", err)
	}

	// Verify OAuth2 JWT grant request.
	if !strings.HasPrefix(gotOAuthCT, "application/x-www-form-urlencoded") {
		t.Fatalf("oauth Content-Type = %q", gotOAuthCT)
	}
	if gotGrantType != fcmJWTGrantType {
		t.Fatalf("grant_type = %q, want %q", gotGrantType, fcmJWTGrantType)
	}
	iat, exp := verifyRS256JWT(t, gotAssertion, &key.PublicKey, clientEmail, oauthSrv.URL)
	if iat != fixedNow.Unix() || exp != fixedNow.Unix()+3600 {
		t.Fatalf("jwt iat=%d exp=%d, want %d/%d", iat, exp, fixedNow.Unix(), fixedNow.Unix()+3600)
	}

	// Verify FCM HTTP v1 request headers, path, and exact data-only body.
	if gotPath != "/v1/projects/tunn-prod/messages:send" {
		t.Fatalf("path = %q, want /v1/projects/tunn-prod/messages:send", gotPath)
	}
	if gotAuth != "Bearer ya29.test-access-token" {
		t.Fatalf("Authorization = %q, want Bearer ya29.test-access-token", gotAuth)
	}
	if gotCT != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", gotCT)
	}
	if strings.Contains(string(gotBody), otherDEK) {
		t.Fatalf("other recipient DEK leaked into FCM body: %s", string(gotBody))
	}

	var decoded map[string]any
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	msg := decoded["message"].(map[string]any)
	if _, hasNotif := msg["notification"]; hasNotif {
		t.Fatalf("FCM message must be data-only (no notification key): %+v", msg)
	}
	if msg["token"] != ep.Token {
		t.Fatalf("message.token = %v, want %q", msg["token"], ep.Token)
	}
	androidCfg := msg["android"].(map[string]any)
	if androidCfg["priority"] != "HIGH" {
		t.Fatalf("message.android.priority = %v, want HIGH", androidCfg["priority"])
	}
	if _, hasCollapseKey := androidCfg["collapse_key"]; hasCollapseKey {
		t.Fatalf("message.android must omit collapse_key, got %+v", androidCfg)
	}
	data := msg["data"].(map[string]any)
	wantData := map[string]string{
		"v":            "1",
		"id":           "alert-id-1",
		"room":         "hazy-gecko-59",
		"node":         "gpu",
		"host_ed25519": ep.HostEd25519,
		"ct":           "Y2lwaGVydGV4dA==",
		"sig":          "c2lnbmF0dXJl",
		"key":          "target-dek",
	}
	if len(data) != len(wantData) {
		t.Fatalf("message.data len = %d (%+v), want %d", len(data), data, len(wantData))
	}
	for k, want := range wantData {
		if got, ok := data[k].(string); !ok || got != want {
			t.Fatalf("message.data[%q] = %#v, want %q", k, data[k], want)
		}
	}
}

func TestFCMOAuthCachingAnd401Invalidation(t *testing.T) {
	t.Parallel()
	_, pemStr := newTestRSAKeyPKCS1(t) // also exercises PKCS#1 private key parsing
	saJSON := makeServiceAccountJSON(t, "proj-cache", "svc@proj-cache.iam.gserviceaccount.com", pemStr, "")

	var oauthCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := oauthCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok-` + string(rune('0'+n)) + `","expires_in":3600}`))
	}))
	defer oauthSrv.Close()

	var mu sync.Mutex
	var seenAuth []string
	var fail401Remaining atomic.Int32
	fcmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		if fail401Remaining.Add(-1) >= 0 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Invalid OAuth token","status":"UNAUTHENTICATED"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer fcmSrv.Close()

	curTime := time.Unix(1700000000, 0)
	fcm, err := NewFCM(FCMConfig{
		ServiceAccountJSON: saJSON,
		BaseURL:            fcmSrv.URL,
		TokenURL:           oauthSrv.URL,
		Now:                func() time.Time { return curTime },
	})
	if err != nil {
		t.Fatalf("NewFCM (PKCS1): %v", err)
	}

	fp := "SHA256:app-android"
	ep := Endpoint{FP: fp, Platform: "android", Env: "prod", Token: "fcm-tok", Room: "r", Node: "n"}
	env := &proto.AlertEnvelope{ID: "id", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}}

	// 1st push fetches tok-1.
	if err := fcm.Push(context.Background(), ep, env); err != nil {
		t.Fatalf("push 1: %v", err)
	}
	// 54m59s later (before 5m refresh margin): must reuse cached tok-1.
	curTime = curTime.Add(54*time.Minute + 59*time.Second)
	if err := fcm.Push(context.Background(), ep, env); err != nil {
		t.Fatalf("push 2: %v", err)
	}
	if oauthCalls.Load() != 1 {
		t.Fatalf("oauthCalls = %d, want 1 (cached)", oauthCalls.Load())
	}

	// At 55m (inside 5m margin before 60m expiry): must fetch tok-2.
	curTime = curTime.Add(1 * time.Second)
	if err := fcm.Push(context.Background(), ep, env); err != nil {
		t.Fatalf("push 3: %v", err)
	}
	if oauthCalls.Load() != 2 {
		t.Fatalf("oauthCalls = %d, want 2 (refreshed at margin)", oauthCalls.Load())
	}

	// Simulate single HTTP 401 from FCM: must invalidate tok-2, fetch tok-3, and succeed on immediate single retry.
	fail401Remaining.Store(1)
	if err := fcm.Push(context.Background(), ep, env); err != nil {
		t.Fatalf("push with single 401 retry: %v", err)
	}
	if oauthCalls.Load() != 3 {
		t.Fatalf("oauthCalls = %d, want 3 (refreshed on 401 retry)", oauthCalls.Load())
	}

	// Simulate persistent HTTP 401 on both initial attempt and retry: must fail cleanly after exactly 1 retry.
	fail401Remaining.Store(2)
	err = fcm.Push(context.Background(), ep, env)
	if err == nil {
		t.Fatal("expected push to fail when both attempt and retry return 401")
	}
	if errors.Is(err, ErrBadToken) {
		t.Fatalf("401 error must not wrap ErrBadToken: %v", err)
	}
	if oauthCalls.Load() != 4 {
		t.Fatalf("oauthCalls = %d, want 4 (single retry fetched tok-4)", oauthCalls.Load())
	}

	wantAuth := []string{
		"Bearer tok-1",
		"Bearer tok-1",
		"Bearer tok-2",
		"Bearer tok-2",
		"Bearer tok-3",
		"Bearer tok-3",
		"Bearer tok-4",
	}
	if !slices.Equal(seenAuth, wantAuth) {
		t.Fatalf("seen Authorization headers = %v, want %v", seenAuth, wantAuth)
	}
}

func TestFCMErrorMapping(t *testing.T) {
	t.Parallel()
	_, pemStr := newTestRSAKeyPKCS8(t)
	saJSON := makeServiceAccountJSON(t, "tunn-prod", "svc@tunn-prod.iam.gserviceaccount.com", pemStr, "")

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"ya29.tok","expires_in":3600}`))
	}))
	defer oauthSrv.Close()

	var (
		mu         sync.Mutex
		respStatus int
		respBody   string
	)
	fcmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		st, body := respStatus, respBody
		mu.Unlock()
		w.WriteHeader(st)
		_, _ = w.Write([]byte(body))
	}))
	defer fcmSrv.Close()

	fcm, err := NewFCM(FCMConfig{
		ServiceAccountJSON: saJSON,
		BaseURL:            fcmSrv.URL,
		TokenURL:           oauthSrv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	fp := "SHA256:android-fp"
	ep := Endpoint{FP: fp, Platform: "android", Env: "prod", Token: "old-Token:1111", Room: "room-1", Node: "gpu"}
	env := &proto.AlertEnvelope{ID: "id-1", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}}
	dismiss := &proto.AlertDismiss{ID: "id-1", Sig: "sig"}

	cases := []struct {
		name       string
		status     int
		body       string
		wantBadTok bool
	}{
		{
			name:       "404 UNREGISTERED",
			status:     http.StatusNotFound,
			body:       `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"UNREGISTERED"}]}}`,
			wantBadTok: true,
		},
		{
			name:       "404 NOT_FOUND without UNREGISTERED",
			status:     http.StatusNotFound,
			body:       `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`,
			wantBadTok: false,
		},
		{
			name:       "400 INVALID_ARGUMENT non-token message",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":400,"message":"Message is too big","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"INVALID_ARGUMENT"}]}}`,
			wantBadTok: false,
		},
		{
			name:       "400 INVALID_ARGUMENT invalid registration token with details",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":400,"message":"The registration token is not a valid FCM registration token","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"INVALID_ARGUMENT"}]}}`,
			wantBadTok: true,
		},
		{
			name:       "400 invalid registration token without details",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":400,"message":"The registration token is not a valid FCM registration token","status":"INVALID_ARGUMENT"}}`,
			wantBadTok: true,
		},
		{
			name:       "429 QUOTA_EXCEEDED",
			status:     http.StatusTooManyRequests,
			body:       `{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"QUOTA_EXCEEDED"}]}}`,
			wantBadTok: false,
		},
		{
			name:       "500 INTERNAL",
			status:     http.StatusInternalServerError,
			body:       `{"error":{"code":500,"message":"Internal error","status":"INTERNAL","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"INTERNAL"}]}}`,
			wantBadTok: false,
		},
		{
			name:       "503 UNAVAILABLE",
			status:     http.StatusServiceUnavailable,
			body:       `{"error":{"code":503,"message":"Backend unavailable","status":"UNAVAILABLE"}}`,
			wantBadTok: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			respStatus, respBody = tc.status, tc.body
			mu.Unlock()

			pushErr := fcm.Push(context.Background(), ep, env)
			if pushErr == nil {
				t.Fatal("Push: expected non-nil error")
			}
			if gotBad := errors.Is(pushErr, ErrBadToken); gotBad != tc.wantBadTok {
				t.Fatalf("Push errors.Is(ErrBadToken) = %v, want %v (err=%v)", gotBad, tc.wantBadTok, pushErr)
			}

			dismissErr := fcm.Dismiss(context.Background(), ep, dismiss)
			if dismissErr == nil {
				t.Fatal("Dismiss: expected non-nil error")
			}
			if gotBad := errors.Is(dismissErr, ErrBadToken); gotBad != tc.wantBadTok {
				t.Fatalf("Dismiss errors.Is(ErrBadToken) = %v, want %v (err=%v)", gotBad, tc.wantBadTok, dismissErr)
			}
		})
	}
}

type recordingProvider struct {
	mu           sync.Mutex
	calls        []Endpoint
	dismissCalls []Endpoint
	liveCalls    []Endpoint
}

func (r *recordingProvider) Push(_ context.Context, ep Endpoint, _ *proto.AlertEnvelope) error {
	r.mu.Lock()
	r.calls = append(r.calls, ep)
	r.mu.Unlock()
	return nil
}

func (r *recordingProvider) Dismiss(_ context.Context, ep Endpoint, _ *proto.AlertDismiss) error {
	r.mu.Lock()
	r.dismissCalls = append(r.dismissCalls, ep)
	r.mu.Unlock()
	return nil
}

func (r *recordingProvider) PushLive(_ context.Context, ep Endpoint, _ LiveSummary) error {
	r.mu.Lock()
	r.liveCalls = append(r.liveCalls, ep)
	r.mu.Unlock()
	return nil
}

func TestFCMDismiss200DataOnlyPayloadAndCollapseKey(t *testing.T) {
	t.Parallel()
	_, pemStr := newTestRSAKeyPKCS8(t)
	saJSON := makeServiceAccountJSON(t, "tunn-prod", "fcm-sender@tunn-prod.iam.gserviceaccount.com", pemStr, "")

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"ya29.dismiss-tok","expires_in":3600}`))
	}))
	defer oauthSrv.Close()

	var hits atomic.Int32
	var gotPath, gotAuth, gotCT string
	var gotBody []byte
	fcmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"projects/tunn-prod/messages/dismiss-1"}`))
	}))
	defer fcmSrv.Close()

	fcm, err := NewFCM(FCMConfig{
		ServiceAccountJSON: saJSON,
		BaseURL:            fcmSrv.URL,
		TokenURL:           oauthSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewFCM: %v", err)
	}

	ep := Endpoint{
		FP:       "SHA256:android-fp",
		Platform: "android",
		Env:      "prod",
		Token:    "fCm_Tok-123:APA91bMixedCaseToken",
		Room:     "hazy-gecko-59",
		Node:     "workstation-a",
	}

	// Invalid dismisses and missing endpoint fields must be rejected without hitting FCM.
	if err := fcm.Dismiss(context.Background(), ep, nil); err == nil {
		t.Fatal("expected Dismiss(nil) error")
	}
	if err := fcm.Dismiss(context.Background(), ep, &proto.AlertDismiss{ID: "id-1", Sig: ""}); err == nil {
		t.Fatal("expected Dismiss(empty sig) error")
	}
	if err := fcm.Dismiss(context.Background(), ep, &proto.AlertDismiss{ID: "id-1", Sig: strings.Repeat("A", proto.MaxAlertDismissBytes)}); err == nil {
		t.Fatal("expected Dismiss(oversized) error")
	}
	if err := fcm.Dismiss(context.Background(), Endpoint{FP: "", Token: "tok"}, &proto.AlertDismiss{ID: "id-1", Sig: "sig"}); err == nil {
		t.Fatal("expected Dismiss(empty FP) error")
	}
	if err := fcm.Dismiss(context.Background(), Endpoint{FP: ep.FP, Token: ""}, &proto.AlertDismiss{ID: "id-1", Sig: "sig"}); err == nil {
		t.Fatal("expected Dismiss(empty Token) error")
	}
	if hits.Load() != 0 {
		t.Fatalf("invalid Dismiss calls hit FCM %d times, want 0", hits.Load())
	}

	d := &proto.AlertDismiss{
		ID:  "bd17c39f99982252eeb5cc7202ea81e8",
		Sig: "c2lnbmF0dXJl",
	}
	if err := fcm.Dismiss(context.Background(), ep, d); err != nil {
		t.Fatalf("Dismiss: %v", err)
	}

	if gotPath != "/v1/projects/tunn-prod/messages:send" {
		t.Fatalf("path = %q, want /v1/projects/tunn-prod/messages:send", gotPath)
	}
	if gotAuth != "Bearer ya29.dismiss-tok" {
		t.Fatalf("Authorization = %q, want Bearer ya29.dismiss-tok", gotAuth)
	}
	if gotCT != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", gotCT)
	}

	var decoded map[string]any
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	msg := decoded["message"].(map[string]any)
	if _, hasNotif := msg["notification"]; hasNotif {
		t.Fatalf("FCM dismiss must be data-only (no notification key): %+v", msg)
	}
	if msg["token"] != ep.Token {
		t.Fatalf("message.token = %v, want %q", msg["token"], ep.Token)
	}
	androidCfg := msg["android"].(map[string]any)
	if androidCfg["priority"] != "HIGH" {
		t.Fatalf("message.android.priority = %v, want HIGH", androidCfg["priority"])
	}
	if _, hasCollapseKey := androidCfg["collapse_key"]; hasCollapseKey {
		t.Fatalf("message.android must omit collapse_key, got %+v", androidCfg)
	}
	data := msg["data"].(map[string]any)
	wantData := map[string]string{
		"v":      "1",
		"action": "dismiss",
		"id":     d.ID,
		"room":   ep.Room,
		"node":   ep.Node,
		"sig":    d.Sig,
	}
	if len(data) != len(wantData) {
		t.Fatalf("message.data len = %d (%+v), want %d", len(data), data, len(wantData))
	}
	for k, want := range wantData {
		if got, ok := data[k].(string); !ok || got != want {
			t.Fatalf("message.data[%q] = %#v, want %q", k, data[k], want)
		}
	}

	// 64-byte alert ID also omits collapse_key so FCM queues non-collapsible messages.
	longID := strings.Repeat("a", proto.MaxAlertIDBytes)
	if err := fcm.Dismiss(context.Background(), ep, &proto.AlertDismiss{ID: longID, Sig: "c2ln"}); err != nil {
		t.Fatalf("Dismiss(64B id): %v", err)
	}
	var decodedLong map[string]any
	if err := json.Unmarshal(gotBody, &decodedLong); err != nil {
		t.Fatalf("unmarshal long body: %v", err)
	}
	longAndroid := decodedLong["message"].(map[string]any)["android"].(map[string]any)
	if _, hasCollapseKey := longAndroid["collapse_key"]; hasCollapseKey {
		t.Fatalf("message.android for 64B id must omit collapse_key, got %+v", longAndroid)
	}
}

func TestRouterDispatchAndMissingPlatform(t *testing.T) {
	t.Parallel()
	iosProv := &recordingProvider{}
	androidProv := &recordingProvider{}
	router := NewRouter(map[string]Provider{
		"ios":     iosProv,
		"android": androidProv,
	})

	fp := "SHA256:fp"
	env := &proto.AlertEnvelope{ID: "id", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}}
	dismiss := &proto.AlertDismiss{ID: "id", Sig: "sig"}

	for _, ep := range []Endpoint{
		{FP: fp, Platform: "ios", Token: "ios-tok"},
		{FP: fp, Platform: "android", Token: "android-tok"},
	} {
		if err := router.Push(context.Background(), ep, env); err != nil {
			t.Fatalf("router.Push(%q): %v", ep.Platform, err)
		}
		if err := router.Dismiss(context.Background(), ep, dismiss); err != nil {
			t.Fatalf("router.Dismiss(%q): %v", ep.Platform, err)
		}
	}

	if len(iosProv.calls) != 1 || iosProv.calls[0].Token != "ios-tok" {
		t.Fatalf("ios calls = %+v", iosProv.calls)
	}
	if len(androidProv.calls) != 1 || androidProv.calls[0].Token != "android-tok" {
		t.Fatalf("android calls = %+v", androidProv.calls)
	}
	if len(iosProv.dismissCalls) != 1 || iosProv.dismissCalls[0].Token != "ios-tok" {
		t.Fatalf("ios dismissCalls = %+v", iosProv.dismissCalls)
	}
	if len(androidProv.dismissCalls) != 1 || androidProv.dismissCalls[0].Token != "android-tok" {
		t.Fatalf("android dismissCalls = %+v", androidProv.dismissCalls)
	}

	// Empty platform must fail with a non-ErrBadToken error rather than falling back to "ios".
	emptyEP := Endpoint{FP: fp, Platform: "", Token: "empty-platform-tok"}
	wantEmptyErr := `push: no provider configured for platform ""`
	if err := router.Push(context.Background(), emptyEP, env); err == nil || errors.Is(err, ErrBadToken) || err.Error() != wantEmptyErr {
		t.Fatalf("empty platform Push err = %v, want %q (non-ErrBadToken)", err, wantEmptyErr)
	}
	if err := router.Dismiss(context.Background(), emptyEP, dismiss); err == nil || errors.Is(err, ErrBadToken) || err.Error() != wantEmptyErr {
		t.Fatalf("empty platform Dismiss err = %v, want %q (non-ErrBadToken)", err, wantEmptyErr)
	}
	if err := router.PushLive(context.Background(), emptyEP, LiveSummary{Event: LiveEventStart, Working: 1}); err == nil || errors.Is(err, ErrBadToken) || err.Error() != wantEmptyErr {
		t.Fatalf("empty platform PushLive err = %v, want %q (non-ErrBadToken)", err, wantEmptyErr)
	}
	if len(iosProv.calls) != 1 || len(iosProv.dismissCalls) != 1 || len(iosProv.liveCalls) != 0 {
		t.Fatalf("empty platform unexpectedly reached ios provider: calls=%d dismiss=%d live=%d", len(iosProv.calls), len(iosProv.dismissCalls), len(iosProv.liveCalls))
	}

	// Unconfigured platform must return a non-ErrBadToken error.
	iosOnly := NewRouter(map[string]Provider{"ios": iosProv})
	if err := iosOnly.Push(context.Background(), Endpoint{FP: fp, Platform: "android", Token: "android-tok"}, env); err == nil || errors.Is(err, ErrBadToken) {
		t.Fatalf("unconfigured platform Push err = %v, want non-ErrBadToken error", err)
	}
	if err := iosOnly.Dismiss(context.Background(), Endpoint{FP: fp, Platform: "android", Token: "android-tok"}, dismiss); err == nil || errors.Is(err, ErrBadToken) {
		t.Fatalf("unconfigured platform Dismiss err = %v, want non-ErrBadToken error", err)
	}
}

func TestFCMPushLivePayloadAndRouterDispatch(t *testing.T) {
	t.Parallel()
	_, pemStr := newTestRSAKeyPKCS8(t)
	saJSON := makeServiceAccountJSON(t, "tunn-prod", "fcm-sender@tunn-prod.iam.gserviceaccount.com", pemStr, "")
	now := time.Unix(1770000123, 0).UTC()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"ya29.live-tok","expires_in":3600}`))
	}))
	defer oauthSrv.Close()

	var (
		mu      sync.Mutex
		gotBody []byte
	)
	fcmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody = b
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"projects/tunn-prod/messages/live-1"}`))
	}))
	defer fcmSrv.Close()

	fcm, err := NewFCM(FCMConfig{
		ServiceAccountJSON: saJSON,
		BaseURL:            fcmSrv.URL,
		TokenURL:           oauthSrv.URL,
		Now:                func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	ep := Endpoint{FP: "SHA256:pixel", Platform: "android", Env: "prod", Token: "fcm-tok-1", Room: "hazy-gecko-59"}

	// Normal priority update
	if err := fcm.PushLive(context.Background(), ep, LiveSummary{
		Event:        LiveEventUpdate,
		Working:      3,
		Blocked:      0,
		Error:        0,
		Done:         1,
		HighPriority: false,
	}); err != nil {
		t.Fatalf("FCM.PushLive(update): %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(gotBody, &doc); err != nil {
		t.Fatal(err)
	}
	msg := doc["message"].(map[string]any)
	if msg["token"] != "fcm-tok-1" {
		t.Fatalf("token = %v", msg["token"])
	}
	if _, hasNotif := msg["notification"]; hasNotif {
		t.Fatalf("FCM PushLive must be data-only: %+v", msg)
	}
	android := msg["android"].(map[string]any)
	if android["priority"] != "normal" || android["collapse_key"] != "tunn_live_hazy-gecko-59" || android["ttl"] != "120s" {
		t.Fatalf("android = %+v", android)
	}
	data := msg["data"].(map[string]any)
	wantData := map[string]string{
		"tunn_v":       "1",
		"tunn_kind":    "live_summary",
		"tunn_event":   "update",
		"tunn_working": "3",
		"tunn_blocked": "0",
		"tunn_error":   "0",
		"tunn_done":    "1",
		"tunn_ts":      "1770000123",
	}
	for k, want := range wantData {
		if data[k] != want {
			t.Fatalf("data[%q] = %v, want %q", k, data[k], want)
		}
	}

	// High priority end
	if err := fcm.PushLive(context.Background(), ep, LiveSummary{
		Event: LiveEventEnd,
		Done:  1,
	}); err != nil {
		t.Fatalf("FCM.PushLive(end): %v", err)
	}
	if err := json.Unmarshal(gotBody, &doc); err != nil {
		t.Fatal(err)
	}
	msg = doc["message"].(map[string]any)
	android = msg["android"].(map[string]any)
	data = msg["data"].(map[string]any)
	if android["priority"] != "high" {
		t.Fatalf("end priority = %v, want high", android["priority"])
	}
	if data["tunn_event"] != "end" || data["tunn_done"] != "1" || data["tunn_working"] != "0" {
		t.Fatalf("end data = %+v", data)
	}

	// Router dispatches PushLive by platform.
	iosRec := &recordingProvider{}
	andRec := &recordingProvider{}
	router := NewRouter(map[string]Provider{"ios": iosRec, "android": andRec})
	if err := router.PushLive(context.Background(), Endpoint{FP: "fp1", Platform: "ios", Token: "t1"}, LiveSummary{Event: LiveEventStart, Working: 1}); err != nil {
		t.Fatalf("router.PushLive(ios): %v", err)
	}
	if err := router.PushLive(context.Background(), Endpoint{FP: "fp2", Platform: "android", Token: "t2"}, LiveSummary{Event: LiveEventUpdate, Working: 1}); err != nil {
		t.Fatalf("router.PushLive(android): %v", err)
	}
	if len(iosRec.liveCalls) != 1 || len(andRec.liveCalls) != 1 {
		t.Fatalf("router liveCalls ios=%d android=%d, want 1 each", len(iosRec.liveCalls), len(andRec.liveCalls))
	}
}
