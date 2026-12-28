package server

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/expose"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

func startExposeTestServer(t *testing.T, cfg Config) (*Server, string) {
	t.Helper()
	if cfg.ExposeDomain == "" {
		cfg.ExposeDomain = "expose.example.com"
	}
	s := newSSHTestServer(t, cfg)
	return s, listenSSHTest(t, s, false).Addr().String()
}

func mustExposeLabel(t *testing.T, s *Server, roomID, name string) string {
	t.Helper()
	label, err := s.Expose.BuildHostLabel(roomID, name)
	if err != nil {
		t.Fatalf("BuildHostLabel(%q, %q): %v", roomID, name, err)
	}
	if strings.Contains(label, strings.ToLower(roomID)) {
		t.Fatalf("BuildHostLabel(%q, %q) = %q leaked roomID", roomID, name, label)
	}
	return label
}

func waitForExposeCond(t *testing.T, desc string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func startForwardedHTTPServer(t *testing.T, ln net.Listener, handler http.Handler) {
	t.Helper()
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func TestExposeDisabledRejectsForwardAndSession(t *testing.T) {
	s, addr := startSSHTestServer(t) // ExposeDomain == ""

	if s.SSH.ReversePortForwardingCallback != nil {
		t.Fatal("ReversePortForwardingCallback must remain nil")
	}

	signer, key := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(key); err != nil {
		t.Fatal(err)
	}

	c := dialSSHAs(t, addr, "expose", signer)
	if _, err := c.Listen("tcp", "127.0.0.1:80"); err == nil {
		t.Fatal("expected tcpip-forward to be rejected when ExposeDomain is empty")
	}
	if s.Expose.Count() != 0 {
		t.Fatalf("Expose.Count() = %d, want 0", s.Expose.Count())
	}

	_, stderr, code := runSSH(t, c, "")
	if code == 0 {
		t.Fatalf("expose@ session exit code = 0 when disabled, want non-zero")
	}
	if !strings.Contains(stderr, "disabled") {
		t.Fatalf("stderr = %q, want mention of disabled", stderr)
	}
}

func TestExposeRequiresExposeUser(t *testing.T) {
	s, addr := startExposeTestServer(t, Config{})

	signer, key := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(key); err != nil {
		t.Fatal(err)
	}

	for _, user := range []string{"tunn", "skills", "root"} {
		c := dialSSHAs(t, addr, user, signer)
		if _, err := c.Listen("tcp", "127.0.0.1:80"); err == nil {
			t.Fatalf("expected tcpip-forward as %q to be rejected", user)
		}
	}
	if s.Expose.Count() != 0 {
		t.Fatalf("Expose.Count() = %d, want 0", s.Expose.Count())
	}

	// "expose" must be reserved in execUpstreams config too.
	if _, err := parseExecUpstreams(map[string]ExecUpstreamSpec{
		"expose": {URL: "http://127.0.0.1:9999"},
	}); err == nil {
		t.Fatal("expected parseExecUpstreams to reject reserved username 'expose'")
	}
}

func TestExposeAccessControl(t *testing.T) {
	s, addr := startExposeTestServer(t, Config{})

	// Set up room with: a device, an unrestricted node, and a restricted node.
	devSigner, devKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(devKey)
	if err != nil {
		t.Fatal(err)
	}
	unrestrictedSigner, unrestrictedKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, unrestrictedKey, "open-node"); err != nil {
		t.Fatal(err)
	}
	restrictedSigner, restrictedKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, restrictedKey, "locked-node"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.SetNodeRestricted(room.ID, "locked-node", true); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	// 1. Unknown key rejected (both tcpip-forward and expose@ session).
	cUnknown := dialSSHAs(t, addr, "expose", unknownSigner)
	if _, err := cUnknown.Listen("tcp", "127.0.0.1:80"); err == nil {
		t.Fatal("unknown key: expected tcpip-forward rejection")
	}
	_, stderr, code := runSSH(t, cUnknown, "")
	if code == 0 || !strings.Contains(stderr, "permission denied") {
		t.Fatalf("unknown key session = (code=%d, stderr=%q), want permission denied", code, stderr)
	}

	// 2. Restricted node rejected (both tcpip-forward and expose@ session).
	cRestricted := dialSSHAs(t, addr, "expose", restrictedSigner)
	if _, err := cRestricted.Listen("tcp", "127.0.0.1:80"); err == nil {
		t.Fatal("restricted node: expected tcpip-forward rejection")
	}
	_, stderr, code = runSSH(t, cRestricted, "")
	if code == 0 || !strings.Contains(stderr, "restricted") {
		t.Fatalf("restricted node session = (code=%d, stderr=%q), want restricted error", code, stderr)
	}

	// 3. Keyless client rejected.
	keylessCfg := &gossh.ClientConfig{
		User: "expose",
		Auth: []gossh.AuthMethod{
			gossh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
				return make([]string, len(questions)), nil
			}),
		},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
	cKeyless, err := gossh.Dial("tcp", addr, keylessCfg)
	if err != nil {
		t.Fatalf("keyless dial: %v", err)
	}
	defer cKeyless.Close()
	if _, err := cKeyless.Listen("tcp", "127.0.0.1:80"); err == nil {
		t.Fatal("keyless client: expected tcpip-forward rejection")
	}
	_, stderr, code = runSSH(t, cKeyless, "")
	if code == 0 || !strings.Contains(stderr, "no SSH key") {
		t.Fatalf("keyless session = (code=%d, stderr=%q), want no SSH key hint", code, stderr)
	}

	// 4. Unrestricted node allowed.
	cOpen := dialSSHAs(t, addr, "expose", unrestrictedSigner)
	lnOpen, err := cOpen.Listen("tcp", "nodeapp:80")
	if err != nil {
		t.Fatalf("unrestricted node Listen: %v", err)
	}
	defer lnOpen.Close()

	// 5. Device allowed.
	cDev := dialSSHAs(t, addr, "expose", devSigner)
	lnDev, err := cDev.Listen("tcp", "devapp:80")
	if err != nil {
		t.Fatalf("device Listen: %v", err)
	}
	defer lnDev.Close()

	if s.Expose.Count() != 2 {
		t.Fatalf("Expose.Count() = %d, want 2", s.Expose.Count())
	}
}

