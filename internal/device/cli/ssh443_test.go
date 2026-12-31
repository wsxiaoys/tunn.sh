package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"tunn.sh/internal/edgehttp"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/store"
)

const (
	dialSSH443Env    = "TUNN_SSH_443"
	dialSSH443URLEnv = "TUNN_SSH_443_URL"
)

func deadPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// runStdio feeds msg over an io.Pipe into fn and returns stdout and error.
func runStdio(msg string, fn func(r io.Reader, w io.Writer) error) (string, error) {
	pr, pw := io.Pipe()
	go func() { _, _ = io.WriteString(pw, msg) }()
	var out bytes.Buffer
	err := fn(pr, &out)
	_ = pw.Close()
	_ = pr.Close()
	return out.String(), err
}

// stubSSHG registers a counting ssh -G runner via ssh443.RegisterSSHG for t.
func stubSSHG(t *testing.T, key string) *atomic.Int32 {
	t.Helper()
	var lookups atomic.Int32
	restore := ssh443.RegisterSSHG(func(context.Context, []string, string) ([]byte, error) {
		lookups.Add(1)
		if key == "" {
			return nil, nil
		}
		return []byte("identityfile " + key + "\n"), nil
	})
	t.Cleanup(restore)
	return &lookups
}

func waitChan(t *testing.T, ch <-chan struct{}, timeout time.Duration, msg string) {
	t.Helper()
	if timeout <= 0 {
		select {
		case <-ch:
			return
		default:
			t.Fatal(msg)
		}
	}
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatal(msg)
	}
}

// TestSSH443ProxyPolicy pins off/auto/always fallback selection and lazy identity resolution.
func TestSSH443ProxyPolicy(t *testing.T) {
	idLookups := stubSSHG(t, "/keys/resolved")
	dead := deadPort(t)
	const explicitURL = "ws://127.0.0.1:59999"
	callerSSH := []string{"ssh", "-i", "/keys/caller"}

	for _, tc := range []struct {
		name, mode, url, relay string
		sshCmd                 []string
		wantOK                 bool
		want, forbid           []string
		wantLookups            int32
	}{
		{"off", "off", "", "tunn.sh", nil, false, nil, nil, 0},
		{"auto_default_port", "auto", "", "tunn.sh", callerSSH, true, []string{"_ssh443 --tcp-host", "--tcp-port", "--relay tunn.sh", "-i /keys/caller", "wss://tunn.sh:443"}, nil, 0},
		{"auto_custom_port_no_url", "auto", "", dead, nil, false, nil, nil, 0},
		{"auto_custom_port_url", "auto", explicitURL, dead, nil, true, []string{"_ssh443 --tcp-host", explicitURL}, nil, 0},
		{"always", "always", "", "tunn.sh", callerSSH, true, []string{"_ssh443", "--relay tunn.sh", "wss://tunn.sh:443", "-i /keys/caller"}, []string{"--tcp-host", "/keys/resolved"}, 0},
		{"always_no_explicit_id", "always", "", "tunn.sh", []string{"ssh"}, true, []string{"_ssh443", "--relay tunn.sh", "wss://tunn.sh:443"}, []string{"--tcp-host", " -i "}, 0},
	} {
		idLookups.Store(0)
		t.Setenv(dialSSH443Env, tc.mode)
		t.Setenv(dialSSH443URLEnv, tc.url)
		pc, ok := ssh443Proxy(context.Background(), tc.relay, tc.sshCmd)
		if ok != tc.wantOK {
			t.Fatalf("%s: ssh443Proxy ok=%v (pc=%q), want %v", tc.name, ok, pc, tc.wantOK)
		}
		for _, w := range tc.want {
			if !strings.Contains(pc, w) {
				t.Fatalf("%s: proxy command = %q; missing %q", tc.name, pc, w)
			}
		}
		for _, f := range tc.forbid {
			if strings.Contains(pc, f) {
				t.Fatalf("%s: proxy command = %q; unexpectedly contains %q", tc.name, pc, f)
			}
		}
		if got := idLookups.Load(); got != tc.wantLookups {
			t.Fatalf("%s: ssh -G calls = %d, want %d", tc.name, got, tc.wantLookups)
		}
	}
}

