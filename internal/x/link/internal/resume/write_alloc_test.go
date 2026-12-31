package resume

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

// countingConn is a zero-alloc net.Conn sink used to verify writeLoop's wire
// framing and per-frame heap allocations.
type countingConn struct {
	net.Conn
	frames     int
	payloadLen int
	badFrame   bool
	doneAt     int
	doneCh     chan struct{}
	onWrite    func(payloadBytes int)
}

func (c *countingConn) Write(p []byte) (int, error) {
	if len(p) < frameHeaderLen || p[0] != frameData {
		c.badFrame = true
		return len(p), nil
	}
	n := int(binary.BigEndian.Uint32(p[1:frameHeaderLen]))
	if n != len(p)-frameHeaderLen {
		c.badFrame = true
	}
	c.frames++
	c.payloadLen += n
	if c.onWrite != nil {
		c.onWrite(n)
	}
	if c.doneAt > 0 && c.frames == c.doneAt {
		close(c.doneCh)
	}
	return len(p), nil
}

func (c *countingConn) Close() error { return nil }

// Not parallel: calls testing.AllocsPerRun.
func TestWriteLoopDataFrameFramingAndZeroPerFrameAllocs(t *testing.T) {
	// Verify wire framing correctness across multiple chunks including >maxDataChunk.
	sid, err := newSID()
	if err != nil {
		t.Fatal(err)
	}
	sec, err := newSecret()
	if err != nil {
		t.Fatal(err)
	}
	cfg := ClientDefaults()
	cfg.DisconnectBuf = 256 << 10
	cfg.MaxBackup = 128 << 10

	t.Run("framing", func(t *testing.T) {
		s := newSession(sid, sec, cfg, roleClient)
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		s.mu.Lock()
		s.connected = true
		s.gen = 1
		s.tr = c1
		s.mu.Unlock()

		want := bytes.Repeat([]byte("abcdefghij"), 7000) // 70,000 bytes (> 2 * maxDataChunk)
		go s.writeLoop(c1, 1)

		doneW := make(chan error, 1)
		go func() {
			_, werr := s.write(want)
			doneW <- werr
		}()

		var got []byte
		for len(got) < len(want) {
			typ, payload, rerr := readFrame(c2)
			if rerr != nil {
				t.Fatalf("readFrame: %v", rerr)
			}
			if typ != frameData {
				t.Fatalf("got frame type %d, want %d", typ, frameData)
			}
			if len(payload) > maxDataChunk {
				t.Fatalf("payload len %d exceeds maxDataChunk %d", len(payload), maxDataChunk)
			}
			got = append(got, payload...)
		}
		if werr := <-doneW; werr != nil {
			t.Fatalf("write: %v", werr)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(got), len(want))
		}
		s.terminate(io.EOF)
	})

	t.Run("zero_per_frame_allocs", func(t *testing.T) {
		// Compare writeLoop allocations for 4 DATA frames (128 KiB) vs 32 DATA
		// frames (1 MiB). With frameBuf reused per writeLoop, there are zero
		// per-frame DATA slice allocations (previously 2 heap slices = ~64 KiB
		// per frame); only the 1 wake-channel swap in broadcastLocked remains.
		measure := func(numChunks int) float64 {
			payload := make([]byte, numChunks*maxDataChunk)
			runCfg := cfg
			runCfg.MaxBackup = len(payload)
			runCfg.DisconnectBuf = len(payload) + maxDataChunk
			return testing.AllocsPerRun(5, func() {
				s := newSession(sid, sec, runCfg, roleClient)
				s.out.append(payload)
				s.sendOffset = uint64(len(payload))
				s.connected = true
				s.gen = 1

				conn := &countingConn{
					doneAt: numChunks,
					doneCh: make(chan struct{}),
				}
				s.tr = conn
				doneLoop := make(chan struct{})
				go func() {
					s.writeLoop(conn, 1)
					close(doneLoop)
				}()
				select {
				case <-conn.doneCh:
				case <-time.After(2 * time.Second):
					t.Fatal("writeLoop timed out")
				}
				s.terminate(io.EOF)
				<-doneLoop
				if conn.badFrame {
					t.Fatal("malformed frame header emitted by writeLoop")
				}
				if conn.payloadLen != len(payload) {
					t.Fatalf("wrote %d payload bytes, want %d", conn.payloadLen, len(payload))
				}
			})
		}

		const (
			smallChunks = 4
			largeChunks = 32
		)
		small := measure(smallChunks)
		large := measure(largeChunks)
		perFrame := (large - small) / float64(largeChunks-smallChunks)
		// 1 alloc/frame is broadcastLocked's wake channel; any per-frame DATA
		// slice allocation would push this to >= 2-3 allocs/frame.
		if perFrame > 1.1 {
			t.Fatalf("writeLoop allocated %.2f objects/frame (4 frames=%.1f, 32 frames=%.1f); want <= 1.0 (zero DATA slice allocs)", perFrame, small, large)
		}
	})
}

