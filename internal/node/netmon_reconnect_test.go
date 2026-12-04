package node

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netmon"
)

// swapNetWatch installs a controllable netmon subscription seam for one test,
// restoring it on cleanup, and returns the fan-out fake Run subscribes through.
// Not safe under t.Parallel (it swaps a package var), and no test in this file
// uses it.
func swapNetWatch(t *testing.T) *netmonFake {
	t.Helper()
	f := &netmonFake{}
	restore := setSubscribeNetmon(f.subscribe)
	t.Cleanup(restore)
	return f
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

// swapSubscribeNetmon installs a controllable netmon subscription seam for one
// test, restoring it on cleanup. Not safe under t.Parallel (it swaps a package
// var), and no test that uses it is parallel.
func swapSubscribeNetmon(fn func(context.Context) (<-chan netmon.Change, func())) func() {
	return setSubscribeNetmon(fn)
}

// setSubscribeNetmon swaps the subscribeNetmon seam under netmonSeamMu — the
// same lock every reader (netmonSubscribe) takes — and returns a restore func.
// The lock is what orders the swap against a reader left over by an earlier
// test: a listener's keepaliveLoop reads the seam through netmonSubscribe, and
// a goroutine a finished test spawned can still reach that read, so without the
// lock the swap races it.
func setSubscribeNetmon(fn func(context.Context) (<-chan netmon.Change, func())) func() {
	netmonSeamMu.Lock()
	prev := subscribeNetmon
	subscribeNetmon = fn
	netmonSeamMu.Unlock()
	return func() {
		netmonSeamMu.Lock()
		subscribeNetmon = prev
		netmonSeamMu.Unlock()
	}
}

// withPingTimeout shrinks netmonPingTimeout for one test and returns the
// restore func, so a liveness probe runs in milliseconds instead of seconds.
func withPingTimeout(t *testing.T, d time.Duration) func() {
	t.Helper()
	prev := netmonPingTimeout
	netmonPingTimeout = d
	return func() { netmonPingTimeout = prev }
}

// await polls cond until it holds or the deadline passes.
func await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestJitterBackoffBounds: the reconnect delay stays within ±20% of its base
// (never zero, never wildly longer) and varies across samples — the whole point
// is that a herd of nodes does not retry in lockstep when an edge restarts.
func TestJitterBackoffBounds(t *testing.T) {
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
	t.Setenv(ssh443Env, "off")
	var attempts int32
	swapRetrySeams(t, 10*time.Second, func(context.Context, Config, *innerServer, *directLink, *bool, bool) error {
		atomic.AddInt32(&attempts, 1)
		return errors.New("dial tcp 203.0.113.7:22: network is unreachable")
	})
	fw := swapNetWatch(t)

	log := &lockedBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, retryConfig(t, log)) }()

	// Wait until Run is sleeping in the 10s initial-retry backoff: only the
	// netmon event below can get us out of it in under 200ms.
	await(t, "Run to enter its retry backoff", func() bool {
		return atomic.LoadInt32(&attempts) >= 1 && strings.Contains(log.String(), "retrying in")
	})

	start := time.Now()
	fw.fire(netmon.ReasonWake)
	await(t, "Run to retry after the netmon change", func() bool {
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
	t.Setenv(ssh443Env, "off")
	var attempts int32
	swapRetrySeams(t, 10*time.Second, func(ctx context.Context, _ Config, _ *innerServer, _ *directLink, connected *bool, _ bool) error {
		if atomic.AddInt32(&attempts, 1) == 1 {
			*connected = true // a successful handshake, then a drop
			return errors.New("relay closed")
		}
		<-ctx.Done() // a live connection held until the test cancels
		return ctx.Err()
	})
	fw := swapNetWatch(t)

	log := &lockedBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, retryConfig(t, log)) }()

	await(t, "Run to enter its post-disconnect backoff", func() bool {
		return atomic.LoadInt32(&attempts) >= 1 && strings.Contains(log.String(), "disconnected")
	})

	start := time.Now()
	fw.fire(netmon.ReasonIface)
	await(t, "Run to retry after the netmon change", func() bool {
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
	defer withPingTimeout(t, 50*time.Millisecond)()

	client, peer := net.Pipe()
	sess, err := yamux.Client(client, yamuxConfig())
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	defer sess.Close()
	psess, err := yamux.Server(peer, yamuxConfig())
	if err != nil {
		t.Fatalf("yamux.Server: %v", err)
	}
	defer psess.Close()

	changes := make(chan netmon.Change, 1)
	log := &lockedBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		watchTunnel(ctx, sess, changes, log, func() { t.Error("watchTunnel tore down a healthy tunnel") }, done)
	}()

	changes <- netmon.Change{Reason: netmon.ReasonIface}
	// Wait well past the (shrunk) probe timeout: if the session were deemed
	// dead the watcher would have exited and torn it down by now.
	time.Sleep(300 * time.Millisecond)
	select {
	case <-stopped:
		t.Fatal("watchTunnel exited after a change its tunnel survived")
	default:
	}
	if _, err := sess.Ping(); err != nil {
		t.Fatalf("healthy session stopped answering Ping: %v", err)
	}
	if s := log.String(); s != "" {
		t.Fatalf("watchTunnel logged on a healthy change:\n%s", s)
	}

	close(done)
	<-stopped
}