func TestExposeBindAddrMappingPortZeroAndConflicts(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 40 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	s, addr := startExposeTestServer(t, Config{
		ExposeDomain: ".EXPOSE.EXAMPLE.COM.",
		MetricsAddr:  "127.0.0.1:0",
	})
	if s.ExposeDomain != "expose.example.com" {
		t.Fatalf("ExposeDomain = %q, want expose.example.com", s.ExposeDomain)
	}

	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	// Every unnamed/wildcard/loopback bind address maps to "" and is rejected.
	for _, bindAddr := range []string{"", "localhost", "127.0.0.1", "0.0.0.0", "::"} {
		if got := exposeBindName(bindAddr); got != "" {
			t.Fatalf("exposeBindName(%q) = %q, want empty", bindAddr, got)
		}
	}

	c := dialSSHAs(t, addr, "expose", signer)

	// Unnamed/wildcard/loopback binds are rejected with invalid_name metric.
	unnamedAddrs := []string{":80", "localhost:80", "127.0.0.1:80", "0.0.0.0:80", "[::]:80"}
	for _, rawAddr := range unnamedAddrs {
		if ln, err := c.Listen("tcp", rawAddr); err == nil {
			_ = ln.Close()
			t.Fatalf("expected unnamed bind %q to be rejected", rawAddr)
		}
	}
	// Invalid bind name and overlong (>54 char) name rejected.
	if _, err := c.Listen("tcp", "bad_name:80"); err == nil {
		t.Fatal("expected invalid bind name to be rejected")
	}
	if _, err := c.Listen("tcp", strings.Repeat("a", expose.MaxNameLen+1)+":80"); err == nil {
		t.Fatal("expected >54-char bind name to be rejected")
	}
	wantInvalid := float64(len(unnamedAddrs) + 2)
	if got := gatherMetricValue(t, s, "tunn_expose_rejected_total", map[string]string{"reason": "invalid_name"}); got != wantInvalid {
		t.Fatalf("tunn_expose_rejected_total{invalid_name} = %v, want %v", got, wantInvalid)
	}

	// BindPort == 0 replies with 80 and bridges HTTP over forwarded-tcpip.
	lnZero, err := c.Listen("tcp", "Web:0")
	if err != nil {
		t.Fatalf("Listen Web:0: %v", err)
	}
	defer lnZero.Close()
	if tcpAddr, ok := lnZero.Addr().(*net.TCPAddr); !ok || tcpAddr.Port != 80 {
		t.Fatalf("Listen Web:0 returned addr %v, want port 80", lnZero.Addr())
	}
	startForwardedHTTPServer(t, lnZero, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello:%s", r.URL.Path)
	}))

	// Duplicate route name (case-insensitive) rejected on same connection.
	if _, err := c.Listen("tcp", "web:8080"); err == nil {
		t.Fatal("expected duplicate route name conflict to be rejected")
	}

	// Another room member attempting the same named route is rejected.
	otherSigner, otherKey := mintSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, otherKey, "other-dev"); err != nil {
		t.Fatal(err)
	}
	c2 := dialSSHAs(t, addr, "expose", otherSigner)
	if _, err := c2.Listen("tcp", "WEB:80"); err == nil {
		t.Fatal("expected different member named route conflict to be rejected")
	}

	// Wait for -N grace activation and verify HTTP request works over Web:0 (original case preserved on wire!).
	webLabel := mustExposeLabel(t, s, room.ID, "web")
	var rt *expose.Route
	waitForExposeCond(t, "web route active", 2*time.Second, func() bool {
		res, ok, err := s.Expose.Lookup(webLabel)
		if err == nil && ok && res.Local != nil {
			rt = res.Local
			return true
		}
		return false
	})

	httpClient := &http.Client{Transport: rt.Transport, Timeout: 5 * time.Second}
	resp, err := httpClient.Get("http://localhost/ping")
	if err != nil {
		t.Fatalf("HTTP GET over forwarded-tcpip: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello:/ping" {
		t.Fatalf("HTTP response = (%d, %q), want (200, hello:/ping)", resp.StatusCode, string(body))
	}
}

func TestExposeSessionFlagsImmediateActivationAccessLogAndTTL(t *testing.T) {
	// Long grace window proves session activation happens immediately rather
	// than waiting for the -N fallback, AND proves zero unprotected window
	// before the session runs.
	origGrace := exposeGraceWindow
	exposeGraceWindow = 5 * time.Second
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	s, addr := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})

	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	c := dialSSHAs(t, addr, "expose", signer)
	ln, err := c.Listen("tcp", "api:80")
	if err != nil {
		t.Fatalf("Listen api:80: %v", err)
	}
	defer ln.Close()

	startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "created")
	}))

	label := mustExposeLabel(t, s, room.ID, "api")
	// Before session arrives, route MUST be pending (hidden from Lookup).
	if _, ok, err := s.Expose.Lookup(label); err != nil || ok {
		t.Fatalf("Lookup before session = (%v, %v), want (false, nil)", ok, err)
	}

	sess, err := c.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := sess.Start("--preserve-host --auth alice:p:a:s:s --ttl 350ms"); err != nil {
		t.Fatalf("sess.Start: %v", err)
	}

	// Read banner lines from stdout until "Press Ctrl-C to stop."
	lineCh := make(chan string, 32)
	go func() {
		defer close(lineCh)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lineCh <- sc.Text()
		}
	}()

	var banner strings.Builder
	bannerDeadline := time.After(2 * time.Second)
	for {
		select {
		case line, ok := <-lineCh:
			if !ok {
				t.Fatalf("stdout closed before banner completed; got:\n%s", banner.String())
			}
			banner.WriteString(line + "\n")
			if strings.Contains(line, "Press Ctrl-C") {
				goto bannerReady
			}
		case <-bannerDeadline:
			t.Fatalf("timed out waiting for expose banner; got:\n%s", banner.String())
		}
	}
bannerReady:
	wantURL := "https://" + label + ".expose.example.com"
	if !strings.Contains(banner.String(), wantURL) {
		t.Fatalf("banner missing %q:\n%s", wantURL, banner.String())
	}

	// Route must be active immediately with parsed flags applied.
	res, ok, err := s.Expose.Lookup(label)
	if err != nil || !ok || res.Local == nil {
		t.Fatalf("Lookup after session start = (%+v, %v, %v), want active route", res, ok, err)
	}
	cfg := res.Local.Config()
	if !cfg.PreserveHost {
		t.Fatal("expected PreserveHost=true")
	}
	if !cfg.HasBasicAuth() || cfg.BasicAuthUser != "alice" || cfg.BasicAuthPass != "p:a:s:s" {
		t.Fatalf("unexpected basic auth config: %+v", cfg)
	}

	// Verify HTTP transport limits & real request forwarding.
	tr, ok := res.Local.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport type = %T, want *http.Transport", res.Local.Transport)
	}
	if tr.MaxConnsPerHost != mesh.MaxNodeDataStreams {
		t.Fatalf("MaxConnsPerHost = %d, want %d", tr.MaxConnsPerHost, mesh.MaxNodeDataStreams)
	}
	if tr.ResponseHeaderTimeout != 30*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 30s", tr.ResponseHeaderTimeout)
	}

	httpClient := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := httpClient.Get("http://localhost/items")
	if err != nil {
		t.Fatalf("HTTP GET over forwarded-tcpip: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || string(body) != "created" {
		t.Fatalf("HTTP response = (%d, %q), want (201, created)", resp.StatusCode, string(body))
	}

	// Verify access log streaming to session stdout.
	res.Local.LogAccess(expose.AccessLogEntry{
		Time:     time.Date(2026, 1, 2, 15, 4, 5, 0, time.UTC),
		Host:     label,
		Method:   "POST",
		Path:     "/v1/items",
		Status:   201,
		Duration: 12 * time.Millisecond,
	})
	select {
	case logLine := <-lineCh:
		if !strings.Contains(logLine, "201") || !strings.Contains(logLine, "POST /v1/items") {
			t.Fatalf("unexpected access log line: %q", logLine)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for access log line")
	}

	// Wait for --ttl expiry: route must be unregistered and SSH connection torn down.
	waitDone := make(chan error, 1)
	go func() { waitDone <- c.Wait() }()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSH connection teardown on TTL expiry")
	}
	if _, ok, _ := s.Expose.Lookup(label); ok {
		t.Fatal("route still active after TTL expiry")
	}
	if s.Expose.Count() != 0 {
		t.Fatalf("Expose.Count() = %d after TTL expiry, want 0", s.Expose.Count())
	}
}

func TestExposeMinusNGraceActivationDefaults(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 100 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	s, addr := startExposeTestServer(t, Config{})
	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	// No session channel opened (simulating `ssh -N -R app:80:127.0.0.1:<port> expose@tunn.sh`).
	c := dialSSHAs(t, addr, "expose", signer)
	ln, err := c.Listen("tcp", "app:80")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()
	startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "minus-n-ok")
	}))

	label := mustExposeLabel(t, s, room.ID, "app")
	// Immediately after Listen, route must still be pending.
	if _, ok, err := s.Expose.Lookup(label); err != nil || ok {
		t.Fatalf("Lookup right after Listen = (%v, %v), want pending (false)", ok, err)
	}

	// After grace window, route auto-activates with defaults.
	var rt *expose.Route
	waitForExposeCond(t, "-N auto-activation", 2*time.Second, func() bool {
		res, ok, err := s.Expose.Lookup(label)
		if err == nil && ok && res.Local != nil {
			rt = res.Local
			return true
		}
		return false
	})
	cfg := rt.Config()
	if cfg.PreserveHost || cfg.HasBasicAuth() {
		t.Fatalf("expected default RouteConfig for -N, got %+v", cfg)
	}

	resp, err := (&http.Client{Transport: rt.Transport, Timeout: 5 * time.Second}).Get("http://localhost/")
	if err != nil {
		t.Fatalf("HTTP GET (-N): %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "minus-n-ok" {
		t.Fatalf("body = %q, want minus-n-ok", string(body))
	}
}

