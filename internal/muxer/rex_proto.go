package muxer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"tunn.sh/internal/usersvc"
)

const (
	rexControlRoute       = "/api/control"
	rexControlSubprotocol = "rex.control.v1"
	rexDataRoute          = "/api/data"
	rexDataSubprotocol    = "rex.data.terminal.v1"

	rexAPIMinRevision = 0
	rexAPIMaxRevision = 37

	rexSnapshotMagic     = "GHOSTSNP"
	rexSnapshotVersion   = 1
	rexSnapshotFinishTag = 6
	rexSnapshotMaxBytes  = 256 * 1024 * 1024

	rexAPCMaxBytes          = 1024 * 1024
	rexControlReadLimit     = 4 * 1024 * 1024
	rexDataReadLimit        = 64 * 1024 * 1024
	rexLiveBufMaxBytes      = 4 * 1024 * 1024
	rexWriteMaxEncodedBytes = 128 * 1024 // JSON-encoded chunk cap per write RPC (server cap 960 KiB)
	rexReplayChunkBytes     = 256 * 1024 // JSON-encoded chunk cap per format/blob_read RPC (server cap 960 KiB)
	rexReplayMaxBytes       = 512 * 1024 // cap total raw VT bytes replayed per attach/switch
	rexReplayMaxChunks      = 64
	rexCaptureMaxBytes      = 16 * 1024 // trailing plain-text window for alert snippets
	rexRPCTimeout           = 10 * time.Second
	rexDataTimeout          = 8 * time.Second
	rexInitAPCTimeout       = 2 * time.Second
	rexDetachTimeout        = 2 * time.Second
	rexResumeMaxAttempts    = 2
	rexClientKind           = "other"
	rexClientName           = "tunn.sh"
	rexClientVersion        = "0.1"

	// rexDataCloseBlockClosed is the WebSocket close code Rex sends on
	// /api/data when the attached block closes.
	rexDataCloseBlockClosed = websocket.StatusCode(4000)

	// rexAttachNotice is returned as a fallback by rexStream.Replay when VT
	// screen replay via com.superlogical.terminal.format is unavailable or fails.
	rexAttachNotice = "\x1b[2m[tunn.sh] rex attach: this block's existing screen contents are not replayed; run `rex capture` for its screen and scrollback.\x1b[0m\r\n"
)

// rexHandshakeRejectedError reports a 0x82 rejection frame on /api/data.
type rexHandshakeRejectedError struct {
	Reason byte
}

func (e *rexHandshakeRejectedError) Error() string {
	return fmt.Sprintf("rex: data handshake rejected (reason 0x%02x)", e.Reason)
}

// rexRPCError is an error returned in a rex.control.v1 response envelope.
type rexRPCError struct {
	Method  string
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
	Raw     string `json:"-"`
}

func (e *rexRPCError) Error() string {
	return fmt.Sprintf("rex: %s: %s", e.Method, e.Raw)
}

func parseRexRPCError(method string, raw json.RawMessage) error {
	e := &rexRPCError{Method: method, Raw: string(raw)}
	_ = json.Unmarshal(raw, e)
	return e
}

func isRexBadRequest(err error) bool {
	var re *rexRPCError
	return errors.As(err, &re) && (re.Code == "bad_request" || re.Code == "not_found" || re.Code == "session_not_found")
}

var (
	rexStartMu sync.Mutex

	// rexGOOS is runtime.GOOS, overridden in tests so macOS socket discovery
	// is exercised deterministically on every platform.
	rexGOOS = runtime.GOOS

	// rexRunUserDir returns the Linux fallback runtime directory
	// (/run/user/<uid>) checked by rexSocketPath. Overridden in tests so
	// cold-start tests never probe a host's live rex server.
	rexRunUserDir = func() string {
		return fmt.Sprintf("/run/user/%d", os.Getuid())
	}

	// rexCanUseSystemdScope reports whether this Linux host has systemd-run
	// and a reachable systemd --user manager, allowing `rex server start` to
	// run in its own transient scope outside tunn.service's cgroup. Overridden
	// in tests.
	rexCanUseSystemdScope = func() bool {
		if runtime.GOOS != "linux" {
			return false
		}
		if _, err := exec.LookPath("systemd-run"); err != nil {
			return false
		}
		return usersvc.SystemdReachable(func(name string, args ...string) ([]byte, error) {
			return exec.Command(name, args...).CombinedOutput()
		})
	}
)

