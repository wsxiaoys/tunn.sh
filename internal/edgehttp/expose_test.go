package edgehttp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"
	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/expose"
	"tunn.sh/internal/interedge"
	"tunn.sh/internal/metrics"
)

type exposeTestInstaller struct{}

func (exposeTestInstaller) InstallSH(string) string  { return "#!/bin/sh\necho tunn-installer\n" }
func (exposeTestInstaller) InstallPS1(string) string { return "Write-Host tunn-installer\n" }
func (exposeTestInstaller) Download(string, string) (ClientDownload, bool) {
	return ClientDownload{}, false
}

func TestExposeDisabledLeavesControlPlaneIntact(t *testing.T) {
	t.Parallel()

	srv := New(Config{
		ExposeDomain: "",
		Installer:    exposeTestInstaller{},
	})
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "http://demo.expose.example.com/healthz", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "ok\n" {
		t.Fatalf("GET /healthz with expose disabled = (%d, %q), want (200, ok\\n)", rr.Code, rr.Body.String())
	}
}

func TestExposeHostIsolationAndSecurityHygiene(t *testing.T) {
	t.Parallel()

	hostKey := []byte("0123456789abcdef0123456789abcdef")
	reg := expose.New(context.Background(), expose.Options{HostKey: hostKey})
	t.Cleanup(reg.Close)

	m := metrics.New("")

	var lastHost, lastXFH, lastXFP, lastCustom string
	var leakedXTunn []string

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastHost = r.Host
		lastXFH = r.Header.Get("X-Forwarded-Host")
		lastXFP = r.Header.Get("X-Forwarded-Proto")
		lastCustom = r.Header.Get("X-Custom-Header")
		leakedXTunn = nil
		for k := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-tunn-") {
				leakedXTunn = append(leakedXTunn, k)
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "backend:"+r.URL.Path)
	}))
	t.Cleanup(backend.Close)

	rt, err := reg.Register(expose.RegisterParams{
		RoomID:    "room-alpha",
		Name:      "app",
		MemberKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey1",
		Transport: &rewriteBaseTransport{base: backend.URL, rt: backend.Client().Transport},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	wantLabel, err := reg.BuildHostLabel("room-alpha", "app")
	if err != nil {
		t.Fatalf("BuildHostLabel: %v", err)
	}
	if rt.HostLabel != wantLabel {
		t.Fatalf("HostLabel = %q, want %q", rt.HostLabel, wantLabel)
	}
	if strings.Contains(rt.HostLabel, "room-alpha") {
		t.Fatalf("HostLabel %q leaked roomID", rt.HostLabel)
	}

	srv := New(Config{
		ExposeDomain: ".EXPOSE.EXAMPLE.COM.",
		Expose:       reg,
		Installer:    exposeTestInstaller{},
		Metrics:      m,
	})
	h := srv.Handler()

	// 1. Control-plane paths on active expose host must hit backend, never tunn.sh.
	upperHost := strings.ToUpper(rt.HostLabel) + ".EXPOSE.EXAMPLE.COM:443"
	for _, path := range []string{"/v1/pair", "/install.sh", "/healthz", "/generate_204", "/"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+upperHost+path, nil)
		req.Header.Set("X-Tunn-Key", "SHA256:spoofed")
		req.Header.Set("X-Tunn-Name", "spoofed-device")
		req.Header.Set("X-Tunn-Room", "spoofed-room")
		req.Header["x-tunn-extra"] = []string{"sneaky"}
		req.Header.Set("X-Custom-Header", "keep-me")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s on active expose host: status = %d, want 200", path, rr.Code)
		}
		if got, want := rr.Body.String(), "backend:"+path; got != want {
			t.Fatalf("GET %s body = %q, want %q", path, got, want)
		}
		if lastHost != "localhost" {
			t.Fatalf("GET %s backend Host = %q, want localhost", path, lastHost)
		}
		if lastXFH != upperHost {
			t.Fatalf("GET %s X-Forwarded-Host = %q", path, lastXFH)
		}
		if lastXFP != "https" {
			t.Fatalf("GET %s X-Forwarded-Proto = %q, want https", path, lastXFP)
		}
		if lastCustom != "keep-me" {
			t.Fatalf("GET %s X-Custom-Header = %q, want keep-me", path, lastCustom)
		}
		if len(leakedXTunn) != 0 {
			t.Fatalf("GET %s leaked X-Tunn-* headers: %v", path, leakedXTunn)
		}
	}

	// 2. Unknown label, multi-label subdomain, and expose apex return 404 on control-plane paths.
	for _, host := range []string{
		"unknown-room.expose.example.com",
		"a.b.expose.example.com",
		"expose.example.com",
	} {
		for _, path := range []string{"/v1/pair", "/install.sh", "/healthz", "/"} {
			req := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusNotFound {
				t.Fatalf("GET http://%s%s: status = %d, want 404 (body=%q)", host, path, rr.Code, rr.Body.String())
			}
		}
	}

	// 3. Normal tunn.sh host still reaches control-plane endpoints.
	req := httptest.NewRequest(http.MethodGet, "http://tunn.sh/install.sh", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "tunn-installer") {
		t.Fatalf("GET http://tunn.sh/install.sh = (%d, %q), want installer", rr.Code, rr.Body.String())
	}
}

