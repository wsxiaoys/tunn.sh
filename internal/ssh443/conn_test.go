package ssh443

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
)

// tcpPair returns a connected loopback pair (server, client) with kernel
// buffering in both directions, so a scripted peer can write frames without
// deadlocking against the client's control reply.
func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	go func() {
		c, err := ln.Accept()
		ch <- res{c, err}
	}()
	cli, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	t.Cleanup(func() { _ = cli.Close(); _ = r.c.Close() })
	_ = cli.SetDeadline(time.Now().Add(10 * time.Second))
	_ = r.c.SetDeadline(time.Now().Add(10 * time.Second))
	return r.c, cli
}

// writeRawFrame writes an unmasked server frame (the peer never masks).
func writeRawFrame(t *testing.T, w io.Writer, opcode byte, fin bool, payload []byte) {
	t.Helper()
	b0 := opcode
	if fin {
		b0 |= 0x80
	}
	hdr := []byte{b0}
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n < 1<<16:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		var e [8]byte
		binary.BigEndian.PutUint64(e[:], uint64(n))
		hdr = append(hdr, e[:]...)
	}
	if _, err := w.Write(append(hdr, payload...)); err != nil {
		t.Errorf("write frame: %v", err)
	}
}

// readRaw reads one frame, unmasking its payload when the MASK bit is set.
func readRaw(t *testing.T, r io.Reader) (opcode byte, fin, masked bool, payload []byte) {
	t.Helper()
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		t.Fatalf("read frame header: %v", err)
	}
	opcode = h[0] & 0x0f
	fin = h[0]&0x80 != 0
	masked = h[1]&0x80 != 0
	n := int64(h[1] & 0x7f)
	switch n {
	case 126:
		var e [2]byte
		if _, err := io.ReadFull(r, e[:]); err != nil {
			t.Fatal(err)
		}
		n = int64(binary.BigEndian.Uint16(e[:]))
	case 127:
		var e [8]byte
		if _, err := io.ReadFull(r, e[:]); err != nil {
			t.Fatal(err)
		}
		n = int64(binary.BigEndian.Uint64(e[:]))
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			t.Fatal(err)
		}
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		t.Fatal(err)
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, fin, masked, payload
}

// The client masks its frames (RFC 6455 §5.3) and picks the right payload-length
// encoding: 7-bit, 16-bit and 64-bit.
func TestConnMasksAndEncodesLengths(t *testing.T) {
	t.Parallel()
	peer, cli := tcpPair(t)
	c := newConn(cli, bufio.NewReader(cli))

	for _, size := range []int{5, 200, 70000} {
		want := bytes.Repeat([]byte{0xAB}, size)
		if _, err := c.Write(want); err != nil {
			t.Fatalf("size %d: write: %v", size, err)
		}
		op, fin, masked, got := readRaw(t, peer)
		if op != opBinary || !fin {
			t.Fatalf("size %d: opcode %#x fin=%v, want binary fin", size, op, fin)
		}
		if !masked {
			t.Fatalf("size %d: client frame is not masked", size)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("size %d: round trip mismatch (%d bytes)", size, len(got))
		}
	}
}

// Read reassembles a fragmented message, answers Ping with Pong, and reports
// Close as EOF.
func TestConnFragmentPingClose(t *testing.T) {
	t.Parallel()
	peer, cli := tcpPair(t)
	c := newConn(cli, bufio.NewReader(cli))

	go func() {
		writeRawFrame(t, peer, opPing, true, []byte("pi"))
		writeRawFrame(t, peer, opBinary, false, []byte("hello"))
		writeRawFrame(t, peer, opContinuation, true, []byte(" world"))
		writeRawFrame(t, peer, opClose, true, []byte{0x03, 0xE8})
	}()

	got := make([]byte, 64)
	n, err := c.Read(got)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got[:n]) != "hello world" {
		t.Fatalf("reassembled %q, want %q", got[:n], "hello world")
	}
	// The Ping was answered with a Pong carrying the same payload.
	op, _, _, p := readRaw(t, peer)
	if op != opPong || string(p) != "pi" {
		t.Fatalf("control reply = opcode %#x %q, want pong %q", op, p, "pi")
	}
	// The Close ends the stream, and is answered.
	if _, err := c.Read(got); err != io.EOF {
		t.Fatalf("read after close = %v, want EOF", err)
	}
	op, _, _, _ = readRaw(t, peer)
	if op != opClose {
		t.Fatalf("close reply opcode %#x, want %#x", op, opClose)
	}
}