// rexSocketPath resolves the local rex server Unix socket:
//  1. $REX_SERVER when non-empty.
//  2. $XDG_RUNTIME_DIR/rex/server.sock
//  3. /run/user/<uid>/rex/server.sock
//  4. $XDG_STATE_HOME/rex/server.sock (or $HOME/.local/state/rex/server.sock)
//  5. $HOME/Library/Application Support/rex/server.sock (on macOS)
//
// Note on remote clients: rex's own remote client address form is
// `ssh://[USER@]HOST[:PORT][/SOCKET]` with no jump component, so a remote rex
// client can only reach the server through tunn.sh via the managed ssh-config
// block. The node-local protoSource always attaches over the local Unix socket.
func rexSocketPath() (string, error) {
	if raw := envLookup("REX_SERVER"); raw != "" {
		return parseRexSocketEnv(raw)
	}
	var candidates []string
	if xdg := envLookup("XDG_RUNTIME_DIR"); xdg != "" {
		candidates = append(candidates, filepath.Join(xdg, "rex", "server.sock"))
	}
	if runUser := rexRunUserDir(); runUser != "" {
		candidates = append(candidates, filepath.Join(runUser, "rex", "server.sock"))
	}
	if state := envLookup("XDG_STATE_HOME"); state != "" {
		candidates = append(candidates, filepath.Join(state, "rex", "server.sock"))
	} else if home := envLookup("HOME"); home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "state", "rex", "server.sock"))
	}
	if rexGOOS == "darwin" {
		if home := envLookup("HOME"); home != "" {
			candidates = append(candidates, filepath.Join(home, "Library", "Application Support", "rex", "server.sock"))
		}
	}

	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && info.Mode()&os.ModeSocket != 0 {
			return p, nil
		}
	}
	return "", errors.New("rex: no local server socket found")
}

// rexEnsureSocket returns the local rex Unix socket path, starting the local
// server once via `rex server start` when no socket exists yet and REX_SERVER
// is unset. On Linux hosts with a reachable systemd --user manager, it wraps
// the start in a transient systemd user scope so the rex server explicitly
// escapes tunn.service's cgroup and survives tunn restarts while tunn.service
// keeps default control-group teardown for its own children.
func rexEnsureSocket(ctx context.Context) (string, error) {
	if sock, err := rexSocketPath(); err == nil {
		return sock, nil
	} else if strings.TrimSpace(envLookup("REX_SERVER")) != "" {
		return "", err
	}
	rexStartMu.Lock()
	defer rexStartMu.Unlock()
	if sock, err := rexSocketPath(); err == nil {
		return sock, nil
	}
	if err := rexStartServer(ctx); err != nil {
		return "", err
	}
	return rexSocketPath()
}

func rexStartServer(ctx context.Context) error {
	if rexCanUseSystemdScope() {
		err := runMuxer(ctx, "systemd-run", "--user", "--scope", "--quiet", "--collect", "--description=rex server", "--", "rex", "server", "start")
		if err == nil {
			return nil
		}
		if _, serr := rexSocketPath(); serr == nil {
			return nil
		}
	}
	return runMuxer(ctx, "rex", "server", "start")
}