// TestBaseArgsCarriesProxy verifies baseArgs and relayArgs carry
// ProxyCommand=<pc> when proxied and ProxyCommand=none when direct.
func TestBaseArgsCarriesProxy(t *testing.T) {
	t.Parallel()
	const pc = "tunn _ssh443 wss://tunn.sh:443"
	tc := &Transport{relay: "tunn.sh", target: "gpu.tunn", port: "22"}

	for _, c := range []struct {
		name         string
		args         []string
		want, forbid string
	}{
		{"baseArgs_proxied", tc.baseArgs(true, pc), "ProxyCommand=" + pc, ""},
		{"baseArgs_direct", tc.baseArgs(true, ""), "ProxyCommand=none", "_ssh443"},
		{"relayArgs_proxied", tc.relayArgs(pc), "ProxyCommand=" + pc, ""},
		{"relayArgs_direct", tc.relayArgs(""), "ProxyCommand=none", "_ssh443"},
	} {
		if !slices.Contains(c.args, c.want) {
			t.Fatalf("%s = %v; missing %q", c.name, c.args, c.want)
		}
		if c.forbid != "" && slices.ContainsFunc(c.args, func(s string) bool { return strings.Contains(s, c.forbid) }) {
			t.Fatalf("%s unexpectedly carries %q: %v", c.name, c.forbid, c.args)
		}
	}
}

func TestIsRelayTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		relay, target string
		want          bool
	}{
		{"tunn.sh", "tunn.sh", true},
		{"tunn.sh:22", "TUNN.SH", true},
		{"tunn.sh", "tunn.sh.", true},
		{"relay.example.com:2222", "relay.example.com", true},
		{"tunn.sh", "gpu.tunn", false},
		{"", "tunn.sh", false},
		{"tunn.sh", "", false},
	} {
		if got := IsRelayTarget(tc.relay, tc.target, nil); got != tc.want {
			t.Errorf("IsRelayTarget(%q, %q) = %v, want %v", tc.relay, tc.target, got, tc.want)
		}
	}
}

