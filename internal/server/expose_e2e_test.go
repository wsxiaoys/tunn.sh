package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
)

const testExposeDomain = "expose.example.com"

func startExposeE2EServer(t *testing.T, cfg Config) (srv *Server, sshAddr, webAddr string) {
	t.Helper()
	if cfg.ExposeDomain == "" {
		cfg.ExposeDomain = testExposeDomain
	}
	if cfg.exposeGraceWindow == 0 {
		cfg.exposeGraceWindow = 20 * time.Millisecond
	}
	if cfg.WebAddr == "" {
		cfg.WebAddr = "127.0.0.1:0"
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

type crossEdgeExposePair struct {
	mr                   *miniredis.Miniredis
	edgeA, edgeB         *Server
	sshAddrA, sshAddrB   string
	webAddrA, webAddrB   string
	edgeAddrA, edgeAddrB string
}

func startCrossEdgeExposePair(t *testing.T) *crossEdgeExposePair {
	t.Helper()
	mr := miniredis.RunT(t)
	addrA, addrB := freeEdgeAddr(t), freeEdgeAddr(t)
	sharedKeyPEM, _ := mintHostKeyPEM(t)
	edgeA, sshA, webA := startExposeE2EServer(t, Config{
		HostKeyPEM: sharedKeyPEM, RedisURL: "redis://" + mr.Addr(), EdgeAddr: addrA, ExposeDomain: testExposeDomain,
	})
	edgeB, sshB, webB := startExposeE2EServer(t, Config{
		HostKeyPEM: sharedKeyPEM, RedisURL: "redis://" + mr.Addr(), EdgeAddr: addrB, ExposeDomain: testExposeDomain,
	})
	return &crossEdgeExposePair{
		mr: mr, edgeA: edgeA, edgeB: edgeB,
		sshAddrA: sshA, sshAddrB: sshB, webAddrA: webA, webAddrB: webB,
		edgeAddrA: addrA, edgeAddrB: addrB,
	}
}

func openExposeTunnel(t *testing.T, sshAddr string, signer gossh.Signer, bindAddr, sessionArgs string, handler http.Handler) (*gossh.Client, net.Listener) {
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
	waitForTimeout(t, "expose route active: "+label, 3*time.Second, func() bool {
		_, ok := srv.Expose.LookupLocal(label)
		return ok
	})
}

func doExposeReq(t *testing.T, client *http.Client, webAddr, host, method, path string, body io.Reader, headers map[string]string, basicUser, basicPass string) (*http.Response, string) {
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
	if basicUser != "" || basicPass != "" {
		req.SetBasicAuth(basicUser, basicPass)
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

func mustExposeGet(t *testing.T, webAddr, host, path string, wantCode int, wantBody string) {
	t.Helper()
	resp, body := doExposeReq(t, nil, webAddr, host, http.MethodGet, path, nil, nil, "", "")
	if resp.StatusCode != wantCode || (wantBody != "" && body != wantBody) {
		t.Fatalf("GET %s%s = (%d, %q), want (%d, %q)", host, path, resp.StatusCode, body, wantCode, wantBody)
	}
}

func newExposeStreamMux(chunk1Seen <-chan struct{}, wsPrefix, ssePrefix string) *http.ServeMux {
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
			if err := c.Write(r.Context(), typ, append([]byte(wsPrefix), data...)); err != nil {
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
		_, _ = fmt.Fprintf(w, "data: %s1\n\n", ssePrefix)
		flusher.Flush()
		select {
		case <-chunk1Seen:
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Second):
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s2\n\n", ssePrefix)
		flusher.Flush()
	})
	return mux
}

func assertExposeWSAndSSE(t *testing.T, webAddr, host, basicUser, basicPass, wsPrefix, ssePrefix string, chunk1Seen chan struct{}, wsMsgs ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var authHeader http.Header
	if basicUser != "" {
		authHeader = http.Header{}
		r, _ := http.NewRequest(http.MethodGet, "http://example", nil)
		r.SetBasicAuth(basicUser, basicPass)
		authHeader.Set("Authorization", r.Header.Get("Authorization"))
	}

	wsConn, _, err := websocket.Dial(ctx, "ws://"+webAddr+"/ws", &websocket.DialOptions{Host: host, HTTPHeader: authHeader})
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	for _, msg := range wsMsgs {
		if err := wsConn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
			t.Fatalf("ws Write(%q): %v", msg, err)
		}
		_, got, err := wsConn.Read(ctx)
		if err != nil || string(got) != wsPrefix+msg {
			t.Fatalf("ws echo = (%q, %v), want %q", string(got), err, wsPrefix+msg)
		}
	}
	_ = wsConn.Close(websocket.StatusNormalClosure, "done")

	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+webAddr+"/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Host = host
	if basicUser != "" {
		sseReq.SetBasicAuth(basicUser, basicPass)
	}
	resp, err := (&http.Client{}).Do(sseReq)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE GET = (%v, %v)", resp, err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	line1, err := br.ReadString('\n')
	if err != nil || line1 != "data: "+ssePrefix+"1\n" {
		t.Fatalf("SSE line 1 = (%q, %v)", line1, err)
	}
	close(chunk1Seen)
	_, _ = br.ReadString('\n')
	line2, err := br.ReadString('\n')
	if err != nil || line2 != "data: "+ssePrefix+"2\n" {
		t.Fatalf("SSE line 2 = (%q, %v)", line2, err)
	}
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

// 1. Concurrent burst: 100 parallel HTTP requests over bounded forwarded-tcpip channels.
func TestExposeE2EConcurrentBurst(t *testing.T) {
	t.Parallel()
	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, srv, key)

	rawLn, err := dialSSHAs(t, sshAddr, "expose", signer).Listen("tcp", "burst:80")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawLn.Close() })
	tln := &trackingListener{Listener: rawLn}
	startForwardedHTTPServer(t, tln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runtime.Gosched()
		_, _ = fmt.Fprintf(w, "ok:%s", r.URL.Query().Get("i"))
	}))
	label := mustExposeLabel(t, srv, room.ID, "burst")
	waitForRouteActive(t, srv, label)

	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{MaxIdleConns: 128, MaxIdleConnsPerHost: 128, MaxConnsPerHost: 128},
	}
	t.Cleanup(client.CloseIdleConnections)

	const total = 100
	var wg sync.WaitGroup
	errs := make(chan error, total)
	host := label + "." + testExposeDomain
	for i := range total {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://%s/burst?i=%d", webAddr, idx), nil)
			req.Host = host
			resp, err := client.Do(req)
			if err != nil {
				errs <- fmt.Errorf("req %d: %w", idx, err)
				return
			}
			b, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK || string(b) != fmt.Sprintf("ok:%d", idx) {
				errs <- fmt.Errorf("req %d = (%d, %q, %v)", idx, resp.StatusCode, string(b), err)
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
	t.Parallel()
	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, srv, key)

	chunk1Seen := make(chan struct{})
	openExposeTunnel(t, sshAddr, signer, "stream:80", "", newExposeStreamMux(chunk1Seen, "echo:", "chunk-"))
	label := mustExposeLabel(t, srv, room.ID, "stream")
	waitForRouteActive(t, srv, label)
	assertExposeWSAndSSE(t, webAddr, label+"."+testExposeDomain, "", "", "echo:", "chunk-", chunk1Seen, "hello", "world-2")
}

