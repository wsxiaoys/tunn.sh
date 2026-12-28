//go:build unix

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/server"
)

// TestExposeSupervisorRealOpenSSHIntegration spins up a real local
// internal/server (with ExposeDomain enabled and T-047 same-member takeover)
// and a local HTTP backend, connects through the real OpenSSH binary via
// exposeSupervisor, serves HTTP traffic with Basic Auth, verifies immediate
// reconnect takeover on simulated netmon wake (no 30s conflict stall), and
// verifies clean route unregistration on Remove.
func TestExposeSupervisorRealOpenSSHIntegration(t *testing.T) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("ssh binary not found on PATH")
	}

	const exposeDomain = "expose.example.com"
	dir := t.TempDir()

	// Generate a throwaway Ed25519 client identity for the test room.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	sshPub, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	authKeyStr := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(sshPub)))

	pemBlock, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("MarshalPrivateKey: %v", err)
	}
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatalf("write private key: %v", err)
	}

	// Start a real local tunn.sh server with ExposeDomain enabled.
	srv, err := server.New(server.Config{
		HostKeyPath:  filepath.Join(dir, "host_ed25519"),
		Public:       "tunn.sh",
		WebAddr:      "127.0.0.1:0",
		ExposeDomain: exposeDomain,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	room, err := srv.Mesh.Store.CreateRoom(authKeyStr)
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh: %v", err)
	}
	go func() { _ = srv.SSH.Serve(sshLn) }()
	t.Cleanup(func() { _ = sshLn.Close() })

	webLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen web: %v", err)
	}
	go func() { _ = srv.Web.Serve(webLn) }()
	t.Cleanup(func() {
		_ = webLn.Close()
		_ = srv.Web.Close()
	})

	// Local HTTP backend served through the reverse SSH tunnel.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend-Host", r.Host)
		_, _ = io.WriteString(w, "hello-from-expose-backend:"+r.URL.Path)
	}))
	t.Cleanup(backend.Close)
	backendAddr := strings.TrimPrefix(backend.URL, "http://")

	netCh := make(chan netmon.Change, 4)
	var logBuf syncBuffer

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sup := newExposeSupervisor(ctx, exposeSupervisorConfig{
		Relay:   func() string { return sshLn.Addr().String() },
		DataDir: func() string { return dir },
		SSH: func() []string {
			return []string{
				sshPath,
				"-F", "/dev/null",
				"-i", keyPath,
				"-o", "IdentitiesOnly=yes",
				"-o", "StrictHostKeyChecking=no",
				"-o", "UserKnownHostsFile=/dev/null",
				"-o", "LogLevel=ERROR",
			}
		},
		Log:            &logBuf,
		SSH443Policy:   func(string) string { return "off" },
		Netmon:         func(context.Context) (<-chan netmon.Change, func()) { return netCh, func() {} },
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     1 * time.Second,
		StopWait:       3 * time.Second,
	})
	defer sup.StopAll()

	// 1. Add named route with Basic Auth and wait for real OpenSSH to connect.
	sup.Upsert(prefs.ExposeRule{
		Name:   "app",
		Target: backendAddr,
		Auth:   "dev:s3cr3t-e2e-pass",
	})

	st, ok := sup.WaitInitial(context.Background(), "app", 10*time.Second)
	if !ok || st.State != exposeStateConnected {
		t.Fatalf("WaitInitial = (%+v, %v), want connected\nlogs:\n%s", st, ok, logBuf.String())
	}
	wantLabel, err := srv.Expose.BuildHostLabel(room.ID, "app")
	if err != nil {
		t.Fatalf("BuildHostLabel: %v", err)
	}
	wantHost := wantLabel + "." + exposeDomain
	wantURL := "https://" + wantHost
	if st.URL != wantURL {
		t.Fatalf("assigned URL = %q, want %q", st.URL, wantURL)
	}
	if strings.Contains(st.URL, room.ID) {
		t.Fatalf("assigned URL %q leaked room.ID %q", st.URL, room.ID)
	}
	if !st.HasAuth {
		t.Fatalf("expected HasAuth=true, got %+v", st)
	}
	if strings.Contains(logBuf.String(), "s3cr3t-e2e-pass") {
		t.Fatalf("supervisor logs leaked plaintext password:\n%s", logBuf.String())
	}

	httpClient := &http.Client{Timeout: 5 * time.Second}
	doReq := func(user, pass string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+webLn.Addr().String()+"/ping", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = wantHost
		if user != "" {
			req.SetBasicAuth(user, pass)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("HTTP GET %s: %v", wantHost, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	// 2. Verify Basic Auth enforcement and end-to-end HTTP traffic.
	resp, _ := doReq("", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", resp.StatusCode)
	}
	resp, body := doReq("dev", "s3cr3t-e2e-pass")
	if resp.StatusCode != http.StatusOK || body != "hello-from-expose-backend:/ping" {
		t.Fatalf("authenticated response = (%d, %q), want (200, hello-from-expose-backend:/ping)", resp.StatusCode, body)
	}

	// 3. Simulate sleep/wake disconnect via netmon -> must reconnect immediately
	// using T-047 same-member atomic takeover (well under 5s, no 30s stall).
	reconnectStart := time.Now()
	netCh <- netmon.Change{Reason: netmon.ReasonWake}

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		cur, exists := sup.Get("app")
		if exists && cur.State == exposeStateConnected && cur.Restarts >= 1 && cur.URL == wantURL {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	cur, _ := sup.Get("app")
	if cur.State != exposeStateConnected || cur.Restarts < 1 || cur.URL != wantURL {
		t.Fatalf("after netmon wake reconnect: %+v (took %v)\nlogs:\n%s", cur, time.Since(reconnectStart), logBuf.String())
	}
	if time.Since(reconnectStart) > 8*time.Second {
		t.Fatalf("reconnect took %v, expected fast T-047 takeover", time.Since(reconnectStart))
	}

	// Traffic still flows cleanly after reconnect.
	resp, body = doReq("dev", "s3cr3t-e2e-pass")
	if resp.StatusCode != http.StatusOK || body != "hello-from-expose-backend:/ping" {
		t.Fatalf("post-reconnect response = (%d, %q), want 200", resp.StatusCode, body)
	}

	// 4. Remove cleanly terminates OpenSSH and unregisters the route on server.
	if !sup.Remove("app") {
		t.Fatal("Remove(app) = false, want true")
	}

	unregDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(unregDeadline) {
		if srv.Expose.Count() == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if srv.Expose.Count() != 0 {
		t.Fatalf("server Expose.Count() = %d after Remove, want 0", srv.Expose.Count())
	}
	resp, _ = doReq("dev", "s3cr3t-e2e-pass")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("post-remove status = %d, want 404", resp.StatusCode)
	}
}
