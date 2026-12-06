package node

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// readRexFixture reads a verbatim capture from testdata/rex/.
func readRexFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "rex", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

// withEnviron replaces environ for the duration of the test.
func withEnviron(t *testing.T, env []string) {
	t.Helper()
	prev := environ
	environ = func() []string { return env }
	t.Cleanup(func() { environ = prev })
}

type fakeRexBlock struct {
	BlockID     string
	Label       string
	WindowLabel string
	CreatorName string
	Title       string
	TitleOwner  *rexTitleOwner
	Foreground  *rexSnapshotProcess
	Child       *rexSnapshotProcess
	Records     []map[string]any
	Owner       string
	FormatVT    string
}

type fakeRexSession struct {
	SessionID string
	Label     string
	Revision  int64
	Blocks    []*fakeRexBlock
}

type fakeRexCall struct {
	ClientID string
	Method   string
	Payload  map[string]any
}

type fakeRexClient struct {
	id    string
	conn  *websocket.Conn
	wmu   sync.Mutex
	seq   uint64
	hello rexControlHelloMsg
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

// fakeRexServer is an in-process Rex Unix socket WebSocket server for unit
// testing rexControl, rexHub, rexMuxer, and rexStream without forking rex.
type fakeRexServer struct {
	sockPath string
	ln       net.Listener
	srv      *http.Server

	mu            sync.Mutex
	nextClient    int
	nextSession   int
	nextBlock     int
	sessions      []*fakeRexSession
	clients       map[string]*fakeRexClient
	calls         []fakeRexCall
	rpcHook       func(clientID, method string, payload map[string]any) (handled bool, res any, rpcErr any)
	dataHandler   func(conn *websocket.Conn)
	newBlockIDs   []string
	newBlockIdx   int
	returnEmptyID bool
}

func newFakeRexServer(t *testing.T) *fakeRexServer {
	t.Helper()
	// Keep socket path short (<104 bytes).
	dir, err := os.MkdirTemp("/tmp", "rex-fake-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return newFakeRexServerAt(t, filepath.Join(dir, "s.sock"))
}

func newFakeRexServerAt(t *testing.T, sockPath string) *fakeRexServer {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", filepath.Dir(sockPath), err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}

	fs := &fakeRexServer{
		sockPath: sockPath,
		ln:       ln,
		clients:  map[string]*fakeRexClient{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc(rexControlRoute, fs.handleControl)
	mux.HandleFunc(rexDataRoute, fs.handleData)
	fs.srv = &http.Server{Handler: mux}
	go func() { _ = fs.srv.Serve(ln) }()

	t.Cleanup(func() {
		closeRexHub(sockPath)
		fs.closeAllClients()
		_ = fs.srv.Close()
		_ = ln.Close()
	})
	return fs
}

func (fs *fakeRexServer) closeAllClients() {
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

func (fs *fakeRexServer) addSession(s *fakeRexSession) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if s.Revision == 0 {
		s.Revision = 1
	}
	fs.sessions = append(fs.sessions, s)
}

func (fs *fakeRexServer) recordedCalls() []fakeRexCall {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]fakeRexCall(nil), fs.calls...)
}

func (fs *fakeRexServer) clearCalls() {
	fs.mu.Lock()
	fs.calls = nil
	fs.mu.Unlock()
}

func (fs *fakeRexServer) broadcastEvent(ev map[string]any) {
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

func (fs *fakeRexServer) handleControl(w http.ResponseWriter, r *http.Request) {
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
	var hello rexControlHelloMsg
	if json.Unmarshal(raw, &hello) != nil || hello.Type != "hello" {
		return
	}

	fs.mu.Lock()
	fs.nextClient++
	cid := fmt.Sprintf("client:%d", fs.nextClient)
	client := &fakeRexClient{id: cid, conn: c, hello: hello}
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

func (fs *fakeRexServer) handleData(w http.ResponseWriter, r *http.Request) {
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

	// Default minimal data handler: read 0x01 HELLO, send 0x81 WELCOME + empty
	// GHOSTSNP FINISH + resize APC, then wait for client close.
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
	apc := fmt.Sprintf("\x1b_rex1;%d;{\"type\":\"resize\",\"cols\":80,\"rows\":24,\"owner\":null}\x1b\\", defaultNonce)
	_ = c.Write(ctx, websocket.MessageBinary, append(snap, apc...))
	for {
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
	}
}

func (fs *fakeRexServer) findSessionLocked(idOrLabel string) *fakeRexSession {
	for _, s := range fs.sessions {
		if s.SessionID == idOrLabel || s.Label == idOrLabel {
			return s
		}
	}
	return nil
}

func (fs *fakeRexServer) findBlockLocked(blockID string) (*fakeRexSession, *fakeRexBlock) {
	for _, s := range fs.sessions {
		for _, b := range s.Blocks {
			if b.BlockID == blockID {
				return s, b
			}
		}
	}
	return nil, nil
}

func (fs *fakeRexServer) nextBlockIDLocked() string {
	if fs.returnEmptyID {
		return ""
	}
	if fs.newBlockIdx < len(fs.newBlockIDs) {
		id := fs.newBlockIDs[fs.newBlockIdx]
		fs.newBlockIdx++
		return id
	}
	fs.nextBlock++
	return fmt.Sprintf("block:new-%d", fs.nextBlock)
}

func (fs *fakeRexServer) dispatch(clientID, method string, payload map[string]any) (any, any) {
	fs.mu.Lock()
	fs.calls = append(fs.calls, fakeRexCall{ClientID: clientID, Method: method, Payload: payload})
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
				"creator_name": firstNonEmpty(b.CreatorName, rexTerminalCreator),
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
		s := &fakeRexSession{SessionID: sid, Label: "created", Revision: 1}
		var bIDs []string
		if bid != "" {
			s.Blocks = append(s.Blocks, &fakeRexBlock{BlockID: bid, Label: "shell", CreatorName: rexTerminalCreator})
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
			s.Blocks = append(s.Blocks, &fakeRexBlock{BlockID: bid, Label: "shell", CreatorName: rexTerminalCreator})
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
		s.Blocks = slices.DeleteFunc(s.Blocks, func(b *fakeRexBlock) bool {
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
		rawTicket := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
		return map[string]any{
			"ticket":        base64.RawURLEncoding.EncodeToString(rawTicket),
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

func (fs *fakeRexServer) buildViewLocked(s *fakeRexSession) map[string]any {
	windows := make([]map[string]any, 0, len(s.Blocks))
	for i, b := range s.Blocks {
		windows = append(windows, map[string]any{
			"window_id": fmt.Sprintf("window:%d", i+1),
			"label":     b.WindowLabel,
			"layers": []any{map[string]any{
				"blocks": []any{map[string]any{
					"block_id":     b.BlockID,
					"label":        b.Label,
					"creator_name": firstNonEmpty(b.CreatorName, rexTerminalCreator),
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

// loadRexSnapshotFixture populates fs from testdata/rex/rex_do_snapshot.json.
func loadRexSnapshotFixture(t *testing.T, fs *fakeRexServer) {
	t.Helper()
	raw := readRexFixture(t, "rex_do_snapshot.json")
	var parsed struct {
		Sessions []struct {
			SessionID string `json:"session_id"`
			Blocks    []struct {
				BlockID string          `json:"block_id"`
				Label   string          `json:"label"`
				Records json.RawMessage `json:"records"`
			} `json:"blocks"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parse rex_do_snapshot.json: %v", err)
	}
	for _, s := range parsed.Sessions {
		sess := &fakeRexSession{SessionID: s.SessionID, Label: "fixture"}
		for _, b := range s.Blocks {
			var recs []map[string]any
			_ = json.Unmarshal(b.Records, &recs)
			sess.Blocks = append(sess.Blocks, &fakeRexBlock{
				BlockID:     b.BlockID,
				Label:       b.Label,
				CreatorName: rexTerminalCreator,
				Records:     recs,
			})
		}
		fs.addSession(sess)
	}
}

// TestRexProviderRegistry pins rex's registration as a speak-a-core provider,
// its AttachCmd (intercepted via protoSource), and its nesting-env stripping.
func TestRexProviderRegistry(t *testing.T) {
	var found *muxProvider
	for i := range muxers {
		if muxers[i].Name() == "rex" {
			found = &muxers[i]
			break
		}
	}
	if found == nil {
		t.Fatal("rex provider not registered in muxers")
	}
	if found.kind != kindSpeakCore {
		t.Errorf("rex kind = %q, want %q", found.kind, kindSpeakCore)
	}
	if got := found.AttachCmd(); got != "rex attach" {
		t.Errorf("rex AttachCmd = %q, want %q", got, "rex attach")
	}
	if asProtoSource(*found) == nil {
		t.Error("rexMuxer does not implement protoSource")
	}
	if got := found.ChildEnv(); got != nil {
		t.Errorf("rex ChildEnv = %v, want nil", got)
	}
	if got := found.Cwd(context.Background(), muxQuery{}); got != "" {
		t.Errorf("rex Cwd = %q, want empty", got)
	}
	for _, k := range []string{"REX_SERVER", "REX_BLOCK", "REX_ANYTHING"} {
		if !found.StripEnv(k) || !nestingEnv(k) {
			t.Errorf("nestingEnv/StripEnv(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"PATH", "HOME", "HC_SCOPE"} {
		if found.StripEnv(k) {
			t.Errorf("rex.StripEnv(%q) = true, want false", k)
		}
	}
}

// TestRexTabsFixtures drives rexMuxer.Tabs over rexHub with the fixture data
// from rex_do_snapshot.json, verifying zero CLI forks, flat block listing
// (empty Workspace), title from label, Active following q.unit, OSC 7501 status
// decoding, and cached subsequent Tabs calls without re-fetching RPCs.
func TestRexTabsFixtures(t *testing.T) {
	fs := newFakeRexServer(t)
	loadRexSnapshotFixture(t, fs)
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("unexpected CLI subprocess: %s %v", name, args)
		return nil, errors.New("unexpected subprocess")
	})

	const workerID = "block:01a246b0-2f0d-7f1e-8452-29cc9f5e1fe9"
	tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{unit: workerID})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if cwd != "" {
		t.Errorf("cwd = %q, want empty", cwd)
	}
	if len(tabs) != 4 {
		t.Fatalf("len(tabs) = %d, want 4: %+v", len(tabs), tabs)
	}

	wantOrder := []struct {
		id     string
		label  string
		active bool
		status *AgentStatus
	}{
		{
			id:     "block:01a246b0-2e4e-7c01-b9c6-2380b27b44dd",
			label:  "shell",
			active: false,
			status: nil,
		},
		{
			id:     "block:01a246b0-2e8c-7998-9fd4-d75018a0bf58",
			label:  "working",
			active: false,
			status: &AgentStatus{State: "working", Kind: "", Msg: "Syncing files", Since: "2026-12-05T14:51:21Z"},
		},
		{
			id:     "block:01a246b0-2eca-705d-aac4-8b508feae7b8",
			label:  "blocked",
			active: false,
			status: &AgentStatus{State: "blocked", Kind: "permission", Msg: "approve Write: /tmp/rex-fixture.txt", Since: "2026-12-05T14:51:21Z"},
		},
		{
			id:     workerID,
			label:  "worker",
			active: true,
			status: nil,
		},
	}

	for i, w := range wantOrder {
		tab := tabs[i]
		if tab.ID != w.id {
			t.Errorf("tab[%d].ID = %q, want %q", i, tab.ID, w.id)
		}
		if tab.Title != w.label {
			t.Errorf("tab[%d].Title = %q, want %q", i, tab.Title, w.label)
		}
		if tab.Workspace != "" {
			t.Errorf("tab[%d].Workspace = %q, want empty", i, tab.Workspace)
		}
		if tab.Active != w.active {
			t.Errorf("tab[%d] (%s) Active = %v, want %v", i, w.label, tab.Active, w.active)
		}
		if w.status == nil {
			if tab.Status != nil {
				t.Errorf("tab[%d] (%s) Status = %+v, want nil", i, w.label, tab.Status)
			}
		} else if tab.Status == nil || *tab.Status != *w.status {
			t.Errorf("tab[%d] (%s) Status = %+v, want %+v", i, w.label, tab.Status, *w.status)
		}
	}

	// Second Tabs call should be served directly from rexHub cache with zero RPCs.
	fs.clearCalls()
	tabs2, _, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{unit: workerID})
	if err != nil {
		t.Fatalf("second Tabs err = %v", err)
	}
	if !reflect.DeepEqual(tabs, tabs2) {
		t.Fatalf("cached Tabs differ:\n  1: %+v\n  2: %+v", tabs, tabs2)
	}
	if got := fs.recordedCalls(); len(got) != 0 {
		t.Errorf("second Tabs issued %d RPCs (%v), want 0 (cached)", len(got), got)
	}
}

// TestRexTabsFallbacks verifies connection error propagation and empty session/
// block lists over rexHub.
func TestRexTabsFallbacks(t *testing.T) {
	t.Run("missing socket returns error", func(t *testing.T) {
		withEnviron(t, []string{"REX_SERVER=unix://" + filepath.Join(t.TempDir(), "missing.sock")})
		if _, _, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{}); err == nil {
			t.Fatal("Tabs succeeded when socket missing, want error")
		}
	})

	t.Run("zero sessions yields nil tabs", func(t *testing.T) {
		fs := newFakeRexServer(t)
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})
		tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
		if err != nil || tabs != nil || cwd != "" {
			t.Errorf("Tabs = (%+v, %q, %v), want (nil, \"\", nil)", tabs, cwd, err)
		}
	})

	t.Run("session with zero blocks yields nil tabs", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{SessionID: "session:empty", Label: "empty"})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})
		tabs, cwd, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
		if err != nil || tabs != nil || cwd != "" {
			t.Errorf("Tabs = (%+v, %q, %v), want (nil, \"\", nil)", tabs, cwd, err)
		}
	})
}

// TestRexHubEventsAndReconnect verifies that rexHub updates its cached state
// incrementally from server events (session_created, block_created,
// program_status_changed, program_status_removed, title_changed,
// process_changed, block_closed, session_destroyed), refreshes fully on
// event_dropped, and automatically reconnects after a server drop.
func TestRexHubEventsAndReconnect(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "proj-a")
	if err := os.Mkdir(dirA, 0o755); err != nil {
		t.Fatal(err)
	}

	fs := newFakeRexServer(t)
	fs.addSession(&fakeRexSession{
		SessionID: "session:1",
		Label:     "main",
		Blocks: []*fakeRexBlock{
			{BlockID: "block:1", Label: "shell", WindowLabel: "Window 11111111"},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})
	ctx := context.Background()

	// Initial sync.
	tabs, _, err := (rexMuxer{}).Tabs(ctx, muxQuery{})
	if err != nil || len(tabs) != 1 || tabs[0].ID != "block:1" || tabs[0].Title != "shell" {
		t.Fatalf("initial Tabs = (%+v, %v), want 1 tab block:1", tabs, err)
	}

	// Incremental block events: title_changed, process_changed, program_status_changed (zero RPCs!).
	fs.clearCalls()
	fs.broadcastEvent(map[string]any{
		"type": "session_event",
		"payload": map[string]any{
			"session_id": "session:1",
			"event": map[string]any{
				"type": "block_event",
				"payload": map[string]any{
					"block_id":     "block:1",
					"creator_name": rexTerminalCreator,
					"name":         "title_changed",
					"payload":      map[string]any{"title": "nvim main.go"},
				},
			},
		},
	})
	fs.broadcastEvent(map[string]any{
		"type": "session_event",
		"payload": map[string]any{
			"session_id": "session:1",
			"event": map[string]any{
				"type": "block_event",
				"payload": map[string]any{
					"block_id":     "block:1",
					"creator_name": rexTerminalCreator,
					"name":         "process_changed",
					"payload": map[string]any{
						"generation": 1,
						"foreground": map[string]any{"name": "nvim", "cwd": dirA},
					},
				},
			},
		},
	})
	fs.broadcastEvent(map[string]any{
		"type": "session_event",
		"payload": map[string]any{
			"session_id": "session:1",
			"event": map[string]any{
				"type": "block_event",
				"payload": map[string]any{
					"block_id":     "block:1",
					"creator_name": rexTerminalCreator,
					"name":         "program_status_changed",
					"payload": map[string]any{
						"id":     "",
						"reason": "report",
						"record": map[string]any{"state": "blocked", "kind": "permission", "msg": "Allow edit?"},
					},
				},
			},
		},
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tabs, cwd, err := muxerTabs(ctx, rexMuxer{}, muxQuery{unit: "block:1", needCwd: true})
		if err == nil && len(tabs) == 1 && tabs[0].Title == "nvim main.go" && cwd == dirA && tabs[0].Status != nil && tabs[0].Status.State == "blocked" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	tabs, cwd, err := muxerTabs(ctx, rexMuxer{}, muxQuery{unit: "block:1", needCwd: true})
	if err != nil || len(tabs) != 1 || tabs[0].Title != "nvim main.go" || cwd != dirA || tabs[0].Status == nil || tabs[0].Status.State != "blocked" {
		t.Fatalf("after incremental events: tabs=%+v cwd=%q err=%v", tabs, cwd, err)
	}
	if calls := fs.recordedCalls(); len(calls) != 0 {
		t.Errorf("incremental block events triggered %d unexpected RPCs: %v", len(calls), calls)
	}

	// program_status_removed clears status without RPCs.
	fs.broadcastEvent(map[string]any{
		"type": "session_event",
		"payload": map[string]any{
			"session_id": "session:1",
			"event": map[string]any{
				"type": "block_event",
				"payload": map[string]any{
					"block_id":     "block:1",
					"creator_name": rexTerminalCreator,
					"name":         "program_status_removed",
					"payload":      map[string]any{"ids": []string{""}, "reason": "clear"},
				},
			},
		},
	})
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tabs, _, _ = (rexMuxer{}).Tabs(ctx, muxQuery{})
		if len(tabs) == 1 && tabs[0].Status == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(tabs) != 1 || tabs[0].Status != nil {
		t.Fatalf("status after program_status_removed = %+v, want nil", tabs)
	}

	// session_created + block_closed + session_destroyed.
	fs.addSession(&fakeRexSession{
		SessionID: "session:2",
		Label:     "extra",
		Blocks: []*fakeRexBlock{
			{BlockID: "block:2", Label: "runner"},
		},
	})
	fs.broadcastEvent(map[string]any{
		"type":    "session_created",
		"payload": map[string]any{"session": map[string]any{"session_id": "session:2", "label": "extra"}},
	})
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tabs, _, _ = (rexMuxer{}).Tabs(ctx, muxQuery{})
		if len(tabs) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(tabs) != 2 || tabs[1].ID != "block:2" || tabs[1].Title != "runner" {
		t.Fatalf("tabs after session_created = %+v, want 2 tabs with block:2", tabs)
	}

	fs.broadcastEvent(map[string]any{
		"type":    "session_destroyed",
		"payload": map[string]any{"session_id": "session:2"},
	})
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tabs, _, _ = (rexMuxer{}).Tabs(ctx, muxQuery{})
		if len(tabs) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(tabs) != 1 || tabs[0].ID != "block:1" {
		t.Fatalf("tabs after session_destroyed = %+v, want only block:1", tabs)
	}

	// Simulate server dropping the control connection and updating server state:
	// rexHub must auto-reconnect and refresh cleanly on the next Tabs call.
	fs.mu.Lock()
	fs.sessions = []*fakeRexSession{
		{
			SessionID: "session:1",
			Label:     "main",
			Revision:  5,
			Blocks: []*fakeRexBlock{
				{BlockID: "block:reconnected", Label: "fresh"},
			},
		},
	}
	fs.mu.Unlock()
	fs.closeAllClients()

	// Wait briefly for hub's readLoop to observe disconnect.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tabs, _, err = (rexMuxer{}).Tabs(ctx, muxQuery{})
		if err == nil && len(tabs) == 1 && tabs[0].ID == "block:reconnected" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil || len(tabs) != 1 || tabs[0].ID != "block:reconnected" || tabs[0].Title != "fresh" {
		t.Fatalf("after reconnect: tabs=%+v err=%v, want block:reconnected", tabs, err)
	}
}

// TestRexHostEnvRecognition verifies activeMuxer recognises rex via its host
// environment markers (REX_SERVER / REX_BLOCK) and returns nil otherwise.
func TestRexHostEnvRecognition(t *testing.T) {
	ctx := context.Background()

	for _, env := range [][]string{
		{"PATH=/usr/bin", "REX_SERVER=unix:///tmp/rex.sock"},
		{"PATH=/usr/bin", "REX_BLOCK=block:123"},
		{"REX_SERVER=unix:///tmp/rex.sock", "REX_BLOCK=block:123"},
	} {
		withEnviron(t, env)
		m := activeMuxer(ctx, muxQuery{})
		if m == nil || m.Name() != "rex" {
			t.Errorf("activeMuxer(env=%v) = %v, want rex", env, m)
		}
	}

	for _, env := range [][]string{
		nil,
		{},
		{"PATH=/usr/bin", "HOME=/home/user", "HC_SCOPE=default"},
		{"PATH=/usr/bin", "REX_SERVER="},
		{"PATH=/usr/bin", "REX_BLOCK="},
		{"REX_SERVER=", "REX_BLOCK="},
	} {
		withEnviron(t, env)
		if m := activeMuxer(ctx, muxQuery{}); m != nil {
			t.Errorf("activeMuxer(env=%v) = %v, want nil", env, m)
		}
	}
}

// TestRexSnapshotFoldsAllRecords verifies that Tabs folds across ALL records on
// a block using higherStatus so a later blocked record is never hidden behind
// an earlier lower-priority record.
func TestRexSnapshotFoldsAllRecords(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.addSession(&fakeRexSession{
		SessionID: "session:1",
		Blocks: []*fakeRexBlock{
			{
				BlockID: "block:1",
				Label:   "agent",
				Records: []map[string]any{
					{"id": "", "state": "working", "msg": "Compiling"},
					{"id": "child", "state": "blocked", "kind": "permission", "msg": "Allow rm -rf?"},
				},
			},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

	tabs, _, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
	if err != nil || len(tabs) != 1 {
		t.Fatalf("Tabs = (%+v, %v), want 1 tab", tabs, err)
	}
	want := AgentStatus{State: "blocked", Kind: "permission", Msg: "Allow rm -rf?"}
	if tabs[0].Status == nil || *tabs[0].Status != want {
		t.Fatalf("Status = %+v, want %+v", tabs[0].Status, want)
	}
}

// TestRexTabsDeterministic verifies that consecutive Tabs calls on the same
// state produce identical tabs and identical observer agent snapshots, so
// unchanged polls publish nothing new.
func TestRexTabsDeterministic(t *testing.T) {
	fs := newFakeRexServer(t)
	loadRexSnapshotFixture(t, fs)
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

	tabs1, _, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
	if err != nil {
		t.Fatalf("first Tabs err = %v", err)
	}
	tabs2, _, err := (rexMuxer{}).Tabs(context.Background(), muxQuery{})
	if err != nil {
		t.Fatalf("second Tabs err = %v", err)
	}
	if !reflect.DeepEqual(tabs1, tabs2) {
		t.Fatalf("consecutive Tabs differ:\n  1: %+v\n  2: %+v", tabs1, tabs2)
	}

	obs := newAgentObserver("rex attach", nil, nil)
	now := time.Date(2026, 12, 5, 14, 51, 21, 0, time.UTC)
	obs.now = func() time.Time { return now }
	snap1 := obs.buildSnapshot(tabs1)
	now = now.Add(3 * time.Second)
	snap2 := obs.buildSnapshot(tabs2)
	if !slices.Equal(snap1, snap2) {
		t.Fatalf("consecutive snapshots differ:\n  1: %+v\n  2: %+v", snap1, snap2)
	}
}

// TestRexSampleBudget verifies that only rex declares a custom sampleBudgeter
// capability and that agentObserver.sampleBudget resolves it per active muxer.
func TestRexSampleBudget(t *testing.T) {
	withEnviron(t, nil)

	for _, p := range muxers {
		_, ok := p.Muxer.(sampleBudgeter)
		if p.Name() == "rex" {
			if !ok {
				t.Error("rexMuxer does not implement sampleBudgeter")
			}
		} else if ok {
			t.Errorf("provider %q unexpectedly implements sampleBudgeter", p.Name())
		}
	}

	if got := muxerSampleBudget(rexMuxer{}); got != rexSampleBudget {
		t.Errorf("muxerSampleBudget(rexMuxer) = %v, want %v", got, rexSampleBudget)
	}
	if rexSampleBudget <= stateTimeout || rexSampleBudget > 10*time.Second {
		t.Errorf("rexSampleBudget = %v, want within (%v, 10s]", rexSampleBudget, stateTimeout)
	}
	if got := muxerSampleBudget(herdrMuxer{}); got != stateTimeout {
		t.Errorf("muxerSampleBudget(herdrMuxer) = %v, want %v", got, stateTimeout)
	}

	ctx := context.Background()
	if got := newAgentObserver("rex attach", nil, nil).sampleBudget(ctx); got != rexSampleBudget {
		t.Errorf("rex observer sampleBudget = %v, want %v", got, rexSampleBudget)
	}
	if got := newAgentObserver("herdr", nil, nil).sampleBudget(ctx); got != stateTimeout {
		t.Errorf("herdr observer sampleBudget = %v, want %v", got, stateTimeout)
	}
}

// TestRexIncludedInShellPicker verifies rex is offered as a --shell row in the
// install picker alongside hc.
func TestRexIncludedInShellPicker(t *testing.T) {
	choices := shellChoices()
	sawRex, sawHC := false, false
	for _, c := range choices {
		if c.label == "rex" {
			sawRex = true
			if c.value != "rex attach" {
				t.Errorf("rex shellChoice value = %q, want %q", c.value, "rex attach")
			}
		}
		if c.label == "hc" {
			sawHC = true
		}
	}
	if !sawRex {
		t.Error("shellChoices() missing rex")
	}
	if !sawHC {
		t.Error("shellChoices() missing hc")
	}
}

// TestRexTabActions verifies SelectTab (identity, no RPC/subprocess),
// session-scoped NewTab via session.new_window (with focus=false, harness
// command, and empty-ID fallback), and CloseTab via block.close.
func TestRexTabActions(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.addSession(&fakeRexSession{
		SessionID: "session:demo",
		Label:     "demo",
		Blocks: []*fakeRexBlock{
			{BlockID: "block:1", Label: "shell"},
			{BlockID: "block:2", Label: "other"},
		},
	})
	fs.newBlockIDs = []string{"block:new-1", "block:new-2", "block:new-3", ""}
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("unexpected CLI subprocess: %s %v", name, args)
		return nil, errors.New("unexpected subprocess")
	})

	ctx := context.Background()
	rex := term{shell: "rex attach -s session:demo", unit: "block:1"}

	// SelectTab is identity and makes no RPCs or subprocesses.
	next, err := muxerTabAction(ctx, rex, tabRequest{Action: "select", ID: "block:2"})
	if err != nil || next != "block:2" {
		t.Fatalf("select = (%q, %v), want (block:2, nil)", next, err)
	}
	if len(fs.recordedCalls()) != 0 {
		t.Errorf("select made RPCs: %v", fs.recordedCalls())
	}

	// NewTab with empty harness opens a plain shell window via session.new_window.
	next, err = muxerTabAction(ctx, rex, tabRequest{Action: "new", Cwd: "not-a-dir"})
	if err != nil || next != "block:new-1" {
		t.Fatalf("new plain = (%q, %v), want (block:new-1, nil)", next, err)
	}

	// NewTab with harnesses passes options.command=[cmd].
	for _, tc := range []struct{ harness, wantCmd, wantUnit string }{
		{"claude", "claude", "block:new-2"},
		{"antigravity", "agy", "block:new-3"},
	} {
		fs.clearCalls()
		next, err = muxerTabAction(ctx, rex, tabRequest{Action: "new", Workspace: "ignored", Harness: tc.harness})
		if err != nil || next != tc.wantUnit {
			t.Fatalf("new %s = (%q, %v), want (%q, nil)", tc.harness, next, err, tc.wantUnit)
		}
		var foundNewWin *fakeRexCall
		for i := range fs.recordedCalls() {
			c := fs.recordedCalls()[i]
			if c.Method == "session.new_window" {
				foundNewWin = &c
				break
			}
		}
		if foundNewWin == nil {
			t.Fatalf("new %s did not call session.new_window", tc.harness)
		}
		if foundNewWin.Payload["focus"] != false || foundNewWin.Payload["session_id"] != "session:demo" {
			t.Errorf("new %s payload = %+v, want session_id=session:demo focus=false", tc.harness, foundNewWin.Payload)
		}
		layout, _ := foundNewWin.Payload["layout"].(map[string]any)
		blk, _ := layout["block"].(map[string]any)
		opts, _ := blk["options"].(map[string]any)
		cmdSlice, _ := opts["command"].([]any)
		if len(cmdSlice) != 1 || cmdSlice[0] != tc.wantCmd {
			t.Errorf("new %s options.command = %+v, want [%q]", tc.harness, cmdSlice, tc.wantCmd)
		}
	}

	// NewTab falls back to q.unit when server response carries no block ID.
	next, err = muxerTabAction(ctx, rex, tabRequest{Action: "new"})
	if err != nil || next != "block:1" {
		t.Fatalf("new fallback = (%q, %v), want (block:1, nil)", next, err)
	}

	// CloseTab of a non-active block calls block.close and preserves q.unit.
	fs.clearCalls()
	next, err = muxerTabAction(ctx, rex, tabRequest{Action: "close", ID: "block:2"})
	if err != nil || next != "block:1" {
		t.Fatalf("close non-active = (%q, %v), want (block:1, nil)", next, err)
	}
	var closedBlock bool
	for _, c := range fs.recordedCalls() {
		if c.Method == "block.close" && c.Payload["session_id"] == "session:demo" && c.Payload["block_id"] == "block:2" {
			closedBlock = true
		}
	}
	if !closedBlock {
		t.Errorf("expected block.close(session:demo, block:2); calls=%v", fs.recordedCalls())
	}

	// Unknown harness fails before any RPC.
	fs.clearCalls()
	if _, err := muxerTabAction(ctx, rex, tabRequest{Action: "new", Harness: "gpt"}); err == nil {
		t.Error("rex accepted an unknown harness")
	}
	if len(fs.recordedCalls()) != 0 {
		t.Errorf("unknown harness issued RPCs: %v", fs.recordedCalls())
	}
}

// TestRexCloseTabNeighbourSelection verifies CloseTab returns the surviving
// neighbour when closing the active block, returns "" when closing the last
// block, and falls back across sessions when unscoped.
func TestRexCloseTabNeighbourSelection(t *testing.T) {
	ctx := context.Background()

	t.Run("scoped session picks neighbour", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{
			SessionID: "session:demo",
			Blocks: []*fakeRexBlock{
				{BlockID: "block:1"},
				{BlockID: "block:2"},
				{BlockID: "block:3"},
			},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		rex := term{shell: "rex attach -s session:demo", unit: "block:1"}
		next, err := muxerTabAction(ctx, rex, tabRequest{Action: "close", ID: "block:1"})
		if err != nil || next != "block:2" {
			t.Fatalf("close active = (%q, %v), want (block:2, nil)", next, err)
		}
	})

	t.Run("closing last block returns empty", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{
			SessionID: "session:demo",
			Blocks:    []*fakeRexBlock{{BlockID: "block:only"}},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		rex := term{shell: "rex attach -s session:demo", unit: "block:only"}
		next, err := muxerTabAction(ctx, rex, tabRequest{Action: "close", ID: "block:only"})
		if err != nil || next != "" {
			t.Fatalf("close last = (%q, %v), want (\"\", nil)", next, err)
		}
	})

	t.Run("unscoped multi-session falls back to surviving session block", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{
			SessionID: "session:1",
			Blocks:    []*fakeRexBlock{{BlockID: "block:1"}},
		})
		fs.addSession(&fakeRexSession{
			SessionID: "session:2",
			Blocks:    []*fakeRexBlock{{BlockID: "block:2"}},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		rex := term{shell: "rex attach", unit: "block:1"}
		next, err := muxerTabAction(ctx, rex, tabRequest{Action: "close", ID: "block:1"})
		if err != nil || next != "block:2" {
			t.Fatalf("close cross-session = (%q, %v), want (block:2, nil)", next, err)
		}
	})
}

// TestRexNewTabZeroSessions verifies NewTab calls session.create when rex has
// no sessions yet and returns the initial window's created block ID.
func TestRexNewTabZeroSessions(t *testing.T) {
	fs := newFakeRexServer(t)
	fs.newBlockIDs = []string{"block:init-1"}
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

	ctx := context.Background()
	rex := term{shell: "rex attach"}

	next, err := muxerTabAction(ctx, rex, tabRequest{Action: "new", Harness: "claude"})
	if err != nil || next != "block:init-1" {
		t.Fatalf("new claude = (%q, %v), want (block:init-1, nil)", next, err)
	}
	var sawCreate bool
	for _, c := range fs.recordedCalls() {
		if c.Method == "session.create" {
			sawCreate = true
		}
	}
	if !sawCreate {
		t.Fatalf("expected session.create RPC; calls=%v", fs.recordedCalls())
	}
}

// TestRexEnsureAttachUnit verifies rexMuxer.ensureAttachUnit over rexHub:
// creates an unfocused window when the target session has zero blocks, creates
// a session via session.create when zero sessions exist, and creates nothing
// when the target session already has a block.
func TestRexEnsureAttachUnit(t *testing.T) {
	t.Run("explicit empty session creates window even when another session has blocks", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{SessionID: "session:empty", Label: "empty"})
		fs.addSession(&fakeRexSession{
			SessionID: "session:other",
			Blocks:    []*fakeRexBlock{{BlockID: "block:other"}},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "rex attach -s session:empty"})
		if err != nil || got != "" {
			t.Errorf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		var sawNewWin bool
		for _, c := range fs.recordedCalls() {
			if c.Method == "session.new_window" && c.Payload["session_id"] == "session:empty" && c.Payload["focus"] == false {
				sawNewWin = true
			}
		}
		if !sawNewWin {
			t.Errorf("expected session.new_window(session:empty, focus=false); calls=%v", fs.recordedCalls())
		}
	})

	t.Run("zero sessions creates session via session.create", func(t *testing.T) {
		fs := newFakeRexServer(t)
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "rex attach"})
		if err != nil || got != "" {
			t.Errorf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		var sawCreate bool
		for _, c := range fs.recordedCalls() {
			if c.Method == "session.create" {
				sawCreate = true
			}
		}
		if !sawCreate {
			t.Errorf("expected session.create; calls=%v", fs.recordedCalls())
		}
	})

	t.Run("explicit session with existing block does not create", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{
			SessionID: "session:demo",
			Blocks:    []*fakeRexBlock{{BlockID: "block:1", Label: "shell"}},
		})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "rex attach -s session:demo"})
		if err != nil || got != "" {
			t.Errorf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		for _, c := range fs.recordedCalls() {
			if c.Method == "session.new_window" || c.Method == "session.create" {
				t.Errorf("unexpected create RPC %s", c.Method)
			}
		}
	})
}

// TestRexBlockTitlePriority verifies the unified tab title chain for rex
// blocks: custom block label > cleaned meaningful terminal OSC title (skipping
// stale shell-owned titles) > custom window label > canonical harness or
// foreground/child process label > raw label > block ID, ignoring Rex's
// default "shell", "Block <8-hex>", and "Window <8-hex>" labels.
func TestRexBlockTitlePriority(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cases := []struct {
		name string
		row  rexSnapshotBlock
		want string
	}{
		{
			name: "custom block label wins over title, window, and process",
			row: rexSnapshotBlock{
				BlockID:     "block:1",
				Label:       "api",
				WindowLabel: "backend",
				Title:       "vim main.go",
				Foreground:  &rexSnapshotProcess{Name: "nvim", Argv0: "nvim"},
			},
			want: "api",
		},
		{
			name: "default shell label strips user@host prefix and shortens path title when cwd differs",
			row: rexSnapshotBlock{
				BlockID:     "block:2",
				Label:       "shell",
				WindowLabel: "backend",
				Title:       "  dev@workstation: ~/repo\nextra",
				Foreground:  &rexSnapshotProcess{Name: "bash", Argv0: "-bash"},
			},
			want: "repo",
		},
		{
			name: "shell home title falls back to custom window label",
			row: rexSnapshotBlock{
				BlockID:     "block:2b",
				Label:       "shell",
				WindowLabel: "backend",
				Title:       "dev@workstation: ~",
				Foreground:  &rexSnapshotProcess{PID: 100, Name: "bash", Argv0: "-bash", Cwd: home},
			},
			want: "backend",
		},
		{
			name: "stale shell-owned title yields to foreground coding agent",
			row: rexSnapshotBlock{
				BlockID:     "block:2c",
				Label:       "shell",
				WindowLabel: "Window 2c9adc7b",
				Title:       "dev@workstation: ~",
				TitleOwner:  &rexTitleOwner{PID: 100, Name: "bash"},
				Agent:       "antigravity",
				Child:       &rexSnapshotProcess{PID: 100, Name: "bash", Argv0: "-bash", Cwd: home},
				Foreground:  &rexSnapshotProcess{PID: 200, Name: "agy", Argv0: "agy", Cwd: home},
			},
			want: "Antigravity",
		},
		{
			name: "auto Block label yields to custom window label",
			row: rexSnapshotBlock{
				BlockID:     "block:3",
				Label:       "Block 89abcdef",
				WindowLabel: "logs",
				Foreground:  &rexSnapshotProcess{Name: "tail", Argv0: "tail"},
			},
			want: "logs",
		},
		{
			name: "default shell and auto Window label yield to canonical foreground harness",
			row: rexSnapshotBlock{
				BlockID:     "block:4",
				Label:       "shell",
				WindowLabel: "Window 2c9adc7b",
				Foreground:  &rexSnapshotProcess{Name: "agy", Argv0: "agy"},
			},
			want: "Antigravity",
		},
		{
			name: "process label prefers script basename over interpreter argv0 and name",
			row: rexSnapshotBlock{
				BlockID:     "block:5",
				Label:       "shell",
				WindowLabel: "Window 30d40f0d",
				Foreground: &rexSnapshotProcess{
					Name:   "node",
					Argv0:  "/usr/bin/node",
					Script: "/usr/local/bin/codex",
				},
			},
			want: "Codex",
		},
		{
			name: "process label strips login shell dash and path from argv0",
			row: rexSnapshotBlock{
				BlockID:     "block:6",
				Label:       "shell",
				WindowLabel: "Window 00112233",
				Foreground:  &rexSnapshotProcess{Name: "zsh", Argv0: "-/bin/zsh"},
			},
			want: "zsh",
		},
		{
			name: "falls back to canonical child harness when foreground is absent",
			row: rexSnapshotBlock{
				BlockID:     "block:7",
				Label:       "shell",
				WindowLabel: "Window deadbeef",
				Child:       &rexSnapshotProcess{Name: "claude"},
			},
			want: "Claude Code",
		},
		{
			name: "non-hex Window label is treated as custom",
			row: rexSnapshotBlock{
				BlockID:     "block:8",
				Label:       "shell",
				WindowLabel: "Window main",
				Foreground:  &rexSnapshotProcess{Name: "bash"},
			},
			want: "Window main",
		},
		{
			name: "falls back to shell when no metadata is available",
			row: rexSnapshotBlock{
				BlockID:     "block:9",
				Label:       "shell",
				WindowLabel: "Window 12345678",
			},
			want: "shell",
		},
		{
			name: "falls back to block ID when label is empty",
			row: rexSnapshotBlock{
				BlockID: "block:10",
			},
			want: "block:10",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rexBlockTitle(tc.row); got != tc.want {
				t.Errorf("rexBlockTitle = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRexTabsCwdAndWorkspaceFallback verifies rexMuxer.Tabs extracts each
// block's cwd from foreground/child process info, returns the active block's
// cwd when needCwd is set, and feeds applyWorkspaceFallback through muxerTabs.
func TestRexTabsCwdAndWorkspaceFallback(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "alpha")
	dirB := filepath.Join(t.TempDir(), "beta")
	if err := os.Mkdir(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dirB, 0o755); err != nil {
		t.Fatal(err)
	}

	fs := newFakeRexServer(t)
	fs.addSession(&fakeRexSession{
		SessionID: "session:1",
		Blocks: []*fakeRexBlock{
			{
				BlockID:     "block:a",
				Label:       "shell",
				WindowLabel: "Window 11111111",
				Foreground:  &rexSnapshotProcess{Name: "agy", Argv0: "agy", Cwd: dirA},
				Child:       &rexSnapshotProcess{Name: "agy", Argv0: "agy", Cwd: "/nonexistent/path"},
			},
			{
				BlockID:     "block:b",
				Label:       "shell",
				WindowLabel: "Window 22222222",
				Title:       "editor",
				Foreground:  &rexSnapshotProcess{Name: "nvim", Cwd: "/nonexistent/fg"},
				Child:       &rexSnapshotProcess{Name: "bash", Cwd: dirB},
			},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

	tabs, cwd, err := muxerTabs(context.Background(), rexMuxer{}, muxQuery{unit: "block:b", needCwd: true})
	if err != nil {
		t.Fatalf("muxerTabs err = %v", err)
	}
	if cwd != dirB {
		t.Errorf("cwd = %q, want %q", cwd, dirB)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}
	if tabs[0].Title != "Antigravity" || tabs[0].Workspace != dirA || tabs[0].WorkspaceLabel != "alpha" || tabs[0].Active {
		t.Errorf("tab[0] = %+v, want title=Antigravity workspace=%q label=alpha active=false", tabs[0], dirA)
	}
	if tabs[1].Title != "editor" || tabs[1].Workspace != dirB || tabs[1].WorkspaceLabel != "beta" || !tabs[1].Active {
		t.Errorf("tab[1] = %+v, want title=editor workspace=%q label=beta active=true", tabs[1], dirB)
	}
}

// TestRexNewTabCwd verifies NewTab forwards an existing directory cwd as
// options.cwd for both session.new_window and session.create, and ignores
// Workspace even when it names an existing directory.
func TestRexNewTabCwd(t *testing.T) {
	workDir := t.TempDir()

	t.Run("existing session", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{SessionID: "session:demo", Label: "demo"})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		rex := term{shell: "rex attach -s session:demo"}
		if _, err := muxerTabAction(context.Background(), rex, tabRequest{Action: "new", Cwd: workDir, Harness: "claude"}); err != nil {
			t.Fatalf("new with cwd: %v", err)
		}
		var saw bool
		for _, c := range fs.recordedCalls() {
			if c.Method != "session.new_window" {
				continue
			}
			layout, _ := c.Payload["layout"].(map[string]any)
			blk, _ := layout["block"].(map[string]any)
			opts, _ := blk["options"].(map[string]any)
			cmds, _ := opts["command"].([]any)
			if opts["cwd"] == workDir && len(cmds) == 1 && cmds[0] == "claude" {
				saw = true
			}
		}
		if !saw {
			t.Fatalf("session.new_window missing cwd=%q command=[claude]; calls=%v", workDir, fs.recordedCalls())
		}
	})

	t.Run("workspace ignored", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{SessionID: "session:demo", Label: "demo"})
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		rex := term{shell: "rex attach -s session:demo"}
		if _, err := muxerTabAction(context.Background(), rex, tabRequest{Action: "new", Workspace: workDir}); err != nil {
			t.Fatalf("new with workspace only: %v", err)
		}
		for _, c := range fs.recordedCalls() {
			if c.Method != "session.new_window" {
				continue
			}
			layout, _ := c.Payload["layout"].(map[string]any)
			blk, _ := layout["block"].(map[string]any)
			if opts, ok := blk["options"].(map[string]any); ok && opts["cwd"] != nil {
				t.Fatalf("session.new_window must ignore Workspace, got options=%+v", opts)
			}
		}
	})

	t.Run("zero sessions", func(t *testing.T) {
		fs := newFakeRexServer(t)
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		rex := term{shell: "rex attach"}
		if _, err := muxerTabAction(context.Background(), rex, tabRequest{Action: "new", Cwd: workDir}); err != nil {
			t.Fatalf("new zero-session with cwd: %v", err)
		}
		var saw bool
		for _, c := range fs.recordedCalls() {
			if c.Method != "session.create" {
				continue
			}
			iw, _ := c.Payload["initial_windows"].([]any)
			if len(iw) != 1 {
				continue
			}
			win, _ := iw[0].(map[string]any)
			layout, _ := win["layout"].(map[string]any)
			blk, _ := layout["block"].(map[string]any)
			opts, _ := blk["options"].(map[string]any)
			if opts["cwd"] == workDir {
				saw = true
			}
		}
		if !saw {
			t.Fatalf("session.create missing cwd=%q; calls=%v", workDir, fs.recordedCalls())
		}
	})

	t.Run("prompt passed as command argv", func(t *testing.T) {
		fs := newFakeRexServer(t)
		fs.addSession(&fakeRexSession{SessionID: "session:demo", Label: "demo"})
		fs.newBlockIDs = []string{"block:p1", "block:p2"}
		withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

		rex := term{shell: "rex attach -s session:demo"}
		cases := []struct {
			harness string
			prompt  string
			want    []string
		}{
			{"claude", "fix the failing test", []string{"claude", "--", "fix the failing test"}},
			{"antigravity", "--help\nsecond line", []string{"agy", "--prompt-interactive", "--help\nsecond line"}},
		}
		for _, tc := range cases {
			fs.clearCalls()
			if _, err := muxerTabAction(context.Background(), rex, tabRequest{
				Action:  "new",
				Cwd:     workDir,
				Harness: tc.harness,
				Prompt:  tc.prompt,
			}); err != nil {
				t.Fatalf("new %s with prompt: %v", tc.harness, err)
			}
			var gotCmd []string
			for _, c := range fs.recordedCalls() {
				if c.Method != "session.new_window" {
					continue
				}
				layout, _ := c.Payload["layout"].(map[string]any)
				blk, _ := layout["block"].(map[string]any)
				opts, _ := blk["options"].(map[string]any)
				for _, v := range opts["command"].([]any) {
					gotCmd = append(gotCmd, v.(string))
				}
			}
			if len(gotCmd) != len(tc.want) {
				t.Fatalf("%s options.command = %#v, want %#v", tc.harness, gotCmd, tc.want)
			}
			for i := range tc.want {
				if gotCmd[i] != tc.want[i] {
					t.Errorf("%s options.command[%d] = %q, want %q", tc.harness, i, gotCmd[i], tc.want[i])
				}
			}
		}

		fs.clearCalls()
		if _, err := muxerTabAction(context.Background(), rex, tabRequest{Action: "new", Prompt: "hello"}); err == nil {
			t.Error("rex accepted a prompt without harness")
		}
		if len(fs.recordedCalls()) != 0 {
			t.Errorf("rejected prompt issued RPCs: %v", fs.recordedCalls())
		}
	})
}

func TestRexProgramStatusRichFieldsAndMemory(t *testing.T) {
	ctx := context.Background()
	workDir := filepath.Join(t.TempDir(), "svc")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	withTabStatusClock(t, func() time.Time { return now })

	fs := newFakeRexServer(t)
	fs.addSession(&fakeRexSession{
		SessionID: "session:rich",
		Blocks: []*fakeRexBlock{
			{
				BlockID:     "block:1",
				Label:       "shell",
				WindowLabel: "Window 11111111",
				Title:       "old terminal title",
				Foreground:  &rexSnapshotProcess{PID: 10, Name: "claude", Argv0: "claude", Cwd: workDir},
				Records: []map[string]any{{
					"id":            "",
					"state":         "done",
					"app":           "claude",
					"effective_app": "claude",
					"title":         "Refactor auth flow",
					"msg":           "Built 42 targets",
					"progress":      100,
					"updated_at":    "2026-12-06T10:15:30.987654+02:00",
				}},
			},
			{
				BlockID:     "block:2",
				Label:       "shell",
				WindowLabel: "Window 22222222",
				Foreground:  &rexSnapshotProcess{PID: 20, Name: "codex", Argv0: "codex", Cwd: workDir},
				Records: []map[string]any{{
					"id":       "",
					"state":    "working",
					"app":      "codex",
					"msg":      "Step 1",
					"progress": 150, // out of range -> dropped to nil
				}},
			},
		},
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.sockPath})

	pushStatus := func(blockID string, rec map[string]any) {
		fs.broadcastEvent(map[string]any{
			"type": "session_event",
			"payload": map[string]any{
				"session_id": "session:rich",
				"event": map[string]any{
					"type": "block_event",
					"payload": map[string]any{
						"block_id":     blockID,
						"creator_name": rexTerminalCreator,
						"name":         "program_status_changed",
						"payload": map[string]any{
							"id":     "",
							"record": rec,
						},
					},
				},
			},
		})
	}
	removeStatus := func(blockID string) {
		fs.broadcastEvent(map[string]any{
			"type": "session_event",
			"payload": map[string]any{
				"session_id": "session:rich",
				"event": map[string]any{
					"type": "block_event",
					"payload": map[string]any{
						"block_id":     blockID,
						"creator_name": rexTerminalCreator,
						"name":         "program_status_removed",
						"payload": map[string]any{
							"ids": []string{""},
						},
					},
				},
			},
		})
	}

	// 1. Initial poll: StatusTitle beats TerminalTitle, fractional +02:00 updated_at normalizes to UTC RFC3339,
	//    valid progress=100 preserved, invalid progress=150 dropped, App populated, CwdLabel empty.
	tabs, _, err := muxerTabs(ctx, rexMuxer{}, muxQuery{})
	if err != nil || len(tabs) != 2 {
		t.Fatalf("initial muxerTabs = (%+v, %v)", tabs, err)
	}
	if tabs[0].Title != "Refactor auth flow" || tabs[0].App != "claude" || tabs[0].CwdLabel != "" {
		t.Errorf("tab[0] = (title=%q app=%q cwdLabel=%q)", tabs[0].Title, tabs[0].App, tabs[0].CwdLabel)
	}
	if tabs[0].Status == nil || tabs[0].Status.State != "done" || tabs[0].Status.Msg != "Built 42 targets" ||
		tabs[0].Status.PrevMsg || tabs[0].Status.Progress == nil || *tabs[0].Status.Progress != 100 ||
		tabs[0].Status.Since != "2026-12-06T08:15:30Z" {
		t.Errorf("tab[0].Status = %+v", tabs[0].Status)
	}
	if tabs[1].Status == nil || tabs[1].Status.Progress != nil || tabs[1].Status.Since != "2026-12-06T09:00:00Z" {
		t.Errorf("tab[1].Status = %+v, want Progress=nil Since=2026-12-06T09:00:00Z", tabs[1].Status)
	}

	// 2. Transition block:1 from done(msg) -> working(msg="") without updated_at:
	//    last non-empty msg carried over with PrevMsg=true, fallback Since stamped from clock.
	now = now.Add(2 * time.Minute)
	pushStatus("block:1", map[string]any{"state": "working", "app": "claude", "msg": ""})
	deadline := time.Now().Add(time.Second)
	for {
		tabs, _, err = muxerTabs(ctx, rexMuxer{}, muxQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if tabs[0].Status != nil && tabs[0].Status.State == "working" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for working state: %+v", tabs[0].Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tabs[0].Status.Msg != "Built 42 targets" || !tabs[0].Status.PrevMsg || tabs[0].Status.Since != "2026-12-06T09:02:00Z" {
		t.Errorf("carry-over status = %+v, want Msg='Built 42 targets' PrevMsg=true Since=2026-12-06T09:02:00Z", tabs[0].Status)
	}

	// 3. New non-empty msg replaces carried-over msg with PrevMsg=false.
	now = now.Add(time.Minute)
	pushStatus("block:1", map[string]any{"state": "done", "app": "claude", "msg": "All green"})
	deadline = time.Now().Add(time.Second)
	for {
		tabs, _, err = muxerTabs(ctx, rexMuxer{}, muxQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if tabs[0].Status != nil && tabs[0].Status.State == "done" && tabs[0].Status.Msg == "All green" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for new done msg: %+v", tabs[0].Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tabs[0].Status.PrevMsg {
		t.Errorf("new non-empty msg unexpectedly kept PrevMsg=true: %+v", tabs[0].Status)
	}

	// 4. idle(msg="") must NOT carry over lastMsg.
	pushStatus("block:1", map[string]any{"state": "idle", "app": "claude", "msg": ""})
	deadline = time.Now().Add(time.Second)
	for {
		tabs, _, err = muxerTabs(ctx, rexMuxer{}, muxQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if tabs[0].Status != nil && tabs[0].Status.State == "idle" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for idle state: %+v", tabs[0].Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tabs[0].Status.Msg != "" || tabs[0].Status.PrevMsg {
		t.Errorf("idle carried over msg: %+v", tabs[0].Status)
	}

	// 5. App change (claude -> codex) with empty msg resets lastMsg.
	pushStatus("block:1", map[string]any{"state": "working", "app": "codex", "msg": ""})
	deadline = time.Now().Add(time.Second)
	for {
		tabs, _, err = muxerTabs(ctx, rexMuxer{}, muxQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if tabs[0].Status != nil && tabs[0].Status.State == "working" && tabs[0].App == "codex" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for app change to codex: %+v", tabs[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tabs[0].Status.Msg != "" || tabs[0].Status.PrevMsg {
		t.Errorf("app change did not reset lastMsg: %+v", tabs[0].Status)
	}

	// 6. Removing status (Status == nil) clears memory so next working(msg="") has no carry-over.
	pushStatus("block:1", map[string]any{"state": "done", "app": "codex", "msg": "Before clear"})
	deadline = time.Now().Add(time.Second)
	for {
		tabs, _, err = muxerTabs(ctx, rexMuxer{}, muxQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if tabs[0].Status != nil && tabs[0].Status.Msg == "Before clear" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 'Before clear': %+v", tabs[0].Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	removeStatus("block:1")
	deadline = time.Now().Add(time.Second)
	for {
		tabs, _, err = muxerTabs(ctx, rexMuxer{}, muxQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if tabs[0].Status == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for nil status: %+v", tabs[0].Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	pushStatus("block:1", map[string]any{"state": "working", "app": "codex", "msg": ""})
	deadline = time.Now().Add(time.Second)
	for {
		tabs, _, err = muxerTabs(ctx, rexMuxer{}, muxQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if tabs[0].Status != nil && tabs[0].Status.State == "working" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for post-clear working: %+v", tabs[0].Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tabs[0].Status.Msg != "" || tabs[0].Status.PrevMsg {
		t.Errorf("nil status did not clear lastMsg: %+v", tabs[0].Status)
	}
}

func withRexRunUserDir(t *testing.T, dir string) {
	t.Helper()
	prev := rexRunUserDir
	rexRunUserDir = func() string { return dir }
	t.Cleanup(func() { rexRunUserDir = prev })
}

func withRexSystemdScope(t *testing.T, allow bool) {
	t.Helper()
	prev := rexCanUseSystemdScope
	rexCanUseSystemdScope = func() bool { return allow }
	t.Cleanup(func() { rexCanUseSystemdScope = prev })
}

func newColdRexEnv(t *testing.T) (xdgDir, sockPath string) {
	t.Helper()
	xdgDir, err := os.MkdirTemp("/tmp", "rex-cold-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(xdgDir) })
	withRexRunUserDir(t, "")
	withEnviron(t, []string{
		"XDG_RUNTIME_DIR=" + xdgDir,
		"XDG_STATE_HOME=" + filepath.Join(xdgDir, "state"),
		"HOME=" + filepath.Join(xdgDir, "home"),
	})
	return xdgDir, filepath.Join(xdgDir, "rex", "server.sock")
}

// TestRexEnsureSocket covers socket reuse, explicit REX_SERVER suppression,
// systemd transient scope launch, and fallback to direct `rex server start`.
func TestRexEnsureSocket(t *testing.T) {
	wantScopeCmd := []string{
		"systemd-run", "--user", "--scope", "--quiet", "--collect",
		"--description=rex server", "--", "rex", "server", "start",
	}
	wantDirectCmd := []string{"rex", "server", "start"}

	t.Run("existing socket runs no command", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		_ = newFakeRexServerAt(t, sockPath)
		withRexSystemdScope(t, true)
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		got, err := rexEnsureSocket(context.Background())
		if err != nil || got != sockPath {
			t.Fatalf("rexEnsureSocket = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
	})

	t.Run("explicit REX_SERVER does not autostart", func(t *testing.T) {
		withRexRunUserDir(t, "")
		withRexSystemdScope(t, true)
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command with REX_SERVER set: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		// Non-local / unparseable REX_SERVER returns error without starting.
		withEnviron(t, []string{"REX_SERVER=ssh://example/rex.sock"})
		if got, err := rexEnsureSocket(context.Background()); err == nil || got != "" {
			t.Fatalf("rexEnsureSocket(remote) = (%q, %v), want error", got, err)
		}

		// Explicit missing unix socket path returns the path without starting.
		missing := filepath.Join(t.TempDir(), "missing.sock")
		withEnviron(t, []string{"REX_SERVER=unix://" + missing})
		if got, err := rexEnsureSocket(context.Background()); err != nil || got != missing {
			t.Fatalf("rexEnsureSocket(missing unix) = (%q, %v), want (%q, nil)", got, err, missing)
		}
	})

	t.Run("uses systemd-run scope when available", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		withRexSystemdScope(t, true)
		var cmds [][]string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			_ = newFakeRexServerAt(t, sockPath)
			return nil, nil
		})

		got, err := rexEnsureSocket(context.Background())
		if err != nil || got != sockPath {
			t.Fatalf("rexEnsureSocket = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
		if !reflect.DeepEqual(cmds, [][]string{wantScopeCmd}) {
			t.Fatalf("commands = %#v, want %#v", cmds, [][]string{wantScopeCmd})
		}
	})

	t.Run("falls back to rex server start when systemd-run fails", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		withRexSystemdScope(t, true)
		var cmds [][]string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			if name == "systemd-run" {
				return nil, errors.New("scope failed")
			}
			_ = newFakeRexServerAt(t, sockPath)
			return nil, nil
		})

		got, err := rexEnsureSocket(context.Background())
		if err != nil || got != sockPath {
			t.Fatalf("rexEnsureSocket = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
		want := [][]string{wantScopeCmd, wantDirectCmd}
		if !reflect.DeepEqual(cmds, want) {
			t.Fatalf("commands = %#v, want %#v", cmds, want)
		}
	})

	t.Run("does not fall back when systemd-run fails after socket appeared", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		withRexSystemdScope(t, true)
		var cmds [][]string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			_ = newFakeRexServerAt(t, sockPath)
			return nil, errors.New("nonzero exit after start")
		})

		got, err := rexEnsureSocket(context.Background())
		if err != nil || got != sockPath {
			t.Fatalf("rexEnsureSocket = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
		if !reflect.DeepEqual(cmds, [][]string{wantScopeCmd}) {
			t.Fatalf("commands = %#v, want %#v", cmds, [][]string{wantScopeCmd})
		}
	})

	t.Run("runs rex server start directly when systemd scope unavailable", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		withRexSystemdScope(t, false)
		var cmds [][]string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			_ = newFakeRexServerAt(t, sockPath)
			return nil, nil
		})

		got, err := rexEnsureSocket(context.Background())
		if err != nil || got != sockPath {
			t.Fatalf("rexEnsureSocket = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
		if !reflect.DeepEqual(cmds, [][]string{wantDirectCmd}) {
			t.Fatalf("commands = %#v, want %#v", cmds, [][]string{wantDirectCmd})
		}
	})
}

// TestRexColdStartEnsureAttachAndNewTab verifies that cold-starting rex uses
// rexEnsureSocket (`rex server start`) instead of `rex new`, preserving
// restored sessions without spawning an extra one while still creating a block
// on an empty server or via NewTab.
func TestRexColdStartEnsureAttachAndNewTab(t *testing.T) {
	t.Run("ensureAttachUnit preserves restored blocks without creating extra session", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		withRexSystemdScope(t, false)
		var fs *fakeRexServer
		var cmds [][]string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			fs = newFakeRexServerAt(t, sockPath)
			fs.addSession(&fakeRexSession{
				SessionID: "session:restored",
				Label:     "restored",
				Blocks:    []*fakeRexBlock{{BlockID: "block:restored-1", Label: "shell"}},
			})
			return nil, nil
		})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "rex attach"})
		if err != nil || got != "" {
			t.Fatalf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		if !reflect.DeepEqual(cmds, [][]string{{"rex", "server", "start"}}) {
			t.Fatalf("commands = %#v, want [[rex server start]]", cmds)
		}
		if fs == nil {
			t.Fatal("fake server was not started")
		}
		for _, c := range fs.recordedCalls() {
			if c.Method == "session.create" || c.Method == "session.new_window" {
				t.Errorf("unexpected create RPC %s on restored server", c.Method)
			}
		}
	})

	t.Run("ensureAttachUnit creates one session when cold-started server is empty", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		withRexSystemdScope(t, false)
		var fs *fakeRexServer
		var cmds [][]string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			fs = newFakeRexServerAt(t, sockPath)
			return nil, nil
		})

		got, err := (rexMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "rex attach"})
		if err != nil || got != "" {
			t.Fatalf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		if !reflect.DeepEqual(cmds, [][]string{{"rex", "server", "start"}}) {
			t.Fatalf("commands = %#v, want [[rex server start]]", cmds)
		}
		if fs == nil {
			t.Fatal("fake server was not started")
		}
		var sawCreate bool
		for _, c := range fs.recordedCalls() {
			if c.Method == "session.create" {
				sawCreate = true
			}
		}
		if !sawCreate {
			t.Errorf("expected session.create on empty server; calls=%v", fs.recordedCalls())
		}
	})

	t.Run("NewTab cold-starts server via rexEnsureSocket and creates tab via rexHub", func(t *testing.T) {
		_, sockPath := newColdRexEnv(t)
		workDir := t.TempDir()
		withRexSystemdScope(t, true)
		var fs *fakeRexServer
		var cmds [][]string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			fs = newFakeRexServerAt(t, sockPath)
			fs.newBlockIDs = []string{"block:cold-1"}
			return nil, nil
		})

		got, err := (rexMuxer{}).NewTab(context.Background(), muxQuery{shell: "rex attach"}, NewTabOpts{
			Cwd:     workDir,
			Harness: "claude",
		})
		if err != nil || got != "block:cold-1" {
			t.Fatalf("NewTab = (%q, %v), want (block:cold-1, nil)", got, err)
		}
		wantCmd := [][]string{{
			"systemd-run", "--user", "--scope", "--quiet", "--collect",
			"--description=rex server", "--", "rex", "server", "start",
		}}
		if !reflect.DeepEqual(cmds, wantCmd) {
			t.Fatalf("commands = %#v, want %#v", cmds, wantCmd)
		}
		if fs == nil {
			t.Fatal("fake server was not started")
		}
		var sawCreate bool
		for _, c := range fs.recordedCalls() {
			if c.Method == "session.create" {
				sawCreate = true
			}
		}
		if !sawCreate {
			t.Errorf("expected session.create via rexHub; calls=%v", fs.recordedCalls())
		}
	})
}
