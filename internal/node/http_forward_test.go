package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

type capturedHTTPReq struct {
	Method string      `json:"method"`
	Path   string      `json:"path"`
	Host   string      `json:"host"`
	Body   string      `json:"body"`
	Header http.Header `json:"header"`
}

func startCaptureHTTPServer(t *testing.T, network, addr string) (int, func()) {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatalf("listen %s %s: %v", network, addr, err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			rec := capturedHTTPReq{
				Method: r.Method,
				Path:   r.URL.RequestURI(),
				Host:   r.Host,
				Body:   string(body),
				Header: r.Header.Clone(),
			}
			b, _ := json.Marshal(rec)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Backend-Seen-Key", r.Header.Get("X-Tunn-Key"))
			w.Header().Set("X-Backend-Seen-Name", r.Header.Get("X-Tunn-Name"))
			w.Header().Set("X-Backend-Seen-Room", r.Header.Get("X-Tunn-Room"))
			w.Header().Set("X-Backend-Seen-Host", r.Host)
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(b)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	cleanup := func() {
		_ = srv.Close()
		_ = ln.Close()
	}
	t.Cleanup(cleanup)
	return ln.Addr().(*net.TCPAddr).Port, cleanup
}

func newIdentityForwardTestEnv(t *testing.T, id proto.PeerIdentity, room string) (*innerServer, *ssh.Client, ssh.Signer, string) {
	t.Helper()
	srv := newInnerServer(hostKey(t), "")
	if room != "" {
		srv.setRoom(room)
	}
	k := signer(t)
	fp := ssh.FingerprintSHA256(k.PublicKey())
	line := proto.FormatAuthorizedKey(string(ssh.MarshalAuthorizedKey(k.PublicKey())), id)
	srv.setKeys([]string{line})
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}
	return srv, cl, k, fp
}

func newForwardedHTTPClient(cl *ssh.Client, targetHost string, port int) *http.Client {
	targetAddr := net.JoinHostPort(targetHost, strconv.Itoa(port))
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return cl.Dial("tcp", targetAddr)
			},
			DisableCompression: true,
		},
	}
}

