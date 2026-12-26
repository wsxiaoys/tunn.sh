package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
)

const testExposeDomain = "expose.example.com"

// startExposeE2EServer starts a full tunn.sh Server with both its SSH listener
// and edgehttp Web listener bound to ephemeral loopback ports.
func startExposeE2EServer(t *testing.T, cfg Config) (srv *Server, sshAddr, webAddr string) {
	t.Helper()
	if cfg.ExposeDomain == "" {
		cfg.ExposeDomain = testExposeDomain
	}
	if cfg.WebAddr == "" {
		cfg.WebAddr = "127.0.0.1:0"
	}
	if cfg.HostKeyPath == "" && len(cfg.HostKeyPEM) == 0 {
		cfg.HostKeyPath = filepath.Join(t.TempDir(), "host_ed25519")
	}
	if cfg.Public == "" {
		cfg.Public = "tunn.sh"
	}

	srv = newSSHTestServer(t, cfg)
	sshAddr = listenSSHTest(t, srv, false).Addr().String()

	webLn, err := net.Listen("tcp", cfg.WebAddr)
	if err != nil {
		t.Fatalf("listen web: %v", err)
	}
	webAddr = webLn.Addr().String()
	go func() { _ = srv.Web.Serve(webLn) }()
	t.Cleanup(func() {
		_ = webLn.Close()
		_ = srv.Web.Close()
	})
	return srv, sshAddr, webAddr
}

