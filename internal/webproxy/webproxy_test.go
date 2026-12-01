package webproxy

import (
	"bufio"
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
)

// --- fake backend seam ------------------------------------------------------

type fakeOpts struct {
	delay      time.Duration // sleep before binding, widening the cold-start race
	stderr     string        // stderr reported by an immediately-exiting child
	dieEarly   bool          // exit without ever opening the SOCKS listener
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
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSocksConn(c)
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
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(target, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, target); done <- struct{}{} }()
	<-done
}

// --- harness ----------------------------------------------------------------

func newTestServer(t *testing.T, opts fakeOpts, idle time.Duration) (*Server, *fakeSpawner) {
	t.Helper()
	fs := &fakeSpawner{opts: opts}
	s, err := Start(Config{
		Addr:        "127.0.0.1:0",
		Relay:       "tunn.sh",
		IdleTimeout: idle,
		spawn:       fs.spawn,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, fs
}

func proxyClient(s *Server) *http.Client {
	u, _ := url.Parse("http://" + s.Addr())
	return &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(u)},
		Timeout:   5 * time.Second,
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
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", d)
}

func (s *Server) poolNodeCount() int {
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	return len(s.pool.nodes)
}

func rawStatusLine(t *testing.T, s *Server, request string) string {
	t.Helper()
	c, err := net.Dial("tcp", s.Addr())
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
	if !strings.Contains(got, `shExpMatch(host, "*.tunn")`) {
		t.Errorf("PAC missing shExpMatch match: %s", got)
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
	s, fs := newTestServer(t, fakeOpts{}, time.Minute)
	client := proxyClient(s)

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
		line := rawStatusLine(t, s, fmt.Sprintf("CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n\r\n", host, host))
		if !strings.Contains(line, "403") {
			t.Errorf("CONNECT %s status = %q, want 403", host, strings.TrimSpace(line))
		}
	}
	if n := fs.count(); n != 0 {
		t.Errorf("forbidden targets spawned %d backends, want 0", n)
	}
}

func TestPlainHTTPThroughProxy(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello from %s path=%s", r.Host, r.URL.Path)
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	s, fs := newTestServer(t, fakeOpts{}, time.Minute)
	resp, err := proxyClient(s).Get(fmt.Sprintf("http://laptop.tunn:%d/deep/path?q=1", port))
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
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	s, fs := newTestServer(t, fakeOpts{delay: 150 * time.Millisecond}, time.Minute)
	client := proxyClient(s)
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
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	s, fs := newTestServer(t, fakeOpts{}, 80*time.Millisecond)
	client := proxyClient(s)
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
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer backend.Close()
	port := portOf(t, backend.URL)

	s, fs := newTestServer(t, fakeOpts{}, time.Minute)
	client := proxyClient(s)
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
	s, _ := newTestServer(t, fakeOpts{dieEarly: true, stderr: "Host key verification failed.\r\n"}, time.Minute)
	resp, err := proxyClient(s).Get("http://laptop.tunn:9000/")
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
	if !strings.Contains(got, "ssh tunn.sh+laptop") {
		t.Errorf("page missing trust instruction: %s", got)
	}
}

func TestBadGatewayNodeUnreachable(t *testing.T) {
	s, _ := newTestServer(t, fakeOpts{dieEarly: true, stderr: "ssh: connect to host tunn.sh port 22: Connection timed out\r\n"}, time.Minute)
	resp, err := proxyClient(s).Get("http://laptop.tunn:9000/")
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
	// Reserve and release a loopback port so nothing is listening on it.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closedPort := l.Addr().(*net.TCPAddr).Port
	l.Close()

	s, _ := newTestServer(t, fakeOpts{}, time.Minute)
	resp, err := proxyClient(s).Get(fmt.Sprintf("http://laptop.tunn:%d/", closedPort))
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
}

func TestParseTarget(t *testing.T) {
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