func TestExposePreserveHostAndBasicAuth(t *testing.T) {
	t.Parallel()

	hostKey := []byte("0123456789abcdef0123456789abcdef")
	reg := expose.New(context.Background(), expose.Options{HostKey: hostKey})
	t.Cleanup(reg.Close)

	var gotHost string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)

	rt, err := reg.Register(expose.RegisterParams{
		RoomID:    "room-beta",
		Name:      "web",
		MemberKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey2",
		Transport: &rewriteBaseTransport{base: backend.URL, rt: backend.Client().Transport},
		Config: expose.RouteConfig{
			PreserveHost:  true,
			BasicAuthUser: "dev",
			BasicAuthPass: "secret123",
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	wantHost := rt.HostLabel + ".expose.example.com"

	h := New(Config{ExposeDomain: "expose.example.com", Expose: reg}).Handler()

	// Missing auth -> 401 with realm.
	req := httptest.NewRequest(http.MethodGet, "http://"+wantHost+"/", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", rr.Code)
	}
	if got := rr.Header().Get("WWW-Authenticate"); got != `Basic realm="tunn.sh"` {
		t.Fatalf("WWW-Authenticate = %q, want Basic realm=\"tunn.sh\"", got)
	}

	// Wrong auth -> 401.
	req = httptest.NewRequest(http.MethodGet, "http://"+wantHost+"/", nil)
	req.SetBasicAuth("dev", "wrong")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong auth status = %d, want 401", rr.Code)
	}

	// Wrong username + correct password -> 401 (kills userMatch omission).
	for _, badUser := range []string{"wrong", "bad"} {
		req = httptest.NewRequest(http.MethodGet, "http://"+wantHost+"/", nil)
		req.SetBasicAuth(badUser, "secret123")
		rr = httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("wrong username %q + valid password status = %d, want 401", badUser, rr.Code)
		}
	}

	// Valid auth -> 200 with preserved public Host.
	req = httptest.NewRequest(http.MethodGet, "http://"+wantHost+"/", nil)
	req.SetBasicAuth("dev", "secret123")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "ok" {
		t.Fatalf("valid auth = (%d, %q), want (200, ok)", rr.Code, rr.Body.String())
	}
	if gotHost != wantHost {
		t.Fatalf("backend Host = %q, want %q", gotHost, wantHost)
	}
}

type rewriteBaseTransport struct {
	base string
	rt   http.RoundTripper
}

func (t *rewriteBaseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = strings.TrimPrefix(t.base, "http://")
	return t.rt.RoundTrip(clone)
}

func listenInterEdgeTest(t *testing.T, edgeID string, h interedge.Handler) (*interedge.Listener, string) {
	t.Helper()
	var lastErr error
	for range 8 {
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen loopback: %v", err)
		}
		addr := probe.Addr().String()
		_ = probe.Close()
		ln, err := interedge.Listen(addr, edgeID, h)
		if err == nil {
			return ln, addr
		}
		lastErr = err
	}
	t.Fatalf("interedge.Listen failed after retries: %v", lastErr)
	return nil, ""
}

