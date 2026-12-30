package webproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/testport"
)

// --- fake backend seam ------------------------------------------------------

type fakeOpts struct {
	delay      time.Duration // sleep before binding, widening the cold-start race
	stderr     string        // stderr reported by an immediately-exiting child
	dieEarly   bool          // exit without ever opening the SOCKS listener
	closeFirst bool          // accept and immediately close connections on the first child
	hangFirst  bool          // accept TCP and stall SOCKS5 handshake on the first child
	spawnError error         // return this error from the spawner
}

type fakeSpawner struct {
	opts fakeOpts

	mu     sync.Mutex
	spawns int
	procs  []*fakeProcess
}

func (f *fakeSpawner) spawn(node string, socksPort int) (process, error) {
	f.mu.Lock()
	opts := f.opts
	f.mu.Unlock()

	if opts.spawnError != nil {
		f.mu.Lock()
		f.spawns++
		f.mu.Unlock()
		return nil, opts.spawnError
	}
	if opts.delay > 0 {
		time.Sleep(opts.delay)
	}
	p := &fakeProcess{stderr: opts.stderr, exit: make(chan struct{})}
	if opts.dieEarly {
		p.exitNow(errors.New("exit status 255"), false)
		f.record(p)
		return p, nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort)))
	if err != nil {
		return nil, err
	}
	p.ln = ln
	n := f.record(p)
	handler := serveSocksConn
	if opts.closeFirst && n == 1 {
		handler = func(c net.Conn) { _ = c.Close() }
	} else if opts.hangFirst && n == 1 {
		handler = func(c net.Conn) {
			defer c.Close()
			<-p.exit
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handler(c)
		}
	}()
	return p, nil
}

func (f *fakeSpawner) record(p *fakeProcess) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spawns++
	f.procs = append(f.procs, p)
	return f.spawns
}

func (f *fakeSpawner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spawns
}

func (f *fakeSpawner) first() *fakeProcess {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.procs) == 0 {
		return nil
	}
	return f.procs[0]
}

// fakeProcess stands in for a spawned ssh child.
type fakeProcess struct {
	ln     net.Listener
	exit   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	stderr string
	waitEr error
	killed bool
}

func (p *fakeProcess) Wait() error {
	<-p.exit
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitEr
}

func (p *fakeProcess) Kill() error {
	p.exitNow(errors.New("killed"), true)
	return nil
}

func (p *fakeProcess) Stderr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stderr
}

func (p *fakeProcess) Killed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.killed
}

func (p *fakeProcess) exitNow(err error, killed bool) {
	p.once.Do(func() {
		if p.ln != nil {
			p.ln.Close()
		}
		p.mu.Lock()
		p.waitEr, p.killed = err, killed
		p.mu.Unlock()
		close(p.exit)
	})
}

// --- in-process SOCKS5 server -----------------------------------------------

// serveSocksConn implements a minimal RFC 1928 CONNECT server: it dials the
// requested target on loopback and splices the streams.
func serveSocksConn(c net.Conn) {
	defer c.Close()
	var greet [2]byte
	if _, err := io.ReadFull(c, greet[:]); err != nil || greet[0] != 5 {
		return
	}
	if _, err := io.ReadFull(c, make([]byte, int(greet[1]))); err != nil {
		return
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return
	}
	var req [4]byte
	if _, err := io.ReadFull(c, req[:]); err != nil {
		return
	}
	if req[1] != 1 { // CONNECT only
		_, _ = c.Write([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	var host string
	switch req[3] {
	case 1:
		b := make([]byte, 4)
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 3:
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		b := make([]byte, int(l[0]))
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = string(b)
	case 4:
		b := make([]byte, 16)
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = net.IP(b).String()
	default:
		_, _ = c.Write([]byte{5, 8, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	var pb [2]byte
	if _, err := io.ReadFull(c, pb[:]); err != nil {
		return
	}
	port := int(pb[0])<<8 | int(pb[1])
	target, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0}) // connection refused
		return
	}
	defer target.Close()
	if _, err := c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	httprewrite.Splice(c, nil, target, 0)
}

// --- harness ----------------------------------------------------------------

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

func newTestServer(t *testing.T, opts fakeOpts, idle time.Duration) (*testProxyServer, *fakeSpawner) {
	t.Helper()
	fs := &fakeSpawner{opts: opts}
	s := startTestProxy(t, Config{
		Addr:        "127.0.0.1:0",
		IdleTimeout: idle,
		spawn:       fs.spawn,
	})
	return s, fs
}

func proxyClient(addr string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: addr}),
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

func waitFor(t *testing.T, d time.Duration, fn func() bool) {
	t.Helper()
	if fn() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if fn() {
				return
			}
		case <-timer.C:
			if fn() {
				return
			}
			t.Fatalf("condition not met within %s", d)
		}
	}
}

func (s *testProxyServer) poolNodeCount() int {
	s.handler.pool.mu.Lock()
	defer s.handler.pool.mu.Unlock()
	return len(s.handler.pool.nodes)
}

