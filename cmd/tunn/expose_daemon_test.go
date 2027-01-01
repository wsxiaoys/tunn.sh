//go:build unix

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/server"
)

func startExposeTestDaemon(t *testing.T, p prefs.Prefs, nodeFn func(context.Context, node.Config) error) (string, string, <-chan int) {
	t.Helper()
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}
	panelAddr, sockPath, _, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		Mode:            daemonModeUnified,
		PanelListenAddr: "127.0.0.1:0",
		SkipLogFile:     true,
		Deps: daemonDeps{
			ExposeStart:  fakeDaemonExposeStarter("https://%s-room.expose.example.com"),
			ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
		},
	}, nodeFn)
	return panelAddr, sockPath, done
}

func fakeDaemonExposeStarter(urlFmt string) exposeStarter {
	return func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
		p := newFakeExposeProc()
		go func() {
			p.writeStdout(fmt.Sprintf("tunn.sh expose active:\n  "+urlFmt+"\nPress Ctrl-C to stop.\n", spec.Rule.Name))
			<-ctx.Done()
			p.finish(ctx.Err())
		}()
		return p, nil
	}
}

// TestExposeOnlyDaemonDoesNotForceEnableNode verifies the startup invariant:
// booting the unified daemon with persisted Expose rules (and Node & Device
// disabled) starts Expose ONLY and does NOT force-enable Node.
func TestExposeOnlyDaemonDoesNotForceEnableNode(t *testing.T) {
	statusEnv(t)
	var nodeStarts atomic.Int32
	panelAddr, sockPath, _ := startExposeTestDaemon(t, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: false, PeerRelay: true, MDNS: true},
		Expose:    []prefs.ExposeRule{{Name: "web", Target: "3000", PreserveHost: true, Auth: "dev:s3cr3t-pass"}},
	}, func(ctx context.Context, cfg node.Config) error {
		nodeStarts.Add(1)
		<-ctx.Done()
		return nil
	})

	dc := newDaemonClient(sockPath)
	// Wait until the persisted expose rule reaches connected.
	var list exposeListResp
	waitForCond(t, 3*time.Second, "persisted expose rule connected", func() bool {
		var err error
		list, err = dc.exposeList(context.Background())
		return err == nil && len(list.Rules) == 1 && list.Rules[0].State == exposeStateConnected
	})
	if len(list.Rules) != 1 || list.Rules[0].State != exposeStateConnected {
		t.Fatalf("GET /v1/expose = %+v, want 1 connected rule", list)
	}
	if list.Rules[0].URL != "https://web-room.expose.example.com" {
		t.Fatalf("rule URL = %q, want https://web-room.expose.example.com", list.Rules[0].URL)
	}
	if !list.Rules[0].HasAuth {
		t.Fatalf("expected has_auth=true, got %+v", list.Rules[0])
	}

	// Node must NEVER have been started.
	if n := nodeStarts.Load(); n != 0 {
		t.Fatalf("node started %d times on expose-only boot, want 0", n)
	}

	// Verify GET /v1/expose is forbidden over TCP panel (daemon.sock only).
	tcpResp, err := http.Get("http://" + panelAddr + "/v1/expose")
	if err != nil {
		t.Fatalf("GET http://%s/v1/expose: %v", panelAddr, err)
	}
	_ = tcpResp.Body.Close()
	if tcpResp.StatusCode != http.StatusForbidden {
		t.Fatalf("TCP GET /v1/expose status = %d, want 403", tcpResp.StatusCode)
	}

	// Verify GET /v1/expose raw JSON over daemon.sock NEVER leaks plaintext auth password.
	resp, err := dc.httpClient(5 * time.Second).Get("http://daemon/v1/expose")
	if err != nil {
		t.Fatalf("Unix GET /v1/expose: %v", err)
	}
	rawBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Unix GET /v1/expose status = %d, want 200 (body=%s)", resp.StatusCode, rawBody)
	}
	if strings.Contains(string(rawBody), "s3cr3t-pass") {
		t.Fatalf("GET /v1/expose leaked plaintext auth password: %s", rawBody)
	}
	if !strings.Contains(string(rawBody), `"has_auth":true`) {
		t.Fatalf("GET /v1/expose missing has_auth:true: %s", rawBody)
	}

	// Mutations over TCP panel MUST be forbidden (403); daemon.sock only.
	for _, path := range []string{"/v1/expose/add", "/v1/expose/remove"} {
		preq, _ := http.NewRequest(http.MethodPost, "http://"+panelAddr+path, bytes.NewBufferString(`{"target":"3000"}`))
		preq.Header.Set("Content-Type", "application/json")
		presp, err := http.DefaultClient.Do(preq)
		if err != nil {
			t.Fatalf("POST %s over TCP: %v", path, err)
		}
		_ = presp.Body.Close()
		if presp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST %s over TCP status = %d, want 403", path, presp.StatusCode)
		}
	}

	// `tunn status` exits 0 when Expose is live even with Node & Device stopped.
	var statusOut, statusErr strings.Builder
	if code := statusCmd(nil, &statusOut, &statusErr); code != 0 {
		t.Fatalf("tunn status exit = %d, want 0 (out=%q err=%q)", code, statusOut.String(), statusErr.String())
	}
	if !strings.Contains(statusOut.String(), "tunn expose: 1 route(s)") || !strings.Contains(statusOut.String(), "https://web-room.expose.example.com") {
		t.Fatalf("tunn status output missing expose summary:\n%s", statusOut.String())
	}

	// `GET /v1/logs?source=expose` contains [expose] logs and never leaks password.
	var logOut strings.Builder
	if err := dc.fetchLogs(context.Background(), 50, false, logSourceExpose, &logOut); err != nil {
		t.Fatalf("fetchLogs(expose): %v", err)
	}
	if !strings.Contains(logOut.String(), "[expose]") {
		t.Fatalf("expose logs missing [expose] tag:\n%s", logOut.String())
	}
	if strings.Contains(logOut.String(), "s3cr3t-pass") {
		t.Fatalf("expose logs leaked plaintext password:\n%s", logOut.String())
	}
}

