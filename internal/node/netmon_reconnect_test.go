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

	"tunn.sh/internal/netwin/yamuxcfg"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/x/link/listener"
)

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