// --- tests ------------------------------------------------------------------

func TestPACFile(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t, fakeOpts{}, time.Minute)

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

func TestConcurrentColdStartSharesBackend(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	s, fs := newTestServer(t, fakeOpts{delay: 150 * time.Millisecond}, time.Minute)
	client := proxyClient(s.Addr())
	target := fmt.Sprintf("http://laptop.tunn:%d/", port)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(target)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}()
	}
	wg.Wait()

	if n := fs.count(); n != 1 {
		t.Errorf("spawns = %d, want 1 (concurrent cold starts must share one backend)", n)
	}
}

func TestIdleReapAndRespawn(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	s, fs := newTestServer(t, fakeOpts{}, 80*time.Millisecond)
	client := proxyClient(s.Addr())
	target := fmt.Sprintf("http://laptop.tunn:%d/", port)

	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	first := fs.first()
	waitFor(t, 5*time.Second, func() bool { return first != nil && first.Killed() })
	if n := fs.count(); n != 1 {
		t.Errorf("spawns after reap = %d, want 1", n)
	}

	resp2, err := client.Get(target)
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	resp2.Body.Close()
	if n := fs.count(); n != 2 {
		t.Errorf("spawns after respawn = %d, want 2", n)
	}
}

func TestBackendCrashClearsSlotAndRespawns(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	s, fs := newTestServer(t, fakeOpts{}, time.Minute)
	client := proxyClient(s.Addr())
	target := fmt.Sprintf("http://laptop.tunn:%d/", port)

	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	resp.Body.Close()

	first := fs.first()
	if first == nil {
		t.Fatal("no backend spawned")
	}
	first.exitNow(errors.New("ssh: connection reset"), false)
	waitFor(t, 5*time.Second, func() bool { return s.poolNodeCount() == 0 })

	resp2, err := client.Get(target)
	if err != nil {
		t.Fatalf("GET after crash: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("status after crash = %d, want 200", resp2.StatusCode)
	}
	if n := fs.count(); n != 2 {
		t.Errorf("spawns = %d, want 2 (respawn after crash)", n)
	}
}

func TestBadGatewayHostKey(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t, fakeOpts{dieEarly: true, stderr: "Host key verification failed.\r\n"}, time.Minute)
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
}

func TestBadGatewayNodeUnreachable(t *testing.T) {
	t.Parallel()
	s, _ := newTestServer(t, fakeOpts{dieEarly: true, stderr: "ssh: connect to host tunn.sh port 22: Connection timed out\r\n"}, time.Minute)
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
	// Reserve a non-ephemeral loopback port so nothing is listening on it.
	closedPort := testport.FreeTCPPort(t)

	s, fs := newTestServer(t, fakeOpts{}, time.Minute)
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
	// A connection refusal is definitive: the target port is not listening, so
	// the backend must not be evicted and the request must not be retried.
	if n := fs.count(); n != 1 {
		t.Errorf("connection refused spawned %d backends, want 1 (no retry)", n)
	}
	if p := fs.first(); p != nil && p.Killed() {
		t.Error("connection refused evicted the backend, want it kept (no retry)")
	}
}

func TestDialNodeValidation(t *testing.T) {
	t.Parallel()
	fs := &fakeSpawner{}
	h, err := NewHandler(Config{Addr: "127.0.0.1:0", spawn: fs.spawn}, nil)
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
	if fs.count() != 0 {
		t.Errorf("invalid DialNode calls spawned %d backends, want 0", fs.count())
	}
}

// startEcho returns the 127.0.0.1:port of a TCP echo server.
func startEcho(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return l.Addr().String()
}

// --- SOCKS5 target encoding -------------------------------------------------

// captureSocks5Request plays the proxy side of a handshake and returns the
// CONNECT target it was asked for, plus a success reply.
func captureSocks5Request(c net.Conn) (atyp byte, rawAddr []byte, port int, err error) {
	defer c.Close()
	var greet [3]byte
	if _, err = io.ReadFull(c, greet[:]); err != nil {
		return
	}
	if _, err = c.Write([]byte{5, 0}); err != nil {
		return
	}
	var req [4]byte
	if _, err = io.ReadFull(c, req[:]); err != nil {
		return
	}
	atyp = req[3]
	switch atyp {
	case 1:
		rawAddr = make([]byte, 4)
		if _, err = io.ReadFull(c, rawAddr); err != nil {
			return
		}
	case 4:
		rawAddr = make([]byte, 16)
		if _, err = io.ReadFull(c, rawAddr); err != nil {
			return
		}
	case 3:
		var l [1]byte
		if _, err = io.ReadFull(c, l[:]); err != nil {
			return
		}
		host := make([]byte, int(l[0]))
		if _, err = io.ReadFull(c, host); err != nil {
			return
		}
		rawAddr = append([]byte{l[0]}, host...)
	default:
		err = fmt.Errorf("unexpected atyp %#x", atyp)
		return
	}
	var pb [2]byte
	if _, err = io.ReadFull(c, pb[:]); err != nil {
		return
	}
	port = int(pb[0])<<8 | int(pb[1])
	_, err = c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	return
}