// 3. Same-edge HTTP proxy behaviors: Host rewrite vs --preserve-host, Basic Auth,
// X-Tunn-* header stripping, and host isolation.
func TestExposeE2EHTTPProxyBehaviors(t *testing.T) {
	t.Parallel()
	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, srv, key)

	t.Run("host_rewrite_and_preserve_host", func(t *testing.T) {
		echoHeaders := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, "host=%s|xfh=%s|xfp=%s", r.Host, r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-Proto"))
		})
		openExposeTunnel(t, sshAddr, signer, "rewritten:80", "", echoHeaders)
		openExposeTunnel(t, sshAddr, signer, "kept:80", "--preserve-host", echoHeaders)
		rewLbl, keptLbl := mustExposeLabel(t, srv, room.ID, "rewritten"), mustExposeLabel(t, srv, room.ID, "kept")
		waitForRouteActive(t, srv, rewLbl)
		waitForRouteActive(t, srv, keptLbl)

		defHost, keptHost := rewLbl+"."+testExposeDomain, keptLbl+"."+testExposeDomain
		mustExposeGet(t, webAddr, defHost, "/", 200, fmt.Sprintf("host=localhost|xfh=%s|xfp=https", defHost))
		mustExposeGet(t, webAddr, keptHost, "/", 200, fmt.Sprintf("host=%s|xfh=%s|xfp=https", keptHost, keptHost))
	})

	t.Run("basic_auth", func(t *testing.T) {
		var hits atomic.Int32
		openExposeTunnel(t, sshAddr, signer, "auth:80", "--auth alice:s3cret", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, "secret-data")
		}))
		label := mustExposeLabel(t, srv, room.ID, "auth")
		waitForRouteActive(t, srv, label)
		host := label + "." + testExposeDomain

		resp, _ := doExposeReq(t, nil, webAddr, host, http.MethodGet, "/private", nil, nil, "", "")
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != `Basic realm="tunn.sh"` {
			t.Fatalf("no creds = (%d, %q)", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
		resp, _ = doExposeReq(t, nil, webAddr, host, http.MethodGet, "/private", nil, nil, "alice", "wrongpass")
		if resp.StatusCode != http.StatusUnauthorized || hits.Load() != 0 {
			t.Fatalf("wrong creds = (%d, hits=%d)", resp.StatusCode, hits.Load())
		}
		resp, body := doExposeReq(t, nil, webAddr, host, http.MethodGet, "/private", nil, nil, "alice", "s3cret")
		if resp.StatusCode != http.StatusOK || body != "secret-data" || hits.Load() != 1 {
			t.Fatalf("valid creds = (%d, %q, hits=%d)", resp.StatusCode, body, hits.Load())
		}
	})

	t.Run("strip_x_tunn_headers", func(t *testing.T) {
		var mu sync.Mutex
		var gotHdr http.Header
		openExposeTunnel(t, sshAddr, signer, "headers:80", "", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			gotHdr = r.Header.Clone()
			mu.Unlock()
			_, _ = io.WriteString(w, "ok")
		}))
		label := mustExposeLabel(t, srv, room.ID, "headers")
		waitForRouteActive(t, srv, label)

		resp, body := doExposeReq(t, nil, webAddr, label+"."+testExposeDomain, http.MethodGet, "/api", nil, map[string]string{
			"X-Tunn-Key": "SHA256:spoofed", "X-Tunn-Name": "admin-device", "X-Tunn-Room": room.ID,
			"X-Tunn-Custom": "evil", "X-App-Trace": "trace-42",
		}, "", "")
		if resp.StatusCode != 200 || body != "ok" {
			t.Fatalf("headers req = (%d, %q)", resp.StatusCode, body)
		}
		mu.Lock()
		defer mu.Unlock()
		for k := range gotHdr {
			if strings.HasPrefix(strings.ToLower(k), "x-tunn-") {
				t.Errorf("backend received spoofed header %q", k)
			}
		}
		if gotHdr.Get("X-App-Trace") != "trace-42" {
			t.Errorf("X-App-Trace = %q, want trace-42", gotHdr.Get("X-App-Trace"))
		}
	})

	t.Run("host_isolation", func(t *testing.T) {
		openExposeTunnel(t, sshAddr, signer, "iso:80", "", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "user-backend:"+r.URL.Path)
		}))
		label := mustExposeLabel(t, srv, room.ID, "iso")
		waitForRouteActive(t, srv, label)

		activeHost := label + "." + testExposeDomain
		for _, path := range []string{"/v1/pair", "/install.sh", "/healthz", "/"} {
			mustExposeGet(t, webAddr, activeHost, path, 200, "user-backend:"+path)
		}
		for _, host := range []string{"missing-room." + testExposeDomain, "a.b." + testExposeDomain, testExposeDomain} {
			for _, path := range []string{"/v1/pair", "/install.sh", "/healthz"} {
				mustExposeGet(t, webAddr, host, path, 404, "")
			}
		}
		mustExposeGet(t, webAddr, "tunn.sh", "/healthz", 200, "ok\n")
	})
}

// 4. Member key revocation immediately tears down expose tunnel & SSH connection.
func TestExposeE2EMemberKeyRevocation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, nodeName string
		revoke         func(*Server, string, string) error
	}{
		{"remove_node", "worker-a", func(s *Server, r, n string) error { return s.Mesh.RemoveNode(r, n) }},
		{"restrict_node", "worker-r", func(s *Server, r, n string) error { _, err := s.Mesh.SetNodeRestricted(r, n, true); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
			room := mustCreateRoom(t, srv, testKey(t))
			nodeSigner, nodeKey := mintSigner(t)
			mustAddNode(t, srv, room.ID, nodeKey, tc.nodeName)

			sshClient, _ := openExposeTunnel(t, sshAddr, nodeSigner, "svc:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "alive")
			}))
			label := mustExposeLabel(t, srv, room.ID, "svc")
			waitForRouteActive(t, srv, label)
			host := label + "." + testExposeDomain
			mustExposeGet(t, webAddr, host, "/", 200, "alive")

			if err := tc.revoke(srv, room.ID, tc.nodeName); err != nil {
				t.Fatal(err)
			}
			waitForTimeout(t, "expose route torn down", 3*time.Second, func() bool { return srv.Expose.Count() == 0 })
			mustExposeGet(t, webAddr, host, "/", 404, "")
			waitSSHClosed(t, sshClient, "member revocation")
		})
	}
}

