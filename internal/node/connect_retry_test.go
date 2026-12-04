package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// swapRetrySeams replaces Run's connect seam and the initial retry backoff for
// one test, restoring both on cleanup. Neither is safe under t.Parallel, and
// neither test in this file uses it.
func swapRetrySeams(t *testing.T, backoff time.Duration, attempt func(context.Context, Config, *innerServer, *directLink, *bool, bool) error) {
	t.Helper()
	prevOnce, prevBackoff := connectOnce, initialBackoff
	connectOnce, initialBackoff = attempt, backoff
	t.Cleanup(func() { connectOnce, initialBackoff = prevOnce, prevBackoff })
}

// retryConfig is a Config that touches no network: a loopback relay string with
// STUN disabled, and fresh on-disk dirs.
func retryConfig(t *testing.T, log io.Writer) Config {
	t.Helper()
	return Config{
		Server:        "tunn.sh",
		StateDir:      t.TempDir(),
		DataDir:       t.TempDir(),
		CacheDir:      t.TempDir(),
		StunPrimary:   "off",
		StunSecondary: "off",
		Log:           log,
	}
}

// TestRunRetriesTransientInitialConnect: a failure before the first successful
// handshake must not exit Run — it retries with backoff and connects once the
// "network" comes back. This is the detached/container recovery: with no
// supervisor to restart `tunn daemon`, the old exit-on-first-failure killed the
// node permanently on a startup DNS/network blip.
func TestRunRetriesTransientInitialConnect(t *testing.T) {
	t.Setenv(ssh443Env, "off") // stay on the retry path; no :443 probe
	var attempts, connectedCount int32
	swapRetrySeams(t, time.Millisecond, func(ctx context.Context, _ Config, _ *innerServer, _ *directLink, connected *bool, _ bool) error {
		n := atomic.AddInt32(&attempts, 1)
		if n <= 2 {
			return errors.New("dial tcp 203.0.113.7:22: network is unreachable")
		}
		if atomic.AddInt32(&connectedCount, 1) == 1 {
			*connected = true
		}
		// Hold the "connection" open until the test cancels, as a live
		// handshake would.
		<-ctx.Done()
		return ctx.Err()
	})

	log := &lockedBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, retryConfig(t, log)) }()

	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&connectedCount) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("Run never retried to a connection (attempts=%d):\n%s", atomic.LoadInt32(&attempts), log.String())
		}
		time.Sleep(2 * time.Millisecond)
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
	t.Setenv(ssh443Env, "off")
	var attempts int32
	swapRetrySeams(t, time.Millisecond, func(context.Context, Config, *innerServer, *directLink, *bool, bool) error {
		atomic.AddInt32(&attempts, 1)
		return &FatalError{Msg: "not authorized"}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := Run(ctx, retryConfig(t, &lockedBuf{}))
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
// ctx.Done, not a plain time.Sleep. The backoff is set far longer than the
// deadline below, so a non-interruptible sleep fails the test.
func TestRunCancelDuringInitialBackoff(t *testing.T) {
	t.Setenv(ssh443Env, "off")
	swapRetrySeams(t, 30*time.Second, func(context.Context, Config, *innerServer, *directLink, *bool, bool) error {
		return errors.New("dial tcp 203.0.113.7:22: network is unreachable")
	})

	log := &lockedBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, retryConfig(t, log)) }()

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(log.String(), "retrying in") {
		if time.Now().After(deadline) {
			t.Fatalf("Run never reached the initial-retry backoff:\n%s", log.String())
		}
		time.Sleep(2 * time.Millisecond)
	}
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
	t.Setenv(ssh443Env, "off")
	swapRetrySeams(t, time.Hour, func(context.Context, Config, *innerServer, *directLink, *bool, bool) error {
		return errors.New("dial tcp 203.0.113.7:22: connection refused")
	})
	dir := t.TempDir()
	cfg := Config{
		Server:        "tunn.sh",
		StateDir:      dir,
		DataDir:       t.TempDir(),
		CacheDir:      t.TempDir(),
		StunPrimary:   "off",
		StunSecondary: "off",
		Log:           &lockedBuf{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	path := statusFilePath(dir)
	var ls liveStatus
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			if jerr := json.Unmarshal(b, &ls); jerr == nil && ls.State == stateReconnecting {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run never published a reconnecting status (read err %v)", err)
		}
		time.Sleep(2 * time.Millisecond)
	}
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
	t.Setenv(ssh443Env, "off")
	swapRetrySeams(t, time.Hour, func(context.Context, Config, *innerServer, *directLink, *bool, bool) error {
		return errors.New("dial tcp 203.0.113.7:22: connection refused")
	})
	base := t.TempDir()
	state := filepath.Join(base, "state")
	data := filepath.Join(base, "data") // must be created by Run
	cfg := Config{
		Server:        "tunn.sh",
		StateDir:      state,
		DataDir:       data,
		CacheDir:      filepath.Join(base, "cache"),
		StunPrimary:   "off",
		StunSecondary: "off",
		Log:           &lockedBuf{},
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
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("host key mode = %o, want 600", perm)
	}
	di, err := os.Stat(data)
	if err != nil {
		t.Fatalf("data dir not created: %v", err)
	}
	if perm := di.Mode().Perm(); perm != 0o700 {
		t.Errorf("data dir mode = %o, want 700", perm)
	}
	if _, err := os.Stat(filepath.Join(state, "host_ed25519")); !os.IsNotExist(err) {
		t.Errorf("host key present in the state dir (stat err = %v), want it only in $data", err)
	}
}

// Run refuses to start without a resolvable data dir rather than falling back
// to $state (or a relative path): the identity has exactly one home.
func TestRunRefusesWithoutDataDir(t *testing.T) {
	state := t.TempDir()
	err := Run(context.Background(), Config{
		Server:        "tunn.sh",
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
