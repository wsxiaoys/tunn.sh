package resume

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// bufferedHalf models a high-BDP transport direction (e.g. QUIC's 16 MiB
// stream window or yamux's 4 MiB stream window + kernel TCP buffers) where
// Write returns immediately up to capBytes even while the peer reader is
// paused.
type bufferedHalf struct {
	mu           sync.Mutex
	buf          []byte
	capBytes     int
	closed       bool
	readDeadline time.Time
	wake         chan struct{}
}

func newBufferedHalf(capBytes int) *bufferedHalf {
	return &bufferedHalf{
		capBytes: capBytes,
		wake:     make(chan struct{}),
	}
}

func (h *bufferedHalf) broadcastLocked() {
	close(h.wake)
	h.wake = make(chan struct{})
}

func (h *bufferedHalf) write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		h.mu.Lock()
		for !h.closed && len(h.buf) >= h.capBytes {
			w := h.wake
			h.mu.Unlock()
			<-w
			h.mu.Lock()
		}
		if h.closed {
			h.mu.Unlock()
			if total > 0 {
				return total, nil
			}
			return 0, net.ErrClosed
		}
		room := h.capBytes - len(h.buf)
		n := len(p)
		if n > room {
			n = room
		}
		h.buf = append(h.buf, p[:n]...)
		h.broadcastLocked()
		h.mu.Unlock()
		total += n
		p = p[n:]
	}
	return total, nil
}

func (h *bufferedHalf) read(p []byte) (int, error) {
	for {
		h.mu.Lock()
		if len(h.buf) > 0 {
			n := copy(p, h.buf)
			h.buf = h.buf[n:]
			if len(h.buf) == 0 {
				if cap(h.buf) > 256<<10 {
					h.buf = nil
				} else {
					h.buf = h.buf[:0]
				}
			}
			h.broadcastLocked()
			h.mu.Unlock()
			return n, nil
		}
		if h.closed {
			h.mu.Unlock()
			return 0, io.EOF
		}
		ddl := h.readDeadline
		if !ddl.IsZero() && !time.Now().Before(ddl) {
			h.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		w := h.wake
		h.mu.Unlock()
		if !ddl.IsZero() {
			t := time.NewTimer(time.Until(ddl))
			select {
			case <-w:
				t.Stop()
			case <-t.C:
			}
		} else {
			<-w
		}
	}
}

func (h *bufferedHalf) close() {
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		h.broadcastLocked()
	}
	h.mu.Unlock()
}

func (h *bufferedHalf) setReadDeadline(t time.Time) {
	h.mu.Lock()
	h.readDeadline = t
	h.broadcastLocked()
	h.mu.Unlock()
}

type bufferedPipeConn struct {
	name   string
	rx, tx *bufferedHalf
	once   sync.Once
}

func newBufferedPipe(capBytes int) (*bufferedPipeConn, *bufferedPipeConn) {
	a2b := newBufferedHalf(capBytes)
	b2a := newBufferedHalf(capBytes)
	return &bufferedPipeConn{name: "client", rx: b2a, tx: a2b},
		&bufferedPipeConn{name: "server", rx: a2b, tx: b2a}
}

func (c *bufferedPipeConn) Read(p []byte) (int, error)         { return c.rx.read(p) }
func (c *bufferedPipeConn) Write(p []byte) (int, error)        { return c.tx.write(p) }
func (c *bufferedPipeConn) LocalAddr() net.Addr                { return delayedPipeAddr(c.name) }
func (c *bufferedPipeConn) RemoteAddr() net.Addr               { return delayedPipeAddr("peer") }
func (c *bufferedPipeConn) SetDeadline(t time.Time) error      { c.rx.setReadDeadline(t); return nil }
func (c *bufferedPipeConn) SetReadDeadline(t time.Time) error  { c.rx.setReadDeadline(t); return nil }
func (c *bufferedPipeConn) SetWriteDeadline(t time.Time) error { return nil }
func (c *bufferedPipeConn) Close() error {
	c.once.Do(func() {
		c.rx.close()
		c.tx.close()
	})
	return nil
}

