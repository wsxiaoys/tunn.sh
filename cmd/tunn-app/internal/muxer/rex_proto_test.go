package muxer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
)

func assertRexCallOrder(t *testing.T, calls []muxertest.FakeRexCall, methods ...string) {
	t.Helper()
	pos := -1
	for _, m := range methods {
		found := -1
		for i := pos + 1; i < len(calls); i++ {
			if calls[i].Method == m || (m == "own_take" && calls[i].Method == "session.own_block" && calls[i].Payload["mode"] == "take") {
				found = i
				break
			}
		}
		if found < 0 {
			t.Fatalf("expected call order %v; calls=%v", methods, calls)
		}
		pos = found
	}
}

func assertRexResizeArgs(t *testing.T, calls []muxertest.FakeRexCall, cols, rows, cellW, cellH int) {
	t.Helper()
	var got map[string]any
	for _, c := range calls {
		if c.Method == "com.superlogical.terminal.resize" {
			got, _ = c.Payload["args"].(map[string]any)
		}
	}
	if got["columns"] != float64(cols) || got["rows"] != float64(rows) ||
		got["cell_width_px"] != float64(cellW) || got["cell_height_px"] != float64(cellH) {
		t.Fatalf("resize args = %+v, want %dx%d cell %dx%d", got, cols, rows, cellW, cellH)
	}
}

func assertNoRexMethod(t *testing.T, calls []muxertest.FakeRexCall, method string) {
	t.Helper()
	for _, c := range calls {
		if c.Method == method {
			t.Fatalf("unexpected RPC %s: %+v", method, c)
		}
	}
}

func TestRexControlRevisionNegotiation(t *testing.T) {
	t.Parallel()
	helloBytes, err := rexEncodeControlHello("1.2.3")
	if err != nil {
		t.Fatalf("rexEncodeControlHello: %v", err)
	}
	var hello map[string]any
	if err := json.Unmarshal(helloBytes, &hello); err != nil {
		t.Fatalf("unmarshal hello: %v", err)
	}
	if hello["type"] != "hello" || hello["api_revision"] != float64(37) || hello["api_min_revision"] != float64(0) {
		t.Errorf("hello header = (%v, %v, %v), want (hello, 0, 37)", hello["type"], hello["api_min_revision"], hello["api_revision"])
	}
	client, _ := hello["client"].(map[string]any)
	if client["name"] != "tunn.sh" || client["kind"] != "other" || client["version"] != "1.2.3" || client["platform"] != runtime.GOOS {
		t.Errorf("hello.client = %+v, want other/tunn.sh/1.2.3/%s", client, runtime.GOOS)
	}

	for _, rev := range []int{0, 10, 11, 31, 37} {
		msg := []byte(`{"type":"welcome","api_revision":` + strconv.Itoa(rev) + `,"client":{"id":"client:abc"}}`)
		got, err := rexParseControlWelcome(msg)
		if err != nil || got.APIRevision != rev || got.ClientID != "client:abc" {
			t.Errorf("rexParseControlWelcome(rev=%d) = (%+v, %v), want ({%d client:abc}, nil)", rev, got, err, rev)
		}
	}

	for _, tc := range []struct{ name, raw string }{
		{"below min", `{"type":"welcome","api_revision":-1}`},
		{"above max", `{"type":"welcome","api_revision":38}`},
		{"missing rev", `{"type":"welcome"}`},
		{"rejected type", `{"type":"error","api_revision":31}`},
		{"invalid json", `{not-json`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := rexParseControlWelcome([]byte(tc.raw)); err == nil {
				t.Errorf("rexParseControlWelcome(%s) = %+v, want error", tc.raw, got)
			}
		})
	}
}

