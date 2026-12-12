package muxer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	hcProtoGeneration = 1
	hcMaxFramePayload = 16 * 1024 * 1024

	hcFrameData           uint8 = 0
	hcFrameCredit         uint8 = 1
	hcFrameClose          uint8 = 2
	hcFrameResize         uint8 = 3
	hcFrameFocus          uint8 = 4
	hcFrameFacts          uint8 = 5
	hcFrameAutomaticInput uint8 = 6
	hcFrameSizeControl    uint8 = 7

	hcAttachHistoryLines = 2000
	hcWriteChunkBytes    = 64 * 1024
	hcCreditBatchBytes   = 32 * 1024
	hcLiveBufMaxBytes    = 4 * 1024 * 1024
	hcEarlyFrameCap      = 256

	hcRPCTimeout   = 10 * time.Second
	hcCloseTimeout = 500 * time.Millisecond

	hcInitSyncQuietGap = 40 * time.Millisecond
	hcInitSyncHardCap  = 400 * time.Millisecond

	hcInitSyncPending uint8 = 0
	hcInitSyncActive  uint8 = 1
	hcInitSyncDone    uint8 = 2
)

// hcRPCError is a JSON-RPC 2.0 error returned by herdr-core.
type hcRPCError struct {
	Method  string
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
	Raw     string          `json:"-"`
}

func (e *hcRPCError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("hc: %s: %s (code %d)", e.Method, e.Message, e.Code)
	}
	return fmt.Sprintf("hc: %s: %s", e.Method, e.Raw)
}

func parseHCRPCError(method string, raw json.RawMessage) error {
	e := &hcRPCError{Method: method, Raw: string(raw)}
	_ = json.Unmarshal(raw, e)
	return e
}

// hcSocketPath resolves the local herdr-core Unix socket following hc's
// documented endpoint order:
//  1. $HC_SOCKET when non-empty (returned directly).
//  2. $XDG_RUNTIME_DIR/herdr-core/<sess>.sock
//  3. /run/user/<uid>/herdr-core/<sess>.sock
//  4. $XDG_STATE_HOME/herdr-core/<sess>/<sess>.sock (or $HOME/.local/state/...)
//
// where <sess> is $HC_SESSION or "default".
func hcSocketPath() (string, error) {
	if raw := strings.TrimSpace(envLookup("HC_SOCKET")); raw != "" {
		return raw, nil
	}
	sess := firstNonEmpty(strings.TrimSpace(envLookup("HC_SESSION")), "default")
	sockName := sess + ".sock"

	var candidates []string
	if xdg := envLookup("XDG_RUNTIME_DIR"); xdg != "" {
		candidates = append(candidates, filepath.Join(xdg, "herdr-core", sockName))
	}
	candidates = append(candidates, fmt.Sprintf("/run/user/%d/herdr-core/%s", os.Getuid(), sockName))
	if state := envLookup("XDG_STATE_HOME"); state != "" {
		candidates = append(candidates, filepath.Join(state, "herdr-core", sess, sockName))
	} else if home := envLookup("HOME"); home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "state", "herdr-core", sess, sockName))
	}

	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && info.Mode()&os.ModeSocket != 0 {
			return p, nil
		}
	}
	return "", errors.New("hc: no local server socket found")
}

// hcEnsureSocket returns the local hc socket path, starting the core once via
// `hc server start` when no socket exists yet and HC_SOCKET is unset.
func hcEnsureSocket(ctx context.Context) (string, error) {
	if sock, err := hcSocketPath(); err == nil {
		return sock, nil
	} else if strings.TrimSpace(envLookup("HC_SOCKET")) != "" {
		return "", err
	}
	if err := runMuxer(ctx, "hc", "server", "start"); err != nil {
		return "", err
	}
	return hcSocketPath()
}