// TestFrameAckCoalescing verifies that multiple queueAckLocked calls while
// control frames are pending keep at most one frameAck in s.pending and update
// its 8-byte big-endian offset in place.
func TestFrameAckCoalescing(t *testing.T) {
	t.Parallel()
	id, err := newSID()
	if err != nil {
		t.Fatal(err)
	}
	sec, err := newSecret()
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(id, sec, ClientDefaults(), roleClient)
	s.mu.Lock()
	s.connected = true
	s.queueLocked(frame{typ: framePing})
	s.queueAckLocked(1000)
	s.queueAckLocked(500) // stale: must be ignored
	s.queueAckLocked(4096)
	s.queueAckLocked(1 << 20)

	var ackCount int
	var ackOff uint64
	for _, f := range s.pending {
		if f.typ == frameAck {
			ackCount++
			if len(f.payload) != ackPayloadLen {
				s.mu.Unlock()
				t.Fatalf("frameAck payload len = %d, want %d", len(f.payload), ackPayloadLen)
			}
			ackOff = binary.BigEndian.Uint64(f.payload)
		}
	}
	lastAcked := s.lastAckedRecv
	s.mu.Unlock()

	if ackCount != 1 {
		t.Fatalf("pending frameAck count = %d, want 1 (must coalesce in place)", ackCount)
	}
	if ackOff != 1<<20 {
		t.Fatalf("coalesced frameAck offset = %d, want %d", ackOff, 1<<20)
	}
	if lastAcked != 1<<20 {
		t.Fatalf("lastAckedRecv = %d, want %d", lastAcked, 1<<20)
	}
}

// TestFrameAckClampsUnsentBytes verifies that incoming frameAck offsets are
// clamped to the highest offset actually handed to the transport (sentOffset
// when idle, or wireOffset while a chunk is in flight in writeAll), so a peer
// cannot prematurely acknowledge unsent bytes in s.out while a fast ACK for an
// in-flight chunk is still preserved without tripping trimLocked past sentOffset.
func TestFrameAckClampsUnsentBytes(t *testing.T) {
	t.Parallel()

	runCase := func(t *testing.T, sentOff, wireOff, ackOff, wantAcked, wantStart uint64) {
		t.Helper()
		id, err := newSID()
		if err != nil {
			t.Fatal(err)
		}
		sec, err := newSecret()
		if err != nil {
			t.Fatal(err)
		}
		s := newSession(id, sec, ClientDefaults(), roleClient)
		s.mu.Lock()
		s.connected = true
		s.gen = 1
		s.out.append(make([]byte, 1000))
		s.sendOffset = 1000
		s.sentOffset = sentOff
		s.wireOffset = wireOff
		s.mu.Unlock()

		c1, c2 := net.Pipe()
		done := make(chan struct{})
		go func() {
			s.readLoop(c2, bufio.NewReader(c2), 1)
			close(done)
		}()

		var pl [ackPayloadLen]byte
		binary.BigEndian.PutUint64(pl[:], ackOff)
		if err := writeFrame(c1, frameAck, pl[:]); err != nil {
			t.Fatalf("writeFrame(frameAck): %v", err)
		}
		_ = c1.Close()
		<-done
		_ = c2.Close()

		s.mu.Lock()
		gotAcked := s.peerAckedOffset
		gotStart := s.out.start
		s.mu.Unlock()
		if gotAcked != wantAcked {
			t.Fatalf("peerAckedOffset = %d, want %d", gotAcked, wantAcked)
		}
		if gotStart != wantStart {
			t.Fatalf("out.start = %d, want %d", gotStart, wantStart)
		}
	}

	t.Run("idle_clamps_to_sentOffset", func(t *testing.T) {
		t.Parallel()
		runCase(t, 256, 256, 999, 256, 256)
	})
	t.Run("inflight_writeAll_clamps_to_wireOffset_and_preserves_trim_floor", func(t *testing.T) {
		t.Parallel()
		runCase(t, 256, 512, 999, 512, 256)
	})
}

