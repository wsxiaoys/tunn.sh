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

// stubResolveSSHIdentity stubs resolveSSHIdentity for t and returns a call counter.
func stubResolveSSHIdentity(t *testing.T, key string) *atomic.Int32 {
	t.Helper()
	var lookups atomic.Int32
	orig := resolveSSHIdentity
	resolveSSHIdentity = func([]string, string, string) string {
		lookups.Add(1)
		return key
	}
	t.Cleanup(func() { resolveSSHIdentity = orig })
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
	idLookups := stubResolveSSHIdentity(t, "/keys/resolved")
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
			t.Fatalf("%s: resolveSSHIdentity calls = %d, want %d", tc.name, got, tc.wantLookups)
		}
	}
}

// TestBaseArgsCarriesProxy verifies baseArgs, relayArgs, and signalUpstreamArgs
// carry ProxyCommand=<pc> when proxied and ProxyCommand=none when direct.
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
		{"signalUpstreamArgs_proxied", signalUpstreamArgs("tunn.sh", pc), "ProxyCommand=" + pc, ""},
		{"signalUpstreamArgs_direct", signalUpstreamArgs("tunn.sh", ""), "ProxyCommand=none", "_ssh443"},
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
	lookups := stubResolveSSHIdentity(t, "/keys/resolved")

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
		t.Fatalf("always resolveProxyCmd invoked resolveSSHIdentity %d times, want 0", lookups.Load())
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

