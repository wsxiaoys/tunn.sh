package muxer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHCServer is an in-process fake framed herdr-core Unix socket server for
// deterministic unit tests of hcConn, hcHub, hcStream, and hcMuxer.
type fakeHCServer struct {
	t        *testing.T
	sockPath string
	ln       net.Listener

	mu             sync.Mutex
	features       []string
	nextTermNum    int
	seq            uint64
	order          []string
	terms          map[string]*hcTerminal
	evSubs         []*fakeHCClient
	attaches       map[string][]*fakeHCAttach
	attachReqs     []fakeHCAttachReq
	runReqs        []map[string]any
	killReqs       []string
	readReqs       []fakeHCReadReq
	screens        map[string]string
	receivedFrames []fakeHCRecvFrame
	conns          []net.Conn
	nextConnHook   func(*fakeHCClient)
	closed         bool
}

type fakeHCAttachReq struct {
	Terminal    string         `json:"terminal"`
	Cols        uint16         `json:"cols"`
	Rows        uint16         `json:"rows"`
	History     int            `json:"history"`
	Resumed     bool           `json:"resumed"`
	SizeControl bool           `json:"size_control"`
	Display     map[string]any `json:"display"`
}

type fakeHCReadReq struct {
	Terminal string `json:"terminal"`
	Lines    int    `json:"lines"`
}

type fakeHCRecvFrame struct {
	Terminal string
	Channel  uint32
	Kind     uint8
	Payload  []byte
}

type fakeHCClient struct {
	srv     *fakeHCServer
	conn    net.Conn
	writeMu sync.Mutex
	evChan  uint32
	nextCh  uint32
	attach  map[uint32]*fakeHCAttach
}

type fakeHCAttach struct {
	client   *fakeHCClient
	channel  uint32
	terminal string
	creditMu sync.Mutex
	credited uint64
}

func (c *fakeHCClient) sendFrame(ch uint32, kind uint8, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return hcWriteFrame(c.conn, ch, kind, payload)
}

func startFakeHCServer(t *testing.T, initial ...hcTerminal) *fakeHCServer {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hc-fake-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("net.Listen: %v", err)
	}

	srv := &fakeHCServer{
		t:        t,
		sockPath: sock,
		ln:       ln,
		features: []string{"framed", "attach", "events", "status", "size_control"},
		terms:    map[string]*hcTerminal{},
		attaches: map[string][]*fakeHCAttach{},
	}
	for i := range initial {
		cp := cloneHCTerminal(&initial[i])
		if cp.State == "" {
			cp.State = "live"
		}
		if cp.Cols == 0 {
			cp.Cols = 80
		}
		if cp.Rows == 0 {
			cp.Rows = 24
		}
		srv.order = append(srv.order, cp.Address)
		srv.terms[cp.Address] = cp
		srv.nextTermNum++
	}

	go srv.acceptLoop()
	t.Cleanup(func() {
		closeHCHub(sock)
		srv.close()
		_ = os.RemoveAll(dir)
	})
	return srv
}

func (s *fakeHCServer) close() {
	s.mu.Lock()
	s.closed = true
	conns := append([]net.Conn(nil), s.conns...)
	s.conns = nil
	s.mu.Unlock()
	_ = s.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *fakeHCServer) dropAllConns() {
	s.mu.Lock()
	conns := append([]net.Conn(nil), s.conns...)
	s.conns = nil
	s.evSubs = nil
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *fakeHCServer) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns = append(s.conns, conn)
		hook := s.nextConnHook
		s.nextConnHook = nil
		s.mu.Unlock()

		cl := &fakeHCClient{
			srv:    s,
			conn:   conn,
			nextCh: 1,
			attach: map[uint32]*fakeHCAttach{},
		}
		if hook != nil {
			hook(cl)
		}
		go s.serveConn(cl)
	}
}

