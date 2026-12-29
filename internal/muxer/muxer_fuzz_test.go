package muxer

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func makeRexSnapshotRecord(tag uint16, payload []byte) []byte {
	hdr := make([]byte, 10+len(payload))
	binary.LittleEndian.PutUint16(hdr[0:2], tag)
	binary.LittleEndian.PutUint32(hdr[2:6], uint32(len(payload)))
	copy(hdr[10:], payload)
	return hdr
}

func makeRexSnapshot(records ...[]byte) []byte {
	out := make([]byte, 10)
	copy(out[:8], rexSnapshotMagic)
	binary.LittleEndian.PutUint16(out[8:10], rexSnapshotVersion)
	for _, r := range records {
		out = append(out, r...)
	}
	return out
}

func FuzzRexSnapshotSkipper(f *testing.F) {
	validWelcome := make([]byte, 32)
	validWelcome[0] = 0x81
	binary.LittleEndian.PutUint64(validWelcome[24:32], 0x0102030405060708)

	zeroNonceWelcome := make([]byte, 32)
	zeroNonceWelcome[0] = 0x81

	minSnap := append(makeRexSnapshot(makeRexSnapshotRecord(rexSnapshotFinishTag, nil)), []byte("LIVE-VT")...)
	multiSnap := append(makeRexSnapshot(
		makeRexSnapshotRecord(1, []byte("cell-state")),
		makeRexSnapshotRecord(2, []byte{0x00, 0x01, 0x02}),
		makeRexSnapshotRecord(rexSnapshotFinishTag, []byte("fin")),
	), []byte("\x1b[32mok\x1b[0m")...)

	oversizedRec := makeRexSnapshot()
	var badHdr [10]byte
	binary.LittleEndian.PutUint16(badHdr[0:2], 1)
	binary.LittleEndian.PutUint32(badHdr[2:6], 0xffffffff)
	oversizedRec = append(oversizedRec, badHdr[:]...)

	for _, seed := range []struct {
		data  []byte
		split uint16
	}{
		{nil, 1},
		{validWelcome, 7},
		{zeroNonceWelcome, 3},
		{[]byte{0x82}, 1},
		{[]byte{0x82, 0x05}, 2},
		{minSnap, 1},
		{minSnap, 5},
		{multiSnap, 3},
		{multiSnap, 11},
		{[]byte("NOTGHOST\x01\x00"), 4},
		{[]byte("GHOSTSNP\x02\x00"), 4},
		{oversizedRec, 3},
		{minSnap[:15], 2},
	} {
		f.Add(seed.data, seed.split)
	}

	f.Fuzz(func(t *testing.T, data []byte, splitStep uint16) {
		if len(data) > 64<<10 {
			data = data[:64<<10]
		}

		// Fuzz rexParseDataWelcomeToken / rexParseDataWelcome invariants.
		tok, nonce, wErr := rexParseDataWelcomeToken(data)
		nonce2, wErr2 := rexParseDataWelcome(data)
		if (wErr == nil) != (wErr2 == nil) || nonce != nonce2 {
			t.Fatalf("rexParseDataWelcome disagree: (%d, %v) vs (%d, %v)", nonce, wErr, nonce2, wErr2)
		}
		if wErr == nil {
			if len(data) != 32 || data[0] != 0x81 || nonce == 0 || !bytes.Equal(tok[:], data[1:17]) {
				t.Fatalf("accepted invalid welcome frame len=%d nonce=%d", len(data), nonce)
			}
		} else if len(data) >= 1 && data[0] == 0x82 {
			var rej *rexHandshakeRejectedError
			if !errors.As(wErr, &rej) {
				t.Fatalf("0x82 frame returned %T (%v), want *rexHandshakeRejectedError", wErr, wErr)
			}
		}

		// Single-chunk skipper run.
		var s1 rexSnapshotSkipper
		t1, done1, err1 := s1.Push(data)
		if s1.Done() != done1 {
			t.Fatalf("s1.Done()=%v != done1=%v", s1.Done(), done1)
		}
		if !done1 && len(t1) != 0 {
			t.Fatalf("non-empty trailing (%d bytes) before done", len(t1))
		}
		if done1 {
			extra := []byte("POST-DONE-PASSTHROUGH")
			got, d, err := s1.Push(extra)
			if err != nil || !d || !bytes.Equal(got, extra) {
				t.Fatalf("post-done Push = (%q, %v, %v), want (%q, true, nil)", got, d, err, extra)
			}
		}

		// Split-chunk skipper run: must agree with single-chunk run.
		step := int(splitStep%37) + 1
		var s2 rexSnapshotSkipper
		var t2 []byte
		var done2 bool
		var err2 error
		for off := 0; off < len(data); {
			chunkLen := step
			if off == 0 && step > 1 {
				chunkLen = 1
			}
			end := min(off+chunkLen, len(data))
			tr, d, err := s2.Push(data[off:end])
			if err != nil {
				err2 = err
				break
			}
			if !d && len(tr) != 0 {
				t.Fatalf("split Push returned trailing bytes before done")
			}
			if d {
				done2 = true
				t2 = append(t2, tr...)
			}
			off = end
		}
		if (err1 != nil) != (err2 != nil) {
			t.Fatalf("chunk-split error mismatch: 1-chunk=%v split=%v", err1, err2)
		}
		if err1 == nil {
			if done1 != done2 || s2.Done() != done2 {
				t.Fatalf("chunk-split done mismatch: 1-chunk=%v split=%v", done1, done2)
			}
			if !bytes.Equal(t1, t2) {
				t.Fatalf("chunk-split trailing mismatch: 1-chunk len=%d split len=%d", len(t1), len(t2))
			}
		}
	})
}

