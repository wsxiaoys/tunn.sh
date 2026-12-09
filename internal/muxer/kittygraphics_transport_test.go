package muxer

// Throwaway spike test (t_6f467b9b, spikes/ghostty-vt/003-e2e-transport).
//
// It answers one question: does a Kitty graphics APC burst survive our mux
// transports byte for byte, and does it block?
//
//   - The rex transport runs every live byte through rexAPCStripper, the only
//     layer that parses APC sequences (ESC _ ... ESC \). It must forward a
//     Kitty graphics APC (body "G...") unchanged while still stripping our own
//     nonce-tagged metadata APCs. The stripper is exercised at every split
//     boundary (byte-by-byte and by chunk), and end-to-end through a live
//     rexStream over a fake rex server.
//   - The hc transport carries terminal output in DATA frames without APC
//     parsing; a burst is pushed through a live hcStream over a fake herdr
//     server and read back verbatim.
//
// No production code is changed; this file is the whole spike.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/coder/websocket"

	"tunn.sh/internal/muxer/muxertest"
)

// kittyGraphicsBurst builds a chunked Kitty graphics transmission:
//
//	ESC _ G a=T,f=32,s=<w>,v=<h>,i=1,q=2,m=1 ; <base64 chunk> ESC \
//	ESC _ G m=1 ; <base64 chunk> ESC \
//	...
//	ESC _ G m=0 ; <base64 chunk> ESC \
//
// The RGBA pixels are <w>*<h>*4 bytes, split into <chunkChars>-character
// base64 chunks, so the burst spans many APCs (m=1 ... m=0).
func kittyGraphicsBurst(w, h, chunkChars int) []byte {
	pixels := make([]byte, w*h*4)
	for i := range pixels {
		pixels[i] = byte(i*7 + i/3)
	}
	return kittyGraphicsBurstFromPixels(pixels, w, h, chunkChars)
}

// kittyGraphicsBurstSingle is an unchunked transmission: one APC, m=0.
func kittyGraphicsBurstSingle(pixels []byte, w, h int) []byte {
	return []byte(fmt.Sprintf("\x1b_Ga=T,f=32,s=%d,v=%d,i=1,q=2,m=0;%s\x1b\\",
		w, h, base64.StdEncoding.EncodeToString(pixels)))
}

func kittyGraphicsBurstFromPixels(pixels []byte, w, h, chunkChars int) []byte {
	b64 := base64.StdEncoding.EncodeToString(pixels)
	var out bytes.Buffer
	for i := 0; i < len(b64); i += chunkChars {
		end := i + chunkChars
		if end > len(b64) {
			end = len(b64)
		}
		m := 0
		if end < len(b64) {
			m = 1
		}
		if i == 0 {
			fmt.Fprintf(&out, "\x1b_Ga=T,f=32,s=%d,v=%d,i=1,q=2,m=%d;%s\x1b\\", w, h, m, b64[i:end])
		} else {
			fmt.Fprintf(&out, "\x1b_Gm=%d;%s\x1b\\", m, b64[i:end])
		}
	}
	return out.Bytes()
}

// feedInChunks feeds in to the stripper in fixed-size blocks and returns the
// concatenated output.
func feedInChunks(s *rexAPCStripper, in []byte, chunk int) []byte {
	var out []byte
	for i := 0; i < len(in); i += chunk {
		end := i + chunk
		if end > len(in) {
			end = len(in)
		}
		out = append(out, s.Feed(in[i:end])...)
	}
	return out
}

// TestRexAPCStripperPassesKittyGraphicsBurst checks the only APC-parsing layer
// on the rex path forwards a Kitty graphics burst unchanged across arbitrary
// chunk splits, including mid-APC and mid-ESC-backslash boundaries.
func TestRexAPCStripperPassesKittyGraphicsBurst(t *testing.T) {
	t.Parallel()
	burst := kittyGraphicsBurst(64, 64, 4096)
	if !bytes.Contains(burst, []byte("\x1b_Ga=T")) || !bytes.Contains(burst, []byte("m=1;")) {
		t.Fatalf("burst is not a chunked kitty transmission")
	}

	for _, chunk := range []int{1, 2, 3, 5, 7, 13, 64, 511, 512, 4096, len(burst)} {
		s := newRexAPCStripper(0x1122334455667788)
		got := feedInChunks(s, burst, chunk)
		if !bytes.Equal(got, burst) {
			t.Fatalf("chunk=%d: stripper output differs from input (in=%d out=%d, first diff at %d)",
				chunk, len(burst), len(got), firstDiff(burst, got))
		}
	}
}

