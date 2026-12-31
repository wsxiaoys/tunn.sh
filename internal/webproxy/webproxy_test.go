package webproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"
	xknownhosts "golang.org/x/crypto/ssh/knownhosts"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/knownhosts"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/testport"
)

// --- fake SSH node dialer ---------------------------------------------------

type stubSSHConn struct {
	ssh.Conn
	closed atomic.Bool
}

func (s *stubSSHConn) Close() error {
	s.closed.Store(true)
	return nil
}

// fakeNodeDialer implements exitdial.NodeDialer for in-process testing.
type fakeNodeDialer struct {
	dialFn func(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error)

	mu       sync.Mutex
	dials    int
	releases map[string]int
	clients  map[string]*stubSSHConn
}

func newFakeNodeDialer(dialFn func(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error)) *fakeNodeDialer {
	return &fakeNodeDialer{
		dialFn:   dialFn,
		releases: map[string]int{},
		clients:  map[string]*stubSSHConn{},
	}
}

func (f *fakeNodeDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	f.mu.Lock()
	f.dials++
	f.mu.Unlock()
	if f.dialFn != nil {
		return f.dialFn(ctx, node, hostKey)
	}
	sc := &stubSSHConn{}
	f.mu.Lock()
	f.clients[node] = sc
	f.mu.Unlock()
	return &ssh.Client{Conn: sc}, func() {
		f.mu.Lock()
		f.releases[node]++
		f.mu.Unlock()
	}, nil
}

func (f *fakeNodeDialer) dialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials
}

func (f *fakeNodeDialer) releaseCount(node string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.releases[node]
}

// loopbackDialChannel mimics ssh.Client.DialContext("tcp", "localhost:<port>")
// directly against local loopback, returning *ssh.OpenChannelError on refusal
// just like node sshd's direct-tcpip handler.
func loopbackDialChannel(ctx context.Context, cl *ssh.Client, port string, timeout time.Duration) (net.Conn, error) {
	if sc, ok := cl.Conn.(*stubSSHConn); ok && sc.closed.Load() {
		return nil, io.EOF
	}
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &ssh.OpenChannelError{
			Reason:  ssh.ConnectionFailed,
			Message: "tunn: " + err.Error(),
		}
	}
	return conn, nil
}

// --- test harness -----------------------------------------------------------

type testProxyServer struct {
	handler    *Handler
	exitClient *exit.Client
	mixed      *exit.MixedServer
	pacSrv     *httptest.Server
	addr       string
	done       chan error
	closeOnce  sync.Once
}

func (s *testProxyServer) Addr() string   { return s.addr }
func (s *testProxyServer) PACURL() string { return s.pacSrv.URL + PACPath }
func (s *testProxyServer) Close() error {
	s.closeOnce.Do(func() {
		_ = s.mixed.Close()
		<-s.done
		_ = s.exitClient.Close()
		s.pacSrv.Close()
		_ = s.handler.Close()
	})
	return nil
}

func startTestProxy(t *testing.T, cfg Config) *testProxyServer {
	t.Helper()
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:0"
	}
	if cfg.KeepaliveInterval == 0 {
		cfg.KeepaliveInterval = -1
	}
	if cfg.DialChannel == nil {
		cfg.DialChannel = loopbackDialChannel
	}
	h, err := NewHandler(cfg, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	exitClient := exit.NewClient(exit.ClientConfig{})
	mixed, err := exit.NewMixedServer(exit.MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: exitClient,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			return h.DialNode(ctx, node, int(port))
		},
		ShouldRewriteTunn: func(host string, port uint16) bool {
			return h.ShouldRewriteHost(host, int(port))
		},
		OnTunnHTTPResponse: h.RecordRecentOrigin,
		OnTunnHostRejected: h.HandleHostRejection,
		FormatTunnHTTPError: func(node string, port uint16, err error) (int, string, string) {
			return h.FormatDialError(node, int(port), err)
		},
	})
	if err != nil {
		_ = exitClient.Close()
		_ = h.Close()
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := mixed.Listen()
	if err != nil {
		_ = mixed.Close()
		_ = exitClient.Close()
		_ = h.Close()
		t.Fatalf("mixed.Listen: %v", err)
	}
	addr := ln.Addr().String()
	h.SetPACProxyAddr(addr)
	pacSrv := httptest.NewServer(h)
	done := make(chan error, 1)
	go func() { done <- mixed.Serve(ln) }()
	s := &testProxyServer{
		handler:    h,
		exitClient: exitClient,
		mixed:      mixed,
		pacSrv:     pacSrv,
		addr:       addr,
		done:       done,
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func proxyClient(proxyAddr string) *http.Client {
	u, _ := url.Parse("http://" + proxyAddr)
	return &http.Client{
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(u),
			DisableKeepAlives: true,
		},
		Timeout: 5 * time.Second,
	}
}

func portOf(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse %q: %v", rawURL, err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("port of %q: %v", rawURL, err)
	}
	return p
}

