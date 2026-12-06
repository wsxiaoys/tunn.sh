package node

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
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

const (
	rexControlRoute       = "/api/control"
	rexControlSubprotocol = "rex.control.v1"
	rexDataRoute          = "/api/data"
	rexDataSubprotocol    = "rex.data.terminal.v1"

	rexAPIMinRevision = 10
	rexAPIMaxRevision = 11

	rexSnapshotMagic     = "GHOSTSNP"
	rexSnapshotVersion   = 1
	rexSnapshotFinishTag = 6
	rexSnapshotMaxBytes  = 256 * 1024 * 1024

	rexAPCMaxBytes      = 1024 * 1024
	rexDataReadLimit    = 64 * 1024 * 1024
	rexReplayChunkBytes = 256 * 1024 // JSON-encoded chunk cap per format/blob_read RPC (server cap 960 KiB)
	rexReplayMaxBytes   = 512 * 1024 // cap total raw VT bytes replayed per attach/switch
	rexReplayMaxChunks  = 64
	rexRPCTimeout       = 10 * time.Second
	rexDataTimeout      = 8 * time.Second
	rexDetachTimeout    = 2 * time.Second
	rexClientName       = "tunn.sh"
	rexClientVersion    = "0.1"

	// rexAttachNotice is emitted as a fallback (via rexStream.AttachNotice /
	// protoNoticer) when VT screen replay via com.superlogical.terminal.format
	// is unavailable or fails.
	rexAttachNotice = "\x1b[2m[tunn.sh] rex attach: this block's existing screen contents are not replayed; run `rex capture` for its screen and scrollback.\x1b[0m\r\n"
)

// rexHandshakeRejectedError reports a 0x82 rejection frame on /api/data.
type rexHandshakeRejectedError struct {
	Reason byte
}

func (e *rexHandshakeRejectedError) Error() string {
	return fmt.Sprintf("rex: data handshake rejected (reason 0x%02x)", e.Reason)
}

// rexSocketPath resolves the local rex server Unix socket.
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
	candidates = append(candidates, fmt.Sprintf("/run/user/%d/rex/server.sock", os.Getuid()))
	if state := envLookup("XDG_STATE_HOME"); state != "" {
		candidates = append(candidates, filepath.Join(state, "rex", "server.sock"))
	} else if home := envLookup("HOME"); home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "state", "rex", "server.sock"))
	}

	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && info.Mode()&os.ModeSocket != 0 {
			return p, nil
		}
	}
	return "", errors.New("rex: no local server socket found")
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
}

// rexEncodeControlHello encodes the rex.control.v1 client HELLO JSON frame.
func rexEncodeControlHello(version string) ([]byte, error) {
	if version == "" {
		version = rexClientVersion
	}
	return json.Marshal(rexControlHelloMsg{
		Type:           "hello",
		APIRevision:    rexAPIMaxRevision,
		APIMinRevision: rexAPIMinRevision,
		Client: rexControlClientInfo{
			Kind:     "cli",
			Name:     rexClientName,
			Version:  version,
			Platform: runtime.GOOS,
		},
	})
}

// rexParseControlWelcome validates the rex.control.v1 server WELCOME JSON frame
// and checks that the negotiated api_revision is within [10, 11].
func rexParseControlWelcome(data []byte) (int, error) {
	var msg rexControlWelcomeMsg
	if err := json.Unmarshal(data, &msg); err != nil {
		return 0, fmt.Errorf("rex: decode control welcome: %w", err)
	}
	if msg.Type != "welcome" {
		return 0, fmt.Errorf("rex: control handshake rejected (type=%q)", msg.Type)
	}
	if msg.APIRevision == nil {
		return 0, errors.New("rex: control welcome missing api_revision")
	}
	rev := *msg.APIRevision
	if rev < rexAPIMinRevision || rev > rexAPIMaxRevision {
		return 0, fmt.Errorf("rex: unsupported negotiated api_revision %d (want %d..=%d)", rev, rexAPIMinRevision, rexAPIMaxRevision)
	}
	return rev, nil
}

// rexControl is a single-outstanding-RPC client on /api/control.
type rexControl struct {
	conn        *websocket.Conn
	apiRevision int

	mu     sync.Mutex
	nextID uint64
}

// rexConnectControl dials /api/control on sockPath and completes HELLO/WELCOME.
func rexConnectControl(ctx context.Context, sockPath string) (*rexControl, error) {
	dialCtx, cancel := context.WithTimeout(ctx, rexRPCTimeout)
	defer cancel()
	conn, err := rexDialWS(dialCtx, sockPath, rexControlRoute, rexControlSubprotocol)
	if err != nil {
		return nil, err
	}
	ctrl, err := rexControlHandshake(dialCtx, conn)
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	return ctrl, nil
}

// rexControlHandshake performs the rex.control.v1 HELLO/WELCOME exchange on an
// established WebSocket connection.
func rexControlHandshake(ctx context.Context, conn *websocket.Conn) (*rexControl, error) {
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
	rev, err := rexParseControlWelcome(data)
	if err != nil {
		return nil, err
	}
	return &rexControl{conn: conn, apiRevision: rev}, nil
}

