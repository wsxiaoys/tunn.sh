// Package muxertest provides in-process fake protocol servers (herdr-core and
// rex) for tests. Never import this package from production code.
package muxertest

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

// HC wire frame kinds matching herdr-core's framed Unix socket protocol.
const (
	HCFrameData   uint8 = 0
	HCFrameCredit uint8 = 1
	HCFrameClose  uint8 = 2
	HCFrameResize uint8 = 3
	HCFrameFocus  uint8 = 4
)

// HCStatus mirrors herdr-core's OSC 7501 status JSON record.
type HCStatus struct {
	State    string `json:"state"`
	Kind     string `json:"kind"`
	Msg      string `json:"msg"`
	App      string `json:"app"`
	Title    string `json:"title"`
	Progress *uint8 `json:"progress"`
}

// HCForeground mirrors herdr-core's live foreground process JSON record.
type HCForeground struct {
	PID  int      `json:"pid"`
	Name string   `json:"name"`
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
}

// HCTerminal mirrors herdr-core's Terminal JSON object.
type HCTerminal struct {
	Address    string              `json:"address"`
	Name       string              `json:"name"`
	Title      string              `json:"title"`
	Agent      string              `json:"agent"`
	Template   string              `json:"template"`
	Argv       []string            `json:"argv"`
	Cwd        string              `json:"cwd"`
	State      string              `json:"state"`
	Keep       bool                `json:"keep"`
	Labels     map[string]string   `json:"labels"`
	Cols       uint16              `json:"cols"`
	Rows       uint16              `json:"rows"`
	PID        *uint32             `json:"pid"`
	Reason     string              `json:"reason"`
	ExitCode   *int32              `json:"exit_code"`
	Signal     *int32              `json:"signal"`
	Turn       uint64              `json:"turn"`
	Reported   bool                `json:"reported"`
	Status     *HCStatus           `json:"status"`
	StatusMs   *uint64             `json:"status_ms"`
	Records    map[string]HCStatus `json:"records"`
	Foreground *HCForeground       `json:"foreground"`
}

// HCAttachReq records one terminal.attach RPC request.
type HCAttachReq struct {
	Terminal    string         `json:"terminal"`
	Cols        uint16         `json:"cols"`
	Rows        uint16         `json:"rows"`
	History     int            `json:"history"`
	Resumed     bool           `json:"resumed"`
	SizeControl bool           `json:"size_control"`
	Display     map[string]any `json:"display"`
}

// HCReadReq records one terminal.read RPC request.
type HCReadReq struct {
	Terminal string `json:"terminal"`
	Lines    int    `json:"lines"`
}

// HCSendReq records one terminal.send RPC request.
type HCSendReq struct {
	Terminal string `json:"terminal"`
	Text     string `json:"text"`
	Force    bool   `json:"force"`
}

// HCKeysReq records one terminal.keys RPC request.
type HCKeysReq struct {
	Terminal string   `json:"terminal"`
	Keys     []string `json:"keys"`
}

// HCInterruptReq records one terminal.interrupt RPC request.
type HCInterruptReq struct {
	Terminal string `json:"terminal"`
}

// HCRecvFrame records one framed channel message received by FakeHCServer.
type HCRecvFrame struct {
	Terminal string
	Channel  uint32
	Kind     uint8
	Payload  []byte
}

// FakeHCServer is an in-process fake framed herdr-core Unix socket server.
type FakeHCServer struct {
	t             *testing.T
	SockPath      string
	ln            net.Listener
	acceptedConns atomic.Int64

	mu             sync.Mutex
	features       []string
	nextTermNum    int
	seq            uint64
	order          []string
	terms          map[string]*HCTerminal
	evSubs         []*fakeHCClient
	attaches       map[string][]*fakeHCAttach
	attachReqs     []HCAttachReq
	runReqs        []map[string]any
	killReqs       []string
	readReqs       []HCReadReq
	sendReqs       []HCSendReq
	keysReqs       []HCKeysReq
	interruptReqs  []HCInterruptReq
	subReqs        []map[string]any
	docs           map[string]fakeHCDoc
	docGetReqs     []string
	docSetReqs     []map[string]any
	screens        map[string]string
	receivedFrames []HCRecvFrame
	conns          []net.Conn
	closed         bool
}

