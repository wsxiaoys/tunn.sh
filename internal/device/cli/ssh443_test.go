package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// deadPort returns a loopback port nothing is listening on.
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

// The dial fallback policy: off never proxies, always forces :443 directly,
// auto returns the zero-probe Happy Eyeballs `_ssh443 --tcp-host` ProxyCommand
// (zero throwaway TCP dials and zero `ssh -G` calls) whenever a :443 endpoint
// applies, and custom non-22 relays without an explicit URL stay direct.
func TestSSH443ProxyPolicy(t *testing.T) {
	t.Setenv(dialSSH443URLEnv, "")

	var idLookups atomic.Int32
	origResolve := resolveSSHIdentity
	resolveSSHIdentity = func([]string, string, string) string {
		idLookups.Add(1)
		return "/keys/resolved"
	}
	t.Cleanup(func() { resolveSSHIdentity = origResolve })

	t.Setenv(dialSSH443Env, "off")
	if _, ok := ssh443Proxy(context.Background(), "tunn.sh", nil); ok {
		t.Error("\"off\" must not enable the :443 proxy")
	}
	if idLookups.Load() != 0 {
		t.Fatalf("off mode invoked resolveSSHIdentity %d times, want 0", idLookups.Load())
	}

	// auto, default-port relay: returns `_ssh443 --tcp-host` with zero ssh -G lookups.
	t.Setenv(dialSSH443Env, "auto")
	pc, ok := ssh443Proxy(context.Background(), "tunn.sh", []string{"ssh", "-i", "/keys/caller"})
	if !ok {
		t.Fatal("\"auto\" on default-port relay must return _ssh443 --tcp-host ProxyCommand")
	}
	for _, want := range []string{"_ssh443 --tcp-host", "--tcp-port", "--relay tunn.sh", "-i /keys/caller", "wss://tunn.sh:443"} {
		if !strings.Contains(pc, want) {
			t.Fatalf("auto proxy command = %q; missing %q", pc, want)
		}
	}
	if idLookups.Load() != 0 {
		t.Fatalf("auto mode invoked resolveSSHIdentity %d times, want 0 (must stay lazy until :443 dials)", idLookups.Load())
	}

	// auto, custom port and no explicit endpoint: a local/dev relay does not
	// fall back to tunn.sh:443.
	t.Setenv(dialSSH443URLEnv, "")
	if _, ok := ssh443Proxy(context.Background(), deadPort(t), nil); ok {
		t.Error("a custom-port relay without an explicit endpoint must not fall back")
	}

	// auto, custom port with explicit endpoint: returns `_ssh443 --tcp-host` for that URL.
	url := "ws://127.0.0.1:59999"
	t.Setenv(dialSSH443URLEnv, url)
	pc, ok = ssh443Proxy(context.Background(), deadPort(t), nil)
	if !ok || !strings.Contains(pc, "_ssh443 --tcp-host") || !strings.Contains(pc, url) {
		t.Fatalf("auto with explicit URL = %q, %v; want _ssh443 --tcp-host to %s", pc, ok, url)
	}
	if idLookups.Load() != 0 {
		t.Fatalf("auto mode with URL invoked resolveSSHIdentity %d times, want 0", idLookups.Load())
	}

	// always: returns direct :443 ProxyCommand with --relay and only explicit -i
	// flags (must NOT inject resolveSSHIdentity as strict -i, which would block
	// IdentityAgent discovery for Secretive / 1Password / agent-only setups).
	t.Setenv(dialSSH443URLEnv, "")
	t.Setenv(dialSSH443Env, "always")
	pc, ok = ssh443Proxy(context.Background(), "tunn.sh", []string{"ssh", "-i", "/keys/caller"})
	if !ok {
		t.Fatal("\"always\" must enable the :443 proxy")
	}
	if strings.Contains(pc, "--tcp-host") || !strings.Contains(pc, "_ssh443") ||
		!strings.Contains(pc, "--relay tunn.sh") || !strings.Contains(pc, "wss://tunn.sh:443") ||
		!strings.Contains(pc, "-i /keys/caller") {
		t.Fatalf("always proxy command = %q; want direct _ssh443 --relay tunn.sh with explicit identity", pc)
	}
	if strings.Contains(pc, "/keys/resolved") {
		t.Fatalf("always proxy command = %q; must not inject resolved default IdentityFile as strict -i", pc)
	}
	if idLookups.Load() != 0 {
		t.Fatalf("always mode invoked resolveSSHIdentity %d times, want 0", idLookups.Load())
	}

	// always with no explicit -i: emits --relay and zero -i flags so _ssh443
	// resolves IdentityAgent / IdentityFile / cached FP via ResolveCallerSigners.
	pcNoID, ok := ssh443Proxy(context.Background(), "tunn.sh", []string{"ssh"})
	if !ok {
		t.Fatal("\"always\" without explicit -i must enable the :443 proxy")
	}
	if !strings.Contains(pcNoID, "--relay tunn.sh") || strings.Contains(pcNoID, " -i ") {
		t.Fatalf("always proxy command without explicit -i = %q; want --relay tunn.sh and no -i flag", pcNoID)
	}
}

