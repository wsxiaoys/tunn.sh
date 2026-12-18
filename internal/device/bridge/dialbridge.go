// Package bridge embeds the `tunn dial` engine behind an in-process byte
// stream, so a GUI app (Flutter on iOS and macOS) can feed its SSH library
// (dartssh2) directly over FFI and get LAN direct, WAN UDP/QUIC hole punching,
// peer relay, central relay fallback, and Eternal Terminal session survival
// (`internal/x/link/internal/resume`) — with no loopback TCP socket, no `exec`, and no
// VPN/NetworkExtension.
//
// Because no 127.0.0.1 TCP socket sits between the UI and the Go engine, iOS
// suspending the app cannot sever the local hop and tear down the underlying
// `resume.Client`. Bytes flow Dart → Go through a bounded non-blocking in-memory
// queue (`Session.Write`) and Go → Dart via `Config.OnData`, while route and
// link transitions push immediately through `Config.OnRoute` / `Config.OnLink`.
package bridge

import (
	"context"
	"errors"
	"io"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
)

// maxWriteBuf caps the in-memory Dart → Go write queue per session so an
// unresponsive remote transport cannot grow memory without bound while keeping
// Session.Write strictly non-blocking for the Flutter UI isolate.
const maxWriteBuf = 4 << 20 // 4 MiB

// ErrWriteBufferFull is returned by Session.Write when enqueuing the chunk
// would exceed the session's bounded write buffer.
var ErrWriteBufferFull = errors.New("dialbridge: write buffer full")

// errConsumerClosed is returned by stdoutWriter.Write when Config.OnData
// returns false (e.g. the consumer Dart ReceivePort has closed).
var errConsumerClosed = errors.New("dialbridge: consumer closed")

// Config configures one in-process dial session: which relay to talk to, which
// node to reach, the key to authenticate with, and the stream/lifecycle hooks.
type Config struct {
	Relay      string              // relay ssh host (or host:port): "tunn.sh"
	User       string              // ssh user; the relay authorizes by public key
	Target     string              // node as named: "gpu.tunn"
	Port       string              // inner ssh port ("" => 22)
	Signer     ssh.Signer          // the app's key
	HostKey    ssh.HostKeyCallback // relay host-key pin; nil accepts any (the app must pin)
	HostKeyPin string              // canonical relay host-key pin identity for RelayPool keying
	Room       string              // room ID for passive LAN mDNS discovery; "" disables mDNS unless TUNN_ROOM is set
	Log        io.Writer           // diagnostics; nil discards
	Cache      link.CacheStore     // optional cache store (nil disables persistence)
	Transport  link.RelayTransport // optional relay transport override (nil uses default relayssh client)

	// OnData, when set, is called with each non-empty chunk read from the
	// dialed connection. The slice is owned by the callback (not reused by the
	// bridge). Returning false signals that the consumer port is gone and stops
	// the session cleanly.
	OnData func(chunk []byte) bool

	// OnClose, when set, is called ONCE after the dialed session exits,
	// guaranteed strictly after the last OnData call.
	OnClose func(err error)

	// OnRoute, when set, is called with the live session's route each time it is
	// set or changes (initial race, resume reattach, background upgrade). It must
	// not block; the Session records the latest route before forwarding.
	OnRoute func(link.Route)

	// OnLink, when set, is called with the resume transport's link state each
	// time it changes: false while it is detached and redialing, true again on
	// reattach. The session survives a detached link (the engine buffers the
	// app's bytes and replays them), so a GUI renders this as "reconnecting",
	// not "lost". It must not block; the Session records the latest state before
	// forwarding.
	OnLink func(up bool)

	// OnReconnect, when set, is called with the resume engine's reattach
	// progress while the session's transport is detached ("dial", "reattach",
	// "backoff"), and with a zero ReconnectStatus once reattached. It must not
	// block.
	OnReconnect func(link.ReconnectStatus)
}