// TestWatchTunnelTearsDownHungSession: a half-open SSH pipe (a laptop that
// slept, a Wi-Fi switch the relay leg did not ride out) answers nothing, so a
// network change must tear it down within netmonPingTimeout and log it.
func TestWatchTunnelTearsDownHungSession(t *testing.T) {
	defer withPingTimeout(t, 50*time.Millisecond)()

	bc := newBlackhole()
	sess, err := yamux.Client(bc, yamuxConfig())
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
		watchTunnel(ctx, sess, changes, log, func() {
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
		t.Fatalf("teardown took %v, want within netmonPingTimeout (50ms)", elapsed)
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
	t.Setenv(ssh443Env, "off")
	defer withPingTimeout(t, 50*time.Millisecond)()

	var attempts int32
	ready := make(chan struct{})
	// The connect seam stands in for runOnce: the first attempt brings up a live
	// tunnel that a netmon event leaves half-open, so watchTunnel tears it down
	// and the attempt returns errTunnelNetChanged — exactly what the real runOnce
	// returns on a netmon teardown (see TestWatchTunnelTearsDownHungSession). A
	// second attempt holds a connection until the test cancels.
	swapRetrySeams(t, 10*time.Second, func(ctx context.Context, _ Config, _ *innerServer, _ *directLink, connected *bool, _ bool) error {
		if atomic.AddInt32(&attempts, 1) > 1 {
			*connected = true
			<-ctx.Done()
			return ctx.Err()
		}
		bc := newBlackhole()
		sess, err := yamux.Client(bc, yamuxConfig())
		if err != nil {
			return err
		}
		changes, unsub := netmonSubscribe()(ctx)
		if unsub != nil {
			defer unsub()
		}
		tunnelDone := make(chan struct{})
		torn := make(chan struct{})
		var once sync.Once
		go watchTunnel(ctx, sess, changes, io.Discard, func() {
			once.Do(func() { close(torn) })
			sess.Close()
			bc.Close()
		}, tunnelDone)
		close(ready)
		<-torn
		close(tunnelDone)
		return errTunnelNetChanged
	})
	fw := swapNetWatch(t)

	log := &lockedBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, retryConfig(t, log)) }()

	// Wait until the first attempt has a live tunnel under watch, then move the
	// network: only the netmon teardown can end that attempt.
	await(t, "the first tunnel to come up", func() bool {
		select {
		case <-ready:
			return true
		default:
			return false
		}
	})

	start := time.Now()
	fw.fire(netmon.ReasonWake)
	await(t, "Run to reconnect after the tunnel teardown", func() bool {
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
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		watchTunnel(context.Background(), nil, nil, io.Discard, func() {}, nil)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("watchTunnel with a nil watcher did not return")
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