// A 64-bit-length server frame arrives intact.
func TestConnReadsLargeFrame(t *testing.T) {
	t.Parallel()
	peer, cli := tcpPair(t)
	c := newConn(cli, bufio.NewReader(cli))

	payload := bytes.Repeat([]byte{0x5A}, 100000) // forces a 64-bit length
	go writeRawFrame(t, peer, opBinary, true, payload)
	got, err := io.ReadAll(io.LimitReader(c, int64(len(payload))))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("large frame mismatch: got %d bytes", len(got))
	}
}

// TestConnIdlePingKeepalive verifies:
//  1. An idle Conn sends a masked opPing frame after pingIdleInterval.
//  2. An active Conn sending/receiving data does NOT send spurious Pings.
//  3. Both local Close() and remote opClose promptly terminate keepaliveLoop.
func TestConnIdlePingKeepalive(t *testing.T) {
	orig := pingIdleInterval
	t.Cleanup(func() { pingIdleInterval = orig })

	t.Run("idle_sends_masked_ping_and_local_close_stops_loop", func(t *testing.T) {
		pingIdleInterval = 40 * time.Millisecond
		peer, cli := tcpPair(t)
		c := newConn(cli, bufio.NewReader(cli))

		op, fin, masked, payload := readRaw(t, peer)
		if op != opPing || !fin || !masked || len(payload) != 0 {
			t.Fatalf("idle frame = (op=%#x fin=%v masked=%v len=%d), want masked empty opPing", op, fin, masked, len(payload))
		}

		_ = c.Close()
		select {
		case <-c.pingDone:
		case <-time.After(2 * time.Second):
			t.Fatal("keepaliveLoop did not exit after Close()")
		}
	})

	t.Run("active_conn_no_spurious_pings", func(t *testing.T) {
		pingIdleInterval = 120 * time.Millisecond
		peer, cli := tcpPair(t)
		c := newConn(cli, bufio.NewReader(cli))
		defer func() {
			_ = c.Close()
			select {
			case <-c.pingDone:
			case <-time.After(2 * time.Second):
				t.Error("keepaliveLoop did not exit after Close()")
			}
		}()

		const writes = 6
		done := make(chan error, 1)
		go func() {
			for range writes {
				time.Sleep(35 * time.Millisecond)
				if _, err := c.Write([]byte("hi")); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()

		for i := range writes {
			op, _, _, payload := readRaw(t, peer)
			if op != opBinary || string(payload) != "hi" {
				t.Fatalf("frame %d = (op=%#x payload=%q), want opBinary %q (spurious ping?)", i, op, payload, "hi")
			}
		}
		if err := <-done; err != nil {
			t.Fatalf("write loop: %v", err)
		}
	})

	t.Run("remote_close_stops_loop", func(t *testing.T) {
		pingIdleInterval = 5 * time.Second
		peer, cli := tcpPair(t)
		c := newConn(cli, bufio.NewReader(cli))

		writeRawFrame(t, peer, opClose, true, []byte{0x03, 0xE8})
		buf := make([]byte, 16)
		if _, err := c.Read(buf); err != io.EOF {
			t.Fatalf("Read after remote close = %v, want io.EOF", err)
		}
		select {
		case <-c.pingDone:
		case <-time.After(2 * time.Second):
			t.Fatal("keepaliveLoop did not exit after remote opClose")
		}
	})
}

func TestConnRejectsOversizedFragmentedMessage(t *testing.T) {
	t.Parallel()
	peer, cli := tcpPair(t)
	c := newConn(cli, bufio.NewReader(cli))
	defer c.Close()

	go func() {
		// First fragment: 1 byte, FIN=false.
		writeRawFrame(t, peer, opBinary, false, []byte{'a'})
		// Continuation frame header claiming maxFramePayload bytes (so total > maxFramePayload).
		// We only need to send the header; nextMessage rejects it before reading the payload.
		hdr := []byte{0x80 | opContinuation, 127}
		var e [8]byte
		binary.BigEndian.PutUint64(e[:], uint64(maxFramePayload))
		hdr = append(hdr, e[:]...)
		_, _ = peer.Write(hdr)
	}()

	buf := make([]byte, 16)
	_, err := c.Read(buf)
	if err == nil {
		t.Fatal("Read on oversized fragmented message returned nil, want error")
	}
}

// blockingWriteConn wraps a net.Conn and blocks Write until Close is called,
// signaling enteredWrite as soon as Write is in progress (modeling a half-open
// :443 socket with a full OS TCP send buffer).
type blockingWriteConn struct {
	net.Conn
	enteredWrite chan struct{}
	closed       chan struct{}
	enterOnce    sync.Once
	closeOnce    sync.Once
}

func (b *blockingWriteConn) Write(p []byte) (int, error) {
	b.enterOnce.Do(func() { close(b.enteredWrite) })
	<-b.closed
	return 0, net.ErrClosed
}

func (b *blockingWriteConn) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return b.Conn.Close()
}

// TestConnCloseUnblocksBlockedWritePromptly verifies that Conn.Close() does not
// deadlock behind a goroutine stuck inside Write() on an un-drained conn,
// returns in <100ms, and immediately unblocks the stalled writer.
func TestConnCloseUnblocksBlockedWritePromptly(t *testing.T) {
	orig := pingIdleInterval
	pingIdleInterval = 0
	t.Cleanup(func() { pingIdleInterval = orig })

	server, client := net.Pipe()
	defer server.Close()

	bw := &blockingWriteConn{
		Conn:         client,
		enteredWrite: make(chan struct{}),
		closed:       make(chan struct{}),
	}
	c := newConn(bw, bufio.NewReader(bw))

	writeErr := make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("stuck payload"))
		writeErr <- err
	}()

	select {
	case <-bw.enteredWrite:
	case <-time.After(2 * time.Second):
		t.Fatal("Write did not reach underlying conn")
	}

	start := time.Now()
	_ = c.Close()
	closeElapsed := time.Since(start)
	if closeElapsed >= 100*time.Millisecond {
		t.Fatalf("Close() blocked for %v while Write() was stuck, want <100ms", closeElapsed)
	}

	select {
	case err := <-writeErr:
		if err == nil {
			t.Fatal("blocked Write() returned nil after Close(), want error")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("blocked Write() did not unblock within 100ms after Close()")
	}
}