// 5. Cross-edge forwarding over interedge (>1MB POST, Auth, X-Tunn-*, WS, SSE, teardown).
func TestExposeE2ECrossEdgeInterEdge(t *testing.T) {
	t.Parallel()
	p := startCrossEdgeExposePair(t)
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, p.edgeB, key)

	chunk1Seen := make(chan struct{})
	mux := newExposeStreamMux(chunk1Seen, "xedge:", "cross-")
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
			len(b), hex.EncodeToString(sum[:8]), r.Host, r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-Proto"))
	})

	sshClientB, lnB := openExposeTunnel(t, p.sshAddrB, signer, "app:80", "--preserve-host --auth bob:pw123", mux)
	label := mustExposeLabel(t, p.edgeB, room.ID, "app")
	if lblA := mustExposeLabel(t, p.edgeA, room.ID, "app"); lblA != label {
		t.Fatalf("edges sharing HostKeyPEM derived mismatched labels: %q vs %q", lblA, label)
	}
	waitForRouteActive(t, p.edgeB, label)
	waitForTimeout(t, "edgeA sees remote lease", 3*time.Second, func() bool {
		res, ok, err := p.edgeA.Expose.Lookup(label)
		return err == nil && ok && res.Local == nil && res.RemoteEdgeAddr == p.edgeAddrB
	})

	host := label + "." + testExposeDomain
	mustExposeGet(t, p.webAddrA, host, "/echo", 401, "")

	payload := bytes.Repeat([]byte("0123456789abcdef"), 96*1024) // 1.5 MiB
	wantSum := sha256.Sum256(payload)
	resp, body := doExposeReq(t, &http.Client{Timeout: 15 * time.Second}, p.webAddrA, host, http.MethodPost, "/echo", bytes.NewReader(payload), map[string]string{
		"X-Tunn-Key": "SHA256:spoofed", "X-Tunn-Name": "spoofed", "X-Tunn-Room": "spoofed",
	}, "bob", "pw123")
	wantBody := fmt.Sprintf("len=%d|sha=%s|host=%s|xfh=%s|xfp=https", len(payload), hex.EncodeToString(wantSum[:8]), host, host)
	if resp.StatusCode != 200 || body != wantBody {
		t.Fatalf("cross-edge POST = (%d, %q), want (200, %q)", resp.StatusCode, body, wantBody)
	}

	assertExposeWSAndSSE(t, p.webAddrA, host, "bob", "pw123", "xedge:", "cross-", chunk1Seen, "ping-cross")
	if p.edgeB.InterEdge.Streams() < 3 {
		t.Fatalf("edgeB.InterEdge.Streams() = %d, want >= 3", p.edgeB.InterEdge.Streams())
	}

	_ = lnB.Close()
	_ = sshClientB.Close()
	waitForTimeout(t, "edgeB route cleaned up", 3*time.Second, func() bool { return p.edgeB.Expose.Count() == 0 })
	mustExposeGet(t, p.webAddrA, host, "/echo", 404, "")
}

// 6. Prometheus expose metrics wired on :9091/metrics.
func TestExposeE2EMetrics(t *testing.T) {
	t.Parallel()
	devSigner, devKey := mintSigner(t)

	// Disabled server counts reason="disabled".
	disabled := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
	disabledSSH := listenSSHTest(t, disabled, false).Addr().String()
	mustCreateRoom(t, disabled, devKey)
	if _, err := dialSSHAs(t, disabledSSH, "expose", devSigner).Listen("tcp", "127.0.0.1:80"); err == nil {
		t.Fatal("expected disabled server rejection")
	}
	if got := gatherMetricValue(t, disabled, "tunn_expose_rejected_total", map[string]string{"reason": "disabled"}); got != 1 {
		t.Fatalf("tunn_expose_rejected_total{disabled} = %v, want 1", got)
	}

	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{MetricsAddr: "127.0.0.1:0"})
	room := mustCreateRoom(t, srv, devKey)
	restrictedSigner, restrictedKey := mintSigner(t)
	mustAddNode(t, srv, room.ID, restrictedKey, "locked")
	if _, err := srv.Mesh.SetNodeRestricted(room.ID, "locked", true); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	_, _ = dialSSHAs(t, sshAddr, "expose", unknownSigner).Listen("tcp", "127.0.0.1:80")
	_, _ = dialSSHAs(t, sshAddr, "expose", restrictedSigner).Listen("tcp", "127.0.0.1:80")

	cDev := dialSSHAs(t, sshAddr, "expose", devSigner)
	_, _ = cDev.Listen("tcp", "bad_name:80")
	_, _ = cDev.Listen("tcp", "127.0.0.1:80")

	ln, err := cDev.Listen("tcp", "metrics:80")
	if err != nil {
		t.Fatal(err)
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

	dev2Signer, dev2Key := mintSigner(t)
	mustAddDevice(t, srv, room.ID, dev2Key, "dev2")
	if _, err := dialSSHAs(t, sshAddr, "expose", dev2Signer).Listen("tcp", "metrics:80"); err == nil {
		t.Fatal("expected conflict rejection")
	}

	if got := gatherMetricValue(t, srv, "tunn_expose_sessions", nil); got != 1 {
		t.Fatalf("tunn_expose_sessions = %v, want 1", got)
	}
	host := label + "." + testExposeDomain
	doExposeReq(t, nil, webAddr, host, http.MethodGet, "/", nil, nil, "", "")
	doExposeReq(t, nil, webAddr, "missing."+testExposeDomain, http.MethodGet, "/", nil, nil, "", "")
	resp, _ := doExposeReq(t, nil, webAddr, host, http.MethodPost, "/upload", strings.NewReader(strings.Repeat("a", 256)), nil, "u", "p")
	if resp.StatusCode != 200 {
		t.Fatalf("POST status = %d, want 200", resp.StatusCode)
	}

	// serveLocalExpose records request and byte counters in a defer after
	// ReverseProxy (FlushInterval: -1) flushes the response body to the client,
	// so the server handler's defer may complete slightly after doExposeReq returns.
	for _, tc := range []struct {
		metric string
		labels map[string]string
		want   float64
	}{
		{"tunn_expose_requests_total", map[string]string{"status": "2xx"}, 1},
		{"tunn_expose_requests_total", map[string]string{"status": "4xx"}, 2},
		{"tunn_expose_rejected_total", map[string]string{"reason": "auth"}, 2},
		{"tunn_expose_rejected_total", map[string]string{"reason": "restricted"}, 1},
		{"tunn_expose_rejected_total", map[string]string{"reason": "conflict"}, 1},
		{"tunn_expose_rejected_total", map[string]string{"reason": "invalid_name"}, 2},
	} {
		if got := waitMetric(t, srv, tc.metric, tc.labels, 3*time.Second, func(v float64) bool { return v >= tc.want }); got != tc.want {
			t.Errorf("%s%v = %v, want %v", tc.metric, tc.labels, got, tc.want)
		}
	}
	if got := waitMetric(t, srv, "tunn_expose_bytes_total", nil, 3*time.Second, func(v float64) bool { return v >= 768 }); got < 768 {
		t.Errorf("tunn_expose_bytes_total = %v, want >= 768", got)
	}

	_ = sess.Close()
	_ = ln.Close()
	_ = cDev.Close()
	waitForTimeout(t, "sessions gauge drops to 0", 3*time.Second, func() bool {
		return gatherMetricValue(t, srv, "tunn_expose_sessions", nil) == 0
	})
}

