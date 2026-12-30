package muxer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

const (
	rexControlRoute       = "/api/control"
	rexControlSubprotocol = "rex.control.v1"

	rexAPIMinRevision = 0
	rexAPIMaxRevision = 37

	rexControlReadLimit = 4 * 1024 * 1024
	rexRPCTimeout       = 10 * time.Second
	rexClientKind       = "other"
	rexClientName       = "tunn.sh"
	rexClientVersion    = "0.1"
)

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
	rexStartMu  sync.Mutex
	rexStartGen atomic.Uint64

	// rexGOOS is runtime.GOOS, overridden in tests so macOS socket discovery
	// is exercised deterministically on every platform.
	rexGOOS = runtime.GOOS

	// rexRunUserDir returns the Linux fallback runtime directory
	// (/run/user/<uid>) checked by rexSocketPath. Overridden in tests so
	// cold-start tests never probe a host's live rex server.
	rexRunUserDir = func() string {
		return fmt.Sprintf("/run/user/%d", os.Getuid())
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
type rexResolvedSocket struct {
	path     string
	explicit bool
	linfo    os.FileInfo
	gen      uint64
}

func rexSocketCandidates() []string {
	var candidates []string
	addCandidate := func(p string) {
		p = filepath.Clean(p)
		if !slices.Contains(candidates, p) {
			candidates = append(candidates, p)
		}
	}
	if xdg := envLookup("XDG_RUNTIME_DIR"); xdg != "" {
		addCandidate(filepath.Join(xdg, "rex", "server.sock"))
	}
	if runUser := rexRunUserDir(); runUser != "" {
		addCandidate(filepath.Join(runUser, "rex", "server.sock"))
	}
	if state := envLookup("XDG_STATE_HOME"); state != "" {
		addCandidate(filepath.Join(state, "rex", "server.sock"))
	} else if home := envLookup("HOME"); home != "" {
		addCandidate(filepath.Join(home, ".local", "state", "rex", "server.sock"))
	}
	if rexGOOS == "darwin" {
		if home := envLookup("HOME"); home != "" {
			addCandidate(filepath.Join(home, "Library", "Application Support", "rex", "server.sock"))
		}
	}
	return candidates
}

func rexResolveAutoSocket(skip map[string]struct{}) (rexResolvedSocket, error) {
	gen := rexStartGen.Load()
	for _, p := range rexSocketCandidates() {
		if _, ignored := skip[p]; ignored {
			continue
		}
		linfo, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if linfo.Mode()&os.ModeSocket == 0 {
			if linfo.Mode()&os.ModeSymlink == 0 {
				continue
			}
			info, serr := os.Stat(p)
			if serr != nil || info.Mode()&os.ModeSocket == 0 {
				continue
			}
		}
		return rexResolvedSocket{
			path:  p,
			linfo: linfo,
			gen:   gen,
		}, nil
	}
	return rexResolvedSocket{}, errors.New("rex: no local server socket found")
}

func rexResolveSocket(skip map[string]struct{}) (rexResolvedSocket, error) {
	if raw := envLookup("REX_SERVER"); raw != "" {
		p, err := parseRexSocketEnv(raw)
		if err != nil {
			return rexResolvedSocket{}, err
		}
		return rexResolvedSocket{path: p, explicit: true}, nil
	}
	return rexResolveAutoSocket(skip)
}

func rexSocketPath() (string, error) {
	res, err := rexResolveSocket(nil)
	if err != nil {
		return "", err
	}
	return res.path, nil
}

// rexEnsureSocket returns the local rex Unix socket path, starting the local
// server once via `rex server start` when no socket exists yet and REX_SERVER
// is unset. Node service restarts use KillMode=process (systemd) /
// AbandonProcessGroup (launchd), so rex — whether cold-started by tunn or
// restarted manually over SSH — survives node restarts.
func rexEnsureSocket(ctx context.Context) (string, error) {
	res, _, err := rexEnsureSocketResolved(ctx)
	if err != nil {
		return "", err
	}
	return res.path, nil
}

func rexEnsureSocketResolved(ctx context.Context) (rexResolvedSocket, bool, error) {
	if res, err := rexResolveSocket(nil); err == nil {
		return res, false, nil
	} else if envLookup("REX_SERVER") != "" {
		return rexResolvedSocket{}, false, err
	}
	rexStartMu.Lock()
	defer rexStartMu.Unlock()
	if res, err := rexResolveSocket(nil); err == nil {
		return res, false, nil
	} else if envLookup("REX_SERVER") != "" {
		return rexResolvedSocket{}, false, err
	}
	if err := runMuxer(ctx, "rex", "server", "start"); err != nil {
		return rexResolvedSocket{}, true, err
	}
	rexStartGen.Add(1)
	res, err := rexResolveSocket(nil)
	return res, true, err
}

// isRexStaleSocketErr reports whether a dial to an auto-discovered rex Unix
// socket failed in a way that means the socket we resolved is gone: either a
// dead socket left behind (ECONNREFUSED) or a socket another goroutine/process
// already cleaned up or replaced (ENOENT). Both are recoverable by re-resolving
// the candidates under rexStartMu and, when allowed, starting the server once.
func isRexStaleSocketErr(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)
}