type fakeHCDoc struct {
	version uint64
	value   any
	raw     json.RawMessage
	hasRaw  bool
	err     error
}

type fakeHCClient struct {
	srv     *FakeHCServer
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

func hcWriteFrame(w io.Writer, ch uint32, kind uint8, payload []byte) error {
	var hdr [9]byte
	binary.LittleEndian.PutUint32(hdr[0:4], ch)
	hdr[4] = kind
	binary.LittleEndian.PutUint32(hdr[5:9], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

func hcReadFrame(r io.Reader) (uint32, uint8, []byte, error) {
	var hdr [9]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	ch := binary.LittleEndian.Uint32(hdr[0:4])
	kind := hdr[4]
	n := binary.LittleEndian.Uint32(hdr[5:9])
	var payload []byte
	if n > 0 {
		payload = make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, 0, nil, err
		}
	}
	return ch, kind, payload, nil
}

func cloneHCTerminal(t *HCTerminal) *HCTerminal {
	if t == nil {
		return nil
	}
	cp := *t
	if len(t.Argv) > 0 {
		cp.Argv = append([]string(nil), t.Argv...)
	}
	if len(t.Labels) > 0 {
		cp.Labels = make(map[string]string, len(t.Labels))
		for k, v := range t.Labels {
			cp.Labels[k] = v
		}
	}
	if t.PID != nil {
		v := *t.PID
		cp.PID = &v
	}
	if t.ExitCode != nil {
		v := *t.ExitCode
		cp.ExitCode = &v
	}
	if t.Signal != nil {
		v := *t.Signal
		cp.Signal = &v
	}
	if t.Status != nil {
		st := *t.Status
		if t.Status.Progress != nil {
			p := *t.Status.Progress
			st.Progress = &p
		}
		cp.Status = &st
	}
	if t.StatusMs != nil {
		v := *t.StatusMs
		cp.StatusMs = &v
	}
	if len(t.Records) > 0 {
		cp.Records = make(map[string]HCStatus, len(t.Records))
		for k, v := range t.Records {
			if v.Progress != nil {
				p := *v.Progress
				v.Progress = &p
			}
			cp.Records[k] = v
		}
	}
	if t.Foreground != nil {
		fg := *t.Foreground
		if len(t.Foreground.Argv) > 0 {
			fg.Argv = append([]string(nil), t.Foreground.Argv...)
		}
		cp.Foreground = &fg
	}
	return &cp
}

func hcTerminalLive(t *HCTerminal) bool {
	return t != nil && t.Address != "" && (t.State == "" || t.State == "live")
}

func (c *fakeHCClient) sendFrame(ch uint32, kind uint8, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return hcWriteFrame(c.conn, ch, kind, payload)
}

// StartFakeHCServer starts an in-process fake framed herdr-core Unix socket
// server and registers server cleanup on t. Callers that use muxer's global hub
// cache should also register t.Cleanup(muxer.Close) after calling this.
func StartFakeHCServer(t *testing.T, initial ...HCTerminal) *FakeHCServer {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("herdr-core Unix domain socket server requires Unix")
	}
	dir, err := os.MkdirTemp("/tmp", "hc-fake-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return StartFakeHCServerAt(t, filepath.Join(dir, "s.sock"), initial...)
}

// StartFakeHCServerAt starts an in-process fake framed herdr-core Unix socket
// server listening directly on sockPath.
func StartFakeHCServerAt(t *testing.T, sockPath string, initial ...HCTerminal) *FakeHCServer {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("herdr-core Unix domain socket server requires Unix")
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", filepath.Dir(sockPath), err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen(%s): %v", sockPath, err)
	}

	srv := &FakeHCServer{
		t:        t,
		SockPath: sockPath,
		ln:       ln,
		features: []string{"framed", "attach", "events", "status", "size_control"},
		terms:    map[string]*HCTerminal{},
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
		srv.Close()
	})
	return srv
}

// AcceptedConns returns the total number of raw Unix socket connections
// accepted by the fake server (including any non-RPC probe dials).
func (s *FakeHCServer) AcceptedConns() int64 {
	return s.acceptedConns.Load()
}