// parseRexSocketEnv decodes $REX_SERVER as an absolute path or a (possibly
// percent-encoded) unix:// socket address.
func parseRexSocketEnv(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("rex: empty REX_SERVER")
	}
	switch {
	case strings.HasPrefix(s, "unix://"):
		u, err := url.Parse(s)
		if err != nil {
			return "", fmt.Errorf("rex: invalid REX_SERVER %q: %w", raw, err)
		}
		// url.Parse puts the path in u.Path (unescaped) for unix:///abs/path.
		p := u.Path
		if u.Host != "" {
			if unesc, err := url.PathUnescape(u.Host + u.Path); err == nil {
				p = unesc
			}
		}
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("rex: REX_SERVER %q is not an absolute unix socket path", raw)
		}
		return p, nil
	case strings.HasPrefix(s, "unix:"):
		rest := strings.TrimPrefix(s, "unix:")
		p, err := url.PathUnescape(rest)
		if err != nil {
			return "", fmt.Errorf("rex: invalid REX_SERVER %q: %w", raw, err)
		}
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("rex: REX_SERVER %q is not an absolute unix socket path", raw)
		}
		return p, nil
	case strings.HasPrefix(s, "%2F") || strings.HasPrefix(s, "%2f"):
		p, err := url.PathUnescape(s)
		if err != nil {
			return "", fmt.Errorf("rex: invalid REX_SERVER %q: %w", raw, err)
		}
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("rex: REX_SERVER %q is not an absolute unix socket path", raw)
		}
		return p, nil
	default:
		if !filepath.IsAbs(s) {
			return "", fmt.Errorf("rex: REX_SERVER %q is not a local unix socket path", raw)
		}
		return s, nil
	}
}

// envLookup reads key from environ() (allowing tests to override the node env).
func envLookup(key string) string {
	prefix := key + "="
	for _, kv := range environ() {
		if strings.HasPrefix(kv, prefix) {
			return kv[len(prefix):]
		}
	}
	return ""
}

// rexDialWS opens a WebSocket over the local rex Unix socket and verifies the
// negotiated subprotocol.
func rexDialWS(ctx context.Context, sockPath, route, subprotocol string) (*websocket.Conn, error) {
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dialCtx, "unix", sockPath)
		},
	}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{Transport: transport}
	conn, _, err := websocket.Dial(ctx, "ws://localhost"+route, &websocket.DialOptions{
		HTTPClient:   httpClient,
		Subprotocols: []string{subprotocol},
	})
	if err != nil {
		return nil, fmt.Errorf("rex: dial %s (%s): %w", route, sockPath, err)
	}
	if conn.Subprotocol() != subprotocol {
		_ = conn.Close(websocket.StatusProtocolError, "unexpected subprotocol")
		return nil, fmt.Errorf("rex: server did not negotiate %s (got %q)", subprotocol, conn.Subprotocol())
	}
	return conn, nil
}

type rexControlClientInfo struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	Platform string `json:"platform"`
}

type rexControlHelloMsg struct {
	Type           string               `json:"type"`
	APIRevision    int                  `json:"api_revision"`
	APIMinRevision int                  `json:"api_min_revision"`
	Client         rexControlClientInfo `json:"client"`
}

type rexControlWelcomeMsg struct {
	Type        string `json:"type"`
	APIRevision *int   `json:"api_revision"`
	ClientID    string `json:"client_id"`
	Client      *struct {
		ID string `json:"id"`
	} `json:"client"`
}

type rexControlWelcome struct {
	APIRevision int
	ClientID    string
}

// rexEncodeControlHello encodes the rex.control.v1 client HELLO JSON frame.
// Uses kind="other" so rev 17+ servers never route interactive rex.ui modal
// prompts to headless/daemon control connections.
func rexEncodeControlHello(version string) ([]byte, error) {
	if version == "" {
		version = rexClientVersion
	}
	return json.Marshal(rexControlHelloMsg{
		Type:           "hello",
		APIRevision:    rexAPIMaxRevision,
		APIMinRevision: rexAPIMinRevision,
		Client: rexControlClientInfo{
			Kind:     rexClientKind,
			Name:     rexClientName,
			Version:  version,
			Platform: runtime.GOOS,
		},
	})
}

