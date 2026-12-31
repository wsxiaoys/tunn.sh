package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func waitForExposeWaiter(t *testing.T, st *exposeConnState) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		waiting := st.stateCh != nil
		st.mu.Unlock()
		if waiting {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("timed out waiting for waitExposeInitialForwards to enter select")
}

func startForwardedHTTPServer(t *testing.T, ln net.Listener, handler http.Handler) {
	t.Helper()
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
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

func waitSSHClosed(t *testing.T, c *gossh.Client, desc string) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for SSH connection close: %s", desc)
	}
}

func mustExposeRouteGet(t *testing.T, s *Server, label, path string, wantCode int, wantBody string) *expose.Route {
	t.Helper()
	res, ok, err := s.Expose.Lookup(label)
	if err != nil || !ok || res.Local == nil {
		t.Fatalf("Lookup(%q) = (%+v, %v, %v), want active local route", label, res, ok, err)
	}
	resp, err := (&http.Client{Transport: res.Local.Transport, Timeout: 5 * time.Second}).Get("http://localhost" + path)
	if err != nil {
		t.Fatalf("HTTP GET %s%s: %v", label, path, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != wantCode || string(body) != wantBody {
		t.Fatalf("HTTP GET %s%s = (%d, %q), want (%d, %q)", label, path, resp.StatusCode, string(body), wantCode, wantBody)
	}
	return res.Local
}

// ── Access Control, Bind Mapping, Session Flags, Rate Shaping & Cleanup ────

func TestExposeDisabledAndUserGate(t *testing.T) {
	t.Parallel()

	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		s, addr := startSSHTestServer(t)
		if s.SSH.ReversePortForwardingCallback != nil {
			t.Fatal("ReversePortForwardingCallback must remain nil")
		}
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)
		c := dialSSHAs(t, addr, "expose", signer)
		if _, err := c.Listen("tcp", "127.0.0.1:80"); err == nil {
			t.Fatal("expected tcpip-forward rejected when ExposeDomain is empty")
		}
		if s.Expose.Count() != 0 {
			t.Fatalf("Expose.Count() = %d, want 0", s.Expose.Count())
		}
		if _, stderr, code := runSSH(t, c, ""); code == 0 || !strings.Contains(stderr, "disabled") {
			t.Fatalf("disabled expose@ session = (%d, %q), want non-zero disabled", code, stderr)
		}
	})

	t.Run("requires_expose_user", func(t *testing.T) {
		t.Parallel()
		s, addr := startExposeTestServer(t, Config{})
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)
		for _, user := range []string{"tunn", "skills", "root"} {
			if _, err := dialSSHAs(t, addr, user, signer).Listen("tcp", "127.0.0.1:80"); err == nil {
				t.Fatalf("expected tcpip-forward as %q rejected", user)
			}
		}
		if s.Expose.Count() != 0 {
			t.Fatalf("Expose.Count() = %d, want 0", s.Expose.Count())
		}
		if _, _, err := parseExecUpstreams(map[string]ExecUpstreamSpec{"expose": {URL: "http://127.0.0.1:9999"}}, Public{}); err == nil {
			t.Fatal("expected parseExecUpstreams to reject reserved username expose")
		}
	})
}

func TestExposeAccessControl(t *testing.T) {
	t.Parallel()
	s, addr := startExposeTestServer(t, Config{})

	devSigner, devKey := mintSigner(t)
	room := mustCreateRoom(t, s, devKey)
	unrestrictedSigner, unrestrictedKey := mintSigner(t)
	mustAddNode(t, s, room.ID, unrestrictedKey, "open-node")
	restrictedSigner, restrictedKey := mintSigner(t)
	mustAddNode(t, s, room.ID, restrictedKey, "locked-node")
	if _, err := s.Mesh.SetNodeRestricted(room.ID, "locked-node", true); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	// Denied callers: unknown key, restricted node, keyless client.
	cKeyless := dialKeylessSSHAs(t, addr, "expose")
	for _, tc := range []struct {
		name, wantStderr string
		c                *gossh.Client
	}{
		{"unknown", "permission denied", dialSSHAs(t, addr, "expose", unknownSigner)},
		{"restricted", "restricted", dialSSHAs(t, addr, "expose", restrictedSigner)},
		{"keyless", "no SSH key", cKeyless},
	} {
		if _, err := tc.c.Listen("tcp", "127.0.0.1:80"); err == nil {
			t.Fatalf("%s: expected tcpip-forward rejection", tc.name)
		}
		if _, stderr, code := runSSH(t, tc.c, ""); code == 0 || !strings.Contains(stderr, tc.wantStderr) {
			t.Fatalf("%s session = (%d, %q), want %q", tc.name, code, stderr, tc.wantStderr)
		}
	}

	// Allowed callers: unrestricted node & device.
	lnOpen, err := dialSSHAs(t, addr, "expose", unrestrictedSigner).Listen("tcp", "nodeapp:80")
	if err != nil {
		t.Fatalf("unrestricted node Listen: %v", err)
	}
	defer lnOpen.Close()
	lnDev, err := dialSSHAs(t, addr, "expose", devSigner).Listen("tcp", "devapp:80")
	if err != nil {
		t.Fatalf("device Listen: %v", err)
	}
	defer lnDev.Close()
	if s.Expose.Count() != 2 {
		t.Fatalf("Expose.Count() = %d, want 2", s.Expose.Count())
	}
}