// hcWriteFrame writes one framed herdr-core message:
// [channel u32 LE][kind u8][len u32 LE][payload].
func hcWriteFrame(w io.Writer, channel uint32, kind uint8, payload []byte) error {
	if len(payload) > hcMaxFramePayload {
		return fmt.Errorf("hc: frame payload %d exceeds limit %d", len(payload), hcMaxFramePayload)
	}
	var hdr [9]byte
	binary.LittleEndian.PutUint32(hdr[0:4], channel)
	hdr[4] = kind
	binary.LittleEndian.PutUint32(hdr[5:9], uint32(len(payload)))
	if len(payload) == 0 {
		_, err := w.Write(hdr[:])
		return err
	}
	// Combine header and small payloads into a single write so the peer never
	// sees an unnecessary split syscall on the Unix socket.
	if len(payload) <= 64*1024 {
		buf := make([]byte, 9+len(payload))
		copy(buf[:9], hdr[:])
		copy(buf[9:], payload)
		_, err := w.Write(buf)
		return err
	}
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// hcReadFrame reads one framed herdr-core message from r.
func hcReadFrame(r io.Reader) (channel uint32, kind uint8, payload []byte, err error) {
	var hdr [9]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	channel = binary.LittleEndian.Uint32(hdr[0:4])
	kind = hdr[4]
	length := binary.LittleEndian.Uint32(hdr[5:9])
	if length > hcMaxFramePayload {
		return 0, 0, nil, fmt.Errorf("hc: frame payload %d exceeds limit %d", length, hcMaxFramePayload)
	}
	if length == 0 {
		return channel, kind, nil, nil
	}
	payload = make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, 0, nil, err
	}
	return channel, kind, payload, nil
}

type hcFrame struct {
	kind    uint8
	payload []byte
}

// hcChannelHandler receives frames for one channel N > 0 in strict arrival
// order. onClose is called at most once if the underlying hcConn terminates.
type hcChannelHandler struct {
	onFrame func(kind uint8, payload []byte)
	onClose func(err error)
}

type hcChannelEntry struct {
	mu      sync.Mutex
	handler *hcChannelHandler
	early   []hcFrame
	closed  bool
	closeEr error
}

// hcConn is a framed JSON-RPC 2.0 + multiplexed channel connection to local
// herdr-core. A single dedicated background reader goroutine reads all frames
// after the plain-mode hello handshake, dispatching channel 0 RPC responses by
// id, channel 0 notifications to onNotify, and channel N > 0 frames to
// registered channel handlers (buffering any early frames that arrive before
// RegisterChannel completes).
type hcConn struct {
	conn     net.Conn
	br       *bufio.Reader
	version  string
	features map[string]bool
	onNotify func(method string, params json.RawMessage)

	done chan struct{}

	writeMu sync.Mutex

	pending rpcPending

	mu       sync.Mutex
	channels map[uint32]*hcChannelEntry
	closed   bool
	closeErr error

	closeOnce sync.Once
}

// hcConnect dials sockPath over Unix domain socket, completes the plain-mode
// JSON-RPC 2.0 `hello` handshake requesting framed mode, and starts the
// background frame reader goroutine.
func hcConnect(ctx context.Context, sockPath string, onNotify func(method string, params json.RawMessage)) (*hcConn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, hcRPCTimeout)
	defer cancel()

	var d net.Dialer
	rawConn, err := d.DialContext(dialCtx, "unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("hc: dial %s: %w", sockPath, err)
	}
	c, err := hcHandshake(dialCtx, rawConn, onNotify)
	if err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	return c, nil
}

// hcHandshake performs the plain-mode `hello` handshake on conn, verifies
// framed mode was enabled, and starts the framed reader loop.
func hcHandshake(ctx context.Context, conn net.Conn, onNotify func(method string, params json.RawMessage)) (*hcConn, error) {
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}

	helloReq, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      uint64 `json:"id"`
		Method  string `json:"method"`
		Params  struct {
			Generation uint32   `json:"generation"`
			Framed     bool     `json:"framed"`
			Features   []string `json:"features"`
		} `json:"params"`
	}{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "hello",
		Params: struct {
			Generation uint32   `json:"generation"`
			Framed     bool     `json:"framed"`
			Features   []string `json:"features"`
		}{
			Generation: hcProtoGeneration,
			Framed:     true,
			Features:   []string{"size_control"},
		},
	})
	if err != nil {
		return nil, err
	}
	helloReq = append(helloReq, '\n')
	if _, err := conn.Write(helloReq); err != nil {
		return nil, fmt.Errorf("hc: send hello: %w", err)
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("hc: read hello reply: %w", err)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		return nil, fmt.Errorf("hc: decode hello reply: %w", err)
	}
	if len(env.Error) > 0 && string(bytes.TrimSpace(env.Error)) != "null" {
		return nil, parseHCRPCError("hello", env.Error)
	}
	var res struct {
		Generation uint32   `json:"generation"`
		Version    string   `json:"version"`
		Framed     bool     `json:"framed"`
		Features   []string `json:"features"`
	}
	if err := json.Unmarshal(env.Result, &res); err != nil {
		return nil, fmt.Errorf("hc: decode hello result: %w", err)
	}
	if !res.Framed {
		return nil, errors.New("hc: server did not enable framed mode")
	}

	feats := make(map[string]bool, len(res.Features))
	for _, f := range res.Features {
		if f != "" {
			feats[f] = true
		}
	}
	c := &hcConn{
		conn:     conn,
		br:       br,
		version:  res.Version,
		features: feats,
		onNotify: onNotify,
		done:     make(chan struct{}),
		pending:  newRPCPending(1), // 1 was used by hello
		channels: make(map[uint32]*hcChannelEntry),
	}
	go c.readLoop()
	return c, nil
}

