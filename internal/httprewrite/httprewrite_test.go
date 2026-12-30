package httprewrite

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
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

func TestHasHTTP1MethodPrefixConfigurable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		input   string
		methods []string
		want    bool
	}{
		{"GET / HTTP/1.1\r\n", StandardHTTP1Methods, true},
		{"CONNECT host:443 HTTP/1.1\r\n", StandardHTTP1Methods, true},
		{"TRACE / HTTP/1.1\r\n", StandardHTTP1Methods, true},
		{"CONNECT host:443 HTTP/1.1\r\n", ForwardingHTTP1Methods, false},
		{"TRACE / HTTP/1.1\r\n", ForwardingHTTP1Methods, false},
		{"OPTIONS / HTTP/1.1\r\n", ForwardingHTTP1Methods, true},
		{"\x16\x03\x01", StandardHTTP1Methods, false},
		{"SSH-2.0-OpenSSH\r\n", StandardHTTP1Methods, false},
		{"PING\r\n", StandardHTTP1Methods, false},
	} {
		br := bufio.NewReader(strings.NewReader(tc.input))
		if got := HasHTTP1MethodPrefix(br, tc.methods); got != tc.want {
			t.Errorf("HasHTTP1MethodPrefix(%q) = %v, want %v", tc.input, got, tc.want)
		}
		// Must never consume peeked bytes.
		all, _ := io.ReadAll(br)
		if string(all) != tc.input {
			t.Errorf("HasHTTP1MethodPrefix(%q) consumed bytes: remaining %q", tc.input, string(all))
		}
	}
}

// noDeadlineRWC hides SetReadDeadline (like ssh.Channel) to verify
// SniffAndDispatch works cleanly when either side lacks read deadlines.
type noDeadlineRWC struct {
	io.ReadWriteCloser
}

// unsupportedDeadlineConn mimics ssh.Client.Dial net.Conn, which implements
// SetReadDeadline but returns "deadline not supported" without waking Read.
type unsupportedDeadlineConn struct {
	net.Conn
}

func (c *unsupportedDeadlineConn) SetReadDeadline(time.Time) error {
	return io.ErrUnexpectedEOF
}

func TestSniffAndDispatchWithoutClientDeadlines(t *testing.T) {
	t.Parallel()

	t.Run("server speaks first", func(t *testing.T) {
		clientPeer, clientEnd := net.Pipe()
		remoteEnd, remotePeer := net.Pipe()
		t.Cleanup(func() {
			_ = clientPeer.Close()
			_ = clientEnd.Close()
			_ = remoteEnd.Close()
			_ = remotePeer.Close()
		})

		httpCalled := false
		done := make(chan struct{})
		go func() {
			defer close(done)
			SniffAndDispatch(&noDeadlineRWC{clientEnd}, nil, remoteEnd, SniffConfig{
				Methods:               ForwardingHTTP1Methods,
				CloseClientOnFallback: true,
				OnHTTP: func(_ *bufio.Reader, _ io.ReadWriteCloser) {
					httpCalled = true
				},
			})
		}()

		go func() {
			_, _ = io.WriteString(remotePeer, "SSH-2.0-Test\r\n")
			line, _ := bufio.NewReader(remotePeer).ReadString('\n')
			_, _ = io.WriteString(remotePeer, "ACK:"+line)
			_ = remotePeer.Close()
		}()

		_ = clientPeer.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(clientPeer)
		banner, err := r.ReadString('\n')
		if err != nil || banner != "SSH-2.0-Test\r\n" {
			t.Fatalf("banner = (%q, %v)", banner, err)
		}
		if _, err := io.WriteString(clientPeer, "HELLO\n"); err != nil {
			t.Fatalf("write HELLO: %v", err)
		}
		ack, err := r.ReadString('\n')
		if err != nil || ack != "ACK:HELLO\n" {
			t.Fatalf("ack = (%q, %v)", ack, err)
		}
		_ = clientPeer.Close()
		<-done
		if httpCalled {
			t.Fatal("OnHTTP called for server-speaks-first stream")
		}
	})

	t.Run("client HTTP dispatches to OnHTTP", func(t *testing.T) {
		clientPeer, clientEnd := net.Pipe()
		remoteEnd, remotePeer := net.Pipe()
		t.Cleanup(func() {
			_ = clientPeer.Close()
			_ = clientEnd.Close()
			_ = remoteEnd.Close()
			_ = remotePeer.Close()
		})

		gotReq := make(chan string, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			SniffAndDispatch(&noDeadlineRWC{clientEnd}, nil, remoteEnd, SniffConfig{
				Methods:               ForwardingHTTP1Methods,
				CloseClientOnFallback: true,
				OnHTTP: func(br *bufio.Reader, remote io.ReadWriteCloser) {
					line, _ := br.ReadString('\n')
					gotReq <- line
					_ = remote.Close()
					_ = clientEnd.Close()
				},
			})
		}()

		_ = clientPeer.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(clientPeer, "GET /ok HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatalf("write GET: %v", err)
		}
		if line := <-gotReq; line != "GET /ok HTTP/1.1\r\n" {
			t.Fatalf("OnHTTP line = %q, want GET /ok HTTP/1.1\r\n", line)
		}
		<-done
	})
}