func TestExposeCancelForwardAndDisconnectCleanup(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 40 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	s, addr := startExposeTestServer(t, Config{})
	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	c := dialSSHAs(t, addr, "expose", signer)
	lnWeb, err := c.Listen("tcp", "web:80")
	if err != nil {
		t.Fatalf("Listen web: %v", err)
	}
	_, err = c.Listen("tcp", "api:80")
	if err != nil {
		t.Fatalf("Listen api: %v", err)
	}

	webLabel := mustExposeLabel(t, s, room.ID, "web")
	apiLabel := mustExposeLabel(t, s, room.ID, "api")
	waitForExposeCond(t, "both routes active", 2*time.Second, func() bool {
		_, ok1, _ := s.Expose.Lookup(webLabel)
		_, ok2, _ := s.Expose.Lookup(apiLabel)
		return ok1 && ok2
	})

	// Closing lnWeb sends cancel-tcpip-forward for web:80 only.
	if err := lnWeb.Close(); err != nil {
		t.Fatalf("lnWeb.Close: %v", err)
	}
	if _, ok, _ := s.Expose.Lookup(webLabel); ok {
		t.Fatal("web route still present after cancel-tcpip-forward")
	}
	if _, ok, _ := s.Expose.Lookup(apiLabel); !ok {
		t.Fatal("api route should still be active after canceling web")
	}
	if s.Expose.Count() != 1 {
		t.Fatalf("Expose.Count() = %d, want 1", s.Expose.Count())
	}

	// Closing SSH connection WITHOUT canceling lnAPI immediately cleans up remaining routes.
	_ = c.Close()
	waitForExposeCond(t, "all routes unregistered on disconnect", 2*time.Second, func() bool {
		return s.Expose.Count() == 0
	})
}

func TestExposeInvalidSessionFlagsCleanupPendingAndNoTUI(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 80 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	s, addr := startExposeTestServer(t, Config{})
	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Bad flag after tcpip-forward cancels grace timer & unregisters pending route.
	c := dialSSHAs(t, addr, "expose", signer)
	ln, err := c.Listen("tcp", "web:80")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	_, stderr, code := runSSH(t, c, "--auth missingcolon")
	if code != 2 {
		t.Fatalf("bad --auth exit code = %d, want 2 (stderr=%q)", code, stderr)
	}
	// Wait past exposeGraceWindow to ensure it never auto-activates.
	time.Sleep(150 * time.Millisecond)
	webLabel := mustExposeLabel(t, s, room.ID, "web")
	if _, ok, _ := s.Expose.Lookup(webLabel); ok {
		t.Fatal("pending route activated despite invalid session flags")
	}
	if s.Expose.Count() != 0 {
		t.Fatalf("Expose.Count() = %d, want 0", s.Expose.Count())
	}

	// 2. Session with no -R forwards prints error and never launches Room TUI.
	c2 := dialSSHAs(t, addr, "expose", signer)
	_, stderr, code = runSSH(t, c2, "")
	if code != 1 || !strings.Contains(stderr, "no forwarded ports") {
		t.Fatalf("no-forward session = (code=%d, stderr=%q), want code 1 and usage", code, stderr)
	}

	// 3. --help prints usage requiring <name> and exits 0.
	stdout, _, code := runSSH(t, c2, "--help")
	if code != 0 || !strings.Contains(stdout, "--preserve-host") || !strings.Contains(stdout, "<name>:80:127.0.0.1:<port>") || !strings.Contains(stdout, "https://<name>-<suffix>.<expose-domain>") {
		t.Fatalf("--help = (code=%d, stdout=%q), want code 0 and required <name> usage", code, stdout)
	}
}

func TestExposeRevocationTearsDownActiveSession(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 40 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	s, addr := startExposeTestServer(t, Config{})
	devSigner, devKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(devKey)
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "worker"); err != nil {
		t.Fatal(err)
	}
	_ = devSigner

	c := dialSSHAs(t, addr, "expose", nodeSigner)
	ln, err := c.Listen("tcp", "svc:80")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	label := mustExposeLabel(t, s, room.ID, "svc")
	waitForExposeCond(t, "svc active", 2*time.Second, func() bool {
		_, ok, _ := s.Expose.Lookup(label)
		return ok
	})

	// Restrict the node via Mesh -> room-change hook immediately tears down tunnel.
	if _, err := s.Mesh.SetNodeRestricted(room.ID, "worker", true); err != nil {
		t.Fatalf("SetNodeRestricted: %v", err)
	}

	waitDone := make(chan error, 1)
	go func() { waitDone <- c.Wait() }()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for revoked expose SSH connection to close")
	}
	if s.Expose.Count() != 0 {
		t.Fatalf("Expose.Count() = %d after revocation, want 0", s.Expose.Count())
	}
}

func TestExposeConcurrentRequestsAndRateLimiter(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 40 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	// 1. Concurrent burst over forwarded-tcpip transport (race + pooling check).
	s, addr := startExposeTestServer(t, Config{})
	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	c := dialSSHAs(t, addr, "expose", signer)
	ln, err := c.Listen("tcp", "burst:80")
	if err != nil {
		t.Fatalf("Listen burst: %v", err)
	}
	defer ln.Close()
	startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok:"+r.URL.Path)
	}))

	label := mustExposeLabel(t, s, room.ID, "burst")
	var rt *expose.Route
	waitForExposeCond(t, "burst active", 2*time.Second, func() bool {
		res, ok, err := s.Expose.Lookup(label)
		if err == nil && ok && res.Local != nil {
			rt = res.Local
			return true
		}
		return false
	})

	httpClient := &http.Client{Transport: rt.Transport, Timeout: 10 * time.Second}
	const N = 32
	var wg sync.WaitGroup
	errs := make(chan error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, err := httpClient.Get(fmt.Sprintf("http://localhost/req/%d", idx))
			if err != nil {
				errs <- err
				return
			}
			body, rerr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if rerr != nil {
				errs <- rerr
				return
			}
			want := fmt.Sprintf("ok:/req/%d", idx)
			if resp.StatusCode != 200 || string(body) != want {
				errs <- fmt.Errorf("got (%d, %q), want (200, %q)", resp.StatusCode, string(body), want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent request failed: %v", err)
	}

	// 2. Shared per-session NodeRate / NodeBurst shaping check.
	sLimited, addrLimited := startExposeTestServer(t, Config{
		NodeRate:  40_000, // 40 KB/s
		NodeBurst: 4_000,  // 4 KB burst
	})
	signer2, key2 := mintSigner(t)
	room2, err := sLimited.Mesh.Store.CreateRoom(key2)
	if err != nil {
		t.Fatal(err)
	}
	cLim := dialSSHAs(t, addrLimited, "expose", signer2)
	lnLim, err := cLim.Listen("tcp", "shaped:80")
	if err != nil {
		t.Fatalf("Listen shaped: %v", err)
	}
	defer lnLim.Close()
	payload := strings.Repeat("a", 16_000) // 16 KB -> 12 KB past burst at 40 KB/s => >= ~200ms
	startForwardedHTTPServer(t, lnLim, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, payload)
	}))

	shapedLabel := mustExposeLabel(t, sLimited, room2.ID, "shaped")
	var rtLim *expose.Route
	waitForExposeCond(t, "shaped active", 2*time.Second, func() bool {
		res, ok, err := sLimited.Expose.Lookup(shapedLabel)
		if err == nil && ok && res.Local != nil {
			rtLim = res.Local
			return true
		}
		return false
	})

	start := time.Now()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost/big", nil)
	resp, err := (&http.Client{Transport: rtLim.Transport, Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("shaped HTTP GET: %v", err)
	}
	gotBody, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("read shaped body: %v", err)
	}
	if len(gotBody) != len(payload) {
		t.Fatalf("shaped body len = %d, want %d", len(gotBody), len(payload))
	}
	if elapsed < 150*time.Millisecond {
		t.Fatalf("expected shaped transfer to take >= 150ms at 40KB/s (burst 4KB), took %v", elapsed)
	}
}

