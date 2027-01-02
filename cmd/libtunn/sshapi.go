// Inner SSH session engine for cmd/libtunn (terminal PTY, SFTP carrier, exec,
// tunn.ctrl:0 stream, and dial-only probe).
//
// Kept out of export.go (no import "C") so every lifecycle path, host-key
// check, hardware-signer handshake, resize coalescer, exec timeout, and ctrl
// channel can be unit- and integration-tested directly under `go test -race`
// and CGO_ENABLED=0 (mirroring roomapi.go / socksapi.go / tunapi.go).
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
)

const (
	sshModeTerminal = "terminal"
	sshModeSFTP     = "sftp"
	sshModeProbe    = "probe"

	sshTerminalType = "xterm-256color"

	sshDefaultCols            = 80
	sshDefaultRows            = 24
	sshDefaultConnectTimeout  = 25 * time.Second
	sshDefaultExecTimeout     = 8 * time.Second
	sshDefaultCtrlTimeout     = 10 * time.Second
	sshDefaultUnixHTTPTimeout = 10 * time.Second
	sshDefaultPTYReqTimeout   = 8 * time.Second

	sshDefaultUnixHTTPSocket   = "daemon.sock"
	sshDefaultUnixHTTPMaxBytes = 4 << 20 // 4 MiB
	sshHardCapUnixHTTPMaxBytes = 8 << 20 // 8 MiB
	sshMaxPendingResizeOps     = 256

	sshPTYReqSelect      = "select@tunn.sh"
	sshPTYReqFocus       = "focus@tunn.sh"
	sshPTYReqBlur        = "blur@tunn.sh"
	sshPTYReqReleaseSize = "release-size@tunn.sh"

	// sshMaxWriteBuf caps the bounded non-blocking PTY stdin queue per session
	// so an unresponsive remote transport cannot grow memory without bound
	// while keeping tunn_ssh_write strictly non-blocking on the UI isolate.
	sshMaxWriteBuf = 4 << 20 // 4 MiB

	// sshCtrlMaxWriteBuf caps the bounded non-blocking write queue for one
	// tunn.ctrl:0 direct-tcpip stream.
	sshCtrlMaxWriteBuf = 1 << 20 // 1 MiB

	// sshReadChunkBytes is the per-read buffer size for PTY stdout/stderr and
	// tunn.ctrl:0 stream pumps.
	sshReadChunkBytes = 32 * 1024
)

// Canonical machine-readable error codes returned across all tunn_ssh_* JSON
// envelopes and pushed `closed` events.
const (
	sshErrInvalidRequest  = "invalid_request"
	sshErrHostKeyMismatch = "host_key_mismatch"
	sshErrAuthFailed      = "auth_failed"
	sshErrTimeout         = "timeout"
	sshErrCancelled       = "cancelled"
	sshErrSessionClosed   = "session_closed"
	sshErrTransportClosed = "transport_closed"
	sshErrChannelRejected = "channel_rejected"
	sshErrTooLarge        = "too_large"
	sshErrInternalError   = "internal_error"
)

var (
	errSSHHostKeyMismatch  = errors.New("ssh: host key mismatch")
	errSSHWriteBufferFull  = errors.New("ssh: write buffer full")
	errSSHConsumerClosed   = errors.New("ssh: consumer port closed")
	errSSHSessionClosed    = errors.New("ssh: session closed")
	errSSHInvalidRequest   = errors.New("ssh: invalid request")
	errSSHResponseTooLarge = errors.New("ssh: response too large")
)

// sshHostKeyMismatchError wraps errSSHHostKeyMismatch with presented key details.
type sshHostKeyMismatchError struct {
	msg string
}

func (e *sshHostKeyMismatchError) Error() string { return e.msg }
func (e *sshHostKeyMismatchError) Unwrap() error { return errSSHHostKeyMismatch }

// sshTransportError marks an underlying transport/dial failure so error
// classification maps it to sshErrTransportClosed unless a more specific cause
// (timeout, cancellation, host-key mismatch, auth failure) applies.
type sshTransportError struct {
	err error
}

func (e *sshTransportError) Error() string { return e.err.Error() }
func (e *sshTransportError) Unwrap() error { return e.err }

// sshDialTransport dials the underlying transport connection for one SSH or
// probe session; tests can swap it to inject in-process pipes/listeners.
var sshDialTransport = func(ctx context.Context, cfg dial.Config) (net.Conn, error) {
	return dial.Dial(ctx, cfg)
}

// sshCtrlOpenTimeout bounds direct-tcpip channel open to tunn.ctrl:0; tests
// can shorten it to exercise timeout/abandonment paths deterministically.
var sshCtrlOpenTimeout = sshDefaultCtrlTimeout

// sshRelayTransport builds the link.RelayTransport for one session; kept
// independent of dialapi.go so dialapi.go can be deleted cleanly in T-322.
var sshRelayTransport = func(c *tnet.Client, target, port string) link.RelayTransport {
	return c.RelayTransport(target, port)
}

// sshOnSftpModeReady auto-opens the initial sftp_id when a session connects in
// mode == "sftp", emitting {"event":"ready","sftp_id":sftpID}. Mutable for tests.
var sshOnSftpModeReady = openSFTPHandleForSession

type sshConnectRequest struct {
	Mode         string   `json:"mode"`
	Relay        string   `json:"relay"`
	Target       string   `json:"target"`
	Port         string   `json:"port"`
	KeySpec      string   `json:"key_spec"`
	RelayHostKey string   `json:"relay_host_key"`
	HostKeys     []string `json:"host_keys"`
	Room         string   `json:"room"`
	TimeoutMs    int      `json:"timeout_ms"`
	Cols         int      `json:"cols"`
	Rows         int      `json:"rows"`
	InitialTab   string   `json:"initial_tab"`
	KeepSize     bool     `json:"keep_size"`
}

type sshErrorReply struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

type sshExecReply struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

type sshCtrlOpenReply struct {
	CtrlID uint64 `json:"ctrl_id"`
}

type sshUnixHTTPRequest struct {
	Socket           string `json:"socket,omitempty"`
	Method           string `json:"method"`
	Path             string `json:"path"`
	BodyB64          string `json:"body_b64,omitempty"`
	ContentType      string `json:"content_type,omitempty"`
	TimeoutMs        int    `json:"timeout_ms,omitempty"`
	MaxResponseBytes int    `json:"max_response_bytes,omitempty"`
}

type sshUnixHTTPReply struct {
	Status      int    `json:"status"`
	BodyB64     string `json:"body_b64"`
	ContentType string `json:"content_type,omitempty"`
}

type sshPTYRequestPayload struct {
	Name       string `json:"name"`
	PayloadB64 string `json:"payload_b64,omitempty"`
	WantReply  bool   `json:"want_reply"`
	TimeoutMs  int    `json:"timeout_ms,omitempty"`
}

type sshPTYRequestReply struct {
	OK       bool  `json:"ok"`
	Accepted *bool `json:"accepted,omitempty"`
}

// sshDirectStreamLocal is the OpenSSH PROTOCOL §2.4 channel payload for
// direct-streamlocal@openssh.com.
type sshDirectStreamLocal struct {
	SocketPath   string
	Reserved     string
	ReservedPort uint32
}

func sshErrorJSON(code string, err error) string {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if code == "" {
		code = sshErrInternalError
	}
	return jsonString(sshErrorReply{Error: msg, Code: code})
}

// classifySSHError maps Go / x/crypto/ssh / dial / context errors to one of
// the canonical structured error codes.
func classifySSHError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errSSHHostKeyMismatch) {
		return sshErrHostKeyMismatch
	}
	if errors.Is(err, errSSHInvalidRequest) {
		return sshErrInvalidRequest
	}
	if errors.Is(err, errSSHSessionClosed) {
		return sshErrSessionClosed
	}
	if errors.Is(err, errSSHResponseTooLarge) {
		return sshErrTooLarge
	}
	if errors.Is(err, context.Canceled) {
		return sshErrCancelled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return sshErrTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return sshErrTimeout
	}
	var openChErr *ssh.OpenChannelError
	if errors.As(err, &openChErr) {
		return sshErrChannelRejected
	}
	var exitMissing *ssh.ExitMissingError
	if errors.As(err, &exitMissing) {
		return sshErrTransportClosed
	}

	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "host key mismatch") {
		return sshErrHostKeyMismatch
	}
	if errors.Is(err, errNoHardwareSignerCallback) ||
		strings.Contains(lower, "unable to authenticate") ||
		strings.Contains(lower, "no supported methods remain") ||
		strings.Contains(lower, "hwsigner:") ||
		strings.Contains(lower, "authentication failed") {
		return sshErrAuthFailed
	}
	if strings.Contains(lower, "i/o timeout") ||
		strings.Contains(lower, "deadline exceeded") ||
		strings.Contains(lower, "timed out") {
		return sshErrTimeout
	}
	var transportErr *sshTransportError
	if errors.As(err, &transportErr) {
		return sshErrTransportClosed
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return sshErrTransportClosed
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) ||
		strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "handshake failed") ||
		strings.Contains(lower, "use of closed network connection") ||
		strings.Contains(lower, "disconnect") ||
		strings.Contains(lower, "eof") {
		return sshErrTransportClosed
	}
	return sshErrInternalError
}