func FuzzRexAPCStripper(f *testing.F) {
	const seedNonce uint64 = 1522098169694160576
	for _, seed := range []struct {
		data  []byte
		nonce uint64
		split uint16
	}{
		{[]byte("plain terminal output\r\n"), seedNonce, 3},
		{[]byte(fmt.Sprintf("before\x1b_rex1;%d;{\"type\":\"resize\"}\x1b\\after", seedNonce)), seedNonce, 5},
		{[]byte(fmt.Sprintf("\x1b_rex:%d:ok\x1b\\", seedNonce)), seedNonce, 2},
		{[]byte(fmt.Sprintf("\x1b_%d;bare\x1b\\", seedNonce)), seedNonce, 1},
		{[]byte(fmt.Sprintf("\x1b_%016x;hex\x1b\\", seedNonce)), seedNonce, 4},
		{[]byte("keep\x1b_other-app;payload\x1b\\tail"), seedNonce, 3},
		{[]byte("\x1b_\x1b\x1b\x1b\x1b\\after"), seedNonce, 1},
		{[]byte("\x1b_\x1bX\x1b\\"), seedNonce, 2},
		{[]byte("\x1b\x1b\x1b_"), seedNonce, 1},
		{[]byte("\x1b_\x1b\\"), 0, 1},
	} {
		f.Add(seed.data, seed.nonce, seed.split)
	}

	f.Fuzz(func(t *testing.T, data []byte, nonce uint64, splitStep uint16) {
		if len(data) > 64<<10 {
			data = data[:64<<10]
		}

		// 1-chunk feed.
		var apcs1 [][]byte
		s1 := newRexAPCStripperWithCallback(nonce, func(p []byte) {
			apcs1 = append(apcs1, p)
		})
		out1 := s1.Feed(data)
		if len(s1.buf) > rexAPCMaxBytes {
			t.Fatalf("1-chunk len(buf)=%d > rexAPCMaxBytes", len(s1.buf))
		}

		// Split-chunk feed: must produce identical output, APC callbacks, and final state.
		step := int(splitStep%29) + 1
		var apcs2 [][]byte
		s2 := newRexAPCStripperWithCallback(nonce, func(p []byte) {
			apcs2 = append(apcs2, p)
		})
		var out2 []byte
		for off := 0; off < len(data); off += step {
			end := min(off+step, len(data))
			out2 = append(out2, s2.Feed(data[off:end])...)
			if len(s2.buf) > rexAPCMaxBytes {
				t.Fatalf("split len(buf)=%d > rexAPCMaxBytes", len(s2.buf))
			}
		}
		if !bytes.Equal(out1, out2) {
			t.Fatalf("chunk-split output mismatch: 1-chunk=%x split=%x", out1, out2)
		}
		if len(apcs1) != len(apcs2) {
			t.Fatalf("chunk-split APC count mismatch: %d vs %d", len(apcs1), len(apcs2))
		}
		for i := range apcs1 {
			if !bytes.Equal(apcs1[i], apcs2[i]) {
				t.Fatalf("chunk-split APC[%d] mismatch", i)
			}
		}
		if s1.state != s2.state || !bytes.Equal(s1.buf, s2.buf) {
			t.Fatalf("chunk-split final state mismatch: (%d, %d) vs (%d, %d)", s1.state, len(s1.buf), s2.state, len(s2.buf))
		}

		// Structured check: matching-nonce APC is stripped and delivered to onAPC;
		// non-matching-nonce APC passes through verbatim without invoking onAPC.
		safePayload := make([]byte, 0, min(len(data), 64))
		for _, b := range data[:min(len(data), 64)] {
			if b == 0x1b {
				b = 'x'
			}
			safePayload = append(safePayload, b)
		}
		matchAPC := fmt.Sprintf("\x1b_rex1;%d;%s\x1b\\", nonce, safePayload)
		otherAPC := fmt.Sprintf("\x1b_rex1;%d;%s\x1b\\", nonce^1, safePayload)
		stream := []byte("PRE" + matchAPC + "MID" + otherAPC + "POST")

		var gotAPC [][]byte
		s3 := newRexAPCStripperWithCallback(nonce, func(p []byte) {
			gotAPC = append(gotAPC, p)
		})
		cut := len("PRE") + len(matchAPC)/2
		res := append(s3.Feed(stream[:cut]), s3.Feed(stream[cut:])...)
		want := []byte("PREMID" + otherAPC + "POST")
		if !bytes.Equal(res, want) {
			t.Fatalf("structured APC filter mismatch:\n got=%q\nwant=%q", res, want)
		}
		if len(safePayload) > 0 {
			if len(gotAPC) != 1 || !bytes.Equal(gotAPC[0], safePayload) {
				t.Fatalf("matching APC callback = %q, want [%q]", gotAPC, safePayload)
			}
		} else if len(gotAPC) != 0 {
			t.Fatalf("empty matching APC triggered callback %q", gotAPC)
		}
		if len(s3.buf) > rexAPCMaxBytes {
			t.Fatalf("s3 len(buf)=%d > rexAPCMaxBytes", len(s3.buf))
		}
	})
}