// startSSHEchoTCP listens on loopback, emits an RFC 4253 SSH-2.0 server banner
// upon accept, then echoes prefix+first read and closes.
func startSSHEchoTCP(t *testing.T, prefix string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.WriteString(c, "SSH-2.0-test\r\n")
				var buf [128]byte
				if n, err := c.Read(buf[:]); err == nil || n > 0 {
					_, _ = io.WriteString(c, prefix+string(buf[:n]))
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

// startEchoTCP listens on loopback, echoes prefix+first read, and closes.
func startEchoTCP(t *testing.T, prefix string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var buf [128]byte
				if n, err := c.Read(buf[:]); err == nil || n > 0 {
					_, _ = io.WriteString(c, prefix+string(buf[:n]))
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

func dialAndSplice(backAddr string) func(net.Conn) {
	return func(c net.Conn) {
		defer c.Close()
		back, err := net.Dial("tcp", backAddr)
		if err != nil {
			return
		}
		defer back.Close()
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(back, c)
			_ = back.Close()
			_ = c.Close()
			close(done)
		}()
		_, _ = io.Copy(c, back)
		_ = back.Close()
		_ = c.Close()
		<-done
	}
}

// startTestSSH443Server starts an edgehttp server backed by backAddr and
// returns its ws:// URL and an enrolled ed25519 private key path.
func startTestSSH443Server(t *testing.T, backAddr string) (wsURL, keyPath string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath = filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRoom(store.KeyString(signer.PublicKey())); err != nil {
		t.Fatal(err)
	}
	srv := edgehttp.New(edgehttp.Config{
		Mesh:      mesh.New(st),
		HandleSSH: dialAndSplice(backAddr),
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return "ws" + strings.TrimPrefix(ts.URL, "http"), keyPath
}

func TestDialRelayHost(t *testing.T) {
	directAddr := startSSHEchoTCP(t, "direct:")
	directHost, directPort, _ := net.SplitHostPort(directAddr)
	wsURL, keyPath := startTestSSH443Server(t, startEchoTCP(t, "ws443:"))
	deadAddr := deadPort(t)
	deadHost, deadPortNum, _ := net.SplitHostPort(deadAddr)

	// Middlebox TCP server that completes SYN-ACK and emits HTTP 302 (no SSH- banner).
	portalLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = portalLn.Close() })
	go func() {
		for {
			c, err := portalLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.WriteString(c, "HTTP/1.1 302 Found\r\nLocation: http://portal/\r\n\r\n")
			}(c)
		}
	}()
	portalHost, portalPort, _ := net.SplitHostPort(portalLn.Addr().String())

	for _, tc := range []struct {
		name, mode, url, relay, target, port, msg, wantOut string
		blackhole, wantErr                                 bool
	}{
		{"auto_reachable_tcp", "auto", wsURL, directAddr, directHost, directPort, "hello-direct\n", "SSH-2.0-test\r\ndirect:hello-direct\n", false, false},
		{"auto_captive_portal_tcp", "auto", wsURL, portalLn.Addr().String(), portalHost, portalPort, "hello-portal\n", "ws443:hello-portal\n", false, false},
		{"auto_unreachable_tcp", "auto", wsURL, deadAddr, deadHost, deadPortNum, "hello-fallback\n", "ws443:hello-fallback\n", false, false},
		{"always_skips_tcp", "always", wsURL, directAddr, directHost, directPort, "hello-always\n", "ws443:hello-always\n", false, false},
		{"off_unreachable_tcp", "off", wsURL, deadAddr, deadHost, deadPortNum, "hello-off\n", "", false, true},
		{"auto_custom_port_no_url", "auto", "", deadAddr, deadHost, deadPortNum, "hello-custom\n", "", false, true},
		{"auto_blackholed_22_head_start", "auto", wsURL, "tunn.sh:22", "tunn.sh", "22", "hello-blackhole\n", "ws443:hello-blackhole\n", true, false},
	} {
		t.Setenv(dialSSH443Env, tc.mode)
		t.Setenv(dialSSH443URLEnv, tc.url)

		tcpCanceled := make(chan struct{}, 1)
		var dialTCP func(context.Context, string) (net.Conn, error)
		if tc.blackhole {
			dialTCP = func(ctx context.Context, _ string) (net.Conn, error) {
				<-ctx.Done()
				tcpCanceled <- struct{}{}
				return nil, ctx.Err()
			}
		}

		start := time.Now()
		got, err := runStdio(tc.msg, func(r io.Reader, w io.Writer) error {
			return DialRelayHost(context.Background(), RelayHostConfig{
				Relay: tc.relay, Target: tc.target, Port: tc.port,
				SSH: []string{"ssh", "-i", keyPath}, Stdin: r, Stdout: w, dialTCP: dialTCP,
			})
		})
		elapsed := time.Since(start)

		if tc.wantErr {
			if err == nil {
				t.Fatalf("%s: succeeded (out=%q), want error", tc.name, got)
			}
			continue
		}
		if err != nil || got != tc.wantOut {
			t.Fatalf("%s: DialRelayHost = (%q, %v), want %q", tc.name, got, err, tc.wantOut)
		}
		if tc.blackhole {
			if elapsed < ssh443.SSH443AutoHeadStart*3/4 || elapsed > 1200*time.Millisecond {
				t.Fatalf("%s: fallback elapsed = %v, want ~%v (well under 2s)", tc.name, elapsed, ssh443.SSH443AutoHeadStart)
			}
			waitChan(t, tcpCanceled, time.Second, tc.name+": blackholed :22 dial was not canceled after :443 won")
		}
	}
}

func TestIsRelayTargetWithHostNameOverride(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "ssh_config")
	if err := os.WriteFile(cfgFile, []byte("Host tunn.sh\n  HostName 203.0.113.42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sshCmd := []string{"ssh", "-F", cfgFile}
	if !IsRelayTarget("tunn.sh", "203.0.113.42", sshCmd) {
		t.Fatal("expected IsRelayTarget=true when Target matches ssh -G HostName override")
	}
	if IsRelayTarget("tunn.sh", "box.tunn", sshCmd) {
		t.Fatal("expected IsRelayTarget=false for *.tunn target")
	}
}

// TestNewSSHCLILazyResolution verifies NewTransport performs zero identity work,
// a cancelled context does not poison the cache, and RetireStalePool invalidates lazily.
func TestNewSSHCLILazyResolution(t *testing.T) {
	t.Setenv(dialSSH443Env, "always")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")
	lookups := stubSSHG(t, "/keys/resolved")

	cli := NewTransport(TransportConfig{
		Relay: "tunn.sh", Target: "gpu.tunn", Port: "22", SSH: []string{"ssh", "-i", "/keys/caller"},
	})
	if got := lookups.Load(); got != 0 {
		t.Fatalf("NewTransport performed %d identity lookups, want 0", got)
	}

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if pc := cli.resolveProxyCmd(cctx); pc != "" {
		t.Fatalf("resolveProxyCmd(cancelled) = %q, want empty", pc)
	}

	pc := cli.resolveProxyCmd(context.Background())
	if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "--relay tunn.sh") || !strings.Contains(pc, "-i /keys/caller") {
		t.Fatalf("lazy resolveProxyCmd = %q, want :443 ProxyCommand with --relay and explicit identity", pc)
	}
	if strings.Contains(pc, "/keys/resolved") {
		t.Fatalf("lazy resolveProxyCmd = %q, must not inject resolved default IdentityFile as strict -i", pc)
	}
	if lookups.Load() != 0 {
		t.Fatalf("always resolveProxyCmd invoked ssh -G %d times, want 0", lookups.Load())
	}

	// Result stays cached even if policy env changes, until RetireStalePool invalidates it.
	t.Setenv(dialSSH443Env, "off")
	if pc2 := cli.resolveProxyCmd(context.Background()); pc2 != pc {
		t.Fatalf("cached resolveProxyCmd = %q, want %q", pc2, pc)
	}
	cli.RetireStalePool(time.Now())
	cli.proxyMu.Lock()
	resolvedAfterRetire := cli.proxyResolved
	cli.proxyMu.Unlock()
	if resolvedAfterRetire {
		t.Fatal("RetireStalePool must invalidate cache without synchronously re-resolving")
	}
	if pc3 := cli.resolveProxyCmd(context.Background()); pc3 != "" {
		t.Fatalf("post-retire resolveProxyCmd(off) = %q, want empty", pc3)
	}
}

// TestRetireStalePoolProxyCacheCutoff verifies Transport.RetireStalePool honors
// the before cutoff for the cached proxy decision and resetControlMaster flag,
// while zero before invalidates unconditionally.
func TestRetireStalePoolProxyCacheCutoff(t *testing.T) {
	t.Setenv(dialSSH443Env, "off")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	tr := NewTransport(TransportConfig{
		Relay: "tunn.sh", Target: "gpu.tunn", Port: "22", SSH: []string{"ssh", "-i", "/keys/caller"},
	})
	tr.signal.runtimeDir = shortTempDir(t, "retcut")
	resetFlag := func() bool {
		tr.proxyMu.Lock()
		defer tr.proxyMu.Unlock()
		return tr.resetControlMaster
	}

	if pc := tr.resolveProxyCmd(context.Background()); pc != "" {
		t.Fatalf("initial resolveProxyCmd = %q, want empty", pc)
	}

	// Cutoff BEFORE resolution: cache and resetControlMaster stay untouched.
	t.Setenv(dialSSH443Env, "auto")
	tr.RetireStalePool(time.Now().Add(-time.Hour))
	if resetFlag() || tr.resolveProxyCmd(context.Background()) != "" {
		t.Fatalf("past cutoff unexpectedly invalidated cache or set resetControlMaster=%v", resetFlag())
	}

	// Cutoff AFTER resolution: invalidates cache and sets resetControlMaster.
	tr.RetireStalePool(time.Now().Add(time.Second))
	if !resetFlag() {
		t.Fatal("future cutoff left resetControlMaster = false, want true")
	}
	if pc := tr.resolveProxyCmd(context.Background()); !strings.Contains(pc, "_ssh443 --tcp-host") {
		t.Fatalf("resolveProxyCmd after future cutoff = %q, want _ssh443 --tcp-host ProxyCommand", pc)
	}

	// Zero cutoff: unconditional invalidation.
	t.Setenv(dialSSH443Env, "off")
	tr.RetireStalePool(time.Time{})
	if pc := tr.resolveProxyCmd(context.Background()); pc != "" {
		t.Fatalf("resolveProxyCmd after zero cutoff = %q, want empty", pc)
	}
}

// TestSSH443AlwaysModeUsesIdentityAgentWithoutStrictIdentityFile verifies that
// TUNN_SSH_443=always does not convert `ssh -G`'s default IdentityFile
// (e.g. ~/.ssh/id_rsa) into a strict `-i` flag that would block an agent-only
// IdentityAgent (such as Secretive or 1Password SSH Agent).
func TestSSH443AlwaysModeUsesIdentityAgentWithoutStrictIdentityFile(t *testing.T) {
	backAddr := startEchoTCP(t, "ws443:")
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRoom(store.KeyString(signer.PublicKey())); err != nil {
		t.Fatal(err)
	}
	srv := edgehttp.New(edgehttp.Config{
		Mesh:      mesh.New(st),
		HandleSSH: dialAndSplice(backAddr),
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	// Serve the enrolled key only from a dedicated IdentityAgent socket (no key files on disk).
	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: priv}); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("", "tsock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = agent.ServeAgent(kr, c)
			}(c)
		}
	}()

	t.Setenv(dialSSH443Env, "always")
	t.Setenv(dialSSH443URLEnv, wsURL)
	pc, ok := ssh443Proxy(context.Background(), "tunn.sh", []string{"ssh"})
	if !ok {
		t.Fatal("ssh443Proxy(always) returned ok=false")
	}
	if !strings.Contains(pc, "--relay tunn.sh") || strings.Contains(pc, " -i ") {
		t.Fatalf("ssh443Proxy(always) = %q; want --relay tunn.sh without injected -i", pc)
	}

	// Simulate what `tunn _ssh443 --relay tunn.sh <url>` executes with SSH_AUTH_SOCK=""
	// and `ssh -G` reporting IdentityAgent + default IdentityFile ~/.ssh/id_rsa.
	conn, err := ssh443.DialWithOptions(context.Background(), wsURL, ssh443.DialOptions{
		Relay: "tunn.sh",
		SignerOptions: &ssh443.CallerSignerOptions{
			UserHome: func() (string, error) { return t.TempDir(), nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent " + sock + "\nidentityfile ~/.ssh/id_rsa\n"), nil
			},
		},
	})
	if err != nil {
		t.Fatalf("DialWithOptions(always + IdentityAgent): %v", err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "hello-agent\n"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil && n == 0 {
		t.Fatal(err)
	}
	if got := string(buf[:n]); got != "ws443:hello-agent\n" {
		t.Fatalf("output = %q, want %q", got, "ws443:hello-agent\n")
	}
}

func TestTransportProxyCmdAndSSH443UseTargetConfigHost(t *testing.T) {
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	for _, mode := range []string{"auto", "always"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(dialSSH443Env, mode)
			tr := NewTransport(TransportConfig{
				Relay:  "tunn.sh",
				Target: "gpu.tunn",
				SSH:    []string{"ssh", "-i", "/data/host_ed25519", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"},
			})
			pc := tr.resolveProxyCmd(context.Background())
			if !strings.Contains(pc, "--ssh-host gpu.tunn") {
				t.Fatalf("mode=%s proxyCmd = %q, want --ssh-host gpu.tunn", mode, pc)
			}
			if !strings.Contains(pc, "-i /data/host_ed25519") && !strings.Contains(pc, `-i "/data/host_ed25519"`) {
				t.Fatalf("mode=%s proxyCmd = %q, want forwarded -i /data/host_ed25519", mode, pc)
			}
		})
	}
}

func TestDialRelayHostStillResolvesRelayHost(t *testing.T) {
	var resolvedHosts []string
	restore := ssh443.RegisterSSHG(func(_ context.Context, _ []string, relay string) ([]byte, error) {
		resolvedHosts = append(resolvedHosts, relay)
		return nil, errors.New("stubbed")
	})
	t.Cleanup(restore)

	t.Setenv(dialSSH443Env, "always")
	t.Setenv(dialSSH443URLEnv, "ws://127.0.0.1:1")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = DialRelayHost(ctx, RelayHostConfig{
		Relay:  "tunn.sh",
		Target: "tunn.sh",
		Port:   "22",
		SSH:    []string{"ssh"},
		Stdin:  bytes.NewReader(nil),
		Stdout: io.Discard,
	})
	if len(resolvedHosts) != 1 || resolvedHosts[0] != "tunn.sh" {
		t.Fatalf("DialRelayHost resolvedHosts = %v, want [tunn.sh]", resolvedHosts)
	}
}

// blackholeBannerConn simulates a TCP :22 connection that completes SYN-ACK
// and never sends an SSH banner. When SetReadDeadline is called with a
// non-zero future deadline, it records the deadline and wakes Read promptly
// with os.ErrDeadlineExceeded so tests verify deadline wiring without waiting
// for the full 15s production handshakeTimeout; if no deadline is set, Read
// blocks until Close.
type blackholeBannerConn struct {
	mu           sync.Mutex
	readDeadline time.Time
	deadlineCh   chan struct{}
	closedCh     chan struct{}
	closeOnce    sync.Once
	deadlineOnce sync.Once
}

func newBlackholeBannerConn() *blackholeBannerConn {
	return &blackholeBannerConn{
		deadlineCh: make(chan struct{}),
		closedCh:   make(chan struct{}),
	}
}

func (c *blackholeBannerConn) Read([]byte) (int, error) {
	select {
	case <-c.closedCh:
		return 0, net.ErrClosed
	case <-c.deadlineCh:
		select {
		case <-c.closedCh:
			return 0, net.ErrClosed
		case <-time.After(100 * time.Millisecond):
			return 0, os.ErrDeadlineExceeded
		}
	}
}

func (c *blackholeBannerConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *blackholeBannerConn) Close() error {
	c.closeOnce.Do(func() { close(c.closedCh) })
	return nil
}
func (c *blackholeBannerConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
}
func (c *blackholeBannerConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 22}
}
func (c *blackholeBannerConn) SetDeadline(t time.Time) error    { return c.SetReadDeadline(t) }
func (c *blackholeBannerConn) SetWriteDeadline(time.Time) error { return nil }
func (c *blackholeBannerConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	if !t.IsZero() && c.readDeadline.IsZero() {
		c.readDeadline = t
		c.deadlineOnce.Do(func() { close(c.deadlineCh) })
	}
	c.mu.Unlock()
	return nil
}

