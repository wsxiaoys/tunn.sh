// Package netmon detects userspace network changes and host sleep/wake with no
// privileges: on Linux (AF_NETLINK / NETLINK_ROUTE), Darwin (PF_ROUTE), and
// Windows (NotifyIpInterfaceChange / NotifyUnicastIpAddressChange /
// NotifyRouteChange2) it listens for OS-native interface, address, and route
// events with bounded trailing-edge burst coalescing (30ms quiet window, 100ms
// max wait), backed by a 2s polling fallback that also compares wall vs.
// sleep-excluding monotonic clocks to detect host suspend/resume.
package netmon

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
)

// Reason names why a Change was reported.
type Reason = link.NetChangeReason

const (
	// ReasonIface is a change in the local interface/address fingerprint (a
	// Wi-Fi↔5G roam, a new subnet, a link coming up or going down).
	ReasonIface Reason = link.NetChangeIface
	// ReasonWake is a wall-clock jump that the monotonic clock did not follow,
	// i.e. the host slept and resumed.
	ReasonWake Reason = link.NetChangeWake
)

// DefaultInterval is how often the fingerprint and the clocks are sampled.
const DefaultInterval = 2 * time.Second

// DefaultWakeThreshold is how far the wall clock may outrun the monotonic clock
// across one poll before it counts as a resume. It comfortably exceeds the poll
// interval, so ordinary scheduling jitter never trips it.
const DefaultWakeThreshold = 5 * time.Second

// defaultOSDebounce is the trailing-edge quiet window that coalesces bursts of
// OS link/address/route events (e.g. LINK -> IPv4 -> IPv6 -> ROUTE) into a
// single snapshot check.
const defaultOSDebounce = 30 * time.Millisecond

// defaultOSMaxWait caps how long a continuous burst of OS events may defer a
// snapshot check from the first event in the burst, guaranteeing bounded
// detection latency.
const defaultOSMaxWait = 100 * time.Millisecond

// osMonitor is the platform-native event stream (AF_NETLINK on Linux, PF_ROUTE
// on Darwin, IP Helper notifications on Windows). Close unblocks and stops the
// underlying reader or notification handles.
type osMonitor interface {
	Events() <-chan struct{}
	Close() error
}

// Config tunes a Watcher. Zero fields take their defaults.
type Config struct {
	// Interval is the poll period.
	Interval time.Duration
	// WakeThreshold is the wall-vs-monotonic drift that counts as a wake.
	WakeThreshold time.Duration
}

// Change is one detected network event. Fingerprint is the canonical local
// interface/address fingerprint observed when the event was published.
type Change = link.NetChange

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
	// osMonFn opens an optional OS-native network event monitor. Nil disables
	// OS event watching (used by deterministic unit tests with custom clocks).
	osMonFn func() (osMonitor, error)
	// warmNAT64Fn kicks off async NAT64 discovery on startup and invalidation.
	// Nil disables background NAT64 warming (used by deterministic unit tests).
	warmNAT64Fn func()
	debounce    time.Duration
	debounceMax time.Duration

	changes chan Change
	stopCh  chan struct{}
	done    chan struct{}

	// subs holds the extra coalescing streams handed out by Subscribe, so the
	// single poll loop fans an event out to every subscriber.
	subsMu sync.Mutex
	subs   map[chan Change]struct{}

	start     time.Time
	startMono int64
	hasMono   bool

	stateMu sync.Mutex
	started bool
	stopped bool
}

// timeNow returns the current time. Package var so tests can simulate wall
// jumps while exercising Watcher.now() and readPlatformMono directly.
var timeNow = time.Now

func defaultOSMonitor() (osMonitor, error) {
	if time.Now().UTC().Year() == 2000 {
		// Inside a testing/synctest bubble, the fake clock starts at
		// 2000-01-01T00:00:00Z; a blocking OS syscall (poll on netlink/PF_ROUTE)
		// is not durably blocked and would stall fake time. Falling back to the
		// 2s polling loop is also safe on any real host with a year-2000 clock.
		return nil, nil
	}
	return newOSMonitor()
}