// Call sends one JSON RPC request and reads until the matching response
// arrives, skipping any interleaved "event" frames.
func (c *rexControl) Call(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, rexRPCTimeout)
	defer cancel()

	c.nextID++
	id := strconv.FormatUint(c.nextID, 10)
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
		return nil, err
	}
	if err := c.conn.Write(callCtx, websocket.MessageText, reqBytes); err != nil {
		return nil, fmt.Errorf("rex: send %s: %w", method, err)
	}
	for {
		typ, data, err := c.conn.Read(callCtx)
		if err != nil {
			return nil, fmt.Errorf("rex: %s: %w", method, err)
		}
		if typ != websocket.MessageText {
			return nil, fmt.Errorf("rex: %s: unexpected non-text control message", method)
		}
		var env struct {
			Type    string          `json:"type"`
			ID      string          `json:"id"`
			Payload json.RawMessage `json:"payload"`
			Error   json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(data, &env); err != nil {
			return nil, fmt.Errorf("rex: %s: decode response: %w", method, err)
		}
		if env.Type == "event" {
			continue
		}
		if env.Type == "response" && env.ID == id {
			if len(env.Error) > 0 && string(bytes.TrimSpace(env.Error)) != "null" {
				return nil, fmt.Errorf("rex: %s: %s", method, string(env.Error))
			}
			return env.Payload, nil
		}
	}
}