func TestExposeBindAddrMappingPortZeroAndConflicts(t *testing.T) {
	t.Parallel()
	s, addr := startExposeTestServer(t, Config{
		ExposeDomain:      ".EXPOSE.EXAMPLE.COM.",
		MetricsAddr:       "127.0.0.1:0",
		exposeGraceWindow: 40 * time.Millisecond,
	})
	if s.ExposeDomain != "expose.example.com" {
		t.Fatalf("ExposeDomain = %q, want expose.example.com", s.ExposeDomain)
	}

	signer, key := mintSigner(t)
	room := mustCreateRoom(t, s, key)

	for _, bindAddr := range []string{"", "localhost", "127.0.0.1", "0.0.0.0", "::"} {
		if got := exposeBindName(bindAddr); got != "" {
			t.Fatalf("exposeBindName(%q) = %q, want empty", bindAddr, got)
		}
	}

	c := dialSSHAs(t, addr, "expose", signer)
	invalidBinds := []string{":80", "localhost:80", "127.0.0.1:80", "0.0.0.0:80", "[::]:80", "bad_name:80", strings.Repeat("a", expose.MaxNameLen+1) + ":80"}
	for _, rawAddr := range invalidBinds {
		if ln, err := c.Listen("tcp", rawAddr); err == nil {
			_ = ln.Close()
			t.Fatalf("expected %q rejected", rawAddr)
		}
	}
	if got := gatherMetricValue(t, s, "tunn_expose_rejected_total", map[string]string{"reason": "invalid_name"}); got != float64(len(invalidBinds)) {
		t.Fatalf("tunn_expose_rejected_total{invalid_name} = %v, want %d", got, len(invalidBinds))
	}

	// BindPort == 0 replies port 80 and preserves wire case for forwarded-tcpip.
	lnZero, err := c.Listen("tcp", "Web:0")
	if err != nil {
		t.Fatalf("Listen Web:0: %v", err)
	}
	defer lnZero.Close()
	if tcpAddr, ok := lnZero.Addr().(*net.TCPAddr); !ok || tcpAddr.Port != 80 {
		t.Fatalf("Listen Web:0 addr = %v, want port 80", lnZero.Addr())
	}
	startForwardedHTTPServer(t, lnZero, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello:%s", r.URL.Path)
	}))

	// Duplicate conflicts (same conn & different room member).
	if _, err := c.Listen("tcp", "web:8080"); err == nil {
		t.Fatal("expected duplicate route name conflict rejected")
	}
	otherSigner, otherKey := mintSigner(t)
	mustAddDevice(t, s, room.ID, otherKey, "other-dev")
	if _, err := dialSSHAs(t, addr, "expose", otherSigner).Listen("tcp", "WEB:80"); err == nil {
		t.Fatal("expected cross-member route conflict rejected")
	}

	webLabel := mustExposeLabel(t, s, room.ID, "web")
	waitFor(t, "web route active", func() bool { _, ok, _ := s.Expose.Lookup(webLabel); return ok })
	mustExposeRouteGet(t, s, webLabel, "/ping", 200, "hello:/ping")
}

func TestExposeSessionFlagsImmediateActivationAccessLogAndTTL(t *testing.T) {
	t.Parallel()
	s, addr := startExposeTestServer(t, Config{exposeGraceWindow: 5 * time.Second})
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, s, key)

	c := dialSSHAs(t, addr, "expose", signer)
	ln, err := c.Listen("tcp", "api:80")
	if err != nil {
		t.Fatalf("Listen api:80: %v", err)
	}
	defer ln.Close()
	startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "created")
	}))

	label := mustExposeLabel(t, s, room.ID, "api")
	if _, ok, err := s.Expose.Lookup(label); err != nil || ok {
		t.Fatalf("Lookup before session = (%v, %v), want pending", ok, err)
	}

	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("--preserve-host --auth alice:p:a:s:s --ttl 350ms"); err != nil {
		t.Fatalf("sess.Start: %v", err)
	}

	banner, lineCh := readExposeBanner(t, stdout, 2*time.Second)
	wantURL := "https://" + label + ".expose.example.com"
	if !strings.Contains(banner, wantURL) {
		t.Fatalf("banner missing %q:\n%s", wantURL, banner)
	}

	rt := mustExposeRouteGet(t, s, label, "/items", http.StatusCreated, "created")
	cfg := rt.Config()
	if !cfg.PreserveHost || !cfg.HasBasicAuth() || cfg.BasicAuthUser != "alice" || cfg.BasicAuthPass != "p:a:s:s" {
		t.Fatalf("unexpected route config: %+v", cfg)
	}
	tr, ok := rt.Transport.(*http.Transport)
	if !ok || tr.MaxConnsPerHost != mesh.MaxNodeDataStreams || tr.ResponseHeaderTimeout != 30*time.Second {
		t.Fatalf("unexpected transport: %T %+v", rt.Transport, tr)
	}

	rt.LogAccess(expose.AccessLogEntry{
		Time: time.Date(2026, 1, 2, 15, 4, 5, 0, time.UTC), Host: label,
		Method: "POST", Path: "/v1/items", Status: 201, Duration: 12 * time.Millisecond,
	})
	select {
	case logLine := <-lineCh:
		if !strings.Contains(logLine, "201") || !strings.Contains(logLine, "POST /v1/items") {
			t.Fatalf("unexpected access log line: %q", logLine)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for access log line")
	}

	waitSSHClosed(t, c, "TTL expiry")
	if _, ok, _ := s.Expose.Lookup(label); ok || s.Expose.Count() != 0 {
		t.Fatalf("route still active after TTL expiry (count=%d)", s.Expose.Count())
	}
}

func TestExposeMinusNGraceActivationDefaults(t *testing.T) {
	t.Parallel()
	s, addr := startExposeTestServer(t, Config{exposeGraceWindow: 100 * time.Millisecond})
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, s, key)

	c := dialSSHAs(t, addr, "expose", signer)
	ln, err := c.Listen("tcp", "app:80")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "minus-n-ok")
	}))

	label := mustExposeLabel(t, s, room.ID, "app")
	if _, ok, err := s.Expose.Lookup(label); err != nil || ok {
		t.Fatalf("Lookup right after Listen = (%v, %v), want pending", ok, err)
	}
	waitFor(t, "-N auto-activation", func() bool { _, ok, _ := s.Expose.Lookup(label); return ok })
	rt := mustExposeRouteGet(t, s, label, "/", 200, "minus-n-ok")
	if cfg := rt.Config(); cfg.PreserveHost || cfg.HasBasicAuth() {
		t.Fatalf("expected default RouteConfig for -N, got %+v", cfg)
	}
}

