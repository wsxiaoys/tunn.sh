package httprewrite

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestNormalizeOrigin(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"laptop.tunn:5173", "laptop.tunn:5173"},
		{"  Laptop.TUNN:5173  ", "laptop.tunn:5173"},
		{"http://dev.tunn", "dev.tunn:80"},
		{"http://Box.Tunn:080", "box.tunn:80"},
		{"laptop.tunn.", "laptop.tunn:80"},
		{"laptop.tunn.:3000", "laptop.tunn:3000"},
		{"https://ignored.tunn:5173", ""},
		{"a.b.tunn:5173", ""},
		{"-bad.tunn:5173", ""},
		{".tunn:5173", ""},
		{"example.com:5173", ""},
		{"laptop.tunn:0", ""},
		{"laptop.tunn:65536", ""},
		{"laptop.tunn:notaport", ""},
		{"*", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeOrigin(tc.in); got != tc.want {
			t.Errorf("NormalizeOrigin(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLocalhostAndOrigHostHeader(t *testing.T) {
	t.Parallel()

	if got := LocalhostHeader(""); got != "localhost" {
		t.Errorf("LocalhostHeader(\"\") = %q, want localhost", got)
	}
	if got := LocalhostHeader("80"); got != "localhost" {
		t.Errorf("LocalhostHeader(\"80\") = %q, want localhost", got)
	}
	if got := LocalhostHeader("5173"); got != "localhost:5173" {
		t.Errorf("LocalhostHeader(\"5173\") = %q, want localhost:5173", got)
	}

	if got := OrigHostHeader("laptop.tunn", ""); got != "laptop.tunn" {
		t.Errorf("OrigHostHeader(laptop.tunn, \"\") = %q, want laptop.tunn", got)
	}
	if got := OrigHostHeader("laptop.tunn", "80"); got != "laptop.tunn" {
		t.Errorf("OrigHostHeader(laptop.tunn, 80) = %q, want laptop.tunn", got)
	}
	if got := OrigHostHeader("laptop.tunn", "5173"); got != "laptop.tunn:5173" {
		t.Errorf("OrigHostHeader(laptop.tunn, 5173) = %q, want laptop.tunn:5173", got)
	}
}

func TestRewriteRequestHeaders(t *testing.T) {
	t.Parallel()

	t.Run("default_port_80_same_origin", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "http://laptop.tunn/app", nil)
		req.Header.Set("Origin", "http://Laptop.TUNN")
		req.Header.Set("Referer", "http://laptop.tunn:80/login?next=/app")

		RewriteRequestHeaders(req, "laptop.tunn", "80")
		if req.Host != "localhost" {
			t.Fatalf("Host = %q, want localhost", req.Host)
		}
		if got := req.Header.Get("Origin"); got != "http://localhost" {
			t.Fatalf("Origin = %q, want http://localhost", got)
		}
		if got := req.Header.Get("Referer"); got != "http://localhost/login?next=/app" {
			t.Fatalf("Referer = %q, want http://localhost/login?next=/app", got)
		}
	})

	t.Run("custom_port_same_origin", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "http://laptop.tunn:5173/api", nil)
		req.Header.Set("Origin", "http://laptop.tunn:5173")
		req.Header.Set("Referer", "http://laptop.tunn:5173/page")

		RewriteRequestHeaders(req, "laptop.tunn", "5173")
		if req.Host != "localhost:5173" {
			t.Fatalf("Host = %q, want localhost:5173", req.Host)
		}
		if got := req.Header.Get("Origin"); got != "http://localhost:5173" {
			t.Fatalf("Origin = %q, want http://localhost:5173", got)
		}
		if got := req.Header.Get("Referer"); got != "http://localhost:5173/page" {
			t.Fatalf("Referer = %q, want http://localhost:5173/page", got)
		}
	})

	t.Run("third_party_and_different_port_preserved", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "http://laptop.tunn:5173/api", nil)
		req.Header.Set("Origin", "https://evil.com")
		req.Header.Set("Referer", "http://laptop.tunn:3000/other")

		RewriteRequestHeaders(req, "laptop.tunn", "5173")
		if req.Host != "localhost:5173" {
			t.Fatalf("Host = %q, want localhost:5173", req.Host)
		}
		if got := req.Header.Get("Origin"); got != "https://evil.com" {
			t.Fatalf("Origin mutated to %q", got)
		}
		if got := req.Header.Get("Referer"); got != "http://laptop.tunn:3000/other" {
			t.Fatalf("Referer mutated to %q", got)
		}
	})
}

