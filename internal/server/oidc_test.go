package server

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/store"
)

type testOIDCKey struct {
	kid  string
	alg  string
	jwk  map[string]any
	sign func(signingInput []byte) ([]byte, error)
}

func newTestEd25519OIDCKey(t *testing.T, kid string) testOIDCKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testOIDCKey{
		kid: kid,
		alg: "EdDSA",
		jwk: map[string]any{
			"kty": "OKP",
			"crv": "Ed25519",
			"use": "sig",
			"alg": "EdDSA",
			"kid": kid,
			"x":   base64.RawURLEncoding.EncodeToString(pub),
		},
		sign: func(input []byte) ([]byte, error) {
			return ed25519.Sign(priv, input), nil
		},
	}
}

func newTestES256OIDCKey(t *testing.T, kid string) testOIDCKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	xb := priv.X.FillBytes(make([]byte, 32))
	yb := priv.Y.FillBytes(make([]byte, 32))
	return testOIDCKey{
		kid: kid,
		alg: "ES256",
		jwk: map[string]any{
			"kty": "EC",
			"crv": "P-256",
			"use": "sig",
			"alg": "ES256",
			"kid": kid,
			"x":   base64.RawURLEncoding.EncodeToString(xb),
			"y":   base64.RawURLEncoding.EncodeToString(yb),
		},
		sign: func(input []byte) ([]byte, error) {
			h := sha256.Sum256(input)
			r, s, err := ecdsa.Sign(rand.Reader, priv, h[:])
			if err != nil {
				return nil, err
			}
			sig := make([]byte, 64)
			r.FillBytes(sig[:32])
			s.FillBytes(sig[32:])
			return sig, nil
		},
	}
}

func newTestRS256OIDCKey(t *testing.T, kid string) testOIDCKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	eb := big.NewInt(int64(priv.E)).Bytes()
	return testOIDCKey{
		kid: kid,
		alg: "RS256",
		jwk: map[string]any{
			"kty": "RSA",
			"use": "sig",
			"alg": "RS256",
			"kid": kid,
			"n":   base64.RawURLEncoding.EncodeToString(priv.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(eb),
		},
		sign: func(input []byte) ([]byte, error) {
			h := sha256.Sum256(input)
			return rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, h[:])
		},
	}
}