func TestExposeCancelForwardAndDisconnectCleanup(t *testing.T) {
	t.Parallel()
	s, addr := startExposeTestServer(t, Config{exposeGraceWindow: 40 * time.Millisecond})
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, s, key)

	c := dialSSHAs(t, addr, "expose", signer)
	lnWeb, err := c.Listen("tcp", "web:80")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Listen("tcp", "api:80"); err != nil {
		t.Fatal(err)
	}
	webLabel, apiLabel := mustExposeLabel(t, s, room.ID, "web"), mustExposeLabel(t, s, room.ID, "api")
	waitFor(t, "both routes active", func() bool {
		_, ok1, _ := s.Expose.Lookup(webLabel)
		_, ok2, _ := s.Expose.Lookup(apiLabel)
		return ok1 && ok2
	})

	_ = lnWeb.Close()
	if _, ok, _ := s.Expose.Lookup(webLabel); ok {
		t.Fatal("web route still present after cancel-tcpip-forward")
	}
	if _, ok, _ := s.Expose.Lookup(apiLabel); !ok || s.Expose.Count() != 1 {
		t.Fatalf("api route should remain active (count=%d)", s.Expose.Count())
	}

	_ = c.Close()
	waitFor(t, "all routes unregistered on disconnect", func() bool { return s.Expose.Count() == 0 })
}

func TestExposeInvalidSessionFlagsNoForwardAndHelp(t *testing.T) {
	t.Parallel()
	const grace = 15 * time.Millisecond
	s, addr := startExposeTestServer(t, Config{exposeGraceWindow: grace, exposeSessionForwardWait: 50 * time.Millisecond})
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, s, key)

	// 1. Bad flag after tcpip-forward cancels grace timer & unregisters pending route.
	c1 := dialSSHAs(t, addr, "expose", signer)
	ln, err := c1.Listen("tcp", "web:80")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, stderr, code := runSSH(t, c1, "--auth missingcolon"); code != 2 {
		t.Fatalf("bad --auth = (%d, %q), want 2", code, stderr)
	}
	<-time.NewTimer(2 * grace).C
	if _, ok, _ := s.Expose.Lookup(mustExposeLabel(t, s, room.ID, "web")); ok || s.Expose.Count() != 0 {
		t.Fatalf("pending route activated despite invalid flags (count=%d)", s.Expose.Count())
	}

	// 2. Invalid flag BEFORE forward marks connState closed -> subsequent forward rejected.
	c2 := dialSSHAs(t, addr, "expose", signer)
	if _, _, code := runSSH(t, c2, "--bogus-flag"); code == 0 {
		t.Fatal("expected invalid expose flag non-zero")
	}
	if ln2, err := c2.Listen("tcp", "web:80"); err == nil {
		_ = ln2.Close()
		t.Fatal("expected tcpip-forward after failed expose session rejected")
	}

	// 3a. Bare `ssh expose@tunn.sh` with no -R forwards waits ~exposeSessionForwardWait then lists room routes (exit 0).
	c3 := dialSSHAs(t, addr, "expose", signer)
	start := time.Now()
	if stdout, stderr, code := runSSH(t, c3, ""); code != 0 || !strings.Contains(stdout, "no active expose routes") || stderr != "" || time.Since(start) < 40*time.Millisecond {
		t.Fatalf("bare no-forward = (%d, out=%q, err=%q, %v)", code, stdout, stderr, time.Since(start))
	}

	// 3b. Tunnel flags without -R still exit 1 with "no forwarded ports" and usage.
	c3b := dialSSHAs(t, addr, "expose", signer)
	start = time.Now()
	if _, stderr, code := runSSH(t, c3b, "--preserve-host"); code != 1 || !strings.Contains(stderr, "no forwarded ports") || !strings.Contains(stderr, "Usage:") || time.Since(start) < 40*time.Millisecond {
		t.Fatalf("flags no-forward = (%d, %q, %v)", code, stderr, time.Since(start))
	}

	// 4. --help and bad flags bypass long forwardWait immediately.
	s.setExposeSessionForwardWait(3 * time.Second)
	start = time.Now()
	stdout, _, code := runSSH(t, dialSSHAs(t, addr, "expose", signer), "--help")
	if code != 0 || time.Since(start) > time.Second {
		t.Fatalf("--help = (%d, %v)", code, time.Since(start))
	}
	assertContainsAll(t, "--help", stdout, "--preserve-host", "<name>:80:127.0.0.1:<port>", "https://<name>-<suffix>.<expose-domain>")

	start = time.Now()
	if _, _, code := runSSH(t, dialSSHAs(t, addr, "expose", signer), "--not-a-flag"); code != 2 || time.Since(start) > time.Second {
		t.Fatalf("bad flag bypass = (%d, %v)", code, time.Since(start))
	}
}

func TestExposeRateLimiterShaping(t *testing.T) {
	t.Parallel()
	s, addr := startExposeTestServer(t, Config{NodeRate: 40_000, NodeBurst: 4_000, exposeGraceWindow: 40 * time.Millisecond})
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, s, key)

	ln, err := dialSSHAs(t, addr, "expose", signer).Listen("tcp", "shaped:80")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	payload := strings.Repeat("a", 16_000)
	startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, payload)
	}))

	label := mustExposeLabel(t, s, room.ID, "shaped")
	waitFor(t, "shaped active", func() bool { _, ok, _ := s.Expose.Lookup(label); return ok })

	start := time.Now()
	mustExposeRouteGet(t, s, label, "/big", 200, payload)
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("shaped transfer took %v, want >= 150ms", elapsed)
	}
}

func TestExposePTYCtrlCAndNoRoomTUI(t *testing.T) {
	t.Parallel()
	s, addr := startExposeTestServer(t, Config{exposeGraceWindow: 5 * time.Second})
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, s, key)

	c := dialSSHAs(t, addr, "expose", signer)
	ln, err := c.Listen("tcp", "demo:80")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}

	banner, _ := readExposeBanner(t, stdout, 2*time.Second)
	demoLabel := mustExposeLabel(t, s, room.ID, "demo")
	wantURL := "https://" + demoLabel + ".expose.example.com"
	if !strings.Contains(banner, wantURL) || strings.Contains(banner, room.ID) {
		t.Fatalf("PTY banner invalid (want %q, no roomID %q):\n%s", wantURL, room.ID, banner)
	}
	if _, ok, _ := s.Expose.Lookup(demoLabel); !ok {
		t.Fatal("expected route active immediately after PTY shell")
	}

	if _, err := stdin.Write([]byte{0x03}); err != nil {
		t.Fatal(err)
	}
	waitSSHClosed(t, c, "Ctrl-C")
	if s.Expose.Count() != 0 {
		t.Fatalf("Expose.Count() = %d after Ctrl-C, want 0", s.Expose.Count())
	}
}

