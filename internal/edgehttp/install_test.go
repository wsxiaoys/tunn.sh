package edgehttp

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type stubInstaller struct {
	shBase  string
	ps1Base string
	files   map[string]ClientDownload
}

func (s *stubInstaller) InstallSH(baseURL string) string {
	s.shBase = baseURL
	return "#!/bin/sh\necho " + baseURL + "\n"
}

func (s *stubInstaller) InstallPS1(baseURL string) string {
	s.ps1Base = baseURL
	return "# ps1 " + baseURL + "\n"
}

func (s *stubInstaller) Download(goos, goarch string) (ClientDownload, bool) {
	dl, ok := s.files[goos+"/"+goarch]
	return dl, ok
}

func TestInstallRoutesDisabledWhenNil(t *testing.T) {
	t.Parallel()
	h := New(Config{}).Handler()
	for _, path := range []string{"/install.sh", "/install.ps1", "/dl/linux/amd64"} {
		req := httptest.NewRequest(http.MethodGet, "https://tunn.sh"+path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s without Installer = %d, want 404", path, rec.Code)
		}
	}
}

func TestInstallScriptsAndBaseURL(t *testing.T) {
	t.Parallel()
	stub := &stubInstaller{}
	h := New(Config{Installer: stub}).Handler()

	cases := []struct {
		name string
		host string
		xfp  string
		tls  bool
		want string
	}{
		{name: "prod_behind_proxy_no_xfp", host: "tunn.sh", want: "https://tunn.sh"},
		{name: "prod_xfp_https", host: "tunn.sh", xfp: "https", want: "https://tunn.sh"},
		{name: "prod_xfp_http", host: "tunn.sh", xfp: "http", want: "http://tunn.sh"},
		{name: "prod_xfp_list", host: "tunn.sh", xfp: "https, http", want: "https://tunn.sh"},
		{name: "custom_host_default_https", host: "relay.example.com", want: "https://relay.example.com"},
		{name: "loopback_ipv4_http", host: "127.0.0.1:8080", want: "http://127.0.0.1:8080"},
		{name: "loopback_localhost_http", host: "localhost:8080", want: "http://localhost:8080"},
		{name: "loopback_ipv6_http", host: "[::1]:8080", want: "http://[::1]:8080"},
		{name: "loopback_with_tls", host: "127.0.0.1:8443", tls: true, want: "https://127.0.0.1:8443"},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/install.sh", nil)
		req.Host = tc.host
		if tc.xfp != "" {
			req.Header.Set("X-Forwarded-Proto", tc.xfp)
		}
		if tc.tls {
			req.TLS = &tls.ConnectionState{}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", tc.name, rec.Code)
		}
		if stub.shBase != tc.want {
			t.Errorf("%s: baseURL = %q, want %q", tc.name, stub.shBase, tc.want)
		}
		if got := rec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
			t.Errorf("%s: Content-Type = %q", tc.name, got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s: X-Content-Type-Options = %q", tc.name, got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control = %q", tc.name, got)
		}
	}

	// GET /install.ps1
	req := httptest.NewRequest(http.MethodGet, "http://tunn.sh/install.ps1", nil)
	req.Host = "tunn.sh"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /install.ps1 = %d, want 200", rec.Code)
	}
	if stub.ps1Base != "https://tunn.sh" {
		t.Errorf("ps1 baseURL = %q, want https://tunn.sh", stub.ps1Base)
	}
}

func TestDownloadRoute(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	binPath := filepath.Join(dir, "tunn-linux-amd64")
	payload := []byte("fake-elf-binary-payload-1234567890")
	if err := os.WriteFile(binPath, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := &stubInstaller{
		files: map[string]ClientDownload{
			"linux/amd64":  {Path: binPath, Filename: "tunn-linux-amd64"},
			"darwin/arm64": {Path: filepath.Join(dir, "missing"), Filename: "tunn-darwin-arm64"},
		},
	}
	ts := httptest.NewServer(New(Config{Installer: stub}).Handler())
	defer ts.Close()

	// Valid binary download.
	resp, err := http.Get(ts.URL + "/dl/linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dl/linux/amd64 = %d, want 200", resp.StatusCode)
	}
	if string(body) != string(payload) {
		t.Fatalf("body = %q, want %q", body, payload)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("Content-Type = %q, want application/octet-stream", got)
	}
	if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(len(payload)) {
		t.Errorf("Content-Length = %q, want %d", got, len(payload))
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	// Unknown platform -> 404.
	resp, err = http.Get(ts.URL + "/dl/plan9/amd64")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /dl/plan9/amd64 = %d, want 404", resp.StatusCode)
	}

	// Missing file on disk -> 404.
	resp, err = http.Get(ts.URL + "/dl/darwin/arm64")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /dl/darwin/arm64 (missing) = %d, want 404", resp.StatusCode)
	}
}