func signTestJWT(t *testing.T, header map[string]any, claims map[string]any, key testOIDCKey) string {
	t.Helper()
	hb, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	hEnc := base64.RawURLEncoding.EncodeToString(hb)
	pEnc := base64.RawURLEncoding.EncodeToString(pb)
	input := hEnc + "." + pEnc
	sig, err := key.sign([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newMockOIDCUpstream(t *testing.T, user string, initialKeys []testOIDCKey, cacheControl string) (
	srv *httptest.Server,
	jwksHits *atomic.Int32,
	execHits *atomic.Int32,
	setKeys func([]testOIDCKey),
	lastExec func() execRequest,
) {
	t.Helper()
	var (
		mu       sync.Mutex
		keys     = append([]testOIDCKey(nil), initialKeys...)
		lastReq  execRequest
		jHits    atomic.Int32
		eHits    atomic.Int32
		jwksPath = "/v1/oidc/" + user + "/jwks.json"
	)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case jwksPath:
			jHits.Add(1)
			mu.Lock()
			jwkList := make([]map[string]any, len(keys))
			for i, k := range keys {
				jwkList[i] = k.jwk
			}
			mu.Unlock()
			if cacheControl != "" {
				w.Header().Set("Cache-Control", cacheControl)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": jwkList})
		case execPath:
			eHits.Add(1)
			body, _ := io.ReadAll(r.Body)
			var req execRequest
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			lastReq = req
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "exec-ok\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &jHits, &eHits,
		func(next []testOIDCKey) {
			mu.Lock()
			keys = append([]testOIDCKey(nil), next...)
			mu.Unlock()
		},
		func() execRequest {
			mu.Lock()
			defer mu.Unlock()
			return lastReq
		}
}

func TestOIDCConfigValidation(t *testing.T) {
	t.Parallel()
	newCfg := func(pub string, upstreams map[string]ExecUpstreamSpec) Config {
		return Config{
			HostKeyPath:   filepath.Join(t.TempDir(), "host_ed25519"),
			Public:        pub,
			ExecUpstreams: upstreams,
		}
	}

	t.Run("default_issuer_uses_public_host_and_defaults_empty_to_tunn_sh", func(t *testing.T) {
		t.Parallel()
		s1, err := New(newCfg("", map[string]ExecUpstreamSpec{
			"now": {URL: "http://127.0.0.1:9000", Caps: []string{ExecCapOIDC, ExecCapTouch}},
		}))
		if err != nil {
			t.Fatalf("New(empty public): %v", err)
		}
		defer s1.Close()
		if got := s1.execUpstreams["now"].Issuer; got != "https://now.tunn.sh" {
			t.Fatalf("default issuer with empty Public = %q, want https://now.tunn.sh", got)
		}
		iss, ok := s1.oidcIssuers["https://now.tunn.sh"]
		if !ok || iss.jwksURL != "http://127.0.0.1:9000/v1/oidc/now/jwks.json" || iss.upstream != "now" {
			t.Fatalf("oidcIssuers entry = %+v (ok=%v)", iss, ok)
		}

		s2, err := New(newCfg("relay.example:2222", map[string]ExecUpstreamSpec{
			"now": {URL: "https://now-internal.example/", Caps: []string{ExecCapOIDC}},
		}))
		if err != nil {
			t.Fatalf("New(custom public): %v", err)
		}
		defer s2.Close()
		if got := s2.execUpstreams["now"].Issuer; got != "https://now.relay.example" {
			t.Fatalf("default issuer = %q, want https://now.relay.example", got)
		}
		if iss := s2.oidcIssuers["https://now.relay.example"]; iss.jwksURL != "https://now-internal.example/v1/oidc/now/jwks.json" {
			t.Fatalf("jwksURL = %q", iss.jwksURL)
		}
	})

	t.Run("explicit_issuer_https_and_loopback_http", func(t *testing.T) {
		t.Parallel()
		s, err := New(newCfg("tunn.sh", map[string]ExecUpstreamSpec{
			"now":   {URL: "http://127.0.0.1:9001", Caps: []string{ExecCapOIDC}, Issuer: "https://issuer.example/v1/"},
			"local": {URL: "http://127.0.0.1:9002", Caps: []string{ExecCapOIDC}, Issuer: "http://127.0.0.1:9002"},
			"v6":    {URL: "http://127.0.0.1:9003", Caps: []string{ExecCapOIDC}, Issuer: "http://[::1]:9003"},
			"lh":    {URL: "http://127.0.0.1:9004", Caps: []string{ExecCapOIDC}, Issuer: "http://localhost:9004"},
		}))
		if err != nil {
			t.Fatalf("New(valid explicit issuers): %v", err)
		}
		defer s.Close()
		if got := s.execUpstreams["now"].Issuer; got != "https://issuer.example/v1" {
			t.Fatalf("normalized issuer = %q, want https://issuer.example/v1", got)
		}
	})

	for _, tc := range []struct {
		name      string
		upstreams map[string]ExecUpstreamSpec
		wantSub   string
	}{
		{
			name: "issuer_without_oidc_cap",
			upstreams: map[string]ExecUpstreamSpec{
				"now": {URL: "https://now.example", Ticket: true, Caps: []string{ExecCapTouch}, Issuer: "https://now.tunn.sh"},
			},
			wantSub: "issuer requires cap",
		},
		{
			name: "http_non_loopback_issuer",
			upstreams: map[string]ExecUpstreamSpec{
				"now": {URL: "https://now.example", Caps: []string{ExecCapOIDC}, Issuer: "http://now.tunn.sh"},
			},
			wantSub: "loopback",
		},
		{
			name: "issuer_with_query",
			upstreams: map[string]ExecUpstreamSpec{
				"now": {URL: "https://now.example", Caps: []string{ExecCapOIDC}, Issuer: "https://now.tunn.sh?a=1"},
			},
			wantSub: "invalid issuer",
		},
		{
			name: "issuer_with_empty_query",
			upstreams: map[string]ExecUpstreamSpec{
				"now": {URL: "https://now.example", Caps: []string{ExecCapOIDC}, Issuer: "https://now.tunn.sh?"},
			},
			wantSub: "invalid issuer",
		},
		{
			name: "issuer_with_fragment",
			upstreams: map[string]ExecUpstreamSpec{
				"now": {URL: "https://now.example", Caps: []string{ExecCapOIDC}, Issuer: "https://now.tunn.sh#frag"},
			},
			wantSub: "invalid issuer",
		},
		{
			name: "issuer_with_userinfo",
			upstreams: map[string]ExecUpstreamSpec{
				"now": {URL: "https://now.example", Caps: []string{ExecCapOIDC}, Issuer: "https://user:pass@now.tunn.sh"},
			},
			wantSub: "invalid issuer",
		},
		{
			name: "duplicate_issuer_across_upstreams",
			upstreams: map[string]ExecUpstreamSpec{
				"a": {URL: "https://a.example", Caps: []string{ExecCapOIDC}, Issuer: "https://shared.example"},
				"b": {URL: "https://b.example", Caps: []string{ExecCapOIDC}, Issuer: "https://shared.example/"},
			},
			wantSub: "duplicate OIDC issuer",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := New(newCfg("tunn.sh", tc.upstreams))
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("New() err = %v, want substring %q", err, tc.wantSub)
			}
		})
	}
}

func TestOIDCJWTVerificationAndJWKSCache(t *testing.T) {
	t.Parallel()

	edKey := newTestEd25519OIDCKey(t, "ed-1")
	ecKey := newTestES256OIDCKey(t, "ec-1")
	rsaKey := newTestRS256OIDCKey(t, "rsa-1")
	edKey2 := newTestEd25519OIDCKey(t, "ed-2")
	edKey3 := newTestEd25519OIDCKey(t, "ed-3")

	upstream, jwksHits, _, setKeys, _ := newMockOIDCUpstream(t, "now", []testOIDCKey{edKey, ecKey, rsaKey}, "public, max-age=300")

	s := newSSHTestServer(t, Config{
		Public: "tunn.sh",
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"now": {URL: upstream.URL, Caps: []string{ExecCapOIDC}},
		},
	})
	var clockMu sync.Mutex
	curTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}
	s.jwksCache.now = getNow

	const iss = "https://now.tunn.sh"
	const roomID = "amber-fox-42"
	baseClaims := func() map[string]any {
		now := getNow()
		return map[string]any{
			"iss": iss,
			"aud": "https://tunn.sh/rooms/" + roomID,
			"sub": "sandbox-1",
			"jti": "jti-001",
			"exp": now.Add(5 * time.Minute).Unix(),
			"nbf": now.Add(-10 * time.Second).Unix(),
		}
	}

	// 1. Unknown issuer MUST be rejected BEFORE any HTTP call (zero SSRF).
	evilClaims := baseClaims()
	evilClaims["iss"] = "https://evil.attacker.example"
	evilTok := signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-1"}, evilClaims, edKey)
	if _, err := s.verifyOIDCToken(context.Background(), evilTok, getNow()); !errors.Is(err, errOIDCUnknownIssuer) {
		t.Fatalf("unknown iss err = %v, want errOIDCUnknownIssuer", err)
	}
	if got := jwksHits.Load(); got != 0 {
		t.Fatalf("unknown iss triggered %d JWKS HTTP calls, want 0", got)
	}

	// 2. EdDSA, ES256, RS256 all verify against the single cached JWKS fetch.
	for _, k := range []testOIDCKey{edKey, ecKey, rsaKey} {
		tok := signTestJWT(t, map[string]any{"alg": k.alg, "kid": k.kid}, baseClaims(), k)
		v, err := s.verifyOIDCToken(context.Background(), tok, getNow())
		if err != nil {
			t.Fatalf("verify %s: %v", k.alg, err)
		}
		if v.RoomID != roomID || v.JTI != "jti-001" || v.Issuer.upstream != "now" {
			t.Fatalf("verify %s result = %+v", k.alg, v)
		}
	}
	if got := jwksHits.Load(); got != 1 {
		t.Fatalf("JWKS hits after 3 algorithms = %d, want 1", got)
	}

	// 3. Array aud form works; wrong host, wrong path, or conflicting rooms fail.
	arrClaims := baseClaims()
	arrClaims["aud"] = []string{"https://other.example", "https://tunn.sh/rooms/" + roomID}
	tokArr := signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-1"}, arrClaims, edKey)
	if v, err := s.verifyOIDCToken(context.Background(), tokArr, getNow()); err != nil || v.RoomID != roomID {
		t.Fatalf("array aud = (%+v, %v), want room %q", v, err, roomID)
	}
	for _, badAud := range []any{
		"https://wrong.example/rooms/" + roomID,
		"https://tunn.sh/rooms/",
		"https://tunn.sh/rooms/" + roomID + "/extra",
		[]string{"https://tunn.sh/rooms/r1", "https://tunn.sh/rooms/r2"},
		12345,
	} {
		c := baseClaims()
		c["aud"] = badAud
		tok := signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-1"}, c, edKey)
		if _, err := s.verifyOIDCToken(context.Background(), tok, getNow()); !errors.Is(err, errOIDCBadAudience) {
			t.Errorf("bad aud %#v: err = %v, want errOIDCBadAudience", badAud, err)
		}
	}

	// 4. alg=none, alg=HS256, and alg-vs-key mismatch rejected.
	noneHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	nonePayBytes, _ := json.Marshal(baseClaims())
	nonePay := base64.RawURLEncoding.EncodeToString(nonePayBytes)
	if _, err := s.verifyOIDCToken(context.Background(), noneHdr+"."+nonePay+".abc", getNow()); !errors.Is(err, errOIDCInvalid) {
		t.Fatalf("alg=none err = %v, want errOIDCInvalid", err)
	}
	// alg mismatch: claim alg=RS256 while referencing ed-1 (EdDSA key).
	algMismatchTok := signTestJWT(t, map[string]any{"alg": "RS256", "kid": "ed-1"}, baseClaims(), edKey)
	if _, err := s.verifyOIDCToken(context.Background(), algMismatchTok, getNow()); !errors.Is(err, errOIDCInvalid) {
		t.Fatalf("alg mismatch err = %v, want errOIDCInvalid", err)
	}
	// Missing jti rejected.
	noJTI := baseClaims()
	delete(noJTI, "jti")
	if _, err := s.verifyOIDCToken(context.Background(), signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-1"}, noJTI, edKey), getNow()); !errors.Is(err, errOIDCInvalid) {
		t.Fatalf("missing jti err = %v, want errOIDCInvalid", err)
	}

	// 5. exp / nbf skew checks (±30s).
	expWithinSkew := baseClaims()
	expWithinSkew["exp"] = getNow().Add(-20 * time.Second).Unix()
	if _, err := s.verifyOIDCToken(context.Background(), signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-1"}, expWithinSkew, edKey), getNow()); err != nil {
		t.Fatalf("exp within 30s skew rejected: %v", err)
	}
	expPastSkew := baseClaims()
	expPastSkew["exp"] = getNow().Add(-35 * time.Second).Unix()
	if _, err := s.verifyOIDCToken(context.Background(), signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-1"}, expPastSkew, edKey), getNow()); !errors.Is(err, errOIDCExpired) {
		t.Fatalf("exp past skew err = %v, want errOIDCExpired", err)
	}
	nbfWithinSkew := baseClaims()
	nbfWithinSkew["nbf"] = getNow().Add(20 * time.Second).Unix()
	if _, err := s.verifyOIDCToken(context.Background(), signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-1"}, nbfWithinSkew, edKey), getNow()); err != nil {
		t.Fatalf("nbf within 30s skew rejected: %v", err)
	}
	nbfPastSkew := baseClaims()
	nbfPastSkew["nbf"] = getNow().Add(35 * time.Second).Unix()
	if _, err := s.verifyOIDCToken(context.Background(), signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-1"}, nbfPastSkew, edKey), getNow()); !errors.Is(err, errOIDCNotYetValid) {
		t.Fatalf("nbf past skew err = %v, want errOIDCNotYetValid", err)
	}

	// 6. kid rotation + 30s refresh cooldown + singleflight coalescing.
	setKeys([]testOIDCKey{edKey, edKey2})
	advance(10 * time.Second) // inside 30s cooldown since initial fetch
	tokKey2 := signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-2"}, baseClaims(), edKey2)
	if _, err := s.verifyOIDCToken(context.Background(), tokKey2, getNow()); !errors.Is(err, errOIDCInvalid) {
		t.Fatalf("unknown kid during 30s cooldown err = %v, want errOIDCInvalid", err)
	}
	if got := jwksHits.Load(); got != 1 {
		t.Fatalf("cooldown violated: JWKS hits = %d, want 1", got)
	}

	// Advance past 30s cooldown -> refreshes and verifies ed-2.
	advance(21 * time.Second)
	tokKey2 = signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-2"}, baseClaims(), edKey2)
	if _, err := s.verifyOIDCToken(context.Background(), tokKey2, getNow()); err != nil {
		t.Fatalf("verify rotated kid after cooldown: %v", err)
	}
	if got := jwksHits.Load(); got != 2 {
		t.Fatalf("JWKS hits after rotation = %d, want 2", got)
	}

	// Concurrent storm for new kid ed-3 after cooldown coalesces via singleflight.
	setKeys([]testOIDCKey{edKey2, edKey3})
	advance(31 * time.Second)
	tokKey3 := signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "ed-3"}, baseClaims(), edKey3)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.verifyOIDCToken(context.Background(), tokKey3, getNow())
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent verify ed-3: %v", err)
		}
	}
	if got := jwksHits.Load(); got != 3 {
		t.Fatalf("singleflight JWKS hits = %d, want 3", got)
	}

	// 7. Cache-Control max-age clamping.
	if got := parseCacheControlMaxAge(""); got != oidcDefaultJWKSTTL {
		t.Errorf("empty Cache-Control = %v, want %v", got, oidcDefaultJWKSTTL)
	}
	if got := parseCacheControlMaxAge("public, max-age=5"); got != oidcMinJWKSTTL {
		t.Errorf("low max-age = %v, want %v", got, oidcMinJWKSTTL)
	}
	if got := parseCacheControlMaxAge("max-age=999999"); got != oidcMaxJWKSTTL {
		t.Errorf("high max-age = %v, want %v", got, oidcMaxJWKSTTL)
	}
	if got := parseCacheControlMaxAge("public, Max-Age=600"); got != 10*time.Minute {
		t.Errorf("normal max-age = %v, want 10m", got)
	}

	// 8. Room.OIDC rule matching (exact string equality, non-string rejection, missing rule).
	rules := []store.OIDCRule{
		{Name: "ci", Issuer: iss, Claims: map[string]string{"repo": "org/app", "env": "prod"}},
	}
	if _, ok := matchOIDCRule(nil, iss, map[string]any{"repo": "org/app"}); ok {
		t.Error("empty rules matched")
	}
	if _, ok := matchOIDCRule(rules, iss, map[string]any{"repo": "org/app", "env": "prod", "extra": "ok"}); !ok {
		t.Error("exact matching claims did not match")
	}
	if _, ok := matchOIDCRule(rules, iss, map[string]any{"repo": "org/app", "env": "staging"}); ok {
		t.Error("mismatched claim value matched")
	}
	if _, ok := matchOIDCRule(rules, iss, map[string]any{"repo": "org/app", "env": true}); ok {
		t.Error("non-string claim matched")
	}
	if _, ok := matchOIDCRule(rules, "https://other.example", map[string]any{"repo": "org/app", "env": "prod"}); ok {
		t.Error("wrong issuer matched")
	}
}