func TestParseExposeSessionArgsAndAccessLogSanitization(t *testing.T) {
	t.Parallel()

	opts, help, err := parseExposeSessionArgs([]string{"--preserve-host", "--auth=bob:pw:1", "--ttl=45m"})
	if err != nil || help || !opts.preserveHost || opts.authUser != "bob" || opts.authPass != "pw:1" || opts.ttl != 45*time.Minute {
		t.Fatalf("valid = (%+v, %v, %v)", opts, help, err)
	}
	opts, help, err = parseExposeSessionArgs([]string{"--", "--preserve-host", "--ttl", "10m"})
	if err != nil || help || !opts.preserveHost || opts.ttl != 10*time.Minute {
		t.Fatalf("leading -- = (%+v, %v, %v)", opts, help, err)
	}
	if opts, help, err = parseExposeSessionArgs([]string{"--"}); err != nil || help || opts != (exposeSessionOpts{}) {
		t.Fatalf("bare -- = (%+v, %v, %v)", opts, help, err)
	}
	for _, bad := range [][]string{
		{"--", "--"}, {"--preserve-host", "--"}, {"--auth"}, {"--auth", "nocolon"}, {"--auth", ":pass"},
		{"--auth", "user:"}, {"--auth", "a:b", "--auth", "c:d"}, {"--ttl"}, {"--ttl", "0s"},
		{"--ttl", "-5s"}, {"--ttl", "notaduration"}, {"--ttl", "1m", "--ttl", "2m"}, {"--unknown"}, {"positional"},
	} {
		if _, _, err := parseExposeSessionArgs(bad); err == nil {
			t.Errorf("parseExposeSessionArgs(%v) accepted", bad)
		}
	}

	ts := time.Date(2026, 5, 1, 12, 34, 56, 0, time.UTC)
	clean := formatExposeAccessLog(expose.AccessLogEntry{
		Time: ts, Host: "api-room.expose.example.com", Method: "GET", Path: "/café/v1?q=1&b=2", Status: 200, Duration: 15 * time.Millisecond,
	}, true)
	if want := "12:34:56  api-room.expose.example.com  200  GET /café/v1?q=1&b=2  15ms"; clean != want {
		t.Fatalf("clean = %q, want %q", clean, want)
	}
	dirty := formatExposeAccessLog(expose.AccessLogEntry{
		Time: ts, Host: "evil\x1b]52;c;YWJj\x07.expose.example.com", Method: "G\r\nET\x00",
		Path: "/ok\x1b[31mred\x7f\u009b2J" + string([]byte{0x9b}) + "tail\nforged", Status: 404, Duration: 2 * time.Millisecond,
	}, true)
	for _, r := range dirty {
		if isExposeLogControlRune(r) {
			t.Fatalf("formatted log contains raw control rune %U in %q", r, dirty)
		}
	}
	assertContainsAll(t, "sanitized access log", dirty,
		`evil\x1b]52;c;YWJj\x07.expose.example.com`, `G\x0d\x0aET\x00`, `/ok\x1b[31mred\x7f\x9b2J\x9btail\x0aforged`,
	)
}

// ── Slow-Lookup / Slow-Register / Delayed-Forward Coordination ─────────────

type lookupHookStore struct {
	store.Store
	mu       sync.Mutex
	onLookup func(key string)
}

func installLookupHook(s *Server) *lookupHookStore {
	h := &lookupHookStore{Store: s.Mesh.Store}
	s.Mesh.Store = h
	return h
}

func (s *lookupHookStore) setHook(fn func(key string)) {
	s.mu.Lock()
	s.onLookup = fn
	s.mu.Unlock()
}

func (s *lookupHookStore) Lookup(key string) (store.LookupResult, bool, error) {
	s.mu.Lock()
	fn := s.onLookup
	s.mu.Unlock()
	if fn != nil {
		fn(key)
	}
	return s.Store.Lookup(key)
}

