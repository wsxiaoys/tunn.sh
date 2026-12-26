package webproxy

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/exit"
)

func TestPACClassificationAndLeakFreeBody(t *testing.T) {
	cfg := PACConfig{
		ProxyAddr: "127.0.0.1:22880",
	}

	body := BuildPAC(cfg)
	forbidden := regexp.MustCompile(`isInNet|dnsResolve|isResolvable|myIpAddress`)
	if match := forbidden.FindString(body); match != "" {
		t.Fatalf("generated PAC contains forbidden resolver call %q:\n%s", match, body)
	}
	if strings.Contains(body, "22879") {
		t.Fatalf("PAC must never reference panel port 22879:\n%s", body)
	}
	if !strings.Contains(body, "PROXY 127.0.0.1:22880") {
		t.Fatalf("PAC should route *.tunn to unified proxy 22880:\n%s", body)
	}
	if strings.Contains(body, "isLocalIPv4") {
		t.Fatalf("PAC must be *.tunn-only without local-IP/exit logic:\n%s", body)
	}

	const (
		direct = "DIRECT"
		proxy  = "PROXY 127.0.0.1:22880"
	)

	cases := []struct {
		host string
		want string
	}{
		// *.tunn routes to unified proxy (22880)
		{"gpu.tunn", proxy},
		{"my-box.tunn", proxy},
		{"a.b.tunn", proxy},
		{"GPU.TUNN", proxy},
		{"Box.Tunn", proxy},
		{"gpu.tunn.", proxy},
		{"GPU.TUNN.", proxy},

		// Everything else stays DIRECT
		{"", direct},
		{".tunn", direct},
		{".tunn.", direct},
		{"tunn", direct},
		{"evil-tunn", direct},
		{"my.tunn.example.com", direct},
		{"intranet", direct},
		{"localhost", direct},
		{"app.localhost", direct},
		{"foo.local", direct},
		{"127.0.0.1", direct},
		{"10.0.0.1", direct},
		{"1.1.1.1", direct},
		{"::1", direct},
		{"2001:4860:4860::8888", direct},
		{"example.com", direct},
		{"api.github.com", direct},
		{"tunn.sh", direct},
	}

	for _, tc := range cases {
		if got := ClassifyPACHost(cfg, tc.host); got != tc.want {
			t.Errorf("ClassifyPACHost(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}

	// If node is available in PATH, execute the generated JS FindProxyForURL
	// directly to prove JS and Go classifications match on every case.
	if nodeBin, err := exec.LookPath("node"); err == nil {
		hosts := make([]string, len(cases))
		for i, tc := range cases {
			hosts[i] = tc.host
		}
		hostsJSON, _ := json.Marshal(hosts)
		script := body + "\n" +
			"var hosts = " + string(hostsJSON) + ";\n" +
			"var out = hosts.map(function(h) { return FindProxyForURL('http://' + h + '/', h); });\n" +
			"process.stdout.write(JSON.stringify(out));\n"
		cmd := exec.Command(nodeBin, "-e", script)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("node eval PAC JS failed: %v", err)
		}
		var results []string
		if err := json.Unmarshal(out, &results); err != nil {
			t.Fatalf("decode node PAC results: %v (raw=%q)", err, string(out))
		}
		if len(results) != len(cases) {
			t.Fatalf("node PAC results len = %d, want %d", len(results), len(cases))
		}
		for i, tc := range cases {
			if results[i] != tc.want {
				t.Errorf("JS FindProxyForURL(%q) = %q, want %q", tc.host, results[i], tc.want)
			}
		}
	}
}

func TestHandlerDialNodeIndependentOfWebEnabled(t *testing.T) {
	// Start an echo TCP server acting as the remote node's loopback service.
	nodeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen node service: %v", err)
	}
	defer nodeLn.Close()
	nodePort := nodeLn.Addr().(*net.TCPAddr).Port

	go func() {
		for {
			c, err := nodeLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	h, err := NewHandler(Config{
		Addr:  "127.0.0.1:22879",
		spawn: (&fakeSpawner{}).spawn,
	}, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer h.Close()

	// Disable HTTP browser proxy forwarding: DialNode MUST still work.
	h.SetEnabled(false)
	conn, err := h.DialNode(context.Background(), "gpu", nodePort)
	if err != nil {
		t.Fatalf("DialNode while disabled failed: %v", err)
	}
	_, _ = io.WriteString(conn, "hello-node")
	got := make([]byte, len("hello-node"))
	_, err = io.ReadFull(conn, got)
	_ = conn.Close()
	if err != nil || string(got) != "hello-node" {
		t.Fatalf("DialNode echo = (%q, %v), want (hello-node, nil)", string(got), err)
	}

	// Invalid node names / ports are rejected.
	if _, err := h.DialNode(context.Background(), "a.b", nodePort); err == nil {
		t.Errorf("DialNode(a.b) succeeded, want invalid node name error")
	}
	if _, err := h.DialNode(context.Background(), "gpu", 0); err == nil {
		t.Errorf("DialNode(port=0) succeeded, want invalid port error")
	}

	// PAC always targets PACProxyAddr (22880) with *.tunn-only rules under concurrency.
	h.SetPACProxyAddr("127.0.0.1:22880")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, PACPath, nil))
	if !strings.Contains(rec.Body.String(), "PROXY 127.0.0.1:22880") || strings.Contains(rec.Body.String(), "isLocalIPv4") {
		t.Fatalf("PAC should be *.tunn-only targeting 22880, got:\n%s", rec.Body.String())
	}

	// Concurrent SetPACProxyAddr and GET /proxy.pac must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				h.SetPACProxyAddr("127.0.0.1:22880")
				r := httptest.NewRecorder()
				h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, PACPath, nil))
				if r.Code != http.StatusOK {
					t.Errorf("concurrent GET /proxy.pac status = %d", r.Code)
				}
			}
		}(i)
	}
	wg.Wait()
}