func TestRewriteResponseHeaders(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		loc      string
		origHost string
		port     string
		want     string
	}{
		{"http://localhost/dash", "laptop.tunn", "80", "http://laptop.tunn/dash"},
		{"http://localhost:80/dash", "laptop.tunn", "80", "http://laptop.tunn/dash"},
		{"http://127.0.0.1/dash", "laptop.tunn", "80", "http://laptop.tunn/dash"},
		{"http://localhost:5173/login?x=1", "laptop.tunn", "5173", "http://laptop.tunn:5173/login?x=1"},
		{"http://127.0.0.1:5173/login", "laptop.tunn", "5173", "http://laptop.tunn:5173/login"},
		// Different port or different host or https is preserved.
		{"http://localhost:3000/other", "laptop.tunn", "5173", "http://localhost:3000/other"},
		{"https://localhost:5173/secure", "laptop.tunn", "5173", "https://localhost:5173/secure"},
		{"http://example.com/out", "laptop.tunn", "5173", "http://example.com/out"},
		{"/relative", "laptop.tunn", "5173", "/relative"},
	} {
		resp := &http.Response{Header: http.Header{"Location": {tc.loc}}}
		RewriteResponseHeaders(resp, tc.origHost, tc.port)
		if got := resp.Header.Get("Location"); got != tc.want {
			t.Errorf("RewriteResponseHeaders(%q, %q, %q) -> %q, want %q", tc.loc, tc.origHost, tc.port, got, tc.want)
		}
	}
}

func TestSpliceHalfClose(t *testing.T) {
	t.Parallel()

	deadline := time.Now().Add(5 * time.Second)

	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen backend: %v", err)
	}
	t.Cleanup(func() { _ = backendLn.Close() })

	backendErr := make(chan error, 1)
	go func() {
		conn, err := backendLn.Accept()
		if err != nil {
			backendErr <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(deadline)

		data, err := io.ReadAll(conn)
		if err != nil {
			backendErr <- err
			return
		}
		_, err = conn.Write([]byte("echo:" + string(data)))
		backendErr <- err
	}()

	clientLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen client: %v", err)
	}
	t.Cleanup(func() { _ = clientLn.Close() })

	proxyClientCh := make(chan net.Conn, 1)
	proxyAcceptErr := make(chan error, 1)
	go func() {
		conn, err := clientLn.Accept()
		if err != nil {
			proxyAcceptErr <- err
			return
		}
		proxyClientCh <- conn
	}()

	clientConn, err := net.Dial("tcp", clientLn.Addr().String())
	if err != nil {
		t.Fatalf("dial client listener: %v", err)
	}
	t.Cleanup(func() { _ = clientConn.Close() })
	_ = clientConn.SetDeadline(deadline)

	var proxyClient net.Conn
	select {
	case proxyClient = <-proxyClientCh:
		t.Cleanup(func() { _ = proxyClient.Close() })
		_ = proxyClient.SetDeadline(deadline)
	case err := <-proxyAcceptErr:
		t.Fatalf("accept client: %v", err)
	}

	backendConn, err := net.Dial("tcp", backendLn.Addr().String())
	if err != nil {
		t.Fatalf("dial backend: %v", err)
	}
	t.Cleanup(func() { _ = backendConn.Close() })
	_ = backendConn.SetDeadline(deadline)

	spliceDone := make(chan struct{})
	go func() {
		defer close(spliceDone)
		Splice(proxyClient, nil, backendConn, 0)
	}()

	if _, err := io.WriteString(clientConn, "ping"); err != nil {
		t.Fatalf("client write: %v", err)
	}
	tcpClient, ok := clientConn.(*net.TCPConn)
	if !ok {
		t.Fatalf("client conn is %T, want *net.TCPConn", clientConn)
	}
	if err := tcpClient.CloseWrite(); err != nil {
		t.Fatalf("client CloseWrite: %v", err)
	}

	got, err := io.ReadAll(clientConn)
	if err != nil {
		t.Fatalf("client ReadAll: %v", err)
	}
	if string(got) != "echo:ping" {
		t.Fatalf("client received %q, want %q", string(got), "echo:ping")
	}

	if err := <-backendErr; err != nil {
		t.Fatalf("backend error: %v", err)
	}
	<-spliceDone
}