// TestConnCloseUnDrainedPipeBounded verifies that even when writeMu is
// uncontended on an un-drained net.Pipe(), the best-effort Close frame is
// bounded by closeWriteDeadline and Close() still returns in <100ms.
func TestConnCloseUnDrainedPipeBounded(t *testing.T) {
	orig := pingIdleInterval
	pingIdleInterval = 0
	t.Cleanup(func() { pingIdleInterval = orig })

	server, client := net.Pipe()
	defer server.Close()
	c := newConn(client, bufio.NewReader(client))

	start := time.Now()
	_ = c.Close()
	if elapsed := time.Since(start); elapsed >= 100*time.Millisecond {
		t.Fatalf("Close() on un-drained pipe took %v, want <100ms", elapsed)
	}
}

type stubNetConn struct{}

func (stubNetConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (stubNetConn) Write(p []byte) (int, error)      { return len(p), nil }
func (stubNetConn) Close() error                     { return nil }
func (stubNetConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (stubNetConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (stubNetConn) SetDeadline(time.Time) error      { return nil }
func (stubNetConn) SetReadDeadline(time.Time) error  { return nil }
func (stubNetConn) SetWriteDeadline(time.Time) error { return nil }

func TestConnReadPayloadTruncatedLargeFrameBoundedAlloc(t *testing.T) {
	// Do not run t.Parallel() so runtime.MemStats reflects only this test.
	// 10-byte WebSocket header declaring maxFramePayload (128 MiB) binary frame.
	hdr := make([]byte, 10)
	hdr[0] = 0x80 | opBinary
	hdr[1] = 127
	binary.BigEndian.PutUint64(hdr[2:10], maxFramePayload)

	for _, tc := range []struct {
		name     string
		trailing []byte
	}{
		{"zero_payload_bytes", nil},
		{"sixteen_payload_bytes", bytes.Repeat([]byte{'x'}, 16)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := append(append([]byte(nil), hdr...), tc.trailing...)
			c := &Conn{Conn: stubNetConn{}, br: bufio.NewReader(bytes.NewReader(wire))}

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			buf := make([]byte, 64)
			_, err := c.Read(buf)
			runtime.ReadMemStats(&after)

			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("Read err = %v, want io.ErrUnexpectedEOF", err)
			}
			allocBytes := after.TotalAlloc - before.TotalAlloc
			const maxAllowedAlloc = 2 << 20 // 2 MiB (buggy code allocates 128 MiB)
			if allocBytes > maxAllowedAlloc {
				t.Fatalf("truncated 128 MiB frame allocated %d bytes (> %d)", allocBytes, maxAllowedAlloc)
			}
		})
	}
}