func TestDialInterEdgeExposeCancelAndTimeoutIsolation(t *testing.T) {
	releaseStall := make(chan struct{})
	cancelOpenSeen := make(chan struct{}, 1)
	var (
		seenMu    sync.Mutex
		seenAddrs = map[string]bool{}
	)

	ln, addr := listenInterEdgeTest(t, "edge-b", func(st *yamux.Stream, _ string) {
		open, err := interedge.ReadOpen(st)
		if err != nil {
			interedge.AbortStream(st)
			return
		}
		seenMu.Lock()
		seenAddrs[st.RemoteAddr().String()] = true
		seenMu.Unlock()
		switch open.Target {
		case "stall-cancel":
			select {
			case cancelOpenSeen <- struct{}{}:
			default:
			}
			<-releaseStall
			interedge.AbortStream(st)
		case "stall-timeout":
			<-releaseStall
			interedge.AbortStream(st)
		default:
			if err := interedge.WriteResult(st, interedge.ResultOK); err != nil {
				interedge.AbortStream(st)
				return
			}
			_, _ = io.Copy(st, st)
			_ = st.Close()
		}
	})
	t.Cleanup(func() {
		ln.CloseSessions()
		_ = ln.Close()
	})

	peers := interedge.NewPool("edge-a")
	t.Cleanup(peers.Close)
	t.Cleanup(func() { close(releaseStall) })

	lease := expose.Lease{
		RoomID: "room-test",
		EdgeID: "edge-b",
	}

	assertEcho := func(t *testing.T, c net.Conn, msg string) {
		t.Helper()
		if _, err := io.WriteString(c, msg); err != nil {
			t.Fatalf("write %q: %v", msg, err)
		}
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(c, buf); err != nil {
			t.Fatalf("read %q: %v", msg, err)
		}
		if string(buf) != msg {
			t.Fatalf("echo = %q, want %q", buf, msg)
		}
	}

	// Establish the dedicated control session first so we can verify expose
	// streams never reuse ControlSession and stay isolated on the striped data pool.
	ctrlBefore, err := peers.ControlSession(context.Background(), addr)
	if err != nil {
		t.Fatalf("peers.ControlSession before: %v", err)
	}
	ctrlLocalAddr := ctrlBefore.LocalAddr().String()

	// Establish a pooled data session with an active concurrent stream that must
	// remain healthy across sibling stream cancellations and timeouts.
	liveConn, err := dialInterEdgeExpose(context.Background(), peers, addr, lease, "ok-route")
	if err != nil {
		t.Fatalf("initial dialInterEdgeExpose: %v", err)
	}
	t.Cleanup(func() { _ = liveConn.Close() })
	assertEcho(t, liveConn, "before\n")

	dataBefore := make(map[*interedge.Session]bool, interedge.DefaultDataStripes)
	for i := 0; i < interedge.DefaultDataStripes; i++ {
		s, err := peers.DataSession(context.Background(), addr)
		if err != nil {
			t.Fatalf("peers.DataSession before[%d]: %v", i, err)
		}
		if s == ctrlBefore {
			t.Fatalf("data stripe %d unexpectedly aliased ControlSession", i)
		}
		dataBefore[s] = true
	}
	if len(dataBefore) != interedge.DefaultDataStripes {
		t.Fatalf("distinct data stripes = %d, want %d", len(dataBefore), interedge.DefaultDataStripes)
	}

	assertSessionPreserved := func(t *testing.T, stage string) {
		t.Helper()
		if ctrlBefore.IsClosed() {
			t.Fatalf("%s: control inter-edge session was closed", stage)
		}
		for s := range dataBefore {
			if s.IsClosed() {
				t.Fatalf("%s: pooled inter-edge data session was closed", stage)
			}
		}
		for i := 0; i < interedge.DefaultDataStripes; i++ {
			sessAfter, err := peers.DataSession(context.Background(), addr)
			if err != nil {
				t.Fatalf("%s: peers.DataSession after[%d]: %v", stage, i, err)
			}
			if !dataBefore[sessAfter] {
				t.Fatalf("%s: pooled inter-edge data session was replaced", stage)
			}
		}
		seenMu.Lock()
		usedCtrl := seenAddrs[ctrlLocalAddr]
		seenMu.Unlock()
		if usedCtrl {
			t.Fatalf("%s: expose stream routed over dedicated ControlSession (%s)", stage, ctrlLocalAddr)
		}
		assertEcho(t, liveConn, stage+"\n")

		fresh, err := dialInterEdgeExpose(context.Background(), peers, addr, lease, "ok-route")
		if err != nil {
			t.Fatalf("%s: subsequent dialInterEdgeExpose failed: %v", stage, err)
		}
		assertEcho(t, fresh, "fresh\n")
		_ = fresh.Close()
	}

	// 1. Cancellation while blocked in ReadResult (full interedge.OpenTimeout)
	// must return promptly with context.Canceled without closing the session.
	t.Run("cancel", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			c, err := dialInterEdgeExpose(cancelCtx, peers, addr, lease, "stall-cancel")
			if c != nil {
				_ = c.Close()
			}
			errCh <- err
		}()

		select {
		case <-cancelOpenSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for peer to receive Open")
		}

		canceledAt := time.Now()
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("dialInterEdgeExpose after cancel err = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(canceledAt); elapsed > time.Second {
				t.Fatalf("dialInterEdgeExpose cancel took %v, want << interedge.OpenTimeout (%v)", elapsed, interedge.OpenTimeout)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("dialInterEdgeExpose hung after cancel (yamux Read not unblocked; OpenTimeout=%v)", interedge.OpenTimeout)
		}

		assertSessionPreserved(t, "after-cancel")
	})

	// 2. Context timeout and stream-level OpenTimeout during ReadResult must
	// fail only that stream without closing the pooled *interedge.Session.
	t.Run("timeout", func(t *testing.T) {
		// 2a. Caller context deadline expires while waiting in ReadResult.
		ctxTimeout, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		start := time.Now()
		if c, err := dialInterEdgeExpose(ctxTimeout, peers, addr, lease, "stall-timeout"); err == nil {
			_ = c.Close()
			t.Fatal("stalled dial with ctx timeout unexpectedly succeeded")
		} else if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ctx timeout err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("ctx timeout took %v, want ~80ms", elapsed)
		}
		assertSessionPreserved(t, "after-ctx-timeout")

		// 2b. Stream deadline (exposeInterEdgeOpenTimeout) expires with a
		// non-deadline context, exercising the stream timeout no-retry guard.
		oldTimeout := exposeInterEdgeOpenTimeout
		exposeInterEdgeOpenTimeout = 80 * time.Millisecond
		defer func() { exposeInterEdgeOpenTimeout = oldTimeout }()

		start = time.Now()
		if c, err := dialInterEdgeExpose(context.Background(), peers, addr, lease, "stall-timeout"); err == nil {
			_ = c.Close()
			t.Fatal("stalled dial with stream deadline unexpectedly succeeded")
		} else if !errors.Is(err, yamux.ErrTimeout) {
			var ne net.Error
			if !errors.As(err, &ne) || !ne.Timeout() {
				t.Fatalf("stream timeout err = %v, want timeout error", err)
			}
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("stream timeout took %v, want ~80ms", elapsed)
		}
		assertSessionPreserved(t, "after-stream-timeout")
	})
}