// TestDisconnectAndDownKeepDaemonRunningForExpose verifies that `tunn disconnect`
// and `tunn down` keep the unified daemon running while Expose routes remain
// active, and that removing the last Expose route shuts the daemon down once
// Node and Device are both disabled.
func TestDisconnectAndDownKeepDaemonRunningForExpose(t *testing.T) {
	statusEnv(t)
	deps := withAppDeps(t)
	deps.FetchRoomExposes = func(context.Context, string) ([]exposeRoomRoute, error) { return nil, nil }
	dataDir := env.DataDir()

	_, sockPath, daemonDone := startExposeTestDaemon(t, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
		Device:    prefs.DevicePrefs{Enabled: true},
		Expose:    []prefs.ExposeRule{{Name: "api", Target: "8080"}},
	}, nil)

	dc := newDaemonClient(sockPath)
	waitForCond(t, 3*time.Second, "expose rule api connected", func() bool {
		l, err := dc.exposeList(context.Background())
		return err == nil && len(l.Rules) == 1 && l.Rules[0].State == exposeStateConnected
	})

	// 0. Daemon control socket rejects empty name on add/remove, and CLI rejects missing --name.
	if _, err := dc.exposeAdd(context.Background(), exposeAddReq{Name: "", Target: "3000"}); err == nil {
		t.Fatal("daemon exposeAdd with empty name succeeded, want error")
	}
	if _, err := dc.exposeRemove(context.Background(), exposeRemoveReq{Name: "", All: false}); err == nil {
		t.Fatal("daemon exposeRemove with empty name (all=false) succeeded, want error")
	}
	// CLI rejects missing --name even when daemon is running.
	var out, errb strings.Builder
	if code := run([]string{"expose", "3000"}, &out, &errb); code != exitUsage {
		t.Fatalf("tunn expose 3000 (missing --name) exit = %d, want %d", code, exitUsage)
	}
	// `tunn expose rm default` when no rule is literally named "default" must NOT
	// remove sibling routes or alias an unnamed route.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "rm", "default"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose rm default (absent) exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), `route "default" not found`) {
		t.Fatalf("tunn expose rm default stderr = %q, want not found", errb.String())
	}
	if l, err := dc.exposeList(context.Background()); err != nil || len(l.Rules) != 1 || l.Rules[0].Name != "api" {
		t.Fatalf("after rm missing default: list=(%+v, %v), want [api]", l, err)
	}

	// 1. Add a second expose route literally named "default" via CLI.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "3000", "--name", "default", "--auth", "dev:secret-pw"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose 3000 --name default exit = %d, want 0 (out=%q err=%q)", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "https://default-room.expose.example.com") {
		t.Fatalf("tunn expose stdout missing URL:\n%s", out.String())
	}
	if strings.Contains(out.String(), "secret-pw") || strings.Contains(errb.String(), "secret-pw") {
		t.Fatalf("tunn expose CLI output leaked plaintext auth password")
	}
	// Verify prefs.json mode is 0600 and has both rules.
	fi, err := os.Stat(prefs.Path(dataDir))
	if err != nil {
		t.Fatalf("stat prefs.json: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("prefs.json mode = %o, want 0600", fi.Mode().Perm())
	}

	// 2. `tunn disconnect` stops Node but keeps daemon alive (Device + Expose active).
	errb.Reset()
	if code := disconnectCmd(nil, &errb); code != 0 {
		t.Fatalf("tunn disconnect exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "expose") {
		t.Fatalf("disconnect stderr = %q, want mention of expose", errb.String())
	}
	if !dc.probe() {
		t.Fatal("daemon stopped on disconnect despite active expose/device")
	}

	// 3. `tunn down` stops Device but keeps daemon alive (Expose still active).
	errb.Reset()
	if code := runDown(nil, &errb); code != 0 {
		t.Fatalf("tunn down exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "daemon kept running for expose") {
		t.Fatalf("down stderr = %q, want daemon kept running for expose", errb.String())
	}
	if !dc.probe() {
		t.Fatal("daemon stopped on down despite active expose")
	}

	// 4. `tunn expose ls --json` shows both routes, no plaintext auth.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "ls", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose ls --json exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if strings.Contains(out.String(), "secret-pw") {
		t.Fatalf("expose ls --json leaked password: %s", out.String())
	}
	var listResp exposeListResp
	if err := json.Unmarshal([]byte(out.String()), &listResp); err != nil {
		t.Fatalf("unmarshal ls --json: %v", err)
	}
	if len(listResp.Rules) != 2 {
		t.Fatalf("ls --json returned %d rules, want 2: %+v", len(listResp.Rules), listResp.Rules)
	}

	// 5. Removing the literal "default" route (`tunn expose rm default`) keeps daemon alive for `api`.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "rm", "default"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose rm default exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	// Missing <name> without --all is rejected.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "rm"}, &out, &errb); code != exitUsage {
		t.Fatalf("tunn expose rm (no args) exit = %d, want %d", code, exitUsage)
	}
	if !dc.probe() {
		t.Fatal("daemon stopped while route 'api' was still active")
	}

	// 6. Removing the last route (`tunn expose rm api`) shuts down the daemon cleanly.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "rm", "api"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose rm api exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	select {
	case code := <-daemonDone:
		if code != 0 {
			t.Fatalf("daemon exited with code %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down after removing last expose route")
	}

	finalPrefs, err := prefs.Load(dataDir)
	if err != nil {
		t.Fatalf("Load final prefs: %v", err)
	}
	if len(finalPrefs.Expose) != 0 {
		t.Fatalf("final prefs.Expose = %+v, want empty", finalPrefs.Expose)
	}
}

