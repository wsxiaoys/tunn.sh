package node

import (
	"context"
	"errors"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/listener"
)

// The fallback policy: TUNN_SSH_443 selects off/auto/always, default auto.
func TestSSH443Mode(t *testing.T) {
	for _, tc := range []struct{ val, want string }{
		{"", "auto"},
		{"auto", "auto"},
		{"off", "off"},
		{"0", "off"},
		{"never", "off"},
		{"always", "always"},
		{"1", "always"},
		{"force", "always"},
		{"TRUE", "always"},
		{"garbage", "auto"},
	} {
		t.Setenv(ssh443Env, tc.val)
		if got := ssh443Mode(""); got != tc.want {
			t.Errorf("ssh443Mode(%q) = %q, want %q", tc.val, got, tc.want)
		}
	}
}

// The fallback applies to a default-port relay, is disabled by "off", and is
// enabled for any relay when an explicit endpoint is configured.
func TestSSH443Applies(t *testing.T) {
	t.Setenv(ssh443Env, "auto")
	t.Setenv(ssh443URLEnv, "")
	if !ssh443Applies(Config{Server: "tunn.sh"}) {
		t.Error("default-port relay should allow the fallback")
	}
	if !ssh443Applies(Config{Server: "tunn.sh:22"}) {
		t.Error("explicit :22 relay should allow the fallback")
	}
	if ssh443Applies(Config{Server: "127.0.0.1:2222"}) {
		t.Error("a custom-port relay should not fall back to tunn.sh:443")
	}

	t.Setenv(ssh443URLEnv, "ws://127.0.0.1:8080")
	if !ssh443Applies(Config{Server: "127.0.0.1:2222"}) {
		t.Error("an explicit endpoint should allow the fallback on any relay")
	}

	t.Setenv(ssh443Env, "off")
	if ssh443Applies(Config{Server: "tunn.sh"}) {
		t.Error("\"off\" must disable the fallback")
	}
}

// The :443 URL defaults to the relay host on 443 and honors the override.
func TestSSH443URL(t *testing.T) {
	t.Setenv(ssh443URLEnv, "")
	if got := ssh443URL(Config{Server: "tunn.sh:22"}); got != "wss://tunn.sh:443" {
		t.Errorf("ssh443URL = %q, want wss://tunn.sh:443", got)
	}
	t.Setenv(ssh443URLEnv, "wss://relay.example:8443")
	if got := ssh443URL(Config{Server: "tunn.sh"}); got != "wss://relay.example:8443" {
		t.Errorf("ssh443URL override = %q", got)
	}
}