func (c *hcConn) hasFeature(name string) bool {
	return c != nil && c.features[name]
}

// Done returns a channel closed when the reader goroutine exits.
func (c *hcConn) Done() <-chan struct{} {
	return c.done
}

// RegisterChannel attaches handler to channel N > 0, replaying any frames that
// arrived between the RPC response and registration in strict arrival order.
func (c *hcConn) RegisterChannel(ch uint32, handler hcChannelHandler) {
	if ch == 0 {
		return
	}
	c.mu.Lock()
	entry, ok := c.channels[ch]
	if !ok {
		entry = &hcChannelEntry{}
		c.channels[ch] = entry
	}
	connClosed := c.closed
	connErr := c.closeErr
	c.mu.Unlock()

	entry.mu.Lock()
	for _, f := range entry.early {
		if handler.onFrame != nil {
			handler.onFrame(f.kind, f.payload)
		}
	}
	entry.early = nil
	entry.handler = &handler
	closedNow := entry.closed || connClosed
	closeErr := entry.closeEr
	if closeErr == nil {
		closeErr = connErr
	}
	entry.mu.Unlock()

	if closedNow && handler.onClose != nil {
		handler.onClose(closeErr)
	}
}

// UnregisterChannel detaches any handler registered for channel ch.
func (c *hcConn) UnregisterChannel(ch uint32) {
	if ch == 0 {
		return
	}
	c.mu.Lock()
	delete(c.channels, ch)
	c.mu.Unlock()
}

func normalizeJSONRPCID(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s, true
	}
	var u uint64
	if json.Unmarshal(trimmed, &u) == nil {
		return strconv.FormatUint(u, 10), true
	}
	return string(trimmed), true
}

func (c *hcConn) readLoop() {
	defer close(c.done)
	for {
		ch, kind, payload, err := hcReadFrame(c.br)
		if err != nil {
			c.failAll(err)
			return
		}
		if ch == 0 {
			if kind != hcFrameData {
				continue
			}
			var env struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(payload, &env) != nil {
				continue
			}
			idStr, hasID := normalizeJSONRPCID(env.ID)
			if !hasID && env.Method != "" {
				if c.onNotify != nil {
					c.onNotify(env.Method, env.Params)
				}
				continue
			}
			if hasID {
				c.pending.resolve(idStr, rpcResult{payload: env.Result, errBytes: env.Error})
			}
			continue
		}

		c.mu.Lock()
		entry, ok := c.channels[ch]
		if !ok {
			entry = &hcChannelEntry{}
			c.channels[ch] = entry
		}
		c.mu.Unlock()

		entry.mu.Lock()
		if entry.handler != nil {
			if entry.handler.onFrame != nil {
				entry.handler.onFrame(kind, payload)
			}
		} else if len(entry.early) < hcEarlyFrameCap {
			entry.early = append(entry.early, hcFrame{kind: kind, payload: payload})
		}
		entry.mu.Unlock()
	}
}

func (c *hcConn) failAll(err error) {
	c.pending.failAll(err)

	c.mu.Lock()
	c.closed = true
	if c.closeErr == nil {
		c.closeErr = err
	}
	entries := make([]*hcChannelEntry, 0, len(c.channels))
	for _, entry := range c.channels {
		entries = append(entries, entry)
	}
	c.mu.Unlock()

	for _, entry := range entries {
		entry.mu.Lock()
		entry.closed = true
		if entry.closeEr == nil {
			entry.closeEr = err
		}
		h := entry.handler
		entry.mu.Unlock()
		if h != nil && h.onClose != nil {
			h.onClose(err)
		}
	}
}

