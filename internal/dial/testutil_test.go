package dial

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

// eventually polls cond until it returns true or timeout elapses, using a
// ticker rather than time.Sleep.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
	}
}

// fakeTimer is a single timer or AfterFunc callback registered on fakeClock.
type fakeTimer struct {
	deadline time.Time
	dur      time.Duration
	ch       chan time.Time
	fn       func()
	stopped  bool
}

// fakeClock is a goroutine-safe controllable clock for deterministic tests
// (e.g. RelayPool idle-reaper, upgradeLoop, migrate, and channelPipe tests)
// without wall-clock sleeps.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeTimer
	armed   chan struct{}
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{
		now:   start,
		armed: make(chan struct{}, 1),
	}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) notifyArmed() {
	select {
	case c.armed <- struct{}{}:
	default:
	}
}

func (c *fakeClock) removeLocked(target *fakeTimer) {
	for i, ft := range c.waiters {
		if ft == target {
			c.waiters[i] = c.waiters[len(c.waiters)-1]
			c.waiters[len(c.waiters)-1] = nil
			c.waiters = c.waiters[:len(c.waiters)-1]
			return
		}
	}
}

func (c *fakeClock) NewTimer(d time.Duration) (<-chan time.Time, func() bool) {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	if d <= 0 {
		ch <- c.now
		c.mu.Unlock()
		return ch, func() bool { return false }
	}
	ft := &fakeTimer{
		deadline: c.now.Add(d),
		dur:      d,
		ch:       ch,
	}
	c.waiters = append(c.waiters, ft)
	c.mu.Unlock()
	c.notifyArmed()
	return ch, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ft.stopped {
			return false
		}
		ft.stopped = true
		c.removeLocked(ft)
		return true
	}
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	if d <= 0 {
		c.mu.Unlock()
		go f()
		return func() bool { return false }
	}
	ft := &fakeTimer{
		deadline: c.now.Add(d),
		dur:      d,
		fn:       f,
	}
	c.waiters = append(c.waiters, ft)
	c.mu.Unlock()
	c.notifyArmed()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ft.stopped {
			return false
		}
		ft.stopped = true
		c.removeLocked(ft)
		return true
	}
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var due []*fakeTimer
	kept := c.waiters[:0]
	for _, ft := range c.waiters {
		if ft.stopped {
			continue
		}
		if !ft.deadline.After(now) {
			ft.stopped = true
			due = append(due, ft)
		} else {
			kept = append(kept, ft)
		}
	}
	c.waiters = kept
	c.mu.Unlock()

	for _, ft := range due {
		if ft.ch != nil {
			ft.ch <- now
		}
		if ft.fn != nil {
			ft.fn()
		}
	}
}

// WaitForDuration blocks until an active timer with duration d is registered on
// the clock, failing t if the bounded timeout elapses.
func (c *fakeClock) WaitForDuration(t *testing.T, d time.Duration) {
	t.Helper()
	has := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, ft := range c.waiters {
			if !ft.stopped && ft.dur == d {
				return true
			}
		}
		return false
	}
	if has() {
		return
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-c.armed:
			if has() {
				return
			}
		case <-timer.C:
			if has() {
				return
			}
			t.Fatalf("timed out waiting for fakeClock timer of %s", d)
		}
	}
}

// WaitForDurationRange blocks until an active timer with duration in
// [minD, maxD] is registered on the clock, failing t if the bounded timeout
// elapses.
func (c *fakeClock) WaitForDurationRange(t *testing.T, minD, maxD time.Duration) {
	t.Helper()
	has := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, ft := range c.waiters {
			if !ft.stopped && ft.dur >= minD && ft.dur <= maxD {
				return true
			}
		}
		return false
	}
	if has() {
		return
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-c.armed:
			if has() {
				return
			}
		case <-timer.C:
			if has() {
				return
			}
			t.Fatalf("timed out waiting for fakeClock timer in [%s, %s]", minD, maxD)
		}
	}
}

// newTestPool returns an isolated RelayPool and closes it on test cleanup so
// parallel tests never share defaultRelayPool or leak reaper goroutines.
func newTestPool(t *testing.T) *RelayPool {
	t.Helper()
	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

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

// fakeRelayTransport is an in-process pure-Go RelayTransport for unit tests:
// it answers punch with punchResp JSON and (when relayBanner is true) serves
// an echo relay pipe prefixed with "SSH-2.0-fake\r\n".
type fakeRelayTransport struct {
	punchResp   string
	relayBanner bool
	relayDialed atomic.Int32
}

func (f *fakeRelayTransport) StartPunch(context.Context) (RelayPunch, error) {
	return &fakeRelayPunch{respJSON: f.punchResp}, nil
}

func (f *fakeRelayTransport) DialRelay(context.Context) (duplex, error) {
	f.relayDialed.Add(1)
	if !f.relayBanner {
		return nil, errors.New("fake relay closed")
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() {
		defer outW.Close()
		_, _ = io.WriteString(outW, "SSH-2.0-fake\r\n")
		_, _ = io.Copy(outW, inR)
	}()
	return &halfClosePipe{r: outR, w: inW}, nil
}

func (f *fakeRelayTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay"}, nil
}

type fakeRelayPunch struct {
	respJSON string
}

func (p *fakeRelayPunch) Exchange(proto.PunchReq) (proto.PunchResp, error) {
	var out proto.PunchResp
	if err := json.Unmarshal([]byte(p.respJSON), &out); err != nil {
		return out, err
	}
	if !out.OK {
		return proto.PunchResp{}, errors.New(out.Error)
	}
	return out, nil
}

func (p *fakeRelayPunch) Close() error { return nil }

type halfClosePipe struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func (p *halfClosePipe) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *halfClosePipe) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *halfClosePipe) CloseWrite() error           { return p.w.Close() }
func (p *halfClosePipe) Close() error {
	_ = p.w.Close()
	return p.r.Close()
}