func TestForwardHTTPIdentityHeaders(t *testing.T) {
	t.Parallel()
	port, _ := startCaptureHTTPServer(t, "tcp", "127.0.0.1:0")

	t.Run("all methods with node and device prefers node", func(t *testing.T) {
		t.Parallel()
		_, cl, _, fp := newIdentityForwardTestEnv(t, proto.PeerIdentity{
			Node:   "workstation-a",
			Device: "laptop-1",
		}, "amber-fox-42")
		hc := newForwardedHTTPClient(cl, "127.0.0.1", port)
		defer hc.CloseIdleConnections()

		methods := []string{
			http.MethodGet,
			http.MethodPost,
			http.MethodPut,
			http.MethodDelete,
			http.MethodPatch,
			http.MethodHead,
			http.MethodOptions,
		}
		for _, method := range methods {
			var body io.Reader
			wantBody := ""
			if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
				wantBody = "payload-" + method
				body = strings.NewReader(wantBody)
			}
			req, err := http.NewRequest(method, "http://workstation-a.tunn:8765/api/"+strings.ToLower(method), body)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := hc.Do(req)
			if err != nil {
				t.Fatalf("%s request failed: %v", method, err)
			}
			raw, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("%s read body: %v", method, err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s status = %d, want 200", method, resp.StatusCode)
			}
			if got := resp.Header.Get("X-Backend-Seen-Key"); got != fp {
				t.Fatalf("%s X-Tunn-Key = %q, want %q", method, got, fp)
			}
			if got := resp.Header.Get("X-Backend-Seen-Name"); got != "workstation-a" {
				t.Fatalf("%s X-Tunn-Name = %q, want workstation-a", method, got)
			}
			if got := resp.Header.Get("X-Backend-Seen-Room"); got != "amber-fox-42" {
				t.Fatalf("%s X-Tunn-Room = %q, want amber-fox-42", method, got)
			}
			if method == http.MethodHead {
				continue
			}
			var capReq capturedHTTPReq
			if err := json.Unmarshal(raw, &capReq); err != nil {
				t.Fatalf("%s unmarshal: %v", method, err)
			}
			if capReq.Method != method || capReq.Body != wantBody {
				t.Fatalf("%s captured = %+v, want method=%s body=%q", method, capReq, method, wantBody)
			}
		}
	})

	t.Run("device-only peer uses device name", func(t *testing.T) {
		t.Parallel()
		_, cl, _, fp := newIdentityForwardTestEnv(t, proto.PeerIdentity{
			Device: "tablet-1",
		}, "amber-fox-42")
		hc := newForwardedHTTPClient(cl, "127.0.0.1", port)
		defer hc.CloseIdleConnections()

		resp, err := hc.Get("http://workstation-a.tunn:8765/device")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var capReq capturedHTTPReq
		if err := json.NewDecoder(resp.Body).Decode(&capReq); err != nil {
			t.Fatal(err)
		}
		if capReq.Header.Get("X-Tunn-Key") != fp {
			t.Fatalf("X-Tunn-Key = %q, want %q", capReq.Header.Get("X-Tunn-Key"), fp)
		}
		if capReq.Header.Get("X-Tunn-Name") != "tablet-1" {
			t.Fatalf("X-Tunn-Name = %q, want tablet-1", capReq.Header.Get("X-Tunn-Name"))
		}
		if capReq.Header.Get("X-Tunn-Room") != "amber-fox-42" {
			t.Fatalf("X-Tunn-Room = %q, want amber-fox-42", capReq.Header.Get("X-Tunn-Room"))
		}
	})

	t.Run("empty name and empty room omit optional headers and strip spoofs", func(t *testing.T) {
		t.Parallel()
		_, cl, _, fp := newIdentityForwardTestEnv(t, proto.PeerIdentity{}, "")
		hc := newForwardedHTTPClient(cl, "127.0.0.1", port)
		defer hc.CloseIdleConnections()

		req, err := http.NewRequest(http.MethodGet, "http://workstation-a.tunn:8765/bare", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Tunn-Key", "SHA256:spoofed")
		req.Header.Set("X-Tunn-Name", "spoofed-peer")
		req.Header.Set("X-Tunn-Room", "spoofed-room")
		req.Header.Set("X-Tunn-Foo", "spoofed-foo")

		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var capReq capturedHTTPReq
		if err := json.NewDecoder(resp.Body).Decode(&capReq); err != nil {
			t.Fatal(err)
		}
		if capReq.Header.Get("X-Tunn-Key") != fp {
			t.Fatalf("X-Tunn-Key = %q, want %q", capReq.Header.Get("X-Tunn-Key"), fp)
		}
		for _, absent := range []string{"X-Tunn-Name", "X-Tunn-Room", "X-Tunn-Foo"} {
			if _, exists := capReq.Header[absent]; exists {
				t.Fatalf("header %s should be omitted, got %v", absent, capReq.Header[absent])
			}
		}
	})
}