// parseSSHHostKeys parses and validates a non-empty list of OpenSSH
// authorized_keys host-key lines. Fails closed if the list is empty or any
// entry is empty, malformed, carries key options, or contains extra keys.
func parseSSHHostKeys(lines []string) ([]ssh.PublicKey, error) {
	if len(lines) == 0 {
		return nil, fmt.Errorf("%w: host_keys must be non-empty", errSSHInvalidRequest)
	}
	keys := make([]ssh.PublicKey, 0, len(lines))
	for i, raw := range lines {
		pub, err := parseSingleAuthorizedKey(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: host_keys[%d]: %v", errSSHInvalidRequest, i, err)
		}
		keys = append(keys, pub)
	}
	return keys, nil
}

// sshMultiHostKeyCallback builds an exact full-public-key-byte HostKeyCallback
// over expected. It fails closed whenever expected is empty or remote does not
// match any pinned key's exact type and wire-encoded public key bytes.
func sshMultiHostKeyCallback(expected []ssh.PublicKey) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, remote ssh.PublicKey) error {
		if len(expected) == 0 || remote == nil {
			return &sshHostKeyMismatchError{
				msg: "ssh: host key mismatch (no expected host keys configured)",
			}
		}
		remoteType := remote.Type()
		remoteWire := remote.Marshal()
		for _, want := range expected {
			if want != nil && remoteType == want.Type() && bytes.Equal(remoteWire, want.Marshal()) {
				return nil
			}
		}
		return &sshHostKeyMismatchError{
			msg: fmt.Sprintf("ssh: host key mismatch (got %s %s)", remoteType, ssh.FingerprintSHA256(remote)),
		}
	}
}

// sshStatusEventJSON renders a pushed transport status event with the same
// wire schema as dialStatusEventJSON.
func sshStatusEventJSON(rt link.Route, hasRoute, linkUp, hasLink bool, reconnect link.ReconnectStatus) string {
	out := map[string]any{
		"event": "status",
	}
	if hasRoute {
		out["state"] = "ready"
		out["route"] = rt.Kind
		out["rtt_ms"] = rt.RTT.Milliseconds()
		if rt.Amp {
			out["amp"] = true
		}
	} else {
		out["state"] = "pending"
	}
	if hasLink {
		if linkUp {
			out["link"] = "up"
		} else {
			out["link"] = "down"
		}
	}
	if hasLink && !linkUp && reconnect.Phase != "" {
		out["reconnect_phase"] = reconnect.Phase
		out["reconnect_attempt"] = reconnect.Attempt
		if reconnect.LastErr != "" {
			out["reconnect_error"] = reconnect.LastErr
		}
	}
	return jsonString(out)
}

func sshReadyEventJSON(mode string, initialTabAccepted bool, sftpID uint64) string {
	out := map[string]any{
		"event": "ready",
	}
	if mode == sshModeTerminal {
		out["initial_tab_accepted"] = initialTabAccepted
	}
	if mode == sshModeSFTP && sftpID > 0 {
		out["sftp_id"] = sftpID
	}
	return jsonString(out)
}

func sshStderrEventJSON(chunk []byte) string {
	return jsonString(map[string]string{
		"event":    "stderr",
		"data_b64": base64.StdEncoding.EncodeToString(chunk),
	})
}

func sshClosedEventJSON(err error) string {
	out := map[string]any{
		"event": "closed",
	}
	if err != nil {
		out["error"] = err.Error()
		out["code"] = classifySSHError(err)
	}
	return jsonString(out)
}

type sshSession struct {
	id      uint64
	mode    string
	ctx     context.Context
	cancel  context.CancelFunc
	probeCh chan struct{}
	stdin   *sshByteQueue
	// postBytes synchronously consumes the passed slice without retaining it
	// after returning (callers reuse their read buffer on the next iteration).
	postBytes  func([]byte) bool
	postString func(string) bool

	stopped        atomic.Bool
	consumerClosed atomic.Bool

	mu             sync.Mutex
	closed         bool
	client         *ssh.Client
	rawConn        net.Conn
	pty            *ssh.Session
	cleanups       map[uint64]func()
	cleanSeq       uint64
	unixHTTPClient *http.Client
	unixHTTPSocks  map[string]string

	resizeMu         sync.Mutex
	resizeCh         chan struct{}
	resizeOps        []sshResizeOp
	hasPendingResize bool
	resizeClosed     bool
}

type sshResizeOpKind int

const (
	sshResizeOpWindowChange sshResizeOpKind = iota
	sshResizeOpPTYRequest
)

type sshResizeOp struct {
	kind       sshResizeOpKind
	cols       int
	rows       int
	name       string
	payload    []byte
	postString func(string) bool
}

// registerCleanup attaches a teardown callback (e.g. for ctrl channels,
// pooled unix-HTTP transports, or SFTP handles) that runs automatically when
// the session closes. Returns ok=false if the session is already closed or stopped.
func (s *sshSession) registerCleanup(fn func()) (unregister func(), ok bool) {
	if fn == nil {
		return func() {}, true
	}
	s.mu.Lock()
	unreg, ok := s.registerCleanupLocked(fn)
	s.mu.Unlock()
	return unreg, ok
}

func (s *sshSession) registerCleanupLocked(fn func()) (unregister func(), ok bool) {
	if fn == nil {
		return func() {}, true
	}
	if s.closed || s.stopped.Load() {
		return nil, false
	}
	s.cleanSeq++
	key := s.cleanSeq
	if s.cleanups == nil {
		s.cleanups = make(map[uint64]func())
	}
	s.cleanups[key] = fn
	return func() {
		s.mu.Lock()
		delete(s.cleanups, key)
		s.mu.Unlock()
	}, true
}

func (s *sshSession) livePTY() (*ssh.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stopped.Load() {
		return nil, errSSHSessionClosed
	}
	if s.pty == nil {
		return nil, fmt.Errorf("%w: session not ready", errSSHSessionClosed)
	}
	return s.pty, nil
}

func (s *sshSession) runCleanups() {
	s.mu.Lock()
	if len(s.cleanups) == 0 {
		s.mu.Unlock()
		return
	}
	fns := make([]func(), 0, len(s.cleanups))
	for _, fn := range s.cleanups {
		fns = append(fns, fn)
	}
	s.cleanups = nil
	s.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func (s *sshSession) liveClient() (*ssh.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.stopped.Load() {
		return nil, errSSHSessionClosed
	}
	if s.client == nil {
		return nil, fmt.Errorf("%w: session not ready", errSSHSessionClosed)
	}
	return s.client, nil
}

func (s *sshSession) probe() {
	select {
	case s.probeCh <- struct{}{}:
	default:
	}
}

type sshCtrlChannel struct {
	id     uint64
	sessID uint64
	conn   net.Conn
	writeQ *sshByteQueue
	// postBytes synchronously consumes the passed slice without retaining it
	// after returning (the read loop reuses its buffer on the next read).
	postBytes  func([]byte) bool
	postString func(string) bool
	unregister func()

	stopped   atomic.Bool
	closeOnce sync.Once

	mu     sync.Mutex
	closed bool
}

func (c *sshCtrlChannel) closeConn() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		_ = c.writeQ.Close()
		_ = c.conn.Close()
	})
}

func (c *sshCtrlChannel) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

var (
	sshMu       sync.Mutex
	sshSeq      uint64
	sshSessions = map[uint64]*sshSession{}

	sshCtrlSeq uint64
	sshCtrls   = map[uint64]*sshCtrlChannel{}
)

