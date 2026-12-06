package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestRexControlRevisionNegotiation(t *testing.T) {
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
	if hello["api_revision"] != float64(11) || hello["api_min_revision"] != float64(10) {
		t.Errorf("hello revisions = (%v, %v), want (11, 10)", hello["api_min_revision"], hello["api_revision"])
	}
	client, _ := hello["client"].(map[string]any)
	if client["name"] != "tunn.sh" || client["kind"] != "cli" || client["version"] != "1.2.3" || client["platform"] != runtime.GOOS {
		t.Errorf("hello.client = %+v, want cli/tunn.sh/1.2.3/%s", client, runtime.GOOS)
	}

	// Accepted revision band: 10..=11.
	for _, rev := range []int{10, 11} {
		msg := []byte(`{"type":"welcome","api_revision":` + string(rune('0'+rev/10)) + string(rune('0'+rev%10)) + `}`)
		got, err := rexParseControlWelcome(msg)
		if err != nil || got != rev {
			t.Errorf("rexParseControlWelcome(rev=%d) = (%d, %v), want (%d, nil)", rev, got, err, rev)
		}
	}

	// Out-of-band or malformed welcome frames must fail.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"below min", `{"type":"welcome","api_revision":9}`},
		{"above max", `{"type":"welcome","api_revision":12}`},
		{"server status rev 31", `{"type":"welcome","api_revision":31}`},
		{"missing rev", `{"type":"welcome"}`},
		{"rejected type", `{"type":"error","api_revision":11}`},
		{"invalid json", `{not-json`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rev, err := rexParseControlWelcome([]byte(tc.raw)); err == nil {
				t.Errorf("rexParseControlWelcome(%s) = %d, want error", tc.raw, rev)
			}
		})
	}
}

func TestRexControlRPCSkipsInterleavedEvents(t *testing.T) {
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
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"/tmp/hermes-runtime/rex/server.sock", "/tmp/hermes-runtime/rex/server.sock"},
		{"unix:///tmp/hermes-runtime/rex/server.sock", "/tmp/hermes-runtime/rex/server.sock"},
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

// fakeProtoStream is an in-memory protoStream for testing session.runProto.
type fakeProtoStream struct {
	id     string
	pr     *io.PipeReader
	pw     *io.PipeWriter
	mu     sync.Mutex
	writes []string
	sizes  [][2]uint16
	closed bool
}

func newFakeProtoStream(id string) *fakeProtoStream {
	pr, pw := io.Pipe()
	return &fakeProtoStream{id: id, pr: pr, pw: pw}
}

func (f *fakeProtoStream) Read(p []byte) (int, error) { return f.pr.Read(p) }

func (f *fakeProtoStream) Write(p []byte) (int, error) {
	f.mu.Lock()
	f.writes = append(f.writes, string(p))
	f.mu.Unlock()
	// Echo back with unit prefix so tests can verify which stream received input.
	_, err := f.pw.Write([]byte("[" + f.id + "]" + string(p)))
	return len(p), err
}

func (f *fakeProtoStream) Resize(cols, rows uint16) error {
	f.mu.Lock()
	f.sizes = append(f.sizes, [2]uint16{cols, rows})
	f.mu.Unlock()
	return nil
}

func (f *fakeProtoStream) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	_ = f.pw.Close()
	return f.pr.Close()
}

type fakeProtoSource struct {
	mu      sync.Mutex
	opened  []string
	streams map[string]*fakeProtoStream
}

func (s *fakeProtoSource) source(_ context.Context, _ muxQuery, id string) (protoStream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" {
		id = "block:1"
	}
	s.opened = append(s.opened, id)
	st := newFakeProtoStream(id)
	if s.streams == nil {
		s.streams = map[string]*fakeProtoStream{}
	}
	s.streams[id] = st
	return st, nil
}

