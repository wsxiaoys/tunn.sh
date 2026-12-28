package tun

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"tunn.sh/internal/exitroute"
)

func resolveFakeIPv4(t *testing.T, h *testHarness, domain string) netip.Addr {
	t.Helper()
	resp := h.queryDNSUDP(t, domain, dnsmessage.TypeA)
	for _, ans := range resp.Answers {
		if a, ok := ans.Body.(*dnsmessage.AResource); ok {
			return netip.AddrFrom4(a.A)
		}
	}
	t.Fatalf("DNS query for %s returned no A record: %+v", domain, resp.Answers)
	return netip.Addr{}
}

func startLocalHTTPServer(t *testing.T, handler http.Handler) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	cleanup := func() {
		_ = srv.Close()
		_ = ln.Close()
	}
	t.Cleanup(cleanup)
	return ln.Addr().String(), cleanup
}

func TestTUNRewriteHostHTTPHeadersAndKeepAlive(t *testing.T) {
	t.Parallel()
	const port uint16 = 22879
	portStr := strconv.Itoa(int(port))

	type captured struct {
		host    string
		origin  string
		referer string
		path    string
	}
	seenCh := make(chan captured, 8)
	backendAddr, _ := startLocalHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCh <- captured{
			host:    r.Host,
			origin:  r.Header.Get("Origin"),
			referer: r.Header.Get("Referer"),
			path:    r.URL.Path,
		}
		if r.URL.Path == "/redirect" {
			w.Header().Set("Location", "http://localhost:"+portStr+"/after")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprintf(w, "ok:%s:%s", r.Host, r.URL.Path)
	}))

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		DialNode: func(ctx context.Context, node string, p uint16) (net.Conn, error) {
			if node != "laptop" || p != port {
				return nil, fmt.Errorf("unexpected node dial %s:%d", node, p)
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", backendAddr)
		},
	})
	h.engine.SetRewriteHosts([]string{"laptop.tunn:" + portStr, "", "invalid..host"})

	fakeIP := resolveFakeIPv4(t, h, "laptop.tunn.")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := h.dialTCP(ctx, fakeIP, port)
	if err != nil {
		t.Fatalf("dialTCP: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	br := bufio.NewReader(conn)

	// Request 1: same-origin Origin & Referer rewritten to localhost:<port>.
	req1 := fmt.Sprintf(
		"GET /first HTTP/1.1\r\nHost: laptop.tunn:%s\r\nOrigin: http://laptop.tunn:%s\r\nReferer: http://laptop.tunn:%s/page\r\n\r\n",
		portStr, portStr, portStr,
	)
	if _, err := io.WriteString(conn, req1); err != nil {
		t.Fatalf("write req1: %v", err)
	}
	resp1, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read resp1: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if string(body1) != "ok:localhost:"+portStr+":/first" {
		t.Fatalf("resp1 body = %q, want %q", string(body1), "ok:localhost:"+portStr+":/first")
	}
	got1 := <-seenCh
	if got1.host != "localhost:"+portStr {
		t.Fatalf("req1 Host = %q, want localhost:%s", got1.host, portStr)
	}
	if got1.origin != "http://localhost:"+portStr {
		t.Fatalf("req1 Origin = %q, want http://localhost:%s", got1.origin, portStr)
	}
	if got1.referer != "http://localhost:"+portStr+"/page" {
		t.Fatalf("req1 Referer = %q, want http://localhost:%s/page", got1.referer, portStr)
	}

	// Request 2 on the SAME keep-alive TCP connection: localhost Location rewritten back,
	// third-party Origin/Referer left untouched.
	req2 := fmt.Sprintf(
		"GET /redirect HTTP/1.1\r\nHost: laptop.tunn:%s\r\nOrigin: http://evil.example\r\nReferer: http://evil.example/x\r\n\r\n",
		portStr,
	)
	if _, err := io.WriteString(conn, req2); err != nil {
		t.Fatalf("write req2: %v", err)
	}
	resp2, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read resp2: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusFound {
		t.Fatalf("resp2 status = %d, want 302", resp2.StatusCode)
	}
	if loc := resp2.Header.Get("Location"); loc != "http://laptop.tunn:"+portStr+"/after" {
		t.Fatalf("resp2 Location = %q, want http://laptop.tunn:%s/after", loc, portStr)
	}
	got2 := <-seenCh
	if got2.host != "localhost:"+portStr {
		t.Fatalf("req2 Host = %q, want localhost:%s", got2.host, portStr)
	}
	if got2.origin != "http://evil.example" || got2.referer != "http://evil.example/x" {
		t.Fatalf("third-party headers modified: origin=%q referer=%q", got2.origin, got2.referer)
	}
}

func TestTUNRewriteHostUntouchedWhenNotConfigured(t *testing.T) {
	t.Parallel()
	const port uint16 = 5173
	portStr := strconv.Itoa(int(port))

	backendAddr, _ := startLocalHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "host=%s", r.Host)
	}))

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		DialNode: func(ctx context.Context, node string, p uint16) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", backendAddr)
		},
	})
	// Only enable a different port; laptop.tunn:5173 must pass through untouched.
	h.engine.SetRewriteHosts([]string{"laptop.tunn:3000"})

	fakeIP := resolveFakeIPv4(t, h, "laptop.tunn.")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := h.dialTCP(ctx, fakeIP, port)
	if err != nil {
		t.Fatalf("dialTCP: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: laptop.tunn:%s\r\nConnection: close\r\n\r\n", portStr); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read resp: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "host=laptop.tunn:"+portStr {
		t.Fatalf("body = %q, want host=laptop.tunn:%s", string(body), portStr)
	}
}