// TestDialRelayHostL7BlackholeBannerReadBounded verifies that DialRelayHost
// passed a deadline-less context (as in `tunn dial` via signal.NotifyContext)
// still bounds SSH banner reads via ssh443.ProxyAutoWithOptions's handshake
// deadline when :22 completes SYN-ACK then blackholes and :443 fails fast.
func TestDialRelayHostL7BlackholeBannerReadBounded(t *testing.T) {
	deadWS := "ws://" + deadPort(t)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(dialSSH443Env, "auto")
	t.Setenv(dialSSH443URLEnv, deadWS)

	conn := newBlackholeBannerConn()
	var (
		ctxHadDeadline atomic.Bool
		dialedDeadline atomic.Int64
	)

	done := make(chan error, 1)
	go func() {
		done <- DialRelayHost(context.Background(), RelayHostConfig{
			Relay:  "tunn.sh",
			Target: "tunn.sh",
			Port:   "22",
			SSH:    []string{"ssh", "-i", keyPath},
			Stdin:  bytes.NewReader(nil),
			Stdout: io.Discard,
			dialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
				if dl, ok := ctx.Deadline(); ok {
					ctxHadDeadline.Store(true)
					dialedDeadline.Store(dl.UnixNano())
				}
				return conn, nil
			},
		})
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("DialRelayHost succeeded against blackholed :22 + failed :443, want error")
		}
	case <-time.After(3 * time.Second):
		_ = conn.Close()
		t.Fatal("DialRelayHost hung on L7-blackholed :22 banner read with deadline-less context")
	}

	if !ctxHadDeadline.Load() {
		t.Fatal("DialRelayHost passed a deadline-less context to dialTCP in auto mode")
	}
	conn.mu.Lock()
	rdl := conn.readDeadline
	conn.mu.Unlock()
	if rdl.IsZero() {
		t.Fatal("verifySSHBanner did not set a read deadline on the :22 conn")
	}
	if got, want := rdl.UnixNano(), dialedDeadline.Load(); got != want {
		t.Fatalf("conn read deadline = %v, want ctx deadline %v", rdl, time.Unix(0, want))
	}
}

