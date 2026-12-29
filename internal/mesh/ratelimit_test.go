package mesh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/yamux"
	"golang.org/x/time/rate"

	"tunn.sh/internal/metrics"
	"tunn.sh/internal/proto"
)

func TestRateLimitDefaults(t *testing.T) {
	t.Parallel()
	if DefaultNodeRate != 1_250_000 {
		t.Errorf("DefaultNodeRate = %d; want 1250000", DefaultNodeRate)
	}
	if DefaultNodeBurst != 10_000_000 {
		t.Errorf("DefaultNodeBurst = %d; want 10000000", DefaultNodeBurst)
	}
	if MaxNodeDataStreams != 48 {
		t.Errorf("MaxNodeDataStreams = %d; want 48", MaxNodeDataStreams)
	}
}

// yamuxStreamPair is one yamux stream over an in-memory pipe: near is the
// end a test shapes, far the node's end.
func yamuxStreamPair(t *testing.T) (near, far *yamux.Stream) {
	t.Helper()
	a, b := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	client, err := yamux.Client(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close(); server.Close() })
	accepted := make(chan *yamux.Stream, 1)
	go func() { st, _ := server.AcceptStream(); accepted <- st }()
	near, err = client.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	// A stream is announced by its first frame.
	if _, err := near.Write([]byte{0}); err != nil {
		t.Fatal(err)
	}
	far = <-accepted
	if _, err := io.ReadFull(far, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	return near, far
}

// drainInBackground copies rc to io.Discard until closed and joins the
// goroutine in t.Cleanup so testing/synctest bubbles exit cleanly.
func drainInBackground(t *testing.T, rc io.ReadCloser) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, rc)
	}()
	t.Cleanup(func() {
		_ = rc.Close()
		<-done
	})
}

// Rate 0 is no limit: the stream is not wrapped at all.
func TestShapeOffReturnsStream(t *testing.T) {
	t.Parallel()
	near, _ := yamuxStreamPair(t)
	if got := shape(near, 0, DefaultNodeBurst); got != io.ReadWriteCloser(near) {
		t.Fatalf("shape at rate 0 = %T; want the stream itself", got)
	}
}

// The burst passes at once; past it, writes and reads share one bucket and
// are paced at the rate.
// Note: yamux uses a package-global timerPool (sync.Pool of *time.Timer), so
// tests using yamuxStreamPair cannot run inside testing/synctest without
// poisoning non-bubble yamux callers; instead this test runs serially with
// CI-safe upper bounds.
func TestShapedStreamPacesBothDirectionsTogether(t *testing.T) {
	const bytesPerSec, burst = 100_000, 20_000
	near, far := yamuxStreamPair(t)
	s := shape(near, bytesPerSec, burst)
	go io.Copy(io.Discard, far)

	start := time.Now()
	if _, err := s.Write(make([]byte, burst)); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("a burst-sized write took %s; want no wait (<2s)", d)
	}

	// The bucket is empty: 30 KB more is 0.3 s, written and read alike.
	start = time.Now()
	if _, err := s.Write(make([]byte, 15_000)); err != nil {
		t.Fatal(err)
	}
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		_, _ = far.Write(make([]byte, 15_000))
	}()
	if _, err := io.ReadFull(s, make([]byte, 15_000)); err != nil {
		t.Fatal(err)
	}
	<-writeDone
	d := time.Since(start)
	t.Logf("30 KB past the burst, written and read, in %s (want ≈ 300ms)", d)
	if d < 250*time.Millisecond || d > 2*time.Second {
		t.Fatalf("30 KB past the burst took %s; want >= 250ms and <= 2s (nominal 300ms at %d B/s)", d, bytesPerSec)
	}
}

// A wait never asks for more than the burst (WaitN would fail), and one
// wait is at most 1/shapeSlicesPerSecond of a second of the rate.
func TestShapedStreamSliceBoundedByBurst(t *testing.T) {
	t.Parallel()
	near, _ := yamuxStreamPair(t)
	if s := shape(near, DefaultNodeRate, DefaultNodeBurst).(*shapedStream); s.slice != DefaultNodeRate/shapeSlicesPerSecond {
		t.Fatalf("slice = %d; want %d", s.slice, DefaultNodeRate/shapeSlicesPerSecond)
	}
	if s := shape(near, 1_000_000, 4_000).(*shapedStream); s.slice != 4_000 {
		t.Fatalf("slice = %d; want the burst, 4000", s.slice)
	}
}

