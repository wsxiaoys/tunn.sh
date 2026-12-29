package resume

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func FuzzResumeReadFrame(f *testing.F) {
	var sid SID
	for i := range sid {
		sid[i] = byte(i + 1)
	}
	secret := bytes.Repeat([]byte{0xab}, SecretLen)

	makeSeed := func(withMagic bool, typ byte, payload []byte) []byte {
		var buf bytes.Buffer
		if withMagic {
			_ = writeMagicAndFrame(&buf, typ, payload)
		} else {
			_ = writeFrame(&buf, typ, payload)
		}
		return buf.Bytes()
	}

	okPL := encodeOKPayload(0x1000, 64<<10)
	var ackPL [ackPayloadLen]byte
	binary.BigEndian.PutUint64(ackPL[:], 0x2000)

	f.Add([]byte{})
	f.Add(Magic[:])
	f.Add(append(append([]byte(nil), Magic[:]...), Version))
	f.Add(append(append([]byte(nil), Magic[:]...), Version+1))
	f.Add(makeSeed(true, frameOpen, encodeOpenPayload(sid, secret, 64<<10)))
	f.Add(makeSeed(true, frameOK, okPL[:]))
	f.Add(makeSeed(true, frameInvalid, []byte{codeAuthFail}))
	f.Add(makeSeed(false, frameData, []byte("hello tunn")))
	f.Add(makeSeed(false, framePing, nil))
	f.Add(makeSeed(false, framePong, []byte("rtt")))
	f.Add(makeSeed(false, frameClose, nil))
	f.Add(makeSeed(false, frameAck, ackPL[:]))
	// Oversized length headers (must return errFrameSize without allocating).
	f.Add([]byte{frameData, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{frameData, 0x00, 0x10, 0x00, 0x01}) // maxFramePayload + 1
	// Truncated header & truncated payload.
	f.Add([]byte{frameData, 0x00, 0x00})
	f.Add([]byte{frameData, 0x00, 0x00, 0x00, 0x10, 'a', 'b'})
	// Valid hex SID string.
	f.Add([]byte(sid.String()))

	f.Fuzz(func(t *testing.T, data []byte) {
		isM := IsMagic(data)
		mErr := readMagic(bytes.NewReader(data))
		if len(data) >= magicLen && isM != (mErr == nil) {
			t.Fatalf("IsMagic=%v disagrees with readMagic err=%v", isM, mErr)
		}

		// Drain frames both from start and (if magic matched) right after magic.
		for _, start := range []int{0, magicLen} {
			if start > len(data) {
				continue
			}
			r := bytes.NewReader(data[start:])
			// Bound iterations strictly by possible 5-byte frame headers + 1.
			maxFrames := len(data)/frameHeaderLen + 2
			for i := 0; i < maxFrames; i++ {
				typ, payload, err := readFrame(r)
				if err != nil {
					break
				}
				if len(payload) > maxFramePayload {
					t.Fatalf("readFrame returned payload len=%d > maxFramePayload", len(payload))
				}
				var re bytes.Buffer
				if err := writeFrame(&re, typ, payload); err != nil {
					t.Fatalf("writeFrame: %v", err)
				}
				gotTyp, gotPayload, err := readFrame(&re)
				if err != nil {
					t.Fatalf("readFrame round-trip: %v", err)
				}
				if gotTyp != typ || !bytes.Equal(gotPayload, payload) {
					t.Fatalf("frame round-trip mismatch: typ %d vs %d, len %d vs %d", gotTyp, typ, len(gotPayload), len(payload))
				}
			}
		}

		// Oversized frame header must fail with errFrameSize without OOM.
		if len(data) >= frameHeaderLen {
			n := binary.BigEndian.Uint32(data[1:5])
			if n > maxFramePayload {
				_, _, err := readFrame(bytes.NewReader(data))
				if !errors.Is(err, errFrameSize) {
					t.Fatalf("oversized frame n=%d returned err=%v, want errFrameSize", n, err)
				}
			}
		}

		// ParseSID round-trip invariant.
		if id, err := ParseSID(string(data)); err == nil {
			id2, err := ParseSID(id.String())
			if err != nil || id2 != id {
				t.Fatalf("ParseSID round-trip failed: %v != %v (err=%v)", id2, id, err)
			}
		}
	})
}

func FuzzResumeFrameRoundTrip(f *testing.F) {
	f.Add(frameData, []byte("payload"), make([]byte, SidLen), make([]byte, SecretLen), uint64(1), uint64(0), 65536)
	f.Add(framePing, []byte{}, bytes.Repeat([]byte{1}, SidLen), bytes.Repeat([]byte{2}, SecretLen), uint64(0), uint64(4096), -1)
	f.Add(frameClose, []byte(nil), bytes.Repeat([]byte{0xff}, SidLen), bytes.Repeat([]byte{0xaa}, SecretLen), ^uint64(0), ^uint64(0), 1<<20)

	f.Fuzz(func(t *testing.T, typ byte, payload, sidRaw, secretRaw []byte, epoch, peerRecv uint64, maxInflight int) {
		if len(payload) > maxDataChunk {
			payload = payload[:maxDataChunk]
		}

		var buf bytes.Buffer
		if err := writeFrame(&buf, typ, payload); err != nil {
			t.Fatalf("writeFrame: %v", err)
		}
		gotTyp, gotPayload, err := readFrame(&buf)
		if err != nil {
			t.Fatalf("readFrame: %v", err)
		}
		if gotTyp != typ || !bytes.Equal(gotPayload, payload) {
			t.Fatalf("writeFrame/readFrame mismatch")
		}

		buf.Reset()
		if err := writeMagicAndFrame(&buf, typ, payload); err != nil {
			t.Fatalf("writeMagicAndFrame: %v", err)
		}
		if !IsMagic(buf.Bytes()) {
			t.Fatalf("IsMagic false on writeMagicAndFrame output")
		}
		if err := readMagic(&buf); err != nil {
			t.Fatalf("readMagic: %v", err)
		}
		gotTyp, gotPayload, err = readFrame(&buf)
		if err != nil {
			t.Fatalf("readFrame after magic: %v", err)
		}
		if gotTyp != typ || !bytes.Equal(gotPayload, payload) {
			t.Fatalf("writeMagicAndFrame/readFrame mismatch")
		}

		var sid SID
		copy(sid[:], sidRaw)
		secret := make([]byte, SecretLen)
		copy(secret, secretRaw)

		openPL := encodeOpenPayload(sid, secret, maxInflight)
		if len(openPL) != openPayloadLen {
			t.Fatalf("openPayloadLen = %d, want %d", len(openPL), openPayloadLen)
		}
		if !bytes.Equal(openPL[:SidLen], sid[:]) || !bytes.Equal(openPL[SidLen:SidLen+SecretLen], secret) {
			t.Fatalf("encodeOpenPayload field mismatch")
		}

		okPL := encodeOKPayload(peerRecv, maxInflight)
		if binary.BigEndian.Uint64(okPL[:8]) != peerRecv {
			t.Fatalf("encodeOKPayload recvOff mismatch")
		}

		mac1 := reattachMAC(secret, sid[:], epoch, peerRecv)
		mac2 := reattachMAC(secret, sid[:], epoch, peerRecv)
		if len(mac1) != HMACLen || !bytes.Equal(mac1, mac2) {
			t.Fatalf("reattachMAC invalid or non-deterministic")
		}
	})
}
