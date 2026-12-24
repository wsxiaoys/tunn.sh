package webproxy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestRewriteHTTPAndPolicyPrecedence(t *testing.T) {
	t.Parallel()

	type seen struct {
		Host    string `json:"host"`
		Origin  string `json:"origin"`
		Referer string `json:"referer"`
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			w.Header().Set("Location", "http://"+r.Host+"/after?ok=1")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(seen{
			Host:    r.Host,
			Origin:  r.Header.Get("Origin"),
			Referer: r.Header.Get("Referer"),
		})
	}))
	defer backend.Close()
	_, portStr, _ := net.SplitHostPort(backend.Listener.Addr().String())

	sp := &fakeSpawner{}
	srv, err := Start(Config{
		Addr:  "127.0.0.1:0",
		spawn: sp.spawn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := proxyClient(srv.Addr())
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	origin := "laptop.tunn:" + portStr

	doEcho := func(t *testing.T, targetHost, hdrOrigin, hdrReferer string) (seen, http.Header) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+targetHost+"/echo", nil)
		if err != nil {
			t.Fatal(err)
		}
		if hdrOrigin != "" {
			req.Header.Set("Origin", hdrOrigin)
		}
		if hdrReferer != "" {
			req.Header.Set("Referer", hdrReferer)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var got seen
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		return got, resp.Header
	}

	// Default off: Host untouched, no X-Tunn-Rewrite-Host header.
	got, hdrs := doEcho(t, origin, "http://"+origin, "http://"+origin+"/page")
	if got.Host != origin {
		t.Fatalf("off: Host = %q, want %q", got.Host, origin)
	}
	if hdrs.Get("X-Tunn-Rewrite-Host") != "" {
		t.Fatalf("off: unexpected X-Tunn-Rewrite-Host = %q", hdrs.Get("X-Tunn-Rewrite-Host"))
	}

	// Enable per-origin: Host, same-origin Origin/Referer, and Location rewritten.
	srv.handler.SetRewriteRules(map[string]bool{origin: true})
	got, hdrs = doEcho(t, origin, "http://"+origin, "http://"+origin+"/page?a=1")
	wantLH := "localhost:" + portStr
	if got.Host != wantLH {
		t.Fatalf("on: Host = %q, want %q", got.Host, wantLH)
	}
	if got.Origin != "http://"+wantLH {
		t.Fatalf("on: Origin = %q, want %q", got.Origin, "http://"+wantLH)
	}
	if got.Referer != "http://"+wantLH+"/page?a=1" {
		t.Fatalf("on: Referer = %q, want %q", got.Referer, "http://"+wantLH+"/page?a=1")
	}
	if hdrs.Get("X-Tunn-Rewrite-Host") != wantLH {
		t.Fatalf("on: X-Tunn-Rewrite-Host = %q, want %q", hdrs.Get("X-Tunn-Rewrite-Host"), wantLH)
	}

	// Third-party Origin/Referer preserved.
	got, _ = doEcho(t, origin, "https://evil.example", "https://evil.example/x")
	if got.Origin != "https://evil.example" || got.Referer != "https://evil.example/x" {
		t.Fatalf("third-party headers mutated: %+v", got)
	}

	// Location redirect from localhost:<port> rewritten back to laptop.tunn:<port>.
	redirResp, err := client.Get("http://" + origin + "/redirect")
	if err != nil {
		t.Fatal(err)
	}
	redirResp.Body.Close()
	if loc := redirResp.Header.Get("Location"); loc != "http://"+origin+"/after?ok=1" {
		t.Fatalf("Location = %q, want %q", loc, "http://"+origin+"/after?ok=1")
	}

	// Wildcard "*" enabled, but explicit per-origin false overrides it.
	srv.handler.SetRewriteRules(map[string]bool{
		"*":    true,
		origin: false,
	})
	got, hdrs = doEcho(t, origin, "http://"+origin, "")
	if got.Host != origin || hdrs.Get("X-Tunn-Rewrite-Host") != "" {
		t.Fatalf("explicit false override failed: host=%q hdr=%q", got.Host, hdrs.Get("X-Tunn-Rewrite-Host"))
	}
	otherOrigin := "dev.tunn:" + portStr
	got, hdrs = doEcho(t, otherOrigin, "http://"+otherOrigin, "")
	if got.Host != wantLH || hdrs.Get("X-Tunn-Rewrite-Host") != wantLH {
		t.Fatalf("wildcard true failed for %s: host=%q hdr=%q", otherOrigin, got.Host, hdrs.Get("X-Tunn-Rewrite-Host"))
	}
}