func TestSessionProtoSourcePumpResizeAndRetarget(t *testing.T) {
	src := &fakeProtoSource{}
	// Swap rexMuxer temporarily? Better: drive session.runProto directly over a
	// real SSH channel so we test the exact pump, resize, retarget, and hangup
	// machinery without touching global muxers.
	srv := newInnerServer(hostKey(t), "rex attach")

	sess := &session{
		srv:  srv,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 90, Rows: 30},
		done: make(chan struct{}),
	}
	if ps := sess.protoSource(); ps == nil {
		t.Fatal("session.protoSource() with --shell 'rex attach' = nil, want rexMuxer")
	}

	// Verify runProto pumps I/O, forwards initial + subsequent resizes, and
	// retargets cleanly when tabAction("select") updates the picked unit.
	ch := newFakeSSHChannel()
	sess.ch = ch
	go sess.runProto(src)

	// Send input to block:1 and verify echoed output.
	ch.feedInput("hello")
	waitOutput(t, ch, "[block:1]hello")

	// Verify initial resize (90x30) and a follow-up resize (120x40).
	sess.resize(120, 40)
	src.mu.Lock()
	st1 := src.streams["block:1"]
	src.mu.Unlock()
	st1.mu.Lock()
	sizes := append([][2]uint16(nil), st1.sizes...)
	st1.mu.Unlock()
	if len(sizes) < 2 || sizes[0] != [2]uint16{90, 30} || sizes[1] != [2]uint16{120, 40} {
		t.Fatalf("block:1 sizes = %v, want [{90 30} {120 40}]", sizes)
	}

	// Retarget to block:2 via tabAction("select").
	if err := sess.tabAction("select", "block:2", "", ""); err != nil {
		t.Fatalf("tabAction select: %v", err)
	}
	// Wait briefly for runProto to open block:2.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		src.mu.Lock()
		_, ok := src.streams["block:2"]
		src.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	ch.feedInput("world")
	waitOutput(t, ch, "[block:2]world")

	// Hang up and verify stream closes and session finishes cleanly.
	sess.hangup()
	select {
	case <-sess.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after hangup")
	}
	st1.mu.Lock()
	st1Closed := st1.closed
	st1.mu.Unlock()
	if !st1Closed {
		t.Error("block:1 stream was not closed on retarget")
	}
	src.mu.Lock()
	st2 := src.streams["block:2"]
	src.mu.Unlock()
	st2.mu.Lock()
	st2Closed := st2.closed
	st2.mu.Unlock()
	if !st2Closed {
		t.Error("block:2 stream was not closed on hangup")
	}
}

// fakeSSHChannel is a minimal ssh.Channel backed by pipes for unit testing
// session.runProto.
type fakeSSHChannel struct {
	inR, inW *io.PipeReader
	inWriter *io.PipeWriter

	mu  sync.Mutex
	out bytes.Buffer
}

func newFakeSSHChannel() *fakeSSHChannel {
	r, w := io.Pipe()
	return &fakeSSHChannel{inR: r, inWriter: w}
}

func (c *fakeSSHChannel) feedInput(s string) {
	_, _ = c.inWriter.Write([]byte(s))
}

func (c *fakeSSHChannel) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *fakeSSHChannel) Read(p []byte) (int, error) { return c.inR.Read(p) }
func (c *fakeSSHChannel) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.Write(p)
}
func (c *fakeSSHChannel) Close() error {
	_ = c.inWriter.Close()
	return c.inR.Close()
}
func (c *fakeSSHChannel) CloseWrite() error { return nil }
func (c *fakeSSHChannel) SendRequest(string, bool, []byte) (bool, error) {
	return true, nil
}
func (c *fakeSSHChannel) Stderr() io.ReadWriter {
	return struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(nil), io.Discard}
}

