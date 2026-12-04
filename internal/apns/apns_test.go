package apns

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
	"strings"
	"testing"
	"time"
)

func testP8Key(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return k, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestInertWhenUnset(t *testing.T) {
	c, err := New(Config{})
	if err != nil {
		t.Fatalf("New(empty): %v", err)
	}
	if c != nil {
		t.Fatalf("expected nil client when unconfigured, got %+v", c)
	}
	// Nil client is cleanly inert and never panics.
	if err := c.Send(context.Background(), "deadbeef", "c2VhbGVk"); err != nil {
		t.Fatalf("nil Send: %v", err)
	}
	if got := c.Desc(); !strings.Contains(got, "off") {
		t.Fatalf("nil Desc = %q", got)
	}
}

func TestPartialConfigErrors(t *testing.T) {
	_, pemBytes := testP8Key(t)
	if _, err := New(Config{KeyPEM: pemBytes}); err == nil {
		t.Fatal("expected error for missing KeyID/TeamID/BundleID")
	}
}

func TestSendHTTP2AndJWT(t *testing.T) {
	priv, pemBytes := testP8Key(t)

	var (
		gotProto string
		gotPath  string
		gotAuth  string
		gotTopic string
		gotType  string
		gotBody  apnsBody
	)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProto = r.Proto
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("authorization")
		gotTopic = r.Header.Get("apns-topic")
		gotType = r.Header.Get("apns-push-type")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	fixedNow := time.Unix(1700000000, 0)
	c, err := New(Config{
		KeyPEM:     pemBytes,
		KeyID:      "KEYID12345",
		TeamID:     "TEAMID6789",
		BundleID:   "sh.tunn.example",
		Endpoint:   ts.URL,
		HTTPClient: ts.Client(),
		Now:        func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const sealed = "b3BhcXVlLXNlYWxlZC1ib3gtY2lwaGVydGV4dA=="
	const token = "0123456789abcdef0123456789abcdef"
	if err := c.Send(context.Background(), token, sealed); err != nil {
		t.Fatalf("Send: %v", err)
	}

	if gotProto != "HTTP/2.0" {
		t.Errorf("proto = %q, want HTTP/2.0", gotProto)
	}
	if gotPath != "/3/device/"+token {
		t.Errorf("path = %q, want /3/device/%s", gotPath, token)
	}
	if gotTopic != "sh.tunn.example" {
		t.Errorf("apns-topic = %q", gotTopic)
	}
	if gotType != "alert" {
		t.Errorf("apns-push-type = %q", gotType)
	}
	if gotBody.TunnBox != sealed {
		t.Errorf("tunn_box = %q, want %q", gotBody.TunnBox, sealed)
	}
	if gotBody.APS.MutableContent != 1 {
		t.Errorf("mutable-content = %d, want 1", gotBody.APS.MutableContent)
	}

	// Verify the ES256 JWT signature and claims.
	jwtStr, ok := strings.CutPrefix(gotAuth, "bearer ")
	if !ok {
		t.Fatalf("authorization = %q, want bearer <jwt>", gotAuth)
	}
	parts := strings.Split(jwtStr, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt parts = %d, want 3", len(parts))
	}
	hdrJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var hdr map[string]string
	if err := json.Unmarshal(hdrJSON, &hdr); err != nil {
		t.Fatal(err)
	}
	if hdr["alg"] != "ES256" || hdr["kid"] != "KEYID12345" {
		t.Fatalf("jwt header = %v", hdr)
	}
	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		ISS string `json:"iss"`
		IAT int64  `json:"iat"`
	}
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.ISS != "TEAMID6789" || claims.IAT != fixedNow.Unix() {
		t.Fatalf("jwt claims = %+v", claims)
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigBytes) != 64 {
		t.Fatalf("bad jwt sig len=%d err=%v", len(sigBytes), err)
	}
	r := new(big.Int).SetBytes(sigBytes[:32])
	s := new(big.Int).SetBytes(sigBytes[32:])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&priv.PublicKey, digest[:], r, s) {
		t.Fatal("ES256 JWT signature failed verification")
	}
}

func TestSendRejectsBadTokenAndSurfacesAPNsError(t *testing.T) {
	_, pemBytes := testP8Key(t)
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"reason":"BadDeviceToken"}`))
	}))
	defer ts.Close()

	c, err := New(Config{
		KeyPEM:     pemBytes,
		KeyID:      "KEYID12345",
		TeamID:     "TEAMID6789",
		BundleID:   "sh.tunn.example",
		Endpoint:   ts.URL,
		HTTPClient: ts.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(context.Background(), "../bad/token", "c2VhbGVk"); err == nil {
		t.Fatal("expected invalid device token to fail")
	}
	err = c.Send(context.Background(), "deadbeef", "c2VhbGVk")
	if err == nil || !strings.Contains(err.Error(), "BadDeviceToken") {
		t.Fatalf("got err=%v, want BadDeviceToken", err)
	}
}