func TestExposePTYCtrlCAndNoRoomTUI(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 5 * time.Second
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	s, addr := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})
	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	c := dialSSHAs(t, addr, "expose", signer)
	ln, err := c.Listen("tcp", "demo:80")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	sess, err := c.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
		t.Fatalf("RequestPty: %v", err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	// Interactive shell on expose@ with PTY must activate route & stream status,
	// NEVER open the Bubble Tea Room TUI.
	if err := sess.Shell(); err != nil {
		t.Fatalf("Shell: %v", err)
	}

	var out strings.Builder
	ready := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			out.WriteString(line + "\n")
			if strings.Contains(line, "Press Ctrl-C") {
				close(ready)
				return
			}
		}
	}()

	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for PTY expose banner; got:\n%s", out.String())
	}

	demoLabel := mustExposeLabel(t, s, room.ID, "demo")
	wantURL := "https://" + demoLabel + ".expose.example.com"
	if !strings.Contains(out.String(), wantURL) {
		t.Fatalf("PTY banner missing %q:\n%s", wantURL, out.String())
	}
	if strings.Contains(out.String(), room.ID) {
		t.Fatalf("PTY banner leaked roomID %q:\n%s", room.ID, out.String())
	}
	if _, ok, _ := s.Expose.Lookup(demoLabel); !ok {
		t.Fatal("expected route to be active immediately after PTY shell start")
	}

	// Send Ctrl-C (0x03) -> route must be unregistered and connection closed.
	if _, err := stdin.Write([]byte{0x03}); err != nil {
		t.Fatalf("write Ctrl-C: %v", err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- c.Wait() }()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Ctrl-C to tear down expose session")
	}
	if s.Expose.Count() != 0 {
		t.Fatalf("Expose.Count() = %d after Ctrl-C, want 0", s.Expose.Count())
	}
}

func TestParseExposeSessionArgs(t *testing.T) {
	t.Parallel()

	opts, help, err := parseExposeSessionArgs([]string{"--preserve-host", "--auth=bob:pw:1", "--ttl=45m"})
	if err != nil || help {
		t.Fatalf("valid = (%+v, help=%v, err=%v)", opts, help, err)
	}
	if !opts.preserveHost || opts.authUser != "bob" || opts.authPass != "pw:1" || opts.ttl != 45*time.Minute {
		t.Fatalf("unexpected opts: %+v", opts)
	}

	// A single leading "--" (OpenSSH end-of-options separator) is accepted.
	opts, help, err = parseExposeSessionArgs([]string{"--", "--preserve-host", "--ttl", "10m"})
	if err != nil || help || !opts.preserveHost || opts.ttl != 10*time.Minute {
		t.Fatalf("leading -- = (%+v, help=%v, err=%v)", opts, help, err)
	}
	opts, help, err = parseExposeSessionArgs([]string{"--"})
	if err != nil || help || opts != (exposeSessionOpts{}) {
		t.Fatalf("bare -- = (%+v, help=%v, err=%v)", opts, help, err)
	}

	for _, bad := range [][]string{
		{"--", "--"},
		{"--preserve-host", "--"},
		{"--auth"},
		{"--auth", "nocolon"},
		{"--auth", ":pass"},
		{"--auth", "user:"},
		{"--auth", "a:b", "--auth", "c:d"},
		{"--ttl"},
		{"--ttl", "0s"},
		{"--ttl", "-5s"},
		{"--ttl", "notaduration"},
		{"--ttl", "1m", "--ttl", "2m"},
		{"--unknown"},
		{"positional"},
	} {
		if _, _, err := parseExposeSessionArgs(bad); err == nil {
			t.Errorf("parseExposeSessionArgs(%v) = nil error, want error", bad)
		}
	}
}

func TestFormatExposeAccessLogSanitizesControlChars(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 5, 1, 12, 34, 56, 0, time.UTC)

	// Clean ASCII and valid UTF-8 pass through unmodified.
	clean := formatExposeAccessLog(expose.AccessLogEntry{
		Time:     ts,
		Host:     "api-room.expose.example.com",
		Method:   "GET",
		Path:     "/café/v1?q=1&b=2",
		Status:   200,
		Duration: 15 * time.Millisecond,
	}, true)
	wantClean := "12:34:56  api-room.expose.example.com  200  GET /café/v1?q=1&b=2  15ms"
	if clean != wantClean {
		t.Fatalf("clean = %q, want %q", clean, wantClean)
	}

	// Untrusted fields with ANSI CSI, OSC 52 + BEL, CR/LF line forging, NUL,
	// DEL, UTF-8 C1 CSI (U+009B), and raw invalid 0x9b byte must be neutralized.
	dirty := formatExposeAccessLog(expose.AccessLogEntry{
		Time:     ts,
		Host:     "evil\x1b]52;c;YWJj\x07.expose.example.com",
		Method:   "G\r\nET\x00",
		Path:     "/ok\x1b[31mred\x7f\u009b2J" + string([]byte{0x9b}) + "tail\nforged",
		Status:   404,
		Duration: 2 * time.Millisecond,
	}, true)

	for _, r := range dirty {
		if isExposeLogControlRune(r) {
			t.Fatalf("formatted log still contains raw control rune %U in %q", r, dirty)
		}
	}
	for _, wantSub := range []string{
		"evil\\x1b]52;c;YWJj\\x07.expose.example.com",
		"G\\x0d\\x0aET\\x00",
		"/ok\\x1b[31mred\\x7f\\x9b2J\\x9btail\\x0aforged",
	} {
		if !strings.Contains(dirty, wantSub) {
			t.Fatalf("formatted log %q missing expected escaped sequence %q", dirty, wantSub)
		}
	}
}

func TestExposeInvalidSessionBeforeForwardClosesConnState(t *testing.T) {
	s, addr := startExposeTestServer(t, Config{})
	signer, key := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(key); err != nil {
		t.Fatal(err)
	}

	c := dialSSHAs(t, addr, "expose", signer)

	// Open a session with an invalid flag BEFORE any tcpip-forward.
	sess, err := c.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if err := sess.Run("--bogus-flag"); err == nil {
		t.Fatal("expected invalid expose flag to return non-zero exit")
	}
	_ = sess.Close()

	// A subsequent tcpip-forward on the same connection must be rejected because
	// the connection state was marked closed on the failed session exit.
	if ln, err := c.Listen("tcp", "web:80"); err == nil {
		_ = ln.Close()
		t.Fatal("expected tcpip-forward after failed expose session to be rejected")
	}
	if s.Expose.Count() != 0 {
		t.Fatalf("Expose.Count() = %d, want 0", s.Expose.Count())
	}
}

