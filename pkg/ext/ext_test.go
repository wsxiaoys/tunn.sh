package ext

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func startUnixTestHost(t *testing.T, opts HostOptions, extraRoutes func(*http.ServeMux)) (*Host, string, *http.Client, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ext-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "d.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	host := NewHost(opts)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/ext", host.HandleRegister)
	mux.HandleFunc("/ext/", host.ServeExt)
	if extraRoutes != nil {
		extraRoutes(mux)
	}

	srv := &http.Server{Handler: mux}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ln)
	}()

	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
	httpClient := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	cleanup := func() {
		tr.CloseIdleConnections()
		_ = host.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = ln.Close()
		<-serveDone
	}
	t.Cleanup(cleanup)
	return host, sockPath, httpClient, cleanup
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %s", timeout)
		}
		<-tick.C
	}
}

func TestValidNameAndMeta(t *testing.T) {
	t.Parallel()
	for _, good := range []string{"a", "app", "chat", "my-ext-1", strings.Repeat("a", 32)} {
		if !ValidName(good) {
			t.Errorf("ValidName(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"", "-app", "App", "app_1", "app/1", "app.1", strings.Repeat("a", 33)} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true, want false", bad)
		}
	}

	if got, err := ValidateMeta(nil); err != nil || got != nil {
		t.Fatalf("ValidateMeta(nil) = (%q, %v)", got, err)
	}
	if got, err := ValidateMeta(json.RawMessage("null")); err != nil || got != nil {
		t.Fatalf("ValidateMeta(null) = (%q, %v)", got, err)
	}
	if got, err := ValidateMeta(json.RawMessage(` { "port" : 7318 } `)); err != nil || string(got) != `{"port":7318}` {
		t.Fatalf("ValidateMeta(object) = (%q, %v)", got, err)
	}
	if _, err := ValidateMeta(json.RawMessage(`[1,2,3]`)); err == nil {
		t.Fatal("ValidateMeta(array) succeeded, want error")
	}
	tooBig := json.RawMessage(`{"k":"` + strings.Repeat("x", MaxMetaBytes) + `"}`)
	if _, err := ValidateMeta(tooBig); err == nil {
		t.Fatal("ValidateMeta(>4KiB) succeeded, want error")
	}
}

