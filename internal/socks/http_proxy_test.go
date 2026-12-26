package socks

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/httprewrite"
)

type noopDialer struct{}

func (noopDialer) Dial(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
	return nil, nil, errors.New("unused in passthrough test")
}

func TestHTTPProxyAuthRequired(t *testing.T) {
	t.Parallel()
	srv, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, _ = io.WriteString(c, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusProxyAuthRequired {
		t.Fatalf("got status %d, want 407", resp.StatusCode)
	}
}

func TestHTTPProxyPlainAndConnect(t *testing.T) {
	t.Parallel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("leaked Proxy-Authorization header")
		}
		_, _ = fmt.Fprintf(w, "hello %s", r.URL.Path)
	}))
	defer backend.Close()

	srv, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// 1. Plain HTTP via Go http.Client with authenticated HTTP proxy.
	proxyURL := &url.URL{
		Scheme: "http",
		User:   url.UserPassword(srv.Username(), srv.Password()),
		Host:   srv.Addr(),
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(backend.URL + "/ping")
	if err != nil {
		t.Fatalf("plain HTTP via proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "hello /ping" {
		t.Fatalf("got %q, want %q", string(body), "hello /ping")
	}

	// 2. CONNECT tunnel to the same backend.
	u, _ := url.Parse(backend.URL)
	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	auth := formatBasicProxyAuth(srv.Username(), srv.Password())
	_, _ = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", u.Host, u.Host, auth)
	br := bufio.NewReader(c)
	cResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT read response: %v", err)
	}
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", cResp.StatusCode)
	}
	_, _ = fmt.Fprintf(c, "GET /tunnel HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", u.Host)
	tResp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("tunneled GET: %v", err)
	}
	tBody, _ := io.ReadAll(tResp.Body)
	_ = tResp.Body.Close()
	if !strings.Contains(string(tBody), "hello /tunnel") {
		t.Fatalf("got %q, want hello /tunnel", string(tBody))
	}
}

func TestHTTPProxyTunnRoutingAndInvalidHosts(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("leaked Proxy-Authorization header")
		}
		if r.Header.Get("Proxy-Connection") != "" {
			t.Errorf("leaked Proxy-Connection header")
		}
		_, _ = fmt.Fprintf(w, "node-ok %s", r.URL.Path)
	}))
	defer backend.Close()
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}

	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	ft := routeRelay(t, fn.addr)
	srv := startSocks(t, signer, []NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}})
	auth := formatBasicProxyAuth(srv.Username(), srv.Password())

	// 1. Valid <node>.tunn over plain HTTP.
	proxyURL := &url.URL{
		Scheme: "http",
		User:   url.UserPassword(srv.Username(), srv.Password()),
		Host:   srv.Addr(),
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get("http://laptop.tunn:" + portStr + "/plain")
	if err != nil {
		t.Fatalf("plain HTTP to laptop.tunn: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "node-ok /plain" {
		t.Fatalf("plain HTTP body = %q, want %q", string(body), "node-ok /plain")
	}

	// 2. Valid <node>.tunn over CONNECT (also verifies req.URL.Host takes precedence over Host header per RFC 9110 §9.3.6).
	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = fmt.Fprintf(c, "CONNECT laptop.tunn:%s HTTP/1.1\r\nHost: wrong.example:443\r\nProxy-Authorization: %s\r\n\r\n", portStr, auth)
	br := bufio.NewReader(c)
	cResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT laptop.tunn response: %v", err)
	}
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT laptop.tunn status = %d, want 200", cResp.StatusCode)
	}
	_, _ = fmt.Fprintf(c, "GET /connect HTTP/1.1\r\nHost: laptop.tunn:%s\r\nConnection: close\r\n\r\n", portStr)
	tResp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("tunneled GET to laptop.tunn: %v", err)
	}
	tBody, _ := io.ReadAll(tResp.Body)
	_ = tResp.Body.Close()
	if string(tBody) != "node-ok /connect" {
		t.Fatalf("CONNECT body = %q, want %q", string(tBody), "node-ok /connect")
	}

	wantChan := net.JoinHostPort("127.0.0.1", portStr)
	if chans := fn.channels(); len(chans) != 2 || chans[0] != wantChan || chans[1] != wantChan {
		t.Fatalf("node channels = %v, want [%s %s]", chans, wantChan, wantChan)
	}
	if dials := ft.dialsDone(); dials != 1 {
		t.Fatalf("node dials = %d, want 1 (pooled)", dials)
	}

	// 3. Invalid .tunn hosts must be rejected on both CONNECT and plain HTTP without dialing any node.
	for _, badHost := range []string{"a.b.tunn", "-bad.tunn", ".tunn"} {
		t.Run("reject_connect_"+badHost, func(t *testing.T) {
			conn, err := net.Dial("tcp", srv.Addr())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			_, _ = fmt.Fprintf(conn, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\nProxy-Authorization: %s\r\n\r\n", badHost, badHost, auth)
			r, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
			if err != nil {
				t.Fatalf("CONNECT %s read response: %v", badHost, err)
			}
			_ = r.Body.Close()
			if r.StatusCode != http.StatusBadGateway {
				t.Fatalf("CONNECT %s status = %d, want 502", badHost, r.StatusCode)
			}
		})

		t.Run("reject_http_"+badHost, func(t *testing.T) {
			conn, err := net.Dial("tcp", srv.Addr())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			_, _ = fmt.Fprintf(conn, "GET http://%s:8080/ HTTP/1.1\r\nHost: %s:8080\r\nProxy-Authorization: %s\r\n\r\n", badHost, badHost, auth)
			r, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("GET %s read response: %v", badHost, err)
			}
			_ = r.Body.Close()
			if r.StatusCode != http.StatusBadGateway {
				t.Fatalf("GET %s status = %d, want 502", badHost, r.StatusCode)
			}
		})
	}
	if dials := ft.dialsDone(); dials != 1 {
		t.Fatalf("node dials after invalid hosts = %d, want 1", dials)
	}
}

