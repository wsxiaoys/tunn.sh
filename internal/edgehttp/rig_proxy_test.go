package edgehttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestRigProxyDisabledByDefault(t *testing.T) {
	h := New(Config{}).Handler()
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/rig"},
		{http.MethodGet, "/rig/pay/abc"},
		{http.MethodPost, "/rig/pay/abc"},
	} {
		req := httptest.NewRequest(tc.method, "https://tunn.sh"+tc.path, nil)
		req.Host = "tunn.sh"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s without RigUpstream = %d, want 404", tc.method, tc.path, rec.Code)
		}
	}
}

func TestRigProxyRoutesAndGuards(t *testing.T) {
	var gotMethod, gotHost, gotPath, gotQuery, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotHost = r.Host
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "rig:"+r.Method+":"+r.URL.Path)
	}))
	t.Cleanup(upstream.Close)

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream: %v", err)
	}
	h := New(Config{RigUpstream: u}).Handler()

	// GET and POST on /rig and /rig/* proxy on siteHost.
	for _, tc := range []struct {
		method string
		path   string
		query  string
		body   string
	}{
		{http.MethodGet, "/rig", "", ""},
		{http.MethodGet, "/rig/", "", ""},
		{http.MethodGet, "/rig/pay/abc", "token=123", ""},
		{http.MethodPost, "/rig/pay/abc", "", `{"ok":true}`},
	} {
		gotMethod, gotHost, gotPath, gotQuery, gotBody = "", "", "", "", ""
		target := "https://tunn.sh" + tc.path
		if tc.query != "" {
			target += "?" + tc.query
		}
		var bodyReader io.Reader
		if tc.body != "" {
			bodyReader = strings.NewReader(tc.body)
		}
		req := httptest.NewRequest(tc.method, target, bodyReader)
		req.Host = "tunn.sh"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d, want 200 (body=%q)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		want := "rig:" + tc.method + ":" + tc.path
		if rec.Body.String() != want {
			t.Errorf("%s %s body = %q, want %q", tc.method, tc.path, rec.Body.String(), want)
		}
		if gotMethod != tc.method {
			t.Errorf("%s %s forwarded method = %q, want %q", tc.method, tc.path, gotMethod, tc.method)
		}
		if gotHost != u.Host {
			t.Errorf("%s %s forwarded Host = %q, want %q", tc.method, tc.path, gotHost, u.Host)
		}
		if gotPath != tc.path {
			t.Errorf("%s %s forwarded path = %q, want %q", tc.method, tc.path, gotPath, tc.path)
		}
		if gotQuery != tc.query {
			t.Errorf("%s %s forwarded query = %q, want %q", tc.method, tc.path, gotQuery, tc.query)
		}
		if gotBody != tc.body {
			t.Errorf("%s %s forwarded body = %q, want %q", tc.method, tc.path, gotBody, tc.body)
		}
	}

	// Non-siteHost must not serve /rig or /rig/*.
	for _, path := range []string{"/rig", "/rig/pay/abc"} {
		gotPath = ""
		req := httptest.NewRequest(http.MethodGet, "https://relay.tunn.sh"+path, nil)
		req.Host = "relay.tunn.sh"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s on relay.tunn.sh = %d, want 404", path, rec.Code)
		}
		if gotPath != "" {
			t.Errorf("GET %s on relay.tunn.sh hit upstream (path=%q)", path, gotPath)
		}
	}

	// Unrelated path does not hit upstream.
	{
		gotPath = ""
		req := httptest.NewRequest(http.MethodGet, "https://tunn.sh/other", nil)
		req.Host = "tunn.sh"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound || gotPath != "" {
			t.Errorf("GET /other = %d (upstream=%q), want 404 without upstream hit", rec.Code, gotPath)
		}
	}
}

func TestRigProxyUpstreamErrorReturns502WithoutLeakingURL(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL, err := url.Parse(dead.URL)
	if err != nil {
		t.Fatalf("parse dead URL: %v", err)
	}
	dead.Close()

	h := New(Config{RigUpstream: deadURL}).Handler()
	req := httptest.NewRequest(http.MethodGet, "https://tunn.sh/rig/pay/abc", nil)
	req.Host = "tunn.sh"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("GET /rig/pay/abc with dead upstream = %d, want 502", rec.Code)
	}
	if strings.Contains(rec.Body.String(), deadURL.Host) {
		t.Errorf("502 body leaked upstream host %q: %q", deadURL.Host, rec.Body.String())
	}
}