func TestExposeSameMemberReconnectTakeoverAndSameConnDuplicateGuard(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 30 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	s, addr := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})

	signer1, key1 := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key1)
	if err != nil {
		t.Fatal(err)
	}
	signer2, key2 := mintSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, key2, "device-2"); err != nil {
		t.Fatal(err)
	}

	// 1. Conn 1 establishes -R web:80:... and stays open (simulating half-open TCP).
	c1 := dialSSHAs(t, addr, "expose", signer1)
	ln1, err := c1.Listen("tcp", "web:80")
	if err != nil {
		t.Fatalf("conn1 Listen web:80: %v", err)
	}
	defer ln1.Close()
	startForwardedHTTPServer(t, ln1, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "backend-1")
	}))

	webLabel := mustExposeLabel(t, s, room.ID, "web")
	var rt1 *expose.Route
	waitForExposeCond(t, "web route active on conn1", 2*time.Second, func() bool {
		res, ok, err := s.Expose.Lookup(webLabel)
		if err == nil && ok && res.Local != nil {
			rt1 = res.Local
			return true
		}
		return false
	})

	// 2. Different member key in the same room is still rejected with conflict.
	cOther := dialSSHAs(t, addr, "expose", signer2)
	if _, err := cOther.Listen("tcp", "web:80"); err == nil {
		t.Fatal("expected different member key to be rejected with conflict")
	}
	if res, ok, err := s.Expose.Lookup(webLabel); err != nil || !ok || res.Local != rt1 {
		t.Fatalf("conn1 route disturbed by different-member conflict: (%+v, %v, %v)", res, ok, err)
	}

	// 3. Conn 2 with the SAME member key connects and sends -R web:80:... -> succeeds immediately!
	c2 := dialSSHAs(t, addr, "expose", signer1)
	ln2, err := c2.Listen("tcp", "web:80")
	if err != nil {
		t.Fatalf("conn2 same-member takeover Listen web:80: %v", err)
	}
	defer ln2.Close()
	startForwardedHTTPServer(t, ln2, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "backend-2")
	}))

	// Conn 1 must be closed by the takeover.
	c1Closed := make(chan error, 1)
	go func() { c1Closed <- c1.Wait() }()
	select {
	case <-c1Closed:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stale conn1 SSH connection to close after takeover")
	}

	// Route must activate for conn2 and serve backend-2; count stays 1.
	var rt2 *expose.Route
	waitForExposeCond(t, "web route active on conn2", 2*time.Second, func() bool {
		res, ok, err := s.Expose.Lookup(webLabel)
		if err == nil && ok && res.Local != nil && res.Local != rt1 {
			rt2 = res.Local
			return true
		}
		return false
	})
	if s.Expose.Count() != 1 {
		t.Fatalf("Expose.Count() = %d, want 1", s.Expose.Count())
	}
	resp, err := (&http.Client{Transport: rt2.Transport, Timeout: 5 * time.Second}).Get("http://localhost/")
	if err != nil {
		t.Fatalf("HTTP GET after takeover: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "backend-2" {
		t.Fatalf("HTTP response after takeover = (%d, %q), want (200, backend-2)", resp.StatusCode, string(body))
	}

	// 4. Same SSH connection requesting two forwards mapping to the same named
	// label (api:80 and API:8080) must reject the second forward with conflict
	// and keep both existing forwards and the SSH connection alive.
	lnAPI, err := c2.Listen("tcp", "api:80")
	if err != nil {
		t.Fatalf("conn2 Listen api:80: %v", err)
	}
	defer lnAPI.Close()
	startForwardedHTTPServer(t, lnAPI, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "api-alive")
	}))

	if _, err := c2.Listen("tcp", "API:8080"); err == nil {
		t.Fatal("expected same-connection duplicate named forward (API:8080) to be rejected")
	}
	if _, err := c2.Listen("tcp", "WEB:8080"); err == nil {
		t.Fatal("expected same-connection duplicate named forward (WEB:8080) to be rejected")
	}

	// Verify conn2 is still alive and both its routes still serve traffic.
	apiLabel := mustExposeLabel(t, s, room.ID, "api")
	var rtAPI *expose.Route
	waitForExposeCond(t, "api route still active on conn2", 2*time.Second, func() bool {
		res, ok, err := s.Expose.Lookup(apiLabel)
		if err == nil && ok && res.Local != nil {
			rtAPI = res.Local
			return true
		}
		return false
	})
	if s.Expose.Count() != 2 {
		t.Fatalf("Expose.Count() = %d, want 2", s.Expose.Count())
	}
	resp, err = (&http.Client{Transport: rtAPI.Transport, Timeout: 5 * time.Second}).Get("http://localhost/")
	if err != nil {
		t.Fatalf("HTTP GET api route after rejected duplicate: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "api-alive" {
		t.Fatalf("api route response = (%d, %q), want (200, api-alive)", resp.StatusCode, string(body))
	}
}

// lookupHookStore wraps a store.Store so tests can observe or delay Lookup
// calls (simulating cross-region Redis RTT on Store.Lookup).
type lookupHookStore struct {
	store.Store
	onLookup func(key string)
}

func (s *lookupHookStore) Lookup(key string) (store.LookupResult, bool, error) {
	if s.onLookup != nil {
		s.onLookup(key)
	}
	return s.Store.Lookup(key)
}

// exposeTestCtx is a minimal ssh.Context supporting Lock/Unlock/SetValue/Value
// and cancellation for deterministic direct handler concurrency tests.
type exposeTestCtx struct {
	ssh.Context
	ctx    context.Context
	user   string
	mu     sync.Mutex
	values sync.Map
}

func newExposeTestCtx(ctx context.Context, user string, pk ssh.PublicKey, conn *gossh.ServerConn) *exposeTestCtx {
	c := &exposeTestCtx{
		ctx:  ctx,
		user: user,
	}
	c.values.Store(ssh.ContextKeyPublicKey, pk)
	c.values.Store(ssh.ContextKeyConn, conn)
	return c
}

func (c *exposeTestCtx) Deadline() (time.Time, bool) { return c.ctx.Deadline() }
func (c *exposeTestCtx) Done() <-chan struct{}       { return c.ctx.Done() }
func (c *exposeTestCtx) Err() error                  { return c.ctx.Err() }
func (c *exposeTestCtx) User() string                { return c.user }
func (c *exposeTestCtx) Lock()                       { c.mu.Lock() }
func (c *exposeTestCtx) Unlock()                     { c.mu.Unlock() }
func (c *exposeTestCtx) SetValue(k, v any)           { c.values.Store(k, v) }
func (c *exposeTestCtx) Value(k any) any {
	if v, ok := c.values.Load(k); ok {
		return v
	}
	return c.ctx.Value(k)
}

// exposeTestSession is a minimal ssh.Session capturing stdout/stderr and exit
// code for direct handleExposeSession concurrency tests.
type exposeTestSession struct {
	ssh.Session
	ctx      ssh.Context
	cmd      []string
	mu       sync.Mutex
	stdout   bytes.Buffer
	stderr   bytes.Buffer
	exitCode int
	exited   bool
	onWrite  func(string)
}

func (f *exposeTestSession) Context() ssh.Context                    { return f.ctx }
func (f *exposeTestSession) Command() []string                       { return f.cmd }
func (f *exposeTestSession) Pty() (ssh.Pty, <-chan ssh.Window, bool) { return ssh.Pty{}, nil, false }
func (f *exposeTestSession) Signals(chan<- ssh.Signal)               {}
func (f *exposeTestSession) Stderr() io.ReadWriter                   { return &f.stderr }
func (f *exposeTestSession) Exit(code int) error {
	f.mu.Lock()
	f.exitCode = code
	f.exited = true
	f.mu.Unlock()
	return nil
}
func (f *exposeTestSession) Write(p []byte) (int, error) {
	f.mu.Lock()
	n, err := f.stdout.Write(p)
	cb := f.onWrite
	cur := f.stdout.String()
	f.mu.Unlock()
	if cb != nil {
		cb(cur)
	}
	return n, err
}

func (f *exposeTestSession) stdoutString() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stdout.String()
}

func readExposeBanner(t *testing.T, r io.Reader, timeout time.Duration) (string, <-chan string) {
	t.Helper()
	lineCh := make(chan string, 64)
	go func() {
		defer close(lineCh)
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			lineCh <- sc.Text()
		}
	}()
	var banner strings.Builder
	deadline := time.After(timeout)
	for {
		select {
		case line, ok := <-lineCh:
			if !ok {
				t.Fatalf("stdout closed before banner completed; got:\n%s", banner.String())
			}
			banner.WriteString(line + "\n")
			if strings.Contains(line, "Press Ctrl-C") {
				return banner.String(), lineCh
			}
		case <-deadline:
			t.Fatalf("timed out waiting for expose banner; got:\n%s", banner.String())
		}
	}
}