func TestSocks5HandshakeTargetEncoding(t *testing.T) {
	t.Parallel()
	cases := []struct {
		host     string
		wantAtyp byte
		wantAddr []byte
	}{
		{"localhost", 0x03, append([]byte{9}, "localhost"...)},
		{"127.0.0.1", 0x01, []byte{127, 0, 0, 1}},
		{"::1", 0x04, net.ParseIP("::1").To16()},
	}
	for _, tc := range cases {
		t.Run(tc.host, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			type res struct {
				atyp byte
				addr []byte
				port int
				err  error
			}
			ch := make(chan res, 1)
			go func() {
				a, ad, p, e := captureSocks5Request(server)
				ch <- res{a, ad, p, e}
			}()
			if err := socks5Handshake(client, tc.host, 3000); err != nil {
				t.Fatalf("socks5Handshake(%q): %v", tc.host, err)
			}
			r := <-ch
			if r.err != nil {
				t.Fatalf("proxy side: %v", r.err)
			}
			if r.atyp != tc.wantAtyp {
				t.Errorf("atyp = %#x, want %#x", r.atyp, tc.wantAtyp)
			}
			if !bytes.Equal(r.addr, tc.wantAddr) {
				t.Errorf("addr = %v, want %v", r.addr, tc.wantAddr)
			}
			if r.port != 3000 {
				t.Errorf("port = %d, want 3000", r.port)
			}
		})
	}
}

func TestSocks5DialHonorsHandshakeDeadline(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		// Read but never answer: a half-open `ssh -N -D` child that accepts the
		// TCP connection yet never completes the SOCKS5 negotiation.
		_, _ = io.Copy(io.Discard, c)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := socks5Dial(ctx, ln.Addr().String(), "localhost", 80); err == nil {
		t.Fatal("socks5Dial returned nil error, want a handshake failure")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("socks5Dial took %v; it did not honor the handshake deadline", elapsed)
	}
}

// --- netmon idle-backend flush + dead-backend retry -------------------------

// fakeWatch is a controllable netmon change source: subscribe is the
// process-wide seam the pool calls and fire pushes one change to every current
// subscriber.
type fakeWatch struct {
	mu   sync.Mutex
	subs []chan netmon.Change
}

func newFakeWatch() *fakeWatch { return &fakeWatch{} }

func (f *fakeWatch) subscribe(context.Context) (<-chan netmon.Change, func()) {
	ch := make(chan netmon.Change, 1)
	f.mu.Lock()
	f.subs = append(f.subs, ch)
	f.mu.Unlock()
	return ch, func() {}
}

func (f *fakeWatch) fire(r netmon.Reason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.subs {
		select {
		case ch <- netmon.Change{Reason: r}:
		default:
		}
	}
}

func withWebWatch(t *testing.T) *fakeWatch {
	t.Helper()
	prev := subscribeNetmon
	fw := newFakeWatch()
	subscribeNetmon = fw.subscribe
	t.Cleanup(func() { subscribeNetmon = prev })
	return fw
}

func backendOf(s *testProxyServer, node string) *nodeBackend {
	s.handler.pool.mu.Lock()
	defer s.handler.pool.mu.Unlock()
	return s.handler.pool.nodes[node]
}

func backendProc(s *testProxyServer, node string) *fakeProcess {
	b := backendOf(s, node)
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	fp, _ := b.proc.(*fakeProcess)
	return fp
}

func TestNetmonFlushEvictsIdleBackendsOnly(t *testing.T) {
	fw := withWebWatch(t)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer backend.Close()
	httpPort := portOf(t, backend.URL)

	echo := startEcho(t)
	echoPort := portOf(t, "http://"+echo)

	s, _ := newTestServer(t, fakeOpts{}, time.Minute)

	// One idle backend for "laptop", left idle by a plain HTTP request.
	resp, err := proxyClient(s.Addr()).Get(fmt.Sprintf("http://laptop.tunn:%d/", httpPort))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	// One active backend for "desktop", held open by a CONNECT tunnel.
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

	waitFor(t, 5*time.Second, func() bool { return s.poolNodeCount() == 2 })
	laptopProc := backendProc(s, "laptop")
	desktopProc := backendProc(s, "desktop")
	if laptopProc == nil || desktopProc == nil {
		t.Fatal("expected both backends pooled before the network change")
	}

	fw.fire(netmon.ReasonIface)

	// The idle backend is evicted and its child killed.
	waitFor(t, 5*time.Second, func() bool { return laptopProc.Killed() && backendOf(s, "laptop") == nil })
	// The active backend is left untouched.
	if desktopProc.Killed() {
		t.Error("active backend's child was killed by a network change, want it left alone")
	}
	if backendOf(s, "desktop") == nil {
		t.Error("active backend was evicted from the pool, want it left alone")
	}
}