// waitLimiterTokens polls until lim.Tokens() drops below threshold (proving
// WaitN has reserved tokens and is blocked waiting for refill).
func waitLimiterTokens(t *testing.T, lim *rate.Limiter, below float64) {
	t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for lim.Tokens() >= below {
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("limiter tokens = %.1f; did not drop below %.1f", lim.Tokens(), below)
		}
	}
}

// abort ends a write and a read waiting on an empty bucket at once.
func TestShapedStreamAbortEndsWaits(t *testing.T) {
	t.Parallel()
	const bytesPerSec, burst = 1_000, 1_000
	near, far := yamuxStreamPair(t)
	s := shape(near, bytesPerSec, burst).(*shapedStream)
	go io.Copy(io.Discard, far)
	go far.Write(make([]byte, 10_000))

	wrote, read := make(chan error, 1), make(chan error, 1)
	go func() { _, err := s.Write(make([]byte, 10_000)); wrote <- err }() // 10 s at this rate
	go func() { _, err := io.ReadFull(s, make([]byte, 10_000)); read <- err }()
	waitLimiterTokens(t, s.lim, 0)
	start := time.Now()
	abort(s)
	for name, ch := range map[string]chan error{"write": wrote, "read": read} {
		select {
		case err := <-ch:
			if err == nil {
				t.Fatalf("%s finished without error after abort", name)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s still waiting %s after abort", name, time.Since(start))
		}
	}
}

func TestIsDataStream(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{proto.StreamSSH, proto.StreamSSHResume} {
		if !isDataStream(kind) {
			t.Errorf("isDataStream(%q) = false; want true", kind)
		}
	}
	for _, kind := range []string{proto.StreamPunch, proto.StreamRelay, proto.StreamDiag, "", "other"} {
		if isDataStream(kind) {
			t.Errorf("isDataStream(%q) = true; want false", kind)
		}
	}
}

// Data streams on the same Node share one token bucket: spending the burst on
// one stream leaves the next stream with no fresh burst, and concurrent streams
// share the aggregate rate.
// Runs serially (see yamux timerPool note on TestShapedStreamPacesBothDirectionsTogether).
func TestNodeSharedLimiterBurstAndRate(t *testing.T) {
	const bytesPerSec, burst = 100_000, 20_000
	var n Node // direct struct construction: limiter initializes lazily

	near1, far1 := yamuxStreamPair(t)
	go io.Copy(io.Discard, far1)
	lim, slice := n.limiter(bytesPerSec, burst)
	s1 := shapeWithLimiter(near1, lim, slice)

	// Stream 1 spends the entire burst immediately.
	start := time.Now()
	if _, err := s1.Write(make([]byte, burst)); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("initial burst took %s; want no wait (<2s)", d)
	}
	abort(s1)

	// Opening a second stream immediately after cannot harvest a fresh burst.
	near2, far2 := yamuxStreamPair(t)
	go io.Copy(io.Discard, far2)
	lim2, slice2 := n.limiter(bytesPerSec, burst)
	if lim2 != lim {
		t.Fatal("Node.limiter returned a different *rate.Limiter on second call")
	}
	s2 := shapeWithLimiter(near2, lim2, slice2)
	start = time.Now()
	if _, err := s2.Write(make([]byte, burst)); err != nil {
		t.Fatal(err)
	}
	d := time.Since(start)
	if d < 150*time.Millisecond || d > 2*time.Second {
		t.Fatalf("second stream burst-sized write took %s; want >= 150ms and <= 2s (nominal 200ms, no fresh burst)", d)
	}

	// Two concurrent streams sharing the depleted bucket share the aggregate rate:
	// 15 KB each = 30 KB total at 100 KB/s ≈ 300ms.
	near3, far3 := yamuxStreamPair(t)
	go io.Copy(io.Discard, far3)
	s3 := shapeWithLimiter(near3, lim, slice)
	start = time.Now()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); _, errs[0] = s2.Write(make([]byte, 15_000)) }()
	go func() { defer wg.Done(); _, errs[1] = s3.Write(make([]byte, 15_000)) }()
	wg.Wait()
	d = time.Since(start)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent stream %d write: %v", i, err)
		}
	}
	if d < 250*time.Millisecond || d > 2*time.Second {
		t.Fatalf("two concurrent 15 KB writes took %s; want >= 250ms and <= 2s (nominal 300ms aggregate)", d)
	}
}