func TestExposeSessionWaitsForSlowStoreLookup(t *testing.T) {
	origGrace := exposeGraceWindow
	origWait := exposeSessionForwardWait
	exposeGraceWindow = 5 * time.Second
	// Deliberately shorter than the 250ms Store.Lookup delay so only in-flight
	// forward tracking (not the arrival grace timer) allows the session to succeed.
	exposeSessionForwardWait = 80 * time.Millisecond
	t.Cleanup(func() {
		exposeGraceWindow = origGrace
		exposeSessionForwardWait = origWait
	})

	s, addr := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})
	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	c := dialSSHAs(t, addr, "expose", signer)

	// After SSH auth completes, wrap Store.Lookup so the first Lookup (from
	// handleExposeTCPIPForward) signals fwdInLookup and blocks for 250ms while
	// the session's own Lookup returns immediately.
	fwdInLookup := make(chan struct{})
	var armed atomic.Bool
	var delayedOnce sync.Once
	s.Mesh.Store = &lookupHookStore{
		Store: s.Mesh.Store,
		onLookup: func(string) {
			if !armed.Load() {
				return
			}
			delayedOnce.Do(func() {
				close(fwdInLookup)
				time.Sleep(250 * time.Millisecond)
			})
		},
	}
	armed.Store(true)

	type listenRes struct {
		ln  net.Listener
		err error
	}
	listenCh := make(chan listenRes, 1)
	go func() {
		ln, err := c.Listen("tcp", "slowlookup:80")
		listenCh <- listenRes{ln: ln, err: err}
	}()

	select {
	case <-fwdInLookup:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for tcpip-forward to enter Store.Lookup")
	}

	// Open and start the expose@ session WHILE tcpip-forward is blocked in Lookup.
	sess, err := c.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := sess.Start("--preserve-host"); err != nil {
		t.Fatalf("sess.Start: %v", err)
	}

	lres := <-listenCh
	if lres.err != nil {
		t.Fatalf("Listen slowlookup:80: %v", lres.err)
	}
	defer lres.ln.Close()
	startForwardedHTTPServer(t, lres.ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "slow-lookup-ok")
	}))

	banner, _ := readExposeBanner(t, stdout, 3*time.Second)
	label := mustExposeLabel(t, s, room.ID, "slowlookup")
	wantURL := "https://" + label + ".expose.example.com"
	if !strings.Contains(banner, wantURL) {
		t.Fatalf("banner missing %q:\n%s", wantURL, banner)
	}

	res, ok, err := s.Expose.Lookup(label)
	if err != nil || !ok || res.Local == nil {
		t.Fatalf("Lookup(%q) = (%+v, %v, %v), want active route", label, res, ok, err)
	}
	if !res.Local.Config().PreserveHost {
		t.Fatal("expected PreserveHost=true from session flags")
	}
	resp, err := (&http.Client{Transport: res.Local.Transport, Timeout: 5 * time.Second}).Get("http://localhost/")
	if err != nil {
		t.Fatalf("HTTP GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "slow-lookup-ok" {
		t.Fatalf("HTTP response = (%d, %q), want (200, slow-lookup-ok)", resp.StatusCode, string(body))
	}
}

func TestExposeSessionWaitsForSlowRegister(t *testing.T) {
	origGrace := exposeGraceWindow
	origWait := exposeSessionForwardWait
	origHook := exposeBeforeRegisterHook
	exposeGraceWindow = 5 * time.Second
	exposeSessionForwardWait = 80 * time.Millisecond
	t.Cleanup(func() {
		exposeGraceWindow = origGrace
		exposeSessionForwardWait = origWait
		exposeBeforeRegisterHook = origHook
	})

	s, addr := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})
	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	inRegister := make(chan struct{})
	var once sync.Once
	exposeBeforeRegisterHook = func(_, _ string) {
		once.Do(func() { close(inRegister) })
		time.Sleep(250 * time.Millisecond)
	}

	c := dialSSHAs(t, addr, "expose", signer)
	type listenRes struct {
		ln  net.Listener
		err error
	}
	listenCh := make(chan listenRes, 1)
	go func() {
		ln, err := c.Listen("tcp", "slowreg:80")
		listenCh <- listenRes{ln: ln, err: err}
	}()

	select {
	case <-inRegister:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for tcpip-forward to reach Expose.Register")
	}

	// Open and start the session WHILE tcpip-forward is blocked in Register.
	sess, err := c.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := sess.Start("--auth alice:secret"); err != nil {
		t.Fatalf("sess.Start: %v", err)
	}

	lres := <-listenCh
	if lres.err != nil {
		t.Fatalf("Listen slowreg:80: %v", lres.err)
	}
	defer lres.ln.Close()
	startForwardedHTTPServer(t, lres.ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "slow-register-ok")
	}))

	banner, _ := readExposeBanner(t, stdout, 3*time.Second)
	label := mustExposeLabel(t, s, room.ID, "slowreg")
	wantURL := "https://" + label + ".expose.example.com"
	if !strings.Contains(banner, wantURL) {
		t.Fatalf("banner missing %q:\n%s", wantURL, banner)
	}

	res, ok, err := s.Expose.Lookup(label)
	if err != nil || !ok || res.Local == nil {
		t.Fatalf("Lookup(%q) = (%+v, %v, %v), want active route", label, res, ok, err)
	}
	cfg := res.Local.Config()
	if !cfg.HasBasicAuth() || cfg.BasicAuthUser != "alice" || cfg.BasicAuthPass != "secret" {
		t.Fatalf("unexpected route auth config: %+v", cfg)
	}
	resp, err := (&http.Client{Transport: res.Local.Transport, Timeout: 5 * time.Second}).Get("http://localhost/")
	if err != nil {
		t.Fatalf("HTTP GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "slow-register-ok" {
		t.Fatalf("HTTP response = (%d, %q), want (200, slow-register-ok)", resp.StatusCode, string(body))
	}
}

func TestExposeSessionCatchesDelayedTCPIPForward(t *testing.T) {
	origGrace := exposeGraceWindow
	origWait := exposeSessionForwardWait
	origHook := exposeBeforeRegisterHook
	exposeGraceWindow = 5 * time.Second
	exposeSessionForwardWait = 250 * time.Millisecond
	t.Cleanup(func() {
		exposeGraceWindow = origGrace
		exposeSessionForwardWait = origWait
		exposeBeforeRegisterHook = origHook
	})

	// Make Register slower than exposeSessionForwardWait to also verify that
	// once the delayed tcpip-forward arrives at ~50ms, the arrival timer is
	// canceled and the session waits cleanly for Register to complete.
	exposeBeforeRegisterHook = func(_, _ string) {
		time.Sleep(300 * time.Millisecond)
	}

	s, addr := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})
	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	c := dialSSHAs(t, addr, "expose", signer)

	// Start the expose@ session BEFORE sending tcpip-forward.
	sess, err := c.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := sess.Start("--preserve-host"); err != nil {
		t.Fatalf("sess.Start: %v", err)
	}

	// Send tcpip-forward ~50ms after the session started (within exposeSessionForwardWait).
	time.Sleep(50 * time.Millisecond)
	ln, err := c.Listen("tcp", "late:80")
	if err != nil {
		t.Fatalf("Listen late:80: %v", err)
	}
	defer ln.Close()
	startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "late-forward-ok")
	}))

	banner, _ := readExposeBanner(t, stdout, 3*time.Second)
	label := mustExposeLabel(t, s, room.ID, "late")
	wantURL := "https://" + label + ".expose.example.com"
	if !strings.Contains(banner, wantURL) {
		t.Fatalf("banner missing %q:\n%s", wantURL, banner)
	}

	res, ok, err := s.Expose.Lookup(label)
	if err != nil || !ok || res.Local == nil {
		t.Fatalf("Lookup(%q) = (%+v, %v, %v), want active route", label, res, ok, err)
	}
	resp, err := (&http.Client{Transport: res.Local.Transport, Timeout: 5 * time.Second}).Get("http://localhost/")
	if err != nil {
		t.Fatalf("HTTP GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "late-forward-ok" {
		t.Fatalf("HTTP response = (%d, %q), want (200, late-forward-ok)", resp.StatusCode, string(body))
	}
}