func defaultWarmNAT64() {
	if time.Now().UTC().Year() == 2000 {
		// Avoid spawning background OS DNS probes inside a testing/synctest bubble.
		return
	}
	netiface.WarmNAT64()
}

// New returns a Watcher with the given config (zero fields defaulted).
func New(cfg Config) *Watcher {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.WakeThreshold <= 0 {
		cfg.WakeThreshold = DefaultWakeThreshold
	}
	start := timeNow()
	startMono, hasMono := readPlatformMono(start)
	return &Watcher{
		interval:      cfg.Interval,
		wakeThreshold: cfg.WakeThreshold,
		snapFn:        Fingerprint,
		osMonFn:       defaultOSMonitor,
		warmNAT64Fn:   defaultWarmNAT64,
		debounce:      defaultOSDebounce,
		debounceMax:   defaultOSMaxWait,
		changes:       make(chan Change, 1),
		stopCh:        make(chan struct{}),
		done:          make(chan struct{}),
		subs:          map[chan Change]struct{}{},
		start:         start,
		startMono:     startMono,
		hasMono:       hasMono,
	}
}

// newWatcher is New with an injected clock and snapshot function, for tests.
// OS-native event monitoring is disabled by default so tests remain
// deterministic; tests exercising OS events set w.osMonFn explicitly.
func newWatcher(cfg Config, nowFn func() (wall, mono int64), snapFn func() string) *Watcher {
	w := New(cfg)
	w.osMonFn = nil
	w.warmNAT64Fn = nil
	if nowFn != nil {
		w.nowFn = nowFn
	}
	if snapFn != nil {
		w.snapFn = snapFn
	}
	return w
}

// Changes returns the channel a change event is delivered on. The channel is
// buffered (size 1) with latest-wins delivery: if an unread event is still
// pending when a newer one arrives, the stale event is evicted and replaced
// with the latest (preserving ReasonWake if the evicted event was a wake), so
// the poll loop never blocks and slow readers observe the latest fingerprint.
func (w *Watcher) Changes() <-chan Change { return w.changes }

// Subscribe registers an independent, coalescing change stream: every event the
// watcher emits is delivered to the returned buffered (size 1) channel with
// latest-wins replacement (preserving ReasonWake over an unread wake), so a
// slow subscriber never blocks the poll loop and always observes the latest
// fingerprint. unsub removes the subscriber cleanly and is safe to call more
// than once. Changes stays the original single channel for callers that predate
// Subscribe; Subscribe is what the process-wide fan-out builds on.
func (w *Watcher) Subscribe() (<-chan Change, func()) {
	ch := make(chan Change, 1)
	w.subsMu.Lock()
	if w.subs == nil {
		w.subs = map[chan Change]struct{}{}
	}
	w.subs[ch] = struct{}{}
	w.subsMu.Unlock()
	var once sync.Once
	unsub := func() {
		once.Do(func() {
			w.subsMu.Lock()
			delete(w.subs, ch)
			w.subsMu.Unlock()
		})
	}
	return ch, unsub
}

// sharedNew builds the process-wide shared watcher. A package var so a test can
// inject a watcher with an injectable clock.
var sharedNew = func() *Watcher { return New(Config{}) }

var (
	sharedMu      sync.Mutex
	sharedWatcher *Watcher
	sharedStop    context.CancelFunc
	sharedRefs    int
)

// Subscribe returns a change stream shared by every caller in the process: the
// first subscriber starts a single shared *Watcher, every later subscriber
// shares its one polling goroutine, and the watcher is stopped once the last
// subscriber releases (calls the returned func) or its ctx is cancelled. The
// returned release is idempotent, so calling it after a ctx cancellation is
// safe. This is how `tunn _daemon` runs one netmon poll instead of one per
// consumer.
func Subscribe(ctx context.Context) (<-chan Change, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	sharedMu.Lock()
	if sharedWatcher == nil {
		w := sharedNew()
		sctx, cancel := context.WithCancel(context.Background())
		sharedWatcher, sharedStop = w, cancel
		w.Start(sctx)
	}
	w := sharedWatcher
	sharedRefs++
	sharedMu.Unlock()

	ch, unsub := w.Subscribe()
	var once sync.Once
	doRelease := func() {
		once.Do(func() {
			unsub()
			var stopW *Watcher
			var stopCancel context.CancelFunc
			sharedMu.Lock()
			sharedRefs--
			if sharedRefs <= 0 {
				sharedRefs = 0
				stopW, stopCancel = sharedWatcher, sharedStop
				sharedWatcher, sharedStop = nil, nil
			}
			sharedMu.Unlock()
			if stopCancel != nil {
				stopCancel()
			}
			if stopW != nil {
				stopW.Stop()
			}
		})
	}
	stopAfter := context.AfterFunc(ctx, doRelease)
	return ch, func() {
		stopAfter()
		doRelease()
	}
}

