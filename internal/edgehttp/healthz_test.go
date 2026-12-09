package edgehttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

// TestHealthzDraining: /healthz answers 200 with the region header while
// healthy, then switches to 503 without the region header once Draining turns
// true on the same handler.
func TestHealthzDraining(t *testing.T) {
	t.Parallel()
	for _, region := range []string{"", "sin"} {
		var draining atomic.Bool
		h := New(Config{
			EdgeRegion: region,
			Draining:   func() bool { return draining.Load() },
		}).Handler()

		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusOK || w.Body.String() != "ok\n" {
			t.Fatalf("region %q before drain: %d %q", region, w.Code, w.Body.String())
		}
		if got := w.Header().Get(proto.RegionHeader); got != region {
			t.Errorf("region %q before drain: %s = %q, want %q", region, proto.RegionHeader, got, region)
		}

		draining.Store(true)

		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("region %q while draining: code = %d, want %d (body %q)", region, w.Code, http.StatusServiceUnavailable, w.Body.String())
		}
		if got := w.Header().Get(proto.RegionHeader); got != "" {
			t.Errorf("region %q while draining: %s = %q, want empty", region, proto.RegionHeader, got)
		}
	}
}
