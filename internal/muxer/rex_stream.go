package muxer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	rexDataRoute       = "/api/data"
	rexDataSubprotocol = "rex.data.terminal.v1"

	rexDataReadLimit        = 64 * 1024 * 1024
	rexLiveBufMaxBytes      = 4 * 1024 * 1024
	rexWriteMaxEncodedBytes = 128 * 1024 // JSON-encoded chunk cap per write RPC (server cap 960 KiB)
	rexReplayChunkBytes     = 256 * 1024 // JSON-encoded chunk cap per format/blob_read RPC (server cap 960 KiB)
	rexReplayMaxBytes       = 512 * 1024 // cap total raw VT bytes replayed per attach/switch
	rexReplayMaxChunks      = 64
	rexCaptureMaxBytes      = 16 * 1024 // trailing plain-text window for alert snippets
	rexDataTimeout          = 8 * time.Second
	rexInitAPCTimeout       = 2 * time.Second
	rexDetachTimeout        = 2 * time.Second
	rexResumeMaxAttempts    = 2

	// rexDataCloseBlockClosed is the WebSocket close code Rex sends on
	// /api/data when the attached block closes.
	rexDataCloseBlockClosed = websocket.StatusCode(4000)

	// RexAttachNotice is emitted at most once per SSH session (via
	// rexStream.AttachNotice / ProtoNoticer) when VT screen replay via
	// com.superlogical.terminal.format is unavailable or fails.
	RexAttachNotice = "\x1b[2m[tunn.sh] attached to a running terminal — press Enter for a fresh prompt.\x1b[0m\r\n"
)

// rexStream is a live bidirectional terminal stream to one rex block over
// /api/control + /api/data. It implements ProtoStream, ProtoUnit,
// ProtoNoticer, ProtoReplayer, ProtoPixelResizer, and ProtoFocuser.
type rexStream struct {
	ctrl        *rexControl
	sockPath    string
	sessionID   string
	blockID     string
	clientID    string
	apiRevision int

	ctx    context.Context
	cancel context.CancelFunc

	dataMu         sync.Mutex
	data           *websocket.Conn
	resumeToken    [16]byte
	hasResumeToken bool
	nonce          uint64
	bytesReceived  uint64

	// ownOpMu serializes ownership and resize RPCs (own_block, disown_block,
	// terminal.resize). Lock ordering: ownOpMu -> ownMu. handleAPC only
	// acquires ownMu, never ownOpMu.
	ownOpMu   sync.Mutex
	ownMu     sync.Mutex
	owning    bool
	lastCols  uint16
	lastRows  uint16
	lastCellW uint16
	lastCellH uint16
	coreCols  uint16
	coreRows  uint16

	initOnce      sync.Once
	initDone      chan struct{}
	sawInitResize bool

	bufMu    sync.Mutex
	bufCond  *sync.Cond
	liveBuf  []byte
	readErr  error
	dataDone chan struct{}

	skipper rexSnapshotSkipper
	apc     *rexAPCStripper

	writeMu sync.Mutex
	utf8Buf []byte

	closeOnce sync.Once
}

// openRexStream opens a rex control + data WebSocket stream for (sessionID,
// blockID), requests block ownership (mode="request"), and returns a rexStream.
func openRexStream(ctx context.Context, sockPath, sessionID, blockID string) (*rexStream, error) {
	ctrl, err := rexConnectControl(ctx, sockPath)
	if err != nil {
		return nil, err
	}
	return openRexStreamOnControl(ctx, ctrl, sockPath, sessionID, blockID)
}

// openRexTarget resolves (wantSession, wantBlock) over /api/control and opens
// a live rexStream to that block. If wantBlock is empty, it attaches to the
// first terminal block in wantSession (or the first session on the server).
func openRexTarget(ctx context.Context, sockPath, wantSession, wantBlock string) (*rexStream, error) {
	ctrl, err := rexConnectControl(ctx, sockPath)
	if err != nil {
		return nil, err
	}
	sid, bid, err := rexResolveTarget(ctx, ctrl, wantSession, wantBlock)
	if err != nil {
		_ = ctrl.Close()
		return nil, err
	}
	return openRexStreamOnControl(ctx, ctrl, sockPath, sid, bid)
}

