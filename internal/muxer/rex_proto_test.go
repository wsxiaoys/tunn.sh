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
	"net/http"
	"net/http/httptest"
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

	"tunn.sh/internal/muxer/muxertest"
)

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
	if hello["type"] != "hello" {
		t.Errorf("hello.type = %v, want hello", hello["type"])
	}
	if hello["api_revision"] != float64(37) || hello["api_min_revision"] != float64(0) {
		t.Errorf("hello revisions = (%v, %v), want (0, 37)", hello["api_min_revision"], hello["api_revision"])
	}
	client, _ := hello["client"].(map[string]any)
	if client["name"] != "tunn.sh" || client["kind"] != "other" || client["version"] != "1.2.3" || client["platform"] != runtime.GOOS {
		t.Errorf("hello.client = %+v, want other/tunn.sh/1.2.3/%s", client, runtime.GOOS)
	}

	// Accepted revision band: 0..=37, including client.id extraction.
	for _, rev := range []int{0, 10, 11, 31, 37} {
		msg := []byte(`{"type":"welcome","api_revision":` + strconv.Itoa(rev) + `,"client":{"id":"client:abc"}}`)
		got, err := rexParseControlWelcome(msg)
		if err != nil || got.APIRevision != rev || got.ClientID != "client:abc" {
			t.Errorf("rexParseControlWelcome(rev=%d) = (%+v, %v), want ({%d client:abc}, nil)", rev, got, err, rev)
		}
	}

	// Out-of-band or malformed welcome frames must fail.
	for _, tc := range []struct {
		name string
		raw  string
	}{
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{rexControlSubprotocol},
		})
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()

		// Read HELLO, reply WELCOME rev 11.
		_, raw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var hello rexControlHelloMsg
		if json.Unmarshal(raw, &hello) != nil || hello.Type != "hello" {
			return
		}
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"welcome","api_revision":11}`))

		// Read RPC #1, send an interleaved event BEFORE the response.
		_, raw, err = c.Read(ctx)
		if err != nil {
			return
		}
		var req struct {
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(raw, &req)
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"event","seq":1,"payload":{"noise":true}}`))
		resp, _ := json.Marshal(map[string]any{
			"type":    "response",
			"id":      req.ID,
			"seq":     2,
			"payload": map[string]any{"method_seen": req.Method},
			"error":   nil,
		})
		_ = c.Write(ctx, websocket.MessageText, resp)

		// Read RPC #2, return an error.
		_, raw, err = c.Read(ctx)
		if err != nil {
			return
		}
		_ = json.Unmarshal(raw, &req)
		errResp, _ := json.Marshal(map[string]any{
			"type":    "response",
			"id":      req.ID,
			"payload": nil,
			"error":   map[string]any{"code": "not_found", "message": "gone"},
		})
		_ = c.Write(ctx, websocket.MessageText, errResp)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{rexControlSubprotocol},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	ctrl, err := rexControlHandshake(ctx, conn)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	defer ctrl.Close()
	if ctrl.apiRevision != 11 {
		t.Fatalf("apiRevision = %d, want 11", ctrl.apiRevision)
	}

	raw, err := ctrl.Call(ctx, "session.attach", map[string]any{"session_id": "session:1"})
	if err != nil {
		t.Fatalf("Call 1: %v", err)
	}
	if !strings.Contains(string(raw), `"session.attach"`) {
		t.Errorf("Call 1 payload = %s, want method_seen session.attach", string(raw))
	}

	if _, err := ctrl.Call(ctx, "data.connect", map[string]any{}); err == nil {
		t.Fatal("Call 2 succeeded, want RPC error")
	}
}

