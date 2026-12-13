package socks

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/httprewrite"
)

func TestNormalizeRewriteOriginAndShouldRewrite(t *testing.T) {
	t.Parallel()

	srv, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	srv.SetRewriteHosts([]string{
		"  Laptop.TUNN:5173  ",
		"http://dev.tunn",
		"http://Box.Tunn:080",
		"https://ignored.tunn:5173",
		"a.b.tunn:5173",
		"-bad.tunn:5173",
		".tunn:5173",
		"example.com:5173",
		"laptop.tunn:0",
		"laptop.tunn:65536",
		"laptop.tunn:notaport",
		"",
	})

	cases := []struct {
		host string
		port string
		want bool
	}{
		{"laptop.tunn", "5173", true},
		{"LAPTOP.TUNN.", "5173", true},
		{"laptop.tunn", "8080", false},
		{"dev.tunn", "80", true},
		{"dev.tunn", "", true},
		{"box.tunn", "80", true},
		{"ignored.tunn", "5173", false},
		{"a.b.tunn", "5173", false},
		{"example.com", "5173", false},
	}
	for _, tc := range cases {
		if got := srv.shouldRewriteHost(tc.host, tc.port); got != tc.want {
			t.Errorf("shouldRewriteHost(%q, %q) = %v, want %v", tc.host, tc.port, got, tc.want)
		}
	}

	// Clearing removes all entries.
	srv.SetRewriteHosts(nil)
	if srv.shouldRewriteHost("laptop.tunn", "5173") {
		t.Fatal("shouldRewriteHost still true after clearing")
	}
}

func TestRewriteHeadersDefaultPortAndCustomPort(t *testing.T) {
	t.Parallel()

	t.Run("default_port_80", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "http://laptop.tunn/app", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", "http://Laptop.TUNN")
		req.Header.Set("Referer", "http://laptop.tunn:80/login?next=/app")

		httprewrite.RewriteRequestHeaders(req, "laptop.tunn", "80")
		if req.Host != "localhost" {
			t.Fatalf("Host = %q, want %q", req.Host, "localhost")
		}
		if got := req.Header.Get("Origin"); got != "http://localhost" {
			t.Fatalf("Origin = %q, want %q", got, "http://localhost")
		}
		if got := req.Header.Get("Referer"); got != "http://localhost/login?next=/app" {
			t.Fatalf("Referer = %q, want %q", got, "http://localhost/login?next=/app")
		}

		for _, loc := range []string{"http://localhost/dash", "http://localhost:80/dash", "http://127.0.0.1/dash"} {
			resp := &http.Response{Header: http.Header{"Location": {loc}}}
			httprewrite.RewriteResponseHeaders(resp, "laptop.tunn", "80")
			if got := resp.Header.Get("Location"); got != "http://laptop.tunn/dash" {
				t.Fatalf("Location(%q) -> %q, want %q", loc, got, "http://laptop.tunn/dash")
			}
		}
	})

	t.Run("custom_port_and_third_party_preserved", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "http://laptop.tunn:5173/api", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", "https://evil.com")
		req.Header.Set("Referer", "https://evil.com/x")

		httprewrite.RewriteRequestHeaders(req, "laptop.tunn", "5173")
		if req.Host != "localhost:5173" {
			t.Fatalf("Host = %q, want %q", req.Host, "localhost:5173")
		}
		if got := req.Header.Get("Origin"); got != "https://evil.com" {
			t.Fatalf("third-party Origin mutated to %q", got)
		}
		if got := req.Header.Get("Referer"); got != "https://evil.com/x" {
			t.Fatalf("third-party Referer mutated to %q", got)
		}

		// Same host but different port or https scheme must also NOT be rewritten.
		for _, hdr := range []string{"http://laptop.tunn:9999", "https://laptop.tunn:5173"} {
			r2, _ := http.NewRequest(http.MethodGet, "http://laptop.tunn:5173/", nil)
			r2.Header.Set("Origin", hdr)
			r2.Header.Set("Referer", hdr+"/p")
			httprewrite.RewriteRequestHeaders(r2, "laptop.tunn", "5173")
			if got := r2.Header.Get("Origin"); got != hdr {
				t.Fatalf("Origin %q mutated to %q", hdr, got)
			}
			if got := r2.Header.Get("Referer"); got != hdr+"/p" {
				t.Fatalf("Referer %q mutated to %q", hdr+"/p", got)
			}
		}

		// External or different-port Location must stay untouched.
		for _, loc := range []string{"https://example.com/auth", "http://localhost:9999/other", "https://localhost:5173/tls", "/relative"} {
			resp := &http.Response{Header: http.Header{"Location": {loc}}}
			httprewrite.RewriteResponseHeaders(resp, "laptop.tunn", "5173")
			if got := resp.Header.Get("Location"); got != loc {
				t.Fatalf("Location %q mutated to %q", loc, got)
			}
		}
	})
}

