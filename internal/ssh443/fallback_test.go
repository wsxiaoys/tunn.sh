package ssh443

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/store"
)

func TestSSH443ModePrefs(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("TUNN_DATA", dataDir)
	t.Setenv("XDG_DATA_HOME", "")

	// Missing prefs.json + env unset -> "auto".
	t.Setenv(SSH443Env, "")
	if got := SSH443Mode(); got != "auto" {
		t.Fatalf("missing prefs, env unset = %q, want auto", got)
	}

	// prefs.json ssh_443: false + env unset -> "auto".
	if err := prefs.Save(dataDir, prefs.Default()); err != nil {
		t.Fatal(err)
	}
	if got := SSH443Mode(); got != "auto" {
		t.Fatalf("ssh_443=false, env unset = %q, want auto", got)
	}

	// prefs.json ssh_443: true + env unset -> "always".
	p := prefs.Default()
	p.SSH443 = true
	if err := prefs.Save(dataDir, p); err != nil {
		t.Fatal(err)
	}
	if got := SSH443Mode(); got != "always" {
		t.Fatalf("ssh_443=true, env unset = %q, want always", got)
	}

	// TUNN_SSH_443=off overrides prefs.json ssh_443: true -> "off".
	t.Setenv(SSH443Env, "off")
	if got := SSH443Mode(); got != "off" {
		t.Fatalf("ssh_443=true, env=off = %q, want off", got)
	}

	// TUNN_SSH_443=auto overrides prefs.json ssh_443: true -> "auto".
	t.Setenv(SSH443Env, "auto")
	if got := SSH443Mode(); got != "auto" {
		t.Fatalf("ssh_443=true, env=auto = %q, want auto", got)
	}
}

func TestParseSSH443Mode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw      string
		wantMode string
		wantOK   bool
	}{
		{"off", "off", true},
		{"OFF", "off", true},
		{" 0 ", "off", true},
		{"false", "off", true},
		{"no", "off", true},
		{"never", "off", true},
		{"always", "always", true},
		{" ALWAYS ", "always", true},
		{"on", "always", true},
		{"1", "always", true},
		{"true", "always", true},
		{"yes", "always", true},
		{"force", "always", true},
		{"auto", "auto", true},
		{" Auto ", "auto", true},
		{"", "", false},
		{"   ", "", false},
		{"garbage", "", false},
		{"2", "", false},
	} {
		mode, ok := ParseSSH443Mode(tc.raw)
		if mode != tc.wantMode || ok != tc.wantOK {
			t.Errorf("ParseSSH443Mode(%q) = (%q, %v), want (%q, %v)", tc.raw, mode, ok, tc.wantMode, tc.wantOK)
		}
	}
}

func TestSplitRelayIPv6(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, wantHost, wantPort string
	}{
		{"tunn.sh", "tunn.sh", ""},
		{"tunn.sh:22", "tunn.sh", "22"},
		{"2001:db8::1", "2001:db8::1", ""},
		{"[2001:db8::1]", "2001:db8::1", ""},
		{"[2001:db8::1]:2222", "2001:db8::1", "2222"},
		{"::1", "::1", ""},
		{"", "", ""},
	} {
		h, p := SplitRelay(tc.in)
		if h != tc.wantHost || p != tc.wantPort {
			t.Errorf("SplitRelay(%q) = (%q, %q), want (%q, %q)", tc.in, h, p, tc.wantHost, tc.wantPort)
		}
	}
}

func TestProxyCommandAutoForOS(t *testing.T) {
	t.Parallel()
	unixGot := proxyCommandWithRelayFor("linux", "/opt/my dir/tunn", "%h", "%p", "", "", "wss://tunn.sh:443", []string{"/home/u/my key/id_ed25519"})
	unixWant := `'/opt/my dir/tunn' _ssh443 --tcp-host %h --tcp-port %p -i '/home/u/my key/id_ed25519' wss://tunn.sh:443`
	if unixGot != unixWant {
		t.Errorf("linux proxyCommandWithRelayFor =\n%s\nwant\n%s", unixGot, unixWant)
	}

	winGot := proxyCommandWithRelayFor("windows", `C:\Users\dev user\.cache\tunn.sh\tunn.exe`, "%h", "%p", "", "", "wss://tunn.sh:443", []string{`C:\Users\dev user\.ssh\id_ed25519`})
	winWant := `"C:/Users/dev user/.cache/tunn.sh/tunn.exe" _ssh443 --tcp-host "%h" --tcp-port "%p" -i "C:/Users/dev user/.ssh/id_ed25519" wss://tunn.sh:443`
	if winGot != winWant {
		t.Errorf("windows proxyCommandWithRelayFor =\n%s\nwant\n%s", winGot, winWant)
	}
}