// lookupLiveSSHSession returns the live session and its connected *ssh.Client
// (used by exec, ctrl, and T-321 SFTP handles).
func lookupLiveSSHSession(id uint64) (*sshSession, *ssh.Client, error) {
	if id == 0 {
		return nil, nil, fmt.Errorf("%w: invalid session id", errSSHInvalidRequest)
	}
	sshMu.Lock()
	sess := sshSessions[id]
	sshMu.Unlock()
	if sess == nil {
		return nil, nil, errSSHSessionClosed
	}
	cl, err := sess.liveClient()
	if err != nil {
		return nil, nil, err
	}
	return sess, cl, nil
}

// sshConnect validates reqJSON synchronously, registers a non-zero numeric
// session handle, starts the background dial + SSH + PTY/SFTP/probe goroutine,
// and immediately returns {"id":N} (or {"error":"...","code":"invalid_request"}).
// postBytes must synchronously consume/copy the slice without retaining it
// after returning.
func sshConnect(
	reqJSON string,
	postBytes func([]byte) bool,
	postString func(string) bool,
) string {
	trimmed := strings.TrimSpace(reqJSON)
	if trimmed == "" {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh: empty request"))
	}
	var req sshConnectRequest
	if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
		return sshErrorJSON(sshErrInvalidRequest, fmt.Errorf("ssh: parse request: %w", err))
	}

	mode := strings.TrimSpace(req.Mode)
	switch mode {
	case sshModeTerminal, sshModeSFTP, sshModeProbe:
	default:
		return sshErrorJSON(sshErrInvalidRequest, fmt.Errorf("ssh: unsupported mode %q", req.Mode))
	}

	target := strings.TrimSpace(req.Target)
	if target == "" {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh: target is required"))
	}
	port := strings.TrimSpace(req.Port)
	if port == "" {
		port = "22"
	}

	var expectedHostKeys []ssh.PublicKey
	if mode == sshModeTerminal || mode == sshModeSFTP {
		var err error
		expectedHostKeys, err = parseSSHHostKeys(req.HostKeys)
		if err != nil {
			return sshErrorJSON(sshErrInvalidRequest, err)
		}
	}

	tnetClient, cfg, err := libtunnClientWithConfig(req.Relay, req.KeySpec, req.RelayHostKey)
	if err != nil {
		return sshErrorJSON(sshErrInvalidRequest, err)
	}

	timeout := sshDefaultConnectTimeout
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	cols := req.Cols
	if cols <= 0 {
		cols = sshDefaultCols
	}
	rows := req.Rows
	if rows <= 0 {
		rows = sshDefaultRows
	}
	initialTab := strings.TrimSpace(req.InitialTab)
	room := strings.TrimSpace(req.Room)

	ctx, cancel := context.WithCancel(context.Background())
	sess := &sshSession{
		mode:       mode,
		ctx:        ctx,
		cancel:     cancel,
		probeCh:    make(chan struct{}, 1),
		postBytes:  postBytes,
		postString: postString,
	}
	if mode == sshModeTerminal {
		sess.stdin = newSSHByteQueue(sshMaxWriteBuf)
		sess.resizeCh = make(chan struct{}, 1)
	}

	sshMu.Lock()
	sshSeq++
	id := sshSeq
	sess.id = id
	sshSessions[id] = sess
	sshMu.Unlock()

	dialFn := sshDialTransport
	relayFn := sshRelayTransport
	sftpHook := sshOnSftpModeReady
	go sess.run(sshRunParams{
		target:           target,
		port:             port,
		room:             room,
		relayCfg:         cfg,
		tnetClient:       tnetClient,
		expectedHostKeys: expectedHostKeys,
		timeout:          timeout,
		cols:             cols,
		rows:             rows,
		initialTab:       initialTab,
		keepSize:         req.KeepSize,
		dialFn:           dialFn,
		relayFn:          relayFn,
		sftpHook:         sftpHook,
	})

	return jsonString(map[string]uint64{"id": id})
}

type sshRunParams struct {
	target           string
	port             string
	room             string
	relayCfg         relayssh.RelayClientConfig
	tnetClient       *tnet.Client
	expectedHostKeys []ssh.PublicKey
	timeout          time.Duration
	cols             int
	rows             int
	initialTab       string
	keepSize         bool
	dialFn           func(context.Context, dial.Config) (net.Conn, error)
	relayFn          func(*tnet.Client, string, string) link.RelayTransport
	sftpHook         func(*sshSession) (uint64, error)
}

func (s *sshSession) run(p sshRunParams) {
	var (
		statusMu     sync.Mutex
		statusClosed bool
		curRoute     link.Route
		hasRoute     bool
		curLink      bool
		hasLink      bool
		curReconnect link.ReconnectStatus
	)

	emitStatus := func(update func() bool) {
		statusMu.Lock()
		if statusClosed || s.stopped.Load() || s.consumerClosed.Load() {
			statusMu.Unlock()
			return
		}
		if !update() || s.postString == nil {
			statusMu.Unlock()
			return
		}
		ev := sshStatusEventJSON(curRoute, hasRoute, curLink, hasLink, curReconnect)
		// Keep statusMu held across postString so status events stay ordered and
		// never race past statusClosed/closed, while canceling after unlock.
		ok := s.postString(ev)
		if !ok {
			s.consumerClosed.Store(true)
		}
		statusMu.Unlock()
		if !ok {
			s.cancel()
		}
	}

	device.QuietStdLog()
	dcfg := dial.Config{
		Relay:          p.relayCfg.Relay,
		Target:         p.target,
		Port:           p.port,
		Room:           p.room,
		Cache:          libtunnCache,
		Log:            appDebugLog.writerFor(p.target),
		RelayTransport: p.relayFn(p.tnetClient, p.target, p.port),
		OnRoute: func(rt link.Route) {
			emitStatus(func() bool {
				curRoute = rt
				hasRoute = true
				return true
			})
		},
		OnLink: func(up bool) {
			emitStatus(func() bool {
				curLink = up
				hasLink = true
				if up {
					curReconnect = link.ReconnectStatus{}
				}
				return true
			})
		},
		OnReconnect: func(st link.ReconnectStatus) {
			emitStatus(func() bool {
				curReconnect = st
				return hasLink && !curLink
			})
		},
		Probe: s.probeCh,
	}
	device.ApplyDialEnv(&dcfg, "", "")

	finalErr := s.runLifecycle(dcfg, p)

	// Unregister and tear down any child channels/handles before emitting closed.
	sshMu.Lock()
	if sshSessions[s.id] == s {
		delete(sshSessions, s.id)
	}
	sshMu.Unlock()

	s.mu.Lock()
	s.closed = true
	s.client = nil
	s.rawConn = nil
	s.pty = nil
	s.mu.Unlock()

	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	s.drainResizeOpsClosed()
	s.runCleanups()
	s.cancel()

	// Emit `closed` at most once, strictly after the last stdout/stderr push
	// and never after local tunn_ssh_close or a dead consumer port.
	statusMu.Lock()
	statusClosed = true
	if s.postString != nil && !s.stopped.Load() && !s.consumerClosed.Load() && !errors.Is(finalErr, errSSHConsumerClosed) {
		s.postString(sshClosedEventJSON(finalErr))
	}
	statusMu.Unlock()
}

func (s *sshSession) runLifecycle(dcfg dial.Config, p sshRunParams) error {
	connectCtx, connectCancel := context.WithTimeout(s.ctx, p.timeout)
	defer connectCancel()

	rawConn, err := p.dialFn(connectCtx, dcfg)
	if err != nil {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if connectCtx.Err() != nil {
			return connectCtx.Err()
		}
		return &sshTransportError{err: err}
	}
	defer func() { _ = rawConn.Close() }()

	s.mu.Lock()
	if s.closed || s.stopped.Load() {
		s.mu.Unlock()
		return context.Canceled
	}
	s.rawConn = rawConn
	s.mu.Unlock()

	if s.mode == sshModeProbe {
		stopLifetime := context.AfterFunc(s.ctx, func() { _ = rawConn.Close() })
		defer stopLifetime()
		connectCancel()
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if s.postString != nil && !s.stopped.Load() {
			if !s.postString(sshReadyEventJSON(sshModeProbe, false, 0)) {
				s.consumerClosed.Store(true)
				s.cancel()
				return errSSHConsumerClosed
			}
		}
		_, err = io.Copy(io.Discard, rawConn)
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if err == nil || errors.Is(err, io.EOF) {
			return nil
		}
		return &sshTransportError{err: err}
	}

	sshCfg := &ssh.ClientConfig{
		User:            p.relayCfg.User,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(p.relayCfg.Signer)},
		HostKeyCallback: sshMultiHostKeyCallback(p.expectedHostKeys),
	}
	targetAddr := net.JoinHostPort(p.target, p.port)
	sshClient, err := exitdial.DialSSHConn(connectCtx, rawConn, targetAddr, sshCfg, p.timeout)
	if err != nil {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if connectCtx.Err() != nil && !errors.Is(err, errSSHHostKeyMismatch) {
			return connectCtx.Err()
		}
		return err
	}
	defer func() { _ = sshClient.Close() }()

	stopConnect := context.AfterFunc(connectCtx, func() {
		_ = sshClient.Close()
		_ = rawConn.Close()
	})
	defer stopConnect()

	if s.mode == sshModeSFTP {
		return s.runSFTP(connectCtx, connectCancel, stopConnect, sshClient, rawConn, p.sftpHook)
	}
	return s.runTerminal(connectCtx, connectCancel, stopConnect, sshClient, rawConn, p)
}

