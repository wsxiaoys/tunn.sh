package tnet

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
)

func newEd25519Signer(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	return signer, pubLine
}

func newECDSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new ecdsa signer: %v", err)
	}
	return signer
}

type stubNodeDialer struct {
	mu       sync.Mutex
	rawCalls []string
	sshCalls []string
	chCalls  []string
}

func (s *stubNodeDialer) DialRaw(_ context.Context, node string) (net.Conn, error) {
	s.mu.Lock()
	s.rawCalls = append(s.rawCalls, node)
	s.mu.Unlock()
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, nil
}

type stubSSHConn struct {
	ssh.Conn
}

func (stubSSHConn) Close() error { return nil }
func (stubSSHConn) Wait() error  { return nil }

func newStubSSHClient() *ssh.Client {
	chans := make(chan ssh.NewChannel)
	close(chans)
	reqs := make(chan *ssh.Request)
	close(reqs)
	return ssh.NewClient(stubSSHConn{}, chans, reqs)
}

func (s *stubNodeDialer) Dial(_ context.Context, node string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
	s.mu.Lock()
	s.sshCalls = append(s.sshCalls, node)
	s.mu.Unlock()
	return newStubSSHClient(), func() {}, nil
}

func (s *stubNodeDialer) dialChannel(_ context.Context, _ *ssh.Client, port string, _ time.Duration) (net.Conn, error) {
	s.mu.Lock()
	s.chCalls = append(s.chCalls, port)
	s.mu.Unlock()
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, nil
}

func TestOpenValidation(t *testing.T) {
	t.Parallel()
	edSigner, pubLine := newEd25519Signer(t)
	ecdsaSigner := newECDSASigner(t)

	if _, err := Open(context.Background(), Config{}); err == nil {
		t.Fatal("expected error for nil Signer")
	}
	// ecdsa-sha2-nistp256 signers are accepted alongside ssh-ed25519.
	cP256, err := Open(context.Background(), Config{Signer: ecdsaSigner})
	if err != nil {
		t.Fatalf("Open(ecdsa-p256) failed: %v", err)
	}
	_ = cP256.Close()

	// Unsupported key types (e.g. P-384 ECDSA and RSA) are rejected.
	p384Priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384Signer, err := ssh.NewSignerFromKey(p384Priv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), Config{Signer: p384Signer}); err == nil {
		t.Fatal("expected error for ecdsa-p384 Signer")
	}
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaSigner, err := ssh.NewSignerFromKey(rsaPriv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), Config{Signer: rsaSigner}); err == nil {
		t.Fatal("expected error for ssh-rsa Signer")
	}
	if _, err := Open(context.Background(), Config{Signer: edSigner, HostKeyPin: "not-a-valid-key"}); err == nil {
		t.Fatal("expected error for malformed HostKeyPin")
	}

	c, err := Open(context.Background(), Config{
		Room:       "room-1",
		DeviceName: "dev-1",
		Signer:     edSigner,
		HostKeyPin: pubLine,
	})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer c.Close()

	st := c.Status()
	if st.Relay != "tunn.sh" {
		t.Fatalf("default relay = %q, want tunn.sh", st.Relay)
	}
	if st.Room != "room-1" || st.Self != "dev-1" {
		t.Fatalf("unexpected initial status: %+v", st)
	}
	if c.hostKey == nil || c.hostKeyPin == "" {
		t.Fatal("expected parsed host key callback and fingerprint pin")
	}

	// Empty and whitespace-only HostKeyPin both open as unpinned (accept-any).
	for _, tc := range []struct {
		name string
		pin  string
	}{
		{name: "empty", pin: ""},
		{name: "whitespace-only", pin: "   \t\r\n  "},
	} {
		unpinned, err := Open(context.Background(), Config{
			Signer:     edSigner,
			HostKeyPin: tc.pin,
		})
		if err != nil {
			t.Fatalf("Open(%s pin) failed: %v", tc.name, err)
		}
		if unpinned.hostKey != nil || unpinned.hostKeyPin != "" {
			_ = unpinned.Close()
			t.Fatalf("Open(%s pin) got hostKey=%v hostKeyPin=%q, want nil and empty", tc.name, unpinned.hostKey, unpinned.hostKeyPin)
		}
		_ = unpinned.Close()
	}

	// Valid HostKeyPin with surrounding whitespace trims cleanly and pins the key.
	padded, err := Open(context.Background(), Config{
		Signer:     edSigner,
		HostKeyPin: "  " + pubLine + " relay-comment \n",
	})
	if err != nil {
		t.Fatalf("Open(padded pin) failed: %v", err)
	}
	defer padded.Close()
	wantFP := ssh.FingerprintSHA256(edSigner.PublicKey())
	if padded.hostKey == nil || padded.hostKeyPin != wantFP {
		t.Fatalf("Open(padded pin) hostKey=%v hostKeyPin=%q, want non-nil and %q", padded.hostKey, padded.hostKeyPin, wantFP)
	}
}