// TestMixedProxyRoutesTunnThroughWebProxyDialNode proves end-to-end over
// loopback that an HTTP proxy request for <node>.tunn:<port> sent to the 22880
// MixedServer reaches the webproxy node pool via injected Handler.DialNode
// (even while browser proxy is disabled and no exit node is selected), while
// public hosts route through exit.Client.
func TestMixedProxyRoutesTunnThroughWebProxyDialNode(t *testing.T) {
	// Start an HTTP server representing a service on a remote room node's loopback.
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "from-node-pool")
	}))
	defer nodeSrv.Close()
	nodePort := nodeSrv.Listener.Addr().(*net.TCPAddr).Port

	h, err := NewHandler(Config{
		Addr:  "127.0.0.1:22879",
		spawn: (&fakeSpawner{}).spawn,
	}, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer h.Close()
	// Browser proxy disabled: DialNode must still work for 22880.
	h.SetEnabled(false)

	exitClient := exit.NewClient(exit.ClientConfig{})
	defer exitClient.Close()

	mixed, err := exit.NewMixedServer(exit.MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: exitClient,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			return h.DialNode(ctx, node, int(port))
		},
	})
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := mixed.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- mixed.Serve(ln) }()
	t.Cleanup(func() {
		_ = mixed.Close()
		<-done
	})

	// 1. *.tunn:<port> over HTTP proxy on 22880 succeeds via Handler.DialNode.
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial mixed proxy: %v", err)
	}
	portStr := strconv.Itoa(nodePort)
	_, _ = io.WriteString(conn, "GET http://gpu.tunn:"+portStr+"/ HTTP/1.1\r\nHost: gpu.tunn:"+portStr+"\r\nConnection: close\r\n\r\n")
	raw, _ := io.ReadAll(conn)
	_ = conn.Close()
	if !strings.Contains(string(raw), "200 OK") || !strings.Contains(string(raw), "from-node-pool") {
		t.Fatalf("mixed proxy *.tunn response = %q, want 200 OK + from-node-pool", string(raw))
	}

	// 2. Public host fails cleanly with 502 since no exit node is selected.
	conn2, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial mixed proxy: %v", err)
	}
	_, _ = io.WriteString(conn2, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	raw2, _ := io.ReadAll(conn2)
	_ = conn2.Close()
	if !strings.Contains(string(raw2), "502 Bad Gateway") {
		t.Fatalf("mixed proxy public host without exit = %q, want 502", string(raw2))
	}
}