func TestSyncCmdWithSSHAndSignalIdentityIsolation(t *testing.T) {
	sshCmd := []string{"ssh", "-i", "/data/host_ed25519", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}
	cmd := syncCmdWithSSH("/usr/local/bin/tunn", "tunn.sh", "/cache", "/state", sshCmd)
	joined := strings.Join(cmd.Args, " ")
	for _, want := range []string{"_sync", "--relay tunn.sh", "--ssh-arg ssh", "--ssh-arg -i", "--ssh-arg /data/host_ed25519", "--ssh-arg IdentityAgent=none"} {
		if !strings.Contains(joined, want) {
			t.Errorf("syncCmdWithSSH args = %q, missing %q", joined, want)
		}
	}

	c1 := signalClient{runtimeDir: "/tmp/rt", sshCmd: []string{"ssh"}, home: "/home/dev", hasHome: true, agentSock: "/tmp/a.sock", hasAgent: true}
	c2 := signalClient{runtimeDir: "/tmp/rt", sshCmd: sshCmd, home: "/home/dev", hasHome: true, agentSock: "/tmp/a.sock", hasAgent: true}
	if c1.socketPath("tunn.sh") == c2.socketPath("tunn.sh") {
		t.Fatalf("signal sockets collided across distinct sshCmd identities: %q", c1.socketPath("tunn.sh"))
	}
}