func TestExposeSessionForwardCoordination(t *testing.T) {
	t.Parallel()

	type listenRes struct {
		ln  net.Listener
		err error
	}
	verifySessionRoute := func(t *testing.T, s *Server, roomID, name, body string, stdout io.Reader) *expose.Route {
		t.Helper()
		banner, _ := readExposeBanner(t, stdout, 3*time.Second)
		label := mustExposeLabel(t, s, roomID, name)
		wantURL := "https://" + label + ".expose.example.com"
		if !strings.Contains(banner, wantURL) {
			t.Fatalf("banner missing %q:\n%s", wantURL, banner)
		}
		return mustExposeRouteGet(t, s, label, "/", http.StatusOK, body)
	}

	t.Run("waits_for_slow_store_lookup", func(t *testing.T) {
		t.Parallel()
		const forwardWait = 15 * time.Millisecond
		s, addr := startExposeTestServer(t, Config{exposeGraceWindow: 5 * time.Second, exposeSessionForwardWait: forwardWait})
		hook := installLookupHook(s)
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, s, key)
		c := dialSSHAs(t, addr, "expose", signer)

		fwdInLookup, sessInLookup, releaseLookup := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseLookup) }) }
		t.Cleanup(unblock)
		var lookupSeq atomic.Int32
		hook.setHook(func(string) {
			switch lookupSeq.Add(1) {
			case 1:
				close(fwdInLookup)
				<-releaseLookup
			case 2:
				close(sessInLookup)
			}
		})

		listenCh := make(chan listenRes, 1)
		go func() { ln, err := c.Listen("tcp", "slowlookup:80"); listenCh <- listenRes{ln, err} }()
		select {
		case <-fwdInLookup:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for forward Lookup")
		}

		sess, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		stdout, _ := sess.StdoutPipe()
		if err := sess.Start("--preserve-host"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-sessInLookup:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session Lookup")
		}
		<-time.NewTimer(2 * forwardWait).C
		unblock()

		lres := <-listenCh
		if lres.err != nil {
			t.Fatal(lres.err)
		}
		defer lres.ln.Close()
		startForwardedHTTPServer(t, lres.ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "slow-lookup-ok")
		}))
		rt := verifySessionRoute(t, s, room.ID, "slowlookup", "slow-lookup-ok", stdout)
		if !rt.Config().PreserveHost {
			t.Fatal("expected PreserveHost=true")
		}
	})

	t.Run("waits_for_slow_register", func(t *testing.T) {
		t.Parallel()
		const forwardWait = 15 * time.Millisecond
		s, addr := startExposeTestServer(t, Config{exposeGraceWindow: 5 * time.Second, exposeSessionForwardWait: forwardWait})
		hook := installLookupHook(s)
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, s, key)

		inReg, releaseReg := make(chan struct{}), make(chan struct{})
		var regOnce, relOnce sync.Once
		unblock := func() { relOnce.Do(func() { close(releaseReg) }) }
		t.Cleanup(unblock)
		s.setExposeBeforeRegisterHook(func(_, _ string) {
			regOnce.Do(func() { close(inReg) })
			<-releaseReg
		})

		c := dialSSHAs(t, addr, "expose", signer)
		listenCh := make(chan listenRes, 1)
		go func() { ln, err := c.Listen("tcp", "slowreg:80"); listenCh <- listenRes{ln, err} }()
		select {
		case <-inReg:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Register")
		}

		sessInLookup := make(chan struct{})
		var sessOnce sync.Once
		hook.setHook(func(string) { sessOnce.Do(func() { close(sessInLookup) }) })
		sess, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		stdout, _ := sess.StdoutPipe()
		if err := sess.Start("--auth alice:secret"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-sessInLookup:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session Lookup")
		}
		<-time.NewTimer(2 * forwardWait).C
		unblock()

		lres := <-listenCh
		if lres.err != nil {
			t.Fatal(lres.err)
		}
		defer lres.ln.Close()
		startForwardedHTTPServer(t, lres.ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "slow-register-ok")
		}))
		rt := verifySessionRoute(t, s, room.ID, "slowreg", "slow-register-ok", stdout)
		if cfg := rt.Config(); !cfg.HasBasicAuth() || cfg.BasicAuthUser != "alice" || cfg.BasicAuthPass != "secret" {
			t.Fatalf("unexpected auth config: %+v", cfg)
		}
	})

	t.Run("catches_delayed_tcpip_forward", func(t *testing.T) {
		t.Parallel()
		const forwardWait = 40 * time.Millisecond
		inReg, releaseReg := make(chan struct{}), make(chan struct{})
		var regOnce, relOnce sync.Once
		unblock := func() { relOnce.Do(func() { close(releaseReg) }) }
		t.Cleanup(unblock)
		s, addr := startExposeTestServer(t, Config{
			exposeGraceWindow: 5 * time.Second, exposeSessionForwardWait: forwardWait,
			exposeBeforeRegisterHook: func(_, _ string) {
				regOnce.Do(func() { close(inReg) })
				<-releaseReg
			},
		})
		hook := installLookupHook(s)
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, s, key)
		c := dialSSHAs(t, addr, "expose", signer)

		sessInLookup := make(chan struct{})
		var sessOnce sync.Once
		hook.setHook(func(string) { sessOnce.Do(func() { close(sessInLookup) }) })
		sess, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		stdout, _ := sess.StdoutPipe()
		if err := sess.Start("--preserve-host"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-sessInLookup:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session start")
		}

		listenCh := make(chan listenRes, 1)
		go func() { ln, err := c.Listen("tcp", "late:80"); listenCh <- listenRes{ln, err} }()
		select {
		case <-inReg:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for delayed forward Register")
		}
		<-time.NewTimer(forwardWait + 20*time.Millisecond).C
		unblock()

		lres := <-listenCh
		if lres.err != nil {
			t.Fatal(lres.err)
		}
		defer lres.ln.Close()
		startForwardedHTTPServer(t, lres.ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "late-forward-ok")
		}))
		verifySessionRoute(t, s, room.ID, "late", "late-forward-ok", stdout)
	})
}

