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

// The dial fallback policy: off never proxies, always always does, and auto
// proxies only when a direct :22 connect fails.
func TestSSH443ProxyPolicy(t *testing.T) {
	t.Setenv(dialSSH443URLEnv, "")

	t.Setenv(dialSSH443Env, "off")
	if _, ok := ssh443Proxy(context.Background(), "tunn.sh", nil); ok {
		t.Error("\"off\" must not enable the :443 proxy")
	}

	t.Setenv(dialSSH443Env, "always")
	pc, ok := ssh443Proxy(context.Background(), "tunn.sh", []string{"ssh", "-i", "/keys/caller"})
	if !ok {
		t.Fatal("\"always\" must enable the :443 proxy")
	}
	if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "wss://tunn.sh:443") ||
		!strings.Contains(pc, "-i /keys/caller") {
		t.Fatalf("proxy command = %q; want the bridge, the :443 url and the identity", pc)
	}

	// auto, relay :22 reachable: no proxy.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	t.Setenv(dialSSH443Env, "auto")
	if _, ok := ssh443Proxy(context.Background(), ln.Addr().String(), nil); ok {
		t.Error("auto must not fall back while :22 is reachable")
	}

	// auto, custom port and no explicit endpoint: a local/dev relay does not
	// fall back to tunn.sh:443.
	t.Setenv(dialSSH443URLEnv, "")
	if _, ok := ssh443Proxy(context.Background(), deadPort(t), nil); ok {
		t.Error("a custom-port relay without an explicit endpoint must not fall back")
	}

	// auto, :22 unreachable, explicit endpoint: fall back.
	url := "ws://127.0.0.1:59999"
	t.Setenv(dialSSH443URLEnv, url)
	pc, ok = ssh443Proxy(context.Background(), deadPort(t), nil)
	if !ok || !strings.Contains(pc, url) {
		t.Fatalf("auto with a dead :22 = %q, %v; want a proxy to %s", pc, ok, url)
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

// TestSSH443CLIRefreshesProxyOnRoam verifies that a desktop Transport initialized
// when :22 is reachable starts direct (ProxyCommand=none), and after roaming to
// a :22-unreachable network (RetireStalePool) refreshes its ProxyCommand to use
// :443 — and switches back to direct when :22 becomes reachable again.
func TestSSH443CLIRefreshesProxyOnRoam(t *testing.T) {
	t.Setenv(dialSSH443Env, "auto")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	var reachable22 atomic.Bool
	reachable22.Store(true)
	origProbe := probeRelay22
	probeRelay22 = func(context.Context, string) bool { return reachable22.Load() }
	t.Cleanup(func() { probeRelay22 = origProbe })

	cli := NewTransport(TransportConfig{
		Relay:  "tunn.sh",
		Target: "gpu.tunn",
		Port:   "22",
		SSH:    []string{"ssh", "-i", "/keys/caller"},
	})

	// Initially :22 is reachable -> direct (ProxyCommand=none).
	pc := cli.resolveProxyCmd(context.Background())
	if args := cli.baseArgs(false, pc); !slices.Contains(args, "ProxyCommand=none") {
		t.Fatalf("initial baseArgs = %v, want ProxyCommand=none", args)
	}
	if args := cli.relayArgs(pc); !slices.Contains(args, "ProxyCommand=none") {
		t.Fatalf("initial relayArgs = %v, want ProxyCommand=none", args)
	}

	// Roam to a :443-only network where :22 is unreachable.
	reachable22.Store(false)
	retirer, ok := any(cli).(interface{ RetireStalePool(time.Time) })
	if !ok {
		t.Fatal("Transport does not implement RetireStalePool")
	}
	retirer.RetireStalePool(time.Now())

	hasProxy := func(args []string) bool {
		return slices.ContainsFunc(args, func(s string) bool {
			return strings.HasPrefix(s, "ProxyCommand=") && strings.Contains(s, "_ssh443") && strings.Contains(s, "wss://tunn.sh:443")
		})
	}
	pc = cli.resolveProxyCmd(context.Background())
	if args := cli.baseArgs(false, pc); !hasProxy(args) {
		t.Fatalf("post-roam baseArgs = %v, want :443 ProxyCommand", args)
	}
	if args := cli.relayArgs(pc); !hasProxy(args) {
		t.Fatalf("post-roam relayArgs = %v, want :443 ProxyCommand", args)
	}

	// Roam back to a network where :22 is reachable again.
	reachable22.Store(true)
	retirer.RetireStalePool(time.Now())
	pc = cli.resolveProxyCmd(context.Background())
	if args := cli.baseArgs(false, pc); !slices.Contains(args, "ProxyCommand=none") {
		t.Fatalf("restored baseArgs = %v, want ProxyCommand=none", args)
	}
	if args := cli.relayArgs(pc); !slices.Contains(args, "ProxyCommand=none") {
		t.Fatalf("restored relayArgs = %v, want ProxyCommand=none", args)
	}
}

// TestNewSSHCLILazyProbe verifies that constructing an sshCLI does not probe
// TCP :22 (so warm LAN 0-RTT and mDNS discovery are never stalled by a :22
// blackhole), that cancellation during the lazy probe is honored without
// caching a stale result, and that lazy resolution falls back to :443 when :22
// is unreachable.
func TestNewSSHCLILazyProbe(t *testing.T) {
	t.Setenv(dialSSH443Env, "auto")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	var probes atomic.Int32
	origProbe := probeRelay22
	probeRelay22 = func(ctx context.Context, _ string) bool {
		probes.Add(1)
		if ctx.Err() != nil {
			return false
		}
		return false
	}
	t.Cleanup(func() { probeRelay22 = origProbe })

	cli := NewTransport(TransportConfig{
		Relay:  "tunn.sh",
		Target: "gpu.tunn",
		Port:   "22",
		SSH:    []string{"ssh", "-i", "/keys/caller"},
	})

	if got := probes.Load(); got != 0 {
		t.Fatalf("newSSHCLI performed %d :22 probes on construction, want 0", got)
	}

	// A cancelled context aborts the lazy probe without caching the result.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if pc := cli.resolveProxyCmd(cctx); pc != "" {
		t.Fatalf("resolveProxyCmd(cancelled) = %q, want empty", pc)
	}

	// First real resolution probes :22, sees it fail, and falls back to :443.
	pc := cli.resolveProxyCmd(context.Background())
	if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "wss://tunn.sh:443") {
		t.Fatalf("lazy resolveProxyCmd = %q, want :443 ProxyCommand", pc)
	}
	afterFirst := probes.Load()

	// Subsequent calls reuse the cached decision without re-probing.
	if pc2 := cli.resolveProxyCmd(context.Background()); pc2 != pc {
		t.Fatalf("cached resolveProxyCmd = %q, want %q", pc2, pc)
	}
	if probes.Load() != afterFirst {
		t.Fatalf("cached resolveProxyCmd re-probed :22 (count %d -> %d)", afterFirst, probes.Load())
	}

	// RetireStalePool invalidates the cache without doing network I/O itself.
	cli.RetireStalePool(time.Now())
	if probes.Load() != afterFirst {
		t.Fatalf("RetireStalePool synchronously probed :22 (count %d -> %d)", afterFirst, probes.Load())
	}
}