// Call sends one JSON-RPC 2.0 request on channel 0 and awaits its response.
// Safe for concurrent callers.
func (c *hcConn) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	callCtx, cancel := context.WithTimeout(ctx, hcRPCTimeout)
	defer cancel()

	numID, idKey, ch, err := c.pending.alloc()
	if err != nil {
		return nil, fmt.Errorf("hc: %s: %w", method, err)
	}

	if params == nil {
		params = map[string]any{}
	}
	reqBytes, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      uint64 `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{
		JSONRPC: "2.0",
		ID:      numID,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		c.pending.remove(idKey)
		return nil, err
	}

	if err := c.SendFrame(0, hcFrameData, reqBytes); err != nil {
		c.pending.remove(idKey)
		return nil, fmt.Errorf("hc: send %s: %w", method, err)
	}

	select {
	case res := <-ch:
		if res.connErr != nil {
			return nil, fmt.Errorf("hc: %s: %w", method, res.connErr)
		}
		if len(res.errBytes) > 0 && string(bytes.TrimSpace(res.errBytes)) != "null" {
			return nil, parseHCRPCError(method, res.errBytes)
		}
		return res.payload, nil
	case <-callCtx.Done():
		c.pending.remove(idKey)
		return nil, fmt.Errorf("hc: %s: %w", method, callCtx.Err())
	}
}

// SendFrame writes one framed message with serialized write access.
func (c *hcConn) SendFrame(channel uint32, kind uint8, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return hcWriteFrame(c.conn, channel, kind, payload)
}

// SendCredit writes a 4-byte little-endian CREDIT frame on channel.
func (c *hcConn) SendCredit(channel uint32, n uint32) error {
	if n == 0 {
		return nil
	}
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], n)
	return c.SendFrame(channel, hcFrameCredit, buf[:])
}

// Close closes the underlying Unix socket and waits for the reader loop to exit.
func (c *hcConn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		c.pending.markClosed()
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		closeErr = c.conn.Close()
		select {
		case <-c.done:
		case <-time.After(hcCloseTimeout):
		}
	})
	return closeErr
}

// hcStream is an in-process bidirectional terminal stream attached to one hc
// terminal via framed `terminal.attach`. It implements ProtoStream, protoUnit,
// protoPixelResizer, and protoFocuser.
type hcStream struct {
	conn       *hcConn
	channel    uint32
	terminalID string

	bufMu              sync.Mutex
	bufCond            *sync.Cond
	liveBuf            []byte
	readErr            error
	unacked            uint32
	initSyncState      uint8
	initSyncQuietGap   time.Duration
	initSyncHardCap    time.Duration
	initSyncQuietGen   uint64
	initSyncStripper   syncOutputStripper
	initSyncQuietTimer *time.Timer
	initSyncCapTimer   *time.Timer

	sizeMu         sync.Mutex
	keepSize       bool
	lastCols       uint16
	lastRows       uint16
	lastCellW      uint16
	lastCellH      uint16
	hasSizeControl bool
	leading        bool
	coreCols       uint16
	coreRows       uint16

	closeOnce sync.Once
}

// openHCStream connects a dedicated framed hcConn to sockPath and attaches to
// terminalID (passing initial cols/rows/cellW/cellH with resumed=true and
// scrollback history so attaching never hijacks an active competing viewer).
func openHCStream(ctx context.Context, sockPath, terminalID string, cols, rows, cellW, cellH uint16) (*hcStream, error) {
	return openHCStreamWithKeepSize(ctx, sockPath, terminalID, cols, rows, cellW, cellH, false)
}

func openHCStreamWithKeepSize(ctx context.Context, sockPath, terminalID string, cols, rows, cellW, cellH uint16, keepSize bool) (*hcStream, error) {
	if terminalID == "" {
		return nil, errors.New("hc: terminal id required")
	}
	if cols == 0 || rows == 0 {
		cols, rows = 80, 24
	}
	conn, err := hcConnect(ctx, sockPath, nil)
	if err != nil {
		return nil, err
	}

	params := map[string]any{
		"terminal": terminalID,
		"cols":     cols,
		"rows":     rows,
		"history":  hcAttachHistoryLines,
		"resumed":  true,
	}
	if conn.hasFeature("size_control") {
		params["size_control"] = true
	}
	if !keepSize && cellW > 0 && cellH > 0 {
		params["display"] = map[string]any{
			"cell": []uint16{cellW, cellH},
		}
	}

	raw, err := conn.Call(ctx, "terminal.attach", params)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	var resp struct {
		Channel     uint32     `json:"channel"`
		SizeControl bool       `json:"size_control"`
		Terminal    hcTerminal `json:"terminal"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("hc: decode terminal.attach: %w", err)
	}
	if resp.Channel == 0 {
		_ = conn.Close()
		return nil, errors.New("hc: terminal.attach returned zero channel")
	}

	resolved := firstNonEmpty(resp.Terminal.Address, terminalID)
	s := &hcStream{
		conn:           conn,
		channel:        resp.Channel,
		terminalID:     resolved,
		keepSize:       keepSize,
		lastCols:       cols,
		lastRows:       rows,
		lastCellW:      cellW,
		lastCellH:      cellH,
		hasSizeControl: resp.SizeControl,
		coreCols:       resp.Terminal.Cols,
		coreRows:       resp.Terminal.Rows,
	}
	s.bufCond = sync.NewCond(&s.bufMu)

	if keepSize && resp.Terminal.Cols > 0 && resp.Terminal.Rows > 0 &&
		(resp.Terminal.Cols != cols || resp.Terminal.Rows != rows) {
		s.lastCols, s.lastRows = resp.Terminal.Cols, resp.Terminal.Rows
		_ = s.sendFactsSize(resp.Terminal.Cols, resp.Terminal.Rows)
	}

	conn.RegisterChannel(resp.Channel, hcChannelHandler{
		onFrame: s.handleFrame,
		onClose: func(error) {
			s.setReadErr(io.EOF)
		},
	})
	return s, nil
}