func TestHTTPProxyPlainKeepAliveNoLeakOrHang(t *testing.T) {
	t.Parallel()
	// Raw backend that deliberately ignores Connection: close and keeps TCP open
	// while recording every byte the proxy ever sends to it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	receivedCh := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

		var all strings.Builder
		br := bufio.NewReader(conn)
		// Read first request headers.
		for {
			line, err := br.ReadString('\n')
			all.WriteString(line)
			if err != nil || line == "\r\n" {
				break
			}
		}
		// Reply with keep-alive and DO NOT close the socket; keep reading until proxy closes.
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: keep-alive\r\n\r\nfirst")
		rest, _ := io.ReadAll(br)
		all.Write(rest)
		receivedCh <- all.String()
	}()

	srv, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))

	auth := formatBasicProxyAuth(srv.Username(), srv.Password())
	hostPort := ln.Addr().String()
	// Pipeline two proxy requests with Proxy-Authorization on the same TCP connection.
	pipelined := fmt.Sprintf(
		"GET http://%s/first HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\nProxy-Connection: keep-alive\r\n\r\n"+
			"GET http://second.origin.invalid/secret HTTP/1.1\r\nHost: second.origin.invalid\r\nProxy-Authorization: %s\r\n\r\n",
		hostPort, hostPort, auth, auth,
	)
	if _, err := io.WriteString(c, pipelined); err != nil {
		t.Fatalf("write pipelined requests: %v", err)
	}

	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read first response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read first body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "first" {
		t.Fatalf("first response = (%d, %q), want (200, %q)", resp.StatusCode, string(body), "first")
	}
	// The second pipelined request targets a distinct invalid origin: it must
	// dial independently (returning 502) and never leak onto origin 1.
	resp2, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read second response: %v", err)
	}
	_, _ = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Fatalf("second response status = %d, want 502", resp2.StatusCode)
	}

	select {
	case got := <-receivedCh:
		if !strings.Contains(got, "GET /first HTTP/1.1") {
			t.Fatalf("backend did not receive first request:\n%s", got)
		}
		for _, forbidden := range []string{"/secret", "second.origin.invalid", "Proxy-Authorization", "Proxy-Connection", auth} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("first origin received forbidden %q:\n%s", forbidden, got)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for backend connection to close (keep-alive hung)")
	}
}

func TestHTTPProxyWebSocketUpgrade(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	reqErrCh := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			reqErrCh <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil {
			reqErrCh <- fmt.Errorf("backend ReadRequest: %w", err)
			return
		}
		if req.Header.Get("Proxy-Authorization") != "" {
			reqErrCh <- errors.New("backend received Proxy-Authorization")
			return
		}
		if !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
			reqErrCh <- fmt.Errorf("Upgrade header = %q, want websocket", req.Header.Get("Upgrade"))
			return
		}
		if !httprewrite.IsUpgrade(req.Header) {
			reqErrCh <- fmt.Errorf("Connection header missing upgrade token: %v", req.Header.Values("Connection"))
			return
		}
		reqErrCh <- nil

		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		// Echo full-duplex stream after 101 upgrade.
		_, _ = io.Copy(conn, br)
	}()

	srv, err := Start(Config{Dialer: noopDialer{}})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))

	auth := formatBasicProxyAuth(srv.Username(), srv.Password())
	hostPort := ln.Addr().String()
	_, err = fmt.Fprintf(c,
		"GET http://%s/ws HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\nConnection: keep-alive, Upgrade\r\nUpgrade: websocket\r\n\r\n",
		hostPort, hostPort, auth,
	)
	if err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}

	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read 101 response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		t.Fatalf("response Upgrade = %q, want websocket", resp.Header.Get("Upgrade"))
	}

	if err := <-reqErrCh; err != nil {
		t.Fatalf("backend upgrade validation failed: %v", err)
	}

	for _, msg := range []string{"ping-1\n", "ping-2\n"} {
		if _, err := io.WriteString(c, msg); err != nil {
			t.Fatalf("write %q: %v", msg, err)
		}
		got, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read echo for %q: %v", msg, err)
		}
		if got != msg {
			t.Fatalf("echo = %q, want %q", got, msg)
		}
	}
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
	rest, err := io.ReadAll(br)
	if err != nil || len(rest) != 0 {
		t.Fatalf("post-close read = (%q, %v), want empty EOF", string(rest), err)
	}
}
