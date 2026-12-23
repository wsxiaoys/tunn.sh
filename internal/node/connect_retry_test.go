package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/keepawake"
	"tunn.sh/internal/prefs"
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
	if hooks.startKeepAwake == nil {
		hooks.startKeepAwake = func(context.Context, keepawake.Config) func() { return func() {} }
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

// TestRunKeepAwakeLifecycle verifies that Run loads keep_awake from prefs.json,
// starts the keep-awake hook with the resolved mode, reflects state changes in
// daemon.json across connection state writes, and stops it cleanly on exit.
func TestRunKeepAwakeLifecycle(t *testing.T) {
	t.Parallel()

	var (
		gotMode  atomic.Value
		stopped  atomic.Bool
		onChange atomic.Value
	)
	started := make(chan struct{}, 1)
	connected := make(chan struct{}, 1)

	cfg := retryConfig(t, &lockedBuf{}, &nodeHooks{
		initialBackoff: time.Millisecond,
		startKeepAwake: func(_ context.Context, kcfg keepawake.Config) func() {
			gotMode.Store(kcfg.Mode)
			onChange.Store(kcfg.OnChange)
			kcfg.OnChange(keepawake.StateActive)
			select {
			case started <- struct{}{}:
			default:
			}
			return func() { stopped.Store(true) }
		},
		connectOnce: func(ctx context.Context, _ Config, srv *innerServer, _ *listener.Listener, conn *bool, _ bool) error {
			*conn = true
			srv.status.connected(liveStatus{Node: "laptop", Room: "room-1", Relay: "tunn.sh", Transport: ":22"})
			select {
			case connected <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		},
	})

	// Configure prefs.json with keep_awake = "always".
	p := prefs.Default()
	p.KeepAwake = prefs.KeepAwakeAlways
	if err := prefs.Save(cfg.DataDir, p); err != nil {
		t.Fatalf("prefs.Save: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("keepAwake hook was never started")
	}
	if mode, _ := gotMode.Load().(keepawake.Mode); mode != keepawake.ModeAlways {
		t.Fatalf("keepAwake mode = %q, want %q", mode, keepawake.ModeAlways)
	}

	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("connectOnce was never called")
	}

	// daemon.json must carry the formatted keep_awake value.
	ls := readStatusFile(t, cfg.StateDir)
	if ls.KeepAwake != "always" {
		t.Fatalf("daemon.json keep_awake = %q, want %q", ls.KeepAwake, "always")
	}

	// Live state change updates daemon.json immediately.
	fn := onChange.Load().(func(keepawake.State))
	fn(keepawake.StateUnavailable)
	eventually(t, 2*time.Second, "daemon.json keep_awake to update to unavailable", func() bool {
		got, ok := readLiveStatus(cfg.StateDir)
		return ok && got.KeepAwake == "unavailable"
	})

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if !stopped.Load() {
		t.Fatal("keepAwake stop func was not called on Run exit")
	}
}