func TestExposeRejectedForwardExitsSessionPromptly(t *testing.T) {
	origWait := exposeSessionForwardWait
	// Long arrival grace window so any accidental wait would be unmistakable.
	exposeSessionForwardWait = 3 * time.Second
	t.Cleanup(func() { exposeSessionForwardWait = origWait })

	s, addr := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})
	signer1, key1 := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key1)
	if err != nil {
		t.Fatal(err)
	}
	signer2, key2 := mintSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, key2, "other-dev"); err != nil {
		t.Fatal(err)
	}

	// 1. Invalid name rejected before session starts -> session exits immediately.
	c1 := dialSSHAs(t, addr, "expose", signer1)
	if _, err := c1.Listen("tcp", "bad_name:80"); err == nil {
		t.Fatal("expected bad_name:80 to be rejected")
	}
	start := time.Now()
	_, stderr, code := runSSH(t, c1, "")
	elapsed := time.Since(start)
	if code != 1 || !strings.Contains(stderr, "no forwarded ports") {
		t.Fatalf("rejected-invalid session = (code=%d, stderr=%q), want code 1 and no forwarded ports", code, stderr)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("rejected-invalid session took %v, want immediate exit (<< %v)", elapsed, exposeSessionForwardWait)
	}

	// 2. Conflict rejected WHILE session is waiting -> session wakes immediately.
	cOwner := dialSSHAs(t, addr, "expose", signer1)
	lnOwner, err := cOwner.Listen("tcp", "taken:80")
	if err != nil {
		t.Fatalf("owner Listen taken:80: %v", err)
	}
	defer lnOwner.Close()

	c2 := dialSSHAs(t, addr, "expose", signer2)
	sessDone := make(chan struct {
		stderr string
		code   int
	}, 1)
	start = time.Now()
	go func() {
		_, se, ec := runSSH(t, c2, "")
		sessDone <- struct {
			stderr string
			code   int
		}{stderr: se, code: ec}
	}()

	time.Sleep(40 * time.Millisecond)
	if _, err := c2.Listen("tcp", "taken:80"); err == nil {
		t.Fatal("expected conflicting taken:80 to be rejected")
	}

	select {
	case res := <-sessDone:
		elapsed = time.Since(start)
		if res.code != 1 || !strings.Contains(res.stderr, "no forwarded ports") {
			t.Fatalf("conflict session = (code=%d, stderr=%q), want code 1 and no forwarded ports", res.code, res.stderr)
		}
		if elapsed > 1*time.Second {
			t.Fatalf("conflict session took %v, want prompt exit (<< %v)", elapsed, exposeSessionForwardWait)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session to exit after rejected conflict forward")
	}
}

func TestExposeMultipleForwardsWithSlowRegistration(t *testing.T) {
	origGrace := exposeGraceWindow
	origWait := exposeSessionForwardWait
	origHook := exposeBeforeRegisterHook
	exposeGraceWindow = 5 * time.Second
	exposeSessionForwardWait = 80 * time.Millisecond
	t.Cleanup(func() {
		exposeGraceWindow = origGrace
		exposeSessionForwardWait = origWait
		exposeBeforeRegisterHook = origHook
	})

	// Part 1: Two concurrent in-flight handleExposeTCPIPForward calls block in
	// Register simultaneously while handleExposeSession waits -> BOTH URLs
	// appear inside the initial "tunn.sh expose active:" banner before
	// "Press Ctrl-C to stop.".
	t.Run("concurrent_in_flight_banner", func(t *testing.T) {
		s, _ := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})
		signer, key := mintSigner(t)
		room, err := s.Mesh.Store.CreateRoom(key)
		if err != nil {
			t.Fatal(err)
		}
		res, ok, err := s.Mesh.Store.Lookup(key)
		if err != nil || !ok {
			t.Fatalf("Lookup: (%v, %v)", ok, err)
		}

		bothInRegister := make(chan struct{})
		releaseRegister := make(chan struct{})
		var arrived atomic.Int32
		exposeBeforeRegisterHook = func(_, _ string) {
			if arrived.Add(1) == 2 {
				close(bothInRegister)
			}
			<-releaseRegister
		}

		connCtx, cancelConn := context.WithCancel(context.Background())
		defer cancelConn()
		sshCtx := newExposeTestCtx(connCtx, exposeUser, signer.PublicKey(), &gossh.ServerConn{})

		var fwdWG sync.WaitGroup
		for _, bind := range []string{"web", "api"} {
			fwdWG.Add(1)
			go func(b string) {
				defer fwdWG.Done()
				ok, _ := s.handleExposeTCPIPForward(sshCtx, nil, &gossh.Request{
					Type:    "tcpip-forward",
					Payload: gossh.Marshal(&tcpipForwardRequest{BindAddr: b, BindPort: 80}),
				})
				if !ok {
					t.Errorf("handleExposeTCPIPForward(%q) = false, want true", b)
				}
			}(bind)
		}

		select {
		case <-bothInRegister:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for both forwards to reach Register")
		}

		bannerDone := make(chan struct{})
		var bannerOnce sync.Once
		sess := &exposeTestSession{
			ctx: sshCtx,
			onWrite: func(out string) {
				if strings.Contains(out, "Press Ctrl-C") {
					bannerOnce.Do(func() { close(bannerDone) })
				}
			},
		}
		sessDone := make(chan struct{})
		go func() {
			defer close(sessDone)
			s.handleExposeSession(sess, res, true)
		}()

		// Give handleExposeSession time to enter waitExposeInitialForwards,
		// confirm it does NOT print the banner prematurely, then release both.
		time.Sleep(60 * time.Millisecond)
		select {
		case <-bannerDone:
			t.Fatalf("banner printed while forwards were still in flight:\n%s", sess.stdoutString())
		default:
		}
		close(releaseRegister)

		select {
		case <-bannerDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for multi-route banner; got:\n%s", sess.stdoutString())
		}

		banner := sess.stdoutString()
		webURL := "https://" + mustExposeLabel(t, s, room.ID, "web") + ".expose.example.com"
		apiURL := "https://" + mustExposeLabel(t, s, room.ID, "api") + ".expose.example.com"
		if !strings.Contains(banner, "tunn.sh expose active:") {
			t.Fatalf("banner missing header:\n%s", banner)
		}
		if !strings.Contains(banner, webURL) || !strings.Contains(banner, apiURL) {
			t.Fatalf("banner missing one of (%q, %q):\n%s", webURL, apiURL, banner)
		}
		ctrlCIdx := strings.Index(banner, "Press Ctrl-C")
		if strings.Index(banner, webURL) > ctrlCIdx || strings.Index(banner, apiURL) > ctrlCIdx {
			t.Fatalf("expected both URLs before Press Ctrl-C:\n%s", banner)
		}

		cancelConn()
		fwdWG.Wait()
		select {
		case <-sessDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for handleExposeSession to exit on cancel")
		}
		// Ensure conn cleanup unregisters routes before t.Cleanup calls s.Expose.Close().
		waitForExposeCond(t, "concurrent test routes cleaned up", 2*time.Second, func() bool {
			return s.Expose.Count() == 0
		})
	})

	// Part 2: Pipelined real SSH connection with two -R forwards and slow
	// registration -> both URLs appear in session stdout and serve HTTP 200.
	t.Run("pipelined_real_ssh", func(t *testing.T) {
		exposeBeforeRegisterHook = func(_, _ string) {
			time.Sleep(150 * time.Millisecond)
		}
		s, addr := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})
		signer, key := mintSigner(t)
		room, err := s.Mesh.Store.CreateRoom(key)
		if err != nil {
			t.Fatal(err)
		}

		c := dialSSHAs(t, addr, "expose", signer)
		type lres struct {
			name string
			ln   net.Listener
			err  error
		}
		listenCh := make(chan lres, 2)
		for _, name := range []string{"web", "api"} {
			go func(n string) {
				ln, err := c.Listen("tcp", n+":80")
				listenCh <- lres{name: n, ln: ln, err: err}
			}(name)
		}

		sess, err := c.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		stdout, err := sess.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe: %v", err)
		}
		if err := sess.Start(""); err != nil {
			t.Fatalf("sess.Start: %v", err)
		}

		for i := 0; i < 2; i++ {
			r := <-listenCh
			if r.err != nil {
				t.Fatalf("Listen %s:80: %v", r.name, r.err)
			}
			defer r.ln.Close()
			name := r.name
			startForwardedHTTPServer(t, r.ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "ok:"+name)
			}))
		}

		banner, lineCh := readExposeBanner(t, stdout, 3*time.Second)
		webLabel := mustExposeLabel(t, s, room.ID, "web")
		apiLabel := mustExposeLabel(t, s, room.ID, "api")
		webURL := "https://" + webLabel + ".expose.example.com"
		apiURL := "https://" + apiLabel + ".expose.example.com"

		out := banner
		deadline := time.After(3 * time.Second)
		for !strings.Contains(out, webURL) || !strings.Contains(out, apiURL) {
			select {
			case line, ok := <-lineCh:
				if !ok {
					t.Fatalf("stdout closed before both URLs appeared:\n%s", out)
				}
				out += line + "\n"
			case <-deadline:
				t.Fatalf("timed out waiting for both URLs (%q, %q); got:\n%s", webURL, apiURL, out)
			}
		}

		for _, tc := range []struct {
			label string
			want  string
		}{
			{webLabel, "ok:web"},
			{apiLabel, "ok:api"},
		} {
			res, ok, err := s.Expose.Lookup(tc.label)
			if err != nil || !ok || res.Local == nil {
				t.Fatalf("Lookup(%q) = (%+v, %v, %v), want active route", tc.label, res, ok, err)
			}
			resp, err := (&http.Client{Transport: res.Local.Transport, Timeout: 5 * time.Second}).Get("http://localhost/")
			if err != nil {
				t.Fatalf("HTTP GET %s: %v", tc.label, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != tc.want {
				t.Fatalf("HTTP GET %s = (%d, %q), want (200, %q)", tc.label, resp.StatusCode, string(body), tc.want)
			}
		}
	})
}