// startExposeSession opens an expose@ SSH session with flags (or waits for -N
// default activation when flags == nil and runSession == false) and waits until
// label is active on the server's Expose registry.
func openExposeTunnel(
	t *testing.T,
	srv *Server,
	sshAddr string,
	signer gossh.Signer,
	bindAddr string,
	sessionArgs string,
	handler http.Handler,
) (*gossh.Client, net.Listener) {
	t.Helper()
	c := dialSSHAs(t, sshAddr, "expose", signer)
	ln, err := c.Listen("tcp", bindAddr)
	if err != nil {
		t.Fatalf("ssh Listen(%q): %v", bindAddr, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	startForwardedHTTPServer(t, ln, handler)

	if sessionArgs != "" {
		sess, err := c.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		if err := sess.Start(sessionArgs); err != nil {
			t.Fatalf("sess.Start(%q): %v", sessionArgs, err)
		}
	}
	return c, ln
}

func waitForRouteActive(t *testing.T, srv *Server, label string) {
	t.Helper()
	waitForExposeCond(t, "expose route active: "+label, 3*time.Second, func() bool {
		_, ok := srv.Expose.LookupLocal(label)
		return ok
	})
}

func doExposeRequest(t *testing.T, client *http.Client, webAddr, host, method, path string, body io.Reader, headers map[string]string) (*http.Response, string) {
	t.Helper()
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequest(method, "http://"+webAddr+path, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Host = host
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s (Host: %s): %v", method, path, host, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, string(b)
}

type trackingListener struct {
	net.Listener
	active atomic.Int32
	peak   atomic.Int32
}

func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	cur := l.active.Add(1)
	for {
		p := l.peak.Load()
		if cur <= p || l.peak.CompareAndSwap(p, cur) {
			break
		}
	}
	return &trackingConn{Conn: c, l: l}, nil
}

type trackingConn struct {
	net.Conn
	l    *trackingListener
	once sync.Once
}

func (c *trackingConn) Close() error {
	c.once.Do(func() { c.l.active.Add(-1) })
	return c.Conn.Close()
}

// 1. Concurrent burst: 100 parallel HTTP requests over 48 Keep-Alive
// forwarded-tcpip channels complete with 0 errors.
func TestExposeE2EConcurrentBurst(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
	signer, key := mintSigner(t)
	room, err := srv.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	c := dialSSHAs(t, sshAddr, "expose", signer)
	rawLn, err := c.Listen("tcp", "127.0.0.1:80")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = rawLn.Close() })
	tln := &trackingListener{Listener: rawLn}
	startForwardedHTTPServer(t, tln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Millisecond)
		_, _ = fmt.Fprintf(w, "ok:%s", r.URL.Query().Get("i"))
	}))
	waitForRouteActive(t, srv, room.ID)

	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        128,
			MaxIdleConnsPerHost: 128,
			MaxConnsPerHost:     128,
		},
	}
	t.Cleanup(client.CloseIdleConnections)

	const total = 100
	var wg sync.WaitGroup
	errs := make(chan error, total)
	host := room.ID + "." + testExposeDomain
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://%s/burst?i=%d", webAddr, idx), nil)
			if err != nil {
				errs <- err
				return
			}
			req.Host = host
			resp, err := client.Do(req)
			if err != nil {
				errs <- fmt.Errorf("req %d: %w", idx, err)
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				errs <- fmt.Errorf("req %d read: %w", idx, err)
				return
			}
			want := fmt.Sprintf("ok:%d", idx)
			if resp.StatusCode != http.StatusOK || string(b) != want {
				errs <- fmt.Errorf("req %d: got (%d, %q), want (200, %q)", idx, resp.StatusCode, string(b), want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if peak := int(tln.peak.Load()); peak == 0 || peak > mesh.MaxNodeDataStreams {
		t.Fatalf("peak forwarded-tcpip channels = %d, want 1..%d", peak, mesh.MaxNodeDataStreams)
	}
}

// 2. WebSocket echo and SSE chunked streaming flush immediately.
func TestExposeE2EWebSocketAndSSE(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
	signer, key := mintSigner(t)
	room, err := srv.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	chunk1Seen := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), typ, append([]byte("echo:"), data...)); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "data: chunk-1\n\n")
		flusher.Flush()
		select {
		case <-chunk1Seen:
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Second):
			return
		}
		_, _ = io.WriteString(w, "data: chunk-2\n\n")
		flusher.Flush()
	})

	openExposeTunnel(t, srv, sshAddr, signer, "127.0.0.1:80", "", mux)
	waitForRouteActive(t, srv, room.ID)
	host := room.ID + "." + testExposeDomain

	// WebSocket echo.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn, _, err := websocket.Dial(ctx, "ws://"+webAddr+"/ws", &websocket.DialOptions{
		Host: host,
	})
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	for _, msg := range []string{"hello", "world-2"} {
		if err := wsConn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
			t.Fatalf("ws Write(%q): %v", msg, err)
		}
		_, got, err := wsConn.Read(ctx)
		if err != nil {
			t.Fatalf("ws Read: %v", err)
		}
		if string(got) != "echo:"+msg {
			t.Fatalf("ws echo = %q, want %q", string(got), "echo:"+msg)
		}
	}
	_ = wsConn.Close(websocket.StatusNormalClosure, "done")

	// SSE immediate flush: chunk-1 must arrive BEFORE chunk1Seen is closed.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+webAddr+"/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("SSE GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}
	br := bufio.NewReader(resp.Body)
	line1, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read SSE chunk 1: %v", err)
	}
	if line1 != "data: chunk-1\n" {
		t.Fatalf("SSE line 1 = %q, want %q", line1, "data: chunk-1\n")
	}
	// Unblock backend to send chunk-2 only AFTER we already received chunk-1.
	close(chunk1Seen)
	// Skip blank separator line.
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatalf("read SSE blank line: %v", err)
	}
	line2, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read SSE chunk 2: %v", err)
	}
	if line2 != "data: chunk-2\n" {
		t.Fatalf("SSE line 2 = %q, want %q", line2, "data: chunk-2\n")
	}
}