func TestForwardHTTPAntiSpoofingKeepAliveAndRename(t *testing.T) {
	t.Parallel()
	port, _ := startCaptureHTTPServer(t, "tcp", "127.0.0.1:0")

	srv, cl, k, fp := newIdentityForwardTestEnv(t, proto.PeerIdentity{
		Node: "workstation-a",
	}, "amber-fox-42")

	// Open a single raw direct-tcpip connection so we guarantee both requests
	// travel over the exact same Keep-Alive TCP/SSH stream.
	conn, err := cl.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(conn)

	// Request 1: spoof every X-Tunn-* header (mixed case + arbitrary + Connection hop-by-hop trick).
	req1Raw := strings.Join([]string{
		"GET /first HTTP/1.1",
		"Host: workstation-a.tunn:8765",
		"Connection: keep-alive, X-Tunn-Key, X-Tunn-Name, X-Tunn-Room",
		"X-Tunn-Key: SHA256:forged1",
		"x-tunn-name: evil-1",
		"X-TUNN-ROOM: bogus-room-1",
		"X-Tunn-Foo: bar-1",
		"x-tunn-admin: true",
		"",
		"",
	}, "\r\n")
	if _, err := io.WriteString(conn, req1Raw); err != nil {
		t.Fatalf("write req1: %v", err)
	}
	resp1, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read resp1: %v", err)
	}
	var cap1 capturedHTTPReq
	if err := json.NewDecoder(resp1.Body).Decode(&cap1); err != nil {
		t.Fatalf("decode resp1: %v", err)
	}
	_ = resp1.Body.Close()

	assertIdentityHeaders(t, "req1", cap1.Header, fp, "workstation-a", "amber-fox-42")
	assertNoExtraXTunnHeaders(t, "req1", cap1.Header)

	// Push live rename + room update while the Keep-Alive connection stays open.
	renamedLine := proto.FormatAuthorizedKey(string(ssh.MarshalAuthorizedKey(k.PublicKey())), proto.PeerIdentity{
		Node: "workstation-b",
	})
	srv.setKeys([]string{renamedLine})
	srv.setRoom("cobalt-lynx-19")

	// Request 2 on the SAME Keep-Alive connection with fresh spoofed X-Tunn-* headers.
	body2 := "keep-alive-post"
	req2Raw := strings.Join([]string{
		"POST /second HTTP/1.1",
		"Host: workstation-a.tunn:8765",
		"Content-Length: " + strconv.Itoa(len(body2)),
		"X-Tunn-Key: SHA256:forged2",
		"X-Tunn-Name: evil-2",
		"X-Tunn-Room: bogus-room-2",
		"X-Tunn-Foo: bar-2",
		"X-Tunn-Role: root",
		"Connection: close",
		"",
		body2,
	}, "\r\n")
	if _, err := io.WriteString(conn, req2Raw); err != nil {
		t.Fatalf("write req2: %v", err)
	}
	resp2, err := http.ReadResponse(br, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("read resp2: %v", err)
	}
	var cap2 capturedHTTPReq
	if err := json.NewDecoder(resp2.Body).Decode(&cap2); err != nil {
		t.Fatalf("decode resp2: %v", err)
	}
	_ = resp2.Body.Close()

	if cap2.Body != body2 {
		t.Fatalf("req2 body = %q, want %q", cap2.Body, body2)
	}
	assertIdentityHeaders(t, "req2", cap2.Header, fp, "workstation-b", "cobalt-lynx-19")
	assertNoExtraXTunnHeaders(t, "req2", cap2.Header)
}

func assertIdentityHeaders(t *testing.T, label string, h http.Header, wantKey, wantName, wantRoom string) {
	t.Helper()
	if got := h.Get("X-Tunn-Key"); got != wantKey {
		t.Fatalf("%s X-Tunn-Key = %q, want %q", label, got, wantKey)
	}
	if got := h.Get("X-Tunn-Name"); got != wantName {
		t.Fatalf("%s X-Tunn-Name = %q, want %q", label, got, wantName)
	}
	if got := h.Get("X-Tunn-Room"); got != wantRoom {
		t.Fatalf("%s X-Tunn-Room = %q, want %q", label, got, wantRoom)
	}
}

func assertNoExtraXTunnHeaders(t *testing.T, label string, h http.Header) {
	t.Helper()
	for k, vals := range h {
		lk := strings.ToLower(k)
		if !strings.HasPrefix(lk, "x-tunn-") {
			continue
		}
		if lk != "x-tunn-key" && lk != "x-tunn-name" && lk != "x-tunn-room" {
			t.Fatalf("%s leaked unexpected header %s=%v", label, k, vals)
		}
		if len(vals) != 1 {
			t.Fatalf("%s header %s has %d values (%v), want 1", label, k, len(vals), vals)
		}
	}
}