func (s *fakeHCServer) serveConn(cl *fakeHCClient) {
	defer func() {
		_ = cl.conn.Close()
		s.mu.Lock()
		s.evSubs = slices.DeleteFunc(s.evSubs, func(x *fakeHCClient) bool { return x == cl })
		for tid, list := range s.attaches {
			s.attaches[tid] = slices.DeleteFunc(list, func(a *fakeHCAttach) bool { return a.client == cl })
		}
		s.mu.Unlock()
	}()

	br := bufio.NewReader(cl.conn)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	var helloReq struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Generation uint32   `json:"generation"`
			Framed     bool     `json:"framed"`
			Features   []string `json:"features"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &helloReq) != nil || helloReq.Method != "hello" {
		return
	}
	s.mu.Lock()
	feats := append([]string(nil), s.features...)
	s.mu.Unlock()
	reply, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(helloReq.ID),
		"result": map[string]any{
			"generation": 1,
			"version":    "0.1.23-fake",
			"framed":     helloReq.Params.Framed,
			"features":   feats,
		},
	})
	reply = append(reply, '\n')
	if _, err := cl.conn.Write(reply); err != nil {
		return
	}
	if !helloReq.Params.Framed {
		return
	}

	for {
		ch, kind, payload, err := hcReadFrame(br)
		if err != nil {
			return
		}
		if ch == 0 && kind == hcFrameData {
			s.handleRPC(cl, payload)
			continue
		}
		s.handleChannelFrame(cl, ch, kind, payload)
	}
}

func (s *fakeHCServer) sendRPCResult(cl *fakeHCClient, id json.RawMessage, result any) {
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	_ = cl.sendFrame(0, hcFrameData, raw)
}

func (s *fakeHCServer) sendRPCError(cl *fakeHCClient, id json.RawMessage, code int, msg string) {
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": msg},
	})
	_ = cl.sendFrame(0, hcFrameData, raw)
}

func (s *fakeHCServer) snapshotLocked() []hcTerminal {
	out := make([]hcTerminal, 0, len(s.order))
	for _, addr := range s.order {
		if t := s.terms[addr]; t != nil {
			out = append(out, *cloneHCTerminal(t))
		}
	}
	return out
}

func (s *fakeHCServer) handleRPC(cl *fakeHCClient, payload []byte) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(payload, &req) != nil {
		return
	}

	switch req.Method {
	case "events.subscribe":
		s.mu.Lock()
		evCh := cl.nextCh
		cl.nextCh++
		cl.evChan = evCh
		s.evSubs = append(s.evSubs, cl)
		seq := s.seq
		terms := s.snapshotLocked()
		s.mu.Unlock()
		s.sendRPCResult(cl, req.ID, map[string]any{
			"channel":   evCh,
			"seq":       seq,
			"terminals": terms,
		})

	case "terminal.list":
		s.mu.Lock()
		terms := s.snapshotLocked()
		s.mu.Unlock()
		s.sendRPCResult(cl, req.ID, map[string]any{
			"terminals":       terms,
			"hidden_finished": 0,
			"machines":        []any{},
		})

	case "terminal.run":
		var params map[string]any
		_ = json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		s.runReqs = append(s.runReqs, params)
		s.nextTermNum++
		addr := fmt.Sprintf("t%d", s.nextTermNum)
		cwd, _ := params["cwd"].(string)
		var argv []string
		if rawArgv, ok := params["argv"].([]any); ok {
			for _, a := range rawArgv {
				if str, ok := a.(string); ok {
					argv = append(argv, str)
				}
			}
		}
		term := &hcTerminal{
			Address: addr,
			Argv:    argv,
			Cwd:     cwd,
			State:   "live",
			Cols:    80,
			Rows:    24,
		}
		s.order = append(s.order, addr)
		s.terms[addr] = term
		s.seq++
		evSeq := s.seq
		termCopy := *cloneHCTerminal(term)
		s.mu.Unlock()

		s.sendRPCResult(cl, req.ID, termCopy)
		s.broadcastEvent(evSeq, "created", addr, termCopy)

	case "terminal.kill":
		var p struct {
			Terminal string `json:"terminal"`
		}
		_ = json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		s.killReqs = append(s.killReqs, p.Terminal)
		t, ok := s.terms[p.Terminal]
		if !ok {
			s.mu.Unlock()
			s.sendRPCError(cl, req.ID, -32000, "not_found")
			return
		}
		t.State = "finished"
		t.Reason = "killed"
		t.PID = nil
		t.Foreground = nil
		t.Status = nil
		t.Records = nil
		s.seq++
		evSeq := s.seq
		termCopy := *cloneHCTerminal(t)
		attaches := append([]*fakeHCAttach(nil), s.attaches[p.Terminal]...)
		s.mu.Unlock()

		s.sendRPCResult(cl, req.ID, termCopy)
		s.broadcastEvent(evSeq, "finished", p.Terminal, map[string]any{
			"reason":    "killed",
			"exit_code": nil,
			"signal":    1,
		})
		for _, a := range attaches {
			_ = a.client.sendFrame(a.channel, hcFrameClose, []byte(`{"reason":"killed","exit_code":null,"signal":1}`))
		}

	case "terminal.read":
		var p fakeHCReadReq
		_ = json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		s.readReqs = append(s.readReqs, p)
		text, ok := s.screens[p.Terminal]
		if !ok {
			_, ok = s.terms[p.Terminal]
		}
		s.mu.Unlock()
		if !ok {
			s.sendRPCError(cl, req.ID, -32000, "not_found")
			return
		}
		s.sendRPCResult(cl, req.ID, map[string]any{
			"text": text,
			"how":  "screen",
		})

	case "terminal.attach":
		var p fakeHCAttachReq
		_ = json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		s.attachReqs = append(s.attachReqs, p)
		t, ok := s.terms[p.Terminal]
		if !ok || !hcTerminalLive(t) {
			s.mu.Unlock()
			s.sendRPCError(cl, req.ID, -32000, "not_found")
			return
		}
		ch := cl.nextCh
		cl.nextCh++
		att := &fakeHCAttach{
			client:   cl,
			channel:  ch,
			terminal: t.Address,
		}
		cl.attach[ch] = att
		s.attaches[t.Address] = append(s.attaches[t.Address], att)
		termCopy := *cloneHCTerminal(t)
		sizeControl := p.SizeControl && slices.Contains(s.features, "size_control")
		s.mu.Unlock()

		s.sendRPCResult(cl, req.ID, map[string]any{
			"channel":      ch,
			"size_control": sizeControl,
			"terminal":     termCopy,
		})
		// Emit initial first-paint marker directly on the attach channel.
		_ = cl.sendFrame(ch, hcFrameData, []byte("[unit:"+t.Address+"]"))

	default:
		s.sendRPCError(cl, req.ID, -32601, "method not found")
	}
}

func (s *fakeHCServer) handleChannelFrame(cl *fakeHCClient, ch uint32, kind uint8, payload []byte) {
	s.mu.Lock()
	att := cl.attach[ch]
	tid := ""
	if att != nil {
		tid = att.terminal
	}
	cp := append([]byte(nil), payload...)
	s.receivedFrames = append(s.receivedFrames, fakeHCRecvFrame{
		Terminal: tid,
		Channel:  ch,
		Kind:     kind,
		Payload:  cp,
	})
	s.mu.Unlock()

	if att == nil {
		return
	}
	switch kind {
	case hcFrameData:
		// Echo input prefixed with [unit:<id>] so session tests can verify routing.
		_ = cl.sendFrame(ch, hcFrameData, append([]byte("[unit:"+att.terminal+"]"), payload...))
	case hcFrameCredit:
		if len(payload) == 4 {
			n := binary.LittleEndian.Uint32(payload)
			att.creditMu.Lock()
			att.credited += uint64(n)
			att.creditMu.Unlock()
		}
	case hcFrameClose:
		s.mu.Lock()
		delete(cl.attach, ch)
		s.attaches[att.terminal] = slices.DeleteFunc(s.attaches[att.terminal], func(x *fakeHCAttach) bool { return x == att })
		s.mu.Unlock()
	}
}

func (s *fakeHCServer) broadcastLine(line []byte) {
	s.mu.Lock()
	subs := append([]*fakeHCClient(nil), s.evSubs...)
	s.mu.Unlock()
	for _, cl := range subs {
		if cl.evChan > 0 {
			_ = cl.sendFrame(cl.evChan, hcFrameData, line)
		}
	}
}

func (s *fakeHCServer) broadcastEvent(seq uint64, evType, terminal string, data any) {
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "event",
		"params": map[string]any{
			"seq":      seq,
			"type":     evType,
			"terminal": terminal,
			"data":     data,
		},
	})
	s.broadcastLine(append(raw, '\n'))
}

func (s *fakeHCServer) broadcastMissed(seq uint64, terms []hcTerminal) {
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "missed",
		"params": map[string]any{
			"seq":       seq,
			"terminals": terms,
		},
	})
	s.broadcastLine(append(raw, '\n'))
}

func (s *fakeHCServer) sendToTerminal(tid string, kind uint8, payload []byte) {
	s.mu.Lock()
	list := append([]*fakeHCAttach(nil), s.attaches[tid]...)
	s.mu.Unlock()
	for _, a := range list {
		_ = a.client.sendFrame(a.channel, kind, payload)
	}
}

func (s *fakeHCServer) framesFor(kind uint8) []fakeHCRecvFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []fakeHCRecvFrame
	for _, f := range s.receivedFrames {
		if f.Kind == kind {
			out = append(out, f)
		}
	}
	return out
}

func createTempSocket(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("Listen(%s): %v", path, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
}

func TestHCSocketPath(t *testing.T) {
	t.Run("HC_SOCKET wins directly", func(t *testing.T) {
		withEnviron(t, []string{"HC_SOCKET=/tmp/explicit-hc.sock", "HC_SESSION=ignored"})
		got, err := hcSocketPath()
		if err != nil || got != "/tmp/explicit-hc.sock" {
			t.Fatalf("hcSocketPath() = (%q, %v), want (/tmp/explicit-hc.sock, nil)", got, err)
		}
	})

	t.Run("XDG_RUNTIME_DIR with HC_SESSION", func(t *testing.T) {
		tmp, err := os.MkdirTemp("/tmp", "hc-sp-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		sock := filepath.Join(tmp, "herdr-core", "work.sock")
		createTempSocket(t, sock)

		withEnviron(t, []string{"XDG_RUNTIME_DIR=" + tmp, "HC_SESSION=work"})
		got, err := hcSocketPath()
		if err != nil || got != sock {
			t.Fatalf("hcSocketPath() = (%q, %v), want (%q, nil)", got, err, sock)
		}
	})

	t.Run("ignores non-socket regular file and falls back to XDG_STATE_HOME", func(t *testing.T) {
		tmp, err := os.MkdirTemp("/tmp", "hc-sp2-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		runDir := filepath.Join(tmp, "run")
		stateDir := filepath.Join(tmp, "state")
		fakeFile := filepath.Join(runDir, "herdr-core", "alpha.sock")
		if err := os.MkdirAll(filepath.Dir(fakeFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fakeFile, []byte("not-a-socket"), 0o600); err != nil {
			t.Fatal(err)
		}
		stateSock := filepath.Join(stateDir, "herdr-core", "alpha", "alpha.sock")
		createTempSocket(t, stateSock)

		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"XDG_STATE_HOME=" + stateDir,
			"HC_SESSION=alpha",
		})
		got, err := hcSocketPath()
		if err != nil || got != stateSock {
			t.Fatalf("hcSocketPath() = (%q, %v), want (%q, nil)", got, err, stateSock)
		}
	})

	t.Run("missing socket returns error", func(t *testing.T) {
		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + t.TempDir(),
			"XDG_STATE_HOME=" + t.TempDir(),
			"HC_SESSION=nonexistent-session-xyz",
		})
		if got, err := hcSocketPath(); err == nil {
			t.Fatalf("hcSocketPath() = %q, want error", got)
		}
	})
}

func TestHCFrameRoundTrip(t *testing.T) {
	cases := []struct {
		name    string
		ch      uint32
		kind    uint8
		payload []byte
	}{
		{"empty close", 7, hcFrameClose, nil},
		{"small data", 0, hcFrameData, []byte(`{"jsonrpc":"2.0"}`)},
		{"large data (>64KiB)", 3, hcFrameData, bytes.Repeat([]byte("A"), 96*1024+13)},
		{"size control", 2, hcFrameSizeControl, []byte{80, 0, 24, 0, 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := hcWriteFrame(&buf, tc.ch, tc.kind, tc.payload); err != nil {
				t.Fatalf("hcWriteFrame: %v", err)
			}
			ch, kind, got, err := hcReadFrame(&buf)
			if err != nil {
				t.Fatalf("hcReadFrame: %v", err)
			}
			if ch != tc.ch || kind != tc.kind || !bytes.Equal(got, tc.payload) {
				t.Fatalf("got (%d, %d, len=%d), want (%d, %d, len=%d)", ch, kind, len(got), tc.ch, tc.kind, len(tc.payload))
			}
		})
	}

	// Oversized payload is rejected on both write and read.
	var hdr [9]byte
	binary.LittleEndian.PutUint32(hdr[5:9], hcMaxFramePayload+1)
	if _, _, _, err := hcReadFrame(bytes.NewReader(hdr[:])); err == nil {
		t.Fatal("hcReadFrame accepted oversized length")
	}
}

func TestHCConnHandshakeAndEarlyFrames(t *testing.T) {
	c1, c2 := net.Pipe()
	t.Cleanup(func() {
		_ = c1.Close()
		_ = c2.Close()
	})

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		br := bufio.NewReader(c2)
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		if !bytes.Contains(line, []byte(`"method":"hello"`)) || !bytes.Contains(line, []byte(`"framed":true`)) {
			return
		}
		_, _ = c2.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"generation":1,"version":"0.1.23","framed":true,"features":["size_control","automatic_input"]}}` + "\n"))

		// Read two concurrent RPCs, answer in reverse order, and push early
		// frames on channel 9 BEFORE the client registers channel 9.
		var reqs []struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
		}
		for i := 0; i < 2; i++ {
			ch, kind, payload, err := hcReadFrame(br)
			if err != nil || ch != 0 || kind != hcFrameData {
				return
			}
			var r struct {
				ID     uint64 `json:"id"`
				Method string `json:"method"`
			}
			_ = json.Unmarshal(payload, &r)
			reqs = append(reqs, r)
		}
		// Send channel 9 early frames BEFORE RPC replies so they must be buffered.
		_ = hcWriteFrame(c2, 9, hcFrameData, []byte("early-1|"))
		_ = hcWriteFrame(c2, 9, hcFrameData, []byte("early-2|"))
		for i := len(reqs) - 1; i >= 0; i-- {
			resp, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      reqs[i].ID,
				"result":  map[string]any{"echo": reqs[i].Method},
			})
			_ = hcWriteFrame(c2, 0, hcFrameData, resp)
		}
		_ = hcWriteFrame(c2, 9, hcFrameData, []byte("late-3"))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := hcHandshake(ctx, c1, nil)
	if err != nil {
		t.Fatalf("hcHandshake: %v", err)
	}
	defer conn.Close()

	if !conn.hasFeature("size_control") || !conn.hasFeature("automatic_input") {
		t.Fatalf("features = %v, want size_control & automatic_input", conn.features)
	}

	var wg sync.WaitGroup
	results := make([]string, 2)
	for i, method := range []string{"first.call", "second.call"} {
		wg.Add(1)
		go func(idx int, m string) {
			defer wg.Done()
			raw, err := conn.Call(ctx, m, nil)
			if err != nil {
				t.Errorf("Call(%s): %v", m, err)
				return
			}
			var r struct{ Echo string }
			_ = json.Unmarshal(raw, &r)
			results[idx] = r.Echo
		}(i, method)
	}
	wg.Wait()
	if results[0] != "first.call" || results[1] != "second.call" {
		t.Fatalf("concurrent RPC results = %v, want [first.call second.call]", results)
	}

	got := make(chan string, 1)
	var buf bytes.Buffer
	conn.RegisterChannel(9, hcChannelHandler{
		onFrame: func(kind uint8, payload []byte) {
			if kind == hcFrameData {
				buf.Write(payload)
				if strings.HasSuffix(buf.String(), "late-3") {
					select {
					case got <- buf.String():
					default:
					}
				}
			}
		},
	})
	select {
	case s := <-got:
		if s != "early-1|early-2|late-3" {
			t.Fatalf("channel 9 bytes = %q, want %q", s, "early-1|early-2|late-3")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for channel 9 frames; got %q", buf.String())
	}
	<-serverDone
}

