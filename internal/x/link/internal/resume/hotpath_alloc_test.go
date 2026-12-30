package resume

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// Not parallel: calls testing.AllocsPerRun.
func TestReplayBufferSteadyStateZeroAllocsAndShrink(t *testing.T) {
	const chunkSize = 4 << 10
	chunk := make([]byte, chunkSize)
	for i := range chunk {
		chunk[i] = byte(i*31 + 7)
	}

	var rb replayBuffer
	// Seed a 16 KiB in-flight window and warm up past initial growth.
	for i := 0; i < 4; i++ {
		rb.append(chunk)
	}
	for i := 0; i < 16; i++ {
		rb.append(chunk)
		view := rb.at(rb.start)
		if len(view) != 5*chunkSize || !bytes.Equal(view[:chunkSize], chunk) {
			t.Fatalf("warmup integrity mismatch: len=%d", len(view))
		}
		rb.trim(rb.start + chunkSize)
	}

	allocs := testing.AllocsPerRun(100, func() {
		rb.append(chunk)
		view := rb.at(rb.start)
		if len(view) != 5*chunkSize {
			t.Fatalf("unexpected replayBuffer view len %d", len(view))
		}
		rb.trim(rb.start + chunkSize)
	})
	if allocs != 0 {
		t.Fatalf("replayBuffer steady-state append/at/trim allocated %.2f allocs/op, want 0", allocs)
	}
	if cap(rb.buf) > replayShrinkCap {
		t.Fatalf("replayBuffer steady-state cap = %d, want <= %d", cap(rb.buf), replayShrinkCap)
	}
	if got := rb.at(rb.start); len(got) != 4*chunkSize || !bytes.Equal(got[:chunkSize], chunk) {
		t.Fatalf("replayBuffer data corrupted after steady-state shifts: len=%d", len(got))
	}

	// Oversized post-disconnect burst (> 256 KiB): partial trim below 1/4 cap
	// shrinks backing capacity back to <= replayShrinkCap while preserving bytes.
	var burstRB replayBuffer
	const burstSize = 300 << 10
	burst := pattern(0, burstSize)
	burstRB.append(burst)
	if cap(burstRB.buf) <= replayShrinkCap {
		t.Fatalf("test setup: burst cap %d not oversized (> %d)", cap(burstRB.buf), replayShrinkCap)
	}
	const keepTail = 16 << 10
	burstRB.trim(burstSize - keepTail)
	if cap(burstRB.buf) > replayShrinkCap {
		t.Fatalf("replayBuffer cap after trim below 1/4 cap = %d, want <= %d", cap(burstRB.buf), replayShrinkCap)
	}
	if burstRB.size() != keepTail || !bytes.Equal(burstRB.at(burstRB.start), burst[burstSize-keepTail:]) {
		t.Fatalf("replayBuffer tail mismatch after partial shrink: size=%d", burstRB.size())
	}

	// Full drain of an oversized burst releases the backing array.
	burstRB.append(burst)
	if cap(burstRB.buf) <= replayShrinkCap {
		t.Fatalf("test setup: second burst cap %d not oversized (> %d)", cap(burstRB.buf), replayShrinkCap)
	}
	burstRB.trim(burstRB.end())
	if burstRB.size() != 0 {
		t.Fatalf("replayBuffer size after full drain = %d, want 0", burstRB.size())
	}
	if cap(burstRB.buf) > replayShrinkCap {
		t.Fatalf("replayBuffer cap after full drain = %d, want <= %d", cap(burstRB.buf), replayShrinkCap)
	}
	burstRB.append([]byte("ok"))
	if !bytes.Equal(burstRB.at(burstRB.start), []byte("ok")) {
		t.Fatalf("replayBuffer unusable after release: got %q", burstRB.at(burstRB.start))
	}
}

