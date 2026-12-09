package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"tunn.sh/internal/proto"
)

// TestHealthzRegionWiring: the edge's --edge-region reaches the relay's
// /healthz, which is what `tunn netcheck` reads to report the landing region.
// No platform proxy sits in front here, so this is the off-platform path too.
func TestHealthzRegionWiring(t *testing.T) {
	t.Parallel()
	for _, region := range []string{"", "sin"} {
		dir := t.TempDir()
		s, err := New(Config{
			Addr:        "127.0.0.1:0",
			HostKeyPath: filepath.Join(dir, "host_ed25519"),
			RoomsDir:    dir,
			WebAddr:     "127.0.0.1:0",
			EdgeRegion:  region,
		})
		if err != nil {
			t.Fatalf("New (region %q): %v", region, err)
		}
		if s.Web == nil {
			t.Fatalf("region %q: WebAddr set but no web server", region)
		}
		w := httptest.NewRecorder()
		s.Web.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusOK || w.Body.String() != "ok\n" {
			t.Fatalf("region %q: %d %q", region, w.Code, w.Body.String())
		}
		if got := w.Header().Get(proto.RegionHeader); got != region {
			t.Errorf("region %q: %s = %q, want %q", region, proto.RegionHeader, got, region)
		}
	}
}

// TestHealthzDrainingWiring: Server.draining is wired into the relay's
// /healthz handler, flipping the same handler from 200 to 503.
func TestHealthzDrainingWiring(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := New(Config{
		Addr:        "127.0.0.1:0",
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    dir,
		WebAddr:     "127.0.0.1:0",
		EdgeRegion:  "sin",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.Web == nil {
		t.Fatal("WebAddr set but no web server")
	}

	w := httptest.NewRecorder()
	s.Web.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusOK || w.Body.String() != "ok\n" {
		t.Fatalf("before drain: %d %q", w.Code, w.Body.String())
	}

	s.draining.Store(true)

	w = httptest.NewRecorder()
	s.Web.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("while draining: code = %d, want %d (body %q)", w.Code, http.StatusServiceUnavailable, w.Body.String())
	}
	if got := w.Header().Get(proto.RegionHeader); got != "" {
		t.Errorf("while draining: %s = %q, want empty", proto.RegionHeader, got)
	}
}