// TestExposeRmAllKeepsDaemonAliveWhenNodeRunning verifies that removing all
// expose routes does NOT shut down the unified daemon while Node is active.
func TestExposeRmAllKeepsDaemonAliveWhenNodeRunning(t *testing.T) {
	statusEnv(t)
	_, sockPath, _ := startExposeTestDaemon(t, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
		Expose:    []prefs.ExposeRule{{Name: "web", Target: "3000"}, {Name: "api", Target: "8080"}},
	}, nil)

	dc := newDaemonClient(sockPath)
	waitForCond(t, 3*time.Second, "2 expose rules registered", func() bool {
		l, err := dc.exposeList(context.Background())
		return err == nil && len(l.Rules) == 2
	})

	var out, errb strings.Builder
	if code := run([]string{"expose", "rm", "--all"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose rm --all exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !dc.probe() {
		t.Fatal("daemon stopped after expose rm --all despite Node still running")
	}
	l, err := dc.exposeList(context.Background())
	if err != nil || len(l.Rules) != 0 {
		t.Fatalf("after expose rm --all: list=(%+v, %v), want empty", l, err)
	}
}

// ── Real OpenSSH integration test (folded from expose_integration_test.go) ──

// TestExposeSupervisorRealOpenSSHIntegration spins up a real local
// internal/server (with ExposeDomain enabled and T-047 same-member takeover)
// and a local HTTP backend, connects through the real OpenSSH binary via
// exposeSupervisor, serves HTTP traffic with Basic Auth, verifies immediate
// reconnect takeover on simulated netmon wake (no 30s conflict stall), and
// verifies clean route unregistration on Remove.
func TestExposeSupervisorRealOpenSSHIntegration(t *testing.T) {
	t.Parallel()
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

	// 1. Add named route with Basic Auth + PreserveHost and wait for in-process Go SSH to connect.
	sup.Upsert(prefs.ExposeRule{
		Name:         "app",
		Target:       backendAddr,
		PreserveHost: true,
		Auth:         "dev:s3cr3t-e2e-pass",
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
	if gotHost := resp.Header.Get("X-Backend-Host"); gotHost != wantHost {
		t.Fatalf("X-Backend-Host = %q, want %q (--preserve-host)", gotHost, wantHost)
	}

	// 2b. Verify in-process defaultFetchRoomExposes (`expose@<relay> ls --json`) returns the active route.
	roomRoutes, err := fetchRoomExposesWithDial(
		context.Background(),
		sshLn.Addr().String(),
		dir,
		[]string{
			sshPath,
			"-F", "/dev/null",
			"-i", keyPath,
			"-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null",
		},
		nil,
	)
	if err != nil {
		t.Fatalf("fetchRoomExposesWithDial: %v", err)
	}
	if len(roomRoutes) != 1 || roomRoutes[0].Name != "app" || roomRoutes[0].URL != wantURL {
		t.Fatalf("roomRoutes = %+v, want [{Name:app URL:%s}]", roomRoutes, wantURL)
	}

	// 3. Simulate sleep/wake disconnect via netmon -> must reconnect immediately
	// using T-047 same-member atomic takeover (well under 5s, no 30s stall).
	reconnectStart := time.Now()
	netCh <- netmon.Change{Reason: netmon.ReasonWake}

	waitForCond(t, 8*time.Second, "expose app reconnected", func() bool {
		cur, exists := sup.Get("app")
		return exists && cur.State == exposeStateConnected && cur.Restarts >= 1 && cur.URL == wantURL
	})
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

	waitForCond(t, 5*time.Second, "server Expose.Count() == 0", func() bool {
		return srv.Expose.Count() == 0
	})
	if srv.Expose.Count() != 0 {
		t.Fatalf("server Expose.Count() = %d after Remove, want 0", srv.Expose.Count())
	}
	resp, _ = doReq("dev", "s3cr3t-e2e-pass")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("post-remove status = %d, want 404", resp.StatusCode)
	}
}

// TestExposeRestartsStaleDaemonOnBinaryMismatch verifies that `tunn expose`
// checks binary_sha256 against the current binary via ensureDaemonReady,
// reusing a matching daemon without restart and replacing a stale daemon while
// persisting the rule before boot so Node mode is not force-enabled.
func TestExposeRestartsStaleDaemonOnBinaryMismatch(t *testing.T) {
	t.Run("matching_hash_reuses_running_daemon", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)

		binPath := filepath.Join(env.CacheDir(), selfupdate.BinaryNameFor(appDeps.effectiveGOOS()))
		if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binPath, []byte("current-expose-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		appDeps.Executable = func() (string, error) { return binPath, nil }

		_, _, _ = startExposeTestDaemon(t, prefs.Prefs{
			SSHConfig: true,
			Node:      prefs.NodePrefs{Enabled: false, PeerRelay: true, MDNS: true},
			Expose:    []prefs.ExposeRule{{Name: "existing", Target: "8080"}},
		}, nil)

		installCalls := 0
		appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
			installCalls++
			return node.InstallResult{Path: "/tmp/tunn.service"}, nil
		}

		var out, errb strings.Builder
		if code := run([]string{"expose", "3000", "--name", "web"}, &out, &errb); code != 0 {
			t.Fatalf("tunn expose exit = %d, want 0 (out=%q err=%q)", code, out.String(), errb.String())
		}
		if installCalls != 0 {
			t.Fatalf("InstallDaemon calls = %d, want 0 when binary hash matches", installCalls)
		}
		if !strings.Contains(out.String(), "https://web-room.expose.example.com") {
			t.Fatalf("tunn expose stdout missing URL:\n%s", out.String())
		}
	})

	t.Run("mismatched_hash_restarts_daemon_and_persists_rule_without_enabling_node", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)

		binPath := filepath.Join(env.CacheDir(), selfupdate.BinaryNameFor(appDeps.effectiveGOOS()))
		if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binPath, []byte("old-binary-v1"), 0o755); err != nil {
			t.Fatal(err)
		}
		appDeps.Executable = func() (string, error) { return binPath, nil }

		var nodeStarts atomic.Int32
		nodeFn := func(ctx context.Context, _ node.Config) error {
			nodeStarts.Add(1)
			<-ctx.Done()
			return nil
		}

		_, _, oldDone := startExposeTestDaemon(t, prefs.Prefs{
			SSHConfig: true,
			Node:      prefs.NodePrefs{Enabled: false, PeerRelay: true, MDNS: true},
			Expose:    []prefs.ExposeRule{{Name: "api", Target: "8080"}},
		}, nodeFn)

		// Simulate binary upgrade on disk while old daemon is still running.
		if err := os.WriteFile(binPath, []byte("new-binary-v2"), 0o755); err != nil {
			t.Fatal(err)
		}

		var (
			installCalls int
			gotCfg       node.Config
			gotBin       string
			preBootPrefs prefs.Prefs
		)
		replacementCtx, replacementCancel := context.WithCancel(context.Background())
		replacementDone := make(chan int, 1)
		t.Cleanup(func() {
			replacementCancel()
			if installCalls > 0 {
				select {
				case <-replacementDone:
				case <-time.After(5 * time.Second):
				}
			}
		})

		appDeps.InstallDaemon = func(cfg node.Config, bin string) (node.InstallResult, error) {
			installCalls++
			gotCfg = cfg
			gotBin = bin
			preBootPrefs, _ = prefs.Load(env.DataDir())

			// Old detached in-process daemon must have exited before replacement starts.
			select {
			case <-oldDone:
			case <-time.After(3 * time.Second):
				return node.InstallResult{}, fmt.Errorf("stale daemon did not exit before InstallDaemon")
			}

			go func() {
				replacementDone <- runUnifiedDaemon(replacementCtx, daemonSupervisorConfig{
					Mode:            daemonModeUnified,
					PanelListenAddr: "127.0.0.1:0",
					SkipLogFile:     true,
					Deps: daemonDeps{
						RunNode:      nodeFn,
						ExposeStart:  fakeDaemonExposeStarter("https://%s-v2.expose.example.com"),
						ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
					},
				}, io.Discard)
			}()
			return node.InstallResult{Fallback: true}, nil
		}

		var out, errb strings.Builder
		if code := run([]string{"expose", "3000", "--name", "web"}, &out, &errb); code != 0 {
			t.Fatalf("tunn expose exit = %d, want 0 (out=%q err=%q)", code, out.String(), errb.String())
		}
		if installCalls != 1 || !gotCfg.ForceRestart || gotBin != binPath {
			t.Fatalf("InstallDaemon = (calls=%d ForceRestart=%v bin=%q), want (1, true, %q)",
				installCalls, gotCfg.ForceRestart, gotBin, binPath)
		}
		// Rule must have been persisted before booting the replacement daemon,
		// and Node must remain disabled.
		foundWeb := false
		for _, r := range preBootPrefs.Expose {
			if r.Name == "web" && r.Target == "127.0.0.1:3000" {
				foundWeb = true
			}
		}
		if !foundWeb || preBootPrefs.Node.Enabled {
			t.Fatalf("pre-boot prefs = %+v, want web rule persisted and Node.Enabled=false", preBootPrefs)
		}
		if !strings.Contains(out.String(), "https://web-v2.expose.example.com") {
			t.Fatalf("tunn expose stdout missing v2 daemon URL:\n%s", out.String())
		}
		if n := nodeStarts.Load(); n != 0 {
			t.Fatalf("node started %d times across expose stale-binary restart, want 0", n)
		}
		// Replacement daemon must now report the updated binary SHA-256.
		wantV2, err := selfupdate.FileSHA256(binPath)
		if err != nil {
			t.Fatal(err)
		}
		rep := fetchDaemonStatus(t, newDaemonClient(daemonSockPath()))
		if rep.BinarySHA256 != wantV2 {
			t.Fatalf("replacement daemon BinarySHA256 = %q, want %q", rep.BinarySHA256, wantV2)
		}
	})
}

// TestStopEndpointsReturnPostStopSubsystemSummary verifies that
// POST /v1/node/stop, POST /v1/device/stop, and POST /v1/expose/remove all
// return accurate post-stop subsystemSummary fields.
func TestStopEndpointsReturnPostStopSubsystemSummary(t *testing.T) {
	statusEnv(t)

	_, sockPath, _ := startExposeTestDaemon(t, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
		Device:    prefs.DevicePrefs{Enabled: true},
		Expose: []prefs.ExposeRule{
			{Name: "web", Target: "3000"},
			{Name: "api", Target: "8080"},
		},
	}, nil)

	dc := newDaemonClient(sockPath)
	waitForCond(t, 3*time.Second, "2 expose routes connected", func() bool {
		l, err := dc.exposeList(context.Background())
		return err == nil && len(l.Rules) == 2
	})

	// 1. Remove one expose route -> 1 expose + node + device still active.
	expRes, err := dc.exposeRemove(context.Background(), exposeRemoveReq{Name: "web"})
	if err != nil {
		t.Fatalf("POST /v1/expose/remove(web): %v", err)
	}
	if expRes.Removed != 1 || expRes.RemainingExpose != 1 || !expRes.NodeRunning || !expRes.DeviceRunning || !expRes.AnyActive {
		t.Fatalf("exposeRemove(web) = %+v, want Removed=1 RemainingExpose=1 NodeRunning=true DeviceRunning=true AnyActive=true", expRes)
	}

	// 2. Stop node -> device + 1 expose remain active.
	nodeRes, err := dc.nodeStop(context.Background())
	if err != nil {
		t.Fatalf("POST /v1/node/stop: %v", err)
	}
	if nodeRes.Running || nodeRes.NodeRunning || !nodeRes.DeviceRunning || nodeRes.RemainingExpose != 1 || !nodeRes.AnyActive {
		t.Fatalf("nodeStop = %+v, want Running=false NodeRunning=false DeviceRunning=true RemainingExpose=1 AnyActive=true", nodeRes)
	}

	// 3. Stop device -> 1 expose remains active (plus PAC restored).
	devRes, err := dc.deviceStop(context.Background())
	if err != nil {
		t.Fatalf("POST /v1/device/stop: %v", err)
	}
	if devRes.Running || len(devRes.Restored) != 1 || devRes.Restored[0] != "Wi-Fi" ||
		devRes.NodeRunning || devRes.DeviceRunning || devRes.RemainingExpose != 1 || !devRes.AnyActive {
		t.Fatalf("deviceStop = %+v, want Running=false Restored=[Wi-Fi] RemainingExpose=1 AnyActive=true", devRes)
	}

	// 4. Remove last expose route -> nothing active.
	expLast, err := dc.exposeRemove(context.Background(), exposeRemoveReq{Name: "api"})
	if err != nil {
		t.Fatalf("POST /v1/expose/remove(api): %v", err)
	}
	if expLast.Removed != 1 || expLast.RemainingExpose != 0 || expLast.NodeRunning || expLast.DeviceRunning || expLast.AnyActive {
		t.Fatalf("exposeRemove(api) = %+v, want Removed=1 AnyActive=false", expLast)
	}

	// 5. Start node alone, then stop -> AnyActive=false.
	if err := dc.nodeStart(context.Background()); err != nil {
		t.Fatalf("nodeStart: %v", err)
	}
	nodeLast, err := dc.nodeStop(context.Background())
	if err != nil {
		t.Fatalf("nodeStop (last): %v", err)
	}
	if nodeLast.Running || nodeLast.AnyActive || nodeLast.NodeRunning || nodeLast.DeviceRunning || nodeLast.RemainingExpose != 0 {
		t.Fatalf("nodeStop (last) = %+v, want all false/0", nodeLast)
	}

	// 6. Start device alone, then stop -> AnyActive=false.
	if _, err := dc.deviceStart(context.Background()); err != nil {
		t.Fatalf("deviceStart: %v", err)
	}
	devLast, err := dc.deviceStop(context.Background())
	if err != nil {
		t.Fatalf("deviceStop (last): %v", err)
	}
	if devLast.Running || devLast.AnyActive || devLast.NodeRunning || devLast.DeviceRunning || devLast.RemainingExpose != 0 {
		t.Fatalf("deviceStop (last) = %+v, want all false/0", devLast)
	}
}