func TestDistinctRelayPools(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)

	c1, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open c1: %v", err)
	}
	defer c1.Close()

	c2, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open c2: %v", err)
	}
	defer c2.Close()

	if c1.RelayPool() == nil || c2.RelayPool() == nil {
		t.Fatal("expected non-nil scoped relay pools")
	}
	if c1.RelayPool() == c2.RelayPool() {
		t.Fatal("expected distinct relay pools for separate Clients")
	}
	if c1.RelayPool() == relayssh.DefaultRelayPool() {
		t.Fatal("c1 must not use relayssh.DefaultRelayPool")
	}
	if c2.RelayPool() == relayssh.DefaultRelayPool() {
		t.Fatal("c2 must not use relayssh.DefaultRelayPool")
	}
}

func TestDialContextParsingAndRouting(t *testing.T) {
	t.Parallel()
	signer, hostKeyLine := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	stub := &stubNodeDialer{}
	c.nodePool = exitdial.NewNodePool(exitdial.NodePoolConfig{
		Dialer:      stub,
		DialChannel: stub.dialChannel,
	})
	// Fail loudly if DialContext ever attempts an implicit relay fetch.
	c.roomInfoFn = func(context.Context, relayssh.RelayClientConfig) ([]byte, string, error) {
		t.Fatal("DialContext must not call relay RoomInfo")
		return nil, "", nil
	}

	// Unknown node returns an error naming the node without touching the relay.
	_, err = c.DialContext(context.Background(), "tcp", "ghost.tunn:8080")
	if err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("unknown node err = %v, want error naming ghost", err)
	}

	// Seed node table via SetNodes (no relay call).
	c.SetNodes([]Node{
		{Name: "laptop", Status: "online", HostKey: hostKeyLine},
		{Name: "nokey", Status: "online"},
	})
	if st := c.Status(); st.NodeCount != 2 {
		t.Fatalf("Status.NodeCount = %d, want 2", st.NodeCount)
	}

	// Non-22 port routes through Dial + DialChannel.
	conn, err := c.DialContext(context.Background(), "tcp", "laptop.tunn:8080")
	if err != nil {
		t.Fatalf("DialContext laptop.tunn:8080: %v", err)
	}
	_ = conn.Close()

	// Omitted port defaults to 22 (routes through DialRaw).
	conn, err = c.DialContext(context.Background(), "tcp4", "laptop.tunn")
	if err != nil {
		t.Fatalf("DialContext laptop.tunn: %v", err)
	}
	_ = conn.Close()

	stub.mu.Lock()
	if len(stub.sshCalls) != 1 || stub.sshCalls[0] != "laptop" {
		t.Fatalf("sshCalls = %v, want [laptop]", stub.sshCalls)
	}
	if len(stub.chCalls) != 1 || stub.chCalls[0] != "8080" {
		t.Fatalf("chCalls = %v, want [8080]", stub.chCalls)
	}
	if len(stub.rawCalls) != 1 || stub.rawCalls[0] != "laptop" {
		t.Fatalf("rawCalls = %v, want [laptop]", stub.rawCalls)
	}
	stub.mu.Unlock()

	// Node without host key fails with NodeErrNoHostKey.
	_, err = c.DialContext(context.Background(), "tcp", "nokey.tunn:80")
	var ne *exitdial.NodeError
	if !errors.As(err, &ne) || ne.Kind != exitdial.NodeErrNoHostKey {
		t.Fatalf("nokey err = %v, want NodeErrNoHostKey", err)
	}

	// Reject non-tcp networks.
	for _, netw := range []string{"udp", "unix", ""} {
		if _, err := c.DialContext(context.Background(), netw, "laptop.tunn:80"); err == nil {
			t.Errorf("expected error for network %q", netw)
		}
	}

	// Reject non-.tunn addresses with ErrNonTunnAddress.
	for _, addr := range []string{"example.com:443", "example.com", "1.1.1.1:53"} {
		_, err := c.DialContext(context.Background(), "tcp", addr)
		if !errors.Is(err, ErrNonTunnAddress) {
			t.Errorf("addr %q err = %v, want ErrNonTunnAddress", addr, err)
		}
	}

	// Reject bad node names and bad ports.
	badAddrs := []string{
		"",
		".tunn:80",
		"a.b.tunn:80",
		"-bad.tunn:80",
		"bad_name.tunn:80",
		"laptop.tunn:",
		"laptop.tunn:0",
		"laptop.tunn:65536",
		"laptop.tunn:abc",
		"laptop.tunn:-1",
	}
	for _, addr := range badAddrs {
		if _, err := c.DialContext(context.Background(), "tcp", addr); err == nil {
			t.Errorf("expected error for bad addr %q", addr)
		}
	}
}