// 3. Default Host: localhost rewrite vs --preserve-host.
func TestExposeE2EHostRewriteAndPreserveHost(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
	signer, key := mintSigner(t)
	room, err := srv.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	echoHeaders := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "host=%s|xfh=%s|xfp=%s",
			r.Host, r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-Proto"))
	})

	// Default route (no --preserve-host).
	openExposeTunnel(t, srv, sshAddr, signer, "127.0.0.1:80", "", echoHeaders)
	waitForRouteActive(t, srv, room.ID)

	// Named route with --preserve-host.
	openExposeTunnel(t, srv, sshAddr, signer, "kept:80", "--preserve-host", echoHeaders)
	keptLabel := "kept-" + room.ID
	waitForRouteActive(t, srv, keptLabel)

	defaultHost := room.ID + "." + testExposeDomain
	resp, body := doExposeRequest(t, nil, webAddr, defaultHost, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("default route status = %d, want 200", resp.StatusCode)
	}
	wantDefault := fmt.Sprintf("host=localhost|xfh=%s|xfp=https", defaultHost)
	if body != wantDefault {
		t.Fatalf("default route body = %q, want %q", body, wantDefault)
	}

	keptHost := keptLabel + "." + testExposeDomain
	resp, body = doExposeRequest(t, nil, webAddr, keptHost, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("preserve-host route status = %d, want 200", resp.StatusCode)
	}
	wantKept := fmt.Sprintf("host=%s|xfh=%s|xfp=https", keptHost, keptHost)
	if body != wantKept {
		t.Fatalf("preserve-host route body = %q, want %q", body, wantKept)
	}
}

// 4. Basic Auth enforcement (401 without/wrong creds, 200 with valid creds).
func TestExposeE2EBasicAuth(t *testing.T) {
	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
	signer, key := mintSigner(t)
	room, err := srv.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	var hits atomic.Int32
	openExposeTunnel(t, srv, sshAddr, signer, "127.0.0.1:80", "--auth alice:s3cret", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "secret-data")
	}))
	waitForRouteActive(t, srv, room.ID)
	host := room.ID + "." + testExposeDomain

	// No credentials -> 401.
	resp, _ := doExposeRequest(t, nil, webAddr, host, http.MethodGet, "/private", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no creds status = %d, want 401", resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); got != `Basic realm="tunn.sh"` {
		t.Fatalf("WWW-Authenticate = %q, want Basic realm=\"tunn.sh\"", got)
	}

	// Wrong credentials -> 401.
	req, _ := http.NewRequest(http.MethodGet, "http://"+webAddr+"/private", nil)
	req.Host = host
	req.SetBasicAuth("alice", "wrongpass")
	resp, err = (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong creds status = %d, want 401", resp.StatusCode)
	}
	if hits.Load() != 0 {
		t.Fatalf("backend was hit %d times on failed auth, want 0", hits.Load())
	}

	// Valid credentials -> 200.
	req, _ = http.NewRequest(http.MethodGet, "http://"+webAddr+"/private", nil)
	req.Host = host
	req.SetBasicAuth("alice", "s3cret")
	resp, err = (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(b) != "secret-data" {
		t.Fatalf("valid creds = (%d, %q), want (200, secret-data)", resp.StatusCode, string(b))
	}
	if hits.Load() != 1 {
		t.Fatalf("backend hits = %d, want 1", hits.Load())
	}
}

// 5. Incoming spoofed X-Tunn-Key / X-Tunn-Name / X-Tunn-Room headers are
// stripped before reaching the local backend.
func TestExposeE2EStripXTunnHeaders(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
	signer, key := mintSigner(t)
	room, err := srv.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var receivedHeaders http.Header
	openExposeTunnel(t, srv, sshAddr, signer, "127.0.0.1:80", "", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		receivedHeaders = r.Header.Clone()
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	waitForRouteActive(t, srv, room.ID)

	host := room.ID + "." + testExposeDomain
	resp, body := doExposeRequest(t, nil, webAddr, host, http.MethodGet, "/api", nil, map[string]string{
		"X-Tunn-Key":    "SHA256:spoofed",
		"X-Tunn-Name":   "admin-device",
		"X-Tunn-Room":   room.ID,
		"X-Tunn-Custom": "evil",
		"X-App-Trace":   "trace-42",
	})
	if resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("status=%d body=%q, want 200 ok", resp.StatusCode, body)
	}

	mu.Lock()
	defer mu.Unlock()
	for k := range receivedHeaders {
		if strings.HasPrefix(strings.ToLower(k), "x-tunn-") {
			t.Errorf("backend received spoofed header %q: %v", k, receivedHeaders.Values(k))
		}
	}
	if got := receivedHeaders.Get("X-App-Trace"); got != "trace-42" {
		t.Errorf("X-App-Trace = %q, want trace-42", got)
	}
}

