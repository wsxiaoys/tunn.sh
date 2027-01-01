package exit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
)

func TestMixedProxyRejectsNonLoopbackBind(t *testing.T) {
	t.Parallel()
	c := NewClient(ClientConfig{})
	defer c.Close()

	badAddrs := []string{
		"0.0.0.0:22880",
		"[::]:22880",
		":22880",
		"192.168.1.5:22880",
		"example.com:22880",
	}
	for _, addr := range badAddrs {
		if _, err := NewMixedServer(MixedConfig{Addr: addr, Client: c}); err == nil {
			t.Errorf("NewMixedServer(%q) succeeded, want loopback error", addr)
		}
	}

	// Valid loopback addresses succeed.
	goodAddrs := []string{"", "127.0.0.1:22880", "127.0.0.1:0", "[::1]:22880", "localhost:22880"}
	for _, addr := range goodAddrs {
		srv, err := NewMixedServer(MixedConfig{Addr: addr, Client: c})
		if err != nil {
			t.Errorf("NewMixedServer(%q) failed: %v", addr, err)
			continue
		}
		_ = srv.Close()
	}
}

func TestMixedProxyHTTPConnectTunnel(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		gotHost  string
		gotPort  uint16
		dialSess = &fakeExitSession{
			node: "exit-a",
			dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
				mu.Lock()
				gotHost = host
				gotPort = port
				mu.Unlock()
				c1, c2 := net.Pipe()
				go func() {
					defer c2.Close()
					buf := make([]byte, 64)
					n, err := c2.Read(buf)
					if err != nil {
						return
					}
					_, _ = c2.Write(append([]byte("echo:"), buf[:n]...))
				}()
				return c1, nil
			},
		}
	)
	c := newSelectedClient(t, "exit-a", DialResult{Session: dialSess, PathKind: "direct"})

	_, addr := startTestMixedServer(t, c)

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("Dial proxy: %v", err)
	}
	defer conn.Close()

	_, _ = io.WriteString(conn, "CONNECT remote.example.test:443 HTTP/1.1\r\nHost: remote.example.test:443\r\nProxy-Authorization: Basic Zm9vOmJhcg==\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
	}

	if _, err := io.WriteString(conn, "hello-tunnel"); err != nil {
		t.Fatalf("write tunnel: %v", err)
	}
	reply, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read tunnel: %v", err)
	}
	if string(reply) != "echo:hello-tunnel" {
		t.Fatalf("reply = %q, want echo:hello-tunnel", string(reply))
	}

	mu.Lock()
	defer mu.Unlock()
	if gotHost != "remote.example.test" || gotPort != 443 {
		t.Fatalf("exit dialed %s:%d, want remote.example.test:443", gotHost, gotPort)
	}
}

func TestMixedProxyHTTPPlainKeepAlive(t *testing.T) {
	t.Parallel()
	var (
		mu          sync.Mutex
		dialedHosts []string
	)
	sess := &fakeExitSession{
		node: "exit-a",
		dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			mu.Lock()
			dialedHosts = append(dialedHosts, fmt.Sprintf("%s:%d", host, port))
			mu.Unlock()

			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				req, err := http.ReadRequest(bufio.NewReader(c2))
				if err != nil {
					return
				}
				// Verify Proxy-Authorization was stripped before forwarding.
				if req.Header.Get("Proxy-Authorization") != "" {
					_, _ = io.WriteString(c2, "HTTP/1.1 500 Internal Server Error\r\nContent-Length: 4\r\n\r\nleak")
					return
				}
				body := fmt.Sprintf("host=%s path=%s", host, req.URL.Path)
				_, _ = fmt.Fprintf(c2, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			}()
			return c1, nil
		},
	}

	c := newSelectedClient(t, "exit-a", DialResult{Session: sess, PathKind: "direct"})

	_, addr := startTestMixedServer(t, c)

	// Open ONE persistent TCP connection and send TWO sequential HTTP/1.1 GETs.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("Dial proxy: %v", err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)

	reqs := []struct {
		raw      string
		wantBody string
	}{
		{
			raw:      "GET http://first.nonexistent.invalid/one HTTP/1.1\r\nHost: first.nonexistent.invalid\r\nProxy-Authorization: Basic secret\r\n\r\n",
			wantBody: "host=first.nonexistent.invalid path=/one",
		},
		{
			raw:      "GET http://second.nonexistent.invalid/two HTTP/1.1\r\nHost: second.nonexistent.invalid\r\n\r\n",
			wantBody: "host=second.nonexistent.invalid path=/two",
		},
	}

	for i, tc := range reqs {
		if _, err := io.WriteString(conn, tc.raw); err != nil {
			t.Fatalf("req %d write: %v", i, err)
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("req %d ReadResponse: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("req %d read body: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK || string(body) != tc.wantBody {
			t.Fatalf("req %d: status=%d body=%q, want 200 %q", i, resp.StatusCode, string(body), tc.wantBody)
		}
	}

	mu.Lock()
	gotDialed := append([]string(nil), dialedHosts...)
	mu.Unlock()
	if len(gotDialed) != 2 || gotDialed[0] != "first.nonexistent.invalid:80" || gotDialed[1] != "second.nonexistent.invalid:80" {
		t.Fatalf("dialedHosts = %v", gotDialed)
	}

	t.Run("pipelined_multi_origin_no_leak_or_hang", func(t *testing.T) {
		// Backend 1 deliberately ignores Connection: close and keeps TCP open
		// while recording every byte the proxy sends to it.
		ln1, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen backend1: %v", err)
		}
		defer ln1.Close()
		receivedCh := make(chan string, 1)
		go func() {
			c1, err := ln1.Accept()
			if err != nil {
				return
			}
			defer c1.Close()
			_ = c1.SetDeadline(time.Now().Add(5 * time.Second))
			var all strings.Builder
			br1 := bufio.NewReader(c1)
			for {
				line, err := br1.ReadString('\n')
				all.WriteString(line)
				if err != nil || line == "\r\n" {
					break
				}
			}
			_, _ = io.WriteString(c1, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: keep-alive\r\n\r\nfirst")
			rest, _ := io.ReadAll(br1)
			all.Write(rest)
			receivedCh <- all.String()
		}()

		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Proxy-Authorization") != "" {
				http.Error(w, "leaked auth", http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, "second:"+r.URL.Path)
		}))
		defer srv2.Close()

		_, proxyAddr := startMixedServer(t, MixedConfig{
			DirectWhenNoExit: true,
			DirectDial: func(ctx context.Context, network, target string) (net.Conn, error) {
				var d net.Dialer
				switch target {
				case "first.origin.test:80":
					return d.DialContext(ctx, network, ln1.Addr().String())
				case "second.origin.test:80":
					return d.DialContext(ctx, network, srv2.Listener.Addr().String())
				default:
					return nil, fmt.Errorf("unexpected target %q", target)
				}
			},
		})

		pc, err := net.Dial("tcp", proxyAddr)
		if err != nil {
			t.Fatalf("Dial proxy: %v", err)
		}
		defer pc.Close()
		_ = pc.SetDeadline(time.Now().Add(5 * time.Second))

		auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("u:p"))
		pipelined := fmt.Sprintf(
			"GET http://first.origin.test/first HTTP/1.1\r\nHost: first.origin.test\r\nProxy-Authorization: %s\r\nProxy-Connection: keep-alive\r\n\r\n"+
				"GET http://second.origin.test/secret HTTP/1.1\r\nHost: second.origin.test\r\nProxy-Authorization: %s\r\n\r\n",
			auth, auth,
		)
		if _, err := io.WriteString(pc, pipelined); err != nil {
			t.Fatalf("write pipelined: %v", err)
		}

		pbr := bufio.NewReader(pc)
		r1, err := http.ReadResponse(pbr, nil)
		if err != nil {
			t.Fatalf("ReadResponse #1: %v", err)
		}
		b1, _ := io.ReadAll(r1.Body)
		_ = r1.Body.Close()
		if r1.StatusCode != http.StatusOK || string(b1) != "first" {
			t.Fatalf("resp #1 = (%d, %q), want (200, first)", r1.StatusCode, string(b1))
		}

		r2, err := http.ReadResponse(pbr, nil)
		if err != nil {
			t.Fatalf("ReadResponse #2: %v", err)
		}
		b2, _ := io.ReadAll(r2.Body)
		_ = r2.Body.Close()
		if r2.StatusCode != http.StatusOK || string(b2) != "second:/secret" {
			t.Fatalf("resp #2 = (%d, %q), want (200, second:/secret)", r2.StatusCode, string(b2))
		}

		select {
		case raw1 := <-receivedCh:
			if !strings.Contains(raw1, "GET /first HTTP/1.1") {
				t.Fatalf("backend1 missing /first request: %q", raw1)
			}
			for _, forbidden := range []string{"Proxy-Authorization", "/secret", "second.origin.test"} {
				if strings.Contains(raw1, forbidden) {
					t.Fatalf("backend1 received leaked %q: %q", forbidden, raw1)
				}
			}
		case <-time.After(3 * time.Second):
			t.Fatal("backend1 did not observe EOF from proxy (hung keep-alive upstream)")
		}
	})
}

func TestMixedProxySOCKS5DomainConnectAndUDPAssociate(t *testing.T) {
	t.Parallel()
	var (
		mu      sync.Mutex
		gotHost string
		gotPort uint16
	)
	sess := &fakeExitSession{
		node: "exit-a",
		dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			mu.Lock()
			gotHost = host
			gotPort = port
			mu.Unlock()
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				buf := make([]byte, 64)
				n, err := c2.Read(buf)
				if err != nil {
					return
				}
				_, _ = c2.Write(bytes.ToUpper(buf[:n]))
			}()
			return c1, nil
		},
	}
	c := newSelectedClient(t, "exit-a", DialResult{Session: sess, PathKind: "direct"})

	_, addr := startTestMixedServer(t, c)

	// 1. SOCKS5 CONNECT with ATYP=domain passes domain verbatim (no local DNS).
	conn, rep := socks5Connect(t, addr, socks5CmdConnect, "socks5h.nonexistent.invalid", 8080)
	defer conn.Close()
	if rep != socks5RepSuccess {
		t.Fatalf("SOCKS5 CONNECT rep = 0x%02x, want 0x00", rep)
	}
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "PING" {
		t.Fatalf("got %q, want PING", string(got))
	}
	mu.Lock()
	if gotHost != "socks5h.nonexistent.invalid" || gotPort != 8080 {
		t.Fatalf("exit dialed %s:%d, want socks5h.nonexistent.invalid:8080", gotHost, gotPort)
	}
	mu.Unlock()

	// 2. Unsupported SOCKS5 command (BIND 0x02) returns 0x07 (command not supported).
	uConn, uRep := socks5Connect(t, addr, 0x02, "bind.example.test", 53)
	_ = uConn.Close()
	if uRep != socks5RepCommandNotSupported {
		t.Fatalf("SOCKS5 BIND rep = 0x%02x, want 0x07", uRep)
	}

	// 3. SOCKS5 client offering only user/pass (0x02) gets 0xFF (no acceptable methods).
	authConn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer authConn.Close()
	_, _ = authConn.Write([]byte{0x05, 0x01, 0x02})
	var aResp [2]byte
	if _, err := io.ReadFull(authConn, aResp[:]); err != nil {
		t.Fatalf("read auth resp: %v", err)
	}
	if aResp != [2]byte{0x05, 0xff} {
		t.Fatalf("auth-only resp = %x, want 05ff", aResp)
	}
}

func assertAllProtocolsRejected(t *testing.T, proxyAddr, host string, httpPort, socksPort uint16, wantSOCKSRep byte, wantHTTPBodySubstr string, beforeEach func(), afterEach func(label string)) {
	t.Helper()
	if beforeEach != nil {
		beforeEach()
	}
	sc, rep := socks5Connect(t, proxyAddr, socks5CmdConnect, host, socksPort)
	_ = sc.Close()
	if (wantSOCKSRep == 0 && rep == socks5RepSuccess) || (wantSOCKSRep != 0 && rep != wantSOCKSRep) {
		t.Fatalf("SOCKS5 CONNECT %q:%d rep = 0x%02x, want 0x%02x", host, socksPort, rep, wantSOCKSRep)
	}
	if afterEach != nil {
		afterEach("SOCKS5 CONNECT " + host)
	}

	target := net.JoinHostPort(host, fmt.Sprintf("%d", httpPort))
	for _, tc := range []struct {
		label, method, raw string
	}{
		{"HTTP CONNECT ", http.MethodConnect, fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)},
		{"plain HTTP ", http.MethodGet, fmt.Sprintf("GET http://%s/test HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target, target)},
	} {
		if beforeEach != nil {
			beforeEach()
		}
		resp, body := proxyRawHTTP(t, proxyAddr, tc.raw, tc.method)
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("%s%q status = %d, want 502 (body %q)", tc.label, host, resp.StatusCode, body)
		}
		if wantHTTPBodySubstr != "" && !strings.Contains(body, wantHTTPBodySubstr) {
			t.Fatalf("%s%q body = %q, want substring %q", tc.label, host, body, wantHTTPBodySubstr)
		}
		if afterEach != nil {
			afterEach(tc.label + host)
		}
	}
}

func TestMixedProxyNoExitSelectedAndTunnRejected(t *testing.T) {
	t.Parallel()
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: &fakeExitSession{node: node.Name}, PathKind: "direct"}, nil
		},
	})
	defer c.Close()
	_, addr := startTestMixedServer(t, c)

	assertAllProtocolsRejected(t, addr, "example.com", 443, 443, 0, "", nil, nil)

	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("Select: %v", err)
	}
	assertAllProtocolsRejected(t, addr, "laptop.tunn", 8080, 8080, socks5RepConnectionNotAllowed, "not routed", nil, nil)
}

func TestMixedProxyNodeSwapKeepsListenerOpen(t *testing.T) {
	t.Parallel()
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{
				Session: &fakeExitSession{
					node: node.Name,
					dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
						c1, c2 := net.Pipe()
						go func() {
							defer c2.Close()
							_, _ = fmt.Fprintf(c2, "via:%s", node.Name)
						}()
						return c1, nil
					},
				},
				PathKind: "direct",
			}, nil
		},
	})
	defer c.Close()

	_, addr := startTestMixedServer(t, c)

	for _, name := range []string{"node-a", "node-b"} {
		if _, err := c.Select(context.Background(), ExitNode{Name: name}); err != nil {
			t.Fatalf("Select(%s): %v", name, err)
		}
		conn, rep := socks5Connect(t, addr, socks5CmdConnect, "example.com", 443)
		if rep != socks5RepSuccess {
			_ = conn.Close()
			t.Fatalf("SOCKS5 via %s: rep=0x%02x", name, rep)
		}
		got, err := io.ReadAll(conn)
		_ = conn.Close()
		if err != nil {
			t.Fatalf("read via %s: %v", name, err)
		}
		if want := "via:" + name; string(got) != want {
			t.Fatalf("got %q, want %q", string(got), want)
		}
	}
}

func TestMixedProxyURLHelpers(t *testing.T) {
	t.Parallel()
	if got := SOCKS5ProxyURL(""); got != "socks5h://127.0.0.1:22880" {
		t.Fatalf("SOCKS5ProxyURL('') = %q", got)
	}
	if got := HTTPProxyURL(""); got != "http://127.0.0.1:22880" {
		t.Fatalf("HTTPProxyURL('') = %q", got)
	}
	if got := SOCKS5ProxyURL("127.0.0.1:22999"); got != "socks5h://127.0.0.1:22999" {
		t.Fatalf("SOCKS5ProxyURL custom = %q", got)
	}
	if got := HTTPProxyURL("127.0.0.1:22999"); got != "http://127.0.0.1:22999" {
		t.Fatalf("HTTPProxyURL custom = %q", got)
	}
}

func TestMixedProxyFailedPostClosesConnection(t *testing.T) {
	t.Parallel()
	c := NewClient(ClientConfig{})
	defer c.Close()

	_, addr := startTestMixedServer(t, c)

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "no exit selected",
			raw:  "POST http://example.com/upload HTTP/1.1\r\nHost: example.com\r\nContent-Length: 11\r\n\r\nhello world",
		},
		{
			name: "tunn not routed",
			raw:  "POST http://laptop.tunn/upload HTTP/1.1\r\nHost: laptop.tunn\r\nContent-Length: 11\r\n\r\nhello world",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			defer conn.Close()

			if _, err := io.WriteString(conn, tc.raw); err != nil {
				t.Fatalf("write: %v", err)
			}
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("ReadResponse: %v", err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502", resp.StatusCode)
			}
			if !resp.Close {
				t.Fatalf("expected Connection: close on 502 error response, got headers %v", resp.Header)
			}
			// Server must close the connection rather than parsing leftover body bytes.
			if _, err := br.ReadByte(); err != io.EOF {
				t.Fatalf("expected EOF after 502 Connection: close, got err=%v", err)
			}
		})
	}
}