// 7. Same-edge & cross-edge reconnect lease takeover E2E.
func TestExposeE2EReconnectTakeover(t *testing.T) {
	t.Parallel()

	t.Run("same_edge", func(t *testing.T) {
		t.Parallel()
		srv, sshAddr, webAddr := startExposeE2EServer(t, Config{MetricsAddr: "127.0.0.1:0"})
		devSigner, devKey := mintSigner(t)
		room := mustCreateRoom(t, srv, devKey)
		otherSigner, otherKey := mintSigner(t)
		mustAddDevice(t, srv, room.ID, otherKey, "other-dev")

		c1, _ := openExposeTunnel(t, sshAddr, devSigner, "web:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "conn1-backend")
		}))
		label := mustExposeLabel(t, srv, room.ID, "web")
		host := label + "." + testExposeDomain
		waitForRouteActive(t, srv, label)
		mustExposeGet(t, webAddr, host, "/", 200, "conn1-backend")
		if got := gatherMetricValue(t, srv, "tunn_expose_sessions", nil); got != 1 {
			t.Fatalf("tunn_expose_sessions = %v, want 1", got)
		}

		if _, err := c1.Listen("tcp", "WEB:8080"); err == nil {
			t.Fatal("same-conn duplicate alias accepted")
		}
		if _, err := dialSSHAs(t, sshAddr, "expose", otherSigner).Listen("tcp", "web:80"); err == nil {
			t.Fatal("different member conflict accepted")
		}

		c2, _ := openExposeTunnel(t, sshAddr, devSigner, "web:80", "--preserve-host", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, "conn2-backend:%s", r.Host)
		}))
		waitSSHClosed(t, c1, "same-edge takeover")
		waitForRouteActive(t, srv, label)
		want := "conn2-backend:" + host
		mustExposeGet(t, webAddr, host, "/", 200, want)
		if srv.Expose.Count() != 1 || gatherMetricValue(t, srv, "tunn_expose_sessions", nil) != 1 {
			t.Fatalf("count/sessions after takeover != 1")
		}

		// Second forward on conn2 + duplicate guards preserve both routes.
		lnAPI, err := c2.Listen("tcp", "api:80")
		if err != nil {
			t.Fatal(err)
		}
		defer lnAPI.Close()
		startForwardedHTTPServer(t, lnAPI, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "api-alive")
		}))
		for _, dup := range []string{"API:8080", "WEB:8080"} {
			if _, err := c2.Listen("tcp", dup); err == nil {
				t.Fatalf("expected duplicate %q rejected", dup)
			}
		}
		apiLabel := mustExposeLabel(t, srv, room.ID, "api")
		waitForRouteActive(t, srv, apiLabel)
		if srv.Expose.Count() != 2 {
			t.Fatalf("Expose.Count() = %d, want 2", srv.Expose.Count())
		}
		mustExposeGet(t, webAddr, apiLabel+"."+testExposeDomain, "/", 200, "api-alive")
		mustExposeGet(t, webAddr, host, "/", 200, want)
	})

	t.Run("cross_edge", func(t *testing.T) {
		t.Parallel()
		p := startCrossEdgeExposePair(t)
		signer1, key1 := mintSigner(t)
		room := mustCreateRoom(t, p.edgeA, key1)
		signer2, key2 := mintSigner(t)
		mustAddDevice(t, p.edgeA, room.ID, key2, "other-dev")

		c1, _ := openExposeTunnel(t, p.sshAddrA, signer1, "app:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "edgeA-conn1")
		}))
		label := mustExposeLabel(t, p.edgeA, room.ID, "app")
		if lblB := mustExposeLabel(t, p.edgeB, room.ID, "app"); lblB != label {
			t.Fatalf("mismatched labels: %q vs %q", label, lblB)
		}
		host := label + "." + testExposeDomain
		waitForRouteActive(t, p.edgeA, label)
		mustExposeGet(t, p.webAddrA, host, "/", 200, "edgeA-conn1")
		mustExposeGet(t, p.webAddrB, host, "/", 200, "edgeA-conn1")

		if _, err := dialSSHAs(t, p.sshAddrB, "expose", signer2).Listen("tcp", "app:80"); err == nil {
			t.Fatal("different member conflict on Edge B accepted")
		}

		openExposeTunnel(t, p.sshAddrB, signer1, "app:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "edgeB-conn2")
		}))
		waitForRouteActive(t, p.edgeB, label)
		mustExposeGet(t, p.webAddrB, host, "/", 200, "edgeB-conn2")

		if !p.edgeA.Expose.RefreshLeases() {
			t.Fatal("edgeA.Expose.RefreshLeases() = false")
		}
		waitSSHClosed(t, c1, "cross-edge RefreshLeases eviction")
		if p.edgeA.Expose.Count() != 0 || p.edgeB.Expose.Count() != 1 {
			t.Fatalf("counts = (A=%d B=%d), want (0, 1)", p.edgeA.Expose.Count(), p.edgeB.Expose.Count())
		}
		mustExposeGet(t, p.webAddrA, host, "/", 200, "edgeB-conn2")
		mustExposeGet(t, p.webAddrB, host, "/", 200, "edgeB-conn2")
	})
}