func waitOutput(t *testing.T, ch *fakeSSHChannel, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(ch.output(), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q; got %q", want, ch.output())
}

// TestRexStreamWriteUTF8NoAliasing regresses a slice-aliasing bug in
// rexStream.Write where mutating s.utf8Buf overwrote the leading bytes of send
// before string(send) was materialised.
func TestRexStreamWriteUTF8NoAliasing(t *testing.T) {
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

// blockingProtoSource blocks its first source() call on a gate so a test can
// trigger tabAction("select") while runProto is inside src.source(...).
type blockingProtoSource struct {
	fakeProtoSource
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingProtoSource) source(ctx context.Context, q muxQuery, id string) (protoStream, error) {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	return b.fakeProtoSource.source(ctx, q, id)
}

// TestSessionRunProtoRetargetDuringSource regresses the race where
// tabAction("select") queues a retarget while runProto is blocked in
// src.source(...) and s.proto is still nil.
func TestSessionRunProtoRetargetDuringSource(t *testing.T) {
	src := &blockingProtoSource{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	srv := newInnerServer(hostKey(t), "rex attach")
	ch := newFakeSSHChannel()
	sess := &session{
		srv:  srv,
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 90, Rows: 30},
		done: make(chan struct{}),
	}

	go sess.runProto(src)

	// Wait until runProto is inside the first src.source(...) call (s.proto == nil).
	select {
	case <-src.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runProto to enter src.source")
	}

	// Queue a retarget to block:2 while s.proto is nil, then let source() return.
	if err := sess.tabAction("select", "block:2", "", ""); err != nil {
		t.Fatalf("tabAction select: %v", err)
	}
	close(src.release)

	// Wait for runProto to discard the stale block:1 stream and open block:2.
	deadline := time.Now().Add(2 * time.Second)
	var st1, st2 *fakeProtoStream
	for time.Now().Before(deadline) {
		src.mu.Lock()
		st1 = src.streams["block:1"]
		st2 = src.streams["block:2"]
		src.mu.Unlock()
		if st2 != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st2 == nil {
		sess.hangup()
		t.Fatal("runProto did not retarget to block:2 after select landed during src.source")
	}

	ch.feedInput("ping")
	waitOutput(t, ch, "[block:2]ping")

	sess.hangup()
	select {
	case <-sess.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after hangup")
	}

	if st1 != nil {
		st1.mu.Lock()
		st1Closed := st1.closed
		st1.mu.Unlock()
		if !st1Closed {
			t.Error("stale block:1 stream was not closed when discarded for retarget")
		}
	}
}

// TestSessionRunProtoConcurrentSelectNoDrop regresses the race where the
// post-io.Copy drain of switchCh read s.protoSwitch outside s.mu. A rapid
// double tabAction("select") leaves the channel momentarily empty between
// tabAction's <-s.protoSwitch and its s.protoSwitch <- next (both under s.mu);
// an unlocked drain could observe that gap, take default:, and call finish,
// dropping the whole live session. The drain must be done under s.mu.
func TestSessionRunProtoConcurrentSelectNoDrop(t *testing.T) {
	prev := runtime.GOMAXPROCS(16)
	defer runtime.GOMAXPROCS(prev)

	src := &fakeProtoSource{}
	srv := newInnerServer(hostKey(t), "rex attach")
	ch := newFakeSSHChannel()
	sess := &session{
		srv:  srv,
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 90, Rows: 30},
		done: make(chan struct{}),
	}
	go sess.runProto(src)

	waitStream := func(id string) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			src.mu.Lock()
			_, ok := src.streams[id]
			src.mu.Unlock()
			if ok {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for stream %s", id)
	}
	waitStream("block:1")

	units := []string{"block:2", "block:3", "block:4"}
	for i := 0; i < 20000; i++ {
		a := units[i%len(units)]
		b := units[(i+1)%len(units)]
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = sess.tabAction("select", a, "", "") }()
		go func() { defer wg.Done(); _ = sess.tabAction("select", b, "", "") }()
		wg.Wait()
		select {
		case <-sess.done:
			t.Fatalf("runProto dropped the session at iteration %d (concurrent select %s/%s)", i, a, b)
		default:
		}
	}

	sess.hangup()
	select {
	case <-sess.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after hangup")
	}
}

func TestRexCaptureOutputDir(t *testing.T) {
	fixturesDir, err := filepath.Abs(filepath.Join("testdata", "rex"))
	if err != nil {
		t.Fatalf("abs fixtures dir: %v", err)
	}

	t.Run("unset uses temp dir outside committed fixtures", func(t *testing.T) {
		t.Setenv("TUNN_REX_CAPTURE_DIR", "")
		got := rexCaptureOutputDir(t)
		absGot, err := filepath.Abs(got)
		if err != nil {
			t.Fatalf("abs got: %v", err)
		}
		if absGot == fixturesDir {
			t.Fatalf("rexCaptureOutputDir() = %q, must not be committed fixtures dir", absGot)
		}
		rel, err := filepath.Rel(fixturesDir, absGot)
		if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
			t.Fatalf("rexCaptureOutputDir() = %q, must not be under committed fixtures dir %q", absGot, fixturesDir)
		}
	})

	t.Run("honours TUNN_REX_CAPTURE_DIR when set", func(t *testing.T) {
		want := filepath.Join(t.TempDir(), "custom-capture")
		t.Setenv("TUNN_REX_CAPTURE_DIR", want)
		if got := rexCaptureOutputDir(t); got != want {
			t.Fatalf("rexCaptureOutputDir() = %q, want %q", got, want)
		}
	})

	t.Run("rejects committed fixtures dir and subdirs", func(t *testing.T) {
		for _, bad := range []string{
			filepath.Join("testdata", "rex"),
			filepath.Join("testdata", "rex", "nested"),
			fixturesDir,
			filepath.Join(fixturesDir, "nested"),
		} {
			if dir, err := resolveRexCaptureDir(bad, t.TempDir); err == nil {
				t.Errorf("resolveRexCaptureDir(%q) = %q, want error", bad, dir)
			}
		}
	})
}