func TestMixedProxyTunnHTTPKeepAliveFramingAndHostRejection(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/post":
			b, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			reply := "posted:" + string(b)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(reply)))
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, reply)
		case "/chunked":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "chunk-one-")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = io.WriteString(w, "chunk-two")
		case "/head":
			w.Header().Set("Content-Length", "42")
			w.WriteHeader(http.StatusOK)
		case "/nocontent":
			w.WriteHeader(http.StatusNoContent)
		case "/http10":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = io.WriteString(w, "eof-delimited-body")
		case "/reject":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "Blocked request. This host (\"gpu.tunn\") is not allowed. server.allowedHosts")
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	backendAddr := backend.Listener.Addr().String()

	var (
		mu          sync.Mutex
		seenOrigins []string
		seenRej     httprewrite.HostRejection
	)
	c := NewClient(ClientConfig{})
	defer c.Close()

	srv, addr := startMixedServer(t, MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: c,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			if node == "offline" {
				return nil, errors.New("node offline")
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", backendAddr)
		},
		OnTunnHTTPResponse: func(origin string, status int) {
			mu.Lock()
			seenOrigins = append(seenOrigins, fmt.Sprintf("%s=%d", origin, status))
			mu.Unlock()
		},
		OnTunnHostRejected: func(hr httprewrite.HostRejection) string {
			mu.Lock()
			seenRej = hr
			mu.Unlock()
			return "http://127.0.0.1:22879/?rewrite_prompt=abc"
		},
		FormatTunnHTTPError: func(node string, port uint16, err error) (int, string, string) {
			return http.StatusBadGateway, "text/html; charset=utf-8", fmt.Sprintf("<h1>offline:%s:%d</h1>", node, port)
		},
	})
	_ = srv

	// 1. Keep-alive connection reuse across POST + chunked GET + HEAD + 204 + Host rejection.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)

	// 1a. POST with body.
	_, _ = io.WriteString(conn, "POST http://gpu.tunn:5173/post HTTP/1.1\r\nHost: gpu.tunn:5173\r\nContent-Length: 5\r\n\r\nhello")
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("ReadResponse POST: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "posted:hello" {
		t.Fatalf("POST = (%d, %q), want (200, posted:hello)", resp.StatusCode, string(body))
	}

	// 1b. Chunked GET without Content-Length on the same connection.
	_, _ = io.WriteString(conn, "GET http://gpu.tunn:5173/chunked HTTP/1.1\r\nHost: gpu.tunn:5173\r\n\r\n")
	resp, err = http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("ReadResponse chunked: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "chunk-one-chunk-two" {
		t.Fatalf("chunked = (%d, %q), want (200, chunk-one-chunk-two)", resp.StatusCode, string(body))
	}
	if len(resp.TransferEncoding) == 0 || resp.TransferEncoding[0] != "chunked" {
		t.Fatalf("chunked TransferEncoding = %v, want [chunked]", resp.TransferEncoding)
	}

	// 1c. HEAD response emits 0 body bytes and preserves keep-alive.
	_, _ = io.WriteString(conn, "HEAD http://gpu.tunn:5173/head HTTP/1.1\r\nHost: gpu.tunn:5173\r\n\r\n")
	resp, err = http.ReadResponse(br, &http.Request{Method: http.MethodHead})
	if err != nil {
		t.Fatalf("ReadResponse HEAD: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD = (%d, %q), want (200, empty)", resp.StatusCode, string(body))
	}

	// 1d. 204 No Content emits 0 body bytes and preserves keep-alive.
	_, _ = io.WriteString(conn, "GET http://gpu.tunn:5173/nocontent HTTP/1.1\r\nHost: gpu.tunn:5173\r\n\r\n")
	resp, err = http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("ReadResponse 204: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || len(body) != 0 {
		t.Fatalf("204 = (%d, %q), want (204, empty)", resp.StatusCode, string(body))
	}

	// 1e. Dev-server Host rejection triggers OnTunnHostRejected and attaches Refresh.
	_, _ = io.WriteString(conn, "GET http://gpu.tunn:5173/reject HTTP/1.1\r\nHost: gpu.tunn:5173\r\nSec-Fetch-Dest: document\r\n\r\n")
	resp, err = http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("ReadResponse reject: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("reject status = %d, want 403", resp.StatusCode)
	}
	if got := resp.Header.Get("Refresh"); got != "3; url=http://127.0.0.1:22879/?rewrite_prompt=abc" {
		t.Fatalf("Refresh = %q, want prompt redirect", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if !strings.Contains(string(body), "Blocked request.") {
		t.Fatalf("reject body = %q, want original Vite body preserved", string(body))
	}
	mu.Lock()
	gotRej := seenRej
	gotOrigins := append([]string(nil), seenOrigins...)
	mu.Unlock()
	if gotRej.Origin != "gpu.tunn:5173" || gotRej.URL != "http://gpu.tunn:5173/reject" {
		t.Fatalf("seenRej = %+v, want gpu.tunn:5173 /reject", gotRej)
	}
	if len(gotOrigins) == 0 || gotOrigins[len(gotOrigins)-1] != "gpu.tunn:5173=403" {
		t.Fatalf("seenOrigins = %v, want trailing gpu.tunn:5173=403", gotOrigins)
	}

	// 2. HTTP/1.0 request without Content-Length must NOT use chunked encoding and must be EOF-delimited.
	conn10, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("Dial HTTP/1.0: %v", err)
	}
	defer conn10.Close()
	_, _ = io.WriteString(conn10, "GET http://gpu.tunn:5173/http10 HTTP/1.0\r\nHost: gpu.tunn:5173\r\n\r\n")
	raw10, err := io.ReadAll(conn10)
	if err != nil {
		t.Fatalf("ReadAll HTTP/1.0: %v", err)
	}
	if strings.Contains(strings.ToLower(string(raw10)), "transfer-encoding: chunked") {
		t.Fatalf("HTTP/1.0 response unexpectedly used chunked encoding:\n%s", string(raw10))
	}
	resp10, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(raw10)), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("ReadResponse HTTP/1.0: %v", err)
	}
	body10, _ := io.ReadAll(resp10.Body)
	resp10.Body.Close()
	if resp10.StatusCode != http.StatusOK || string(body10) != "eof-delimited-body" {
		t.Fatalf("HTTP/1.0 = (%d, %q), want (200, eof-delimited-body)", resp10.StatusCode, string(body10))
	}

	// 3. FormatTunnHTTPError formats dial failures with custom HTML diagnostics.
	connErr, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("Dial offline: %v", err)
	}
	defer connErr.Close()
	_, _ = io.WriteString(connErr, "GET http://offline.tunn:3000/ HTTP/1.1\r\nHost: offline.tunn:3000\r\nConnection: close\r\n\r\n")
	respErr, err := http.ReadResponse(bufio.NewReader(connErr), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("ReadResponse offline: %v", err)
	}
	bodyErr, _ := io.ReadAll(respErr.Body)
	respErr.Body.Close()
	if respErr.StatusCode != http.StatusBadGateway || !strings.Contains(string(bodyErr), "<h1>offline:offline:3000</h1>") {
		t.Fatalf("offline = (%d, %q), want 502 HTML", respErr.StatusCode, string(bodyErr))
	}
}
func TestMixedProxyRejectsSelfTargetLocally(t *testing.T) {
	t.Parallel()
	var dialCalls atomic.Int32
	sess := &fakeExitSession{
		node: "exit-a",
		dialTCPFn: func(_ context.Context, host string, port uint16) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, fmt.Errorf("unexpected exit dial to %s:%d", host, port)
		},
	}
	c := newSelectedClient(t, "exit-a", DialResult{Session: sess, PathKind: "direct"})
	srv, addr := startTestMixedServer(t, c)
	port := uint16(srv.Addr().(*net.TCPAddr).Port)

	for _, targetHost := range []string{"127.0.0.1", "localhost", "LOCALHOST.", "sub.localhost", "SUB.LOCALHOST.", "::1", "::ffff:127.0.0.1"} {
		assertAllProtocolsRejected(t, addr, targetHost, port, port, socks5RepConnectionNotAllowed, "", nil, nil)
	}
	if dialCalls.Load() != 0 {
		t.Fatalf("exit session DialTCP called %d times for self-targets, want 0", dialCalls.Load())
	}
}

func TestMixedProxyExitSelfIPBypass(t *testing.T) {
	t.Parallel()
	var (
		mu          sync.Mutex
		now         = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		directCalls []string
		exitCalls   []string
	)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
	resetCalls := func() {
		mu.Lock()
		directCalls = nil
		exitCalls = nil
		mu.Unlock()
	}
	getCalls := func() (direct []string, exitDial []string) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), directCalls...), append([]string(nil), exitCalls...)
	}

	makeEchoPipe := func(prefix string, httpMode bool) net.Conn {
		c1, c2 := net.Pipe()
		go func() {
			defer c2.Close()
			if httpMode {
				req, err := http.ReadRequest(bufio.NewReader(c2))
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
				body := prefix + ":" + req.URL.Path
				_, _ = fmt.Fprintf(c2, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
				return
			}
			buf := make([]byte, 64)
			n, err := c2.Read(buf)
			if err != nil {
				return
			}
			_, _ = c2.Write(append([]byte(prefix+":"), buf[:n]...))
		}()
		return c1
	}

	nodeIPs := map[string]netip.Addr{
		"exit-pub-1": netip.MustParseAddr("93.184.216.34"),
		"exit-pub-2": netip.MustParseAddr("93.184.216.35"),
		"exit-priv":  netip.MustParseAddr("10.0.0.5"),
		"exit-loop":  netip.MustParseAddr("127.0.0.1"),
	}

	c := NewClient(ClientConfig{
		IdleTimeout:  15 * time.Minute,
		ReapInterval: 10 * time.Millisecond,
		Now:          nowFn,
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			rip := nodeIPs[node.Name]
			sess := &fakeExitSession{
				node: node.Name,
				dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
					mu.Lock()
					exitCalls = append(exitCalls, net.JoinHostPort(host, fmt.Sprintf("%d", port)))
					mu.Unlock()
					return makeEchoPipe("exit", port == 80), nil
				},
			}
			return DialResult{
				Session:  sess,
				PathKind: "direct-wan",
				RemoteIP: rip,
			}, nil
		},
	})
	defer c.Close()

	srv, proxyAddr := startMixedServer(t, MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: c,
		DirectDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			directCalls = append(directCalls, addr)
			mu.Unlock()
			_, portStr, _ := net.SplitHostPort(addr)
			return makeEchoPipe("direct", portStr == "80"), nil
		},
	})
	_ = srv

	// Select exit-pub-1 (93.184.216.34).
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-pub-1"}); err != nil {
		t.Fatalf("Select(exit-pub-1): %v", err)
	}

	// 1. SOCKS5 CONNECT to active exit's public IP -> DirectDial.
	resetCalls()
	sc, rep := socks5Connect(t, proxyAddr, socks5CmdConnect, "93.184.216.34", 22)
	if rep != socks5RepSuccess {
		_ = sc.Close()
		t.Fatalf("SOCKS5 CONNECT exit self-IP rep = 0x%02x, want 0x00", rep)
	}
	_, _ = io.WriteString(sc, "ssh")
	reply, _ := io.ReadAll(sc)
	_ = sc.Close()
	if string(reply) != "direct:ssh" {
		t.Fatalf("SOCKS5 CONNECT exit self-IP reply = %q, want direct:ssh", reply)
	}
	dCalls, eCalls := getCalls()
	if len(dCalls) != 1 || dCalls[0] != "93.184.216.34:22" || len(eCalls) != 0 {
		t.Fatalf("SOCKS5 self-IP calls: direct=%v exit=%v", dCalls, eCalls)
	}

	// 2. HTTP CONNECT to active exit's public IP -> DirectDial.
	resetCalls()
	hc, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("Dial HTTP CONNECT: %v", err)
	}
	_, _ = io.WriteString(hc, "CONNECT 93.184.216.34:443 HTTP/1.1\r\nHost: 93.184.216.34:443\r\n\r\n")
	hbr := bufio.NewReader(hc)
	hresp, err := http.ReadResponse(hbr, &http.Request{Method: http.MethodConnect})
	if err != nil || hresp.StatusCode != http.StatusOK {
		_ = hc.Close()
		t.Fatalf("HTTP CONNECT exit self-IP: resp=%v err=%v", hresp, err)
	}
	_, _ = io.WriteString(hc, "tls")
	hreply, _ := io.ReadAll(hbr)
	_ = hc.Close()
	if string(hreply) != "direct:tls" {
		t.Fatalf("HTTP CONNECT exit self-IP reply = %q, want direct:tls", hreply)
	}
	dCalls, eCalls = getCalls()
	if len(dCalls) != 1 || dCalls[0] != "93.184.216.34:443" || len(eCalls) != 0 {
		t.Fatalf("HTTP CONNECT self-IP calls: direct=%v exit=%v", dCalls, eCalls)
	}

	// 3. Plain HTTP to active exit's public IP -> DirectDial.
	resetCalls()
	fc, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("Dial plain HTTP: %v", err)
	}
	_, _ = io.WriteString(fc, "GET http://93.184.216.34/ping HTTP/1.1\r\nHost: 93.184.216.34\r\nConnection: close\r\n\r\n")
	fresp, err := http.ReadResponse(bufio.NewReader(fc), &http.Request{Method: http.MethodGet})
	if err != nil || fresp.StatusCode != http.StatusOK {
		_ = fc.Close()
		t.Fatalf("plain HTTP exit self-IP: resp=%v err=%v", fresp, err)
	}
	fbody, _ := io.ReadAll(fresp.Body)
	_ = fresp.Body.Close()
	_ = fc.Close()
	if string(fbody) != "direct:/ping" {
		t.Fatalf("plain HTTP exit self-IP body = %q, want direct:/ping", fbody)
	}
	dCalls, eCalls = getCalls()
	if len(dCalls) != 1 || dCalls[0] != "93.184.216.34:80" || len(eCalls) != 0 {
		t.Fatalf("plain HTTP self-IP calls: direct=%v exit=%v", dCalls, eCalls)
	}

	// 4. Different public IP still goes through ExitSession.DialTCP.
	resetCalls()
	sc2, rep2 := socks5Connect(t, proxyAddr, socks5CmdConnect, "93.184.216.35", 443)
	if rep2 != socks5RepSuccess {
		_ = sc2.Close()
		t.Fatalf("SOCKS5 CONNECT other public IP rep = 0x%02x, want 0x00", rep2)
	}
	_, _ = io.WriteString(sc2, "other")
	reply2, _ := io.ReadAll(sc2)
	_ = sc2.Close()
	if string(reply2) != "exit:other" {
		t.Fatalf("other public IP reply = %q, want exit:other", reply2)
	}
	dCalls, eCalls = getCalls()
	if len(dCalls) != 0 || len(eCalls) != 1 || eCalls[0] != "93.184.216.35:443" {
		t.Fatalf("other public IP calls: direct=%v exit=%v", dCalls, eCalls)
	}

	// 5. Idle-reaping retains RemoteIP and still bypasses for the selected node.
	// Wait for the previous proxied stream's defer to release activeStreams first
	// so releaseStream does not overwrite lastActive after we advance the fake clock.
	eventually(t, 2*time.Second, "activeStreams == 0", func() bool {
		c.mu.Lock()
		active := 0
		if c.sess != nil {
			active = c.sess.active
		}
		c.mu.Unlock()
		return active == 0
	})
	advance(16 * time.Minute)
	eventually(t, 2*time.Second, "status idle after reap", func() bool {
		return c.Status() == StatusIdle
	})
	resetCalls()
	scReap, repReap := socks5Connect(t, proxyAddr, socks5CmdConnect, "93.184.216.34", 22)
	if repReap != socks5RepSuccess {
		_ = scReap.Close()
		t.Fatalf("SOCKS5 CONNECT after idle reap rep = 0x%02x, want 0x00", repReap)
	}
	_, _ = io.WriteString(scReap, "after-reap")
	replyReap, _ := io.ReadAll(scReap)
	_ = scReap.Close()
	if string(replyReap) != "direct:after-reap" {
		t.Fatalf("after idle reap reply = %q, want direct:after-reap", replyReap)
	}
	dCalls, eCalls = getCalls()
	if len(dCalls) != 1 || len(eCalls) != 0 {
		t.Fatalf("after idle reap calls: direct=%v exit=%v", dCalls, eCalls)
	}

	// 6. Switching exit node updates the bypassed IP.
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-pub-2"}); err != nil {
		t.Fatalf("Select(exit-pub-2): %v", err)
	}
	resetCalls()
	scOld, repOld := socks5Connect(t, proxyAddr, socks5CmdConnect, "93.184.216.34", 22)
	if repOld != socks5RepSuccess {
		_ = scOld.Close()
		t.Fatalf("SOCKS5 CONNECT old exit IP rep = 0x%02x, want 0x00", repOld)
	}
	_, _ = io.WriteString(scOld, "old")
	_, _ = io.ReadAll(scOld)
	_ = scOld.Close()

	scNew, repNew := socks5Connect(t, proxyAddr, socks5CmdConnect, "93.184.216.35", 22)
	if repNew != socks5RepSuccess {
		_ = scNew.Close()
		t.Fatalf("SOCKS5 CONNECT new exit IP rep = 0x%02x, want 0x00", repNew)
	}
	_, _ = io.WriteString(scNew, "new")
	_, _ = io.ReadAll(scNew)
	_ = scNew.Close()
	dCalls, eCalls = getCalls()
	if len(dCalls) != 1 || dCalls[0] != "93.184.216.35:22" || len(eCalls) != 1 || eCalls[0] != "93.184.216.34:22" {
		t.Fatalf("after switch calls: direct=%v exit=%v", dCalls, eCalls)
	}

	// 7. Private and loopback IPs (not self-port) route direct via exitroute
	// (ModeAll), while self-port remains refused.
	for _, tc := range []struct {
		node string
		ip   string
	}{
		{"exit-priv", "10.0.0.5"},
		{"exit-loop", "127.0.0.1"},
	} {
		if _, err := c.Select(context.Background(), ExitNode{Name: tc.node}); err != nil {
			t.Fatalf("Select(%s): %v", tc.node, err)
		}
		resetCalls()
		scPriv, repPriv := socks5Connect(t, proxyAddr, socks5CmdConnect, tc.ip, 22)
		if repPriv != socks5RepSuccess {
			_ = scPriv.Close()
			t.Fatalf("SOCKS5 CONNECT %s rep = 0x%02x, want 0x00", tc.ip, repPriv)
		}
		_, _ = io.WriteString(scPriv, "priv")
		privReply, _ := io.ReadAll(scPriv)
		_ = scPriv.Close()
		if string(privReply) != "direct:priv" {
			t.Fatalf("private/loopback %s reply = %q, want direct:priv", tc.ip, privReply)
		}
		dCalls, eCalls = getCalls()
		if len(dCalls) != 1 || dCalls[0] != net.JoinHostPort(tc.ip, "22") || len(eCalls) != 0 {
			t.Fatalf("private/loopback %s calls: direct=%v exit=%v, want direct only", tc.ip, dCalls, eCalls)
		}
	}
	selfPort := uint16(srv.Addr().(*net.TCPAddr).Port)
	resetCalls()
	scSelf, repSelf := socks5Connect(t, proxyAddr, socks5CmdConnect, "127.0.0.1", selfPort)
	_ = scSelf.Close()
	if repSelf != socks5RepConnectionNotAllowed {
		t.Fatalf("SOCKS5 CONNECT self-port 127.0.0.1:%d rep = 0x%02x, want 0x02", selfPort, repSelf)
	}
	dCalls, eCalls = getCalls()
	if len(dCalls) != 0 || len(eCalls) != 0 {
		t.Fatalf("self-port calls: direct=%v exit=%v, want none", dCalls, eCalls)
	}

	// 8. Clear() clears RemoteIP so no bypass happens (and DialTCP returns ErrNoExitNode).
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-pub-1"}); err != nil {
		t.Fatalf("Select(exit-pub-1): %v", err)
	}
	c.Clear()
	resetCalls()
	scClr, repClr := socks5Connect(t, proxyAddr, socks5CmdConnect, "93.184.216.34", 22)
	_ = scClr.Close()
	if repClr == socks5RepSuccess {
		t.Fatalf("SOCKS5 CONNECT after Clear() succeeded, want failure")
	}
	dCalls, eCalls = getCalls()
	if len(dCalls) != 0 || len(eCalls) != 0 {
		t.Fatalf("after Clear() calls: direct=%v exit=%v, want none", dCalls, eCalls)
	}
}