// Close shuts down the listener and all active connections.
func (s *FakeHCServer) Close() {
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

// DropAllConns closes all active client connections without closing the listener.
func (s *FakeHCServer) DropAllConns() {
	s.mu.Lock()
	conns := append([]net.Conn(nil), s.conns...)
	s.conns = nil
	s.evSubs = nil
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *FakeHCServer) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.acceptedConns.Add(1)
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns = append(s.conns, conn)
		s.mu.Unlock()

		cl := &fakeHCClient{
			srv:    s,
			conn:   conn,
			nextCh: 1,
			attach: map[uint32]*fakeHCAttach{},
		}
		go s.serveConn(cl)
	}
}

func (s *FakeHCServer) serveConn(cl *fakeHCClient) {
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
		if ch == 0 && kind == HCFrameData {
			s.handleRPC(cl, payload)
			continue
		}
		s.handleChannelFrame(cl, ch, kind, payload)
	}
}

func (s *FakeHCServer) sendRPCResult(cl *fakeHCClient, id json.RawMessage, result any) {
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	_ = cl.sendFrame(0, HCFrameData, raw)
}

func (s *FakeHCServer) sendRPCError(cl *fakeHCClient, id json.RawMessage, code int, msg string) {
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": msg},
	})
	_ = cl.sendFrame(0, HCFrameData, raw)
}

func (s *FakeHCServer) snapshotLocked() []HCTerminal {
	out := make([]HCTerminal, 0, len(s.order))
	for _, addr := range s.order {
		if t := s.terms[addr]; t != nil {
			out = append(out, *cloneHCTerminal(t))
		}
	}
	return out
}

func (s *FakeHCServer) handleRPC(cl *fakeHCClient, payload []byte) {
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
		var subParams map[string]any
		_ = json.Unmarshal(req.Params, &subParams)
		s.mu.Lock()
		s.subReqs = append(s.subReqs, subParams)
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

	case "doc.get":
		var p struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		s.docGetReqs = append(s.docGetReqs, p.Name)
		doc, ok := s.docs[p.Name]
		s.mu.Unlock()
		if ok && doc.err != nil {
			s.sendRPCError(cl, req.ID, -32000, doc.err.Error())
			return
		}
		if !ok {
			s.sendRPCResult(cl, req.ID, map[string]any{
				"version": uint64(0),
				"value":   nil,
			})
			return
		}
		if doc.hasRaw {
			s.sendRPCResult(cl, req.ID, doc.raw)
			return
		}
		s.sendRPCResult(cl, req.ID, map[string]any{
			"version": doc.version,
			"value":   doc.value,
		})

	case "doc.set":
		var params map[string]any
		_ = json.Unmarshal(req.Params, &params)
		s.mu.Lock()
		s.docSetReqs = append(s.docSetReqs, params)
		s.mu.Unlock()
		s.sendRPCError(cl, req.ID, -32000, "doc.set is forbidden")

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
		var labels map[string]string
		if rawLabels, ok := params["labels"].(map[string]any); ok {
			for k, v := range rawLabels {
				if str, ok := v.(string); ok {
					if labels == nil {
						labels = make(map[string]string, len(rawLabels))
					}
					labels[k] = str
				}
			}
		}
		keep, _ := params["keep"].(bool)
		term := &HCTerminal{
			Address: addr,
			Argv:    argv,
			Cwd:     cwd,
			State:   "live",
			Keep:    keep,
			Labels:  labels,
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
		s.BroadcastEvent(evSeq, "created", addr, termCopy)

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
		s.BroadcastEvent(evSeq, "finished", p.Terminal, map[string]any{
			"reason":    "killed",
			"exit_code": nil,
			"signal":    1,
		})
		for _, a := range attaches {
			_ = a.client.sendFrame(a.channel, HCFrameClose, []byte(`{"reason":"killed","exit_code":null,"signal":1}`))
		}

	case "terminal.read":
		var p HCReadReq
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

	case "terminal.send":
		var p HCSendReq
		_ = json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		s.sendReqs = append(s.sendReqs, p)
		t, ok := s.terms[p.Terminal]
		live := ok && hcTerminalLive(t)
		s.mu.Unlock()
		if !ok {
			s.sendRPCError(cl, req.ID, -32000, "not_found")
			return
		}
		if !live {
			s.sendRPCError(cl, req.ID, -32000, "finished")
			return
		}
		s.sendRPCResult(cl, req.ID, map[string]any{
			"turn":    uint64(1),
			"started": true,
		})

	case "terminal.keys":
		var p HCKeysReq
		_ = json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		s.keysReqs = append(s.keysReqs, p)
		t, ok := s.terms[p.Terminal]
		live := ok && hcTerminalLive(t)
		s.mu.Unlock()
		if !ok {
			s.sendRPCError(cl, req.ID, -32000, "not_found")
			return
		}
		if !live {
			s.sendRPCError(cl, req.ID, -32000, "finished")
			return
		}
		s.sendRPCResult(cl, req.ID, map[string]any{
			"turn": uint64(1),
		})

	case "terminal.interrupt":
		var p HCInterruptReq
		_ = json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		s.interruptReqs = append(s.interruptReqs, p)
		t, ok := s.terms[p.Terminal]
		live := ok && hcTerminalLive(t)
		s.mu.Unlock()
		if !ok {
			s.sendRPCError(cl, req.ID, -32000, "not_found")
			return
		}
		if !live {
			s.sendRPCError(cl, req.ID, -32000, "finished")
			return
		}
		s.sendRPCResult(cl, req.ID, map[string]any{
			"key":     "ctrl+c",
			"outcome": "stopped",
		})

	case "terminal.attach":
		var p HCAttachReq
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
		_ = cl.sendFrame(ch, HCFrameData, []byte("[unit:"+t.Address+"]"))

	default:
		s.sendRPCError(cl, req.ID, -32601, "method not found")
	}
}