// rexParseControlWelcome validates the rex.control.v1 server WELCOME JSON frame,
// checks that the negotiated api_revision is within [0, 37], and extracts the
// server-assigned client_id.
func rexParseControlWelcome(data []byte) (rexControlWelcome, error) {
	var msg rexControlWelcomeMsg
	if err := json.Unmarshal(data, &msg); err != nil {
		return rexControlWelcome{}, fmt.Errorf("rex: decode control welcome: %w", err)
	}
	if msg.Type != "welcome" {
		return rexControlWelcome{}, fmt.Errorf("rex: control handshake rejected (type=%q)", msg.Type)
	}
	if msg.APIRevision == nil {
		return rexControlWelcome{}, errors.New("rex: control welcome missing api_revision")
	}
	rev := *msg.APIRevision
	if rev < rexAPIMinRevision || rev > rexAPIMaxRevision {
		return rexControlWelcome{}, fmt.Errorf("rex: unsupported negotiated api_revision %d (want %d..=%d)", rev, rexAPIMinRevision, rexAPIMaxRevision)
	}
	cid := msg.ClientID
	if msg.Client != nil && msg.Client.ID != "" {
		cid = msg.Client.ID
	}
	return rexControlWelcome{APIRevision: rev, ClientID: cid}, nil
}

// rexControlEvent is one server event frame delivered on /api/control.
type rexControlEvent struct {
	Seq     uint64
	Payload json.RawMessage
}

type rexRPCResult struct {
	payload  json.RawMessage
	errBytes json.RawMessage
	connErr  error
}

// rexControl is a concurrent RPC + event client on /api/control. A dedicated
// background reader goroutine consumes all incoming frames (responses, events,
// and WebSocket pings) continuously after HELLO/WELCOME.
type rexControl struct {
	conn        *websocket.Conn
	apiRevision int
	clientID    string
	onEvent     func(rexControlEvent)

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	writeMu sync.Mutex

	mu       sync.Mutex
	nextID   uint64
	pending  map[string]chan rexRPCResult
	closed   bool
	closeErr error

	closeOnce sync.Once
}

// rexConnectControl dials /api/control on sockPath and completes HELLO/WELCOME.
func rexConnectControl(ctx context.Context, sockPath string) (*rexControl, error) {
	return rexConnectControlWithEvents(ctx, sockPath, nil)
}

// rexConnectControlWithEvents dials /api/control on sockPath, completes
// HELLO/WELCOME, and routes incoming event frames to onEvent (if non-nil).
// onEvent is invoked from the control reader goroutine and must not block or
// perform RPCs directly.
func rexConnectControlWithEvents(ctx context.Context, sockPath string, onEvent func(rexControlEvent)) (*rexControl, error) {
	dialCtx, cancel := context.WithTimeout(ctx, rexRPCTimeout)
	defer cancel()
	conn, err := rexDialWS(dialCtx, sockPath, rexControlRoute, rexControlSubprotocol)
	if err != nil {
		return nil, err
	}
	ctrl, err := rexControlHandshakeWithEvents(dialCtx, conn, onEvent)
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	return ctrl, nil
}

// rexControlHandshake performs the rex.control.v1 HELLO/WELCOME exchange on an
// established WebSocket connection and starts the background reader goroutine.
func rexControlHandshake(ctx context.Context, conn *websocket.Conn) (*rexControl, error) {
	return rexControlHandshakeWithEvents(ctx, conn, nil)
}

// rexControlHandshakeWithEvents performs HELLO/WELCOME, sets the 4 MiB control
// read limit, and starts the background reader goroutine with onEvent.
func rexControlHandshakeWithEvents(ctx context.Context, conn *websocket.Conn, onEvent func(rexControlEvent)) (*rexControl, error) {
	conn.SetReadLimit(rexControlReadLimit)
	hello, err := rexEncodeControlHello(rexClientVersion)
	if err != nil {
		return nil, err
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		return nil, fmt.Errorf("rex: send control hello: %w", err)
	}
	typ, data, err := conn.Read(ctx)
	if err != nil {
		return nil, fmt.Errorf("rex: read control welcome: %w", err)
	}
	if typ != websocket.MessageText {
		return nil, fmt.Errorf("rex: unexpected control welcome frame type %v", typ)
	}
	welcome, err := rexParseControlWelcome(data)
	if err != nil {
		return nil, err
	}
	readCtx, cancel := context.WithCancel(context.Background())
	c := &rexControl{
		conn:        conn,
		apiRevision: welcome.APIRevision,
		clientID:    welcome.ClientID,
		onEvent:     onEvent,
		ctx:         readCtx,
		cancel:      cancel,
		done:        make(chan struct{}),
		pending:     make(map[string]chan rexRPCResult),
	}
	go c.readLoop()
	return c, nil
}