// TestInflightBackpressureAndNeverTrimPastPeerAck proves that even over a
// 16 MiB buffered transport while the peer consumer is paused (parking peer
// readLoop at MaxInbuf), writeLoop caps unacknowledged inflight bytes to
// MaxBackup, trimLocked never trims past peerAckedOffset, and queued control
// frames (framePing/frameAck) are emitted immediately on the SAME transport
// generation without head-of-line blocking behind stalled data.
func TestInflightBackpressureAndNeverTrimPastPeerAck(t *testing.T) {
	t.Parallel()

	t.Run("paused_peer_never_trims", func(t *testing.T) {
		t.Parallel()
		const (
			transportBuf = 16 << 20
			clientBackup = 512 << 10
			clientDisc   = 1 << 20
			serverInbuf  = 128 << 10
		)
		scfg := ServerDefaults()
		scfg.MaxInbuf = serverInbuf
		ccfg := ClientDefaults()
		ccfg.MaxBackup = clientBackup
		ccfg.DisconnectBuf = clientDisc
		ccfg.PingInterval = 0
		ccfg.WriteProbeDelay = 0

		m := NewManager(scfg)
		t.Cleanup(func() { _ = m.Close() })
		srvCh := make(chan *VirtualConn, 1)
		go func() {
			if vc, err := m.Accept(); err == nil {
				srvCh <- vc
			}
		}()

		cl, err := NewClient(func() (net.Conn, error) {
			cc, sc := newBufferedPipe(transportBuf)
			go func() { _ = m.Serve(sc) }()
			return cc, nil
		}, ccfg)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- cl.Run(ctx) }()
		t.Cleanup(func() {
			cancel()
			_ = cl.Close()
			<-runDone
		})

		select {
		case <-cl.Ready():
		case <-time.After(5 * time.Second):
			t.Fatal("client never became ready")
		}
		sc := <-srvCh
		if !waitFor(3*time.Second, func() bool {
			_, openPending, _ := cl.s.connectedAndGen()
			return !openPending
		}) {
			t.Fatal("client never confirmed OPEN")
		}
		genBefore := cl.s.genOf()

		// Pause the server reader completely and push 2 MiB (> DisconnectBuf and
		// > MaxBackup) from the client into the 16 MiB buffered transport.
		const total = 2 << 20
		payload := pattern(41, total)
		writeDone := make(chan error, 1)
		go func() {
			_, werr := cl.Conn().Write(payload)
			writeDone <- werr
		}()

		// Wait for the client to hit its inflight cap (sentOffset - peerAckedOffset == MaxBackup)
		// and fill DisconnectBuf while the server reader is parked on MaxInbuf.
		if !waitFor(5*time.Second, func() bool {
			cl.s.mu.Lock()
			inflight := cl.s.sentOffset - cl.s.peerAckedOffset
			outSz := cl.s.out.size()
			cl.s.mu.Unlock()
			return inflight == clientBackup && outSz >= clientDisc
		}) {
			cl.s.mu.Lock()
			sent, acked, outStart, outSize := cl.s.sentOffset, cl.s.peerAckedOffset, cl.s.out.start, cl.s.out.size()
			cl.s.mu.Unlock()
			t.Fatalf("client did not reach expected backpressure state: sent=%d acked=%d outStart=%d outSize=%d",
				sent, acked, outStart, outSize)
		}

		// Verify hard invariants while stalled on the same transport generation:
		// 1. sentOffset - peerAckedOffset <= MaxBackup
		// 2. out.start <= peerAckedOffset <= server.recvOffset
		cl.s.mu.Lock()
		cSent, cAcked, cStart := cl.s.sentOffset, cl.s.peerAckedOffset, cl.s.out.start
		cl.s.mu.Unlock()
		sc.s.mu.Lock()
		sRecv := sc.s.recvOffset
		sc.s.mu.Unlock()
		if cSent-cAcked > clientBackup {
			t.Fatalf("inflight = %d > MaxBackup (%d)", cSent-cAcked, clientBackup)
		}
		if cStart > cAcked || cStart > sRecv {
			t.Fatalf("invariant violated: client.out.start=%d peerAcked=%d server.recv=%d", cStart, cAcked, sRecv)
		}
		if gotGen := cl.s.genOf(); gotGen != genBefore {
			t.Fatalf("transport generation changed while stalled: got %d, want %d", gotGen, genBefore)
		}

		// Resume server reader and verify 100% byte-exact delivery.
		got := readN(t, sc, total)
		if !bytes.Equal(got, payload) {
			t.Fatal("payload mismatch after inflight backpressure")
		}
		select {
		case werr := <-writeDone:
			if werr != nil {
				t.Fatalf("client write: %v", werr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("client write did not finish after server drained")
		}
		if gotGen := cl.s.genOf(); gotGen != genBefore {
			t.Fatalf("transport generation changed after drain: got %d, want %d", gotGen, genBefore)
		}
	})

	t.Run("ctrl_frames_unblocked_same_gen", func(t *testing.T) {
		t.Parallel()
		const (
			transportBuf = 16 << 20
			clientBackup = 256 << 10
			clientDisc   = 512 << 10
			total        = 1 << 20
		)
		ccfg := ClientDefaults()
		ccfg.MaxBackup = clientBackup
		ccfg.DisconnectBuf = clientDisc
		ccfg.PingInterval = 0
		ccfg.WriteProbeDelay = 0

		rawCli, rawSrv := newBufferedPipe(transportBuf)
		var dials atomic.Int32
		cl, err := NewClient(func() (net.Conn, error) {
			if dials.Add(1) > 1 {
				return nil, errors.New("unexpected redial during inflight backpressure")
			}
			return rawCli, nil
		}, ccfg)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- cl.Run(ctx) }()
		t.Cleanup(func() {
			cancel()
			_ = cl.Close()
			_ = rawSrv.Close()
			<-runDone
		})

		// Drive the raw server transport side directly so we can inspect exact
		// frames written by client writeLoop while holding back all frameAcks.
		br := bufio.NewReader(rawSrv)
		_ = rawSrv.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := readMagic(br); err != nil {
			t.Fatalf("readMagic: %v", err)
		}
		typ, _, err := readFrame(br)
		if err != nil {
			t.Fatalf("readFrame(OPEN): %v", err)
		}
		if typ != frameOpen {
			t.Fatalf("first frame typ = %d, want frameOpen (%d)", typ, frameOpen)
		}
		okPl := encodeOKPayload(0, clientBackup)
		if err := writeFrame(rawSrv, frameOK, okPl[:]); err != nil {
			t.Fatalf("writeFrame(OK): %v", err)
		}

		select {
		case <-cl.Ready():
		case <-time.After(5 * time.Second):
			t.Fatal("client never became ready")
		}
		if !waitFor(3*time.Second, func() bool {
			_, openPending, _ := cl.s.connectedAndGen()
			return !openPending
		}) {
			t.Fatal("client never confirmed OPEN")
		}
		genBefore := cl.s.genOf()

		payload := pattern(73, total)
		writeDone := make(chan error, 1)
		go func() {
			_, werr := cl.Conn().Write(payload)
			writeDone <- werr
		}()

		// Read exactly MaxBackup bytes of frameData without sending any frameAck.
		received := make([]byte, 0, total)
		for len(received) < clientBackup {
			_ = rawSrv.SetReadDeadline(time.Now().Add(5 * time.Second))
			ftyp, fpl, err := readFrame(br)
			if err != nil {
				t.Fatalf("readFrame(data): %v", err)
			}
			if ftyp != frameData {
				t.Fatalf("unexpected frame typ %d before inflight cap reached", ftyp)
			}
			received = append(received, fpl...)
		}
		if len(received) != clientBackup {
			t.Fatalf("received %d bytes before stall, want exact MaxBackup (%d)", len(received), clientBackup)
		}

		// Confirm writeLoop is genuinely stalled at inflight == MaxBackup with
		// unsent data queued behind it (sendOffset > sentOffset).
		if !waitFor(3*time.Second, func() bool {
			cl.s.mu.Lock()
			sent := cl.s.sentOffset
			send := cl.s.sendOffset
			acked := cl.s.peerAckedOffset
			outSz := cl.s.out.size()
			cl.s.mu.Unlock()
			return sent-acked == clientBackup && send > sent && outSz >= clientDisc
		}) {
			cl.s.mu.Lock()
			sent, send, acked, outSz := cl.s.sentOffset, cl.s.sendOffset, cl.s.peerAckedOffset, cl.s.out.size()
			cl.s.mu.Unlock()
			t.Fatalf("client did not stall as expected: sent=%d send=%d acked=%d outSize=%d", sent, send, acked, outSz)
		}

		// Queue both a frameAck and a framePing (via SampleRTT) while writeLoop
		// is blocked on inflight backpressure; both MUST be emitted immediately
		// onto the SAME transport generation with zero extra frameData.
		const wantAckOff uint64 = 4096
		cl.s.mu.Lock()
		cl.s.queueAckLocked(wantAckOff)
		cl.s.mu.Unlock()

		rttCtx, rttCancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer rttCancel()
		rttCh := make(chan bool, 1)
		go func() {
			_, ok := cl.SampleRTT(rttCtx)
			rttCh <- ok
		}()

		var gotAck, gotPing bool
		for !gotAck || !gotPing {
			_ = rawSrv.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			ftyp, fpl, err := readFrame(br)
			if err != nil {
				t.Fatalf("control frame not written promptly while stalled on inflight cap: %v", err)
			}
			switch ftyp {
			case frameAck:
				if len(fpl) != ackPayloadLen {
					t.Fatalf("frameAck payload len = %d, want %d", len(fpl), ackPayloadLen)
				}
				if off := binary.BigEndian.Uint64(fpl); off != wantAckOff {
					t.Fatalf("frameAck offset = %d, want %d", off, wantAckOff)
				}
				gotAck = true
			case framePing:
				gotPing = true
				if err := writeFrame(rawSrv, framePong, nil); err != nil {
					t.Fatalf("writeFrame(PONG): %v", err)
				}
			default:
				t.Fatalf("expected only control frames while stalled at MaxBackup, got typ=%d len=%d", ftyp, len(fpl))
			}
		}

		select {
		case ok := <-rttCh:
			if !ok {
				t.Fatal("SampleRTT failed despite immediate PONG on same transport")
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("SampleRTT did not return after PONG")
		}

		cl.s.mu.Lock()
		gotGen := cl.s.gen
		sent, send, acked, outStart := cl.s.sentOffset, cl.s.sendOffset, cl.s.peerAckedOffset, cl.s.out.start
		cl.s.mu.Unlock()
		if gotGen != genBefore {
			t.Fatalf("transport generation changed: got %d, want %d", gotGen, genBefore)
		}
		if d := dials.Load(); d != 1 {
			t.Fatalf("dials = %d, want 1", d)
		}
		if sent != clientBackup || send <= sent || acked != 0 || outStart != 0 {
			t.Fatalf("unexpected state while stalled: sent=%d send=%d acked=%d outStart=%d", sent, send, acked, outStart)
		}

		// Release backpressure by acknowledging received bytes and drain the
		// rest of the 1 MiB stream on the same transport generation.
		sendAck := func(off uint64) {
			var pl [ackPayloadLen]byte
			binary.BigEndian.PutUint64(pl[:], off)
			if err := writeFrame(rawSrv, frameAck, pl[:]); err != nil {
				t.Fatalf("writeFrame(frameAck %d): %v", off, err)
			}
		}
		sendAck(uint64(len(received)))
		lastAck := len(received)
		for len(received) < total {
			_ = rawSrv.SetReadDeadline(time.Now().Add(5 * time.Second))
			ftyp, fpl, err := readFrame(br)
			if err != nil {
				t.Fatalf("readFrame(drain): %v", err)
			}
			if ftyp == frameData {
				received = append(received, fpl...)
				if len(received)-lastAck >= clientBackup/4 || len(received) == total {
					sendAck(uint64(len(received)))
					lastAck = len(received)
				}
			}
		}
		if !bytes.Equal(received, payload) {
			t.Fatal("payload mismatch after releasing inflight backpressure")
		}
		select {
		case werr := <-writeDone:
			if werr != nil {
				t.Fatalf("client write: %v", werr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("client write did not finish after acks")
		}
		if gotGen := cl.s.genOf(); gotGen != genBefore {
			t.Fatalf("transport generation changed during drain: got %d, want %d", gotGen, genBefore)
		}
		if d := dials.Load(); d != 1 {
			t.Fatalf("dials = %d, want 1", d)
		}
	})
}

// TestBulkUploadHighBufferTransportSurvivesSwapAndDrop reproduces the exact
// production failure mode where a sustained client->server bulk upload
// (> 4 × DefaultClientMaxBackup = 20 MiB) over a 16 MiB buffered transport
// (matching QUIC's 16 MiB stream window) with a briefly paused server consumer
// undergoes BOTH a live SwapTransportIf upgrade AND a forced transport drop +
// reconnect. Every byte must arrive intact with zero ErrInvalidSession.
func TestBulkUploadHighBufferTransportSurvivesSwapAndDrop(t *testing.T) {
	t.Parallel()
	const (
		transportBuf = 16 << 20                                            // 16 MiB underlying transport window
		totalBytes   = 5 * DefaultClientMaxBackup                          // 20 MiB (> 4 × DefaultClientMaxBackup)
		swapAtBytes  = 2 * DefaultClientMaxBackup                          // 8 MiB: live SwapTransportIf mid-upload
		dropAtBytes  = 3*DefaultClientMaxBackup + DefaultClientMaxBackup/2 // 14 MiB: forced drop mid-upload
	)

	m := NewManager(ServerDefaults())
	t.Cleanup(func() { _ = m.Close() })
	srvCh := make(chan *VirtualConn, 1)
	go func() {
		if vc, err := m.Accept(); err == nil {
			srvCh <- vc
		}
	}()

	var (
		mu       sync.Mutex
		activeTr net.Conn
		dials    atomic.Int32
	)
	dial := func() (net.Conn, error) {
		dials.Add(1)
		cc, sc := newBufferedPipe(transportBuf)
		mu.Lock()
		activeTr = cc
		mu.Unlock()
		go func() { _ = m.Serve(sc) }()
		return cc, nil
	}

	ccfg := ClientDefaults()
	cl, err := NewClient(dial, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- cl.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = cl.Close()
		<-runDone
	})

	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("client never became ready")
	}
	sc := <-srvCh
	if !waitFor(3*time.Second, func() bool {
		_, openPending, _ := cl.s.connectedAndGen()
		return !openPending
	}) {
		t.Fatal("client never confirmed OPEN")
	}

	// Deterministic 20 MiB upload stream verified by incremental SHA-256 + byte
	// count so we don't allocate redundant huge buffers.
	wantHash := sha256.New()
	gotHash := sha256.New()

	swapReady := make(chan struct{})
	swapDone := make(chan struct{})
	dropReady := make(chan struct{})
	dropDone := make(chan struct{})

	var (
		invariantViolation atomic.Value
		stopCheck          = make(chan struct{})
		checkWG            sync.WaitGroup
	)
	checkWG.Add(1)
	go func() {
		defer checkWG.Done()
		tk := time.NewTicker(2 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopCheck:
				return
			case <-tk.C:
				cl.s.mu.Lock()
				cStart := cl.s.out.start
				cSent := cl.s.sentOffset
				cAcked := cl.s.peerAckedOffset
				cl.s.mu.Unlock()
				sc.s.mu.Lock()
				sRecv := sc.s.recvOffset
				sc.s.mu.Unlock()
				if cStart > sRecv {
					invariantViolation.Store("client.out.start exceeded server.recvOffset")
				}
				if cSent > cAcked && cSent-cAcked > uint64(ccfg.MaxBackup) {
					invariantViolation.Store("client inflight exceeded MaxBackup")
				}
			}
		}
	}()

	// Writer: stream 20 MiB at full speed in 64 KiB chunks.
	writeErrCh := make(chan error, 1)
	go func() {
		chunk := make([]byte, 64<<10)
		var off int
		for off < totalBytes {
			n := len(chunk)
			if totalBytes-off < n {
				n = totalBytes - off
			}
			for i := 0; i < n; i++ {
				chunk[i] = byte((off+i)*31 + 17)
			}
			wantHash.Write(chunk[:n])
			if _, werr := cl.Conn().Write(chunk[:n]); werr != nil {
				writeErrCh <- werr
				return
			}
			off += n
		}
		writeErrCh <- nil
	}()

	// Server reader: pause briefly right before the live swap and right before
	// the forced drop so the 16 MiB transport + MaxInbuf backpressure are both
	// actively stressed when SwapTransportIf and drop occur.
	readErrCh := make(chan error, 1)
	go func() {
		buf := make([]byte, 64<<10)
		var readTotal int
		didSwap := false
		didDrop := false
		for readTotal < totalBytes {
			_ = sc.SetReadDeadline(time.Now().Add(20 * time.Second))
			n, rerr := sc.Read(buf)
			if n > 0 {
				gotHash.Write(buf[:n])
				readTotal += n
			}
			if rerr != nil {
				readErrCh <- rerr
				return
			}
			if !didSwap && readTotal >= swapAtBytes {
				didSwap = true
				// Briefly pause server reader while swap fires.
				close(swapReady)
				<-swapDone
			}
			if !didDrop && readTotal >= dropAtBytes {
				didDrop = true
				// Briefly pause server reader while forced drop + reconnect fires.
				close(dropReady)
				<-dropDone
			}
		}
		readErrCh <- nil
	}()

	// 1. Live SwapTransportIf mid-upload while server reader is paused.
	select {
	case <-swapReady:
	case err := <-readErrCh:
		t.Fatalf("reader failed before swap: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for swap point")
	}
	time.Sleep(25 * time.Millisecond) // let client saturate inflight window while reader paused
	newC, newS := newBufferedPipe(transportBuf)
	go func() { _ = m.Serve(newS) }()
	swapCtx, swapCancel := context.WithTimeout(ctx, 10*time.Second)
	_, swapErr := cl.SwapTransportIf(swapCtx, newC, func(rtt time.Duration) bool { return true }, nil)
	swapCancel()
	if swapErr != nil {
		close(swapDone)
		t.Fatalf("SwapTransportIf failed during bulk upload: %v", swapErr)
	}
	mu.Lock()
	activeTr = newC
	mu.Unlock()
	close(swapDone)

	// 2. Forced transport drop + automatic reconnect mid-upload.
	select {
	case <-dropReady:
	case err := <-readErrCh:
		t.Fatalf("reader failed before drop: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for drop point")
	}
	time.Sleep(25 * time.Millisecond) // let client saturate inflight window while reader paused
	genBeforeDrop := cl.s.genOf()
	mu.Lock()
	toDrop := activeTr
	mu.Unlock()
	_ = toDrop.Close()
	if !waitFor(10*time.Second, func() bool {
		return cl.Connected() && cl.s.genOf() > genBeforeDrop
	}) {
		close(dropDone)
		t.Fatalf("client did not reconnect after forced drop (closed=%v err=%v)", cl.s.isClosed(), cl.s.closeErrOf())
	}
	close(dropDone)

	// Wait for both writer and reader to finish all 20 MiB.
	if werr := <-writeErrCh; werr != nil {
		t.Fatalf("bulk upload write failed: %v", werr)
	}
	if rerr := <-readErrCh; rerr != nil {
		t.Fatalf("bulk upload read failed: %v", rerr)
	}

	close(stopCheck)
	checkWG.Wait()
	if v := invariantViolation.Load(); v != nil {
		t.Fatalf("protocol invariant violated during upload: %v", v)
	}
	if !bytes.Equal(gotHash.Sum(nil), wantHash.Sum(nil)) {
		t.Fatal("20 MiB bulk upload SHA-256 mismatch across SwapTransportIf + forced drop")
	}
	if cl.s.isClosed() {
		t.Fatalf("client session closed unexpectedly: %v", cl.s.closeErrOf())
	}
	if n := m.SessionCount(); n != 1 {
		t.Fatalf("SessionCount = %d, want 1", n)
	}
	if d := dials.Load(); d < 2 {
		t.Fatalf("dials = %d, want >= 2 (initial + forced-drop reconnect)", d)
	}
}