func (s *hcStream) sendFactsSize(cols, rows uint16) error {
	raw, err := json.Marshal(map[string]any{
		"size": map[string]uint16{"cols": cols, "rows": rows},
	})
	if err != nil {
		return err
	}
	return s.conn.SendFrame(s.channel, hcFrameFacts, raw)
}

func (s *hcStream) appendLiveBufLocked(p []byte) {
	if len(p) == 0 {
		return
	}
	s.liveBuf = append(s.liveBuf, p...)
	if len(s.liveBuf) > hcLiveBufMaxBytes {
		drop := len(s.liveBuf) - hcLiveBufMaxBytes
		copy(s.liveBuf, s.liveBuf[drop:])
		s.liveBuf = s.liveBuf[:hcLiveBufMaxBytes]
	}
}

func (s *hcStream) closeInitSyncLocked() {
	if s.initSyncQuietTimer != nil {
		s.initSyncQuietTimer.Stop()
		s.initSyncQuietTimer = nil
	}
	if s.initSyncCapTimer != nil {
		s.initSyncCapTimer.Stop()
		s.initSyncCapTimer = nil
	}
	if s.initSyncState == hcInitSyncActive {
		s.initSyncState = hcInitSyncDone
		s.appendLiveBufLocked(s.initSyncStripper.Flush())
		s.appendLiveBufLocked([]byte(syncOutputEnd))
		return
	}
	s.initSyncState = hcInitSyncDone
}

func (s *hcStream) closeInitSync() {
	s.bufMu.Lock()
	if s.initSyncState == hcInitSyncActive {
		s.closeInitSyncLocked()
		s.bufCond.Broadcast()
	}
	s.bufMu.Unlock()
}

func (s *hcStream) closeInitSyncForGen(gen uint64) {
	s.bufMu.Lock()
	if s.initSyncState == hcInitSyncActive && s.initSyncQuietGen == gen {
		s.closeInitSyncLocked()
		s.bufCond.Broadcast()
	}
	s.bufMu.Unlock()
}