// baseArgs adds the ProxyCommand to every relay ssh invocation when set, and
// explicitly passes ProxyCommand=none when direct so ~/.ssh/config's Host
// <relay> ProxyCommand does not nest another `tunn dial`.
func TestBaseArgsCarriesProxy(t *testing.T) {
	t.Parallel()
	tc := &Transport{relay: "tunn.sh"}
	args := tc.baseArgs(true, "tunn _ssh443 wss://tunn.sh:443")
	if !slices.Contains(args, "ProxyCommand=tunn _ssh443 wss://tunn.sh:443") {
		t.Fatalf("baseArgs = %v; want the ProxyCommand option", args)
	}

	direct := (&Transport{relay: "tunn.sh"}).baseArgs(true, "")
	if !slices.Contains(direct, "ProxyCommand=none") {
		t.Fatalf("direct baseArgs missing ProxyCommand=none: %v", direct)
	}
	if slices.ContainsFunc(direct, func(s string) bool { return strings.Contains(s, "_ssh443") }) {
		t.Fatalf("direct baseArgs unexpectedly carry _ssh443: %v", direct)
	}

	// signalUpstreamArgs matches: ProxyCommand=<pc> when proxied, ProxyCommand=none when direct.
	sigDirect := signalUpstreamArgs("tunn.sh", "")
	if !slices.Contains(sigDirect, "ProxyCommand=none") {
		t.Fatalf("direct signalUpstreamArgs missing ProxyCommand=none: %v", sigDirect)
	}
	sigProxy := signalUpstreamArgs("tunn.sh", "tunn _ssh443 wss://tunn.sh:443")
	if !slices.Contains(sigProxy, "ProxyCommand=tunn _ssh443 wss://tunn.sh:443") {
		t.Fatalf("proxied signalUpstreamArgs = %v; want ProxyCommand", sigProxy)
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

// startEchoTCP listens on a loopback TCP port, reads one newline-terminated
// line, writes prefix+line, and closes the connection.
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
				n, err := c.Read(buf[:])
				if err != nil && n == 0 {
					return
				}
				_, _ = io.WriteString(c, prefix+string(buf[:n]))
			}(c)
		}
	}()
	return ln.Addr().String()
}

// startTestSSH443Server starts an edgehttp server backed by backAddr and
// returns its ws:// URL and the path to an enrolled ed25519 private key file.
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

