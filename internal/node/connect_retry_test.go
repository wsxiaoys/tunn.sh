package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/x/link/listener"
)

// retryConfig builds a Config that touches no network: a loopback relay string
// with STUN disabled, :443 fallback off, and fresh on-disk dirs, wired with
// the given test hooks so retry tests run safely under t.Parallel.
func retryConfig(t *testing.T, log io.Writer, hooks *nodeHooks) Config {
	t.Helper()
	if hooks == nil {
		hooks = &nodeHooks{}
	}
	if hooks.ssh443Mode == nil {
		hooks.ssh443Mode = func() string { return "off" }
	}
	return Config{
		Server: "tunn.sh",
		// A no-op ssh binary keeps the identity preflight (Run -> CheckIdentity)
		// off the host's real ~/.ssh: ResolveIdentity runs `ssh -G <host>` and,
		// with SSH unset, would resolve the machine's default key — so on a
		// developer host whose default key carries a passphrase these retry
		// tests would refuse before ever reaching the reconnect loop they test.
		SSH:           []string{"/bin/false"},
		StateDir:      t.TempDir(),
		DataDir:       t.TempDir(),
		CacheDir:      t.TempDir(),
		StunPrimary:   "off",
		StunSecondary: "off",
		Log:           log,
		hooks:         hooks,
	}
}

// TestRunRetriesTransientInitialConnect: a failure before the first successful
// handshake must not exit Run — it retries with backoff and connects once the
// "network" comes back. This is the detached/container recovery: with no
// supervisor to restart `tunn _daemon`, the old exit-on-first-failure killed the
// node permanently on a startup DNS/network blip.
func TestRunRetriesTransientInitialConnect(t *testing.T) {
	t.Parallel()
	var attempts int32
	connectedCh := make(chan struct{}, 1)
	cfg := retryConfig(t, &lockedBuf{}, &nodeHooks{
		initialBackoff: time.Millisecond,
		connectOnce: func(ctx context.Context, _ Config, _ *innerServer, _ *listener.Listener, connected *bool, _ bool) error {
			n := atomic.AddInt32(&attempts, 1)
			if n <= 2 {
				return errors.New("dial tcp 203.0.113.7:22: network is unreachable")
			}
			*connected = true
			select {
			case connectedCh <- struct{}{}:
			default:
			}
			// Hold the "connection" open until the test cancels, as a live
			// handshake would.
			<-ctx.Done()
			return ctx.Err()
		},
	})
	log := cfg.Log.(*lockedBuf)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("Run never retried to a connection (attempts=%d):\n%s", atomic.LoadInt32(&attempts), log.String())
	}
	if got := atomic.LoadInt32(&attempts); got < 3 {
		t.Fatalf("connected after %d attempts, want >=3 (two transient failures first)", got)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if s := log.String(); !strings.Contains(s, "could not connect to tunn.sh") || !strings.Contains(s, "retrying in") {
		t.Fatalf("Run did not log a retry line:\n%s", s)
	}
}