// TestMixedProxyTunnHTTPHandlerPreservesRewritePromptAndUpgrade proves that
// wiring webproxy.Handler callbacks (DialTunn, ShouldRewriteTunn,
// OnTunnHTTPResponse, OnTunnHostRejected, FormatTunnHTTPError) into
// exit.MixedServer preserves Host-header rewriting, X-Tunn-Rewrite-Host,
// RecentOrigins, OnHostRejected prompts, and WebSocket Upgrade on the unified
// 22880 proxy.
func TestMixedProxyTunnHTTPHandlerPreservesRewritePromptAndUpgrade(t *testing.T) {
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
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
			_, _ = brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nX-Seen-Host: " + r.Host + "\r\n\r\n")
			_ = brw.Flush()
			_, _ = io.Copy(c, brw)
			return
		}
		if r.URL.Path == "/reject" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "Blocked request. This host (\"gpu.tunn\") is not allowed.")
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "host="+r.Host)
	}))
	defer nodeSrv.Close()
	nodePort := nodeSrv.Listener.Addr().(*net.TCPAddr).Port
	portStr := strconv.Itoa(nodePort)

	var promptedOrigin string
	h, err := NewHandler(Config{
		Addr:  "127.0.0.1:22879",
		spawn: (&fakeSpawner{}).spawn,
		OnHostRejected: func(hr HostRejection) string {
			promptedOrigin = hr.Origin
			return "http://127.0.0.1:22879/?rewrite_prompt=test123"
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer h.Close()

	exitClient := exit.NewClient(exit.ClientConfig{})
	defer exitClient.Close()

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
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := mixed.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- mixed.Serve(ln) }()
	t.Cleanup(func() {
		_ = mixed.Close()
		<-done
	})

	// 1. With rewrite OFF, a dev-server 403 triggers OnHostRejected and attaches Refresh header.
	conn1, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial mixed: %v", err)
	}
	_, _ = io.WriteString(conn1, "GET http://gpu.tunn:"+portStr+"/reject HTTP/1.1\r\nHost: gpu.tunn:"+portStr+"\r\nAccept: text/html\r\nSec-Fetch-Mode: navigate\r\nSec-Fetch-Dest: document\r\nConnection: close\r\n\r\n")
	resp1, err := http.ReadResponse(bufio.NewReader(conn1), nil)
	if err != nil {
		_ = conn1.Close()
		t.Fatalf("ReadResponse 1: %v", err)
	}
	_, _ = io.ReadAll(resp1.Body)
	resp1.Body.Close()
	_ = conn1.Close()
	if resp1.StatusCode != http.StatusForbidden {
		t.Fatalf("reject status = %d, want 403", resp1.StatusCode)
	}
	if got := resp1.Header.Get("Refresh"); !strings.Contains(got, "rewrite_prompt=test123") {
		t.Fatalf("Refresh header = %q, want rewrite_prompt=test123", got)
	}
	if promptedOrigin != "gpu.tunn:"+portStr {
		t.Fatalf("promptedOrigin = %q, want gpu.tunn:%s", promptedOrigin, portStr)
	}

	// 2. Enable Host rewrite -> upstream sees localhost:<port>, response has X-Tunn-Rewrite-Host, RecentOrigins updated.
	h.SetRewriteRules(map[string]bool{"gpu.tunn:" + portStr: true})
	conn2, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial mixed 2: %v", err)
	}
	_, _ = io.WriteString(conn2, "GET http://gpu.tunn:"+portStr+"/ok HTTP/1.1\r\nHost: gpu.tunn:"+portStr+"\r\nConnection: close\r\n\r\n")
	resp2, err := http.ReadResponse(bufio.NewReader(conn2), nil)
	if err != nil {
		_ = conn2.Close()
		t.Fatalf("ReadResponse 2: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	_ = conn2.Close()
	if resp2.StatusCode != http.StatusOK || string(body2) != "host=localhost:"+portStr {
		t.Fatalf("rewrite resp = (%d, %q), want (200, host=localhost:%s)", resp2.StatusCode, string(body2), portStr)
	}
	if got := resp2.Header.Get("X-Tunn-Rewrite-Host"); got != "localhost:"+portStr {
		t.Fatalf("X-Tunn-Rewrite-Host = %q, want localhost:%s", got, portStr)
	}
	if recents := h.RecentOrigins(); len(recents) == 0 || recents[0].Origin != "gpu.tunn:"+portStr || recents[0].LastStatus != 200 {
		t.Fatalf("RecentOrigins = %+v, want gpu.tunn:%s status 200", recents, portStr)
	}

	// 3. WebSocket Upgrade through 22880 preserves 101 handshake, Host rewrite, and bidirectional stream.
	conn3, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial mixed 3: %v", err)
	}
	defer conn3.Close()
	_, _ = io.WriteString(conn3, "GET http://gpu.tunn:"+portStr+"/ws HTTP/1.1\r\nHost: gpu.tunn:"+portStr+"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	br3 := bufio.NewReader(conn3)
	resp3, err := http.ReadResponse(br3, nil)
	if err != nil {
		t.Fatalf("ReadResponse 3: %v", err)
	}
	if resp3.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade status = %d, want 101", resp3.StatusCode)
	}
	if got := resp3.Header.Get("X-Seen-Host"); got != "localhost:"+portStr {
		t.Fatalf("upgrade X-Seen-Host = %q, want localhost:%s", got, portStr)
	}
	_, _ = io.WriteString(conn3, "ping-ws")
	buf := make([]byte, len("ping-ws"))
	if _, err := io.ReadFull(br3, buf); err != nil || string(buf) != "ping-ws" {
		t.Fatalf("ws echo = (%q, %v), want (ping-ws, nil)", string(buf), err)
	}
}