func TestMixedProxyDirectRoutingAndBypassIP(t *testing.T) {
	t.Parallel()
	var (
		mu          sync.Mutex
		directCalls []string
		exitCalls   []string
	)
	resetCalls := func() {
		mu.Lock()
		directCalls = nil
		exitCalls = nil
		mu.Unlock()
	}
	getCalls := func() ([]string, []string) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), directCalls...), append([]string(nil), exitCalls...)
	}

	makeEcho := func(prefix string) net.Conn {
		c1, c2 := net.Pipe()
		go func() {
			defer c2.Close()
			buf := make([]byte, 64)
			n, err := c2.Read(buf)
			if err != nil {
				return
			}
			_, _ = c2.Write(append([]byte(prefix+":"), buf[:n]...))
		}()
		return c1
	}

	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{
				Session: &fakeExitSession{
					node: node.Name,
					dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
						mu.Lock()
						exitCalls = append(exitCalls, net.JoinHostPort(host, fmt.Sprintf("%d", port)))
						mu.Unlock()
						return makeEcho("exit"), nil
					},
				},
				PathKind: "direct-wan",
			}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	relayResolvedIP := netip.MustParseAddr("198.51.100.10")
	ampRelayIP := netip.MustParseAddr("203.0.113.42")

	srv, proxyAddr := startMixedServer(t, MixedConfig{
		Addr:        "127.0.0.1:0",
		Client:      c,
		DirectHosts: []string{"relay.tunn.test:2222", "198.51.100.99"},
		ResolveDirect: func(ctx context.Context, host string) ([]netip.Addr, error) {
			if host == "relay.tunn.test" {
				return []netip.Addr{relayResolvedIP}, nil
			}
			return nil, fmt.Errorf("unexpected lookup %q", host)
		},
		DirectDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			directCalls = append(directCalls, addr)
			mu.Unlock()
			return makeEcho("direct"), nil
		},
	})
	_ = srv

	// Wait for async DirectHosts DNS seeding to populate relayResolvedIP.
	eventually(t, 2*time.Second, "DirectHosts resolved IP seeded", func() bool {
		return srv.IsBypassIP(relayResolvedIP)
	})
	if !srv.IsBypassIP(netip.MustParseAddr("198.51.100.99")) {
		t.Fatal("literal IP in DirectHosts was not seeded into bypassIPs")
	}

	// Dynamic amp relay IP via AddBypassIP.
	srv.AddBypassIP(ampRelayIP)
	if !srv.IsBypassIP(ampRelayIP) {
		t.Fatalf("IsBypassIP(%s) = false after AddBypassIP", ampRelayIP)
	}

	dialSOCKS := func(host string, port uint16, wantPrefix string) {
		t.Helper()
		resetCalls()
		sc, rep := socks5Connect(t, proxyAddr, socks5CmdConnect, host, port)
		if rep != socks5RepSuccess {
			_ = sc.Close()
			t.Fatalf("SOCKS5 CONNECT %s:%d rep = 0x%02x, want 0x00", host, port, rep)
		}
		_, _ = io.WriteString(sc, "hi")
		reply, _ := io.ReadAll(sc)
		_ = sc.Close()
		if string(reply) != wantPrefix+":hi" {
			t.Fatalf("SOCKS5 CONNECT %s:%d reply = %q, want %q", host, port, string(reply), wantPrefix+":hi")
		}
		dCalls, eCalls := getCalls()
		if wantPrefix == "direct" {
			if len(dCalls) != 1 || len(eCalls) != 0 {
				t.Fatalf("%s:%d expected direct only, got direct=%v exit=%v", host, port, dCalls, eCalls)
			}
		} else {
			if len(dCalls) != 0 || len(eCalls) != 1 {
				t.Fatalf("%s:%d expected exit only, got direct=%v exit=%v", host, port, dCalls, eCalls)
			}
		}
	}

	// Direct-routed targets:
	dialSOCKS("relay.tunn.test", 22, "direct")
	dialSOCKS(relayResolvedIP.String(), 22, "direct")
	dialSOCKS("198.51.100.99", 22, "direct")
	dialSOCKS(ampRelayIP.String(), 443, "direct")
	dialSOCKS("stun.cloudflare.com", 3478, "direct")
	dialSOCKS("stun.chat.bilibili.com", 3478, "direct")
	dialSOCKS("stun.miwifi.com", 3478, "direct")
	dialSOCKS("printer.local", 631, "direct")
	dialSOCKS("router.lan", 80, "direct")
	dialSOCKS("localhost", 8080, "direct")

	// Public targets still route through ExitClient:
	dialSOCKS("example.com", 443, "exit")
	dialSOCKS("1.1.1.1", 443, "exit")
}

func TestMixedProxyRejectsInvalidTunnHostsLocally(t *testing.T) {
	t.Parallel()
	var (
		mu                                    sync.Mutex
		exitCalls, directCalls, tunnDialCalls []string
	)
	resetCalls := func() {
		mu.Lock()
		exitCalls, directCalls, tunnDialCalls = nil, nil, nil
		mu.Unlock()
	}
	assertNoUpstream := func(label string) {
		mu.Lock()
		defer mu.Unlock()
		if len(exitCalls) != 0 || len(directCalls) != 0 || len(tunnDialCalls) != 0 {
			t.Fatalf("%s invoked upstream dialer: exit=%v direct=%v dialTunn=%v", label, exitCalls, directCalls, tunnDialCalls)
		}
	}
	c := newSelectedClient(t, "exit-a", DialResult{
		Session: &fakeExitSession{
			node: "exit-a",
			dialTCPFn: func(_ context.Context, host string, port uint16) (net.Conn, error) {
				mu.Lock()
				exitCalls = append(exitCalls, net.JoinHostPort(host, fmt.Sprintf("%d", port)))
				mu.Unlock()
				return nil, fmt.Errorf("unexpected exit dial %s:%d", host, port)
			},
		},
		PathKind: "direct-wan",
	})
	_, proxyAddr := startMixedServer(t, MixedConfig{
		Client: c,
		DialTunn: func(_ context.Context, node string, port uint16) (net.Conn, error) {
			mu.Lock()
			tunnDialCalls = append(tunnDialCalls, fmt.Sprintf("%s:%d", node, port))
			mu.Unlock()
			return nil, fmt.Errorf("unexpected DialTunn %s:%d", node, port)
		},
		DirectDial: func(_ context.Context, _, addr string) (net.Conn, error) {
			mu.Lock()
			directCalls = append(directCalls, addr)
			mu.Unlock()
			return nil, fmt.Errorf("unexpected direct dial %s", addr)
		},
	})
	for _, host := range []string{
		"a.b.tunn", "sub.node.tunn.", ".tunn", ".tunn.", "-bad.tunn", "bad_label.tunn", "A.B.TUNN",
		"foo.tunn..", "foo.tunn...", ".tunn..", "FOO.TUNN..",
	} {
		assertAllProtocolsRejected(t, proxyAddr, host, 8080, 8080, socks5RepConnectionNotAllowed, "invalid .tunn host", resetCalls, assertNoUpstream)
	}
}

func TestStripHopByHopHeaders(t *testing.T) {
	t.Parallel()
	h := http.Header{
		"Connection":          {"keep-alive, X-Custom-Hop"},
		"Keep-Alive":          {"timeout=5"},
		"Proxy-Authenticate":  {"Basic"},
		"Proxy-Authorization": {"Basic abc"},
		"Proxy-Connection":    {"keep-alive"},
		"Te":                  {"trailers"},
		"Trailer":             {"X-Checksum"},
		"Transfer-Encoding":   {"chunked"},
		"Upgrade":             {"websocket"},
		"X-Custom-Hop":        {"drop-me"},
		"X-End-To-End":        {"keep-me"},
	}

	stripHopByHopHeaders(h)

	for _, stripped := range []string{
		"Connection",
		"Keep-Alive",
		"Proxy-Authenticate",
		"Proxy-Authorization",
		"Proxy-Connection",
		"Te",
		"Trailer",
		"Transfer-Encoding",
		"Upgrade",
		"X-Custom-Hop",
	} {
		if got := h.Get(stripped); got != "" {
			t.Errorf("header %q was not stripped (got %q)", stripped, got)
		}
	}
	if got := h.Get("X-End-To-End"); got != "keep-me" {
		t.Errorf("X-End-To-End = %q, want %q", got, "keep-me")
	}
}

func TestMixedServerCloseUnblocksSilentConnectUpstreams(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"http-connect", "socks5-connect", "plain-http", "plain-http-tunn"} {
		t.Run(mode, func(t *testing.T) {
			// Upstream accepts and stays completely silent (does not echo or
			// close on half-close), simulating an idle/blackholed tunnel.
			silentLn, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen silent upstream: %v", err)
			}
			defer silentLn.Close()
			releaseUpstream := make(chan struct{})
			defer close(releaseUpstream)
			arrived := make(chan struct{}, 1)
			go func() {
				for {
					c, err := silentLn.Accept()
					if err != nil {
						return
					}
					go func(c net.Conn) {
						defer c.Close()
						if mode == "plain-http" || mode == "plain-http-tunn" {
							br := bufio.NewReader(c)
							for {
								line, err := br.ReadString('\n')
								if err != nil || line == "\r\n" {
									break
								}
							}
							select {
							case arrived <- struct{}{}:
							default:
							}
						}
						<-releaseUpstream
					}(c)
				}
			}()

			var (
				mu            sync.Mutex
				upstreamConns []*closeTrackingConn
			)
			dialTracked := func(ctx context.Context) (net.Conn, error) {
				var d net.Dialer
				raw, err := d.DialContext(ctx, "tcp", silentLn.Addr().String())
				if err != nil {
					return nil, err
				}
				tc := &closeTrackingConn{Conn: raw}
				mu.Lock()
				upstreamConns = append(upstreamConns, tc)
				mu.Unlock()
				return tc, nil
			}

			client := NewClient(ClientConfig{})
			defer client.Close()
			ms, err := NewMixedServer(MixedConfig{
				Addr:   "127.0.0.1:0",
				Client: client,
				DirectDial: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return dialTracked(ctx)
				},
				DialTunn: func(ctx context.Context, _ string, _ uint16) (net.Conn, error) {
					return dialTracked(ctx)
				},
			})
			if err != nil {
				t.Fatalf("NewMixedServer: %v", err)
			}
			ln, err := ms.Listen()
			if err != nil {
				t.Fatalf("Listen: %v", err)
			}
			serveDone := make(chan error, 1)
			go func() { serveDone <- ms.Serve(ln) }()

			conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatalf("dial proxy: %v", err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

			switch mode {
			case "http-connect":
				if _, err := conn.Write([]byte("CONNECT 127.0.0.1:80 HTTP/1.1\r\nHost: 127.0.0.1:80\r\n\r\n")); err != nil {
					t.Fatalf("write CONNECT: %v", err)
				}
				br := bufio.NewReader(conn)
				line, err := br.ReadString('\n')
				if err != nil || !strings.Contains(line, "200") {
					t.Fatalf("CONNECT status = %q, err=%v", line, err)
				}
				for {
					hdr, err := br.ReadString('\n')
					if err != nil || hdr == "\r\n" {
						break
					}
				}
			case "socks5-connect":
				if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
					t.Fatalf("write socks5 greeting: %v", err)
				}
				var m [2]byte
				if _, err := io.ReadFull(conn, m[:]); err != nil || m[0] != 0x05 || m[1] != 0x00 {
					t.Fatalf("socks5 method = %x, err=%v", m, err)
				}
				req := []byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, 0x00, 0x50}
				if _, err := conn.Write(req); err != nil {
					t.Fatalf("write socks5 CONNECT: %v", err)
				}
				var rep [10]byte
				if _, err := io.ReadFull(conn, rep[:]); err != nil || rep[1] != 0x00 {
					t.Fatalf("socks5 reply = %x, err=%v", rep, err)
				}
			case "plain-http":
				if _, err := conn.Write([]byte("GET http://127.0.0.1:80/stall HTTP/1.1\r\nHost: 127.0.0.1:80\r\n\r\n")); err != nil {
					t.Fatalf("write plain GET: %v", err)
				}
				select {
				case <-arrived:
				case <-time.After(2 * time.Second):
					t.Fatal("plain-http request never reached silent upstream")
				}
			case "plain-http-tunn":
				if _, err := conn.Write([]byte("GET http://gpu.tunn:8080/stall HTTP/1.1\r\nHost: gpu.tunn:8080\r\n\r\n")); err != nil {
					t.Fatalf("write plain-tunn GET: %v", err)
				}
				select {
				case <-arrived:
				case <-time.After(2 * time.Second):
					t.Fatal("plain-http-tunn request never reached silent upstream")
				}
			}

			closeDone := make(chan error, 1)
			go func() { closeDone <- ms.Close() }()

			select {
			case err := <-closeDone:
				if err != nil {
					t.Fatalf("MixedServer.Close: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("MixedServer.Close deadlocked waiting on silent %s upstream", mode)
			}
			<-serveDone

			mu.Lock()
			defer mu.Unlock()
			if len(upstreamConns) == 0 {
				t.Fatalf("expected at least one upstream conn for %s", mode)
			}
			for i, uc := range upstreamConns {
				if !uc.closed.Load() {
					t.Fatalf("upstream conn %d was not closed on MixedServer.Close (%s)", i, mode)
				}
			}
		})
	}
}

