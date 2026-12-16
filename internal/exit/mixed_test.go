package exit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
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
	defer mu.Unlock()
	if len(dialedHosts) != 2 || dialedHosts[0] != "first.nonexistent.invalid:80" || dialedHosts[1] != "second.nonexistent.invalid:80" {
		t.Fatalf("dialedHosts = %v", dialedHosts)
	}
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

	// 2. SOCKS5 UDP ASSOCIATE returns 0x07 (command not supported; card 4).
	uConn, uRep := socks5Connect(t, addr, socks5CmdUDPAssociate, "udp.example.test", 53)
	_ = uConn.Close()
	if uRep != socks5RepCommandNotSupported {
		t.Fatalf("SOCKS5 UDP ASSOCIATE rep = 0x%02x, want 0x07", uRep)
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