// Aborting one stream sharing a Node's limiter cancels only its own WaitN and
// does not disturb another stream sharing the same limiter.
func TestSharedLimiterAbortIsolatesStreams(t *testing.T) {
	t.Parallel()
	const bytesPerSec, burst = 100_000, 10_000
	var n Node
	lim, slice := n.limiter(bytesPerSec, burst)

	near1, far1 := yamuxStreamPair(t)
	near2, far2 := yamuxStreamPair(t)
	go io.Copy(io.Discard, far1)
	go io.Copy(io.Discard, far2)

	s1 := shapeWithLimiter(near1, lim, slice)
	s2 := shapeWithLimiter(near2, lim, slice)

	// Drain the burst so both streams must wait on the shared limiter.
	if _, err := s1.Write(make([]byte, burst)); err != nil {
		t.Fatal(err)
	}

	err1 := make(chan error, 1)
	err2 := make(chan error, 1)
	go func() { _, err := s1.Write(make([]byte, 200_000)); err1 <- err }() // 2s
	go func() { _, err := s2.Write(make([]byte, 20_000)); err2 <- err }()  // 200ms

	// Wait until both streams have reserved a slice on the depleted bucket.
	waitLimiterTokens(t, lim, -float64(slice))
	start := time.Now()
	abort(s1)

	select {
	case err := <-err1:
		if err == nil {
			t.Fatal("aborted stream 1 finished without error")
		}
	case <-time.After(time.Second):
		t.Fatalf("aborted stream 1 still blocked after %s", time.Since(start))
	}

	select {
	case err := <-err2:
		if err != nil {
			t.Fatalf("sibling stream 2 failed after stream 1 abort: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sibling stream 2 timed out after stream 1 abort")
	}
}

func TestRateLimiterOffAndNilSafety(t *testing.T) {
	t.Parallel()
	if lim := NewRateLimiter(0, DefaultNodeBurst); lim != nil {
		t.Fatalf("NewRateLimiter(0, ...) = %#v; want nil", lim)
	}
	if lim := NewRateLimiter(-100, DefaultNodeBurst); lim != nil {
		t.Fatalf("NewRateLimiter(-100, ...) = %#v; want nil", lim)
	}

	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })

	var nilLim *RateLimiter
	if nilLim.WithMetrics(metrics.New("test")) != nil {
		t.Fatal("nil RateLimiter.WithMetrics != nil")
	}
	if got := nilLim.WrapConn(context.Background(), a); got != a {
		t.Fatalf("nil RateLimiter.WrapConn = %T; want original conn", got)
	}
	if got := nilLim.WrapReadWriteCloser(context.Background(), a); got != io.ReadWriteCloser(a) {
		t.Fatalf("nil RateLimiter.WrapReadWriteCloser = %T; want original rwc", got)
	}

	zeroLim := &RateLimiter{}
	if got := zeroLim.WrapConn(context.Background(), a); got != a {
		t.Fatalf("zero RateLimiter.WrapConn = %T; want original conn", got)
	}
	if got := zeroLim.WrapReadWriteCloser(context.Background(), a); got != io.ReadWriteCloser(a) {
		t.Fatalf("zero RateLimiter.WrapReadWriteCloser = %T; want original rwc", got)
	}

	active := NewRateLimiter(100_000, 10_000)
	if active.WrapConn(context.Background(), nil) != nil {
		t.Fatal("WrapConn(nil) != nil")
	}
	if active.WrapReadWriteCloser(context.Background(), nil) != nil {
		t.Fatal("WrapReadWriteCloser(nil) != nil")
	}
	// Nil context is normalized to context.Background() without panicking.
	wrapped := active.WrapConn(nil, a) //nolint:staticcheck // intentionally testing nil ctx fallback
	t.Cleanup(func() { _ = wrapped.Close() })
}