func TestSpliceOrRewriteHTTPUnsupportedRemoteDeadline(t *testing.T) {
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
		SpliceOrRewriteHTTP(proxyClient, nil, &unsupportedDeadlineConn{proxyRemote}, "hel1.tunn", "5173")
	}()

	go func() {
		req, err := http.ReadRequest(bufio.NewReader(serverSide))
		if err != nil {
			return
		}
		_ = req.Body.Close()
		_, _ = io.WriteString(serverSide, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
		_ = serverSide.Close()
	}()

	_ = clientSide.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(clientSide, "GET / HTTP/1.1\r\nHost: hel1.tunn:5173\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write GET: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientSide), nil)
	if err != nil {
		t.Fatalf("ReadResponse: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "ok" || resp.Header.Get("X-Tunn-Rewrite-Host") != "localhost:5173" {
		t.Fatalf("resp body=%q hdr=%q", string(body), resp.Header.Get("X-Tunn-Rewrite-Host"))
	}
	<-done
}

func raceDetectorEnabled() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range info.Settings {
		if s.Key == "-race" && s.Value == "true" {
			return true
		}
	}
	return false
}

// spliceMemRWC is a reusable zero-allocation io.ReadWriteCloser that omits
// io.ReaderFrom and io.WriterTo so SpliceStreams exercises its pooled buffer
// copy loop.
type spliceMemRWC struct {
	readData    []byte
	readOff     int
	written     []byte
	record      bool
	closeWrites atomic.Int32
	closes      atomic.Int32
	deadlines   atomic.Int32
}

func (c *spliceMemRWC) Reset() {
	c.readOff = 0
	c.written = c.written[:0]
	c.closeWrites.Store(0)
	c.closes.Store(0)
	c.deadlines.Store(0)
}

func (c *spliceMemRWC) Read(p []byte) (int, error) {
	if c.readOff >= len(c.readData) {
		return 0, io.EOF
	}
	n := copy(p, c.readData[c.readOff:])
	c.readOff += n
	return n, nil
}

func (c *spliceMemRWC) Write(p []byte) (int, error) {
	if c.record {
		c.written = append(c.written, p...)
	}
	return len(p), nil
}

func (c *spliceMemRWC) Close() error {
	c.closes.Add(1)
	return nil
}

func (c *spliceMemRWC) CloseWrite() error {
	c.closeWrites.Add(1)
	return nil
}

func (c *spliceMemRWC) SetReadDeadline(time.Time) error {
	c.deadlines.Add(1)
	return nil
}

type idleHalfCloseClient struct {
	writeBuf     bytes.Buffer
	closeWriteCh chan struct{}
	deadlineCh   chan time.Time
	closed       atomic.Bool
}

func (c *idleHalfCloseClient) Read(p []byte) (int, error) {
	dl := <-c.deadlineCh
	if d := time.Until(dl); d > 0 {
		time.Sleep(d)
	}
	return 0, io.EOF
}

func (c *idleHalfCloseClient) Write(p []byte) (int, error) {
	return c.writeBuf.Write(p)
}

func (c *idleHalfCloseClient) CloseWrite() error {
	select {
	case <-c.closeWriteCh:
	default:
		close(c.closeWriteCh)
	}
	return nil
}

func (c *idleHalfCloseClient) SetReadDeadline(t time.Time) error {
	select {
	case c.deadlineCh <- t:
	default:
	}
	return nil
}

func (c *idleHalfCloseClient) Close() error {
	c.closed.Store(true)
	return nil
}

// Not parallel: calls testing.AllocsPerRun and runtime.ReadMemStats.
func TestSpliceStreamsPooledAllocsAndSemantics(t *testing.T) {
	const halfBytes = 32 << 10 // 64 KiB total bidirectional transfer
	clientPayload := make([]byte, halfBytes)
	remotePayload := make([]byte, halfBytes)
	for i := range clientPayload {
		clientPayload[i] = byte(i*13 + 7)
		remotePayload[i] = byte(i*29 + 3)
	}

	t.Run("BidirectionalExactBytes", func(t *testing.T) {
		client := &spliceMemRWC{readData: clientPayload, record: true}
		remote := &spliceMemRWC{readData: remotePayload, record: true}

		SpliceStreams(client, nil, remote, nil, 0, true)

		if !bytes.Equal(remote.written, clientPayload) {
			t.Fatalf("client->remote bytes mismatch: got %d bytes, want %d", len(remote.written), len(clientPayload))
		}
		if !bytes.Equal(client.written, remotePayload) {
			t.Fatalf("remote->client bytes mismatch: got %d bytes, want %d", len(client.written), len(remotePayload))
		}
		if client.closeWrites.Load() != 1 || remote.closeWrites.Load() != 1 {
			t.Fatalf("CloseWrite counts = (client=%d, remote=%d), want (1, 1)", client.closeWrites.Load(), remote.closeWrites.Load())
		}
		if client.closes.Load() != 1 || remote.closes.Load() != 1 {
			t.Fatalf("Close counts = (client=%d, remote=%d), want (1, 1)", client.closes.Load(), remote.closes.Load())
		}
	})

	t.Run("ClientIdleHalfClose", func(t *testing.T) {
		client := &idleHalfCloseClient{
			closeWriteCh: make(chan struct{}),
			deadlineCh:   make(chan time.Time, 1),
		}
		remote := &spliceMemRWC{readData: []byte("server-response")}

		const idle = 25 * time.Millisecond
		start := time.Now()
		SpliceStreams(client, nil, remote, nil, idle, false)
		elapsed := time.Since(start)

		if client.writeBuf.String() != "server-response" {
			t.Fatalf("client received %q, want %q", client.writeBuf.String(), "server-response")
		}
		select {
		case <-client.closeWriteCh:
		default:
			t.Fatal("expected client.CloseWrite to be called after remote->client EOF")
		}
		if client.closed.Load() {
			t.Fatal("expected client.Close NOT to be called when closeClient=false")
		}
		if remote.closes.Load() != 1 {
			t.Fatalf("remote.Close count = %d, want 1", remote.closes.Load())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("SpliceStreams with clientIdle=%v took %v", idle, elapsed)
		}
	})

	t.Run("SteadyStatePooledAllocs", func(t *testing.T) {
		client := &spliceMemRWC{readData: clientPayload}
		remote := &spliceMemRWC{readData: remotePayload}

		// Warm both pooled 32 KiB buffers.
		for i := 0; i < 4; i++ {
			client.Reset()
			remote.Reset()
			SpliceStreams(client, nil, remote, nil, 0, false)
		}

		const iters = 50
		allocs := testing.AllocsPerRun(iters, func() {
			client.Reset()
			remote.Reset()
			SpliceStreams(client, nil, remote, nil, 0, false)
		})

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < iters; i++ {
			client.Reset()
			remote.Reset()
			SpliceStreams(client, nil, remote, nil, 0, false)
		}
		runtime.ReadMemStats(&after)
		bytesPerOp := (after.TotalAlloc - before.TotalAlloc) / iters

		if !raceDetectorEnabled() {
			if bytesPerOp >= 2048 {
				t.Fatalf("SpliceStreams(64 KiB) allocated %d B/op, want < 2048 B/op (pooled 32 KiB buffers)", bytesPerOp)
			}
			if allocs > 6 {
				t.Fatalf("SpliceStreams(64 KiB) allocs/run = %.2f, want <= 6", allocs)
			}
		}
	})
}

type spliceWriterToRWC struct {
	spliceMemRWC
	writeToCalls atomic.Int32
}

func (c *spliceWriterToRWC) WriteTo(w io.Writer) (int64, error) {
	c.writeToCalls.Add(1)
	if c.readOff >= len(c.readData) {
		return 0, nil
	}
	n, err := w.Write(c.readData[c.readOff:])
	c.readOff += n
	return int64(n), err
}

type spliceReaderFromRWC struct {
	spliceMemRWC
	readFromCalls atomic.Int32
	readFromBuf   [1024]byte
}

func (c *spliceReaderFromRWC) ReadFrom(r io.Reader) (int64, error) {
	c.readFromCalls.Add(1)
	var total int64
	for {
		n, err := r.Read(c.readFromBuf[:])
		if n > 0 {
			wn, werr := c.Write(c.readFromBuf[:n])
			total += int64(wn)
			if werr != nil {
				return total, werr
			}
		}
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

type spliceBothFastPathRWC struct {
	spliceMemRWC
	writeToCalls  atomic.Int32
	readFromCalls atomic.Int32
	readFromBuf   [1024]byte
}

func (c *spliceBothFastPathRWC) WriteTo(w io.Writer) (int64, error) {
	c.writeToCalls.Add(1)
	if c.readOff >= len(c.readData) {
		return 0, nil
	}
	n, err := w.Write(c.readData[c.readOff:])
	c.readOff += n
	return int64(n), err
}

func (c *spliceBothFastPathRWC) ReadFrom(r io.Reader) (int64, error) {
	c.readFromCalls.Add(1)
	var total int64
	for {
		n, err := r.Read(c.readFromBuf[:])
		if n > 0 {
			wn, werr := c.Write(c.readFromBuf[:n])
			total += int64(wn)
			if werr != nil {
				return total, werr
			}
		}
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

// Not parallel: flushes sync.Pool via runtime.GC and reads runtime.MemStats.
func TestSpliceStreamsFastPathSkipsPool(t *testing.T) {
	const payloadLen = 4096
	clientPayload := make([]byte, payloadLen)
	remotePayload := make([]byte, payloadLen)
	for i := range clientPayload {
		clientPayload[i] = byte(i*17 + 5)
		remotePayload[i] = byte(i*31 + 11)
	}

	flushPool := func() {
		// Two GCs clear both active and victim caches in sync.Pool so any
		// spliceCopyBufPool.Get() call would allocate a fresh 32 KiB buffer.
		runtime.GC()
		runtime.GC()
	}

	t.Run("WriterTo", func(t *testing.T) {
		client := &spliceWriterToRWC{
			spliceMemRWC: spliceMemRWC{
				readData: clientPayload,
				written:  make([]byte, 0, payloadLen),
				record:   true,
			},
		}
		remote := &spliceWriterToRWC{
			spliceMemRWC: spliceMemRWC{
				readData: remotePayload,
				written:  make([]byte, 0, payloadLen),
				record:   true,
			},
		}

		flushPool()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		SpliceStreams(client, nil, remote, nil, 0, true)
		runtime.ReadMemStats(&after)

		if !bytes.Equal(remote.written, clientPayload) {
			t.Fatalf("client->remote mismatch: got %d bytes, want %d", len(remote.written), len(clientPayload))
		}
		if !bytes.Equal(client.written, remotePayload) {
			t.Fatalf("remote->client mismatch: got %d bytes, want %d", len(client.written), len(remotePayload))
		}
		if client.writeToCalls.Load() != 1 || remote.writeToCalls.Load() != 1 {
			t.Fatalf("WriteTo calls = (client=%d, remote=%d), want (1, 1)", client.writeToCalls.Load(), remote.writeToCalls.Load())
		}
		if !raceDetectorEnabled() {
			if delta := after.TotalAlloc - before.TotalAlloc; delta >= spliceCopyBufSize {
				t.Fatalf("WriterTo fast path allocated %d bytes (want < %d; must not borrow 32 KiB pool buffer)", delta, spliceCopyBufSize)
			}
		}
	})

	t.Run("ReaderFrom", func(t *testing.T) {
		client := &spliceReaderFromRWC{
			spliceMemRWC: spliceMemRWC{
				readData: clientPayload,
				written:  make([]byte, 0, payloadLen),
				record:   true,
			},
		}
		remote := &spliceReaderFromRWC{
			spliceMemRWC: spliceMemRWC{
				readData: remotePayload,
				written:  make([]byte, 0, payloadLen),
				record:   true,
			},
		}

		flushPool()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		SpliceStreams(client, nil, remote, nil, 0, true)
		runtime.ReadMemStats(&after)

		if !bytes.Equal(remote.written, clientPayload) {
			t.Fatalf("client->remote mismatch: got %d bytes, want %d", len(remote.written), len(clientPayload))
		}
		if !bytes.Equal(client.written, remotePayload) {
			t.Fatalf("remote->client mismatch: got %d bytes, want %d", len(client.written), len(remotePayload))
		}
		if client.readFromCalls.Load() != 1 || remote.readFromCalls.Load() != 1 {
			t.Fatalf("ReadFrom calls = (client=%d, remote=%d), want (1, 1)", client.readFromCalls.Load(), remote.readFromCalls.Load())
		}
		if !raceDetectorEnabled() {
			if delta := after.TotalAlloc - before.TotalAlloc; delta >= spliceCopyBufSize {
				t.Fatalf("ReaderFrom fast path allocated %d bytes (want < %d; must not borrow 32 KiB pool buffer)", delta, spliceCopyBufSize)
			}
		}
	})

	t.Run("WriterToPrecedenceOverReaderFrom", func(t *testing.T) {
		client := &spliceBothFastPathRWC{
			spliceMemRWC: spliceMemRWC{
				readData: clientPayload,
				written:  make([]byte, 0, payloadLen),
				record:   true,
			},
		}
		remote := &spliceBothFastPathRWC{
			spliceMemRWC: spliceMemRWC{
				readData: remotePayload,
				written:  make([]byte, 0, payloadLen),
				record:   true,
			},
		}

		flushPool()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		SpliceStreams(client, nil, remote, nil, 0, true)
		runtime.ReadMemStats(&after)

		if !bytes.Equal(remote.written, clientPayload) || !bytes.Equal(client.written, remotePayload) {
			t.Fatal("bidirectional payload mismatch")
		}
		if client.writeToCalls.Load() != 1 || remote.writeToCalls.Load() != 1 {
			t.Fatalf("WriteTo calls = (client=%d, remote=%d), want (1, 1)", client.writeToCalls.Load(), remote.writeToCalls.Load())
		}
		if client.readFromCalls.Load() != 0 || remote.readFromCalls.Load() != 0 {
			t.Fatalf("ReadFrom calls = (client=%d, remote=%d), want (0, 0) when WriterTo is implemented", client.readFromCalls.Load(), remote.readFromCalls.Load())
		}
		if !raceDetectorEnabled() {
			if delta := after.TotalAlloc - before.TotalAlloc; delta >= spliceCopyBufSize {
				t.Fatalf("WriterTo/ReaderFrom fast path allocated %d bytes (want < %d; must not borrow 32 KiB pool buffer)", delta, spliceCopyBufSize)
			}
		}
	})
}