// TestRexAPCStripperKeepsKittyWhileStrippingNonceAPC interleaves our own
// nonce-tagged metadata APCs with the kitty burst: the metadata must be
// removed and the kitty bytes preserved exactly.
func TestRexAPCStripperKeepsKittyWhileStrippingNonceAPC(t *testing.T) {
	t.Parallel()
	const nonce = 0x1122334455667788
	kitty := kittyGraphicsBurst(16, 16, 4096)
	meta := fmt.Sprintf("\x1b_rex1;%d;{\"type\":\"resize\",\"owner\":\"\"}\x1b\\", nonce)

	var in, want bytes.Buffer
	in.WriteString(meta)
	in.Write(kitty)
	in.WriteString(meta)
	want.Write(kitty) // only the kitty bytes survive

	var copied []byte
	s := newRexAPCStripperWithCallback(nonce, func(p []byte) { copied = append(copied, p...) })
	got := feedInChunks(s, in.Bytes(), 3)
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("interleaved output differs: got %d bytes, want %d", len(got), want.Len())
	}
	if len(copied) == 0 {
		t.Fatalf("nonce APC was not delivered to onAPC")
	}
}

// TestRexAPCStripperOversizedSingleAPC documents the rexAPCMaxBytes ceiling:
// a single APC body over 1 MiB is forwarded verbatim (never mangled) but is no
// longer eligible for nonce stripping.
func TestRexAPCStripperOversizedSingleAPC(t *testing.T) {
	t.Parallel()
	pixels := make([]byte, 1024*1024) // 1 MiB -> base64 ~1.4 MiB, one APC
	apc := kittyGraphicsBurstSingle(pixels, 512, 512)
	if len(apc) <= rexAPCMaxBytes {
		t.Fatalf("test APC is %d bytes, expected > rexAPCMaxBytes(%d)", len(apc), rexAPCMaxBytes)
	}
	s := newRexAPCStripper(0x1122334455667788)
	got := feedInChunks(s, apc, 65536)
	if !bytes.Equal(got, apc) {
		t.Fatalf("oversized APC was mangled: in=%d out=%d", len(apc), len(got))
	}
	t.Logf("oversized single APC (%d bytes > rexAPCMaxBytes=%d) forwarded verbatim; nonce stripping skipped",
		len(apc), rexAPCMaxBytes)
}