func TestForwardHTTPPreservesHost(t *testing.T) {
	t.Parallel()
	port, _ := startCaptureHTTPServer(t, "tcp", "127.0.0.1:0")
	_, cl, _, _ := newIdentityForwardTestEnv(t, proto.PeerIdentity{
		Node: "workstation-a",
	}, "amber-fox-42")
	hc := newForwardedHTTPClient(cl, "127.0.0.1", port)
	defer hc.CloseIdleConnections()

	hosts := []string{
		"workstation-a.tunn:8765",
		"localhost:8765",
		"app.example.internal:3000",
	}
	for _, wantHost := range hosts {
		req, err := http.NewRequest(http.MethodGet, "http://"+wantHost+"/host-check", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("Host=%s request failed: %v", wantHost, err)
		}
		var capReq capturedHTTPReq
		err = json.NewDecoder(resp.Body).Decode(&capReq)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("Host=%s decode: %v", wantHost, err)
		}
		if capReq.Host != wantHost {
			t.Fatalf("backend r.Host = %q, want %q", capReq.Host, wantHost)
		}
	}
}

func TestForwardHTTPWebSocketUpgrade(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		seenHost    string
		seenHeaders http.Header
	)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenHost = r.Host
		seenHeaders = r.Header.Clone()
		mu.Unlock()

		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, msg, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), typ, append([]byte("echo:"), msg...)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(wsSrv.Close)
	port := wsSrv.Listener.Addr().(*net.TCPAddr).Port

	_, cl, _, fp := newIdentityForwardTestEnv(t, proto.PeerIdentity{
		Node: "workstation-a",
	}, "amber-fox-42")
	hc := newForwardedHTTPClient(cl, "127.0.0.1", port)
	defer hc.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	wsConn, _, err := websocket.Dial(ctx, "ws://workstation-a.tunn:8765/ws", &websocket.DialOptions{
		HTTPClient: hc,
		HTTPHeader: http.Header{
			"X-Tunn-Name": {"spoofed-ws"},
			"X-Tunn-Foo":  {"strip-me"},
		},
	})
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	defer wsConn.CloseNow()

	// Exchange bidirectional text and binary frames.
	if err := wsConn.Write(ctx, websocket.MessageText, []byte("hello-ws")); err != nil {
		t.Fatalf("ws write text: %v", err)
	}
	typ, got, err := wsConn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read text: %v", err)
	}
	if typ != websocket.MessageText || string(got) != "echo:hello-ws" {
		t.Fatalf("ws text reply = (%v, %q), want (MessageText, %q)", typ, got, "echo:hello-ws")
	}

	binPayload := []byte{0x00, 0x01, 0x02, 0xfe, 0xff}
	if err := wsConn.Write(ctx, websocket.MessageBinary, binPayload); err != nil {
		t.Fatalf("ws write binary: %v", err)
	}
	typ, got, err = wsConn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read binary: %v", err)
	}
	if typ != websocket.MessageBinary || !bytes.Equal(got, append([]byte("echo:"), binPayload...)) {
		t.Fatalf("ws binary reply = (%v, %x)", typ, got)
	}

	_ = wsConn.Close(websocket.StatusNormalClosure, "done")

	mu.Lock()
	host := seenHost
	hdr := seenHeaders
	mu.Unlock()
	if host != "workstation-a.tunn:8765" {
		t.Fatalf("ws backend Host = %q, want workstation-a.tunn:8765", host)
	}
	assertIdentityHeaders(t, "ws", hdr, fp, "workstation-a", "amber-fox-42")
	assertNoExtraXTunnHeaders(t, "ws", hdr)
}