// newTransport builds the relay transport. It is a seam so a test can inject a
// fake relay; production always uses the in-process client, which draws its
// connection from the process-wide relayssh.DefaultRelayPool — so every Session
// (every tunn_dial_start terminal open) for the same relay/identity/pin shares
// one warm relay *ssh.Client instead of dialing a new TCP + SSH connection
// apiece.
var newTransport = func(cfg Config) link.RelayTransport {
	return relayssh.NewRelayClient(relayssh.RelayClientConfig{
		Relay: cfg.Relay, User: cfg.User, Target: cfg.Target, Port: cfg.Port,
		Signer: cfg.Signer, HostKey: cfg.HostKey, HostKeyPin: cfg.HostKeyPin,
	})
}

// Session is a running in-process dial session.
type Session struct {
	cfg       dial.Config
	stdin     *byteQueue
	stdout    *stdoutWriter
	probeCh   chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once

	mu sync.Mutex
	// route is the live session's most recent route; hasRoute distinguishes "no
	// route chosen yet" (a session still racing) from a zero Route.
	route    link.Route
	hasRoute bool
	// linkUp is the resume transport's latest state for the live session;
	// hasLink distinguishes "no session has reported yet" (unknown, so status
	// events omit it) from a detached link.
	linkUp  bool
	hasLink bool
	// onLink is the caller's Config.OnLink, forwarded to after the state is
	// cached. Nil when the caller does not want it.
	onLink  func(up bool)
	onClose func(err error)
}

// Start launches dial.Dial against an in-process byte stream and returns the
// running Session. Call Close to stop it. quic-go's buffer-size advisory (which
// the kernel's rmem_max can force even on a plain *net.UDPConn) is silenced
// unless TUNN_DEBUG is true, so the embedding GUI's stderr stays clean.
func Start(cfg Config) (*Session, error) {
	device.QuietStdLog()
	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}
	ctx, cancel := context.WithCancel(context.Background())
	q := newByteQueue(maxWriteBuf)
	probeCh := make(chan struct{}, 1)
	s := &Session{
		stdin:   q,
		stdout:  &stdoutWriter{onData: cfg.OnData, cancel: cancel},
		probeCh: probeCh,
		ctx:     ctx,
		cancel:  cancel,
		onLink:  cfg.OnLink,
		onClose: cfg.OnClose,
	}
	onRoute := cfg.OnRoute
	tr := cfg.Transport
	if tr == nil {
		tr = newTransport(cfg)
	}
	s.cfg = dial.Config{
		Relay:          cfg.Relay,
		Target:         cfg.Target,
		Port:           cfg.Port,
		Room:           cfg.Room,
		Cache:          cfg.Cache,
		Log:            logw,
		RelayTransport: tr,
		OnRoute: func(rt link.Route) {
			s.mu.Lock()
			s.route = rt
			s.hasRoute = true
			s.mu.Unlock()
			if onRoute != nil {
				onRoute(rt)
			}
		},
		OnLink:      s.recordLink,
		OnReconnect: cfg.OnReconnect,
		Probe:       probeCh,
	}
	device.ApplyDialEnv(&s.cfg, "", "")
	s.wg.Add(1)
	go s.run()
	return s, nil
}

func (s *Session) run() {
	defer s.wg.Done()
	err := s.runConn()
	_ = s.stdin.Close()
	if s.onClose != nil {
		s.onClose(err)
	}
}

func (s *Session) runConn() error {
	conn, err := dial.Dial(s.ctx, s.cfg)
	if err != nil {
		return err
	}
	stopClose := context.AfterFunc(s.ctx, func() { _ = conn.Close() })
	defer stopClose()
	defer conn.Close()

	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		_, _ = io.Copy(conn, s.stdin)
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()

	_, err = io.Copy(s.stdout, conn)
	_ = s.stdin.Close()
	_ = conn.Close()
	<-writeDone
	if err != nil && s.ctx.Err() != nil && !errors.Is(err, errConsumerClosed) {
		return s.ctx.Err()
	}
	return err
}