func (c *rexControl) readLoop() {
	defer close(c.done)
	for {
		typ, data, err := c.conn.Read(c.ctx)
		if err != nil {
			c.failAllPending(err)
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var env struct {
			Type    string          `json:"type"`
			ID      string          `json:"id"`
			Seq     uint64          `json:"seq"`
			Payload json.RawMessage `json:"payload"`
			Error   json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		switch env.Type {
		case "event":
			if c.onEvent != nil {
				c.onEvent(rexControlEvent{Seq: env.Seq, Payload: env.Payload})
			}
		case "response":
			c.mu.Lock()
			ch, ok := c.pending[env.ID]
			if ok {
				delete(c.pending, env.ID)
			}
			c.mu.Unlock()
			if ok {
				ch <- rexRPCResult{payload: env.Payload, errBytes: env.Error}
			}
		}
	}
}

func (c *rexControl) failAllPending(err error) {
	c.mu.Lock()
	c.closed = true
	if c.closeErr == nil {
		c.closeErr = err
	}
	waiters := c.pending
	c.pending = nil
	c.mu.Unlock()
	for _, ch := range waiters {
		ch <- rexRPCResult{connErr: err}
	}
}

// Done returns a channel that is closed when the control reader goroutine exits.
func (c *rexControl) Done() <-chan struct{} {
	return c.done
}

// Call sends one JSON RPC request and awaits the response routed by request ID.
// Multiple goroutines may invoke Call concurrently on the same rexControl.
func (c *rexControl) Call(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	callCtx, cancel := context.WithTimeout(ctx, rexRPCTimeout)
	defer cancel()

	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("connection closed")
		}
		return nil, fmt.Errorf("rex: %s: %w", method, err)
	}
	c.nextID++
	id := strconv.FormatUint(c.nextID, 10)
	ch := make(chan rexRPCResult, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	reqBytes, err := json.Marshal(struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Method  string `json:"method"`
		Payload any    `json:"payload"`
	}{
		Type:    "request",
		ID:      id,
		Method:  method,
		Payload: payload,
	})
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}

	c.writeMu.Lock()
	writeErr := c.conn.Write(callCtx, websocket.MessageText, reqBytes)
	c.writeMu.Unlock()
	if writeErr != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("rex: send %s: %w", method, writeErr)
	}

	select {
	case res := <-ch:
		if res.connErr != nil {
			return nil, fmt.Errorf("rex: %s: %w", method, res.connErr)
		}
		if len(res.errBytes) > 0 && string(bytes.TrimSpace(res.errBytes)) != "null" {
			return nil, parseRexRPCError(method, res.errBytes)
		}
		return res.payload, nil
	case <-callCtx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("rex: %s: %w", method, callCtx.Err())
	}
}

func (c *rexControl) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		closeErr = c.conn.Close(websocket.StatusNormalClosure, "")
		c.cancel()
		select {
		case <-c.done:
		case <-time.After(500 * time.Millisecond):
			_ = c.conn.CloseNow()
			<-c.done
		}
	})
	return closeErr
}

// rexEncodeDataHello builds the 17-byte binary HELLO frame for /api/data:
// [0x01] followed by the raw 16-byte ticket decoded from base64url-no-pad.
func rexEncodeDataHello(ticket string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		return nil, fmt.Errorf("rex: decode data ticket: %w", err)
	}
	if len(raw) != 16 {
		return nil, fmt.Errorf("rex: invalid data ticket length %d (want 16)", len(raw))
	}
	frame := make([]byte, 17)
	frame[0] = 0x01
	copy(frame[1:], raw)
	return frame, nil
}