// rexRecoverStaleSocket handles ECONNREFUSED on an auto-discovered Unix socket
// path. Under rexStartMu it verifies stale.path is still the same Unix socket
// inode (never unlinking regular files, symlinks, or a socket replaced by
// another goroutine or process), removes the stale socket, and re-checks
// candidate paths. When no candidate remains and allowStart && !alreadyStarted,
// it runs `rex server start` once and re-resolves the socket path.
func rexRecoverStaleSocket(
	ctx context.Context,
	stale rexResolvedSocket,
	skip map[string]struct{},
	allowStart bool,
	alreadyStarted bool,
) (next rexResolvedSocket, startedNow bool, ok bool, err error) {
	if stale.explicit || envLookup("REX_SERVER") != "" {
		return rexResolvedSocket{}, false, false, nil
	}

	rexStartMu.Lock()
	defer rexStartMu.Unlock()

	if envLookup("REX_SERVER") != "" {
		return rexResolvedSocket{}, false, false, nil
	}

	if stale.gen == rexStartGen.Load() {
		if curInfo, lerr := os.Lstat(stale.path); lerr == nil {
			if curInfo.Mode()&os.ModeSocket != 0 && stale.linfo != nil && os.SameFile(stale.linfo, curInfo) {
				if rerr := os.Remove(stale.path); rerr == nil || errors.Is(rerr, os.ErrNotExist) {
					rexStartGen.Add(1)
				} else {
					skip[stale.path] = struct{}{}
				}
			} else if curInfo.Mode()&os.ModeSocket == 0 {
				// Never unlink a regular file or symlink; skip this candidate for
				// the remainder of this operation.
				skip[stale.path] = struct{}{}
			}
		}
	}

	if res, rerr := rexResolveAutoSocket(skip); rerr == nil {
		return res, false, true, nil
	}

	if !allowStart || alreadyStarted {
		return rexResolvedSocket{}, false, false, nil
	}

	if serr := runMuxer(ctx, "rex", "server", "start"); serr != nil {
		return rexResolvedSocket{}, true, false, serr
	}
	rexStartGen.Add(1)
	res, rerr := rexResolveAutoSocket(skip)
	if rerr != nil {
		return rexResolvedSocket{}, true, false, rerr
	}
	return res, true, true, nil
}