func (s *hcStream) handleFrame(kind uint8, payload []byte) {
	switch kind {
	case hcFrameData:
		if len(payload) == 0 {
			return
		}
		s.bufMu.Lock()
		switch s.initSyncState {
		case hcInitSyncPending:
			s.initSyncState = hcInitSyncActive
			s.appendLiveBufLocked([]byte(syncOutputBegin))
			s.appendLiveBufLocked(s.initSyncStripper.Feed(payload))
			quietGap := s.initSyncQuietGap
			if quietGap <= 0 {
				quietGap = hcInitSyncQuietGap
			}
			hardCap := s.initSyncHardCap
			if hardCap <= 0 {
				hardCap = hcInitSyncHardCap
			}
			s.initSyncQuietGen++
			gen := s.initSyncQuietGen
			s.initSyncQuietTimer = time.AfterFunc(quietGap, func() { s.closeInitSyncForGen(gen) })
			s.initSyncCapTimer = time.AfterFunc(hardCap, s.closeInitSync)
		case hcInitSyncActive:
			s.appendLiveBufLocked(s.initSyncStripper.Feed(payload))
			quietGap := s.initSyncQuietGap
			if quietGap <= 0 {
				quietGap = hcInitSyncQuietGap
			}
			if s.initSyncQuietTimer != nil {
				s.initSyncQuietTimer.Stop()
			}
			s.initSyncQuietGen++
			gen := s.initSyncQuietGen
			s.initSyncQuietTimer = time.AfterFunc(quietGap, func() { s.closeInitSyncForGen(gen) })
		default:
			s.appendLiveBufLocked(payload)
		}
		s.bufCond.Broadcast()
		s.bufMu.Unlock()

	case hcFrameClose:
		s.setReadErr(io.EOF)

	case hcFrameResize:
		if len(payload) >= 4 {
			cols := binary.LittleEndian.Uint16(payload[0:2])
			rows := binary.LittleEndian.Uint16(payload[2:4])
			var syncFacts bool
			s.sizeMu.Lock()
			s.coreCols, s.coreRows = cols, rows
			if s.keepSize && cols > 0 && rows > 0 && (cols != s.lastCols || rows != s.lastRows) {
				s.lastCols, s.lastRows = cols, rows
				syncFacts = s.hasSizeControl
			}
			s.sizeMu.Unlock()
			if syncFacts {
				_ = s.sendFactsSize(cols, rows)
			}
		}

	case hcFrameSizeControl:
		if len(payload) >= 5 {
			cols := binary.LittleEndian.Uint16(payload[0:2])
			rows := binary.LittleEndian.Uint16(payload[2:4])
			flags := payload[4]
			var syncFacts bool
			s.sizeMu.Lock()
			s.hasSizeControl = true
			s.coreCols, s.coreRows = cols, rows
			s.leading = (flags & 1) != 0
			if s.keepSize && cols > 0 && rows > 0 && (cols != s.lastCols || rows != s.lastRows) {
				s.lastCols, s.lastRows = cols, rows
				syncFacts = true
			}
			s.sizeMu.Unlock()
			if syncFacts {
				_ = s.sendFactsSize(cols, rows)
			}
		}
	}
}

func (s *hcStream) setReadErr(err error) {
	s.bufMu.Lock()
	s.closeInitSyncLocked()
	if s.readErr == nil {
		s.readErr = err
	}
	s.bufCond.Broadcast()
	s.bufMu.Unlock()
}

// UnitID implements protoUnit, returning the concrete hc terminal address.
func (s *hcStream) UnitID() string { return s.terminalID }

// Read returns terminal output bytes from the attach channel, returning CREDIT
// frames back to herdr-core as bytes are consumed so high-throughput output
// never stalls.
func (s *hcStream) Read(p []byte) (int, error) {
	if s.bufCond == nil {
		return 0, io.EOF
	}
	var creditToSend uint32
	s.bufMu.Lock()
	for len(s.liveBuf) == 0 && s.readErr == nil {
		s.bufCond.Wait()
	}
	if len(s.liveBuf) > 0 {
		n := copy(p, s.liveBuf)
		s.liveBuf = s.liveBuf[n:]
		if len(s.liveBuf) == 0 {
			s.liveBuf = s.liveBuf[:0]
		}
		s.unacked += uint32(n)
		if s.unacked >= hcCreditBatchBytes {
			creditToSend = s.unacked
			s.unacked = 0
		}
		s.bufMu.Unlock()
		if creditToSend > 0 && s.conn != nil {
			_ = s.conn.SendCredit(s.channel, creditToSend)
		}
		return n, nil
	}
	err := s.readErr
	s.bufMu.Unlock()
	return 0, err
}

// Write forwards raw terminal input bytes as DATA frames on the attach channel,
// splitting large writes into bounded chunks.
func (s *hcStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	written := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > hcWriteChunkBytes {
			chunk = p[:hcWriteChunkBytes]
		}
		if err := s.conn.SendFrame(s.channel, hcFrameData, chunk); err != nil {
			return written, err
		}
		written += len(chunk)
		p = p[len(chunk):]
	}
	return written, nil
}