// rexEncodeDataResume builds the 25-byte binary RESUME frame for /api/data:
// [0x02][16-byte resume token][8-byte little-endian bytesReceived].
func rexEncodeDataResume(token [16]byte, bytesReceived uint64) []byte {
	frame := make([]byte, 25)
	frame[0] = 0x02
	copy(frame[1:17], token[:])
	binary.LittleEndian.PutUint64(frame[17:25], bytesReceived)
	return frame
}

// rexParseDataWelcomeToken validates a binary WELCOME (or 0x82 REJECT) frame
// from /api/data and returns the 16-byte resume token at bytes[1:17] and the
// nonzero little-endian channel nonce at bytes[24:32].
func rexParseDataWelcomeToken(frame []byte) (token [16]byte, nonce uint64, err error) {
	if len(frame) >= 1 && frame[0] == 0x82 {
		var reason byte
		if len(frame) >= 2 {
			reason = frame[1]
		}
		return token, 0, &rexHandshakeRejectedError{Reason: reason}
	}
	if len(frame) != 32 || frame[0] != 0x81 {
		return token, 0, fmt.Errorf("rex: invalid data WELCOME (len=%d)", len(frame))
	}
	copy(token[:], frame[1:17])
	nonce = binary.LittleEndian.Uint64(frame[24:32])
	if nonce == 0 {
		return token, 0, errors.New("rex: invalid zero channel nonce")
	}
	return token, nonce, nil
}

// rexParseDataWelcome validates a binary WELCOME (or 0x82 REJECT) frame from
// /api/data and returns the nonzero little-endian channel nonce at bytes[24:32].
func rexParseDataWelcome(frame []byte) (uint64, error) {
	_, nonce, err := rexParseDataWelcomeToken(frame)
	return nonce, err
}

// rexDataHandshakeFull performs the binary HELLO/WELCOME handshake on /api/data.
func rexDataHandshakeFull(ctx context.Context, conn *websocket.Conn, ticket string) ([16]byte, uint64, error) {
	hello, err := rexEncodeDataHello(ticket)
	if err != nil {
		return [16]byte{}, 0, err
	}
	hsCtx, cancel := context.WithTimeout(ctx, rexDataTimeout)
	defer cancel()
	if err := conn.Write(hsCtx, websocket.MessageBinary, hello); err != nil {
		return [16]byte{}, 0, fmt.Errorf("rex: send data hello: %w", err)
	}
	typ, frame, err := conn.Read(hsCtx)
	if err != nil {
		return [16]byte{}, 0, fmt.Errorf("rex: read data welcome: %w", err)
	}
	if typ != websocket.MessageBinary {
		return [16]byte{}, 0, fmt.Errorf("rex: unexpected data welcome frame type %v", typ)
	}
	return rexParseDataWelcomeToken(frame)
}

type rexSnapshotPhase int

const (
	rexSnapEnvelope rexSnapshotPhase = iota
	rexSnapRecordHeader
	rexSnapRecordBody
	rexSnapDone
)

// rexSnapshotSkipper consumes the GHOSTSNP snapshot envelope at the start of a
// rex.data.terminal.v1 stream, skipping opaque records until FINISH (tag == 6)
// and retaining any trailing live VT bytes across message boundaries.
//
// Initial screen state is reconstructed separately via rexStream.Replay using
// rex's com.superlogical.terminal.format (format="vt") RPC; Replay returns
// rexAttachNotice as a fallback if formatting fails.
type rexSnapshotSkipper struct {
	buf       []byte
	phase     rexSnapshotPhase
	offset    int
	bodyEnd   int
	isFinish  bool
	totalRead int
}

// Done reports whether the FINISH record has been consumed.
func (s *rexSnapshotSkipper) Done() bool {
	return s.phase == rexSnapDone
}