func (s *sshSession) runSFTP(
	connectCtx context.Context,
	connectCancel context.CancelFunc,
	stopConnect func() bool,
	sshClient *ssh.Client,
	rawConn net.Conn,
	sftpHook func(*sshSession) (uint64, error),
) error {
	s.mu.Lock()
	if s.closed || s.stopped.Load() {
		s.mu.Unlock()
		return context.Canceled
	}
	s.client = sshClient
	s.mu.Unlock()

	var sftpID uint64
	if sftpHook != nil {
		hook := sftpHook
		var err error
		sftpID, err = hook(s)
		if err != nil {
			if s.ctx.Err() != nil {
				return s.ctx.Err()
			}
			if connectCtx.Err() != nil {
				return connectCtx.Err()
			}
			return err
		}
	}

	stopLifetime := context.AfterFunc(s.ctx, func() {
		_ = sshClient.Close()
		_ = rawConn.Close()
	})
	defer stopLifetime()
	if !stopConnect() {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		return connectCtx.Err()
	}
	connectCancel()

	if s.postString != nil && !s.stopped.Load() {
		if !s.postString(sshReadyEventJSON(sshModeSFTP, false, sftpID)) {
			s.consumerClosed.Store(true)
			s.cancel()
			return errSSHConsumerClosed
		}
	}

	err := sshClient.Wait()
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	return &sshTransportError{err: err}
}