func TestExposeRejectedForwardExitsSessionPromptly(t *testing.T) {
	t.Parallel()
	const forwardWait = 3 * time.Second
	s, addr := startExposeTestServer(t, Config{exposeSessionForwardWait: forwardWait})
	hook := installLookupHook(s)
	signer1, key1 := mintSigner(t)
	room := mustCreateRoom(t, s, key1)
	signer2, key2 := mintSigner(t)
	mustAddDevice(t, s, room.ID, key2, "other-dev")

	// 1. Invalid name rejected before session -> exits immediately.
	c1 := dialSSHAs(t, addr, "expose", signer1)
	if _, err := c1.Listen("tcp", "bad_name:80"); err == nil {
		t.Fatal("expected bad_name rejected")
	}
	start := time.Now()
	if _, stderr, code := runSSH(t, c1, ""); code != 1 || !strings.Contains(stderr, "invalid bind name") || time.Since(start) > time.Second {
		t.Fatalf("rejected-invalid = (%d, %q, %v)", code, stderr, time.Since(start))
	}

	// 2. Conflict rejected while session is waiting -> wakes immediately.
	lnOwner, err := dialSSHAs(t, addr, "expose", signer1).Listen("tcp", "taken:80")
	if err != nil {
		t.Fatal(err)
	}
	defer lnOwner.Close()

	c2 := dialSSHAs(t, addr, "expose", signer2)
	sessInLookup := make(chan struct{})
	var sessOnce sync.Once
	hook.setHook(func(string) { sessOnce.Do(func() { close(sessInLookup) }) })
	type sessRes struct {
		stderr string
		code   int
	}
	sessDone := make(chan sessRes, 1)
	start = time.Now()
	go func() { _, se, ec := runSSH(t, c2, ""); sessDone <- sessRes{se, ec} }()
	select {
	case <-sessInLookup:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session Lookup")
	}
	if _, err := c2.Listen("tcp", "taken:80"); err == nil {
		t.Fatal("expected conflict rejected")
	}
	select {
	case res := <-sessDone:
		wantLabel := mustExposeLabel(t, s, room.ID, "taken")
		wantURL := "https://" + wantLabel + ".expose.example.com"
		if res.code != 1 || !strings.Contains(res.stderr, `expose "taken" failed: already exposed by device`) || !strings.Contains(res.stderr, wantURL) || time.Since(start) > time.Second {
			t.Fatalf("conflict session = (%+v, %v), want conflict owner + %s", res, time.Since(start), wantURL)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session exit after conflict")
	}
}

func TestExposeMultipleForwardsWithSlowRegistration(t *testing.T) {
	t.Parallel()
	const forwardWait = 80 * time.Millisecond

	t.Run("concurrent_in_flight_banner", func(t *testing.T) {
		t.Parallel()
		s, _ := startExposeTestServer(t, Config{exposeGraceWindow: 5 * time.Second, exposeSessionForwardWait: forwardWait})
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, s, key)
		res, ok, err := s.Mesh.Store.Lookup(key)
		if err != nil || !ok {
			t.Fatalf("Lookup: (%v, %v)", ok, err)
		}

		bothInReg, releaseReg := make(chan struct{}), make(chan struct{})
		var arrived atomic.Int32
		s.setExposeBeforeRegisterHook(func(_, _ string) {
			if arrived.Add(1) == 2 {
				close(bothInReg)
			}
			<-releaseReg
		})

		connCtx, cancelConn := context.WithCancel(context.Background())
		defer cancelConn()
		sshCtx := newTestSSHContext(connCtx, exposeUser, signer.PublicKey(), &gossh.ServerConn{})

		var fwdWG sync.WaitGroup
		for _, bind := range []string{"web", "api"} {
			fwdWG.Add(1)
			go func(b string) {
				defer fwdWG.Done()
				if ok, _ := s.handleExposeTCPIPForward(sshCtx, nil, &gossh.Request{
					Type: "tcpip-forward", Payload: gossh.Marshal(&tcpipForwardRequest{BindAddr: b, BindPort: 80}),
				}); !ok {
					t.Errorf("handleExposeTCPIPForward(%q) = false", b)
				}
			}(bind)
		}
		select {
		case <-bothInReg:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for both forwards")
		}

		bannerDone := make(chan struct{})
		var bannerOnce sync.Once
		sess := &testSSHSession{
			ctx: sshCtx,
			onWrite: func(out string) {
				if strings.Contains(out, "Press Ctrl-C") {
					bannerOnce.Do(func() { close(bannerDone) })
				}
			},
		}
		sessDone := make(chan struct{})
		go func() { defer close(sessDone); s.handleExposeSession(sess, res, true) }()

		waitForExposeWaiter(t, getExposeConnState(sshCtx))
		select {
		case <-bannerDone:
			t.Fatalf("banner printed while forwards still in flight:\n%s", sess.stdoutString())
		default:
		}
		close(releaseReg)
		select {
		case <-bannerDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for multi-route banner; got:\n%s", sess.stdoutString())
		}

		banner := sess.stdoutString()
		webURL := "https://" + mustExposeLabel(t, s, room.ID, "web") + ".expose.example.com"
		apiURL := "https://" + mustExposeLabel(t, s, room.ID, "api") + ".expose.example.com"
		assertContainsAll(t, "multi banner", banner, "tunn.sh expose active:", webURL, apiURL)
		ctrlCIdx := strings.Index(banner, "Press Ctrl-C")
		if strings.Index(banner, webURL) > ctrlCIdx || strings.Index(banner, apiURL) > ctrlCIdx {
			t.Fatalf("expected both URLs before Press Ctrl-C:\n%s", banner)
		}

		cancelConn()
		fwdWG.Wait()
		select {
		case <-sessDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for handleExposeSession exit")
		}
		waitFor(t, "concurrent routes cleaned up", func() bool { return s.Expose.Count() == 0 })
	})

	t.Run("pipelined_real_ssh", func(t *testing.T) {
		t.Parallel()
		firstInReg, releaseFirst := make(chan struct{}), make(chan struct{})
		var regArrived atomic.Int32
		var relOnce sync.Once
		unblock := func() { relOnce.Do(func() { close(releaseFirst) }) }
		t.Cleanup(unblock)
		s, addr := startExposeTestServer(t, Config{
			exposeGraceWindow: 5 * time.Second, exposeSessionForwardWait: forwardWait,
			exposeBeforeRegisterHook: func(_, _ string) {
				if regArrived.Add(1) == 1 {
					close(firstInReg)
					<-releaseFirst
				}
			},
		})
		hook := installLookupHook(s)
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, s, key)
		c := dialSSHAs(t, addr, "expose", signer)

		sessInLookup := make(chan struct{})
		var lookupCount atomic.Int32
		hook.setHook(func(string) {
			if lookupCount.Add(1) == 2 {
				close(sessInLookup)
			}
		})
		type lres struct {
			name string
			ln   net.Listener
			err  error
		}
		listenCh := make(chan lres, 2)
		for _, name := range []string{"web", "api"} {
			go func(n string) {
				ln, err := c.Listen("tcp", n+":80")
				listenCh <- lres{n, ln, err}
			}(name)
		}
		sess, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		stdout, _ := sess.StdoutPipe()
		if err := sess.Start(""); err != nil {
			t.Fatal(err)
		}
		select {
		case <-firstInReg:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first forward Register")
		}
		select {
		case <-sessInLookup:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for session Lookup")
		}
		unblock()

		for range 2 {
			r := <-listenCh
			if r.err != nil {
				t.Fatalf("Listen %s: %v", r.name, r.err)
			}
			defer r.ln.Close()
			name := r.name
			startForwardedHTTPServer(t, r.ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "ok:"+name)
			}))
		}

		banner, lineCh := readExposeBanner(t, stdout, 3*time.Second)
		webLabel, apiLabel := mustExposeLabel(t, s, room.ID, "web"), mustExposeLabel(t, s, room.ID, "api")
		webURL, apiURL := "https://"+webLabel+".expose.example.com", "https://"+apiLabel+".expose.example.com"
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
				t.Fatalf("timed out waiting for both URLs; got:\n%s", out)
			}
		}
		mustExposeRouteGet(t, s, webLabel, "/", 200, "ok:web")
		mustExposeRouteGet(t, s, apiLabel, "/", 200, "ok:api")
	})
}

