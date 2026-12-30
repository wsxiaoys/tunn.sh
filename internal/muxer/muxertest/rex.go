package muxertest

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	rexControlRoute       = "/api/control"
	rexControlSubprotocol = "rex.control.v1"
	rexDataRoute          = "/api/data"
	rexDataSubprotocol    = "rex.data.terminal.v1"
	rexControlReadLimit   = 4 * 1024 * 1024
	rexSnapshotMagic      = "GHOSTSNP"
	rexSnapshotVersion    = 1
	rexSnapshotFinishTag  = 6
	rexTerminalCreator    = "com.superlogical.terminal"
)

// FakeRexBlock models one terminal block in FakeRexServer.
type FakeRexBlock struct {
	BlockID     string
	Label       string
	WindowLabel string
	CreatorName string
	Title       string
	TitleOwner  any
	Foreground  any
	Child       any
	Records     []map[string]any
	Owner       string
	FormatVT    string
}

// FakeRexSession models one session in FakeRexServer.
type FakeRexSession struct {
	SessionID string
	Label     string
	Revision  int64
	Blocks    []*FakeRexBlock
}

// FakeRexCall records one RPC received by FakeRexServer.
type FakeRexCall struct {
	ClientID string
	Method   string
	Payload  map[string]any
}

type fakeRexClient struct {
	id   string
	conn *websocket.Conn
	wmu  sync.Mutex
	seq  uint64
}

func (c *fakeRexClient) sendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return c.conn.Write(ctx, websocket.MessageText, b)
}

func (c *fakeRexClient) pushEvent(ev map[string]any) error {
	c.wmu.Lock()
	c.seq++
	seq := c.seq
	c.wmu.Unlock()
	return c.sendJSON(map[string]any{
		"type":    "event",
		"seq":     seq,
		"payload": ev,
	})
}

// FakeRexServer is an in-process Rex Unix socket WebSocket server for
// integration tests.
type FakeRexServer struct {
	SockPath      string
	ln            net.Listener
	srv           *http.Server
	acceptedConns atomic.Int64

	mu           sync.Mutex
	nextClient   int
	nextSession  int
	nextBlock    int
	nextTicket   uint64
	sessions     []*FakeRexSession
	clients      map[string]*fakeRexClient
	ticketBlocks map[[16]byte]string
	calls        []FakeRexCall
	rpcHook      func(clientID, method string, payload map[string]any) (handled bool, res any, rpcErr any)
	dataHandler  func(conn *websocket.Conn)
	newBlockIDs  []string
	newBlockIdx  int
}

// NewFakeRexServer starts a FakeRexServer on a short temp Unix socket and
// registers server cleanup on t. Callers that use muxer's global hub cache
// should also register t.Cleanup(muxer.Close) after calling this.
func NewFakeRexServer(t *testing.T) *FakeRexServer {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("rex Unix domain socket server requires Unix")
	}
	dir, err := os.MkdirTemp("/tmp", "rex-fake-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return NewFakeRexServerAt(t, filepath.Join(dir, "s.sock"))
}

// NewFakeRexServerAt starts a FakeRexServer listening on sockPath.
func NewFakeRexServerAt(t *testing.T, sockPath string) *FakeRexServer {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", filepath.Dir(sockPath), err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}

	fs := &FakeRexServer{
		SockPath:     sockPath,
		ln:           ln,
		clients:      map[string]*fakeRexClient{},
		ticketBlocks: map[[16]byte]string{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc(rexControlRoute, fs.handleControl)
	mux.HandleFunc(rexDataRoute, fs.handleData)
	fs.srv = &http.Server{
		Handler: mux,
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				fs.acceptedConns.Add(1)
			}
		},
	}
	go func() { _ = fs.srv.Serve(ln) }()

	t.Cleanup(func() {
		fs.CloseAllClients()
		_ = fs.srv.Close()
		_ = ln.Close()
	})
	return fs
}

// AcceptedConns returns the total number of raw Unix socket connections
// accepted by the fake server (including any non-WebSocket probe dials).
func (fs *FakeRexServer) AcceptedConns() int64 {
	return fs.acceptedConns.Load()
}