func TestMixedProxyRewritesTunnTunnelHTTP(t *testing.T) {
	t.Parallel()
	// Spin up an HTTP upstream server that echoes the received Host/Origin
	// headers and sets a localhost Location header.
	var lastHost, lastOrigin string
	var mu sync.Mutex
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastHost = r.Host
		lastOrigin = r.Header.Get("Origin")
		mu.Unlock()
		w.Header().Set("Location", "http://localhost:"+strings.Split(r.Host, ":")[1]+"/next")
		w.WriteHeader(http.StatusFound)
		_, _ = io.WriteString(w, "host="+r.Host)
	}))
	defer httpSrv.Close()
	_, portStr, err := net.SplitHostPort(httpSrv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	var portNum uint16
	if _, err := fmt.Sscanf(portStr, "%d", &portNum); err != nil {
		t.Fatalf("parse port %q: %v", portStr, err)
	}

	// Spin up a raw binary echo server to verify non-HTTP traffic (e.g. TLS
	// ClientHello starting with 0x16) is spliced untouched even when rewrite is on.
	binLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen binary: %v", err)
	}
	defer binLn.Close()
	go func() {
		for {
			c, err := binLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 16)
				n, err := c.Read(buf)
				if err == nil && n > 0 {
					_, _ = c.Write(buf[:n])
				}
			}(c)
		}
	}()
	_, binPortStr, _ := net.SplitHostPort(binLn.Addr().String())
	var binPortNum uint16
	_, _ = fmt.Sscanf(binPortStr, "%d", &binPortNum)

	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{
				Session:  &fakeExitSession{node: node.Name},
				PathKind: "direct-wan",
			}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	var rewriteEnabled atomic.Bool
	rewriteEnabled.Store(true)

	srv, proxyAddr := startMixedServer(t, MixedConfig{
		Client: c,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			if node != "hel1" && node != "other" {
				return nil, fmt.Errorf("unexpected node %q", node)
			}
			return net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		},
		ShouldRewriteTunn: func(host string, port uint16) bool {
			return rewriteEnabled.Load() && host == "hel1.tunn"
		},
	})

	openHTTPConnect := func(t *testing.T, target string) (net.Conn, *bufio.Reader) {
		t.Helper()
		conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
			t.Fatalf("write CONNECT: %v", err)
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT %s failed: resp=%v err=%v", target, resp, err)
		}
		return conn, br
	}

	openSOCKS5 := func(t *testing.T, host string, port uint16) (net.Conn, *bufio.Reader) {
		t.Helper()
		conn, rep := socks5Connect(t, proxyAddr, socks5CmdConnect, host, port)
		if rep != socks5RepSuccess {
			_ = conn.Close()
			t.Fatalf("SOCKS5 CONNECT %s:%d rep=%d, want 0", host, port, rep)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		return conn, bufio.NewReader(conn)
	}

	openTunnel := func(t *testing.T, mode string, port uint16) (net.Conn, *bufio.Reader) {
		t.Helper()
		if mode == "http-connect" {
			return openHTTPConnect(t, fmt.Sprintf("hel1.tunn:%d", port))
		}
		return openSOCKS5(t, "hel1.tunn", port)
	}

	for _, mode := range []string{"http-connect", "socks5-connect"} {
		for _, rewriteOn := range []bool{true, false} {
			suffix := "_rewrite_off"
			if rewriteOn {
				suffix = "_rewrite_on"
			}
			t.Run(mode+suffix, func(t *testing.T) {
				rewriteEnabled.Store(rewriteOn)
				conn, br := openTunnel(t, mode, portNum)
				defer conn.Close()

				reqRaw := fmt.Sprintf("GET / HTTP/1.1\r\nHost: hel1.tunn:%d\r\nOrigin: http://hel1.tunn:%d\r\nConnection: close\r\n\r\n", portNum, portNum)
				if _, err := io.WriteString(conn, reqRaw); err != nil {
					t.Fatalf("write HTTP request: %v", err)
				}
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatalf("ReadResponse: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()

				if rewriteOn {
					wantLH := fmt.Sprintf("localhost:%d", portNum)
					mu.Lock()
					gotHost, gotOrigin := lastHost, lastOrigin
					mu.Unlock()
					wantLoc := fmt.Sprintf("http://hel1.tunn:%d/next", portNum)
					if string(body) != "host="+wantLH || gotHost != wantLH || gotOrigin != "http://"+wantLH ||
						resp.Header.Get("X-Tunn-Rewrite-Host") != wantLH || resp.Header.Get("Location") != wantLoc {
						t.Fatalf("rewrite ON mismatch: body=%q host=%q orig=%q xhdr=%q loc=%q",
							body, gotHost, gotOrigin, resp.Header.Get("X-Tunn-Rewrite-Host"), resp.Header.Get("Location"))
					}
				} else {
					wantOrig := fmt.Sprintf("hel1.tunn:%d", portNum)
					if string(body) != "host="+wantOrig || resp.Header.Get("X-Tunn-Rewrite-Host") != "" {
						t.Fatalf("rewrite OFF mismatch: body=%q xhdr=%q", body, resp.Header.Get("X-Tunn-Rewrite-Host"))
					}
				}
			})
		}
	}

	t.Run("http-connect_non_http_spliced_untouched", func(t *testing.T) {
		rewriteEnabled.Store(true)
		conn, br := openHTTPConnect(t, fmt.Sprintf("hel1.tunn:%d", binPortNum))
		defer conn.Close()

		payload := []byte{0x16, 0x03, 0x01, 0x00, 0x05, 'h', 'e', 'l', 'l', 'o'}
		if _, err := conn.Write(payload); err != nil {
			t.Fatalf("write binary payload: %v", err)
		}
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(br, got); err != nil {
			t.Fatalf("read echoed binary payload: %v", err)
		}
		if string(got) != string(payload) {
			t.Fatalf("echoed payload = %x, want %x", got, payload)
		}
	})

	t.Run("ssh_ascii_banner_spliced_untouched", func(t *testing.T) {
		rewriteEnabled.Store(true)
		for _, mode := range []string{"http-connect", "socks5-connect"} {
			var conn net.Conn
			var br *bufio.Reader
			if mode == "http-connect" {
				conn, br = openHTTPConnect(t, fmt.Sprintf("hel1.tunn:%d", binPortNum))
			} else {
				conn, br = openSOCKS5(t, "hel1.tunn", binPortNum)
			}
			banner := []byte("SSH-2.0-OpenSSH\n")
			if _, err := conn.Write(banner); err != nil {
				_ = conn.Close()
				t.Fatalf("%s write SSH banner: %v", mode, err)
			}
			got := make([]byte, len(banner))
			if _, err := io.ReadFull(br, got); err != nil {
				_ = conn.Close()
				t.Fatalf("%s read echoed SSH banner: %v", mode, err)
			}
			_ = conn.Close()
			if string(got) != string(banner) {
				t.Fatalf("%s echoed SSH banner = %q, want %q", mode, string(got), string(banner))
			}
		}
	})

	t.Run("server_speaks_first_no_deadlock", func(t *testing.T) {
		bannerLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen banner: %v", err)
		}
		defer bannerLn.Close()
		go func() {
			c, err := bannerLn.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = io.WriteString(c, "220 banner\r\n")
			buf := make([]byte, 5)
			if _, err := io.ReadFull(c, buf); err == nil {
				_, _ = io.WriteString(c, "250 "+string(buf))
			}
		}()
		_, bPortStr, _ := net.SplitHostPort(bannerLn.Addr().String())
		var bPort uint16
		_, _ = fmt.Sscanf(bPortStr, "%d", &bPort)

		rewriteEnabled.Store(true)
		conn, br := openSOCKS5(t, "hel1.tunn", bPort)
		defer conn.Close()

		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read server-first banner: %v", err)
		}
		if line != "220 banner\r\n" {
			t.Fatalf("banner = %q, want %q", line, "220 banner\r\n")
		}
		if _, err := io.WriteString(conn, "HELO\n"); err != nil {
			t.Fatalf("write client reply: %v", err)
		}
		reply, err := br.ReadString('\n')
		if err != nil || reply != "250 HELO\n" {
			t.Fatalf("reply = %q, err=%v", reply, err)
		}
	})

	t.Run("keepalive_and_uppercase_trailing_dot", func(t *testing.T) {
		rewriteEnabled.Store(true)
		conn, br := openHTTPConnect(t, fmt.Sprintf("HEL1.TUNN.:%d", portNum))
		defer conn.Close()

		wantLH := fmt.Sprintf("localhost:%d", portNum)
		for i := range 2 {
			reqRaw := fmt.Sprintf("GET /req-%d HTTP/1.1\r\nHost: HEL1.TUNN.:%d\r\n\r\n", i, portNum)
			if _, err := io.WriteString(conn, reqRaw); err != nil {
				t.Fatalf("req %d write: %v", i, err)
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("req %d ReadResponse: %v", i, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if string(body) != "host="+wantLH {
				t.Fatalf("req %d body = %q, want %q", i, string(body), "host="+wantLH)
			}
			if got := resp.Header.Get("X-Tunn-Rewrite-Host"); got != wantLH {
				t.Fatalf("req %d X-Tunn-Rewrite-Host = %q, want %q", i, got, wantLH)
			}
		}
	})

	t.Run("websocket_101_upgrade", func(t *testing.T) {
		wsLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen ws: %v", err)
		}
		defer wsLn.Close()
		wsHostCh := make(chan string, 1)
		go func() {
			c, err := wsLn.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			r := bufio.NewReader(c)
			req, err := http.ReadRequest(r)
			if err != nil {
				return
			}
			wsHostCh <- req.Host + "|" + req.Header.Get("Origin")
			_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			buf := make([]byte, 4)
			if _, err := io.ReadFull(r, buf); err == nil {
				_, _ = c.Write([]byte("ok:" + string(buf)))
			}
		}()
		_, wsPortStr, _ := net.SplitHostPort(wsLn.Addr().String())
		var wsPort uint16
		_, _ = fmt.Sscanf(wsPortStr, "%d", &wsPort)

		rewriteEnabled.Store(true)
		conn, br := openHTTPConnect(t, fmt.Sprintf("hel1.tunn:%d", wsPort))
		defer conn.Close()

		reqRaw := fmt.Sprintf("GET /ws HTTP/1.1\r\nHost: hel1.tunn:%d\r\nOrigin: http://hel1.tunn:%d\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", wsPort, wsPort)
		if _, err := io.WriteString(conn, reqRaw); err != nil {
			t.Fatalf("write ws upgrade: %v", err)
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("ws ReadResponse: resp=%v err=%v", resp, err)
		}
		if got := resp.Header.Get("X-Tunn-Rewrite-Host"); got != "" {
			t.Fatalf("101 response had unexpected X-Tunn-Rewrite-Host = %q", got)
		}
		wantLH := fmt.Sprintf("localhost:%d", wsPort)
		if got := <-wsHostCh; got != wantLH+"|http://"+wantLH {
			t.Fatalf("ws upstream host|origin = %q, want %q", got, wantLH+"|http://"+wantLH)
		}
		if _, err := io.WriteString(conn, "ping"); err != nil {
			t.Fatalf("ws write frame: %v", err)
		}
		gotFrame := make([]byte, 7)
		if _, err := io.ReadFull(br, gotFrame); err != nil || string(gotFrame) != "ok:ping" {
			t.Fatalf("ws read frame = %q, err=%v", string(gotFrame), err)
		}
	})

	t.Run("refresh_evicts_toggled_keepalive_tunnel", func(t *testing.T) {
		sendReq := func(t *testing.T, conn net.Conn, br *bufio.Reader, host, path string) {
			t.Helper()
			reqRaw := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s:%d\r\n\r\n", path, host, portNum)
			if _, err := io.WriteString(conn, reqRaw); err != nil {
				t.Fatalf("write %s %s: %v", host, path, err)
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("read %s %s: %v", host, path, err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		assertClosed := func(t *testing.T, conn net.Conn, br *bufio.Reader, label string) {
			t.Helper()
			buf := make([]byte, 1)
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := br.Read(buf); err == nil {
				t.Fatalf("expected %s tunnel to be closed after RefreshTunnRewrite", label)
			}
		}

		// Open hel1.tunn (rewrite ON) and unrelated other.tunn (rewrite OFF).
		rewriteEnabled.Store(true)
		hel1On, hel1OnBr := openHTTPConnect(t, fmt.Sprintf("hel1.tunn:%d", portNum))
		defer hel1On.Close()
		otherConn, otherBr := openHTTPConnect(t, fmt.Sprintf("other.tunn:%d", portNum))
		defer otherConn.Close()

		sendReq(t, hel1On, hel1OnBr, "hel1.tunn", "/before-noop")
		sendReq(t, otherConn, otherBr, "other.tunn", "/other-1")

		// Unchanged-policy refresh must be a no-op for both tunnels.
		srv.RefreshTunnRewrite()
		sendReq(t, hel1On, hel1OnBr, "hel1.tunn", "/after-noop")
		sendReq(t, otherConn, otherBr, "other.tunn", "/other-2")

		// ON -> OFF evicts hel1.tunn while leaving unrelated other.tunn open.
		rewriteEnabled.Store(false)
		srv.RefreshTunnRewrite()
		assertClosed(t, hel1On, hel1OnBr, "ON->OFF hel1.tunn")
		sendReq(t, otherConn, otherBr, "other.tunn", "/other-3")

		// Open hel1.tunn while rewrite is OFF (verifying non-rewritten tunnels are tracked),
		// then toggle OFF -> ON and confirm eviction while other.tunn remains unaffected.
		hel1Off, hel1OffBr := openHTTPConnect(t, fmt.Sprintf("hel1.tunn:%d", portNum))
		defer hel1Off.Close()
		sendReq(t, hel1Off, hel1OffBr, "hel1.tunn", "/before-off-to-on")

		rewriteEnabled.Store(true)
		srv.RefreshTunnRewrite()
		assertClosed(t, hel1Off, hel1OffBr, "OFF->ON hel1.tunn")
		sendReq(t, otherConn, otherBr, "other.tunn", "/other-4")
	})
}

func TestMixedServerReset(t *testing.T) {
	t.Parallel()
	for _, disableUDP := range []bool{false, true} {
		mode := "tcp_and_udp"
		if disableUDP {
			mode = "tcp_only"
		}
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "ok:"+r.URL.Path)
			}))
			t.Cleanup(echoSrv.Close)
			echoAddr := echoSrv.Listener.Addr().String()

			newSrv := func(t *testing.T, autoServe bool) (*MixedServer, net.Listener, chan error) {
				t.Helper()
				srv, err := NewMixedServer(MixedConfig{
					Addr:             "127.0.0.1:0",
					DirectWhenNoExit: true,
					DisableUDP:       disableUDP,
					DirectDial: func(ctx context.Context, network, _ string) (net.Conn, error) {
						return (&net.Dialer{}).DialContext(ctx, network, echoAddr)
					},
				})
				if err != nil {
					t.Fatalf("NewMixedServer: %v", err)
				}
				ln, err := srv.Listen()
				if err != nil {
					t.Fatalf("Listen: %v", err)
				}
				serveErr := make(chan error, 1)
				if autoServe {
					go func() { serveErr <- srv.Serve(ln) }()
				}
				return srv, ln, serveErr
			}
			checkProxy := func(t *testing.T, proxyAddr, path string) {
				t.Helper()
				req := fmt.Sprintf("GET http://example.com%s HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n", path)
				resp, body := proxyRawHTTP(t, proxyAddr, req, "")
				if resp.StatusCode != http.StatusOK || body != "ok:"+path {
					t.Fatalf("proxy %s = (%d, %q), want (200, ok:%s)", proxyAddr, resp.StatusCode, body, path)
				}
			}
			closePromptly := func(t *testing.T, srv *MixedServer) {
				t.Helper()
				ch := make(chan error, 1)
				go func() { ch <- srv.Close() }()
				if err := recvWithin(t, ch, 2*time.Second, "srv.Close()"); err != nil {
					t.Fatalf("Close: %v", err)
				}
			}

			t.Run("while_serving", func(t *testing.T) {
				t.Parallel()
				srv, ln, serveErr := newSrv(t, true)
				checkProxy(t, ln.Addr().String(), "/before-reset")
				addr1, err := srv.Reset()
				if err != nil || addr1 == "" {
					t.Fatalf("Reset #1 = (%q, %v)", addr1, err)
				}
				if err := recvWithin(t, serveErr, 2*time.Second, "Serve(ln) exit after Reset"); err != nil {
					t.Fatalf("Serve(ln) returned %v, want nil", err)
				}
				checkProxy(t, addr1, "/after-reset-1")
				addr2, err := srv.Reset()
				if err != nil {
					t.Fatalf("Reset #2: %v", err)
				}
				checkProxy(t, addr2, "/after-reset-2")
				closePromptly(t, srv)
			})

			t.Run("before_serve_starts", func(t *testing.T) {
				t.Parallel()
				srv, ln, _ := newSrv(t, false)
				newAddr, err := srv.Reset()
				if err != nil || newAddr == "" {
					t.Fatalf("Reset before Serve = (%q, %v)", newAddr, err)
				}
				if err := srv.Serve(ln); err != nil {
					t.Fatalf("late Serve(ln) = %v, want nil", err)
				}
				checkProxy(t, newAddr, "/check")
				closePromptly(t, srv)
			})

			t.Run("rebinds_reclaimed_listener", func(t *testing.T) {
				t.Parallel()
				srv, ln, serveErr := newSrv(t, true)
				defer closePromptly(t, srv)
				origAddr := ln.Addr().String()
				checkProxy(t, origAddr, "/before")
				_ = ln.Close()
				recvWithin(t, serveErr, 2*time.Second, "Serve exit after external close")
				got, err := srv.Reset()
				if err != nil || got != origAddr || srv.Addr().String() != origAddr {
					t.Fatalf("Reset = (%q, %v) srv.Addr=%q, want %q", got, err, srv.Addr(), origAddr)
				}
				checkProxy(t, origAddr, "/after-rebind")
			})

			t.Run("occupied_port_falls_back_to_ephemeral", func(t *testing.T) {
				t.Parallel()
				srv, ln, serveErr := newSrv(t, true)
				defer closePromptly(t, srv)
				origAddr := ln.Addr().String()
				checkProxy(t, origAddr, "/before-fallback")
				_ = ln.Close()
				recvWithin(t, serveErr, 2*time.Second, "Serve exit after external close")
				blocker, err := net.Listen("tcp", origAddr)
				if err != nil {
					t.Fatalf("occupy %s: %v", origAddr, err)
				}
				defer blocker.Close()
				got, err := srv.Reset()
				if err != nil || got == origAddr || !strings.HasPrefix(got, "127.0.0.1:") || srv.Addr().String() != got {
					t.Fatalf("Reset fallback = (%q, %v) srv.Addr=%q, want fresh 127.0.0.1 port != %q", got, err, srv.Addr(), origAddr)
				}
				checkProxy(t, got, "/after-fallback")
			})

			t.Run("occupied_ipv6_port_preserves_ipv6_on_fallback", func(t *testing.T) {
				t.Parallel()
				probe, err := net.Listen("tcp6", "[::1]:0")
				if err != nil {
					t.Skipf("IPv6 loopback unavailable: %v", err)
				}
				_ = probe.Close()

				srv, err := NewMixedServer(MixedConfig{
					Addr:             "[::1]:0",
					DirectWhenNoExit: true,
					DisableUDP:       disableUDP,
					DirectDial: func(ctx context.Context, network, _ string) (net.Conn, error) {
						return (&net.Dialer{}).DialContext(ctx, network, echoAddr)
					},
				})
				if err != nil {
					t.Fatalf("NewMixedServer([::1]:0): %v", err)
				}
				ln, err := srv.Listen()
				if err != nil {
					t.Fatalf("Listen([::1]:0): %v", err)
				}
				defer closePromptly(t, srv)
				serveErr := make(chan error, 1)
				go func() { serveErr <- srv.Serve(ln) }()

				origAddr := ln.Addr().String()
				if !strings.HasPrefix(origAddr, "[::1]:") {
					t.Fatalf("initial addr = %q, want [::1]:<port>", origAddr)
				}
				checkProxy(t, origAddr, "/before-ipv6-fallback")

				_ = ln.Close()
				recvWithin(t, serveErr, 2*time.Second, "Serve exit after external close")
				blocker, err := net.Listen("tcp6", origAddr)
				if err != nil {
					t.Fatalf("occupy %s: %v", origAddr, err)
				}
				defer blocker.Close()

				got, err := srv.Reset()
				if err != nil || got == origAddr || !strings.HasPrefix(got, "[::1]:") || srv.Addr().String() != got {
					t.Fatalf("Reset IPv6 fallback = (%q, %v) srv.Addr=%q, want fresh [::1] port != %q", got, err, srv.Addr(), origAddr)
				}
				if !disableUDP {
					udpAddr := srv.UDPAddr()
					if udpAddr == nil || udpAddr.String() != got {
						t.Fatalf("UDPAddr = %v, want %q", udpAddr, got)
					}
				}
				checkProxy(t, got, "/after-ipv6-fallback")
			})
		})
	}
}