// TestStopCLIOfflineFallbackKeepsOrCleansService verifies the offline
// (no running daemon) prefs.Update fallback across `tunn disconnect`,
// `tunn down`, and `tunn expose rm`: DisconnectNode is NOT called while any
// other subsystem remains enabled in prefs.json, and IS called once the last
// subsystem is disabled.
func TestStopCLIOfflineFallbackKeepsOrCleansService(t *testing.T) {
	t.Run("disconnect_down_then_expose_rm_last", func(t *testing.T) {
		statusEnv(t)
		deps := withAppDeps(t)
		deps.Daemon.RestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }

		disconnectCalls := 0
		deps.DisconnectNode = func(node.Config) ([]string, error) {
			disconnectCalls++
			return []string{"removed test service"}, nil
		}

		saveTestPrefs(t, prefs.Prefs{
			SSHConfig: true,
			Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
			Device:    prefs.DevicePrefs{Enabled: true},
			Expose:    []prefs.ExposeRule{{Name: "web", Target: "3000"}},
		})

		// 1. Offline disconnect keeps service because Device and Expose remain enabled.
		var errb strings.Builder
		if code := disconnectCmd(nil, &errb); code != 0 {
			t.Fatalf("offline disconnect exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if !strings.Contains(errb.String(), "daemon kept running for device and expose") {
			t.Fatalf("offline disconnect stderr = %q, want device and expose notice", errb.String())
		}
		if disconnectCalls != 0 {
			t.Fatalf("DisconnectNode called %d times on offline disconnect, want 0", disconnectCalls)
		}
		p, _ := prefs.Load(env.DataDir())
		if p.Node.Enabled || !p.Device.Enabled || len(p.Expose) != 1 {
			t.Fatalf("prefs after offline disconnect = %+v", p)
		}

		// 2. Offline down keeps service because Expose remains enabled.
		errb.Reset()
		if code := runDown(nil, &errb); code != 0 {
			t.Fatalf("offline down exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if !strings.Contains(errb.String(), "daemon kept running for expose") {
			t.Fatalf("offline down stderr = %q, want expose notice", errb.String())
		}
		if disconnectCalls != 0 {
			t.Fatalf("DisconnectNode called %d times on offline down, want 0", disconnectCalls)
		}
		p, _ = prefs.Load(env.DataDir())
		if p.Device.Enabled || len(p.Expose) != 1 {
			t.Fatalf("prefs after offline down = %+v", p)
		}

		// 3. Offline expose rm removes last subsystem and uninstalls the service.
		var out strings.Builder
		errb.Reset()
		if code := run([]string{"expose", "rm", "web"}, &out, &errb); code != 0 {
			t.Fatalf("offline expose rm exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if disconnectCalls != 1 {
			t.Fatalf("DisconnectNode called %d times after last offline expose rm, want 1", disconnectCalls)
		}
		if !strings.Contains(errb.String(), "tunn.sh: removed test service") {
			t.Fatalf("offline expose rm stderr = %q, want disconnect action output", errb.String())
		}
		p, _ = prefs.Load(env.DataDir())
		if len(p.Expose) != 0 {
			t.Fatalf("prefs.Expose after offline expose rm = %+v, want empty", p.Expose)
		}
	})

	t.Run("expose_rm_offline_keeps_service_when_node_enabled_then_disconnect_cleans", func(t *testing.T) {
		statusEnv(t)
		deps := withAppDeps(t)

		disconnectCalls := 0
		deps.DisconnectNode = func(node.Config) ([]string, error) {
			disconnectCalls++
			return []string{"removed test service"}, nil
		}

		saveTestPrefs(t, prefs.Prefs{
			SSHConfig: true,
			Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
			Expose:    []prefs.ExposeRule{{Name: "web", Target: "3000"}},
		})

		var out, errb strings.Builder
		if code := run([]string{"expose", "rm", "--all"}, &out, &errb); code != 0 {
			t.Fatalf("offline expose rm --all exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if disconnectCalls != 0 {
			t.Fatalf("DisconnectNode called %d times despite Node still enabled, want 0", disconnectCalls)
		}

		errb.Reset()
		if code := disconnectCmd(nil, &errb); code != 0 {
			t.Fatalf("offline disconnect (last) exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if disconnectCalls != 1 {
			t.Fatalf("DisconnectNode called %d times after last offline disconnect, want 1", disconnectCalls)
		}
		if !strings.Contains(errb.String(), "tunn.sh: removed test service") {
			t.Fatalf("offline disconnect stderr = %q, want disconnect action output", errb.String())
		}
	})
}

// TestExposeAddRollbackOnDeterministicErrorAndKeepRetryOnNetworkError verifies:
//   - Deterministic server failures (conflict, restricted, disabled, invalid_name)
//     on `tunn expose` print exact diagnostics, exit non-zero, roll back newly
//     added prefs.json rules (or restore previous rules on update), and stop the
//     worker with zero ghost retries.
//   - Transient network errors keep persistence + background retry intact.
func TestExposeAddRollbackOnDeterministicErrorAndKeepRetryOnNetworkError(t *testing.T) {
	statusEnv(t)
	deps := withAppDeps(t)
	deps.FetchRoomExposes = func(context.Context, string) ([]exposeRoomRoute, error) { return nil, nil }
	deps.ExposeInitialWait = 2 * time.Second
	dataDir := env.DataDir()

	var attempts atomic.Int32
	mode := atomic.Pointer[string]{}
	setMode := func(m string) { mode.Store(&m) }
	setMode("ok")

	starter := func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
		attempts.Add(1)
		p := newFakeExposeProc()
		m := *mode.Load()
		go func() {
			switch m {
			case "ok":
				p.writeStdout(fmt.Sprintf("tunn.sh expose active:\n  https://%s-room.expose.example.com\nPress Ctrl-C to stop.\n", spec.Rule.Name))
				<-ctx.Done()
				p.finish(ctx.Err())
			case "conflict":
				p.writeStderr("Warning: remote port forwarding failed for listen port 80\n")
				p.writeStderr(fmt.Sprintf(`tunn.sh: expose %q failed: already exposed by node "workstation-b" (https://%s-abcdefgh.expose.example.com)`+"\n", spec.Rule.Name, spec.Rule.Name))
				p.finish(errors.New("exit status 1"))
			case "restricted":
				p.writeStderr("tunn.sh: permission denied (restricted nodes cannot expose public routes)\n")
				p.finish(errors.New("exit status 1"))
			case "network":
				p.writeStderr("ssh: connect to host tunn.sh port 22: Network is unreachable\n")
				p.finish(errors.New("exit status 255"))
			}
		}()
		return p, nil
	}

	if err := prefs.Save(dataDir, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
		Expose:    []prefs.ExposeRule{{Name: "existing", Target: "127.0.0.1:4000"}},
	}); err != nil {
		t.Fatal(err)
	}
	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		Mode:            daemonModeUnified,
		PanelListenAddr: "127.0.0.1:0",
		SkipLogFile:     true,
		Deps: daemonDeps{
			ExposeStart:  starter,
			ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
		},
	}, nil)
	dc := newDaemonClient(sockPath)
	waitForCond(t, 3*time.Second, "existing rule connected", func() bool {
		l, err := dc.exposeList(context.Background())
		return err == nil && len(l.Rules) == 1 && l.Rules[0].State == exposeStateConnected
	})

	// 1. New rule hits conflict -> exact stderr with owner, non-zero exit, rolled back from prefs & supervisor.
	setMode("conflict")
	attemptsBefore := attempts.Load()
	var out, errb strings.Builder
	if code := run([]string{"expose", "3000", "--name", "taken"}, &out, &errb); code != exitErr {
		t.Fatalf("conflict expose exit = %d, want %d (out=%q err=%q)", code, exitErr, out.String(), errb.String())
	}
	if !strings.Contains(errb.String(), `already exposed by node "workstation-b"`) {
		t.Fatalf("conflict stderr = %q, want owner workstation-b", errb.String())
	}
	// LocalAPI status returned error_code & conflict_owner; check directly too.
	stConflict, err := dc.exposeAdd(context.Background(), exposeAddReq{Name: "taken", Target: "3000", WaitMs: 2000})
	if err != nil {
		t.Fatalf("dc.exposeAdd(conflict): %v", err)
	}
	if stConflict.ErrorCode != exposeErrConflict || stConflict.ConflictOwner != "workstation-b" {
		t.Fatalf("stConflict = %+v, want error_code=conflict conflict_owner=workstation-b", stConflict)
	}
	pAfter, _ := prefs.Load(dataDir)
	if len(pAfter.Expose) != 1 || pAfter.Expose[0].Name != "existing" {
		t.Fatalf("prefs after conflict rollback = %+v, want only [existing]", pAfter.Expose)
	}
	if l, err := dc.exposeList(context.Background()); err != nil || len(l.Rules) != 1 || l.Rules[0].Name != "existing" {
		t.Fatalf("exposeList after conflict rollback = (%+v, %v), want only [existing]", l, err)
	}
	if attempts.Load() != attemptsBefore+2 {
		t.Fatalf("unexpected retry attempts after rollback: got %d, want %d", attempts.Load(), attemptsBefore+2)
	}

	// 2. Updating an existing rule that hits restricted -> restores previous rule in prefs & supervisor.
	setMode("restricted")
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "5000", "--name", "existing"}, &out, &errb); code != exitErr {
		t.Fatalf("restricted update exit = %d, want %d", code, exitErr)
	}
	if !strings.Contains(errb.String(), "restricted nodes cannot expose") {
		t.Fatalf("restricted stderr = %q", errb.String())
	}
	pAfter, _ = prefs.Load(dataDir)
	if len(pAfter.Expose) != 1 || pAfter.Expose[0].Target != "127.0.0.1:4000" {
		t.Fatalf("prefs after update rollback = %+v, want restored target 127.0.0.1:4000", pAfter.Expose)
	}

	// 3. Transient network error -> does NOT roll back; stays persisted and reconnecting in background.
	setMode("network")
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "8080", "--name", "flaky"}, &out, &errb); code != 0 {
		t.Fatalf("network error expose exit = %d, want 0 (out=%q err=%q)", code, out.String(), errb.String())
	}
	pAfter, _ = prefs.Load(dataDir)
	if len(pAfter.Expose) != 2 {
		t.Fatalf("prefs after transient network error = %+v, want 2 persisted rules", pAfter.Expose)
	}
	if l, err := dc.exposeList(context.Background()); err != nil || len(l.Rules) != 2 {
		t.Fatalf("exposeList after transient network error = (%+v, %v), want 2 rules", l, err)
	}
}