func TestForwardHTTPSSEStreamingAndRevocation(t *testing.T) {
	t.Parallel()

	releaseSecond := make(chan struct{})
	backendCanceled := make(chan struct{})

	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)

		_, _ = io.WriteString(w, "data: chunk-1\n\n")
		flusher.Flush()

		select {
		case <-releaseSecond:
		case <-r.Context().Done():
			close(backendCanceled)
			return
		}

		_, _ = io.WriteString(w, "data: chunk-2\n\n")
		flusher.Flush()

		<-r.Context().Done()
		close(backendCanceled)
	}))
	t.Cleanup(sseSrv.Close)
	port := sseSrv.Listener.Addr().(*net.TCPAddr).Port

	srv, cl, _, _ := newIdentityForwardTestEnv(t, proto.PeerIdentity{
		Node: "workstation-a",
	}, "amber-fox-42")
	hc := newForwardedHTTPClient(cl, "127.0.0.1", port)
	defer hc.CloseIdleConnections()

	resp, err := hc.Get("http://workstation-a.tunn:8765/events")
	if err != nil {
		t.Fatalf("SSE get: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	readEvent := func(timeout time.Duration) (string, error) {
		type res struct {
			line string
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			line, err := reader.ReadString('\n')
			if err == nil {
				// Consume trailing blank line of SSE event.
				_, _ = reader.ReadString('\n')
			}
			ch <- res{line, err}
		}()
		select {
		case r := <-ch:
			return r.line, r.err
		case <-time.After(timeout):
			return "", context.DeadlineExceeded
		}
	}

	// chunk-1 MUST arrive immediately while the backend is still blocked on releaseSecond.
	line1, err := readEvent(3 * time.Second)
	if err != nil || line1 != "data: chunk-1\n" {
		t.Fatalf("SSE event 1 = %q, %v; want %q", line1, err, "data: chunk-1\n")
	}

	close(releaseSecond)
	line2, err := readEvent(3 * time.Second)
	if err != nil || line2 != "data: chunk-2\n" {
		t.Fatalf("SSE event 2 = %q, %v; want %q", line2, err, "data: chunk-2\n")
	}

	// Revoking the caller key via setKeys must tear down the active SSE stream
	// and cancel the backend request context promptly.
	srv.setKeys(nil)

	select {
	case <-backendCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("backend SSE request context was not canceled after setKeys revocation")
	}
}

func TestForwardHTTPFragmentedMethodPeek(t *testing.T) {
	t.Parallel()
	port, _ := startCaptureHTTPServer(t, "tcp", "127.0.0.1:0")
	_, cl, _, fp := newIdentityForwardTestEnv(t, proto.PeerIdentity{
		Node: "workstation-a",
	}, "amber-fox-42")

	// Send "OPTIONS " 1 byte at a time so hasHTTP1MethodPrefix exercises
	// incremental peeking up to the 8-byte maximum prefix.
	conn, err := cl.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	for _, b := range []byte("OPTIONS ") {
		if _, err := conn.Write([]byte{b}); err != nil {
			t.Fatalf("write byte %q: %v", b, err)
		}
		runtime.Gosched()
	}
	rest := "/frag HTTP/1.1\r\nHost: workstation-a.tunn:8765\r\nX-Tunn-Foo: spoof\r\nConnection: close\r\n\r\n"
	if _, err := io.WriteString(conn, rest); err != nil {
		t.Fatalf("write rest: %v", err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodOptions})
	if err != nil {
		t.Fatalf("read fragmented OPTIONS response: %v", err)
	}
	defer resp.Body.Close()
	var capReq capturedHTTPReq
	if err := json.NewDecoder(resp.Body).Decode(&capReq); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if capReq.Method != http.MethodOptions || capReq.Path != "/frag" {
		t.Fatalf("captured = %+v, want OPTIONS /frag", capReq)
	}
	assertIdentityHeaders(t, "frag-options", capReq.Header, fp, "workstation-a", "amber-fox-42")
	assertNoExtraXTunnHeaders(t, "frag-options", capReq.Header)
}