// CloseAllClients closes all connected control clients.
func (fs *FakeRexServer) CloseAllClients() {
	fs.mu.Lock()
	cls := make([]*fakeRexClient, 0, len(fs.clients))
	for _, c := range fs.clients {
		cls = append(cls, c)
	}
	fs.mu.Unlock()
	for _, c := range cls {
		_ = c.conn.CloseNow()
	}
}

// AddSession registers a session on the fake server.
func (fs *FakeRexServer) AddSession(s *FakeRexSession) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if s.Revision == 0 {
		s.Revision = 1
	}
	fs.sessions = append(fs.sessions, s)
}

// SetSessions replaces all registered sessions on the fake server.
func (fs *FakeRexServer) SetSessions(sessions ...*FakeRexSession) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, s := range sessions {
		if s.Revision == 0 {
			s.Revision = 1
		}
	}
	fs.sessions = append([]*FakeRexSession(nil), sessions...)
}

// SetNewBlockIDs sets deterministic IDs returned by session.new_window / session.create.
func (fs *FakeRexServer) SetNewBlockIDs(ids ...string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.newBlockIDs = append([]string(nil), ids...)
	fs.newBlockIdx = 0
}

// SetDataHandler overrides the /api/data WebSocket handler.
func (fs *FakeRexServer) SetDataHandler(fn func(conn *websocket.Conn)) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.dataHandler = fn
}

// SetRPCHook installs an optional interceptor for control RPC calls.
func (fs *FakeRexServer) SetRPCHook(fn func(clientID, method string, payload map[string]any) (bool, any, any)) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.rpcHook = fn
}

// RecordedCalls returns a snapshot of all control RPCs received.
func (fs *FakeRexServer) RecordedCalls() []FakeRexCall {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]FakeRexCall(nil), fs.calls...)
}

// ClearCalls resets the recorded RPC list.
func (fs *FakeRexServer) ClearCalls() {
	fs.mu.Lock()
	fs.calls = nil
	fs.mu.Unlock()
}

// BroadcastEvent pushes an event to all connected control clients.
func (fs *FakeRexServer) BroadcastEvent(ev map[string]any) {
	fs.mu.Lock()
	cls := make([]*fakeRexClient, 0, len(fs.clients))
	for _, c := range fs.clients {
		cls = append(cls, c)
	}
	fs.mu.Unlock()
	for _, c := range cls {
		_ = c.pushEvent(ev)
	}
}

func (fs *FakeRexServer) handleControl(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{rexControlSubprotocol},
	})
	if err != nil {
		return
	}
	c.SetReadLimit(rexControlReadLimit)
	defer c.CloseNow()
	ctx := r.Context()

	_, raw, err := c.Read(ctx)
	if err != nil {
		return
	}
	var hello struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &hello) != nil || hello.Type != "hello" {
		return
	}

	fs.mu.Lock()
	fs.nextClient++
	cid := fmt.Sprintf("client:%d", fs.nextClient)
	client := &fakeRexClient{id: cid, conn: c}
	fs.clients[cid] = client
	fs.mu.Unlock()

	defer func() {
		fs.mu.Lock()
		delete(fs.clients, cid)
		fs.mu.Unlock()
	}()

	_ = client.sendJSON(map[string]any{
		"type":                "welcome",
		"protocol":            rexControlSubprotocol,
		"api_revision":        31,
		"api_server_revision": 31,
		"client": map[string]any{
			"id": cid,
		},
	})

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
		res, rpcErr := fs.dispatch(cid, req.Method, req.Payload)
		if err := client.sendJSON(map[string]any{
			"type":    "response",
			"id":      req.ID,
			"payload": res,
			"error":   rpcErr,
		}); err != nil {
			return
		}
	}
}