// Start begins polling until ctx is cancelled or Stop is called. It is a no-op
// after the first call or after Stop has been called.
func (w *Watcher) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	w.stateMu.Lock()
	if w.started || w.stopped {
		w.stateMu.Unlock()
		return
	}
	w.started = true
	go w.loop(ctx)
	w.stateMu.Unlock()
}

// Stop ends the poll loop and returns once it has exited. It is safe to call
// before Start, after a ctx cancellation (the loop may already be gone), and
// more than once.
func (w *Watcher) Stop() {
	w.stateMu.Lock()
	if !w.stopped {
		w.stopped = true
		close(w.stopCh)
	}
	wait := w.started
	w.stateMu.Unlock()
	if wait {
		<-w.done
	}
}

// now returns the current (wall, monotonic) reading in nanoseconds.
func (w *Watcher) now() (int64, int64) {
	if w.nowFn != nil {
		return w.nowFn()
	}
	t := timeNow()
	if w.hasMono {
		if m, ok := readPlatformMono(t); ok {
			return t.UnixNano(), m - w.startMono
		}
	}
	// On Linux/Darwin (and inside testing/synctest), t.Sub(start) uses the
	// monotonic reading when both carry one: it stalls across a host suspend
	// while UnixNano does not, which is exactly the gap the wake detector
	// looks for.
	return t.UnixNano(), int64(t.Sub(w.start))
}

// loop samples until ctx is done or Stop is called. Stop/ctx-cancel both make
// it exit, close any OS monitor, and close done.
func (w *Watcher) loop(ctx context.Context) {
	defer close(w.done)
	t := time.NewTicker(w.interval)
	defer t.Stop()

	var osEvents <-chan struct{}
	if w.osMonFn != nil {
		if mon, err := w.osMonFn(); err == nil && mon != nil {
			defer func() { _ = mon.Close() }()
			osEvents = mon.Events()
		}
	}

	debounce := w.debounce
	if debounce <= 0 {
		debounce = defaultOSDebounce
	}
	debounceMax := w.debounceMax
	if debounceMax <= 0 {
		debounceMax = defaultOSMaxWait
	}
	if debounceMax < debounce {
		debounceMax = debounce
	}
	var debounceTimer *time.Timer
	var debounceCh <-chan time.Time
	var maxWaitTimer *time.Timer
	var maxWaitCh <-chan time.Time
	stopTimers := func() {
		if debounceTimer != nil {
			debounceTimer.Stop()
			debounceTimer = nil
			debounceCh = nil
		}
		if maxWaitTimer != nil {
			maxWaitTimer.Stop()
			maxWaitTimer = nil
			maxWaitCh = nil
		}
	}
	defer stopTimers()

	prevWall, prevMono := w.now()
	prev := w.snapFn()
	if w.warmNAT64Fn != nil {
		w.warmNAT64Fn()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stopCh:
			return
		case _, ok := <-osEvents:
			if !ok {
				osEvents = nil
				continue
			}
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(debounce)
				debounceCh = debounceTimer.C
				maxWaitTimer = time.NewTimer(debounceMax)
				maxWaitCh = maxWaitTimer.C
			} else {
				// Trailing-edge debounce: extend the quiet window without
				// resetting the max-wait cap.
				debounceTimer.Reset(debounce)
			}
			continue
		case <-debounceCh:
			stopTimers()
		case <-maxWaitCh:
			stopTimers()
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
			w.emit(Change{Reason: reason, Fingerprint: cur})
		}
	}
}

