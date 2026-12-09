package edgehttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tunn.sh/internal/proto"
)

// TestRootByHost: the apex gets the landing page, any other host gets the
// plain-text response without CSP.
func TestRootByHost(t *testing.T) {
	t.Parallel()
	h := New(Config{}).Handler()
	get := func(host string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	for _, host := range []string{"tunn.sh", "tunn.sh:443", "TUNN.SH."} {
		w := get(host)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
			!strings.Contains(w.Body.String(), "ssh tunn.sh") {
			t.Fatalf("%s: %d %q %.80q", host, w.Code, w.Header().Get("Content-Type"), w.Body.String())
		}
		if csp := w.Header().Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'none'") {
			t.Fatalf("%s: csp %q", host, csp)
		}
	}

	w := get("tunn-sh.fly.dev")
	if w.Code != http.StatusOK || w.Body.String() != "tunn.sh relay — open https://tunn.sh\n" || w.Header().Get("Content-Security-Policy") != "" {
		t.Fatalf("relay: %d %q", w.Code, w.Body.String())
	}
}

// TestHealthzRegion: /healthz carries the edge's region when it has one and
// sets nothing when it has none, so `tunn netcheck` can read the landing
// region off the relay itself.
func TestHealthzRegion(t *testing.T) {
	t.Parallel()
	for _, region := range []string{"", "sin"} {
		h := New(Config{EdgeRegion: region}).Handler()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusOK || w.Body.String() != "ok\n" {
			t.Fatalf("region %q: %d %q", region, w.Code, w.Body.String())
		}
		if got := w.Header().Get(proto.RegionHeader); got != region {
			t.Errorf("region %q: %s = %q, want %q", region, proto.RegionHeader, got, region)
		}
	}
}

// TestGenerate204 pins the captive-portal probe endpoint: a challenge header is
// echoed verbatim in X-Tunn-Response, an absent challenge emits no response
// header, the status is 204 with an empty body, and the region header is set
// iff EdgeRegion is configured.
func TestGenerate204(t *testing.T) {
	t.Parallel()
	for _, region := range []string{"", "sin"} {
		h := New(Config{EdgeRegion: region}).Handler()

		// With challenge nonce.
		req := httptest.NewRequest(http.MethodGet, "/generate_204", nil)
		req.Header.Set(proto.PortalChallengeHeader, "nonce-abc123")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
			t.Fatalf("region %q with challenge: %d %q", region, w.Code, w.Body.String())
		}
		if got := w.Header().Get(proto.PortalResponseHeader); got != "nonce-abc123" {
			t.Errorf("region %q: %s = %q, want %q", region, proto.PortalResponseHeader, got, "nonce-abc123")
		}
		if got := w.Header().Get(proto.RegionHeader); got != region {
			t.Errorf("region %q: %s = %q, want %q", region, proto.RegionHeader, got, region)
		}

		// Without challenge nonce.
		w2 := httptest.NewRecorder()
		h.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/generate_204", nil))
		if w2.Code != http.StatusNoContent || w2.Body.Len() != 0 {
			t.Fatalf("region %q no challenge: %d %q", region, w2.Code, w2.Body.String())
		}
		if _, present := w2.Header()[proto.PortalResponseHeader]; present {
			t.Errorf("region %q: %s unexpectedly present when no challenge sent", region, proto.PortalResponseHeader)
		}
		if got := w2.Header().Get(proto.RegionHeader); got != region {
			t.Errorf("region %q: %s = %q, want %q", region, proto.RegionHeader, got, region)
		}
	}
}