func BenchmarkWriteLoopData(b *testing.B) {
	sid, _ := newSID()
	sec, _ := newSecret()
	cfg := ClientDefaults()
	cfg.DisconnectBuf = 1 << 20
	cfg.MaxBackup = 64 << 10
	chunk := make([]byte, 4096)

	s := newSession(sid, sec, cfg, roleClient)
	var acked uint64
	conn := &countingConn{
		onWrite: func(n int) {
			acked += uint64(n)
			s.mu.Lock()
			s.peerAckedOffset = acked
			s.trimLocked()
			s.broadcastLocked()
			s.mu.Unlock()
		},
	}
	s.mu.Lock()
	s.connected = true
	s.gen = 1
	s.tr = conn
	s.mu.Unlock()

	doneLoop := make(chan struct{})
	go func() {
		s.writeLoop(conn, 1)
		close(doneLoop)
	}()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.write(chunk); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	s.terminate(io.EOF)
	<-doneLoop
}

type partialWriter struct {
	maxChunk int
	buf      bytes.Buffer
	calls    int
}

func (p *partialWriter) Write(b []byte) (int, error) {
	p.calls++
	if p.maxChunk <= 0 {
		return 0, nil
	}
	n := len(b)
	if n > p.maxChunk {
		n = p.maxChunk
	}
	p.buf.Write(b[:n])
	return n, nil
}

func TestWriteMagicAndFrameShortWrites(t *testing.T) {
	t.Parallel()
	payload := []byte("hello-partial-handshake-payload")

	t.Run("partial_writes_complete", func(t *testing.T) {
		t.Parallel()
		pw := &partialWriter{maxChunk: 3}
		if err := writeMagicAndFrame(pw, frameOpen, payload); err != nil {
			t.Fatalf("writeMagicAndFrame: %v", err)
		}
		if pw.calls < 2 {
			t.Fatalf("expected multiple Write calls, got %d", pw.calls)
		}
		r := bytes.NewReader(pw.buf.Bytes())
		if err := readMagic(r); err != nil {
			t.Fatalf("readMagic: %v", err)
		}
		typ, got, err := readFrame(r)
		if err != nil {
			t.Fatalf("readFrame: %v", err)
		}
		if typ != frameOpen || !bytes.Equal(got, payload) {
			t.Fatalf("got (typ=%d, payload=%q), want (%d, %q)", typ, got, frameOpen, payload)
		}
	})

	t.Run("zero_progress_returns_short_write", func(t *testing.T) {
		t.Parallel()
		pw := &partialWriter{maxChunk: 0}
		if err := writeMagicAndFrame(pw, frameOpen, payload); err != io.ErrShortWrite {
			t.Fatalf("writeMagicAndFrame error = %v, want io.ErrShortWrite", err)
		}
	})
}