// TestDialAutoWithOptionsBlackhole22Reaches443Promptly verifies that when
// :22 silently blackholes (blocks until ctx.Done), DialAutoWithOptions
// races :443 after the 250ms head start, connects within ~500ms, cancels :22,
// and reports usedWS=true.
func TestDialAutoWithOptionsBlackhole22Reaches443Promptly(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := writeTestKey(t, priv, nil)
	sg, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{Identities: []string{keyPath}})
	if err != nil || len(sg) == 0 {
		t.Fatalf("ResolveCallerSigners: %v", err)
	}
	defer cleanup()

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	if _, err := st.CreateRoom(store.KeyString(sg[0].PublicKey())); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(edgehttp.New(edgehttp.Config{
		Mesh: m,
		HandleSSH: func(c net.Conn) {
			defer c.Close()
			_, _ = c.Write([]byte("SSH-2.0-via443\r\n"))
		},
	}).Handler())
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	tcpCancelled := make(chan struct{}, 1)
	origDialTCP := dialTCPAuto
	dialTCPAuto = func(ctx context.Context, _ string) (net.Conn, error) {
		<-ctx.Done()
		select {
		case tcpCancelled <- struct{}{}:
		default:
		}
		return nil, ctx.Err()
	}
	t.Cleanup(func() { dialTCPAuto = origDialTCP })

	start := time.Now()
	conn, usedWS, err := DialAutoWithOptions(context.Background(), "203.0.113.1:22", wsURL, DialOptions{Identities: []string{keyPath}})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DialAutoWithOptions: %v", err)
	}
	defer conn.Close()
	if !usedWS {
		t.Fatal("usedWS = false, want true when :22 blackholes")
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("blackholed :22 -> :443 fallback took %v, want prompt Happy Eyeballs fallback (<3s, well under handshakeTimeout)", elapsed)
	}

	buf := make([]byte, 32)
	n, err := conn.Read(buf)
	if err != nil || string(buf[:n]) != "SSH-2.0-via443\r\n" {
		t.Fatalf("banner = %q (%v), want SSH-2.0-via443", buf[:n], err)
	}

	select {
	case <-tcpCancelled:
	case <-time.After(time.Second):
		t.Fatal("losing :22 dial context was not cancelled promptly")
	}
}

// TestDialAutoWithOptionsPrefers22WhenPrompt verifies that when direct TCP
// :22 connects promptly, :22 wins and :443 WebSocket is never dialed.
func TestDialAutoWithOptionsPrefers22WhenPrompt(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("SSH-2.0-via22\r\n"))
	}()

	var wsHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	conn, usedWS, err := DialAutoWithOptions(context.Background(), ln.Addr().String(), wsURL, DialOptions{})
	if err != nil {
		t.Fatalf("DialAutoWithOptions: %v", err)
	}
	defer conn.Close()
	if usedWS {
		t.Fatal("usedWS = true, want false when :22 responds promptly")
	}
	if wsHits.Load() != 0 {
		t.Fatalf("wsHits = %d, want 0", wsHits.Load())
	}
	buf := make([]byte, 32)
	n, err := conn.Read(buf)
	if err != nil || string(buf[:n]) != "SSH-2.0-via22\r\n" {
		t.Fatalf("banner = %q (%v), want SSH-2.0-via22", buf[:n], err)
	}
}