// sshArgs passes ProxyCommand=none when direct (so ~/.ssh/config's Host <relay>
// ProxyCommand does not nest) and ProxyCommand=<_ssh443 ...> when the fallback
// is active, preserving the node's own ssh options plus the subsystem request.
func TestSSHArgsFallback(t *testing.T) {
	t.Setenv(ssh443Env, "always")
	t.Setenv(ssh443URLEnv, "")
	cfg := Config{Server: "tunn.sh", SSH: []string{"ssh", "-i", "/keys/node"}}

	direct := sshArgs(cfg, false)
	if !slices.Contains(direct, "ProxyCommand=none") {
		t.Fatalf("direct ssh args missing ProxyCommand=none: %v", direct)
	}
	if slices.ContainsFunc(direct, func(s string) bool { return strings.Contains(s, "_ssh443") }) {
		t.Fatalf("direct ssh args carry _ssh443: %v", direct)
	}

	fb := sshArgs(cfg, true)
	i := slices.IndexFunc(fb, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") })
	if i < 0 {
		t.Fatalf("fallback ssh args lack a ProxyCommand: %v", fb)
	}
	pc := strings.TrimPrefix(fb[i], "ProxyCommand=")
	if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "--relay tunn.sh") ||
		!strings.Contains(pc, "-i /keys/node") || !strings.Contains(pc, "wss://tunn.sh:443") {
		t.Fatalf("ProxyCommand = %q; want the bridge, --relay, the identity and the :443 url", pc)
	}

	// Without an explicit -i on cfg.SSH, ProxyCommand must pass --relay and
	// omit -i so _ssh443 does not lock into strict -i mode and block IdentityAgent.
	noIDFB := sshArgs(Config{Server: "tunn.sh", SSH: []string{"ssh"}}, true)
	j := slices.IndexFunc(noIDFB, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") })
	if j < 0 {
		t.Fatalf("no-id fallback ssh args lack a ProxyCommand: %v", noIDFB)
	}
	noIDPC := strings.TrimPrefix(noIDFB[j], "ProxyCommand=")
	if !strings.Contains(noIDPC, "--relay tunn.sh") || strings.Contains(noIDPC, " -i ") {
		t.Fatalf("no-id fallback ProxyCommand = %q; want --relay tunn.sh without injected -i", noIDPC)
	}
	// The direct identity options and the subsystem request are still present.
	if !strings.Contains(strings.Join(fb, " "), "-i /keys/node") || fb[len(fb)-1] != "tunn.sh" {
		t.Fatalf("fallback ssh args lost identity/subsystem: %v", fb)
	}
}

// downloadCommand shares the :443 ProxyCommand fallback with sshArgs when the
// connection is riding :443 or TUNN_SSH_443=always, and omits it when direct.
func TestDownloadCommandFallback(t *testing.T) {
	t.Setenv(ssh443URLEnv, "")
	base := Config{Server: "tunn.sh", SSH: []string{"ssh", "-i", "/keys/node"}}

	t.Setenv(ssh443Env, "auto")
	direct := downloadCommand(base)
	if !slices.Contains(direct, "ProxyCommand=none") {
		t.Fatalf("direct downloadCommand missing ProxyCommand=none: %v", direct)
	}
	if slices.ContainsFunc(direct, func(s string) bool { return strings.Contains(s, "_ssh443") }) {
		t.Fatalf("direct downloadCommand carries _ssh443: %v", direct)
	}
	wantTail := []string{"tunn.sh", "download", runtime.GOOS + "/" + runtime.GOARCH}
	if !slices.Equal(direct[len(direct)-3:], wantTail) {
		t.Fatalf("direct downloadCommand tail = %v, want %v", direct[len(direct)-3:], wantTail)
	}

	assertFallback := func(t *testing.T, cmd []string) {
		t.Helper()
		i := slices.IndexFunc(cmd, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") })
		if i <= 0 || cmd[i-1] != "-o" {
			t.Fatalf("downloadCommand missing -o ProxyCommand=...: %v", cmd)
		}
		pc := strings.TrimPrefix(cmd[i], "ProxyCommand=")
		if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "-i /keys/node") ||
			!strings.Contains(pc, "wss://tunn.sh:443") {
			t.Fatalf("ProxyCommand = %q; want _ssh443, identity, and :443 URL", pc)
		}
	}

	fbCfg := base
	fbCfg.sshFallback = true
	assertFallback(t, downloadCommand(fbCfg))

	t.Setenv(ssh443Env, "always")
	assertFallback(t, downloadCommand(base))

	custom := Config{Server: "127.0.0.1:2222", SSH: []string{"ssh"}}
	if got := downloadCommand(custom); !slices.Contains(got, "ProxyCommand=none") || slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, "_ssh443") }) {
		t.Fatalf("custom-port relay under always should use ProxyCommand=none, got: %v", got)
	}
}