func TestRewriteWebSocketUpgrade(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())

	gotReqCh := make(chan *http.Request, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		gotReqCh <- req
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		buf := make([]byte, 4)
		if _, err := io.ReadFull(br, buf); err == nil {
			_, _ = c.Write([]byte("pong"))
		}
	}()

	sp := &fakeSpawner{}
	srv, err := Start(Config{
		Addr:         "127.0.0.1:0",
		RewriteRules: map[string]bool{"*": true},
		spawn:        sp.spawn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	origin := "laptop.tunn:" + portStr
	raw := fmt.Sprintf("GET http://%s/ws HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nOrigin: http://%s\r\nReferer: http://%s/app\r\n\r\n",
		origin, origin, origin, origin)
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(br, reply); err != nil {
		t.Fatal(err)
	}
	if string(reply) != "pong" {
		t.Fatalf("ws reply = %q, want pong", string(reply))
	}

	gotReq := <-gotReqCh
	wantLH := "localhost:" + portStr
	if gotReq.Host != wantLH {
		t.Fatalf("upgrade Host = %q, want %q", gotReq.Host, wantLH)
	}
	if got := gotReq.Header.Get("Origin"); got != "http://"+wantLH {
		t.Fatalf("upgrade Origin = %q, want %q", got, "http://"+wantLH)
	}
	if got := gotReq.Header.Get("Referer"); got != "http://"+wantLH+"/app" {
		t.Fatalf("upgrade Referer = %q, want %q", got, "http://"+wantLH+"/app")
	}
}

func TestConnectOpaquePassthroughWhenRewriteEnabled(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())

	gotPayload := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 16)
		n, _ := c.Read(buf)
		gotPayload <- string(buf[:n])
		_, _ = c.Write([]byte("ok"))
	}()

	sp := &fakeSpawner{}
	srv, err := Start(Config{
		Addr:         "127.0.0.1:0",
		RewriteRules: map[string]bool{"*": true},
		spawn:        sp.spawn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	target := "laptop.tunn:" + portStr
	_, _ = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "200") {
		t.Fatalf("CONNECT response = %q, err=%v", line, err)
	}
	// Drain empty header line.
	_, _ = br.ReadString('\n')

	// Send opaque bytes (not rewritten even if it looks like HTTP/TLS).
	_, _ = io.WriteString(conn, "\x16\x03\x01opaque")
	reply := make([]byte, 2)
	if _, err := io.ReadFull(br, reply); err != nil {
		t.Fatal(err)
	}
	if string(reply) != "ok" {
		t.Fatalf("reply = %q, want ok", string(reply))
	}
	if got := <-gotPayload; got != "\x16\x03\x01opaque" {
		t.Fatalf("CONNECT payload mutated: %q", got)
	}
}