func TestNodesBannerAndStatus(t *testing.T) {
	t.Parallel()
	signer, nodeKeyLine := newEd25519Signer(t)
	_, relayKeyLine := newEd25519Signer(t)

	c, err := Open(context.Background(), Config{Signer: signer, Relay: "relay.example"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	stub := &stubNodeDialer{}
	c.nodePool = exitdial.NewNodePool(exitdial.NodePoolConfig{
		Dialer:      stub,
		DialChannel: stub.dialChannel,
	})

	fixture := fmt.Sprintf(
		"Welcome to tunn.sh!\nMOTD line 2\n{\"room\":\"hazy-gecko\",\"self\":\"phone\",\"nodes\":[{\"name\":\"gpu\",\"status\":\"online\",\"platform\":\"linux/amd64\",\"note\":\"ml box\",\"host_key\":%q,\"nat\":\"cone\",\"shell\":\"zellij\",\"restricted\":true,\"relay\":true},{\"name\":\"nas\",\"status\":\"offline\",\"note\":\"storage\"}]}\n",
		nodeKeyLine,
	)

	var gotCfg relayssh.RelayClientConfig
	c.roomInfoFn = func(_ context.Context, cfg relayssh.RelayClientConfig) ([]byte, string, error) {
		gotCfg = cfg
		return []byte(fixture), relayKeyLine, nil
	}

	nodes, err := c.Nodes(context.Background())
	if err != nil {
		t.Fatalf("Nodes: %v", err)
	}
	if gotCfg.Pool != c.RelayPool() {
		t.Fatal("Nodes did not pass client's scoped RelayPool")
	}
	if gotCfg.User != "tunn" {
		t.Fatalf("Nodes user = %q, want tunn", gotCfg.User)
	}
	if len(nodes) != 2 {
		t.Fatalf("len(nodes) = %d, want 2", len(nodes))
	}
	if nodes[0].Name != "gpu" || nodes[0].Status != "online" || nodes[0].HostKey != nodeKeyLine ||
		nodes[0].Platform != "linux/amd64" || nodes[0].Note != "ml box" || nodes[0].NAT != "cone" ||
		nodes[0].Shell != "zellij" || !nodes[0].Restricted || !nodes[0].Relay {
		t.Fatalf("unexpected node[0]: %+v", nodes[0])
	}

	st := c.Status()
	if st.Relay != "relay.example" || st.Room != "hazy-gecko" || st.Self != "phone" ||
		st.RelayHostKey != relayKeyLine || st.NodeCount != 2 || st.LastSync.IsZero() {
		t.Fatalf("unexpected status after Nodes: %+v", st)
	}

	// Node table is seeded: dialing gpu.tunn:9000 reaches the stub dialer.
	conn, err := c.DialContext(context.Background(), "tcp", "gpu.tunn:9000")
	if err != nil {
		t.Fatalf("DialContext after Nodes: %v", err)
	}
	_ = conn.Close()

	// Offline node without HostKey is stored and fails with NodeErrNoHostKey.
	_, err = c.DialContext(context.Background(), "tcp", "nas.tunn:80")
	var ne *exitdial.NodeError
	if !errors.As(err, &ne) || ne.Kind != exitdial.NodeErrNoHostKey {
		t.Fatalf("nas err = %v, want NodeErrNoHostKey", err)
	}
}

func TestWatchNodes(t *testing.T) {
	t.Parallel()
	signer, nodeKeyLine := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	stub := &stubNodeDialer{}
	c.nodePool = exitdial.NewNodePool(exitdial.NodePoolConfig{
		Dialer:      stub,
		DialChannel: stub.dialChannel,
	})

	validLine := fmt.Sprintf(`{"room":"watch-room","self":"mac","nodes":[{"name":"box","status":"online","note":"","host_key":%q}]}`, nodeKeyLine)
	garbageLine := "not-json-banner"

	// 1) Lines forwarded verbatim, valid JSON updates table/Status, ctx cancel returns nil.
	var received []string
	c.roomWatchFn = func(ctx context.Context, cfg relayssh.RelayClientConfig, onLine func([]byte, string)) error {
		if cfg.Pool != c.RelayPool() {
			t.Error("WatchNodes did not pass client's scoped RelayPool")
		}
		onLine([]byte(garbageLine), "")
		onLine([]byte(validLine), "")
		<-ctx.Done()
		return ctx.Err()
	}

	wctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.WatchNodes(wctx, func(line []byte) {
			received = append(received, string(line))
			if len(received) == 2 {
				cancel()
			}
		})
	}()

	if err := <-errCh; err != nil {
		t.Fatalf("WatchNodes on ctx cancel = %v, want nil", err)
	}
	if len(received) != 2 || received[0] != garbageLine || received[1] != validLine {
		t.Fatalf("received = %q, want [%q %q]", received, garbageLine, validLine)
	}
	if st := c.Status(); st.Room != "watch-room" || st.NodeCount != 1 {
		t.Fatalf("unexpected status after WatchNodes: %+v", st)
	}
	conn, err := c.DialContext(context.Background(), "tcp", "box.tunn:8080")
	if err != nil {
		t.Fatalf("DialContext after WatchNodes: %v", err)
	}
	_ = conn.Close()

	// 2) Stream error is returned when ctx is not canceled.
	streamErr := errors.New("stream broken")
	c.roomWatchFn = func(_ context.Context, _ relayssh.RelayClientConfig, _ func([]byte, string)) error {
		return streamErr
	}
	if err := c.WatchNodes(context.Background(), nil); !errors.Is(err, streamErr) {
		t.Fatalf("WatchNodes stream error = %v, want %v", err, streamErr)
	}
}

func TestDialExitDelegates(t *testing.T) {
	t.Parallel()
	signer, hostKeyLine := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	wantNode := exit.ExitNode{Name: "exit-1", HostKey: hostKeyLine}
	wantErr := errors.New("stub exit dial")
	var gotNode exit.ExitNode
	c.dialExitFn = func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
		gotNode = node
		return exit.DialResult{}, wantErr
	}

	_, err = c.ExitClientConfig(nil, nil).Dial(context.Background(), wantNode)
	if !errors.Is(err, wantErr) {
		t.Fatalf("DialExit err = %v, want %v", err, wantErr)
	}
	if gotNode != wantNode {
		t.Fatalf("DialExit node = %+v, want %+v", gotNode, wantNode)
	}
}