func (s *sshSession) runTerminal(
	connectCtx context.Context,
	connectCancel context.CancelFunc,
	stopConnect func() bool,
	sshClient *ssh.Client,
	rawConn net.Conn,
	p sshRunParams,
) error {
	ptySess, err := sshClient.NewSession()
	if err != nil {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if connectCtx.Err() != nil {
			return connectCtx.Err()
		}
		return err
	}
	// Close sshClient and rawConn before ptySess so a stalled transport write
	// holding x/crypto/ssh handshakeTransport.mu cannot deadlock ptySess.Close().
	defer func() {
		_ = sshClient.Close()
		_ = rawConn.Close()
		_ = ptySess.Close()
	}()

	initialTabAccepted, err := applyTerminalSessionEnv(ptySess, p.initialTab, p.keepSize)
	if err != nil {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if connectCtx.Err() != nil {
			return connectCtx.Err()
		}
		return &sshTransportError{err: err}
	}

	if err := ptySess.RequestPty(sshTerminalType, p.rows, p.cols, ssh.TerminalModes{}); err != nil {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if connectCtx.Err() != nil {
			return connectCtx.Err()
		}
		return &sshTransportError{err: err}
	}

	stdinPipe, err := ptySess.StdinPipe()
	if err != nil {
		return &sshTransportError{err: err}
	}
	stdoutPipe, err := ptySess.StdoutPipe()
	if err != nil {
		return &sshTransportError{err: err}
	}
	stderrPipe, err := ptySess.StderrPipe()
	if err != nil {
		return &sshTransportError{err: err}
	}

	if err := ptySess.Shell(); err != nil {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if connectCtx.Err() != nil {
			return connectCtx.Err()
		}
		return &sshTransportError{err: err}
	}

	// Close sshClient and rawConn first to unblock any stalled write holding
	// handshakeTransport.mu before closing ptySess and child channels. Never
	// call stdinPipe.Close() here (x/crypto/ssh mutates channel.sentEOF
	// unsynchronized against concurrent writes; stdinDone owns stdinPipe.Close).
	stopLifetime := context.AfterFunc(s.ctx, func() {
		_ = sshClient.Close()
		_ = rawConn.Close()
		_ = ptySess.Close()
		s.runCleanups()
	})
	defer stopLifetime()
	if !stopConnect() {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		return connectCtx.Err()
	}
	connectCancel()

	s.mu.Lock()
	if s.closed || s.stopped.Load() {
		s.mu.Unlock()
		return context.Canceled
	}
	s.client = sshClient
	s.pty = ptySess
	s.mu.Unlock()

	if s.postString != nil && !s.stopped.Load() {
		if !s.postString(sshReadyEventJSON(sshModeTerminal, initialTabAccepted, 0)) {
			s.consumerClosed.Store(true)
			s.cancel()
			return errSSHConsumerClosed
		}
	}

	ptyDone := make(chan struct{})
	resizeDone := make(chan struct{})
	go func() {
		defer close(resizeDone)
		s.runResizeLoop(ptySess, ptyDone)
	}()

	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		_, _ = io.Copy(stdinPipe, s.stdin)
		_ = stdinPipe.Close()
	}()

	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		buf := make([]byte, sshReadChunkBytes)
		for {
			n, rerr := stdoutPipe.Read(buf)
			if n > 0 && !s.stopped.Load() && s.postBytes != nil {
				if !s.postBytes(buf[:n]) {
					s.consumerClosed.Store(true)
					s.cancel()
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		buf := make([]byte, sshReadChunkBytes)
		for {
			n, rerr := stderrPipe.Read(buf)
			if n > 0 && !s.stopped.Load() && s.postString != nil {
				if !s.postString(sshStderrEventJSON(buf[:n])) {
					s.consumerClosed.Store(true)
					s.cancel()
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	waitErr := ptySess.Wait()
	_ = s.stdin.Close()
	close(ptyDone)
	<-stdoutDone
	<-stderrDone
	_ = sshClient.Close()
	_ = rawConn.Close()
	_ = ptySess.Close()
	s.runCleanups()
	<-stdinDone
	<-resizeDone

	if s.consumerClosed.Load() {
		return errSSHConsumerClosed
	}
	if s.stopped.Load() {
		return context.Canceled
	}
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	if waitErr == nil {
		return nil
	}
	var exitErr *ssh.ExitError
	if errors.As(waitErr, &exitErr) {
		return nil
	}
	return &sshTransportError{err: waitErr}
}

func isSSHSetenvRejected(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "setenv failed")
}

// applyTerminalSessionEnv executes the TUNN_INITIAL_TAB + TUNN_KEEP_SIZE
// Setenv fallback chain:
//   - TUNN_INITIAL_TAB + TUNN_KEEP_SIZE -> TUNN_INITIAL_TAB alone ->
//     TUNN_KEEP_SIZE alone -> none
//
// Because each ssh.Session.Setenv sends an independent RFC 4254 "env" request
// without closing the session channel when rejected ("ssh: setenv failed"),
// trying TUNN_INITIAL_TAB and then TUNN_KEEP_SIZE covers all four fallback
// combinations in one session while propagating any non-rejection transport
// error immediately.
func applyTerminalSessionEnv(ptySess *ssh.Session, initialTab string, keepSize bool) (initialTabAccepted bool, err error) {
	if initialTab != "" {
		if serr := ptySess.Setenv("TUNN_INITIAL_TAB", initialTab); serr == nil {
			initialTabAccepted = true
		} else if !isSSHSetenvRejected(serr) {
			return false, serr
		}
	}
	if keepSize {
		if serr := ptySess.Setenv("TUNN_KEEP_SIZE", "1"); serr != nil && !isSSHSetenvRejected(serr) {
			return initialTabAccepted, serr
		}
	}
	return initialTabAccepted, nil
}

func (s *sshSession) drainResizeOpsClosed() {
	s.resizeMu.Lock()
	s.resizeClosed = true
	s.hasPendingResize = false
	remaining := s.resizeOps
	s.resizeOps = nil
	s.resizeMu.Unlock()
	for _, op := range remaining {
		if op.kind == sshResizeOpPTYRequest && op.postString != nil {
			op.postString(sshErrorJSON(sshErrSessionClosed, errSSHSessionClosed))
		}
	}
}

func (s *sshSession) runResizeLoop(ptySess *ssh.Session, done <-chan struct{}) {
	defer s.drainResizeOpsClosed()
	for {
		select {
		case <-done:
			return
		case <-s.ctx.Done():
			return
		case <-s.resizeCh:
			for {
				select {
				case <-done:
					return
				case <-s.ctx.Done():
					return
				default:
				}
				s.resizeMu.Lock()
				if len(s.resizeOps) == 0 {
					s.resizeMu.Unlock()
					break
				}
				op := s.resizeOps[0]
				s.resizeOps[0] = sshResizeOp{}
				s.resizeOps = s.resizeOps[1:]
				if len(s.resizeOps) == 0 {
					s.resizeOps = nil
					s.hasPendingResize = false
				}
				s.resizeMu.Unlock()

				switch op.kind {
				case sshResizeOpWindowChange:
					if op.cols > 0 && op.rows > 0 {
						_ = ptySess.WindowChange(op.rows, op.cols)
					}
				case sshResizeOpPTYRequest:
					_, err := ptySess.SendRequest(op.name, false, op.payload)
					if op.postString != nil {
						if err != nil {
							if s.ctx.Err() != nil {
								op.postString(sshErrorJSON(sshErrSessionClosed, s.ctx.Err()))
							} else {
								op.postString(sshErrorJSON(classifySSHError(err), err))
							}
						} else {
							op.postString(okJSON())
						}
					}
				}
			}
		}
	}
}

// sshWrite enqueues PTY stdin bytes into the session's bounded non-blocking
// queue (4 MiB). Returns:
//
//	 0  on success (including empty data when the terminal session is open)
//	-1  when id is unknown, closed, or not a terminal session
//	-2  when the session's bounded write buffer is full
func sshWrite(id uint64, data []byte) int32 {
	if id == 0 {
		return -1
	}
	sshMu.Lock()
	sess := sshSessions[id]
	sshMu.Unlock()
	if sess == nil || sess.stopped.Load() || sess.stdin == nil {
		return -1
	}
	err := sess.stdin.Write(data)
	if err == nil {
		return 0
	}
	if errors.Is(err, errSSHWriteBufferFull) {
		return -2
	}
	return -1
}

// sshResize coalesces PTY window resize bursts (latest cols/rows wins) and
// schedules an async WindowChange on the session's resize goroutine.
// Strictly non-blocking. Returns 0 on success or -1 if unknown/closed/invalid.
func sshResize(id uint64, cols, rows, pxW, pxH int) int32 {
	_ = pxW
	_ = pxH
	if id == 0 || cols <= 0 || rows <= 0 {
		return -1
	}
	sshMu.Lock()
	sess := sshSessions[id]
	sshMu.Unlock()
	if sess == nil || sess.stopped.Load() || sess.mode != sshModeTerminal {
		return -1
	}
	sess.mu.Lock()
	closed := sess.closed
	sess.mu.Unlock()
	if closed {
		return -1
	}

	sess.resizeMu.Lock()
	if sess.resizeClosed {
		sess.resizeMu.Unlock()
		return -1
	}
	if sess.hasPendingResize && len(sess.resizeOps) > 0 && sess.resizeOps[len(sess.resizeOps)-1].kind == sshResizeOpWindowChange {
		sess.resizeOps[len(sess.resizeOps)-1].cols = cols
		sess.resizeOps[len(sess.resizeOps)-1].rows = rows
	} else {
		sess.resizeOps = append(sess.resizeOps, sshResizeOp{
			kind: sshResizeOpWindowChange,
			cols: cols,
			rows: rows,
		})
		sess.hasPendingResize = true
	}
	sess.resizeMu.Unlock()

	select {
	case sess.resizeCh <- struct{}{}:
	default:
	}
	return 0
}

// sshProbe triggers an immediate liveness probe on the session identified by
// id, or on all live sessions when id == 0. Strictly non-blocking.
func sshProbe(id uint64) {
	var targets []*sshSession
	sshMu.Lock()
	if id == 0 {
		for _, sess := range sshSessions {
			if sess != nil && !sess.stopped.Load() {
				targets = append(targets, sess)
			}
		}
	} else if sess := sshSessions[id]; sess != nil && !sess.stopped.Load() {
		targets = append(targets, sess)
	}
	sshMu.Unlock()
	for _, sess := range targets {
		sess.probe()
	}
}

// sshClose unregisters the session identified by id, cancels its connect,
// exec, ctrl, and sftp contexts, and closes its underlying SSH client + dial
// transport asynchronously. Idempotent and strictly non-blocking.
func sshClose(id uint64) {
	if id == 0 {
		return
	}
	sshMu.Lock()
	sess := sshSessions[id]
	if sess != nil {
		sess.stopped.Store(true)
		delete(sshSessions, id)
	}
	sshMu.Unlock()
	if sess == nil {
		return
	}
	sess.cancel()
	if sess.stdin != nil {
		_ = sess.stdin.Close()
	}
	go func() {
		sess.mu.Lock()
		cl := sess.client
		rawConn := sess.rawConn
		pty := sess.pty
		sess.mu.Unlock()
		// Close sshClient and rawConn first to unblock any stalled transport
		// write holding x/crypto/ssh handshakeTransport.mu, then close pty and
		// run child cleanups so sftpHandles/sshCtrls unregister and emit closed
		// events promptly without deadlocking. Never close pty stdinPipe here.
		if cl != nil {
			_ = cl.Close()
		}
		if rawConn != nil {
			_ = rawConn.Close()
		}
		if pty != nil {
			_ = pty.Close()
		}
		sess.runCleanups()
	}()
}

// openWithAbandon runs open bounded by ctx and closes any late-opened value if
// ctx finishes first.
func openWithAbandon[T io.Closer](ctx context.Context, open func() (T, error)) (T, error) {
	type res struct {
		val T
		err error
	}
	ch := make(chan res)
	abandoned := make(chan struct{})
	go func() {
		val, err := open()
		select {
		case ch <- res{val: val, err: err}:
		case <-abandoned:
			if err == nil {
				_ = val.Close()
			}
		}
	}()
	var zero T
	select {
	case r := <-ch:
		return r.val, r.err
	case <-ctx.Done():
		close(abandoned)
		return zero, ctx.Err()
	}
}

// sshExec opens a new ssh.Session on the live *ssh.Client identified by id,
// runs cmd capturing stdout and stderr within timeoutMs (default 8000ms), and
// returns {"stdout":"...","stderr":"...","exit_code":N} (with exit_code: -1 on
// timeout) or {"error":"...","code":"..."}.
func sshExec(id uint64, cmd string, timeoutMs int) string {
	if id == 0 {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh exec: invalid session id"))
	}
	if strings.TrimSpace(cmd) == "" {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh exec: empty command"))
	}
	sess, client, err := lookupLiveSSHSession(id)
	if err != nil {
		return sshErrorJSON(classifySSHError(err), err)
	}
	if sess.mode == sshModeProbe {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh exec: probe session does not support exec"))
	}

	timeout := sshDefaultExecTimeout
	if timeoutMs > 0 {
		timeout = time.Duration(timeoutMs) * time.Millisecond
	}
	execCtx, execCancel := context.WithTimeout(sess.ctx, timeout)
	defer execCancel()

	execSess, err := openWithAbandon(execCtx, client.NewSession)
	if err != nil {
		if sess.ctx.Err() != nil {
			return sshErrorJSON(sshErrSessionClosed, sess.ctx.Err())
		}
		if execCtx.Err() != nil {
			return jsonString(sshExecReply{ExitCode: -1})
		}
		return sshErrorJSON(classifySSHError(err), err)
	}

	var stdoutBuf, stderrBuf sshLockedBuffer
	execSess.Stdout = &stdoutBuf
	execSess.Stderr = &stderrBuf

	runDone := make(chan error, 1)
	go func() {
		runDone <- execSess.Run(cmd)
	}()

	select {
	case rerr := <-runDone:
		_ = execSess.Close()
		if rerr == nil {
			return jsonString(sshExecReply{
				Stdout:   stdoutBuf.String(),
				Stderr:   stderrBuf.String(),
				ExitCode: 0,
			})
		}
		var exitErr *ssh.ExitError
		if errors.As(rerr, &exitErr) {
			return jsonString(sshExecReply{
				Stdout:   stdoutBuf.String(),
				Stderr:   stderrBuf.String(),
				ExitCode: exitErr.ExitStatus(),
			})
		}
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return jsonString(sshExecReply{
				Stdout:   stdoutBuf.String(),
				Stderr:   stderrBuf.String(),
				ExitCode: -1,
			})
		}
		return sshErrorJSON(classifySSHError(rerr), rerr)
	case <-execCtx.Done():
		go func() { _ = execSess.Close() }()
		if sess.ctx.Err() != nil {
			return sshErrorJSON(sshErrSessionClosed, sess.ctx.Err())
		}
		return jsonString(sshExecReply{
			Stdout:   stdoutBuf.String(),
			Stderr:   stderrBuf.String(),
			ExitCode: -1,
		})
	}
}

// sshCtrlOpen opens a direct-tcpip stream to tunn.ctrl:0 on the live session
// identified by id, registers a numeric ctrl_id scoped to id (auto-closed when
// id closes), streams incoming bytes via postBytes and {"event":"closed"} via
// postString, and returns {"ctrl_id":C} or {"error":"...","code":"..."}.
// postBytes must synchronously consume/copy the slice without retaining it
// after returning.
func sshCtrlOpen(
	id uint64,
	postBytes func([]byte) bool,
	postString func(string) bool,
) string {
	sess, client, err := lookupLiveSSHSession(id)
	if err != nil {
		return sshErrorJSON(classifySSHError(err), err)
	}
	if sess.mode == sshModeProbe {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh ctrl: probe session does not support ctrl channels"))
	}

	dialTimeout := sshCtrlOpenTimeout
	if dialTimeout <= 0 {
		dialTimeout = sshDefaultCtrlTimeout
	}
	dialCtx, dialCancel := context.WithTimeout(sess.ctx, dialTimeout)
	defer dialCancel()

	ctrlConn, err := openWithAbandon(dialCtx, func() (net.Conn, error) {
		return client.Dial("tcp", "tunn.ctrl:0")
	})
	if err != nil {
		if sess.ctx.Err() != nil {
			return sshErrorJSON(sshErrSessionClosed, sess.ctx.Err())
		}
		if dialCtx.Err() != nil {
			return sshErrorJSON(sshErrTimeout, dialCtx.Err())
		}
		return sshErrorJSON(classifySSHError(err), err)
	}

	sshMu.Lock()
	sshCtrlSeq++
	ctrlID := sshCtrlSeq
	sshMu.Unlock()

	ctrl := &sshCtrlChannel{
		id:         ctrlID,
		sessID:     id,
		conn:       ctrlConn,
		writeQ:     newSSHByteQueue(sshCtrlMaxWriteBuf),
		postBytes:  postBytes,
		postString: postString,
	}

	unregister, ok := sess.registerCleanup(func() {
		// Parent session closed: close connection first (marking ctrl.closed)
		// then drop from registry while leaving ctrl.stopped false so the read
		// loop emits {"event":"closed"} to the Dart ctrl ReceivePort.
		ctrl.closeConn()
		sshMu.Lock()
		if sshCtrls[ctrlID] == ctrl {
			delete(sshCtrls, ctrlID)
		}
		sshMu.Unlock()
	})
	if !ok {
		ctrl.closeConn()
		return sshErrorJSON(sshErrSessionClosed, errSSHSessionClosed)
	}
	ctrl.unregister = unregister

	sshMu.Lock()
	if ctrl.isClosed() {
		sshMu.Unlock()
		unregister()
		return sshErrorJSON(sshErrSessionClosed, errSSHSessionClosed)
	}
	sshCtrls[ctrlID] = ctrl
	sshMu.Unlock()

	go ctrl.run()
	return jsonString(sshCtrlOpenReply{CtrlID: ctrlID})
}

func (c *sshCtrlChannel) run() {
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		_, _ = io.Copy(c.conn, c.writeQ)
	}()

	var consumerClosed atomic.Bool
	buf := make([]byte, sshReadChunkBytes)
	for {
		n, err := c.conn.Read(buf)
		if n > 0 && !c.stopped.Load() && c.postBytes != nil {
			if !c.postBytes(buf[:n]) {
				consumerClosed.Store(true)
				break
			}
		}
		if err != nil {
			break
		}
	}

	c.closeConn()
	<-writeDone

	sshMu.Lock()
	if sshCtrls[c.id] == c {
		delete(sshCtrls, c.id)
	}
	sshMu.Unlock()
	if c.unregister != nil {
		c.unregister()
	}

	if c.postString != nil && !c.stopped.Load() && !consumerClosed.Load() {
		c.postString(sshClosedEventJSON(nil))
	}
}

// sshCtrlWrite enqueues outbound bytes for the live tunn.ctrl:0 channel
// identified by ctrlID without blocking. Returns 0 on success or -1 on error.
func sshCtrlWrite(ctrlID uint64, data []byte) int32 {
	if ctrlID == 0 {
		return -1
	}
	sshMu.Lock()
	ctrl := sshCtrls[ctrlID]
	sshMu.Unlock()
	if ctrl == nil || ctrl.stopped.Load() {
		return -1
	}
	if err := ctrl.writeQ.Write(data); err != nil {
		return -1
	}
	return 0
}

// sshCtrlClose unregisters and asynchronously closes the tunn.ctrl:0 channel
// identified by ctrlID. Idempotent and strictly non-blocking.
func sshCtrlClose(ctrlID uint64) {
	if ctrlID == 0 {
		return
	}
	sshMu.Lock()
	ctrl := sshCtrls[ctrlID]
	if ctrl != nil {
		ctrl.stopped.Store(true)
		delete(sshCtrls, ctrlID)
	}
	sshMu.Unlock()
	if ctrl == nil {
		return
	}
	if ctrl.unregister != nil {
		ctrl.unregister()
	}
	go ctrl.closeConn()
}

// sshLockedBuffer is a goroutine-safe bytes.Buffer for race-free stdout/stderr
// capture on exec timeouts.
type sshLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *sshLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *sshLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// sshByteQueue is a goroutine-safe bounded FIFO byte buffer whose Write never
// blocks and whose Read blocks until bytes arrive or close is signaled.
type sshByteQueue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	chunks  [][]byte
	size    int
	maxSize int
	closed  bool
}

func newSSHByteQueue(maxSize int) *sshByteQueue {
	q := &sshByteQueue{maxSize: maxSize}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *sshByteQueue) Write(p []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return io.ErrClosedPipe
	}
	if len(p) == 0 {
		return nil
	}
	if len(p) > q.maxSize-q.size {
		return errSSHWriteBufferFull
	}
	cp := make([]byte, len(p))
	copy(cp, p)
	q.chunks = append(q.chunks, cp)
	q.size += len(cp)
	q.cond.Signal()
	return nil
}