func TestDialEvictsDeadBackendAndRetriesOnce(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	s, sp := newTestServer(t, fakeOpts{closeFirst: true}, time.Minute)

	resp, err := proxyClient(s.Addr()).Get(fmt.Sprintf("http://laptop.tunn:%d/", port))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200 (transparent retry); body=%s", resp.StatusCode, body)
	}
	if n := sp.count(); n != 2 {
		t.Errorf("spawns = %d, want 2 (dead backend evicted, retried once)", n)
	}
	waitFor(t, 5*time.Second, func() bool { return sp.first().Killed() })
}

// --- mountable Handler ------------------------------------------------------

// mountHandler binds a caller-owned loopback listener, builds a Handler with
// next, and serves it on that listener. The caller owns the listener lifecycle.
func mountHandler(t *testing.T, opts fakeOpts, next http.Handler) (addr string, h *Handler, fs *fakeSpawner, srv *http.Server) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr = ln.Addr().String()
	fs = &fakeSpawner{opts: opts}
	h, err = NewHandler(Config{
		Addr:        addr,
		IdleTimeout: time.Minute,
		spawn:       fs.spawn,
	}, next)
	if err != nil {
		ln.Close()
		t.Fatalf("NewHandler: %v", err)
	}
	srv = &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = h.Close()
	})
	return addr, h, fs, srv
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

	addr, h, fs, _ := mountHandler(t, fakeOpts{}, fallback)

	// 1. PACPath is served directly with the mounted listener's address.
	pacResp, err := http.Get("http://" + addr + PACPath)
	if err != nil {
		t.Fatalf("GET %s: %v", PACPath, err)
	}
	pacBody, _ := io.ReadAll(pacResp.Body)
	pacResp.Body.Close()
	if pacResp.StatusCode != http.StatusOK {
		t.Fatalf("PAC status = %d, want 200", pacResp.StatusCode)
	}
	if !strings.Contains(string(pacBody), "PROXY "+addr) {
		t.Errorf("PAC body missing PROXY %s: %s", addr, pacBody)
	}

	// 2. Non-PAC origin-form request reaches fallback with body & headers intact.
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
	if fbResp.StatusCode != http.StatusCreated {
		t.Fatalf("fallback status = %d, want 201", fbResp.StatusCode)
	}
	if fbResp.Header.Get("X-Fallback") != "yes" || string(fbBody) != "fallback:payload-123" {
		t.Errorf("fallback resp header=%q body=%q", fbResp.Header.Get("X-Fallback"), fbBody)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/echo" || gotQuery != "k=v" || gotHeader != "secret-val" || gotBody != "payload-123" {
		t.Errorf("fallback saw method=%q path=%q query=%q header=%q body=%q", gotMethod, gotPath, gotQuery, gotHeader, gotBody)
	}
	if n := fs.count(); n != 0 {
		t.Errorf("fallback request spawned %d backends, want 0", n)
	}

	// 3. DialNode routes *.tunn through the pooled spawn seam.
	c, err := h.DialNode(context.Background(), "laptop", backendPort)
	if err != nil {
		t.Fatalf("DialNode: %v", err)
	}
	_ = c.Close()
	if n := fs.count(); n != 1 {
		t.Errorf("spawns = %d, want 1", n)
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

	addr, h, fs, _ := mountHandler(t, fakeOpts{}, fallback)
	c, err := h.DialNode(context.Background(), "laptop", backendPort)
	if err != nil {
		t.Fatalf("DialNode: %v", err)
	}
	_ = c.Close()

	first := fs.first()
	if first == nil {
		t.Fatal("expected a spawned backend")
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Handler.Close: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool { return first.Killed() })

	// The caller's listener is still up and serving the fallback.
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
func tcpLoopbackPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback pair: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srvCh := make(chan net.Conn, 1)
	errCh := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			errCh <- err
			return
		}
		srvCh <- c
	}()

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial loopback pair: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	select {
	case srv := <-srvCh:
		t.Cleanup(func() { _ = srv.Close() })
		return client, srv
	case err := <-errCh:
		t.Fatalf("accept loopback pair: %v", err)
		return nil, nil
	}
}

func backendActive(b *nodeBackend) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.active
}