func TestYamuxRegistrationProxySSEAndInternalBlock(t *testing.T) {
	t.Parallel()
	disconnected := make(chan string, 4)
	host, sockPath, httpClient, _ := startUnixTestHost(t, HostOptions{
		OnDisconnect: func(name string) { disconnected <- name },
	}, nil)

	// Unregistered extension returns 503 with code ext_unavailable.
	resp, err := httpClient.Get("http://daemon/ext/app/v1/muxer/tabs")
	if err != nil {
		t.Fatal(err)
	}
	var errBody struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || errBody.Code != CodeExtUnavailable {
		t.Fatalf("unregistered /ext/app status=%d body=%+v, want 503 ext_unavailable", resp.StatusCode, errBody)
	}

	connected := make(chan struct{}, 1)
	sseChunkCh := make(chan string, 2)
	client := NewClient(ClientConfig{
		Name:       "app",
		Meta:       json.RawMessage(`{"version":"1"}`),
		SocketPath: sockPath,
		OnConnected: func() {
			select {
			case connected <- struct{}{}:
			default:
			}
		},
	})

	var sawInternal atomic.Bool
	client.HandleHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/_") {
			sawInternal.Store(true)
			w.WriteHeader(http.StatusOK)
			return
		}
		switch r.URL.Path {
		case "/v1/echo":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"path":  r.URL.Path,
				"query": r.URL.RawQuery,
				"key":   r.Header.Get("X-Tunn-Key"),
			})
		case "/v1/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			rc := http.NewResponseController(w)
			_, _ = io.WriteString(w, "data: first\n\n")
			_ = rc.Flush()
			<-sseChunkCh
			_, _ = io.WriteString(w, "data: second\n\n")
			_ = rc.Flush()
		default:
			http.NotFound(w, r)
		}
	}))

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- client.ConnectOnce(ctx) }()

	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for yamux registration")
	}
	waitUntil(t, 2*time.Second, func() bool { return host.HasYamux("app") })

	// Verify Host.Status() reports transport="yamux" and meta.
	st := host.Status()
	entry, ok := st["app"]
	if !ok || entry.Transport != TransportYamux || string(entry.Meta) != `{"version":"1"}` {
		t.Fatalf("Host.Status() = %+v", st)
	}

	// Regular proxied HTTP request with stripped /ext/app prefix and headers preserved.
	req, _ := http.NewRequest(http.MethodGet, "http://daemon/ext/app/v1/echo?a=1", nil)
	req.Header.Set("X-Tunn-Key", "SHA256:test")
	resp, err = httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var echo map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&echo)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || echo["path"] != "/v1/echo" || echo["query"] != "a=1" || echo["key"] != "SHA256:test" {
		t.Fatalf("proxied echo status=%d body=%+v", resp.StatusCode, echo)
	}

	// Hard-reject /ext/<name>/_* paths with 404 before reaching extension.
	for _, blocked := range []string{
		"/ext/app/_shell",
		"/ext/app/_events",
		"/ext/app//_shell",
		"/ext/app/v1/../_shell",
		"/ext/app/%5fshell",
		"/ext/missing/_shell",
	} {
		bresp, err := httpClient.Get("http://daemon" + blocked)
		if err != nil {
			t.Fatalf("GET %s: %v", blocked, err)
		}
		bresp.Body.Close()
		if bresp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", blocked, bresp.StatusCode)
		}
	}
	if sawInternal.Load() {
		t.Fatal("extension handler observed blocked /_* request")
	}

	// Verify SSE streaming flushes immediately (FlushInterval: -1).
	sseResp, err := httpClient.Get("http://daemon/ext/app/v1/sse")
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(sseResp.Body)
	line1, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line1) != "data: first" {
		sseResp.Body.Close()
		t.Fatalf("SSE first line = (%q, %v), want data: first", line1, err)
	}
	_, _ = br.ReadString('\n') // blank line
	sseChunkCh <- "go"
	line2, err := br.ReadString('\n')
	sseResp.Body.Close()
	if err != nil || strings.TrimSpace(line2) != "data: second" {
		t.Fatalf("SSE second line = (%q, %v), want data: second", line2, err)
	}

	// Disconnect client -> immediate deregistration + OnDisconnect callback.
	cancel()
	<-runDone
	select {
	case name := <-disconnected:
		if name != "app" {
			t.Fatalf("OnDisconnect = %q, want app", name)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnDisconnect")
	}
	if host.HasYamux("app") || len(host.Status()) != 0 {
		t.Fatalf("after disconnect: HasYamux=%v Status=%+v", host.HasYamux("app"), host.Status())
	}
}

func TestHeldHTTPRegistrationAndHostCloseUnblocksImmediately(t *testing.T) {
	t.Parallel()
	host, sockPath, httpClient, cleanup := startUnixTestHost(t, HostOptions{
		SSEKeepalive: 50 * time.Millisecond,
	}, nil)

	connected := make(chan struct{}, 1)
	client := NewClient(ClientConfig{
		Name:       "chat",
		Meta:       json.RawMessage(`{"port":7318}`),
		SocketPath: sockPath,
		Transport:  TransportHTTP,
		OnConnected: func() {
			select {
			case connected <- struct{}{}:
			default:
			}
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.ConnectOnce(ctx) }()

	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for held HTTP registration")
	}
	waitUntil(t, 2*time.Second, func() bool {
		_, ok := host.Status()["chat"]
		return ok
	})

	st := host.Status()
	entry, ok := st["chat"]
	if !ok || entry.Transport != TransportHTTP || string(entry.Meta) != `{"port":7318}` {
		t.Fatalf("Host.Status() = %+v", st)
	}
	if host.HasYamux("chat") {
		t.Fatal("HTTP-only extension reported HasYamux=true")
	}

	// Proxying to an HTTP-only extension returns 503 ext_unavailable.
	resp, err := httpClient.Get("http://daemon/ext/chat/v1/test")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /ext/chat/v1/test = %d, want 503", resp.StatusCode)
	}

	// Host.Close() must immediately release held HTTP/SSE connections so server shutdown does not stall.
	start := time.Now()
	cleanup()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Host.Close() + Shutdown took %s, want < 1s", elapsed)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("held HTTP client did not unblock after Host.Close()")
	}
}