// TestProxyAutoWithOptionsSplicesOver443Fallback verifies that
// ProxyAutoWithOptions falls back promptly to :443 when :22 is blackholed and
// splices the SSH byte stream through stdin/stdout.
func TestProxyAutoWithOptionsSplicesOver443Fallback(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := writeTestKey(t, priv, nil)
	sg, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{Identities: []string{keyPath}})
	if err != nil || len(sg) == 0 {
		t.Fatalf("ResolveCallerSigners: %v", err)
	}
	defer cleanup()

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := mesh.New(st)
	if _, err := st.CreateRoom(store.KeyString(sg[0].PublicKey())); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(edgehttp.New(edgehttp.Config{
		Mesh: m,
		HandleSSH: func(c net.Conn) {
			defer c.Close()
			_, _ = c.Write([]byte("SSH-2.0-spliced\r\n"))
		},
	}).Handler())
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	tcpCancelled := make(chan struct{}, 1)
	origDialTCP := dialTCPAuto
	dialTCPAuto = func(ctx context.Context, _ string) (net.Conn, error) {
		<-ctx.Done()
		select {
		case tcpCancelled <- struct{}{}:
		default:
		}
		return nil, ctx.Err()
	}
	t.Cleanup(func() { dialTCPAuto = origDialTCP })

	pr, pw := io.Pipe()
	defer pw.Close()
	var stdout bytes.Buffer
	start := time.Now()
	if err := ProxyAutoWithOptions(context.Background(), "203.0.113.1:22", wsURL, DialOptions{Identities: []string{keyPath}}, pr, &stdout); err != nil {
		t.Fatalf("ProxyAutoWithOptions: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Fatalf("ProxyAutoWithOptions blackhole fallback took %v, want <3s (well under handshakeTimeout)", elapsed)
	}
	select {
	case <-tcpCancelled:
	case <-time.After(time.Second):
		t.Fatal("losing :22 dial context was not cancelled promptly")
	}
	if got := stdout.String(); got != "SSH-2.0-spliced\r\n" {
		t.Fatalf("stdout = %q, want SSH-2.0-spliced", got)
	}
}

func startTest443BannerRelay(t *testing.T, banner string) (wsURL, keyPath string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyPath = writeTestKey(t, priv, nil)
	sg, cleanup, err := ResolveCallerSigners(context.Background(), CallerSignerOptions{Identities: []string{keyPath}})
	if err != nil || len(sg) == 0 {
		t.Fatalf("ResolveCallerSigners: %v", err)
	}
	defer cleanup()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRoom(store.KeyString(sg[0].PublicKey())); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(edgehttp.New(edgehttp.Config{
		Mesh: mesh.New(st),
		HandleSSH: func(c net.Conn) {
			defer c.Close()
			_, _ = io.WriteString(c, banner)
		},
	}).Handler())
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), keyPath
}

// TestDialAutoWithOptionsMiddlebox22Fallback verifies that L7 middleboxes that
// complete TCP SYN-ACK on :22 and then silently blackhole, emit an HTTP
// captive-portal redirect, immediately RST/close, or send a short non-SSH
// prefix all cleanly fall back to :443 WSS.
func TestDialAutoWithOptionsMiddlebox22Fallback(t *testing.T) {
	wsURL, keyPath := startTest443BannerRelay(t, "SSH-2.0-via443-middlebox\r\n")

	cases := []struct {
		name     string
		handle22 func(c net.Conn, release <-chan struct{})
		maxDur   time.Duration
	}{
		{
			name: "silent_l7_blackhole",
			handle22: func(c net.Conn, release <-chan struct{}) {
				defer c.Close()
				<-release
			},
			maxDur: 1500 * time.Millisecond,
		},
		{
			name: "http_captive_portal",
			handle22: func(c net.Conn, _ <-chan struct{}) {
				defer c.Close()
				_, _ = io.WriteString(c, "HTTP/1.1 302 Found\r\nLocation: http://portal.local/\r\n\r\n")
			},
			maxDur: 600 * time.Millisecond,
		},
		{
			name: "immediate_rst_or_close",
			handle22: func(c net.Conn, _ <-chan struct{}) {
				if tc, ok := c.(*net.TCPConn); ok {
					_ = tc.SetLinger(0)
				}
				_ = c.Close()
			},
			maxDur: 600 * time.Millisecond,
		},
		{
			name: "short_non_ssh_then_eof",
			handle22: func(c net.Conn, _ <-chan struct{}) {
				defer c.Close()
				_, _ = io.WriteString(c, "HI")
			},
			maxDur: 600 * time.Millisecond,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			release := make(chan struct{})
			defer close(release)
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					go tc.handle22(c, release)
				}
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			start := time.Now()
			conn, usedWS, err := DialAutoWithOptions(ctx, ln.Addr().String(), wsURL, DialOptions{
				Identities: []string{keyPath},
			})
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("DialAutoWithOptions(%s): %v", tc.name, err)
			}
			defer conn.Close()
			if !usedWS {
				t.Fatalf("%s: usedWS = false, want true", tc.name)
			}
			if elapsed > tc.maxDur {
				t.Fatalf("%s: fallback took %v, want <= %v", tc.name, elapsed, tc.maxDur)
			}
			got, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if string(got) != "SSH-2.0-via443-middlebox\r\n" {
				t.Fatalf("banner = %q, want SSH-2.0-via443-middlebox", got)
			}
		})
	}
}

