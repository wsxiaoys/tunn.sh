package muxer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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

// UnitID implements protoUnit, returning the concrete rex block ID this stream
// is attached to.
func (s *rexStream) UnitID() string { return s.blockID }

// AttachNotice implements ProtoNoticer, returning the fallback dim notice
// shown at most once per SSH session when Replay is unavailable or fails.
func (s *rexStream) AttachNotice() []byte {
	return []byte(RexAttachNotice)
}

// Replay implements ProtoReplayer by waiting for GHOSTSNP FINISH + initial
// nonce-tagged resize APC on /api/data (bounded timeout), querying
// com.superlogical.terminal.format (format="vt"), and discarding any live bytes
// buffered before format finished so live output during attach/switch is never
// duplicated.
func (s *rexStream) Replay(ctx context.Context) ([]byte, error) {
	if s.ctrl == nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("rex: control connection not initialized")
	}
	callCtx, cancel := s.replayContext(ctx)
	defer cancel()

	if s.initDone != nil {
		timer := time.NewTimer(rexInitAPCTimeout)
		select {
		case <-s.initDone:
			timer.Stop()
		case <-timer.C:
		case <-callCtx.Done():
			timer.Stop()
			return nil, callCtx.Err()
		}
	}

	out, err := rexReplayBlock(callCtx, s.ctrl, s.sessionID, s.blockID, rexReplayChunkBytes, rexReplayMaxBytes)
	if err != nil {
		if callCtx.Err() != nil {
			return nil, callCtx.Err()
		}
		return nil, err
	}

	// Discard any live bytes buffered before format finished so live output
	// already captured in the snapshot is never duplicated. When the snapshot
	// itself has no visible text (e.g. a freshly spawned shell whose initial
	// prompt arrived while terminal.format was in flight and format only
	// returned ANSI mode/cursor sequences), keep liveBuf so the prompt is not
	// lost.
	if rexHasVisibleText(out) {
		s.bufMu.Lock()
		s.liveBuf = s.liveBuf[:0]
		s.bufMu.Unlock()
	}
	return wrapSynchronizedOutput(out), nil
}

// replayContext derives a context cancelled when either ctx or s.ctx ends,
// returning a cleanup function the caller must defer.
func (s *rexStream) replayContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.ctx == nil {
		if ctx != nil {
			return ctx, func() {}
		}
		return context.Background(), func() {}
	}
	if ctx == nil {
		return s.ctx, func() {}
	}
	merged, cancel := context.WithCancel(s.ctx)
	stop := context.AfterFunc(ctx, cancel)
	return merged, func() {
		stop()
		cancel()
	}
}

func rexReplayBlock(ctx context.Context, ctrl *rexControl, sessionID, blockID string, chunkBytes, maxBytes int) ([]byte, error) {
	if chunkBytes <= 0 {
		chunkBytes = rexReplayChunkBytes
	}
	if maxBytes <= 0 {
		maxBytes = rexReplayMaxBytes
	}
	raw, err := ctrl.Call(ctx, "com.superlogical.terminal.format", map[string]any{
		"session_id": sessionID,
		"block_id":   blockID,
		"args": map[string]any{
			"format":                 "vt",
			"extra_cursor":           true,
			"extra_modes":            true,
			"extra_style":            true,
			"extra_scrolling_region": true,
			"max_bytes":              chunkBytes,
		},
	})
	if err != nil {
		return nil, err
	}
	var first struct {
		Content string `json:"content"`
		EOF     *bool  `json:"eof"`
		ID      uint64 `json:"id"`
		Total   int    `json:"total"`
	}
	if err := json.Unmarshal(raw, &first); err != nil {
		return nil, fmt.Errorf("rex: decode format response: %w", err)
	}
	done := first.ID == 0 || (first.EOF != nil && *first.EOF)
	if done {
		if len(first.Content) > maxBytes {
			prefix := rexLeadingModePrefix(first.Content)
			tail := []byte(first.Content[len(first.Content)-maxBytes:])
			return rexJoinTrimmedReplay(prefix, tail), nil
		}
		return []byte(first.Content), nil
	}

	// Huge scrollback: keep leading terminal mode toggles from the start of
	// the formatted stream and jump straight to the trailing maxBytes window.
	if first.Total > maxBytes {
		prefix := rexLeadingModePrefix(first.Content)
		tail, err := rexReadBlobRange(ctx, ctrl, sessionID, blockID, first.ID, first.Total-maxBytes, first.Total, chunkBytes)
		if err != nil {
			return nil, err
		}
		return rexJoinTrimmedReplay(prefix, tail), nil
	}

	// Multi-chunk replay within budget: read the remainder sequentially.
	rest, err := rexReadBlobRange(ctx, ctrl, sessionID, blockID, first.ID, len(first.Content), first.Total, chunkBytes)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(first.Content)+len(rest))
	out = append(out, first.Content...)
	out = append(out, rest...)
	if len(out) > maxBytes {
		prefix := rexLeadingModePrefix(first.Content)
		return rexJoinTrimmedReplay(prefix, out[len(out)-maxBytes:]), nil
	}
	return out, nil
}