func TestRecentOriginsLRU(t *testing.T) {
	t.Parallel()

	h, err := NewHandler(Config{Addr: "127.0.0.1:22879", spawn: (&fakeSpawner{}).spawn}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	for i := 1; i <= 25; i++ {
		h.recordRecentOrigin("node"+strconv.Itoa(i)+".tunn:3000", 200)
	}
	got := h.RecentOrigins()
	if len(got) != maxRecentOrigins {
		t.Fatalf("len(RecentOrigins) = %d, want %d", len(got), maxRecentOrigins)
	}
	if got[0].Origin != "node25.tunn:3000" {
		t.Fatalf("most recent = %q, want node25.tunn:3000", got[0].Origin)
	}
	if got[len(got)-1].Origin != "node6.tunn:3000" {
		t.Fatalf("oldest kept = %q, want node6.tunn:3000", got[len(got)-1].Origin)
	}

	// Re-visiting an existing origin promotes it to the front and updates status.
	h.recordRecentOrigin("node10.tunn:3000", 403)
	got = h.RecentOrigins()
	if got[0].Origin != "node10.tunn:3000" || got[0].LastStatus != 403 {
		t.Fatalf("promoted entry = %+v, want node10.tunn:3000 status 403", got[0])
	}
}

func TestHostRejectionRefreshPrompt(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		status   = http.StatusForbidden
		ct       = "text/plain; charset=utf-8"
		ce       = ""
		respBody = ""
	)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st, cType, cEnc, b := status, ct, ce, respBody
		mu.Unlock()
		if cType != "" {
			w.Header().Set("Content-Type", cType)
		}
		if cEnc != "" {
			w.Header().Set("Content-Encoding", cEnc)
		}
		w.WriteHeader(st)
		_, _ = io.WriteString(w, b)
	}))
	defer backend.Close()
	_, portStr, _ := net.SplitHostPort(backend.Listener.Addr().String())

	var (
		rejMu sync.Mutex
		rejs  []HostRejection
	)
	sp := &fakeSpawner{}
	srv, err := Start(Config{
		Addr:  "127.0.0.1:0",
		spawn: sp.spawn,
		OnHostRejected: func(hr HostRejection) string {
			rejMu.Lock()
			rejs = append(rejs, hr)
			rejMu.Unlock()
			return "http://127.0.0.1:22879/?rewrite_prompt=abc123"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := proxyClient(srv.Addr())
	origin := "laptop.tunn:" + portStr

	setResp := func(st int, cType, cEnc, b string) {
		mu.Lock()
		status, ct, ce, respBody = st, cType, cEnc, b
		mu.Unlock()
	}

	// Positive cases: Vite, webpack, Django, Rails, generic + body > 8KB preserved verbatim.
	tail := strings.Repeat("x", 10000)
	for _, tc := range []struct {
		name string
		st   int
		ct   string
		body string
	}{
		{"vite", 403, "text/plain", `Blocked request. This host ("laptop.tunn") is not allowed. To allow this host, add "laptop.tunn" to server.allowedHosts.` + tail},
		{"webpack", 400, "text/plain", "Invalid Host header"},
		{"django", 400, "text/html", "<h1>DisallowedHost at /</h1><p>Invalid HTTP_HOST header: 'laptop.tunn'.</p>"},
		{"rails", 403, "text/html", "<h1>Blocked hosts: laptop.tunn</h1>"},
		{"generic", 421, "text/plain", "Host header is not allowed"},
	} {
		t.Run("trigger_"+tc.name, func(t *testing.T) {
			setResp(tc.st, tc.ct, "", tc.body)
			req, _ := http.NewRequest(http.MethodGet, "http://"+origin+"/app?q=1", nil)
			req.Header.Set("Sec-Fetch-Dest", "document")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			gotBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			if resp.StatusCode != tc.st {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.st)
			}
			if string(gotBody) != tc.body {
				t.Fatalf("body length = %d, want %d (must be verbatim)", len(gotBody), len(tc.body))
			}
			if got := resp.Header.Get("Refresh"); got != "3; url=http://127.0.0.1:22879/?rewrite_prompt=abc123" {
				t.Fatalf("Refresh = %q, want prompt redirect", got)
			}
			if got := resp.Header.Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
		})
	}

	// Positive case for plain http://*.tunn browser navigation where browsers
	// omit Sec-Fetch-* headers and send Accept: text/html.
	t.Run("trigger_accept_html_without_sec_fetch", func(t *testing.T) {
		setResp(403, "text/plain", "", `Blocked request. This host ("laptop.tunn") is not allowed.`)
		req, _ := http.NewRequest(http.MethodGet, "http://"+origin+"/app?q=1", nil)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Refresh"); got != "3; url=http://127.0.0.1:22879/?rewrite_prompt=abc123" {
			t.Fatalf("Refresh = %q, want prompt redirect", got)
		}
	})

	// Verify captured rejection metadata.
	rejMu.Lock()
	last := rejs[len(rejs)-1]
	rejMu.Unlock()
	if last.Origin != origin || last.URL != "http://"+origin+"/app?q=1" {
		t.Fatalf("last HostRejection = %+v", last)
	}

	// Negative cases: none of these should set Refresh.
	setResp(403, "text/plain", "", `Blocked request. This host ("laptop.tunn") is not allowed.`)

	t.Run("no_trigger_on_post", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "http://"+origin+"/app", nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.Header.Get("Refresh") != "" {
			t.Fatalf("POST triggered Refresh: %q", resp.Header.Get("Refresh"))
		}
	})

	t.Run("no_trigger_on_fetch_subresource", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+origin+"/api", nil)
		req.Header.Set("Sec-Fetch-Dest", "empty")
		req.Header.Set("Accept", "text/html")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.Header.Get("Refresh") != "" {
			t.Fatalf("subresource triggered Refresh: %q", resp.Header.Get("Refresh"))
		}
	})

	t.Run("no_trigger_on_cors_accept_html", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+origin+"/api", nil)
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Accept", "text/html")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.Header.Get("Refresh") != "" {
			t.Fatalf("cors triggered Refresh: %q", resp.Header.Get("Refresh"))
		}
	})

	t.Run("no_trigger_on_gzip_or_json_or_non_matching_body", func(t *testing.T) {
		for _, tc := range []struct {
			st   int
			ct   string
			ce   string
			body string
		}{
			{403, "text/plain", "gzip", "Invalid Host header"},
			{403, "application/json", "", `{"error":"Invalid Host header"}`},
			{404, "text/plain", "", "Invalid Host header"},
			{403, "text/plain", "", "Forbidden: you need to log in"},
		} {
			setResp(tc.st, tc.ct, tc.ce, tc.body)
			req, _ := http.NewRequest(http.MethodGet, "http://"+origin+"/", nil)
			req.Header.Set("Sec-Fetch-Dest", "document")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.Header.Get("Refresh") != "" {
				t.Fatalf("case %+v triggered Refresh: %q", tc, resp.Header.Get("Refresh"))
			}
		}
	})

	t.Run("no_trigger_when_explicit_false_override", func(t *testing.T) {
		setResp(403, "text/plain", "", "Invalid Host header")
		srv.handler.SetRewriteRules(map[string]bool{origin: false})
		req, _ := http.NewRequest(http.MethodGet, "http://"+origin+"/", nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.Header.Get("Refresh") != "" {
			t.Fatalf("explicit false override still triggered Refresh: %q", resp.Header.Get("Refresh"))
		}
	})
}

func TestShouldRewriteHost(t *testing.T) {
	t.Parallel()

	h, err := NewHandler(Config{
		RewriteRules: map[string]bool{
			"*":              true,
			"hel1.tunn:6420": false,
		},
	}, http.NotFoundHandler())
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer h.Close()

	cases := []struct {
		host string
		port int
		want bool
	}{
		{"gpu.tunn", 5173, true},
		{" GPU.TUNN. ", 5173, true},
		{"hel1.tunn", 6420, false},
		{" HEL1.TUNN. ", 6420, false},
		{"hel1.tunn", 3000, true},
		{"example.com", 80, false},
		{"a.b.tunn", 80, false},
		{"gpu.tunn", 0, false},
		{"gpu.tunn", 65536, false},
	}
	for _, tc := range cases {
		if got := h.ShouldRewriteHost(tc.host, tc.port); got != tc.want {
			t.Errorf("ShouldRewriteHost(%q, %d) = %v, want %v", tc.host, tc.port, got, tc.want)
		}
	}
}