func startDelayedTCPProxy(t *testing.T, targetAddr string, delay time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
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
	untrack := func(c net.Conn) { mu.Lock(); delete(conns, c); mu.Unlock() }
	go func() {
		for {
			cc, err := ln.Accept()
			if err != nil {
				return
			}
			if !track(cc) {
				_ = cc.Close()
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() { untrack(c); _ = c.Close() }()
				backend, err := net.Dial("tcp", targetAddr)
				if err != nil || !track(backend) {
					if backend != nil {
						_ = backend.Close()
					}
					return
				}
				defer func() { untrack(backend); _ = backend.Close() }()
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
				go func() { defer cwg.Done(); _, _ = io.Copy(c, backend); _ = c.Close() }()
				cwg.Wait()
			}(cc)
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

// 8. Pipelined tcpip-forward + expose@ session over high-latency Redis.
func TestExposeE2ESlowRedisPipelinedSessionRace(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	slowRedisAddr := startDelayedTCPProxy(t, mr.Addr(), 120*time.Millisecond)
	srv, sshAddr, webAddr := startExposeE2EServer(t, Config{
		RedisURL: "redis://" + slowRedisAddr, EdgeAddr: freeEdgeAddr(t),
		exposeGraceWindow: 5 * time.Second, exposeSessionForwardWait: 60 * time.Millisecond,
	})
	signer, key := mintSigner(t)
	room := mustCreateRoom(t, srv, key)
	c := dialSSHAs(t, sshAddr, "expose", signer)

	type listenRes struct {
		ln  net.Listener
		err error
	}
	listenCh := make(chan listenRes, 1)
	go func() { ln, err := c.Listen("tcp", "xregion:80"); listenCh <- listenRes{ln, err} }()

	sess, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	stdout, _ := sess.StdoutPipe()
	if err := sess.Start(""); err != nil {
		t.Fatal(err)
	}

	lres := <-listenCh
	if lres.err != nil {
		t.Fatal(lres.err)
	}
	defer lres.ln.Close()
	startForwardedHTTPServer(t, lres.ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "cross-region-ok")
	}))

	banner, _ := readExposeBanner(t, stdout, 5*time.Second)
	label := mustExposeLabel(t, srv, room.ID, "xregion")
	if wantURL := "https://" + label + "." + testExposeDomain; !strings.Contains(banner, wantURL) {
		t.Fatalf("banner missing %q:\n%s", wantURL, banner)
	}
	mustExposeGet(t, webAddr, label+"."+testExposeDomain, "/", 200, "cross-region-ok")
}

// 9. Multi-route expose@ single-route takeover preserves healthy sibling routes
// and only closes sshConn once zero forwards remain.
func TestExposeE2EMultiRouteSingleRouteTakeover(t *testing.T) {
	t.Parallel()

	t.Run("same_edge_takeover_then_second_takeover", func(t *testing.T) {
		t.Parallel()
		srv, sshAddr, webAddr := startExposeE2EServer(t, Config{MetricsAddr: "127.0.0.1:0"})
		devSigner, devKey := mintSigner(t)
		room := mustCreateRoom(t, srv, devKey)

		c1 := dialSSHAs(t, sshAddr, "expose", devSigner)
		lnWeb1, err := c1.Listen("tcp", "web:80")
		if err != nil {
			t.Fatalf("c1 Listen web: %v", err)
		}
		t.Cleanup(func() { _ = lnWeb1.Close() })
		startForwardedHTTPServer(t, lnWeb1, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "c1-web")
		}))

		lnAPI1, err := c1.Listen("tcp", "api:80")
		if err != nil {
			t.Fatalf("c1 Listen api: %v", err)
		}
		t.Cleanup(func() { _ = lnAPI1.Close() })
		startForwardedHTTPServer(t, lnAPI1, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "c1-api")
		}))

		sess1, err := c1.NewSession()
		if err != nil {
			t.Fatalf("c1 NewSession: %v", err)
		}
		t.Cleanup(func() { _ = sess1.Close() })
		stdout1, err := sess1.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := sess1.Start(""); err != nil {
			t.Fatalf("sess1.Start: %v", err)
		}
		readExposeBanner(t, stdout1, 2*time.Second)

		webLabel := mustExposeLabel(t, srv, room.ID, "web")
		apiLabel := mustExposeLabel(t, srv, room.ID, "api")
		webHost := webLabel + "." + testExposeDomain
		apiHost := apiLabel + "." + testExposeDomain
		waitForRouteActive(t, srv, webLabel)
		waitForRouteActive(t, srv, apiLabel)
		mustExposeGet(t, webAddr, webHost, "/", 200, "c1-web")
		mustExposeGet(t, webAddr, apiHost, "/", 200, "c1-api")

		// A second connection takes over only "web"; "api" on c1 must remain healthy.
		c2, _ := openExposeTunnel(t, sshAddr, devSigner, "web:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "c2-web")
		}))
		waitForRouteActive(t, srv, webLabel)
		mustExposeGet(t, webAddr, webHost, "/", 200, "c2-web")

		if _, _, err := c1.SendRequest("keepalive@openssh.com", true, nil); err != nil {
			t.Fatalf("c1 closed after single-route takeover while sibling api remained active: %v", err)
		}
		if srv.Expose.Count() != 2 {
			t.Fatalf("Expose.Count() = %d, want 2", srv.Expose.Count())
		}
		mustExposeGet(t, webAddr, apiHost, "/", 200, "c1-api")
		mustExposeGet(t, webAddr, apiHost, "/second", 200, "c1-api")

		// Taking over the last remaining route ("api") must close c1 cleanly.
		c3, _ := openExposeTunnel(t, sshAddr, devSigner, "api:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "c3-api")
		}))
		waitSSHClosed(t, c1, "last remaining route taken over")
		waitForRouteActive(t, srv, apiLabel)
		mustExposeGet(t, webAddr, webHost, "/", 200, "c2-web")
		mustExposeGet(t, webAddr, apiHost, "/", 200, "c3-api")
		if srv.Expose.Count() != 2 {
			t.Fatalf("Expose.Count() = %d, want 2", srv.Expose.Count())
		}
		if _, _, err := c2.SendRequest("keepalive@openssh.com", true, nil); err != nil {
			t.Fatalf("c2 unexpectedly closed: %v", err)
		}
		if _, _, err := c3.SendRequest("keepalive@openssh.com", true, nil); err != nil {
			t.Fatalf("c3 unexpectedly closed: %v", err)
		}
	})

	t.Run("same_edge_takeover_then_member_revocation", func(t *testing.T) {
		t.Parallel()
		srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
		room := mustCreateRoom(t, srv, testKey(t))
		nodeSigner, nodeKey := mintSigner(t)
		mustAddNode(t, srv, room.ID, nodeKey, "worker-multi")

		c1 := dialSSHAs(t, sshAddr, "expose", nodeSigner)
		lnWeb1, err := c1.Listen("tcp", "web:80")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lnWeb1.Close() })
		startForwardedHTTPServer(t, lnWeb1, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "c1-web")
		}))
		lnAPI1, err := c1.Listen("tcp", "api:80")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lnAPI1.Close() })
		startForwardedHTTPServer(t, lnAPI1, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "c1-api")
		}))

		webLabel := mustExposeLabel(t, srv, room.ID, "web")
		apiLabel := mustExposeLabel(t, srv, room.ID, "api")
		webHost := webLabel + "." + testExposeDomain
		apiHost := apiLabel + "." + testExposeDomain
		waitForRouteActive(t, srv, webLabel)
		waitForRouteActive(t, srv, apiLabel)

		c2, _ := openExposeTunnel(t, sshAddr, nodeSigner, "web:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "c2-web")
		}))
		waitForRouteActive(t, srv, webLabel)
		mustExposeGet(t, webAddr, webHost, "/", 200, "c2-web")
		mustExposeGet(t, webAddr, apiHost, "/", 200, "c1-api")
		if _, _, err := c1.SendRequest("keepalive@openssh.com", true, nil); err != nil {
			t.Fatalf("c1 closed prematurely: %v", err)
		}

		// Revoking the member tears down all remaining routes and closes both connections.
		if err := srv.Mesh.RemoveNode(room.ID, "worker-multi"); err != nil {
			t.Fatal(err)
		}
		waitForTimeout(t, "all routes revoked", 3*time.Second, func() bool { return srv.Expose.Count() == 0 })
		waitSSHClosed(t, c1, "member revocation closes c1")
		waitSSHClosed(t, c2, "member revocation closes c2")
		mustExposeGet(t, webAddr, webHost, "/", 404, "")
		mustExposeGet(t, webAddr, apiHost, "/", 404, "")
	})

	t.Run("cross_edge_takeover_preserves_sibling", func(t *testing.T) {
		t.Parallel()
		p := startCrossEdgeExposePair(t)
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, p.edgeA, key)

		c1 := dialSSHAs(t, p.sshAddrA, "expose", signer)
		lnWeb1, err := c1.Listen("tcp", "web:80")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lnWeb1.Close() })
		startForwardedHTTPServer(t, lnWeb1, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "edgeA-web")
		}))
		lnAPI1, err := c1.Listen("tcp", "api:80")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lnAPI1.Close() })
		startForwardedHTTPServer(t, lnAPI1, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "edgeA-api")
		}))

		webLabel := mustExposeLabel(t, p.edgeA, room.ID, "web")
		apiLabel := mustExposeLabel(t, p.edgeA, room.ID, "api")
		webHost := webLabel + "." + testExposeDomain
		apiHost := apiLabel + "." + testExposeDomain
		waitForRouteActive(t, p.edgeA, webLabel)
		waitForRouteActive(t, p.edgeA, apiLabel)

		// Take over only "web" on edgeB; evicting "web" on edgeA must keep c1 and "api" alive.
		openExposeTunnel(t, p.sshAddrB, signer, "web:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "edgeB-web")
		}))
		waitForRouteActive(t, p.edgeB, webLabel)
		if !p.edgeA.Expose.RefreshLeases() {
			t.Fatal("edgeA.Expose.RefreshLeases() = false")
		}
		if p.edgeA.Expose.Count() != 1 || p.edgeB.Expose.Count() != 1 {
			t.Fatalf("counts = (A=%d B=%d), want (1, 1)", p.edgeA.Expose.Count(), p.edgeB.Expose.Count())
		}
		if _, _, err := c1.SendRequest("keepalive@openssh.com", true, nil); err != nil {
			t.Fatalf("c1 closed on cross-edge single-route eviction: %v", err)
		}
		mustExposeGet(t, p.webAddrA, webHost, "/", 200, "edgeB-web")
		mustExposeGet(t, p.webAddrA, apiHost, "/", 200, "edgeA-api")
		mustExposeGet(t, p.webAddrB, apiHost, "/", 200, "edgeA-api")

		// Taking over "api" on edgeB as well must close c1 once edgeA evicts it.
		openExposeTunnel(t, p.sshAddrB, signer, "api:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "edgeB-api")
		}))
		waitForRouteActive(t, p.edgeB, apiLabel)
		if !p.edgeA.Expose.RefreshLeases() {
			t.Fatal("edgeA.Expose.RefreshLeases() = false")
		}
		waitSSHClosed(t, c1, "cross-edge last route evicted")
		if p.edgeA.Expose.Count() != 0 || p.edgeB.Expose.Count() != 2 {
			t.Fatalf("counts = (A=%d B=%d), want (0, 2)", p.edgeA.Expose.Count(), p.edgeB.Expose.Count())
		}
		mustExposeGet(t, p.webAddrA, apiHost, "/", 200, "edgeB-api")
	})
}

