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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/netmon"
)

// --- fake backend seam ------------------------------------------------------

type fakeOpts struct {
	delay      time.Duration // sleep before binding, widening the cold-start race
	stderr     string        // stderr reported by an immediately-exiting child
	dieEarly   bool          // exit without ever opening the SOCKS listener
	closeFirst bool          // accept and immediately close connections on the first child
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
	f.spawns++
	n := f.spawns
	opts := f.opts
	f.mu.Unlock()

	if opts.spawnError != nil {
		return nil, opts.spawnError
	}
	if opts.delay > 0 {
		time.Sleep(opts.delay)
	}
	p := &fakeProcess{stderr: opts.stderr, exit: make(chan struct{})}
	if opts.dieEarly {
		p.exitNow(errors.New("exit status 255"), false)
		f.add(p)
		return p, nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort)))
	if err != nil {
		return nil, err
	}
	p.ln = ln
	handler := serveSocksConn
	if opts.closeFirst && n == 1 {
		handler = func(c net.Conn) { _ = c.Close() }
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
	f.add(p)
	return p, nil
}

func (f *fakeSpawner) add(p *fakeProcess) {
	f.mu.Lock()
	f.procs = append(f.procs, p)
	f.mu.Unlock()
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

func newTestServer(t *testing.T, opts fakeOpts, idle time.Duration) (*Server, *fakeSpawner) {
	t.Helper()
	fs := &fakeSpawner{opts: opts}
	s, err := Start(Config{
		Addr:        "127.0.0.1:0",
		IdleTimeout: idle,
		spawn:       fs.spawn,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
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

func (s *Server) poolNodeCount() int {
	s.handler.pool.mu.Lock()
	defer s.handler.pool.mu.Unlock()
	return len(s.handler.pool.nodes)
}

func rawStatusLine(t *testing.T, addr, request string) string {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, request); err != nil {
		t.Fatalf("write request: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	return line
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

func TestForbiddenTargets(t *testing.T) {
	t.Parallel()
	s, fs := newTestServer(t, fakeOpts{}, time.Minute)
	client := proxyClient(s.Addr())

	for _, host := range []string{"example.com", "a.b.tunn", ".tunn", "1.2.3.4.tunn"} {
		resp, err := client.Get("http://" + host + ":8080/")
		if err != nil {
			t.Fatalf("GET %s: %v", host, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("HTTP %s status = %d, want 403", host, resp.StatusCode)
		}
	}
	for _, host := range []string{"example.com", "a.b.tunn", ".tunn"} {
		line := rawStatusLine(t, s.Addr(), fmt.Sprintf("CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n\r\n", host, host))
		if !strings.Contains(line, "403") {
			t.Errorf("CONNECT %s status = %q, want 403", host, strings.TrimSpace(line))
		}
	}
	if n := fs.count(); n != 0 {
		t.Errorf("forbidden targets spawned %d backends, want 0", n)
	}
}

func TestPlainHTTPThroughProxy(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello from %s path=%s", r.Host, r.URL.Path)
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	s, fs := newTestServer(t, fakeOpts{}, time.Minute)
	resp, err := proxyClient(s.Addr()).Get(fmt.Sprintf("http://laptop.tunn:%d/deep/path?q=1", port))
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	want := fmt.Sprintf("hello from laptop.tunn:%d path=/deep/path", port)
	if string(body) != want {
		t.Errorf("body = %q, want %q", body, want)
	}
	if n := fs.count(); n != 1 {
		t.Errorf("spawns = %d, want 1", n)
	}
}

func TestWebSocketUpgrade(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "missing upgrade", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		c, brw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = brw.Flush()
		line, err := brw.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = io.WriteString(c, "echo:"+line)
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	s, _ := newTestServer(t, fakeOpts{}, time.Minute)
	c, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET http://laptop.tunn:%d/ws HTTP/1.1\r\nHost: laptop.tunn:%d\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", port, port)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(c)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(status, "101") {
		t.Fatalf("status = %q, want 101 Switching Protocols", strings.TrimSpace(status))
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" {
			break
		}
	}
	if _, err := io.WriteString(c, "ping\n"); err != nil {
		t.Fatalf("write frame: %v", err)
	}
	got, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if got != "echo:ping\n" {
		t.Errorf("echo = %q, want %q", got, "echo:ping\n")
	}
}

func TestConnectTunnel(t *testing.T) {
	t.Parallel()
	echo := startEcho(t)
	port := portOf(t, "http://"+echo)

	s, _ := newTestServer(t, fakeOpts{}, time.Minute)
	c, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	fmt.Fprintf(c, "CONNECT laptop.tunn:%d HTTP/1.1\r\nHost: laptop.tunn:%d\r\n\r\n", port, port)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(c)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(status, "200") {
		t.Fatalf("status = %q, want 200 Connection Established", strings.TrimSpace(status))
	}
	if _, err := br.ReadString('\n'); err != nil { // trailing blank line
		t.Fatalf("read blank line: %v", err)
	}
	if _, err := io.WriteString(c, "opaque bytes\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got != "opaque bytes\n" {
		t.Errorf("echo = %q, want %q", got, "opaque bytes\n")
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
	// Reserve and release a loopback port so nothing is listening on it.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closedPort := l.Addr().(*net.TCPAddr).Port
	l.Close()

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

func TestParseTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		hostport string
		defPort  int
		wantOK   bool
		wantNode string
		wantPort int
	}{
		{"laptop.tunn:8080", 80, true, "laptop", 8080},
		{"Laptop.TUNN.", 80, true, "laptop", 80},
		{"laptop.tunn", 443, true, "laptop", 443},
		{"example.com:80", 80, false, "", 0},
		{".tunn:80", 80, false, "", 0},
		{"a.b.tunn:80", 80, false, "", 0},
		{"-f.tunn:80", 80, false, "", 0},
		{"-oProxyCommand=id.tunn:443", 443, false, "", 0},
		{"foo@bar.tunn:80", 80, false, "", 0},
		{"node+gpu.tunn:80", 80, false, "", 0},
		{"laptop.tunn:0", 80, false, "", 0},
		{"laptop.tunn:99999", 80, false, "", 0},
	}
	for _, tc := range cases {
		got, ok := parseTarget(tc.hostport, tc.defPort)
		if ok != tc.wantOK {
			t.Errorf("parseTarget(%q) ok = %v, want %v", tc.hostport, ok, tc.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if got.node != tc.wantNode || got.port != tc.wantPort {
			t.Errorf("parseTarget(%q) = %+v, want node=%q port=%d", tc.hostport, got, tc.wantNode, tc.wantPort)
		}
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

func backendOf(s *Server, node string) *nodeBackend {
	s.handler.pool.mu.Lock()
	defer s.handler.pool.mu.Unlock()
	return s.handler.pool.nodes[node]
}

func backendProc(s *Server, node string) *fakeProcess {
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

	addr, _, fs, _ := mountHandler(t, fakeOpts{}, fallback)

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

	// 2. Non-proxy origin-form request reaches fallback with body & headers intact.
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

	// 3. Non-*.tunn absolute-URI proxy request still answers 403 (not routed to fallback).
	pclient := proxyClient(addr)
	forbResp, err := pclient.Get("http://example.com:8080/v1/echo")
	if err != nil {
		t.Fatalf("GET example.com: %v", err)
	}
	forbResp.Body.Close()
	if forbResp.StatusCode != http.StatusForbidden {
		t.Errorf("non-.tunn proxy status = %d, want 403", forbResp.StatusCode)
	}

	// 4. *.tunn proxy request is forwarded through the spawn seam.
	proxResp, err := pclient.Get(fmt.Sprintf("http://laptop.tunn:%d/hello", backendPort))
	if err != nil {
		t.Fatalf("GET *.tunn: %v", err)
	}
	proxBody, _ := io.ReadAll(proxResp.Body)
	proxResp.Body.Close()
	if proxResp.StatusCode != http.StatusOK {
		t.Fatalf("*.tunn status = %d, want 200", proxResp.StatusCode)
	}
	want := fmt.Sprintf("proxied:laptop.tunn:%d/hello", backendPort)
	if string(proxBody) != want {
		t.Errorf("*.tunn body = %q, want %q", proxBody, want)
	}
	if n := fs.count(); n != 1 {
		t.Errorf("spawns = %d, want 1", n)
	}
}

func TestHandlerSetEnabledToggle(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "upstream-ok")
	}))
	defer backend.Close()
	backendPort := portOf(t, backend.URL)

	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ui-ok")
	})

	addr, h, fs, _ := mountHandler(t, fakeOpts{}, fallback)
	if !h.Enabled() {
		t.Fatal("fresh Handler.Enabled() = false, want true")
	}

	pclient := proxyClient(addr)
	targetURL := fmt.Sprintf("http://laptop.tunn:%d/", backendPort)

	// Warm up one pooled child.
	resp, err := pclient.Get(targetURL)
	if err != nil {
		t.Fatalf("initial GET: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial status = %d, want 200", resp.StatusCode)
	}
	first := fs.first()
	if first == nil {
		t.Fatal("expected a spawned backend")
	}

	// Disable forwarding: idle child is evicted/killed, proxy requests get 403,
	// no new child is spawned, and PAC + fallback stay reachable.
	h.SetEnabled(false)
	if h.Enabled() {
		t.Fatal("Enabled() = true after SetEnabled(false)")
	}
	waitFor(t, 5*time.Second, func() bool { return first.Killed() })

	disResp, err := pclient.Get(targetURL)
	if err != nil {
		t.Fatalf("disabled HTTP GET: %v", err)
	}
	disResp.Body.Close()
	if disResp.StatusCode != http.StatusForbidden {
		t.Errorf("disabled HTTP status = %d, want 403", disResp.StatusCode)
	}
	connLine := rawStatusLine(t, addr, fmt.Sprintf("CONNECT laptop.tunn:%d HTTP/1.1\r\nHost: laptop.tunn:%d\r\n\r\n", backendPort, backendPort))
	if !strings.Contains(connLine, "403") {
		t.Errorf("disabled CONNECT status = %q, want 403", strings.TrimSpace(connLine))
	}
	if n := fs.count(); n != 1 {
		t.Errorf("disabled requests spawned %d total backends, want 1", n)
	}

	// PACPath still answers 200.
	pacResp, err := http.Get("http://" + addr + PACPath)
	if err != nil {
		t.Fatalf("GET PAC while disabled: %v", err)
	}
	pacResp.Body.Close()
	if pacResp.StatusCode != http.StatusOK {
		t.Errorf("PAC status while disabled = %d, want 200", pacResp.StatusCode)
	}

	// Fallback still answers 200.
	uiResp, err := http.Get("http://" + addr + "/v1/status")
	if err != nil {
		t.Fatalf("GET fallback while disabled: %v", err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK || string(uiBody) != "ui-ok" {
		t.Errorf("fallback while disabled: status=%d body=%q, want 200 ui-ok", uiResp.StatusCode, uiBody)
	}

	// Re-enable forwarding on the same handler.
	h.SetEnabled(true)
	if !h.Enabled() {
		t.Fatal("Enabled() = false after SetEnabled(true)")
	}
	reResp, err := pclient.Get(targetURL)
	if err != nil {
		t.Fatalf("re-enabled GET: %v", err)
	}
	reBody, _ := io.ReadAll(reResp.Body)
	reResp.Body.Close()
	if reResp.StatusCode != http.StatusOK || string(reBody) != "upstream-ok" {
		t.Fatalf("re-enabled resp: status=%d body=%q, want 200 upstream-ok", reResp.StatusCode, reBody)
	}
	if n := fs.count(); n != 2 {
		t.Errorf("spawns after re-enable = %d, want 2", n)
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

	resp, err := proxyClient(addr).Get(fmt.Sprintf("http://laptop.tunn:%d/", backendPort))
	if err != nil {
		t.Fatalf("GET *.tunn: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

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
			httprewrite.Splice(proxyClient, nil, remote, hijackHalfCloseGrace)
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

// TestHandleHTTPCancelStalledUpstreamDropsActive verifies that cancelling
// r.Context() while an upstream HTTP server is stalled unblocks handleHTTP
// promptly and releases the backend's active reference count back to 0.
func TestHandleHTTPCancelStalledUpstreamDropsActive(t *testing.T) {
	reqArrived := make(chan struct{}, 1)
	releaseUpstream := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case reqArrived <- struct{}{}:
		default:
		}
		<-releaseUpstream
	}))
	defer upstream.Close()
	defer close(releaseUpstream)
	_, portStr, err := net.SplitHostPort(upstream.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	sp := &fakeSpawner{}
	h, err := NewHandler(Config{Addr: "127.0.0.1:0", spawn: sp.spawn}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "http://gpu.tunn:"+portStr+"/stall", nil).WithContext(reqCtx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()

	select {
	case <-reqArrived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for request to reach stalled upstream")
	}

	h.pool.mu.Lock()
	b := h.pool.nodes["gpu"]
	h.pool.mu.Unlock()
	if b == nil {
		t.Fatal("expected pooled backend for node gpu")
	}
	if got := backendActive(b); got != 1 {
		t.Fatalf("backend active while stalled = %d, want 1", got)
	}

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handleHTTP hung after r.Context() cancellation")
	}

	if got := backendActive(b); got != 0 {
		t.Fatalf("backend active after cancel = %d, want 0", got)
	}
}

// TestHandleConnectPreservesPipelinedBytes verifies that bytes pipelined by a
// client immediately after the CONNECT request headers are forwarded through
// the tunnel rather than dropped by Hijack().
func TestHandleConnectPreservesPipelinedBytes(t *testing.T) {
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	_, portStr, err := net.SplitHostPort(echoLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	sp := &fakeSpawner{}
	srv, err := Start(Config{Addr: "127.0.0.1:0", spawn: sp.spawn})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	conn, err := net.DialTimeout("tcp", srv.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	// Send CONNECT request and pipelined payload in a single write so net/http's
	// buffered reader captures the payload before Hijack().
	raw := fmt.Sprintf("CONNECT gpu.tunn:%s HTTP/1.1\r\nHost: gpu.tunn:%s\r\n\r\npipelined-hello", portStr, portStr)
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(statusLine, "200") {
		t.Fatalf("status = %q, want 200", statusLine)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read header: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	got := make([]byte, len("pipelined-hello"))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatalf("read echoed pipelined bytes: %v", err)
	}
	if string(got) != "pipelined-hello" {
		t.Fatalf("echoed = %q, want %q", got, "pipelined-hello")
	}
}
