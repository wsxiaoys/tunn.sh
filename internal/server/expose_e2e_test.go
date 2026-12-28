package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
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

func mustSharedHostKeyPEM(t *testing.T) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate shared host key: %v", err)
	}
	block, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("marshal shared host key: %v", err)
	}
	return pem.EncodeToMemory(block)
}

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
	rawLn, err := c.Listen("tcp", "burst:80")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { _ = rawLn.Close() })
	tln := &trackingListener{Listener: rawLn}
	startForwardedHTTPServer(t, tln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Millisecond)
		_, _ = fmt.Fprintf(w, "ok:%s", r.URL.Query().Get("i"))
	}))
	label := mustExposeLabel(t, srv, room.ID, "burst")
	waitForRouteActive(t, srv, label)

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
	host := label + "." + testExposeDomain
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

	openExposeTunnel(t, srv, sshAddr, signer, "stream:80", "", mux)
	label := mustExposeLabel(t, srv, room.ID, "stream")
	waitForRouteActive(t, srv, label)
	host := label + "." + testExposeDomain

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

	// Named route without --preserve-host (rewrites Host to localhost).
	openExposeTunnel(t, srv, sshAddr, signer, "rewritten:80", "", echoHeaders)
	rewrittenLabel := mustExposeLabel(t, srv, room.ID, "rewritten")
	waitForRouteActive(t, srv, rewrittenLabel)

	// Named route with --preserve-host.
	openExposeTunnel(t, srv, sshAddr, signer, "kept:80", "--preserve-host", echoHeaders)
	keptLabel := mustExposeLabel(t, srv, room.ID, "kept")
	waitForRouteActive(t, srv, keptLabel)

	defaultHost := rewrittenLabel + "." + testExposeDomain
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
	openExposeTunnel(t, srv, sshAddr, signer, "auth:80", "--auth alice:s3cret", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "secret-data")
	}))
	label := mustExposeLabel(t, srv, room.ID, "auth")
	waitForRouteActive(t, srv, label)
	host := label + "." + testExposeDomain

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
	openExposeTunnel(t, srv, sshAddr, signer, "headers:80", "", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		receivedHeaders = r.Header.Clone()
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	label := mustExposeLabel(t, srv, room.ID, "headers")
	waitForRouteActive(t, srv, label)

	host := label + "." + testExposeDomain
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
	label := mustExposeLabel(t, srv, room.ID, "web")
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

// 7. Member key revocation (both RemoveNode and SetNodeRestricted) immediately
// tears down the active expose tunnel, closes the SSH connection, and returns 404.
func TestExposeE2EMemberKeyRevocation(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	cases := []struct {
		name     string
		nodeName string
		revoke   func(t *testing.T, srv *Server, roomID, nodeName string)
	}{
		{
			name:     "remove_node",
			nodeName: "worker-a",
			revoke: func(t *testing.T, srv *Server, roomID, nodeName string) {
				if err := srv.Mesh.RemoveNode(roomID, nodeName); err != nil {
					t.Fatalf("RemoveNode: %v", err)
				}
			},
		},
		{
			name:     "restrict_node",
			nodeName: "worker-r",
			revoke: func(t *testing.T, srv *Server, roomID, nodeName string) {
				if _, err := srv.Mesh.SetNodeRestricted(roomID, nodeName, true); err != nil {
					t.Fatalf("SetNodeRestricted: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
			_, adminKey := mintSigner(t)
			room, err := srv.Mesh.Store.CreateRoom(adminKey)
			if err != nil {
				t.Fatal(err)
			}
			nodeSigner, nodeKey := mintSigner(t)
			if _, err := srv.Mesh.AddNode(room.ID, nodeKey, tc.nodeName); err != nil {
				t.Fatal(err)
			}

			sshClient, _ := openExposeTunnel(t, srv, sshAddr, nodeSigner, "svc:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "alive")
			}))
			label := mustExposeLabel(t, srv, room.ID, "svc")
			waitForRouteActive(t, srv, label)

			host := label + "." + testExposeDomain
			resp, body := doExposeRequest(t, nil, webAddr, host, http.MethodGet, "/", nil, nil)
			if resp.StatusCode != http.StatusOK || body != "alive" {
				t.Fatalf("before revocation = (%d, %q), want (200, alive)", resp.StatusCode, body)
			}

			tc.revoke(t, srv, room.ID, tc.nodeName)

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
		})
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

	sharedKeyPEM := mustSharedHostKeyPEM(t)
	edgeA, _, webAddrA := startExposeE2EServer(t, Config{
		HostKeyPEM:   sharedKeyPEM,
		RedisURL:     "redis://" + mr.Addr(),
		EdgeAddr:     addrA,
		ExposeDomain: testExposeDomain,
	})
	edgeB, sshAddrB, _ := startExposeE2EServer(t, Config{
		HostKeyPEM:   sharedKeyPEM,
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
	label := mustExposeLabel(t, edgeB, room.ID, "app")
	if lblA := mustExposeLabel(t, edgeA, room.ID, "app"); lblA != label {
		t.Fatalf("edges sharing HostKeyPEM derived mismatched labels: edgeA=%q edgeB=%q", lblA, label)
	}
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
	// invalid_name (bad syntax + unnamed bind)
	cDev := dialSSHAs(t, sshAddr, "expose", devSigner)
	_, _ = cDev.Listen("tcp", "bad_name:80")
	_, _ = cDev.Listen("tcp", "127.0.0.1:80")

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
	label := mustExposeLabel(t, srv, room.ID, "metrics")
	waitForRouteActive(t, srv, label)

	// conflict (different room member attempting the same bind name)
	dev2Signer, dev2Key := mintSigner(t)
	if _, err := srv.Mesh.AddDevice(room.ID, dev2Key, "dev2"); err != nil {
		t.Fatal(err)
	}
	cDev2 := dialSSHAs(t, sshAddr, "expose", dev2Signer)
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
	if got := gatherMetricValue(t, srv, "tunn_expose_rejected_total", map[string]string{"reason": "invalid_name"}); got != 2 {
		t.Errorf("tunn_expose_rejected_total{invalid_name} = %v, want 2", got)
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

// 10. Same-edge reconnect lease takeover E2E: same member takes over an active
// route immediately, closes the stale old SSH connection, serves HTTP from the
// new backend, keeps tunn_expose_sessions accurate, rejects same-connection
// duplicate aliases, and still rejects different room members with conflict.
func TestExposeE2ESameEdgeReconnectTakeover(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{
		MetricsAddr:  "127.0.0.1:0",
		ExposeDomain: testExposeDomain,
	})
	devSigner, devKey := mintSigner(t)
	room, err := srv.Mesh.Store.CreateRoom(devKey)
	if err != nil {
		t.Fatal(err)
	}
	otherSigner, otherKey := mintSigner(t)
	if _, err := srv.Mesh.AddDevice(room.ID, otherKey, "other-dev"); err != nil {
		t.Fatal(err)
	}

	// Conn 1 establishes -R web:80:... and stays open.
	c1, _ := openExposeTunnel(t, srv, sshAddr, devSigner, "web:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "conn1-backend")
	}))
	label := mustExposeLabel(t, srv, room.ID, "web")
	host := label + "." + testExposeDomain
	waitForRouteActive(t, srv, label)

	resp, body := doExposeRequest(t, nil, webAddr, host, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "conn1-backend" {
		t.Fatalf("conn1 GET = (%d, %q), want (200, conn1-backend)", resp.StatusCode, body)
	}
	if got := gatherMetricValue(t, srv, "tunn_expose_sessions", nil); got != 1 {
		t.Fatalf("tunn_expose_sessions = %v, want 1", got)
	}

	// Same connection duplicate alias rejected without self-evicting conn1.
	if _, err := c1.Listen("tcp", "WEB:8080"); err == nil {
		t.Fatal("expected same-connection duplicate forward to be rejected")
	}
	// Different member in same room rejected with conflict.
	cOther := dialSSHAs(t, sshAddr, "expose", otherSigner)
	if _, err := cOther.Listen("tcp", "web:80"); err == nil {
		t.Fatal("expected different member forward to be rejected with conflict")
	}

	// Conn 2 with same member key takes over immediately.
	c2, _ := openExposeTunnel(t, srv, sshAddr, devSigner, "web:80", "--preserve-host", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "conn2-backend:%s", r.Host)
	}))

	// Stale conn1 is closed automatically.
	c1Closed := make(chan error, 1)
	go func() { c1Closed <- c1.Wait() }()
	select {
	case <-c1Closed:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stale conn1 to close after same-edge takeover")
	}

	waitForRouteActive(t, srv, label)
	if srv.Expose.Count() != 1 {
		t.Fatalf("Expose.Count() after takeover = %d, want 1", srv.Expose.Count())
	}
	resp, body = doExposeRequest(t, nil, webAddr, host, http.MethodGet, "/", nil, nil)
	want := "conn2-backend:" + host
	if resp.StatusCode != http.StatusOK || body != want {
		t.Fatalf("after takeover GET = (%d, %q), want (200, %q)", resp.StatusCode, body, want)
	}
	if got := gatherMetricValue(t, srv, "tunn_expose_sessions", nil); got != 1 {
		t.Fatalf("tunn_expose_sessions after takeover = %v, want 1", got)
	}

	// Second forward (api:80) on conn2 + duplicate alias guards (API:8080, WEB:8080)
	// must reject duplicates while keeping conn2 and both routes alive.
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
	apiLabel := mustExposeLabel(t, srv, room.ID, "api")
	waitForRouteActive(t, srv, apiLabel)
	if srv.Expose.Count() != 2 {
		t.Fatalf("Expose.Count() = %d, want 2", srv.Expose.Count())
	}
	apiHost := apiLabel + "." + testExposeDomain
	resp, body = doExposeRequest(t, nil, webAddr, apiHost, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "api-alive" {
		t.Fatalf("api route GET = (%d, %q), want (200, api-alive)", resp.StatusCode, body)
	}
	resp, body = doExposeRequest(t, nil, webAddr, host, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || body != want {
		t.Fatalf("web route GET after duplicate guard = (%d, %q), want (200, %q)", resp.StatusCode, body, want)
	}
}

// 11. Cross-edge reconnect takeover E2E between two Server instances sharing
// miniredis: conn 1 on Edge A, conn 2 (same member key) on Edge B -> Edge B
// succeeds immediately, Edge A evicts conn 1 on lease refresh, and HTTP
// requests to both Edge A (via interedge) and Edge B serve conn 2's backend.
func TestExposeE2ECrossEdgeReconnectTakeover(t *testing.T) {
	origGrace := exposeGraceWindow
	exposeGraceWindow = 20 * time.Millisecond
	t.Cleanup(func() { exposeGraceWindow = origGrace })

	mr := miniredis.RunT(t)
	addrA, addrB := freeEdgeAddr(t), freeEdgeAddr(t)

	sharedKeyPEM := mustSharedHostKeyPEM(t)
	edgeA, sshAddrA, webAddrA := startExposeE2EServer(t, Config{
		HostKeyPEM:   sharedKeyPEM,
		RedisURL:     "redis://" + mr.Addr(),
		EdgeAddr:     addrA,
		ExposeDomain: testExposeDomain,
	})
	edgeB, sshAddrB, webAddrB := startExposeE2EServer(t, Config{
		HostKeyPEM:   sharedKeyPEM,
		RedisURL:     "redis://" + mr.Addr(),
		EdgeAddr:     addrB,
		ExposeDomain: testExposeDomain,
	})

	signer1, key1 := mintSigner(t)
	room, err := edgeA.Mesh.Store.CreateRoom(key1)
	if err != nil {
		t.Fatal(err)
	}
	signer2, key2 := mintSigner(t)
	if _, err := edgeA.Mesh.AddDevice(room.ID, key2, "other-dev"); err != nil {
		t.Fatal(err)
	}

	// Conn 1 establishes tunnel on Edge A.
	c1, _ := openExposeTunnel(t, edgeA, sshAddrA, signer1, "app:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "edgeA-conn1")
	}))
	label := mustExposeLabel(t, edgeA, room.ID, "app")
	if lblB := mustExposeLabel(t, edgeB, room.ID, "app"); lblB != label {
		t.Fatalf("edges sharing HostKeyPEM derived mismatched labels: edgeA=%q edgeB=%q", label, lblB)
	}
	host := label + "." + testExposeDomain
	waitForRouteActive(t, edgeA, label)

	resp, body := doExposeRequest(t, nil, webAddrA, host, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "edgeA-conn1" {
		t.Fatalf("initial edgeA GET = (%d, %q), want (200, edgeA-conn1)", resp.StatusCode, body)
	}
	resp, body = doExposeRequest(t, nil, webAddrB, host, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "edgeA-conn1" {
		t.Fatalf("initial edgeB->edgeA GET = (%d, %q), want (200, edgeA-conn1)", resp.StatusCode, body)
	}

	// Different member key on Edge B is still rejected with conflict.
	cOther := dialSSHAs(t, sshAddrB, "expose", signer2)
	if _, err := cOther.Listen("tcp", "app:80"); err == nil {
		t.Fatal("expected different member key on Edge B to be rejected with conflict")
	}

	// Conn 2 with the SAME member key connects to Edge B and takes over immediately.
	_, _ = openExposeTunnel(t, edgeB, sshAddrB, signer1, "app:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "edgeB-conn2")
	}))
	waitForRouteActive(t, edgeB, label)

	// HTTP requests to Edge B immediately serve conn 2's backend.
	resp, body = doExposeRequest(t, nil, webAddrB, host, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "edgeB-conn2" {
		t.Fatalf("edgeB GET after takeover = (%d, %q), want (200, edgeB-conn2)", resp.StatusCode, body)
	}

	// Edge A's next RefreshLeases tick detects owner_id mismatch, evicts conn 1,
	// and closes conn 1's stale SSH connection.
	if !edgeA.Expose.RefreshLeases() {
		t.Fatal("edgeA.Expose.RefreshLeases() = false, want true")
	}
	c1Closed := make(chan error, 1)
	go func() { c1Closed <- c1.Wait() }()
	select {
	case <-c1Closed:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stale conn1 on Edge A to close after RefreshLeases")
	}
	if edgeA.Expose.Count() != 0 {
		t.Fatalf("edgeA.Expose.Count() = %d, want 0", edgeA.Expose.Count())
	}
	if edgeB.Expose.Count() != 1 {
		t.Fatalf("edgeB.Expose.Count() = %d, want 1", edgeB.Expose.Count())
	}

	// HTTP requests to BOTH Edge A (via interedge) and Edge B serve conn 2's backend.
	resp, body = doExposeRequest(t, nil, webAddrA, host, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "edgeB-conn2" {
		t.Fatalf("edgeA->edgeB GET after takeover = (%d, %q), want (200, edgeB-conn2)", resp.StatusCode, body)
	}
	resp, body = doExposeRequest(t, nil, webAddrB, host, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "edgeB-conn2" {
		t.Fatalf("edgeB GET after refresh = (%d, %q), want (200, edgeB-conn2)", resp.StatusCode, body)
	}
}

// startDelayedTCPProxy proxies TCP traffic to targetAddr, sleeping delay before
// forwarding each client->server read to emulate cross-region Redis RTT.
func startDelayedTCPProxy(t *testing.T, targetAddr string, delay time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("delayed proxy listen: %v", err)
	}
	var (
		mu     sync.Mutex
		closed bool
		conns  = make(map[net.Conn]struct{})
		wg     sync.WaitGroup
	)
	track := func(c net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return false
		}
		conns[c] = struct{}{}
		return true
	}
	untrack := func(c net.Conn) {
		mu.Lock()
		delete(conns, c)
		mu.Unlock()
	}
	go func() {
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				return
			}
			if !track(clientConn) {
				_ = clientConn.Close()
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() {
					untrack(c)
					_ = c.Close()
				}()
				backend, err := net.Dial("tcp", targetAddr)
				if err != nil {
					return
				}
				if !track(backend) {
					_ = backend.Close()
					return
				}
				defer func() {
					untrack(backend)
					_ = backend.Close()
				}()
				var cwg sync.WaitGroup
				cwg.Add(2)
				go func() {
					defer cwg.Done()
					buf := make([]byte, 32*1024)
					for {
						n, rerr := c.Read(buf)
						if n > 0 {
							time.Sleep(delay)
							if _, werr := backend.Write(buf[:n]); werr != nil {
								_ = c.Close()
								_ = backend.Close()
								return
							}
						}
						if rerr != nil {
							_ = backend.Close()
							return
						}
					}
				}()
				go func() {
					defer cwg.Done()
					_, _ = io.Copy(c, backend)
					_ = c.Close()
				}()
				cwg.Wait()
			}(clientConn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		closed = true
		for c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return ln.Addr().String()
}

// 12. Pipelined tcpip-forward + expose@ session over high-latency Redis
// (simulating cross-region edge-to-Redis RTT) waits cleanly, activates the
// route, prints the HTTPS URL, and serves HTTP 200 through edgehttp.
func TestExposeE2ESlowRedisPipelinedSessionRace(t *testing.T) {
	origGrace := exposeGraceWindow
	origWait := exposeSessionForwardWait
	exposeGraceWindow = 5 * time.Second
	// Shorter than the ~200ms+ cross-region Redis RTT so only in-flight
	// forward coordination keeps the session from aborting prematurely.
	exposeSessionForwardWait = 60 * time.Millisecond
	t.Cleanup(func() {
		exposeGraceWindow = origGrace
		exposeSessionForwardWait = origWait
	})

	mr := miniredis.RunT(t)
	slowRedisAddr := startDelayedTCPProxy(t, mr.Addr(), 120*time.Millisecond)

	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{
		RedisURL:     "redis://" + slowRedisAddr,
		EdgeAddr:     freeEdgeAddr(t),
		ExposeDomain: testExposeDomain,
	})

	signer, key := mintSigner(t)
	room, err := srv.Mesh.Store.CreateRoom(key)
	if err != nil {
		t.Fatal(err)
	}

	c := dialSSHAs(t, sshAddr, "expose", signer)

	// Pipeline tcpip-forward and session channel concurrently, mirroring OpenSSH.
	type listenRes struct {
		ln  net.Listener
		err error
	}
	listenCh := make(chan listenRes, 1)
	go func() {
		ln, err := c.Listen("tcp", "xregion:80")
		listenCh <- listenRes{ln: ln, err: err}
	}()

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

	lres := <-listenCh
	if lres.err != nil {
		t.Fatalf("Listen xregion:80: %v", lres.err)
	}
	defer lres.ln.Close()
	startForwardedHTTPServer(t, lres.ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "cross-region-ok")
	}))

	banner, _ := readExposeBanner(t, stdout, 5*time.Second)
	label := mustExposeLabel(t, srv, room.ID, "xregion")
	wantURL := "https://" + label + "." + testExposeDomain
	if !strings.Contains(banner, wantURL) {
		t.Fatalf("banner missing %q:\n%s", wantURL, banner)
	}

	host := label + "." + testExposeDomain
	resp, body := doExposeRequest(t, nil, webAddr, host, http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "cross-region-ok" {
		t.Fatalf("HTTP GET %s = (%d, %q), want (200, cross-region-ok)", host, resp.StatusCode, body)
	}
}
