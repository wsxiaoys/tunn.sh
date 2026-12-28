package exit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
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
)

func startTestMixedServer(t *testing.T, client *Client) (*MixedServer, string) {
	t.Helper()
	srv, err := NewMixedServer(MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: client,
	})
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	return srv, ln.Addr().String()
}

func TestMixedProxyRejectsNonLoopbackBind(t *testing.T) {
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
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: dialSess, PathKind: "direct"}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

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

	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: sess, PathKind: "direct"}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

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

		ms, err := NewMixedServer(MixedConfig{
			Addr:             "127.0.0.1:0",
			DirectWhenNoExit: true,
			Username:         "u",
			Password:         "p",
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
		if err != nil {
			t.Fatalf("NewMixedServer: %v", err)
		}
		ln, err := ms.Listen()
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- ms.Serve(ln) }()
		t.Cleanup(func() {
			_ = ms.Close()
			<-done
		})

		pc, err := net.Dial("tcp", ln.Addr().String())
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

func socks5Connect(t *testing.T, proxyAddr string, cmd byte, domain string, port uint16) (net.Conn, byte) {
	t.Helper()
	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("Dial proxy: %v", err)
	}
	// Greeting: VER=5, NMETHODS=1, METHOD=0x00 (no auth).
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("write greeting: %v", err)
	}
	var gResp [2]byte
	if _, err := io.ReadFull(conn, gResp[:]); err != nil {
		t.Fatalf("read greeting resp: %v", err)
	}
	if gResp[0] != 0x05 || gResp[1] != 0x00 {
		t.Fatalf("greeting resp = %x, want 0500", gResp)
	}

	// Request with ATYP=0x03 (domain).
	req := make([]byte, 0, 5+len(domain)+2)
	req = append(req, 0x05, cmd, 0x00, AtypDomain, byte(len(domain)))
	req = append(req, domain...)
	req = binary.BigEndian.AppendUint16(req, port)
	if _, err := conn.Write(req); err != nil {
		t.Fatalf("write req: %v", err)
	}

	var rep [10]byte
	if _, err := io.ReadFull(conn, rep[:]); err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if rep[0] != 0x05 {
		t.Fatalf("reply ver = 0x%02x, want 0x05", rep[0])
	}
	return conn, rep[1]
}

func TestMixedProxySOCKS5DomainConnectAndUDPAssociate(t *testing.T) {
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
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: sess, PathKind: "direct"}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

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

func TestMixedProxyNoExitSelectedAndTunnRejected(t *testing.T) {
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: &fakeExitSession{node: node.Name}, PathKind: "direct"}, nil
		},
	})
	defer c.Close()

	_, addr := startTestMixedServer(t, c)

	// No exit node selected -> HTTP CONNECT 502, plain HTTP 502, SOCKS5 error.
	for _, raw := range []string{
		"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n",
		"GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n",
	} {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		_, _ = io.WriteString(conn, raw)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			_ = conn.Close()
			t.Fatalf("ReadResponse: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = conn.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("no-exit HTTP status = %d (body=%q), want 502", resp.StatusCode, string(body))
		}
	}
	sConn, rep := socks5Connect(t, addr, socks5CmdConnect, "example.com", 443)
	_ = sConn.Close()
	if rep == socks5RepSuccess {
		t.Fatalf("no-exit SOCKS5 rep = 0x00, want error")
	}

	// Select an exit node, then verify *.tunn is rejected with "not routed" in both HTTP and SOCKS5.
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	for _, raw := range []string{
		"CONNECT laptop.tunn:8080 HTTP/1.1\r\nHost: laptop.tunn:8080\r\n\r\n",
		"GET http://laptop.tunn:8080/health HTTP/1.1\r\nHost: laptop.tunn:8080\r\n\r\n",
	} {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		_, _ = io.WriteString(conn, raw)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			_ = conn.Close()
			t.Fatalf("ReadResponse: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = conn.Close()
		if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "not routed") {
			t.Fatalf("*.tunn HTTP: status=%d body=%q, want 502 with 'not routed'", resp.StatusCode, string(body))
		}
	}

	tConn, tRep := socks5Connect(t, addr, socks5CmdConnect, "laptop.tunn", 8080)
	_ = tConn.Close()
	if tRep != socks5RepConnectionNotAllowed {
		t.Fatalf("*.tunn SOCKS5 rep = 0x%02x, want 0x02 (not allowed)", tRep)
	}
}