// TestRunSSH443FallbackAfterRoamToBlocked22 verifies that a node that already
// connected over :22 (everConnected == true) still falls back immediately to
// :443 without sleeping an extra backoff cycle when it later disconnects (via
// normal drop or errTunnelNetChanged) onto a :22-blocked network.
func TestRunSSH443FallbackAfterRoamToBlocked22(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		dropErr     error
		wantDropLog string
	}{
		{"normal_disconnect", errors.New("relay closed"), "disconnected"},
		{"netmon_teardown", errTunnelNetChanged, "relay tunnel torn down after a network change"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fw := &netmonFake{}
			log := &lockedBuf{}

			var (
				mu           sync.Mutex
				calls        []bool
				fallbackDone = make(chan struct{})
				attempt      int
			)
			cfg := retryConfig(t, log, &nodeHooks{
				initialBackoff:  10 * time.Second,
				subscribeNetmon: fw.subscribe,
				ssh443Mode:      func() string { return "auto" },
				connectOnce: func(ctx context.Context, _ Config, _ *innerServer, _ *listener.Listener, connected *bool, fallback bool) error {
					mu.Lock()
					attempt++
					n := attempt
					calls = append(calls, fallback)
					mu.Unlock()
					switch n {
					case 1:
						// First connect succeeds on :22, then drops.
						*connected = true
						return tc.dropErr
					case 2:
						// Reconnect probe on :22 fails (port 22 now blocked).
						return errors.New("dial tcp :22: i/o timeout")
					case 3:
						// Immediate :443 fallback succeeds.
						*connected = true
						close(fallbackDone)
						<-ctx.Done()
						return ctx.Err()
					default:
						<-ctx.Done()
						return ctx.Err()
					}
				},
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg) }()

			if tc.dropErr != errTunnelNetChanged {
				// Wake Run out of its post-disconnect backoff via netmon.
				eventually(t, 5*time.Second, "Run to enter post-disconnect backoff", func() bool {
					return strings.Contains(log.String(), tc.wantDropLog)
				})
				fw.fire(netmon.ReasonIface)
			}

			start := time.Now()
			select {
			case <-fallbackDone:
			case <-time.After(3 * time.Second):
				t.Fatalf("node did not fall back to :443; log:\n%s", log.String())
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("fallback to :443 took %v, want immediate retry without backoff sleep", elapsed)
			}

			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run returned %v, want nil", err)
			}

			mu.Lock()
			gotCalls := append([]bool(nil), calls...)
			mu.Unlock()
			wantCalls := []bool{false, false, true}
			if !slices.Equal(gotCalls, wantCalls) {
				t.Fatalf("fallback flags per attempt = %v, want %v", gotCalls, wantCalls)
			}
			if s := log.String(); !strings.Contains(s, "retrying over :443") {
				t.Fatalf("missing :443 fallback log line:\n%s", s)
			}
		})
	}
}

// TestRunSSH443Recovers22AfterRoamToOpenNetwork verifies that a node connected
// over :443 re-probes :22 first after roaming back to an open network (both via
// errTunnelNetChanged and via disconnect + netmon wake) and reconnects on :22.
func TestRunSSH443Recovers22AfterRoamToOpenNetwork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		dropErr error
	}{
		{"netmon_teardown", errTunnelNetChanged},
		{"disconnect_then_netmon_wake", errors.New("eof")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fw := &netmonFake{}
			log := &lockedBuf{}

			var (
				mu            sync.Mutex
				calls         []bool
				recoveredOn22 = make(chan struct{})
				attempt       int
			)
			cfg := retryConfig(t, log, &nodeHooks{
				initialBackoff:  10 * time.Second,
				subscribeNetmon: fw.subscribe,
				ssh443Mode:      func() string { return "auto" },
				connectOnce: func(ctx context.Context, _ Config, _ *innerServer, _ *listener.Listener, connected *bool, fallback bool) error {
					mu.Lock()
					attempt++
					n := attempt
					calls = append(calls, fallback)
					mu.Unlock()
					switch n {
					case 1:
						// Initial :22 blocked.
						return errors.New("dial tcp :22: connection refused")
					case 2:
						// Fallback :443 connects, then roams.
						*connected = true
						return tc.dropErr
					case 3:
						// Back on open network: must re-probe :22 first and succeed.
						*connected = true
						close(recoveredOn22)
						<-ctx.Done()
						return ctx.Err()
					default:
						<-ctx.Done()
						return ctx.Err()
					}
				},
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg) }()

			if tc.dropErr != errTunnelNetChanged {
				eventually(t, 5*time.Second, "Run to enter post-disconnect backoff", func() bool {
					return strings.Contains(log.String(), "disconnected")
				})
				fw.fire(netmon.ReasonIface)
			}

			select {
			case <-recoveredOn22:
			case <-time.After(3 * time.Second):
				t.Fatalf("node did not recover :22; log:\n%s", log.String())
			}

			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run returned %v, want nil", err)
			}

			mu.Lock()
			gotCalls := append([]bool(nil), calls...)
			mu.Unlock()
			wantCalls := []bool{false, true, false}
			if !slices.Equal(gotCalls, wantCalls) {
				t.Fatalf("fallback flags per attempt = %v, want %v", gotCalls, wantCalls)
			}
		})
	}
}