// TestRunDoesNotRetryFatalError: a server-side refusal (*FatalError) on the very
// first connect still returns immediately — a revoked key or a closed room is
// not worth retrying.
func TestRunDoesNotRetryFatalError(t *testing.T) {
	t.Parallel()
	var attempts int32
	cfg := retryConfig(t, &lockedBuf{}, &nodeHooks{
		initialBackoff: time.Millisecond,
		connectOnce: func(context.Context, Config, *innerServer, *listener.Listener, *bool, bool) error {
			atomic.AddInt32(&attempts, 1)
			return &FatalError{Msg: "not authorized"}
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := Run(ctx, cfg)
	var fatal *FatalError
	if !errors.As(err, &fatal) {
		t.Fatalf("Run returned %v, want *FatalError", err)
	}
	if n := atomic.LoadInt32(&attempts); n != 1 {
		t.Fatalf("connect attempted %d times, want exactly 1 (a refusal must not retry)", n)
	}
}

// TestRunCancelDuringInitialBackoff: cancelling the context while Run sleeps in
// its initial-retry backoff returns nil at once — the sleep must be bounded by
// ctx.Done, not an uninterruptible wait. The backoff is set far longer than the
// deadline below, so a non-interruptible wait fails the test.
func TestRunCancelDuringInitialBackoff(t *testing.T) {
	t.Parallel()
	log := &lockedBuf{}
	cfg := retryConfig(t, log, &nodeHooks{
		initialBackoff: 30 * time.Second,
		connectOnce: func(context.Context, Config, *innerServer, *listener.Listener, *bool, bool) error {
			return errors.New("dial tcp 203.0.113.7:22: network is unreachable")
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	eventually(t, 5*time.Second, "Run to reach the initial-retry backoff", func() bool {
		return strings.Contains(log.String(), "retrying in")
	})
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after cancel, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel during the initial-retry backoff did not return promptly (the sleep is not bounded by ctx)")
	}
}

// TestRunPublishesLiveStatus: while Run is retrying a failed connect it publishes
// $state/daemon.json as "reconnecting" (carrying the error and the retry delay),
// and removes it on a clean exit.
func TestRunPublishesLiveStatus(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := Config{
		Server:        "tunn.sh",
		SSH:           []string{"/bin/false"}, // keep CheckIdentity off the host ~/.ssh
		StateDir:      dir,
		DataDir:       t.TempDir(),
		CacheDir:      t.TempDir(),
		StunPrimary:   "off",
		StunSecondary: "off",
		Log:           &lockedBuf{},
		hooks: &nodeHooks{
			initialBackoff: time.Hour,
			ssh443Mode:     func() string { return "off" },
			connectOnce: func(context.Context, Config, *innerServer, *listener.Listener, *bool, bool) error {
				return errors.New("dial tcp 203.0.113.7:22: connection refused")
			},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	path := statusFilePath(dir)
	var ls liveStatus
	eventually(t, 5*time.Second, "Run to publish a reconnecting status", func() bool {
		b, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		return json.Unmarshal(b, &ls) == nil && ls.State == stateReconnecting
	})
	if ls.LastError == "" || ls.RetryIn == "" {
		t.Fatalf("reconnecting status missing error/retry: %+v", ls)
	}
	if ls.Relay != "tunn.sh" || ls.Transport != ":22" {
		t.Fatalf("reconnecting relay/transport = %q / %q", ls.Relay, ls.Transport)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("daemon.json not removed on a clean exit (stat err = %v)", err)
	}
}

// Run mints the node's persistent SSH identity in $data (the durable dir),
// never in $state: wiping $state — logs, pid, live status — must not destroy
// the key callers pin in their known_hosts. The data dir is created 0700 and
// the key 0600.
func TestRunKeepsHostKeyInDataDir(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	state := filepath.Join(base, "state")
	data := filepath.Join(base, "data") // must be created by Run
	cfg := Config{
		Server:        "tunn.sh",
		SSH:           []string{"/bin/false"}, // keep CheckIdentity off the host ~/.ssh
		StateDir:      state,
		DataDir:       data,
		CacheDir:      filepath.Join(base, "cache"),
		StunPrimary:   "off",
		StunSecondary: "off",
		Log:           &lockedBuf{},
		hooks: &nodeHooks{
			initialBackoff: time.Hour,
			ssh443Mode:     func() string { return "off" },
			connectOnce: func(context.Context, Config, *innerServer, *listener.Listener, *bool, bool) error {
				return errors.New("dial tcp 203.0.113.7:22: connection refused")
			},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	// Run mints the host key before it dials anything, so a cancel straight
	// away still leaves the key on disk when Run returns.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}

	keyPath := filepath.Join(data, "host_ed25519")
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("host key not written to the data dir: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("host key mode = %o, want 600", perm)
		}
	}
	di, err := os.Stat(data)
	if err != nil {
		t.Fatalf("data dir not created: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := di.Mode().Perm(); perm != 0o700 {
			t.Errorf("data dir mode = %o, want 700", perm)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "host_ed25519")); !os.IsNotExist(err) {
		t.Errorf("host key present in the state dir (stat err = %v), want it only in $data", err)
	}
}

// Run refuses to start without a resolvable data dir rather than falling back
// to $state (or a relative path): the identity has exactly one home.
func TestRunRefusesWithoutDataDir(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	err := Run(context.Background(), Config{
		Server:        "tunn.sh",
		SSH:           []string{"/bin/false"}, // keep CheckIdentity off the host ~/.ssh
		StateDir:      state,
		StunPrimary:   "off",
		StunSecondary: "off",
		Log:           &lockedBuf{},
	})
	if err == nil || !strings.Contains(err.Error(), "data dir") {
		t.Fatalf("Run with no DataDir = %v, want a \"data dir\" error", err)
	}
	if _, serr := os.Stat(filepath.Join(state, "host_ed25519")); !os.IsNotExist(serr) {
		t.Errorf("host key written into the state dir (stat err = %v)", serr)
	}
}

// Run refuses before spawning ssh when the resolved identity key is encrypted
// and not loaded in ssh-agent.
func TestRunRefusesEncryptedIdentity(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = Run(ctx, Config{
		Server:        "127.0.0.1:1",
		SSH:           []string{"ssh", "-i", keyPath},
		StateDir:      t.TempDir(),
		DataDir:       t.TempDir(),
		CacheDir:      t.TempDir(),
		StunPrimary:   "off",
		StunSecondary: "off",
		Log:           &lockedBuf{},
	})
	var fatal *FatalError
	if !errors.As(err, &fatal) {
		t.Fatalf("Run returned %v, want *FatalError", err)
	}
	want := (&ssh443.PassphraseProtectedError{Path: keyPath}).Error()
	if fatal.Msg != want {
		t.Errorf("FatalError.Msg = %q, want %q", fatal.Msg, want)
	}
}

func TestRunFailsWhenFixedDirectPortOccupied(t *testing.T) {
	t.Parallel()
	holder, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("holder udp :0: %v", err)
	}
	defer holder.Close()
	busyPort := holder.LocalAddr().(*net.UDPAddr).Port

	dir := t.TempDir()
	cfg := Config{
		Server:     "", // skip SSH identity check in this unit test
		CacheDir:   filepath.Join(dir, "cache"),
		StateDir:   filepath.Join(dir, "state"),
		DataDir:    filepath.Join(dir, "data"),
		DirectPort: busyPort,
		Log:        io.Discard,
		hooks: &nodeHooks{
			connectOnce: func(context.Context, Config, *innerServer, *listener.Listener, *bool, bool) error {
				t.Fatal("connectOnce must not be called when fixed direct port bind fails")
				return nil
			},
		},
	}

	err = Run(t.Context(), cfg)
	if err == nil {
		t.Fatalf("Run(DirectPort=%d occupied) returned nil, want error", busyPort)
	}
	var fatal *FatalError
	var running *DaemonRunningError
	if errors.As(err, &fatal) || errors.As(err, &running) {
		t.Fatalf("Run error = %T (%v), must be a normal startup error so _daemon exits non-zero", err, err)
	}
	if !strings.Contains(err.Error(), "direct listener") {
		t.Errorf("Run error = %q, want mention of direct listener", err.Error())
	}
}

// netmonFake stands in for the process-wide shared netmon subscription: each
// Subscribe call gets its own channel and fire delivers to all of them,
// mirroring the real per-subscriber fan-out, so a test can drive every consumer
// of the shared watcher (Run's reconnect sleep, the direct listener's keepalive,
// a tunnel watcher) deterministically.
type netmonFake struct {
	mu   sync.Mutex
	subs []chan netmon.Change
}

func (f *netmonFake) subscribe(context.Context) (<-chan netmon.Change, func()) {
	ch := make(chan netmon.Change, 1)
	f.mu.Lock()
	f.subs = append(f.subs, ch)
	f.mu.Unlock()
	return ch, func() {}
}

// fire delivers one change to every current subscriber.
func (f *netmonFake) fire(r netmon.Reason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.subs {
		select {
		case ch <- netmon.Change{Reason: r}:
		default:
		}
	}
}

// TestJitterBackoffBounds: the reconnect delay stays within ±20% of its base
// (never zero, never wildly longer) and varies across samples — the whole point
// is that a herd of nodes does not retry in lockstep when an edge restarts.
func TestJitterBackoffBounds(t *testing.T) {
	t.Parallel()
	const base = 10 * time.Second
	lo, hi := time.Duration(float64(base)*0.8), time.Duration(float64(base)*1.2)
	seen := map[time.Duration]bool{}
	for i := 0; i < 200; i++ {
		got := jitterBackoff(base)
		if got < lo || got > hi {
			t.Fatalf("jitterBackoff(%s) = %s, want within [%s, %s]", base, got, lo, hi)
		}
		seen[got] = true
	}
	if len(seen) < 2 {
		t.Fatalf("jitterBackoff returned a single value %v across 200 samples; want jitter", seen)
	}
}

// TestJitterBackoffZero: a non-positive delay passes through untouched, so a
// zero backoff never becomes a negative sleep.
func TestJitterBackoffZero(t *testing.T) {
	t.Parallel()
	for _, d := range []time.Duration{0, -time.Second} {
		if got := jitterBackoff(d); got != d {
			t.Errorf("jitterBackoff(%s) = %s, want %s", d, got, d)
		}
	}
}

// TestRunBackoffWakesOnNetworkChange: a node asleep in its reconnect backoff
// (initialBackoff is 10s here) must retry the instant netmon reports a wake or
// a Wi-Fi switch, instead of waiting out the full timer.
func TestRunBackoffWakesOnNetworkChange(t *testing.T) {
	t.Parallel()
	var attempts int32
	fw := &netmonFake{}
	log := &lockedBuf{}
	cfg := retryConfig(t, log, &nodeHooks{
		initialBackoff:  10 * time.Second,
		subscribeNetmon: fw.subscribe,
		connectOnce: func(context.Context, Config, *innerServer, *listener.Listener, *bool, bool) error {
			atomic.AddInt32(&attempts, 1)
			return errors.New("dial tcp 203.0.113.7:22: network is unreachable")
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	// Wait until Run is sleeping in the 10s initial-retry backoff: only the
	// netmon event below can get us out of it in under 200ms.
	eventually(t, 5*time.Second, "Run to enter its retry backoff", func() bool {
		return atomic.LoadInt32(&attempts) >= 1 && strings.Contains(log.String(), "retrying in")
	})

	start := time.Now()
	fw.fire(netmon.ReasonWake)
	eventually(t, 5*time.Second, "Run to retry after the netmon change", func() bool {
		return atomic.LoadInt32(&attempts) >= 2
	})
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("retry after a netmon change took %v, want <200ms (the backoff sleep was not interrupted)", elapsed)
	}
	if s := log.String(); !strings.Contains(s, "network changed (wake); reconnecting now") {
		t.Fatalf("Run did not log the network-changed line:\n%s", s)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// TestRunPostDisconnectBackoffWakesOnNetworkChange: the same wake-up applies to
// the post-disconnect retry — a node that dropped the relay and is sleeping
// before its next attempt reconnects at once when the network moves.
func TestRunPostDisconnectBackoffWakesOnNetworkChange(t *testing.T) {
	t.Parallel()
	var attempts int32
	fw := &netmonFake{}
	log := &lockedBuf{}
	cfg := retryConfig(t, log, &nodeHooks{
		initialBackoff:  10 * time.Second,
		subscribeNetmon: fw.subscribe,
		connectOnce: func(ctx context.Context, _ Config, _ *innerServer, _ *listener.Listener, connected *bool, _ bool) error {
			if atomic.AddInt32(&attempts, 1) == 1 {
				*connected = true // a successful handshake, then a drop
				return errors.New("relay closed")
			}
			<-ctx.Done() // a live connection held until the test cancels
			return ctx.Err()
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	eventually(t, 5*time.Second, "Run to enter its post-disconnect backoff", func() bool {
		return atomic.LoadInt32(&attempts) >= 1 && strings.Contains(log.String(), "disconnected")
	})

	start := time.Now()
	fw.fire(netmon.ReasonIface)
	eventually(t, 5*time.Second, "Run to retry after the netmon change", func() bool {
		return atomic.LoadInt32(&attempts) >= 2
	})
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("retry after a netmon change took %v, want <200ms (the post-disconnect backoff was not interrupted)", elapsed)
	}
	if s := log.String(); !strings.Contains(s, "network changed (iface); reconnecting now") {
		t.Fatalf("Run did not log the network-changed line:\n%s", s)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// TestWatchTunnelKeepsHealthySession: a network change the live tunnel survives
// (the relay leg rode the roam out) must leave that tunnel completely alone —
// no teardown, no reconnect churn.
func TestWatchTunnelKeepsHealthySession(t *testing.T) {
	t.Parallel()

	client, peer := net.Pipe()
	sess, err := yamux.Client(client, yamuxcfg.Config())
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	defer sess.Close()
	psess, err := yamux.Server(peer, yamuxcfg.Config())
	if err != nil {
		t.Fatalf("yamux.Server: %v", err)
	}
	defer psess.Close()

	// Unbuffered so sending a second event cannot complete until watchTunnel
	// finishes probing the first event, sees it succeed, and loops back to read.
	changes := make(chan netmon.Change)
	log := &lockedBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		watchTunnel(ctx, sess, changes, 50*time.Millisecond, log, func() { t.Error("watchTunnel tore down a healthy tunnel") }, done)
	}()

	for i := 0; i < 2; i++ {
		select {
		case changes <- netmon.Change{Reason: netmon.ReasonIface}:
		case <-stopped:
			t.Fatal("watchTunnel exited after a change its tunnel survived")
		case <-time.After(3 * time.Second):
			t.Fatalf("watchTunnel did not accept network-change event %d", i+1)
		}
	}
	close(done)
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("watchTunnel did not exit after done closed")
	}
	if _, err := sess.Ping(); err != nil {
		t.Fatalf("healthy session stopped answering Ping: %v", err)
	}
	if s := log.String(); s != "" {
		t.Fatalf("watchTunnel logged on a healthy change:\n%s", s)
	}
}

// TestWatchTunnelTearsDownHungSession: a half-open SSH pipe (a laptop that
// slept, a Wi-Fi switch the relay leg did not ride out) answers nothing, so a
// network change must tear it down within pingTimeout and log it.
func TestWatchTunnelTearsDownHungSession(t *testing.T) {
	t.Parallel()

	bc := newBlackhole()
	sess, err := yamux.Client(bc, yamuxcfg.Config())
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	defer sess.Close()

	changes := make(chan netmon.Change, 1)
	log := &lockedBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var once sync.Once
	torn := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		watchTunnel(ctx, sess, changes, 50*time.Millisecond, log, func() {
			once.Do(func() { close(torn) })
			sess.Close()
			bc.Close()
		}, done)
	}()

	start := time.Now()
	changes <- netmon.Change{Reason: netmon.ReasonWake}
	select {
	case <-torn:
	case <-time.After(3 * time.Second):
		t.Fatal("an unresponsive tunnel was never torn down after a network change")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("teardown took %v, want within pingTimeout (50ms)", elapsed)
	}
	if s := log.String(); !strings.Contains(s, "relay tunnel unresponsive after network change (wake); reconnecting") {
		t.Fatalf("missing the unresponsive-tunnel log line:\n%s", s)
	}
	<-stopped
}

// TestRunReconnectsImmediatelyAfterTunnelTeardown: when watchTunnel tears an
// unresponsive relay tunnel down after a netmon event, runOnce returns
// errTunnelNetChanged and Run must reconnect at once — reset the backoff and skip
// jitterBackoff — instead of sleeping out initialBackoff (10s here).
func TestRunReconnectsImmediatelyAfterTunnelTeardown(t *testing.T) {
	t.Parallel()

	var attempts int32
	ready := make(chan struct{})
	fw := &netmonFake{}
	log := &lockedBuf{}
	// The connect seam stands in for runOnce: the first attempt brings up a live
	// tunnel that a netmon event leaves half-open, so watchTunnel tears it down
	// and the attempt returns errTunnelNetChanged — exactly what the real runOnce
	// returns on a netmon teardown (see TestWatchTunnelTearsDownHungSession). A
	// second attempt holds a connection until the test cancels.
	cfg := retryConfig(t, log, &nodeHooks{
		initialBackoff:    10 * time.Second,
		netmonPingTimeout: 50 * time.Millisecond,
		subscribeNetmon:   fw.subscribe,
		connectOnce: func(ctx context.Context, cfg Config, _ *innerServer, _ *listener.Listener, connected *bool, _ bool) error {
			if atomic.AddInt32(&attempts, 1) > 1 {
				*connected = true
				<-ctx.Done()
				return ctx.Err()
			}
			bc := newBlackhole()
			sess, err := yamux.Client(bc, yamuxcfg.Config())
			if err != nil {
				return err
			}
			changes, unsub := cfg.hooks.netmon()(ctx)
			if unsub != nil {
				defer unsub()
			}
			tunnelDone := make(chan struct{})
			torn := make(chan struct{})
			var once sync.Once
			go watchTunnel(ctx, sess, changes, cfg.hooks.pingTimeout(), io.Discard, func() {
				once.Do(func() { close(torn) })
				sess.Close()
				bc.Close()
			}, tunnelDone)
			close(ready)
			<-torn
			close(tunnelDone)
			return errTunnelNetChanged
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	// Wait until the first attempt has a live tunnel under watch, then move the
	// network: only the netmon teardown can end that attempt.
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the first tunnel to come up")
	}

	start := time.Now()
	fw.fire(netmon.ReasonWake)
	eventually(t, 5*time.Second, "Run to reconnect after the tunnel teardown", func() bool {
		return atomic.LoadInt32(&attempts) >= 2
	})
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("reconnect after a torn-down tunnel took %v, want <500ms (Run slept initialBackoff=10s)", elapsed)
	}
	if s := log.String(); !strings.Contains(s, "relay tunnel torn down after a network change; reconnecting now") {
		t.Fatalf("Run did not log the tunnel-teardown reconnect line:\n%s", s)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after cancel, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// TestWatchTunnelNilWatcherIsInert: with no watcher (a server with the seam
// disabled), watchTunnel returns at once rather than blocking runOnce's
// goroutine forever.
func TestWatchTunnelNilWatcherIsInert(t *testing.T) {
	t.Parallel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		watchTunnel(context.Background(), nil, nil, 0, io.Discard, func() {}, nil)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("watchTunnel with a nil watcher did not return")
	}
}

// TestWatchTunnelExitsOnClosedChanges verifies that closing the netmon changes
// channel causes watchTunnel to exit cleanly without calling teardown or spinning.
func TestWatchTunnelExitsOnClosedChanges(t *testing.T) {
	t.Parallel()
	changes := make(chan netmon.Change)
	close(changes)

	var torn atomic.Bool
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		watchTunnel(context.Background(), nil, changes, 50*time.Millisecond, io.Discard, func() {
			torn.Store(true)
		}, make(chan struct{}))
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("watchTunnel did not exit when changes channel closed")
	}
	if torn.Load() {
		t.Fatal("watchTunnel called teardown when changes channel closed")
	}
}

// blackhole is a conn that swallows writes and never delivers a byte, mimicking
// a half-open TCP socket after a laptop sleep: a yamux Ping is written into the
// void and no ack ever comes back.
type blackhole struct {
	closed chan struct{}
	once   sync.Once
}

func newBlackhole() *blackhole { return &blackhole{closed: make(chan struct{})} }

func (b *blackhole) Read(p []byte) (int, error) {
	<-b.closed
	return 0, io.EOF
}

func (b *blackhole) Write(p []byte) (int, error) { return len(p), nil }

func (b *blackhole) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}