func TestRexCaptureDoesNotClobberCommittedFixtures(t *testing.T) {
	fixturesDir := filepath.Join("testdata", "rex")
	hashFixtures := func() map[string][sha256.Size]byte {
		t.Helper()
		entries, err := os.ReadDir(fixturesDir)
		if err != nil {
			t.Fatalf("ReadDir(%q): %v", fixturesDir, err)
		}
		hashes := make(map[string][sha256.Size]byte, len(entries))
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			data, err := os.ReadFile(filepath.Join(fixturesDir, e.Name()))
			if err != nil {
				t.Fatalf("ReadFile(%q): %v", e.Name(), err)
			}
			hashes[e.Name()] = sha256.Sum256(data)
		}
		if len(hashes) == 0 {
			t.Fatalf("no fixtures found in %q", fixturesDir)
		}
		return hashes
	}

	before := hashFixtures()

	// Resolve capture output dir with TUNN_REX_CAPTURE_DIR unset and write
	// synthetic capture payloads through the production capture-write helper.
	t.Setenv("TUNN_REX_CAPTURE_DIR", "")
	outDir := rexCaptureOutputDir(t)
	if err := writeRexCaptureFixtures(outDir, []byte("synthetic-welcome"), []byte("synthetic-snapshot")); err != nil {
		t.Fatalf("writeRexCaptureFixtures: %v", err)
	}

	// Verify the synthetic capture files landed in outDir.
	if got, err := os.ReadFile(filepath.Join(outDir, "data_welcome.bin")); err != nil || string(got) != "synthetic-welcome" {
		t.Fatalf("captured data_welcome.bin = (%q, %v), want synthetic-welcome", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(outDir, "data_snapshot.bin")); err != nil || string(got) != "synthetic-snapshot" {
		t.Fatalf("captured data_snapshot.bin = (%q, %v), want synthetic-snapshot", got, err)
	}

	// Committed fixtures must be byte-identical to before.
	after := hashFixtures()
	if len(after) != len(before) {
		t.Fatalf("fixture file count changed: before=%d after=%d", len(before), len(after))
	}
	for name, wantSum := range before {
		gotSum, ok := after[name]
		if !ok {
			t.Fatalf("committed fixture %q disappeared", name)
		}
		if gotSum != wantSum {
			t.Fatalf("committed fixture %q was modified: before=%x after=%x", name, wantSum, gotSum)
		}
	}
}

func TestRexStreamAttachNotice(t *testing.T) {
	var stream protoStream = &rexStream{}
	noticer, ok := stream.(protoNoticer)
	if !ok {
		t.Fatal("*rexStream does not implement protoNoticer")
	}
	notice := string(noticer.AttachNotice())
	if notice == "" {
		t.Fatal("rexStream.AttachNotice() returned empty string")
	}
	if notice != rexAttachNotice {
		t.Errorf("rexStream.AttachNotice() = %q, want %q", notice, rexAttachNotice)
	}
	if !strings.HasPrefix(notice, "\x1b[2m") || !strings.HasSuffix(notice, "\x1b[0m\r\n") {
		t.Errorf("notice should be dim ESC-wrapped and CRLF-terminated: %q", notice)
	}
	if !strings.Contains(notice, "rex capture") {
		t.Errorf("notice should mention `rex capture`: %q", notice)
	}
}

type noticingProtoStream struct {
	*fakeProtoStream
	notice []byte
}

func (n *noticingProtoStream) AttachNotice() []byte { return n.notice }

type noticingProtoSource struct {
	fakeProtoSource
	notice []byte
}

func (s *noticingProtoSource) source(ctx context.Context, q muxQuery, id string) (protoStream, error) {
	st, err := s.fakeProtoSource.source(ctx, q, id)
	if err != nil {
		return nil, err
	}
	return &noticingProtoStream{
		fakeProtoStream: st.(*fakeProtoStream),
		notice:          s.notice,
	}, nil
}

func TestSessionRunProtoEmitsAttachNoticeFirst(t *testing.T) {
	src := &noticingProtoSource{notice: []byte(rexAttachNotice)}
	srv := newInnerServer(hostKey(t), "rex attach")
	ch := newFakeSSHChannel()
	sess := &session{
		srv:  srv,
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 90, Rows: 30},
		done: make(chan struct{}),
	}

	go sess.runProto(src)

	// Wait for the notice to arrive before sending any input.
	waitOutput(t, ch, rexAttachNotice)

	// Send input and verify live/echoed output arrives strictly after the notice.
	ch.feedInput("hello")
	waitOutput(t, ch, "[block:1]hello")

	got := ch.output()
	if !strings.HasPrefix(got, rexAttachNotice) {
		t.Fatalf("attach output did not start with notice:\ngot:  %q\nwant prefix: %q", got, rexAttachNotice)
	}
	noticeIdx := strings.Index(got, rexAttachNotice)
	echoIdx := strings.Index(got, "[block:1]hello")
	if noticeIdx != 0 || echoIdx < len(rexAttachNotice) {
		t.Fatalf("expected notice at 0 before echoed output; noticeIdx=%d echoIdx=%d got=%q", noticeIdx, echoIdx, got)
	}

	sess.hangup()
	select {
	case <-sess.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after hangup")
	}
}