func startEcho(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	return l.Addr().String()
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

// --- tests ------------------------------------------------------------------

func TestPACFile(t *testing.T) {
	t.Parallel()
	s := startTestProxy(t, Config{Dialer: newFakeNodeDialer(nil), IdleTimeout: time.Minute})

	resp, err := http.Get(s.PACURL())
	if err != nil {
		t.Fatalf("GET pac: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-ns-proxy-autoconfig") {
		t.Errorf("Content-Type = %q", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	got := string(body)
	if !strings.Contains(got, `".tunn"`) {
		t.Errorf("PAC missing .tunn suffix match: %s", got)
	}
	if !strings.Contains(got, "PROXY "+s.Addr()) {
		t.Errorf("PAC missing PROXY %s: %s", s.Addr(), got)
	}
	if !strings.Contains(got, "DIRECT") {
		t.Errorf("PAC missing DIRECT fallback: %s", got)
	}
	if strings.Contains(got, "dnsResolve") {
		t.Errorf("PAC must not use dnsResolve: %s", got)
	}
}

func TestConcurrentColdStartSharesClient(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	entered := make(chan struct{})
	releaseDial := make(chan struct{})
	fd := newFakeNodeDialer(func(ctx context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
		close(entered)
		<-releaseDial
		return &ssh.Client{Conn: &stubSSHConn{}}, func() {}, nil
	})
	s := startTestProxy(t, Config{Dialer: fd, IdleTimeout: time.Minute})
	client := proxyClient(s.Addr())
	target := fmt.Sprintf("http://laptop.tunn:%d/", port)

	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(target)
			if err != nil {
				errs <- err
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("status = %d", resp.StatusCode)
			}
		}()
	}

	<-entered
	// Give sibling goroutines a brief moment to enter the pool waiter path.
	time.Sleep(20 * time.Millisecond)
	close(releaseDial)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent GET failed: %v", err)
	}

	if n := fd.dialCount(); n != 1 {
		t.Errorf("dials = %d, want 1 (concurrent cold starts must share one client)", n)
	}
}

func TestIdleReapAndRespawnSynctest(t *testing.T) {
	prev := subscribeNetmon
	t.Cleanup(func() { subscribeNetmon = prev })

	synctest.Test(t, func(t *testing.T) {
		ch := make(chan netmon.Change)
		subscribeNetmon = func(context.Context) (<-chan netmon.Change, func()) {
			return ch, func() {}
		}

		fd := newFakeNodeDialer(nil)
		h, err := NewHandler(Config{
			Addr:              "127.0.0.1:0",
			Dialer:            fd,
			IdleTimeout:       15 * time.Minute,
			KeepaliveInterval: -1,
			DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
				c1, c2 := net.Pipe()
				_ = c2.Close()
				return c1, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		defer h.Close()

		c1, err := h.DialNode(context.Background(), "laptop", 3000)
		if err != nil {
			t.Fatalf("first DialNode: %v", err)
		}
		_ = c1.Close()

		time.Sleep(16 * time.Minute)
		synctest.Wait()
		if fd.releaseCount("laptop") != 1 {
			t.Fatalf("releases after IdleTimeout = %d, want 1", fd.releaseCount("laptop"))
		}

		c2, err := h.DialNode(context.Background(), "laptop", 3000)
		if err != nil {
			t.Fatalf("second DialNode after reap: %v", err)
		}
		_ = c2.Close()
		if fd.dialCount() != 2 {
			t.Fatalf("dials after respawn = %d, want 2", fd.dialCount())
		}

		_ = h.Close()
		synctest.Wait()
	})
}

func TestStalePooledClientEvictedAndRetriedTransparently(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	var firstConn *stubSSHConn
	var firstReleased atomic.Bool
	var attempt atomic.Int32
	fd := newFakeNodeDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
		sc := &stubSSHConn{}
		if attempt.Add(1) == 1 {
			firstConn = sc
			return &ssh.Client{Conn: sc}, func() { firstReleased.Store(true) }, nil
		}
		return &ssh.Client{Conn: sc}, func() {}, nil
	})
	s := startTestProxy(t, Config{Dialer: fd, IdleTimeout: time.Minute})
	client := proxyClient(s.Addr())
	target := fmt.Sprintf("http://laptop.tunn:%d/", port)

	// 1. Establish pooled client.
	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first status = %d, want 200", resp.StatusCode)
	}

	// 2. Simulate dead underlying SSH transport.
	firstConn.closed.Store(true)

	// 3. Next request must transparently evict the dead client and retry once.
	resp2, err := client.Get(target)
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("status after dead client = %d, want 200; body=%s", resp2.StatusCode, body)
	}
	if !firstReleased.Load() {
		t.Error("dead client release func was not called")
	}
	if fd.dialCount() != 2 {
		t.Errorf("dials = %d, want 2", fd.dialCount())
	}
}