type observedHeaders struct {
	Host    string `json:"host"`
	Origin  string `json:"origin"`
	Referer string `json:"referer"`
	Path    string `json:"path"`
}

func startRewriteTestBackend(t *testing.T) (*httptest.Server, string, int) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(observedHeaders{
			Host:    r.Host,
			Origin:  r.Header.Get("Origin"),
			Referer: r.Header.Get("Referer"),
			Path:    r.URL.RequestURI(),
		})
	})
	mux.HandleFunc("/redir-localhost", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://localhost:"+r.URL.Query().Get("p")+"/login?next=/app", http.StatusFound)
	})
	mux.HandleFunc("/redir-127", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:"+r.URL.Query().Get("p")+"/login", http.StatusFound)
	})
	mux.HandleFunc("/redir-external", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/oauth", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return srv, portStr, portNum
}

func TestRewriteHostSOCKS5KeepAliveAndToggleAndReset(t *testing.T) {
	_, portStr, portNum := startRewriteTestBackend(t)

	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	_ = routeRelay(t, fn.addr)
	srv := startSocks(t, signer, []NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}})

	readObserved := func(br *bufio.Reader, req *http.Request) (*http.Response, observedHeaders) {
		t.Helper()
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		defer resp.Body.Close()
		var obs observedHeaders
		if err := json.NewDecoder(resp.Body).Decode(&obs); err != nil {
			t.Fatalf("decode observed headers: %v", err)
		}
		return resp, obs
	}

	// 1. Disabled by default: Host/Origin/Referer pass through untouched.
	{
		c, rep := via(t, srv, "laptop.tunn", portNum)
		if rep != repSuccess {
			t.Fatalf("CONNECT reply = %#x, want 0x00", rep)
		}
		br := bufio.NewReader(c)
		_, _ = fmt.Fprintf(c, "GET /echo HTTP/1.1\r\nHost: laptop.tunn:%s\r\nOrigin: http://laptop.tunn:%s\r\nReferer: http://laptop.tunn:%s/page\r\nConnection: close\r\n\r\n", portStr, portStr, portStr)
		_, obs := readObserved(br, nil)
		if obs.Host != "laptop.tunn:"+portStr || obs.Origin != "http://laptop.tunn:"+portStr || obs.Referer != "http://laptop.tunn:"+portStr+"/page" {
			t.Fatalf("disabled rewrite mutated headers: %+v", obs)
		}
		_ = c.Close()
	}

	// 2. Enable rewrite for laptop.tunn:<port>. Exercise Keep-Alive (multiple requests on ONE SOCKS5 conn).
	srv.SetRewriteHosts([]string{"laptop.tunn:" + portStr})
	{
		c, rep := via(t, srv, "laptop.tunn", portNum)
		if rep != repSuccess {
			t.Fatalf("CONNECT reply = %#x, want 0x00", rep)
		}
		br := bufio.NewReader(c)

		// Request 1: same-origin Origin & Referer rewritten.
		_, _ = fmt.Fprintf(c, "GET /echo?n=1 HTTP/1.1\r\nHost: laptop.tunn:%s\r\nOrigin: http://laptop.tunn:%s\r\nReferer: http://laptop.tunn:%s/page?a=1\r\n\r\n", portStr, portStr, portStr)
		_, obs1 := readObserved(br, nil)
		wantLH := "localhost:" + portStr
		if obs1.Host != wantLH || obs1.Origin != "http://"+wantLH || obs1.Referer != "http://"+wantLH+"/page?a=1" {
			t.Fatalf("keep-alive req 1 = %+v, want Host=%q Origin=http://%s Referer=http://%s/page?a=1", obs1, wantLH, wantLH, wantLH)
		}

		// Request 2 on SAME connection: third-party Origin & Referer NOT rewritten.
		_, _ = fmt.Fprintf(c, "GET /echo?n=2 HTTP/1.1\r\nHost: laptop.tunn:%s\r\nOrigin: https://evil.com\r\nReferer: https://evil.com/x\r\n\r\n", portStr)
		_, obs2 := readObserved(br, nil)
		if obs2.Host != wantLH || obs2.Origin != "https://evil.com" || obs2.Referer != "https://evil.com/x" {
			t.Fatalf("keep-alive req 2 = %+v, want Host=%q and third-party headers preserved", obs2, wantLH)
		}

		// Request 3 on SAME connection: localhost Location rewritten back to laptop.tunn:<port>.
		_, _ = fmt.Fprintf(c, "GET /redir-localhost?p=%s HTTP/1.1\r\nHost: laptop.tunn:%s\r\n\r\n", portStr, portStr)
		resp3, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("req 3 ReadResponse: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp3.Body)
		_ = resp3.Body.Close()
		wantLoc := fmt.Sprintf("http://laptop.tunn:%s/login?next=/app", portStr)
		if got := resp3.Header.Get("Location"); got != wantLoc {
			t.Fatalf("redir-localhost Location = %q, want %q", got, wantLoc)
		}

		// Request 4 on SAME connection: 127.0.0.1 Location rewritten back to laptop.tunn:<port>.
		_, _ = fmt.Fprintf(c, "GET /redir-127?p=%s HTTP/1.1\r\nHost: laptop.tunn:%s\r\n\r\n", portStr, portStr)
		resp4, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("req 4 ReadResponse: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp4.Body)
		_ = resp4.Body.Close()
		wantLoc127 := fmt.Sprintf("http://laptop.tunn:%s/login", portStr)
		if got := resp4.Header.Get("Location"); got != wantLoc127 {
			t.Fatalf("redir-127 Location = %q, want %q", got, wantLoc127)
		}

		// Request 5 on SAME connection: external Location untouched.
		_, _ = fmt.Fprintf(c, "GET /redir-external HTTP/1.1\r\nHost: laptop.tunn:%s\r\nConnection: close\r\n\r\n", portStr)
		resp5, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("req 5 ReadResponse: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp5.Body)
		_ = resp5.Body.Close()
		if got := resp5.Header.Get("Location"); got != "https://example.com/oauth" {
			t.Fatalf("redir-external Location = %q, want https://example.com/oauth", got)
		}
		_ = c.Close()
	}

	// 3. Reset() must preserve rewriteHosts.
	if _, err := srv.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	{
		c, rep := via(t, srv, "laptop.tunn", portNum)
		if rep != repSuccess {
			t.Fatalf("CONNECT after Reset reply = %#x, want 0x00", rep)
		}
		br := bufio.NewReader(c)
		_, _ = fmt.Fprintf(c, "GET /echo HTTP/1.1\r\nHost: laptop.tunn:%s\r\nConnection: close\r\n\r\n", portStr)
		_, obs := readObserved(br, nil)
		if obs.Host != "localhost:"+portStr {
			t.Fatalf("Host after Reset = %q, want localhost:%s", obs.Host, portStr)
		}
		_ = c.Close()
	}

	// 4. Toggle OFF dynamically: Host is no longer rewritten.
	srv.SetRewriteHosts(nil)
	{
		c, rep := via(t, srv, "laptop.tunn", portNum)
		if rep != repSuccess {
			t.Fatalf("CONNECT after toggle off reply = %#x, want 0x00", rep)
		}
		br := bufio.NewReader(c)
		_, _ = fmt.Fprintf(c, "GET /echo HTTP/1.1\r\nHost: laptop.tunn:%s\r\nConnection: close\r\n\r\n", portStr)
		_, obs := readObserved(br, nil)
		if obs.Host != "laptop.tunn:"+portStr {
			t.Fatalf("Host after toggle off = %q, want laptop.tunn:%s", obs.Host, portStr)
		}
		_ = c.Close()
	}
}

func TestRewriteHostHTTPProxyPlainAndConnect(t *testing.T) {
	_, portStr, _ := startRewriteTestBackend(t)

	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	_ = routeRelay(t, fn.addr)
	srv := startSocks(t, signer, []NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}})
	srv.SetRewriteHosts([]string{"laptop.tunn:" + portStr})

	proxyURL := &url.URL{
		Scheme: "http",
		User:   url.UserPassword(srv.Username(), srv.Password()),
		Host:   srv.Addr(),
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Plain HTTP proxy: same-origin Origin & Referer rewritten.
	req, _ := http.NewRequest(http.MethodGet, "http://laptop.tunn:"+portStr+"/echo", nil)
	req.Header.Set("Origin", "http://laptop.tunn:"+portStr)
	req.Header.Set("Referer", "http://laptop.tunn:"+portStr+"/home")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("plain HTTP via proxy: %v", err)
	}
	var obs observedHeaders
	if err := json.NewDecoder(resp.Body).Decode(&obs); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	wantLH := "localhost:" + portStr
	if obs.Host != wantLH || obs.Origin != "http://"+wantLH || obs.Referer != "http://"+wantLH+"/home" {
		t.Fatalf("plain HTTP rewritten = %+v, want Host=%q Origin=http://%s Referer=http://%s/home", obs, wantLH, wantLH, wantLH)
	}

	// 2. Plain HTTP proxy: third-party Origin & Referer preserved.
	req2, _ := http.NewRequest(http.MethodGet, "http://laptop.tunn:"+portStr+"/echo", nil)
	req2.Header.Set("Origin", "https://evil.com")
	req2.Header.Set("Referer", "https://evil.com/x")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("plain HTTP third-party: %v", err)
	}
	var obs2 observedHeaders
	if err := json.NewDecoder(resp2.Body).Decode(&obs2); err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if obs2.Host != wantLH || obs2.Origin != "https://evil.com" || obs2.Referer != "https://evil.com/x" {
		t.Fatalf("plain HTTP third-party = %+v, want third-party preserved", obs2)
	}

	// 3. Plain HTTP proxy: Location rewrite (localhost & 127.0.0.1 rewritten, external untouched).
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/redir-localhost?p=" + portStr, "http://laptop.tunn:" + portStr + "/login?next=/app"},
		{"/redir-127?p=" + portStr, "http://laptop.tunn:" + portStr + "/login"},
		{"/redir-external", "https://example.com/oauth"},
	} {
		r, err := client.Get("http://laptop.tunn:" + portStr + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		if got := r.Header.Get("Location"); got != tc.want {
			t.Fatalf("GET %s Location = %q, want %q", tc.path, got, tc.want)
		}
	}

	// 4. HTTP CONNECT tunnel: HTTP/1.1 inside CONNECT also gets rewritten.
	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	auth := formatBasicProxyAuth(srv.Username(), srv.Password())
	_, _ = fmt.Fprintf(c, "CONNECT laptop.tunn:%s HTTP/1.1\r\nHost: laptop.tunn:%s\r\nProxy-Authorization: %s\r\n\r\n", portStr, portStr, auth)
	br := bufio.NewReader(c)
	cResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT response: %v", err)
	}
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", cResp.StatusCode)
	}
	_, _ = fmt.Fprintf(c, "GET /echo HTTP/1.1\r\nHost: laptop.tunn:%s\r\nOrigin: http://laptop.tunn:%s\r\nConnection: close\r\n\r\n", portStr, portStr)
	tResp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("CONNECT inner GET: %v", err)
	}
	var obs3 observedHeaders
	if err := json.NewDecoder(tResp.Body).Decode(&obs3); err != nil {
		t.Fatal(err)
	}
	_ = tResp.Body.Close()
	if obs3.Host != wantLH || obs3.Origin != "http://"+wantLH {
		t.Fatalf("CONNECT rewritten = %+v, want Host=%q Origin=http://%s", obs3, wantLH, wantLH)
	}
}