func TestRateLimiterWrapConnSharedBucketAndNetConnMethods(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const bytesPerSec, burst = 100_000, 20_000
		lim := NewRateLimiter(bytesPerSec, burst)

		a1, b1 := net.Pipe()
		t.Cleanup(func() { _ = a1.Close(); _ = b1.Close() })
		drainInBackground(t, b1)

		c1 := lim.WrapConn(context.Background(), a1)
		defer c1.Close()

		// net.Conn metadata and deadline methods delegate cleanly to the inner conn.
		if c1.LocalAddr() != a1.LocalAddr() || c1.RemoteAddr() != a1.RemoteAddr() {
			t.Fatalf("addrs = (%v, %v); want (%v, %v)", c1.LocalAddr(), c1.RemoteAddr(), a1.LocalAddr(), a1.RemoteAddr())
		}
		if err := c1.SetDeadline(time.Time{}); err != nil {
			t.Fatalf("SetDeadline: %v", err)
		}
		if err := c1.SetReadDeadline(time.Time{}); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		if err := c1.SetWriteDeadline(time.Time{}); err != nil {
			t.Fatalf("SetWriteDeadline: %v", err)
		}

		// Conn 1 spends the burst unshaped.
		start := time.Now()
		if _, err := c1.Write(make([]byte, burst)); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Fatalf("initial burst took %s; want no wait", d)
		}

		// Conn 2 shares the depleted bucket across both Write and Read directions:
		// 15 KB write + 15 KB read = 30 KB at 100 KB/s ≈ 300ms.
		a2, b2 := net.Pipe()
		t.Cleanup(func() { _ = a2.Close(); _ = b2.Close() })
		c2 := lim.WrapConn(context.Background(), a2)
		defer c2.Close()

		start = time.Now()
		readDone := make(chan error, 1)
		go func() {
			if _, err := io.CopyN(io.Discard, b2, 15_000); err != nil {
				readDone <- err
				return
			}
			_, err := b2.Write(make([]byte, 15_000))
			readDone <- err
		}()
		if _, err := c2.Write(make([]byte, 15_000)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(c2, make([]byte, 15_000)); err != nil {
			t.Fatal(err)
		}
		if err := <-readDone; err != nil {
			t.Fatal(err)
		}
		d := time.Since(start)
		if d < 250*time.Millisecond || d > 650*time.Millisecond {
			t.Fatalf("30 KB read+write on shared depleted bucket took %s; want ≈ 300ms", d)
		}

		// Two concurrent wrapped conns share aggregate rate: 15 KB each = 30 KB ≈ 300ms.
		a3, b3 := net.Pipe()
		t.Cleanup(func() { _ = a3.Close(); _ = b3.Close() })
		drainInBackground(t, b3)
		drainInBackground(t, b2)
		c3 := lim.WrapConn(context.Background(), a3)
		defer c3.Close()

		start = time.Now()
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() { defer wg.Done(); _, errs[0] = c2.Write(make([]byte, 15_000)) }()
		go func() { defer wg.Done(); _, errs[1] = c3.Write(make([]byte, 15_000)) }()
		wg.Wait()
		d = time.Since(start)
		for i, err := range errs {
			if err != nil {
				t.Fatalf("concurrent conn %d write: %v", i, err)
			}
		}
		if d < 250*time.Millisecond || d > 650*time.Millisecond {
			t.Fatalf("two concurrent 15 KB writes took %s; want ≈ 300ms aggregate", d)
		}
	})
}

func TestRateLimiterWrapReadWriteCloserAndReadFrom(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const bytesPerSec, burst = 100_000, 10_000
		lim := NewRateLimiter(bytesPerSec, burst)

		a, b := net.Pipe()
		t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
		drainInBackground(t, b)

		s := lim.WrapReadWriteCloser(context.Background(), a)
		defer s.Close()

		if _, ok := s.(io.ReaderFrom); !ok {
			t.Fatalf("wrapped io.ReadWriteCloser (%T) does not implement io.ReaderFrom", s)
		}

		// Copy burst + 20 KB through io.Copy (exercises ReadFrom): 20 KB past burst ≈ 200ms.
		start := time.Now()
		n, err := io.Copy(s, bytes.NewReader(make([]byte, burst+20_000)))
		if err != nil {
			t.Fatalf("io.Copy: %v", err)
		}
		if n != burst+20_000 {
			t.Fatalf("copied %d bytes; want %d", n, burst+20_000)
		}
		d := time.Since(start)
		if d < 150*time.Millisecond || d > 500*time.Millisecond {
			t.Fatalf("io.Copy took %s; want ≈ 200ms past burst", d)
		}
	})
}