func TestInterEdgeExposeWebSocketBackendClosesFirstNoLeak(t *testing.T) {
	hostKey := []byte("0123456789abcdef0123456789abcdef")
	regB := expose.New(context.Background(), expose.Options{HostKey: hostKey})
	t.Cleanup(regB.Close)

	idleRelease := make(chan struct{})
	t.Cleanup(func() { close(idleRelease) })
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nhello-from-backend\n")
		_ = rw.Flush()
		if r.URL.Path == "/idle" {
			_, _ = io.Copy(io.Discard, rw)
		}
	}))
	t.Cleanup(backend.Close)

	rt, err := regB.Register(expose.RegisterParams{
		RoomID:    "room-ws",
		Name:      "wsapp",
		MemberKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestWSKey",
		Transport: &rewriteBaseTransport{base: backend.URL, rt: backend.Client().Transport},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	edgeCtx, edgeCancel := context.WithCancel(context.Background())
	t.Cleanup(edgeCancel)

	lnB, addrB := listenInterEdgeTest(t, "edge-b", func(st *yamux.Stream, _ string) {
		open, err := interedge.ReadOpen(st)
		if err != nil {
			interedge.AbortStream(st)
			return
		}
		ServeInterEdgeExpose(edgeCtx, st, open.Target, regB, metrics.New(""), nil)
	})
	t.Cleanup(func() {
		lnB.CloseSessions()
		_ = lnB.Close()
	})

	peersA := interedge.NewPool("edge-a")
	t.Cleanup(peersA.Close)

	// Warm up every pooled data stripe so baseline goroutines include all yamux sessions.
	for i := 0; i < interedge.DefaultDataStripes; i++ {
		c, err := dialInterEdgeExpose(context.Background(), peersA, addrB, expose.Lease{RoomID: "room-ws", EdgeID: "edge-b"}, rt.HostLabel)
		if err != nil {
			t.Fatalf("warmup stripe %d: %v", i, err)
		}
		_ = c.Close()
	}
	time.Sleep(80 * time.Millisecond)
	runtime.GC()
	baseG := runtime.NumGoroutine()

	upgradeOverInterEdge := func(path string) (net.Conn, *bufio.Reader) {
		t.Helper()
		c, err := dialInterEdgeExpose(context.Background(), peersA, addrB, expose.Lease{RoomID: "room-ws", EdgeID: "edge-b"}, rt.HostLabel)
		if err != nil {
			t.Fatalf("dialInterEdgeExpose(%s): %v", path, err)
		}
		req := "GET " + path + " HTTP/1.1\r\nHost: " + rt.HostLabel + ".expose.example.com\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"
		if _, err := io.WriteString(c, req); err != nil {
			t.Fatalf("write upgrade(%s): %v", path, err)
		}
		br := bufio.NewReader(c)
		statusLine, err := br.ReadString('\n')
		if err != nil || !strings.Contains(statusLine, "101") {
			t.Fatalf("upgrade(%s) status = (%q, %v)", path, statusLine, err)
		}
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("upgrade(%s) header: %v", path, err)
			}
			if line == "\r\n" {
				break
			}
		}
		msg, err := br.ReadString('\n')
		if err != nil || msg != "hello-from-backend\n" {
			t.Fatalf("upgrade(%s) msg = (%q, %v)", path, msg, err)
		}
		return c, br
	}

	// 1. Backend closes first while client keeps its half-open stream around:
	// edge-b copyToBackend goroutines must exit immediately without leaking.
	var clientConns []net.Conn
	defer func() {
		for _, c := range clientConns {
			_ = c.Close()
		}
	}()
	for i := 0; i < 10; i++ {
		c, br := upgradeOverInterEdge("/close-first")
		clientConns = append(clientConns, c)
		buf := make([]byte, 1)
		if _, err := br.Read(buf); err != io.EOF {
			t.Fatalf("iter %d expected EOF after backend close, got %v", i, err)
		}
	}

	assertNoLeak := func(stage string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		var afterG int
		for time.Now().Before(deadline) {
			runtime.GC()
			afterG = runtime.NumGoroutine()
			if afterG <= baseG+3 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		buf := make([]byte, 1<<20)
		stacks := string(buf[:runtime.Stack(buf, true)])
		if strings.Contains(stacks, "copyToBackend") || strings.Contains(stacks, "copyFromBackend") {
			t.Fatalf("%s: leaked reverse-proxy WebSocket copier goroutine (before=%d after=%d)", stage, baseG, afterG)
		}
		if afterG > baseG+3 {
			t.Fatalf("%s: goroutine count did not return to baseline: before=%d after=%d (+%d)", stage, baseG, afterG, afterG-baseG)
		}
	}
	assertNoLeak("backend-closes-first")

	// 2. Context cancellation while an idle hijacked WebSocket is open must still
	// fire (not disarmed by http.StateHijacked) and tear down cleanly with 0 leaks.
	idleConn, idleBR := upgradeOverInterEdge("/idle")
	clientConns = append(clientConns, idleConn)
	edgeCancel()
	_ = idleConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := idleBR.Read(make([]byte, 1)); err == nil {
		t.Fatal("idle WebSocket stayed open after edge ctx cancel")
	}
	assertNoLeak("ctx-cancel-while-hijacked")
}