func (q *sshByteQueue) Read(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(p) == 0 {
		if q.closed {
			return 0, io.EOF
		}
		return 0, nil
	}
	for len(q.chunks) == 0 && !q.closed {
		q.cond.Wait()
	}
	if q.closed || len(q.chunks) == 0 {
		return 0, io.EOF
	}
	total := 0
	for total < len(p) && len(q.chunks) > 0 {
		n := copy(p[total:], q.chunks[0])
		total += n
		if n == len(q.chunks[0]) {
			q.chunks[0] = nil
			q.chunks = q.chunks[1:]
		} else {
			q.chunks[0] = q.chunks[0][n:]
		}
	}
	if len(q.chunks) == 0 {
		q.chunks = nil
	}
	q.size -= total
	return total, nil
}

func (q *sshByteQueue) Close() error {
	q.mu.Lock()
	q.closed = true
	q.chunks = nil
	q.size = 0
	q.cond.Broadcast()
	q.mu.Unlock()
	return nil
}

// sshOpenedChannel wraps an accepted ssh.Channel (with its request stream
// already drained) so openWithAbandon can close late-accepted channels cleanly
// without launching a channelConn readLoop goroutine.
type sshUnixHTTPReqCtxKey struct{}

type sshOpenedChannel struct {
	ch ssh.Channel
}

func (o *sshOpenedChannel) Close() error {
	return o.ch.Close()
}

type sshConnDeadline struct {
	mu     sync.Mutex
	timer  *time.Timer
	cancel chan struct{}
	gen    uint64
}

func newSSHConnDeadline() *sshConnDeadline {
	return &sshConnDeadline{cancel: make(chan struct{})}
}

func isSSHClosedChan(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (d *sshConnDeadline) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.gen++
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}

	expired := isSSHClosedChan(d.cancel)
	if t.IsZero() {
		if expired {
			d.cancel = make(chan struct{})
		}
		return
	}
	if dur := time.Until(t); dur <= 0 {
		if !expired {
			close(d.cancel)
		}
		return
	} else {
		if expired {
			d.cancel = make(chan struct{})
		}
		gen := d.gen
		ch := d.cancel
		d.timer = time.AfterFunc(dur, func() {
			d.mu.Lock()
			if d.gen == gen && !isSSHClosedChan(ch) {
				close(ch)
			}
			d.mu.Unlock()
		})
	}
}