func TestHCHubEventsAndMissed(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	dirC := t.TempDir()
	pid := uint32(4242)

	srv := startFakeHCServer(t, hcTerminal{
		Address: "t1",
		Argv:    []string{"/bin/sh"},
		Cwd:     dirA,
		State:   "live",
		PID:     &pid,
		Cols:    80,
		Rows:    24,
	})
	hub := hcHubFor(srv.sockPath)
	ctx := context.Background()

	tabs, cwd, err := hub.Tabs(ctx, Query{Unit: "t1", NeedCwd: true})
	if err != nil {
		t.Fatalf("Tabs: %v", err)
	}
	if len(tabs) != 1 || tabs[0].ID != "t1" || tabs[0].Title != "sh" || !tabs[0].Active || cwd != dirA {
		t.Fatalf("initial Tabs = (%+v, %q)", tabs, cwd)
	}

	// Batch multiple JSON lines in one DATA frame: status (root + higher-precedence
	// record with kind & msg), title, foreground (live cwd beats initial cwd),
	// turn, size, labels, keep, heartbeat.
	var batch bytes.Buffer
	writeEV := func(seq uint64, typ, term string, data any) {
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"method":  "event",
			"params":  map[string]any{"seq": seq, "type": typ, "terminal": term, "data": data},
		})
		batch.Write(raw)
		batch.WriteByte('\n')
	}
	writeEV(1, "status", "t1", map[string]any{
		"status":   map[string]any{"state": "working", "msg": "compiling"},
		"records":  map[string]any{"sub": map[string]any{"state": "blocked", "kind": "permission", "msg": "Allow deploy?"}},
		"reported": true,
		"status_ms": 12345,
	})
	writeEV(2, "title", "t1", map[string]any{"title": "deploy-shell"})
	writeEV(3, "foreground", "t1", map[string]any{"pid": 999, "name": "claude", "argv": []string{"claude"}, "cwd": dirB})
	writeEV(4, "turn", "t1", map[string]any{"turn": 3})
	writeEV(5, "size", "t1", map[string]any{"cols": 120, "rows": 40})
	writeEV(6, "labels", "t1", map[string]any{"labels": map[string]string{"role": "ci"}})
	writeEV(7, "keep", "t1", map[string]any{"keep": true})
	batch.WriteString(`{"jsonrpc":"2.0","method":"heartbeat","params":{}}` + "\n")
	srv.broadcastLine(batch.Bytes())

	// Wait briefly for reader -> hub event queue, then sync via Tabs.
	deadline := time.Now().Add(2 * time.Second)
	for {
		tabs, cwd, err = hub.Tabs(ctx, Query{Unit: "t1", NeedCwd: true})
		if err != nil {
			t.Fatalf("Tabs: %v", err)
		}
		if len(tabs) == 1 && tabs[0].Title == "deploy-shell" && cwd == dirB {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events did not apply; tabs=%+v cwd=%q", tabs, cwd)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tabs[0].Status == nil || tabs[0].Status.State != "blocked" || tabs[0].Status.Kind != "permission" || tabs[0].Status.Msg != "Allow deploy?" {
		t.Fatalf("folded status = %+v, want blocked/permission/'Allow deploy?'", tabs[0].Status)
	}

	// Verify lost clears pid & foreground while keeping terminal live, then restarted restores it.
	srv.broadcastEvent(8, "lost", "t1", map[string]any{"reason": "holder_lost", "exit_code": nil, "signal": 9})
	for {
		tabs, cwd, _ = hub.Tabs(ctx, Query{Unit: "t1", NeedCwd: true})
		if len(tabs) == 1 && cwd == dirA {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lost did not clear foreground cwd; cwd=%q", cwd)
		}
		time.Sleep(10 * time.Millisecond)
	}
	hub.mu.Lock()
	if hub.terms["t1"].PID != nil || hub.terms["t1"].State != "live" || !hub.terms["t1"].Keep || hub.terms["t1"].Turn != 3 || hub.terms["t1"].Cols != 120 || hub.terms["t1"].Labels["role"] != "ci" {
		t.Fatalf("unexpected t1 state after events: %+v", hub.terms["t1"])
	}
	hub.mu.Unlock()

	// Created + finished + removed events.
	srv.broadcastEvent(9, "created", "t2", hcTerminal{Address: "t2", Name: "worker", Cwd: dirC, State: "live"})
	srv.broadcastEvent(10, "restarted", "t1", hcTerminal{Address: "t1", Name: "primary", Cwd: dirA, State: "live"})
	for {
		tabs, _, _ = hub.Tabs(ctx, Query{})
		if len(tabs) == 2 && tabs[0].Title == "primary" && tabs[1].Title == "worker" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("created/restarted not applied: %+v", tabs)
		}
		time.Sleep(10 * time.Millisecond)
	}

	srv.broadcastEvent(11, "finished", "t2", map[string]any{"reason": "exited", "exit_code": 0})
	for {
		tabs, _, _ = hub.Tabs(ctx, Query{})
		if len(tabs) == 1 && tabs[0].ID == "t1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("finished terminal still listed: %+v", tabs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	srv.broadcastEvent(12, "removed", "t2", map[string]any{})

	// Missed event replaces full snapshot and ignores stale seq <= missed.seq.
	srv.broadcastMissed(50, []hcTerminal{
		{Address: "t9", Name: "fresh", Cwd: dirC, State: "live"},
	})
	// Stale seq 40 must be ignored; seq 51 must apply.
	srv.broadcastEvent(40, "title", "t9", map[string]any{"title": "stale-title"})
	srv.broadcastEvent(51, "status", "t9", map[string]any{
		"status":   map[string]any{"state": "done", "msg": "finished task"},
		"reported": true,
	})
	for {
		tabs, _, _ = hub.Tabs(ctx, Query{})
		if len(tabs) == 1 && tabs[0].ID == "t9" && tabs[0].Status != nil && tabs[0].Status.State == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missed/seq handling failed: %+v", tabs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tabs[0].Title != "fresh" || tabs[0].Status.Msg != "finished task" {
		t.Fatalf("stale event mutated title or lost msg: %+v", tabs[0])
	}

	// Dropping the hub connection triggers transparent auto-reconnect on next Tabs.
	srv.dropAllConns()
	time.Sleep(30 * time.Millisecond)
	tabs, _, err = hub.Tabs(ctx, Query{})
	if err != nil || len(tabs) != 1 || tabs[0].ID != "t1" {
		t.Fatalf("Tabs after reconnect = (%+v, %v), want live t1 from server", tabs, err)
	}
}