type failingEnrollOIDCStore struct {
	store.Store
	failEnroll atomic.Bool
	failRule   atomic.Bool
}

func (f *failingEnrollOIDCStore) EnrollNode(roomID, keyLine string, opts store.EnrollNodeOptions) (store.EnrollNodeResult, error) {
	if f.failEnroll.Load() {
		return store.EnrollNodeResult{}, store.ErrUnavailable
	}
	return f.Store.EnrollNode(roomID, keyLine, opts)
}

func (f *failingEnrollOIDCStore) EnsureOIDCRule(roomID string, rule store.OIDCRule) error {
	if f.failRule.Load() {
		return store.ErrUnavailable
	}
	return f.Store.EnsureOIDCRule(roomID, rule)
}

func TestConnectOIDCTwoDoorKeylessAndExecAutoBind(t *testing.T) {
	t.Parallel()

	// Parse connect args for --oidc.
	for _, tc := range []struct {
		raw  string
		want connectOpts
	}{
		{"connect --oidc eyJ.abc.sig", connectOpts{oidc: "eyJ.abc.sig"}},
		{"connect --oidc=eyJ.abc.sig --name sb-1", connectOpts{oidc: "eyJ.abc.sig", name: "sb-1"}},
		{"connect --enroll-only --oidc eyJ.abc.sig --name sb-1", connectOpts{enrollOnly: true, oidc: "eyJ.abc.sig", name: "sb-1"}},
		{"connect --ps1 --oidc eyJ.abc.sig --name win-1", connectOpts{ps1: true, oidc: "eyJ.abc.sig", name: "win-1"}},
	} {
		o, err := parseConnectArgs(tc.raw)
		if err != nil || o != tc.want {
			t.Errorf("parseConnectArgs(%q) = (%+v, %v), want %+v", tc.raw, o, err, tc.want)
		}
	}
	for _, bad := range []string{
		"connect --oidc",
		"connect --oidc=",
		"connect --oidc eyJ.a.b --code ABCD-EFGH",
		"connect --oidc eyJ.a.b --ticket tk_abc",
	} {
		if o, err := parseConnectArgs(bad); err == nil {
			t.Errorf("parseConnectArgs(%q) unexpectedly accepted as %+v", bad, o)
		}
	}

	edKey := newTestEd25519OIDCKey(t, "now-k1")
	upstream, _, execHits, _, lastExec := newMockOIDCUpstream(t, "now", []testOIDCKey{edKey}, "max-age=600")

	dir := t.TempDir()
	clientsDir := writeFakeClients(t, map[string][]byte{
		"tunn-linux-amd64":       []byte("fake-linux-amd64"),
		"tunn-linux-arm64":       []byte("fake-linux-arm64"),
		"tunn-darwin-arm64":      []byte("fake-darwin-arm64"),
		"tunn-windows-amd64.exe": []byte("fake-windows-amd64"),
	})
	s := newSSHTestServer(t, Config{
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    filepath.Join(dir, "rooms"),
		ClientsDir:  clientsDir,
		Public:      "tunn.sh",
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"now": {URL: upstream.URL, Caps: []string{ExecCapOIDC, ExecCapTouch}},
		},
	})
	wrapStore := &failingEnrollOIDCStore{Store: s.Mesh.Store}
	s.Mesh.Store = wrapStore
	ln := listenSSHTest(t, s, false)
	addr := ln.Addr().String()

	devSigner, devKey := mintSigner(t)
	room := mustCreateRoom(t, s, devKey)

	mintNowJWT := func(jti string, extra map[string]any) string {
		claims := map[string]any{
			"iss": "https://now.tunn.sh",
			"aud": "https://tunn.sh/rooms/" + room.ID,
			"sub": "sb-worker",
			"jti": jti,
			"exp": time.Now().Add(5 * time.Minute).Unix(),
		}
		for k, v := range extra {
			claims[k] = v
		}
		return signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "now-k1"}, claims, edKey)
	}

	// 1. Before any Room.OIDC rule exists, Door 1 and Door 2 reject without burning jti.
	unauthSigner, _ := mintSigner(t)
	unauthClient := dialSSH(t, addr, unauthSigner)
	jwtBeforeRule := mintNowJWT("jti-before-rule", nil)
	out, _, code := runSSH(t, unauthClient, "connect --oidc "+jwtBeforeRule)
	if code != 0 || !strings.Contains(out, "does not match any room trust rule") {
		t.Fatalf("Door 1 before rule: code=%d out=%q", code, out)
	}
	_, stderr, code := runSSH(t, unauthClient, "connect --enroll-only --oidc "+jwtBeforeRule)
	if code != 1 || !strings.Contains(stderr, "does not match any room trust rule") {
		t.Fatalf("Door 2 before rule: code=%d stderr=%q", code, stderr)
	}

	// 2. cmdExec auto-bind fail-closed: if EnsureOIDCRule fails, POST /v1/exec is NOT called.
	wrapStore.failRule.Store(true)
	devExecClient := dialSSHAs(t, addr, "now", devSigner)
	_, stderr, code = runSSH(t, devExecClient, "create")
	if code != 1 || !strings.Contains(stderr, "OIDC trust rule") {
		t.Fatalf("cmdExec fail-closed: code=%d stderr=%q", code, stderr)
	}
	if execHits.Load() != 0 {
		t.Fatalf("cmdExec called upstream %d times despite EnsureOIDCRule failure", execHits.Load())
	}
	wrapStore.failRule.Store(false)

	// 3. cmdExec auto-binds Room.OIDC before POST /v1/exec, then takes zero-write fast path on 2nd call.
	out, stderr, code = runSSH(t, devExecClient, "create")
	if code != 0 || !strings.Contains(out, "exec-ok") {
		t.Fatalf("cmdExec #1: code=%d out=%q stderr=%q", code, out, stderr)
	}
	if execHits.Load() != 1 || lastExec().Ticket != "" {
		t.Fatalf("cmdExec #1 upstream hits=%d req=%+v", execHits.Load(), lastExec())
	}
	rAfterBind, ok, err := s.Mesh.Store.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room after auto-bind: (%v, %v)", ok, err)
	}
	if len(rAfterBind.OIDC) != 1 || rAfterBind.OIDC[0].Name != "now" || rAfterBind.OIDC[0].Issuer != "https://now.tunn.sh" {
		t.Fatalf("auto-bound Room.OIDC = %+v", rAfterBind.OIDC)
	}
	revAfterBind := rAfterBind.Rev

	// Second cmdExec takes fast path (no EnsureOIDCRule write, Rev unchanged).
	wrapStore.failRule.Store(true) // proves EnsureOIDCRule is NOT even called on steady-state!
	out, stderr, code = runSSH(t, devExecClient, "ls")
	if code != 0 || !strings.Contains(out, "exec-ok") {
		t.Fatalf("cmdExec #2 fast-path: code=%d out=%q stderr=%q", code, out, stderr)
	}
	wrapStore.failRule.Store(false)
	rAfterFast, _, _ := s.Mesh.Store.Room(room.ID)
	if rAfterFast.Rev != revAfterBind {
		t.Fatalf("steady-state cmdExec bumped Rev from %d to %d", revAfterBind, rAfterFast.Rev)
	}

	// 4. Door 1 (`connect --oidc <jwt> --name sb-1`) emits bootstrapper forwarding --oidc and --name,
	// does NOT burn jti, and does NOT enroll the caller's SSH key.
	jwt1 := mintNowJWT("jti-two-door-1", nil)
	out, stderr, code = runSSH(t, unauthClient, "connect --oidc "+jwt1+" --name sb-1")
	if code != 0 {
		t.Fatalf("Door 1 POSIX: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(out, "--oidc '"+jwt1+"'") || !strings.Contains(out, "--name 'sb-1'") {
		t.Fatalf("Door 1 POSIX script missing forwarded flags:\n%s", out)
	}
	if !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("Door 1 POSIX script did not exec connect:\n%s", out)
	}
	// Door 1 PowerShell also forwards --oidc and --name without burning jti.
	outPS1, stderrPS1, codePS1 := runSSH(t, unauthClient, "connect --ps1 --oidc "+jwt1+" --name sb-1")
	if codePS1 != 0 || !strings.Contains(outPS1, "--oidc '"+jwt1+"'") || !strings.Contains(outPS1, "--name 'sb-1'") {
		t.Fatalf("Door 1 PS1: code=%d stderr=%q out=%s", codePS1, stderrPS1, outPS1)
	}

	// 5. Door 2 (`connect --enroll-only --oidc <jwt> --name sb-1`) using the SAME jwt1:
	// First simulate transient EnrollNode failure -> jti MUST be released so retry succeeds!
	hostSigner, hostKey := mintSigner(t)
	hostClient := dialSSH(t, addr, hostSigner)
	wrapStore.failEnroll.Store(true)
	_, stderr, code = runSSH(t, hostClient, "connect --enroll-only --oidc "+jwt1+" --name sb-1")
	if code != 1 {
		t.Fatalf("Door 2 transient failure: code=%d, want 1 (stderr=%q)", code, stderr)
	}
	wrapStore.failEnroll.Store(false)

	// Retry Door 2 with the exact same jwt1 -> succeeds!
	out, stderr, code = runSSH(t, hostClient, "connect --enroll-only --oidc "+jwt1+" --name sb-1")
	if code != 0 {
		t.Fatalf("Door 2 retry after transient failure: code=%d stderr=%q", code, stderr)
	}
	var enrollRes enrollResult
	if err := json.Unmarshal([]byte(out), &enrollRes); err != nil {
		t.Fatalf("decode Door 2 JSON %q: %v", out, err)
	}
	if enrollRes.Name != "sb-1" || enrollRes.Room != room.ID || !enrollRes.Restricted {
		t.Fatalf("Door 2 enrollResult = %+v, want {Name:sb-1 Room:%s Restricted:true}", enrollRes, room.ID)
	}
	rEnrolled, _, _ := s.Mesh.Store.Room(room.ID)
	nd, ok := rEnrolled.Node("sb-1")
	if !ok {
		t.Fatalf("node sb-1 not found in room: %+v", rEnrolled.Nodes)
	}
	if !nd.Restricted || nd.Key != hostKey || nd.HostKey != hostKey {
		t.Fatalf("enrolled node metadata wrong: %+v", nd)
	}
	if uKey, uTarget := nd.UpstreamTarget(); nd.Upstream != "now/sb-1" || uKey != "now" || uTarget != "sb-1" {
		t.Fatalf("enrolled node Upstream = %q (target=%q/%q), want now/sb-1", nd.Upstream, uKey, uTarget)
	}

	// 6. Replay Door 2 with same jwt1 is rejected!
	otherSigner, _ := mintSigner(t)
	otherClient := dialSSH(t, addr, otherSigner)
	_, stderr, code = runSSH(t, otherClient, "connect --enroll-only --oidc "+jwt1)
	if code != 1 || !strings.Contains(stderr, "already been used") {
		t.Fatalf("Door 2 replay: code=%d stderr=%q", code, stderr)
	}

	// 7. Already-enrolled node running Door 1 is refused without burning jti.
	jwtUnused := mintNowJWT("jti-unused-already-node", nil)
	out, _, code = runSSH(t, hostClient, "connect --oidc "+jwtUnused)
	if code != 0 || !strings.Contains(out, "already enrolled as node sb-1") {
		t.Fatalf("already-node Door 1: code=%d out=%q", code, out)
	}
	// Verify jwtUnused was NOT burned by enrolling otherClient via Door 2.
	out, stderr, code = runSSH(t, otherClient, "connect --enroll-only --oidc "+jwtUnused+" --name sb-2")
	if code != 0 {
		t.Fatalf("Door 2 after already-node Door 1 refusal: code=%d stderr=%q", code, stderr)
	}

	// 8. Keyless session forwards --oidc in bootstrapper and refuses --enroll-only --oidc.
	klClient := dialKeylessSSH(t, addr)
	klOut, klErr, klCode := runSSH(t, klClient, "connect --oidc "+jwt1+" --name sb-kl")
	if klCode != 0 || !strings.Contains(klOut, "connect --oidc "+jwt1+" --name sb-kl") {
		t.Fatalf("keyless connect --oidc: code=%d stderr=%q out=%s", klCode, klErr, klOut)
	}
	_, klErr, klCode = runSSH(t, klClient, "connect --enroll-only --oidc "+jwt1)
	if klCode != 1 || !strings.Contains(klErr, "--enroll-only requires an SSH public key") {
		t.Fatalf("keyless connect --enroll-only --oidc: code=%d stderr=%q", klCode, klErr)
	}

	// 9. Exact-claim Room.OIDC rule enforcement in Door 2.
	if err := s.Mesh.Store.EnsureOIDCRule(room.ID, store.OIDCRule{
		Name:   "now",
		Issuer: "https://now.tunn.sh",
		Claims: map[string]string{"env": "prod"},
	}); err != nil {
		t.Fatal(err)
	}
	thirdSigner, _ := mintSigner(t)
	thirdClient := dialSSH(t, addr, thirdSigner)
	jwtWrongClaim := mintNowJWT("jti-claim-miss", map[string]any{"env": "dev"})
	_, stderr, code = runSSH(t, thirdClient, "connect --enroll-only --oidc "+jwtWrongClaim)
	if code != 1 || !strings.Contains(stderr, "does not match any room trust rule") {
		t.Fatalf("claim mismatch Door 2: code=%d stderr=%q", code, stderr)
	}
	jwtRightClaim := mintNowJWT("jti-claim-hit", map[string]any{"env": "prod"})
	out, stderr, code = runSSH(t, thirdClient, "connect --enroll-only --oidc "+jwtRightClaim+" --name sb-prod")
	if code != 0 || !strings.Contains(out, `"name":"sb-prod"`) || !strings.Contains(out, `"restricted":true`) {
		t.Fatalf("claim match Door 2: code=%d out=%q stderr=%q", code, out, stderr)
	}

	// Ensure fake client dir didn't leak anything unexpected.
	if _, err := os.Stat(clientsDir); err != nil {
		t.Fatal(err)
	}
}