func TestPoolConnHalfCloseAndBoundedSplice(t *testing.T) {
	t.Parallel()

	t.Run("half_close_forwards_eof_without_hard_close", func(t *testing.T) {
		t.Parallel()
		deadline := time.Now().Add(5 * time.Second)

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
			_ = c.SetDeadline(deadline)
			// Read until EOF (requires poolConn.CloseWrite to send a TCP FIN),
			// then reply on the same conn (requires poolConn NOT to hard-close).
			data, err := io.ReadAll(c)
			if err != nil {
				peerErr <- err
				return
			}
			_, err = c.Write([]byte("echo:" + string(data)))
			peerErr <- err
		}()
		targetPort := targetLn.Addr().(*net.TCPAddr).Port

		s, _ := newTestServer(t, fakeOpts{}, time.Minute)
		remote, err := s.handler.pool.dial(context.Background(), "laptop", targetPort)
		if err != nil {
			t.Fatalf("pool.dial: %v", err)
		}
		pc, ok := remote.(*poolConn)
		if !ok {
			t.Fatalf("pool.dial returned %T, want *poolConn", remote)
		}
		t.Cleanup(func() { _ = remote.Close() })
		if got := backendActive(pc.backend); got != 1 {
			t.Fatalf("backend active after dial = %d, want 1", got)
		}

		clientConn, proxyClient := tcpLoopbackPair(t)
		_ = clientConn.SetDeadline(deadline)
		_ = proxyClient.SetDeadline(deadline)

		spliceDone := make(chan struct{})
		go func() {
			defer close(spliceDone)
			httprewrite.Splice(proxyClient, nil, remote, 5*time.Second)
		}()

		if _, err := io.WriteString(clientConn, "ping"); err != nil {
			t.Fatalf("client write: %v", err)
		}
		if err := clientConn.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatalf("client CloseWrite: %v", err)
		}

		got, err := io.ReadAll(clientConn)
		if err != nil {
			t.Fatalf("client ReadAll: %v", err)
		}
		if string(got) != "echo:ping" {
			t.Fatalf("client received %q, want %q", string(got), "echo:ping")
		}
		if err := <-peerErr; err != nil {
			t.Fatalf("peer error: %v", err)
		}
		<-spliceDone
		if got := backendActive(pc.backend); got != 0 {
			t.Fatalf("backend active after splice = %d, want 0", got)
		}
	})

	t.Run("backend_closes_first_bounds_splice_and_releases_slot", func(t *testing.T) {
		t.Parallel()

		targetLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen target: %v", err)
		}
		t.Cleanup(func() { _ = targetLn.Close() })
		go func() {
			c, err := targetLn.Accept()
			if err == nil {
				_ = c.Close()
			}
		}()
		targetPort := targetLn.Addr().(*net.TCPAddr).Port

		s, _ := newTestServer(t, fakeOpts{}, time.Minute)
		remote, err := s.handler.pool.dial(context.Background(), "laptop", targetPort)
		if err != nil {
			t.Fatalf("pool.dial: %v", err)
		}
		pc, ok := remote.(*poolConn)
		if !ok {
			t.Fatalf("pool.dial returned %T, want *poolConn", remote)
		}
		t.Cleanup(func() { _ = remote.Close() })
		if got := backendActive(pc.backend); got != 1 {
			t.Fatalf("backend active after dial = %d, want 1", got)
		}

		// Client stays open and never writes or half-closes.
		clientConn, proxyClient := tcpLoopbackPair(t)

		const grace = 100 * time.Millisecond
		spliceDone := make(chan struct{})
		go func() {
			defer close(spliceDone)
			httprewrite.Splice(proxyClient, nil, remote, grace)
		}()

		select {
		case <-spliceDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Splice hung after backend closed first while client stayed open")
		}

		if got := backendActive(pc.backend); got != 0 {
			t.Fatalf("backend active after bounded splice = %d, want 0", got)
		}

		// Client should observe EOF from proxyClient's half-close.
		_ = clientConn.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 1)
		if n, err := clientConn.Read(buf); n != 0 || err != io.EOF {
			t.Fatalf("client Read after backend close = (%d, %v), want (0, io.EOF)", n, err)
		}
	})
}