func TestForwardNonHTTPL4Passthrough(t *testing.T) {
	t.Parallel()
	_, cl, _, _ := newIdentityForwardTestEnv(t, proto.PeerIdentity{
		Node: "workstation-a",
	}, "amber-fox-42")

	// 1. Client-speaks-first raw TCP echo server (TLS ClientHello, binary, Redis, fragmented non-HTTP "GX").
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echoLn.Close() })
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
	echoPort := echoLn.Addr().(*net.TCPAddr).Port

	cases := []struct {
		name    string
		chunks  [][]byte
		wantAll []byte
	}{
		{
			name:    "tls clienthello bytes",
			chunks:  [][]byte{{0x16, 0x03, 0x01, 0x00, 0x05, 0x01, 0x00, 0x00, 0x01, 0x00}},
			wantAll: []byte{0x16, 0x03, 0x01, 0x00, 0x05, 0x01, 0x00, 0x00, 0x01, 0x00},
		},
		{
			name:    "redis text protocol",
			chunks:  [][]byte{[]byte("PING\r\n")},
			wantAll: []byte("PING\r\n"),
		},
		{
			name:    "fragmented non-HTTP starting with G",
			chunks:  [][]byte{[]byte("G"), []byte("X"), []byte("binary-payload\x00\xff")},
			wantAll: []byte("GXbinary-payload\x00\xff"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := ssh.Marshal(&directTCPIP{Host: "127.0.0.1", Port: uint32(echoPort), OrigHost: "127.0.0.1"})
			ch, _, err := cl.OpenChannel("direct-tcpip", payload)
			if err != nil {
				t.Fatal(err)
			}
			defer ch.Close()

			for _, chunk := range tc.chunks {
				if _, err := ch.Write(chunk); err != nil {
					t.Fatalf("write chunk: %v", err)
				}
				runtime.Gosched()
			}
			_ = ch.CloseWrite()

			done := make(chan []byte, 1)
			go func() {
				b, _ := io.ReadAll(ch)
				done <- b
			}()
			select {
			case got := <-done:
				if !bytes.Equal(got, tc.wantAll) {
					t.Fatalf("echoed = %x, want %x", got, tc.wantAll)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s timed out waiting for L4 echo", tc.name)
			}
		})
	}

	// 2. Server-speaks-first interactive protocol (SMTP/SSH-style banner before client sends anything).
	t.Run("server-speaks-first banner", func(t *testing.T) {
		bannerLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bannerLn.Close() })
		go func() {
			c, err := bannerLn.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = io.WriteString(c, "220 mail.local ESMTP\r\n")
			line, err := bufio.NewReader(c).ReadString('\n')
			if err == nil && strings.TrimSpace(line) == "QUIT" {
				_, _ = io.WriteString(c, "221 Bye\r\n")
			}
		}()
		bannerPort := bannerLn.Addr().(*net.TCPAddr).Port

		c, err := cl.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(bannerPort)))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))

		r := bufio.NewReader(c)
		banner, err := r.ReadString('\n')
		if err != nil || banner != "220 mail.local ESMTP\r\n" {
			t.Fatalf("banner = %q, %v; want %q", banner, err, "220 mail.local ESMTP\r\n")
		}
		if _, err := io.WriteString(c, "QUIT\r\n"); err != nil {
			t.Fatalf("write QUIT: %v", err)
		}
		bye, err := r.ReadString('\n')
		if err != nil || bye != "221 Bye\r\n" {
			t.Fatalf("bye = %q, %v; want %q", bye, err, "221 Bye\r\n")
		}
	})

	// 3. Client immediately half-closes write side while backend still sends data.
	t.Run("client immediate CloseWrite receives backend data", func(t *testing.T) {
		delayedLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = delayedLn.Close() })
		go func() {
			c, err := delayedLn.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = io.Copy(io.Discard, c)
			_, _ = io.WriteString(c, "banner-after-eof")
		}()
		delayedPort := delayedLn.Addr().(*net.TCPAddr).Port

		payload := ssh.Marshal(&directTCPIP{Host: "127.0.0.1", Port: uint32(delayedPort), OrigHost: "127.0.0.1"})
		ch, _, err := cl.OpenChannel("direct-tcpip", payload)
		if err != nil {
			t.Fatal(err)
		}
		defer ch.Close()
		_ = ch.CloseWrite()

		done := make(chan string, 1)
		go func() {
			b, _ := io.ReadAll(ch)
			done <- string(b)
		}()
		select {
		case got := <-done:
			if got != "banner-after-eof" {
				t.Fatalf("got = %q, want banner-after-eof", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for banner-after-eof")
		}
	})
}