// Push feeds incoming binary bytes from /api/data. While still inside the
// snapshot it returns (nil, false, nil). On completing the FINISH record it
// returns (trailing, true, nil), where trailing holds any live VT bytes that
// arrived in the same message after FINISH.
func (s *rexSnapshotSkipper) Push(incoming []byte) (trailing []byte, done bool, err error) {
	if s.phase == rexSnapDone {
		return incoming, true, nil
	}
	if len(incoming) > rexSnapshotMaxBytes-s.totalRead {
		return nil, false, errors.New("rex: snapshot exceeds 256 MiB")
	}
	s.totalRead += len(incoming)
	s.buf = append(s.buf, incoming...)

	for {
		switch s.phase {
		case rexSnapEnvelope:
			if len(s.buf) < 10 {
				return nil, false, nil
			}
			if string(s.buf[:8]) != rexSnapshotMagic || binary.LittleEndian.Uint16(s.buf[8:10]) != rexSnapshotVersion {
				return nil, false, errors.New("rex: unsupported GHOSTSNP snapshot envelope")
			}
			s.offset = 10
			s.phase = rexSnapRecordHeader
		case rexSnapRecordHeader:
			if len(s.buf) < s.offset+10 {
				return nil, false, nil
			}
			hdr := s.buf[s.offset : s.offset+10]
			tag := binary.LittleEndian.Uint16(hdr[0:2])
			payloadLen := binary.LittleEndian.Uint32(hdr[2:6])
			end := s.offset + 10 + int(payloadLen)
			if end < s.offset+10 || end > rexSnapshotMaxBytes {
				return nil, false, errors.New("rex: snapshot record exceeds limit")
			}
			s.bodyEnd = end
			s.isFinish = tag == rexSnapshotFinishTag
			s.phase = rexSnapRecordBody
		case rexSnapRecordBody:
			if len(s.buf) < s.bodyEnd {
				return nil, false, nil
			}
			if !s.isFinish {
				s.offset = s.bodyEnd
				s.phase = rexSnapRecordHeader
				continue
			}
			var rest []byte
			if s.bodyEnd < len(s.buf) {
				rest = make([]byte, len(s.buf)-s.bodyEnd)
				copy(rest, s.buf[s.bodyEnd:])
			}
			s.buf = nil
			s.phase = rexSnapDone
			return rest, true, nil
		}
	}
}

// rexAPCStripper removes Rex APC metadata records (`ESC _` ... `ESC \`) whose
// payload starts with this channel's nonce, invoking onAPC with the metadata
// JSON payload while passing all other VT bytes and unrelated APC sequences
// through unchanged across arbitrary chunk splits.
type rexAPCStripper struct {
	prefixes [][]byte
	onAPC    func(payload []byte)

	state int // 0 = normal, 1 = saw ESC in normal, 2 = in APC, 3 = saw ESC in APC
	buf   []byte
}

func newRexAPCStripper(nonce uint64) *rexAPCStripper {
	return newRexAPCStripperWithCallback(nonce, nil)
}

func newRexAPCStripperWithCallback(nonce uint64, onAPC func(payload []byte)) *rexAPCStripper {
	// Rex wraps terminal stream metadata (resize/theme/exit) in APC records of
	// the form `ESC _ rex1;<decimal_nonce>;<json> ESC \`. Also accept bare
	// decimal/hex nonce prefixes so any future minor framing variant is stripped.
	dec := strconv.FormatUint(nonce, 10)
	hexLower := fmt.Sprintf("%016x", nonce)
	prefixes := [][]byte{
		[]byte("rex1;" + dec),
		[]byte("rex:" + dec),
		[]byte(dec),
		[]byte(hexLower),
	}
	return &rexAPCStripper{prefixes: prefixes, onAPC: onAPC}
}