func TestRexControlRPCSkipsInterleavedEvents(t *testing.T) {
	t.Parallel()
	ctrl := dialFakeRexControlWS(t, `{"type":"welcome","api_revision":11}`, func(ctx context.Context, c *websocket.Conn) {
		var req struct {
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		_, raw, err := c.Read(ctx)
		if err != nil {
			return
		}
		_ = json.Unmarshal(raw, &req)
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"event","seq":1,"payload":{"noise":true}}`))
		resp, _ := json.Marshal(map[string]any{
			"type": "response", "id": req.ID, "seq": 2,
			"payload": map[string]any{"method_seen": req.Method}, "error": nil,
		})
		_ = c.Write(ctx, websocket.MessageText, resp)

		_, raw, err = c.Read(ctx)
		if err != nil {
			return
		}
		_ = json.Unmarshal(raw, &req)
		errResp, _ := json.Marshal(map[string]any{
			"type": "response", "id": req.ID, "payload": nil,
			"error": map[string]any{"code": "not_found", "message": "gone"},
		})
		_ = c.Write(ctx, websocket.MessageText, errResp)
	})
	if ctrl.apiRevision != 11 {
		t.Fatalf("apiRevision = %d, want 11", ctrl.apiRevision)
	}
	ctx := context.Background()
	raw, err := ctrl.Call(ctx, "session.attach", map[string]any{"session_id": "session:1"})
	if err != nil || !strings.Contains(string(raw), `"session.attach"`) {
		t.Fatalf("Call 1 = (%s, %v), want method_seen session.attach", string(raw), err)
	}
	if _, err := ctrl.Call(ctx, "data.connect", map[string]any{}); err == nil {
		t.Fatal("Call 2 succeeded, want RPC error")
	}
}

func TestRexDataFramesFromCapturedFixtures(t *testing.T) {
	t.Parallel()
	rawTicket := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	hello, err := rexEncodeDataHello(base64.RawURLEncoding.EncodeToString(rawTicket))
	if err != nil || len(hello) != 17 || hello[0] != 0x01 || !bytes.Equal(hello[1:], rawTicket) {
		t.Fatalf("rexEncodeDataHello = (%x, %v), want 01 + ticket", hello, err)
	}
	for _, bad := range []string{"short", "!!!not-base64!!!"} {
		if _, err := rexEncodeDataHello(bad); err == nil {
			t.Errorf("rexEncodeDataHello(%q) succeeded, want error", bad)
		}
	}

	welcomeBytes := readRexFixture(t, "data_welcome.bin")
	_, nonce, err := rexParseDataWelcomeToken(welcomeBytes)
	if err != nil || nonce != 0x151f94388de486c0 {
		t.Fatalf("rexParseDataWelcomeToken(captured) = (0x%016x, %v)", nonce, err)
	}
	var rej *rexHandshakeRejectedError
	if _, _, err := rexParseDataWelcomeToken([]byte{0x82, 0x07}); !errors.As(err, &rej) || rej.Reason != 0x07 {
		t.Fatalf("0x82 reject err = %v, want rexHandshakeRejectedError(0x07)", err)
	}
	zeroWelcome := make([]byte, 32)
	zeroWelcome[0] = 0x81
	badMagic := append([]byte(nil), welcomeBytes...)
	badMagic[0] = 0x80
	for _, frame := range [][]byte{zeroWelcome, {0x81, 0x00}, badMagic} {
		if _, _, err := rexParseDataWelcomeToken(frame); err == nil {
			t.Errorf("rexParseDataWelcomeToken(%x) succeeded, want error", frame[:min(4, len(frame))])
		}
	}

	snapBytes := readRexFixture(t, "data_snapshot.bin")
	const wantTrailingLen = 117
	liveTail := []byte("LIVE-AFTER-SNAP")
	combined := append(append([]byte(nil), snapBytes...), liveTail...)

	for _, chunkSize := range []int{len(combined), 113, 7, 1} {
		var skipper rexSnapshotSkipper
		var gotTrailing []byte
		var completed bool
		for off := 0; off < len(combined); off += chunkSize {
			end := min(off+chunkSize, len(combined))
			trailing, done, err := skipper.Push(combined[off:end])
			if err != nil {
				t.Fatalf("chunk=%d Push(off=%d): %v", chunkSize, off, err)
			}
			if done {
				completed = true
				gotTrailing = append(gotTrailing, trailing...)
			}
		}
		if !completed || !skipper.Done() || len(gotTrailing) != wantTrailingLen+len(liveTail) ||
			!bytes.HasSuffix(gotTrailing, liveTail) || bytes.Contains(gotTrailing, []byte(rexSnapshotMagic)) {
			t.Fatalf("chunk=%d: completed=%v len=%d", chunkSize, completed, len(gotTrailing))
		}
	}

	var badSkipper, badVer rexSnapshotSkipper
	if _, _, err := badSkipper.Push([]byte("NOTGHOST\x01\x00")); err == nil {
		t.Error("skipper accepted bad magic")
	}
	hdr := make([]byte, 10)
	copy(hdr[:8], rexSnapshotMagic)
	binary.LittleEndian.PutUint16(hdr[8:10], 2)
	if _, _, err := badVer.Push(hdr); err == nil {
		t.Error("skipper accepted unsupported version 2")
	}
}

func TestRexAPCStripper(t *testing.T) {
	t.Parallel()
	const nonce uint64 = 1522098169694160576
	rexAPC := rexResizeAPC(nonce, 92, 28, "")
	kittyAPC := "\x1b_Ga=T,f=32;AAAA\x1b\\"
	otherNonceAPC := "\x1b_rex1;999999;{\"type\":\"resize\"}\x1b\\"
	input := "before" + rexAPC + "mid" + kittyAPC + otherNonceAPC + "\x1b[32mgreen\x1b[0m"
	want := "beforemid" + kittyAPC + otherNonceAPC + "\x1b[32mgreen\x1b[0m"

	for _, chunk := range []int{len(input), 5, 1} {
		s := newRexAPCStripperWithCallback(nonce, nil)
		var out bytes.Buffer
		for i := 0; i < len(input); i += chunk {
			out.Write(s.Feed([]byte(input[i:min(i+chunk, len(input))])))
		}
		if out.String() != want {
			t.Errorf("chunk=%d got %q, want %q", chunk, out.String(), want)
		}
	}
}

func TestRexSocketEnvResolution(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix-domain socket paths are not absolute on windows")
	}
	for _, tc := range []struct{ in, want string }{
		{"/tmp/hermes-runtime/rex/server.sock", "/tmp/hermes-runtime/rex/server.sock"},
		{"unix:///tmp/hermes-runtime/rex/server.sock", "/tmp/hermes-runtime/rex/server.sock"},
		{"unix:///Users/dev/Library/Application%20Support/rex/server.sock", "/Users/dev/Library/Application Support/rex/server.sock"},
		{"unix:/tmp/rex.sock", "/tmp/rex.sock"},
		{"%2Ftmp%2Frex%2Fserver.sock", "/tmp/rex/server.sock"},
	} {
		if got, err := parseRexSocketEnv(tc.in); err != nil || got != tc.want {
			t.Errorf("parseRexSocketEnv(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "ssh://host/tmp/rex.sock", "relative/path.sock", "myhost"} {
		if got, err := parseRexSocketEnv(bad); err == nil {
			t.Errorf("parseRexSocketEnv(%q) = %q, want error", bad, got)
		}
	}
}

func TestRexSocketPathDarwinApplicationSupport(t *testing.T) {
	home := shortTempDir(t, "tr-*")
	sockDir := filepath.Join(home, "Library", "Application Support", "rex")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	sockPath := filepath.Join(sockDir, "server.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen(%q): %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	withRexRunUserDir(t, "")

	for _, tc := range []struct {
		name    string
		goos    string
		env     []string
		wantErr bool
	}{
		{"darwin discovers Application Support socket", "darwin", []string{"HOME=" + home}, false},
		{"darwin discovers Application Support with XDG_STATE_HOME", "darwin", []string{"HOME=" + home, "XDG_STATE_HOME=" + filepath.Join(home, "empty-state")}, false},
		{"linux ignores macOS Application Support path", "linux", []string{"HOME=" + home}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := rexGOOS
			rexGOOS = tc.goos
			t.Cleanup(func() { rexGOOS = prev })
			withEnviron(t, tc.env)
			got, err := rexSocketPath()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("rexSocketPath() = %q, want error", got)
				}
			} else if err != nil || got != sockPath {
				t.Fatalf("rexSocketPath() = (%q, %v), want (%q, nil)", got, err, sockPath)
			}
		})
	}
}

func TestRexStreamWriteUTF8NoAliasing(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		received []string
	)
	ctrl := dialFakeRexControl(t, func(method string, payload map[string]any) (any, any) {
		if method == "com.superlogical.terminal.write" {
			args, _ := payload["args"].(map[string]any)
			if data, ok := args["data"].(string); ok {
				mu.Lock()
				received = append(received, data)
				mu.Unlock()
			}
		}
		return map[string]any{}, nil
	})
	stream := &rexStream{ctrl: ctrl, sessionID: "session:1", blockID: "block:1", ctx: context.Background()}

	for i, w := range [][]byte{
		{'A', 'B', 'C', 0xe2, 0x82}, // "ABC" + first 2 bytes of '€'
		{0xac, 'D', 0xf0},           // completes '€', 'D', starts '😀'
		{0x9f, 0x98, 0x80},          // completes '😀'
	} {
		if n, err := stream.Write(w); err != nil || n != len(w) {
			t.Fatalf("Write %d = (%d, %v), want (%d, nil)", i+1, n, err, len(w))
		}
	}

	mu.Lock()
	got := append([]string(nil), received...)
	mu.Unlock()
	want := []string{"ABC", "€D", "😀"}
	if len(got) != len(want) {
		t.Fatalf("received %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("write[%d] = %q (%x), want %q (%x)", i, got[i], []byte(got[i]), want[i], []byte(want[i]))
		}
	}
}

func TestRexStreamReplayFallbackNotice(t *testing.T) {
	t.Parallel()
	t.Run("attach_notice_is_single_plain_dim_line", func(t *testing.T) {
		noticer, ok := ProtoStream(&rexStream{}).(ProtoNoticer)
		if !ok {
			t.Fatal("*rexStream does not implement ProtoNoticer")
		}
		notice := string(noticer.AttachNotice())
		if notice != RexAttachNotice || !strings.HasPrefix(notice, "\x1b[2m") || !strings.HasSuffix(notice, "\x1b[0m\r\n") ||
			strings.Count(notice, "\n") != 1 || strings.Contains(notice, "rex capture") {
			t.Errorf("unexpected notice: %q", notice)
		}
	})

	t.Run("nil_ctrl_returns_error", func(t *testing.T) {
		replayer, ok := ProtoStream(&rexStream{}).(ProtoReplayer)
		if !ok {
			t.Fatal("*rexStream does not implement ProtoReplayer")
		}
		if got, err := replayer.Replay(context.Background()); err == nil || len(got) != 0 {
			t.Fatalf("Replay(nil ctrl) = (%q, %v), want empty + error", string(got), err)
		}
	})

	t.Run("nil_ctrl_canceled_ctx_returns_error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := ProtoStream(&rexStream{}).(ProtoReplayer).Replay(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Replay(canceled) err = %v, want context.Canceled", err)
		}
	})

	t.Run("format_rpc_error_returns_error", func(t *testing.T) {
		ctrl := dialFakeRexControl(t, func(string, map[string]any) (any, any) {
			return nil, map[string]any{"code": "unsupported", "message": "format unavailable"}
		})
		rs := &rexStream{ctrl: ctrl, sessionID: "session:1", blockID: "block:1"}
		if got, err := rs.Replay(context.Background()); err == nil || len(got) != 0 {
			t.Fatalf("Replay(format error) = (%q, %v), want empty + error", string(got), err)
		}
	})

	t.Run("format_rpc_canceled_ctx_returns_error", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		ctrl := dialFakeRexControl(t, func(string, map[string]any) (any, any) {
			close(entered)
			<-release
			return nil, map[string]any{"code": "canceled", "message": "aborted"}
		})
		t.Cleanup(func() { close(release) })
		rs := &rexStream{ctrl: ctrl, sessionID: "session:1", blockID: "block:1"}
		ctx, cancel := context.WithCancel(context.Background())
		go func() { <-entered; cancel() }()
		if got, err := rs.Replay(ctx); !errors.Is(err, context.Canceled) || len(got) != 0 {
			t.Fatalf("Replay(canceled during format) = (%q, %v), want empty + context.Canceled", string(got), err)
		}
	})
}

func TestRexLeadingModePrefix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"plain text", ""},
		{"\x1b[0m\x1b[38;5;1mhello", ""},
		{"\x1b[?2004h\r\nhello", "\x1b[?2004h"},
		{"\x1b[?1049h\x1b[?25l\x1b[?2004h\x1b[0mALT", "\x1b[?1049h\x1b[?25l\x1b[?2004h"},
		{"\x1b[4h\x1b[?1hTOP\r\n", "\x1b[4h\x1b[?1h"},
		{"\x1b[?2004", ""},
	} {
		if got := rexLeadingModePrefix(tc.in); got != tc.want {
			t.Errorf("rexLeadingModePrefix(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRexReplayBlock(t *testing.T) {
	t.Parallel()
	t.Run("single_chunk", func(t *testing.T) {
		want := "\x1b[?2004h\x1b[0mhello\r\n\x1b[2;1H\x1b[0m"
		var seenArgs map[string]any
		ctrl := dialFakeRexControl(t, func(method string, payload map[string]any) (any, any) {
			if method != "com.superlogical.terminal.format" {
				t.Errorf("unexpected method %q", method)
			}
			seenArgs, _ = payload["args"].(map[string]any)
			return map[string]any{"content": want, "eof": true, "total": len(want)}, nil
		})
		got, err := rexReplayBlock(context.Background(), ctrl, "session:1", "block:1", 4096, 8192)
		if err != nil || string(got) != want {
			t.Fatalf("rexReplayBlock = (%q, %v), want (%q, nil)", string(got), err, want)
		}
		if seenArgs["format"] != "vt" || seenArgs["extra_cursor"] != true ||
			seenArgs["extra_modes"] != true || seenArgs["extra_style"] != true ||
			seenArgs["extra_scrolling_region"] != true {
			t.Errorf("unexpected format args: %+v", seenArgs)
		}
	})

	t.Run("multi_chunk_blob_read", func(t *testing.T) {
		full := "\x1b[?2004h\x1b[0mline1\r\nline2\r\nline3\x1b[3;6H\x1b[0m"
		ctrl := dialFakeRexControl(t, func(method string, payload map[string]any) (any, any) {
			args, _ := payload["args"].(map[string]any)
			switch method {
			case "com.superlogical.terminal.format":
				return map[string]any{"content": full[:12], "id": 7, "total": len(full)}, nil
			case "com.superlogical.terminal.blob_read":
				if args["id"] != float64(7) {
					t.Errorf("blob_read id = %v, want 7", args["id"])
				}
				off := int(args["offset"].(float64))
				end := min(off+10, len(full))
				return map[string]any{"id": 7, "data": full[off:end], "total": len(full), "eof": end == len(full)}, nil
			default:
				return nil, map[string]any{"code": "unknown"}
			}
		})
		if got, err := rexReplayBlock(context.Background(), ctrl, "session:1", "block:1", 10, 4096); err != nil || string(got) != full {
			t.Fatalf("rexReplayBlock = (%q, %v), want (%q, nil)", string(got), err, full)
		}
	})

	t.Run("huge_scrollback_tail_preserves_modes", func(t *testing.T) {
		full := "\x1b[?2004h\x1b[?25lold-line-1\r\nold-line-2\r\nold-line-3\r\nrecent-1\r\nrecent-2\x1b[2;9H\x1b[0m"
		const maxBytes = 36
		var blobOffsets []int
		ctrl := dialFakeRexControl(t, func(method string, payload map[string]any) (any, any) {
			args, _ := payload["args"].(map[string]any)
			switch method {
			case "com.superlogical.terminal.format":
				return map[string]any{"content": full[:20], "id": 9, "total": len(full)}, nil
			case "com.superlogical.terminal.blob_read":
				off := int(args["offset"].(float64))
				blobOffsets = append(blobOffsets, off)
				return map[string]any{"id": 9, "data": full[off:], "total": len(full), "eof": true}, nil
			default:
				return nil, map[string]any{"code": "unknown"}
			}
		})
		got, err := rexReplayBlock(context.Background(), ctrl, "session:1", "block:1", 20, maxBytes)
		if err != nil {
			t.Fatalf("rexReplayBlock: %v", err)
		}
		if len(blobOffsets) != 1 || blobOffsets[0] != len(full)-maxBytes {
			t.Fatalf("blob_read offsets = %v, want [%d]", blobOffsets, len(full)-maxBytes)
		}
		if want := "\x1b[?2004h\x1b[?25l\x1b[0mrecent-1\r\nrecent-2\x1b[2;9H\x1b[0m"; string(got) != want {
			t.Fatalf("tail replay = %q, want %q", string(got), want)
		}
	})

	t.Run("rpc_error", func(t *testing.T) {
		ctrl := dialFakeRexControl(t, func(string, map[string]any) (any, any) {
			return nil, map[string]any{"code": "not_implemented"}
		})
		if _, err := rexReplayBlock(context.Background(), ctrl, "session:1", "block:1", 4096, 8192); err == nil {
			t.Fatal("expected error from format RPC")
		}
	})
}

func TestRexCaptureBlockText(t *testing.T) {
	t.Parallel()

	t.Run("single_chunk_over_maxBytes_trims_leading_line", func(t *testing.T) {
		full := "old-prefix-line\nkeep-line-1\nkeep-line-2\n"
		maxBytes := len("line\nkeep-line-1\nkeep-line-2\n")
		ctrl := dialFakeRexControl(t, func(method string, payload map[string]any) (any, any) {
			if method != "com.superlogical.terminal.format" {
				t.Errorf("unexpected method %q", method)
			}
			args, _ := payload["args"].(map[string]any)
			if args["format"] != "text" || args["trim"] != true || args["unwrap"] != true || args["max_bytes"] != float64(maxBytes) {
				t.Errorf("unexpected format args: %+v", args)
			}
			return map[string]any{"content": full, "eof": true, "total": len(full)}, nil
		})
		got, err := rexCaptureBlockText(context.Background(), ctrl, "session:1", "block:1", maxBytes)
		if err != nil {
			t.Fatalf("rexCaptureBlockText: %v", err)
		}
		if want := "keep-line-1\nkeep-line-2\n"; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("multi_chunk_within_budget", func(t *testing.T) {
		full := "line-1\nline-2\nline-3\n"
		ctrl := dialFakeRexControl(t, func(method string, payload map[string]any) (any, any) {
			args, _ := payload["args"].(map[string]any)
			switch method {
			case "com.superlogical.terminal.format":
				return map[string]any{"content": full[:7], "id": 9, "total": len(full)}, nil
			case "com.superlogical.terminal.blob_read":
				off := int(args["offset"].(float64))
				return map[string]any{"id": 9, "data": full[off:], "total": len(full), "eof": true}, nil
			default:
				return nil, map[string]any{"code": "unknown"}
			}
		})
		got, err := rexCaptureBlockText(context.Background(), ctrl, "session:1", "block:1", 4096)
		if err != nil || got != full {
			t.Fatalf("rexCaptureBlockText = (%q, %v), want (%q, nil)", got, err, full)
		}
	})

	t.Run("multi_chunk_unknown_total_trims_overflow", func(t *testing.T) {
		full := "first-line\nsecond-line\nthird-line\n"
		maxBytes := len("ond-line\nthird-line\n")
		ctrl := dialFakeRexControl(t, func(method string, payload map[string]any) (any, any) {
			args, _ := payload["args"].(map[string]any)
			switch method {
			case "com.superlogical.terminal.format":
				return map[string]any{"content": full[:11], "id": 11, "total": 0}, nil
			case "com.superlogical.terminal.blob_read":
				off := int(args["offset"].(float64))
				return map[string]any{"id": 11, "data": full[off:], "eof": true}, nil
			default:
				return nil, map[string]any{"code": "unknown"}
			}
		})
		got, err := rexCaptureBlockText(context.Background(), ctrl, "session:1", "block:1", maxBytes)
		if err != nil {
			t.Fatalf("rexCaptureBlockText: %v", err)
		}
		if want := "third-line\n"; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestRexStreamBoundContext(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}

	t.Run("nil_both", func(t *testing.T) {
		s := &rexStream{}
		got, cancel := s.boundContext(nil)
		defer cancel()
		if got == nil || got.Err() != nil {
			t.Fatalf("boundContext(nil) = (%v, err=%v), want non-nil live ctx", got, got.Err())
		}
	})

	t.Run("nil_caller_returns_stream_ctx", func(t *testing.T) {
		sCtx, sCancel := context.WithCancel(context.Background())
		defer sCancel()
		s := &rexStream{ctx: sCtx}
		got, cancel := s.boundContext(nil)
		defer cancel()
		sCancel()
		if !errors.Is(got.Err(), context.Canceled) {
			t.Fatalf("got.Err() = %v, want context.Canceled", got.Err())
		}
	})

	t.Run("nil_stream_ctx_preserves_caller", func(t *testing.T) {
		wantDeadline := time.Now().Add(time.Minute)
		caller, cCancel := context.WithDeadline(context.WithValue(context.Background(), ctxKey{}, "v"), wantDeadline)
		defer cCancel()
		s := &rexStream{}
		got, cancel := s.boundContext(caller)
		defer cancel()
		dl, ok := got.Deadline()
		if !ok || !dl.Equal(wantDeadline) || got.Value(ctxKey{}) != "v" {
			t.Fatalf("deadline=(%v,%v) val=%v, want (%v,true) and v", dl, ok, got.Value(ctxKey{}), wantDeadline)
		}
	})

	t.Run("preserves_caller_deadline_and_value", func(t *testing.T) {
		sCtx, sCancel := context.WithCancel(context.Background())
		defer sCancel()
		wantDeadline := time.Now().Add(time.Minute)
		caller, cCancel := context.WithDeadline(context.WithValue(context.Background(), ctxKey{}, "caller-val"), wantDeadline)
		defer cCancel()
		s := &rexStream{ctx: sCtx}
		got, cancel := s.boundContext(caller)
		defer cancel()
		dl, ok := got.Deadline()
		if !ok || !dl.Equal(wantDeadline) {
			t.Fatalf("got.Deadline() = (%v, %v), want (%v, true)", dl, ok, wantDeadline)
		}
		if got.Value(ctxKey{}) != "caller-val" {
			t.Fatalf("got.Value = %v, want caller-val", got.Value(ctxKey{}))
		}
		if got.Err() != nil {
			t.Fatalf("unexpected early err: %v", got.Err())
		}
	})

	t.Run("already_canceled_stream_ctx_cancels_synchronously", func(t *testing.T) {
		sCtx, sCancel := context.WithCancel(context.Background())
		sCancel()
		s := &rexStream{ctx: sCtx}
		// Repeat to catch any async AfterFunc race.
		for range 64 {
			got, cancel := s.boundContext(context.Background())
			err := got.Err()
			cancel()
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("boundContext with pre-canceled s.ctx: immediate Err() = %v, want context.Canceled", err)
			}
		}
	})

	t.Run("stream_cancel_propagates", func(t *testing.T) {
		sCtx, sCancel := context.WithCancel(context.Background())
		s := &rexStream{ctx: sCtx}
		got, cancel := s.boundContext(context.Background())
		defer cancel()
		sCancel()
		select {
		case <-got.Done():
		case <-time.After(time.Second):
			t.Fatal("merged ctx did not cancel when s.ctx canceled")
		}
		if !errors.Is(got.Err(), context.Canceled) {
			t.Fatalf("got.Err() = %v, want context.Canceled", got.Err())
		}
	})

	t.Run("caller_deadline_exceeded_preserved", func(t *testing.T) {
		sCtx, sCancel := context.WithCancel(context.Background())
		defer sCancel()
		caller, cCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cCancel()
		s := &rexStream{ctx: sCtx}
		got, cancel := s.boundContext(caller)
		defer cancel()
		select {
		case <-got.Done():
		case <-time.After(time.Second):
			t.Fatal("merged ctx did not expire with caller deadline")
		}
		if !errors.Is(got.Err(), context.DeadlineExceeded) {
			t.Fatalf("got.Err() = %v, want context.DeadlineExceeded", got.Err())
		}
	})
}

func TestRexControlLargeResponseConcurrentAndPing(t *testing.T) {
	t.Parallel()
	largeBody := strings.Repeat("X", 200*1024)
	pingErrCh := make(chan error, 1)

	ctrl := dialFakeRexControlWS(t, `{"type":"welcome","api_revision":31,"client":{"id":"client:test"}}`, func(ctx context.Context, c *websocket.Conn) {
		go func() {
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
			defer pcancel()
			pingErrCh <- c.Ping(pctx)
		}()
		var reqs [2]struct {
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		for i := range 2 {
			_, raw, err := c.Read(ctx)
			if err != nil {
				return
			}
			_ = json.Unmarshal(raw, &reqs[i])
		}
		for i := 1; i >= 0; i-- {
			payload := map[string]any{"method": reqs[i].Method}
			if reqs[i].Method == "large" {
				payload["content"] = largeBody
			}
			resp, _ := json.Marshal(map[string]any{"type": "response", "id": reqs[i].ID, "payload": payload, "error": nil})
			if err := c.Write(ctx, websocket.MessageText, resp); err != nil {
				return
			}
		}
	})

	if ctrl.clientID != "client:test" {
		t.Fatalf("clientID = %q, want client:test", ctrl.clientID)
	}
	if err := <-pingErrCh; err != nil {
		t.Fatalf("server Ping while idle failed: %v", err)
	}

	ctx := context.Background()
	var wg sync.WaitGroup
	var err1, err2 error
	var raw1, raw2 json.RawMessage
	wg.Add(2)
	go func() { defer wg.Done(); raw1, err1 = ctrl.Call(ctx, "small", map[string]any{}) }()
	go func() { defer wg.Done(); raw2, err2 = ctrl.Call(ctx, "large", map[string]any{}) }()
	wg.Wait()
	if err1 != nil || !strings.Contains(string(raw1), `"small"`) {
		t.Fatalf("small RPC = (%s, %v)", string(raw1), err1)
	}
	if err2 != nil || len(raw2) < len(largeBody) {
		t.Fatalf("large RPC (200 KiB) = (len=%d, %v), want >= %d bytes", len(raw2), err2, len(largeBody))
	}
}

func TestRexStreamDynamicOwnership(t *testing.T) {
	t.Parallel()
	const nonce uint64 = 1234567890
	fs, stream, apcCh := openFakeRexStream(t,
		&muxertest.FakeRexBlock{Owner: "client:desktop"},
		nonce, rexResizeAPC(nonce, 120, 40, "client:desktop"))

	if stream.isOwning() {
		t.Fatal("owning = true while client:desktop owns block:1, want false")
	}
	var sawRequest bool
	for _, c := range fs.RecordedCalls() {
		if c.Method == "session.own_block" && c.Payload["mode"] == "request" {
			sawRequest = true
		}
	}
	if !sawRequest {
		t.Fatalf("expected session.own_block(mode=request); calls=%v", fs.RecordedCalls())
	}

	// Bare focus-out (\x1b[O) must NOT steal ownership.
	fs.ClearCalls()
	if _, err := stream.Write([]byte("\x1b[O")); err != nil {
		t.Fatalf("Write focus-out: %v", err)
	}
	assertNoRexMethod(t, fs.RecordedCalls(), "session.own_block")
	if stream.isOwning() {
		t.Fatal("bare focus-out flipped owning to true")
	}

	// Real user input must take ownership BEFORE writing.
	fs.ClearCalls()
	if _, err := stream.Write([]byte("ls\r")); err != nil {
		t.Fatalf("Write real input: %v", err)
	}
	assertRexCallOrder(t, fs.RecordedCalls(), "own_take", "com.superlogical.terminal.write")
	if !stream.isOwning() {
		t.Fatal("owning = false after real input take")
	}

	// In-stream resize APC announcing desktop retook ownership updates owning to false.
	apcCh <- rexResizeAPC(nonce, 120, 40, "client:desktop")
	eventually(t, 2*time.Second, "resize APC from client:desktop to clear owning", func() bool {
		return !stream.isOwning()
	})

	// Focus() calls own_block(take); Blur() calls disown_block.
	fs.ClearCalls()
	if err := stream.Focus(); err != nil || !stream.isOwning() {
		t.Fatalf("Focus = %v owning=%v, want nil/true", err, stream.isOwning())
	}
	if err := stream.Blur(); err != nil || stream.isOwning() {
		t.Fatalf("Blur = %v owning=%v, want nil/false", err, stream.isOwning())
	}

	// Close() calls disown_block BEFORE session.detach.
	fs.ClearCalls()
	if err := stream.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertRexCallOrder(t, fs.RecordedCalls(), "session.disown_block", "session.detach")
}

func TestRexStreamResizePixels(t *testing.T) {
	t.Parallel()
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "shell"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := openRexStream(ctx, fs.SockPath, "session:1", "block:1")
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	defer stream.Close()

	fs.ClearCalls()
	if err := stream.ResizePixels(100, 30, 9, 18); err != nil {
		t.Fatalf("ResizePixels: %v", err)
	}
	assertRexResizeArgs(t, fs.RecordedCalls(), 100, 30, 9, 18)

	// Whole-window physical pixels derived to per-cell dims: wire args must carry per-cell dims.
	const cols, rows, wholeW, wholeH uint16 = 80, 24, 960, 624
	fs.ClearCalls()
	if err := stream.ResizePixels(cols, rows, wholeW/cols, wholeH/rows); err != nil {
		t.Fatalf("ResizePixels(derived): %v", err)
	}
	assertRexResizeArgs(t, fs.RecordedCalls(), 80, 24, 12, 26)
}

func TestRexStreamResizeOnFocusAndOwnership(t *testing.T) {
	t.Parallel()
	const nonce uint64 = 42424242
	fs, stream, apcCh := openFakeRexStream(t,
		&muxertest.FakeRexBlock{Owner: "client:desktop"},
		nonce, rexResizeAPC(nonce, 120, 40, "client:desktop"))

	if stream.isOwning() {
		t.Fatal("owning = true while client:desktop owns block:1, want false")
	}

	// 1. Passive ResizePixels while desktop owns the block must NOT send resize.
	fs.ClearCalls()
	if err := stream.ResizePixels(60, 20, 8, 16); err != nil {
		t.Fatalf("passive ResizePixels: %v", err)
	}
	assertNoRexMethod(t, fs.RecordedCalls(), "com.superlogical.terminal.resize")

	// 2. Focus() calls own_block(take) followed by resize with recorded geometry.
	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	assertRexCallOrder(t, fs.RecordedCalls(), "own_take", "com.superlogical.terminal.resize")
	assertRexResizeArgs(t, fs.RecordedCalls(), 60, 20, 8, 16)

	// 3. Desktop retakes ownership via resize APC -> real input Write() calls own_block(take) -> resize -> write.
	apcCh <- rexResizeAPC(nonce, 120, 40, "client:desktop")
	eventually(t, 2*time.Second, "resize APC from client:desktop to clear owning", func() bool {
		return !stream.isOwning()
	})
	fs.ClearCalls()
	if _, err := stream.Write([]byte("ls\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	assertRexCallOrder(t, fs.RecordedCalls(), "own_take", "com.superlogical.terminal.resize", "com.superlogical.terminal.write")
	assertRexResizeArgs(t, fs.RecordedCalls(), 60, 20, 8, 16)

	// 4. Viewport resize while blurred updates remembered dims without resizing desktop,
	//    and subsequent Focus() resizes to the updated dims.
	if err := stream.Blur(); err != nil {
		t.Fatalf("Blur: %v", err)
	}
	fs.ClearCalls()
	if err := stream.ResizePixels(72, 24, 10, 20); err != nil {
		t.Fatalf("blurred ResizePixels: %v", err)
	}
	assertNoRexMethod(t, fs.RecordedCalls(), "com.superlogical.terminal.resize")

	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus after blurred resize: %v", err)
	}
	assertRexCallOrder(t, fs.RecordedCalls(), "own_take", "com.superlogical.terminal.resize")
	assertRexResizeArgs(t, fs.RecordedCalls(), 72, 24, 10, 20)

	// 5. Resize(cols, rows) without pixel dims preserves previously recorded cell dims.
	fs.ClearCalls()
	if err := stream.Resize(84, 28); err != nil {
		t.Fatalf("Resize after ResizePixels: %v", err)
	}
	assertRexResizeArgs(t, fs.RecordedCalls(), 84, 28, 10, 20)

	// 6. Server auto-promotion via resize APC: explicit Focus() must still call own_block(take) + resize.
	if err := stream.Blur(); err != nil {
		t.Fatalf("Blur before auto-promotion: %v", err)
	}
	if err := stream.ResizePixels(60, 20, 8, 16); err != nil {
		t.Fatalf("blurred ResizePixels 60x20: %v", err)
	}
	apcCh <- rexResizeAPC(nonce, 120, 40, stream.clientID)
	eventually(t, 2*time.Second, "auto-promotion resize APC to set owning=true", func() bool {
		return stream.isOwning()
	})
	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus after auto-promotion: %v", err)
	}
	assertRexCallOrder(t, fs.RecordedCalls(), "own_take", "com.superlogical.terminal.resize")
	assertRexResizeArgs(t, fs.RecordedCalls(), 60, 20, 8, 16)
}

func TestRexStreamReplayDeduplication(t *testing.T) {
	t.Parallel()
	const nonce uint64 = 987654321
	_, stream, apcCh := openFakeRexStream(t,
		&muxertest.FakeRexBlock{FormatVT: "REPLAY_SNAPSHOT\r\n"},
		nonce, rexResizeAPC(nonce, 80, 24, "")+"PRE_FORMAT_DUP\r\n")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	replay, err := stream.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if want := syncOutputBegin + "REPLAY_SNAPSHOT\r\n" + syncOutputEnd; string(replay) != want {
		t.Fatalf("Replay = %q, want %q", string(replay), want)
	}

	apcCh <- "POST_FORMAT_LIVE\r\n"
	buf := make([]byte, 256)
	n, err := stream.Read(buf)
	if err != nil || string(buf[:n]) != "POST_FORMAT_LIVE\r\n" {
		t.Fatalf("Read after Replay = (%q, %v), want POST_FORMAT_LIVE\\r\\n", string(buf[:n]), err)
	}
}

func TestRexHasVisibleText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   string
		want bool
	}{
		{"empty", "", false},
		{"whitespace_only", "   \r\n\t ", false},
		{"csi_and_cursor_only", "\x1b[?25h\x1b[0m\x1b[1;1H\r\n", false},
		{"osc_and_apc_only", "\x1b]0;shell\x07\x1b_GHOSTSNP\x1b\\\x1b(B", false},
		{"prompt_after_csi", "\x1b[0m\x1b[1;1H$ ", true},
		{"plain_text", "hello", true},
		{"c1_csi_and_osc_only", "\xc2\x9b?25h\xc2\x9b0m\xc2\x9d0;title\xc2\x9c\r\n", false},
		{"c1_osc_and_c1_st_only", "\xc2\x9d0;a\x07\xc2\x9d0;b\x1b\\\x1b]0;c\xc2\x9c", false},
		{"c1_csi_before_text", "\xc2\x9b31m$ \xc2\x9b0m", true},
		{"non_c1_0xc2_utf8_visible", "\xc2\x9b0m·", true},
		{"lone_trailing_esc", "\x1b[0m \x1b", false},
		{"double_esc_before_csi", "\x1b\x1b[0m\r\n", false},
		{"malformed_csi_followed_by_text", "\x1b[1\nX", true},
		{"malformed_csi_non_ascii_visible", "\x1b[1·", true},
	} {
		if got := rexHasVisibleText([]byte(tc.in)); got != tc.want {
			t.Errorf("%s: rexHasVisibleText(%q) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestRexStreamReplayPreservesLiveBufWhenSnapshotBlank(t *testing.T) {
	t.Parallel()
	const nonce uint64 = 123456789
	_, stream, _ := openFakeRexStream(t,
		&muxertest.FakeRexBlock{FormatVT: "\x1b[?25h\x1b[0m\x1b[1;1H"},
		nonce, rexResizeAPC(nonce, 80, 24, "")+"user@host:~$ ")

	eventually(t, 2*time.Second, "initial prompt in liveBuf", func() bool {
		stream.bufMu.Lock()
		defer stream.bufMu.Unlock()
		return len(stream.liveBuf) > 0
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := stream.Replay(ctx); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	buf := make([]byte, 128)
	n, err := stream.Read(buf)
	if err != nil || string(buf[:n]) != "user@host:~$ " {
		t.Fatalf("Read after blank Replay = (%q, %v), want %q", string(buf[:n]), err, "user@host:~$ ")
	}
}

func TestRexStreamChunkedWrite(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("\x1b[31m€😀", 20000)
	chunks := rexSplitWriteChunks(large, rexWriteMaxEncodedBytes)
	if len(chunks) < 2 {
		t.Fatalf("expected >= 2 chunks, got %d", len(chunks))
	}
	var reassembled strings.Builder
	for i, ch := range chunks {
		if !utf8.ValidString(ch) {
			t.Fatalf("chunk[%d] broke a UTF-8 rune", i)
		}
		enc, err := json.Marshal(ch)
		if err != nil || len(enc)-2 > rexWriteMaxEncodedBytes {
			t.Fatalf("chunk[%d] marshal err=%v encoded len=%d", i, err, len(enc)-2)
		}
		reassembled.WriteString(ch)
	}
	if reassembled.String() != large {
		t.Fatal("reassembled chunks did not match original string")
	}
}

func TestRexStreamClose4000AndResume(t *testing.T) {
	t.Parallel()
	t.Run("close_4000_returns_eof_without_resume", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:1",
			Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "shell"}},
		})
		var dataConns int
		var mu sync.Mutex
		fs.SetDataHandler(func(c *websocket.Conn) {
			mu.Lock()
			dataConns++
			mu.Unlock()
			ctx := context.Background()
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
			_ = c.Write(ctx, websocket.MessageBinary, rexWelcomeFrame(42))
			_ = c.Close(rexDataCloseBlockClosed, "block closed")
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stream, err := openRexStream(ctx, fs.SockPath, "session:1", "block:1")
		if err != nil {
			t.Fatalf("openRexStream: %v", err)
		}
		defer stream.Close()
		if _, err := stream.Read(make([]byte, 64)); !errors.Is(err, io.EOF) {
			t.Fatalf("Read after 4000 close = %v, want io.EOF", err)
		}
		mu.Lock()
		gotConns := dataConns
		mu.Unlock()
		if gotConns != 1 {
			t.Fatalf("data connections = %d, want 1 (no resume on 4000)", gotConns)
		}
	})

	t.Run("transient_drop_resumes_with_0x02", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.AddSession(&muxertest.FakeRexSession{
			SessionID: "session:1",
			Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "shell"}},
		})
		var wantToken [16]byte
		for i := range wantToken {
			wantToken[i] = byte(0xa0 + i)
		}
		firstPayload := rexFinishSnapshot([]byte("BEFORE_DROP")...)
		var (
			mu             sync.Mutex
			sawResumeFrame []byte
			connNum        int
		)
		fs.SetDataHandler(func(c *websocket.Conn) {
			mu.Lock()
			connNum++
			num := connNum
			mu.Unlock()
			ctx := context.Background()
			_, frame, err := c.Read(ctx)
			if err != nil {
				return
			}
			welcome := rexWelcomeFrame(777777)
			copy(welcome[1:17], wantToken[:])
			_ = c.Write(ctx, websocket.MessageBinary, welcome)
			if num == 1 {
				_ = c.Write(ctx, websocket.MessageBinary, firstPayload)
				_ = c.CloseNow()
				return
			}
			mu.Lock()
			sawResumeFrame = append([]byte(nil), frame...)
			mu.Unlock()
			_ = c.Write(ctx, websocket.MessageBinary, []byte("AFTER_RESUME"))
			_ = c.Close(websocket.StatusNormalClosure, "done")
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stream, err := openRexStream(ctx, fs.SockPath, "session:1", "block:1")
		if err != nil {
			t.Fatalf("openRexStream: %v", err)
		}
		defer stream.Close()
		all, err := io.ReadAll(stream)
		if err != nil || string(all) != "BEFORE_DROPAFTER_RESUME" {
			t.Fatalf("ReadAll = (%q, %v), want BEFORE_DROPAFTER_RESUME", string(all), err)
		}
		mu.Lock()
		rf := sawResumeFrame
		mu.Unlock()
		if len(rf) != 25 || rf[0] != 0x02 || !bytes.Equal(rf[1:17], wantToken[:]) ||
			binary.LittleEndian.Uint64(rf[17:25]) != uint64(len(firstPayload)) {
			t.Fatalf("resume frame = %x (len=%d), want 0x02 + token + offset %d", rf, len(rf), len(firstPayload))
		}
	})
}

func TestRexStreamKeepSizeReleaseSizeAndCurrentSize(t *testing.T) {
	t.Parallel()
	const nonce uint64 = 987654321
	fs, stream, _ := openFakeRexStream(t,
		&muxertest.FakeRexBlock{Owner: "client:desktop"},
		nonce, rexResizeAPC(nonce, 180, 48, "client:desktop")+"ready")

	sizer, ok := ProtoStream(stream).(ProtoSizer)
	if !ok {
		t.Fatal("rexStream does not implement ProtoSizer")
	}
	eventually(t, 2*time.Second, "CurrentSize 180x48", func() bool {
		c, r := sizer.CurrentSize()
		return c == 180 && r == 48
	})

	// Keep-size mode: Focus and Write must NOT send terminal.resize.
	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if _, err := stream.Write([]byte("echo hi\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	assertNoRexMethod(t, fs.RecordedCalls(), "com.superlogical.terminal.resize")

	// Explicit ResizePixels sends com.superlogical.terminal.resize.
	if err := stream.ResizePixels(80, 24, 9, 18); err != nil {
		t.Fatalf("ResizePixels: %v", err)
	}
	assertRexResizeArgs(t, fs.RecordedCalls(), 80, 24, 9, 18)

	// ReleaseSize clears recorded client dims and disowns; a later Focus must not resize.
	releaser, ok := ProtoStream(stream).(ProtoSizeReleaser)
	if !ok {
		t.Fatal("rexStream does not implement ProtoSizeReleaser")
	}
	fs.ClearCalls()
	if err := releaser.ReleaseSize(); err != nil {
		t.Fatalf("ReleaseSize: %v", err)
	}
	if findRexCall(fs, "session.disown_block") == nil {
		t.Fatal("ReleaseSize did not call session.disown_block")
	}
	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus after ReleaseSize: %v", err)
	}
	assertNoRexMethod(t, fs.RecordedCalls(), "com.superlogical.terminal.resize")
}

// ── Synchronized output (DEC Mode 2026) & Rex replay wrapping ────────────────

func TestStripSynchronizedOutput(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, in, want string }{
		{"empty", "", ""},
		{"plain text", "hello world\r\n", "hello world\r\n"},
		{"standalone begin and end", "a\x1b[?2026hb\x1b[?2026lc", "abc"},
		{"leading zeros in mode number", "a\x1b[?02026hb\x1b[?002026lc", "abc"},
		{"multi-param trailing 2026", "x\x1b[?25;2026ly", "x\x1b[?25ly"},
		{"multi-param leading 2026", "x\x1b[?2026;25hy", "x\x1b[?25hy"},
		{"multi-param middle 2026", "x\x1b[?1;2026;25ly", "x\x1b[?1;25ly"},
		{"multi-param all 2026", "x\x1b[?2026;2026ly", "xy"},
		{"unrelated DEC private modes preserved", "\x1b[?1049h\x1b[?25lhello\x1b[?25h\x1b[?1049l", "\x1b[?1049h\x1b[?25lhello\x1b[?25h\x1b[?1049l"},
		{"non-private CSI 2026 preserved", "\x1b[2026h\x1b[2026l", "\x1b[2026h\x1b[2026l"},
		{"DEC private mode with other final byte preserved", "\x1b[?2026$p", "\x1b[?2026$p"},
		{"adjacent ESC before sync sequence", "\x1b\x1b[?2026lhi", "\x1bhi"},
		{"incomplete trailing escape preserved", "hi\x1b[?202", "hi\x1b[?202"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := string(stripSynchronizedOutput([]byte(tc.in))); got != tc.want {
				t.Fatalf("stripSynchronizedOutput(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSyncOutputStripperSplitAcrossChunks(t *testing.T) {
	t.Parallel()
	input := "pre\x1b[?2026hmid\x1b[?25;2026lpost\x1b[?2026lend"
	want := "premid\x1b[?25lpostend"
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
	for _, empty := range [][]byte{nil, {}, []byte("\x1b[?2026h\x1b[?2026l")} {
		if got := wrapSynchronizedOutput(empty); len(got) != 0 {
			t.Fatalf("wrapSynchronizedOutput(%q) = %q, want empty", string(empty), string(got))
		}
	}
	if got := string(wrapSynchronizedOutput([]byte("hello\r\n"))); got != syncOutputBegin+"hello\r\n"+syncOutputEnd {
		t.Fatalf("wrapSynchronizedOutput(normal) = %q", got)
	}
	if got := string(wrapSynchronizedOutput([]byte("a\x1b[?2026lb\x1b[?25;2026lc\x1b[?2026hd"))); got != syncOutputBegin+"ab\x1b[?25lcd"+syncOutputEnd {
		t.Fatalf("wrapSynchronizedOutput(embedded) = %q", got)
	}
	largeBody := strings.Repeat("line of scrollback\r\n", 4000)
	large := wrapSynchronizedOutput([]byte(largeBody))
	if !bytes.HasPrefix(large, []byte(syncOutputBegin)) || !bytes.HasSuffix(large, []byte(syncOutputEnd)) ||
		len(large) != len(syncOutputBegin)+len(largeBody)+len(syncOutputEnd) {
		t.Fatalf("large wrapped replay mismatch: len=%d", len(large))
	}
}

func TestRexStreamReplaySynchronizedOutput(t *testing.T) {
	t.Parallel()
	runReplay := func(t *testing.T, formatVT string) []byte {
		t.Helper()
		const nonce uint64 = 12345678
		_, stream, _ := openFakeRexStream(t,
			&muxertest.FakeRexBlock{FormatVT: formatVT},
			nonce, rexResizeAPC(nonce, 80, 24, ""))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		replay, err := stream.Replay(ctx)
		if err != nil {
			t.Fatalf("Replay: %v", err)
		}
		return replay
	}

	chunk1 := strings.Repeat("A", 200*1024) + "\x1b[?2026l"
	chunk2 := strings.Repeat("B", 200*1024) + "\x1b[?2026h"
	for _, tc := range []struct{ name, body, want string }{
		{"empty replay stays empty", "", ""},
		{"normal replay wrapped", "hello\r\nworld\r\n", syncOutputBegin + "hello\r\nworld\r\n" + syncOutputEnd},
		{"embedded 2026 sequences stripped inside outer sync block", "hdr\x1b[?2026htui\x1b[?2026lmid\x1b[?25;2026lfooter", syncOutputBegin + "hdrtuimid\x1b[?25lfooter" + syncOutputEnd},
		{"large multi-chunk replay wrapped once", chunk1 + chunk2, syncOutputBegin + strings.Repeat("A", 200*1024) + strings.Repeat("B", 200*1024) + syncOutputEnd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := string(runReplay(t, tc.body)); got != tc.want {
				t.Fatalf("Replay len=%d, want len=%d", len(got), len(tc.want))
			}
		})
	}
}

func TestRexAPCStripperState3Bounded(t *testing.T) {
	t.Parallel()
	const nonce uint64 = 42

	t.Run("repeated_esc_in_state3", func(t *testing.T) {
		t.Parallel()
		s := newRexAPCStripperWithCallback(nonce, nil)
		in := make([]byte, 0, 2+rexAPCMaxBytes+128)
		in = append(in, 0x1b, '_')
		in = append(in, bytes.Repeat([]byte{0x1b}, rexAPCMaxBytes+128)...)

		var got []byte
		const chunk = 4096
		for off := 0; off < len(in); off += chunk {
			end := min(off+chunk, len(in))
			got = append(got, s.Feed(in[off:end])...)
			if len(s.buf) > rexAPCMaxBytes {
				t.Fatalf("after off=%d: len(s.buf)=%d > rexAPCMaxBytes (%d)", end, len(s.buf), rexAPCMaxBytes)
			}
		}
		if s.state == 2 || s.state == 3 {
			t.Fatalf("expected overflow flush out of APC state, still in state=%d len(buf)=%d", s.state, len(s.buf))
		}
		// Flush any trailing normal-mode ESC if state==1 by feeding a benign byte.
		got = append(got, s.Feed([]byte{'X'})...)
		want := append(append([]byte(nil), in...), 'X')
		if !bytes.Equal(got, want) {
			t.Fatalf("byte mismatch after state-3 ESC overflow: got len=%d want len=%d", len(got), len(want))
		}
	})

	t.Run("esc_plus_non_backslash_at_limit", func(t *testing.T) {
		t.Parallel()
		s := newRexAPCStripperWithCallback(nonce, nil)
		in := make([]byte, 0, 2+rexAPCMaxBytes+3)
		in = append(in, 0x1b, '_')
		in = append(in, bytes.Repeat([]byte{'a'}, rexAPCMaxBytes)...)
		in = append(in, 0x1b, 'Z')

		got := s.Feed(in)
		if len(s.buf) > rexAPCMaxBytes {
			t.Fatalf("len(s.buf)=%d > rexAPCMaxBytes (%d)", len(s.buf), rexAPCMaxBytes)
		}
		if s.state != 0 {
			t.Fatalf("state=%d, want 0 after overflow flush", s.state)
		}
		if !bytes.Equal(got, in) {
			t.Fatalf("byte mismatch after state-3 non-ST overflow: got len=%d want len=%d", len(got), len(in))
		}
	})
}

func TestRexSplitWriteChunksInvalidUTF8Bounded(t *testing.T) {
	t.Parallel()
	inputs := []string{
		string(bytes.Repeat([]byte{0xff}, 4096)),
		string(bytes.Repeat([]byte{0x80, 0xfe, 0xc0, 0xaf}, 1024)),
		"ok" + string([]byte{0xff, 0xfe}) + "<>&\x00\u2028" + string(bytes.Repeat([]byte{0xed, 0xa0, 0x80}, 100)),
	}
	for _, maxEncoded := range []int{8, 16, 64, 1024, rexWriteMaxEncodedBytes} {
		for idx, in := range inputs {
			chunks := rexSplitWriteChunks(in, maxEncoded)
			var reassembled strings.Builder
			for ci, ch := range chunks {
				if len(ch) == 0 {
					t.Fatalf("input[%d] max=%d chunk[%d] is empty", idx, maxEncoded, ci)
				}
				enc, err := json.Marshal(ch)
				if err != nil {
					t.Fatalf("input[%d] max=%d chunk[%d] json.Marshal: %v", idx, maxEncoded, ci, err)
				}
				if len(enc) > maxEncoded {
					t.Fatalf("input[%d] max=%d chunk[%d] len(json.Marshal)=%d > %d", idx, maxEncoded, ci, len(enc), maxEncoded)
				}
				reassembled.WriteString(ch)
			}
			if reassembled.String() != in {
				t.Fatalf("input[%d] max=%d reassembly mismatch", idx, maxEncoded)
			}
		}
	}
}

func TestSyncOutputStripperMaxPendingBoundaryInvariance(t *testing.T) {
	t.Parallel()
	// 3 bytes ("\x1b[?") + (syncOutputMaxPending-8) zeros + ";2026" (5 bytes) + "h" = 65 bytes.
	in := append([]byte("\x1b[?"), bytes.Repeat([]byte{'0'}, syncOutputMaxPending-8)...)
	in = append(in, []byte(";2026h")...)

	var sOne syncOutputStripper
	want := append(sOne.Feed(in), sOne.Flush()...)

	for _, split := range []int{1, 3, syncOutputMaxPending - 1, syncOutputMaxPending} {
		var s syncOutputStripper
		var got []byte
		for off := 0; off < len(in); off += split {
			end := min(off+split, len(in))
			got = append(got, s.Feed(in[off:end])...)
			if len(s.pending) > syncOutputMaxPending {
				t.Fatalf("split=%d: len(pending)=%d > %d", split, len(s.pending), syncOutputMaxPending)
			}
		}
		got = append(got, s.Flush()...)
		if !bytes.Equal(got, want) {
			t.Fatalf("split=%d chunk mismatch:\n got=%q\nwant=%q", split, got, want)
		}
	}
}