type stallEdgeWriteConn struct {
	net.Conn
	mu      sync.Mutex
	block   bool
	release chan struct{}
}

func (c *stallEdgeWriteConn) startStalling() {
	c.mu.Lock()
	c.block = true
	c.mu.Unlock()
}

func (c *stallEdgeWriteConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	block := c.block
	c.mu.Unlock()
	if block {
		<-c.release
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(b)
}

// TestAbortInterEdgeStreamWakesReadWhenWriteStalled verifies that
// interedge.AbortStream expires deadlines before calling Close so a stalled
// yamux sendClose (hashicorp/yamux#192) cannot delay waking a blocked Read.
func TestAbortInterEdgeStreamWakesReadWhenWriteStalled(t *testing.T) {
	t.Parallel()
	c1, c2 := net.Pipe()
	release := make(chan struct{})
	var relOnce sync.Once
	unblock := func() { relOnce.Do(func() { close(release) }) }

	stalled := &stallEdgeWriteConn{Conn: c1, release: release}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = false
	cliSess, err := yamux.Client(stalled, cfg)
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	srvSess, err := yamux.Server(c2, cfg)
	if err != nil {
		t.Fatalf("yamux.Server: %v", err)
	}
	defer func() {
		unblock()
		_ = srvSess.Close()
		_ = cliSess.Close()
	}()

	accepted := make(chan *yamux.Stream, 1)
	go func() {
		st, err := srvSess.AcceptStream()
		if err == nil {
			accepted <- st
		}
	}()
	st, err := cliSess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	far := <-accepted
	defer far.Close()

	stalled.startStalling()

	readDone := make(chan error, 1)
	readStarted := make(chan struct{})
	go func() {
		close(readStarted)
		_, rerr := st.Read(make([]byte, 16))
		readDone <- rerr
	}()
	<-readStarted

	go interedge.AbortStream(st)

	select {
	case rerr := <-readDone:
		if !errors.Is(rerr, yamux.ErrTimeout) {
			t.Fatalf("Read after interedge.AbortStream = %v, want yamux.ErrTimeout", rerr)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("interedge.AbortStream did not wake blocked Read while transport write was stalled")
	}
}

type failingRedisHook struct {
	calls atomic.Int64
}

func (h *failingRedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *failingRedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.calls.Add(1)
		return errors.New("injected redis lookup failure")
	}
}
func (h *failingRedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func exposeRequestMetricTotal(t *testing.T, m *metrics.Metrics) float64 {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather metrics: %v", err)
	}
	var total float64
	for _, mf := range mfs {
		if mf.GetName() != "tunn_expose_requests_total" {
			continue
		}
		for _, metric := range mf.GetMetric() {
			total += metric.GetCounter().GetValue()
		}
	}
	return total
}

func TestExposeEmptyLabelRejectedBeforeLookup(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	spy := &failingRedisHook{}
	rdb.AddHook(spy)

	reg := expose.New(context.Background(), expose.Options{
		HostKey:       []byte("0123456789abcdef0123456789abcdef"),
		Redis:         rdb,
		SweepInterval: -1,
	})
	t.Cleanup(reg.Close)

	m := metrics.New("")
	h := New(Config{
		ExposeDomain: "expose.example.com",
		Expose:       reg,
		Metrics:      m,
	}).Handler()

	// Empty label (".expose.example.com") must be rejected at edgehttp.go before
	// serveExpose / LookupContext is ever reached: 404, 0 expose metrics, 0 Redis calls.
	for _, host := range []string{".expose.example.com", "a.b.expose.example.com", "expose.example.com"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("GET http://%s/: status = %d, want 404", host, rr.Code)
		}
	}
	if got := spy.calls.Load(); got != 0 {
		t.Fatalf("expose Redis lookup called %d times for empty/invalid host labels, want 0", got)
	}
	if got := exposeRequestMetricTotal(t, m); got != 0 {
		t.Fatalf("tunn_expose_requests_total = %v for empty/invalid host labels, want 0 (serveExpose must not run)", got)
	}

	// Control check: a syntactically valid unknown label DOES enter serveExpose
	// and hits the failing Redis store (503 + metric incremented + spy > 0).
	req := httptest.NewRequest(http.MethodGet, "http://app-12345678.expose.example.com/", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("valid unknown label with failing Redis: status = %d, want 503", rr.Code)
	}
	if got := spy.calls.Load(); got == 0 {
		t.Fatal("control check: expected spy Redis lookup to be called for valid label")
	}
	if got := exposeRequestMetricTotal(t, m); got != 1 {
		t.Fatalf("control check: tunn_expose_requests_total = %v, want 1", got)
	}
}