func (a *rexAPCStripper) matchNoncePayload(body []byte) ([]byte, bool) {
	for _, p := range a.prefixes {
		if bytes.HasPrefix(body, p) {
			// Require either exact match or a delimiter after the nonce.
			if len(body) == len(p) {
				return nil, true
			}
			switch body[len(p)] {
			case ':', ';', ' ', ',', '=', '\t', '|', '/':
				return body[len(p)+1:], true
			}
		}
	}
	return nil, false
}

// Feed processes incoming live VT bytes and returns the bytes to forward to the
// client terminal.
func (a *rexAPCStripper) Feed(in []byte) []byte {
	if len(in) == 0 {
		return nil
	}
	out := make([]byte, 0, len(in))
	for _, b := range in {
		switch a.state {
		case 0: // normal
			if b == 0x1b {
				a.state = 1
			} else {
				out = append(out, b)
			}
		case 1: // saw ESC in normal
			if b == '_' {
				a.buf = a.buf[:0]
				a.state = 2
			} else if b == 0x1b {
				out = append(out, 0x1b)
				// stay in state 1
			} else {
				out = append(out, 0x1b, b)
				a.state = 0
			}
		case 2: // inside APC body
			if b == 0x1b {
				a.state = 3
			} else {
				a.buf = append(a.buf, b)
				if len(a.buf) > rexAPCMaxBytes {
					// Exceeded metadata limit: pass through and return to normal.
					out = append(out, 0x1b, '_')
					out = append(out, a.buf...)
					a.buf = a.buf[:0]
					a.state = 0
				}
			}
		case 3: // saw ESC inside APC body
			if b == '\\' {
				// Complete APC: strip if it carries our channel nonce, else forward.
				if payload, matched := a.matchNoncePayload(a.buf); matched {
					if a.onAPC != nil && len(payload) > 0 {
						cp := append([]byte(nil), payload...)
						a.onAPC(cp)
					}
				} else {
					out = append(out, 0x1b, '_')
					out = append(out, a.buf...)
					out = append(out, 0x1b, '\\')
				}
				a.buf = a.buf[:0]
				a.state = 0
			} else if b == 0x1b {
				a.buf = append(a.buf, 0x1b)
				// stay in state 3
			} else {
				a.buf = append(a.buf, 0x1b, b)
				a.state = 2
			}
		}
	}
	return out
}

// rexStream is a live bidirectional terminal stream to one rex block over
// /api/control + /api/data. It implements ProtoStream, protoUnit,
// protoReplayer, protoPixelResizer, and protoFocuser.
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
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		return
	}
	if msg.Type == "resize" {
		if s.clientID != "" {
			s.setOwning(msg.Owner != "" && msg.Owner == s.clientID)
		}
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

// Replay implements protoReplayer by waiting for GHOSTSNP FINISH + initial
// nonce-tagged resize APC on /api/data (bounded timeout), querying
// com.superlogical.terminal.format (format="vt"), and discarding any live bytes
// buffered before format finished so live output during attach/switch is never
// duplicated. When replay is unavailable or fails (without cancellation), it
// degrades to returning rexAttachNotice.
func (s *rexStream) Replay(ctx context.Context) ([]byte, error) {
	if s.ctrl == nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return []byte(rexAttachNotice), nil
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
		return []byte(rexAttachNotice), nil
	}

	// Discard any live bytes buffered before format finished; bytes arriving
	// after this point will flow cleanly to Read.
	s.bufMu.Lock()
	s.liveBuf = s.liveBuf[:0]
	s.bufMu.Unlock()
	return out, nil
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

func isBareFocusOut(p []byte) bool {
	return bytes.Equal(p, []byte("\x1b[O"))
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

// Write forwards raw terminal input bytes through com.superlogical.terminal.write.
// On real user input (non-empty and not a bare focus-out report \x1b[O]) while
// not owning the block, it dynamically claims ownership (mode="take") first.
// Incomplete trailing UTF-8 sequences are held until the next Write, and large
// inputs are split into JSON-safe chunks without breaking multi-byte runes.
func (s *rexStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.clientID != "" && !isBareFocusOut(p) && !s.isOwning() {
		_ = s.takeOwnership(s.ctx)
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