func (s *FakeHCServer) handleChannelFrame(cl *fakeHCClient, ch uint32, kind uint8, payload []byte) {
	s.mu.Lock()
	att := cl.attach[ch]
	tid := ""
	if att != nil {
		tid = att.terminal
	}
	cp := append([]byte(nil), payload...)
	s.receivedFrames = append(s.receivedFrames, HCRecvFrame{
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
	case HCFrameData:
		_ = cl.sendFrame(ch, HCFrameData, append([]byte("[unit:"+att.terminal+"]"), payload...))
	case HCFrameCredit:
		if len(payload) == 4 {
			n := binary.LittleEndian.Uint32(payload)
			att.creditMu.Lock()
			att.credited += uint64(n)
			att.creditMu.Unlock()
		}
	case HCFrameClose:
		s.mu.Lock()
		delete(cl.attach, ch)
		s.attaches[att.terminal] = slices.DeleteFunc(s.attaches[att.terminal], func(x *fakeHCAttach) bool { return x == att })
		s.mu.Unlock()
	}
}

// BroadcastLine pushes raw event bytes to all subscribed event clients.
func (s *FakeHCServer) BroadcastLine(line []byte) {
	s.mu.Lock()
	subs := append([]*fakeHCClient(nil), s.evSubs...)
	s.mu.Unlock()
	for _, cl := range subs {
		if cl.evChan > 0 {
			_ = cl.sendFrame(cl.evChan, HCFrameData, line)
		}
	}
}

// BroadcastEvent pushes a JSON-RPC event notification to all subscribed clients.
func (s *FakeHCServer) BroadcastEvent(seq uint64, evType, terminal string, data any) {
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
	s.BroadcastLine(append(raw, '\n'))
}

// BroadcastMissed pushes a JSON-RPC missed snapshot notification to all subscribed clients.
func (s *FakeHCServer) BroadcastMissed(seq uint64, terms []HCTerminal) {
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "missed",
		"params": map[string]any{
			"seq":       seq,
			"terminals": terms,
		},
	})
	s.BroadcastLine(append(raw, '\n'))
}

// BroadcastDocEvent pushes a JSON-RPC "doc" event notification to all subscribed clients.
func (s *FakeHCServer) BroadcastDocEvent(seq uint64, name string, version uint64) {
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "event",
		"params": map[string]any{
			"seq":  seq,
			"type": "doc",
			"data": map[string]any{
				"name":    name,
				"version": version,
			},
		},
	})
	s.BroadcastLine(append(raw, '\n'))
}