// rexBurstRoundTrip runs a full rexStream against a fake rex server that
// performs the /api/data handshake, sends the GHOSTSNP snapshot and then
// streams burst as small binary frames, and returns the bytes the client read.
func rexBurstRoundTrip(t *testing.T, burst []byte) []byte {
	t.Helper()
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Label:     "main",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:1", Label: "shell"},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})

	const nonce = 0x1122334455667788
	const frameBytes = 1500

	fs.SetDataHandler(func(c *websocket.Conn) {
		ctx := context.Background()
		if _, _, err := c.Read(ctx); err != nil { // HELLO
			return
		}
		welcome := make([]byte, 32)
		welcome[0] = 0x81
		for i := 1; i < 17; i++ {
			welcome[i] = byte(i)
		}
		binary.LittleEndian.PutUint64(welcome[24:32], nonce)
		if err := c.Write(ctx, websocket.MessageBinary, welcome); err != nil {
			return
		}
		snap := make([]byte, 20)
		copy(snap[:8], rexSnapshotMagic)
		binary.LittleEndian.PutUint16(snap[8:10], rexSnapshotVersion)
		binary.LittleEndian.PutUint16(snap[10:12], rexSnapshotFinishTag)
		resizeAPC := fmt.Sprintf("\x1b_rex1;%d;{\"type\":\"resize\",\"owner\":\"\"}\x1b\\", nonce)
		if err := c.Write(ctx, websocket.MessageBinary, append(snap, resizeAPC...)); err != nil {
			return
		}
		for i := 0; i < len(burst); i += frameBytes {
			end := i + frameBytes
			if end > len(burst) {
				end = len(burst)
			}
			if err := c.Write(ctx, websocket.MessageBinary, burst[i:end]); err != nil {
				return
			}
		}
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := openRexStream(ctx, fs.SockPath, "session:1", "block:1")
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	defer stream.Close()

	got := readExactly(t, stream, len(burst), 10*time.Second)
	t.Logf("rexStream delivered %d bytes (kitty burst) through %d frames of %d bytes",
		len(burst), (len(burst)+frameBytes-1)/frameBytes, frameBytes)
	return got
}

// TestRexStreamPassesKittyGraphicsBurst drives a full rexStream: a fake rex
// server performs the /api/data handshake, sends the GHOSTSNP snapshot then
// streams the kitty burst as small binary frames; the client must read it back
// byte for byte without blocking.
func TestRexStreamPassesKittyGraphicsBurst(t *testing.T) {
	burst := kittyGraphicsBurst(128, 128, 4096)
	got := rexBurstRoundTrip(t, burst)
	if !bytes.Equal(got, burst) {
		t.Fatalf("rexStream mangled the burst: in=%d out=%d, first diff at %d",
			len(burst), len(got), firstDiff(burst, got))
	}
}

// TestRexStreamKittyBurstMaxLossless sweeps burst sizes to report the largest
// lossless burst. rexLiveBufMaxBytes (4 MiB) caps the client's buffered live
// bytes, so a burst at or above that size can lose early bytes if the reader
// lags; sizes below it must round-trip exactly.
func TestRexStreamKittyBurstMaxLossless(t *testing.T) {
	// Payload sizes (before base64/APC expansion): 256x256 RGBA = 256 KiB,
	// 512x512 = 1 MiB, 1024x1024 = 4 MiB (exactly the liveBuf cap).
	for _, tc := range []struct {
		name string
		w, h int
	}{
		{"256KiB", 256, 256},
		{"1MiB", 512, 512},
		{"4MiB", 1024, 1024},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			burst := kittyGraphicsBurst(tc.w, tc.h, 4096)
			got := rexBurstRoundTrip(t, burst)
			equal := bytes.Equal(got, burst)
			if !equal {
				t.Fatalf("rexStream lossy at %s: in=%d out=%d, first diff at %d",
					tc.name, len(burst), len(got), firstDiff(burst, got))
			}
			t.Logf("%s burst: %d bytes round-tripped, equal=%v (liveBuf cap %d)",
				tc.name, len(burst), equal, rexLiveBufMaxBytes)
		})
	}
}

// TestHCStreamPassesKittyGraphicsBurst drives a full hcStream: a fake herdr
// server pushes the burst in small DATA frames; the client must read it back
// byte for byte without blocking.
func TestHCStreamPassesKittyGraphicsBurst(t *testing.T) {
	srv := startFakeHCServer(t, muxertest.HCTerminal{
		Address: "t1",
		Argv:    []string{"/bin/sh"},
		State:   "live",
		Cols:    100,
		Rows:    30,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := openHCStream(ctx, srv.SockPath, "t1", 60, 20, 8, 16)
	if err != nil {
		t.Fatalf("openHCStream: %v", err)
	}
	defer stream.Close()

	marker := make([]byte, 64)
	n, err := stream.Read(marker)
	if err != nil || string(marker[:n]) != "[unit:t1]" {
		t.Fatalf("first Read = (%q, %v), want [unit:t1]", string(marker[:n]), err)
	}

	burst := kittyGraphicsBurst(128, 128, 4096)
	const frameBytes = 1500
	go func() {
		for i := 0; i < len(burst); i += frameBytes {
			end := i + frameBytes
			if end > len(burst) {
				end = len(burst)
			}
			srv.SendToTerminal("t1", hcFrameData, burst[i:end])
		}
	}()

	got := readExactly(t, stream, len(burst), 10*time.Second)
	if !bytes.Equal(got, burst) {
		t.Fatalf("hcStream mangled the burst: in=%d out=%d, first diff at %d",
			len(burst), len(got), firstDiff(burst, got))
	}
	t.Logf("hcStream delivered %d bytes (kitty burst) verbatim through %d frames of %d bytes",
		len(burst), (len(burst)+frameBytes-1)/frameBytes, frameBytes)
}

// readExactly reads want bytes from r or fails after d, proving no blocking.
func readExactly(t *testing.T, r io.Reader, want int, d time.Duration) []byte {
	t.Helper()
	type result struct {
		got []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		buf := make([]byte, want)
		_, err := io.ReadFull(r, buf)
		ch <- result{buf, err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("read %d bytes: %v", want, res.err)
		}
		return res.got
	case <-time.After(d):
		t.Fatalf("stream blocked: did not deliver %d bytes within %s", want, d)
		return nil
	}
}

func firstDiff(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}