func FuzzRexWriteFraming(f *testing.F) {
	for _, seed := range []struct {
		data       []byte
		maxEncoded int
	}{
		{nil, 8},
		{[]byte("\x1b[I\x1b[O"), 16},
		{[]byte("\x1b[?1;2c\x1b[>0;10;1c\x1b[?2026;2$y\x1b[?1u\x1b[12;34R\x1b[8;24;80t\x1b[0n"), 32},
		{[]byte("\x1b]10;rgb:ffff/ffff/ffff\x07\x1bP>|xterm\x1b\\"), 24},
		{[]byte("hello <world> & \"quotes\" \\ \x00\n\u2028\u2029€😀"), 8},
		{[]byte{0xff, 0xfe, 0x80, 0xc0, 0xaf, 0xed, 0xa0, 0x80}, 8},
		{[]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, 16},
		{[]byte{'a', 0xe2, 0x82}, 12},
		{[]byte{'a', 0xf0, 0x9f, 0x98}, 64},
		{[]byte("user input"), -1},
	} {
		f.Add(seed.data, seed.maxEncoded)
	}

	f.Fuzz(func(t *testing.T, data []byte, maxEncoded int) {
		if len(data) > 16<<10 {
			data = data[:16<<10]
		}

		// 1. isBareTerminalReport invariants.
		isRep := isBareTerminalReport(data)
		if len(data) == 0 && isRep {
			t.Fatalf("isBareTerminalReport(empty) = true, want false")
		}
		if isRep {
			doubled := make([]byte, len(data)*2)
			copy(doubled, data)
			copy(doubled[len(data):], data)
			if !isBareTerminalReport(doubled) {
				t.Fatalf("concatenated bare report returned false for %q", data)
			}
			withChar := append(append([]byte(nil), data...), 'a')
			if isBareTerminalReport(withChar) {
				t.Fatalf("bare report + 'a' returned true for %q", withChar)
			}
		}

		// 2. rexSplitWriteChunks invariants (including invalid UTF-8!).
		capArg := maxEncoded
		if capArg < -4 {
			capArg = -4
		} else if capArg > 1024 {
			capArg = capArg%1024 + 1
		}
		effMax := max(capArg, 8)
		s := string(data)
		chunks := rexSplitWriteChunks(s, capArg)
		if len(s) == 0 {
			if len(chunks) != 0 {
				t.Fatalf("rexSplitWriteChunks(empty) returned %d chunks", len(chunks))
			}
		} else {
			if strings.Join(chunks, "") != s {
				t.Fatalf("rexSplitWriteChunks reassembly mismatch")
			}
			validInput := utf8.Valid(data)
			for i, ch := range chunks {
				if len(ch) == 0 {
					t.Fatalf("chunk[%d] is empty", i)
				}
				if validInput && !utf8.ValidString(ch) {
					t.Fatalf("chunk[%d] split a valid UTF-8 rune", i)
				}
				enc, err := json.Marshal(ch)
				if err != nil {
					t.Fatalf("json.Marshal(chunk[%d]): %v", i, err)
				}
				if len(enc) > effMax {
					t.Fatalf("chunk[%d] len(json.Marshal)=%d > effMax=%d (raw=%x)", i, len(enc), effMax, ch)
				}
			}
		}

		// 3. splitIncompleteUTF8 invariants.
		send, rem := splitIncompleteUTF8(data)
		if len(send)+len(rem) != len(data) {
			t.Fatalf("splitIncompleteUTF8 length mismatch: %d+%d != %d", len(send), len(rem), len(data))
		}
		joined := make([]byte, 0, len(data))
		joined = append(joined, send...)
		joined = append(joined, rem...)
		if !bytes.Equal(joined, data) {
			t.Fatalf("splitIncompleteUTF8 reassembly mismatch")
		}
		if len(rem) > 3 {
			t.Fatalf("splitIncompleteUTF8 len(rem)=%d > 3", len(rem))
		}
		if len(rem) > 0 && utf8.FullRune(rem) {
			t.Fatalf("splitIncompleteUTF8 returned full rune in rem=%x", rem)
		}
		if utf8.Valid(data) && len(rem) != 0 {
			t.Fatalf("splitIncompleteUTF8 left rem=%x on valid UTF-8", rem)
		}
	})
}