// TestExposeRemoteRevokeCleansPrefsWithoutDisturbingNode verifies that when a
// live expose route receives a server revoke notice, the daemon stops
// reconnecting that route and removes it from prefs.json without disturbing
// sibling expose routes or the Node subsystem.
func TestExposeRemoteRevokeCleansPrefsWithoutDisturbingNode(t *testing.T) {
	statusEnv(t)
	dataDir := env.DataDir()

	procCh := make(chan *fakeExposeProc, 4)
	var webStarts atomic.Int32
	starter := func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
		p := newFakeExposeProc()
		if spec.Rule.Name == "web" {
			webStarts.Add(1)
			procCh <- p
		}
		go func() {
			p.writeStdout(fmt.Sprintf("tunn.sh expose active:\n  https://%s-room.expose.example.com\nPress Ctrl-C to stop.\n", spec.Rule.Name))
			if spec.Rule.Name != "web" {
				<-ctx.Done()
				p.finish(ctx.Err())
			}
		}()
		return p, nil
	}

	if err := prefs.Save(dataDir, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
		Expose: []prefs.ExposeRule{
			{Name: "web", Target: "127.0.0.1:3000"},
			{Name: "api", Target: "127.0.0.1:8080"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		Mode:            daemonModeUnified,
		PanelListenAddr: "127.0.0.1:0",
		SkipLogFile:     true,
		Deps: daemonDeps{
			ExposeStart:  starter,
			ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
		},
	}, nil)
	dc := newDaemonClient(sockPath)
	waitForCond(t, 3*time.Second, "both web and api connected", func() bool {
		l, err := dc.exposeList(context.Background())
		return err == nil && len(l.Rules) == 2 && l.Rules[0].State == exposeStateConnected && l.Rules[1].State == exposeStateConnected
	})

	webProc := <-procCh
	webProc.writeStderr(`tunn.sh: expose "web" revoked by device "laptop-1"` + "\n")
	webProc.finish(errors.New("exit status 1"))

	waitForCond(t, 3*time.Second, "web removed from prefs and daemon", func() bool {
		p, err := prefs.Load(dataDir)
		if err != nil || len(p.Expose) != 1 || p.Expose[0].Name != "api" {
			return false
		}
		l, lerr := dc.exposeList(context.Background())
		return lerr == nil && len(l.Rules) == 1 && l.Rules[0].Name == "api"
	})

	// Node subsystem and sibling api route stay untouched; web never reconnects.
	if !dc.probe() {
		t.Fatal("daemon stopped unexpectedly after single route revoke")
	}
	if webStarts.Load() != 1 {
		t.Fatalf("webStarts = %d, want 1 (must not auto-reconnect)", webStarts.Load())
	}
}