// 6. Host isolation: GET https://<label>.<expose-domain>/v1/pair and
// /install.sh hit the user's backend, never tunn.sh.
func TestExposeE2EHostIsolation(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
	signer, key := mintSigner(t)
	room, err := srv.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	openExposeTunnel(t, srv, sshAddr, signer, "web:80", "", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "user-backend:"+r.URL.Path)
	}))
	label := "web-" + room.ID
	waitForRouteActive(t, srv, label)

	// Active expose host hits user backend for all control-plane paths.
	activeHost := label + "." + testExposeDomain
	for _, path := range []string{"/v1/pair", "/install.sh", "/healthz", "/"} {
		resp, body := doExposeRequest(t, nil, webAddr, activeHost, http.MethodGet, path, nil, nil)
		want := "user-backend:" + path
		if resp.StatusCode != http.StatusOK || body != want {
			t.Fatalf("GET %s%s = (%d, %q), want (200, %q)", activeHost, path, resp.StatusCode, body, want)
		}
	}

	// Unknown label & multi-label return 404, never falling through to tunn.sh.
	for _, host := range []string{"missing-room." + testExposeDomain, "a.b." + testExposeDomain, testExposeDomain} {
		for _, path := range []string{"/v1/pair", "/install.sh", "/healthz"} {
			resp, body := doExposeRequest(t, nil, webAddr, host, http.MethodGet, path, nil, nil)
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("GET %s%s = (%d, %q), want 404", host, path, resp.StatusCode, body)
			}
		}
	}

	// Control-plane host still works normally.
	resp, body := doExposeRequest(t, nil, webAddr, "tunn.sh", http.MethodGet, "/healthz", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "ok\n" {
		t.Fatalf("GET tunn.sh/healthz = (%d, %q), want (200, ok\\n)", resp.StatusCode, body)
	}
}

// 7. Member key revocation immediately tears down the active expose tunnel
// and returns 404.
func TestExposeE2EMemberKeyRevocation(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
	_, adminKey := mintSigner(t)
	room, err := srv.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := srv.Mesh.AddNode(room.ID, nodeKey, "worker-a"); err != nil {
		t.Fatal(err)
	}

	sshClient, _ := openExposeTunnel(t, srv, sshAddr, nodeSigner, "svc:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "alive")
	}))
	label := "svc-" + room.ID
	waitForRouteActive(t, srv, label)

	host := label + "." + testExposeDomain
	resp, body := doExposeRequest(t, nil, webAddr, host, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "alive" {
		t.Fatalf("before revocation = (%d, %q), want (200, alive)", resp.StatusCode, body)
	}

	// Revoke the node's key from the room.
	if err := srv.Mesh.RemoveNode(room.ID, "worker-a"); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}

	// Route must be torn down immediately and return 404.
	waitForExposeCond(t, "expose route torn down", 3*time.Second, func() bool {
		return srv.Expose.Count() == 0
	})
	resp, _ = doExposeRequest(t, nil, webAddr, host, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("after revocation status = %d, want 404", resp.StatusCode)
	}

	// Underlying SSH connection must also be closed by revocation.
	closedCh := make(chan error, 1)
	go func() { closedCh <- sshClient.Wait() }()
	select {
	case <-closedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("SSH connection was not closed after member key revocation")
	}
}