func TestExposeNoForwardFailsAfterGraceWait(t *testing.T) {
	origWait := exposeSessionForwardWait
	exposeSessionForwardWait = 50 * time.Millisecond
	t.Cleanup(func() { exposeSessionForwardWait = origWait })

	s, addr := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})
	signer, key := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(key); err != nil {
		t.Fatal(err)
	}

	// 1. Genuinely no -R waits ~exposeSessionForwardWait then reports usage and exits 1.
	c := dialSSHAs(t, addr, "expose", signer)
	start := time.Now()
	_, stderr, code := runSSH(t, c, "")
	elapsed := time.Since(start)
	if code != 1 || !strings.Contains(stderr, "no forwarded ports") || !strings.Contains(stderr, "Usage:") {
		t.Fatalf("no -R session = (code=%d, stderr=%q), want code 1 with usage", code, stderr)
	}
	if elapsed < 40*time.Millisecond {
		t.Fatalf("no -R session returned in %v, expected >= 40ms grace wait", elapsed)
	}

	// 2. --help and invalid flags bypass the wait completely (immediate return).
	exposeSessionForwardWait = 3 * time.Second
	cHelp := dialSSHAs(t, addr, "expose", signer)
	start = time.Now()
	stdout, _, code := runSSH(t, cHelp, "--help")
	if code != 0 || !strings.Contains(stdout, "--preserve-host") {
		t.Fatalf("--help = (code=%d, stdout=%q), want code 0", code, stdout)
	}
	if time.Since(start) > 1*time.Second {
		t.Fatalf("--help waited %v, expected immediate return", time.Since(start))
	}

	cBad := dialSSHAs(t, addr, "expose", signer)
	start = time.Now()
	_, _, code = runSSH(t, cBad, "--not-a-flag")
	if code != 2 {
		t.Fatalf("bad flag exit code = %d, want 2", code)
	}
	if time.Since(start) > 1*time.Second {
		t.Fatalf("bad flag waited %v, expected immediate return", time.Since(start))
	}
}

func TestExposeSessionCancelWhileWaitingForBlockedForward(t *testing.T) {
	origGrace := exposeGraceWindow
	origWait := exposeSessionForwardWait
	origHook := exposeBeforeRegisterHook
	exposeGraceWindow = 5 * time.Second
	exposeSessionForwardWait = 500 * time.Millisecond
	t.Cleanup(func() {
		exposeGraceWindow = origGrace
		exposeSessionForwardWait = origWait
		exposeBeforeRegisterHook = origHook
	})

	s, addr := startExposeTestServer(t, Config{ExposeDomain: "expose.example.com"})
	signer, key := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(key); err != nil {
		t.Fatal(err)
	}

	// Subtest 1: Direct session context cancellation while waitExposeInitialForwards
	// is waiting on an in-flight forward exits immediately without leaking.
	t.Run("context_cancel", func(t *testing.T) {
		st := &exposeConnState{
			doneCh:           make(chan struct{}),
			inFlightForwards: 1,
			forwards:         make(map[exposeForwardKey]*exposeForwardEntry),
			pendingLabels:    make(map[string]struct{}),
		}
		ctx, cancel := context.WithCancel(context.Background())
		resCh := make(chan exposeWaitResult, 1)
		go func() {
			resCh <- s.waitExposeInitialForwards(ctx, st)
		}()

		time.Sleep(30 * time.Millisecond)
		cancel()

		select {
		case res := <-resCh:
			if res != exposeWaitCtxCanceled {
				t.Fatalf("waitExposeInitialForwards = %v, want exposeWaitCtxCanceled", res)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("waitExposeInitialForwards did not exit on context cancel")
		}
	})

	// Subtest 2: Client disconnects over real SSH while tcpip-forward is
	// blocked in Register and handleExposeSession is waiting -> both exit
	// cleanly and leave 0 registered routes.
	t.Run("ssh_disconnect", func(t *testing.T) {
		inRegister := make(chan struct{})
		releaseRegister := make(chan struct{})
		var once sync.Once
		exposeBeforeRegisterHook = func(_, _ string) {
			once.Do(func() { close(inRegister) })
			<-releaseRegister
		}

		c := dialSSHAs(t, addr, "expose", signer)
		listenDone := make(chan error, 1)
		go func() {
			ln, err := c.Listen("tcp", "blocked:80")
			if ln != nil {
				_ = ln.Close()
			}
			listenDone <- err
		}()

		select {
		case <-inRegister:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for tcpip-forward to block before Register")
		}

		sess, err := c.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if err := sess.Start(""); err != nil {
			t.Fatalf("sess.Start: %v", err)
		}
		sessDone := make(chan error, 1)
		go func() { sessDone <- sess.Wait() }()

		// Give handleExposeSession a moment to enter the wait loop, then disconnect.
		time.Sleep(40 * time.Millisecond)
		_ = c.Close()

		select {
		case <-sessDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for blocked expose session to exit on disconnect")
		}

		// Release the blocked Register goroutine and confirm clean exit with 0 routes.
		close(releaseRegister)
		select {
		case <-listenDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for blocked tcpip-forward goroutine to exit")
		}

		waitForExposeCond(t, "0 expose routes after disconnect", 2*time.Second, func() bool {
			return s.Expose.Count() == 0
		})
	})
}