type ctxBlockingProtoSource struct {
	entered   chan struct{}
	ctxErr    chan error
	callCount int
	mu        sync.Mutex
}

func (s *ctxBlockingProtoSource) source(ctx context.Context, _ muxQuery, _ string) (protoStream, error) {
	s.mu.Lock()
	s.callCount++
	s.mu.Unlock()
	select {
	case <-s.entered:
	default:
		close(s.entered)
	}
	<-ctx.Done()
	s.ctxErr <- ctx.Err()
	return nil, ctx.Err()
}

// TestRunProtoHangupCancelsSourceContext verifies that caller hangup cancels
// the context passed to src.source(...) so an in-flight Rex WebSocket dial or
// handshake aborts immediately instead of blocking forever.
func TestRunProtoHangupCancelsSourceContext(t *testing.T) {
	t.Run("during_source", func(t *testing.T) {
		src := &ctxBlockingProtoSource{
			entered: make(chan struct{}),
			ctxErr:  make(chan error, 1),
		}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:  srv,
			ch:   ch,
			pty:  &ptyRequest{Term: "xterm-256color", Cols: 90, Rows: 30},
			done: make(chan struct{}),
		}

		go sess.runProto(src)

		select {
		case <-src.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for runProto to enter src.source")
		}

		sess.hangup()

		select {
		case err := <-src.ctxErr:
			if err != context.Canceled {
				t.Fatalf("src.source ctx.Err() = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("hangup did not cancel src.source context")
		}

		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after hangup cancelled src.source")
		}
	})

	t.Run("before_runProto", func(t *testing.T) {
		src := &ctxBlockingProtoSource{
			entered: make(chan struct{}),
			ctxErr:  make(chan error, 1),
		}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:  srv,
			ch:   ch,
			pty:  &ptyRequest{Term: "xterm-256color", Cols: 90, Rows: 30},
			done: make(chan struct{}),
		}

		sess.hangup()
		go sess.runProto(src)

		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish when hung up before runProto")
		}

		src.mu.Lock()
		calls := src.callCount
		src.mu.Unlock()
		if calls != 0 {
			t.Fatalf("src.source called %d times after pre-hangup, want 0", calls)
		}
	})
}