// TestDialAutoWithOptionsHealthyHighRTT22Wins verifies that a healthy high-RTT
// :22 SSH server delivering its banner after 320ms (past SSH443AutoHeadStart)
// is not falsely preempted by :443 and delivers the exact intact SSH-2.0-...
// stream via prependConn.
func TestDialAutoWithOptionsHealthyHighRTT22Wins(t *testing.T) {
	wsURL, keyPath := startTest443BannerRelay(t, "SSH-2.0-via443-should-lose\r\n")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var accepted atomic.Int32
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		accepted.Add(1)
		defer c.Close()
		time.Sleep(320 * time.Millisecond)
		// Send fragmented banner to exercise prependConn replay across partial reads.
		_, _ = io.WriteString(c, "SS")
		time.Sleep(10 * time.Millisecond)
		_, _ = io.WriteString(c, "H-2.0-highrtt-via22\r\n")
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, usedWS, err := DialAutoWithOptions(ctx, ln.Addr().String(), wsURL, DialOptions{
		Identities: []string{keyPath},
	})
	if err != nil {
		t.Fatalf("DialAutoWithOptions: %v", err)
	}
	defer conn.Close()
	if usedWS {
		t.Fatal("usedWS = true, want false (healthy high-RTT :22 should win over :443)")
	}
	if accepted.Load() != 1 {
		t.Fatalf("accepted = %d, want 1", accepted.Load())
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "SSH-2.0-highrtt-via22\r\n" {
		t.Fatalf("stream = %q, want SSH-2.0-highrtt-via22\\r\\n", got)
	}
}

func TestPrependConnReplayAndKeepAlive(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.WriteString(c, "SSH-")
		time.Sleep(10 * time.Millisecond)
		_, _ = io.WriteString(c, "2.0-OpenSSH_9.9\r\nEXTRA")
	}()

	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	verified, err := verifySSHBanner(context.Background(), raw)
	if err != nil {
		t.Fatalf("verifySSHBanner: %v", err)
	}
	defer verified.Close()

	// KeepAlive forwarding to underlying *net.TCPConn must succeed.
	kc, ok := verified.(interface {
		SetKeepAlive(bool) error
		SetKeepAlivePeriod(time.Duration) error
	})
	if !ok {
		t.Fatal("verified conn does not implement SetKeepAlive/SetKeepAlivePeriod")
	}
	if err := kc.SetKeepAlive(true); err != nil {
		t.Fatalf("SetKeepAlive: %v", err)
	}
	if err := kc.SetKeepAlivePeriod(30 * time.Second); err != nil {
		t.Fatalf("SetKeepAlivePeriod: %v", err)
	}

	// Read 2 bytes at a time across the prepended prefix and trailing stream.
	var out bytes.Buffer
	chunk := make([]byte, 2)
	for {
		n, err := verified.Read(chunk)
		if n > 0 {
			out.Write(chunk[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
	}
	want := "SSH-2.0-OpenSSH_9.9\r\nEXTRA"
	if out.String() != want {
		t.Fatalf("replayed stream = %q, want %q", out.String(), want)
	}
}

// blackholeCloseWriteConn simulates a *net.TCPConn on a silently blackholed
// path: CloseWrite() returns nil (TCP FIN-WAIT-1) without unblocking Read,
// whereas Close() immediately unblocks Read with net.ErrClosed.
type blackholeCloseWriteConn struct {
	stubNetConn
	mu          sync.Mutex
	written     bytes.Buffer
	closeWrites atomic.Int32
	closed      atomic.Bool
	closedCh    chan struct{}
}

func newBlackholeCloseWriteConn() *blackholeCloseWriteConn {
	return &blackholeCloseWriteConn{closedCh: make(chan struct{})}
}

func (c *blackholeCloseWriteConn) Read([]byte) (int, error) {
	<-c.closedCh
	return 0, net.ErrClosed
}

func (c *blackholeCloseWriteConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	return c.written.Write(p)
}

func (c *blackholeCloseWriteConn) CloseWrite() error {
	c.closeWrites.Add(1)
	return nil
}

func (c *blackholeCloseWriteConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		close(c.closedCh)
	}
	return nil
}

// TestSpliceBlackholeExitsOnStdinEOF verifies that Splice closes the
// underlying transport immediately on stdin EOF instead of calling
// CloseWrite(), preventing `_ssh443` from hanging in FIN-WAIT-1 on a blackholed
// TCP socket after OpenSSH exits.
func TestSpliceBlackholeExitsOnStdinEOF(t *testing.T) {
	t.Parallel()

	t.Run("fake_blackhole_with_CloseWrite", func(t *testing.T) {
		t.Parallel()
		conn := newBlackholeCloseWriteConn()
		var stdout bytes.Buffer

		done := make(chan error, 1)
		go func() {
			done <- Splice(context.Background(), conn, strings.NewReader("ssh-disconnect"), &stdout)
		}()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Splice returned %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			_ = conn.Close()
			t.Fatal("Splice hung after stdin EOF on blackholed conn")
		}
		if !conn.closed.Load() {
			t.Fatal("expected conn.Close() to be called on stdin EOF")
		}
		if got := conn.closeWrites.Load(); got != 0 {
			t.Fatalf("CloseWrite() called %d times, want 0", got)
		}
		conn.mu.Lock()
		written := conn.written.String()
		conn.mu.Unlock()
		if written != "ssh-disconnect" {
			t.Fatalf("written = %q, want %q", written, "ssh-disconnect")
		}
	})

	t.Run("real_tcp_silent_peer", func(t *testing.T) {
		t.Parallel()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		peerAccepted := make(chan net.Conn, 1)
		go func() {
			if c, err := ln.Accept(); err == nil {
				peerAccepted <- c
			}
		}()

		client, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		peer := <-peerAccepted
		t.Cleanup(func() { _ = peer.Close() })

		stdinR, stdinW := io.Pipe()
		var stdout bytes.Buffer
		done := make(chan error, 1)
		go func() {
			done <- Splice(context.Background(), client, stdinR, &stdout)
		}()

		_ = stdinW.Close()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Splice on silent TCP peer returned %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			_ = client.Close()
			t.Fatal("Splice hung after stdin EOF on silent *net.TCPConn")
		}
	})
}