// TestExposeListUnifiedLocalAndRoomRoutes verifies `tunn expose ls`, `--local`,
// `--json`, deduplication, graceful offline fallback, and `expose rm` hint.
func TestExposeListUnifiedLocalAndRoomRoutes(t *testing.T) {
	statusEnv(t)
	deps := withAppDeps(t)
	deps.Daemon.LocalNodeName = func() string { return "workstation-a" }

	_, sockPath, _ := startExposeTestDaemon(t, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
		Expose:    []prefs.ExposeRule{{Name: "web", Target: "127.0.0.1:3000"}},
	}, nil)
	dc := newDaemonClient(sockPath)
	waitForCond(t, 3*time.Second, "local web connected", func() bool {
		l, err := dc.exposeList(context.Background())
		return err == nil && len(l.Rules) == 1 && l.Rules[0].State == exposeStateConnected
	})

	var fetchCalls atomic.Int32
	deps.FetchRoomExposes = func(_ context.Context, _ string) ([]exposeRoomRoute, error) {
		fetchCalls.Add(1)
		return []exposeRoomRoute{
			// Duplicate of local connected route -> must deduplicate in table output.
			{Name: "web", URL: "https://web-room.expose.example.com", Owner: "workstation-a", OwnerKind: "node"},
			// Remote-only route held by another node.
			{Name: "fct", URL: "https://fct-abcdefgh.expose.example.com", Owner: "workstation-b", OwnerKind: "node"},
		}, nil
	}

	// 1. Default `tunn expose ls` merges local + remote with NODE column and deduplicates "web".
	var out, errb strings.Builder
	if code := run([]string{"expose", "ls"}, &out, &errb); code != 0 || errb.String() != "" {
		t.Fatalf("expose ls = (%d, out=%q, err=%q)", code, out.String(), errb.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 { // header + fct + web
		t.Fatalf("expose ls lines = %d, want 3 (header + 2 deduplicated routes):\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], "NODE") || !strings.Contains(lines[0], "TARGET") {
		t.Fatalf("header = %q, want NODE and TARGET columns", lines[0])
	}
	if !strings.Contains(out.String(), "workstation-a (local)") || !strings.Contains(out.String(), "127.0.0.1:3000") {
		t.Fatalf("missing local route details:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "workstation-b") || !strings.Contains(out.String(), "https://fct-abcdefgh.expose.example.com") {
		t.Fatalf("missing remote route details:\n%s", out.String())
	}

	// 2. `--json` preserves `rules` and adds `room_routes`.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "ls", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("expose ls --json = (%d, err=%q)", code, errb.String())
	}
	var listResp exposeListResp
	if err := json.Unmarshal([]byte(out.String()), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Rules) != 1 || len(listResp.RoomRoutes) != 2 {
		t.Fatalf("ls --json = %+v, want 1 rule + 2 room_routes", listResp)
	}

	// 3. `--local` skips remote query completely.
	callsBefore := fetchCalls.Load()
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "ls", "--local", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("expose ls --local --json = (%d, err=%q)", code, errb.String())
	}
	if fetchCalls.Load() != callsBefore {
		t.Fatalf("--local still called FetchRoomExposes (%d -> %d)", callsBefore, fetchCalls.Load())
	}
	if strings.Contains(out.String(), "room_routes") {
		t.Fatalf("--local JSON unexpectedly included room_routes: %s", out.String())
	}

	// 4. Offline / legacy server error degrades gracefully with exit 0 and stderr note.
	deps.FetchRoomExposes = func(context.Context, string) ([]exposeRoomRoute, error) {
		return nil, errors.New("connection refused")
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "ls"}, &out, &errb); code != 0 {
		t.Fatalf("offline expose ls exit = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "workstation-a (local)") || !strings.Contains(errb.String(), "connection refused") {
		t.Fatalf("offline fallback out=%q err=%q", out.String(), errb.String())
	}

	// 5. `tunn expose rm <remote-name>` prints local-not-found + remote revoke hint.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "rm", "fct"}, &out, &errb); code != 0 {
		t.Fatalf("expose rm fct exit = %d, want 0", code)
	}
	if !strings.Contains(errb.String(), `ssh expose@tunn.sh rm fct`) {
		t.Fatalf("expose rm missing stderr = %q, want remote revoke hint", errb.String())
	}
}

// TestExposeRealOpenSSHConflictAndRevoke verifies end-to-end with the real
// OpenSSH client and local tunn.sh server that:
//   - Removing ExitOnForwardFailure=yes delivers exact server conflict errors
//     (error_code=conflict, conflict_owner) to exposeSupervisor.
//   - Remote `ssh expose@... rm <name>` delivers the revoke stderr notice to
//     the owning exposeSupervisor, stops reconnects, and invokes OnRevoked.
func TestExposeRealOpenSSHConflictAndRevoke(t *testing.T) {
	t.Parallel()
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("ssh binary not found on PATH")
	}

	const exposeDomain = "expose.example.com"
	dir := t.TempDir()

	mintKeyFile := func(name string) (string, string) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		sshPub, err := gossh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		authStr := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(sshPub)))
		pemBlock, err := gossh.MarshalPrivateKey(priv, "")
		if err != nil {
			t.Fatal(err)
		}
		pth := filepath.Join(dir, name)
		if err := os.WriteFile(pth, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
			t.Fatal(err)
		}
		return authStr, pth
	}

	devKey, devKeyPath := mintKeyFile("dev_ed25519")
	nodeKey, nodeKeyPath := mintKeyFile("node_ed25519")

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

	room, err := srv.Mesh.Store.CreateRoom(devKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Mesh.Store.AddNode(room.ID, nodeKey, "node-a"); err != nil {
		t.Fatal(err)
	}

	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.SSH.Serve(sshLn) }()
	t.Cleanup(func() { _ = sshLn.Close() })

	sshCmdFor := func(keyPath string) []string {
		return []string{
			sshPath,
			"-F", "/dev/null",
			"-i", keyPath,
			"-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null",
			"-o", "LogLevel=ERROR",
		}
	}

	// 1. node-a exposes "app" via exposeSupervisor.
	revokedCh := make(chan string, 1)
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	supA := newExposeSupervisor(ctxA, exposeSupervisorConfig{
		Relay:        func() string { return sshLn.Addr().String() },
		DataDir:      func() string { return dir },
		SSH:          func() []string { return sshCmdFor(nodeKeyPath) },
		SSH443Policy: func(string) string { return "off" },
		Netmon:       func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
		OnRevoked:    func(name string) { revokedCh <- name },
	})
	defer supA.StopAll()

	supA.Upsert(prefs.ExposeRule{Name: "app", Target: "127.0.0.1:3000"})
	stA, ok := supA.WaitInitial(context.Background(), "app", 10*time.Second)
	if !ok || stA.State != exposeStateConnected {
		t.Fatalf("supA WaitInitial = (%+v, %v), want connected", stA, ok)
	}

	// 2. Device tries to expose the same name "app" via exposeSupervisor -> gets exact conflict_owner="node-a".
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	supB := newExposeSupervisor(ctxB, exposeSupervisorConfig{
		Relay:        func() string { return sshLn.Addr().String() },
		DataDir:      func() string { return dir },
		SSH:          func() []string { return sshCmdFor(devKeyPath) },
		SSH443Policy: func(string) string { return "off" },
		Netmon:       func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
	})
	defer supB.StopAll()

	supB.Upsert(prefs.ExposeRule{Name: "app", Target: "127.0.0.1:4000"})
	stB, ok := supB.WaitInitial(context.Background(), "app", 10*time.Second)
	if !ok || stB.State != exposeStateError {
		t.Fatalf("supB WaitInitial = (%+v, %v), want state=error", stB, ok)
	}
	if stB.ErrorCode != exposeErrConflict || stB.ConflictOwner != "node-a" || !strings.Contains(stB.LastError, `already exposed by node "node-a"`) {
		t.Fatalf("supB conflict status = %+v, want error_code=conflict conflict_owner=node-a", stB)
	}
	supB.StopAll()

	// 3. Device revokes "app" using real OpenSSH `ssh expose@... rm app`.
	host, port, _ := net.SplitHostPort(sshLn.Addr().String())
	rmArgs := append(sshCmdFor(devKeyPath)[1:], "-T", "-o", "BatchMode=yes", "-p", port, "expose@"+host, "rm", "app")
	rmOut, err := exec.Command(sshPath, rmArgs...).CombinedOutput()
	if err != nil || !strings.Contains(string(rmOut), "revoked expose route app") {
		t.Fatalf("ssh rm app = (%v, %q), want revoked expose route app", err, string(rmOut))
	}

	select {
	case got := <-revokedCh:
		if got != "app" {
			t.Fatalf("OnRevoked(%q), want app", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for supA OnRevoked after real OpenSSH rm")
	}
	waitForCond(t, 3*time.Second, "supA worker removed", func() bool {
		return supA.Count() == 0
	})
}

// TestExposeColdStartDeterministicErrorUninstallsService verifies Path A:
// when a cold-start `tunn expose` hits a deterministic error (`conflict`,
// `restricted`, `disabled`) and no other subsystem is enabled, `runExposeAdd`
// shuts down the daemon AND uninstalls the OS autostart service via
// effectiveDisconnectNode. When another subsystem IS active, neither shutdown
// nor service uninstall occurs.
func TestExposeColdStartDeterministicErrorUninstallsService(t *testing.T) {
	deterministicCases := []struct {
		name      string
		stderrMsg string
		wantSub   string
	}{
		{
			name:      "conflict",
			stderrMsg: `tunn.sh: expose "taken" failed: already exposed by node "workstation-b" (https://taken-abcdefgh.expose.example.com)` + "\n",
			wantSub:   `already exposed by node "workstation-b"`,
		},
		{
			name:      "restricted",
			stderrMsg: "tunn.sh: permission denied (restricted nodes cannot expose public routes)\n",
			wantSub:   "restricted nodes cannot expose",
		},
		{
			name:      "disabled",
			stderrMsg: "tunn.sh: public expose is disabled on this server\n",
			wantSub:   "public expose is disabled",
		},
	}

	for _, tc := range deterministicCases {
		t.Run("cold_start_"+tc.name+"_shuts_down_and_uninstalls_service", func(t *testing.T) {
			statusEnv(t)
			deps := withAppDeps(t)
			deps.ExposeInitialWait = 2 * time.Second
			dataDir := env.DataDir()

			// Simulate a host that previously ran `tunn disconnect`.
			saveTestPrefs(t, prefs.Prefs{
				SSHConfig: true,
				Node:      prefs.NodePrefs{Enabled: false, PeerRelay: true, MDNS: true},
			})

			starter := func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
				p := newFakeExposeProc()
				go func() {
					p.writeStderr(tc.stderrMsg)
					p.finish(errors.New("exit status 1"))
				}()
				return p, nil
			}

			daemonCtx, daemonCancel := context.WithCancel(context.Background())
			daemonDone := make(chan int, 1)
			t.Cleanup(func() {
				daemonCancel()
				select {
				case <-daemonDone:
				case <-time.After(3 * time.Second):
				}
			})

			var installCalls, disconnectCalls, nodeStarts atomic.Int32
			deps.InstallDaemon = func(cfg node.Config, bin string) (node.InstallResult, error) {
				installCalls.Add(1)
				go func() {
					daemonDone <- runUnifiedDaemon(daemonCtx, daemonSupervisorConfig{
						Mode:            daemonModeUnified,
						PanelListenAddr: "127.0.0.1:0",
						SkipLogFile:     true,
						Deps: daemonDeps{
							RunNode: func(ctx context.Context, _ node.Config) error {
								nodeStarts.Add(1)
								<-ctx.Done()
								return nil
							},
							FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
							ExposeStart:   starter,
							ExposeNetmon:  func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
						},
					}, io.Discard)
				}()
				return node.InstallResult{Path: "/fake/tunn.service"}, nil
			}
			deps.DisconnectNode = func(cfg node.Config) ([]string, error) {
				disconnectCalls.Add(1)
				return []string{"removed /fake/tunn.service"}, nil
			}

			var out, errb strings.Builder
			if code := run([]string{"expose", "3000", "--name", "taken"}, &out, &errb); code != exitErr {
				t.Fatalf("tunn expose exit = %d, want %d (out=%q err=%q)", code, exitErr, out.String(), errb.String())
			}
			if !strings.Contains(errb.String(), tc.wantSub) {
				t.Fatalf("stderr = %q, want %q", errb.String(), tc.wantSub)
			}
			if installCalls.Load() != 1 {
				t.Fatalf("InstallDaemon calls = %d, want 1", installCalls.Load())
			}
			if disconnectCalls.Load() != 1 {
				t.Fatalf("DisconnectNode calls = %d, want 1", disconnectCalls.Load())
			}
			if nodeStarts.Load() != 0 {
				t.Fatalf("RunNode calls = %d, want 0", nodeStarts.Load())
			}
			select {
			case code := <-daemonDone:
				if code != 0 {
					t.Fatalf("daemon exited with code %d, want 0", code)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("daemon did not shut down after cold-start deterministic expose error")
			}

			saved, err := prefs.Load(dataDir)
			if err != nil {
				t.Fatalf("prefs.Load: %v", err)
			}
			if saved.HasActiveSubsystems() {
				t.Fatalf("prefs after rollback = %+v, want zero active subsystems", saved)
			}
		})
	}

	t.Run("other_subsystem_active_keeps_daemon_and_service", func(t *testing.T) {
		statusEnv(t)
		deps := withAppDeps(t)
		deps.ExposeInitialWait = 2 * time.Second
		dataDir := env.DataDir()

		// Node is already enabled in prefs, but daemon is cold-started by expose.
		saveTestPrefs(t, prefs.Prefs{
			SSHConfig: true,
			Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
		})

		starter := func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
			p := newFakeExposeProc()
			go func() {
				p.writeStderr(`tunn.sh: expose "taken" failed: already exposed by node "workstation-b" (https://taken-abcdefgh.expose.example.com)` + "\n")
				p.finish(errors.New("exit status 1"))
			}()
			return p, nil
		}

		daemonCtx, daemonCancel := context.WithCancel(context.Background())
		daemonDone := make(chan int, 1)
		t.Cleanup(func() {
			daemonCancel()
			select {
			case <-daemonDone:
			case <-time.After(3 * time.Second):
			}
		})

		var disconnectCalls atomic.Int32
		deps.InstallDaemon = func(cfg node.Config, bin string) (node.InstallResult, error) {
			go func() {
				daemonDone <- runUnifiedDaemon(daemonCtx, daemonSupervisorConfig{
					Mode:            daemonModeUnified,
					PanelListenAddr: "127.0.0.1:0",
					SkipLogFile:     true,
					Deps: daemonDeps{
						RunNode: func(ctx context.Context, _ node.Config) error {
							<-ctx.Done()
							return nil
						},
						FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
						ExposeStart:   starter,
						ExposeNetmon:  func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
					},
				}, io.Discard)
			}()
			return node.InstallResult{Path: "/fake/tunn.service"}, nil
		}
		deps.DisconnectNode = func(cfg node.Config) ([]string, error) {
			disconnectCalls.Add(1)
			return nil, nil
		}

		var out, errb strings.Builder
		if code := run([]string{"expose", "3000", "--name", "taken"}, &out, &errb); code != exitErr {
			t.Fatalf("tunn expose exit = %d, want %d", code, exitErr)
		}
		if disconnectCalls.Load() != 0 {
			t.Fatalf("DisconnectNode called %d times while Node was enabled, want 0", disconnectCalls.Load())
		}
		if !newDaemonClient(daemonSockPath()).probe() {
			t.Fatal("daemon stopped unexpectedly despite Node being enabled")
		}
		saved, _ := prefs.Load(dataDir)
		if !saved.Node.Enabled || len(saved.Expose) != 0 {
			t.Fatalf("prefs = %+v, want Node.Enabled=true and Expose empty", saved)
		}
	})
}