func TestBadGatewayHostKey(t *testing.T) {
	t.Parallel()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		err  error
	}{
		{"mismatch", fmt.Errorf("pin check: %w", knownhosts.ErrHostKeyMismatch)},
		{"unknown", fmt.Errorf("pin check: %w", knownhosts.ErrHostKeyUnknown)},
		{"xknownhosts_keyerror", &xknownhosts.KeyError{Want: []xknownhosts.KnownKey{{Key: signer.PublicKey()}}}},
		{"xknownhosts_revokederror", &xknownhosts.RevokedError{Revoked: xknownhosts.KnownKey{Key: signer.PublicKey()}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fd := newFakeNodeDialer(func(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
				return nil, nil, tc.err
			})
			s := startTestProxy(t, Config{Dialer: fd, IdleTimeout: time.Minute})
			resp, err := proxyClient(s.Addr()).Get("http://laptop.tunn:9000/")
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502", resp.StatusCode)
			}
			body, _ := io.ReadAll(resp.Body)
			got := string(body)
			if !strings.Contains(got, "Host key verification failed") {
				t.Errorf("page missing host-key hint: %s", got)
			}
			if !strings.Contains(got, "ssh laptop.tunn") {
				t.Errorf("page missing inspect instruction: %s", got)
			}
			if !strings.Contains(got, "ssh-keygen -f ~/.local/share/tunn.sh/known_hosts -R laptop.tunn") {
				t.Errorf("page missing clear-pin instruction: %s", got)
			}
		})
	}
}

func TestBadGatewayNodeUnreachable(t *testing.T) {
	t.Parallel()
	fd := newFakeNodeDialer(func(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
		return nil, nil, errors.New("tunn.sh: node laptop is offline")
	})
	s := startTestProxy(t, Config{Dialer: fd, IdleTimeout: time.Minute})
	resp, err := proxyClient(s.Addr()).Get("http://laptop.tunn:9000/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "offline or unreachable") {
		t.Errorf("page missing unreachable hint: %s", body)
	}
}

func TestBadGatewayPortRefused(t *testing.T) {
	t.Parallel()
	closedPort := testport.FreeTCPPort(t)

	fd := newFakeNodeDialer(nil)
	s := startTestProxy(t, Config{Dialer: fd, IdleTimeout: time.Minute})
	resp, err := proxyClient(s.Addr()).Get(fmt.Sprintf("http://laptop.tunn:%d/", closedPort))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	got := string(body)
	if !strings.Contains(strings.ToLower(got), "nothing is listening") {
		t.Errorf("page missing nothing-listening hint: %s", got)
	}
	if !strings.Contains(got, strconv.Itoa(closedPort)) {
		t.Errorf("page missing port %d: %s", closedPort, got)
	}
	// A connection refusal is definitive: the pooled client must not be evicted.
	if n := fd.dialCount(); n != 1 {
		t.Errorf("connection refused triggered %d dials, want 1", n)
	}
	if r := fd.releaseCount("laptop"); r != 0 {
		t.Errorf("connection refused evicted client (releases=%d), want 0", r)
	}
}