func TestExposeHandlerStripsXTunnHeaders(t *testing.T) {
	t.Parallel()

	reg := expose.New(context.Background(), expose.Options{
		HostKey: []byte("0123456789abcdef0123456789abcdef"),
	})
	t.Cleanup(reg.Close)

	var (
		seenCustom  string
		leakedXTunn []string
	)
	rt, err := reg.Register(expose.RegisterParams{
		RoomID:    "room-handler",
		Name:      "direct",
		MemberKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKeyHandler",
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenCustom = r.Header.Get("X-Safe-Header")
			for k := range r.Header {
				if strings.HasPrefix(strings.ToLower(k), "x-tunn-") {
					leakedXTunn = append(leakedXTunn, k)
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "handler-ok")
		}),
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	h := New(Config{
		ExposeDomain: "expose.example.com",
		Expose:       reg,
	}).Handler()

	req := httptest.NewRequest(http.MethodGet, "http://"+rt.HostLabel+".expose.example.com/check", nil)
	req.Header.Set("X-Tunn-Key", "SHA256:spoofed")
	req.Header.Set("X-Tunn-Name", "spoofed-device")
	req.Header.Set("X-Tunn-Room", "spoofed-room")
	req.Header["x-tunn-extra"] = []string{"sneaky"}
	req.Header.Set("X-Safe-Header", "allowed")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK || rr.Body.String() != "handler-ok" {
		t.Fatalf("response = (%d, %q), want (200, handler-ok)", rr.Code, rr.Body.String())
	}
	if seenCustom != "allowed" {
		t.Fatalf("X-Safe-Header = %q, want allowed", seenCustom)
	}
	if len(leakedXTunn) != 0 {
		t.Fatalf("rt.Handler saw spoofed X-Tunn-* headers: %v", leakedXTunn)
	}
}

func TestExposeReverseProxyStripsXTunnTrailers(t *testing.T) {
	t.Parallel()

	reg := expose.New(context.Background(), expose.Options{
		HostKey: []byte("0123456789abcdef0123456789abcdef"),
	})
	t.Cleanup(reg.Close)

	type observed struct {
		body            string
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
			leakedTrailers:  leaked,
			safeTrailerSeen: safeOK,
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(backend.Close)

	rt, err := reg.Register(expose.RegisterParams{
		RoomID:    "room-trailer",
		Name:      "chunked",
		MemberKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKeyTrailer",
		Transport: &rewriteBaseTransport{base: backend.URL, rt: backend.Client().Transport},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	front := httptest.NewServer(New(Config{
		ExposeDomain: "expose.example.com",
		Expose:       reg,
	}).Handler())
	t.Cleanup(front.Close)

	// Send a real HTTP/1.1 chunked request with spoofed X-Tunn-* trailers and one benign trailer.
	conn, err := net.DialTimeout("tcp", front.Listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial front: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	rawReq := "POST /upload HTTP/1.1\r\n" +
		"Host: " + rt.HostLabel + ".expose.example.com\r\n" +
		"Transfer-Encoding: chunked\r\n" +
		"Trailer: X-Tunn-Key, X-Tunn-Room, X-Safe-Trailer\r\n" +
		"Connection: close\r\n" +
		"\r\n" +
		"5\r\nhello\r\n" +
		"0\r\n" +
		"X-Tunn-Key: SHA256:spoofed-trailer\r\n" +
		"X-Tunn-Room: spoofed-room\r\n" +
		"X-Safe-Trailer: benign-value\r\n" +
		"\r\n"
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write raw chunked request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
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

func TestServeRemoteExposeStripsXTunnHeaders(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	type peerObs struct {
		custom      string
		leakedXTunn []string
	}
	obsCh := make(chan peerObs, 1)

	// Remote edge listener inspects the raw forwarded HTTP request directly
	// (without passing through serveLocalExpose) so this test specifically guards
	// serveRemoteExpose header stripping before crossing the inter-edge link.
	lnB, addrB := listenInterEdgeTest(t, "edge-b", func(st *yamux.Stream, _ string) {
		defer interedge.AbortStream(st)
		if _, err := interedge.ReadOpen(st); err != nil {
			return
		}
		if err := interedge.WriteResult(st, interedge.ResultOK); err != nil {
			return
		}
		req, err := http.ReadRequest(bufio.NewReader(st))
		if err != nil {
			return
		}
		var leaked []string
		for k := range req.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-tunn-") {
				leaked = append(leaked, k)
			}
		}
		obsCh <- peerObs{
			custom:      req.Header.Get("X-Safe-Header"),
			leakedXTunn: leaked,
		}
		_, _ = io.WriteString(st, "HTTP/1.1 200 OK\r\nContent-Length: 9\r\nConnection: close\r\n\r\nremote-ok")
	})
	t.Cleanup(func() {
		lnB.CloseSessions()
		_ = lnB.Close()
	})

	const label = "web-12345678"
	leaseBytes, err := json.Marshal(expose.Lease{
		EdgeID:    "edge-b",
		EdgeAddr:  addrB,
		RoomID:    "room-remote",
		MemberKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKeyRemote",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mr.Set(expose.RedisLeaseKey(label), string(leaseBytes)); err != nil {
		t.Fatal(err)
	}

	regA := expose.New(context.Background(), expose.Options{
		HostKey:       []byte("0123456789abcdef0123456789abcdef"),
		Redis:         rdb,
		EdgeID:        "edge-a",
		EdgeAddr:      "127.0.0.1:1",
		SweepInterval: -1,
	})
	t.Cleanup(regA.Close)

	peersA := interedge.NewPool("edge-a")
	t.Cleanup(peersA.Close)

	h := New(Config{
		ExposeDomain: "expose.example.com",
		Expose:       regA,
		Peers:        peersA,
	}).Handler()

	req := httptest.NewRequest(http.MethodGet, "http://"+label+".expose.example.com/hello", nil)
	req.Header.Set("X-Tunn-Key", "SHA256:spoofed")
	req.Header.Set("X-Tunn-Name", "spoofed-name")
	req.Header.Set("X-Tunn-Room", "spoofed-room")
	req.Header["x-tunn-extra"] = []string{"sneaky"}
	req.Header.Set("X-Safe-Header", "keep-me")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK || rr.Body.String() != "remote-ok" {
		t.Fatalf("remote expose response = (%d, %q), want (200, remote-ok)", rr.Code, rr.Body.String())
	}
	select {
	case obs := <-obsCh:
		if obs.custom != "keep-me" {
			t.Fatalf("peer X-Safe-Header = %q, want keep-me", obs.custom)
		}
		if len(obs.leakedXTunn) != 0 {
			t.Fatalf("serveRemoteExpose leaked X-Tunn-* headers to peer edge: %v", obs.leakedXTunn)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for peer edge observation")
	}
}

func TestDialInterEdgeExposeRejectsPeerEdgeIDMismatch(t *testing.T) {
	t.Parallel()

	ln, addr := listenInterEdgeTest(t, "edge-wrong", func(st *yamux.Stream, _ string) {
		defer interedge.AbortStream(st)
		if _, err := interedge.ReadOpen(st); err != nil {
			return
		}
		_ = interedge.WriteResult(st, interedge.ResultOK)
	})
	t.Cleanup(func() {
		ln.CloseSessions()
		_ = ln.Close()
	})

	peers := interedge.NewPool("edge-a")
	t.Cleanup(peers.Close)

	conn, err := dialInterEdgeExpose(context.Background(), peers, addr, expose.Lease{
		RoomID: "room-test",
		EdgeID: "edge-expected",
	}, "web-12345678")
	if err == nil {
		_ = conn.Close()
		t.Fatal("dialInterEdgeExpose succeeded despite peer EdgeID mismatch, want error")
	}
	if !strings.Contains(err.Error(), "peer mismatch") {
		t.Fatalf("dialInterEdgeExpose err = %v, want peer mismatch error", err)
	}
}

func TestDialInterEdgeExposeRejectsNonOKResult(t *testing.T) {
	t.Parallel()

	for _, resCode := range []string{interedge.ResultDenied, interedge.ResultUnavailable, interedge.ResultUnsupported} {
		t.Run(resCode, func(t *testing.T) {
			t.Parallel()
			ln, addr := listenInterEdgeTest(t, "edge-b", func(st *yamux.Stream, _ string) {
				defer interedge.AbortStream(st)
				if _, err := interedge.ReadOpen(st); err != nil {
					return
				}
				_ = interedge.WriteResult(st, resCode)
			})
			t.Cleanup(func() {
				ln.CloseSessions()
				_ = ln.Close()
			})

			peers := interedge.NewPool("edge-a")
			t.Cleanup(peers.Close)

			conn, err := dialInterEdgeExpose(context.Background(), peers, addr, expose.Lease{
				RoomID: "room-test",
				EdgeID: "edge-b",
			}, "web-12345678")
			if err == nil {
				_ = conn.Close()
				t.Fatalf("dialInterEdgeExpose succeeded on peer result %q, want error", resCode)
			}
			if errors.Is(err, errExposeRemoteNotFound) {
				t.Fatalf("dialInterEdgeExpose(%q) err = %v, must not map to errExposeRemoteNotFound", resCode, err)
			}
			if !strings.Contains(err.Error(), "rejected") {
				t.Fatalf("dialInterEdgeExpose(%q) err = %v, want rejected error", resCode, err)
			}
		})
	}
}