func startStrictOriginWSServer(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	wantHost := "localhost:" + portStr
	wantOrigin := "http://localhost:" + portStr

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if req.Host != wantHost || req.Header.Get("Origin") != wantOrigin {
					_, _ = fmt.Fprintf(conn, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
				_, _ = io.Copy(conn, br)
			}(conn)
		}
	}()
	return portStr, portNum
}

func TestRewriteHostWebSocketUpgradeSOCKS5AndHTTPProxy(t *testing.T) {
	portStr, portNum := startStrictOriginWSServer(t)

	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	_ = routeRelay(t, fn.addr)
	srv := startSocks(t, signer, []NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}})
	srv.SetRewriteHosts([]string{"laptop.tunn:" + portStr})

	verifyWSEcho := func(t *testing.T, c net.Conn, br *bufio.Reader) {
		t.Helper()
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("read 101 response: %v", err)
		}
		if resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("WS upgrade status = %d, want 101", resp.StatusCode)
		}
		payload := []byte("hello-ws-frame-12345")
		if _, err := c.Write(payload); err != nil {
			t.Fatalf("write WS payload: %v", err)
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(br, buf); err != nil {
			t.Fatalf("read echoed WS payload: %v", err)
		}
		if !bytes.Equal(buf, payload) {
			t.Fatalf("WS echo = %q, want %q", buf, payload)
		}
	}

	t.Run("socks5", func(t *testing.T) {
		c, rep := via(t, srv, "laptop.tunn", portNum)
		if rep != repSuccess {
			t.Fatalf("SOCKS5 CONNECT reply = %#x, want 0x00", rep)
		}
		defer c.Close()
		br := bufio.NewReader(c)
		_, _ = fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: laptop.tunn:%s\r\nOrigin: http://laptop.tunn:%s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n", portStr, portStr)
		verifyWSEcho(t, c, br)
	})

	t.Run("http_proxy_plain", func(t *testing.T) {
		c, err := net.Dial("tcp", srv.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		auth := formatBasicProxyAuth(srv.Username(), srv.Password())
		_, _ = fmt.Fprintf(c, "GET http://laptop.tunn:%s/ws HTTP/1.1\r\nHost: laptop.tunn:%s\r\nOrigin: http://laptop.tunn:%s\r\nProxy-Authorization: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n", portStr, portStr, portStr, auth)
		verifyWSEcho(t, c, bufio.NewReader(c))
	})

	t.Run("http_proxy_connect", func(t *testing.T) {
		c, err := net.Dial("tcp", srv.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		auth := formatBasicProxyAuth(srv.Username(), srv.Password())
		_, _ = fmt.Fprintf(c, "CONNECT laptop.tunn:%s HTTP/1.1\r\nHost: laptop.tunn:%s\r\nProxy-Authorization: %s\r\n\r\n", portStr, portStr, auth)
		br := bufio.NewReader(c)
		cResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			t.Fatalf("CONNECT response: %v", err)
		}
		if cResp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT status = %d, want 200", cResp.StatusCode)
		}
		_, _ = fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: laptop.tunn:%s\r\nOrigin: http://laptop.tunn:%s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n", portStr, portStr)
		verifyWSEcho(t, c, br)
	})
}