// TestSSH443CLIAvoidsStaleCacheOnRoamRace verifies the ABA generation guard:
// if RetireStalePool fires while an earlier :22 probe is in flight, the stale
// pre-roam probe result must NOT poison the cache, and resolveProxyCmd must
// re-probe under the new generation to obtain the post-roam result.
func TestSSH443CLIAvoidsStaleCacheOnRoamRace(t *testing.T) {
	t.Setenv(dialSSH443Env, "auto")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var callNum atomic.Int32

	origProbe := probeRelay22
	probeRelay22 = func(context.Context, string) bool {
		if callNum.Add(1) == 1 {
			close(firstEntered)
			<-releaseFirst
			return true // stale pre-roam result: :22 was reachable
		}
		return false // post-roam result: :22 is blocked -> :443
	}
	t.Cleanup(func() { probeRelay22 = origProbe })

	cli := NewTransport(TransportConfig{
		Relay:  "tunn.sh",
		Target: "gpu.tunn",
		Port:   "22",
		SSH:    []string{"ssh", "-i", "/keys/caller"},
	})

	got := make(chan string, 1)
	go func() {
		got <- cli.resolveProxyCmd(context.Background())
	}()

	select {
	case <-firstEntered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first probe to start")
	}

	// Roam occurs while the first probe is still in flight.
	cli.RetireStalePool(time.Now())
	close(releaseFirst)

	select {
	case pc := <-got:
		if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "wss://tunn.sh:443") {
			t.Fatalf("resolveProxyCmd returned stale result %q, want :443 ProxyCommand", pc)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for resolveProxyCmd")
	}

	// Subsequent call must see the cached post-roam :443 ProxyCommand, not a
	// stale empty string from probe #1.
	if pc2 := cli.resolveProxyCmd(context.Background()); !strings.Contains(pc2, "_ssh443") {
		t.Fatalf("cached post-roam resolveProxyCmd = %q, want :443 ProxyCommand", pc2)
	}
	if gotCalls := callNum.Load(); gotCalls != 2 {
		t.Fatalf("probeRelay22 called %d times, want 2", gotCalls)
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

	// 1. Blackholed :22 (blocks until ctx.Done): must fall back to :443 in
	// ~ssh443.SSH443AutoHeadStart (250ms), well below 1.2s (nowhere near 2s).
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

	// 2. Prompt :22: direct TCP wins without waiting for :443.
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

// TestSSH443ProxyAutoHeadStart verifies that ssh443Proxy in auto mode uses the
// Happy Eyeballs head start (ssh443.SSH443AutoHeadStart) rather than waiting
// for the full 750ms probe timeout on a blackholed :22, cancels the stalled
// probe's context, falls back immediately when :22 fails fast, and never probes
// when TUNN_SSH_443=off.
func TestSSH443ProxyAutoHeadStart(t *testing.T) {
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	const stubIdentity = "/keys/stub-resolved"
	origResolve := resolveSSHIdentity
	resolveSSHIdentity = func([]string, string, string) string { return stubIdentity }
	t.Cleanup(func() { resolveSSHIdentity = origResolve })

	// 1. Blackholed :22 (blocks until ctx.Done): falls back at ~250ms, well below 750ms.
	t.Setenv(dialSSH443Env, "auto")
	probeCanceled := make(chan struct{}, 1)
	origProbe := probeRelay22
	probeRelay22 = func(ctx context.Context, _ string) bool {
		<-ctx.Done()
		probeCanceled <- struct{}{}
		return false
	}
	t.Cleanup(func() { probeRelay22 = origProbe })

	start := time.Now()
	pc, ok := ssh443Proxy(context.Background(), "tunn.sh", []string{"ssh", "-i", "/keys/caller"})
	elapsed := time.Since(start)
	if !ok || !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "wss://tunn.sh:443") {
		t.Fatalf("blackholed :22 ssh443Proxy = %q, %v; want :443 ProxyCommand", pc, ok)
	}
	if !strings.Contains(pc, stubIdentity) {
		t.Fatalf("blackholed :22 ssh443Proxy = %q, want resolved identity %q", pc, stubIdentity)
	}
	if elapsed < 200*time.Millisecond || elapsed > 700*time.Millisecond {
		t.Fatalf("blackholed :22 elapsed = %v, want ~%v (comfortably below %v)", elapsed, ssh443.SSH443AutoHeadStart, ssh443ProbeTimeout)
	}
	select {
	case <-probeCanceled:
	case <-time.After(time.Second):
		t.Fatal("blackholed :22 probe context was not canceled after head-start expiry")
	}

	// 2. Fast-failing :22 (returns false immediately): chooses :443 immediately.
	probeRelay22 = func(context.Context, string) bool { return false }
	start = time.Now()
	pc, ok = ssh443Proxy(context.Background(), "tunn.sh", nil)
	elapsed = time.Since(start)
	if !ok || !strings.Contains(pc, "_ssh443") {
		t.Fatalf("fast-fail :22 ssh443Proxy = %q, %v; want :443 ProxyCommand", pc, ok)
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("fast-fail :22 elapsed = %v, want immediate fallback (< 150ms)", elapsed)
	}

	// 3. TUNN_SSH_443=off: proxy is not chosen and probeRelay22 is never called.
	t.Setenv(dialSSH443Env, "off")
	var probes atomic.Int32
	probeRelay22 = func(context.Context, string) bool {
		probes.Add(1)
		return false
	}
	if pc, ok := ssh443Proxy(context.Background(), "tunn.sh", nil); ok || pc != "" {
		t.Fatalf("off ssh443Proxy = %q, %v; want empty, false", pc, ok)
	}
	if got := probes.Load(); got != 0 {
		t.Fatalf("off mode called probeRelay22 %d times, want 0", got)
	}
}

// TestRetireStalePoolProxyCacheCutoff verifies that Transport.RetireStalePool
// honors the before cutoff for the cached :22/:443 proxy decision and
// resetControlMaster flag, while zero before invalidates unconditionally.
func TestRetireStalePoolProxyCacheCutoff(t *testing.T) {
	t.Setenv(dialSSH443Env, "auto")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	var reachable atomic.Bool
	reachable.Store(true)
	var probes atomic.Int32
	origProbe := probeRelay22
	probeRelay22 = func(context.Context, string) bool {
		probes.Add(1)
		return reachable.Load()
	}
	t.Cleanup(func() { probeRelay22 = origProbe })

	tr := NewTransport(TransportConfig{
		Relay:  "tunn.sh",
		Target: "gpu.tunn",
		Port:   "22",
		SSH:    []string{"ssh", "-i", "/keys/caller"},
	})
	tr.signal.runtimeDir = shortTempDir(t, "retcut")

	// Resolve once (:22 reachable -> direct).
	if pc := tr.resolveProxyCmd(context.Background()); pc != "" {
		t.Fatalf("initial resolveProxyCmd = %q, want empty", pc)
	}
	if probes.Load() != 1 {
		t.Fatalf("probes = %d, want 1", probes.Load())
	}

	// Cutoff BEFORE resolution: cache and resetControlMaster must stay untouched.
	reachable.Store(false)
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
	if probes.Load() != 1 {
		t.Fatalf("probes after past cutoff = %d, want 1 (still cached)", probes.Load())
	}

	// Cutoff AFTER resolution: invalidates cache and sets resetControlMaster.
	tr.RetireStalePool(time.Now().Add(time.Second))
	tr.proxyMu.Lock()
	resetAfterNew := tr.resetControlMaster
	tr.proxyMu.Unlock()
	if !resetAfterNew {
		t.Fatal("RetireStalePool(future cutoff) left resetControlMaster = false, want true")
	}
	if pc := tr.resolveProxyCmd(context.Background()); !strings.Contains(pc, "_ssh443") {
		t.Fatalf("resolveProxyCmd after future cutoff = %q, want :443 ProxyCommand", pc)
	}
	if probes.Load() != 2 {
		t.Fatalf("probes after future cutoff = %d, want 2", probes.Load())
	}

	// Zero cutoff: unconditional invalidation.
	reachable.Store(true)
	tr.RetireStalePool(time.Time{})
	if pc := tr.resolveProxyCmd(context.Background()); pc != "" {
		t.Fatalf("resolveProxyCmd after zero cutoff = %q, want empty", pc)
	}
	if probes.Load() != 3 {
		t.Fatalf("probes after zero cutoff = %d, want 3", probes.Load())
	}
}