func (c *rexControl) Close() error {
	return c.conn.Close(websocket.StatusNormalClosure, "")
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

// rexParseDataWelcome validates a binary WELCOME (or 0x82 REJECT) frame from
// /api/data and returns the nonzero little-endian channel nonce at bytes[24:32].
func rexParseDataWelcome(frame []byte) (uint64, error) {
	if len(frame) >= 1 && frame[0] == 0x82 {
		var reason byte
		if len(frame) >= 2 {
			reason = frame[1]
		}
		return 0, &rexHandshakeRejectedError{Reason: reason}
	}
	if len(frame) != 32 || frame[0] != 0x81 {
		return 0, fmt.Errorf("rex: invalid data WELCOME (len=%d)", len(frame))
	}
	nonce := binary.LittleEndian.Uint64(frame[24:32])
	if nonce == 0 {
		return 0, errors.New("rex: invalid zero channel nonce")
	}
	return nonce, nil
}

// rexDataHandshake performs the binary HELLO/WELCOME handshake on /api/data.
func rexDataHandshake(ctx context.Context, conn *websocket.Conn, ticket string) (uint64, error) {
	hello, err := rexEncodeDataHello(ticket)
	if err != nil {
		return 0, err
	}
	hsCtx, cancel := context.WithTimeout(ctx, rexDataTimeout)
	defer cancel()
	if err := conn.Write(hsCtx, websocket.MessageBinary, hello); err != nil {
		return 0, fmt.Errorf("rex: send data hello: %w", err)
	}
	typ, frame, err := conn.Read(hsCtx)
	if err != nil {
		return 0, fmt.Errorf("rex: read data welcome: %w", err)
	}
	if typ != websocket.MessageBinary {
		return 0, fmt.Errorf("rex: unexpected data welcome frame type %v", typ)
	}
	return rexParseDataWelcome(frame)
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
// rex's com.superlogical.terminal.format (format="vt") RPC; rexStream.AttachNotice
// serves as a fallback notice only if Replay fails.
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
// payload starts with this channel's nonce, while passing all other VT bytes
// and unrelated APC sequences through unchanged across arbitrary chunk splits.
type rexAPCStripper struct {
	prefixes [][]byte

	state int // 0 = normal, 1 = saw ESC in normal, 2 = in APC, 3 = saw ESC in APC
	buf   []byte
}

func newRexAPCStripper(nonce uint64) *rexAPCStripper {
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
	return &rexAPCStripper{prefixes: prefixes}
}

func (a *rexAPCStripper) matchesNonce(body []byte) bool {
	for _, p := range a.prefixes {
		if bytes.HasPrefix(body, p) {
			// Require either exact match or a delimiter after the nonce.
			if len(body) == len(p) {
				return true
			}
			switch body[len(p)] {
			case ':', ';', ' ', ',', '=', '\t', '|', '/':
				return true
			}
		}
	}
	return false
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
				if !a.matchesNonce(a.buf) {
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
// /api/control + /api/data. It implements protoStream.
type rexStream struct {
	ctrl        *rexControl
	data        *websocket.Conn
	sessionID   string
	blockID     string
	nonce       uint64
	apiRevision int

	ctx    context.Context
	cancel context.CancelFunc

	readMu  sync.Mutex
	skipper rexSnapshotSkipper
	apc     *rexAPCStripper
	pending []byte

	writeMu sync.Mutex
	utf8Buf []byte

	closeOnce sync.Once
}

// openRexStream opens a rex control + data WebSocket stream for (sessionID,
// blockID), claims block ownership (mode=take), and returns a protoStream.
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

func openRexStreamOnControl(ctx context.Context, ctrl *rexControl, sockPath, sessionID, blockID string) (*rexStream, error) {
	attached := false
	cleanup := func() {
		if attached {
			dctx, cancel := context.WithTimeout(context.Background(), rexDetachTimeout)
			_, _ = ctrl.Call(dctx, "session.detach", map[string]any{"session_id": sessionID})
			cancel()
		}
		_ = ctrl.Close()
	}

	if _, err := ctrl.Call(ctx, "session.attach", map[string]any{
		"session_id": sessionID,
	}); err != nil {
		cleanup()
		return nil, err
	}
	attached = true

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

	nonce, err := rexDataHandshake(ctx, dataConn, ticketResp.Ticket)
	if err != nil {
		_ = dataConn.CloseNow()
		cleanup()
		return nil, err
	}

	if _, err := ctrl.Call(ctx, "session.own_block", map[string]any{
		"session_id": sessionID,
		"block_ids":  []string{blockID},
		"mode":       "take",
	}); err != nil {
		_ = dataConn.CloseNow()
		cleanup()
		return nil, err
	}

	streamCtx, cancel := context.WithCancel(context.Background())
	return &rexStream{
		ctrl:        ctrl,
		data:        dataConn,
		sessionID:   sessionID,
		blockID:     blockID,
		nonce:       nonce,
		apiRevision: ctrl.apiRevision,
		ctx:         streamCtx,
		cancel:      cancel,
		apc:         newRexAPCStripper(nonce),
	}, nil
}

// UnitID implements protoUnit, returning the concrete rex block ID this stream
// is attached to.
func (s *rexStream) UnitID() string { return s.blockID }

// AttachNotice implements protoNoticer, returning the fallback dim notice shown
// to the client terminal if Replay fails.
func (s *rexStream) AttachNotice() []byte {
	return []byte(rexAttachNotice)
}

// Replay implements protoReplayer by querying com.superlogical.terminal.format
// (format="vt") on the stream's control connection, paginating through
// com.superlogical.terminal.blob_read when needed and capping huge scrollback
// to the trailing rexReplayMaxBytes while preserving leading terminal modes.
func (s *rexStream) Replay(ctx context.Context) ([]byte, error) {
	if s.ctrl == nil {
		return nil, errors.New("rex: control connection not initialized")
	}
	callCtx, cancel := s.replayContext(ctx)
	defer cancel()
	return rexReplayBlock(callCtx, s.ctrl, s.sessionID, s.blockID, rexReplayChunkBytes, rexReplayMaxBytes)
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

// Read returns live VT output bytes from the rex terminal block, skipping the
// initial GHOSTSNP snapshot and stripping Rex channel-nonce APC records.
func (s *rexStream) Read(p []byte) (int, error) {
	s.readMu.Lock()
	defer s.readMu.Unlock()

	if len(s.pending) > 0 {
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}

	for {
		typ, msg, err := s.data.Read(s.ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || websocket.CloseStatus(err) != -1 {
				return 0, io.EOF
			}
			return 0, err
		}
		if typ != websocket.MessageBinary {
			continue
		}
		var live []byte
		if !s.skipper.Done() {
			trailing, done, err := s.skipper.Push(msg)
			if err != nil {
				return 0, err
			}
			if !done {
				continue
			}
			live = trailing
		} else {
			live = msg
		}
		filtered := s.apc.Feed(live)
		if len(filtered) == 0 {
			continue
		}
		n := copy(p, filtered)
		if n < len(filtered) {
			s.pending = append(s.pending[:0], filtered[n:]...)
		}
		return n, nil
	}
}

// Write forwards raw terminal input bytes through com.superlogical.terminal.write.
// Incomplete trailing UTF-8 sequences are held until the next Write so multi-byte
// characters split across chunks are not corrupted.
func (s *rexStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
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
	_, err := s.ctrl.Call(s.ctx, "com.superlogical.terminal.write", map[string]any{
		"session_id": s.sessionID,
		"block_id":   s.blockID,
		"args":       map[string]any{"data": sendStr},
	})
	if err != nil {
		return 0, err
	}
	return len(p), nil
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

// Resize updates the rex block's terminal dimensions via
// com.superlogical.terminal.resize.
func (s *rexStream) Resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	_, err := s.ctrl.Call(s.ctx, "com.superlogical.terminal.resize", map[string]any{
		"session_id": s.sessionID,
		"block_id":   s.blockID,
		"args": map[string]any{
			"columns": cols,
			"rows":    rows,
		},
	})
	return err
}

// Close detaches from the rex session and closes both WebSocket connections.
func (s *rexStream) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.cancel()
		dctx, cancel := context.WithTimeout(context.Background(), rexDetachTimeout)
		_, detachErr := s.ctrl.Call(dctx, "session.detach", map[string]any{
			"session_id": s.sessionID,
		})
		cancel()
		_ = s.data.Close(websocket.StatusNormalClosure, "")
		ctrlErr := s.ctrl.Close()
		if detachErr != nil {
			closeErr = detachErr
		} else {
			closeErr = ctrlErr
		}
	})
	return closeErr
}
