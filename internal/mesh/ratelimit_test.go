package mesh

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"golang.org/x/time/rate"

	"tunn.sh/internal/proto"
)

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
func TestShapedStreamPacesBothDirectionsTogether(t *testing.T) {
	t.Parallel()
	const bytesPerSec, burst = 100_000, 20_000
	near, far := yamuxStreamPair(t)
	s := shape(near, bytesPerSec, burst)
	go io.Copy(io.Discard, far)

	start := time.Now()
	if _, err := s.Write(make([]byte, burst)); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("a burst-sized write took %s; want no wait", d)
	}

	// The bucket is empty: 30 KB more is 0.3 s, written and read alike.
	start = time.Now()
	if _, err := s.Write(make([]byte, 15_000)); err != nil {
		t.Fatal(err)
	}
	go far.Write(make([]byte, 15_000))
	if _, err := io.ReadFull(s, make([]byte, 15_000)); err != nil {
		t.Fatal(err)
	}
	d := time.Since(start)
	t.Logf("30 KB past the burst, written and read, in %s (want ≈ 300ms)", d)
	if d < 250*time.Millisecond || d > 600*time.Millisecond {
		t.Fatalf("30 KB past the burst took %s; want ≈ 300ms at %d B/s", d, bytesPerSec)
	}
}

// A wait never asks for more than the burst (WaitN would fail), and one
// wait is at most 1/shapeSlicesPerSecond of a second of the rate.
func TestShapedStreamSliceBoundedByBurst(t *testing.T) {
	t.Parallel()
	near, _ := yamuxStreamPair(t)
	if s := shape(near, 125_000, 8_000_000).(*shapedStream); s.slice != 125_000/shapeSlicesPerSecond {
		t.Fatalf("slice = %d; want %d", s.slice, 125_000/shapeSlicesPerSecond)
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
func TestNodeSharedLimiterBurstAndRate(t *testing.T) {
	t.Parallel()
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
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("initial burst took %s; want no wait", d)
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
	if d < 150*time.Millisecond || d > 500*time.Millisecond {
		t.Fatalf("second stream burst-sized write took %s; want ≈ 200ms (no fresh burst)", d)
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
	if d < 250*time.Millisecond || d > 650*time.Millisecond {
		t.Fatalf("two concurrent 15 KB writes took %s; want ≈ 300ms aggregate", d)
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
