package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/expose"
	"tunn.sh/internal/mesh"
)

func startExposeTestServer(t *testing.T, cfg Config) (*Server, string) {
	t.Helper()
	if cfg.ExposeDomain == "" {
		cfg.ExposeDomain = "expose.example.com"
	}
	s := newSSHTestServer(t, cfg)
	return s, listenSSHTest(t, s, false).Addr().String()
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

	s, addr := startExposeTestServer(t, Config{ExposeDomain: ".EXPOSE.EXAMPLE.COM."})
	if s.ExposeDomain != "expose.example.com" {
		t.Fatalf("ExposeDomain = %q, want expose.example.com", s.ExposeDomain)
	}

	signer, key := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	// Every default bind address maps to "<room-id>".
	for _, bindAddr := range []string{"", "localhost", "127.0.0.1", "0.0.0.0", "::"} {
		if got := exposeBindName(bindAddr); got != "" {
			t.Fatalf("exposeBindName(%q) = %q, want empty", bindAddr, got)
		}
	}

	c := dialSSHAs(t, addr, "expose", signer)

	// Invalid bind name rejected.
	if _, err := c.Listen("tcp", "bad_name:80"); err == nil {
		t.Fatal("expected invalid bind name to be rejected")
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

	// Default bind address maps to "<room-id>".
	lnDefault, err := c.Listen("tcp", "localhost:80")
	if err != nil {
		t.Fatalf("Listen localhost:80: %v", err)
	}
	defer lnDefault.Close()

	// Another room member attempting the same default route is rejected.
	otherSigner, otherKey := mintSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, otherKey, "other-dev"); err != nil {
		t.Fatal(err)
	}
	c2 := dialSSHAs(t, addr, "expose", otherSigner)
	if _, err := c2.Listen("tcp", "0.0.0.0:80"); err == nil {
		t.Fatal("expected different member default route conflict to be rejected")
	}

	// Wait for -N grace activation and verify HTTP request works over Web:0 (original case preserved on wire!).
	webLabel := "web-" + room.ID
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

	label := "api-" + room.ID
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

	// No session channel opened (simulating `ssh -N -R 80:127.0.0.1:<port> expose@tunn.sh`).
	c := dialSSHAs(t, addr, "expose", signer)
	ln, err := c.Listen("tcp", "127.0.0.1:80")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()
	startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "minus-n-ok")
	}))

	// Immediately after Listen, route must still be pending.
	if _, ok, err := s.Expose.Lookup(room.ID); err != nil || ok {
		t.Fatalf("Lookup right after Listen = (%v, %v), want pending (false)", ok, err)
	}

	// After grace window, route auto-activates with defaults.
	var rt *expose.Route
	waitForExposeCond(t, "-N auto-activation", 2*time.Second, func() bool {
		res, ok, err := s.Expose.Lookup(room.ID)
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

	webLabel := "web-" + room.ID
	apiLabel := "api-" + room.ID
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
	ln, err := c.Listen("tcp", "127.0.0.1:80")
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
	if _, ok, _ := s.Expose.Lookup(room.ID); ok {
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

	// 3. --help prints usage and exits 0.
	stdout, _, code := runSSH(t, c2, "--help")
	if code != 0 || !strings.Contains(stdout, "--preserve-host") {
		t.Fatalf("--help = (code=%d, stdout=%q), want code 0 and flags", code, stdout)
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

	label := "svc-" + room.ID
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

	label := "burst-" + room.ID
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

	shapedLabel := "shaped-" + room2.ID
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
	ln, err := c.Listen("tcp", "127.0.0.1:80")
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

	wantURL := "https://" + room.ID + ".expose.example.com"
	if !strings.Contains(out.String(), wantURL) {
		t.Fatalf("PTY banner missing %q:\n%s", wantURL, out.String())
	}
	if _, ok, _ := s.Expose.Lookup(room.ID); !ok {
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
	if ln, err := c.Listen("tcp", "127.0.0.1:80"); err == nil {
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

	webLabel := "web-" + room.ID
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

	// 4. Same SSH connection requesting two forwards mapping to the same default
	// label (127.0.0.1:80 and 0.0.0.0:80) must reject the second forward with
	// conflict and keep both the first forward and the SSH connection alive.
	lnDefault, err := c2.Listen("tcp", "127.0.0.1:80")
	if err != nil {
		t.Fatalf("conn2 Listen 127.0.0.1:80: %v", err)
	}
	defer lnDefault.Close()
	startForwardedHTTPServer(t, lnDefault, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "default-alive")
	}))

	if _, err := c2.Listen("tcp", "0.0.0.0:80"); err == nil {
		t.Fatal("expected same-connection duplicate default forward (0.0.0.0:80) to be rejected")
	}
	if _, err := c2.Listen("tcp", "WEB:8080"); err == nil {
		t.Fatal("expected same-connection duplicate named forward (WEB:8080) to be rejected")
	}

	// Verify conn2 is still alive and both its routes still serve traffic.
	var rtDefault *expose.Route
	waitForExposeCond(t, "default route still active on conn2", 2*time.Second, func() bool {
		res, ok, err := s.Expose.Lookup(room.ID)
		if err == nil && ok && res.Local != nil {
			rtDefault = res.Local
			return true
		}
		return false
	})
	if s.Expose.Count() != 2 {
		t.Fatalf("Expose.Count() = %d, want 2", s.Expose.Count())
	}
	resp, err = (&http.Client{Transport: rtDefault.Transport, Timeout: 5 * time.Second}).Get("http://localhost/")
	if err != nil {
		t.Fatalf("HTTP GET default route after rejected duplicate: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "default-alive" {
		t.Fatalf("default route response = (%d, %q), want (200, default-alive)", resp.StatusCode, string(body))
	}
}