func (d *sshConnDeadline) stop() {
	d.mu.Lock()
	d.gen++
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.mu.Unlock()
}

func (d *sshConnDeadline) wait() <-chan struct{} {
	d.mu.Lock()
	ch := d.cancel
	d.mu.Unlock()
	return ch
}

type sshChanReadChunk struct {
	data []byte
	err  error
}

// sshChannelConn adapts an ssh.Channel to net.Conn with working
// SetReadDeadline/SetDeadline support so net/http Keep-Alive background reads
// and per-request context cancellation unblock cleanly without goroutine leaks.
type sshChannelConn struct {
	ch       ssh.Channel
	socket   string
	chunks   chan sshChanReadChunk
	readDone chan struct{}

	// Owned by the single active reader (net/http Transport readLoop).
	pending []byte
	readErr error

	readDL    *sshConnDeadline
	closed    chan struct{}
	closeOnce sync.Once
}

func newSSHChannelConn(ch ssh.Channel, socket string) *sshChannelConn {
	cc := &sshChannelConn{
		ch:       ch,
		socket:   socket,
		chunks:   make(chan sshChanReadChunk),
		readDone: make(chan struct{}),
		readDL:   newSSHConnDeadline(),
		closed:   make(chan struct{}),
	}
	go cc.readLoop()
	return cc
}