func TestTargetProxyCommandArgs(t *testing.T) {
	sshCmd := []string{"ssh", "-i", "/data/host_ed25519", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}

	t.Run("auto mode uses probe.tunn and forwards -i", func(t *testing.T) {
		t.Setenv(dialSSH443Env, "auto")
		t.Setenv(dialSSH443URLEnv, "")
		args := TargetProxyCommandArgs(context.Background(), "tunn.sh", sshCmd)
		if len(args) != 2 || args[0] != "-o" {
			t.Fatalf("TargetProxyCommandArgs = %#v, want [-o ProxyCommand=...]", args)
		}
		for _, want := range []string{
			"ProxyCommand=",
			"_ssh443",
			"--tcp-host",
			"--relay tunn.sh",
			"--ssh-host probe.tunn",
			"-i /data/host_ed25519",
			"wss://tunn.sh:443",
		} {
			if !strings.Contains(args[1], want) {
				t.Errorf("TargetProxyCommandArgs(auto) = %q, missing %q", args[1], want)
			}
		}
	})

	t.Run("always mode uses direct :443 with probe.tunn", func(t *testing.T) {
		t.Setenv(dialSSH443Env, "always")
		t.Setenv(dialSSH443URLEnv, "")
		args := TargetProxyCommandArgs(context.Background(), "tunn.sh", sshCmd)
		if len(args) != 2 || args[0] != "-o" {
			t.Fatalf("TargetProxyCommandArgs = %#v, want [-o ProxyCommand=...]", args)
		}
		if strings.Contains(args[1], "--tcp-host") {
			t.Errorf("TargetProxyCommandArgs(always) unexpectedly contains --tcp-host: %q", args[1])
		}
		for _, want := range []string{
			"ProxyCommand=",
			"_ssh443",
			"--relay tunn.sh",
			"--ssh-host probe.tunn",
			"-i /data/host_ed25519",
			"wss://tunn.sh:443",
		} {
			if !strings.Contains(args[1], want) {
				t.Errorf("TargetProxyCommandArgs(always) = %q, missing %q", args[1], want)
			}
		}
	})

	t.Run("off mode disables ProxyCommand", func(t *testing.T) {
		t.Setenv(dialSSH443Env, "off")
		t.Setenv(dialSSH443URLEnv, "")
		args := TargetProxyCommandArgs(context.Background(), "tunn.sh", sshCmd)
		if len(args) != 2 || args[0] != "-o" || args[1] != "ProxyCommand=none" {
			t.Fatalf("TargetProxyCommandArgs(off) = %#v, want [-o ProxyCommand=none]", args)
		}
	})

	t.Run("non-22 relay without :443 URL disables ProxyCommand", func(t *testing.T) {
		t.Setenv(dialSSH443Env, "auto")
		t.Setenv(dialSSH443URLEnv, "")
		args := TargetProxyCommandArgs(context.Background(), "relay.example:2222", sshCmd)
		if len(args) != 2 || args[0] != "-o" || args[1] != "ProxyCommand=none" {
			t.Fatalf("TargetProxyCommandArgs(relay:2222) = %#v, want [-o ProxyCommand=none]", args)
		}
	})
}