func TestHTTPClientDefaults(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	hc := c.HTTPClient()
	tr, ok := hc.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected *http.Transport, got %T", hc.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("expected nil Proxy on HTTPClient transport")
	}
	if tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("HTTPClient must not set InsecureSkipVerify")
	}
	if tr.DialContext == nil {
		t.Fatal("HTTPClient transport DialContext must be set")
	}
}

// Not parallel: swaps package-level newRelayClient seam.
func TestRelayTransportAndNotifyNetworkChange(t *testing.T) {
	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	orig := newRelayClient
	t.Cleanup(func() { newRelayClient = orig })

	var captured []relayssh.RelayClientConfig
	newRelayClient = func(cfg relayssh.RelayClientConfig) link.RelayTransport {
		captured = append(captured, cfg)
		return orig(cfg)
	}

	if rt := c.RelayTransport("gpu.tunn", "2222"); rt == nil {
		t.Fatal("expected non-nil RelayTransport for explicit port")
	}
	if rt := c.RelayTransport("gpu.tunn", ""); rt == nil {
		t.Fatal("expected non-nil RelayTransport for empty port")
	}

	if len(captured) != 2 {
		t.Fatalf("captured %d configs, want 2", len(captured))
	}
	if got := captured[0]; got.Target != "gpu.tunn" || got.Port != "2222" || got.Pool != c.RelayPool() || got.User != "tunn" {
		t.Fatalf("captured[0] = {Target:%q Port:%q Pool:%p User:%q}, want {Target:%q Port:%q Pool:%p User:%q}",
			got.Target, got.Port, got.Pool, got.User, "gpu.tunn", "2222", c.RelayPool(), "tunn")
	}
	if got := captured[1]; got.Target != "gpu.tunn" || got.Port != "" || got.Pool != c.RelayPool() || got.User != "tunn" {
		t.Fatalf("captured[1] = {Target:%q Port:%q Pool:%p User:%q}, want {Target:%q Port:%q Pool:%p User:%q}",
			got.Target, got.Port, got.Pool, got.User, "gpu.tunn", "", c.RelayPool(), "tunn")
	}

	// Should not panic on empty pools.
	c.NotifyNetworkChange()
}

