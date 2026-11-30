package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"tunn.sh/internal/webproto"
)

// TestHealthzRegionWiring: the edge's --edge-region reaches the relay's
// /healthz, which is what `tunn netcheck` reads to report the landing region.
// No platform proxy sits in front here, so this is the off-platform path too.
func TestHealthzRegionWiring(t *testing.T) {
	for _, region := range []string{"", "sin"} {
		dir := t.TempDir()
		s, err := New(Config{
			Addr:        "127.0.0.1:0",
			HostKeyPath: filepath.Join(dir, "host_ed25519"),
			RoomsDir:    dir,
			AppURL:      DefaultAppURL,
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
		if got := w.Header().Get(webproto.RegionHeader); got != region {
			t.Errorf("region %q: %s = %q, want %q", region, webproto.RegionHeader, got, region)
		}
	}
}