func TestResetFallbackAddrs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		prev string
		want []string
	}{
		{"[::1]:22880", []string{"[::1]:0", "127.0.0.1:0"}},
		{"[::1]:0", []string{"[::1]:0", "127.0.0.1:0"}},
		{"[0:0:0:0:0:0:0:1]:22880", []string{"[::1]:0", "127.0.0.1:0"}},
		{"127.0.0.1:22880", []string{"127.0.0.1:0"}},
		{"localhost:22880", []string{"127.0.0.1:0"}},
		{"[::ffff:127.0.0.1]:22880", []string{"127.0.0.1:0"}},
	}
	for _, tc := range cases {
		got := resetFallbackAddrs(tc.prev)
		if len(got) != len(tc.want) {
			t.Fatalf("resetFallbackAddrs(%q) = %v, want %v", tc.prev, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("resetFallbackAddrs(%q) = %v, want %v", tc.prev, got, tc.want)
			}
		}
	}
}

func TestMixedServerSOCKS5UDPAssociateNilClientDirectWhenNoExit(t *testing.T) {
	t.Parallel()
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "direct-ok")
	}))
	defer echoSrv.Close()
	echoAddr := echoSrv.Listener.Addr().String()

	_, proxyAddr := startMixedServer(t, MixedConfig{
		DirectWhenNoExit: true,
		DirectDial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, echoAddr)
		},
	})

	conn, rep, _ := socks5UDPAssociate(t, proxyAddr, "0.0.0.0", 0)
	_ = conn.Close()
	if rep != socks5RepGeneralFailure {
		t.Fatalf("UDP ASSOCIATE with nil Client: rep = 0x%02x, want 0x%02x", rep, socks5RepGeneralFailure)
	}
	resp, body := proxyRawHTTP(t, proxyAddr, "GET http://example.com/health HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n", "")
	if resp.StatusCode != http.StatusOK || body != "direct-ok" {
		t.Fatalf("post-UDP-error HTTP = (%d, %q), want (200, direct-ok)", resp.StatusCode, body)
	}
}

func TestMixedProxyAuthAndNoAuth(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("leaked Proxy-Authorization header: %q", r.Header.Get("Proxy-Authorization"))
		}
		_, _ = fmt.Fprintf(w, "ok %s", r.URL.Path)
	}))
	defer backend.Close()
	backendAddr := backend.Listener.Addr().String()
	bHost, bPortStr, _ := net.SplitHostPort(backendAddr)
	var bPort uint16
	_, _ = fmt.Sscanf(bPortStr, "%d", &bPort)

	socksGet := func(t *testing.T, c net.Conn, path string) string {
		t.Helper()
		req := []byte{socks5Ver, socks5CmdConnect, 0x00, AtypDomain, byte(len(bHost))}
		req = append(req, bHost...)
		req = append(req, byte(bPort>>8), byte(bPort))
		if _, err := c.Write(req); err != nil {
			t.Fatalf("write CONNECT: %v", err)
		}
		var rep [10]byte
		if _, err := io.ReadFull(c, rep[:]); err != nil || rep[1] != socks5RepSuccess {
			t.Fatalf("CONNECT reply = %x, err=%v", rep, err)
		}
		_, _ = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", path, backendAddr)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return string(body)
	}

	t.Run("accept_any_auth", func(t *testing.T) {
		_, addr := startMixedServer(t, MixedConfig{DirectWhenNoExit: true, AcceptAnyAuth: true})

		// Offer {0x02, 0x00} prefers 0x00.
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Write([]byte{socks5Ver, 2, socks5MethodUserPass, socks5MethodNoAuth})
		var m [2]byte
		if _, err := io.ReadFull(c, m[:]); err != nil || m != [2]byte{socks5Ver, socks5MethodNoAuth} {
			t.Fatalf("prefer 0x00 reply = %x, err=%v", m, err)
		}
		if got := socksGet(t, c, "/prefer00"); got != "ok /prefer00" {
			t.Fatalf("body = %q", got)
		}
		_ = c.Close()

		// Offer only 0x02 accepts arbitrary and empty credentials.
		for _, creds := range [][2]string{{"any", "pass"}, {"", ""}} {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = c.Write([]byte{socks5Ver, 1, socks5MethodUserPass})
			if _, err := io.ReadFull(c, m[:]); err != nil || m != [2]byte{socks5Ver, socks5MethodUserPass} {
				t.Fatalf("0x02 reply = %x, err=%v", m, err)
			}
			msg := append([]byte{0x01, byte(len(creds[0]))}, creds[0]...)
			msg = append(msg, byte(len(creds[1])))
			msg = append(msg, creds[1]...)
			_, _ = c.Write(msg)
			var ar [2]byte
			if _, err := io.ReadFull(c, ar[:]); err != nil || ar != [2]byte{0x01, 0x00} {
				t.Fatalf("accept-any 0x02 reply = %x, err=%v", ar, err)
			}
			if got := socksGet(t, c, "/any02"); got != "ok /any02" {
				t.Fatalf("body = %q", got)
			}
			_ = c.Close()
		}

		// Offer only unsupported method 0x01 returns 0xff.
		c, err = net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Write([]byte{socks5Ver, 1, 0x01})
		if _, err := io.ReadFull(c, m[:]); err != nil || m != [2]byte{socks5Ver, 0xff} {
			t.Fatalf("unsupported method reply = %x, err=%v", m, err)
		}
		_ = c.Close()

		// HTTP GET without creds and with arbitrary creds both succeed (header stripped).
		for _, hdr := range []string{"", "Proxy-Authorization: Basic aWdub3JlZDppZ25vcmVk\r\n"} {
			hc, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			_ = hc.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = fmt.Fprintf(hc, "GET %s/noauth-http HTTP/1.1\r\nHost: %s\r\n%sConnection: close\r\n\r\n", backend.URL, backendAddr, hdr)
			resp, err := http.ReadResponse(bufio.NewReader(hc), nil)
			if err != nil {
				_ = hc.Close()
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			_ = hc.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "ok /noauth-http" {
				t.Fatalf("noauth HTTP = (%d, %q)", resp.StatusCode, string(body))
			}
		}
	})
}

func TestMixedProxyHTTPConnectPipelinedBytes(t *testing.T) {
	t.Parallel()
	echoAddr, stopEcho := startLocalTCPEcho(t)
	defer stopEcho()

	_, proxyAddr := startMixedServer(t, MixedConfig{DirectWhenNoExit: true})

	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	raw := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\npipelined-hello", echoAddr, echoAddr)
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT response = (%v, %v), want 200", resp, err)
	}
	got := make([]byte, len("pipelined-hello"))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatalf("read echoed pipelined bytes: %v", err)
	}
	if string(got) != "pipelined-hello" {
		t.Fatalf("echoed = %q, want pipelined-hello", string(got))
	}
}

func TestMixedProxyHTTPPlainWebSocketUpgrade(t *testing.T) {
	t.Parallel()
	wsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer wsLn.Close()
	_, portStr, _ := net.SplitHostPort(wsLn.Addr().String())
	reqErrCh := make(chan error, 1)
	go func() {
		c, err := wsLn.Accept()
		if err != nil {
			reqErrCh <- err
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			reqErrCh <- err
			return
		}
		if req.Header.Get("Proxy-Authorization") != "" {
			reqErrCh <- errors.New("leaked Proxy-Authorization")
			return
		}
		wantLH := "localhost:" + portStr
		if req.Host != wantLH || req.Header.Get("Origin") != "http://"+wantLH {
			reqErrCh <- fmt.Errorf("got host=%q origin=%q, want %q", req.Host, req.Header.Get("Origin"), wantLH)
			return
		}
		reqErrCh <- nil
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_, _ = io.Copy(c, br)
	}()

	_, proxyAddr := startMixedServer(t, MixedConfig{
		DirectWhenNoExit: true,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			return net.Dial("tcp", wsLn.Addr().String())
		},
		ShouldRewriteTunn: func(host string, port uint16) bool { return true },
	})

	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("u:p"))
	_, _ = fmt.Fprintf(conn, "GET http://hel1.tunn:%s/ws HTTP/1.1\r\nHost: hel1.tunn:%s\r\nOrigin: http://hel1.tunn:%s\r\nProxy-Authorization: %s\r\nConnection: keep-alive, Upgrade\r\nUpgrade: websocket\r\n\r\n", portStr, portStr, portStr, auth)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("plain WS upgrade = (%v, %v), want 101", resp, err)
	}
	if err := <-reqErrCh; err != nil {
		t.Fatalf("backend validation: %v", err)
	}
	_, _ = io.WriteString(conn, "ws-ping\n")
	line, err := br.ReadString('\n')
	if err != nil || line != "ws-ping\n" {
		t.Fatalf("ws echo = (%q, %v), want ws-ping", line, err)
	}
}

func TestMixedProxySOCKS5EmptyDomainAndUnsupportedATYP(t *testing.T) {
	t.Parallel()
	_, proxyAddr := startMixedServer(t, MixedConfig{DirectWhenNoExit: true})

	for _, tc := range []struct {
		name string
		req  []byte
	}{
		{"empty_domain", []byte{socks5Ver, socks5CmdConnect, 0x00, AtypDomain, 0x00, 0x00, 80}},
		{"unsupported_atyp", []byte{socks5Ver, socks5CmdConnect, 0x00, 0x09, 0x00, 80}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := net.Dial("tcp", proxyAddr)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = c.Write([]byte{socks5Ver, 1, socks5MethodNoAuth})
			var m [2]byte
			_, _ = io.ReadFull(c, m[:])
			_, _ = c.Write(tc.req)
			var rep [10]byte
			if _, err := io.ReadFull(c, rep[:]); err != nil || rep[1] != socks5RepAddrNotSupported {
				t.Fatalf("reply = %x, err=%v, want rep=0x%02x", rep, err, socks5RepAddrNotSupported)
			}
		})
	}
}