func TestWakeOIDCOnlyUpstreamOmitsTicket(t *testing.T) {
	t.Parallel()
	edKey := newTestEd25519OIDCKey(t, "now-k1")
	upstream, _, execHits, _, lastExec := newMockOIDCUpstream(t, "now", []testOIDCKey{edKey}, "max-age=600")

	s := newSSHTestServer(t, Config{
		Public: "tunn.sh",
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"now": {URL: upstream.URL, Ticket: false, Caps: []string{ExecCapOIDC, ExecCapTouch}},
		},
	})
	s.wakeTimeout = 80 * time.Millisecond

	_, devKey := mintSigner(t)
	room := mustCreateRoom(t, s, devKey)
	_, nodeKey := mintSigner(t)
	if _, err := s.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{
		Name:       "sb-wake",
		Restricted: true,
		Upstream:   "now",
	}); err != nil {
		t.Fatal(err)
	}

	// Trigger wakeIfOffline; upstream returns 200 and node does not attach within
	// 80ms timeout, so we verify POST /v1/exec was sent with ["touch", "sb-wake"]
	// and an empty Ticket (since Ticket: false).
	err := s.wakeIfOffline(context.Background(), devKey, "sb-wake", fmt.Errorf("offline"), "", false)
	if err == nil || !strings.Contains(err.Error(), "did not wake in time") {
		t.Fatalf("wakeIfOffline err = %v, want timeout wakeError", err)
	}
	if execHits.Load() != 1 {
		t.Fatalf("wake upstream hits = %d, want 1", execHits.Load())
	}
	got := lastExec()
	if got.User != "now" || got.RoomID != room.ID || got.Ticket != "" || len(got.Args) != 2 || got.Args[0] != "touch" || got.Args[1] != "sb-wake" {
		t.Fatalf("wake execRequest = %+v", got)
	}
}