func TestExposeCrossEdgeListAndRevokeE2E(t *testing.T) {
	t.Parallel()
	pair := startCrossEdgeExposePair(t)

	devSigner, devKey := mintSigner(t)
	room := mustCreateRoom(t, pair.edgeA, devKey)
	nodeSigner, nodeKey := mintSigner(t)
	mustAddNode(t, pair.edgeA, room.ID, nodeKey, "node-a")

	// Node A connects to Edge A and opens an interactive expose@ session for "fct".
	cOwner := dialSSHAs(t, pair.sshAddrA, "expose", nodeSigner)
	ln, err := cOwner.Listen("tcp", "fct:80")
	if err != nil {
		t.Fatalf("Listen fct on Edge A: %v", err)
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

	// Wait for room replication on Edge B, then list via Edge B.
	var listOut exposeRoomListOutput
	waitForTimeout(t, "Edge B sees fct in ls --json", 3*time.Second, func() bool {
		so, _, code := runSSH(t, dialSSHAs(t, pair.sshAddrB, "expose", devSigner), "ls --json")
		if code != 0 {
			return false
		}
		var out exposeRoomListOutput
		if json.Unmarshal([]byte(so), &out) != nil {
			return false
		}
		listOut = out
		return len(out.Routes) == 1 && out.Routes[0].Name == "fct"
	})
	if listOut.Routes[0].Owner != "node-a" || listOut.Routes[0].OwnerKind != "node" {
		t.Fatalf("Edge B ls --json route = %+v, want owner=node-a kind=node", listOut.Routes[0])
	}

	// Device revokes "fct" from Edge B -> Edge A session receives stderr notice and closes immediately.
	devName := room.Devices[0].Name
	rmOut, rmErr, rmCode := runSSH(t, dialSSHAs(t, pair.sshAddrB, "expose", devSigner), "rm fct")
	if rmCode != 0 || rmErr != "" || !strings.Contains(rmOut, "revoked expose route fct") {
		t.Fatalf("Edge B rm fct = (%d, out=%q, err=%q)", rmCode, rmOut, rmErr)
	}

	select {
	case werr := <-waitDone:
		if werr == nil {
			t.Fatal("expected revoked Edge A session to exit non-zero")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cross-edge expose.revoke to close Edge A session")
	}
	wantNotice := fmt.Sprintf(`tunn.sh: expose "fct" revoked by device %q`, devName)
	if !strings.Contains(ownerStderr.String(), wantNotice) {
		t.Fatalf("Edge A owner stderr = %q, want %q", ownerStderr.String(), wantNotice)
	}
	waitSSHClosed(t, cOwner, "cross-edge revoked owner conn")

	// Edge B ls --json is now empty.
	so, _, code := runSSH(t, dialSSHAs(t, pair.sshAddrB, "expose", devSigner), "ls --json")
	if code != 0 {
		t.Fatalf("post-revoke Edge B ls --json code = %d", code)
	}
	var emptyOut exposeRoomListOutput
	if err := json.Unmarshal([]byte(so), &emptyOut); err != nil {
		t.Fatal(err)
	}
	if len(emptyOut.Routes) != 0 {
		t.Fatalf("post-revoke routes = %+v, want empty", emptyOut.Routes)
	}
}

func startRouteStreamBackend(t *testing.T, ln net.Listener, prefix string) (sseRelease chan struct{}, wsClosed, sseClosed chan struct{}) {
	t.Helper()
	sseRelease = make(chan struct{})
	wsClosed = make(chan struct{})
	sseClosed = make(chan struct{})
	var wsOnce, sseOnce sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() {
			c.CloseNow()
			wsOnce.Do(func() { close(wsClosed) })
		}()
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), typ, append([]byte(prefix+":ws:"), data...)); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		defer sseOnce.Do(func() { close(sseClosed) })
		_, _ = fmt.Fprintf(w, "data: %s-1\n\n", prefix)
		fl.Flush()
		select {
		case <-sseRelease:
			_, _ = fmt.Fprintf(w, "data: %s-2\n\n", prefix)
			fl.Flush()
		case <-r.Context().Done():
		}
	})
	startForwardedHTTPServer(t, ln, mux)
	return sseRelease, wsClosed, sseClosed
}