func TestBadGatewayChannelTimeoutClassifiedAsOffline(t *testing.T) {
	t.Parallel()
	fd := newFakeNodeDialer(nil)
	s := startTestProxy(t, Config{
		Dialer:      fd,
		IdleTimeout: time.Minute,
		DialChannel: func(context.Context, *ssh.Client, string, time.Duration) (net.Conn, error) {
			return nil, context.DeadlineExceeded
		},
	})
	resp, err := proxyClient(s.Addr()).Get("http://laptop.tunn:9000/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "offline or unreachable") {
		t.Errorf("channel timeout should classify as unreachable, got: %s", body)
	}
}

func TestDialNodeValidation(t *testing.T) {
	t.Parallel()
	fd := newFakeNodeDialer(nil)
	h, err := NewHandler(Config{Addr: "127.0.0.1:0", Dialer: fd, KeepaliveInterval: -1}, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer h.Close()

	bad := []struct {
		node string
		port int
	}{
		{"", 80},
		{"a.b", 80},
		{"-bad", 80},
		{"laptop", 0},
		{"laptop", 65536},
		{"laptop", -1},
	}
	for _, tc := range bad {
		if _, err := h.DialNode(context.Background(), tc.node, tc.port); err == nil {
			t.Errorf("DialNode(%q, %d) = nil, want error", tc.node, tc.port)
		}
	}
	if fd.dialCount() != 0 {
		t.Errorf("invalid DialNode calls triggered %d dials, want 0", fd.dialCount())
	}
}

func TestNetmonFlushEvictsIdleNodesOnly(t *testing.T) {
	prev := subscribeNetmon
	t.Cleanup(func() { subscribeNetmon = prev })

	ch := make(chan netmon.Change, 1)
	subscribeNetmon = func(context.Context) (<-chan netmon.Change, func()) {
		return ch, func() {}
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()
	httpPort := portOf(t, backend.URL)

	echo := startEcho(t)
	echoPort := portOf(t, "http://"+echo)

	fd := newFakeNodeDialer(nil)
	s := startTestProxy(t, Config{Dialer: fd, IdleTimeout: time.Minute})

	// One idle node ("laptop") left idle by a completed HTTP request.
	resp, err := proxyClient(s.Addr()).Get(fmt.Sprintf("http://laptop.tunn:%d/", httpPort))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	// One active node ("desktop") held open by a CONNECT tunnel.
	c, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	fmt.Fprintf(c, "CONNECT desktop.tunn:%d HTTP/1.1\r\nHost: desktop.tunn:%d\r\n\r\n", echoPort, echoPort)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(c)
	if line, err := br.ReadString('\n'); err != nil || !strings.Contains(line, "200") {
		t.Fatalf("CONNECT status = %q err=%v, want 200", strings.TrimSpace(line), err)
	}
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatalf("read blank line: %v", err)
	}

	waitFor(t, 5*time.Second, func() bool { return s.handler.ActiveConns() == 1 })

	ch <- netmon.Change{Reason: netmon.ReasonIface}

	waitFor(t, 5*time.Second, func() bool { return fd.releaseCount("laptop") == 1 })
	if fd.releaseCount("desktop") != 0 {
		t.Fatalf("active node desktop was evicted on network change: releases=%d", fd.releaseCount("desktop"))
	}
}

func TestNetmonClosedWatchChannelExitsCleanly(t *testing.T) {
	prev := subscribeNetmon
	t.Cleanup(func() { subscribeNetmon = prev })

	synctest.Test(t, func(t *testing.T) {
		ch := make(chan netmon.Change)
		subscribeNetmon = func(context.Context) (<-chan netmon.Change, func()) {
			return ch, func() {}
		}

		fd := newFakeNodeDialer(nil)
		h, err := NewHandler(Config{
			Addr:              "127.0.0.1:0",
			Dialer:            fd,
			IdleTimeout:       time.Hour,
			KeepaliveInterval: -1,
			DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
				c1, c2 := net.Pipe()
				_ = c2.Close()
				return c1, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}

		c, err := h.DialNode(context.Background(), "laptop", 3000)
		if err != nil {
			t.Fatalf("DialNode: %v", err)
		}
		_ = c.Close()

		// Closing watch channel must exit the watcher goroutine cleanly without
		// flushing the idle client.
		close(ch)
		synctest.Wait()

		if fd.releaseCount("laptop") != 0 {
			t.Fatal("closing watch channel spuriously flushed idle node")
		}

		_ = h.Close()
		synctest.Wait()
	})
}

func mountHandler(t *testing.T, fd *fakeNodeDialer, next http.Handler) (addr string, h *Handler) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr = ln.Addr().String()
	h, err = NewHandler(Config{
		Addr:              addr,
		Dialer:            fd,
		DialChannel:       loopbackDialChannel,
		IdleTimeout:       time.Minute,
		KeepaliveInterval: -1,
	}, next)
	if err != nil {
		ln.Close()
		t.Fatalf("NewHandler: %v", err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = h.Close()
	})
	return addr, h
}

func TestMountedHandlerRouting(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "proxied:%s%s", r.Host, r.URL.Path)
	}))
	defer backend.Close()
	backendPort := portOf(t, backend.URL)

	var gotMethod, gotPath, gotQuery, gotHeader, gotBody string
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotHeader = r.Header.Get("X-Test-Header")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("X-Fallback", "yes")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "fallback:"+gotBody)
	})

	fd := newFakeNodeDialer(nil)
	addr, h := mountHandler(t, fd, fallback)

	pacResp, err := http.Get("http://" + addr + PACPath)
	if err != nil {
		t.Fatalf("GET %s: %v", PACPath, err)
	}
	pacBody, _ := io.ReadAll(pacResp.Body)
	pacResp.Body.Close()
	if pacResp.StatusCode != http.StatusOK || !strings.Contains(string(pacBody), "PROXY "+addr) {
		t.Fatalf("PAC status=%d body=%s", pacResp.StatusCode, pacBody)
	}

	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/echo?k=v", strings.NewReader("payload-123"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-Test-Header", "secret-val")
	fbResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST fallback: %v", err)
	}
	fbBody, _ := io.ReadAll(fbResp.Body)
	fbResp.Body.Close()
	if fbResp.StatusCode != http.StatusCreated || fbResp.Header.Get("X-Fallback") != "yes" || string(fbBody) != "fallback:payload-123" {
		t.Fatalf("fallback status=%d header=%q body=%q", fbResp.StatusCode, fbResp.Header.Get("X-Fallback"), fbBody)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/echo" || gotQuery != "k=v" || gotHeader != "secret-val" || gotBody != "payload-123" {
		t.Errorf("fallback saw method=%q path=%q query=%q header=%q body=%q", gotMethod, gotPath, gotQuery, gotHeader, gotBody)
	}
	if fd.dialCount() != 0 {
		t.Errorf("fallback request triggered %d dials, want 0", fd.dialCount())
	}

	c, err := h.DialNode(context.Background(), "laptop", backendPort)
	if err != nil {
		t.Fatalf("DialNode: %v", err)
	}
	if h.ActiveConns() != 1 {
		t.Errorf("ActiveConns = %d, want 1", h.ActiveConns())
	}
	_ = c.Close()
	if h.ActiveConns() != 0 {
		t.Errorf("ActiveConns after close = %d, want 0", h.ActiveConns())
	}
	if fd.dialCount() != 1 {
		t.Errorf("dials = %d, want 1", fd.dialCount())
	}
}

