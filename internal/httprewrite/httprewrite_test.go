package httprewrite

import (
	"net/http"
	"testing"
)

func TestNormalizeOrigin(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"laptop.tunn:5173", "laptop.tunn:5173"},
		{"  Laptop.TUNN:5173  ", "laptop.tunn:5173"},
		{"http://dev.tunn", "dev.tunn:80"},
		{"http://Box.Tunn:080", "box.tunn:80"},
		{"laptop.tunn.", "laptop.tunn:80"},
		{"laptop.tunn.:3000", "laptop.tunn:3000"},
		{"https://ignored.tunn:5173", ""},
		{"a.b.tunn:5173", ""},
		{"-bad.tunn:5173", ""},
		{".tunn:5173", ""},
		{"example.com:5173", ""},
		{"laptop.tunn:0", ""},
		{"laptop.tunn:65536", ""},
		{"laptop.tunn:notaport", ""},
		{"*", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeOrigin(tc.in); got != tc.want {
			t.Errorf("NormalizeOrigin(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLocalhostAndOrigHostHeader(t *testing.T) {
	t.Parallel()

	if got := LocalhostHeader(""); got != "localhost" {
		t.Errorf("LocalhostHeader(\"\") = %q, want localhost", got)
	}
	if got := LocalhostHeader("80"); got != "localhost" {
		t.Errorf("LocalhostHeader(\"80\") = %q, want localhost", got)
	}
	if got := LocalhostHeader("5173"); got != "localhost:5173" {
		t.Errorf("LocalhostHeader(\"5173\") = %q, want localhost:5173", got)
	}

	if got := OrigHostHeader("laptop.tunn", ""); got != "laptop.tunn" {
		t.Errorf("OrigHostHeader(laptop.tunn, \"\") = %q, want laptop.tunn", got)
	}
	if got := OrigHostHeader("laptop.tunn", "80"); got != "laptop.tunn" {
		t.Errorf("OrigHostHeader(laptop.tunn, 80) = %q, want laptop.tunn", got)
	}
	if got := OrigHostHeader("laptop.tunn", "5173"); got != "laptop.tunn:5173" {
		t.Errorf("OrigHostHeader(laptop.tunn, 5173) = %q, want laptop.tunn:5173", got)
	}
}

func TestRewriteRequestHeaders(t *testing.T) {
	t.Parallel()

	t.Run("default_port_80_same_origin", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "http://laptop.tunn/app", nil)
		req.Header.Set("Origin", "http://Laptop.TUNN")
		req.Header.Set("Referer", "http://laptop.tunn:80/login?next=/app")

		RewriteRequestHeaders(req, "laptop.tunn", "80")
		if req.Host != "localhost" {
			t.Fatalf("Host = %q, want localhost", req.Host)
		}
		if got := req.Header.Get("Origin"); got != "http://localhost" {
			t.Fatalf("Origin = %q, want http://localhost", got)
		}
		if got := req.Header.Get("Referer"); got != "http://localhost/login?next=/app" {
			t.Fatalf("Referer = %q, want http://localhost/login?next=/app", got)
		}
	})

	t.Run("custom_port_same_origin", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "http://laptop.tunn:5173/api", nil)
		req.Header.Set("Origin", "http://laptop.tunn:5173")
		req.Header.Set("Referer", "http://laptop.tunn:5173/page")

		RewriteRequestHeaders(req, "laptop.tunn", "5173")
		if req.Host != "localhost:5173" {
			t.Fatalf("Host = %q, want localhost:5173", req.Host)
		}
		if got := req.Header.Get("Origin"); got != "http://localhost:5173" {
			t.Fatalf("Origin = %q, want http://localhost:5173", got)
		}
		if got := req.Header.Get("Referer"); got != "http://localhost:5173/page" {
			t.Fatalf("Referer = %q, want http://localhost:5173/page", got)
		}
	})

	t.Run("third_party_and_different_port_preserved", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "http://laptop.tunn:5173/api", nil)
		req.Header.Set("Origin", "https://evil.com")
		req.Header.Set("Referer", "http://laptop.tunn:3000/other")

		RewriteRequestHeaders(req, "laptop.tunn", "5173")
		if req.Host != "localhost:5173" {
			t.Fatalf("Host = %q, want localhost:5173", req.Host)
		}
		if got := req.Header.Get("Origin"); got != "https://evil.com" {
			t.Fatalf("Origin mutated to %q", got)
		}
		if got := req.Header.Get("Referer"); got != "http://laptop.tunn:3000/other" {
			t.Fatalf("Referer mutated to %q", got)
		}
	})
}

func TestRewriteResponseHeaders(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		loc      string
		origHost string
		port     string
		want     string
	}{
		{"http://localhost/dash", "laptop.tunn", "80", "http://laptop.tunn/dash"},
		{"http://localhost:80/dash", "laptop.tunn", "80", "http://laptop.tunn/dash"},
		{"http://127.0.0.1/dash", "laptop.tunn", "80", "http://laptop.tunn/dash"},
		{"http://localhost:5173/login?x=1", "laptop.tunn", "5173", "http://laptop.tunn:5173/login?x=1"},
		{"http://127.0.0.1:5173/login", "laptop.tunn", "5173", "http://laptop.tunn:5173/login"},
		// Different port or different host or https is preserved.
		{"http://localhost:3000/other", "laptop.tunn", "5173", "http://localhost:3000/other"},
		{"https://localhost:5173/secure", "laptop.tunn", "5173", "https://localhost:5173/secure"},
		{"http://example.com/out", "laptop.tunn", "5173", "http://example.com/out"},
		{"/relative", "laptop.tunn", "5173", "/relative"},
	} {
		resp := &http.Response{Header: http.Header{"Location": {tc.loc}}}
		RewriteResponseHeaders(resp, tc.origHost, tc.port)
		if got := resp.Header.Get("Location"); got != tc.want {
			t.Errorf("RewriteResponseHeaders(%q, %q, %q) -> %q, want %q", tc.loc, tc.origHost, tc.port, got, tc.want)
		}
	}
}