// Not parallel: calls testing.AllocsPerRun.
func TestInbufPartialDrainZeroAllocs(t *testing.T) {
	const chunkSize = 4 << 10
	src := pattern(17, chunkSize)
	dst := make([]byte, chunkSize)

	var ib inbuf
	// Keep 8 KiB buffered at all times so reads always partially drain (never
	// hitting full-drain reset) and exercise in-place compaction when off >= cap/2.
	ib.push(src)
	ib.push(src)
	for i := 0; i < 16; i++ {
		ib.push(src)
		if n := ib.read(dst); n != chunkSize || !bytes.Equal(dst, src) {
			t.Fatalf("warmup partial drain mismatch: n=%d", n)
		}
	}
	if cap(ib.buf) > inbufShrinkCap {
		t.Fatalf("test setup: steady-state inbuf cap %d exceeds inbufShrinkCap %d", cap(ib.buf), inbufShrinkCap)
	}

	allocs := testing.AllocsPerRun(100, func() {
		ib.push(src)
		if n := ib.read(dst); n != chunkSize {
			t.Fatalf("partial drain read %d bytes, want %d", n, chunkSize)
		}
	})
	if allocs != 0 {
		t.Fatalf("inbuf steady-state partial-drain push/read allocated %.2f allocs/op, want 0", allocs)
	}
	if !bytes.Equal(dst, src) {
		t.Fatal("inbuf steady-state partial drain corrupted payload")
	}

	// Verify oversized burst release still holds after full and partial drains.
	var burstIB inbuf
	const burstSize = 300 << 10
	burst := pattern(3, burstSize)
	burstIB.push(burst)
	if cap(burstIB.buf) <= inbufShrinkCap {
		t.Fatalf("test setup: burst cap %d not oversized (> %d)", cap(burstIB.buf), inbufShrinkCap)
	}
	out := make([]byte, burstSize)
	if n := burstIB.read(out); n != burstSize || !bytes.Equal(out, burst) {
		t.Fatalf("burst full drain mismatch: n=%d", n)
	}
	if cap(burstIB.buf) > inbufShrinkCap {
		t.Fatalf("inbuf cap after burst full drain = %d, want <= %d", cap(burstIB.buf), inbufShrinkCap)
	}

	burstIB.push(burst)
	part := make([]byte, burstSize/2+1)
	if n := burstIB.read(part); n != len(part) || !bytes.Equal(part, burst[:len(part)]) {
		t.Fatalf("burst partial drain mismatch: n=%d", n)
	}
	if cap(burstIB.buf) > 3*len(burstIB.buf)/2 {
		t.Fatalf("inbuf oversized partial drain did not shrink: cap=%d len=%d", cap(burstIB.buf), len(burstIB.buf))
	}
}

// Not parallel: calls testing.AllocsPerRun.
func TestReadFrameIntoZeroAllocsAndOversizedCap(t *testing.T) {
	frameBuf := make([]byte, frameHeaderLen+maxDataChunk)

	makeFramed := func(typ byte, payload []byte) []byte {
		raw := make([]byte, frameHeaderLen+len(payload))
		raw[0] = typ
		binary.BigEndian.PutUint32(raw[1:frameHeaderLen], uint32(len(payload)))
		copy(raw[frameHeaderLen:], payload)
		return raw
	}

	t.Run("ctrl_8B_zero_allocs", func(t *testing.T) {
		var ack [ackPayloadLen]byte
		binary.BigEndian.PutUint64(ack[:], 0x0102030405060708)
		raw := makeFramed(frameAck, ack[:])
		var r bytes.Reader

		// Warmup
		r.Reset(raw)
		typ, pl, err := readFrameInto(&r, frameBuf)
		if err != nil || typ != frameAck || !bytes.Equal(pl, ack[:]) {
			t.Fatalf("warmup ctrl readFrameInto: typ=%d len=%d err=%v", typ, len(pl), err)
		}

		allocs := testing.AllocsPerRun(100, func() {
			r.Reset(raw)
			typ, pl, err := readFrameInto(&r, frameBuf)
			if err != nil || typ != frameAck || len(pl) != ackPayloadLen {
				t.Fatalf("ctrl readFrameInto: typ=%d len=%d err=%v", typ, len(pl), err)
			}
		})
		if allocs != 0 {
			t.Fatalf("readFrameInto(8B ctrl) allocated %.2f allocs/op, want 0", allocs)
		}
	})

	t.Run("data_4KB_zero_allocs", func(t *testing.T) {
		want := pattern(9, 4<<10)
		raw := makeFramed(frameData, want)
		var r bytes.Reader

		r.Reset(raw)
		typ, pl, err := readFrameInto(&r, frameBuf)
		if err != nil || typ != frameData || !bytes.Equal(pl, want) {
			t.Fatalf("warmup data readFrameInto: typ=%d len=%d err=%v", typ, len(pl), err)
		}

		allocs := testing.AllocsPerRun(100, func() {
			r.Reset(raw)
			typ, pl, err := readFrameInto(&r, frameBuf)
			if err != nil || typ != frameData || len(pl) != len(want) {
				t.Fatalf("data readFrameInto: typ=%d len=%d err=%v", typ, len(pl), err)
			}
		})
		if allocs != 0 {
			t.Fatalf("readFrameInto(4KB data) allocated %.2f allocs/op, want 0", allocs)
		}
	})

	t.Run("empty_payload_zero_allocs", func(t *testing.T) {
		raw := makeFramed(framePing, nil)
		var r bytes.Reader
		allocs := testing.AllocsPerRun(100, func() {
			r.Reset(raw)
			typ, pl, err := readFrameInto(&r, frameBuf)
			if err != nil || typ != framePing || pl != nil {
				t.Fatalf("empty readFrameInto: typ=%d pl=%v err=%v", typ, pl, err)
			}
		})
		if allocs != 0 {
			t.Fatalf("readFrameInto(0B ping) allocated %.2f allocs/op, want 0", allocs)
		}
	})

	t.Run("oversized_frame_does_not_grow_buf", func(t *testing.T) {
		want := pattern(42, maxDataChunk+4096)
		raw := makeFramed(frameData, want)
		origLen := len(frameBuf)
		origCap := cap(frameBuf)
		origPtr := &frameBuf[0]

		typ, pl, err := readFrameInto(bytes.NewReader(raw), frameBuf)
		if err != nil {
			t.Fatalf("oversized readFrameInto: %v", err)
		}
		if typ != frameData || !bytes.Equal(pl, want) {
			t.Fatalf("oversized readFrameInto mismatch: typ=%d len=%d", typ, len(pl))
		}
		if len(frameBuf) != origLen || cap(frameBuf) != origCap || &frameBuf[0] != origPtr {
			t.Fatalf("caller frameBuf mutated: len=%d cap=%d (want len=%d cap=%d)", len(frameBuf), cap(frameBuf), origLen, origCap)
		}
		if &pl[0] == &frameBuf[frameHeaderLen] {
			t.Fatal("oversized payload unexpectedly aliased frameBuf")
		}
	})

	t.Run("short_buf_and_frame_size_limit", func(t *testing.T) {
		want := []byte("hello")
		raw := makeFramed(frameData, want)
		typ, pl, err := readFrameInto(bytes.NewReader(raw), make([]byte, 2))
		if err != nil || typ != frameData || !bytes.Equal(pl, want) {
			t.Fatalf("short buf readFrameInto: typ=%d pl=%q err=%v", typ, pl, err)
		}

		var tooBig [frameHeaderLen]byte
		tooBig[0] = frameData
		binary.BigEndian.PutUint32(tooBig[1:], maxFramePayload+1)
		if _, _, err := readFrameInto(bytes.NewReader(tooBig[:]), frameBuf); !errors.Is(err, errFrameSize) {
			t.Fatalf("oversized header err = %v, want errFrameSize", err)
		}
	})
}