// Resize updates the attach stream's terminal grid dimensions.
func (s *hcStream) Resize(cols, rows uint16) error {
	return s.ResizePixels(cols, rows, 0, 0)
}

// ResizePixels implements protoPixelResizer. When the requested geometry
// matches what was already announced (including the initial terminal.attach
// dims), it is a no-op so passive attach never claims size control away from a
// competing viewer. When size_control was negotiated and this viewer is not
// currently leading, preferred grid updates flow through FACTS instead of
// RESIZE so they do not steal control; otherwise RESIZE (plus FACTS when cell
// pixel dims changed) is sent.
func (s *hcStream) ResizePixels(cols, rows, cellW, cellH uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	s.sizeMu.Lock()
	s.keepSize = false
	sizeChanged := cols != s.lastCols || rows != s.lastRows
	cellChanged := cellW > 0 && cellH > 0 && (cellW != s.lastCellW || cellH != s.lastCellH)
	if !sizeChanged && !cellChanged {
		s.sizeMu.Unlock()
		return nil
	}
	s.lastCols, s.lastRows = cols, rows
	if cellW > 0 && cellH > 0 {
		s.lastCellW, s.lastCellH = cellW, cellH
	}
	passiveFacts := s.hasSizeControl && !s.leading
	s.sizeMu.Unlock()

	if passiveFacts {
		facts := map[string]any{}
		if sizeChanged {
			facts["size"] = map[string]uint16{"cols": cols, "rows": rows}
		}
		if cellW > 0 && cellH > 0 {
			facts["cell"] = []uint16{cellW, cellH}
		}
		if len(facts) > 0 {
			raw, err := json.Marshal(facts)
			if err != nil {
				return err
			}
			return s.conn.SendFrame(s.channel, hcFrameFacts, raw)
		}
		return nil
	}

	if sizeChanged {
		var buf [4]byte
		binary.LittleEndian.PutUint16(buf[0:2], cols)
		binary.LittleEndian.PutUint16(buf[2:4], rows)
		if err := s.conn.SendFrame(s.channel, hcFrameResize, buf[:]); err != nil {
			return err
		}
	}
	if cellChanged {
		raw, err := json.Marshal(map[string]any{
			"cell": []uint16{cellW, cellH},
		})
		if err != nil {
			return err
		}
		return s.conn.SendFrame(s.channel, hcFrameFacts, raw)
	}
	return nil
}

// Focus implements protoFocuser by sending FOCUS([1]) on the attach channel.
func (s *hcStream) Focus() error {
	return s.conn.SendFrame(s.channel, hcFrameFocus, []byte{1})
}

// Blur implements protoFocuser by sending FOCUS([0]) on the attach channel.
func (s *hcStream) Blur() error {
	return s.conn.SendFrame(s.channel, hcFrameFocus, []byte{0})
}

// ReleaseSize implements ProtoSizeReleaser: re-enables keep-size mode, syncs
// preferred FACTS size to the core's current dimensions so future Focus/Write
// never triggers a resize, and blurs this viewer.
func (s *hcStream) ReleaseSize() error {
	var syncCols, syncRows uint16
	s.sizeMu.Lock()
	s.keepSize = true
	if s.coreCols > 0 && s.coreRows > 0 && (s.coreCols != s.lastCols || s.coreRows != s.lastRows) {
		s.lastCols, s.lastRows = s.coreCols, s.coreRows
		syncCols, syncRows = s.coreCols, s.coreRows
	}
	s.sizeMu.Unlock()
	if syncCols > 0 && syncRows > 0 {
		if err := s.sendFactsSize(syncCols, syncRows); err != nil {
			return err
		}
	}
	return s.Blur()
}

// CurrentSize implements ProtoSizer, returning the terminal's current grid
// dimensions as reported by herdr-core (falling back to lastCols/lastRows).
func (s *hcStream) CurrentSize() (uint16, uint16) {
	s.sizeMu.Lock()
	defer s.sizeMu.Unlock()
	if s.coreCols > 0 && s.coreRows > 0 {
		return s.coreCols, s.coreRows
	}
	return s.lastCols, s.lastRows
}

// Close detaches cleanly by sending an empty CLOSE frame on the attach channel
// and closing the dedicated hcConn.
func (s *hcStream) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.setReadErr(io.EOF)
		_ = s.conn.SendFrame(s.channel, hcFrameClose, nil)
		s.conn.UnregisterChannel(s.channel)
		closeErr = s.conn.Close()
	})
	return closeErr
}