// SetDoc configures the doc.get response for name.
func (s *FakeHCServer) SetDoc(name string, version uint64, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.docs == nil {
		s.docs = map[string]fakeHCDoc{}
	}
	s.docs[name] = fakeHCDoc{version: version, value: value}
}

// SetDocError configures doc.get for name to return an RPC error.
func (s *FakeHCServer) SetDocError(name string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.docs == nil {
		s.docs = map[string]fakeHCDoc{}
	}
	s.docs[name] = fakeHCDoc{err: err}
}

// SetDocRaw configures doc.get for name to return raw JSON as the RPC result.
func (s *FakeHCServer) SetDocRaw(name string, raw json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.docs == nil {
		s.docs = map[string]fakeHCDoc{}
	}
	s.docs[name] = fakeHCDoc{raw: append(json.RawMessage(nil), raw...), hasRaw: true}
}

// DocGetReqs returns a snapshot of document names requested via doc.get.
func (s *FakeHCServer) DocGetReqs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.docGetReqs...)
}

// DocSetCalls returns the number of doc.set RPC calls received.
func (s *FakeHCServer) DocSetCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.docSetReqs)
}

// SubscribeReqs returns a snapshot of recorded events.subscribe params.
func (s *FakeHCServer) SubscribeReqs() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.subReqs...)
}

// SetScreen sets the terminal.read response text for a terminal address.
func (s *FakeHCServer) SetScreen(terminal, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.screens == nil {
		s.screens = map[string]string{}
	}
	s.screens[terminal] = text
}

// AttachReqs returns a snapshot of recorded terminal.attach requests.
func (s *FakeHCServer) AttachReqs() []HCAttachReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]HCAttachReq(nil), s.attachReqs...)
}

// RunReqs returns a snapshot of recorded terminal.run requests.
func (s *FakeHCServer) RunReqs() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.runReqs...)
}

// ReadReqs returns a snapshot of recorded terminal.read requests.
func (s *FakeHCServer) ReadReqs() []HCReadReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]HCReadReq(nil), s.readReqs...)
}

// SendReqs returns a snapshot of recorded terminal.send requests.
func (s *FakeHCServer) SendReqs() []HCSendReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]HCSendReq(nil), s.sendReqs...)
}

// KeysReqs returns a snapshot of recorded terminal.keys requests.
func (s *FakeHCServer) KeysReqs() []HCKeysReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]HCKeysReq, len(s.keysReqs))
	for i, r := range s.keysReqs {
		r.Keys = append([]string(nil), r.Keys...)
		out[i] = r
	}
	return out
}

// InterruptReqs returns a snapshot of recorded terminal.interrupt requests.
func (s *FakeHCServer) InterruptReqs() []HCInterruptReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]HCInterruptReq(nil), s.interruptReqs...)
}

// SendToTerminal pushes a framed message to all active attaches for tid.
func (s *FakeHCServer) SendToTerminal(tid string, kind uint8, payload []byte) {
	s.mu.Lock()
	list := append([]*fakeHCAttach(nil), s.attaches[tid]...)
	s.mu.Unlock()
	for _, a := range list {
		_ = a.client.sendFrame(a.channel, kind, payload)
	}
}

// FinishTerminal marks tid finished and closes all active attaches for it.
func (s *FakeHCServer) FinishTerminal(tid string) {
	s.mu.Lock()
	if t, ok := s.terms[tid]; ok {
		t.State = "finished"
		t.Reason = "exited"
	}
	s.seq++
	evSeq := s.seq
	attaches := append([]*fakeHCAttach(nil), s.attaches[tid]...)
	s.mu.Unlock()
	s.BroadcastEvent(evSeq, "finished", tid, map[string]any{"reason": "exited"})
	for _, a := range attaches {
		_ = a.client.sendFrame(a.channel, HCFrameClose, []byte(`{"reason":"exited"}`))
	}
}

// FramesFor returns all recorded frames of the given kind.
func (s *FakeHCServer) FramesFor(kind uint8) []HCRecvFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []HCRecvFrame
	for _, f := range s.receivedFrames {
		if f.Kind == kind {
			out = append(out, f)
		}
	}
	return out
}