// TestAsymmetricMaxBackupStreaming proves that a small-MaxBackup peer talking
// to a large-MaxBackup peer never stalls or deadlocks because each side scales
// its ackThreshold to peerMaxBackup/4 negotiated in frameOpen/frameOK.
func TestAsymmetricMaxBackupStreaming(t *testing.T) {
	t.Parallel()
	const total = 512 << 10 // 512 KiB each direction

	scfg := ServerDefaults()
	scfg.MaxBackup = 8 << 20 // 8 MiB server
	ccfg := ClientDefaults()
	ccfg.MaxBackup = 4 << 10 // 4 KiB client (2048x smaller!)
	ccfg.DisconnectBuf = 16 << 10
	ccfg.PingInterval = time.Hour
	ccfg.DeadTimeout = time.Hour

	_, cl, sc, _ := connect(t, scfg, ccfg)
	cc := cl.Conn()

	cData := pattern(7, total)
	sData := pattern(13, total)

	cGot := make(chan []byte, 1)
	sGot := make(chan []byte, 1)
	go func() { b, _ := readNErr(sc, total); cGot <- b }()
	go func() { b, _ := readNErr(cc, total); sGot <- b }()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = cc.Write(cData) }()
	go func() { defer wg.Done(); _, _ = sc.Write(sData) }()
	wg.Wait()

	select {
	case b := <-cGot:
		if !bytes.Equal(b, cData) {
			t.Fatal("client->server asymmetric payload mismatch")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("asymmetric client->server stream stalled")
	}
	select {
	case b := <-sGot:
		if !bytes.Equal(b, sData) {
			t.Fatal("server->client asymmetric payload mismatch")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("asymmetric server->client stream stalled")
	}
}