func TestTUNRewriteHostToggleEvictsOnlyChangedOrigins(t *testing.T) {
	t.Parallel()
	const portA uint16 = 4001
	const portB uint16 = 4002

	backendAddr, _ := startLocalHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "host=%s", r.Host)
	}))

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		DialNode: func(ctx context.Context, node string, p uint16) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", backendAddr)
		},
	})
	h.engine.SetRewriteHosts([]string{"laptop.tunn:4001", "laptop.tunn:4002"})

	fakeIP := resolveFakeIPv4(t, h, "laptop.tunn.")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	connA, err := h.dialTCP(ctx, fakeIP, portA)
	if err != nil {
		t.Fatalf("dialTCP A: %v", err)
	}
	defer connA.Close()
	_ = connA.SetDeadline(time.Now().Add(5 * time.Second))
	brA := bufio.NewReader(connA)

	connB, err := h.dialTCP(ctx, fakeIP, portB)
	if err != nil {
		t.Fatalf("dialTCP B: %v", err)
	}
	defer connB.Close()
	_ = connB.SetDeadline(time.Now().Add(5 * time.Second))
	brB := bufio.NewReader(connB)

	// Prime both keep-alive connections and verify rewrite is active.
	for _, pair := range []struct {
		c    net.Conn
		br   *bufio.Reader
		port uint16
	}{
		{connA, brA, portA},
		{connB, brB, portB},
	} {
		if _, err := fmt.Fprintf(pair.c, "GET /1 HTTP/1.1\r\nHost: laptop.tunn:%d\r\n\r\n", pair.port); err != nil {
			t.Fatalf("write prime %d: %v", pair.port, err)
		}
		resp, err := http.ReadResponse(pair.br, &http.Request{Method: http.MethodGet})
		if err != nil {
			t.Fatalf("read prime %d: %v", pair.port, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		want := fmt.Sprintf("host=localhost:%d", pair.port)
		if string(body) != want {
			t.Fatalf("prime %d body = %q, want %q", pair.port, string(body), want)
		}
	}

	// Disable rewrite for portA only; portB stays enabled.
	h.engine.SetRewriteHosts([]string{"laptop.tunn:4002"})

	// connA must be closed/evicted so reading from it fails promptly.
	_ = connA.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if _, err := brA.Read(buf); err == nil {
		t.Fatalf("expected connA to be evicted after SetRewriteHosts toggled portA off")
	}

	// connB must remain alive and continue rewriting.
	if _, err := fmt.Fprintf(connB, "GET /2 HTTP/1.1\r\nHost: laptop.tunn:%d\r\n\r\n", portB); err != nil {
		t.Fatalf("write connB after toggle: %v", err)
	}
	respB, err := http.ReadResponse(brB, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read connB after toggle: %v", err)
	}
	bodyB, _ := io.ReadAll(respB.Body)
	_ = respB.Body.Close()
	if string(bodyB) != fmt.Sprintf("host=localhost:%d", portB) {
		t.Fatalf("connB body = %q, want host=localhost:%d", string(bodyB), portB)
	}

	// New connection to portA now passes Host untouched.
	connA2, err := h.dialTCP(ctx, fakeIP, portA)
	if err != nil {
		t.Fatalf("dialTCP A2: %v", err)
	}
	defer connA2.Close()
	_ = connA2.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(connA2, "GET /after HTTP/1.1\r\nHost: laptop.tunn:%d\r\n\r\n", portA); err != nil {
		t.Fatalf("write connA2: %v", err)
	}
	brA2 := bufio.NewReader(connA2)
	respA2, err := http.ReadResponse(brA2, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read connA2: %v", err)
	}
	bodyA2, _ := io.ReadAll(respA2.Body)
	_ = respA2.Body.Close()
	if string(bodyA2) != fmt.Sprintf("host=laptop.tunn:%d", portA) {
		t.Fatalf("connA2 body = %q, want host=laptop.tunn:%d", string(bodyA2), portA)
	}

	// Toggling portA back ON evicts the active non-rewriting connA2 as well.
	h.engine.SetRewriteHosts([]string{"laptop.tunn:4001", "laptop.tunn:4002"})
	_ = connA2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := brA2.Read(buf); err == nil {
		t.Fatalf("expected connA2 to be evicted after SetRewriteHosts toggled portA on")
	}
}

func TestTUNRewriteHostNonHTTPPassthrough(t *testing.T) {
	t.Parallel()
	const port uint16 = 8443
	// Simulated TLS ClientHello record header (starts with 0x16, non-A..Z).
	clientHello := []byte{0x16, 0x03, 0x01, 0x00, 0x05, 0x01, 0x02, 0x03, 0x04, 0x05}
	serverReply := []byte{0x16, 0x03, 0x03, 0x00, 0x02, 0xaa, 0xbb}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	receivedCh := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, len(clientHello))
		if _, err := io.ReadFull(c, buf); err != nil {
			return
		}
		receivedCh <- buf
		_, _ = c.Write(serverReply)
	}()

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		DialNode: func(ctx context.Context, node string, p uint16) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
		},
	})
	h.engine.SetRewriteHosts([]string{"laptop.tunn:8443"})

	fakeIP := resolveFakeIPv4(t, h, "laptop.tunn.")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := h.dialTCP(ctx, fakeIP, port)
	if err != nil {
		t.Fatalf("dialTCP: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	if _, err := conn.Write(clientHello); err != nil {
		t.Fatalf("write clientHello: %v", err)
	}
	gotReply := make([]byte, len(serverReply))
	if _, err := io.ReadFull(conn, gotReply); err != nil {
		t.Fatalf("read serverReply: %v", err)
	}
	if !bytes.Equal(gotReply, serverReply) {
		t.Fatalf("serverReply = %x, want %x", gotReply, serverReply)
	}
	gotHello := <-receivedCh
	if !bytes.Equal(gotHello, clientHello) {
		t.Fatalf("received clientHello = %x, want %x", gotHello, clientHello)
	}
}