func TestMixedProxySetExitRouteAndErrNoExitNodeFallback(t *testing.T) {
	t.Parallel()
	var (
		mu          sync.Mutex
		directCalls []string
		exitCalls   []string
		clearOnDial atomic.Bool
	)
	var c *Client
	c = NewClient(ClientConfig{
		Dial: func(context.Context, ExitNode) (DialResult, error) {
			return DialResult{
				Session: &fakeExitSession{
					node: "tokyo",
					dialTCPFn: func(_ context.Context, host string, port uint16) (net.Conn, error) {
						if clearOnDial.Load() {
							c.Clear()
							return nil, ErrNoExitNode
						}
						mu.Lock()
						exitCalls = append(exitCalls, fmt.Sprintf("%s:%d", host, port))
						mu.Unlock()
						c1, c2 := net.Pipe()
						go func() {
							defer c2.Close()
							_, _ = io.Copy(c2, c2)
						}()
						return c1, nil
					},
				},
				PathKind: "direct-wan",
			}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "tokyo"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	srv, proxyAddr := startMixedServer(t, MixedConfig{
		Client:           c,
		DirectWhenNoExit: true,
		DirectDial: func(_ context.Context, _, addr string) (net.Conn, error) {
			mu.Lock()
			directCalls = append(directCalls, addr)
			mu.Unlock()
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				_, _ = io.Copy(c2, c2)
			}()
			return c1, nil
		},
	})

	if got, err := srv.SetExitRoute("bypass:86"); err != nil || got != "bypass:86" || srv.ExitRoute() != "bypass:86" {
		t.Fatalf("SetExitRoute(bypass:86) = (%q, %v), ExitRoute=%q", got, err, srv.ExitRoute())
	}
	if _, err := srv.SetExitRoute("invalid:xyz"); err == nil || srv.ExitRoute() != "bypass:86" {
		t.Fatalf("invalid SetExitRoute did not fail/preserve: err=%v route=%q", err, srv.ExitRoute())
	}

	dialSOCKS := func(host string, port uint16) {
		t.Helper()
		conn, rep := socks5Connect(t, proxyAddr, socks5CmdConnect, host, port)
		if rep != socks5RepSuccess {
			t.Fatalf("CONNECT %s:%d rep = %#x", host, port, rep)
		}
		_ = conn.Close()
	}

	dialSOCKS("223.5.5.5", 443)
	dialSOCKS("8.8.8.8", 443)
	mu.Lock()
	if len(directCalls) != 1 || directCalls[0] != "223.5.5.5:443" || len(exitCalls) != 1 || exitCalls[0] != "8.8.8.8:443" {
		mu.Unlock()
		t.Fatalf("bypass:86 calls direct=%v exit=%v", directCalls, exitCalls)
	}
	directCalls, exitCalls = nil, nil
	mu.Unlock()

	if _, err := srv.SetExitRoute("only:86"); err != nil {
		t.Fatalf("SetExitRoute(only:86): %v", err)
	}
	dialSOCKS("223.5.5.5", 443)
	dialSOCKS("8.8.8.8", 443)
	mu.Lock()
	if len(directCalls) != 1 || directCalls[0] != "8.8.8.8:443" || len(exitCalls) != 1 || exitCalls[0] != "223.5.5.5:443" {
		mu.Unlock()
		t.Fatalf("only:86 calls direct=%v exit=%v", directCalls, exitCalls)
	}
	directCalls, exitCalls = nil, nil
	mu.Unlock()

	// ErrNoExitNode from exit.Client falls through to DirectDial when DirectWhenNoExit is set.
	if _, err := srv.SetExitRoute("all"); err != nil {
		t.Fatal(err)
	}
	clearOnDial.Store(true)
	dialSOCKS("example.com", 443)
	mu.Lock()
	if len(directCalls) != 1 || directCalls[0] != "example.com:443" {
		mu.Unlock()
		t.Fatalf("ErrNoExitNode fallback directCalls = %v, want [example.com:443]", directCalls)
	}
	mu.Unlock()
}

// TestMixedProxyPlainHTTPTunnRewrite exercises handleHTTPTunn plain-HTTP *.tunn
// rewriting (Host/Origin/Referer request headers, third-party preservation,
// localhost/127.0.0.1 vs external Location rewriting, X-Tunn-Rewrite-Host, and
// suppression of OnTunnHostRejected / Refresh / Cache-Control: no-store when
// rewrite is enabled).
func TestMixedProxyPlainHTTPTunnRewrite(t *testing.T) {
	t.Parallel()
	var (
		mu                          sync.Mutex
		lastHost, lastOrig, lastRef string
		portStr                     string
	)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastHost, lastOrig, lastRef = r.Host, r.Header.Get("Origin"), r.Header.Get("Referer")
		mu.Unlock()
		switch r.URL.Path {
		case "/redirect-local":
			w.Header().Set("Location", "http://localhost:"+portStr+"/after")
			w.WriteHeader(http.StatusFound)
		case "/redirect-ip":
			w.Header().Set("Location", "http://127.0.0.1:"+portStr+"/after-ip")
			w.WriteHeader(http.StatusFound)
		case "/redirect-ext":
			w.Header().Set("Location", "https://example.com/out")
			w.WriteHeader(http.StatusFound)
		case "/reject":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `Blocked request. This host ("gpu.tunn") is not allowed. server.allowedHosts`)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer backend.Close()
	_, portStr, _ = net.SplitHostPort(backend.Listener.Addr().String())
	backendAddr := backend.Listener.Addr().String()

	var rewriteEnabled atomic.Bool
	var rejCount atomic.Int32
	c := NewClient(ClientConfig{})
	defer c.Close()

	_, addr := startMixedServer(t, MixedConfig{
		Client: c,
		DialTunn: func(ctx context.Context, node string, _ uint16) (net.Conn, error) {
			if node != "gpu" {
				return nil, fmt.Errorf("unexpected node %q", node)
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", backendAddr)
		},
		ShouldRewriteTunn: func(host string, _ uint16) bool {
			return rewriteEnabled.Load() && host == "gpu.tunn"
		},
		OnTunnHostRejected: func(httprewrite.HostRejection) string {
			rejCount.Add(1)
			return "http://127.0.0.1:22879/?rewrite_prompt=abc"
		},
	})

	wantLH := "localhost:" + portStr
	tunnOrigin := "http://gpu.tunn:" + portStr
	cases := []struct {
		name                                              string
		rewrite                                           bool
		path, origin, referer, secFetchDest               string
		wantStatus                                        int
		wantHost, wantOrig, wantRef, wantLoc, wantHdrHost string
		wantRejCount                                      int32
		wantRefresh, wantCC                               string
	}{
		{"on_redirect_local", true, "/redirect-local", tunnOrigin, tunnOrigin + "/page", "", http.StatusFound, wantLH, "http://" + wantLH, "http://" + wantLH + "/page", tunnOrigin + "/after", wantLH, 0, "", ""},
		{"on_redirect_ip_third_party", true, "/redirect-ip", "https://third.example", "https://third.example/ref", "", http.StatusFound, wantLH, "https://third.example", "https://third.example/ref", tunnOrigin + "/after-ip", wantLH, 0, "", ""},
		{"on_redirect_ext", true, "/redirect-ext", "", "", "", http.StatusFound, wantLH, "", "", "https://example.com/out", wantLH, 0, "", ""},
		{"on_reject_suppressed", true, "/reject", "", "", "document", http.StatusForbidden, wantLH, "", "", "", wantLH, 0, "", ""},
		{"off_redirect_local", false, "/redirect-local", tunnOrigin, tunnOrigin + "/page", "", http.StatusFound, "gpu.tunn:" + portStr, tunnOrigin, tunnOrigin + "/page", "http://localhost:" + portStr + "/after", "", 0, "", ""},
		{"off_reject_prompts", false, "/reject", "", "", "document", http.StatusForbidden, "gpu.tunn:" + portStr, "", "", "", "", 1, "3; url=http://127.0.0.1:22879/?rewrite_prompt=abc", "no-store"},
	}

	for _, tc := range cases {
		rewriteEnabled.Store(tc.rewrite)
		var b strings.Builder
		fmt.Fprintf(&b, "GET http://gpu.tunn:%s%s HTTP/1.1\r\nHost: gpu.tunn:%s\r\nConnection: close\r\n", portStr, tc.path, portStr)
		if tc.origin != "" {
			fmt.Fprintf(&b, "Origin: %s\r\n", tc.origin)
		}
		if tc.referer != "" {
			fmt.Fprintf(&b, "Referer: %s\r\n", tc.referer)
		}
		if tc.secFetchDest != "" {
			fmt.Fprintf(&b, "Sec-Fetch-Dest: %s\r\n", tc.secFetchDest)
		}
		b.WriteString("\r\n")
		resp, _ := proxyRawHTTP(t, addr, b.String(), http.MethodGet)
		mu.Lock()
		gotHost, gotOrig, gotRef := lastHost, lastOrig, lastRef
		mu.Unlock()
		if resp.StatusCode != tc.wantStatus || gotHost != tc.wantHost || gotOrig != tc.wantOrig || gotRef != tc.wantRef ||
			resp.Header.Get("Location") != tc.wantLoc || resp.Header.Get("X-Tunn-Rewrite-Host") != tc.wantHdrHost ||
			rejCount.Load() != tc.wantRejCount || resp.Header.Get("Refresh") != tc.wantRefresh || resp.Header.Get("Cache-Control") != tc.wantCC {
			t.Fatalf("%s mismatch: status=%d host=%q orig=%q ref=%q loc=%q xhdr=%q rej=%d refresh=%q cc=%q",
				tc.name, resp.StatusCode, gotHost, gotOrig, gotRef, resp.Header.Get("Location"),
				resp.Header.Get("X-Tunn-Rewrite-Host"), rejCount.Load(), resp.Header.Get("Refresh"), resp.Header.Get("Cache-Control"))
		}
	}
}

func TestParseTunnHostStrictSingleLabel(t *testing.T) {
	t.Parallel()
	cases := []struct {
		host     string
		wantNode string
		wantOK   bool
	}{
		{"gpu.tunn", "gpu", true},
		{"My-Box.TUNN.", "my-box", true},
		{"node1.tunn", "node1", true},
		{".tunn", "", false},
		{"a.b.tunn", "", false},
		{"-bad.tunn", "", false},
		{"bad@host.tunn", "", false},
		{"example.com", "", false},
		{"127.0.0.1", "", false},
	}
	for _, tc := range cases {
		got, ok := naming.ParseTunnHost(tc.host)
		if ok != tc.wantOK || got != tc.wantNode {
			t.Errorf("naming.ParseTunnHost(%q) = (%q, %v), want (%q, %v)", tc.host, got, ok, tc.wantNode, tc.wantOK)
		}
	}
}

func TestMixedProxyDialTunnRoutingIndependentOfExit(t *testing.T) {
	t.Parallel()
	// No exit node selected on client: public hosts fail, *.tunn succeeds via DialTunn.
	c := NewClient(ClientConfig{})
	defer c.Close()

	var (
		mu         sync.Mutex
		tunnDialed []string
	)
	srv, addr := startMixedServer(t, MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: c,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			mu.Lock()
			tunnDialed = append(tunnDialed, node)
			mu.Unlock()
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				br := bufio.NewReader(c2)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
				body := "tunn:" + node
				_, _ = io.WriteString(c2, "HTTP/1.1 200 OK\r\nContent-Length: "+string(rune('0'+len(body)))+"\r\n\r\n"+body)
			}()
			return c1, nil
		},
	})
	_ = srv

	// 1. Plain HTTP to gpu.tunn:8080 succeeds without any exit node selected.
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_, _ = io.WriteString(conn, "GET http://gpu.tunn:8080/ HTTP/1.1\r\nHost: gpu.tunn:8080\r\nConnection: close\r\n\r\n")
	raw, _ := io.ReadAll(conn)
	_ = conn.Close()
	if !strings.Contains(string(raw), "200 OK") || !strings.Contains(string(raw), "tunn:gpu") {
		t.Fatalf("plain HTTP gpu.tunn response = %q, want 200 OK + tunn:gpu", string(raw))
	}

	// 2. Public host fails cleanly with 502 because no exit node is selected.
	conn2, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_, _ = io.WriteString(conn2, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	raw2, _ := io.ReadAll(conn2)
	_ = conn2.Close()
	if !strings.Contains(string(raw2), "502 Bad Gateway") {
		t.Fatalf("public host without exit = %q, want 502", string(raw2))
	}

	// 3. Multi-label a.b.tunn does NOT hit DialTunn (fails with 502 / no exit).
	conn3, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_, _ = io.WriteString(conn3, "GET http://a.b.tunn:8080/ HTTP/1.1\r\nHost: a.b.tunn:8080\r\nConnection: close\r\n\r\n")
	raw3, _ := io.ReadAll(conn3)
	_ = conn3.Close()
	if !strings.Contains(string(raw3), "502 Bad Gateway") {
		t.Fatalf("multi-label a.b.tunn = %q, want 502", string(raw3))
	}

	mu.Lock()
	defer mu.Unlock()
	if len(tunnDialed) != 1 || tunnDialed[0] != "gpu" {
		t.Fatalf("tunnDialed = %v, want [gpu]", tunnDialed)
	}
}

type fakeDirectUDPConn struct {
	sentCh   chan fakeDirectUDPPacket
	recvCh   chan fakeDirectUDPPacket
	closedCh chan struct{}
	once     sync.Once
}

type fakeDirectUDPPacket struct {
	addr    *net.UDPAddr
	payload []byte
	err     error
}

func newFakeDirectUDPConn() *fakeDirectUDPConn {
	return &fakeDirectUDPConn{
		sentCh:   make(chan fakeDirectUDPPacket, 32),
		recvCh:   make(chan fakeDirectUDPPacket, 32),
		closedCh: make(chan struct{}),
	}
}

func (f *fakeDirectUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case msg := <-f.recvCh:
		if msg.err != nil {
			return 0, nil, msg.err
		}
		n := copy(p, msg.payload)
		return n, msg.addr, nil
	case <-f.closedCh:
		return 0, nil, net.ErrClosed
	}
}

func (f *fakeDirectUDPConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-f.closedCh:
		return 0, net.ErrClosed
	default:
	}
	ua, _ := addr.(*net.UDPAddr)
	cp := append([]byte(nil), p...)
	select {
	case f.sentCh <- fakeDirectUDPPacket{addr: ua, payload: cp}:
		return len(p), nil
	case <-f.closedCh:
		return 0, net.ErrClosed
	}
}

func (f *fakeDirectUDPConn) Close() error {
	f.once.Do(func() { close(f.closedCh) })
	return nil
}

func (f *fakeDirectUDPConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}
}
func (f *fakeDirectUDPConn) SetDeadline(time.Time) error      { return nil }
func (f *fakeDirectUDPConn) SetReadDeadline(time.Time) error  { return nil }
func (f *fakeDirectUDPConn) SetWriteDeadline(time.Time) error { return nil }