// Not parallel: calls testing.AllocsPerRun.
func TestIsMagicZeroAllocs(t *testing.T) {
	full := make([]byte, 12)
	copy(full[:8], Magic[:])
	full[8] = Version
	copy(full[9:], "xyz")

	if IsMagic(nil) || IsMagic([]byte{}) {
		t.Fatal("IsMagic(empty) = true, want false")
	}

	for n := 1; n <= 12; n++ {
		prefix := full[:n]
		if !IsMagic(prefix) {
			t.Fatalf("IsMagic(valid len=%d) = false, want true", n)
		}
		checkLen := n
		if checkLen > magicLen {
			checkLen = magicLen
		}
		for pos := 0; pos < checkLen; pos++ {
			bad := append([]byte(nil), prefix...)
			bad[pos] ^= 0xff
			if IsMagic(bad) {
				t.Fatalf("IsMagic(len=%d, flipped pos=%d) = true, want false", n, pos)
			}
		}
	}

	valid := full[:magicLen]
	nonMatch := []byte("SSH-2.0-")
	var sink bool
	allocsValid := testing.AllocsPerRun(100, func() {
		sink = IsMagic(valid)
	})
	if allocsValid != 0 || !sink {
		t.Fatalf("IsMagic(valid): allocs=%.2f sink=%v, want 0/true", allocsValid, sink)
	}
	allocsNonMatch := testing.AllocsPerRun(100, func() {
		sink = IsMagic(nonMatch)
	})
	if allocsNonMatch != 0 || sink {
		t.Fatalf("IsMagic(nonMatch): allocs=%.2f sink=%v, want 0/false", allocsNonMatch, sink)
	}
}

func TestWriteLoopControlFrameFraming(t *testing.T) {
	sid, err := newSID()
	if err != nil {
		t.Fatal(err)
	}
	sec, err := newSecret()
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(sid, sec, ClientDefaults(), roleClient)
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	s.mu.Lock()
	s.connected = true
	s.gen = 1
	s.tr = c1
	var ackPl [ackPayloadLen]byte
	binary.BigEndian.PutUint64(ackPl[:], 4096)
	s.pending = append(s.pending,
		frame{typ: frameAck, payload: ackPl[:]},
		frame{typ: framePing},
		frame{typ: framePong},
		frame{typ: frameClose},
	)
	s.mu.Unlock()

	doneLoop := make(chan struct{})
	go func() {
		s.writeLoop(c1, 1)
		close(doneLoop)
	}()

	type wantFrame struct {
		typ     byte
		payload []byte
	}
	wants := []wantFrame{
		{typ: frameAck, payload: ackPl[:]},
		{typ: framePing, payload: nil},
		{typ: framePong, payload: nil},
		{typ: frameClose, payload: nil},
	}
	for i, w := range wants {
		typ, pl, rerr := readFrame(c2)
		if rerr != nil {
			t.Fatalf("frame %d readFrame: %v", i, rerr)
		}
		if typ != w.typ || !bytes.Equal(pl, w.payload) {
			t.Fatalf("frame %d = (typ=%d, pl=%x), want (typ=%d, pl=%x)", i, typ, pl, w.typ, w.payload)
		}
	}

	select {
	case <-doneLoop:
	case <-time.After(2 * time.Second):
		s.terminate(io.EOF)
		t.Fatal("writeLoop did not exit after sending frameClose")
	}
}