// rexCaptureBlockText fetches a read-only, unwrapped plain-text tail of block
// (at most maxBytes trailing bytes) via com.superlogical.terminal.format. When
// scrollback exceeds maxBytes, it reads only the trailing maxBytes range via
// com.superlogical.terminal.blob_read instead of pulling the entire history.
func rexCaptureBlockText(ctx context.Context, ctrl *rexControl, sessionID, blockID string, maxBytes int) (string, error) {
	if maxBytes <= 0 {
		maxBytes = rexCaptureMaxBytes
	}
	raw, err := ctrl.Call(ctx, "com.superlogical.terminal.format", map[string]any{
		"session_id": sessionID,
		"block_id":   blockID,
		"args": map[string]any{
			"format":    "text",
			"trim":      true,
			"unwrap":    true,
			"max_bytes": maxBytes,
		},
	})
	if err != nil {
		return "", err
	}
	var first struct {
		Content string `json:"content"`
		EOF     *bool  `json:"eof"`
		ID      uint64 `json:"id"`
		Total   int    `json:"total"`
	}
	if err := json.Unmarshal(raw, &first); err != nil {
		return "", fmt.Errorf("rex: decode format text response: %w", err)
	}
	done := first.ID == 0 || (first.EOF != nil && *first.EOF)
	if done {
		if len(first.Content) > maxBytes {
			return rexTrimPartialLeadingLine(first.Content[len(first.Content)-maxBytes:]), nil
		}
		return first.Content, nil
	}

	if first.Total > maxBytes {
		tail, err := rexReadBlobRange(ctx, ctrl, sessionID, blockID, first.ID, first.Total-maxBytes, first.Total, maxBytes)
		if err != nil {
			return "", err
		}
		return rexTrimPartialLeadingLine(string(tail)), nil
	}

	rest, err := rexReadBlobRange(ctx, ctrl, sessionID, blockID, first.ID, len(first.Content), first.Total, maxBytes)
	if err != nil {
		return "", err
	}
	out := make([]byte, 0, len(first.Content)+len(rest))
	out = append(out, first.Content...)
	out = append(out, rest...)
	if len(out) > maxBytes {
		return rexTrimPartialLeadingLine(string(out[len(out)-maxBytes:])), nil
	}
	return string(out), nil
}

// rexTrimPartialLeadingLine drops a truncated leading line after byte-slicing
// the tail of a large capture. When the slice contains no newline (e.g. a
// single >16 KiB unwrapped line), it still advances past any leading UTF-8
// continuation bytes so multi-byte characters are never split into U+FFFD.
func rexTrimPartialLeadingLine(tail string) string {
	if idx := strings.IndexByte(tail, '\n'); idx >= 0 {
		return tail[idx+1:]
	}
	i := 0
	for i < len(tail) && !utf8.RuneStart(tail[i]) {
		i++
	}
	return tail[i:]
}

