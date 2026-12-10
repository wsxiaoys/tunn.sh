package edgehttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAppProxyDisabledByDefault(t *testing.T) {
	h := New(Config{}).Handler()
	for _, path := range []string{
		"/app",
		"/app/styles.css",
		"/.well-known/apple-app-site-association",
		"/.well-known/assetlinks.json",
	} {
		req := httptest.NewRequest(http.MethodGet, "https://tunn.sh"+path, nil)
		req.Host = "tunn.sh"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s without AppUpstream = %d, want 404", path, rec.Code)
		}
	}
}

func TestAppProxyRoutesAndGuards(t *testing.T) {
	var gotHost, gotPath, gotCookie, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotPath = r.URL.Path
		gotCookie = r.Header.Get("Cookie")
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path == "/app/redirect" {
			http.Redirect(w, r, "https://example.com/release.apk", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "upstream:"+r.URL.Path)
	}))
	t.Cleanup(upstream.Close)

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream: %v", err)
	}
	h := New(Config{AppUpstream: u}).Handler()

	// All whitelisted paths proxy on siteHost, rewrite Host, and strip Cookie/Authorization.
	for _, path := range []string{
		"/app",
		"/app/",
		"/app/styles.css",
		"/app/assets/screen-terminal.webp",
		"/.well-known/apple-app-site-association",
		"/.well-known/assetlinks.json",
	} {
		gotHost, gotPath, gotCookie, gotAuth = "", "", "", ""
		req := httptest.NewRequest(http.MethodGet, "https://tunn.sh"+path, nil)
		req.Host = "tunn.sh"
		req.Header.Set("Cookie", "session=secret")
		req.Header.Set("Authorization", "Bearer top-secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200 (body=%q)", path, rec.Code, rec.Body.String())
		}
		if body := rec.Body.String(); body != "upstream:"+path {
			t.Errorf("GET %s body = %q, want %q", path, body, "upstream:"+path)
		}
		if gotHost != u.Host {
			t.Errorf("GET %s forwarded Host = %q, want %q", path, gotHost, u.Host)
		}
		if gotPath != path {
			t.Errorf("GET %s forwarded path = %q, want %q", path, gotPath, path)
		}
		if gotCookie != "" {
			t.Errorf("GET %s leaked Cookie = %q", path, gotCookie)
		}
		if gotAuth != "" {
			t.Errorf("GET %s leaked Authorization = %q", path, gotAuth)
		}
	}

	// Non-siteHost (e.g. relay.tunn.sh) must not serve /app or the app-link files.
	for _, path := range []string{
		"/app",
		"/app/styles.css",
		"/.well-known/apple-app-site-association",
		"/.well-known/assetlinks.json",
	} {
		gotPath = ""
		req := httptest.NewRequest(http.MethodGet, "https://relay.tunn.sh"+path, nil)
		req.Host = "relay.tunn.sh"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s on relay.tunn.sh = %d, want 404", path, rec.Code)
		}
		if gotPath != "" {
			t.Errorf("GET %s on relay.tunn.sh hit upstream (path=%q), want no upstream request", path, gotPath)
		}
	}

	// 302 redirects from upstream pass straight through (e.g. APK download).
	{
		req := httptest.NewRequest(http.MethodGet, "https://tunn.sh/app/redirect", nil)
		req.Host = "tunn.sh"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://example.com/release.apk" {
			t.Errorf("GET /app/redirect = %d loc=%q, want 302", rec.Code, rec.Header().Get("Location"))
		}
	}

	// POST is rejected (405 Method Not Allowed).
	{
		req := httptest.NewRequest(http.MethodPost, "https://tunn.sh/app", strings.NewReader("x"))
		req.Host = "tunn.sh"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST /app = %d, want 405", rec.Code)
		}
	}

	// Unlisted paths (including the removed /pair alias) stay 404 and never hit upstream.
	for _, path := range []string{
		"/other",
		"/pair",
	} {
		gotPath = ""
		req := httptest.NewRequest(http.MethodGet, "https://tunn.sh"+path, nil)
		req.Host = "tunn.sh"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
		if gotPath != "" {
			t.Errorf("GET %s hit upstream (path=%q), want no upstream request", path, gotPath)
		}
	}

	// Root landing page on tunn.sh is unaffected.
	{
		req := httptest.NewRequest(http.MethodGet, "https://tunn.sh/", nil)
		req.Host = "tunn.sh"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "tunn.sh") {
			t.Errorf("GET / = %d, expected landing page", rec.Code)
		}
	}
}

func TestAppProxyUpstreamErrorReturns502WithoutLeakingURL(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL, err := url.Parse(dead.URL)
	if err != nil {
		t.Fatalf("parse dead URL: %v", err)
	}
	dead.Close()

	h := New(Config{AppUpstream: deadURL}).Handler()
	req := httptest.NewRequest(http.MethodGet, "https://tunn.sh/app", nil)
	req.Host = "tunn.sh"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("GET /app with dead upstream = %d, want 502", rec.Code)
	}
	if strings.Contains(rec.Body.String(), deadURL.Host) {
		t.Errorf("502 body leaked upstream host %q: %q", deadURL.Host, rec.Body.String())
	}
}