// TestExposeRemoteRevokeSoleRuleUninstallsServiceAndExitsZero verifies Path B:
// revoking the sole expose rule when Node and Device are both disabled removes
// the rule from prefs.json, uninstalls the OS autostart service via the
// non-killing UninstallService helper (never calling DisconnectNode/killPID),
// and gracefully shuts down the daemon with exit code 0. A subsequent daemon
// restart against the resulting prefs.json also exits 0 without enabling Node.
func TestExposeRemoteRevokeSoleRuleUninstallsServiceAndExitsZero(t *testing.T) {
	statusEnv(t)
	deps := withAppDeps(t)
	dataDir := env.DataDir()

	var disconnectCalls, uninstallCalls, nodeStarts atomic.Int32
	deps.DisconnectNode = func(node.Config) ([]string, error) {
		disconnectCalls.Add(1)
		t.Errorf("DisconnectNode (killPID path) must never be called from inside running daemon")
		return nil, nil
	}

	procCh := make(chan *fakeExposeProc, 2)
	starter := func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
		p := newFakeExposeProc()
		procCh <- p
		go func() {
			p.writeStdout(fmt.Sprintf("tunn.sh expose active:\n  https://%s-room.expose.example.com\nPress Ctrl-C to stop.\n", spec.Rule.Name))
		}()
		return p, nil
	}

	saveTestPrefs(t, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: false, PeerRelay: true, MDNS: true},
		Expose:    []prefs.ExposeRule{{Name: "web", Target: "127.0.0.1:3000"}},
	})

	_, sockPath, _, daemonDone := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		Mode:            daemonModeUnified,
		PanelListenAddr: "127.0.0.1:0",
		SkipLogFile:     true,
		Deps: daemonDeps{
			ExposeStart:  starter,
			ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
			UninstallService: func(node.Config) ([]string, error) {
				uninstallCalls.Add(1)
				return []string{"removed test unit"}, nil
			},
		},
	}, func(ctx context.Context, _ node.Config) error {
		nodeStarts.Add(1)
		<-ctx.Done()
		return nil
	})

	dc := newDaemonClient(sockPath)
	waitForCond(t, 3*time.Second, "sole expose rule web connected", func() bool {
		l, err := dc.exposeList(context.Background())
		return err == nil && len(l.Rules) == 1 && l.Rules[0].State == exposeStateConnected
	})

	webProc := <-procCh
	webProc.writeStderr(`tunn.sh: expose "web" revoked by device "laptop-1"` + "\n")
	webProc.finish(errors.New("exit status 1"))

	select {
	case code := <-daemonDone:
		if code != 0 {
			t.Fatalf("daemon exited with code %d after sole expose revoke, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down after sole expose rule was revoked")
	}

	if uninstallCalls.Load() != 1 {
		t.Fatalf("UninstallService calls = %d, want 1", uninstallCalls.Load())
	}
	if disconnectCalls.Load() != 0 {
		t.Fatalf("DisconnectNode calls = %d, want 0", disconnectCalls.Load())
	}
	if nodeStarts.Load() != 0 {
		t.Fatalf("RunNode calls = %d, want 0", nodeStarts.Load())
	}

	saved, err := prefs.Load(dataDir)
	if err != nil {
		t.Fatalf("prefs.Load: %v", err)
	}
	if saved.Node.Enabled || saved.Device.Enabled || len(saved.Expose) != 0 {
		t.Fatalf("prefs after sole revoke = %+v, want zero active subsystems", saved)
	}

	// Reboot/restart simulation: runUnifiedDaemon against the emptied prefs
	// must NOT backfill node.enabled=true and must exit 0 cleanly.
	var rebootUninstalls, rebootNodeStarts atomic.Int32
	rebootCode := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
		Mode:            daemonModeUnified,
		PanelListenAddr: "127.0.0.1:0",
		SkipLogFile:     true,
		Deps: daemonDeps{
			RunNode: func(ctx context.Context, _ node.Config) error {
				rebootNodeStarts.Add(1)
				<-ctx.Done()
				return nil
			},
			UninstallService: func(node.Config) ([]string, error) {
				rebootUninstalls.Add(1)
				return nil, nil
			},
		},
	}, io.Discard)
	if rebootCode != 0 {
		t.Fatalf("reboot runUnifiedDaemon exit = %d, want 0", rebootCode)
	}
	if rebootNodeStarts.Load() != 0 {
		t.Fatalf("reboot runUnifiedDaemon started Node %d times, want 0", rebootNodeStarts.Load())
	}
	if rebootUninstalls.Load() != 1 {
		t.Fatalf("reboot runUnifiedDaemon UninstallService calls = %d, want 1", rebootUninstalls.Load())
	}
	afterReboot, _ := prefs.Load(dataDir)
	if afterReboot.Node.Enabled {
		t.Fatalf("reboot backfilled Node.Enabled=true: %+v", afterReboot)
	}
}