func TestRexLeadingModePrefix(t *testing.T) {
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

type replayingProtoStream struct {
	*fakeProtoStream
	replayFunc func(ctx context.Context) ([]byte, error)
	notice     []byte
}

func (r *replayingProtoStream) Replay(ctx context.Context) ([]byte, error) {
	return r.replayFunc(ctx)
}

func (r *replayingProtoStream) AttachNotice() []byte {
	return r.notice
}

type replayingProtoSource struct {
	fakeProtoSource
	replayFor func(id string, st *fakeProtoStream) ([]byte, error)
	notice    []byte
}

func (s *replayingProtoSource) source(ctx context.Context, q muxQuery, id string) (protoStream, error) {
	raw, err := s.fakeProtoSource.source(ctx, q, id)
	if err != nil {
		return nil, err
	}
	st := raw.(*fakeProtoStream)
	return &replayingProtoStream{
		fakeProtoStream: st,
		replayFunc: func(rctx context.Context) ([]byte, error) {
			return s.replayFor(st.id, st)
		},
		notice: s.notice,
	}, nil
}

func TestSessionRunProtoReplayAndReset(t *testing.T) {
	t.Run("attach_and_switch_replay_without_notice", func(t *testing.T) {
		var resizeBeforeReplay sync.Map
		src := &replayingProtoSource{
			notice: []byte(rexAttachNotice),
			replayFor: func(id string, st *fakeProtoStream) ([]byte, error) {
				st.mu.Lock()
				hasResize := len(st.sizes) > 0
				st.mu.Unlock()
				resizeBeforeReplay.Store(id, hasResize)
				return []byte("SCREEN[" + id + "]\x1b[2;1H"), nil
			},
		}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:  srv,
			ch:   ch,
			pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			done: make(chan struct{}),
		}
		go sess.runProto(src)

		// Initial attach emits protoAttachReset (no CSI 3 J) + block:1 replay, no notice.
		wantFirst := protoAttachReset + "SCREEN[block:1]\x1b[2;1H"
		waitOutput(t, ch, wantFirst)
		got1 := ch.output()
		if !strings.HasPrefix(got1, wantFirst) {
			t.Fatalf("initial attach output = %q, want prefix %q", got1, wantFirst)
		}
		if strings.Contains(got1, "\x1b[3J") {
			t.Errorf("initial attach must not clear pre-SSH scrollback (CSI 3 J): %q", got1)
		}
		if strings.Contains(got1, rexAttachNotice) {
			t.Errorf("successful replay must not emit fallback attach notice: %q", got1)
		}
		if v, _ := resizeBeforeReplay.Load("block:1"); v != true {
			t.Error("expected Resize before Replay on block:1")
		}

		// Live output arrives after initial replay.
		ch.feedInput("hi")
		waitOutput(t, ch, "[block:1]hi")

		// Switching to block:2 emits protoSwitchReset (including CSI 3 J) + block:2 replay.
		if err := sess.tabAction("select", "block:2", "", ""); err != nil {
			t.Fatalf("tabAction select block:2: %v", err)
		}
		wantSwitch := protoSwitchReset + "SCREEN[block:2]\x1b[2;1H"
		waitOutput(t, ch, wantSwitch)
		got2 := ch.output()
		if strings.Contains(got2, rexAttachNotice) {
			t.Errorf("successful switch replay must not emit fallback notice: %q", got2)
		}
		if v, _ := resizeBeforeReplay.Load("block:2"); v != true {
			t.Error("expected Resize before Replay on block:2")
		}

		sess.hangup()
		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after hangup")
		}
	})

	t.Run("replay_failure_resets_and_falls_back_to_notice", func(t *testing.T) {
		src := &replayingProtoSource{
			notice: []byte(rexAttachNotice),
			replayFor: func(id string, _ *fakeProtoStream) ([]byte, error) {
				return nil, errors.New("format unsupported")
			},
		}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:  srv,
			ch:   ch,
			pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			done: make(chan struct{}),
		}
		go sess.runProto(src)

		waitOutput(t, ch, protoAttachReset+rexAttachNotice)

		if err := sess.tabAction("select", "block:2", "", ""); err != nil {
			t.Fatalf("tabAction select block:2: %v", err)
		}
		waitOutput(t, ch, protoSwitchReset+rexAttachNotice)

		sess.hangup()
		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after hangup")
		}
	})

	t.Run("retarget_during_replay_skips_stale_output", func(t *testing.T) {
		enteredB2 := make(chan struct{})
		releaseB2 := make(chan struct{})
		src := &replayingProtoSource{
			notice: []byte(rexAttachNotice),
			replayFor: func(id string, _ *fakeProtoStream) ([]byte, error) {
				if id == "block:2" {
					close(enteredB2)
					<-releaseB2
					return nil, context.Canceled
				}
				return []byte("SCREEN[" + id + "]"), nil
			},
		}
		srv := newInnerServer(hostKey(t), "rex attach")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:  srv,
			ch:   ch,
			pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			done: make(chan struct{}),
		}
		go sess.runProto(src)

		waitOutput(t, ch, "SCREEN[block:1]")

		if err := sess.tabAction("select", "block:2", "", ""); err != nil {
			t.Fatalf("select block:2: %v", err)
		}
		select {
		case <-enteredB2:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for block:2 Replay")
		}

		// Queue block:3 while block:2's Replay is still blocked, then unblock block:2.
		if err := sess.tabAction("select", "block:3", "", ""); err != nil {
			t.Fatalf("select block:3: %v", err)
		}
		close(releaseB2)

		waitOutput(t, ch, protoSwitchReset+"SCREEN[block:3]")
		got := ch.output()
		if strings.Contains(got, rexAttachNotice) {
			t.Errorf("aborted block:2 Replay must not emit fallback notice: %q", got)
		}
		if strings.Contains(got, "SCREEN[block:2]") {
			t.Errorf("aborted block:2 Replay must not emit stale screen: %q", got)
		}

		sess.hangup()
		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after hangup")
		}
	})
}

