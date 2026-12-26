package edgehttp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tunn.sh/internal/expose"
	"tunn.sh/internal/metrics"
)

type exposeTestInstaller struct{}

func (exposeTestInstaller) InstallSH(string) string  { return "#!/bin/sh\necho tunn-installer\n" }
func (exposeTestInstaller) InstallPS1(string) string { return "Write-Host tunn-installer\n" }
func (exposeTestInstaller) Download(string, string) (ClientDownload, bool) {
	return ClientDownload{}, false
}

func TestExposeDisabledLeavesControlPlaneIntact(t *testing.T) {
	t.Parallel()

	srv := New(Config{
		ExposeDomain: "",
		Installer:    exposeTestInstaller{},
	})
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "http://demo.expose.example.com/healthz", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "ok\n" {
		t.Fatalf("GET /healthz with expose disabled = (%d, %q), want (200, ok\\n)", rr.Code, rr.Body.String())
	}
}

func TestExposeHostIsolationAndSecurityHygiene(t *testing.T) {
	t.Parallel()

	reg := expose.New(context.Background(), expose.Options{})
	t.Cleanup(reg.Close)

	m := metrics.New("")

	var lastHost, lastXFH, lastXFP, lastCustom string
	var leakedXTunn []string

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastHost = r.Host
		lastXFH = r.Header.Get("X-Forwarded-Host")
		lastXFP = r.Header.Get("X-Forwarded-Proto")
		lastCustom = r.Header.Get("X-Custom-Header")
		leakedXTunn = nil
		for k := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-tunn-") {
				leakedXTunn = append(leakedXTunn, k)
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "backend:"+r.URL.Path)
	}))
	t.Cleanup(backend.Close)

	rt, err := reg.Register(expose.RegisterParams{
		RoomID:    "room-alpha",
		Name:      "app",
		MemberKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey1",
		Transport: &rewriteBaseTransport{base: backend.URL, rt: backend.Client().Transport},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if rt.HostLabel != "app-room-alpha" {
		t.Fatalf("HostLabel = %q, want app-room-alpha", rt.HostLabel)
	}

	srv := New(Config{
		ExposeDomain: ".EXPOSE.EXAMPLE.COM.",
		Expose:       reg,
		Installer:    exposeTestInstaller{},
		Metrics:      m,
	})
	h := srv.Handler()

	// 1. Control-plane paths on active expose host must hit backend, never tunn.sh.
	for _, path := range []string{"/v1/pair", "/install.sh", "/healthz", "/generate_204", "/"} {
		req := httptest.NewRequest(http.MethodGet, "http://APP-ROOM-ALPHA.EXPOSE.EXAMPLE.COM:443"+path, nil)
		req.Header.Set("X-Tunn-Key", "SHA256:spoofed")
		req.Header.Set("X-Tunn-Name", "spoofed-device")
		req.Header.Set("X-Tunn-Room", "spoofed-room")
		req.Header["x-tunn-extra"] = []string{"sneaky"}
		req.Header.Set("X-Custom-Header", "keep-me")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s on active expose host: status = %d, want 200", path, rr.Code)
		}
		if got, want := rr.Body.String(), "backend:"+path; got != want {
			t.Fatalf("GET %s body = %q, want %q", path, got, want)
		}
		if lastHost != "localhost" {
			t.Fatalf("GET %s backend Host = %q, want localhost", path, lastHost)
		}
		if lastXFH != "APP-ROOM-ALPHA.EXPOSE.EXAMPLE.COM:443" {
			t.Fatalf("GET %s X-Forwarded-Host = %q", path, lastXFH)
		}
		if lastXFP != "https" {
			t.Fatalf("GET %s X-Forwarded-Proto = %q, want https", path, lastXFP)
		}
		if lastCustom != "keep-me" {
			t.Fatalf("GET %s X-Custom-Header = %q, want keep-me", path, lastCustom)
		}
		if len(leakedXTunn) != 0 {
			t.Fatalf("GET %s leaked X-Tunn-* headers: %v", path, leakedXTunn)
		}
	}

	// 2. Unknown label, multi-label subdomain, and expose apex return 404 on control-plane paths.
	for _, host := range []string{
		"unknown-room.expose.example.com",
		"a.b.expose.example.com",
		"expose.example.com",
	} {
		for _, path := range []string{"/v1/pair", "/install.sh", "/healthz", "/"} {
			req := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusNotFound {
				t.Fatalf("GET http://%s%s: status = %d, want 404 (body=%q)", host, path, rr.Code, rr.Body.String())
			}
		}
	}

	// 3. Normal tunn.sh host still reaches control-plane endpoints.
	req := httptest.NewRequest(http.MethodGet, "http://tunn.sh/install.sh", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "tunn-installer") {
		t.Fatalf("GET http://tunn.sh/install.sh = (%d, %q), want installer", rr.Code, rr.Body.String())
	}
}

func TestExposePreserveHostAndBasicAuth(t *testing.T) {
	t.Parallel()

	reg := expose.New(context.Background(), expose.Options{})
	t.Cleanup(reg.Close)

	var gotHost string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)

	_, err := reg.Register(expose.RegisterParams{
		RoomID:    "room-beta",
		MemberKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey2",
		Transport: &rewriteBaseTransport{base: backend.URL, rt: backend.Client().Transport},
		Config: expose.RouteConfig{
			PreserveHost:  true,
			BasicAuthUser: "dev",
			BasicAuthPass: "secret123",
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	h := New(Config{ExposeDomain: "expose.example.com", Expose: reg}).Handler()

	// Missing auth -> 401 with realm.
	req := httptest.NewRequest(http.MethodGet, "http://room-beta.expose.example.com/", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", rr.Code)
	}
	if got := rr.Header().Get("WWW-Authenticate"); got != `Basic realm="tunn.sh"` {
		t.Fatalf("WWW-Authenticate = %q, want Basic realm=\"tunn.sh\"", got)
	}

	// Wrong auth -> 401.
	req = httptest.NewRequest(http.MethodGet, "http://room-beta.expose.example.com/", nil)
	req.SetBasicAuth("dev", "wrong")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong auth status = %d, want 401", rr.Code)
	}

	// Valid auth -> 200 with preserved public Host.
	req = httptest.NewRequest(http.MethodGet, "http://room-beta.expose.example.com/", nil)
	req.SetBasicAuth("dev", "secret123")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "ok" {
		t.Fatalf("valid auth = (%d, %q), want (200, ok)", rr.Code, rr.Body.String())
	}
	if gotHost != "room-beta.expose.example.com" {
		t.Fatalf("backend Host = %q, want room-beta.expose.example.com", gotHost)
	}
}

type rewriteBaseTransport struct {
	base string
	rt   http.RoundTripper
}

func (t *rewriteBaseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = strings.TrimPrefix(t.base, "http://")
	return t.rt.RoundTrip(clone)
}