func TestHCStreamProtocol(t *testing.T) {
	srv := startFakeHCServer(t, hcTerminal{
		Address: "t1",
		Argv:    []string{"/bin/sh"},
		State:   "live",
		Cols:    100,
		Rows:    30,
	})
	ctx := context.Background()

	stream, err := openHCStream(ctx, srv.sockPath, "t1", 60, 20, 8, 16)
	if err != nil {
		t.Fatalf("openHCStream: %v", err)
	}
	defer stream.Close()

	if stream.UnitID() != "t1" {
		t.Fatalf("UnitID = %q, want t1", stream.UnitID())
	}

	// Verify terminal.attach params: resumed=true, history=2000, cols/rows, display.cell=[8,16].
	srv.mu.Lock()
	if len(srv.attachReqs) != 1 {
		srv.mu.Unlock()
		t.Fatalf("attachReqs len = %d, want 1", len(srv.attachReqs))
	}
	ar := srv.attachReqs[0]
	srv.mu.Unlock()
	if ar.Terminal != "t1" || ar.Cols != 60 || ar.Rows != 20 || ar.History != hcAttachHistoryLines || !ar.Resumed {
		t.Fatalf("attach req = %+v", ar)
	}
	cellRaw, _ := json.Marshal(ar.Display["cell"])
	if string(cellRaw) != "[8,16]" {
		t.Fatalf("attach display.cell = %s, want [8,16]", cellRaw)
	}

	// Read initial first-paint marker.
	buf := make([]byte, 64)
	n, err := stream.Read(buf)
	if err != nil || string(buf[:n]) != "[unit:t1]" {
		t.Fatalf("first Read = (%q, %v), want [unit:t1]", string(buf[:n]), err)
	}

	// Initial ResizePixels matching attach dims must be a no-op (no RESIZE or FACTS).
	if err := stream.ResizePixels(60, 20, 8, 16); err != nil {
		t.Fatalf("ResizePixels(same): %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if got := len(srv.framesFor(hcFrameResize)) + len(srv.framesFor(hcFrameFacts)); got != 0 {
		t.Fatalf("same-dims ResizePixels sent %d frames, want 0", got)
	}

	// With size_control negotiated and not yet leading, new dims flow via FACTS (not RESIZE).
	if err := stream.ResizePixels(72, 24, 9, 18); err != nil {
		t.Fatalf("ResizePixels(passive): %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(srv.framesFor(hcFrameFacts)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	facts := srv.framesFor(hcFrameFacts)
	if len(facts) != 1 {
		t.Fatalf("passive ResizePixels facts frames = %d, want 1", len(facts))
	}
	if len(srv.framesFor(hcFrameResize)) != 0 {
		t.Fatalf("passive ResizePixels unexpectedly sent RESIZE frame")
	}
	var fp struct {
		Cell []uint16 `json:"cell"`
		Size struct {
			Cols uint16 `json:"cols"`
			Rows uint16 `json:"rows"`
		} `json:"size"`
	}
	if err := json.Unmarshal(facts[0].Payload, &fp); err != nil {
		t.Fatalf("unmarshal FACTS: %v", err)
	}
	if fp.Size.Cols != 72 || fp.Size.Rows != 24 || len(fp.Cell) != 2 || fp.Cell[0] != 9 || fp.Cell[1] != 18 {
		t.Fatalf("FACTS payload = %s, want size=72x24 cell=[9,18]", facts[0].Payload)
	}

	// Server grants leadership via SIZE_CONTROL(flags=1); subsequent resize sends RESIZE + FACTS.
	sc := make([]byte, 5)
	binary.LittleEndian.PutUint16(sc[0:2], 72)
	binary.LittleEndian.PutUint16(sc[2:4], 24)
	sc[4] = 1
	srv.sendToTerminal("t1", hcFrameSizeControl, sc)
	for time.Now().Before(deadline) {
		stream.sizeMu.Lock()
		lead := stream.leading
		stream.sizeMu.Unlock()
		if lead {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := stream.ResizePixels(90, 30, 10, 20); err != nil {
		t.Fatalf("ResizePixels(leading): %v", err)
	}
	for len(srv.framesFor(hcFrameResize)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	resizes := srv.framesFor(hcFrameResize)
	if len(resizes) != 1 || binary.LittleEndian.Uint16(resizes[0].Payload[0:2]) != 90 || binary.LittleEndian.Uint16(resizes[0].Payload[2:4]) != 30 {
		t.Fatalf("RESIZE frames = %+v, want 90x30", resizes)
	}

	// Focus / Blur send FOCUS([1]) and FOCUS([0]).
	if err := stream.Focus(); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if err := stream.Blur(); err != nil {
		t.Fatalf("Blur: %v", err)
	}
	for len(srv.framesFor(hcFrameFocus)) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	focuses := srv.framesFor(hcFrameFocus)
	if len(focuses) < 2 || !bytes.Equal(focuses[0].Payload, []byte{1}) || !bytes.Equal(focuses[1].Payload, []byte{0}) {
		t.Fatalf("FOCUS payloads = %+v, want [1] then [0]", focuses)
	}

	// High-throughput output (> hcCreditBatchBytes) triggers CREDIT frames back to server.
	const totalBytes = 96 * 1024
	chunk := bytes.Repeat([]byte("X"), 16*1024)
	go func() {
		for sent := 0; sent < totalBytes; sent += len(chunk) {
			srv.sendToTerminal("t1", hcFrameData, chunk)
		}
	}()
	readTotal := 0
	rb := make([]byte, 8*1024)
	for readTotal < totalBytes {
		n, err := stream.Read(rb)
		if err != nil {
			t.Fatalf("Read during throughput test: %v", err)
		}
		readTotal += n
	}
	for time.Now().Before(deadline) {
		var credited uint64
		for _, f := range srv.framesFor(hcFrameCredit) {
			if len(f.Payload) == 4 {
				credited += uint64(binary.LittleEndian.Uint32(f.Payload))
			}
		}
		if credited >= 64*1024 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var credited uint64
	for _, f := range srv.framesFor(hcFrameCredit) {
		if len(f.Payload) == 4 {
			credited += uint64(binary.LittleEndian.Uint32(f.Payload))
		}
	}
	if credited < 64*1024 {
		t.Fatalf("credited bytes = %d, want >= %d", credited, 64*1024)
	}

	// Core CLOSE frame produces clean io.EOF on Read.
	srv.sendToTerminal("t1", hcFrameClose, []byte(`{"reason":"exited","exit_code":0,"signal":null}`))
	if _, err := stream.Read(rb); err != io.EOF {
		t.Fatalf("Read after core CLOSE = %v, want io.EOF", err)
	}
}