func (c *sshChannelConn) readLoop() {
	defer close(c.readDone)
	defer close(c.chunks)
	for {
		buf := make([]byte, sshReadChunkBytes)
		n, err := c.ch.Read(buf)
		if n > 0 || err != nil {
			select {
			case c.chunks <- sshChanReadChunk{data: buf[:n], err: err}:
			case <-c.closed:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *sshChannelConn) Read(p []byte) (int, error) {
	dl := c.readDL.wait()
	select {
	case <-dl:
		return 0, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}

	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		if len(c.pending) == 0 {
			c.pending = nil
		}
		return n, nil
	}
	if c.readErr != nil {
		err := c.readErr
		c.readErr = nil
		return 0, err
	}

	select {
	case chunk, ok := <-c.chunks:
		if !ok {
			return 0, io.EOF
		}
		if len(chunk.data) > 0 {
			n := copy(p, chunk.data)
			if n < len(chunk.data) {
				c.pending = chunk.data[n:]
				c.readErr = chunk.err
				return n, nil
			}
			return n, chunk.err
		}
		return 0, chunk.err
	case <-dl:
		return 0, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func (c *sshChannelConn) Write(p []byte) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	return c.ch.Write(p)
}

func (c *sshChannelConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.readDL.stop()
		close(c.closed)
		err = c.ch.Close()
	})
	return err
}

func (c *sshChannelConn) LocalAddr() net.Addr                { return &net.UnixAddr{Name: c.socket, Net: "unix"} }
func (c *sshChannelConn) RemoteAddr() net.Addr               { return &net.UnixAddr{Name: c.socket, Net: "unix"} }
func (c *sshChannelConn) SetDeadline(t time.Time) error      { return c.SetReadDeadline(t) }
func (c *sshChannelConn) SetReadDeadline(t time.Time) error  { c.readDL.set(t); return nil }
func (c *sshChannelConn) SetWriteDeadline(t time.Time) error { return nil }

func (s *sshSession) lookupUnixHTTPSocket(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	s.mu.Lock()
	sock := s.unixHTTPSocks[host]
	s.mu.Unlock()
	if sock == "" {
		return sshDefaultUnixHTTPSocket
	}
	return sock
}

func (s *sshSession) getUnixHTTPClient(client *ssh.Client, socket string) (*http.Client, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.stopped.Load() || s.client == nil {
		return nil, "", errSSHSessionClosed
	}
	if s.unixHTTPSocks == nil {
		s.unixHTTPSocks = map[string]string{"daemon": sshDefaultUnixHTTPSocket}
	}
	urlHost := "daemon"
	if socket != sshDefaultUnixHTTPSocket {
		sum := sha256.Sum256([]byte(socket))
		urlHost = fmt.Sprintf("sock-%x", sum[:8])
		s.unixHTTPSocks[urlHost] = socket
	}
	if s.unixHTTPClient != nil {
		return s.unixHTTPClient, urlHost, nil
	}

	tr := &http.Transport{
		DialContext: func(dialCtx context.Context, _, addr string) (net.Conn, error) {
			// net/http.Transport detaches dialCtx via context.WithoutCancel(req.Context())
			// while preserving context values. Re-bind the dial to the originating
			// request context (derived from s.ctx + timeout_ms) so stalled
			// direct-streamlocal opens time out and openWithAbandon closes any
			// late-accepted channel instead of parking it in the idle pool.
			parentCtx := s.ctx
			if origCtx, ok := dialCtx.Value(sshUnixHTTPReqCtxKey{}).(context.Context); ok && origCtx != nil {
				parentCtx = origCtx
			}
			openCtx, openCancel := context.WithCancel(parentCtx)
			defer openCancel()
			stopDialWatch := context.AfterFunc(dialCtx, openCancel)
			defer stopDialWatch()

			sock := s.lookupUnixHTTPSocket(addr)
			payload := ssh.Marshal(&sshDirectStreamLocal{SocketPath: sock})
			opened, err := openWithAbandon(openCtx, func() (*sshOpenedChannel, error) {
				ch, reqs, oerr := client.OpenChannel("direct-streamlocal@openssh.com", payload)
				if oerr != nil {
					return nil, oerr
				}
				go ssh.DiscardRequests(reqs)
				return &sshOpenedChannel{ch: ch}, nil
			})
			if err != nil {
				return nil, err
			}
			return newSSHChannelConn(opened.ch, sock), nil
		},
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 4,
		MaxConnsPerHost:     8,
		IdleConnTimeout:     60 * time.Second,
		DisableCompression:  false,
	}
	hc := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if _, ok := s.registerCleanupLocked(tr.CloseIdleConnections); !ok {
		tr.CloseIdleConnections()
		return nil, "", errSSHSessionClosed
	}
	s.unixHTTPClient = hc
	return hc, urlHost, nil
}

// sshUnixHTTP validates reqJSON synchronously, launches an async HTTP request
// over the live SSH session's direct-streamlocal@openssh.com Keep-Alive pool,
// and immediately returns {"ok":true} (or {"error":"...","code":"..."}).
// Exactly one JSON completion envelope is posted to postString:
//
//	{"status":200,"body_b64":"...","content_type":"..."}   on HTTP response
//	{"error":"...","code":"..."}                           on error
func sshUnixHTTP(id uint64, reqJSON string, postString func(string) bool) string {
	if id == 0 {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh unix http: invalid session id"))
	}
	trimmed := strings.TrimSpace(reqJSON)
	if trimmed == "" {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh unix http: empty request"))
	}
	var req sshUnixHTTPRequest
	if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
		return sshErrorJSON(sshErrInvalidRequest, fmt.Errorf("ssh unix http: parse request: %w", err))
	}

	socket := strings.TrimSpace(req.Socket)
	if socket == "" {
		socket = sshDefaultUnixHTTPSocket
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh unix http: method is required"))
	}
	path := strings.TrimSpace(req.Path)
	if path == "" || !strings.HasPrefix(path, "/") {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh unix http: path must start with '/'"))
	}
	if strings.ContainsAny(path, "\r\n") {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh unix http: invalid path"))
	}
	if req.TimeoutMs < 0 {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh unix http: timeout_ms must be >= 0"))
	}
	if req.MaxResponseBytes < 0 {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh unix http: max_response_bytes must be >= 0"))
	}

	var reqBody []byte
	if req.BodyB64 != "" {
		var err error
		reqBody, err = base64.StdEncoding.DecodeString(req.BodyB64)
		if err != nil {
			return sshErrorJSON(sshErrInvalidRequest, fmt.Errorf("ssh unix http: invalid body_b64: %w", err))
		}
	}

	// Validate method and URL syntax synchronously before launching goroutine.
	parsedURL, err := url.Parse("http://daemon" + path)
	if err != nil || parsedURL.Scheme != "http" || parsedURL.Host != "daemon" {
		return sshErrorJSON(sshErrInvalidRequest, fmt.Errorf("ssh unix http: invalid path %q", path))
	}
	if _, err := http.NewRequest(method, parsedURL.String(), nil); err != nil {
		return sshErrorJSON(sshErrInvalidRequest, fmt.Errorf("ssh unix http: invalid request: %w", err))
	}

	sshMu.Lock()
	sess := sshSessions[id]
	sshMu.Unlock()
	if sess == nil {
		return sshErrorJSON(sshErrSessionClosed, errSSHSessionClosed)
	}
	if sess.mode == sshModeProbe {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh unix http: probe session does not support unix http"))
	}
	client, err := sess.liveClient()
	if err != nil {
		return sshErrorJSON(classifySSHError(err), err)
	}

	httpClient, urlHost, err := sess.getUnixHTTPClient(client, socket)
	if err != nil {
		return sshErrorJSON(classifySSHError(err), err)
	}

	timeout := sshDefaultUnixHTTPTimeout
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	maxBytes := sshDefaultUnixHTTPMaxBytes
	if req.MaxResponseBytes > 0 {
		maxBytes = req.MaxResponseBytes
	}
	if maxBytes > sshHardCapUnixHTTPMaxBytes {
		maxBytes = sshHardCapUnixHTTPMaxBytes
	}
	contentType := strings.TrimSpace(req.ContentType)

	go func() {
		post := func(msg string) {
			if postString != nil {
				postString(msg)
			}
		}
		reqCtx, reqCancel := context.WithTimeout(sess.ctx, timeout)
		defer reqCancel()

		var bodyReader io.Reader
		if len(reqBody) > 0 {
			bodyReader = bytes.NewReader(reqBody)
		}
		httpReqCtx := context.WithValue(reqCtx, sshUnixHTTPReqCtxKey{}, reqCtx)
		httpReq, rerr := http.NewRequestWithContext(httpReqCtx, method, "http://"+urlHost+path, bodyReader)
		if rerr != nil {
			post(sshErrorJSON(sshErrInvalidRequest, rerr))
			return
		}
		httpReq.Host = "daemon"
		if contentType != "" {
			httpReq.Header.Set("Content-Type", contentType)
		}

		resp, derr := httpClient.Do(httpReq)
		if derr != nil {
			if sess.ctx.Err() != nil {
				post(sshErrorJSON(sshErrSessionClosed, sess.ctx.Err()))
				return
			}
			if reqCtx.Err() != nil {
				post(sshErrorJSON(sshErrTimeout, reqCtx.Err()))
				return
			}
			post(sshErrorJSON(classifySSHError(derr), derr))
			return
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
		_ = resp.Body.Close()
		if readErr != nil {
			if sess.ctx.Err() != nil {
				post(sshErrorJSON(sshErrSessionClosed, sess.ctx.Err()))
				return
			}
			if reqCtx.Err() != nil {
				post(sshErrorJSON(sshErrTimeout, reqCtx.Err()))
				return
			}
			post(sshErrorJSON(classifySSHError(readErr), readErr))
			return
		}
		if len(body) > maxBytes {
			post(sshErrorJSON(sshErrTooLarge, fmt.Errorf("%w: response body exceeds limit (%d bytes)", errSSHResponseTooLarge, maxBytes)))
			return
		}

		post(jsonString(sshUnixHTTPReply{
			Status:      resp.StatusCode,
			BodyB64:     base64.StdEncoding.EncodeToString(body),
			ContentType: resp.Header.Get("Content-Type"),
		}))
	}()

	return okJSON()
}

// sshPTYRequest validates reqJSON synchronously, dispatches an RFC 4254 SSH
// session channel request on the live terminal PTY session identified by id,
// and immediately returns {"ok":true} (or {"error":"...","code":"..."}).
//
// Fire-and-forget signals (release-size@tunn.sh, focus@tunn.sh, blur@tunn.sh)
// route through runResizeLoop with wantReply=false so they stay strictly
// ordered with sshResize and never hold x/crypto/ssh's ch.sentRequestMu across
// network RTT. release-size@tunn.sh clears any unsent pending resize before
// enqueueing. select@tunn.sh with want_reply=true runs bounded by timeout_ms.
func sshPTYRequest(id uint64, reqJSON string, postString func(string) bool) string {
	if id == 0 {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh pty request: invalid session id"))
	}
	trimmed := strings.TrimSpace(reqJSON)
	if trimmed == "" {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh pty request: empty request"))
	}
	var req sshPTYRequestPayload
	if err := json.Unmarshal([]byte(trimmed), &req); err != nil {
		return sshErrorJSON(sshErrInvalidRequest, fmt.Errorf("ssh pty request: parse request: %w", err))
	}

	name := strings.TrimSpace(req.Name)
	switch name {
	case sshPTYReqSelect, sshPTYReqFocus, sshPTYReqBlur, sshPTYReqReleaseSize:
	default:
		return sshErrorJSON(sshErrInvalidRequest, fmt.Errorf("ssh pty request: unsupported request %q", req.Name))
	}
	if req.WantReply && name != sshPTYReqSelect {
		return sshErrorJSON(sshErrInvalidRequest, fmt.Errorf("ssh pty request: want_reply=true is not permitted for %q", name))
	}
	if req.TimeoutMs < 0 {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh pty request: timeout_ms must be >= 0"))
	}

	var payload []byte
	if req.PayloadB64 != "" {
		var err error
		payload, err = base64.StdEncoding.DecodeString(req.PayloadB64)
		if err != nil {
			return sshErrorJSON(sshErrInvalidRequest, fmt.Errorf("ssh pty request: invalid payload_b64: %w", err))
		}
	}

	sshMu.Lock()
	sess := sshSessions[id]
	sshMu.Unlock()
	if sess == nil {
		return sshErrorJSON(sshErrSessionClosed, errSSHSessionClosed)
	}
	if sess.mode != sshModeTerminal {
		return sshErrorJSON(sshErrInvalidRequest, errors.New("ssh pty request: session is not in terminal mode"))
	}
	ptySess, err := sess.livePTY()
	if err != nil {
		return sshErrorJSON(classifySSHError(err), err)
	}

	if !req.WantReply {
		sess.resizeMu.Lock()
		if sess.resizeClosed {
			sess.resizeMu.Unlock()
			return sshErrorJSON(sshErrSessionClosed, errSSHSessionClosed)
		}
		if name == sshPTYReqReleaseSize {
			kept := sess.resizeOps[:0]
			for _, op := range sess.resizeOps {
				if op.kind != sshResizeOpWindowChange {
					kept = append(kept, op)
				}
			}
			for i := len(kept); i < len(sess.resizeOps); i++ {
				sess.resizeOps[i] = sshResizeOp{}
			}
			sess.resizeOps = kept
			sess.hasPendingResize = false
		} else {
			sess.hasPendingResize = false
		}
		if len(sess.resizeOps) >= sshMaxPendingResizeOps {
			sess.resizeMu.Unlock()
			return sshErrorJSON(sshErrTransportClosed, errors.New("ssh pty request: send queue full"))
		}
		sess.resizeOps = append(sess.resizeOps, sshResizeOp{
			kind:       sshResizeOpPTYRequest,
			name:       name,
			payload:    payload,
			postString: postString,
		})
		sess.resizeMu.Unlock()

		select {
		case sess.resizeCh <- struct{}{}:
		default:
		}
		return okJSON()
	}

	timeout := sshDefaultPTYReqTimeout
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}

	go func() {
		post := func(msg string) {
			if postString != nil {
				postString(msg)
			}
		}
		reqCtx, reqCancel := context.WithTimeout(sess.ctx, timeout)
		defer reqCancel()

		type sendRes struct {
			accepted bool
			err      error
		}
		resCh := make(chan sendRes, 1)
		go func() {
			ok, serr := ptySess.SendRequest(name, true, payload)
			resCh <- sendRes{accepted: ok, err: serr}
		}()

		select {
		case r := <-resCh:
			if r.err != nil {
				if sess.ctx.Err() != nil {
					post(sshErrorJSON(sshErrSessionClosed, sess.ctx.Err()))
					return
				}
				post(sshErrorJSON(classifySSHError(r.err), r.err))
				return
			}
			accepted := r.accepted
			post(jsonString(sshPTYRequestReply{OK: true, Accepted: &accepted}))
		case <-reqCtx.Done():
			if sess.ctx.Err() != nil {
				post(sshErrorJSON(sshErrSessionClosed, sess.ctx.Err()))
				return
			}
			post(sshErrorJSON(sshErrTimeout, reqCtx.Err()))
		}
	}()

	return okJSON()
}