func TestSpliceOrRewriteHTTPInterim1xx(t *testing.T) {
	t.Parallel()

	clientSide, proxyClient := net.Pipe()
	proxyRemote, serverSide := net.Pipe()
	t.Cleanup(func() {
		_ = clientSide.Close()
		_ = proxyClient.Close()
		_ = proxyRemote.Close()
		_ = serverSide.Close()
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		SpliceOrRewriteHTTP(proxyClient, nil, proxyRemote, "hel1.tunn", "6420")
	}()

	serverErr := make(chan error, 1)
	go func() {
		r := bufio.NewReader(serverSide)
		for i := range 2 {
			req, err := http.ReadRequest(r)
			if err != nil {
				serverErr <- err
				return
			}
			_ = req.Body.Close()
			if i == 0 {
				if _, err := io.WriteString(serverSide, "HTTP/1.1 103 Early Hints\r\nLink: </app.css>; rel=preload\r\n\r\n"); err != nil {
					serverErr <- err
					return
				}
			}
			if _, err := io.WriteString(serverSide, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil {
				serverErr <- err
				return
			}
		}
		serverErr <- nil
	}()

	br := bufio.NewReader(clientSide)
	if _, err := io.WriteString(clientSide, "GET /1 HTTP/1.1\r\nHost: hel1.tunn:6420\r\n\r\n"); err != nil {
		t.Fatalf("write req 1: %v", err)
	}
	resp103, err := http.ReadResponse(br, nil)
	if err != nil || resp103.StatusCode != http.StatusEarlyHints {
		t.Fatalf("expected 103 Early Hints, got resp=%v err=%v", resp103, err)
	}
	if got := resp103.Header.Get("X-Tunn-Rewrite-Host"); got != "" {
		t.Fatalf("103 response should not carry X-Tunn-Rewrite-Host, got %q", got)
	}
	resp200, err := http.ReadResponse(br, nil)
	if err != nil || resp200.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK after 103, got resp=%v err=%v", resp200, err)
	}
	body1, _ := io.ReadAll(resp200.Body)
	_ = resp200.Body.Close()
	if string(body1) != "ok" || resp200.Header.Get("X-Tunn-Rewrite-Host") != "localhost:6420" {
		t.Fatalf("req 1 final response body=%q hdr=%q", string(body1), resp200.Header.Get("X-Tunn-Rewrite-Host"))
	}

	// Second keep-alive request confirms stream stayed synchronized.
	if _, err := io.WriteString(clientSide, "GET /2 HTTP/1.1\r\nHost: hel1.tunn:6420\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write req 2: %v", err)
	}
	resp2, err := http.ReadResponse(br, nil)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("req 2 response: resp=%v err=%v", resp2, err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if string(body2) != "ok" {
		t.Fatalf("req 2 body = %q, want ok", string(body2))
	}

	if err := <-serverErr; err != nil {
		t.Fatalf("server err: %v", err)
	}
	<-done
}