// Write enqueues bytes to be forwarded into the dialed connection without
// blocking. It copies p before returning, so callers may reuse or free p
// immediately. Returns ErrWriteBufferFull if the session's bounded buffer is
// full, or io.ErrClosedPipe if the session or its write side is closed.
func (s *Session) Write(p []byte) error {
	return s.stdin.Write(p)
}

// CloseWrite signals EOF on the session's write side after all already-queued
// bytes are drained to the dialed connection. It is idempotent.
func (s *Session) CloseWrite() error {
	return s.stdin.CloseWrite()
}

// Probe triggers an immediate liveness probe of the live resume transport (if
// any) and marks the dial runner's UDP socket for rebinding on the next redial.
// Safe to call concurrently and strictly non-blocking.
func (s *Session) Probe() {
	select {
	case s.probeCh <- struct{}{}:
	default:
	}
}

// Route returns the most recent route the live session settled on and whether a
// route has been chosen yet. Before the first winner the second result is false
// (the caller reports "pending").
func (s *Session) Route() (link.Route, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.route, s.hasRoute
}

// Link returns the resume transport's latest state for the live session and
// whether the engine has reported one yet. The second result is false until a
// session has come up and reported its state, so a caller omits the field
// rather than guessing.
func (s *Session) Link() (up bool, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.linkUp, s.hasLink
}

// recordLink caches a link-state report from the dial engine and forwards it to
// the caller's Config.OnLink, if any.
func (s *Session) recordLink(up bool) {
	s.mu.Lock()
	s.linkUp = up
	s.hasLink = true
	onLink := s.onLink
	s.mu.Unlock()
	if onLink != nil {
		onLink(up)
	}
}

// Close cancels the dial engine, closes the write queue, and waits for the
// session and OnClose to finish. It is idempotent.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		_ = s.stdin.Close()
	})
	s.wg.Wait()
	return nil
}

// stdoutWriter adapts Config.OnData to an io.Writer.
type stdoutWriter struct {
	onData func([]byte) bool
	cancel context.CancelFunc
}

func (w *stdoutWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.onData == nil {
		return len(p), nil
	}
	chunk := make([]byte, len(p))
	copy(chunk, p)
	if !w.onData(chunk) {
		w.cancel()
		return 0, errConsumerClosed
	}
	return len(p), nil
}

// byteQueue is a goroutine-safe bounded FIFO byte buffer whose Write never
// blocks and whose Read blocks until bytes arrive or EOF/close is signaled.
type byteQueue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	chunks  [][]byte
	size    int
	maxSize int
	eof     bool
	closed  bool
}

func newByteQueue(maxSize int) *byteQueue {
	q := &byteQueue{maxSize: maxSize}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *byteQueue) Write(p []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.eof {
		return io.ErrClosedPipe
	}
	if len(p) == 0 {
		return nil
	}
	if len(p) > q.maxSize-q.size {
		return ErrWriteBufferFull
	}
	cp := make([]byte, len(p))
	copy(cp, p)
	q.chunks = append(q.chunks, cp)
	q.size += len(cp)
	q.cond.Signal()
	return nil
}

func (q *byteQueue) Read(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.chunks) == 0 && !q.eof && !q.closed {
		q.cond.Wait()
	}
	if q.closed || len(q.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, q.chunks[0])
	if n == len(q.chunks[0]) {
		q.chunks[0] = nil
		q.chunks = q.chunks[1:]
		if len(q.chunks) == 0 {
			q.chunks = nil
		}
	} else {
		q.chunks[0] = q.chunks[0][n:]
	}
	q.size -= n
	return n, nil
}

func (q *byteQueue) CloseWrite() error {
	q.mu.Lock()
	q.eof = true
	q.cond.Broadcast()
	q.mu.Unlock()
	return nil
}

func (q *byteQueue) Close() error {
	q.mu.Lock()
	q.closed = true
	q.chunks = nil
	q.size = 0
	q.cond.Broadcast()
	q.mu.Unlock()
	return nil
}