// rexResolveTarget resolves a (session_id, block_id) pair on an open control
// connection. When wantBlock is non-empty, target.resolve finds its owning
// session; otherwise session.list + session.attach + session.list_blocks picks
// the first terminal block.
func rexResolveTarget(ctx context.Context, ctrl *rexControl, wantSession, wantBlock string) (string, string, error) {
	var scopeSession string
	if wantSession != "" {
		raw, err := ctrl.Call(ctx, "target.resolve", map[string]any{
			"kinds":   []string{"session"},
			"queries": []string{wantSession},
		})
		if err != nil {
			return "", "", err
		}
		var resp struct {
			Results []struct {
				Status string `json:"status"`
				Reason string `json:"reason"`
				Target struct {
					SessionID string `json:"session_id"`
				} `json:"target"`
			} `json:"results"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Results) != 1 || resp.Results[0].Status != "resolved" || resp.Results[0].Target.SessionID == "" {
			return "", "", fmt.Errorf("rex: session %q not resolved", wantSession)
		}
		scopeSession = resp.Results[0].Target.SessionID
	}

	if wantBlock != "" {
		payload := map[string]any{
			"kinds":   []string{"block"},
			"queries": []string{wantBlock},
		}
		if scopeSession != "" {
			payload["scope"] = map[string]any{"session": scopeSession}
		}
		raw, err := ctrl.Call(ctx, "target.resolve", payload)
		if err != nil {
			return "", "", err
		}
		var resp struct {
			Results []struct {
				Status string `json:"status"`
				Reason string `json:"reason"`
				Target struct {
					SessionID string `json:"session_id"`
					BlockID   string `json:"block_id"`
				} `json:"target"`
			} `json:"results"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil || len(resp.Results) != 1 || resp.Results[0].Status != "resolved" {
			return "", "", fmt.Errorf("rex: block %q not resolved", wantBlock)
		}
		sid := resp.Results[0].Target.SessionID
		bid := resp.Results[0].Target.BlockID
		if sid == "" || bid == "" {
			return "", "", fmt.Errorf("rex: block %q missing session/block id", wantBlock)
		}
		return sid, bid, nil
	}

	// No explicit block: pick the first terminal block in scopeSession (or the
	// first session on the server).
	sid := scopeSession
	if sid == "" {
		raw, err := ctrl.Call(ctx, "session.list", map[string]any{})
		if err != nil {
			return "", "", err
		}
		var sl struct {
			Sessions []rexSessionRow `json:"sessions"`
		}
		if err := json.Unmarshal(raw, &sl); err != nil {
			return "", "", fmt.Errorf("rex: decode session.list: %w", err)
		}
		if len(sl.Sessions) == 0 {
			return "", "", errors.New("rex: no sessions found")
		}
		sid = sl.Sessions[0].SessionID
	}
	if _, err := ctrl.Call(ctx, "session.attach", map[string]any{"session_id": sid}); err != nil {
		return "", "", err
	}
	raw, err := ctrl.Call(ctx, "session.list_blocks", map[string]any{"session_id": sid})
	if err != nil {
		return "", "", err
	}
	var bl struct {
		Blocks []struct {
			BlockID     string `json:"block_id"`
			CreatorName string `json:"creator_name"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &bl); err != nil {
		return "", "", fmt.Errorf("rex: decode session.list_blocks: %w", err)
	}
	for _, b := range bl.Blocks {
		if b.CreatorName == "" || b.CreatorName == "com.superlogical.terminal" {
			return sid, b.BlockID, nil
		}
	}
	if len(bl.Blocks) > 0 {
		return sid, bl.Blocks[0].BlockID, nil
	}
	return "", "", fmt.Errorf("rex: session %s has no blocks", sid)
}

func parseRexOwnBlockOwner(raw json.RawMessage, blockID, selfClientID string) bool {
	if selfClientID == "" {
		return true
	}
	var resp struct {
		Blocks []struct {
			BlockID string `json:"block_id"`
			Owner   string `json:"owner"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return false
	}
	for _, b := range resp.Blocks {
		if b.BlockID == blockID {
			return b.Owner != "" && b.Owner == selfClientID
		}
	}
	return false
}

func openRexStreamOnControl(ctx context.Context, ctrl *rexControl, sockPath, sessionID, blockID string) (*rexStream, error) {
	attached := false
	requestedOwn := false
	cleanup := func() {
		if requestedOwn {
			dctx, cancel := context.WithTimeout(context.Background(), rexDetachTimeout)
			_, _ = ctrl.Call(dctx, "session.disown_block", map[string]any{
				"session_id": sessionID,
				"block_ids":  []string{blockID},
			})
			cancel()
		}
		if attached {
			dctx, cancel := context.WithTimeout(context.Background(), rexDetachTimeout)
			_, _ = ctrl.Call(dctx, "session.detach", map[string]any{"session_id": sessionID})
			cancel()
		}
		_ = ctrl.Close()
	}

	attachRaw, err := ctrl.Call(ctx, "session.attach", map[string]any{
		"session_id": sessionID,
	})
	if err != nil {
		cleanup()
		return nil, err
	}
	attached = true

	selfClientID := ctrl.clientID
	if selfClientID == "" && len(attachRaw) > 0 {
		var ar struct {
			ClientID string `json:"client_id"`
		}
		if json.Unmarshal(attachRaw, &ar) == nil && ar.ClientID != "" {
			selfClientID = ar.ClientID
		}
	}

	// Request (do not steal) block ownership so another connected client (e.g.
	// desktop Rex.app) keeps its geometry until this client interacts or focuses.
	ownRaw, err := ctrl.Call(ctx, "session.own_block", map[string]any{
		"session_id": sessionID,
		"block_ids":  []string{blockID},
		"mode":       "request",
	})
	if err != nil {
		cleanup()
		return nil, err
	}
	requestedOwn = true
	owning := parseRexOwnBlockOwner(ownRaw, blockID, selfClientID)

	ticketRaw, err := ctrl.Call(ctx, "data.connect", map[string]any{
		"session_id":  sessionID,
		"block_id":    blockID,
		"data_ref_id": "terminal",
		"subprotocol": rexDataSubprotocol,
	})
	if err != nil {
		cleanup()
		return nil, err
	}
	var ticketResp struct {
		Ticket      string `json:"ticket"`
		ExpiresInMs int    `json:"expires_in_ms"`
	}
	if err := json.Unmarshal(ticketRaw, &ticketResp); err != nil || ticketResp.Ticket == "" {
		cleanup()
		return nil, fmt.Errorf("rex: invalid data.connect response: %s", string(ticketRaw))
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, rexDataTimeout)
	dataConn, err := rexDialWS(dialCtx, sockPath, rexDataRoute, rexDataSubprotocol)
	dialCancel()
	if err != nil {
		cleanup()
		return nil, err
	}
	dataConn.SetReadLimit(rexDataReadLimit)

	token, nonce, err := rexDataHandshakeFull(ctx, dataConn, ticketResp.Ticket)
	if err != nil {
		_ = dataConn.CloseNow()
		cleanup()
		return nil, err
	}

	streamCtx, cancel := context.WithCancel(context.Background())
	s := &rexStream{
		ctrl:           ctrl,
		sockPath:       sockPath,
		sessionID:      sessionID,
		blockID:        blockID,
		clientID:       selfClientID,
		apiRevision:    ctrl.apiRevision,
		ctx:            streamCtx,
		cancel:         cancel,
		data:           dataConn,
		resumeToken:    token,
		hasResumeToken: true,
		nonce:          nonce,
		owning:         owning,
		initDone:       make(chan struct{}),
		dataDone:       make(chan struct{}),
	}
	s.bufCond = sync.NewCond(&s.bufMu)
	s.apc = newRexAPCStripperWithCallback(nonce, s.handleAPC)
	go s.dataReadLoop()
	return s, nil
}

func (s *rexStream) isOwning() bool {
	s.ownMu.Lock()
	defer s.ownMu.Unlock()
	return s.owning
}

func (s *rexStream) setOwning(v bool) {
	s.ownMu.Lock()
	s.owning = v
	s.ownMu.Unlock()
}

func (s *rexStream) markInitDone() {
	if s.initDone == nil {
		return
	}
	s.initOnce.Do(func() {
		close(s.initDone)
	})
}

func (s *rexStream) handleAPC(payload []byte) {
	var msg struct {
		Type  string `json:"type"`
		Owner string `json:"owner"`
		Cols  uint16 `json:"cols"`
		Rows  uint16 `json:"rows"`
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		return
	}
	if msg.Type == "resize" {
		s.ownMu.Lock()
		if s.clientID != "" {
			s.owning = msg.Owner != "" && msg.Owner == s.clientID
		}
		if msg.Cols > 0 && msg.Rows > 0 {
			s.coreCols, s.coreRows = msg.Cols, msg.Rows
		}
		s.ownMu.Unlock()
		if s.skipper.Done() {
			s.sawInitResize = true
		}
	}
}

func (s *rexStream) currentDataConn() *websocket.Conn {
	s.dataMu.Lock()
	defer s.dataMu.Unlock()
	return s.data
}

func (s *rexStream) setReadErr(err error) {
	s.bufMu.Lock()
	if s.readErr == nil {
		s.readErr = err
	}
	s.bufCond.Broadcast()
	s.bufMu.Unlock()
}

func (s *rexStream) dataReadLoop() {
	defer func() {
		s.markInitDone()
		close(s.dataDone)
	}()

	for {
		conn := s.currentDataConn()
		typ, msg, err := conn.Read(s.ctx)
		if err != nil {
			if s.ctx.Err() != nil {
				s.setReadErr(io.EOF)
				return
			}
			status := websocket.CloseStatus(err)
			if status == rexDataCloseBlockClosed || status == websocket.StatusNormalClosure {
				s.setReadErr(io.EOF)
				return
			}
			if s.tryResumeData() {
				continue
			}
			if status != -1 {
				s.setReadErr(io.EOF)
				return
			}
			s.setReadErr(err)
			return
		}
		if typ != websocket.MessageBinary {
			continue
		}
		s.bytesReceived += uint64(len(msg))

		var live []byte
		if !s.skipper.Done() {
			trailing, done, err := s.skipper.Push(msg)
			if err != nil {
				s.setReadErr(err)
				return
			}
			if !done {
				continue
			}
			live = trailing
		} else {
			live = msg
		}

		filtered := s.apc.Feed(live)
		if len(filtered) > 0 {
			s.bufMu.Lock()
			s.liveBuf = append(s.liveBuf, filtered...)
			if len(s.liveBuf) > rexLiveBufMaxBytes {
				drop := len(s.liveBuf) - rexLiveBufMaxBytes
				copy(s.liveBuf, s.liveBuf[drop:])
				s.liveBuf = s.liveBuf[:rexLiveBufMaxBytes]
			}
			s.bufCond.Broadcast()
			s.bufMu.Unlock()
		}
		if s.sawInitResize {
			s.markInitDone()
		}
	}
}

// tryResumeData attempts to recover from an unexpected transient /api/data
// drop using the 0x02 binary RESUME handshake with the saved resume token and
// byte offset.
func (s *rexStream) tryResumeData() bool {
	if s.sockPath == "" || !s.hasResumeToken || s.ctx.Err() != nil {
		return false
	}
	for attempt := 0; attempt < rexResumeMaxAttempts; attempt++ {
		if attempt > 0 {
			delay := time.Duration(attempt) * 100 * time.Millisecond
			t := time.NewTimer(delay)
			select {
			case <-t.C:
			case <-s.ctx.Done():
				t.Stop()
				return false
			}
		}
		dialCtx, cancel := context.WithTimeout(s.ctx, rexDataTimeout)
		conn, err := rexDialWS(dialCtx, s.sockPath, rexDataRoute, rexDataSubprotocol)
		cancel()
		if err != nil {
			continue
		}
		conn.SetReadLimit(rexDataReadLimit)

		hsCtx, hsCancel := context.WithTimeout(s.ctx, rexDataTimeout)
		resumeFrame := rexEncodeDataResume(s.resumeToken, s.bytesReceived)
		writeErr := conn.Write(hsCtx, websocket.MessageBinary, resumeFrame)
		if writeErr != nil {
			hsCancel()
			_ = conn.CloseNow()
			continue
		}
		typ, frame, readErr := conn.Read(hsCtx)
		hsCancel()
		if readErr != nil || typ != websocket.MessageBinary {
			_ = conn.CloseNow()
			continue
		}
		newToken, newNonce, parseErr := rexParseDataWelcomeToken(frame)
		if parseErr != nil {
			_ = conn.CloseNow()
			var rej *rexHandshakeRejectedError
			if errors.As(parseErr, &rej) {
				// Explicit server rejection (block closed / expired token): do not retry.
				return false
			}
			continue
		}
		s.resumeToken = newToken
		if newNonce != s.nonce {
			s.nonce = newNonce
			s.apc = newRexAPCStripperWithCallback(newNonce, s.handleAPC)
		}
		s.dataMu.Lock()
		old := s.data
		s.data = conn
		s.dataMu.Unlock()
		if old != nil {
			_ = old.CloseNow()
		}
		return true
	}
	return false
}

func (s *rexStream) takeOwnership(ctx context.Context) error {
	if s.ctrl == nil {
		return nil
	}
	s.ownOpMu.Lock()
	defer s.ownOpMu.Unlock()
	raw, err := s.ctrl.Call(ctx, "session.own_block", map[string]any{
		"session_id": s.sessionID,
		"block_ids":  []string{s.blockID},
		"mode":       "take",
	})
	if err != nil {
		return err
	}
	owned := parseRexOwnBlockOwner(raw, s.blockID, s.clientID)
	s.ownMu.Lock()
	s.owning = owned
	cols, rows, cw, ch := s.lastCols, s.lastRows, s.lastCellW, s.lastCellH
	s.ownMu.Unlock()
	if owned && cols > 0 && rows > 0 {
		return s.sendResize(ctx, cols, rows, cw, ch)
	}
	return nil
}

// Close releases block ownership (ignoring bad_request if the block already
// closed), detaches from the rex session, and closes both WebSocket connections.
func (s *rexStream) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		var detachErr, ctrlErr error
		if s.ctrl != nil {
			dctx, cancel := context.WithTimeout(context.Background(), rexDetachTimeout)
			_, _ = s.ctrl.Call(dctx, "session.disown_block", map[string]any{
				"session_id": s.sessionID,
				"block_ids":  []string{s.blockID},
			})
			_, detachErr = s.ctrl.Call(dctx, "session.detach", map[string]any{
				"session_id": s.sessionID,
			})
			cancel()
		}
		if conn := s.currentDataConn(); conn != nil {
			_ = conn.Close(websocket.StatusNormalClosure, "")
		}
		if s.dataDone != nil {
			select {
			case <-s.dataDone:
			case <-time.After(500 * time.Millisecond):
				if conn := s.currentDataConn(); conn != nil {
					_ = conn.CloseNow()
				}
				<-s.dataDone
			}
		}
		if s.ctrl != nil {
			ctrlErr = s.ctrl.Close()
		}
		if detachErr != nil {
			closeErr = detachErr
		} else {
			closeErr = ctrlErr
		}
	})
	return closeErr
}