func TestRewriteHostNonHTTPAndTLSPassthrough(t *testing.T) {
	portNum := startEchoPort(t)
	portStr := strconv.Itoa(portNum)

	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	_ = routeRelay(t, fn.addr)
	srv := startSocks(t, signer, []NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}})
	srv.SetRewriteHosts([]string{"laptop.tunn:" + portStr})

	// Simulated TLS ClientHello bytes (starts with 0x16 0x03 0x01).
	tlsHello := []byte{0x16, 0x03, 0x01, 0x00, 0x05, 0x01, 0x02, 0x03, 0x04, 0x05}

	t.Run("socks5_tls_passthrough", func(t *testing.T) {
		c, rep := via(t, srv, "laptop.tunn", portNum)
		if rep != repSuccess {
			t.Fatalf("SOCKS5 CONNECT reply = %#x, want 0x00", rep)
		}
		defer c.Close()
		if _, err := c.Write(tlsHello); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(tlsHello))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("read echoed TLS bytes: %v", err)
		}
		if !bytes.Equal(got, tlsHello) {
			t.Fatalf("got %x, want %x", got, tlsHello)
		}
	})

	t.Run("http_connect_tls_passthrough", func(t *testing.T) {
		c, err := net.Dial("tcp", srv.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		auth := formatBasicProxyAuth(srv.Username(), srv.Password())
		_, _ = fmt.Fprintf(c, "CONNECT laptop.tunn:%s HTTP/1.1\r\nHost: laptop.tunn:%s\r\nProxy-Authorization: %s\r\n\r\n", portStr, portStr, auth)
		br := bufio.NewReader(c)
		cResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			t.Fatalf("CONNECT response: %v", err)
		}
		if cResp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT status = %d, want 200", cResp.StatusCode)
		}
		if _, err := c.Write(tlsHello); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(tlsHello))
		if _, err := io.ReadFull(br, got); err != nil {
			t.Fatalf("read echoed TLS bytes over CONNECT: %v", err)
		}
		if !bytes.Equal(got, tlsHello) {
			t.Fatalf("got %x, want %x", got, tlsHello)
		}
	})
}