func TestMixedProxySOCKS5UDPAssociateRoundTripAndCleanup(t *testing.T) {
	t.Parallel()
	var (
		nextID   atomic.Uint32
		mu       sync.Mutex
		sessions []*fakeExitUDPSession
		closedID = make(chan uint16, 8)
	)
	fakeSess := &fakeExitSession{
		node: "exit-udp",
		openUDPFn: func() (ExitUDPSession, error) {
			id := uint16(nextID.Add(1))
			u := newFakeExitUDPSession(id, func(cid uint16) {
				closedID <- cid
			})
			mu.Lock()
			sessions = append(sessions, u)
			mu.Unlock()
			return u, nil
		},
	}
	c := newSelectedClient(t, "exit-udp", DialResult{Session: fakeSess, PathKind: "direct"})

	srv, proxyAddr := startMixedServer(t, MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: c,
		ListenDirectUDP: func() (net.PacketConn, error) {
			return newFakeDirectUDPConn(), nil
		},
	})
	_ = srv
	if srv.UDPAddr() == nil || srv.UDPAddr().String() != proxyAddr {
		t.Fatalf("UDPAddr = %v, want matching TCP addr %s", srv.UDPAddr(), proxyAddr)
	}

	// Open client UDP socket and associate with pinned loopback addr.
	clientPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer clientPC.Close()
	clientAP := clientPC.LocalAddr().(*net.UDPAddr).AddrPort()

	ctrlConn, rep, bndAP := socks5UDPAssociate(t, proxyAddr, clientAP.Addr().String(), clientAP.Port())
	if rep != socks5RepSuccess {
		ctrlConn.Close()
		t.Fatalf("UDP ASSOCIATE rep = 0x%02x, want 0x00", rep)
	}
	if bndAP.String() != proxyAddr {
		ctrlConn.Close()
		t.Fatalf("BND addr = %s, want %s", bndAP, proxyAddr)
	}

	mu.Lock()
	if len(sessions) != 1 {
		mu.Unlock()
		t.Fatalf("opened UDP sessions = %d, want 1", len(sessions))
	}
	u1 := sessions[0]
	mu.Unlock()

	// 1. Send public IPv4 UDP datagram through relay -> fake exit transport sees it.
	wantTarget := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 53}
	pkt := buildSOCKS5UDPPacket(t, wantTarget, []byte("dns-query"))
	if _, err := clientPC.WriteToUDPAddrPort(pkt, bndAP); err != nil {
		t.Fatalf("WriteToUDPAddrPort: %v", err)
	}
	select {
	case got := <-u1.sentCh:
		if got.target != wantTarget || string(got.payload) != "dns-query" {
			t.Fatalf("exit got (%+v, %q), want (%+v, dns-query)", got.target, string(got.payload), wantTarget)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for datagram on fake exit transport")
	}

	// 2. Fake exit transport sends reply -> client receives SOCKS5 UDP response header.
	replySrc := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 53}
	u1.recvCh <- fakeUDPDatagram{target: replySrc, payload: []byte("dns-reply")}

	_ = clientPC.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := clientPC.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("ReadFromUDPAddrPort: %v", err)
	}
	gotSrc, gotPayload, err := parseSOCKS5UDPRequest(buf[:n])
	if err != nil {
		t.Fatalf("parseSOCKS5UDPRequest reply: %v", err)
	}
	if gotSrc != replySrc || string(gotPayload) != "dns-reply" {
		t.Fatalf("client got (%+v, %q), want (%+v, dns-reply)", gotSrc, string(gotPayload), replySrc)
	}

	// 3. Datagrams targeting *.tunn or non-public literals are dropped (never reach exit).
	droppedTargets := []TargetAddr{
		{ATYP: AtypDomain, Domain: "gpu.tunn", Port: 53},
		{ATYP: AtypDomain, Domain: "foo.tunn..", Port: 53},
		{ATYP: AtypDomain, Domain: "FOO.TUNN...", Port: 53},
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("127.0.0.1"), Port: 53},
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("10.0.0.1"), Port: 53},
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("192.168.1.1"), Port: 53},
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("169.254.169.254"), Port: 53},
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("100.64.0.1"), Port: 53},
		{ATYP: AtypIPv6, IP: netip.MustParseAddr("::1"), Port: 53},
		{ATYP: AtypIPv6, IP: netip.MustParseAddr("fe80::1"), Port: 53},
		{ATYP: AtypIPv6, IP: netip.MustParseAddr("fc00::1"), Port: 53},
	}
	for _, dt := range droppedTargets {
		dp := buildSOCKS5UDPPacket(t, dt, []byte("drop-me"))
		_, _ = clientPC.WriteToUDPAddrPort(dp, bndAP)
	}
	// Send a valid domain target right after as a fence: only the domain should arrive.
	fenceTarget := TargetAddr{ATYP: AtypDomain, Domain: "dns.example.com", Port: 53}
	_, _ = clientPC.WriteToUDPAddrPort(buildSOCKS5UDPPacket(t, fenceTarget, []byte("fence")), bndAP)
	select {
	case got := <-u1.sentCh:
		if got.target != fenceTarget || string(got.payload) != "fence" {
			t.Fatalf("expected fence target, got disallowed datagram (%+v, %q)", got.target, string(got.payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fence datagram")
	}

	// 4. Datagram from a different unauthorized UDP socket is ignored.
	roguePC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("rogue ListenUDP: %v", err)
	}
	defer roguePC.Close()
	_, _ = roguePC.WriteToUDPAddrPort(buildSOCKS5UDPPacket(t, wantTarget, []byte("rogue")), bndAP)
	select {
	case got := <-u1.sentCh:
		t.Fatalf("rogue datagram was forwarded: %+v", got)
	case <-time.After(80 * time.Millisecond):
	}

	// 5. Concurrent second association (wildcard 0.0.0.0:0) works alongside the first.
	ctrl2, rep2, bnd2 := socks5UDPAssociate(t, proxyAddr, "0.0.0.0", 0)
	if rep2 != socks5RepSuccess {
		ctrl2.Close()
		t.Fatalf("2nd UDP ASSOCIATE rep = 0x%02x, want 0x00", rep2)
	}
	client2PC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("client2 ListenUDP: %v", err)
	}
	defer client2PC.Close()

	mu.Lock()
	u2 := sessions[1]
	mu.Unlock()

	_, _ = client2PC.WriteToUDPAddrPort(buildSOCKS5UDPPacket(t, wantTarget, []byte("from-2")), bnd2)
	select {
	case got := <-u2.sentCh:
		if string(got.payload) != "from-2" {
			t.Fatalf("u2 got %q, want from-2", string(got.payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for u2 datagram")
	}

	// 6. Closing TCP control socket sends CtrlCloseUDP (closes ExitUDPSession).
	_ = ctrlConn.Close()
	select {
	case cid := <-closedID:
		if cid != u1.ID() {
			t.Fatalf("closed SessionID = %d, want %d", cid, u1.ID())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CtrlCloseUDP / ExitUDPSession.Close on control socket close")
	}

	_ = ctrl2.Close()
	select {
	case cid := <-closedID:
		if cid != u2.ID() {
			t.Fatalf("closed 2nd SessionID = %d, want %d", cid, u2.ID())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 2nd ExitUDPSession.Close")
	}
}

func TestMixedProxySOCKS5UDPAssociateRejections(t *testing.T) {
	t.Parallel()
	// 1. No exit node selected -> rejected cleanly.
	noExitClient := NewClient(ClientConfig{})
	defer noExitClient.Close()
	_, noExitAddr := startTestMixedServer(t, noExitClient)

	c0, rep0, _ := socks5UDPAssociate(t, noExitAddr, "0.0.0.0", 0)
	_ = c0.Close()
	if rep0 == socks5RepSuccess {
		t.Fatalf("UDP ASSOCIATE with no exit node succeeded, want failure rep")
	}

	// 2. With exit node selected, *.tunn and non-public literal targets are rejected with 0x02.
	fakeSess := &fakeExitSession{
		node: "exit-a",
		openUDPFn: func() (ExitUDPSession, error) {
			return newFakeExitUDPSession(1, nil), nil
		},
	}
	c := newSelectedClient(t, "exit-a", DialResult{Session: fakeSess, PathKind: "direct"})
	_, addr := startTestMixedServer(t, c)

	badTargets := []struct {
		host string
		port uint16
	}{
		{"gpu.tunn", 53},
		{"a.b.tunn", 53},
		{"foo.tunn..", 53},
		{"foo.tunn...", 53},
		{".tunn..", 53},
		{"FOO.TUNN..", 53},
		{"10.0.0.1", 53},
		{"192.168.1.1", 53},
		{"169.254.169.254", 53},
		{"100.64.0.1", 53},
		{"fe80::1", 53},
		{"fc00::1", 53},
		{"localhost", 53},
		{"printer.local", 53},
		{"[127.0.0.1]", 53},
	}
	for _, tc := range badTargets {
		conn, rep, _ := socks5UDPAssociate(t, addr, tc.host, tc.port)
		_ = conn.Close()
		if rep != socks5RepConnectionNotAllowed {
			t.Errorf("UDP ASSOCIATE(%s:%d) rep = 0x%02x, want 0x02", tc.host, tc.port, rep)
		}
	}
	cEmpty, repEmpty, _ := socks5UDPAssociate(t, addr, "   ", 53)
	_ = cEmpty.Close()
	if repEmpty != socks5RepAddrNotSupported {
		t.Errorf("UDP ASSOCIATE(whitespace domain) rep = 0x%02x, want 0x%02x", repEmpty, socks5RepAddrNotSupported)
	}
}

func TestMixedProxySOCKS5UDPAssociateIdleCleanup(t *testing.T) {
	t.Parallel()
	closedCh := make(chan uint16, 1)
	fakeSess := &fakeExitSession{
		node: "exit-idle",
		openUDPFn: func() (ExitUDPSession, error) {
			return newFakeExitUDPSession(7, func(id uint16) {
				closedCh <- id
			}), nil
		},
	}
	c := newSelectedClient(t, "exit-idle", DialResult{Session: fakeSess, PathKind: "direct"})

	srv, _ := startMixedServer(t, MixedConfig{
		Addr:           "127.0.0.1:0",
		Client:         c,
		UDPIdleTimeout: 60 * time.Millisecond,
	})
	ln := srv

	ctrl, rep, _ := socks5UDPAssociate(t, ln.Addr().String(), "0.0.0.0", 0)
	defer ctrl.Close()
	if rep != socks5RepSuccess {
		t.Fatalf("UDP ASSOCIATE rep = 0x%02x, want 0x00", rep)
	}

	select {
	case cid := <-closedCh:
		if cid != 7 {
			t.Fatalf("idle closed SessionID = %d, want 7", cid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for idle UDP association cleanup")
	}
}

func TestMixedProxySOCKS5UDPAssociateUpstreamSessionClose(t *testing.T) {
	t.Parallel()
	u := newFakeExitUDPSession(9, nil)
	fakeSess := &fakeExitSession{
		node: "exit-drop",
		openUDPFn: func() (ExitUDPSession, error) {
			return u, nil
		},
	}
	c := newSelectedClient(t, "exit-drop", DialResult{Session: fakeSess, PathKind: "direct"})

	srv, proxyAddr := startTestMixedServer(t, c)
	ctrl, rep, _ := socks5UDPAssociate(t, proxyAddr, "0.0.0.0", 0)
	defer ctrl.Close()
	if rep != socks5RepSuccess {
		t.Fatalf("UDP ASSOCIATE rep = 0x%02x, want 0x00", rep)
	}

	// Simulate upstream exit UDP session dying (e.g. QUIC conn dropped / Clear).
	_ = u.Close()

	// The SOCKS5 TCP control connection must close promptly.
	_ = ctrl.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	if _, err := ctrl.Read(b[:]); err == nil {
		t.Fatal("expected SOCKS5 TCP control connection to close after upstream UDP session close")
	}

	// Association must be unregistered from MixedServer.
	eventually(t, 2*time.Second, "dead UDP association to be unregistered", func() bool {
		srv.udpMu.Lock()
		n := len(srv.udpAssocs)
		srv.udpMu.Unlock()
		return n == 0
	})
}

func TestListenLoopbackTCPAndUDPRetriesEphemeralUDPBindFailures(t *testing.T) {
	const forcedFailures = 64
	origListenPacket := listenPacket
	t.Cleanup(func() {
		listenPacket = origListenPacket
	})

	var attempts int
	listenPacket = func(network, address string) (net.PacketConn, error) {
		attempts++
		if attempts <= forcedFailures {
			return nil, errors.New("bind: An attempt was made to access a socket in a way forbidden by its access permissions.")
		}
		return origListenPacket(network, address)
	}

	ln, udpConn, err := listenLoopbackTCPAndUDP("127.0.0.1:0")
	if err != nil {
		t.Fatalf("listenLoopbackTCPAndUDP failed after %d attempts: %v", attempts, err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = udpConn.Close()
	})

	_, tcpPort, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort(tcp %q): %v", ln.Addr().String(), err)
	}
	_, udpPort, err := net.SplitHostPort(udpConn.LocalAddr().String())
	if err != nil {
		t.Fatalf("SplitHostPort(udp %q): %v", udpConn.LocalAddr().String(), err)
	}
	if tcpPort != udpPort {
		t.Fatalf("tcp port %s != udp port %s", tcpPort, udpPort)
	}
}

func TestMixedProxySOCKS5UDPAssociateDirectRouting(t *testing.T) {
	t.Parallel()
	exitRemoteIP := netip.MustParseAddr("93.184.216.34")
	ampRelayIP := netip.MustParseAddr("203.0.113.77")
	relayDomainIP := netip.MustParseAddr("198.51.100.20")
	stunDomainIP := netip.MustParseAddr("198.51.100.30")

	u1 := newFakeExitUDPSession(1, nil)
	fakeSess := &fakeExitSession{
		node: "exit-udp-direct",
		openUDPFn: func() (ExitUDPSession, error) {
			return u1, nil
		},
	}
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{
				Session:  fakeSess,
				PathKind: "direct-wan",
				RemoteIP: exitRemoteIP,
			}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-udp-direct"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	directPC := newFakeDirectUDPConn()
	srv, proxyAddr := startMixedServer(t, MixedConfig{
		Addr:        "127.0.0.1:0",
		Client:      c,
		DirectHosts: []string{"relay.tunn.test:2222"},
		ResolveDirect: func(ctx context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "relay.tunn.test":
				return []netip.Addr{relayDomainIP}, nil
			case "stun.cloudflare.com":
				return []netip.Addr{stunDomainIP}, nil
			default:
				return nil, errors.New("unexpected resolve: " + host)
			}
		},
		ListenDirectUDP: func() (net.PacketConn, error) {
			return directPC, nil
		},
	})
	_ = srv

	eventually(t, 2*time.Second, "relayDomainIP seeded", func() bool {
		return srv.IsBypassIP(relayDomainIP)
	})
	srv.AddBypassIP(ampRelayIP)

	clientPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer clientPC.Close()
	clientAP := clientPC.LocalAddr().(*net.UDPAddr).AddrPort()

	ctrlConn, rep, bndAP := socks5UDPAssociate(t, proxyAddr, clientAP.Addr().String(), clientAP.Port())
	if rep != socks5RepSuccess {
		ctrlConn.Close()
		t.Fatalf("UDP ASSOCIATE rep = 0x%02x, want 0x00", rep)
	}
	defer ctrlConn.Close()

	// Helper to send a datagram and verify it arrived on directPC with expected IP:port,
	// then inject a reply and verify the client receives it.
	expectDirectRoundTrip := func(name string, target TargetAddr, wantIP netip.Addr, wantPort uint16) {
		t.Helper()
		payload := []byte("req-" + name)
		pkt := buildSOCKS5UDPPacket(t, target, payload)
		if _, err := clientPC.WriteToUDPAddrPort(pkt, bndAP); err != nil {
			t.Fatalf("%s write: %v", name, err)
		}
		select {
		case got := <-directPC.sentCh:
			if got.addr == nil || got.addr.AddrPort() != netip.AddrPortFrom(wantIP, wantPort) || string(got.payload) != string(payload) {
				t.Fatalf("%s directPC got (%v, %q), want (%s:%d, %q)", name, got.addr, string(got.payload), wantIP, wantPort, string(payload))
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s timed out waiting for direct UDP packet", name)
		}

		// Inject direct reply and verify round-trip back to SOCKS5 client.
		replyBody := []byte("resp-" + name)
		directPC.recvCh <- fakeDirectUDPPacket{
			addr:    net.UDPAddrFromAddrPort(netip.AddrPortFrom(wantIP, wantPort)),
			payload: replyBody,
		}
		_ = clientPC.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 2048)
		n, _, err := clientPC.ReadFromUDPAddrPort(buf)
		if err != nil {
			t.Fatalf("%s client read reply: %v", name, err)
		}
		gotSrc, gotPayload, err := parseSOCKS5UDPRequest(buf[:n])
		if err != nil {
			t.Fatalf("%s parse reply: %v", name, err)
		}
		wantSrc := TargetAddr{ATYP: AtypIPv4, IP: wantIP, Port: wantPort}
		if gotSrc != wantSrc || string(gotPayload) != string(replyBody) {
			t.Fatalf("%s client reply = (%+v, %q), want (%+v, %q)", name, gotSrc, string(gotPayload), wantSrc, string(replyBody))
		}
	}

	// 1. AddBypassIP (amp relay IP) -> direct.
	expectDirectRoundTrip("amp-ip", TargetAddr{ATYP: AtypIPv4, IP: ampRelayIP, Port: 443}, ampRelayIP, 443)
	// 2. Active exit RemoteIP -> direct.
	expectDirectRoundTrip("exit-remote-ip", TargetAddr{ATYP: AtypIPv4, IP: exitRemoteIP, Port: 443}, exitRemoteIP, 443)
	// 3. DirectHosts relay domain -> direct via ResolveDirect.
	expectDirectRoundTrip("relay-domain", TargetAddr{ATYP: AtypDomain, Domain: "relay.tunn.test", Port: 443}, relayDomainIP, 443)
	// 4. DirectHosts resolved IP literal -> direct.
	expectDirectRoundTrip("relay-ip", TargetAddr{ATYP: AtypIPv4, IP: relayDomainIP, Port: 443}, relayDomainIP, 443)
	// 5. Built-in STUN host -> direct via ResolveDirect.
	expectDirectRoundTrip("stun-host", TargetAddr{ATYP: AtypDomain, Domain: "stun.cloudflare.com", Port: 3478}, stunDomainIP, 3478)

	// 6. Self-UDP targets (IP and *.localhost) are dropped (neither directPC nor exit session receives them).
	for _, selfTarget := range []TargetAddr{
		{ATYP: AtypIPv4, IP: netip.MustParseAddr("127.0.0.1"), Port: bndAP.Port()},
		{ATYP: AtypDomain, Domain: "sub.localhost", Port: bndAP.Port()},
		{ATYP: AtypDomain, Domain: "SUB.LOCALHOST.", Port: bndAP.Port()},
	} {
		_, _ = clientPC.WriteToUDPAddrPort(buildSOCKS5UDPPacket(t, selfTarget, []byte("self")), bndAP)
	}

	// 7. Regular public target still routes through ExitUDPSession (also acts as a fence).
	pubTarget := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 53}
	if _, err := clientPC.WriteToUDPAddrPort(buildSOCKS5UDPPacket(t, pubTarget, []byte("pub-udp")), bndAP); err != nil {
		t.Fatalf("pub write: %v", err)
	}
	select {
	case got := <-u1.sentCh:
		if got.target != pubTarget || string(got.payload) != "pub-udp" {
			t.Fatalf("exit session got (%+v, %q), want (%+v, pub-udp)", got.target, string(got.payload), pubTarget)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for public UDP packet on exit session")
	}
	select {
	case extra := <-directPC.sentCh:
		t.Fatalf("unexpected extra direct UDP packet: %+v", extra)
	default:
	}

	// Closing control connection closes directPC cleanly.
	_ = ctrlConn.Close()
	select {
	case <-directPC.closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("directPC was not closed when SOCKS5 UDP association closed")
	}
}

func TestMixedProxySOCKS5UDPAssociateDirectRecvSurvivesTransientError(t *testing.T) {
	t.Parallel()
	ampRelayIP := netip.MustParseAddr("203.0.113.88")
	u1 := newFakeExitUDPSession(1, nil)
	fakeSess := &fakeExitSession{
		node: "exit-udp-transient",
		openUDPFn: func() (ExitUDPSession, error) {
			return u1, nil
		},
	}
	c := newSelectedClient(t, "exit-udp-transient", DialResult{Session: fakeSess, PathKind: "direct-wan"})

	directPC := newFakeDirectUDPConn()
	srv, _ := startMixedServer(t, MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: c,
		ListenDirectUDP: func() (net.PacketConn, error) {
			return directPC, nil
		},
	})
	ln := srv

	srv.AddBypassIP(ampRelayIP)

	clientPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer clientPC.Close()
	clientAP := clientPC.LocalAddr().(*net.UDPAddr).AddrPort()

	ctrlConn, rep, bndAP := socks5UDPAssociate(t, ln.Addr().String(), clientAP.Addr().String(), clientAP.Port())
	if rep != socks5RepSuccess {
		ctrlConn.Close()
		t.Fatalf("UDP ASSOCIATE rep = 0x%02x, want 0x00", rep)
	}
	defer ctrlConn.Close()

	// Trigger lazy directPC creation by sending one direct UDP packet.
	target := TargetAddr{ATYP: AtypIPv4, IP: ampRelayIP, Port: 443}
	if _, err := clientPC.WriteToUDPAddrPort(buildSOCKS5UDPPacket(t, target, []byte("ping")), bndAP); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case <-directPC.sentCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for direct UDP packet")
	}

	// Inject a transient ReadFrom error (e.g. WSAECONNRESET on Windows), followed
	// by a valid reply packet. The receive pump must survive and deliver the reply.
	directPC.recvCh <- fakeDirectUDPPacket{err: errors.New("transient ICMP port unreachable")}
	directPC.recvCh <- fakeDirectUDPPacket{
		addr:    net.UDPAddrFromAddrPort(netip.AddrPortFrom(ampRelayIP, 443)),
		payload: []byte("pong-after-transient"),
	}

	_ = clientPC.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := clientPC.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("ReadFromUDPAddrPort after transient error: %v", err)
	}
	gotSrc, gotPayload, err := parseSOCKS5UDPRequest(buf[:n])
	if err != nil {
		t.Fatalf("parseSOCKS5UDPRequest: %v", err)
	}
	if gotSrc != target || string(gotPayload) != "pong-after-transient" {
		t.Fatalf("got (%+v, %q), want (%+v, pong-after-transient)", gotSrc, string(gotPayload), target)
	}
}

func TestMixedProxySOCKS5UDPAssociateSTUNPortDirect(t *testing.T) {
	t.Parallel()
	tunnIP := netip.MustParseAddr("198.51.100.42")
	u1 := newFakeExitUDPSession(1, nil)
	c := newSelectedClient(t, "exit-udp-stun", DialResult{
		Session: &fakeExitSession{
			node:      "exit-udp-stun",
			openUDPFn: func() (ExitUDPSession, error) { return u1, nil },
		},
		PathKind: "direct-wan",
	})

	directPC := newFakeDirectUDPConn()
	_, proxyAddr := startMixedServer(t, MixedConfig{
		Client: c,
		ResolveDirect: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "tunn.sh" {
				return []netip.Addr{tunnIP}, nil
			}
			return nil, errors.New("unexpected resolve: " + host)
		},
		ListenDirectUDP: func() (net.PacketConn, error) { return directPC, nil },
	})

	clientPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer clientPC.Close()
	clientAP := clientPC.LocalAddr().(*net.UDPAddr).AddrPort()
	ctrlConn, rep, bndAP := socks5UDPAssociate(t, proxyAddr, clientAP.Addr().String(), clientAP.Port())
	if rep != socks5RepSuccess {
		ctrlConn.Close()
		t.Fatalf("UDP ASSOCIATE rep = 0x%02x, want 0x00", rep)
	}
	defer ctrlConn.Close()

	for _, tc := range []struct {
		target     TargetAddr
		payload    string
		wantDirect bool
	}{
		{TargetAddr{ATYP: AtypDomain, Domain: "tunn.sh", Port: stunUDPPort}, "stun-domain", true},
		{TargetAddr{ATYP: AtypIPv4, IP: tunnIP, Port: stunUDPPort}, "stun-ip", true},
		{TargetAddr{ATYP: AtypDomain, Domain: "tunn.sh", Port: 443}, "quic-domain", false},
		{TargetAddr{ATYP: AtypIPv4, IP: tunnIP, Port: 443}, "quic-ip", false},
	} {
		if _, err := clientPC.WriteToUDPAddrPort(buildSOCKS5UDPPacket(t, tc.target, []byte(tc.payload)), bndAP); err != nil {
			t.Fatalf("write %+v: %v", tc.target, err)
		}
		if tc.wantDirect {
			got := recvWithin(t, directPC.sentCh, 2*time.Second, "direct STUN packet "+tc.payload)
			wantAP := netip.AddrPortFrom(tunnIP, stunUDPPort)
			if got.addr == nil || got.addr.AddrPort() != wantAP || string(got.payload) != tc.payload {
				t.Fatalf("directPC got (%v, %q), want (%s, %q)", got.addr, string(got.payload), wantAP, tc.payload)
			}
		} else {
			got := recvWithin(t, u1.sentCh, 2*time.Second, "exit UDP packet "+tc.payload)
			if got.target != tc.target || string(got.payload) != tc.payload {
				t.Fatalf("exit session got (%+v, %q), want (%+v, %q)", got.target, string(got.payload), tc.target, tc.payload)
			}
		}
	}
	select {
	case extra := <-directPC.sentCh:
		t.Fatalf("unexpected direct UDP packet for non-3478 target: %+v", extra)
	default:
	}
}

func TestHasTunnSuffix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		host string
		want bool
	}{
		{"foo.tunn", true},
		{"foo.tunn.", true},
		{"foo.tunn..", true},
		{"foo.tunn...", true},
		{".tunn", true},
		{".tunn.", true},
		{".tunn..", true},
		{"FOO.TUNN..", true},
		{"  foo.tunn..  ", true},
		{"a.b.tunn...", true},
		{"example.com", false},
		{"example.com..", false},
		{"tunn", false},
		{"tunn..", false},
		{"foo.tunn.example.com", false},
		{"...", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := hasTunnSuffix(tc.host); got != tc.want {
			t.Errorf("hasTunnSuffix(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMixedServerCheckAndEnsureListener(t *testing.T) {
	t.Parallel()

	t.Run("healthy_preserves_active_stream_and_no_spurious_logs", func(t *testing.T) {
		t.Parallel()

		// Streaming TCP backend: echoes lines one by one while keeping the
		// connection open across CheckAndEnsureListener.
		backendLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen backend: %v", err)
		}
		defer backendLn.Close()
		go func() {
			for {
				c, err := backendLn.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					sc := bufio.NewScanner(c)
					for sc.Scan() {
						if _, err := fmt.Fprintf(c, "echo:%s\n", sc.Text()); err != nil {
							return
						}
					}
				}(c)
			}
		}()

		var logBuf lockedBuffer
		srv, err := NewMixedServer(MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DisableUDP:       true,
			Log:              &logBuf,
			DirectDial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", backendLn.Addr().String())
			},
		})
		if err != nil {
			t.Fatalf("NewMixedServer: %v", err)
		}
		ln, err := srv.Listen()
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve(ln) }()
		defer func() {
			_ = srv.Close()
			recvWithin(t, serveDone, 2*time.Second, "Serve exit")
		}()

		origAddr := ln.Addr().String()

		// Establish a long-lived SOCKS5 CONNECT stream through MixedServer.
		clientConn, err := net.DialTimeout("tcp", origAddr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		defer clientConn.Close()
		_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))

		if _, err := clientConn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
			t.Fatalf("write socks greeting: %v", err)
		}
		var methodRep [2]byte
		if _, err := io.ReadFull(clientConn, methodRep[:]); err != nil {
			t.Fatalf("read method reply: %v", err)
		}
		if methodRep != [2]byte{0x05, 0x00} {
			t.Fatalf("method reply = %x, want [05 00]", methodRep)
		}
		host := "stream.example"
		req := append([]byte{0x05, 0x01, 0x00, 0x03, byte(len(host))}, host...)
		req = append(req, 0x00, 0x50)
		if _, err := clientConn.Write(req); err != nil {
			t.Fatalf("write CONNECT: %v", err)
		}
		var connRep [10]byte
		if _, err := io.ReadFull(clientConn, connRep[:]); err != nil {
			t.Fatalf("read CONNECT reply: %v", err)
		}
		if connRep[1] != 0x00 {
			t.Fatalf("CONNECT reply status = 0x%02x, want 0x00", connRep[1])
		}

		br := bufio.NewReader(clientConn)
		if _, err := io.WriteString(clientConn, "before\n"); err != nil {
			t.Fatalf("write before: %v", err)
		}
		line1, err := br.ReadString('\n')
		if err != nil || line1 != "echo:before\n" {
			t.Fatalf("before read = (%q, %v), want echo:before", line1, err)
		}
		if got := srv.ActiveConns(); got != 1 {
			t.Fatalf("ActiveConns before probe = %d, want 1", got)
		}

		// Probe listener: must keep origAddr, report rebound == false, keep
		// the active stream intact, and emit zero log lines or leaked conns.
		gotAddr, rebound, err := srv.CheckAndEnsureListener(0)
		if err != nil {
			t.Fatalf("CheckAndEnsureListener: %v", err)
		}
		if rebound {
			t.Fatalf("CheckAndEnsureListener rebound = true, want false")
		}
		if gotAddr != origAddr {
			t.Fatalf("CheckAndEnsureListener addr = %q, want %q", gotAddr, origAddr)
		}
		if got := srv.ActiveConns(); got != 1 {
			t.Fatalf("ActiveConns after probe = %d, want 1 (probe leaked or dropped stream)", got)
		}

		// Stream must still transfer bytes across CheckAndEnsureListener.
		if _, err := io.WriteString(clientConn, "after\n"); err != nil {
			t.Fatalf("write after: %v", err)
		}
		line2, err := br.ReadString('\n')
		if err != nil || line2 != "echo:after\n" {
			t.Fatalf("after read = (%q, %v), want echo:after", line2, err)
		}

		if logs := logBuf.String(); logs != "" {
			t.Fatalf("unexpected proxy logs during healthy probe:\n%s", logs)
		}
	})

	t.Run("reclaimed_listener_rebinds_and_accepts_connections", func(t *testing.T) {
		t.Parallel()
		echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "ok:"+r.URL.Path)
		}))
		defer echoSrv.Close()
		echoAddr := echoSrv.Listener.Addr().String()

		srv, err := NewMixedServer(MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DisableUDP:       true,
			DirectDial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", echoAddr)
			},
		})
		if err != nil {
			t.Fatalf("NewMixedServer: %v", err)
		}
		ln, err := srv.Listen()
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve(ln) }()
		defer srv.Close()

		origAddr := ln.Addr().String()
		_ = ln.Close()
		recvWithin(t, serveDone, 2*time.Second, "Serve exit after external close")

		gotAddr, rebound, err := srv.CheckAndEnsureListener(0)
		if err != nil {
			t.Fatalf("CheckAndEnsureListener after close: %v", err)
		}
		if !rebound {
			t.Fatalf("rebound = false, want true")
		}
		if gotAddr != origAddr {
			t.Fatalf("gotAddr = %q, want %q", gotAddr, origAddr)
		}

		req := "GET http://example.com/rebound HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"
		resp, body := proxyRawHTTP(t, gotAddr, req, "")
		if resp.StatusCode != http.StatusOK || body != "ok:/rebound" {
			t.Fatalf("proxy after rebind = (%d, %q), want (200, ok:/rebound)", resp.StatusCode, body)
		}
	})

	t.Run("occupied_reclaimed_port_falls_back_to_ephemeral", func(t *testing.T) {
		t.Parallel()
		echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "ok:"+r.URL.Path)
		}))
		defer echoSrv.Close()
		echoAddr := echoSrv.Listener.Addr().String()

		srv, err := NewMixedServer(MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DisableUDP:       true,
			DirectDial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", echoAddr)
			},
		})
		if err != nil {
			t.Fatalf("NewMixedServer: %v", err)
		}
		ln, err := srv.Listen()
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- srv.Serve(ln) }()
		defer srv.Close()

		origAddr := ln.Addr().String()
		_ = ln.Close()
		recvWithin(t, serveDone, 2*time.Second, "Serve exit after external close")

		blocker, err := net.Listen("tcp", origAddr)
		if err != nil {
			t.Fatalf("occupy %s: %v", origAddr, err)
		}
		defer blocker.Close()

		gotAddr, rebound, err := srv.CheckAndEnsureListener(0)
		if err != nil {
			t.Fatalf("CheckAndEnsureListener occupied: %v", err)
		}
		if !rebound || gotAddr == origAddr {
			t.Fatalf("CheckAndEnsureListener = (%q, %v), want fresh addr != %q with rebound=true", gotAddr, rebound, origAddr)
		}
		req := "GET http://example.com/fallback HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"
		resp, body := proxyRawHTTP(t, gotAddr, req, "")
		if resp.StatusCode != http.StatusOK || body != "ok:/fallback" {
			t.Fatalf("proxy after fallback = (%d, %q), want (200, ok:/fallback)", resp.StatusCode, body)
		}
	})

	t.Run("closed_server_returns_err_closed", func(t *testing.T) {
		t.Parallel()
		srv, err := NewMixedServer(MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			DisableUDP:       true,
		})
		if err != nil {
			t.Fatalf("NewMixedServer: %v", err)
		}
		_ = srv.Close()
		if _, _, err := srv.CheckAndEnsureListener(0); !errors.Is(err, ErrMixedServerClosed) {
			t.Fatalf("CheckAndEnsureListener on closed server = %v, want ErrMixedServerClosed", err)
		}
	})
}