// deliverLatest delivers c to a size-1 buffered channel without blocking. If
// an unread event is already pending, it is replaced with c so slow consumers
// observe the latest fingerprint; if the evicted event had ReasonWake and c
// does not, ReasonWake is preserved so host sleep/wake is never lost.
func deliverLatest(ch chan Change, c Change) {
	select {
	case ch <- c:
		return
	default:
	}
	select {
	case prev := <-ch:
		if prev.Reason == ReasonWake && c.Reason != ReasonWake {
			c.Reason = ReasonWake
		}
	default:
	}
	select {
	case ch <- c:
	default:
	}
}

// emit invalidates cached NAT64 discovery state and delivers c to the original
// Changes channel and every Subscribe stream without ever blocking the loop.
func (w *Watcher) emit(c Change) {
	netiface.InvalidateNAT64()
	if w.warmNAT64Fn != nil {
		w.warmNAT64Fn()
	}
	deliverLatest(w.changes, c)
	w.subsMu.Lock()
	for ch := range w.subs {
		deliverLatest(ch, c)
	}
	w.subsMu.Unlock()
}

// Fingerprint returns the canonical, order-stable fingerprint of the host's
// current local network interfaces, addresses, and default-route egress.
func Fingerprint() string {
	return fingerprintWithRoute(netiface.ListMonitor(), netiface.LookupDefaultRoute())
}

// fingerprint is a canonical, order-stable string for a set of local addresses:
// IPv4 addresses keep their full IP and prefix length, while IPv6 addresses are
// fingerprinted by their masked network prefix (deduplicated per interface) so
// OS SLAAC temporary privacy address rotations on the same /64 do not emit
// spurious ReasonIface events. It is pure so the change detector can be tested
// without a real host.
func fingerprint(addrs []netiface.Addr) string {
	return fingerprintWithRoute(addrs, netiface.DefaultRoute{})
}

func fingerprintWithRoute(addrs []netiface.Addr, route netiface.DefaultRoute) string {
	if len(addrs) == 0 {
		return ""
	}
	entries := make([]string, 0, len(addrs))
	var seenV6 map[string]struct{}
	for _, a := range addrs {
		isDefault := a.Iface != "" && (a.Iface == route.Iface4 || a.Iface == route.Iface6)
		if !isDefault && netiface.IsNoisyRoamIface(a.Iface) {
			continue
		}
		ip := a.IP.Unmap()
		if ip.Is6() {
			var pfxStr string
			if a.Prefix.IsValid() {
				pfxStr = a.Prefix.Masked().String()
			} else {
				pfxStr = ip.String() + "/0"
			}
			key := a.Iface + ":" + pfxStr
			if seenV6 == nil {
				seenV6 = make(map[string]struct{})
			}
			if _, dup := seenV6[key]; dup {
				continue
			}
			seenV6[key] = struct{}{}
			if a.Iface != "" {
				entries = append(entries, key)
			} else {
				entries = append(entries, pfxStr)
			}
			continue
		}
		var entry strings.Builder
		if a.Iface != "" {
			entry.WriteString(a.Iface)
			entry.WriteByte(':')
		}
		entry.WriteString(a.IP.String())
		entry.WriteByte('/')
		entry.WriteString(strconv.Itoa(a.Prefix.Bits()))
		entries = append(entries, entry.String())
	}
	if len(entries) == 0 {
		return ""
	}
	slices.Sort(entries)
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e)
		b.WriteByte(';')
	}
	if route.Iface4 != "" || route.Gateway4.IsValid() {
		b.WriteString("def4=")
		b.WriteString(route.Iface4)
		if route.Gateway4.IsValid() {
			b.WriteByte('/')
			b.WriteString(route.Gateway4.Unmap().String())
		}
		b.WriteByte(';')
	}
	if route.Iface6 != "" || route.Gateway6.IsValid() {
		b.WriteString("def6=")
		b.WriteString(route.Iface6)
		if route.Gateway6.IsValid() {
			b.WriteByte('/')
			b.WriteString(route.Gateway6.Unmap().WithZone("").String())
		}
		b.WriteByte(';')
	}
	return b.String()
}