func TestForwardHTTPIPv6Loopback(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	_ = ln.Close()

	port, _ := startCaptureHTTPServer(t, "tcp", "[::1]:0")
	_, cl, _, fp := newIdentityForwardTestEnv(t, proto.PeerIdentity{
		Node: "workstation-a",
	}, "amber-fox-42")

	for _, host := range []string{"::1", "[::1]"} {
		payload := ssh.Marshal(&directTCPIP{Host: host, Port: uint32(port), OrigHost: "127.0.0.1"})
		ch, _, err := cl.OpenChannel("direct-tcpip", payload)
		if err != nil {
			t.Fatalf("OpenChannel(%q): %v", host, err)
		}
		reqRaw := "GET /v6 HTTP/1.1\r\nHost: workstation-a.tunn:8765\r\nConnection: close\r\n\r\n"
		if _, err := io.WriteString(ch, reqRaw); err != nil {
			ch.Close()
			t.Fatalf("write(%q): %v", host, err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(ch), &http.Request{Method: http.MethodGet})
		if err != nil {
			ch.Close()
			t.Fatalf("ReadResponse(%q): %v", host, err)
		}
		var capReq capturedHTTPReq
		err = json.NewDecoder(resp.Body).Decode(&capReq)
		_ = resp.Body.Close()
		_ = ch.Close()
		if err != nil {
			t.Fatalf("decode(%q): %v", host, err)
		}
		if capReq.Host != "workstation-a.tunn:8765" {
			t.Fatalf("%q Host = %q, want workstation-a.tunn:8765", host, capReq.Host)
		}
		assertIdentityHeaders(t, host, capReq.Header, fp, "workstation-a", "amber-fox-42")
	}
}

func TestForwardHTTPStripsXTunnTrailers(t *testing.T) {
	t.Parallel()

	type observed struct {
		body            string
		header          http.Header
		leakedTrailers  []string
		safeTrailerSeen bool
	}
	obsCh := make(chan observed, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var leaked []string
		for k := range r.Trailer {
			if strings.HasPrefix(strings.ToLower(k), "x-tunn-") {
				leaked = append(leaked, k)
			}
		}
		for _, v := range r.Header.Values("Trailer") {
			if strings.Contains(strings.ToLower(v), "x-tunn-") {
				leaked = append(leaked, "Trailer:"+v)
			}
		}
		_, safeOK := r.Trailer["X-Safe-Trailer"]
		obsCh <- observed{
			body:            string(bodyBytes),
			header:          r.Header.Clone(),
			leakedTrailers:  leaked,
			safeTrailerSeen: safeOK,
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)
	port := backend.Listener.Addr().(*net.TCPAddr).Port

	_, cl, _, fp := newIdentityForwardTestEnv(t, proto.PeerIdentity{
		Node: "workstation-a",
	}, "amber-fox-42")

	conn, err := cl.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("dial forwarded port: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	rawReq := "POST /upload HTTP/1.1\r\n" +
		"Host: workstation-a.tunn:8765\r\n" +
		"Transfer-Encoding: chunked\r\n" +
		"Trailer: X-Tunn-Key, X-Tunn-Name, X-Tunn-Room, x-tunn-extra, X-Safe-Trailer\r\n" +
		"X-Tunn-Foo: spoofed-header\r\n" +
		"Connection: close\r\n" +
		"\r\n" +
		"5\r\nhello\r\n" +
		"0\r\n" +
		"X-Tunn-Key: SHA256:spoofed-trailer\r\n" +
		"X-Tunn-Name: spoofed-name\r\n" +
		"X-Tunn-Room: spoofed-room\r\n" +
		"x-tunn-extra: sneaky\r\n" +
		"X-Safe-Trailer: benign-value\r\n" +
		"\r\n"
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write raw chunked request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	select {
	case obs := <-obsCh:
		if obs.body != "hello" {
			t.Fatalf("backend body = %q, want hello", obs.body)
		}
		assertIdentityHeaders(t, "chunked-trailer", obs.header, fp, "workstation-a", "amber-fox-42")
		assertNoExtraXTunnHeaders(t, "chunked-trailer", obs.header)
		if len(obs.leakedTrailers) != 0 {
			t.Fatalf("backend saw spoofed X-Tunn-* trailers: %v", obs.leakedTrailers)
		}
		if !obs.safeTrailerSeen {
			t.Fatal("expected non-X-Tunn trailer X-Safe-Trailer to be preserved")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for backend to observe chunked request")
	}
}