func (fs *FakeRexServer) handleData(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{rexDataSubprotocol},
	})
	if err != nil {
		return
	}
	defer c.CloseNow()

	fs.mu.Lock()
	dh := fs.dataHandler
	fs.mu.Unlock()
	if dh != nil {
		dh(c)
		return
	}

	ctx := r.Context()
	_, frame, err := c.Read(ctx)
	if err != nil || len(frame) < 1 {
		return
	}
	welcome := make([]byte, 32)
	welcome[0] = 0x81
	for i := 1; i < 17; i++ {
		welcome[i] = byte(i)
	}
	const defaultNonce uint64 = 0x1122334455667788
	binary.LittleEndian.PutUint64(welcome[24:32], defaultNonce)
	if err := c.Write(ctx, websocket.MessageBinary, welcome); err != nil {
		return
	}
	snap := make([]byte, 20)
	copy(snap[:8], rexSnapshotMagic)
	binary.LittleEndian.PutUint16(snap[8:10], rexSnapshotVersion)
	binary.LittleEndian.PutUint16(snap[10:12], rexSnapshotFinishTag)
	var owner any
	if frame[0] == 0x01 && len(frame) == 17 {
		var tok [16]byte
		copy(tok[:], frame[1:17])
		fs.mu.Lock()
		if bid, ok := fs.ticketBlocks[tok]; ok {
			if _, b := fs.findBlockLocked(bid); b != nil && b.Owner != "" {
				owner = b.Owner
			}
		}
		fs.mu.Unlock()
	}
	resizePayload, _ := json.Marshal(map[string]any{
		"type":  "resize",
		"cols":  80,
		"rows":  24,
		"owner": owner,
	})
	apc := fmt.Sprintf("\x1b_rex1;%d;%s\x1b\\", defaultNonce, resizePayload)
	_ = c.Write(ctx, websocket.MessageBinary, append(snap, apc...))
	for {
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
	}
}

func (fs *FakeRexServer) findSessionLocked(idOrLabel string) *FakeRexSession {
	for _, s := range fs.sessions {
		if s.SessionID == idOrLabel || s.Label == idOrLabel {
			return s
		}
	}
	return nil
}

func (fs *FakeRexServer) findBlockLocked(blockID string) (*FakeRexSession, *FakeRexBlock) {
	for _, s := range fs.sessions {
		for _, b := range s.Blocks {
			if b.BlockID == blockID {
				return s, b
			}
		}
	}
	return nil, nil
}

func (fs *FakeRexServer) nextBlockIDLocked() string {
	if fs.newBlockIdx < len(fs.newBlockIDs) {
		id := fs.newBlockIDs[fs.newBlockIdx]
		fs.newBlockIdx++
		return id
	}
	fs.nextBlock++
	return fmt.Sprintf("block:new-%d", fs.nextBlock)
}