// TestProxyAutoWithOptionsConfigHostAndLazySSHG verifies that
// ProxyAutoWithOptions runs zero ssh -G calls on fast :22 and resolves
// ConfigHost (not Relay) lazily when :22 fails and :443 runs.
func TestProxyAutoWithOptionsConfigHostAndLazySSHG(t *testing.T) {
	wsURL, keyPath := startTest443BannerRelay(t, "SSH-2.0-via443-confighost\r\n")

	t.Run("fast_22_skips_sshg_and_ws", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = io.WriteString(c, "SSH-2.0-direct22\r\n")
		}()

		var sshgCalls atomic.Int32
		pr, pw := io.Pipe()
		defer pw.Close()
		var stdout bytes.Buffer
		err = ProxyAutoWithOptions(context.Background(), ln.Addr().String(), wsURL, DialOptions{
			Relay:      "tunn.sh",
			ConfigHost: "gpu.tunn",
			SignerOptions: &CallerSignerOptions{
				RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
					sshgCalls.Add(1)
					return nil, errors.New("should not run")
				},
			},
		}, pr, &stdout)
		if err != nil {
			t.Fatalf("ProxyAutoWithOptions: %v", err)
		}
		if got := stdout.String(); got != "SSH-2.0-direct22\r\n" {
			t.Fatalf("stdout = %q, want SSH-2.0-direct22", got)
		}
		if got := sshgCalls.Load(); got != 0 {
			t.Fatalf("RunSSHG calls = %d, want 0 on fast :22", got)
		}
	})

	t.Run("failed_22_resolves_config_host_not_relay", func(t *testing.T) {
		origDialTCP := dialTCPAuto
		dialTCPAuto = func(_ context.Context, _ string) (net.Conn, error) {
			return nil, errors.New("tcp blocked")
		}
		t.Cleanup(func() { dialTCPAuto = origDialTCP })

		var gotHosts []string
		var gotSSHCmds [][]string
		pr, pw := io.Pipe()
		defer pw.Close()
		var stdout bytes.Buffer
		err := ProxyAutoWithOptions(context.Background(), "203.0.113.1:22", wsURL, DialOptions{
			Relay:      "tunn.sh",
			ConfigHost: "gpu.tunn",
			SSH:        []string{"ssh", "-F", "/tmp/custom_cfg"},
			SignerOptions: &CallerSignerOptions{
				Getenv:   func(string) string { return "" },
				UserHome: func() (string, error) { return t.TempDir(), nil },
				RunSSHG: func(_ context.Context, sshCmd []string, host string) ([]byte, error) {
					gotHosts = append(gotHosts, host)
					gotSSHCmds = append(gotSSHCmds, append([]string(nil), sshCmd...))
					return []byte("identityfile " + keyPath + "\nidentitiesonly yes\nidentityagent none\n"), nil
				},
			},
		}, pr, &stdout)
		if err != nil {
			t.Fatalf("ProxyAutoWithOptions(:443 fallback): %v", err)
		}
		if got := stdout.String(); got != "SSH-2.0-via443-confighost\r\n" {
			t.Fatalf("stdout = %q, want SSH-2.0-via443-confighost", got)
		}
		if len(gotHosts) != 1 || gotHosts[0] != "gpu.tunn" {
			t.Fatalf("RunSSHG hosts = %v, want [gpu.tunn]", gotHosts)
		}
		if len(gotSSHCmds) != 1 || strings.Join(gotSSHCmds[0], " ") != "ssh -F /tmp/custom_cfg" {
			t.Fatalf("RunSSHG sshCmd = %v, want [ssh -F /tmp/custom_cfg]", gotSSHCmds)
		}
	})
}