func rexReadBlobRange(ctx context.Context, ctrl *rexControl, sessionID, blockID string, blobID uint64, startOffset, knownTotal, chunkBytes int) ([]byte, error) {
	if startOffset < 0 {
		startOffset = 0
	}
	var out []byte
	offset := startOffset
	for i := 0; i < rexReplayMaxChunks; i++ {
		raw, err := ctrl.Call(ctx, "com.superlogical.terminal.blob_read", map[string]any{
			"session_id": sessionID,
			"block_id":   blockID,
			"args": map[string]any{
				"id":        blobID,
				"offset":    offset,
				"max_bytes": chunkBytes,
			},
		})
		if err != nil {
			return nil, err
		}
		var chunk struct {
			Data  string `json:"data"`
			EOF   bool   `json:"eof"`
			Total int    `json:"total"`
		}
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return nil, fmt.Errorf("rex: decode blob_read response: %w", err)
		}
		if len(chunk.Data) > 0 {
			out = append(out, chunk.Data...)
			offset += len(chunk.Data)
		}
		total := knownTotal
		if chunk.Total > 0 {
			total = chunk.Total
		}
		if chunk.EOF || len(chunk.Data) == 0 || (total > 0 && offset >= total) {
			return out, nil
		}
	}
	return out, nil
}

