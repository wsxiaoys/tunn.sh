package muxer

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"tunn.sh/internal/muxer/muxertest"
)

func TestStripSynchronizedOutput(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "plain text",
			in:   "hello world\r\n",
			want: "hello world\r\n",
		},
		{
			name: "standalone begin and end",
			in:   "a\x1b[?2026hb\x1b[?2026lc",
			want: "abc",
		},
		{
			name: "leading zeros in mode number",
			in:   "a\x1b[?02026hb\x1b[?002026lc",
			want: "abc",
		},
		{
			name: "multi-param trailing 2026",
			in:   "x\x1b[?25;2026ly",
			want: "x\x1b[?25ly",
		},
		{
			name: "multi-param leading 2026",
			in:   "x\x1b[?2026;25hy",
			want: "x\x1b[?25hy",
		},
		{
			name: "multi-param middle 2026",
			in:   "x\x1b[?1;2026;25ly",
			want: "x\x1b[?1;25ly",
		},
		{
			name: "multi-param all 2026",
			in:   "x\x1b[?2026;2026ly",
			want: "xy",
		},
		{
			name: "unrelated DEC private modes preserved",
			in:   "\x1b[?1049h\x1b[?25lhello\x1b[?25h\x1b[?1049l",
			want: "\x1b[?1049h\x1b[?25lhello\x1b[?25h\x1b[?1049l",
		},
		{
			name: "non-private CSI 2026 preserved",
			in:   "\x1b[2026h\x1b[2026l",
			want: "\x1b[2026h\x1b[2026l",
		},
		{
			name: "DEC private mode with other final byte preserved",
			in:   "\x1b[?2026$p",
			want: "\x1b[?2026$p",
		},
		{
			name: "adjacent ESC before sync sequence",
			in:   "\x1b\x1b[?2026lhi",
			want: "\x1bhi",
		},
		{
			name: "incomplete trailing escape preserved",
			in:   "hi\x1b[?202",
			want: "hi\x1b[?202",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := string(stripSynchronizedOutput([]byte(tc.in)))
			if got != tc.want {
				t.Fatalf("stripSynchronizedOutput(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSyncOutputStripperSplitAcrossChunks(t *testing.T) {
	t.Parallel()

	input := "pre\x1b[?2026hmid\x1b[?25;2026lpost\x1b[?2026lend"
	want := "premid\x1b[?25lpostend"

	// Feed 1 byte at a time to exercise every possible chunk boundary.
	var s syncOutputStripper
	var out bytes.Buffer
	for i := 0; i < len(input); i++ {
		out.Write(s.Feed([]byte{input[i]}))
	}
	out.Write(s.Flush())

	if out.String() != want {
		t.Fatalf("byte-by-byte Feed+Flush = %q, want %q", out.String(), want)
	}
}

func TestWrapSynchronizedOutput(t *testing.T) {
	t.Parallel()

	if got := wrapSynchronizedOutput(nil); len(got) != 0 {
		t.Fatalf("wrapSynchronizedOutput(nil) = %q, want empty", string(got))
	}
	if got := wrapSynchronizedOutput([]byte{}); len(got) != 0 {
		t.Fatalf("wrapSynchronizedOutput(empty) = %q, want empty", string(got))
	}
	if got := wrapSynchronizedOutput([]byte("\x1b[?2026h\x1b[?2026l")); len(got) != 0 {
		t.Fatalf("wrapSynchronizedOutput(only sync toggles) = %q, want empty", string(got))
	}

	normal := wrapSynchronizedOutput([]byte("hello\r\n"))
	wantNormal := syncOutputBegin + "hello\r\n" + syncOutputEnd
	if string(normal) != wantNormal {
		t.Fatalf("wrapSynchronizedOutput(normal) = %q, want %q", string(normal), wantNormal)
	}

	embedded := wrapSynchronizedOutput([]byte("a\x1b[?2026lb\x1b[?25;2026lc\x1b[?2026hd"))
	wantEmbedded := syncOutputBegin + "ab\x1b[?25lcd" + syncOutputEnd
	if string(embedded) != wantEmbedded {
		t.Fatalf("wrapSynchronizedOutput(embedded) = %q, want %q", string(embedded), wantEmbedded)
	}

	largeBody := strings.Repeat("line of scrollback\r\n", 4000)
	large := wrapSynchronizedOutput([]byte(largeBody))
	if !bytes.HasPrefix(large, []byte(syncOutputBegin)) || !bytes.HasSuffix(large, []byte(syncOutputEnd)) {
		t.Fatalf("large wrapped replay missing outer sync markers")
	}
	if len(large) != len(syncOutputBegin)+len(largeBody)+len(syncOutputEnd) {
		t.Fatalf("large wrapped len = %d, want %d", len(large), len(syncOutputBegin)+len(largeBody)+len(syncOutputEnd))
	}
}

func TestRexStreamReplaySynchronizedOutput(t *testing.T) {
	t.Parallel()

	t.Run("empty replay stays empty", func(t *testing.T) {
		t.Parallel()
		got := runRexReplayTest(t, "")
		if len(got) != 0 {
			t.Fatalf("Replay(empty) = %q, want empty", string(got))
		}
	})

	t.Run("normal replay wrapped", func(t *testing.T) {
		t.Parallel()
		got := runRexReplayTest(t, "hello\r\nworld\r\n")
		want := syncOutputBegin + "hello\r\nworld\r\n" + syncOutputEnd
		if string(got) != want {
			t.Fatalf("Replay(normal) = %q, want %q", string(got), want)
		}
	})

	t.Run("embedded 2026 sequences stripped inside outer sync block", func(t *testing.T) {
		t.Parallel()
		body := "hdr\x1b[?2026htui\x1b[?2026lmid\x1b[?25;2026lfooter"
		got := runRexReplayTest(t, body)
		want := syncOutputBegin + "hdrtuimid\x1b[?25lfooter" + syncOutputEnd
		if string(got) != want {
			t.Fatalf("Replay(embedded) = %q, want %q", string(got), want)
		}
	})

	t.Run("large multi-chunk replay wrapped once", func(t *testing.T) {
		t.Parallel()
		// Exceeds rexReplayChunkBytes (256 KiB) so FakeRexServer serves via
		// format + blob_read multi-chunk path.
		chunk1 := strings.Repeat("A", 200*1024) + "\x1b[?2026l"
		chunk2 := strings.Repeat("B", 200*1024) + "\x1b[?2026h"
		got := runRexReplayTest(t, chunk1+chunk2)
		want := syncOutputBegin + strings.Repeat("A", 200*1024) + strings.Repeat("B", 200*1024) + syncOutputEnd
		if string(got) != want {
			t.Fatalf("Replay(multi-chunk) len=%d, want len=%d", len(got), len(want))
		}
	})
}

func runRexReplayTest(t *testing.T, formatVT string) []byte {
	t.Helper()
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "shell", FormatVT: formatVT}},
	})

	const testNonce uint64 = 12345678
	fs.SetDataHandler(func(c *websocket.Conn) {
		ctx := context.Background()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		_ = c.Write(ctx, websocket.MessageBinary, rexWelcomeFrame(testNonce))
		initAPC := "\x1b_rex1;12345678;{\"type\":\"resize\",\"cols\":80,\"rows\":24,\"owner\":null}\x1b\\"
		_ = c.Write(ctx, websocket.MessageBinary, rexFinishSnapshot([]byte(initAPC)...))
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := openRexStream(ctx, fs.SockPath, "session:1", "block:1")
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	defer stream.Close()

	select {
	case <-stream.initDone:
	case <-time.After(2 * time.Second):
		t.Fatal("initDone did not close")
	}

	replay, err := stream.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	return replay
}
