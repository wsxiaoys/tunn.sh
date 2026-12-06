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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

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
	if err := sess.tabAction(tabRequest{Action: "select", ID: "block:2"}); err != nil {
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
	if err := sess.tabAction(tabRequest{Action: "select", ID: "block:2"}); err != nil {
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
		go func() { defer wg.Done(); _ = sess.tabAction(tabRequest{Action: "select", ID: a}) }()
		go func() { defer wg.Done(); _ = sess.tabAction(tabRequest{Action: "select", ID: b}) }()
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

func TestRexStreamReplayFallbackNotice(t *testing.T) {
	t.Run("nil_ctrl_returns_fallback_notice", func(t *testing.T) {
		var stream protoStream = &rexStream{}
		replayer, ok := stream.(protoReplayer)
		if !ok {
			t.Fatal("*rexStream does not implement protoReplayer")
		}
		got, err := replayer.Replay(context.Background())
		if err != nil {
			t.Fatalf("Replay(nil ctrl) err = %v, want nil", err)
		}
		notice := string(got)
		if notice != rexAttachNotice {
			t.Errorf("Replay(nil ctrl) = %q, want %q", notice, rexAttachNotice)
		}
		if !strings.HasPrefix(notice, "\x1b[2m") || !strings.HasSuffix(notice, "\x1b[0m\r\n") {
			t.Errorf("notice should be dim ESC-wrapped and CRLF-terminated: %q", notice)
		}
		if !strings.Contains(notice, "rex capture") {
			t.Errorf("notice should mention `rex capture`: %q", notice)
		}
	})

	t.Run("nil_ctrl_canceled_ctx_returns_error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var stream protoStream = &rexStream{}
		if _, err := stream.(protoReplayer).Replay(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Replay(canceled) err = %v, want context.Canceled", err)
		}
	})

	t.Run("format_rpc_error_degrades_to_notice", func(t *testing.T) {
		ctrl := dialFakeRexControl(t, func(string, map[string]any) (any, any) {
			return nil, map[string]any{"code": "unsupported", "message": "format unavailable"}
		})
		rs := &rexStream{ctrl: ctrl, sessionID: "session:1", blockID: "block:1"}
		got, err := rs.Replay(context.Background())
		if err != nil {
			t.Fatalf("Replay(format error) err = %v, want nil", err)
		}
		if string(got) != rexAttachNotice {
			t.Errorf("Replay(format error) = %q, want %q", string(got), rexAttachNotice)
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
}

func (r *replayingProtoStream) Replay(ctx context.Context) ([]byte, error) {
	return r.replayFunc(ctx)
}

type replayingProtoSource struct {
	fakeProtoSource
	replayFor func(id string, st *fakeProtoStream) ([]byte, error)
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
	}, nil
}

func TestSessionRunProtoReplayAndReset(t *testing.T) {
	t.Run("attach_and_switch_replay_without_notice", func(t *testing.T) {
		var resizeBeforeReplay sync.Map
		src := &replayingProtoSource{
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
		if err := sess.tabAction(tabRequest{Action: "select", ID: "block:2"}); err != nil {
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

	t.Run("replay_degradation_resets_and_emits_notice", func(t *testing.T) {
		src := &replayingProtoSource{
			replayFor: func(id string, _ *fakeProtoStream) ([]byte, error) {
				return []byte(rexAttachNotice), nil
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

		if err := sess.tabAction(tabRequest{Action: "select", ID: "block:2"}); err != nil {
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

	t.Run("replay_error_resets_without_dropping_session", func(t *testing.T) {
		src := &replayingProtoSource{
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

		waitOutput(t, ch, protoAttachReset)

		if err := sess.tabAction(tabRequest{Action: "select", ID: "block:2"}); err != nil {
			t.Fatalf("tabAction select block:2: %v", err)
		}
		waitOutput(t, ch, protoSwitchReset)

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

		if err := sess.tabAction(tabRequest{Action: "select", ID: "block:2"}); err != nil {
			t.Fatalf("select block:2: %v", err)
		}
		select {
		case <-enteredB2:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for block:2 Replay")
		}

		// Queue block:3 while block:2's Replay is still blocked, then unblock block:2.
		if err := sess.tabAction(tabRequest{Action: "select", ID: "block:3"}); err != nil {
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
// protoStream onto the new block, and avoids a spurious restart when the
// response carries no block ID.
func TestRunProtoRetargetsOnNewTab(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.addSession(&fakeRexSession{
		SessionID: "session:demo",
		Label:     "demo",
		Blocks:    []*fakeRexBlock{{BlockID: "block:1", Label: "shell"}},
	})
	fs.newBlockIDs = []string{"block:new", ""}
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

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
	if err := sess.tabAction(tabRequest{Action: "new"}); err != nil {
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
	if err := sess.tabAction(tabRequest{Action: "new"}); err != nil {
		t.Fatalf("tabAction new (empty id): %v", err)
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
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{
			SessionID: "session:demo",
			Label:     "demo",
			Blocks: []*fakeRexBlock{
				{BlockID: "block:1"},
				{BlockID: "block:2"},
				{BlockID: "block:3"},
			},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		src := &fallbackProtoSource{
			replayingProtoSource: replayingProtoSource{
				replayFor: func(id string, _ *fakeProtoStream) ([]byte, error) {
					return []byte("SCREEN[" + id + "]"), nil
				},
			},
		}

		// Simulate the real rex race: block.close terminates block:1's data
		// stream BEFORE the RPC response returns.
		fs.rpcHook = func(_, method string, payload map[string]any) (bool, any, any) {
			if method == "block.close" {
				closedID, _ := payload["block_id"].(string)
				src.mu.Lock()
				st := src.streams[closedID]
				src.mu.Unlock()
				if st != nil {
					_ = st.pw.Close()
				}
				time.Sleep(40 * time.Millisecond)
			}
			return false, nil, nil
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

		// Initial attach (with empty selectedUnit) records block:1 via protoUnit.
		waitOutput(t, ch, protoAttachReset+"SCREEN[block:1]")
		sess.mu.Lock()
		initialSelected := sess.selectedUnit
		sess.mu.Unlock()
		if initialSelected != "block:1" {
			t.Fatalf("initial selectedUnit = %q, want %q", initialSelected, "block:1")
		}

		// Close active block:1 while block:2 and block:3 remain.
		if err := sess.tabAction(tabRequest{Action: "close", ID: "block:1"}); err != nil {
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
		if err := sess.tabAction(tabRequest{Action: "close", ID: "block:3"}); err != nil {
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

// TestRexControlLargeResponseConcurrentAndPing verifies that /api/control sets
// a 4 MiB read limit (handling >32 KiB responses without ErrMessageTooBig),
// routes concurrent out-of-order RPC responses by ID, and answers WebSocket
// Pings continuously while idle via its background reader goroutine.
func TestRexControlLargeResponseConcurrentAndPing(t *testing.T) {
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

// TestRexStreamDynamicOwnership verifies request-mode attach, dynamic owning
// updates from resize APCs, bare focus-out (\x1b[O) not stealing ownership,
// real input taking ownership, Focus/Blur, and Close disowning before detach.
func TestRexStreamDynamicOwnership(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.addSession(&fakeRexSession{
		SessionID: "session:1",
		Blocks: []*fakeRexBlock{
			{BlockID: "block:1", Label: "shell", Owner: "client:desktop"},
		},
	})

	const testNonce uint64 = 1234567890
	apcCh := make(chan string, 4)
	fs.dataHandler = func(c *websocket.Conn) {
		ctx := context.Background()
		_, _, err := c.Read(ctx)
		if err != nil {
			return
		}
		welcome := make([]byte, 32)
		welcome[0] = 0x81
		binary.LittleEndian.PutUint64(welcome[24:32], testNonce)
		_ = c.Write(ctx, websocket.MessageBinary, welcome)

		snap := make([]byte, 20)
		copy(snap[:8], rexSnapshotMagic)
		binary.LittleEndian.PutUint16(snap[8:10], rexSnapshotVersion)
		binary.LittleEndian.PutUint16(snap[10:12], rexSnapshotFinishTag)
		initAPC := "\x1b_rex1;1234567890;{\"type\":\"resize\",\"cols\":120,\"rows\":40,\"owner\":\"client:desktop\"}\x1b\\"
		_ = c.Write(ctx, websocket.MessageBinary, append(snap, initAPC...))

		for msg := range apcCh {
			if err := c.Write(ctx, websocket.MessageBinary, []byte(msg)); err != nil {
				return
			}
		}
	}
	defer close(apcCh)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := openRexStream(ctx, fs.sockPath, "session:1", "block:1")
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}

	// Attached with mode="request" while desktop owns block:1 -> owning must be false.
	if stream.isOwning() {
		t.Fatal("owning = true while client:desktop owns block:1, want false")
	}
	var sawRequest bool
	for _, c := range fs.recordedCalls() {
		if c.Method == "session.own_block" && c.Payload["mode"] == "request" {
			sawRequest = true
		}
	}
	if !sawRequest {
		t.Fatalf("expected session.own_block(mode=request); calls=%v", fs.recordedCalls())
	}

	// Bare focus-out (\x1b[O) must NOT steal ownership.
	fs.clearCalls()
	if _, err := stream.Write([]byte("\x1b[O")); err != nil {
		t.Fatalf("Write focus-out: %v", err)
	}
	for _, c := range fs.recordedCalls() {
		if c.Method == "session.own_block" {
			t.Fatalf("bare focus-out unexpectedly called session.own_block: %+v", c)
		}
	}
	if stream.isOwning() {
		t.Fatal("bare focus-out flipped owning to true")
	}

	// Real user input must take ownership BEFORE writing.
	fs.clearCalls()
	if _, err := stream.Write([]byte("ls\r")); err != nil {
		t.Fatalf("Write real input: %v", err)
	}
	calls := fs.recordedCalls()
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
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && stream.isOwning() {
		time.Sleep(10 * time.Millisecond)
	}
	if stream.isOwning() {
		t.Fatal("resize APC from client:desktop did not clear owning")
	}

	// Focus() calls own_block(take); Blur() calls disown_block.
	fs.clearCalls()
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
	fs.clearCalls()
	if err := stream.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closeCalls := fs.recordedCalls()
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
	fs := newFakeRexServer(t)
	fs.addSession(&fakeRexSession{
		SessionID: "session:1",
		Blocks:    []*fakeRexBlock{{BlockID: "block:1", Label: "shell"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := openRexStream(ctx, fs.sockPath, "session:1", "block:1")
	if err != nil {
		t.Fatalf("openRexStream: %v", err)
	}
	defer stream.Close()

	fs.clearCalls()
	if err := stream.ResizePixels(100, 30, 9, 18); err != nil {
		t.Fatalf("ResizePixels: %v", err)
	}
	var gotArgs map[string]any
	for _, c := range fs.recordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			gotArgs, _ = c.Payload["args"].(map[string]any)
		}
	}
	if gotArgs["columns"] != float64(100) || gotArgs["rows"] != float64(30) ||
		gotArgs["cell_width_px"] != float64(9) || gotArgs["cell_height_px"] != float64(18) {
		t.Fatalf("resize args = %+v, want 100x30 cell 9x18", gotArgs)
	}

	// Verify session.resizePixels computes cellW = width/cols, cellH = height/rows.
	fs.clearCalls()
	sess := &session{
		pty:   &ptyRequest{Cols: 80, Rows: 24},
		proto: stream,
	}
	sess.resizePixels(80, 24, 800, 480)
	gotArgs = nil
	for _, c := range fs.recordedCalls() {
		if c.Method == "com.superlogical.terminal.resize" {
			gotArgs, _ = c.Payload["args"].(map[string]any)
		}
	}
	if gotArgs["cell_width_px"] != float64(10) || gotArgs["cell_height_px"] != float64(20) {
		t.Fatalf("session resizePixels args = %+v, want cell 10x20", gotArgs)
	}
}

// TestRexStreamReplayDeduplication verifies Replay waits for GHOSTSNP FINISH +
// initial resize APC, discards live bytes buffered before format finishes, and
// preserves live bytes arriving after format finishes.
func TestRexStreamReplayDeduplication(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.addSession(&fakeRexSession{
		SessionID: "session:1",
		Blocks:    []*fakeRexBlock{{BlockID: "block:1", Label: "shell", FormatVT: "REPLAY_SNAPSHOT\r\n"}},
	})

	const testNonce uint64 = 987654321
	postFormatCh := make(chan struct{})
	fs.dataHandler = func(c *websocket.Conn) {
		ctx := context.Background()
		_, _, err := c.Read(ctx)
		if err != nil {
			return
		}
		welcome := make([]byte, 32)
		welcome[0] = 0x81
		binary.LittleEndian.PutUint64(welcome[24:32], testNonce)
		_ = c.Write(ctx, websocket.MessageBinary, welcome)

		snap := make([]byte, 20)
		copy(snap[:8], rexSnapshotMagic)
		binary.LittleEndian.PutUint16(snap[8:10], rexSnapshotVersion)
		binary.LittleEndian.PutUint16(snap[10:12], rexSnapshotFinishTag)
		initAPC := "\x1b_rex1;987654321;{\"type\":\"resize\",\"cols\":80,\"rows\":24,\"owner\":null}\x1b\\"
		// Send snapshot + initial resize APC + pre-format duplicate live bytes.
		_ = c.Write(ctx, websocket.MessageBinary, append(append(snap, initAPC...), "PRE_FORMAT_DUP\r\n"...))

		<-postFormatCh
		_ = c.Write(ctx, websocket.MessageBinary, []byte("POST_FORMAT_LIVE\r\n"))
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := openRexStream(ctx, fs.sockPath, "session:1", "block:1")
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
	if string(replay) != "REPLAY_SNAPSHOT\r\n" {
		t.Fatalf("Replay = %q, want REPLAY_SNAPSHOT\\r\\n", string(replay))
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

// TestRexStreamChunkedWrite verifies large UTF-8 + control-byte inputs are
// split into safe JSON-encoded chunks without splitting multi-byte runes.
func TestRexStreamChunkedWrite(t *testing.T) {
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
	t.Run("close_4000_returns_eof_without_resume", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{
			SessionID: "session:1",
			Blocks:    []*fakeRexBlock{{BlockID: "block:1", Label: "shell"}},
		})
		var dataConns int
		var mu sync.Mutex
		fs.dataHandler = func(c *websocket.Conn) {
			mu.Lock()
			dataConns++
			mu.Unlock()
			ctx := context.Background()
			_, _, err := c.Read(ctx)
			if err != nil {
				return
			}
			welcome := make([]byte, 32)
			welcome[0] = 0x81
			binary.LittleEndian.PutUint64(welcome[24:32], 42)
			_ = c.Write(ctx, websocket.MessageBinary, welcome)
			_ = c.Close(rexDataCloseBlockClosed, "block closed")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stream, err := openRexStream(ctx, fs.sockPath, "session:1", "block:1")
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
		fs.addSession(&fakeRexSession{
			SessionID: "session:1",
			Blocks:    []*fakeRexBlock{{BlockID: "block:1", Label: "shell"}},
		})
		var wantToken [16]byte
		for i := range wantToken {
			wantToken[i] = byte(0xa0 + i)
		}
		const testNonce uint64 = 777777

		snap := make([]byte, 20)
		copy(snap[:8], rexSnapshotMagic)
		binary.LittleEndian.PutUint16(snap[8:10], rexSnapshotVersion)
		binary.LittleEndian.PutUint16(snap[10:12], rexSnapshotFinishTag)
		firstPayload := append(snap, "BEFORE_DROP"...)

		var mu sync.Mutex
		var sawResumeFrame []byte
		connNum := 0
		fs.dataHandler = func(c *websocket.Conn) {
			mu.Lock()
			connNum++
			num := connNum
			mu.Unlock()
			ctx := context.Background()
			_, frame, err := c.Read(ctx)
			if err != nil {
				return
			}
			welcome := make([]byte, 32)
			welcome[0] = 0x81
			copy(welcome[1:17], wantToken[:])
			binary.LittleEndian.PutUint64(welcome[24:32], testNonce)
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
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stream, err := openRexStream(ctx, fs.sockPath, "session:1", "block:1")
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
