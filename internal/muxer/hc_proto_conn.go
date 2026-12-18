package muxer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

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

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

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
	connCtx, cancel := context.WithCancel(context.Background())
	c := &hcConn{
		conn:     conn,
		br:       br,
		version:  res.Version,
		features: feats,
		onNotify: onNotify,
		ctx:      connCtx,
		cancel:   cancel,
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

// context returns the connection's lifecycle context, cancelled as soon as
// Close is called or the reader loop exits.
func (c *hcConn) context() context.Context {
	if c == nil || c.ctx == nil {
		return context.Background()
	}
	return c.ctx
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

func (c *hcConn) readLoop() {
	defer func() {
		c.cancel()
		close(c.done)
	}()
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

// SendFrameContext writes one framed message with serialized write access,
// bounding the write by ctx. If ctx expires or is cancelled while waiting for
// the write lock or while writing, it closes the underlying connection to
// unblock the write without risking a half-written frame on the wire, and
// returns ctx.Err().
func (c *hcConn) SendFrameContext(ctx context.Context, channel uint32, kind uint8, payload []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.conn == nil {
		return net.ErrClosed
	}
	stop := context.AfterFunc(ctx, func() {
		_ = c.conn.Close()
	})
	defer stop()

	c.writeMu.Lock()
	if err := ctx.Err(); err != nil {
		c.writeMu.Unlock()
		return err
	}
	err := hcWriteFrame(c.conn, channel, kind, payload)
	c.writeMu.Unlock()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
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
		c.cancel()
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