// dialAndSplice returns a HandleSSH callback that forwards each incoming
// WebSocket net.Conn to a test TCP listener at addr.
func dialAndSplice(addr string) func(net.Conn) {
	return func(c net.Conn) {
		defer c.Close()
		back, err := net.Dial("tcp", addr)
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

func TestDialRelayHost(t *testing.T) {
	directAddr := startEchoTCP(t, "direct:")
	directHost, directPort, _ := net.SplitHostPort(directAddr)

	wsBackAddr := startEchoTCP(t, "ws443:")
	wsURL, keyPath := startTestSSH443Server(t, wsBackAddr)

	deadAddr := deadPort(t)
	deadHost, deadPortNum, _ := net.SplitHostPort(deadAddr)

	runOnce := func(relay, target, port, msg string) (string, error) {
		pr, pw := io.Pipe()
		go func() { _, _ = io.WriteString(pw, msg) }()
		var out bytes.Buffer
		err := DialRelayHost(context.Background(), RelayHostConfig{
			Relay:  relay,
			Target: target,
			Port:   port,
			SSH:    []string{"ssh", "-i", keyPath},
			Stdin:  pr,
			Stdout: &out,
		})
		_ = pw.Close()
		_ = pr.Close()
		return out.String(), err
	}

	// 1. auto + reachable TCP: uses direct TCP, not :443.
	t.Setenv(dialSSH443Env, "auto")
	t.Setenv(dialSSH443URLEnv, wsURL)
	got, err := runOnce(directAddr, directHost, directPort, "hello-direct\n")
	if err != nil {
		t.Fatalf("direct Run: %v", err)
	}
	if got != "direct:hello-direct\n" {
		t.Fatalf("direct output = %q, want %q", got, "direct:hello-direct\n")
	}

	// 2. auto + unreachable TCP: falls back to :443 WebSocket.
	got, err = runOnce(deadAddr, deadHost, deadPortNum, "hello-fallback\n")
	if err != nil {
		t.Fatalf("fallback Run: %v", err)
	}
	if got != "ws443:hello-fallback\n" {
		t.Fatalf("fallback output = %q, want %q", got, "ws443:hello-fallback\n")
	}

	// 3. always + reachable TCP: skips direct TCP and goes straight to :443.
	t.Setenv(dialSSH443Env, "always")
	got, err = runOnce(directAddr, directHost, directPort, "hello-always\n")
	if err != nil {
		t.Fatalf("always Run: %v", err)
	}
	if got != "ws443:hello-always\n" {
		t.Fatalf("always output = %q, want %q", got, "ws443:hello-always\n")
	}

	// 4. off + unreachable TCP: fails directly without using :443.
	t.Setenv(dialSSH443Env, "off")
	got, err = runOnce(deadAddr, deadHost, deadPortNum, "hello-off\n")
	if err == nil {
		t.Fatalf("off with dead TCP succeeded (out=%q), want error", got)
	}

	// 5. auto + custom non-22 port without TUNN_SSH_443_URL: does not fall back.
	t.Setenv(dialSSH443Env, "auto")
	t.Setenv(dialSSH443URLEnv, "")
	got, err = runOnce(deadAddr, deadHost, deadPortNum, "hello-custom\n")
	if err == nil {
		t.Fatalf("custom port without URL succeeded (out=%q), want error", got)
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

// TestSSH443CLIRefreshesProxyOnRoam verifies that a desktop Transport caches
// its ProxyCommand lazily and refreshes it after RetireStalePool when policy
// changes (e.g. off -> auto -> always -> off).
func TestSSH443CLIRefreshesProxyOnRoam(t *testing.T) {
	t.Setenv(dialSSH443Env, "off")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	cli := NewTransport(TransportConfig{
		Relay:  "tunn.sh",
		Target: "gpu.tunn",
		Port:   "22",
		SSH:    []string{"ssh", "-i", "/keys/caller"},
	})

	// Initially off -> direct (ProxyCommand=none).
	pc := cli.resolveProxyCmd(context.Background())
	if args := cli.baseArgs(false, pc); !slices.Contains(args, "ProxyCommand=none") {
		t.Fatalf("initial baseArgs = %v, want ProxyCommand=none", args)
	}
	if args := cli.relayArgs(pc); !slices.Contains(args, "ProxyCommand=none") {
		t.Fatalf("initial relayArgs = %v, want ProxyCommand=none", args)
	}

	// Switch to auto and invalidate via RetireStalePool.
	t.Setenv(dialSSH443Env, "auto")
	cli.RetireStalePool(time.Now())

	hasAutoProxy := func(args []string) bool {
		return slices.ContainsFunc(args, func(s string) bool {
			return strings.HasPrefix(s, "ProxyCommand=") && strings.Contains(s, "_ssh443 --tcp-host") && strings.Contains(s, "wss://tunn.sh:443")
		})
	}
	pc = cli.resolveProxyCmd(context.Background())
	if args := cli.baseArgs(false, pc); !hasAutoProxy(args) {
		t.Fatalf("post-roam baseArgs = %v, want _ssh443 --tcp-host ProxyCommand", args)
	}
	if args := cli.relayArgs(pc); !hasAutoProxy(args) {
		t.Fatalf("post-roam relayArgs = %v, want _ssh443 --tcp-host ProxyCommand", args)
	}

	// Switch back to off and invalidate via RetireStalePool.
	t.Setenv(dialSSH443Env, "off")
	cli.RetireStalePool(time.Now())
	pc = cli.resolveProxyCmd(context.Background())
	if args := cli.baseArgs(false, pc); !slices.Contains(args, "ProxyCommand=none") {
		t.Fatalf("restored baseArgs = %v, want ProxyCommand=none", args)
	}
}

// TestNewSSHCLILazyResolution verifies that constructing a Transport does zero
// identity/proxy work, that a cancelled context does not poison the cache, and
// that the ABA generation guard discards a stale pre-roam lookup.
func TestNewSSHCLILazyResolution(t *testing.T) {
	t.Setenv(dialSSH443Env, "always")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	var lookups atomic.Int32
	origResolve := resolveSSHIdentity
	resolveSSHIdentity = func([]string, string, string) string {
		lookups.Add(1)
		return "/keys/resolved"
	}
	t.Cleanup(func() { resolveSSHIdentity = origResolve })

	cli := NewTransport(TransportConfig{
		Relay:  "tunn.sh",
		Target: "gpu.tunn",
		Port:   "22",
		SSH:    []string{"ssh", "-i", "/keys/caller"},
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

// TestDialRelayHostAutoBlackholed22FallsBackAtHeadStart verifies that in auto
// mode on a silently blackholed :22, DialRelayHost starts :443 after
// ssh443.SSH443AutoHeadStart (~250ms) rather than stalling for 2s, cancels the
// stalled :22 dial, and still prefers :22 when :22 answers promptly.
func TestDialRelayHostAutoBlackholed22FallsBackAtHeadStart(t *testing.T) {
	wsBackAddr := startEchoTCP(t, "ws443:")
	wsURL, keyPath := startTestSSH443Server(t, wsBackAddr)

	t.Setenv(dialSSH443Env, "auto")
	t.Setenv(dialSSH443URLEnv, wsURL)

	tcpCanceled := make(chan struct{}, 1)
	pr, pw := io.Pipe()
	go func() { _, _ = io.WriteString(pw, "hello-blackhole\n") }()
	var out bytes.Buffer
	start := time.Now()
	err := DialRelayHost(context.Background(), RelayHostConfig{
		Relay:  "tunn.sh:22",
		Target: "tunn.sh",
		Port:   "22",
		SSH:    []string{"ssh", "-i", keyPath},
		Stdin:  pr,
		Stdout: &out,
		dialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
			<-ctx.Done()
			tcpCanceled <- struct{}{}
			return nil, ctx.Err()
		},
	})
	elapsed := time.Since(start)
	_ = pw.Close()
	_ = pr.Close()
	if err != nil {
		t.Fatalf("DialRelayHost(blackholed :22): %v", err)
	}
	if out.String() != "ws443:hello-blackhole\n" {
		t.Fatalf("output = %q, want %q", out.String(), "ws443:hello-blackhole\n")
	}
	if elapsed < ssh443.SSH443AutoHeadStart*3/4 || elapsed > 1200*time.Millisecond {
		t.Fatalf("fallback elapsed = %v, want ~%v (well under 2s)", elapsed, ssh443.SSH443AutoHeadStart)
	}
	select {
	case <-tcpCanceled:
	case <-time.After(time.Second):
		t.Fatal("blackholed :22 dial was not canceled after :443 won")
	}

	directAddr := startEchoTCP(t, "direct:")
	directHost, directPort, _ := net.SplitHostPort(directAddr)
	pr2, pw2 := io.Pipe()
	go func() { _, _ = io.WriteString(pw2, "hello-fast22\n") }()
	var out2 bytes.Buffer
	err = DialRelayHost(context.Background(), RelayHostConfig{
		Relay:  directAddr,
		Target: directHost,
		Port:   directPort,
		SSH:    []string{"ssh", "-i", keyPath},
		Stdin:  pr2,
		Stdout: &out2,
	})
	_ = pw2.Close()
	_ = pr2.Close()
	if err != nil {
		t.Fatalf("DialRelayHost(prompt :22): %v", err)
	}
	if out2.String() != "direct:hello-fast22\n" {
		t.Fatalf("output = %q, want %q", out2.String(), "direct:hello-fast22\n")
	}
}

// TestProxySSH443AutoHappyEyeballs verifies true Happy Eyeballs in `tunn _ssh443 --tcp-host`:
//  1. Fast :22 wins with a single TCP dial (zero throwaway sockets), zero :443
//     dials, and zero `ssh -G` identity lookups.
//  2. Slow :22 (> 250ms head start) is NOT hard-canceled at 250ms: it races
//     concurrently against :443 and still wins when it finishes first, canceling :443.
//  3. Blackholed :22 falls back to :443 after the 250ms head start, lazily
//     resolving SSH identity only when :443 runs, and cancels :22 once :443 wins.
//  4. Fast-failing :22 (refused/RST) starts :443 immediately without waiting 250ms.
func TestProxySSH443AutoHappyEyeballs(t *testing.T) {
	directAddr := startEchoTCP(t, "direct:")
	directHost, directPort, _ := net.SplitHostPort(directAddr)
	wsBackAddr := startEchoTCP(t, "ws443:")
	wsURL, keyPath := startTestSSH443Server(t, wsBackAddr)

	var idLookups atomic.Int32
	origResolve := resolveSSHIdentity
	resolveSSHIdentity = func([]string, string, string) string {
		idLookups.Add(1)
		return keyPath
	}
	t.Cleanup(func() { resolveSSHIdentity = origResolve })

	// 1. Fast :22: single TCP dial, zero WS dials, zero resolveSSHIdentity calls.
	{
		var tcpDials, wsDials atomic.Int32
		pr, pw := io.Pipe()
		go func() { _, _ = io.WriteString(pw, "fast22\n") }()
		var out bytes.Buffer
		err := ProxySSH443Auto(context.Background(), SSH443AutoConfig{
			Relay:  directAddr,
			Target: directHost,
			Port:   directPort,
			WSURL:  wsURL,
			Stdin:  pr,
			Stdout: &out,
			dialTCP: func(ctx context.Context, addr string) (net.Conn, error) {
				tcpDials.Add(1)
				return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			},
			dialWS: func(ctx context.Context, url string, ids []string) (net.Conn, error) {
				wsDials.Add(1)
				return ssh443.DialWithIdentities(ctx, url, ids)
			},
		})
		_ = pw.Close()
		_ = pr.Close()
		if err != nil {
			t.Fatalf("fast :22 ProxySSH443Auto: %v", err)
		}
		if out.String() != "direct:fast22\n" {
			t.Fatalf("fast :22 output = %q, want direct:fast22\n", out.String())
		}
		if tcpDials.Load() != 1 || wsDials.Load() != 0 || idLookups.Load() != 0 {
			t.Fatalf("fast :22 counts: tcpDials=%d wsDials=%d idLookups=%d, want 1/0/0",
				tcpDials.Load(), wsDials.Load(), idLookups.Load())
		}
	}

	// 2. Slow :22 (320ms > 250ms head start) vs blocked :443: :22 is NOT
	// canceled at 250ms and wins with a single TCP socket while canceling :443.
	{
		var tcpDials atomic.Int32
		wsStarted := make(chan struct{}, 1)
		wsCanceled := make(chan struct{}, 1)
		pr, pw := io.Pipe()
		go func() { _, _ = io.WriteString(pw, "slow22\n") }()
		var out bytes.Buffer
		err := ProxySSH443Auto(context.Background(), SSH443AutoConfig{
			Relay:  directAddr,
			Target: directHost,
			Port:   directPort,
			WSURL:  wsURL,
			Stdin:  pr,
			Stdout: &out,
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
		_ = pw.Close()
		_ = pr.Close()
		if err != nil {
			t.Fatalf("slow :22 ProxySSH443Auto: %v", err)
		}
		if out.String() != "direct:slow22\n" {
			t.Fatalf("slow :22 output = %q, want direct:slow22\n", out.String())
		}
		if tcpDials.Load() != 1 {
			t.Fatalf("slow :22 tcpDials = %d, want 1 (zero throwaway sockets)", tcpDials.Load())
		}
		select {
		case <-wsStarted:
		default:
			t.Fatal("expected :443 to have started concurrently after 250ms head start")
		}
		select {
		case <-wsCanceled:
		case <-time.After(time.Second):
			t.Fatal(":443 dial was not canceled after slow :22 won")
		}
	}

	// 3. Blackholed :22: :443 starts at ~250ms, resolves identity lazily, wins, cancels :22.
	{
		idLookups.Store(0)
		tcpCanceled := make(chan struct{}, 1)
		pr, pw := io.Pipe()
		go func() { _, _ = io.WriteString(pw, "bh22\n") }()
		var out bytes.Buffer
		start := time.Now()
		err := ProxySSH443Auto(context.Background(), SSH443AutoConfig{
			Relay:  "tunn.sh",
			Target: "tunn.sh",
			Port:   "22",
			WSURL:  wsURL,
			Stdin:  pr,
			Stdout: &out,
			dialTCP: func(ctx context.Context, _ string) (net.Conn, error) {
				<-ctx.Done()
				tcpCanceled <- struct{}{}
				return nil, ctx.Err()
			},
		})
		elapsed := time.Since(start)
		_ = pw.Close()
		_ = pr.Close()
		if err != nil {
			t.Fatalf("blackholed :22 ProxySSH443Auto: %v", err)
		}
		if out.String() != "ws443:bh22\n" {
			t.Fatalf("blackholed :22 output = %q, want ws443:bh22\n", out.String())
		}
		if idLookups.Load() != 1 {
			t.Fatalf("blackholed :22 idLookups = %d, want 1 (lazy resolution on :443 path)", idLookups.Load())
		}
		if elapsed < ssh443.SSH443AutoHeadStart*3/4 || elapsed > 1200*time.Millisecond {
			t.Fatalf("blackholed :22 elapsed = %v, want ~%v", elapsed, ssh443.SSH443AutoHeadStart)
		}
		select {
		case <-tcpCanceled:
		case <-time.After(time.Second):
			t.Fatal("blackholed :22 was not canceled after :443 won")
		}
	}

	// 4. Fast-failing :22: :443 starts immediately without waiting 250ms.
	{
		deadAddr := deadPort(t)
		dh, dp, _ := net.SplitHostPort(deadAddr)
		pr, pw := io.Pipe()
		go func() { _, _ = io.WriteString(pw, "rst22\n") }()
		var out bytes.Buffer
		start := time.Now()
		err := ProxySSH443Auto(context.Background(), SSH443AutoConfig{
			Relay:      deadAddr,
			Target:     dh,
			Port:       dp,
			WSURL:      wsURL,
			Identities: []string{keyPath},
			Stdin:      pr,
			Stdout:     &out,
		})
		elapsed := time.Since(start)
		_ = pw.Close()
		_ = pr.Close()
		if err != nil {
			t.Fatalf("fast-fail :22 ProxySSH443Auto: %v", err)
		}
		if out.String() != "ws443:rst22\n" {
			t.Fatalf("fast-fail :22 output = %q, want ws443:rst22\n", out.String())
		}
		if elapsed >= ssh443.SSH443AutoHeadStart {
			t.Fatalf("fast-fail :22 elapsed = %v, want immediate fallback (< %v)", elapsed, ssh443.SSH443AutoHeadStart)
		}
	}
}

// TestRetireStalePoolProxyCacheCutoff verifies that Transport.RetireStalePool
// honors the before cutoff for the cached proxy decision and resetControlMaster
// flag, while zero before invalidates unconditionally.
func TestRetireStalePoolProxyCacheCutoff(t *testing.T) {
	t.Setenv(dialSSH443Env, "off")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	tr := NewTransport(TransportConfig{
		Relay:  "tunn.sh",
		Target: "gpu.tunn",
		Port:   "22",
		SSH:    []string{"ssh", "-i", "/keys/caller"},
	})
	tr.signal.runtimeDir = shortTempDir(t, "retcut")

	if pc := tr.resolveProxyCmd(context.Background()); pc != "" {
		t.Fatalf("initial resolveProxyCmd = %q, want empty", pc)
	}

	// Cutoff BEFORE resolution: cache and resetControlMaster must stay untouched.
	t.Setenv(dialSSH443Env, "auto")
	tr.RetireStalePool(time.Now().Add(-time.Hour))
	tr.proxyMu.Lock()
	resetAfterOld := tr.resetControlMaster
	tr.proxyMu.Unlock()
	if resetAfterOld {
		t.Fatal("RetireStalePool(past cutoff) set resetControlMaster = true, want false")
	}
	if pc := tr.resolveProxyCmd(context.Background()); pc != "" {
		t.Fatalf("resolveProxyCmd after past cutoff = %q, want cached empty", pc)
	}

	// Cutoff AFTER resolution: invalidates cache and sets resetControlMaster.
	tr.RetireStalePool(time.Now().Add(time.Second))
	tr.proxyMu.Lock()
	resetAfterNew := tr.resetControlMaster
	tr.proxyMu.Unlock()
	if !resetAfterNew {
		t.Fatal("RetireStalePool(future cutoff) left resetControlMaster = false, want true")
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
		Relay:    "tunn.sh",
		StateDir: t.TempDir(),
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