func TestLogfAdapter(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		lines []string
	)
	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{
		Signer: signer,
		Logf: func(format string, args ...any) {
			mu.Lock()
			lines = append(lines, fmt.Sprintf(format, args...))
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, _ = c.logWriter.Write([]byte("first line\npart"))
	_, _ = c.logWriter.Write([]byte("ial line\r\n"))
	_, _ = c.logWriter.Write([]byte("trailing"))
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"first line", "partial line", "trailing"}
	if len(lines) != len(want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("lines[%d] = %q, want %q", i, lines[i], want[i])
		}
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-deadline.C:
			if !cond() {
				t.Fatalf("timed out waiting for %s", desc)
			}
			return
		}
	}
}

// Not parallel: measures process-wide runtime.NumGoroutine baseline.
func TestCloseIdempotentAndNoGoroutineLeak(t *testing.T) {
	runtime.GC()
	runtime.Gosched()
	base := runtime.NumGoroutine()

	signer, nodeKeyLine := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{
		Signer: signer,
		Logf:   func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	c.roomInfoFn = func(_ context.Context, _ relayssh.RelayClientConfig) ([]byte, string, error) {
		return []byte(fmt.Sprintf(`{"room":"r","self":"s","nodes":[{"name":"n1","status":"online","note":"","host_key":%q}]}`, nodeKeyLine)), "", nil
	}
	if _, err := c.Nodes(context.Background()); err != nil {
		t.Fatalf("Nodes: %v", err)
	}

	c.roomWatchFn = func(ctx context.Context, _ relayssh.RelayClientConfig, onLine func([]byte, string)) error {
		onLine([]byte(`{"room":"r","self":"s","nodes":[]}`), "")
		<-ctx.Done()
		return ctx.Err()
	}
	wctx, wcancel := context.WithCancel(context.Background())
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- c.WatchNodes(wctx, func([]byte) { wcancel() })
	}()
	if err := <-watchDone; err != nil {
		t.Fatalf("WatchNodes: %v", err)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	// Operations after Close return ErrClosed.
	if _, err := c.DialContext(context.Background(), "tcp", "n1.tunn:80"); !errors.Is(err, ErrClosed) {
		t.Fatalf("DialContext after Close = %v, want ErrClosed", err)
	}
	if _, err := c.Nodes(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Nodes after Close = %v, want ErrClosed", err)
	}
	if _, err := c.ExitClientConfig(nil, nil).Dial(context.Background(), exit.ExitNode{Name: "n1"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("DialExit after Close = %v, want ErrClosed", err)
	}

	waitUntil(t, 2*time.Second, fmt.Sprintf("goroutine count <= %d", base), func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= base
	})
}

func TestParseRoomInfoAndNodesValidation(t *testing.T) {
	t.Parallel()
	signer, nodeKeyLine := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	stub := &stubNodeDialer{}
	c.nodePool = exitdial.NewNodePool(exitdial.NodePoolConfig{
		Dialer:      stub,
		DialChannel: stub.dialChannel,
	})

	// Seed a valid room snapshot first so we can verify bad payloads do not mutate state.
	seedLine := fmt.Sprintf(`{"room":"seeded","self":"me","nodes":[{"name":"box","status":"online","note":"","host_key":%q}]}`, nodeKeyLine)
	c.roomInfoFn = func(_ context.Context, _ relayssh.RelayClientConfig) ([]byte, string, error) {
		return []byte(seedLine + "\n"), "", nil
	}
	if _, err := c.Nodes(context.Background()); err != nil {
		t.Fatalf("seed Nodes: %v", err)
	}
	seededStatus := c.Status()

	// Reject {} and {"error":"..."} without mutating Status or node table.
	for _, bad := range []string{"{}\n", `{"error":"permission denied"}` + "\n", "banner only\n"} {
		c.roomInfoFn = func(_ context.Context, _ relayssh.RelayClientConfig) ([]byte, string, error) {
			return []byte(bad), "", nil
		}
		if _, err := c.Nodes(context.Background()); err == nil {
			t.Fatalf("Nodes(%q) = nil, want error", bad)
		}
		if got := c.Status(); got != seededStatus {
			t.Fatalf("Status mutated after bad payload %q: got %+v, want %+v", bad, got, seededStatus)
		}
		conn, err := c.DialContext(context.Background(), "tcp", "box.tunn:8080")
		if err != nil {
			t.Fatalf("node table mutated after bad payload %q: %v", bad, err)
		}
		_ = conn.Close()
	}

	// Reverse-scan: valid snapshot followed by trailing non-room JSON still parses the valid snapshot.
	trailing := fmt.Sprintf(
		"banner\n{\"room\":\"rev-room\",\"self\":\"dev\",\"nodes\":[{\"name\":\"srv\",\"status\":\"online\",\"note\":\"\",\"host_key\":%q}]}\n{\"error\":\"late warning\"}\n{}\n",
		nodeKeyLine,
	)
	c.roomInfoFn = func(_ context.Context, _ relayssh.RelayClientConfig) ([]byte, string, error) {
		return []byte(trailing), "", nil
	}
	nodes, err := c.Nodes(context.Background())
	if err != nil {
		t.Fatalf("Nodes with trailing non-room JSON: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "srv" {
		t.Fatalf("nodes = %+v, want [srv]", nodes)
	}
	if st := c.Status(); st.Room != "rev-room" || st.NodeCount != 1 {
		t.Fatalf("unexpected status after reverse-scan: %+v", st)
	}

	// Empty room returns a non-nil empty slice.
	c.roomInfoFn = func(_ context.Context, _ relayssh.RelayClientConfig) ([]byte, string, error) {
		return []byte(`{"room":"empty-room","self":"dev"}` + "\n"), "", nil
	}
	emptyNodes, err := c.Nodes(context.Background())
	if err != nil {
		t.Fatalf("Nodes empty room: %v", err)
	}
	if emptyNodes == nil || len(emptyNodes) != 0 {
		t.Fatalf("emptyNodes = %#v, want non-nil empty []Node{}", emptyNodes)
	}
}

func TestWatchNodesIgnoresNonRoomJSON(t *testing.T) {
	t.Parallel()
	signer, nodeKeyLine := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	stub := &stubNodeDialer{}
	c.nodePool = exitdial.NewNodePool(exitdial.NodePoolConfig{
		Dialer:      stub,
		DialChannel: stub.dialChannel,
	})

	validLine := fmt.Sprintf(`{"room":"good-room","self":"mac","nodes":[{"name":"box","status":"online","note":"","host_key":%q}]}`, nodeKeyLine)
	emptyObj := `{}`
	errObj := `{"error":"permission denied"}`

	var received []string
	c.roomWatchFn = func(ctx context.Context, _ relayssh.RelayClientConfig, onLine func([]byte, string)) error {
		onLine([]byte(validLine), "")
		onLine([]byte(emptyObj), "")
		onLine([]byte(errObj), "")
		<-ctx.Done()
		return ctx.Err()
	}

	wctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.WatchNodes(wctx, func(line []byte) {
			received = append(received, string(line))
			if len(received) == 3 {
				cancel()
			}
		})
	}()

	if err := <-errCh; err != nil {
		t.Fatalf("WatchNodes = %v, want nil", err)
	}
	want := []string{validLine, emptyObj, errObj}
	if len(received) != len(want) {
		t.Fatalf("received = %q, want %q", received, want)
	}
	for i := range want {
		if received[i] != want[i] {
			t.Fatalf("received[%d] = %q, want %q", i, received[i], want[i])
		}
	}

	st := c.Status()
	if st.Room != "good-room" || st.NodeCount != 1 {
		t.Fatalf("status overwritten by non-room JSON: %+v", st)
	}
	conn, err := c.DialContext(context.Background(), "tcp", "box.tunn:8080")
	if err != nil {
		t.Fatalf("seeded node lost after non-room JSON: %v", err)
	}
	_ = conn.Close()
}

func TestLogfCallingCloseDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)

	var (
		c   *Client
		err error
	)
	c, err = Open(context.Background(), Config{
		Signer: signer,
		Logf: func(string, ...any) {
			_ = c.Close()
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		// Include both a completed line and a trailing partial line so Close()->Flush() also invokes Logf.
		_, _ = c.logWriter.Write([]byte("trigger close\ntrailing"))
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("deadlock when Logf calls Client.Close")
	}
}

func TestDialExitCanceledByClose(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	started := make(chan struct{})
	c.dialExitFn = func(ctx context.Context, _ exit.ExitNode) (exit.DialResult, error) {
		close(started)
		<-ctx.Done()
		return exit.DialResult{}, ctx.Err()
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := c.ExitClientConfig(nil, nil).Dial(context.Background(), exit.ExitNode{Name: "exit-1"})
		errCh <- err
	}()

	<-started
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("DialExit err after Close = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DialExit was not canceled when Client closed")
	}
}