func TestExposeSessionCancelWhileWaitingForBlockedForward(t *testing.T) {
	t.Parallel()
	s, addr := startExposeTestServer(t, Config{exposeGraceWindow: 5 * time.Second, exposeSessionForwardWait: 500 * time.Millisecond})
	hook := installLookupHook(s)
	signer, key := mintSigner(t)
	mustCreateRoom(t, s, key)

	t.Run("context_cancel", func(t *testing.T) {
		st := &exposeConnState{
			doneCh: make(chan struct{}), inFlightForwards: 1,
			forwards: make(map[exposeForwardKey]*exposeForwardEntry), pendingLabels: make(map[string]struct{}),
		}
		ctx, cancel := context.WithCancel(context.Background())
		resCh := make(chan exposeWaitResult, 1)
		go func() { resCh <- s.waitExposeInitialForwards(ctx, st) }()
		waitForExposeWaiter(t, st)
		cancel()
		select {
		case res := <-resCh:
			if res != exposeWaitCtxCanceled {
				t.Fatalf("waitExposeInitialForwards = %v, want exposeWaitCtxCanceled", res)
			}
		case <-time.After(time.Second):
			t.Fatal("waitExposeInitialForwards did not exit on cancel")
		}
	})

	t.Run("ssh_disconnect", func(t *testing.T) {
		inReg, releaseReg := make(chan struct{}), make(chan struct{})
		var once sync.Once
		s.setExposeBeforeRegisterHook(func(_, _ string) {
			once.Do(func() { close(inReg) })
			<-releaseReg
		})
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
		case <-inReg:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Register")
		}

		sessInLookup := make(chan struct{})
		var sessOnce sync.Once
		hook.setHook(func(string) { sessOnce.Do(func() { close(sessInLookup) }) })
		sess, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Start(""); err != nil {
			t.Fatal(err)
		}
		sessDone := make(chan error, 1)
		go func() { sessDone <- sess.Wait() }()
		select {
		case <-sessInLookup:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for blocked session")
		}
		_ = c.Close()
		select {
		case <-sessDone:
		case <-time.After(2 * time.Second):
			t.Fatal("blocked session did not exit on disconnect")
		}
		close(releaseReg)
		select {
		case <-listenDone:
		case <-time.After(2 * time.Second):
			t.Fatal("blocked forward did not exit")
		}
		waitFor(t, "0 expose routes after disconnect", func() bool { return s.Expose.Count() == 0 })
	})
}

func TestExposeRoomListSubcommandsLiveRenameAndRestrictedGate(t *testing.T) {
	t.Parallel()
	// Use a long forwardWait to prove explicit `ls`, `ls --json`, `--json`, and `rm` skip it.
	s, addr := startExposeTestServer(t, Config{
		exposeGraceWindow:        20 * time.Millisecond,
		exposeSessionForwardWait: 3 * time.Second,
	})
	devSigner, devKey := mintSigner(t)
	room := mustCreateRoom(t, s, devKey)
	nodeSigner, nodeKey := mintSigner(t)
	mustAddNode(t, s, room.ID, nodeKey, "alpha")
	restrictedSigner, restrictedKey := mintSigner(t)
	mustAddNode(t, s, room.ID, restrictedKey, "locked")
	if _, err := s.Mesh.SetNodeRestricted(room.ID, "locked", true); err != nil {
		t.Fatal(err)
	}

	// Node alpha exposes "fct", device exposes "docs".
	cNode := dialSSHAs(t, addr, "expose", nodeSigner)
	lnFct, err := cNode.Listen("tcp", "fct:80")
	if err != nil {
		t.Fatalf("Listen fct: %v", err)
	}
	defer lnFct.Close()
	cDev := dialSSHAs(t, addr, "expose", devSigner)
	lnDocs, err := cDev.Listen("tcp", "docs:80")
	if err != nil {
		t.Fatalf("Listen docs: %v", err)
	}
	defer lnDocs.Close()

	fctLabel := mustExposeLabel(t, s, room.ID, "fct")
	docsLabel := mustExposeLabel(t, s, room.ID, "docs")
	waitFor(t, "both routes active", func() bool {
		_, ok1, _ := s.Expose.Lookup(fctLabel)
		_, ok2, _ := s.Expose.Lookup(docsLabel)
		return ok1 && ok2
	})

	// Explicit `ls --json` and `--json` return immediately without waiting 3s.
	for _, cmd := range []string{"ls --json", "--json"} {
		start := time.Now()
		stdout, stderr, code := runSSH(t, dialSSHAs(t, addr, "expose", devSigner), cmd)
		if code != 0 || stderr != "" || time.Since(start) > time.Second {
			t.Fatalf("%q = (%d, out=%q, err=%q, %v)", cmd, code, stdout, stderr, time.Since(start))
		}
		var out exposeRoomListOutput
		if err := json.Unmarshal([]byte(stdout), &out); err != nil {
			t.Fatalf("unmarshal %q: %v (raw=%q)", cmd, err, stdout)
		}
		if out.Room != room.ID || out.Domain != "expose.example.com" || len(out.Routes) != 2 {
			t.Fatalf("%q decoded = %+v, want room=%q len=2", cmd, out, room.ID)
		}
		if out.Routes[0].Name != "docs" || out.Routes[0].OwnerKind != "device" || out.Routes[0].URL != "https://"+docsLabel+".expose.example.com" || out.Routes[0].Since == "" {
			t.Fatalf("route[0] = %+v", out.Routes[0])
		}
		if out.Routes[1].Name != "fct" || out.Routes[1].Owner != "alpha" || out.Routes[1].OwnerKind != "node" || out.Routes[1].URL != "https://"+fctLabel+".expose.example.com" {
			t.Fatalf("route[1] = %+v", out.Routes[1])
		}
	}

	// Plain `ls` returns immediately with table columns.
	start := time.Now()
	stdout, stderr, code := runSSH(t, dialSSHAs(t, addr, "expose", devSigner), "ls")
	if code != 0 || stderr != "" || time.Since(start) > time.Second {
		t.Fatalf("ls = (%d, out=%q, err=%q, %v)", code, stdout, stderr, time.Since(start))
	}
	assertContainsAll(t, "ls table", stdout, "NAME", "OWNER", "URL", "fct", "alpha (node)", fctLabel, "docs", docsLabel)

	// Renaming node alpha -> alpha-v2 reflects immediately in `ls --json`.
	newName := "alpha-v2"
	if _, err := s.Mesh.EditNode(room.ID, "alpha", store.EditNodeOptions{NewName: &newName}); err != nil {
		t.Fatalf("EditNode rename: %v", err)
	}
	stdout, _, code = runSSH(t, dialSSHAs(t, addr, "expose", devSigner), "ls --json")
	if code != 0 {
		t.Fatalf("post-rename ls --json code = %d", code)
	}
	var renamed exposeRoomListOutput
	if err := json.Unmarshal([]byte(stdout), &renamed); err != nil {
		t.Fatal(err)
	}
	if len(renamed.Routes) != 2 || renamed.Routes[1].Owner != "alpha-v2" {
		t.Fatalf("post-rename routes = %+v, want owner=alpha-v2", renamed.Routes)
	}

	// Restricted node is rejected on bare, ls, ls --json, --json, and rm.
	for _, cmd := range []string{"", "ls", "ls --json", "--json", "rm fct"} {
		_, stderr, code := runSSH(t, dialSSHAs(t, addr, "expose", restrictedSigner), cmd)
		if code != 1 || !strings.Contains(stderr, "restricted") {
			t.Fatalf("restricted %q = (%d, %q), want exit 1 restricted", cmd, code, stderr)
		}
	}

	// Combining -R with `ls` or `rm` is rejected clearly.
	for _, cmd := range []string{"ls", "rm fct"} {
		cMix := dialSSHAs(t, addr, "expose", devSigner)
		lnMix, err := cMix.Listen("tcp", "mix:80")
		if err != nil {
			t.Fatalf("Listen mix: %v", err)
		}
		_, stderr, code := runSSH(t, cMix, cmd)
		_ = lnMix.Close()
		if code != 1 || !strings.Contains(stderr, "cannot be combined with -R") {
			t.Fatalf("-R + %q = (%d, %q), want exit 1 cannot combine", cmd, code, stderr)
		}
	}
}