// TestProxyAutoWithOptionsL7Blackhole22AndFailed443TimesOut verifies that when
// :22 accepts TCP and never writes an SSH banner while :443 fails fast,
// ProxyAutoWithOptions(context.Background(), ...) times out at handshakeTimeout
// rather than hanging indefinitely.
func TestProxyAutoWithOptionsL7Blackhole22AndFailed443TimesOut(t *testing.T) {
	// Must exceed SSH443AutoHeadStart (250ms) so :443 starts and fails fast
	// before the handshake deadline fires on the stalled :22 banner read.
	shrinkHandshakeTimeout(t, 500*time.Millisecond)
	stalled22 := stalledListener(t)

	var wsHits atomic.Int32
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(wsSrv.Close)
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := writeTestKey(t, priv, nil)

	done := make(chan error, 1)
	go func() {
		var out bytes.Buffer
		done <- ProxyAutoWithOptions(
			context.Background(),
			stalled22,
			wsURL,
			DialOptions{Identities: []string{keyPath}},
			bytes.NewReader(nil),
			&out,
		)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ProxyAutoWithOptions succeeded against stalled :22 + failed :443, want error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ProxyAutoWithOptions hung on L7-blackholed :22 + failed :443")
	}
	if wsHits.Load() < 1 {
		t.Fatalf("wsHits = %d, want >= 1 (expected :443 to run and fail fast)", wsHits.Load())
	}
}