// logTriggerWriter forwards writes to w, tracks writes in a per-writer buffer,
// and invokes onMatch once when that per-writer buffer contains substr.
type logTriggerWriter struct {
	w       *lockedBuf
	seen    lockedBuf
	substr  string
	once    sync.Once
	onMatch func()
}

func (l *logTriggerWriter) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	_, _ = l.seen.Write(p[:n])
	if strings.Contains(l.seen.String(), l.substr) {
		l.once.Do(l.onMatch)
	}
	return n, err
}

// TestHandshakeAndRunConnectReconnectWording verifies that first-connect logs
// use "could not connect" / "connected to", while subsequent reconnects use
// "disconnected" / "reconnected to" even when Run passes a fresh per-attempt
// connected flag.
func TestHandshakeAndRunConnectReconnectWording(t *testing.T) {
	t.Parallel()

	// 1. Handshake wording across two attempts on the same innerServer with
	// fresh per-attempt connected booleans (matching Run's loop).
	srv := newInnerServer(hostKey(t), "")
	hsLog := &lockedBuf{}
	runOneHandshake := func() {
		client, server := net.Pipe()
		csess, err := yamux.Client(client, yamuxcfg.Config())
		if err != nil {
			t.Fatalf("yamux.Client: %v", err)
		}
		defer csess.Close()
		ssess, err := yamux.Server(server, yamuxcfg.Config())
		if err != nil {
			t.Fatalf("yamux.Server: %v", err)
		}
		defer ssess.Close()

		ready := make(chan struct{})
		var readyOnce sync.Once
		signalReady := func() { readyOnce.Do(func() { close(ready) }) }
		logW := &logTriggerWriter{
			w:       hsLog,
			substr:  "test-room as node-1",
			onMatch: signalReady,
		}

		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			defer ssess.Close()
			st, err := ssess.AcceptStream()
			if err != nil {
				return
			}
			pc := proto.NewConn(st)
			if _, err := pc.Recv(); err != nil {
				return
			}
			_ = pc.Send(proto.Msg{Type: proto.TypeWelcome, Room: "test-room", Name: "node-1"})
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			select {
			case <-ready:
			case <-timer.C:
			}
		}()

		attemptConnected := false
		hsDone := make(chan struct{})
		go func() {
			defer close(hsDone)
			defer signalReady()
			_ = handshake(csess, Config{Server: "tunn.sh", DataDir: t.TempDir(), Log: logW}, srv, nil, &attemptConnected, false)
		}()
		<-hsDone
		<-srvDone
		if !attemptConnected {
			t.Fatal("handshake did not set attemptConnected = true")
		}
	}

	runOneHandshake()
	runOneHandshake()
	s := hsLog.String()
	if !strings.Contains(s, "✔ connected to test-room as node-1") {
		t.Fatalf("first handshake missing 'connected to':\n%s", s)
	}
	if !strings.Contains(s, "✔ reconnected to test-room as node-1") {
		t.Fatalf("second handshake missing 'reconnected to':\n%s", s)
	}

	// 2. Run retry wording: initial failure logs "could not connect", post-connect
	// failure logs "disconnected".
	runLog := &lockedBuf{}
	var attempt int
	reconnected := make(chan struct{})
	cfg := retryConfig(t, runLog, &nodeHooks{
		initialBackoff: time.Millisecond,
		ssh443Mode:     func() string { return "off" },
		connectOnce: func(ctx context.Context, _ Config, _ *innerServer, _ *listener.Listener, connected *bool, _ bool) error {
			attempt++
			switch attempt {
			case 1:
				return errors.New("initial fail")
			case 2:
				*connected = true
				return errors.New("dropped")
			default:
				*connected = true
				select {
				case <-reconnected:
				default:
					close(reconnected)
				}
				<-ctx.Done()
				return ctx.Err()
			}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	select {
	case <-reconnected:
	case <-time.After(3 * time.Second):
		t.Fatalf("Run did not reach reconnect:\n%s", runLog.String())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v", err)
	}
	rs := runLog.String()
	if !strings.Contains(rs, "could not connect to tunn.sh") {
		t.Fatalf("initial failure missing 'could not connect':\n%s", rs)
	}
	if !strings.Contains(rs, "disconnected (dropped); reconnecting in") {
		t.Fatalf("post-connect failure missing 'disconnected':\n%s", rs)
	}
}

func TestNodeSSH443ModePrefs(t *testing.T) {
	dataDir := t.TempDir()

	// Missing prefs.json + env unset -> "auto".
	t.Setenv(ssh443Env, "")
	if got := ssh443Mode(dataDir); got != "auto" {
		t.Fatalf("missing prefs, env unset = %q, want auto", got)
	}

	// prefs.json ssh_443: false + env unset -> "auto".
	if err := prefs.Save(dataDir, prefs.Default()); err != nil {
		t.Fatal(err)
	}
	if got := ssh443Mode(dataDir); got != "auto" {
		t.Fatalf("ssh_443=false, env unset = %q, want auto", got)
	}

	// prefs.json ssh_443: true + env unset -> "always".
	p := prefs.Default()
	p.SSH443 = true
	if err := prefs.Save(dataDir, p); err != nil {
		t.Fatal(err)
	}
	if got := ssh443Mode(dataDir); got != "always" {
		t.Fatalf("ssh_443=true, env unset = %q, want always", got)
	}

	// TUNN_SSH_443=off overrides prefs.json ssh_443: true -> "off".
	t.Setenv(ssh443Env, "off")
	if got := ssh443Mode(dataDir); got != "off" {
		t.Fatalf("ssh_443=true, env=off = %q, want off", got)
	}

	// TUNN_SSH_443=auto overrides prefs.json ssh_443: true -> "auto".
	t.Setenv(ssh443Env, "auto")
	if got := ssh443Mode(dataDir); got != "auto" {
		t.Fatalf("ssh_443=true, env=auto = %q, want auto", got)
	}
}

// TestSSHArgsConnectTimeoutAndAutoHappyEyeballs verifies:
//  1. sshArgs always passes -o ConnectTimeout=5 as a hard ceiling.
//  2. In auto mode (fallback=false) for a :443-eligible relay, sshArgs routes
//     through the Happy Eyeballs helper (`_ssh443 --tcp <host:port> ... <url>`).
//  3. With fallback=true (forced or remembered :443), sshArgs uses direct
//     `:443` (`_ssh443` without `--tcp`).
//  4. In off mode or for custom non-22 relays without TUNN_SSH_443_URL,
//     sshArgs uses ProxyCommand=none.
func TestSSHArgsConnectTimeoutAndAutoHappyEyeballs(t *testing.T) {
	t.Setenv(ssh443URLEnv, "")
	cfg := Config{Server: "tunn.sh", SSH: []string{"ssh", "-i", "/keys/node"}}

	// auto mode, fallback=false -> Happy Eyeballs (--tcp tunn.sh:22) + ConnectTimeout=5.
	t.Setenv(ssh443Env, "auto")
	autoArgs := sshArgs(cfg, false)
	if !slices.Contains(autoArgs, "ConnectTimeout=5") {
		t.Fatalf("auto sshArgs missing ConnectTimeout=5: %v", autoArgs)
	}
	i := slices.IndexFunc(autoArgs, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") })
	if i < 0 {
		t.Fatalf("auto sshArgs missing ProxyCommand: %v", autoArgs)
	}
	pc := strings.TrimPrefix(autoArgs[i], "ProxyCommand=")
	if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "--tcp-host") || !strings.Contains(pc, "%h") ||
		!strings.Contains(pc, "--tcp-port") || !strings.Contains(pc, "%p") ||
		!strings.Contains(pc, "-i /keys/node") || !strings.Contains(pc, "wss://tunn.sh:443") {
		t.Fatalf("auto ProxyCommand = %q, want _ssh443 --tcp-host %%h --tcp-port %%p -i /keys/node wss://tunn.sh:443", pc)
	}

	// auto mode, fallback=true -> pure :443 (no --tcp) + ConnectTimeout=5.
	fbArgs := sshArgs(cfg, true)
	if !slices.Contains(fbArgs, "ConnectTimeout=5") {
		t.Fatalf("fallback sshArgs missing ConnectTimeout=5: %v", fbArgs)
	}
	i = slices.IndexFunc(fbArgs, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") })
	if i < 0 {
		t.Fatalf("fallback sshArgs missing ProxyCommand: %v", fbArgs)
	}
	fbPC := strings.TrimPrefix(fbArgs[i], "ProxyCommand=")
	if strings.Contains(fbPC, "--tcp-host") {
		t.Fatalf("fallback ProxyCommand must not include --tcp: %q", fbPC)
	}

	// off mode -> ProxyCommand=none + ConnectTimeout=5.
	t.Setenv(ssh443Env, "off")
	offArgs := sshArgs(cfg, false)
	if !slices.Contains(offArgs, "ConnectTimeout=5") || !slices.Contains(offArgs, "ProxyCommand=none") {
		t.Fatalf("off sshArgs = %v, want ConnectTimeout=5 and ProxyCommand=none", offArgs)
	}

	// Custom non-22 relay in auto mode without TUNN_SSH_443_URL -> ProxyCommand=none.
	t.Setenv(ssh443Env, "auto")
	customArgs := sshArgs(Config{Server: "127.0.0.1:2222", SSH: []string{"ssh"}}, false)
	if !slices.Contains(customArgs, "ConnectTimeout=5") || !slices.Contains(customArgs, "ProxyCommand=none") {
		t.Fatalf("custom relay sshArgs = %v, want ConnectTimeout=5 and ProxyCommand=none", customArgs)
	}
}

// TestRunPreserves443AcrossNonRoamReconnect verifies that once a node has
// connected over :443 in auto mode (either via direct fallback or via Happy
// Eyeballs recording lastConnectedFallback=true), non-roam reconnects (e.g.
// edge deploy or transient drop without a netmon event) stay on :443 instead
// of regressing to :22 probes, while a genuine netmon change re-arms :22.
func TestRunPreserves443AcrossNonRoamReconnect(t *testing.T) {
	t.Parallel()

	t.Run("fallback_preserved_until_netmon_change", func(t *testing.T) {
		t.Parallel()
		fw := &netmonFake{}
		log := &lockedBuf{}

		var (
			mu         sync.Mutex
			calls      []bool
			attempt    int
			thirdDone  = make(chan struct{})
			fourthDone = make(chan struct{})
			reprobed22 = make(chan struct{})
		)
		cfg := retryConfig(t, log, &nodeHooks{
			initialBackoff:  5 * time.Millisecond,
			subscribeNetmon: fw.subscribe,
			ssh443Mode:      func() string { return "auto" },
			connectOnce: func(ctx context.Context, _ Config, srv *innerServer, _ *listener.Listener, connected *bool, fallback bool) error {
				mu.Lock()
				attempt++
				n := attempt
				calls = append(calls, fallback)
				mu.Unlock()
				switch n {
				case 1:
					// Initial Happy Eyeballs attempt connects over :443.
					srv.lastConnectedFallback.Store(true)
					*connected = true
					// Non-roam disconnect (e.g. edge deploy).
					return errors.New("eof: edge restart")
				case 2:
					// First non-roam reconnect fails while edge is still restarting.
					return errors.New("edge still restarting")
				case 3:
					// Second non-roam reconnect succeeds on :443, then drops on netmon.
					*connected = true
					close(thirdDone)
					return errTunnelNetChanged
				case 4:
					// After genuine netmon teardown, must re-arm :22 probing (fallback=false).
					*connected = true
					close(fourthDone)
					close(reprobed22)
					<-ctx.Done()
					return ctx.Err()
				default:
					<-ctx.Done()
					return ctx.Err()
				}
			},
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- Run(ctx, cfg) }()

		select {
		case <-reprobed22:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for reconnect sequence; log:\n%s", log.String())
		}
		<-thirdDone
		<-fourthDone

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}

		mu.Lock()
		gotCalls := append([]bool(nil), calls...)
		mu.Unlock()
		// Attempt 1: auto (false, won on :443)
		// Attempt 2: non-roam reconnect preserves :443 (true)
		// Attempt 3: second non-roam retry still preserves :443 (true)
		// Attempt 4: genuine netmon roam re-arms :22 probing (false)
		wantCalls := []bool{false, true, true, false}
		if !slices.Equal(gotCalls, wantCalls) {
			t.Fatalf("fallback flags per attempt = %v, want %v", gotCalls, wantCalls)
		}
	})
}