func TestSetRewriteHostsEvictsChangedKeepAliveConns(t *testing.T) {
	_, port1Str, port1Num := startRewriteTestBackend(t)
	_, port2Str, port2Num := startRewriteTestBackend(t)

	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	_ = routeRelay(t, fn.addr)
	srv := startSocks(t, signer, []NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}})

	readObs := func(br *bufio.Reader) observedHeaders {
		t.Helper()
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		defer resp.Body.Close()
		var obs observedHeaders
		if err := json.NewDecoder(resp.Body).Decode(&obs); err != nil {
			t.Fatalf("decode observed headers: %v", err)
		}
		return obs
	}

	assertClosed := func(c net.Conn, br *bufio.Reader, label string) {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err := br.ReadByte()
		if err == nil {
			t.Fatalf("%s: expected connection to be closed, got byte", label)
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatalf("%s: timed out waiting for connection close", label)
		}
	}

	// 1. Open idle keep-alive SOCKS5 connections to port1 (rewrite OFF) and
	//    port2 (unrelated origin that stays OFF).
	c1Off, rep := via(t, srv, "laptop.tunn", port1Num)
	if rep != repSuccess {
		t.Fatalf("c1Off CONNECT reply = %#x", rep)
	}
	defer c1Off.Close()
	br1Off := bufio.NewReader(c1Off)
	_, _ = fmt.Fprintf(c1Off, "GET /echo HTTP/1.1\r\nHost: laptop.tunn:%s\r\n\r\n", port1Str)
	if obs := readObs(br1Off); obs.Host != "laptop.tunn:"+port1Str {
		t.Fatalf("c1Off Host = %q, want laptop.tunn:%s", obs.Host, port1Str)
	}

	c2, rep := via(t, srv, "laptop.tunn", port2Num)
	if rep != repSuccess {
		t.Fatalf("c2 CONNECT reply = %#x", rep)
	}
	defer c2.Close()
	br2 := bufio.NewReader(c2)
	_, _ = fmt.Fprintf(c2, "GET /echo HTTP/1.1\r\nHost: laptop.tunn:%s\r\n\r\n", port2Str)
	if obs := readObs(br2); obs.Host != "laptop.tunn:"+port2Str {
		t.Fatalf("c2 req 1 Host = %q, want laptop.tunn:%s", obs.Host, port2Str)
	}

	// 2. Toggle port1 OFF -> ON: c1Off must be evicted; unrelated c2 must stay alive.
	srv.SetRewriteHosts([]string{"laptop.tunn:" + port1Str})
	assertClosed(c1Off, br1Off, "SOCKS5 OFF->ON")

	_, _ = fmt.Fprintf(c2, "GET /echo HTTP/1.1\r\nHost: laptop.tunn:%s\r\n\r\n", port2Str)
	if obs := readObs(br2); obs.Host != "laptop.tunn:"+port2Str {
		t.Fatalf("c2 req 2 Host = %q, want laptop.tunn:%s", obs.Host, port2Str)
	}

	// 3. Open keep-alive SOCKS5 connection to port1 while rewrite is ON.
	c1On, rep := via(t, srv, "laptop.tunn", port1Num)
	if rep != repSuccess {
		t.Fatalf("c1On CONNECT reply = %#x", rep)
	}
	defer c1On.Close()
	br1On := bufio.NewReader(c1On)
	_, _ = fmt.Fprintf(c1On, "GET /echo HTTP/1.1\r\nHost: laptop.tunn:%s\r\n\r\n", port1Str)
	if obs := readObs(br1On); obs.Host != "localhost:"+port1Str {
		t.Fatalf("c1On req 1 Host = %q, want localhost:%s", obs.Host, port1Str)
	}

	// 4. Re-applying the SAME rewrite set must NOT close c1On.
	srv.SetRewriteHosts([]string{"laptop.tunn:" + port1Str})
	_, _ = fmt.Fprintf(c1On, "GET /echo HTTP/1.1\r\nHost: laptop.tunn:%s\r\n\r\n", port1Str)
	if obs := readObs(br1On); obs.Host != "localhost:"+port1Str {
		t.Fatalf("c1On req 2 after no-op SetRewriteHosts Host = %q, want localhost:%s", obs.Host, port1Str)
	}

	// 5. Toggle port1 ON -> OFF: c1On must be evicted.
	srv.SetRewriteHosts(nil)
	assertClosed(c1On, br1On, "SOCKS5 ON->OFF")

	// 6. HTTP CONNECT keep-alive tunnel is also evicted on OFF -> ON toggle.
	cConn, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer cConn.Close()
	_ = cConn.SetDeadline(time.Now().Add(5 * time.Second))
	auth := formatBasicProxyAuth(srv.Username(), srv.Password())
	_, _ = fmt.Fprintf(cConn, "CONNECT laptop.tunn:%s HTTP/1.1\r\nHost: laptop.tunn:%s\r\nProxy-Authorization: %s\r\n\r\n", port1Str, port1Str, auth)
	brConn := bufio.NewReader(cConn)
	cResp, err := http.ReadResponse(brConn, &http.Request{Method: http.MethodConnect})
	if err != nil || cResp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT failed: resp=%v err=%v", cResp, err)
	}
	_, _ = fmt.Fprintf(cConn, "GET /echo HTTP/1.1\r\nHost: laptop.tunn:%s\r\n\r\n", port1Str)
	if obs := readObs(brConn); obs.Host != "laptop.tunn:"+port1Str {
		t.Fatalf("CONNECT Host = %q, want laptop.tunn:%s", obs.Host, port1Str)
	}
	srv.SetRewriteHosts([]string{"laptop.tunn:" + port1Str})
	assertClosed(cConn, brConn, "HTTP CONNECT OFF->ON")

	// 7. Pooled keep-alive http.Client toggling ON/OFF/ON/OFF/ON repeatedly
	//    must observe the new Host header on every single request.
	tr := &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			c, rep := via(t, srv, "laptop.tunn", port1Num)
			if rep != repSuccess {
				return nil, fmt.Errorf("SOCKS5 reply %#x", rep)
			}
			return c, nil
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	for i, enable := range []bool{true, false, true, false, true} {
		if enable {
			srv.SetRewriteHosts([]string{"laptop.tunn:" + port1Str})
		} else {
			srv.SetRewriteHosts(nil)
		}
		resp, err := client.Get("http://laptop.tunn:" + port1Str + "/echo")
		if err != nil {
			t.Fatalf("toggle step %d (enable=%v): GET failed: %v", i, enable, err)
		}
		var obs observedHeaders
		err = json.NewDecoder(resp.Body).Decode(&obs)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("toggle step %d: decode: %v", i, err)
		}
		want := "laptop.tunn:" + port1Str
		if enable {
			want = "localhost:" + port1Str
		}
		if obs.Host != want {
			t.Fatalf("toggle step %d (enable=%v): Host = %q, want %q", i, enable, obs.Host, want)
		}
	}
}