func TestMixedProxyNodeSwapKeepsListenerOpen(t *testing.T) {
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

	srv, err := NewMixedServer(MixedConfig{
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
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	addr := ln.Addr().String()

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
	var (
		mu        sync.Mutex
		dialCalls int
	)
	sess := &fakeExitSession{
		node: "exit-a",
		dialTCPFn: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			mu.Lock()
			dialCalls++
			mu.Unlock()
			return nil, fmt.Errorf("unexpected exit dial to %s:%d", host, port)
		},
	}
	c := NewClient(ClientConfig{
		Dial: func(ctx context.Context, node ExitNode) (DialResult, error) {
			return DialResult{Session: sess, PathKind: "direct"}, nil
		},
	})
	defer c.Close()
	if _, err := c.Select(context.Background(), ExitNode{Name: "exit-a"}); err != nil {
		t.Fatalf("Select: %v", err)
	}

	srv, addr := startTestMixedServer(t, c)
	port := uint16(srv.Addr().(*net.TCPAddr).Port)

	for _, targetHost := range []string{"127.0.0.1", "localhost", "LOCALHOST.", "sub.localhost", "SUB.LOCALHOST.", "::1", "::ffff:127.0.0.1"} {
		// 1. SOCKS5 CONNECT to self -> repConnectionNotAllowed (0x02)
		sc, rep := socks5Connect(t, addr, socks5CmdConnect, targetHost, port)
		_ = sc.Close()
		if rep != socks5RepConnectionNotAllowed {
			t.Errorf("SOCKS5 CONNECT %s:%d rep = 0x%02x, want 0x%02x", targetHost, port, rep, socks5RepConnectionNotAllowed)
		}

		// 2. HTTP CONNECT to self -> 502 Bad Gateway
		hc, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("Dial HTTP CONNECT: %v", err)
		}
		target := net.JoinHostPort(targetHost, fmt.Sprintf("%d", port))
		_, _ = fmt.Fprintf(hc, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
		resp, err := http.ReadResponse(bufio.NewReader(hc), &http.Request{Method: http.MethodConnect})
		_ = hc.Close()
		if err != nil {
			t.Fatalf("HTTP CONNECT %s ReadResponse: %v", target, err)
		}
		if resp.StatusCode != http.StatusBadGateway {
			t.Errorf("HTTP CONNECT %s status = %d, want 502", target, resp.StatusCode)
		}

		// 3. Plain HTTP forward to self -> 502 Bad Gateway
		fc, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("Dial HTTP forward: %v", err)
		}
		_, _ = fmt.Fprintf(fc, "GET http://%s/ HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target, target)
		fresp, err := http.ReadResponse(bufio.NewReader(fc), &http.Request{Method: http.MethodGet})
		_ = fc.Close()
		if err != nil {
			t.Fatalf("HTTP forward %s ReadResponse: %v", target, err)
		}
		if fresp.StatusCode != http.StatusBadGateway {
			t.Errorf("HTTP forward %s status = %d, want 502", target, fresp.StatusCode)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if dialCalls != 0 {
		t.Fatalf("exit session DialTCP called %d times for self-targets, want 0", dialCalls)
	}
}

func TestMixedProxyExitSelfIPBypass(t *testing.T) {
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

	srv, err := NewMixedServer(MixedConfig{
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
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	proxyAddr := ln.Addr().String()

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

	srv, err := NewMixedServer(MixedConfig{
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
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	proxyAddr := ln.Addr().String()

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
	var (
		mu            sync.Mutex
		exitCalls     []string
		directCalls   []string
		tunnDialCalls []string
		tunnHTTPCalls []string
	)
	resetCalls := func() {
		mu.Lock()
		exitCalls = nil
		directCalls = nil
		tunnDialCalls = nil
		tunnHTTPCalls = nil
		mu.Unlock()
	}
	assertNoUpstreamCalls := func(t *testing.T, label string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(exitCalls) != 0 || len(directCalls) != 0 || len(tunnDialCalls) != 0 || len(tunnHTTPCalls) != 0 {
			t.Fatalf("%s invoked upstream dialer: exit=%v direct=%v dialTunn=%v tunnHTTP=%v",
				label, exitCalls, directCalls, tunnDialCalls, tunnHTTPCalls)
		}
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
						return nil, fmt.Errorf("unexpected exit dial %s:%d", host, port)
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

	srv, err := NewMixedServer(MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: c,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			mu.Lock()
			tunnDialCalls = append(tunnDialCalls, fmt.Sprintf("%s:%d", node, port))
			mu.Unlock()
			return nil, fmt.Errorf("unexpected DialTunn %s:%d", node, port)
		},
		DirectDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			directCalls = append(directCalls, addr)
			mu.Unlock()
			return nil, fmt.Errorf("unexpected direct dial %s", addr)
		},
	})
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	proxyAddr := ln.Addr().String()

	badHosts := []string{
		"a.b.tunn",
		"sub.node.tunn.",
		".tunn",
		".tunn.",
		"-bad.tunn",
		"bad_label.tunn",
		"A.B.TUNN",
	}

	for _, host := range badHosts {
		// 1. SOCKS5 CONNECT
		resetCalls()
		sc, rep := socks5Connect(t, proxyAddr, socks5CmdConnect, host, 8080)
		_ = sc.Close()
		if rep != socks5RepConnectionNotAllowed {
			t.Fatalf("SOCKS5 CONNECT %q rep = 0x%02x, want 0x%02x", host, rep, socks5RepConnectionNotAllowed)
		}
		assertNoUpstreamCalls(t, "SOCKS5 CONNECT "+host)

		// 2. HTTP CONNECT
		resetCalls()
		hc, err := net.Dial("tcp", proxyAddr)
		if err != nil {
			t.Fatalf("Dial HTTP CONNECT %q: %v", host, err)
		}
		_, _ = fmt.Fprintf(hc, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n\r\n", host, host)
		hresp, err := http.ReadResponse(bufio.NewReader(hc), &http.Request{Method: http.MethodConnect})
		if err != nil {
			_ = hc.Close()
			t.Fatalf("HTTP CONNECT %q ReadResponse: %v", host, err)
		}
		hbody, _ := io.ReadAll(hresp.Body)
		_ = hresp.Body.Close()
		_ = hc.Close()
		if hresp.StatusCode != http.StatusBadGateway {
			t.Fatalf("HTTP CONNECT %q status = %d, want 502 (body %q)", host, hresp.StatusCode, string(hbody))
		}
		if !strings.Contains(string(hbody), "invalid .tunn host") {
			t.Fatalf("HTTP CONNECT %q body = %q, want invalid .tunn host error", host, string(hbody))
		}
		assertNoUpstreamCalls(t, "HTTP CONNECT "+host)

		// 3. Plain HTTP forward
		resetCalls()
		fc, err := net.Dial("tcp", proxyAddr)
		if err != nil {
			t.Fatalf("Dial plain HTTP %q: %v", host, err)
		}
		_, _ = fmt.Fprintf(fc, "GET http://%s:8080/test HTTP/1.1\r\nHost: %s:8080\r\nConnection: close\r\n\r\n", host, host)
		fresp, err := http.ReadResponse(bufio.NewReader(fc), &http.Request{Method: http.MethodGet})
		if err != nil {
			_ = fc.Close()
			t.Fatalf("plain HTTP %q ReadResponse: %v", host, err)
		}
		fbody, _ := io.ReadAll(fresp.Body)
		_ = fresp.Body.Close()
		_ = fc.Close()
		if fresp.StatusCode != http.StatusBadGateway {
			t.Fatalf("plain HTTP %q status = %d, want 502 (body %q)", host, fresp.StatusCode, string(fbody))
		}
		if !strings.Contains(string(fbody), "invalid .tunn host") {
			t.Fatalf("plain HTTP %q body = %q, want invalid .tunn host error", host, string(fbody))
		}
		assertNoUpstreamCalls(t, "plain HTTP "+host)
	}
}

func TestStripHopByHopHeaders(t *testing.T) {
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

type closeTrackingConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeTrackingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func TestMixedServerCloseUnblocksSilentConnectUpstreams(t *testing.T) {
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

	srv, err := NewMixedServer(MixedConfig{
		Addr:   "127.0.0.1:0",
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
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-serveDone
	})
	proxyAddr := ln.Addr().String()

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

	for _, mode := range []string{"http-connect", "socks5-connect"} {
		t.Run(mode+"_rewrite_on", func(t *testing.T) {
			rewriteEnabled.Store(true)
			var conn net.Conn
			var br *bufio.Reader
			if mode == "http-connect" {
				conn, br = openHTTPConnect(t, fmt.Sprintf("hel1.tunn:%d", portNum))
			} else {
				conn, br = openSOCKS5(t, "hel1.tunn", portNum)
			}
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

			wantLH := fmt.Sprintf("localhost:%d", portNum)
			if string(body) != "host="+wantLH {
				t.Fatalf("body = %q, want %q", string(body), "host="+wantLH)
			}
			mu.Lock()
			gotHost, gotOrigin := lastHost, lastOrigin
			mu.Unlock()
			if gotHost != wantLH {
				t.Fatalf("upstream Host = %q, want %q", gotHost, wantLH)
			}
			if gotOrigin != "http://"+wantLH {
				t.Fatalf("upstream Origin = %q, want %q", gotOrigin, "http://"+wantLH)
			}
			if got := resp.Header.Get("X-Tunn-Rewrite-Host"); got != wantLH {
				t.Fatalf("X-Tunn-Rewrite-Host = %q, want %q", got, wantLH)
			}
			wantLoc := fmt.Sprintf("http://hel1.tunn:%d/next", portNum)
			if got := resp.Header.Get("Location"); got != wantLoc {
				t.Fatalf("Location = %q, want %q", got, wantLoc)
			}
		})

		t.Run(mode+"_rewrite_off", func(t *testing.T) {
			rewriteEnabled.Store(false)
			var conn net.Conn
			var br *bufio.Reader
			if mode == "http-connect" {
				conn, br = openHTTPConnect(t, fmt.Sprintf("hel1.tunn:%d", portNum))
			} else {
				conn, br = openSOCKS5(t, "hel1.tunn", portNum)
			}
			defer conn.Close()

			reqRaw := fmt.Sprintf("GET / HTTP/1.1\r\nHost: hel1.tunn:%d\r\nConnection: close\r\n\r\n", portNum)
			if _, err := io.WriteString(conn, reqRaw); err != nil {
				t.Fatalf("write HTTP request: %v", err)
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("ReadResponse: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			wantOrig := fmt.Sprintf("hel1.tunn:%d", portNum)
			if string(body) != "host="+wantOrig {
				t.Fatalf("body = %q, want %q", string(body), "host="+wantOrig)
			}
			if got := resp.Header.Get("X-Tunn-Rewrite-Host"); got != "" {
				t.Fatalf("unexpected X-Tunn-Rewrite-Host = %q when rewrite is off", got)
			}
		})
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

func TestMixedServerResetWhileServing(t *testing.T) {
	for _, disableUDP := range []bool{false, true} {
		name := "tcp_and_udp"
		if disableUDP {
			name = "tcp_only"
		}
		t.Run(name, func(t *testing.T) {
			echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "ok:"+r.URL.Path)
			}))
			defer echoSrv.Close()
			echoAddr := echoSrv.Listener.Addr().String()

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

			serveErrCh := make(chan error, 1)
			go func() {
				serveErrCh <- srv.Serve(ln)
			}()

			checkProxy := func(proxyAddr, path string) {
				t.Helper()
				conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
				if err != nil {
					t.Fatalf("dial proxy %s: %v", proxyAddr, err)
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				_, err = fmt.Fprintf(conn, "GET http://example.com%s HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n", path)
				if err != nil {
					t.Fatalf("write request: %v", err)
				}
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				if err != nil {
					t.Fatalf("ReadResponse: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK || string(body) != "ok:"+path {
					t.Fatalf("proxy %s response = %d %q, want 200 %q", proxyAddr, resp.StatusCode, string(body), "ok:"+path)
				}
			}

			checkProxy(ln.Addr().String(), "/before-reset")

			addr1, err := srv.Reset()
			if err != nil {
				t.Fatalf("Reset #1: %v", err)
			}
			if addr1 == "" {
				t.Fatal("Reset #1 returned empty addr")
			}

			select {
			case err := <-serveErrCh:
				if err != nil {
					t.Fatalf("Serve(ln) returned %v after Reset, want nil", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Serve(ln) did not exit promptly after Reset")
			}

			checkProxy(addr1, "/after-reset-1")

			addr2, err := srv.Reset()
			if err != nil {
				t.Fatalf("Reset #2: %v", err)
			}
			checkProxy(addr2, "/after-reset-2")

			closeDone := make(chan error, 1)
			go func() { closeDone <- srv.Close() }()
			select {
			case err := <-closeDone:
				if err != nil {
					t.Fatalf("Close: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Close() hung after Reset")
			}
		})
	}
}

func TestMixedServerResetBeforeServeStarts(t *testing.T) {
	for _, disableUDP := range []bool{false, true} {
		name := "tcp_and_udp"
		if disableUDP {
			name = "tcp_only"
		}
		t.Run(name, func(t *testing.T) {
			echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "rebound:"+r.URL.Path)
			}))
			defer echoSrv.Close()
			echoAddr := echoSrv.Listener.Addr().String()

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

			// Simulate Reset() running before the Serve(ln) goroutine acquires s.mu.
			newAddr, err := srv.Reset()
			if err != nil {
				t.Fatalf("Reset before Serve: %v", err)
			}
			if newAddr == "" {
				t.Fatal("Reset before Serve returned empty addr")
			}

			// Late Serve(ln) must exit cleanly without clobbering the rebound listener.
			if err := srv.Serve(ln); err != nil {
				t.Fatalf("late Serve(ln) returned %v, want nil", err)
			}

			conn, err := net.DialTimeout("tcp", newAddr, 2*time.Second)
			if err != nil {
				t.Fatalf("dial rebound proxy %s: %v", newAddr, err)
			}
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			_, err = io.WriteString(conn, "GET http://example.com/check HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
			if err != nil {
				_ = conn.Close()
				t.Fatalf("write request: %v", err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				_ = conn.Close()
				t.Fatalf("ReadResponse: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			_ = conn.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "rebound:/check" {
				t.Fatalf("rebound response = %d %q, want 200 %q", resp.StatusCode, string(body), "rebound:/check")
			}

			closeDone := make(chan error, 1)
			go func() { closeDone <- srv.Close() }()
			select {
			case err := <-closeDone:
				if err != nil {
					t.Fatalf("Close: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Close() hung after Reset-before-Serve")
			}
		})
	}
}

func TestMixedServerSOCKS5UDPAssociateNilClientDirectWhenNoExit(t *testing.T) {
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "direct-ok")
	}))
	defer echoSrv.Close()
	echoAddr := echoSrv.Listener.Addr().String()

	srv, err := NewMixedServer(MixedConfig{
		Addr:             "127.0.0.1:0",
		DirectWhenNoExit: true,
		DisableUDP:       false,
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
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})

	addr := ln.Addr().String()

	// Send SOCKS5 UDP ASSOCIATE with wildcard IPv4 0.0.0.0:0.
	// With Client == nil and DirectWhenNoExit == true, the server must reply
	// cleanly with a SOCKS5 error (0x01 General Failure) instead of panicking.
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	if _, err := conn.Write([]byte{socks5Ver, 1, socks5MethodNoAuth}); err != nil {
		t.Fatalf("write greeting: %v", err)
	}
	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		t.Fatalf("read greeting reply: %v", err)
	}
	if methodResp != [2]byte{socks5Ver, socks5MethodNoAuth} {
		t.Fatalf("method reply = %x, want 0500", methodResp)
	}

	req := []byte{socks5Ver, socks5CmdUDPAssociate, 0x00, AtypIPv4, 0, 0, 0, 0, 0, 0}
	if _, err := conn.Write(req); err != nil {
		t.Fatalf("write UDP ASSOCIATE: %v", err)
	}
	var rep [10]byte
	if _, err := io.ReadFull(conn, rep[:]); err != nil {
		t.Fatalf("read UDP ASSOCIATE reply: %v", err)
	}
	if rep[0] != socks5Ver || rep[1] != socks5RepGeneralFailure {
		t.Fatalf("UDP ASSOCIATE reply = %x, want ver=0x05 rep=0x%02x", rep, socks5RepGeneralFailure)
	}

	// Verify the server is still healthy and serves a direct HTTP request.
	hConn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy after UDP ASSOCIATE: %v", err)
	}
	defer hConn.Close()
	_ = hConn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(hConn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write HTTP request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(hConn), nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "direct-ok" {
		t.Fatalf("follow-up HTTP response = %d %q, want 200 direct-ok", resp.StatusCode, string(body))
	}
}

func TestMixedProxyAuthAndNoAuth(t *testing.T) {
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

	startMixed := func(t *testing.T, cfg MixedConfig) string {
		t.Helper()
		cfg.Addr = "127.0.0.1:0"
		cfg.DirectWhenNoExit = true
		srv, err := NewMixedServer(cfg)
		if err != nil {
			t.Fatalf("NewMixedServer: %v", err)
		}
		ln, err := srv.Listen()
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ln) }()
		t.Cleanup(func() {
			_ = srv.Close()
			<-done
		})
		return ln.Addr().String()
	}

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

	t.Run("mandatory_auth", func(t *testing.T) {
		addr := startMixed(t, MixedConfig{Username: "alice", Password: "secret"})
		authHdr := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret"))

		// SOCKS5 rejects no-auth with 0xff and closes connection.
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Write([]byte{socks5Ver, 1, socks5MethodNoAuth})
		var m [2]byte
		if _, err := io.ReadFull(c, m[:]); err != nil || m != [2]byte{socks5Ver, 0xff} {
			t.Fatalf("no-auth reply = %x, err=%v, want [05 ff]", m, err)
		}
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("expected EOF after refused greeting, got %v", err)
		}
		_ = c.Close()

		// SOCKS5 rejects wrong password and wrong user with 0x01.
		for _, bad := range [][2]string{{"alice", "wrong"}, {"wrong", "secret"}} {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = c.Write([]byte{socks5Ver, 1, socks5MethodUserPass})
			if _, err := io.ReadFull(c, m[:]); err != nil || m != [2]byte{socks5Ver, socks5MethodUserPass} {
				t.Fatalf("method reply = %x, err=%v", m, err)
			}
			msg := append([]byte{0x01, byte(len(bad[0]))}, bad[0]...)
			msg = append(msg, byte(len(bad[1])))
			msg = append(msg, bad[1]...)
			_, _ = c.Write(msg)
			var ar [2]byte
			if _, err := io.ReadFull(c, ar[:]); err != nil || ar != [2]byte{0x01, 0x01} {
				t.Fatalf("bad creds %v auth reply = %x, err=%v", bad, ar, err)
			}
			_ = c.Close()
		}

		// SOCKS5 accepts valid credentials.
		c, err = net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Write([]byte{socks5Ver, 1, socks5MethodUserPass})
		if _, err := io.ReadFull(c, m[:]); err != nil || m != [2]byte{socks5Ver, socks5MethodUserPass} {
			t.Fatalf("method reply = %x, err=%v", m, err)
		}
		_, _ = c.Write([]byte{0x01, 5, 'a', 'l', 'i', 'c', 'e', 6, 's', 'e', 'c', 'r', 'e', 't'})
		var ar [2]byte
		if _, err := io.ReadFull(c, ar[:]); err != nil || ar != [2]byte{0x01, 0x00} {
			t.Fatalf("valid auth reply = %x, err=%v", ar, err)
		}
		if got := socksGet(t, c, "/socks-authed"); got != "ok /socks-authed" {
			t.Fatalf("body = %q", got)
		}

		// HTTP GET & CONNECT without Proxy-Authorization return 407.
		for _, raw := range []string{
			"GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n",
			"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n",
		} {
			hc, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			_ = hc.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = io.WriteString(hc, raw)
			resp, err := http.ReadResponse(bufio.NewReader(hc), nil)
			if err != nil {
				_ = hc.Close()
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			_ = hc.Close()
			if resp.StatusCode != http.StatusProxyAuthRequired {
				t.Fatalf("unauthed HTTP status = %d, want 407", resp.StatusCode)
			}
		}

		// HTTP GET with valid Basic Proxy-Authorization succeeds and strips header.
		hc, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer hc.Close()
		_ = hc.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = fmt.Fprintf(hc, "GET %s/http-authed HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\nConnection: close\r\n\r\n", backend.URL, backendAddr, authHdr)
		resp, err := http.ReadResponse(bufio.NewReader(hc), nil)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "ok /http-authed" {
			t.Fatalf("authed HTTP = (%d, %q)", resp.StatusCode, string(body))
		}
	})

	t.Run("accept_any_auth", func(t *testing.T) {
		addr := startMixed(t, MixedConfig{AcceptAnyAuth: true})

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
	echoAddr := echoLn.Addr().String()

	srv, err := NewMixedServer(MixedConfig{
		Addr:             "127.0.0.1:0",
		DirectWhenNoExit: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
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

	srv, err := NewMixedServer(MixedConfig{
		Addr:             "127.0.0.1:0",
		DirectWhenNoExit: true,
		Username:         "u",
		Password:         "p",
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			return net.Dial("tcp", wsLn.Addr().String())
		},
		ShouldRewriteTunn: func(host string, port uint16) bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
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
	srv, err := NewMixedServer(MixedConfig{Addr: "127.0.0.1:0", DirectWhenNoExit: true})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})

	for _, tc := range []struct {
		name string
		req  []byte
	}{
		{"empty_domain", []byte{socks5Ver, socks5CmdConnect, 0x00, AtypDomain, 0x00, 0x00, 80}},
		{"unsupported_atyp", []byte{socks5Ver, socks5CmdConnect, 0x00, 0x09, 0x00, 80}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := net.Dial("tcp", ln.Addr().String())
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

	srv, err := NewMixedServer(MixedConfig{
		Addr:             "127.0.0.1:0",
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
	if err != nil {
		t.Fatal(err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})

	if got, err := srv.SetExitRoute("bypass:86"); err != nil || got != "bypass:86" || srv.ExitRoute() != "bypass:86" {
		t.Fatalf("SetExitRoute(bypass:86) = (%q, %v), ExitRoute=%q", got, err, srv.ExitRoute())
	}
	if _, err := srv.SetExitRoute("invalid:xyz"); err == nil || srv.ExitRoute() != "bypass:86" {
		t.Fatalf("invalid SetExitRoute did not fail/preserve: err=%v route=%q", err, srv.ExitRoute())
	}

	dialSOCKS := func(host string, port uint16) {
		t.Helper()
		conn, rep := socks5Connect(t, ln.Addr().String(), socks5CmdConnect, host, port)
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
	var (
		mu       sync.Mutex
		lastHost string
		lastOrig string
		lastRef  string
	)
	var portStr string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastHost = r.Host
		lastOrig = r.Header.Get("Origin")
		lastRef = r.Header.Get("Referer")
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

	var (
		rewriteEnabled atomic.Bool
		rejCount       atomic.Int32
	)
	c := NewClient(ClientConfig{})
	defer c.Close()

	srv, err := NewMixedServer(MixedConfig{
		Addr:   "127.0.0.1:0",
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
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-serveDone
	})
	addr := ln.Addr().String()

	doPlain := func(t *testing.T, path, origin, referer, secFetchDest string) *http.Response {
		t.Helper()
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		var b strings.Builder
		fmt.Fprintf(&b, "GET http://gpu.tunn:%s%s HTTP/1.1\r\nHost: gpu.tunn:%s\r\nConnection: close\r\n", portStr, path, portStr)
		if origin != "" {
			fmt.Fprintf(&b, "Origin: %s\r\n", origin)
		}
		if referer != "" {
			fmt.Fprintf(&b, "Referer: %s\r\n", referer)
		}
		if secFetchDest != "" {
			fmt.Fprintf(&b, "Sec-Fetch-Dest: %s\r\n", secFetchDest)
		}
		b.WriteString("\r\n")
		if _, err := io.WriteString(conn, b.String()); err != nil {
			t.Fatalf("write request: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
		if err != nil {
			t.Fatalf("ReadResponse(%s): %v", path, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp
	}

	wantLH := "localhost:" + portStr

	// 1. Rewrite ON: rewrites same-origin Host/Origin/Referer, localhost/127.0.0.1 Location,
	// preserves third-party Origin/Referer & external Location, sets X-Tunn-Rewrite-Host,
	// and suppresses OnTunnHostRejected / Refresh / Cache-Control: no-store.
	rewriteEnabled.Store(true)
	resp := doPlain(t, "/redirect-local", "http://gpu.tunn:"+portStr, "http://gpu.tunn:"+portStr+"/page", "")
	mu.Lock()
	gotHost, gotOrig, gotRef := lastHost, lastOrig, lastRef
	mu.Unlock()
	if gotHost != wantLH || gotOrig != "http://"+wantLH || gotRef != "http://"+wantLH+"/page" {
		t.Fatalf("rewrite ON request headers = (%q, %q, %q), want localhost:%s", gotHost, gotOrig, gotRef, portStr)
	}
	if got := resp.Header.Get("Location"); got != "http://gpu.tunn:"+portStr+"/after" {
		t.Fatalf("rewrite ON localhost Location = %q, want http://gpu.tunn:%s/after", got, portStr)
	}
	if got := resp.Header.Get("X-Tunn-Rewrite-Host"); got != wantLH {
		t.Fatalf("rewrite ON X-Tunn-Rewrite-Host = %q, want %q", got, wantLH)
	}

	resp = doPlain(t, "/redirect-ip", "https://third.example", "https://third.example/ref", "")
	mu.Lock()
	gotOrig, gotRef = lastOrig, lastRef
	mu.Unlock()
	if gotOrig != "https://third.example" || gotRef != "https://third.example/ref" {
		t.Fatalf("third-party Origin/Referer modified: (%q, %q)", gotOrig, gotRef)
	}
	if got := resp.Header.Get("Location"); got != "http://gpu.tunn:"+portStr+"/after-ip" {
		t.Fatalf("rewrite ON 127.0.0.1 Location = %q, want http://gpu.tunn:%s/after-ip", got, portStr)
	}

	resp = doPlain(t, "/redirect-ext", "", "", "")
	if got := resp.Header.Get("Location"); got != "https://example.com/out" {
		t.Fatalf("external Location modified: %q", got)
	}

	resp = doPlain(t, "/reject", "", "", "document")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("rewrite ON /reject status = %d, want 403", resp.StatusCode)
	}
	if rejCount.Load() != 0 || resp.Header.Get("Refresh") != "" || resp.Header.Get("Cache-Control") != "" {
		t.Fatalf("rewrite ON did not suppress rejection prompt: calls=%d refresh=%q cc=%q",
			rejCount.Load(), resp.Header.Get("Refresh"), resp.Header.Get("Cache-Control"))
	}
	if got := resp.Header.Get("X-Tunn-Rewrite-Host"); got != wantLH {
		t.Fatalf("rewrite ON /reject X-Tunn-Rewrite-Host = %q, want %q", got, wantLH)
	}

	// 2. Rewrite OFF: headers/Location pass untouched, no X-Tunn-Rewrite-Host, and
	// host rejection invokes OnTunnHostRejected + Refresh + Cache-Control: no-store.
	rewriteEnabled.Store(false)
	resp = doPlain(t, "/redirect-local", "http://gpu.tunn:"+portStr, "http://gpu.tunn:"+portStr+"/page", "")
	mu.Lock()
	gotHost, gotOrig, gotRef = lastHost, lastOrig, lastRef
	mu.Unlock()
	if gotHost != "gpu.tunn:"+portStr || gotOrig != "http://gpu.tunn:"+portStr || gotRef != "http://gpu.tunn:"+portStr+"/page" {
		t.Fatalf("rewrite OFF request headers = (%q, %q, %q), want untouched gpu.tunn", gotHost, gotOrig, gotRef)
	}
	if got := resp.Header.Get("Location"); got != "http://localhost:"+portStr+"/after" {
		t.Fatalf("rewrite OFF Location = %q, want untouched localhost", got)
	}
	if got := resp.Header.Get("X-Tunn-Rewrite-Host"); got != "" {
		t.Fatalf("rewrite OFF unexpected X-Tunn-Rewrite-Host = %q", got)
	}

	resp = doPlain(t, "/reject", "", "", "document")
	if rejCount.Load() != 1 {
		t.Fatalf("rewrite OFF OnTunnHostRejected calls = %d, want 1", rejCount.Load())
	}
	if got := resp.Header.Get("Refresh"); got != "3; url=http://127.0.0.1:22879/?rewrite_prompt=abc" {
		t.Fatalf("rewrite OFF Refresh = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("rewrite OFF Cache-Control = %q, want no-store", got)
	}
}

// TestMixedServerResetRebindsReclaimedListenerAndFallsBack verifies that
// MixedServer.Reset() rebinds the previous address after an external listener
// reclaim and falls back to a fresh ephemeral loopback port when the previous
// port is occupied.
func TestMixedServerResetRebindsReclaimedListenerAndFallsBack(t *testing.T) {
	for _, disableUDP := range []bool{false, true} {
		name := "tcp_and_udp"
		if disableUDP {
			name = "tcp_only"
		}
		t.Run(name, func(t *testing.T) {
			echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "ok:"+r.URL.Path)
			}))
			defer echoSrv.Close()
			echoAddr := echoSrv.Listener.Addr().String()

			newSrv := func(t *testing.T) (*MixedServer, net.Listener, chan error) {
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
				go func() { serveErr <- srv.Serve(ln) }()
				t.Cleanup(func() { _ = srv.Close() })
				return srv, ln, serveErr
			}

			checkProxy := func(t *testing.T, proxyAddr, path string) {
				t.Helper()
				c, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
				if err != nil {
					t.Fatalf("dial %s: %v", proxyAddr, err)
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				_, _ = fmt.Fprintf(c, "GET http://example.com%s HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n", path)
				resp, err := http.ReadResponse(bufio.NewReader(c), nil)
				if err != nil {
					t.Fatalf("ReadResponse(%s): %v", path, err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK || string(body) != "ok:"+path {
					t.Fatalf("proxy %s = (%d, %q), want (200, ok:%s)", proxyAddr, resp.StatusCode, string(body), path)
				}
			}

			t.Run("rebinds_reclaimed_listener", func(t *testing.T) {
				srv, ln, serveErr := newSrv(t)
				origAddr := ln.Addr().String()
				checkProxy(t, origAddr, "/before")

				// Simulate OS reclaiming the listening socket.
				_ = ln.Close()
				select {
				case <-serveErr:
				case <-time.After(2 * time.Second):
					t.Fatal("Serve did not exit after external listener close")
				}

				got, err := srv.Reset()
				if err != nil {
					t.Fatalf("Reset: %v", err)
				}
				if got != origAddr || srv.Addr().String() != origAddr {
					t.Fatalf("Reset addr = %q (srv.Addr=%q), want reclaimed %q", got, srv.Addr(), origAddr)
				}
				checkProxy(t, origAddr, "/after-rebind")
			})

			t.Run("occupied_port_falls_back_to_ephemeral", func(t *testing.T) {
				srv, ln, serveErr := newSrv(t)
				origAddr := ln.Addr().String()
				checkProxy(t, origAddr, "/before-fallback")

				_ = ln.Close()
				select {
				case <-serveErr:
				case <-time.After(2 * time.Second):
					t.Fatal("Serve did not exit after external listener close")
				}

				blocker, err := net.Listen("tcp", origAddr)
				if err != nil {
					t.Fatalf("occupy %s: %v", origAddr, err)
				}
				defer blocker.Close()

				got, err := srv.Reset()
				if err != nil {
					t.Fatalf("Reset fallback: %v", err)
				}
				if got == origAddr || !strings.HasPrefix(got, "127.0.0.1:") || srv.Addr().String() != got {
					t.Fatalf("Reset fallback addr = %q (srv.Addr=%q), want fresh 127.0.0.1 port != %q", got, srv.Addr(), origAddr)
				}
				checkProxy(t, got, "/after-fallback")
			})
		})
	}
}