func TestClientFlushIdle(t *testing.T) {
	t.Parallel()

	var dials atomic.Int32
	var mu sync.Mutex
	var sessions []*fakeExitSession

	cl := NewClient(ClientConfig{
		Dial: func(_ context.Context, _ ExitNode) (DialResult, error) {
			dials.Add(1)
			fs := &fakeExitSession{node: "exit-a"}
			mu.Lock()
			sessions = append(sessions, fs)
			mu.Unlock()
			return DialResult{Session: fs, PathKind: "direct"}, nil
		},
	})
	defer cl.Close()

	node := ExitNode{Name: "exit-a", HostKey: "ssh-ed25519 AAAA"}
	if st, err := cl.Select(context.Background(), node); err != nil || st != StatusDirect {
		t.Fatalf("Select = (%v, %v), want (direct, nil)", st, err)
	}

	// Idle session (0 active streams) -> FlushIdle closes it and keeps SelectedNode.
	cl.FlushIdle()
	if cl.Status() != StatusIdle {
		t.Fatalf("Status after idle FlushIdle = %v, want idle", cl.Status())
	}
	if cl.SelectedNode() != node {
		t.Fatalf("SelectedNode after FlushIdle = %+v, want %+v", cl.SelectedNode(), node)
	}
	mu.Lock()
	s0 := sessions[0]
	mu.Unlock()
	if s0.closed.Load() == 0 {
		t.Fatalf("expected idle session to be closed by FlushIdle")
	}

	// Lazy re-dial on next DialTCP opens a fresh session with 1 active stream.
	conn, err := cl.DialTCP(context.Background(), "example.com", 443)
	if err != nil {
		t.Fatalf("DialTCP after FlushIdle: %v", err)
	}
	defer conn.Close()
	if dials.Load() != 2 {
		t.Fatalf("dials = %d, want 2", dials.Load())
	}

	// Active healthy session -> FlushIdle must keep it open.
	cl.FlushIdle()
	mu.Lock()
	s1 := sessions[1]
	mu.Unlock()
	if s1.closed.Load() != 0 {
		t.Fatalf("active healthy session was closed by FlushIdle")
	}
	if cl.Status() != StatusDirect {
		t.Fatalf("Status after active FlushIdle = %v, want direct", cl.Status())
	}
}