func TestStaleReconnectDoesNotEvictSuccessor(t *testing.T) {
	t.Parallel()
	var disconnects atomic.Int32
	host, sockPath, _, _ := startUnixTestHost(t, HostOptions{
		OnDisconnect: func(name string) { disconnects.Add(1) },
	}, nil)

	c1Ready := make(chan struct{}, 1)
	c1 := NewClient(ClientConfig{
		Name:        "app",
		Meta:        json.RawMessage(`{"gen":1}`),
		SocketPath:  sockPath,
		OnConnected: func() { c1Ready <- struct{}{} },
	})
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan error, 1)
	go func() { done1 <- c1.ConnectOnce(ctx1) }()
	<-c1Ready

	c2Ready := make(chan struct{}, 1)
	c2 := NewClient(ClientConfig{
		Name:        "app",
		Meta:        json.RawMessage(`{"gen":2}`),
		SocketPath:  sockPath,
		OnConnected: func() { c2Ready <- struct{}{} },
	})
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- c2.ConnectOnce(ctx2) }()
	<-c2Ready

	// Wait for replaced c1 to exit; c2 must stay registered and OnDisconnect must NOT fire.
	select {
	case <-done1:
	case <-time.After(3 * time.Second):
		t.Fatal("replaced client c1 did not exit")
	}

	waitUntil(t, 2*time.Second, func() bool {
		st := host.Status()
		return string(st["app"].Meta) == `{"gen":2}` && host.HasYamux("app")
	})
	if got := disconnects.Load(); got != 0 {
		t.Fatalf("OnDisconnect called %d times on replacement, want 0", got)
	}

	cancel2()
	<-done2
	waitUntil(t, 2*time.Second, func() bool {
		return disconnects.Load() == 1 && !host.HasYamux("app")
	})
}