func (fs *FakeRexServer) dispatch(clientID, method string, payload map[string]any) (any, any) {
	fs.mu.Lock()
	fs.calls = append(fs.calls, FakeRexCall{ClientID: clientID, Method: method, Payload: payload})
	hook := fs.rpcHook
	fs.mu.Unlock()

	if hook != nil {
		if handled, res, rpcErr := hook(clientID, method, payload); handled {
			return res, rpcErr
		}
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	str := func(k string) string {
		v, _ := payload[k].(string)
		return v
	}
	creatorOrDefault := func(c string) string {
		if c != "" {
			return c
		}
		return rexTerminalCreator
	}

	switch method {
	case "session.attach_all", "session.list":
		rows := make([]map[string]any, 0, len(fs.sessions))
		for _, s := range fs.sessions {
			rows = append(rows, map[string]any{
				"session_id": s.SessionID,
				"label":      s.Label,
			})
		}
		return map[string]any{"sessions": rows}, nil

	case "session.attach":
		sid := str("session_id")
		s := fs.findSessionLocked(sid)
		if s == nil {
			return nil, map[string]any{"code": "session_not_found", "message": "not found", "status": 404}
		}
		return map[string]any{
			"client_id": clientID,
			"view":      fs.buildViewLocked(s),
		}, nil

	case "session.detach":
		return map[string]any{}, nil

	case "session.view":
		sid := str("session_id")
		s := fs.findSessionLocked(sid)
		if s == nil {
			return nil, map[string]any{"code": "session_not_found", "message": "not found", "status": 404}
		}
		return fs.buildViewLocked(s), nil

	case "session.list_blocks":
		sid := str("session_id")
		s := fs.findSessionLocked(sid)
		if s == nil {
			return nil, map[string]any{"code": "session_not_found", "message": "not found", "status": 404}
		}
		blocks := make([]map[string]any, 0, len(s.Blocks))
		for _, b := range s.Blocks {
			blocks = append(blocks, map[string]any{
				"block_id":     b.BlockID,
				"label":        b.Label,
				"creator_name": creatorOrDefault(b.CreatorName),
			})
		}
		return map[string]any{"blocks": blocks}, nil

	case "target.resolve":
		kinds, _ := payload["kinds"].([]any)
		queries, _ := payload["queries"].([]any)
		if len(kinds) == 0 || len(queries) == 0 {
			return map[string]any{"results": []any{}}, nil
		}
		kind, _ := kinds[0].(string)
		q, _ := queries[0].(string)
		switch kind {
		case "session":
			if s := fs.findSessionLocked(q); s != nil {
				return map[string]any{
					"results": []any{map[string]any{
						"status": "resolved",
						"target": map[string]any{"session_id": s.SessionID},
					}},
				}, nil
			}
		case "block":
			if s, b := fs.findBlockLocked(q); b != nil {
				return map[string]any{
					"results": []any{map[string]any{
						"status": "resolved",
						"target": map[string]any{"session_id": s.SessionID, "block_id": b.BlockID},
					}},
				}, nil
			}
		}
		return map[string]any{
			"results": []any{map[string]any{"status": "not_found", "reason": "not found"}},
		}, nil

	case "session.create":
		fs.nextSession++
		sid := fmt.Sprintf("session:created-%d", fs.nextSession)
		bid := fs.nextBlockIDLocked()
		s := &FakeRexSession{SessionID: sid, Label: "created", Revision: 1}
		var bIDs []string
		if bid != "" {
			s.Blocks = append(s.Blocks, &FakeRexBlock{BlockID: bid, Label: "shell", CreatorName: rexTerminalCreator})
			bIDs = []string{bid}
		}
		fs.sessions = append(fs.sessions, s)
		return map[string]any{
			"session_id": sid,
			"initial_windows": []any{map[string]any{
				"window_id": "window:1",
				"block_ids": bIDs,
				"revision":  1,
			}},
		}, nil

	case "session.new_window":
		sid := str("session_id")
		s := fs.findSessionLocked(sid)
		if s == nil {
			return nil, map[string]any{"code": "session_not_found", "message": "not found", "status": 404}
		}
		bid := fs.nextBlockIDLocked()
		s.Revision++
		var bIDs []string
		if bid != "" {
			s.Blocks = append(s.Blocks, &FakeRexBlock{BlockID: bid, Label: "shell", CreatorName: rexTerminalCreator})
			bIDs = []string{bid}
		}
		return map[string]any{
			"window_id": fmt.Sprintf("window:%d", s.Revision),
			"block_ids": bIDs,
			"revision":  s.Revision,
		}, nil

	case "block.close":
		sid := str("session_id")
		bid := str("block_id")
		s := fs.findSessionLocked(sid)
		if s == nil {
			return nil, map[string]any{"code": "session_not_found", "message": "not found", "status": 404}
		}
		found := false
		s.Blocks = slices.DeleteFunc(s.Blocks, func(b *FakeRexBlock) bool {
			if b.BlockID == bid {
				found = true
				return true
			}
			return false
		})
		if !found {
			return nil, map[string]any{"code": "not_found", "message": "block not found", "status": 404}
		}
		s.Revision++
		return map[string]any{"block_id": bid, "revision": s.Revision}, nil

	case "session.own_block":
		sid := str("session_id")
		mode := str("mode")
		s := fs.findSessionLocked(sid)
		if s == nil {
			return nil, map[string]any{"code": "session_not_found", "message": "not found", "status": 404}
		}
		rawIDs, _ := payload["block_ids"].([]any)
		out := make([]map[string]any, 0, len(rawIDs))
		for _, r := range rawIDs {
			bid, _ := r.(string)
			_, b := fs.findBlockLocked(bid)
			if b == nil {
				return nil, map[string]any{"code": "bad_request", "message": "block not in session", "status": 400}
			}
			if mode == "take" || b.Owner == "" {
				b.Owner = clientID
			}
			out = append(out, map[string]any{"block_id": bid, "owner": b.Owner})
		}
		return map[string]any{"blocks": out}, nil

	case "session.disown_block":
		sid := str("session_id")
		s := fs.findSessionLocked(sid)
		if s == nil {
			return nil, map[string]any{"code": "session_not_found", "message": "not found", "status": 404}
		}
		rawIDs, _ := payload["block_ids"].([]any)
		out := make([]map[string]any, 0, len(rawIDs))
		for _, r := range rawIDs {
			bid, _ := r.(string)
			_, b := fs.findBlockLocked(bid)
			if b == nil {
				return nil, map[string]any{"code": "bad_request", "message": "block not in session", "status": 400}
			}
			if b.Owner == clientID {
				b.Owner = ""
			}
			out = append(out, map[string]any{"block_id": bid, "owner": b.Owner})
		}
		return map[string]any{"blocks": out}, nil

	case "data.connect":
		fs.nextTicket++
		var tok [16]byte
		binary.LittleEndian.PutUint64(tok[:8], fs.nextTicket)
		if bid := str("block_id"); bid != "" {
			fs.ticketBlocks[tok] = bid
		}
		return map[string]any{
			"ticket":        base64.RawURLEncoding.EncodeToString(tok[:]),
			"expires_in_ms": 5000,
		}, nil

	case "com.superlogical.terminal.title":
		_, b := fs.findBlockLocked(str("block_id"))
		if b == nil {
			return nil, map[string]any{"code": "not_found", "status": 404}
		}
		res := map[string]any{"title": b.Title}
		if b.TitleOwner != nil {
			res["owner"] = b.TitleOwner
		}
		return res, nil

	case "com.superlogical.terminal.process":
		_, b := fs.findBlockLocked(str("block_id"))
		if b == nil {
			return nil, map[string]any{"code": "not_found", "status": 404}
		}
		return map[string]any{"foreground": b.Foreground, "child": b.Child}, nil

	case "com.superlogical.terminal.program_status":
		_, b := fs.findBlockLocked(str("block_id"))
		if b == nil {
			return nil, map[string]any{"code": "not_found", "status": 404}
		}
		recs := b.Records
		if recs == nil {
			recs = []map[string]any{}
		}
		return map[string]any{"records": recs}, nil

	case "com.superlogical.terminal.format":
		_, b := fs.findBlockLocked(str("block_id"))
		if b == nil {
			return nil, map[string]any{"code": "not_found", "status": 404}
		}
		return map[string]any{"content": b.FormatVT, "eof": true, "total": len(b.FormatVT)}, nil

	case "com.superlogical.terminal.resize", "com.superlogical.terminal.write":
		return map[string]any{}, nil
	}

	return nil, map[string]any{"code": "not_implemented", "message": "unknown method " + method, "status": 501}
}

func (fs *FakeRexServer) buildViewLocked(s *FakeRexSession) map[string]any {
	windows := make([]map[string]any, 0, len(s.Blocks))
	for i, b := range s.Blocks {
		creator := b.CreatorName
		if creator == "" {
			creator = rexTerminalCreator
		}
		windows = append(windows, map[string]any{
			"window_id": fmt.Sprintf("window:%d", i+1),
			"label":     b.WindowLabel,
			"layers": []any{map[string]any{
				"blocks": []any{map[string]any{
					"block_id":     b.BlockID,
					"label":        b.Label,
					"creator_name": creator,
				}},
			}},
		})
	}
	return map[string]any{
		"revision":   s.Revision,
		"session_id": s.SessionID,
		"label":      s.Label,
		"windows":    windows,
	}
}