// TestProxySSH443AutoHappyEyeballs verifies true Happy Eyeballs in `tunn _ssh443 --tcp-host`:
// fast :22 (single dial, zero WS/identity), slow :22 (>250ms wins & cancels :443),
// blackholed :22 (falls back at ~250ms, lazy identity, cancels :22), and fast-fail :22.
func TestProxySSH443AutoHappyEyeballs(t *testing.T) {
	directAddr := startSSHEchoTCP(t, "direct:")
	directHost, directPort, _ := net.SplitHostPort(directAddr)
	wsURL, keyPath := startTestSSH443Server(t, startEchoTCP(t, "ws443:"))
	idLookups := stubResolveSSHIdentity(t, keyPath)

	runAuto := func(msg string, cfg SSH443AutoConfig) (string, time.Duration, error) {
		start := time.Now()
		out, err := runStdio(msg, func(r io.Reader, w io.Writer) error {
			cfg.Stdin, cfg.Stdout = r, w
			return ProxySSH443Auto(context.Background(), cfg)
		})
		return out, time.Since(start), err
	}

	// 1. Fast :22: single TCP dial, zero WS dials, zero resolveSSHIdentity calls.
	var tcpDials, wsDials atomic.Int32
	out, _, err := runAuto("fast22\n", SSH443AutoConfig{
		Relay: directAddr, Target: directHost, Port: directPort, WSURL: wsURL,
		dialTCP: func(ctx context.Context, addr string) (net.Conn, error) {
			tcpDials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
		dialWS: func(ctx context.Context, url string, ids []string) (net.Conn, error) {
			wsDials.Add(1)
			return ssh443.DialWithOptions(ctx, url, ssh443.DialOptions{Identities: ids})
		},
	})
	if err != nil || out != "SSH-2.0-test\r\ndirect:fast22\n" || tcpDials.Load() != 1 || wsDials.Load() != 0 || idLookups.Load() != 0 {
		t.Fatalf("fast :22 = (%q, %v) counts=%d/%d/%d, want SSH-2.0-test\\r\\ndirect:fast22\\n 1/0/0", out, err, tcpDials.Load(), wsDials.Load(), idLookups.Load())
	}

	// 2. Slow :22 (320ms > 250ms head start) vs blocked :443: :22 wins and cancels :443.
	tcpDials.Store(0)
	wsStarted, wsCanceled := make(chan struct{}, 1), make(chan struct{}, 1)
	out, _, err = runAuto("slow22\n", SSH443AutoConfig{
		Relay: directAddr, Target: directHost, Port: directPort, WSURL: wsURL,
		dialTCP: func(ctx context.Context, addr string) (net.Conn, error) {
			tcpDials.Add(1)
			select {
			case <-time.After(ssh443.SSH443AutoHeadStart + 80*time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
		dialWS: func(ctx context.Context, _ string, _ []string) (net.Conn, error) {
			wsStarted <- struct{}{}
			<-ctx.Done()
			wsCanceled <- struct{}{}
			return nil, ctx.Err()
		},
	})
	if err != nil || out != "SSH-2.0-test\r\ndirect:slow22\n" || tcpDials.Load() != 1 {
		t.Fatalf("slow :22 = (%q, %v) tcpDials=%d, want SSH-2.0-test\\r\\ndirect:slow22\\n 1", out, err, tcpDials.Load())
	}
	waitChan(t, wsStarted, 0, "expected :443 to have started concurrently after 250ms head start")
	waitChan(t, wsCanceled, time.Second, ":443 dial was not canceled after slow :22 won")

	// 3. Blackholed :22: :443 starts at ~250ms, resolves identity lazily, wins, cancels :22.
	idLookups.Store(0)
	tcpCanceled := make(chan struct{}, 1)
	out, elapsed, err := runAuto("bh22\n", SSH443AutoConfig{
		Relay: "tunn.sh", Target: "tunn.sh", Port: "22", WSURL: wsURL,
		dialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
			<-ctx.Done()
			tcpCanceled <- struct{}{}
			return nil, ctx.Err()
		},
	})
	if err != nil || out != "ws443:bh22\n" || idLookups.Load() != 1 {
		t.Fatalf("blackholed :22 = (%q, %v) idLookups=%d, want ws443:bh22\\n 1", out, err, idLookups.Load())
	}
	if elapsed < ssh443.SSH443AutoHeadStart*3/4 || elapsed > 1200*time.Millisecond {
		t.Fatalf("blackholed :22 elapsed = %v, want ~%v", elapsed, ssh443.SSH443AutoHeadStart)
	}
	waitChan(t, tcpCanceled, time.Second, "blackholed :22 was not canceled after :443 won")

	// 4. Fast-failing :22: :443 starts immediately without waiting 250ms.
	deadAddr := deadPort(t)
	dh, dp, _ := net.SplitHostPort(deadAddr)
	out, elapsed, err = runAuto("rst22\n", SSH443AutoConfig{
		Relay: deadAddr, Target: dh, Port: dp, WSURL: wsURL, Identities: []string{keyPath},
	})
	if err != nil || out != "ws443:rst22\n" || elapsed >= ssh443.SSH443AutoHeadStart {
		t.Fatalf("fast-fail :22 = (%q, %v, %v), want ws443:rst22\\n < %v", out, err, elapsed, ssh443.SSH443AutoHeadStart)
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

	origResolve := resolveSSHIdentity
	resolveSSHIdentity = func([]string, string, string) string {
		return filepath.Join(t.TempDir(), "id_rsa") // non-existent default IdentityFile from ssh -G
	}
	t.Cleanup(func() { resolveSSHIdentity = origResolve })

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

// blackholeCloseWriteConn simulates a *net.TCPConn on a silently blackholed
// path: CloseWrite() returns nil (TCP FIN-WAIT-1) without unblocking Read,
// whereas Close() immediately unblocks Read with net.ErrClosed.
type blackholeCloseWriteConn struct {
	mu          sync.Mutex
	written     bytes.Buffer
	closeWrites atomic.Int32
	closed      atomic.Bool
	closedCh    chan struct{}
	readEntered chan struct{}
	enterOnce   sync.Once
}

func newBlackholeCloseWriteConn() *blackholeCloseWriteConn {
	return &blackholeCloseWriteConn{
		closedCh:    make(chan struct{}),
		readEntered: make(chan struct{}),
	}
}

func (c *blackholeCloseWriteConn) Read([]byte) (int, error) {
	c.enterOnce.Do(func() { close(c.readEntered) })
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

func (c *blackholeCloseWriteConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *blackholeCloseWriteConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *blackholeCloseWriteConn) SetDeadline(time.Time) error      { return nil }
func (c *blackholeCloseWriteConn) SetReadDeadline(time.Time) error  { return nil }
func (c *blackholeCloseWriteConn) SetWriteDeadline(time.Time) error { return nil }

// TestSpliceRelayConnBlackholeExitsOnStdinEOF verifies that spliceRelayConn
// closes the underlying transport immediately on stdin EOF instead of calling
// CloseWrite(), preventing `_ssh443` from hanging in FIN-WAIT-1 on a blackholed
// TCP socket after OpenSSH exits.
func TestSpliceRelayConnBlackholeExitsOnStdinEOF(t *testing.T) {
	t.Parallel()

	t.Run("fake_blackhole_with_CloseWrite", func(t *testing.T) {
		t.Parallel()
		conn := newBlackholeCloseWriteConn()
		var stdout bytes.Buffer

		done := make(chan error, 1)
		go func() {
			done <- spliceRelayConn(context.Background(), conn, strings.NewReader("ssh-disconnect"), &stdout)
		}()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("spliceRelayConn returned %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			_ = conn.Close()
			t.Fatal("spliceRelayConn hung after stdin EOF on blackholed conn")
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

		// Accept and hold the peer socket open silently (never writing or
		// closing) so CloseWrite() alone would leave io.Copy(stdout, conn)
		// blocked indefinitely.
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
			done <- spliceRelayConn(context.Background(), client, stdinR, &stdout)
		}()

		// Simulate OpenSSH closing ProxyCommand stdin after keepalive timeout.
		_ = stdinW.Close()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("spliceRelayConn on silent TCP peer returned %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			_ = client.Close()
			t.Fatal("spliceRelayConn hung after stdin EOF on silent *net.TCPConn")
		}
	})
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

func TestProxySSH443AutoResolvesConfigHostNotRelay(t *testing.T) {
	var resolvedHosts []string
	origResolve := resolveSSHIdentity
	resolveSSHIdentity = func(_ []string, host, port string) string {
		resolvedHosts = append(resolvedHosts, host+"|"+port)
		return "/data/host_ed25519"
	}
	t.Cleanup(func() { resolveSSHIdentity = origResolve })

	var gotWSIDs []string
	err := ProxySSH443Auto(context.Background(), SSH443AutoConfig{
		Relay:      "tunn.sh",
		ConfigHost: "gpu.tunn",
		Target:     "tunn.sh",
		Port:       "22",
		WSURL:      "wss://tunn.sh:443",
		Stdin:      bytes.NewReader(nil),
		Stdout:     io.Discard,
		dialTCP: func(_ context.Context, _ string) (net.Conn, error) {
			return nil, errors.New("tcp blocked")
		},
		dialWS: func(_ context.Context, _ string, ids []string) (net.Conn, error) {
			gotWSIDs = append([]string(nil), ids...)
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	})
	if err != nil {
		t.Fatalf("ProxySSH443Auto: %v", err)
	}
	if len(resolvedHosts) != 1 || resolvedHosts[0] != "gpu.tunn|" {
		t.Fatalf("resolvedHosts = %v, want [gpu.tunn|]", resolvedHosts)
	}
	if len(gotWSIDs) != 1 || gotWSIDs[0] != "/data/host_ed25519" {
		t.Fatalf("gotWSIDs = %v, want [/data/host_ed25519]", gotWSIDs)
	}
}

func TestDialRelayHostStillResolvesRelayHost(t *testing.T) {
	var resolvedHosts []string
	origResolve := resolveSSHIdentity
	resolveSSHIdentity = func(_ []string, host, port string) string {
		resolvedHosts = append(resolvedHosts, host+"|"+port)
		return ""
	}
	t.Cleanup(func() { resolveSSHIdentity = origResolve })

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
	if len(resolvedHosts) != 1 || resolvedHosts[0] != "tunn.sh|22" {
		t.Fatalf("DialRelayHost resolvedHosts = %v, want [tunn.sh|22]", resolvedHosts)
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