func TestDownloadRouteRedirect(t *testing.T) {
	t.Parallel()
	const target = "https://github.com/wsxiaoys/tunn.sh/releases/download/prod/tunn-linux-amd64"
	stub := &stubInstaller{
		files: map[string]ClientDownload{
			"linux/amd64": {
				RedirectURL: target,
				Filename:    "tunn-linux-amd64",
			},
		},
	}
	h := New(Config{Installer: stub}).Handler()

	// Configured RedirectURL -> 302 Found with Cache-Control: no-store.
	req := httptest.NewRequest(http.MethodGet, "https://tunn.sh/dl/linux/amd64", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /dl/linux/amd64 = %d, want 302", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != target {
		t.Errorf("Location = %q, want %q", got, target)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	// Unknown platform -> 404.
	req = httptest.NewRequest(http.MethodGet, "https://tunn.sh/dl/plan9/amd64", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /dl/plan9/amd64 = %d, want 404", rec.Code)
	}
}

func TestRequestBaseURLSanitization(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		host string
		want string
	}{
		{"empty falls back to siteHost", "", "https://tunn.sh"},
		{"shell metacharacters rejected", "evil';id;'", "https://tunn.sh"},
		{"whitespace rejected", "bad host", "https://tunn.sh"},
		{"sub-delims rejected", "tunn.sh$(id)", "https://tunn.sh"},
		{"invalid port rejected", "tunn.sh:99999", "https://tunn.sh"},
		{"signed port rejected", "tunn.sh:+80", "https://tunn.sh"},
		{"ipv6 signed port rejected", "[::1]:+443", "https://tunn.sh"},
		{"bracketed IPv6 loopback uses http", "[::1]", "http://[::1]"},
		{"bracketed IPv6 loopback with port uses http", "[::1]:8080", "http://[::1]:8080"},
		{"valid custom host", "relay.example.com:8443", "https://relay.example.com:8443"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://tunn.sh/install.sh", nil)
			req.Host = tc.host
			if got := requestBaseURL(req); got != tc.want {
				t.Errorf("requestBaseURL(Host=%q) = %q, want %q", tc.host, got, tc.want)
			}
		})
	}
}

func TestInstallHostAndProtoSecurityGuards(t *testing.T) {
	t.Parallel()

	stub := &stubInstaller{}
	h := New(Config{Installer: stub}).Handler()

	// Non-positive ports (M-INST-1) and leading dot/hyphen hostnames (M-INST-2)
	// must fall back to siteHost on both /install.sh and /install.ps1.
	badHosts := []struct {
		name string
		host string
	}{
		{"port_zero", "tunn.sh:0"},
		{"negative_port", "tunn.sh:-1"},
		{"custom_host_port_zero", "relay.example.com:0"},
		{"leading_hyphen_flag", "-o"},
		{"leading_hyphen_host", "-evil.com"},
		{"leading_dot_host", ".evil.com"},
	}
	for _, tc := range badHosts {
		t.Run("host/"+tc.name, func(t *testing.T) {
			for _, path := range []string{"/install.sh", "/install.ps1"} {
				req := httptest.NewRequest(http.MethodGet, "http://tunn.sh"+path, nil)
				req.Host = tc.host
				if got := requestBaseURL(req); got != "https://tunn.sh" {
					t.Errorf("%s requestBaseURL(Host=%q) = %q, want https://tunn.sh", path, tc.host, got)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s status = %d, want 200", path, rec.Code)
				}
				body := rec.Body.String()
				if !strings.Contains(body, "https://tunn.sh") {
					t.Errorf("%s body = %q, want fallback https://tunn.sh", path, body)
				}
				if strings.Contains(body, tc.host) {
					t.Errorf("%s reflected untrusted Host %q in body %q", path, tc.host, body)
				}
			}
		})
	}

	// Untrusted X-Forwarded-Proto values (M-INST-4) must be ignored (never reflected).
	protoCases := []struct {
		name string
		host string
		xfp  string
		tls  bool
		want string
	}{
		{"javascript_scheme", "tunn.sh", "javascript", false, "https://tunn.sh"},
		{"shell_injection_scheme", "tunn.sh", `https";id;#`, false, "https://tunn.sh"},
		{"javascript_on_loopback_falls_back_http", "127.0.0.1:8080", "javascript", false, "http://127.0.0.1:8080"},
		{"untrusted_scheme_with_tls_falls_back_https", "127.0.0.1:8443", "ftp", true, "https://127.0.0.1:8443"},
	}
	for _, tc := range protoCases {
		t.Run("xfp/"+tc.name, func(t *testing.T) {
			for _, path := range []string{"/install.sh", "/install.ps1"} {
				req := httptest.NewRequest(http.MethodGet, "http://tunn.sh"+path, nil)
				req.Host = tc.host
				req.Header.Set("X-Forwarded-Proto", tc.xfp)
				if tc.tls {
					req.TLS = &tls.ConnectionState{}
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s status = %d, want 200", path, rec.Code)
				}
				body := rec.Body.String()
				if !strings.Contains(body, tc.want) {
					t.Errorf("%s body = %q, want %q", path, body, tc.want)
				}
				if strings.Contains(body, tc.xfp+"://") {
					t.Errorf("%s reflected untrusted X-Forwarded-Proto %q in body %q", path, tc.xfp, body)
				}
			}
		})
	}
}

func TestDownloadRouteRejectsDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stub := &stubInstaller{
		files: map[string]ClientDownload{
			"linux/arm64": {Path: dir, Filename: "tunn-linux-arm64"},
		},
	}
	h := New(Config{Installer: stub}).Handler()

	req := httptest.NewRequest(http.MethodGet, "https://tunn.sh/dl/linux/arm64", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /dl/linux/arm64 pointing to directory = %d, want 404", rec.Code)
	}
}