// 8. Cross-edge forwarding over interedge between two test Server instances
// sharing miniredis (HTTP >1MB body, WebSocket echo, SSE flush, Basic Auth,
// X-Tunn-* stripping, --preserve-host, and teardown -> 404).
func TestExposeE2ECrossEdgeInterEdge(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	mr := miniredis.RunT(t)
	addrA, addrB := freeEdgeAddr(t), freeEdgeAddr(t)

	edgeA, _, webAddrA := startExposeE2EServer(t, Config{
		RedisURL:     "redis://" + mr.Addr(),
		EdgeAddr:     addrA,
		ExposeDomain: testExposeDomain,
	})
	edgeB, sshAddrB, _ := startExposeE2EServer(t, Config{
		RedisURL:     "redis://" + mr.Addr(),
		EdgeAddr:     addrB,
		ExposeDomain: testExposeDomain,
	})
	_ = edgeA

	signer, key := mintSigner(t)
	room, err := edgeB.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	chunk1Seen := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		for k := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-tunn-") {
				http.Error(w, "leaked:"+k, http.StatusBadRequest)
				return
			}
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sum := sha256.Sum256(b)
		_, _ = fmt.Fprintf(w, "len=%d|sha=%s|host=%s|xfh=%s|xfp=%s",
			len(b), hex.EncodeToString(sum[:8]), r.Host,
			r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-Proto"))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), typ, append([]byte("xedge:"), data...)); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "data: cross-1\n\n")
		flusher.Flush()
		select {
		case <-chunk1Seen:
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Second):
			return
		}
		_, _ = io.WriteString(w, "data: cross-2\n\n")
		flusher.Flush()
	})

	// Register tunnel on edgeB with --preserve-host and --auth.
	sshClientB, lnB := openExposeTunnel(t, edgeB, sshAddrB, signer, "app:80", "--preserve-host --auth bob:pw123", mux)
	label := "app-" + room.ID
	waitForRouteActive(t, edgeB, label)

	// Confirm edgeA sees it as a remote route pointing to edgeB.
	waitForExposeCond(t, "edgeA sees remote lease", 3*time.Second, func() bool {
		res, ok, err := edgeA.Expose.Lookup(label)
		return err == nil && ok && res.Local == nil && res.RemoteEdgeAddr == addrB
	})

	host := label + "." + testExposeDomain

	// 1. Basic Auth enforced cross-edge (401 without creds).
	resp, _ := doExposeRequest(t, nil, webAddrA, host, http.MethodGet, "/echo", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cross-edge missing auth status = %d, want 401", resp.StatusCode)
	}

	// 2. >1MB POST body + spoofed X-Tunn-* stripping + --preserve-host through edgeA -> interedge -> edgeB.
	payload := bytes.Repeat([]byte("0123456789abcdef"), 96*1024) // 1.5 MiB
	wantSum := sha256.Sum256(payload)
	req, _ := http.NewRequest(http.MethodPost, "http://"+webAddrA+"/echo", bytes.NewReader(payload))
	req.Host = host
	req.SetBasicAuth("bob", "pw123")
	req.Header.Set("X-Tunn-Key", "SHA256:spoofed")
	req.Header.Set("X-Tunn-Name", "spoofed")
	req.Header.Set("X-Tunn-Room", "spoofed")
	httpResp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("cross-edge POST: %v", err)
	}
	b, _ := io.ReadAll(httpResp.Body)
	httpResp.Body.Close()
	wantBody := fmt.Sprintf("len=%d|sha=%s|host=%s|xfh=%s|xfp=https",
		len(payload), hex.EncodeToString(wantSum[:8]), host, host)
	if httpResp.StatusCode != http.StatusOK || string(b) != wantBody {
		t.Fatalf("cross-edge POST = (%d, %q), want (200, %q)", httpResp.StatusCode, string(b), wantBody)
	}

	// 3. Cross-edge WebSocket echo through edgeA -> interedge -> edgeB.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsHeaders := http.Header{}
	wsReq, _ := http.NewRequest(http.MethodGet, "http://example", nil)
	wsReq.SetBasicAuth("bob", "pw123")
	wsHeaders.Set("Authorization", wsReq.Header.Get("Authorization"))
	wsConn, _, err := websocket.Dial(ctx, "ws://"+webAddrA+"/ws", &websocket.DialOptions{
		Host:       host,
		HTTPHeader: wsHeaders,
	})
	if err != nil {
		t.Fatalf("cross-edge websocket.Dial: %v", err)
	}
	if err := wsConn.Write(ctx, websocket.MessageText, []byte("ping-cross")); err != nil {
		t.Fatalf("cross-edge ws Write: %v", err)
	}
	_, gotWS, err := wsConn.Read(ctx)
	if err != nil {
		t.Fatalf("cross-edge ws Read: %v", err)
	}
	if string(gotWS) != "xedge:ping-cross" {
		t.Fatalf("cross-edge ws = %q, want xedge:ping-cross", string(gotWS))
	}
	_ = wsConn.Close(websocket.StatusNormalClosure, "done")

	// 4. Cross-edge SSE immediate flush through edgeA -> interedge -> edgeB.
	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+webAddrA+"/sse", nil)
	sseReq.Host = host
	sseReq.SetBasicAuth("bob", "pw123")
	sseResp, err := (&http.Client{}).Do(sseReq)
	if err != nil {
		t.Fatalf("cross-edge SSE: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("cross-edge SSE status = %d, want 200", sseResp.StatusCode)
	}
	br := bufio.NewReader(sseResp.Body)
	line1, err := br.ReadString('\n')
	if err != nil || line1 != "data: cross-1\n" {
		t.Fatalf("cross-edge SSE line 1 = (%q, %v), want data: cross-1\\n", line1, err)
	}
	close(chunk1Seen)
	_, _ = br.ReadString('\n')
	line2, err := br.ReadString('\n')
	if err != nil || line2 != "data: cross-2\n" {
		t.Fatalf("cross-edge SSE line 2 = (%q, %v), want data: cross-2\\n", line2, err)
	}

	if edgeB.InterEdge.Streams() < 3 {
		t.Fatalf("edgeB.InterEdge.Streams() = %d, want >= 3", edgeB.InterEdge.Streams())
	}

	// 5. Close tunnel on edgeB -> edgeA returns 404.
	_ = lnB.Close()
	_ = sshClientB.Close()
	waitForExposeCond(t, "edgeB route cleaned up", 3*time.Second, func() bool {
		return edgeB.Expose.Count() == 0
	})
	resp, _ = doExposeRequest(t, nil, webAddrA, host, http.MethodGet, "/echo", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("after edgeB close, edgeA status = %d, want 404", resp.StatusCode)
	}
}