// TestPoolCloseWhileSpawnInFlightKillsProcess reproduces pool.close() racing
// with an in-flight pool.start() spawn: the late-returning process must be
// killed and reaped rather than leaked or installed into the closed pool.
func TestPoolCloseWhileSpawnInFlightKillsProcess(t *testing.T) {
	t.Parallel()
	spawnStarted := make(chan struct{})
	releaseSpawn := make(chan struct{})
	var (
		procMu sync.Mutex
		proc   *fakeProcess
	)
	p := newPool(time.Minute, func(node string, socksPort int) (process, error) {
		close(spawnStarted)
		<-releaseSpawn
		fp := &fakeProcess{exit: make(chan struct{})}
		procMu.Lock()
		proc = fp
		procMu.Unlock()
		return fp, nil
	}, func(string, ...any) {})

	acqErr := make(chan error, 1)
	go func() {
		_, err := p.acquire(context.Background(), "gpu")
		acqErr <- err
	}()

	select {
	case <-spawnStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for spawn to start")
	}

	p.close()
	close(releaseSpawn)

	select {
	case err := <-acqErr:
		if err == nil {
			t.Fatal("acquire succeeded on closing pool, want error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("acquire hung after pool.close() while spawn was in-flight")
	}

	procMu.Lock()
	fp := proc
	procMu.Unlock()
	if fp == nil {
		t.Fatal("expected fakeProcess to be created")
	}
	if !fp.Killed() {
		t.Fatal("late-spawned process was not killed after pool.close()")
	}
}

// TestSocks5HandshakeTimeoutNotExtendedByLongerCtx verifies that a caller
// context deadline longer than socks5HandshakeTimeout does not extend the
// SOCKS5 handshake deadline, so a wedged backend times out promptly and
// pool.dial evicts and retries on a fresh spawn.
func TestSocks5HandshakeTimeoutNotExtendedByLongerCtx(t *testing.T) {
	prevTimeout := socks5HandshakeTimeout
	socks5HandshakeTimeout = 120 * time.Millisecond
	t.Cleanup(func() { socks5HandshakeTimeout = prevTimeout })

	t.Run("socks5Dial_caps_at_handshake_timeout", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		stop := make(chan struct{})
		t.Cleanup(func() {
			close(stop)
			_ = ln.Close()
		})
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					<-stop
				}(c)
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		start := time.Now()
		conn, err := socks5Dial(ctx, ln.Addr().String(), "localhost", 8080)
		elapsed := time.Since(start)
		if conn != nil {
			_ = conn.Close()
			t.Fatal("socks5Dial unexpectedly succeeded against hanging proxy")
		}
		if err == nil {
			t.Fatal("socks5Dial returned nil error, want timeout")
		}
		if ctx.Err() != nil {
			t.Fatalf("caller ctx expired (%v); socks5Dial should time out before caller deadline", ctx.Err())
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("socks5Dial err = %v, want os.ErrDeadlineExceeded", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("socks5Dial took %v, want ~%v", elapsed, socks5HandshakeTimeout)
		}

		// A shorter caller deadline still tightens the handshake timeout.
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer shortCancel()
		shortStart := time.Now()
		if _, err := socks5Dial(shortCtx, ln.Addr().String(), "localhost", 8080); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("short ctx socks5Dial err = %v, want context.DeadlineExceeded", err)
		}
		if d := time.Since(shortStart); d > socks5HandshakeTimeout+500*time.Millisecond {
			t.Fatalf("short ctx socks5Dial took %v, want ~25ms", d)
		}
	})

	t.Run("pool_dial_evicts_wedged_backend_and_retries", func(t *testing.T) {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}))
		defer backend.Close()
		port := portOf(t, backend.URL)

		s, sp := newTestServer(t, fakeOpts{hangFirst: true}, time.Minute)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		start := time.Now()
		conn, err := s.handler.pool.dial(ctx, "laptop", port)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("pool.dial failed instead of evicting and retrying: %v", err)
		}
		_ = conn.Close()
		if elapsed > 2*time.Second {
			t.Fatalf("pool.dial took %v, want eviction after ~%v", elapsed, socks5HandshakeTimeout)
		}
		if n := sp.count(); n != 2 {
			t.Fatalf("spawns = %d, want 2 (wedged backend evicted, retried once)", n)
		}
		waitFor(t, 5*time.Second, func() bool { return sp.first().Killed() })
	})
}