func TestSetNodesAndApplyRoomInfoRaceWithClose(t *testing.T) {
	t.Parallel()
	signer, hostKeyLine := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	nodes := []Node{{Name: "box", Status: "online", HostKey: hostKeyLine}}
	payload := roomInfoPayload{Room: "r", Self: "s", Nodes: nodes}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 50 {
			c.SetNodes(nodes)
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			c.applyRoomInfo(context.Background(), 0, payload, "")
		}
	}()
	go func() {
		defer wg.Done()
		_ = c.Close()
	}()
	wg.Wait()

	// After Close, nodePool must not have been repopulated.
	if _, _, ok := c.nodePool.Lookup("box"); ok {
		t.Fatal("nodePool was repopulated after Close")
	}
}

func TestWatchNodesStopsOnLogout(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)
	c, err := Open(context.Background(), Config{Signer: signer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	started := make(chan struct{})
	c.roomWatchFn = func(ctx context.Context, _ relayssh.RelayClientConfig, onLine func([]byte, string)) error {
		onLine([]byte(`{"room":"r1","self":"dev","nodes":[]}`), "")
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- c.WatchNodes(context.Background(), nil)
	}()

	<-started
	if err := c.Logout(context.Background()); err != nil {
		t.Fatalf("Logout: %v", err)
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, ErrNotPaired) {
			t.Fatalf("WatchNodes after Logout = %v, want ErrNotPaired", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("WatchNodes ignored Logout and did not exit promptly")
	}
}

func TestInitialNodesWithoutStorePinsTOFUInMemory(t *testing.T) {
	t.Parallel()
	signer, _ := newEd25519Signer(t)
	_, relayKeyLine1 := newEd25519Signer(t)
	pub1, _, _, _, err := ssh.ParseAuthorizedKey([]byte(relayKeyLine1))
	if err != nil {
		t.Fatal(err)
	}
	wantFP := ssh.FingerprintSHA256(pub1)

	c, err := Open(context.Background(), Config{Signer: signer, Relay: "relay.example"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close()

	c.roomInfoFn = func(_ context.Context, _ relayssh.RelayClientConfig) ([]byte, string, error) {
		return []byte(`{"room":"r1","self":"dev","nodes":[]}`), relayKeyLine1, nil
	}
	if _, err := c.Nodes(context.Background()); err != nil {
		t.Fatalf("Nodes 1: %v", err)
	}
	if c.hostKey == nil || c.hostKeyPin != wantFP {
		t.Fatalf("initial Nodes without Store did not pin TOFU in memory: hostKey=%v pin=%q want=%q", c.hostKey, c.hostKeyPin, wantFP)
	}

	var seenPin string
	c.roomInfoFn = func(_ context.Context, cfg relayssh.RelayClientConfig) ([]byte, string, error) {
		seenPin = cfg.HostKeyPin
		return []byte(`{"room":"r1","self":"dev","nodes":[]}`), relayKeyLine1, nil
	}
	if _, err := c.Nodes(context.Background()); err != nil {
		t.Fatalf("Nodes 2: %v", err)
	}
	if seenPin != wantFP {
		t.Fatalf("second Nodes got HostKeyPin=%q, want %q", seenPin, wantFP)
	}
}
