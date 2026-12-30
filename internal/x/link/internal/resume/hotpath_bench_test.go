package resume

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

var (
	benchResumeBool  bool
	benchResumeTyp   byte
	benchResumeBytes []byte
	benchResumeInt   int
)

// repeatingFrameConn is a zero-allocation net.Conn reader that continuously
// streams a pre-framed byte pattern until Close is called.
type repeatingFrameConn struct {
	frame  []byte
	off    int
	closed atomic.Bool
}

func (c *repeatingFrameConn) Read(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	total := 0
	for total < len(p) {
		n := copy(p[total:], c.frame[c.off:])
		total += n
		c.off += n
		if c.off == len(c.frame) {
			c.off = 0
		}
	}
	return total, nil
}

func (c *repeatingFrameConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *repeatingFrameConn) Close() error                     { c.closed.Store(true); return nil }
func (c *repeatingFrameConn) LocalAddr() net.Addr              { return benchResumeAddr{} }
func (c *repeatingFrameConn) RemoteAddr() net.Addr             { return benchResumeAddr{} }
func (c *repeatingFrameConn) SetDeadline(time.Time) error      { return nil }
func (c *repeatingFrameConn) SetReadDeadline(time.Time) error  { return nil }
func (c *repeatingFrameConn) SetWriteDeadline(time.Time) error { return nil }

type benchResumeAddr struct{}

func (benchResumeAddr) Network() string { return "tcp" }
func (benchResumeAddr) String() string  { return "127.0.0.1:0" }

func BenchmarkIsMagic(b *testing.B) {
	valid := make([]byte, magicLen)
	copy(valid[:8], Magic[:])
	valid[8] = Version
	nonMatch := []byte("SSH-2.0-")

	b.Run("Valid9B", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchResumeBool = IsMagic(valid)
		}
	})

	b.Run("NonMatch8B", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchResumeBool = IsMagic(nonMatch)
		}
	})
}

func BenchmarkWriteFrame(b *testing.B) {
	cases := []struct {
		name string
		typ  byte
		size int
	}{
		{name: "Ctrl8B", typ: frameAck, size: 8},
		{name: "Data4KB", typ: frameData, size: 4 << 10},
		{name: "Data32KB", typ: frameData, size: 32 << 10},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			payload := make([]byte, tc.size)
			b.SetBytes(int64(tc.size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := writeFrame(io.Discard, tc.typ, payload); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkReadFrame(b *testing.B) {
	cases := []struct {
		name string
		typ  byte
		size int
	}{
		{name: "Ctrl8B", typ: frameAck, size: 8},
		{name: "Data4KB", typ: frameData, size: 4 << 10},
		{name: "Data32KB", typ: frameData, size: 32 << 10},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			framed := make([]byte, frameHeaderLen+tc.size)
			framed[0] = tc.typ
			binary.BigEndian.PutUint32(framed[1:frameHeaderLen], uint32(tc.size))

			var r bytes.Reader
			b.SetBytes(int64(tc.size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.Reset(framed)
				typ, payload, err := readFrame(&r)
				if err != nil {
					b.Fatal(err)
				}
				benchResumeTyp = typ
				benchResumeBytes = payload
			}
		})
	}
}

func BenchmarkReplayBufferAppendTrim(b *testing.B) {
	const chunkSize = 4 << 10
	chunk := make([]byte, chunkSize)

	var rb replayBuffer
	// Seed a realistic 16 KiB in-flight window before steady-state append/at/trim.
	for i := 0; i < 4; i++ {
		rb.append(chunk)
	}

	b.SetBytes(chunkSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rb.append(chunk)
		benchResumeBytes = rb.at(rb.start)
		rb.trim(rb.start + chunkSize)
	}
}

func BenchmarkInbufPushRead(b *testing.B) {
	const chunkSize = 4 << 10
	src := make([]byte, chunkSize)
	dst := make([]byte, chunkSize)

	var ib inbuf
	// Warm the backing array once before steady-state push/read cycling.
	ib.push(src)
	_ = ib.read(dst)

	b.SetBytes(chunkSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ib.push(src)
		benchResumeInt = ib.read(dst)
	}
}

func BenchmarkReadLoopData(b *testing.B) {
	const chunkSize = 4 << 10
	sid, err := newSID()
	if err != nil {
		b.Fatal(err)
	}
	sec, err := newSecret()
	if err != nil {
		b.Fatal(err)
	}
	cfg := ClientDefaults()
	cfg.MaxInbuf = 256 << 10
	cfg.MaxBackup = 64 << 10
	cfg.DisconnectBuf = 1 << 20

	framed := make([]byte, frameHeaderLen+chunkSize)
	framed[0] = frameData
	binary.BigEndian.PutUint32(framed[1:frameHeaderLen], chunkSize)

	s := newSession(sid, sec, cfg, roleClient)
	conn := &repeatingFrameConn{frame: framed}
	br := bufio.NewReader(conn)

	s.mu.Lock()
	s.connected = true
	s.gen = 1
	s.tr = conn
	s.mu.Unlock()

	doneLoop := make(chan struct{})
	go func() {
		s.readLoop(conn, br, 1)
		close(doneLoop)
	}()

	dst := make([]byte, chunkSize)
	b.SetBytes(chunkSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rem := chunkSize
		for rem > 0 {
			n, rerr := s.read(dst[:rem])
			if rerr != nil {
				b.Fatal(rerr)
			}
			rem -= n
		}
	}
	b.StopTimer()
	s.terminate(io.EOF)
	<-doneLoop
}