// TestExposeRemoteRevokeRacingConcurrentSubsystemEnable verifies that racing
// handleExposeRevoked against concurrent /v1/node/start, /v1/device/start, or
// /v1/expose/add never tears down the daemon or uninstalls the OS service when
// another subsystem wins and becomes active, and cleanly rejects the enable
// with 503 if revoke teardown won first.
func TestExposeRemoteRevokeRacingConcurrentSubsystemEnable(t *testing.T) {
	subsystems := []struct {
		name  string
		path  string
		body  string
		check func(p prefs.Prefs) bool
	}{
		{
			name:  "node_start",
			path:  "/v1/node/start",
			check: func(p prefs.Prefs) bool { return p.Node.Enabled },
		},
		{
			name:  "device_start",
			path:  "/v1/device/start",
			check: func(p prefs.Prefs) bool { return p.Device.Enabled },
		},
		{
			name: "expose_add",
			path: "/v1/expose/add",
			body: `{"name":"api","target":"127.0.0.1:8080","wait_ms":2000}`,
			check: func(p prefs.Prefs) bool {
				for _, r := range p.Expose {
					if r.Name == "api" {
						return true
					}
				}
				return false
			},
		},
	}

	for _, sub := range subsystems {
		t.Run(sub.name, func(t *testing.T) {
			for iter := range 6 {
				statusEnv(t)
				dataDir := env.DataDir()

				procCh := make(chan *fakeExposeProc, 2)
				starter := func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
					p := newFakeExposeProc()
					if spec.Rule.Name == "web" {
						procCh <- p
					}
					go func() {
						p.writeStdout(fmt.Sprintf("tunn.sh expose active:\n  https://%s-room.expose.example.com\nPress Ctrl-C to stop.\n", spec.Rule.Name))
						if spec.Rule.Name != "web" {
							<-ctx.Done()
							p.finish(ctx.Err())
						}
					}()
					return p, nil
				}

				saveTestPrefs(t, prefs.Prefs{
					SSHConfig: true,
					Node:      prefs.NodePrefs{Enabled: false, PeerRelay: true, MDNS: true},
					Expose:    []prefs.ExposeRule{{Name: "web", Target: "127.0.0.1:3000"}},
				})

				var uninstallCalls atomic.Int32
				_, sockPath, cancel, daemonDone := startTestUnifiedDaemon(t, daemonSupervisorConfig{
					Mode:            daemonModeUnified,
					PanelListenAddr: "127.0.0.1:0",
					SkipLogFile:     true,
					Deps: daemonDeps{
						ExposeStart:  starter,
						ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
						UninstallService: func(node.Config) ([]string, error) {
							uninstallCalls.Add(1)
							return nil, nil
						},
					},
				}, nil)

				dc := newDaemonClient(sockPath)
				waitForCond(t, 3*time.Second, "web connected", func() bool {
					l, err := dc.exposeList(context.Background())
					return err == nil && len(l.Rules) == 1 && l.Rules[0].State == exposeStateConnected
				})

				webProc := <-procCh

				gate := make(chan struct{})
				var (
					httpStatus int
					httpErr    error
					wg         sync.WaitGroup
				)
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-gate
					webProc.writeStderr(`tunn.sh: expose "web" revoked by device "laptop-1"` + "\n")
					webProc.finish(errors.New("exit status 1"))
				}()
				go func() {
					defer wg.Done()
					<-gate
					var r io.Reader
					if sub.body != "" {
						r = strings.NewReader(sub.body)
					}
					resp, err := dc.httpClient(5*time.Second).Post("http://daemon"+sub.path, "application/json", r)
					if err != nil {
						httpErr = err
						return
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					httpStatus = resp.StatusCode
				}()
				close(gate)
				wg.Wait()

				// Wait for web to be cleared from prefs (revoke finished processing).
				waitForCond(t, 3*time.Second, "web removed from prefs", func() bool {
					p, err := prefs.Load(dataDir)
					if err != nil {
						return false
					}
					for _, r := range p.Expose {
						if r.Name == "web" {
							return false
						}
					}
					return true
				})

				saved, err := prefs.Load(dataDir)
				if err != nil {
					t.Fatalf("iter %d prefs.Load: %v", iter, err)
				}

				if httpErr == nil && httpStatus == http.StatusOK {
					// Enable won -> daemon MUST stay alive, service MUST NOT be uninstalled,
					// and the enabled subsystem MUST be persisted.
					if uninstallCalls.Load() != 0 {
						t.Fatalf("iter %d: UninstallService called %d times despite %s returning 200 OK", iter, uninstallCalls.Load(), sub.name)
					}
					if !dc.probe() {
						t.Fatalf("iter %d: daemon shut down despite %s returning 200 OK", iter, sub.name)
					}
					if !sub.check(saved) {
						t.Fatalf("iter %d: %s returned 200 OK but prefs missing subsystem: %+v", iter, sub.name, saved)
					}
					cancel()
					<-daemonDone
				} else {
					// Revoke won -> HTTP enable must have failed (503 or closed conn),
					// daemon MUST exit 0, service uninstalled once, and prefs empty.
					if httpErr == nil && httpStatus != http.StatusServiceUnavailable {
						t.Fatalf("iter %d: unexpected HTTP status %d from %s", iter, httpStatus, sub.name)
					}
					select {
					case code := <-daemonDone:
						if code != 0 {
							t.Fatalf("iter %d: daemon exited %d, want 0", iter, code)
						}
					case <-time.After(5 * time.Second):
						t.Fatalf("iter %d: daemon did not exit after revoke won", iter)
					}
					if uninstallCalls.Load() != 1 {
						t.Fatalf("iter %d: UninstallService calls = %d, want 1", iter, uninstallCalls.Load())
					}
					if sub.check(saved) {
						t.Fatalf("iter %d: %s failed (%d, %v) but persisted into prefs: %+v", iter, sub.name, httpStatus, httpErr, saved)
					}
				}
			}
		})
	}
}