// rexWithSocket resolves the local rex socket (starting rex when allowStart is
// true and no socket exists) and invokes fn. When REX_SERVER is unset and fn
// fails with ECONNREFUSED on a stale auto-discovered Unix socket, it cleans up
// the stale socket, falls through to any remaining live candidate, and (when
// allowStart is true) runs `rex server start` at most once before retrying fn.
// Live sockets are never dial-probed ahead of fn.
func rexWithSocket(ctx context.Context, allowStart bool, fn func(sockPath string) error) error {
	var (
		res     rexResolvedSocket
		started bool
		err     error
	)
	if allowStart {
		res, started, err = rexEnsureSocketResolved(ctx)
	} else {
		res, err = rexResolveSocket(nil)
	}
	if err != nil {
		return err
	}

	var skip map[string]struct{}
	maxRecoveries := len(rexSocketCandidates()) + 2
	for attempt := 0; ; attempt++ {
		err = fn(res.path)
		if err == nil || started || res.explicit || !isRexStaleSocketErr(err) || attempt >= maxRecoveries {
			return err
		}
		if skip == nil {
			skip = map[string]struct{}{}
		}
		prevPath := res.path
		next, startedNow, ok, recErr := rexRecoverStaleSocket(ctx, res, skip, allowStart, started)
		if recErr != nil {
			return recErr
		}
		if !ok {
			return err
		}
		if prevPath != next.path {
			closeRexHub(prevPath)
		}
		res = next
		if startedNow {
			started = true
		}
	}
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

	pending rpcPending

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
		pending:     newRPCPending(0),
	}
	go c.readLoop()
	return c, nil
}

func (c *rexControl) readLoop() {
	defer func() {
		c.cancel()
		close(c.done)
	}()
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
			c.pending.resolve(env.ID, rpcResult{payload: env.Payload, errBytes: env.Error})
		}
	}
}

func (c *rexControl) failAllPending(err error) {
	c.pending.failAll(err)
}

// Done returns a channel that is closed when the control reader goroutine exits.
func (c *rexControl) Done() <-chan struct{} {
	return c.done
}

// context returns the control connection's lifecycle context, cancelled as soon
// as Close is called or the reader loop exits.
func (c *rexControl) context() context.Context {
	if c == nil || c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

// Call sends one JSON RPC request and awaits the response routed by request ID.
// Multiple goroutines may invoke Call concurrently on the same rexControl.
func (c *rexControl) Call(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	callCtx, cancel := context.WithTimeout(ctx, rexRPCTimeout)
	defer cancel()

	_, id, ch, err := c.pending.alloc()
	if err != nil {
		return nil, fmt.Errorf("rex: %s: %w", method, err)
	}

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
		c.pending.remove(id)
		return nil, err
	}

	c.writeMu.Lock()
	writeErr := c.conn.Write(callCtx, websocket.MessageText, reqBytes)
	c.writeMu.Unlock()
	if writeErr != nil {
		c.pending.remove(id)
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
		c.pending.remove(id)
		return nil, fmt.Errorf("rex: %s: %w", method, callCtx.Err())
	}
}

// resolveTarget calls target.resolve for a single (kind, query), optionally
// scoped to scopeSession. It returns resolved=true only when the response
// decodes cleanly with a single "resolved" result.
func (c *rexControl) resolveTarget(ctx context.Context, kind, query, scopeSession string) (sessionID, blockID string, resolved bool, err error) {
	payload := map[string]any{
		"kinds":   []string{kind},
		"queries": []string{query},
	}
	if scopeSession != "" {
		payload["scope"] = map[string]any{"session": scopeSession}
	}
	raw, err := c.Call(ctx, "target.resolve", payload)
	if err != nil {
		return "", "", false, err
	}
	var resp struct {
		Results []struct {
			Status string `json:"status"`
			Target struct {
				SessionID string `json:"session_id"`
				BlockID   string `json:"block_id"`
			} `json:"target"`
		} `json:"results"`
	}
	if json.Unmarshal(raw, &resp) != nil || len(resp.Results) != 1 || resp.Results[0].Status != "resolved" {
		return "", "", false, nil
	}
	return resp.Results[0].Target.SessionID, resp.Results[0].Target.BlockID, true, nil
}

func (c *rexControl) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		c.pending.markClosed()
		c.cancel()
		closeErr = c.conn.Close(websocket.StatusNormalClosure, "")
		select {
		case <-c.done:
		case <-time.After(500 * time.Millisecond):
			_ = c.conn.CloseNow()
			<-c.done
		}
	})
	return closeErr
}