func TestShell204FallbackAnd101Framing(t *testing.T) {
	t.Parallel()
	host, sockPath, _, _ := startUnixTestHost(t, HostOptions{}, nil)

	connected := make(chan struct{}, 1)
	var decline atomic.Bool
	decline.Store(true)

	client := NewClient(ClientConfig{
		Name:        "app",
		SocketPath:  sockPath,
		OnConnected: func() { connected <- struct{}{} },
	})

	var receivedReq atomic.Pointer[ShellRequest]
	client.OnShell(func(ctx context.Context, req ShellRequest, accept func() (*ShellStream, error)) {
		reqCopy := req
		receivedReq.Store(&reqCopy)
		if decline.Load() {
			return // 204 No Content
		}
		stream, err := accept()
		if err != nil {
			return
		}
		defer stream.Close()

		for {
			ft, payload, err := stream.ReadFrame()
			if err != nil {
				return
			}
			switch ft {
			case FrameData:
				_ = stream.WriteData(append([]byte("echo:"), payload...))
			case FrameCtrl:
				ctrl, err := DecodeCtrl(payload)
				if err != nil {
					return
				}
				if ctrl.Op == ShellCtrlOpReq && ctrl.Type == "select@tunn.sh" {
					_ = stream.WriteCtrl(ShellCtrl{Op: ShellCtrlOpReply, ID: ctrl.ID, OK: true})
				}
				if ctrl.Op == ShellCtrlOpReq && ctrl.Type == "quit@tunn.sh" {
					_ = stream.WriteCtrl(ShellCtrl{Op: ShellCtrlOpReply, ID: ctrl.ID, OK: true})
					_ = stream.WriteCtrl(ShellCtrl{Op: ShellCtrlOpExit, Code: 7})
					return
				}
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.ConnectOnce(ctx) }()
	<-connected
	waitUntil(t, 2*time.Second, func() bool { return host.HasYamux("app") })

	// 1. 204 No Content decline.
	stream, accepted, err := host.OpenShell(context.Background(), "app", ShellRequest{
		Term: "xterm-256color",
		Cols: 120,
		Rows: 40,
		TunnEnv: map[string]string{
			"TUNN_INITIAL_TAB": "tab-1",
		},
	})
	if err != nil || accepted || stream != nil {
		t.Fatalf("204 OpenShell = (%v, %v, %v), want (nil, false, nil)", stream, accepted, err)
	}
	if got := receivedReq.Load(); got == nil || got.Cols != 120 || got.TunnEnv["TUNN_INITIAL_TAB"] != "tab-1" {
		t.Fatalf("received ShellRequest = %+v", got)
	}

	// 2. 101 Switching Protocols bidirectional DATA + CTRL + exit.
	decline.Store(false)
	stream, accepted, err = host.OpenShell(context.Background(), "app", ShellRequest{
		Term:          "xterm-256color",
		Cols:          100,
		Rows:          30,
		Width:         1000,
		Height:        600,
		SSHClient:     "127.0.0.1 12345 22",
		SSHConnection: "127.0.0.1 12345 127.0.0.1 22",
		Env:           []string{"LANG=en_US.UTF-8"},
	})
	if err != nil || !accepted || stream == nil {
		t.Fatalf("101 OpenShell = (%v, %v, %v), want accepted stream", stream, accepted, err)
	}
	defer stream.Close()

	if err := stream.WriteData([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	ft, data, err := stream.ReadFrame()
	if err != nil || ft != FrameData || string(data) != "echo:hello" {
		t.Fatalf("ReadFrame data = (%d, %q, %v), want echo:hello", ft, string(data), err)
	}

	if err := stream.WriteCtrl(ShellCtrl{
		Op:         ShellCtrlOpReq,
		ID:         1,
		Type:       "select@tunn.sh",
		PayloadB64: base64.StdEncoding.EncodeToString([]byte("tab-2")),
		WantReply:  true,
	}); err != nil {
		t.Fatal(err)
	}
	ft, raw, err := stream.ReadFrame()
	if err != nil || ft != FrameCtrl {
		t.Fatalf("ReadFrame reply = (%d, %v)", ft, err)
	}
	reply, err := DecodeCtrl(raw)
	if err != nil || reply.Op != ShellCtrlOpReply || reply.ID != 1 || !reply.OK {
		t.Fatalf("decoded reply = (%+v, %v)", reply, err)
	}

	if err := stream.WriteCtrl(ShellCtrl{Op: ShellCtrlOpReq, ID: 2, Type: "quit@tunn.sh", WantReply: true}); err != nil {
		t.Fatal(err)
	}
	_, raw, err = stream.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	reply2, _ := DecodeCtrl(raw)
	if reply2.Op != ShellCtrlOpReply || reply2.ID != 2 || !reply2.OK {
		t.Fatalf("reply2 = %+v", reply2)
	}
	_, raw, err = stream.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	exitCtrl, _ := DecodeCtrl(raw)
	if exitCtrl.Op != ShellCtrlOpExit || exitCtrl.Code != 7 {
		t.Fatalf("exitCtrl = %+v, want exit code 7", exitCtrl)
	}
}

func TestEventsAndUplinkClientHelpers(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var lastDismissQuery string

	host, sockPath, _, _ := startUnixTestHost(t, HostOptions{}, func(mux *http.ServeMux) {
		mux.HandleFunc("/v1/presence/", func(w http.ResponseWriter, r *http.Request) {
			var req PresenceUpdateRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.PayloadB64 == "dG9vLWJpZw==" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "payload too large", "max_payload_bytes": 1024})
				return
			}
			w.WriteHeader(http.StatusOK)
		})
		mux.HandleFunc("/v1/push", func(w http.ResponseWriter, r *http.Request) {
			var req PushRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.RoomID == "wrong" {
				writeJSONError(w, http.StatusConflict, "room mismatch", "")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(PushResponse{Recipients: 3})
		})
		mux.HandleFunc("/v1/push/", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			lastDismissQuery = r.URL.RequestURI()
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		})
	})

	connected := make(chan struct{}, 1)
	events := make(chan Event, 4)
	client := NewClient(ClientConfig{
		Name:        "app",
		SocketPath:  sockPath,
		OnConnected: func() { connected <- struct{}{} },
	})
	client.OnEvent(func(_ context.Context, ev Event) {
		events <- ev
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.ConnectOnce(ctx) }()
	<-connected
	waitUntil(t, 2*time.Second, func() bool { return host.HasYamux("app") })

	host.BroadcastEvent(context.Background(), Event{
		Type:      EventUplinkState,
		Connected: true,
		Room:      "calm-otter-42",
		Node:      "workstation-a",
	})
	select {
	case ev := <-events:
		if ev.Type != EventUplinkState || !ev.Connected || ev.Room != "calm-otter-42" || ev.Node != "workstation-a" {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /_events delivery")
	}

	// PutPresence 200 and 413 BudgetError.
	if err := client.PutPresence(context.Background(), "agents", PresenceUpdateRequest{
		PayloadB64: base64.StdEncoding.EncodeToString([]byte(`{"agents":[]}`)),
	}); err != nil {
		t.Fatalf("PutPresence valid: %v", err)
	}
	err := client.PutPresence(context.Background(), "agents", PresenceUpdateRequest{
		PayloadB64: base64.StdEncoding.EncodeToString([]byte("too-big")),
	})
	var budgetErr *BudgetError
	if !errors.As(err, &budgetErr) || budgetErr.MaxPayloadBytes != 1024 {
		t.Fatalf("PutPresence 413 err = %v, want *BudgetError(1024)", err)
	}

	// SendPush 200 and 409 StatusError.
	pushResp, err := client.SendPush(context.Background(), PushRequest{
		ID:         "alert-1",
		RoomID:     "calm-otter-42",
		PayloadB64: base64.StdEncoding.EncodeToString([]byte(`{"v":1}`)),
	})
	if err != nil || pushResp.Recipients != 3 {
		t.Fatalf("SendPush valid = (%+v, %v)", pushResp, err)
	}
	_, err = client.SendPush(context.Background(), PushRequest{ID: "alert-1", RoomID: "wrong", PayloadB64: "e30="})
	var stErr *StatusError
	if !errors.As(err, &stErr) || stErr.StatusCode != http.StatusConflict {
		t.Fatalf("SendPush 409 err = %v, want *StatusError(409)", err)
	}

	// DismissPush.
	if err := client.DismissPush(context.Background(), "alert-1", "calm-otter-42"); err != nil {
		t.Fatalf("DismissPush: %v", err)
	}
	mu.Lock()
	gotDismiss := lastDismissQuery
	mu.Unlock()
	if gotDismiss != "/v1/push/alert-1?room_id=calm-otter-42" {
		t.Fatalf("dismiss URI = %q", gotDismiss)
	}
}

func TestDefaultSocketAndConfigPaths(t *testing.T) {
	t.Setenv("TUNN_DAEMON_SOCK", "/custom/daemon.sock")
	if got := DefaultSocketPath(); got != "/custom/daemon.sock" {
		t.Fatalf("DefaultSocketPath = %q, want /custom/daemon.sock", got)
	}
	t.Setenv("TUNN_DAEMON_SOCK", "")
	t.Setenv("TUNN_STATE", "/state/dir")
	if got := DefaultSocketPath(); got != filepath.Join("/state/dir", "daemon.sock") {
		t.Fatalf("DefaultSocketPath = %q", got)
	}
	t.Setenv("TUNN_STATE", "")
	t.Setenv("XDG_STATE_HOME", "/xdg/state")
	if got := DefaultSocketPath(); got != filepath.Join("/xdg/state", "tunn.sh", "daemon.sock") {
		t.Fatalf("DefaultSocketPath = %q", got)
	}

	t.Setenv("TUNN_CONFIG", "/cfg/dir")
	if got := ConfigPath("app"); got != filepath.Join("/cfg/dir", "ext", "app.json") {
		t.Fatalf("ConfigPath = %q", got)
	}
	t.Setenv("TUNN_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", "/xdg/cfg")
	if got := ConfigPath("app"); got != filepath.Join("/xdg/cfg", "tunn.sh", "ext", "app.json") {
		t.Fatalf("ConfigPath = %q", got)
	}
	if got := ConfigPath("../bad"); got != "" {
		t.Fatalf("ConfigPath(invalid) = %q, want empty", got)
	}
}

func TestShellStreamLargeDataChunking(t *testing.T) {
	t.Parallel()
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	s1 := NewShellStream(c1, nil)
	s2 := NewShellStream(c2, nil)

	want := bytes.Repeat([]byte("A"), maxDataWriteChunk+1234)
	errCh := make(chan error, 1)
	go func() {
		errCh <- s1.WriteData(want)
	}()

	var got bytes.Buffer
	for got.Len() < len(want) {
		ft, chunk, err := s2.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if ft != FrameData {
			t.Fatalf("frame type = %d, want FrameData", ft)
		}
		got.Write(chunk)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("large data mismatch: got %d bytes, want %d", got.Len(), len(want))
	}
	_ = fmt.Sprintf("verified %d bytes", got.Len())
}

func TestExtProxyPreservesRawPathAndBlocksEncodedInternalPaths(t *testing.T) {
	t.Parallel()
	host, sock, httpClient, shutdown := startUnixTestHost(t, HostOptions{}, nil)
	defer shutdown()

	var reached atomic.Int32
	connected := make(chan struct{}, 1)
	client := NewClient(ClientConfig{
		Name:        "app",
		SocketPath:  sock,
		OnConnected: func() { connected <- struct{}{} },
	})
	client.HandleHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"path":         r.URL.Path,
			"raw_path":     r.URL.RawPath,
			"escaped_path": r.URL.EscapedPath(),
		})
	}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.ConnectOnce(ctx) }()
	<-connected
	waitUntil(t, 2*time.Second, func() bool { return host.HasYamux("app") })

	// Encoded slash (%2F) in a normal route must reach the extension with RawPath intact.
	resp, err := httpClient.Get("http://daemon/ext/app/v1/tabs/a%2Fb/screen")
	if err != nil {
		t.Fatalf("GET encoded tab path: %v", err)
	}
	var got map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ext/app/v1/tabs/a%%2Fb/screen = %d, want 200", resp.StatusCode)
	}
	if got["raw_path"] != "/v1/tabs/a%2Fb/screen" || got["escaped_path"] != "/v1/tabs/a%2Fb/screen" || got["path"] != "/v1/tabs/a/b/screen" {
		t.Fatalf("proxied URL = %+v, want raw_path=/v1/tabs/a%%2Fb/screen", got)
	}

	// Encoded internal hook bypass attempts must be rejected with 404 before reaching the extension.
	beforeBlocked := reached.Load()
	for _, rawTarget := range []string{
		"/ext/app/%2f_shell",
		"/ext/app/%5fshell",
		"/ext/app/a/..%2f_shell",
	} {
		conn, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatalf("dial unix for %s: %v", rawTarget, err)
		}
		_, err = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: daemon\r\nConnection: close\r\n\r\n", rawTarget)
		if err != nil {
			conn.Close()
			t.Fatalf("write raw request %s: %v", rawTarget, err)
		}
		rResp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
		if err != nil {
			conn.Close()
			t.Fatalf("read response %s: %v", rawTarget, err)
		}
		rResp.Body.Close()
		conn.Close()
		if rResp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", rawTarget, rResp.StatusCode)
		}
	}
	if reached.Load() != beforeBlocked {
		t.Fatalf("blocked internal path reached extension handler (%d -> %d)", beforeBlocked, reached.Load())
	}
}

func TestHeldHTTPRegistrationClearsWriteDeadline(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "ext-wd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "d.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	host := NewHost(HostOptions{SSEKeepalive: 25 * time.Millisecond})
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/ext", host.HandleRegister)
	srv := &http.Server{
		Handler:      mux,
		WriteTimeout: 50 * time.Millisecond,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = host.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	req, err := http.NewRequest(http.MethodPost, "http://daemon/v1/ext", strings.NewReader(`{"name":"chat","protocol":1}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/ext: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// Read 3 keepalive comments (3 * 25ms > 50ms WriteTimeout) to prove the
	// handler cleared the server write deadline.
	br := bufio.NewReader(resp.Body)
	keepalives := 0
	for keepalives < 3 {
		line, rerr := br.ReadString('\n')
		if rerr != nil {
			t.Fatalf("held HTTP/SSE stream terminated after %d keepalives (WriteTimeout not cleared?): %v", keepalives, rerr)
		}
		if strings.HasPrefix(line, ": keepalive") {
			keepalives++
		}
	}
}
