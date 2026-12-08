package diag

import (
	"io"
	"net"
	"testing"
	"time"
)

// serve runs Serve on one end of a real TCP loopback connection (so deadlines
// and buffering behave as on a real transport) and returns the caller's Conn.
func serve(t *testing.T) *Conn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			close(done)
			return
		}
		_ = Serve(conn)
		_ = conn.Close()
		close(done)
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return NewConn(conn)
}

// Ping echoes the payload back and returns a plausible round-trip time.
func TestPingEcho(t *testing.T) {
	t.Parallel()
	c := serve(t)
	for _, size := range []int{0, 1, 1000, MaxPayload - 4} {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i)
		}
		rtt, err := c.Ping(payload)
		if err != nil {
			t.Fatalf("ping %d: %v", size, err)
		}
		if rtt <= 0 {
			t.Fatalf("ping %d rtt = %v, want > 0", size, rtt)
		}
	}
}

// An over-large ping payload is refused without hitting the wire.
func TestPingPayloadTooLarge(t *testing.T) {
	t.Parallel()
	c := serve(t)
	if _, err := c.Ping(make([]byte, MaxPayload)); err == nil {
		t.Fatal("a payload over the frame cap was accepted")
	}
}

// A bandwidth upload streams bytes and the node reports a positive count and
// duration; the phase is bounded by the requested length.
func TestBwUp(t *testing.T) {
	t.Parallel()
	c := serve(t)
	res, err := c.BwUp(80 * time.Millisecond)
	if err != nil {
		t.Fatalf("bw-up: %v", err)
	}
	if res.Bytes <= 0 {
		t.Fatalf("bw-up Bytes = %d, want > 0", res.Bytes)
	}
	if res.Duration < 50*time.Millisecond || res.Duration > time.Second {
		t.Fatalf("bw-up Duration = %v, want ~80ms", res.Duration)
	}
	if res.Rate() <= 0 {
		t.Fatalf("bw-up Rate = %v, want > 0", res.Rate())
	}
}

// A bandwidth download streams zero-filled chunks and the caller counts them.
func TestBwDown(t *testing.T) {
	t.Parallel()
	c := serve(t)
	res, err := c.BwDown(80 * time.Millisecond)
	if err != nil {
		t.Fatalf("bw-down: %v", err)
	}
	if res.Bytes <= 0 {
		t.Fatalf("bw-down Bytes = %d, want > 0", res.Bytes)
	}
	if res.Duration < 50*time.Millisecond || res.Duration > time.Second {
		t.Fatalf("bw-down Duration = %v, want ~80ms", res.Duration)
	}
}

// Bye ends the session cleanly: the node's handler returns and the stream is
// usable only until then.
func TestBye(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	served := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			served <- err
			return
		}
		err = Serve(conn)
		_ = conn.Close()
		served <- err
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c := NewConn(conn)
	if _, err := c.Ping(nil); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if err := c.Bye(); err != nil {
		t.Fatalf("bye: %v", err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Serve returned %v after bye, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after bye")
	}
}

// A closing caller ends the handler with a clean EOF, not a hang.
func TestCallerCloseEndsServe(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	served := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			served <- err
			return
		}
		err = Serve(conn)
		_ = conn.Close()
		served <- err
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewConn(conn).Ping(nil); err != nil {
		t.Fatalf("ping: %v", err)
	}
	_ = conn.Close()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Serve returned %v on caller close, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return on caller close")
	}
}

// phaseDuration enforces the caps: a request over MaxPhase is clamped, a
// zero/absent request falls back to DefaultPhase, and a small one is honored.
func TestPhaseDuration(t *testing.T) {
	t.Parallel()
	if got := phaseDuration(nil); got != DefaultPhase {
		t.Errorf("no arg = %v, want %v", got, DefaultPhase)
	}
	if got := phaseDuration(encodeDuration(0)); got != DefaultPhase {
		t.Errorf("zero = %v, want %v", got, DefaultPhase)
	}
	if got := phaseDuration(encodeDuration(time.Hour)); got != MaxPhase {
		t.Errorf("huge = %v, want the %v cap", got, MaxPhase)
	}
	want := 250 * time.Millisecond
	if got := phaseDuration(encodeDuration(want)); got != want {
		t.Errorf("exact = %v, want %v", got, want)
	}
}

// An unknown frame fails the handler rather than being ignored, so a desynced
// stream is not mistaken for a live session.
func TestServeRejectsUnknownFrame(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	served := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			served <- err
			return
		}
		served <- Serve(conn)
		_ = conn.Close()
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := writeFrame(conn, 'Z', nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if err == nil {
			t.Fatal("Serve accepted an unknown frame")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return on an unknown frame")
	}
}

// A frame that claims to be over the payload cap is rejected before allocating.
func TestReadFrameCap(t *testing.T) {
	t.Parallel()
	buf := []byte{'d', 0x7f, 0xff, 0xff, 0xff} // length = 2^31-1
	if _, _, err := readFrame(newByteReader(buf)); err == nil {
		t.Fatal("an over-cap frame length was accepted")
	}
}

// Summarize reports min/avg/p95 and the loss count without mutating its input.
func TestSummarize(t *testing.T) {
	t.Parallel()
	rtts := []time.Duration{10, 30, 20, 40, 50} // ms-ish
	s := Summarize(rtts, 2)
	if s.Count != 5 || s.Lost != 2 {
		t.Fatalf("Count/Lost = %d/%d, want 5/2", s.Count, s.Lost)
	}
	if s.Min != 10 {
		t.Errorf("Min = %v, want 10", s.Min)
	}
	if s.Avg != 30 {
		t.Errorf("Avg = %v, want 30", s.Avg)
	}
	if s.P95 != 50 {
		t.Errorf("P95 = %v, want 50 (nearest-rank of 5 samples)", s.P95)
	}
	if rtts[0] != 10 || rtts[4] != 50 {
		t.Error("Summarize mutated its input")
	}
	if empty := Summarize(nil, 3); empty.Count != 0 || empty.Lost != 3 {
		t.Errorf("empty = %+v", empty)
	}
}

// byteReader adapts a byte slice to io.Reader for the framing test.
type byteReader struct {
	b []byte
	i int
}

func newByteReader(b []byte) *byteReader { return &byteReader{b: b} }

func (r *byteReader) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}