func TestExposeRemoteRevokeLocalSessionNotice(t *testing.T) {
	t.Parallel()
	s, addr := startExposeTestServer(t, Config{exposeGraceWindow: 5 * time.Second})
	devSigner, devKey := mintSigner(t)
	room := mustCreateRoom(t, s, devKey)
	nodeSigner, nodeKey := mintSigner(t)
	mustAddNode(t, s, room.ID, nodeKey, "worker-1")

	// worker-1 opens an active expose@ session for "web".
	cOwner := dialSSHAs(t, addr, "expose", nodeSigner)
	ln, err := cOwner.Listen("tcp", "web:80")
	if err != nil {
		t.Fatalf("Listen web: %v", err)
	}
	defer ln.Close()
	sess, err := cOwner.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var ownerStderr strings.Builder
	sess.Stderr = &ownerStderr
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	readExposeBanner(t, stdout, 2*time.Second)

	waitDone := make(chan error, 1)
	go func() { waitDone <- sess.Wait() }()

	// Device revokes "web" remotely.
	devName := room.Devices[0].Name
	rmOut, rmErr, rmCode := runSSH(t, dialSSHAs(t, addr, "expose", devSigner), "rm web")
	if rmCode != 0 || rmErr != "" || !strings.Contains(rmOut, "revoked expose route web") {
		t.Fatalf("rm web = (%d, out=%q, err=%q)", rmCode, rmOut, rmErr)
	}

	select {
	case werr := <-waitDone:
		if werr == nil {
			t.Fatal("expected revoked owner session to exit non-zero")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for revoked session to exit")
	}
	wantNotice := fmt.Sprintf(`tunn.sh: expose "web" revoked by device %q`, devName)
	if !strings.Contains(ownerStderr.String(), wantNotice) {
		t.Fatalf("owner stderr = %q, want %q", ownerStderr.String(), wantNotice)
	}
	waitSSHClosed(t, cOwner, "revoked owner ssh conn")

	// Revoking a non-existent route exits 1 with not found.
	_, rmErr, rmCode = runSSH(t, dialSSHAs(t, addr, "expose", devSigner), "rm web")
	if rmCode != 1 || !strings.Contains(rmErr, `expose route "web" not found`) {
		t.Fatalf("rm missing = (%d, %q), want exit 1 not found", rmCode, rmErr)
	}
}

type stalledCloseSSHChannel struct {
	closeStarted chan struct{}
	closeGate    chan struct{}
	closeCount   atomic.Int32
	startOnce    sync.Once
}

func (c *stalledCloseSSHChannel) Read([]byte) (int, error)                       { return 0, io.EOF }
func (c *stalledCloseSSHChannel) Write(p []byte) (int, error)                    { return len(p), nil }
func (c *stalledCloseSSHChannel) CloseWrite() error                              { return nil }
func (c *stalledCloseSSHChannel) SendRequest(string, bool, []byte) (bool, error) { return false, nil }
func (c *stalledCloseSSHChannel) Stderr() io.ReadWriter                          { return nil }
func (c *stalledCloseSSHChannel) Close() error {
	c.closeCount.Add(1)
	c.startOnce.Do(func() { close(c.closeStarted) })
	<-c.closeGate
	return nil
}

func TestExposeRouteTrackerStalledChannelTeardownNonBlocking(t *testing.T) {
	t.Parallel()

	routeCtx, routeCancel := context.WithCancel(context.Background())
	tracker := newExposeRouteTracker(routeCancel)

	stalled := &stalledCloseSSHChannel{
		closeStarted: make(chan struct{}),
		closeGate:    make(chan struct{}),
	}
	tracked, ok := tracker.track(&sshChannelConn{Channel: stalled})
	if !ok {
		t.Fatal("track(stalled) = false, want true")
	}

	// teardown must return immediately even while gossh.Channel.Close blocks.
	done := make(chan struct{})
	go func() {
		tracker.teardown()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		close(stalled.closeGate)
		t.Fatal("tracker.teardown() blocked on stalled sshChannelConn.Close()")
	}

	// Route context is immediately canceled and new connections are rejected.
	if routeCtx.Err() == nil {
		t.Fatal("routeCtx not canceled after teardown")
	}
	if _, ok := tracker.track(&sshChannelConn{Channel: stalled}); ok {
		t.Fatal("track after teardown = true, want false")
	}

	// Background closer must invoke the underlying Close() off-goroutine.
	select {
	case <-stalled.closeStarted:
	case <-time.After(2 * time.Second):
		close(stalled.closeGate)
		t.Fatal("background teardown goroutine did not call Close()")
	}

	// Concurrent Close() from caller must coalesce via sync.Once (never double-close).
	callerClosed := make(chan error, 1)
	go func() { callerClosed <- tracked.Close() }()

	close(stalled.closeGate)
	select {
	case err := <-callerClosed:
		if err != nil {
			t.Fatalf("tracked.Close() = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tracked.Close() did not return after unblocking stalled channel")
	}
	if got := stalled.closeCount.Load(); got != 1 {
		t.Fatalf("underlying Channel.Close() count = %d, want 1", got)
	}
}