// TestRunProtoRetargetsOnNewTab verifies that tabAction("new") for rex updates
// selectedUnit to the created block ID, resets and retargets the live
// protoStream onto the new block, and avoids a spurious restart when stdout
// carries no block ID.
func TestRunProtoRetargetsOnNewTab(t *testing.T) {
	withEnviron(t, []string{"REX_SERVER=unix:///tmp/rex.sock"})

	newOut := `{"window_id":"window:2","block_ids":["block:new"],"revision":2}`
	withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
		if name == "rex" && len(args) >= 2 && args[0] == "window" && args[1] == "new" {
			return []byte(newOut), nil
		}
		return nil, nil
	})

	src := &replayingProtoSource{
		replayFor: func(id string, _ *fakeProtoStream) ([]byte, error) {
			return []byte("SCREEN[" + id + "]"), nil
		},
	}
	srv := newInnerServer(hostKey(t), "rex attach -s session:demo")
	ch := newFakeSSHChannel()
	sess := &session{
		srv:  srv,
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
		done: make(chan struct{}),
	}
	t.Cleanup(func() {
		sess.hangup()
		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
		}
	})
	go sess.runProto(src)

	waitOutput(t, ch, protoAttachReset+"SCREEN[block:1]")

	// Creating a new tab should update selectedUnit and retarget runProto.
	if err := sess.tabAction("new", "", "", ""); err != nil {
		t.Fatalf("tabAction new: %v", err)
	}
	waitOutput(t, ch, protoSwitchReset+"SCREEN[block:new]")

	sess.mu.Lock()
	selected := sess.selectedUnit
	sess.mu.Unlock()
	if selected != "block:new" {
		t.Errorf("selectedUnit = %q, want %q", selected, "block:new")
	}

	ch.feedInput("hi")
	waitOutput(t, ch, "[block:new]hi")

	src.mu.Lock()
	st1 := src.streams["block:1"]
	stNew := src.streams["block:new"]
	src.mu.Unlock()
	st1.mu.Lock()
	st1Closed := st1.closed
	st1.mu.Unlock()
	if !st1Closed {
		t.Error("block:1 stream was not closed on new-tab retarget")
	}

	// When rex output lacks a block ID, NewTab falls back to q.unit and must
	// not tear down the active stream.
	newOut = `{}`
	if err := sess.tabAction("new", "", "", ""); err != nil {
		t.Fatalf("tabAction new (empty json): %v", err)
	}
	sess.mu.Lock()
	selected = sess.selectedUnit
	sess.mu.Unlock()
	if selected != "block:new" {
		t.Errorf("selectedUnit after fallback = %q, want %q", selected, "block:new")
	}
	stNew.mu.Lock()
	stNewClosed := stNew.closed
	stNew.mu.Unlock()
	if stNewClosed {
		t.Error("active stream was spuriously closed when new tab returned no block ID")
	}
}

// unitProtoStream wraps fakeProtoStream to advertise its resolved unit ID via
// protoUnit, matching rexStream.
type unitProtoStream struct {
	*replayingProtoStream
}

func (u *unitProtoStream) UnitID() string { return u.id }

// fallbackProtoSource extends replayingProtoSource with protoUnit streams and
// a controllable unitFallbacker implementation for testing close-tab and
// spontaneous-EOF retargeting.
type fallbackProtoSource struct {
	replayingProtoSource
	fallbackFn func(closedUnit string) string
}

func (s *fallbackProtoSource) source(ctx context.Context, q muxQuery, id string) (protoStream, error) {
	ps, err := s.replayingProtoSource.source(ctx, q, id)
	if err != nil {
		return nil, err
	}
	return &unitProtoStream{replayingProtoStream: ps.(*replayingProtoStream)}, nil
}

func (s *fallbackProtoSource) fallbackUnit(_ context.Context, _ muxQuery, closedUnit string) string {
	if s.fallbackFn == nil {
		return ""
	}
	return s.fallbackFn(closedUnit)
}