// 9. Prometheus expose metrics wired on :9091/metrics.
func TestExposeE2EMetrics(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	// Disabled server counts reason="disabled".
	disabledWithMetrics := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
	disabledMetricsSSH := listenSSHTest(t, disabledWithMetrics, false).Addr().String()
	devSigner, devKey := mintSigner(t)
	if _, err := disabledWithMetrics.Mesh.Store.CreateRoom(devKey); err != nil {
		t.Fatal(err)
	}
	cDis := dialSSHAs(t, disabledMetricsSSH, "expose", devSigner)
	if _, err := cDis.Listen("tcp", "127.0.0.1:80"); err == nil {
		t.Fatal("expected disabled server to reject tcpip-forward")
	}
	if got := gatherMetricValue(t, disabledWithMetrics, "tunn_expose_rejected_total", map[string]string{"reason": "disabled"}); got != 1 {
		t.Fatalf("tunn_expose_rejected_total{disabled} = %v, want 1", got)
	}

	// Enabled server exercises sessions gauge, requests, bytes, and remaining rejection reasons.
	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{
		MetricsAddr:  "127.0.0.1:0",
		ExposeDomain: testExposeDomain,
	})
	room, err := srv.Mesh.Store.CreateRoom(devKey)
	if err != nil {
		t.Fatal(err)
	}
	restrictedSigner, restrictedKey := mintSigner(t)
	if _, err := srv.Mesh.AddNode(room.ID, restrictedKey, "locked"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Mesh.SetNodeRestricted(room.ID, "locked", true); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	// auth (unknown key)
	cUnknown := dialSSHAs(t, sshAddr, "expose", unknownSigner)
	_, _ = cUnknown.Listen("tcp", "127.0.0.1:80")
	// restricted node
	cRestricted := dialSSHAs(t, sshAddr, "expose", restrictedSigner)
	_, _ = cRestricted.Listen("tcp", "127.0.0.1:80")
	// invalid_name
	cDev := dialSSHAs(t, sshAddr, "expose", devSigner)
	_, _ = cDev.Listen("tcp", "bad_name:80")

	// Active route with Basic Auth
	ln, err := cDev.Listen("tcp", "metrics:80")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, strings.Repeat("x", 512))
	}))
	sess, err := cDev.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("--auth u:p"); err != nil {
		t.Fatal(err)
	}
	label := "metrics-" + room.ID
	waitForRouteActive(t, srv, label)

	// conflict (same bind name on second connection)
	cDev2 := dialSSHAs(t, sshAddr, "expose", devSigner)
	if _, err := cDev2.Listen("tcp", "metrics:80"); err == nil {
		t.Fatal("expected conflict rejection")
	}

	if got := gatherMetricValue(t, srv, "tunn_expose_sessions", nil); got != 1 {
		t.Fatalf("tunn_expose_sessions = %v, want 1", got)
	}

	host := label + "." + testExposeDomain
	// 401 Basic Auth rejection + 404 unknown route + 200 OK with 256B req + 512B resp.
	doExposeRequest(t, nil, webAddr, host, http.MethodGet, "/", nil, nil)
	doExposeRequest(t, nil, webAddr, "missing."+testExposeDomain, http.MethodGet, "/", nil, nil)

	req, _ := http.NewRequest(http.MethodPost, "http://"+webAddr+"/upload", strings.NewReader(strings.Repeat("a", 256)))
	req.Host = host
	req.SetBasicAuth("u", "p")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST status = %d, want 200", resp.StatusCode)
	}

	if got := gatherMetricValue(t, srv, "tunn_expose_requests_total", map[string]string{"status": "2xx"}); got != 1 {
		t.Errorf("tunn_expose_requests_total{2xx} = %v, want 1", got)
	}
	if got := gatherMetricValue(t, srv, "tunn_expose_requests_total", map[string]string{"status": "4xx"}); got != 2 {
		t.Errorf("tunn_expose_requests_total{4xx} = %v, want 2", got)
	}
	if got := gatherMetricValue(t, srv, "tunn_expose_rejected_total", map[string]string{"reason": "auth"}); got != 2 {
		t.Errorf("tunn_expose_rejected_total{auth} = %v, want 2 (unknown SSH key + HTTP 401)", got)
	}
	if got := gatherMetricValue(t, srv, "tunn_expose_rejected_total", map[string]string{"reason": "restricted"}); got != 1 {
		t.Errorf("tunn_expose_rejected_total{restricted} = %v, want 1", got)
	}
	if got := gatherMetricValue(t, srv, "tunn_expose_rejected_total", map[string]string{"reason": "conflict"}); got != 1 {
		t.Errorf("tunn_expose_rejected_total{conflict} = %v, want 1", got)
	}
	if got := gatherMetricValue(t, srv, "tunn_expose_rejected_total", map[string]string{"reason": "invalid_name"}); got != 1 {
		t.Errorf("tunn_expose_rejected_total{invalid_name} = %v, want 1", got)
	}
	if got := gatherMetricValue(t, srv, "tunn_expose_bytes_total", nil); got < 768 {
		t.Errorf("tunn_expose_bytes_total = %v, want >= 768", got)
	}

	// Closing tunnel drops tunn_expose_sessions back to 0.
	_ = sess.Close()
	_ = ln.Close()
	_ = cDev.Close()
	waitForExposeCond(t, "sessions gauge drops to 0", 3*time.Second, func() bool {
		return gatherMetricValue(t, srv, "tunn_expose_sessions", nil) == 0
	})
}