func TestTUNRewriteHostWebSocketUpgrade(t *testing.T) {
	t.Parallel()
	const port uint16 = 3000

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	reqHostCh := make(chan string, 1)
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
		reqHostCh <- req.Host + "|" + req.Header.Get("Origin")
		_, _ = io.WriteString(c,
			"HTTP/1.1 101 Switching Protocols\r\n"+
				"Upgrade: websocket\r\n"+
				"Connection: Upgrade\r\n\r\n")
		// Bidirectional echo over the upgraded stream.
		buf := make([]byte, 4)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
		_, _ = c.Write([]byte(strings.ToUpper(string(buf))))
	}()

	h := newTestHarness(t, Config{
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		DialNode: func(ctx context.Context, node string, p uint16) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
		},
	})
	h.engine.SetRewriteHosts([]string{"laptop.tunn:3000"})

	fakeIP := resolveFakeIPv4(t, h, "laptop.tunn.")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := h.dialTCP(ctx, fakeIP, port)
	if err != nil {
		t.Fatalf("dialTCP: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	upgradeReq := "GET /ws HTTP/1.1\r\n" +
		"Host: laptop.tunn:3000\r\n" +
		"Origin: http://laptop.tunn:3000\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: websocket\r\n\r\n"
	if _, err := io.WriteString(conn, upgradeReq); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read 101 resp: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	if got := <-reqHostCh; got != "localhost:3000|http://localhost:3000" {
		t.Fatalf("backend saw %q, want localhost:3000|http://localhost:3000", got)
	}

	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatalf("write ws frame: %v", err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(br, reply); err != nil {
		t.Fatalf("read ws reply: %v", err)
	}
	if string(reply) != "PING" {
		t.Fatalf("ws reply = %q, want PING", string(reply))
	}
}