// TestRexDataFramesFromCapturedFixtures drives the production data-frame
// parsers over real binary frames captured from the live rex server under
// testdata/rex/ (data_welcome.bin and data_snapshot.bin).
func TestRexDataFramesFromCapturedFixtures(t *testing.T) {
	t.Parallel()
	// 1. Binary HELLO encoding: [0x01] + 16 raw ticket bytes.
	rawTicket := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	b64Ticket := base64.RawURLEncoding.EncodeToString(rawTicket)
	hello, err := rexEncodeDataHello(b64Ticket)
	if err != nil {
		t.Fatalf("rexEncodeDataHello: %v", err)
	}
	if len(hello) != 17 || hello[0] != 0x01 || !bytes.Equal(hello[1:], rawTicket) {
		t.Fatalf("hello = %x, want 01 + ticket", hello)
	}
	if _, err := rexEncodeDataHello("short"); err == nil {
		t.Error("rexEncodeDataHello accepted short ticket")
	}
	if _, err := rexEncodeDataHello("!!!not-base64!!!"); err == nil {
		t.Error("rexEncodeDataHello accepted invalid base64")
	}

	// 2. Binary WELCOME parsing over real captured data_welcome.bin.
	welcomeBytes := readRexFixture(t, "data_welcome.bin")
	nonce, err := rexParseDataWelcome(welcomeBytes)
	if err != nil {
		t.Fatalf("rexParseDataWelcome(captured): %v", err)
	}
	const wantCapturedNonce uint64 = 0x151f94388de486c0
	if nonce != wantCapturedNonce {
		t.Fatalf("captured WELCOME nonce = 0x%016x, want 0x%016x", nonce, wantCapturedNonce)
	}

	// Reject 0x82 frame carries reason byte.
	_, err = rexParseDataWelcome([]byte{0x82, 0x07})
	var rej *rexHandshakeRejectedError
	if !errors.As(err, &rej) || rej.Reason != 0x07 {
		t.Fatalf("0x82 reject err = %v, want rexHandshakeRejectedError(0x07)", err)
	}
	// Zero nonce must fail.
	zeroWelcome := make([]byte, 32)
	zeroWelcome[0] = 0x81
	if _, err := rexParseDataWelcome(zeroWelcome); err == nil {
		t.Error("rexParseDataWelcome accepted zero nonce")
	}
	// Wrong length or magic must fail.
	if _, err := rexParseDataWelcome([]byte{0x81, 0x00}); err == nil {
		t.Error("rexParseDataWelcome accepted short frame")
	}
	badMagic := append([]byte(nil), welcomeBytes...)
	badMagic[0] = 0x80
	if _, err := rexParseDataWelcome(badMagic); err == nil {
		t.Error("rexParseDataWelcome accepted wrong leading byte")
	}

	// 3. GHOSTSNP snapshot boundary & trailing live bytes over real captured data_snapshot.bin.
	snapBytes := readRexFixture(t, "data_snapshot.bin")
	// Feed whole, and also split across small chunks (1, 7, 113 bytes) to prove
	// message boundaries do not align with record boundaries.
	const wantTrailingLen = 117
	liveTail := []byte("LIVE-AFTER-SNAP")
	combined := append(append([]byte(nil), snapBytes...), liveTail...)

	for _, chunkSize := range []int{len(combined), 113, 7, 1} {
		var skipper rexSnapshotSkipper
		var gotTrailing []byte
		var completed bool
		for off := 0; off < len(combined); off += chunkSize {
			end := off + chunkSize
			if end > len(combined) {
				end = len(combined)
			}
			trailing, done, err := skipper.Push(combined[off:end])
			if err != nil {
				t.Fatalf("chunk=%d Push(off=%d): %v", chunkSize, off, err)
			}
			if done {
				completed = true
				gotTrailing = append(gotTrailing, trailing...)
			}
		}
		if !completed || !skipper.Done() {
			t.Fatalf("chunk=%d: snapshot never reached FINISH", chunkSize)
		}
		if len(gotTrailing) != wantTrailingLen+len(liveTail) {
			t.Fatalf("chunk=%d: trailing len = %d, want %d", chunkSize, len(gotTrailing), wantTrailingLen+len(liveTail))
		}
		if !bytes.HasSuffix(gotTrailing, liveTail) {
			t.Fatalf("chunk=%d: trailing did not preserve live tail", chunkSize)
		}
		// Ensure none of the GHOSTSNP header leaked into trailing bytes.
		if bytes.Contains(gotTrailing, []byte(rexSnapshotMagic)) {
			t.Fatalf("chunk=%d: GHOSTSNP magic leaked into trailing bytes", chunkSize)
		}
	}

	// Bad snapshot envelope magic/version must fail.
	var badSkipper rexSnapshotSkipper
	if _, _, err := badSkipper.Push([]byte("NOTGHOST\x01\x00")); err == nil {
		t.Error("skipper accepted bad magic")
	}
	var badVer rexSnapshotSkipper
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
	rexAPC := "\x1b_rex1;1522098169694160576;{\"type\":\"resize\",\"cols\":92,\"rows\":28}\x1b\\"
	kittyAPC := "\x1b_Ga=T,f=32;AAAA\x1b\\"
	otherNonceAPC := "\x1b_rex1;999999;{\"type\":\"resize\"}\x1b\\"

	input := "before" + rexAPC + "mid" + kittyAPC + otherNonceAPC + "\x1b[32mgreen\x1b[0m"
	want := "before" + "mid" + kittyAPC + otherNonceAPC + "\x1b[32mgreen\x1b[0m"

	// Test whole and byte-by-byte to verify split-boundary handling.
	for _, chunk := range []int{len(input), 5, 1} {
		s := newRexAPCStripper(nonce)
		var out bytes.Buffer
		for i := 0; i < len(input); i += chunk {
			end := i + chunk
			if end > len(input) {
				end = len(input)
			}
			out.Write(s.Feed([]byte(input[i:end])))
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
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"/tmp/hermes-runtime/rex/server.sock", "/tmp/hermes-runtime/rex/server.sock"},
		{"unix:///tmp/hermes-runtime/rex/server.sock", "/tmp/hermes-runtime/rex/server.sock"},
		{"unix:///Users/dev/Library/Application%20Support/rex/server.sock", "/Users/dev/Library/Application Support/rex/server.sock"},
		{"unix:/tmp/rex.sock", "/tmp/rex.sock"},
		{"%2Ftmp%2Frex%2Fserver.sock", "/tmp/rex/server.sock"},
	} {
		got, err := parseRexSocketEnv(tc.in)
		if err != nil || got != tc.want {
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
	if runtime.GOOS == "windows" {
		t.Skip("unix-domain sockets and darwin Application Support path are not supported on windows")
	}
	// Keep the temp home short so the Unix socket path fits within macOS's
	// 104-byte sockaddr_un.sun_path limit.
	home, err := os.MkdirTemp("/tmp", "tr-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })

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

	t.Run("darwin discovers Application Support socket", func(t *testing.T) {
		prev := rexGOOS
		rexGOOS = "darwin"
		t.Cleanup(func() { rexGOOS = prev })

		withEnviron(t, []string{"HOME=" + home})
		got, err := rexSocketPath()
		if err != nil || got != sockPath {
			t.Fatalf("rexSocketPath() = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
	})

	t.Run("darwin discovers Application Support socket even when XDG_STATE_HOME is set", func(t *testing.T) {
		prev := rexGOOS
		rexGOOS = "darwin"
		t.Cleanup(func() { rexGOOS = prev })

		withEnviron(t, []string{
			"HOME=" + home,
			"XDG_STATE_HOME=" + filepath.Join(home, "empty-state"),
		})
		got, err := rexSocketPath()
		if err != nil || got != sockPath {
			t.Fatalf("rexSocketPath() = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
	})

	t.Run("linux ignores macOS Application Support path", func(t *testing.T) {
		prev := rexGOOS
		rexGOOS = "linux"
		t.Cleanup(func() { rexGOOS = prev })

		withEnviron(t, []string{"HOME=" + home})
		if got, err := rexSocketPath(); err == nil {
			t.Fatalf("rexSocketPath() = %q, want error on linux", got)
		}
	})
}

// fakeProtoStream is an in-memory ProtoStream for testing session.runProto.
func TestRexStreamWriteUTF8NoAliasing(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		received []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{rexControlSubprotocol},
		})
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()

		_, raw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var hello rexControlHelloMsg
		if json.Unmarshal(raw, &hello) != nil || hello.Type != "hello" {
			return
		}
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"welcome","api_revision":11}`))

		for {
			_, raw, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID      string `json:"id"`
				Method  string `json:"method"`
				Payload struct {
					Args struct {
						Data string `json:"data"`
					} `json:"args"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return
			}
			if req.Method == "com.superlogical.terminal.write" {
				mu.Lock()
				received = append(received, req.Payload.Args.Data)
				mu.Unlock()
			}
			resp, _ := json.Marshal(map[string]any{
				"type":    "response",
				"id":      req.ID,
				"payload": map[string]any{},
				"error":   nil,
			})
			if err := c.Write(ctx, websocket.MessageText, resp); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{rexControlSubprotocol},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	ctrl, err := rexControlHandshake(ctx, conn)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	defer ctrl.Close()

	stream := &rexStream{
		ctrl:      ctrl,
		sessionID: "session:1",
		blockID:   "block:1",
		ctx:       ctx,
	}

	// Write 1: "ABC" followed by the first 2 bytes of '€' (0xe2 0x82 0xac).
	// Leaves s.utf8Buf = [0xe2 0x82] with spare capacity (cap >= 8).
	w1 := []byte{'A', 'B', 'C', 0xe2, 0x82}
	if n, err := stream.Write(w1); err != nil || n != len(w1) {
		t.Fatalf("Write 1 = (%d, %v), want (%d, nil)", n, err, len(w1))
	}

	// Write 2: completes '€' (0xac), sends 'D', and starts a 4-byte rune (0xf0).
	// Fits in cap(s.utf8Buf), so append reuses the backing array; updating
	// s.utf8Buf before copying send would overwrite 0xe2 with 0xf0.
	w2 := []byte{0xac, 'D', 0xf0}
	if n, err := stream.Write(w2); err != nil || n != len(w2) {
		t.Fatalf("Write 2 = (%d, %v), want (%d, nil)", n, err, len(w2))
	}

	// Write 3: completes the 4-byte rune '😀' (0xf0 0x9f 0x98 0x80).
	w3 := []byte{0x9f, 0x98, 0x80}
	if n, err := stream.Write(w3); err != nil || n != len(w3) {
		t.Fatalf("Write 3 = (%d, %v), want (%d, nil)", n, err, len(w3))
	}

	mu.Lock()
	got := append([]string(nil), received...)
	mu.Unlock()
	want := []string{"ABC", "€D", "😀"}
	if len(got) != len(want) {
		t.Fatalf("received %d writes (%q), want %d (%q)", len(got), got, len(want), want)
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
		var stream ProtoStream = &rexStream{}
		noticer, ok := stream.(ProtoNoticer)
		if !ok {
			t.Fatal("*rexStream does not implement ProtoNoticer")
		}
		notice := string(noticer.AttachNotice())
		if notice != RexAttachNotice {
			t.Errorf("AttachNotice() = %q, want %q", notice, RexAttachNotice)
		}
		if !strings.HasPrefix(notice, "\x1b[2m") || !strings.HasSuffix(notice, "\x1b[0m\r\n") {
			t.Errorf("notice should be dim ESC-wrapped and CRLF-terminated: %q", notice)
		}
		if strings.Count(notice, "\n") != 1 {
			t.Errorf("notice should be a single line: %q", notice)
		}
		if strings.Contains(notice, "rex capture") {
			t.Errorf("notice should not instruct users to run `rex capture`: %q", notice)
		}
	})

	t.Run("nil_ctrl_returns_error", func(t *testing.T) {
		var stream ProtoStream = &rexStream{}
		replayer, ok := stream.(ProtoReplayer)
		if !ok {
			t.Fatal("*rexStream does not implement ProtoReplayer")
		}
		got, err := replayer.Replay(context.Background())
		if err == nil {
			t.Fatalf("Replay(nil ctrl) err = nil, want non-nil error")
		}
		if len(got) != 0 {
			t.Errorf("Replay(nil ctrl) bytes = %q, want empty", string(got))
		}
	})

	t.Run("nil_ctrl_canceled_ctx_returns_error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var stream ProtoStream = &rexStream{}
		if _, err := stream.(ProtoReplayer).Replay(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Replay(canceled) err = %v, want context.Canceled", err)
		}
	})

	t.Run("format_rpc_error_returns_error", func(t *testing.T) {
		ctrl := dialFakeRexControl(t, func(string, map[string]any) (any, any) {
			return nil, map[string]any{"code": "unsupported", "message": "format unavailable"}
		})
		rs := &rexStream{ctrl: ctrl, sessionID: "session:1", blockID: "block:1"}
		got, err := rs.Replay(context.Background())
		if err == nil {
			t.Fatalf("Replay(format error) err = nil, want non-nil error")
		}
		if len(got) != 0 {
			t.Errorf("Replay(format error) bytes = %q, want empty", string(got))
		}
	})

	t.Run("format_rpc_canceled_ctx_returns_error", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		ctrl := dialFakeRexControl(t, func(string, map[string]any) (any, any) {
			close(entered)
			<-release
			return nil, map[string]any{"code": "canceled", "message": "aborted"}
		})
		t.Cleanup(func() { close(release) })
		rs := &rexStream{ctrl: ctrl, sessionID: "session:1", blockID: "block:1"}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-entered
			cancel()
		}()
		got, err := rs.Replay(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Replay(canceled during format) err = %v, want context.Canceled", err)
		}
		if len(got) != 0 {
			t.Errorf("Replay(canceled during format) bytes = %q, want empty", string(got))
		}
	})
}