// TestRunProtoRetargetsOnActiveClose covers the close-tab lifecycle for rex:
// initial attach records the resolved unit ID; closing the active tab keeps
// the SSH session alive and retargets onto the surviving neighbour even when
// the dying block's stream hits EOF before `rex block close` exits; closing an
// unrelated tab leaves the active stream untouched; a spontaneous block EOF
// (e.g. `exit` in the shell) falls back to a surviving block; and closing the
// last remaining tab ends the session cleanly.
func TestRunProtoRetargetsOnActiveClose(t *testing.T) {
	t.Run("active_close_retargets_when_stream_eofs_mid_close", func(t *testing.T) {
		withEnviron(t, []string{"REX_SERVER=unix:///tmp/rex.sock"})

		src := &fallbackProtoSource{
			replayingProtoSource: replayingProtoSource{
				replayFor: func(id string, _ *fakeProtoStream) ([]byte, error) {
					return []byte("SCREEN[" + id + "]"), nil
				},
			},
		}

		// Simulate the real rex race: `rex block close block:1` terminates
		// block:1's data stream BEFORE the CLI command returns.
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "rex" && len(args) >= 4 && args[0] == "block" && args[1] == "ls" {
				return []byte(`{"blocks":[{"block_id":"block:1"},{"block_id":"block:2"},{"block_id":"block:3"}]}`), nil
			}
			if name == "rex" && len(args) >= 2 && args[0] == "block" && args[1] == "close" {
				closedID := args[len(args)-1]
				src.mu.Lock()
				st := src.streams[closedID]
				src.mu.Unlock()
				if st != nil {
					_ = st.pw.Close()
				}
				// Hold the CLI open briefly so runProto observes EOF while
				// CloseTab is still in flight.
				time.Sleep(40 * time.Millisecond)
				return nil, nil
			}
			return nil, nil
		})

		srv := newInnerServer(hostKey(t), "rex attach -s session:demo")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:  srv,
			ch:   ch,
			pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			done: make(chan struct{}),
		}
		t.Cleanup(func() {
			sess.hangup()
			select {
			case <-sess.done:
			case <-time.After(2 * time.Second):
			}
		})
		go sess.runProto(src)

		// Initial attach (with empty selectedUnit) records block:1 via protoUnit.
		waitOutput(t, ch, protoAttachReset+"SCREEN[block:1]")
		sess.mu.Lock()
		initialSelected := sess.selectedUnit
		sess.mu.Unlock()
		if initialSelected != "block:1" {
			t.Fatalf("initial selectedUnit = %q, want %q", initialSelected, "block:1")
		}

		// Close active block:1 while block:2 and block:3 remain.
		if err := sess.tabAction("close", "block:1", "", ""); err != nil {
			t.Fatalf("tabAction close block:1: %v", err)
		}
		waitOutput(t, ch, protoSwitchReset+"SCREEN[block:2]")

		select {
		case <-sess.done:
			t.Fatal("session dropped when closing active tab while other tabs remained")
		default:
		}

		sess.mu.Lock()
		selected := sess.selectedUnit
		sess.mu.Unlock()
		if selected != "block:2" {
			t.Errorf("selectedUnit after active close = %q, want %q", selected, "block:2")
		}

		// Verify live I/O now flows on block:2.
		ch.feedInput("ok")
		waitOutput(t, ch, "[block:2]ok")

		// Closing unrelated block:3 preserves block:2 and does not close its stream.
		src.mu.Lock()
		st2 := src.streams["block:2"]
		src.mu.Unlock()
		if err := sess.tabAction("close", "block:3", "", ""); err != nil {
			t.Fatalf("tabAction close block:3: %v", err)
		}
		sess.mu.Lock()
		selected = sess.selectedUnit
		sess.mu.Unlock()
		if selected != "block:2" {
			t.Errorf("selectedUnit after unrelated close = %q, want %q", selected, "block:2")
		}
		st2.mu.Lock()
		st2Closed := st2.closed
		st2.mu.Unlock()
		if st2Closed {
			t.Error("unrelated close closed active block:2 stream")
		}
	})

	t.Run("spontaneous_eof_falls_back_to_surviving_block", func(t *testing.T) {
		var blocks []string
		blocks = []string{"block:1", "block:2"}
		src := &fallbackProtoSource{
			replayingProtoSource: replayingProtoSource{
				replayFor: func(id string, _ *fakeProtoStream) ([]byte, error) {
					return []byte("SCREEN[" + id + "]"), nil
				},
			},
			fallbackFn: func(closedUnit string) string {
				return neighbourUnit(blocks, closedUnit)
			},
		}

		srv := newInnerServer(hostKey(t), "rex attach -s session:demo")
		ch := newFakeSSHChannel()
		sess := &session{
			srv:  srv,
			ch:   ch,
			pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24},
			done: make(chan struct{}),
		}
		t.Cleanup(func() {
			sess.hangup()
			select {
			case <-sess.done:
			case <-time.After(2 * time.Second):
			}
		})
		go sess.runProto(src)

		waitOutput(t, ch, protoAttachReset+"SCREEN[block:1]")

		// Close block:1's write side so Read returns io.EOF (matching a real
		// rex block closing after `exit` in the shell).
		src.mu.Lock()
		st1 := src.streams["block:1"]
		src.mu.Unlock()
		_ = st1.pw.Close()

		waitOutput(t, ch, protoSwitchReset+"SCREEN[block:2]")
		select {
		case <-sess.done:
			t.Fatal("session dropped on spontaneous EOF while block:2 remained")
		default:
		}
		sess.mu.Lock()
		selected := sess.selectedUnit
		sess.mu.Unlock()
		if selected != "block:2" {
			t.Errorf("selectedUnit after spontaneous EOF = %q, want %q", selected, "block:2")
		}

		// Now block:2 is the last block; closing it ends the session cleanly.
		blocks = nil
		src.mu.Lock()
		st2 := src.streams["block:2"]
		src.mu.Unlock()
		_ = st2.pw.Close()

		select {
		case <-sess.done:
		case <-time.After(2 * time.Second):
			t.Fatal("session did not finish after last block exited")
		}
	})
}