// rexHasVisibleText reports whether b contains at least one non-whitespace
// printable byte outside ANSI/VT escape sequences (CSI, OSC, APC/DCS/PM/SOS,
// and 2-byte ESC sequences). Used by Replay to distinguish a genuinely blank
// freshly spawned terminal (whose format output may still contain mode/cursor
// escape sequences) from a populated screen.
func rexHasVisibleText(b []byte) bool {
	for i := 0; i < len(b); {
		c := b[i]
		if c == 0x1b {
			if i+1 >= len(b) {
				break
			}
			next := b[i+1]
			switch next {
			case '[': // CSI: ESC [ params intermediates final(0x40..0x7e)
				i += 2
				for i < len(b) && (b[i] < 0x40 || b[i] > 0x7e) {
					i++
				}
				if i < len(b) {
					i++
				}
			case ']': // OSC: terminated by BEL (0x07) or ST (ESC \)
				i += 2
				for i < len(b) {
					if b[i] == 0x07 {
						i++
						break
					}
					if b[i] == 0x1b && i+1 < len(b) && b[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			case '_', 'P', '^', 'X': // APC, DCS, PM, SOS: terminated by ST (ESC \)
				i += 2
				for i < len(b) {
					if b[i] == 0x1b && i+1 < len(b) && b[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
			default: // 2-byte ESC sequence (or 3-byte charset designator)
				i += 2
				if (next == '(' || next == ')' || next == '*' || next == '+') && i < len(b) {
					i++
				}
			}
			continue
		}
		if c > 0x20 && c != 0x7f {
			return true
		}
		i++
	}
	return false
}

// rexLeadingModePrefix extracts leading CSI mode-set/reset sequences
// (`ESC [ ... h` or `ESC [ ... l`, e.g. `?1049h`, `?2004h`, `?25l`) emitted
// at the start of `com.superlogical.terminal.format` output before screen text.
func rexLeadingModePrefix(s string) string {
	i := 0
	for i+2 < len(s) && s[i] == 0x1b && s[i+1] == '[' {
		j := i + 2
		for j < len(s) && s[j] >= 0x20 && s[j] <= 0x3f {
			j++
		}
		if j >= len(s) || (s[j] != 'h' && s[j] != 'l') {
			break
		}
		i = j + 1
	}
	return s[:i]
}

// rexJoinTrimmedReplay trims a tail slice to the next line boundary so we
// never start mid-escape-sequence, then prepends leading mode toggles and SGR
// reset.
func rexJoinTrimmedReplay(prefix string, tail []byte) []byte {
	if idx := bytes.IndexByte(tail, '\n'); idx >= 0 {
		tail = tail[idx+1:]
	}
	out := make([]byte, 0, len(prefix)+len("\x1b[0m")+len(tail))
	out = append(out, prefix...)
	out = append(out, "\x1b[0m"...)
	out = append(out, tail...)
	return out
}

// Read returns live VT output bytes from the rex terminal block, already
// stripped of the initial GHOSTSNP snapshot and Rex channel-nonce APC records.
func (s *rexStream) Read(p []byte) (int, error) {
	if s.bufCond == nil {
		return 0, io.EOF
	}
	s.bufMu.Lock()
	defer s.bufMu.Unlock()
	for len(s.liveBuf) == 0 && s.readErr == nil {
		s.bufCond.Wait()
	}
	if len(s.liveBuf) > 0 {
		n := copy(p, s.liveBuf)
		s.liveBuf = s.liveBuf[n:]
		if len(s.liveBuf) == 0 {
			s.liveBuf = s.liveBuf[:0]
		}
		return n, nil
	}
	return 0, s.readErr
}

// isBareTerminalReport reports whether p is nothing but terminal REPORT
// sequences: the answers an engine emits on its own (focus in/out, device
// attributes, DSR, DECRPM, kitty keyboard flags, cursor position, XTWINOPS
// geometry, OSC colour and clipboard replies).
//
// A report is not user activity, so it must NOT claim block ownership the way
// real input does. A program re-asks its queries after a resize, so two clients
// attached to one session would otherwise answer alternately and hand the shared
// terminal size back and forth: whoever answered last would own the block.
func isBareTerminalReport(p []byte) bool {
	if len(p) == 0 {
		return false
	}
	rest := p
	for len(rest) > 0 {
		n := terminalReportLen(rest)
		if n <= 0 {
			return false
		}
		rest = rest[n:]
	}
	return true
}

// terminalReportLen returns the length of the terminal report sequence at the
// start of p, or 0 when p does not begin with a complete one. A request, a key
// event or a plain byte is not a report.
func terminalReportLen(p []byte) int {
	if len(p) < 2 || p[0] != 0x1b {
		return 0
	}
	switch p[1] {
	case '[':
		return csiReportLen(p)
	case ']':
		return stringReplyLen(p) // OSC ... BEL | ESC \
	case 'P', '_', '^':
		return stringReplyLen(p) // DCS / APC / PM ... ESC \
	}
	return 0
}

// stringReplyLen matches a BEL- or ST-terminated string sequence (OSC answers,
// DCS/APC/PM replies). A raw ESC that does not open an ST makes it a non-report,
// so a mixed buffer still claims ownership.
func stringReplyLen(p []byte) int {
	for i := 2; i < len(p); i++ {
		switch {
		case p[i] == 0x07:
			return i + 1
		case p[i] == 0x1b:
			if i+1 < len(p) && p[i+1] == '\\' {
				return i + 2
			}
			return 0
		}
	}
	return 0
}

// csiReportLen matches the CSI answers a terminal engine emits on its own —
// focus in/out, device attributes, DSR, DECRPM, kitty keyboard flags, cursor
// position, XTWINOPS geometry — so they can be told apart from key events, which
// usually share the same CSI shape but carry no private marker.
func csiReportLen(p []byte) int {
	i := 2
	var priv byte
	if i < len(p) && (p[i] == '?' || p[i] == '>' || p[i] == '=') {
		priv = p[i]
		i++
	}
	start := i
	for i < len(p) && p[i] >= 0x20 && p[i] <= 0x3f { // parameter and intermediate bytes
		i++
	}
	if i >= len(p) {
		return 0
	}
	final := p[i]
	body := p[start:i]
	hasSep := bytes.IndexByte(body, ';') >= 0
	switch final {
	case 'c': // DA1 (CSI ? … c) / DA2 (CSI > … c)
		if priv == '?' || priv == '>' {
			return i + 1
		}
	case 'q': // XTVERSION answer (CSI > … q)
		if priv == '>' {
			return i + 1
		}
	case 'y': // DECRPM answer (CSI ? … $ y)
		if priv == '?' && bytes.IndexByte(body, '$') >= 0 {
			return i + 1
		}
	case 'u': // kitty keyboard flags (CSI ? … u); a kitty key event is unprivate
		if priv == '?' {
			return i + 1
		}
	case 'R': // cursor position report (CSI row ; col R)
		if priv == 0 && hasSep {
			return i + 1
		}
	case 't': // XTWINOPS geometry/size answer (CSI 4|6|8;… t)
		if priv == 0 && hasSep {
			return i + 1
		}
	case 'n': // DSR answer (CSI 0 n)
		if priv == 0 && bytes.Equal(body, []byte("0")) {
			return i + 1
		}
	case 'I', 'O': // focus in/out
		if priv == 0 && len(body) == 0 {
			return i + 1
		}
	}
	return 0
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

// rexFocusTimeout bounds Focus/Blur RPC sequences (own_block + resize, or
// disown_block) so a slow rex server cannot wedge the sequential control loop
// for 10-20s.
var rexFocusTimeout = 3 * time.Second

func (s *rexStream) focusContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	base := s.ctx
	if base == nil {
		return ctx, func() {}
	}
	merged, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(base, cancel)
	return merged, func() {
		stop()
		cancel()
	}
}

// FocusContext implements ProtoContextFocuser by claiming block ownership
// (mode="take") and resizing the block within ctx's deadline (and s.ctx).
func (s *rexStream) FocusContext(ctx context.Context) error {
	if s.ctrl == nil {
		return nil
	}
	fctx, cancel := s.focusContext(ctx)
	defer cancel()
	return s.takeOwnership(fctx)
}

// Focus implements ProtoFocuser by claiming block ownership (mode="take") and
// resizing the block to the client's recorded geometry, bounded by rexFocusTimeout.
func (s *rexStream) Focus() error {
	ctx, cancel := context.WithTimeout(context.Background(), rexFocusTimeout)
	defer cancel()
	return s.FocusContext(ctx)
}

// BlurContext implements ProtoContextFocuser by releasing block ownership via
// session.disown_block within ctx's deadline (and s.ctx). Ignores bad_request
// when the block is already closed.
func (s *rexStream) BlurContext(ctx context.Context) error {
	if s.ctrl == nil {
		return nil
	}
	fctx, cancel := s.focusContext(ctx)
	defer cancel()
	s.ownOpMu.Lock()
	defer s.ownOpMu.Unlock()
	_, err := s.ctrl.Call(fctx, "session.disown_block", map[string]any{
		"session_id": s.sessionID,
		"block_ids":  []string{s.blockID},
	})
	s.setOwning(false)
	if err != nil && isRexBadRequest(err) {
		return nil
	}
	return err
}

// Blur implements ProtoFocuser by releasing block ownership via
// session.disown_block, bounded by rexFocusTimeout.
func (s *rexStream) Blur() error {
	ctx, cancel := context.WithTimeout(context.Background(), rexFocusTimeout)
	defer cancel()
	return s.BlurContext(ctx)
}

// ReleaseSize implements ProtoSizeReleaser: clears recorded client geometry so
// subsequent Focus/Write calls never resize the block, then releases block
// ownership via Blur.
func (s *rexStream) ReleaseSize() error {
	s.ownMu.Lock()
	s.lastCols, s.lastRows = 0, 0
	s.lastCellW, s.lastCellH = 0, 0
	s.ownMu.Unlock()
	return s.Blur()
}

// CurrentSize implements ProtoSizer, returning the block's current grid
// dimensions from resize APCs (or the last applied resize as fallback).
func (s *rexStream) CurrentSize() (uint16, uint16) {
	s.ownMu.Lock()
	defer s.ownMu.Unlock()
	if s.coreCols > 0 && s.coreRows > 0 {
		return s.coreCols, s.coreRows
	}
	return s.lastCols, s.lastRows
}

// Write forwards raw terminal input bytes through com.superlogical.terminal.write.
// On real user input (non-empty and not a bare terminal report — see
// isBareTerminalReport) while not owning the block, it dynamically claims
// ownership (mode="take") first.
// Incomplete trailing UTF-8 sequences are held until the next Write, and large
// inputs are split into JSON-safe chunks without breaking multi-byte runes.
func (s *rexStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.clientID != "" && !isBareTerminalReport(p) && !s.isOwning() {
		_ = s.Focus()
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	buf := append(s.utf8Buf, p...)
	send, rem := splitIncompleteUTF8(buf)
	sendStr := string(send)
	s.utf8Buf = append(s.utf8Buf[:0], rem...)
	if len(sendStr) == 0 {
		return len(p), nil
	}

	chunks := rexSplitWriteChunks(sendStr, rexWriteMaxEncodedBytes)
	for _, chunk := range chunks {
		_, err := s.ctrl.Call(s.ctx, "com.superlogical.terminal.write", map[string]any{
			"session_id": s.sessionID,
			"block_id":   s.blockID,
			"args":       map[string]any{"data": chunk},
		})
		if err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// jsonEscapedRuneLen returns the byte length of r when JSON-encoded by
// encoding/json inside a string literal.
func jsonEscapedRuneLen(r rune, size int) int {
	switch r {
	case '"', '\\':
		return 2
	case '<', '>', '&', '\u2028', '\u2029':
		return 6 // encoding/json escapes HTML chars and line/paragraph separators as \uXXXX
	}
	if r < 0x20 {
		return 6 // \u00XX (worst-case upper bound; \n/\r/\t are 2, still <= 6)
	}
	return size
}

// rexSplitWriteChunks splits s into non-empty substrings whose JSON-encoded
// length each fits within maxEncoded bytes, without splitting multi-byte UTF-8
// runes.
func rexSplitWriteChunks(s string, maxEncoded int) []string {
	if len(s) == 0 {
		return nil
	}
	if maxEncoded < 8 {
		maxEncoded = 8
	}
	var chunks []string
	start := 0
	encLen := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		rl := jsonEscapedRuneLen(r, size)
		if encLen > 0 && encLen+rl > maxEncoded {
			chunks = append(chunks, s[start:i])
			start = i
			encLen = 0
		}
		encLen += rl
		i += size
	}
	if start < len(s) {
		chunks = append(chunks, s[start:])
	}
	return chunks
}

// splitIncompleteUTF8 separates a trailing incomplete UTF-8 rune prefix (up to
// 3 bytes) from buf so it can be completed on the next Write.
func splitIncompleteUTF8(buf []byte) (send, rem []byte) {
	n := len(buf)
	if n == 0 {
		return nil, nil
	}
	// Find the start of the last rune (at most 3 bytes back).
	start := n - 1
	for i := 0; i < 3 && start > 0 && !utf8.RuneStart(buf[start]); i++ {
		start--
	}
	if utf8.FullRune(buf[start:]) {
		return buf, nil
	}
	return buf[:start], buf[start:]
}

func (s *rexStream) sendResize(ctx context.Context, cols, rows, cellW, cellH uint16) error {
	if s.ctrl == nil || cols == 0 || rows == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	args := map[string]any{
		"columns": cols,
		"rows":    rows,
	}
	if cellW > 0 && cellH > 0 {
		args["cell_width_px"] = cellW
		args["cell_height_px"] = cellH
	}
	_, err := s.ctrl.Call(ctx, "com.superlogical.terminal.resize", map[string]any{
		"session_id": s.sessionID,
		"block_id":   s.blockID,
		"args":       args,
	})
	if err == nil {
		s.ownMu.Lock()
		s.coreCols, s.coreRows = cols, rows
		s.ownMu.Unlock()
	}
	return err
}

// Resize updates the rex block's terminal dimensions via
// com.superlogical.terminal.resize.
func (s *rexStream) Resize(cols, rows uint16) error {
	return s.ResizePixels(cols, rows, 0, 0)
}

// ResizePixels implements protoPixelResizer, recording the client's desired
// terminal geometry and sending com.superlogical.terminal.resize only while
// this stream owns the block.
func (s *rexStream) ResizePixels(cols, rows, cellW, cellH uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	s.ownMu.Lock()
	s.lastCols, s.lastRows = cols, rows
	if cellW > 0 && cellH > 0 {
		s.lastCellW, s.lastCellH = cellW, cellH
	}
	owning := s.owning
	s.ownMu.Unlock()
	if !owning {
		return nil
	}
	s.ownOpMu.Lock()
	defer s.ownOpMu.Unlock()
	s.ownMu.Lock()
	owning = s.owning
	cols, rows, cw, ch := s.lastCols, s.lastRows, s.lastCellW, s.lastCellH
	s.ownMu.Unlock()
	if !owning || cols == 0 || rows == 0 {
		return nil
	}
	return s.sendResize(s.ctx, cols, rows, cw, ch)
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