func FuzzSyncOutputStripper(f *testing.F) {
	boundary65 := append([]byte("\x1b[?"), bytes.Repeat([]byte{'0'}, syncOutputMaxPending-8)...)
	boundary65 = append(boundary65, []byte(";2026h")...)

	for _, seed := range []struct {
		data     []byte
		split    uint16
		maxLines int
		maxBytes int
	}{
		{nil, 1, 4, 128},
		{[]byte("plain text"), 3, 4, 128},
		{[]byte("a\x1b[?2026hb\x1b[?2026lc"), 2, 4, 64},
		{[]byte("\x1b[?25;2026;1004h\x1b[?002026l"), 5, 2, 32},
		{boundary65, 1, 3, 64},
		{append([]byte("\x1b[?"), bytes.Repeat([]byte{'9'}, 100)...), 7, 4, 64},
		{[]byte("\x1b[?20\x1b[?2026h26h"), 1, 4, 64},
		{[]byte("│ \x1b[31mError: failed\x1b[0m │\r\n────────\r\n❯ 1. Yes\r\n? for shortcuts\r\n"), 3, 2, 30},
		{[]byte("\xc2\x9b31mhi\xc2\x9d0;title\xc2\x9c\x00\x7f\xc2\x85€😀\xff"), 2, 3, 10},
		{[]byte("€€€€"), 1, 1, 2},
		{[]byte("€€€€"), 1, 1, 3},
	} {
		f.Add(seed.data, seed.split, seed.maxLines, seed.maxBytes)
	}

	f.Fuzz(func(t *testing.T, data []byte, splitStep uint16, maxLines, maxBytes int) {
		if len(data) > 32<<10 {
			data = data[:32<<10]
		}

		// 1. syncOutputStripper chunk-split invariance and pending bound.
		var s1 syncOutputStripper
		out1 := append(s1.Feed(data), s1.Flush()...)
		if len(s1.pending) != 0 {
			t.Fatalf("s1 pending not empty after Flush: %d", len(s1.pending))
		}

		step := int(splitStep%23) + 1
		var s2 syncOutputStripper
		var out2 []byte
		for off := 0; off < len(data); off += step {
			end := min(off+step, len(data))
			out2 = append(out2, s2.Feed(data[off:end])...)
			if len(s2.pending) > syncOutputMaxPending {
				t.Fatalf("len(s2.pending)=%d > %d", len(s2.pending), syncOutputMaxPending)
			}
		}
		out2 = append(out2, s2.Flush()...)
		if len(s2.pending) != 0 {
			t.Fatalf("s2 pending not empty after Flush: %d", len(s2.pending))
		}
		if !bytes.Equal(out1, out2) {
			t.Fatalf("syncOutputStripper chunk-split mismatch (step=%d):\n1-chunk=%x\n  split=%x", step, out1, out2)
		}
		if !bytes.Equal(out1, stripSynchronizedOutput(data)) {
			t.Fatalf("stripSynchronizedOutput disagrees with Feed+Flush")
		}

		// 2. Lightweight CleanScreenSnippet length / UTF-8 / line / control-char bounds.
		ml := maxLines
		if ml < -1 {
			ml = -1
		} else if ml > 16 {
			ml = ml%16 + 1
		}
		mb := maxBytes
		if mb < -1 {
			mb = -1
		} else if mb > 512 {
			mb = mb%512 + 1
		}
		cleaned := CleanScreenSnippet(string(data), ml, mb)
		if ml <= 0 || mb <= 0 {
			if cleaned != "" {
				t.Fatalf("CleanScreenSnippet(%d, %d) = %q, want empty", ml, mb, cleaned)
			}
			return
		}
		if len(cleaned) > mb {
			t.Fatalf("CleanScreenSnippet len=%d > maxBytes=%d", len(cleaned), mb)
		}
		if !utf8.ValidString(cleaned) {
			t.Fatalf("CleanScreenSnippet returned invalid UTF-8: %x", cleaned)
		}
		if cleaned != "" && strings.Count(cleaned, "\n")+1 > ml {
			t.Fatalf("CleanScreenSnippet lines=%d > maxLines=%d", strings.Count(cleaned, "\n")+1, ml)
		}
		for _, r := range cleaned {
			if r == '\n' {
				continue
			}
			if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
				t.Fatalf("CleanScreenSnippet retained control rune U+%04X", r)
			}
		}
	})
}
