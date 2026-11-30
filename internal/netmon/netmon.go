// Package netmon detects userspace network changes and host sleep/wake with no
// privileges and no external dependencies: it polls a fingerprint of the
// machine's usable local addresses and compares the wall clock against the
// monotonic clock to notice a suspend/resume, so a tunn.sh node can re-publish
// its host candidates the instant its LAN changes, and a caller can probe a
// live transport the instant its network moves instead of waiting out the
// resume dead-link timeout.
//
// It is deliberately stdlib-only (plus internal/netiface, itself stdlib-only):
// no netlink socket, no CoreFoundation CGO, no routing-table watch. A ~2s poll
// is negligible CPU and works identically on macOS and Linux, which is what the
// caller needs for a Wi-Fi↔5G roam and a laptop wake.
package netmon

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/netiface"
)

// Reason names why a Change was reported.
type Reason string

const (
	// ReasonIface is a change in the local interface/address fingerprint (a
	// Wi-Fi↔5G roam, a new subnet, a link coming up or going down).
	ReasonIface Reason = "iface"
	// ReasonWake is a wall-clock jump that the monotonic clock did not follow,
	// i.e. the host slept and resumed.
	ReasonWake Reason = "wake"
)

// DefaultInterval is how often the fingerprint and the clocks are sampled.
const DefaultInterval = 2 * time.Second

// DefaultWakeThreshold is how far the wall clock may outrun the monotonic clock
// across one poll before it counts as a resume. It comfortably exceeds the poll
// interval, so ordinary scheduling jitter never trips it.
const DefaultWakeThreshold = 5 * time.Second

// Config tunes a Watcher. Zero fields take their defaults.
type Config struct {
	// Interval is the poll period.
	Interval time.Duration
	// WakeThreshold is the wall-vs-monotonic drift that counts as a wake.
	WakeThreshold time.Duration
}

// Change is one detected network event. It carries no payload: the receiver
// re-reads the live state (candidates, transports) itself.
type Change struct {
	Reason Reason
}

// Watcher polls for network changes and sleep/wake and reports them on a
// coalescing channel. Create it with New, drive it with Start, and release it
// with Stop. It is safe for exactly one Start and one Stop.
type Watcher struct {
	interval      time.Duration
	wakeThreshold time.Duration

	// nowFn returns the wall clock (UnixNano) and a monotonic reading (ns) that
	// does not advance while the host is asleep. It is injectable so tests can
	// simulate a suspend deterministically.
	nowFn func() (wall, mono int64)
	// snapFn returns a canonical fingerprint of the local addresses. Injectable
	// for tests.
	snapFn func() string

	changes chan Change
	stopCh  chan struct{}
	done    chan struct{}

	start     time.Time
	startOnce sync.Once
	stopOnce  sync.Once
	started   atomic.Bool
}

// New returns a Watcher with the given config (zero fields defaulted).
func New(cfg Config) *Watcher {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.WakeThreshold <= 0 {
		cfg.WakeThreshold = DefaultWakeThreshold
	}
	return &Watcher{
		interval:      cfg.Interval,
		wakeThreshold: cfg.WakeThreshold,
		snapFn:        func() string { return fingerprint(netiface.List()) },
		changes:       make(chan Change, 1),
		stopCh:        make(chan struct{}),
		done:          make(chan struct{}),
		start:         time.Now(),
	}
}

// newWatcher is New with an injected clock and snapshot function, for tests.
func newWatcher(cfg Config, nowFn func() (wall, mono int64), snapFn func() string) *Watcher {
	w := New(cfg)
	if nowFn != nil {
		w.nowFn = nowFn
	}
	if snapFn != nil {
		w.snapFn = snapFn
	}
	return w
}

// Changes returns the channel a change event is delivered on. The channel is
// buffered (size 1) and drops a new event while one is still pending, so the
// poll loop never blocks; a receiver that only needs to know "something
// changed" loses nothing.
func (w *Watcher) Changes() <-chan Change { return w.changes }

// Start begins polling until ctx is cancelled or Stop is called. It is a no-op
// after the first call.
func (w *Watcher) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	w.startOnce.Do(func() {
		w.started.Store(true)
		go w.loop(ctx)
	})
}

// Stop ends the poll loop and returns once it has exited. It is safe to call
// after a ctx cancellation (the loop may already be gone) and more than once.
func (w *Watcher) Stop() {
	w.stopOnce.Do(func() { close(w.stopCh) })
	if w.started.Load() {
		<-w.done
	}
}

// now returns the current (wall, monotonic) reading in nanoseconds.
func (w *Watcher) now() (int64, int64) {
	if w.nowFn != nil {
		return w.nowFn()
	}
	t := time.Now()
	// t.Sub(start) uses the monotonic reading when both carry one: it stalls
	// across a host suspend while UnixNano does not, which is exactly the gap
	// the wake detector looks for.
	return t.UnixNano(), int64(t.Sub(w.start))
}

// loop samples until ctx is done or Stop is called. It is the only goroutine
// the Watcher runs; Stop/ctx-cancel both make it exit and close done.
func (w *Watcher) loop(ctx context.Context) {
	defer close(w.done)
	t := time.NewTicker(w.interval)
	defer t.Stop()

	prevWall, prevMono := w.now()
	prev := w.snapFn()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stopCh:
			return
		case <-t.C:
		}
		cur := w.snapFn()
		wall, mono := w.now()
		var reason Reason
		switch {
		case wall-prevWall-(mono-prevMono) > int64(w.wakeThreshold):
			// Wall time ran ahead of the monotonic clock: the host slept.
			reason = ReasonWake
		case cur != prev:
			reason = ReasonIface
		}
		prev, prevWall, prevMono = cur, wall, mono
		if reason != "" {
			w.emit(Change{Reason: reason})
		}
	}
}

// emit delivers c without ever blocking the poll loop.
func (w *Watcher) emit(c Change) {
	select {
	case w.changes <- c:
	default:
	}
}

// fingerprint is a canonical, order-stable string for a set of local addresses:
// each usable address with its interface prefix length. It is pure so the
// change detector can be tested without a real host.
func fingerprint(addrs []netiface.Addr) string {
	var b strings.Builder
	for _, a := range addrs {
		b.WriteString(a.IP.String())
		b.WriteByte('/')
		b.WriteString(strconv.Itoa(a.Prefix.Bits()))
		b.WriteByte(';')
	}
	return b.String()
}
