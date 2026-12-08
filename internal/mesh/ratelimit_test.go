package mesh

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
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
	if got := shape(near, 0, DefaultSessionBurst); got != io.ReadWriteCloser(near) {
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

// abort ends a write and a read waiting on an empty bucket at once.
func TestShapedStreamAbortEndsWaits(t *testing.T) {
	t.Parallel()
	const bytesPerSec, burst = 1_000, 1_000
	near, far := yamuxStreamPair(t)
	s := shape(near, bytesPerSec, burst)
	go io.Copy(io.Discard, far)
	go far.Write(make([]byte, 10_000))

	wrote, read := make(chan error, 1), make(chan error, 1)
	go func() { _, err := s.Write(make([]byte, 10_000)); wrote <- err }() // 10 s at this rate
	go func() { _, err := io.ReadFull(s, make([]byte, 10_000)); read <- err }()
	time.Sleep(100 * time.Millisecond)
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