func TestMountedHandlerCloseLeavesListenerServingFallback(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()
	backendPort := portOf(t, backend.URL)

	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "still-alive")
	})

	fd := newFakeNodeDialer(nil)
	addr, h := mountHandler(t, fd, fallback)
	c, err := h.DialNode(context.Background(), "laptop", backendPort)
	if err != nil {
		t.Fatalf("DialNode: %v", err)
	}
	_ = c.Close()

	if err := h.Close(); err != nil {
		t.Fatalf("Handler.Close: %v", err)
	}
	if fd.releaseCount("laptop") != 1 {
		t.Fatalf("Handler.Close did not release pooled client")
	}

	fbResp, err := http.Get("http://" + addr + "/ui")
	if err != nil {
		t.Fatalf("GET fallback after Handler.Close: %v", err)
	}
	fbBody, _ := io.ReadAll(fbResp.Body)
	fbResp.Body.Close()
	if fbResp.StatusCode != http.StatusOK || string(fbBody) != "still-alive" {
		t.Fatalf("fallback after Close: status=%d body=%q, want 200 still-alive", fbResp.StatusCode, fbBody)
	}
}

func TestHandlerHalfCloseForwardsEOF(t *testing.T) {
	t.Parallel()
	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen target: %v", err)
	}
	t.Cleanup(func() { _ = targetLn.Close() })

	peerErr := make(chan error, 1)
	go func() {
		c, err := targetLn.Accept()
		if err != nil {
			peerErr <- err
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		data, err := io.ReadAll(c)
		if err != nil {
			peerErr <- err
			return
		}
		_, err = c.Write([]byte("echo:" + string(data)))
		peerErr <- err
	}()

	h, err := NewHandler(Config{
		Addr:              "127.0.0.1:0",
		Dialer:            newFakeNodeDialer(nil),
		DialChannel:       loopbackDialChannel,
		KeepaliveInterval: -1,
	}, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	port := targetLn.Addr().(*net.TCPAddr).Port
	up, err := h.DialNode(context.Background(), "laptop", port)
	if err != nil {
		t.Fatalf("DialNode: %v", err)
	}
	defer up.Close()

	// Splice from a loopback pair so client CloseWrite propagates through up.CloseWrite.
	clLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clLn.Close() })
	srvSide := make(chan net.Conn, 1)
	go func() {
		c, err := clLn.Accept()
		if err == nil {
			srvSide <- c
		}
	}()
	client, err := net.Dial("tcp", clLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	srv := <-srvSide
	defer srv.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		httprewrite.Splice(srv, nil, up, 0)
	}()

	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := client.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(client)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "echo:hello" {
		t.Fatalf("got %q, want %q", string(got), "echo:hello")
	}
	if err := <-peerErr; err != nil {
		t.Fatalf("peer err: %v", err)
	}
	<-done
}