func TestRateLimiterContextCancelAndCloseIsolation(t *testing.T) {
	t.Parallel()
	const bytesPerSec, burst = 100_000, 10_000
	lim := NewRateLimiter(bytesPerSec, burst)

	// Verify already-cancelled context returns immediately even when burst tokens
	// are available and metrics are attached.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	ca, cb := net.Pipe()
	t.Cleanup(func() { _ = ca.Close(); _ = cb.Close() })
	cCanceled := lim.WithMetrics(metrics.New("test")).WrapConn(canceledCtx, ca)
	if _, err := cCanceled.Write([]byte("hi")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Write on canceled ctx = %v; want context.Canceled", err)
	}
	if _, err := cCanceled.Read(make([]byte, 4)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read on canceled ctx = %v; want context.Canceled", err)
	}
	if _, err := io.Copy(cCanceled, bytes.NewReader([]byte("hi"))); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadFrom on canceled ctx = %v; want context.Canceled", err)
	}

	// Drain burst so both conns must wait on the shared limiter.
	a1, b1 := net.Pipe()
	a2, b2 := net.Pipe()
	t.Cleanup(func() { _ = a1.Close(); _ = b1.Close(); _ = a2.Close(); _ = b2.Close() })
	go io.Copy(io.Discard, b1)
	go io.Copy(io.Discard, b2)

	ctx1, cancel1 := context.WithCancel(context.Background())
	c1 := lim.WrapConn(ctx1, a1)
	c2 := lim.WrapConn(context.Background(), a2)
	defer c2.Close()

	if _, err := c1.Write(make([]byte, burst)); err != nil {
		t.Fatal(err)
	}

	// Start a long write and read on c1 plus a short write on sibling c2.
	go func() { _, _ = b1.Write(make([]byte, 10_000)) }()
	errWrite1 := make(chan error, 1)
	errRead1 := make(chan error, 1)
	errWrite2 := make(chan error, 1)
	go func() { _, err := c1.Write(make([]byte, 200_000)); errWrite1 <- err }()
	go func() { _, err := io.ReadFull(c1, make([]byte, 10_000)); errRead1 <- err }()
	go func() { _, err := c2.Write(make([]byte, 20_000)); errWrite2 <- err }()

	waitLimiterTokens(t, lim.lim, -float64(lim.slice))
	start := time.Now()
	cancel1()

	for name, ch := range map[string]chan error{"c1 write": errWrite1, "c1 read": errRead1} {
		select {
		case err := <-ch:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s error = %v; want context.Canceled", name, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s still blocked %s after context cancel", name, time.Since(start))
		}
	}
	_ = c1.Close()

	select {
	case err := <-errWrite2:
		if err != nil {
			t.Fatalf("sibling c2 failed after c1 context cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sibling c2 timed out after c1 context cancel")
	}

	// Closing a wrapped conn also cancels its pending WaitN immediately without
	// disturbing sibling conns.
	a3, b3 := net.Pipe()
	t.Cleanup(func() { _ = a3.Close(); _ = b3.Close() })
	go io.Copy(io.Discard, b3)
	c3 := lim.WrapConn(context.Background(), a3)
	errWrite3 := make(chan error, 1)
	go func() { _, err := c3.Write(make([]byte, 200_000)); errWrite3 <- err }()
	waitLimiterTokens(t, lim.lim, 0)
	if err := c3.Close(); err != nil {
		t.Fatalf("c3.Close: %v", err)
	}
	select {
	case err := <-errWrite3:
		if err == nil {
			t.Fatal("c3 write finished without error after Close")
		}
	case <-time.After(time.Second):
		t.Fatal("c3 write still blocked after Close")
	}
}

// Wrapping and closing many connections against a long-lived parent context
// must not spawn or leak goroutines.
func TestRateLimiterNoGoroutineLeak(t *testing.T) {
	lim := NewRateLimiter(DefaultNodeRate, DefaultNodeBurst)
	parentCtx, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()

	runtime.GC()
	before := runtime.NumGoroutine()

	for range 200 {
		a, b := net.Pipe()
		c := lim.WrapConn(parentCtx, a)
		_ = c.Close()
		_ = b.Close()
	}

	runtime.GC()
	after := runtime.NumGoroutine()
	if after > before+5 {
		t.Fatalf("goroutines grew from %d to %d after 200 WrapConn/Close cycles", before, after)
	}
}

func TestRateLimiterWithMetrics(t *testing.T) {
	t.Parallel()
	m := metrics.New("test")
	base := NewRateLimiter(100_000, 1_000)
	lim := base.WithMetrics(m)

	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	go io.Copy(io.Discard, b)

	c := lim.WrapConn(context.Background(), a)
	defer c.Close()

	// Exceed the 1 KB burst so at least one wait records a throttle event.
	if _, err := c.Write(make([]byte, 6_000)); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	m.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d; want 200", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "tunn_relay_throttled_total ") {
		t.Fatalf("metrics output missing tunn_relay_throttled_total:\n%s", body)
	}
	if strings.Contains(body, "tunn_relay_throttled_total 0\n") {
		t.Fatalf("tunn_relay_throttled_total remained 0 after throttled write:\n%s", body)
	}
}