func openActiveWSAndSSE(t *testing.T, webAddr, host, prefix string) (*websocket.Conn, *http.Response, *bufio.Reader) {
	t.Helper()
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn, _, err := websocket.Dial(dialCtx, "ws://"+webAddr+"/ws", &websocket.DialOptions{Host: host})
	if err != nil {
		t.Fatalf("websocket.Dial(%s): %v", host, err)
	}
	t.Cleanup(func() { _ = wsConn.CloseNow() })
	if err := wsConn.Write(dialCtx, websocket.MessageText, []byte("init")); err != nil {
		t.Fatalf("ws init write(%s): %v", host, err)
	}
	_, got, err := wsConn.Read(dialCtx)
	if err != nil || string(got) != prefix+":ws:init" {
		t.Fatalf("ws init echo(%s) = (%q, %v), want %q", host, string(got), err, prefix+":ws:init")
	}

	sseReq, err := http.NewRequest(http.MethodGet, "http://"+webAddr+"/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Host = host
	resp, err := (&http.Client{}).Do(sseReq)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE GET(%s) = (%v, %v)", host, resp, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	br := bufio.NewReader(resp.Body)
	line1, err := br.ReadString('\n')
	if err != nil || line1 != "data: "+prefix+"-1\n" {
		t.Fatalf("SSE(%s) line1 = (%q, %v), want data: %s-1\n", host, line1, err, prefix)
	}
	_, _ = br.ReadString('\n')
	return wsConn, resp, br
}

func assertStreamsTerminated(t *testing.T, name string, wsConn *websocket.Conn, sseBR *bufio.Reader, backendWSClosed, backendSSEClosed <-chan struct{}) {
	t.Helper()
	readCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := wsConn.Read(readCtx); err == nil {
		t.Fatalf("%s WS unexpectedly received message instead of closing", name)
	} else if readCtx.Err() != nil {
		t.Fatalf("%s WS did not terminate promptly: %v", name, err)
	}

	sseErrCh := make(chan error, 1)
	go func() {
		_, err := sseBR.ReadString('\n')
		sseErrCh <- err
	}()
	select {
	case err := <-sseErrCh:
		if err == nil {
			t.Fatalf("%s SSE unexpectedly received more data instead of terminating", name)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("%s SSE did not terminate promptly", name)
	}

	select {
	case <-backendWSClosed:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s backend WS handler did not observe channel close", name)
	}
	select {
	case <-backendSSEClosed:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s backend SSE handler did not observe channel close", name)
	}
}

func assertSiblingStreamsHealthy(t *testing.T, name string, wsConn *websocket.Conn, sseBR *bufio.Reader, sseRelease chan struct{}, prefix string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := wsConn.Write(ctx, websocket.MessageText, []byte("after-revoke")); err != nil {
		t.Fatalf("%s sibling WS write failed: %v", name, err)
	}
	_, got, err := wsConn.Read(ctx)
	if err != nil || string(got) != prefix+":ws:after-revoke" {
		t.Fatalf("%s sibling WS echo = (%q, %v), want %q", name, string(got), err, prefix+":ws:after-revoke")
	}
	close(sseRelease)
	line2, err := sseBR.ReadString('\n')
	if err != nil || line2 != "data: "+prefix+"-2\n" {
		t.Fatalf("%s sibling SSE line2 = (%q, %v), want data: %s-2\n", name, line2, err, prefix)
	}
}

// 10. Revoking or canceling a single route on a multi-route ssh -R connection
// tears down that route's active WS and SSE streams (locally and cross-edge)
// immediately while preserving sibling routes and keeping sshConn open.
func TestExposeE2ESingleRouteTeardownPreservesSiblingStreams(t *testing.T) {
	t.Parallel()

	t.Run("local_revoke", func(t *testing.T) {
		t.Parallel()
		srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, srv, key)

		c := dialSSHAs(t, sshAddr, "expose", signer)
		lnWeb, err := c.Listen("tcp", "web:80")
		if err != nil {
			t.Fatalf("Listen web: %v", err)
		}
		t.Cleanup(func() { _ = lnWeb.Close() })
		webRel, _, _ := startRouteStreamBackend(t, lnWeb, "web")

		lnAdmin, err := c.Listen("tcp", "admin:80")
		if err != nil {
			t.Fatalf("Listen admin: %v", err)
		}
		t.Cleanup(func() { _ = lnAdmin.Close() })
		_, adminWSClosed, adminSSEClosed := startRouteStreamBackend(t, lnAdmin, "admin")

		webLabel := mustExposeLabel(t, srv, room.ID, "web")
		adminLabel := mustExposeLabel(t, srv, room.ID, "admin")
		waitForRouteActive(t, srv, webLabel)
		waitForRouteActive(t, srv, adminLabel)

		webHost := webLabel + "." + testExposeDomain
		adminHost := adminLabel + "." + testExposeDomain

		webWS, _, webSSEBR := openActiveWSAndSSE(t, webAddr, webHost, "web")
		adminWS, _, adminSSEBR := openActiveWSAndSSE(t, webAddr, adminHost, "admin")

		// Revoke only "admin".
		found, err := srv.Expose.Revoke(context.Background(), room.ID, "admin", `device "tester"`)
		if err != nil || !found {
			t.Fatalf("Revoke(admin) = (%v, %v), want (true, nil)", found, err)
		}

		assertStreamsTerminated(t, "local-revoke-admin", adminWS, adminSSEBR, adminWSClosed, adminSSEClosed)
		mustExposeGet(t, webAddr, adminHost, "/", http.StatusNotFound, "")

		// Sibling "web" active WS & SSE and underlying SSH connection remain healthy.
		assertSiblingStreamsHealthy(t, "local-revoke-web", webWS, webSSEBR, webRel, "web")
		if _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); err != nil {
			t.Fatalf("sshConn closed after single-route revoke while web remained active: %v", err)
		}
	})

	t.Run("local_cancel_tcpip_forward", func(t *testing.T) {
		t.Parallel()
		srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, srv, key)

		c := dialSSHAs(t, sshAddr, "expose", signer)
		lnWeb, err := c.Listen("tcp", "web:80")
		if err != nil {
			t.Fatalf("Listen web: %v", err)
		}
		t.Cleanup(func() { _ = lnWeb.Close() })
		webRel, _, _ := startRouteStreamBackend(t, lnWeb, "web")

		lnAdmin, err := c.Listen("tcp", "admin:80")
		if err != nil {
			t.Fatalf("Listen admin: %v", err)
		}
		_, adminWSClosed, adminSSEClosed := startRouteStreamBackend(t, lnAdmin, "admin")

		webLabel := mustExposeLabel(t, srv, room.ID, "web")
		adminLabel := mustExposeLabel(t, srv, room.ID, "admin")
		waitForRouteActive(t, srv, webLabel)
		waitForRouteActive(t, srv, adminLabel)

		webHost := webLabel + "." + testExposeDomain
		adminHost := adminLabel + "." + testExposeDomain

		webWS, _, webSSEBR := openActiveWSAndSSE(t, webAddr, webHost, "web")
		adminWS, _, adminSSEBR := openActiveWSAndSSE(t, webAddr, adminHost, "admin")

		// Cancel only "admin" via OpenSSH cancel-tcpip-forward (lnAdmin.Close()).
		if err := lnAdmin.Close(); err != nil {
			t.Fatalf("lnAdmin.Close(): %v", err)
		}

		assertStreamsTerminated(t, "local-cancel-admin", adminWS, adminSSEBR, adminWSClosed, adminSSEClosed)
		mustExposeGet(t, webAddr, adminHost, "/", http.StatusNotFound, "")

		assertSiblingStreamsHealthy(t, "local-cancel-web", webWS, webSSEBR, webRel, "web")
		if _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); err != nil {
			t.Fatalf("sshConn closed after cancel-tcpip-forward while web remained active: %v", err)
		}
	})

	t.Run("cross_edge_revoke_and_cancel", func(t *testing.T) {
		t.Parallel()
		p := startCrossEdgeExposePair(t)
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, p.edgeB, key)

		// Single ssh -R connection to Edge B exposes web, admin, and admin2.
		c := dialSSHAs(t, p.sshAddrB, "expose", signer)
		lnWeb, err := c.Listen("tcp", "web:80")
		if err != nil {
			t.Fatalf("Listen web: %v", err)
		}
		t.Cleanup(func() { _ = lnWeb.Close() })
		webRel, _, _ := startRouteStreamBackend(t, lnWeb, "web")

		lnAdmin, err := c.Listen("tcp", "admin:80")
		if err != nil {
			t.Fatalf("Listen admin: %v", err)
		}
		t.Cleanup(func() { _ = lnAdmin.Close() })
		_, adminWSClosed, adminSSEClosed := startRouteStreamBackend(t, lnAdmin, "admin")

		lnAdmin2, err := c.Listen("tcp", "admin2:80")
		if err != nil {
			t.Fatalf("Listen admin2: %v", err)
		}
		_, admin2WSClosed, admin2SSEClosed := startRouteStreamBackend(t, lnAdmin2, "admin2")

		webLabel := mustExposeLabel(t, p.edgeB, room.ID, "web")
		adminLabel := mustExposeLabel(t, p.edgeB, room.ID, "admin")
		admin2Label := mustExposeLabel(t, p.edgeB, room.ID, "admin2")
		waitForRouteActive(t, p.edgeB, webLabel)
		waitForRouteActive(t, p.edgeB, adminLabel)
		waitForRouteActive(t, p.edgeB, admin2Label)

		for _, lbl := range []string{webLabel, adminLabel, admin2Label} {
			waitForTimeout(t, "edgeA sees remote lease "+lbl, 3*time.Second, func() bool {
				res, ok, err := p.edgeA.Expose.Lookup(lbl)
				return err == nil && ok && res.Local == nil && res.RemoteEdgeAddr == p.edgeAddrB
			})
		}

		webHost := webLabel + "." + testExposeDomain
		adminHost := adminLabel + "." + testExposeDomain
		admin2Host := admin2Label + "." + testExposeDomain

		// All public clients connect to Edge A -> cross-edge interedge -> Edge B.
		webWS, _, webSSEBR := openActiveWSAndSSE(t, p.webAddrA, webHost, "web")
		adminWS, _, adminSSEBR := openActiveWSAndSSE(t, p.webAddrA, adminHost, "admin")
		admin2WS, _, admin2SSEBR := openActiveWSAndSSE(t, p.webAddrA, admin2Host, "admin2")

		// 1. Cross-edge revoke of admin from Edge A -> terminates Edge A active WS & SSE for admin.
		found, err := p.edgeA.Expose.Revoke(context.Background(), room.ID, "admin", `device "remote-admin"`)
		if err != nil || !found {
			t.Fatalf("edgeA Revoke(admin) = (%v, %v), want (true, nil)", found, err)
		}
		assertStreamsTerminated(t, "cross-edge-revoke-admin", adminWS, adminSSEBR, adminWSClosed, adminSSEClosed)
		mustExposeGet(t, p.webAddrA, adminHost, "/", http.StatusNotFound, "")

		// 2. cancel-tcpip-forward for admin2 on Edge B -> terminates Edge A active WS & SSE for admin2.
		if err := lnAdmin2.Close(); err != nil {
			t.Fatalf("lnAdmin2.Close(): %v", err)
		}
		assertStreamsTerminated(t, "cross-edge-cancel-admin2", admin2WS, admin2SSEBR, admin2WSClosed, admin2SSEClosed)
		mustExposeGet(t, p.webAddrA, admin2Host, "/", http.StatusNotFound, "")

		// 3. Sibling web cross-edge WS & SSE and Edge B SSH connection remain completely unaffected.
		assertSiblingStreamsHealthy(t, "cross-edge-web", webWS, webSSEBR, webRel, "web")
		if _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); err != nil {
			t.Fatalf("Edge B sshConn closed after single-route revoke/cancel: %v", err)
		}
	})
}