func TestHandlerLogfConcurrentSafe(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	h, err := NewHandler(Config{
		Addr:              "127.0.0.1:0",
		Log:               &buf,
		Dialer:            newFakeNodeDialer(nil),
		KeepaliveInterval: -1,
	}, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	const workers = 8
	const iters = 50
	var wg sync.WaitGroup
	wg.Add(workers)
	for g := range workers {
		go func() {
			defer wg.Done()
			for i := range iters {
				h.logf("worker %d iter %d", g, i)
				h.FormatDialError("laptop", 3000, errors.New("boom"))
			}
		}()
	}
	wg.Wait()

	got := buf.String()
	if lines := strings.Count(got, "\n"); lines < workers*iters*2 {
		t.Fatalf("logged %d lines, want >= %d", lines, workers*iters*2)
	}
}

func TestClassifyFailureRevokedKey(t *testing.T) {
	t.Parallel()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pub := signer.PublicKey()

	// Raw *xknownhosts.RevokedError (defense-in-depth).
	rawRevoked := &xknownhosts.RevokedError{Revoked: xknownhosts.KnownKey{Key: pub}}
	if f := classifyFailure("laptop", 9000, rawRevoked); f.kind != failHostKey {
		t.Fatalf("classifyFailure(raw RevokedError) = %v, want failHostKey", f.kind)
	}

	// End-to-end error returned by knownhosts.Verify on a @revoked entry.
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	line := "@revoked laptop.tunn " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + "\n"
	if err := os.WriteFile(khPath, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	verr := knownhosts.Verify(khPath, "laptop.tunn", "22", pub)
	if !errors.Is(verr, knownhosts.ErrHostKeyMismatch) {
		t.Fatalf("knownhosts.Verify(@revoked) = %v, want ErrHostKeyMismatch", verr)
	}
	if f := classifyFailure("laptop", 9000, verr); f.kind != failHostKey {
		t.Fatalf("classifyFailure(Verify @revoked) = %v, want failHostKey", f.kind)
	}
}