func TestRexLeadingModePrefix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"plain text", ""},
		{"\x1b[0m\x1b[38;5;1mhello", ""},
		{"\x1b[?2004h\r\nhello", "\x1b[?2004h"},
		{"\x1b[?1049h\x1b[?25l\x1b[?2004h\x1b[0mALT", "\x1b[?1049h\x1b[?25l\x1b[?2004h"},
		{"\x1b[4h\x1b[?1hTOP\r\n", "\x1b[4h\x1b[?1h"},
		{"\x1b[?2004", ""}, // truncated sequence is not consumed
	}
	for _, tc := range cases {
		if got := rexLeadingModePrefix(tc.in); got != tc.want {
			t.Errorf("rexLeadingModePrefix(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func dialFakeRexControl(t *testing.T, handler func(method string, payload map[string]any) (any, any)) *rexControl {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{rexControlSubprotocol},
		})
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()

		_, raw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var hello rexControlHelloMsg
		if json.Unmarshal(raw, &hello) != nil || hello.Type != "hello" {
			return
		}
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"welcome","api_revision":11}`))

		for {
			_, raw, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID      string         `json:"id"`
				Method  string         `json:"method"`
				Payload map[string]any `json:"payload"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return
			}
			res, rpcErr := handler(req.Method, req.Payload)
			resp, _ := json.Marshal(map[string]any{
				"type":    "response",
				"id":      req.ID,
				"payload": res,
				"error":   rpcErr,
			})
			if err := c.Write(ctx, websocket.MessageText, resp); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{rexControlSubprotocol},
	})
	if err != nil {
		t.Fatalf("dial fake rex control: %v", err)
	}
	ctrl, err := rexControlHandshake(ctx, conn)
	if err != nil {
		t.Fatalf("handshake fake rex control: %v", err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })
	return ctrl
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
			return map[string]any{
				"content": want,
				"eof":     true,
				"total":   len(want),
			}, nil
		})
		got, err := rexReplayBlock(context.Background(), ctrl, "session:1", "block:1", 4096, 8192)
		if err != nil {
			t.Fatalf("rexReplayBlock: %v", err)
		}
		if string(got) != want {
			t.Fatalf("replay = %q, want %q", string(got), want)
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
				return map[string]any{
					"content": full[:12],
					"id":      7,
					"total":   len(full),
				}, nil
			case "com.superlogical.terminal.blob_read":
				if args["id"] != float64(7) {
					t.Errorf("blob_read id = %v, want 7", args["id"])
				}
				off := int(args["offset"].(float64))
				end := off + 10
				if end > len(full) {
					end = len(full)
				}
				return map[string]any{
					"id":    7,
					"data":  full[off:end],
					"total": len(full),
					"eof":   end == len(full),
				}, nil
			default:
				return nil, map[string]any{"code": "unknown"}
			}
		})
		got, err := rexReplayBlock(context.Background(), ctrl, "session:1", "block:1", 10, 4096)
		if err != nil {
			t.Fatalf("rexReplayBlock: %v", err)
		}
		if string(got) != full {
			t.Fatalf("replay = %q, want %q", string(got), full)
		}
	})

	t.Run("huge_scrollback_tail_preserves_modes", func(t *testing.T) {
		full := "\x1b[?2004h\x1b[?25l" +
			"old-line-1\r\nold-line-2\r\nold-line-3\r\n" +
			"recent-1\r\nrecent-2\x1b[2;9H\x1b[0m"
		const maxBytes = 36
		var blobOffsets []int
		ctrl := dialFakeRexControl(t, func(method string, payload map[string]any) (any, any) {
			args, _ := payload["args"].(map[string]any)
			switch method {
			case "com.superlogical.terminal.format":
				return map[string]any{
					"content": full[:20],
					"id":      9,
					"total":   len(full),
				}, nil
			case "com.superlogical.terminal.blob_read":
				off := int(args["offset"].(float64))
				blobOffsets = append(blobOffsets, off)
				return map[string]any{
					"id":    9,
					"data":  full[off:],
					"total": len(full),
					"eof":   true,
				}, nil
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
		want := "\x1b[?2004h\x1b[?25l\x1b[0mrecent-1\r\nrecent-2\x1b[2;9H\x1b[0m"
		if string(got) != want {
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

func TestRexControlLargeResponseConcurrentAndPing(t *testing.T) {
	t.Parallel()
	largeBody := strings.Repeat("X", 200*1024)
	pingErrCh := make(chan error, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{rexControlSubprotocol},
		})
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()

		_, raw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var hello rexControlHelloMsg
		if json.Unmarshal(raw, &hello) != nil || hello.Type != "hello" {
			return
		}
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"welcome","api_revision":31,"client":{"id":"client:test"}}`))

		// Read two concurrent requests while sending a Ping while idle;
		// coder/websocket requires both sides reading to deliver the Pong.
		go func() {
			pctx, pcancel := context.WithTimeout(ctx, 2*time.Second)
			defer pcancel()
			pingErrCh <- c.Ping(pctx)
		}()

		type reqMsg struct {
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		var reqs [2]reqMsg
		for i := range 2 {
			_, raw, err := c.Read(ctx)
			if err != nil {
				return
			}
			_ = json.Unmarshal(raw, &reqs[i])
		}
		// Reply to second request FIRST (with 200 KiB payload), then first request.
		for i := 1; i >= 0; i-- {
			payload := map[string]any{"method": reqs[i].Method}
			if reqs[i].Method == "large" {
				payload["content"] = largeBody
			}
			resp, _ := json.Marshal(map[string]any{
				"type":    "response",
				"id":      reqs[i].ID,
				"payload": payload,
				"error":   nil,
			})
			if err := c.Write(ctx, websocket.MessageText, resp); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{rexControlSubprotocol},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	ctrl, err := rexControlHandshake(ctx, conn)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	defer ctrl.Close()

	if ctrl.clientID != "client:test" {
		t.Fatalf("clientID = %q, want client:test", ctrl.clientID)
	}
	if err := <-pingErrCh; err != nil {
		t.Fatalf("server Ping while idle failed: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var err1, err2 error
	var raw1, raw2 json.RawMessage
	go func() {
		defer wg.Done()
		raw1, err1 = ctrl.Call(ctx, "small", map[string]any{})
	}()
	go func() {
		defer wg.Done()
		raw2, err2 = ctrl.Call(ctx, "large", map[string]any{})
	}()
	wg.Wait()
	if err1 != nil || !strings.Contains(string(raw1), `"small"`) {
		t.Fatalf("small RPC = (%s, %v)", string(raw1), err1)
	}
	if err2 != nil || len(raw2) < len(largeBody) {
		t.Fatalf("large RPC (200 KiB) = (len=%d, %v), want >= %d bytes", len(raw2), err2, len(largeBody))
	}
}

func rexWelcomeFrame(nonce uint64) []byte {
	welcome := make([]byte, 32)
	welcome[0] = 0x81
	binary.LittleEndian.PutUint64(welcome[24:32], nonce)
	return welcome
}

func rexFinishSnapshot(trailing ...byte) []byte {
	snap := make([]byte, 20, 20+len(trailing))
	copy(snap[:8], rexSnapshotMagic)
	binary.LittleEndian.PutUint16(snap[8:10], rexSnapshotVersion)
	binary.LittleEndian.PutUint16(snap[10:12], rexSnapshotFinishTag)
	return append(snap, trailing...)
}

func setRexAPCDataHandler(t *testing.T, fs *muxertest.FakeRexServer, nonce uint64, initialPayload string) chan<- string {
	t.Helper()
	apcCh := make(chan string, 4)
	fs.SetDataHandler(func(c *websocket.Conn) {
		ctx := context.Background()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		_ = c.Write(ctx, websocket.MessageBinary, rexWelcomeFrame(nonce))
		_ = c.Write(ctx, websocket.MessageBinary, rexFinishSnapshot([]byte(initialPayload)...))
		for msg := range apcCh {
			if err := c.Write(ctx, websocket.MessageBinary, []byte(msg)); err != nil {
				return
			}
		}
	})
	t.Cleanup(func() { close(apcCh) })
	return apcCh
}

// TestRexStreamDynamicOwnership verifies request-mode attach, dynamic owning
// updates from resize APCs, bare focus-out (\x1b[O) not stealing ownership,
// real input taking ownership, Focus/Blur, and Close disowning before detach.
func TestRexStreamDynamicOwnership(t *testing.T) {
	t.Parallel()
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:1", Label: "shell", Owner: "client:desktop"},
		},
	})

	const testNonce uint64 = 1234567890
	initAPC := "\x1b_rex1;1234567890;{\"type\":\"resize\",\"cols\":120,\"rows\":40,\"owner\":\"client:desktop\"}\x1b\\"
	apcCh := setRexAPCDataHandler(t, fs, testNonce, initAPC)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := openRexStream(ctx, fs.SockPath, "session:1", "block:1")
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}

	select {
	case <-stream.initDone:
	case <-time.After(2 * time.Second):
		t.Fatal("initDone did not close after GHOSTSNP FINISH + resize APC")
	}

	// Attached with mode="request" while desktop owns block:1 -> owning must be false.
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
	for _, c := range fs.RecordedCalls() {
		if c.Method == "session.own_block" {
			t.Fatalf("bare focus-out unexpectedly called session.own_block: %+v", c)
		}
	}
	if stream.isOwning() {
		t.Fatal("bare focus-out flipped owning to true")
	}

	// Real user input must take ownership BEFORE writing.
	fs.ClearCalls()
	if _, err := stream.Write([]byte("ls\r")); err != nil {
		t.Fatalf("Write real input: %v", err)
	}
	calls := fs.RecordedCalls()
	ownIdx, writeIdx := -1, -1
	for i, c := range calls {
		if c.Method == "session.own_block" && c.Payload["mode"] == "take" && ownIdx < 0 {
			ownIdx = i
		}
		if c.Method == "com.superlogical.terminal.write" && writeIdx < 0 {
			writeIdx = i
		}
	}
	if ownIdx < 0 || writeIdx < 0 || ownIdx > writeIdx {
		t.Fatalf("expected own_block(take) before write; calls=%v", calls)
	}
	if !stream.isOwning() {
		t.Fatal("owning = false after real input take")
	}

	// In-stream resize APC announcing desktop retook ownership updates owning to false.
	apcCh <- "\x1b_rex1;1234567890;{\"type\":\"resize\",\"cols\":120,\"rows\":40,\"owner\":\"client:desktop\"}\x1b\\"
	eventually(t, 2*time.Second, "resize APC from client:desktop to clear owning", func() bool {
		return !stream.isOwning()
	})

	// Focus() calls own_block(take); Blur() calls disown_block.
	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if !stream.isOwning() {
		t.Fatal("owning = false after Focus()")
	}
	if err := stream.Blur(); err != nil {
		t.Fatalf("Blur: %v", err)
	}
	if stream.isOwning() {
		t.Fatal("owning = true after Blur()")
	}

	// Close() calls disown_block BEFORE session.detach.
	fs.ClearCalls()
	if err := stream.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closeCalls := fs.RecordedCalls()
	disownIdx, detachIdx := -1, -1
	for i, c := range closeCalls {
		if c.Method == "session.disown_block" && disownIdx < 0 {
			disownIdx = i
		}
		if c.Method == "session.detach" && detachIdx < 0 {
			detachIdx = i
		}
	}
	if disownIdx < 0 || detachIdx < 0 || disownIdx > detachIdx {
		t.Fatalf("expected session.disown_block before session.detach on Close; calls=%v", closeCalls)
	}
}

// TestRexStreamResizePixels verifies ResizePixels sends cell_width_px and
// cell_height_px when non-zero, and session forwards pixel cell sizes.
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
	var gotArgs map[string]any
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			gotArgs, _ = c.Payload["args"].(map[string]any)
		}
	}
	if gotArgs["columns"] != float64(100) || gotArgs["rows"] != float64(30) ||
		gotArgs["cell_width_px"] != float64(9) || gotArgs["cell_height_px"] != float64(18) {
		t.Fatalf("resize args = %+v, want 100x30 cell 9x18", gotArgs)
	}

	// Whole-window physical pixels derived to per-cell dims (as the node does
	// from Flutter's RFC 4254 window-change): wire args must carry per-cell
	// dimensions, never the whole-window pixel size.
	const cols, rows uint16 = 80, 24
	const wholeW, wholeH uint16 = 960, 624
	cellW, cellH := wholeW/cols, wholeH/rows
	fs.ClearCalls()
	if err := stream.ResizePixels(cols, rows, cellW, cellH); err != nil {
		t.Fatalf("ResizePixels(derived): %v", err)
	}
	gotArgs = nil
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			gotArgs, _ = c.Payload["args"].(map[string]any)
		}
	}
	if gotArgs["columns"] != float64(cols) || gotArgs["rows"] != float64(rows) ||
		gotArgs["cell_width_px"] != float64(12) || gotArgs["cell_height_px"] != float64(26) {
		t.Fatalf("derived resize args = %+v, want %dx%d cell 12x26", gotArgs, cols, rows)
	}
	if gotArgs["cell_width_px"] == float64(wholeW) || gotArgs["cell_height_px"] == float64(wholeH) {
		t.Fatalf("derived resize args leaked whole-window pixels: %+v", gotArgs)
	}
}

// TestRexStreamResizeOnFocusAndOwnership verifies that passive ResizePixels
// records geometry without disturbing another owner, Focus/Write resize the
// block upon taking ownership, and blurred viewport changes update the
// remembered geometry for the next Focus.
func TestRexStreamResizeOnFocusAndOwnership(t *testing.T) {
	t.Parallel()
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks: []*muxertest.FakeRexBlock{
			{BlockID: "block:1", Label: "shell", Owner: "client:desktop"},
		},
	})

	const testNonce uint64 = 42424242
	initAPC := "\x1b_rex1;42424242;{\"type\":\"resize\",\"cols\":120,\"rows\":40,\"owner\":\"client:desktop\"}\x1b\\"
	apcCh := setRexAPCDataHandler(t, fs, testNonce, initAPC)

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
		t.Fatal("initDone did not close after GHOSTSNP FINISH + resize APC")
	}

	if stream.isOwning() {
		t.Fatal("owning = true while client:desktop owns block:1, want false")
	}

	// 1. Passive ResizePixels while desktop owns the block must NOT send resize.
	fs.ClearCalls()
	if err := stream.ResizePixels(60, 20, 8, 16); err != nil {
		t.Fatalf("passive ResizePixels: %v", err)
	}
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			t.Fatalf("passive ResizePixels unexpectedly called resize while not owning: %+v", c)
		}
	}

	// 2. Focus() calls own_block(take) followed by resize with recorded geometry.
	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	calls := fs.RecordedCalls()
	ownIdx, resizeIdx := -1, -1
	var resizeArgs map[string]any
	for i, c := range calls {
		if c.Method == "session.own_block" && c.Payload["mode"] == "take" && ownIdx < 0 {
			ownIdx = i
		}
		if c.Method == "com.superlogical.terminal.resize" && resizeIdx < 0 {
			resizeIdx = i
			resizeArgs, _ = c.Payload["args"].(map[string]any)
		}
	}
	if ownIdx < 0 || resizeIdx < 0 || ownIdx >= resizeIdx {
		t.Fatalf("Focus() expected own_block(take) before resize; calls=%v", calls)
	}
	if resizeArgs["columns"] != float64(60) || resizeArgs["rows"] != float64(20) ||
		resizeArgs["cell_width_px"] != float64(8) || resizeArgs["cell_height_px"] != float64(16) {
		t.Fatalf("Focus() resize args = %+v, want 60x20 cell 8x16", resizeArgs)
	}

	// 3. Desktop retakes ownership via resize APC -> real input Write() calls
	// own_block(take) -> resize -> write in order.
	apcCh <- "\x1b_rex1;42424242;{\"type\":\"resize\",\"cols\":120,\"rows\":40,\"owner\":\"client:desktop\"}\x1b\\"
	eventually(t, 2*time.Second, "resize APC from client:desktop to clear owning", func() bool {
		return !stream.isOwning()
	})

	fs.ClearCalls()
	if _, err := stream.Write([]byte("ls\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	calls = fs.RecordedCalls()
	ownIdx, resizeIdx = -1, -1
	writeIdx := -1
	resizeArgs = nil
	for i, c := range calls {
		if c.Method == "session.own_block" && c.Payload["mode"] == "take" && ownIdx < 0 {
			ownIdx = i
		}
		if c.Method == "com.superlogical.terminal.resize" && resizeIdx < 0 {
			resizeIdx = i
			resizeArgs, _ = c.Payload["args"].(map[string]any)
		}
		if c.Method == "com.superlogical.terminal.write" && writeIdx < 0 {
			writeIdx = i
		}
	}
	if ownIdx < 0 || resizeIdx < 0 || writeIdx < 0 || !(ownIdx < resizeIdx && resizeIdx < writeIdx) {
		t.Fatalf("Write() expected own_block(take) -> resize -> write; calls=%v", calls)
	}
	if resizeArgs["columns"] != float64(60) || resizeArgs["rows"] != float64(20) ||
		resizeArgs["cell_width_px"] != float64(8) || resizeArgs["cell_height_px"] != float64(16) {
		t.Fatalf("Write() resize args = %+v, want 60x20 cell 8x16", resizeArgs)
	}

	// 4. Viewport resize while blurred updates remembered dims without resizing
	// desktop, and subsequent Focus() resizes to the updated dims.
	if err := stream.Blur(); err != nil {
		t.Fatalf("Blur: %v", err)
	}
	fs.ClearCalls()
	if err := stream.ResizePixels(72, 24, 10, 20); err != nil {
		t.Fatalf("blurred ResizePixels: %v", err)
	}
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			t.Fatalf("blurred ResizePixels unexpectedly called resize: %+v", c)
		}
	}

	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus after blurred resize: %v", err)
	}
	calls = fs.RecordedCalls()
	ownIdx, resizeIdx = -1, -1
	resizeArgs = nil
	for i, c := range calls {
		if c.Method == "session.own_block" && c.Payload["mode"] == "take" && ownIdx < 0 {
			ownIdx = i
		}
		if c.Method == "com.superlogical.terminal.resize" && resizeIdx < 0 {
			resizeIdx = i
			resizeArgs, _ = c.Payload["args"].(map[string]any)
		}
	}
	if ownIdx < 0 || resizeIdx < 0 || ownIdx >= resizeIdx {
		t.Fatalf("Focus() after blur expected own_block(take) before resize; calls=%v", calls)
	}
	if resizeArgs["columns"] != float64(72) || resizeArgs["rows"] != float64(24) ||
		resizeArgs["cell_width_px"] != float64(10) || resizeArgs["cell_height_px"] != float64(20) {
		t.Fatalf("Focus() after blur resize args = %+v, want 72x24 cell 10x20", resizeArgs)
	}

	// 5. Resize(cols, rows) without pixel dims preserves previously recorded
	// cell_width_px and cell_height_px.
	fs.ClearCalls()
	if err := stream.Resize(84, 28); err != nil {
		t.Fatalf("Resize after ResizePixels: %v", err)
	}
	var gotCellArgs map[string]any
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			gotCellArgs, _ = c.Payload["args"].(map[string]any)
		}
	}
	if gotCellArgs["columns"] != float64(84) || gotCellArgs["rows"] != float64(28) ||
		gotCellArgs["cell_width_px"] != float64(10) || gotCellArgs["cell_height_px"] != float64(20) {
		t.Fatalf("Resize() args = %+v, want 84x28 preserving cell 10x20", gotCellArgs)
	}

	// 6. Server auto-promotion via resize APC (desktop disowns/closes -> server
	// emits desktop's 120x40 with owner=mobile -> s.owning becomes true):
	// explicit Focus() must still call own_block(take) + resize to mobile's
	// recorded geometry instead of short-circuiting on s.isOwning().
	if err := stream.Blur(); err != nil {
		t.Fatalf("Blur before auto-promotion: %v", err)
	}
	if err := stream.ResizePixels(60, 20, 8, 16); err != nil {
		t.Fatalf("blurred ResizePixels 60x20: %v", err)
	}
	apcCh <- "\x1b_rex1;42424242;{\"type\":\"resize\",\"cols\":120,\"rows\":40,\"owner\":\"" + stream.clientID + "\"}\x1b\\"
	eventually(t, 2*time.Second, "auto-promotion resize APC to set owning=true", func() bool {
		return stream.isOwning()
	})

	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus after auto-promotion: %v", err)
	}
	calls = fs.RecordedCalls()
	ownIdx, resizeIdx = -1, -1
	resizeArgs = nil
	for i, c := range calls {
		if c.Method == "session.own_block" && c.Payload["mode"] == "take" && ownIdx < 0 {
			ownIdx = i
		}
		if c.Method == "com.superlogical.terminal.resize" && resizeIdx < 0 {
			resizeIdx = i
			resizeArgs, _ = c.Payload["args"].(map[string]any)
		}
	}
	if ownIdx < 0 || resizeIdx < 0 || ownIdx >= resizeIdx {
		t.Fatalf("Focus() after auto-promotion expected own_block(take) before resize; calls=%v", calls)
	}
	if resizeArgs["columns"] != float64(60) || resizeArgs["rows"] != float64(20) ||
		resizeArgs["cell_width_px"] != float64(8) || resizeArgs["cell_height_px"] != float64(16) {
		t.Fatalf("Focus() after auto-promotion resize args = %+v, want 60x20 cell 8x16", resizeArgs)
	}
}

// TestRexStreamReplayDeduplication verifies Replay waits for GHOSTSNP FINISH +
// initial resize APC, discards live bytes buffered before format finishes, and
// preserves live bytes arriving after format finishes.
func TestRexStreamReplayDeduplication(t *testing.T) {
	t.Parallel()
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "shell", FormatVT: "REPLAY_SNAPSHOT\r\n"}},
	})

	const testNonce uint64 = 987654321
	postFormatCh := make(chan struct{})
	fs.SetDataHandler(func(c *websocket.Conn) {
		ctx := context.Background()
		_, _, err := c.Read(ctx)
		if err != nil {
			return
		}
		_ = c.Write(ctx, websocket.MessageBinary, rexWelcomeFrame(testNonce))

		initAPC := "\x1b_rex1;987654321;{\"type\":\"resize\",\"cols\":80,\"rows\":24,\"owner\":null}\x1b\\"
		// Send snapshot + initial resize APC + pre-format duplicate live bytes.
		_ = c.Write(ctx, websocket.MessageBinary, rexFinishSnapshot([]byte(initAPC+"PRE_FORMAT_DUP\r\n")...))

		<-postFormatCh
		_ = c.Write(ctx, websocket.MessageBinary, []byte("POST_FORMAT_LIVE\r\n"))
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

	// Give dataReadLoop a moment to buffer PRE_FORMAT_DUP before Replay runs.
	select {
	case <-stream.initDone:
	case <-time.After(2 * time.Second):
		t.Fatal("initDone did not close after GHOSTSNP FINISH + resize APC")
	}

	replay, err := stream.Replay(ctx)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	wantReplay := syncOutputBegin + "REPLAY_SNAPSHOT\r\n" + syncOutputEnd
	if string(replay) != wantReplay {
		t.Fatalf("Replay = %q, want %q", string(replay), wantReplay)
	}

	// Now release post-format live bytes and verify Read sees ONLY POST_FORMAT_LIVE.
	close(postFormatCh)
	buf := make([]byte, 256)
	n, err := stream.Read(buf)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	got := string(buf[:n])
	if got != "POST_FORMAT_LIVE\r\n" {
		t.Fatalf("Read after Replay = %q, want POST_FORMAT_LIVE\\r\\n (PRE_FORMAT_DUP must be discarded)", got)
	}
}

func TestRexHasVisibleText(t *testing.T) {
	t.Parallel()
	cases := []struct {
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
	}
	for _, tc := range cases {
		if got := rexHasVisibleText([]byte(tc.in)); got != tc.want {
			t.Errorf("%s: rexHasVisibleText(%q) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestRexStreamReplayPreservesLiveBufWhenSnapshotBlank(t *testing.T) {
	t.Parallel()
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks:    []*muxertest.FakeRexBlock{{BlockID: "block:1", Label: "shell", FormatVT: "\x1b[?25h\x1b[0m\x1b[1;1H"}},
	})

	const testNonce uint64 = 123456789
	fs.SetDataHandler(func(c *websocket.Conn) {
		ctx := context.Background()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		_ = c.Write(ctx, websocket.MessageBinary, rexWelcomeFrame(testNonce))
		initAPC := "\x1b_rex1;123456789;{\"type\":\"resize\",\"cols\":80,\"rows\":24,\"owner\":null}\x1b\\"
		_ = c.Write(ctx, websocket.MessageBinary, rexFinishSnapshot([]byte(initAPC+"user@host:~$ ")...))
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
		t.Fatal("initDone did not close after GHOSTSNP FINISH + resize APC")
	}

	// Wait until the initial prompt has landed in liveBuf before Replay runs.
	eventually(t, 2*time.Second, "initial prompt in liveBuf", func() bool {
		stream.bufMu.Lock()
		n := len(stream.liveBuf)
		stream.bufMu.Unlock()
		return n > 0
	})

	if _, err := stream.Replay(ctx); err != nil {
		t.Fatalf("Replay: %v", err)
	}

	buf := make([]byte, 128)
	n, err := stream.Read(buf)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got := string(buf[:n]); got != "user@host:~$ " {
		t.Fatalf("Read after blank Replay = %q, want %q", got, "user@host:~$ ")
	}
}

// TestRexStreamChunkedWrite verifies large UTF-8 + control-byte inputs are
// split into safe JSON-encoded chunks without splitting multi-byte runes.
func TestRexStreamChunkedWrite(t *testing.T) {
	t.Parallel()
	// Build >200 KiB of mixed multi-byte UTF-8 ('€', '😀') and ESC sequences.
	unit := "\x1b[31m€😀"
	large := strings.Repeat(unit, 20000)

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
		if err != nil {
			t.Fatalf("marshal chunk[%d]: %v", i, err)
		}
		if len(enc)-2 > rexWriteMaxEncodedBytes {
			t.Fatalf("chunk[%d] JSON-encoded len = %d, exceeds %d", i, len(enc)-2, rexWriteMaxEncodedBytes)
		}
		reassembled.WriteString(ch)
	}
	if reassembled.String() != large {
		t.Fatal("reassembled chunks did not match original string")
	}
}

// TestRexStreamClose4000AndResume verifies that WebSocket close code 4000
// returns io.EOF immediately without resuming, and an unexpected drop triggers
// the 0x02 binary RESUME handshake with the saved token and bytesReceived.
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
			_, _, err := c.Read(ctx)
			if err != nil {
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

		buf := make([]byte, 64)
		_, err = stream.Read(buf)
		if !errors.Is(err, io.EOF) {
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
		const testNonce uint64 = 777777

		firstPayload := rexFinishSnapshot([]byte("BEFORE_DROP")...)

		var mu sync.Mutex
		var sawResumeFrame []byte
		connNum := 0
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
			welcome := rexWelcomeFrame(testNonce)
			copy(welcome[1:17], wantToken[:])
			_ = c.Write(ctx, websocket.MessageBinary, welcome)

			if num == 1 {
				_ = c.Write(ctx, websocket.MessageBinary, firstPayload)
				// Drop connection abruptly (abnormal closure, not 1000/4000).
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
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(all) != "BEFORE_DROPAFTER_RESUME" {
			t.Fatalf("stream output = %q, want BEFORE_DROPAFTER_RESUME", string(all))
		}
		mu.Lock()
		rf := sawResumeFrame
		mu.Unlock()
		if len(rf) != 25 || rf[0] != 0x02 {
			t.Fatalf("resume frame = %x (len=%d), want 0x02 + 16B token + 8B offset", rf, len(rf))
		}
		if !bytes.Equal(rf[1:17], wantToken[:]) {
			t.Fatalf("resume token = %x, want %x", rf[1:17], wantToken)
		}
		gotOffset := binary.LittleEndian.Uint64(rf[17:25])
		if gotOffset != uint64(len(firstPayload)) {
			t.Fatalf("resume offset = %d, want %d", gotOffset, len(firstPayload))
		}
	})
}

func TestRexStreamKeepSizeReleaseSizeAndCurrentSize(t *testing.T) {
	t.Parallel()
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Blocks: []*muxertest.FakeRexBlock{{
			BlockID: "block:1",
			Label:   "shell",
			Owner:   "client:desktop",
		}},
	})

	const testNonce uint64 = 987654321
	initAPC := "\x1b_rex1;987654321;{\"type\":\"resize\",\"cols\":180,\"rows\":48,\"owner\":\"client:desktop\"}\x1b\\"
	setRexAPCDataHandler(t, fs, testNonce, initAPC+"ready")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := openRexStream(ctx, fs.SockPath, "session:1", "block:1")
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	defer stream.Close()

	sizer, ok := ProtoStream(stream).(ProtoSizer)
	if !ok {
		t.Fatal("rexStream does not implement ProtoSizer")
	}
	eventually(t, 2*time.Second, "CurrentSize to reflect resize APC 180x48", func() bool {
		c, r := sizer.CurrentSize()
		return c == 180 && r == 48
	})

	// Without any Resize call (keep-size mode), Focus and Write must NOT send
	// com.superlogical.terminal.resize.
	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if _, err := stream.Write([]byte("echo hi\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			t.Fatalf("unexpected terminal.resize in keep-size mode: %+v", c)
		}
	}

	// Explicit ResizePixels sends com.superlogical.terminal.resize.
	if err := stream.ResizePixels(80, 24, 9, 18); err != nil {
		t.Fatalf("ResizePixels: %v", err)
	}
	sawResize := false
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			sawResize = true
		}
	}
	if !sawResize {
		t.Fatal("ResizePixels did not send com.superlogical.terminal.resize")
	}

	// ReleaseSize clears recorded client dims and disowns the block; a later
	// Focus must not resize the block back to 80x24.
	releaser, ok := ProtoStream(stream).(ProtoSizeReleaser)
	if !ok {
		t.Fatal("rexStream does not implement ProtoSizeReleaser")
	}
	fs.ClearCalls()
	if err := releaser.ReleaseSize(); err != nil {
		t.Fatalf("ReleaseSize: %v", err)
	}
	sawDisown := false
	for _, c := range fs.RecordedCalls() {
		if c.Method == "session.disown_block" {
			sawDisown = true
		}
	}
	if !sawDisown {
		t.Fatal("ReleaseSize did not call session.disown_block")
	}

	fs.ClearCalls()
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus after ReleaseSize: %v", err)
	}
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			t.Fatalf("Focus after ReleaseSize unexpectedly sent resize: %+v", c)
		}
	}
}