func TestPoolStartRetriesAddrInUse(t *testing.T) {
	t.Parallel()

	// Create a real OS bind collision error (EADDRINUSE / WSAEADDRINUSE) so the
	// test exercises typed syscall matching as well as string matching.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen occupied: %v", err)
	}
	t.Cleanup(func() { _ = occupied.Close() })
	_, bindErr := net.Listen("tcp", occupied.Addr().String())
	if bindErr == nil {
		t.Fatal("expected second listen on occupied port to fail")
	}

	t.Run("isAddrInUse_matching", func(t *testing.T) {
		t.Parallel()
		if !isAddrInUse(bindErr, "") {
			t.Errorf("isAddrInUse(%v, %q) = false, want true", bindErr, "")
		}
		if !isAddrInUse(nil, "bind [127.0.0.1]:33777: Address already in use\r\n") {
			t.Error("isAddrInUse(nil, unix ssh stderr) = false, want true")
		}
		if !isAddrInUse(nil, "bind: Only one usage of each socket address (protocol/network address/port) is normally permitted.") {
			t.Error("isAddrInUse(nil, windows stderr) = false, want true")
		}
		if isAddrInUse(errors.New("permission denied"), "Host key verification failed.") {
			t.Error("isAddrInUse matched unrelated error")
		}
		if isAddrInUse(nil, "") {
			t.Errorf("isAddrInUse(nil, %q) = true, want false", "")
		}
	})

	t.Run("direct_spawn_error", func(t *testing.T) {
		t.Parallel()
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}))
		defer backend.Close()
		backendPort := portOf(t, backend.URL)

		fs := &fakeSpawner{}
		var (
			mu       sync.Mutex
			attempts int
		)
		h, err := NewHandler(Config{
			Addr:        "127.0.0.1:0",
			IdleTimeout: time.Minute,
			spawn: func(node string, socksPort int) (process, error) {
				mu.Lock()
				attempts++
				n := attempts
				mu.Unlock()
				if n == 1 {
					return nil, bindErr
				}
				return fs.spawn(node, socksPort)
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		t.Cleanup(func() { _ = h.Close() })

		c, err := h.DialNode(context.Background(), "laptop", backendPort)
		if err != nil {
			t.Fatalf("DialNode failed after transient spawn EADDRINUSE: %v", err)
		}
		_ = c.Close()

		mu.Lock()
		gotAttempts := attempts
		mu.Unlock()
		if gotAttempts < 2 {
			t.Errorf("spawn attempts = %d, want >= 2", gotAttempts)
		}
		if got := fs.count(); got != 1 {
			t.Errorf("fakeSpawner successful spawns = %d, want 1", got)
		}
	})

	t.Run("early_exit_stderr_addr_in_use", func(t *testing.T) {
		t.Parallel()
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}))
		defer backend.Close()
		backendPort := portOf(t, backend.URL)

		fs := &fakeSpawner{}
		var (
			mu       sync.Mutex
			attempts int
		)
		h, err := NewHandler(Config{
			Addr:        "127.0.0.1:0",
			IdleTimeout: time.Minute,
			spawn: func(node string, socksPort int) (process, error) {
				mu.Lock()
				attempts++
				n := attempts
				mu.Unlock()
				if n == 1 {
					fp := &fakeProcess{
						stderr: "bind: address already in use\r\n",
						exit:   make(chan struct{}),
					}
					fp.exitNow(errors.New("exit status 255"), false)
					return fp, nil
				}
				return fs.spawn(node, socksPort)
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		t.Cleanup(func() { _ = h.Close() })

		c, err := h.DialNode(context.Background(), "laptop", backendPort)
		if err != nil {
			t.Fatalf("DialNode failed after early-exit stderr EADDRINUSE: %v", err)
		}
		_ = c.Close()

		mu.Lock()
		gotAttempts := attempts
		mu.Unlock()
		if gotAttempts < 2 {
			t.Errorf("spawn attempts = %d, want >= 2", gotAttempts)
		}
		if got := fs.count(); got != 1 {
			t.Errorf("fakeSpawner successful spawns = %d, want 1", got)
		}
	})

	t.Run("exhausts_max_retries", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			attempts int
		)
		h, err := NewHandler(Config{
			Addr:        "127.0.0.1:0",
			IdleTimeout: time.Minute,
			spawn: func(node string, socksPort int) (process, error) {
				mu.Lock()
				attempts++
				mu.Unlock()
				return nil, bindErr
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		t.Cleanup(func() { _ = h.Close() })

		c, err := h.DialNode(context.Background(), "laptop", 8080)
		if c != nil {
			_ = c.Close()
		}
		if err == nil {
			t.Fatal("DialNode succeeded when every bind collided, want error")
		}
		mu.Lock()
		gotAttempts := attempts
		mu.Unlock()
		if gotAttempts != maxBindRetries {
			t.Errorf("spawn attempts = %d, want %d", gotAttempts, maxBindRetries)
		}
	})

	t.Run("aborts_retry_when_pool_closing", func(t *testing.T) {
		t.Parallel()
		spawnEntered := make(chan struct{})
		releaseSpawn := make(chan struct{})
		var (
			mu       sync.Mutex
			attempts int
		)
		h, err := NewHandler(Config{
			Addr:        "127.0.0.1:0",
			IdleTimeout: time.Minute,
			spawn: func(node string, socksPort int) (process, error) {
				mu.Lock()
				attempts++
				n := attempts
				mu.Unlock()
				if n == 1 {
					close(spawnEntered)
					<-releaseSpawn
				}
				return nil, bindErr
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		t.Cleanup(func() { _ = h.Close() })

		dialErr := make(chan error, 1)
		go func() {
			c, err := h.DialNode(context.Background(), "laptop", 8080)
			if c != nil {
				_ = c.Close()
			}
			dialErr <- err
		}()

		select {
		case <-spawnEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first spawn attempt")
		}

		_ = h.Close()
		close(releaseSpawn)

		select {
		case err := <-dialErr:
			if err == nil {
				t.Fatal("DialNode succeeded on closing pool, want error")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DialNode hung while aborting bind retry on closing pool")
		}

		mu.Lock()
		gotAttempts := attempts
		mu.Unlock()
		if gotAttempts != 1 {
			t.Errorf("spawn attempts = %d, want 1 (must not retry after pool close)", gotAttempts)
		}
	})
}

// TestNetmonClosedWatchChannelExitsCleanly verifies that closing the netmon
// watch channel causes startNetWatch to return cleanly without busy-spinning or
// spuriously evicting idle backends.
func TestNetmonClosedWatchChannelExitsCleanly(t *testing.T) {
	prev := subscribeNetmon
	t.Cleanup(func() { subscribeNetmon = prev })

	synctest.Test(t, func(t *testing.T) {
		ch := make(chan netmon.Change)
		subscribeNetmon = func(context.Context) (<-chan netmon.Change, func()) {
			return ch, func() {}
		}

		fp := &fakeProcess{exit: make(chan struct{})}
		ready := make(chan struct{})
		close(ready)
		b := &nodeBackend{
			node:     "laptop",
			proc:     fp,
			ready:    ready,
			lastUsed: time.Now(),
		}
		p := &pool{
			idle:  time.Minute,
			nodes: map[string]*nodeBackend{"laptop": b},
			stop:  make(chan struct{}),
			logf:  func(string, ...any) {},
		}
		p.startNetWatch()
		synctest.Wait()

		close(ch)
		synctest.Wait()

		if fp.Killed() {
			t.Fatal("closing watch channel evicted idle backend; want clean exit")
		}
		p.mu.Lock()
		_, ok := p.nodes["laptop"]
		p.mu.Unlock()
		if !ok {
			t.Fatal("idle backend removed from pool when watch channel closed")
		}
		// Leaving p.stop open proves startNetWatch exited on closed ch:
		// synctest.Test fails if any bubble goroutine is still running on return.
	})
}

// TestHandlerLogfConcurrentSafe verifies that concurrent log writes through
// Handler.logf serialize safely onto a non-thread-safe Config.Log writer.
func TestHandlerLogfConcurrentSafe(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	h, err := NewHandler(Config{
		Addr:  "127.0.0.1:0",
		Log:   &buf,
		spawn: (&fakeSpawner{}).spawn,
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

type probeStderrProcess struct {
	mu       sync.Mutex
	stderr   string
	onStderr func()
}

func (p *probeStderrProcess) Wait() error { return nil }
func (p *probeStderrProcess) Kill() error { return nil }
func (p *probeStderrProcess) Stderr() string {
	if p.onStderr != nil {
		p.onStderr()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stderr
}

// TestStderrSnapshotReturnsLivePostStartupStderr verifies that stderrSnapshot
// reads live post-startup proc.Stderr() without holding b.mu, falls back to
// startup b.stderr when live stderr is empty, and propagates post-startup
// stderr through DialNode and FormatDialError.
func TestStderrSnapshotReturnsLivePostStartupStderr(t *testing.T) {
	t.Parallel()

	t.Run("live_stderr_without_holding_backend_lock", func(t *testing.T) {
		t.Parallel()
		var b *nodeBackend
		proc := &probeStderrProcess{
			stderr: "post-startup ssh warning",
			onStderr: func() {
				if !b.mu.TryLock() {
					t.Error("b.mu was held while calling proc.Stderr()")
					return
				}
				b.mu.Unlock()
			},
		}
		b = &nodeBackend{proc: proc, stderr: "startup stderr"}
		if got := b.stderrSnapshot(); got != "post-startup ssh warning" {
			t.Fatalf("stderrSnapshot() = %q, want %q", got, "post-startup ssh warning")
		}

		// Falls back to startup stderr when live proc.Stderr() is empty.
		proc.mu.Lock()
		proc.stderr = ""
		proc.mu.Unlock()
		if got := b.stderrSnapshot(); got != "startup stderr" {
			t.Fatalf("stderrSnapshot() fallback = %q, want %q", got, "startup stderr")
		}

		// Falls back to startup stderr when proc is nil.
		b.mu.Lock()
		b.proc = nil
		b.mu.Unlock()
		if got := b.stderrSnapshot(); got != "startup stderr" {
			t.Fatalf("stderrSnapshot() nil proc = %q, want %q", got, "startup stderr")
		}
	})

	t.Run("propagates_post_startup_stderr_on_dial_failure", func(t *testing.T) {
		t.Parallel()
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}))
		defer backend.Close()
		backendPort := portOf(t, backend.URL)
		closedPort := testport.FreeTCPPort(t)

		fs := &fakeSpawner{}
		h, err := NewHandler(Config{
			Addr:        "127.0.0.1:0",
			IdleTimeout: time.Minute,
			spawn:       fs.spawn,
		}, nil)
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		t.Cleanup(func() { _ = h.Close() })

		// Start the backend with empty startup stderr.
		c, err := h.DialNode(context.Background(), "laptop", backendPort)
		if err != nil {
			t.Fatalf("initial DialNode: %v", err)
		}
		_ = c.Close()

		// Append post-startup stderr on the running ssh child.
		const liveMsg = "channel 3: open failed: administratively prohibited: open failed\n"
		fp := fs.first()
		fp.mu.Lock()
		fp.stderr = liveMsg
		fp.mu.Unlock()

		// Next dial fails with SOCKS5 connection refused (non-retryable) and
		// should surface the live post-startup stderr in DialError and 502 HTML.
		c2, err := h.DialNode(context.Background(), "laptop", closedPort)
		if c2 != nil {
			_ = c2.Close()
		}
		if err == nil {
			t.Fatal("DialNode to closed port succeeded, want error")
		}
		var de *DialError
		if !errors.As(err, &de) {
			t.Fatalf("err = %T (%v), want *DialError", err, err)
		}
		if !strings.Contains(de.Stderr, "channel 3: open failed") {
			t.Fatalf("DialError.Stderr = %q, want substring %q", de.Stderr, "channel 3: open failed")
		}
		_, _, body := h.FormatDialError("laptop", closedPort, err)
		if !strings.Contains(body, "channel 3: open failed") {
			t.Fatalf("502 page missing post-startup stderr; body = %s", body)
		}
	})
}
