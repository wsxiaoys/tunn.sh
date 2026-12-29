package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/expose"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

const (
	exposeUser                  = "expose"
	exposeDefaultBindPort       = 80
	exposeResponseHeaderTimeout = 30 * time.Second
	exposeIdleConnTimeout       = 90 * time.Second
	exposeAccessLogBuffer       = 256
)

// exposeGraceWindow is how long a pending tcpip-forward waits for an expose@
// session channel (where flags like --auth and --preserve-host arrive) before
// activating automatically with defaults for `ssh -N -R ... expose@tunn.sh`.
// Mutable in tests for fast deterministic verification.
var exposeGraceWindow = 500 * time.Millisecond

// exposeSessionForwardWait is how long an expose@ session waits for a pipelined
// tcpip-forward request to arrive when the session goroutine is scheduled
// before handleExposeTCPIPForward enters. Mutable in tests for fast
// deterministic verification.
var exposeSessionForwardWait = 500 * time.Millisecond

// exposeSessionInFlightTimeout bounds how long an expose@ session waits for
// already-received in-flight tcpip-forward requests (e.g. slow cross-region
// Store.Lookup + Expose.Register) to finish. Mutable in tests.
var exposeSessionInFlightTimeout = 15 * time.Second

// exposeBeforeRegisterHook is an optional test hook invoked right before
// s.Expose.Register in handleExposeTCPIPForward. Always nil in production.
var exposeBeforeRegisterHook func(roomID, bindName string)

func (s *Server) getExposeGraceWindow() time.Duration {
	if s.exposeGraceWindow > 0 {
		return s.exposeGraceWindow
	}
	return exposeGraceWindow
}

func (s *Server) getExposeSessionForwardWait() time.Duration {
	if d := time.Duration(s.exposeSessionForwardWait.Load()); d > 0 {
		return d
	}
	return exposeSessionForwardWait
}

func (s *Server) setExposeSessionForwardWait(d time.Duration) {
	s.exposeSessionForwardWait.Store(int64(d))
}

func (s *Server) getExposeBeforeRegisterHook() func(roomID, bindName string) {
	if p := s.exposeBeforeRegisterHook.Load(); p != nil {
		return *p
	}
	return exposeBeforeRegisterHook
}

func (s *Server) setExposeBeforeRegisterHook(fn func(roomID, bindName string)) {
	if fn == nil {
		s.exposeBeforeRegisterHook.Store(nil)
		return
	}
	s.exposeBeforeRegisterHook.Store(&fn)
}

var exposeOriginPort atomic.Uint32

func nextExposeOriginPort() uint32 {
	return 10000 + (exposeOriginPort.Add(1) % 50000)
}

func normalizeExposeDomain(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
	return strings.Trim(d, ".")
}

// RFC 4254 Section 7.1 global request payloads for tcpip-forward and
// cancel-tcpip-forward.
type tcpipForwardRequest struct {
	BindAddr string
	BindPort uint32
}

type tcpipForwardReply struct {
	BindPort uint32
}

// RFC 4254 Section 7.2 channel open payload for forwarded-tcpip.
type forwardedTCPIPData struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

type exposeConnCtxKey struct{}

type exposeForwardKey struct {
	bindAddr string
	bindPort uint32
}

type exposeSessionOpts struct {
	preserveHost bool
	authUser     string
	authPass     string
	ttl          time.Duration
}

type exposeForwardEntry struct {
	key       exposeForwardKey
	bindAddr  string // original BindAddr from tcpip-forward (verbatim for forwarded-tcpip)
	bindPort  uint32 // effective BindPort returned to client (80 if 0 was requested)
	route     *expose.Route
	transport *http.Transport
}

// exposeConnState tracks all reverse-forwarded expose routes, session options,
// shared rate limiter, and lifecycle timers for a single SSH connection.
type exposeConnState struct {
	sshConn *gossh.ServerConn
	connCtx context.Context
	limiter *mesh.RateLimiter

	doneCh     chan struct{}
	ttlExpired atomic.Bool

	mu                 sync.Mutex
	closed             bool
	sessionSeen        bool
	sessionAttached    bool
	activated          bool
	inFlightForwards   int
	seenForwardAttempt bool
	stateCh            chan struct{}
	opts               exposeSessionOpts
	graceTimer         *time.Timer
	ttlTimer           *time.Timer
	logCh              chan expose.AccessLogEntry
	dynamicCh          chan string
	forwards           map[exposeForwardKey]*exposeForwardEntry
	pendingLabels      map[string]struct{}
	order              []exposeForwardKey
}

// stateChanLocked returns the current broadcast channel for exposeConnState
// transitions. Caller must hold st.mu.
func (st *exposeConnState) stateChanLocked() <-chan struct{} {
	if st.stateCh == nil {
		st.stateCh = make(chan struct{})
	}
	return st.stateCh
}

// notifyStateLocked wakes all waiters observing exposeConnState transitions.
// Caller must hold st.mu.
func (st *exposeConnState) notifyStateLocked() {
	if st.stateCh != nil {
		close(st.stateCh)
		st.stateCh = nil
	}
}

func (st *exposeConnState) routeConfigLocked() expose.RouteConfig {
	cfg := expose.RouteConfig{
		PreserveHost:  st.opts.preserveHost,
		BasicAuthUser: st.opts.authUser,
		BasicAuthPass: st.opts.authPass,
	}
	if ch := st.logCh; ch != nil {
		cfg.OnAccess = func(entry expose.AccessLogEntry) {
			select {
			case ch <- entry:
			default:
			}
		}
	}
	return cfg
}

func (st *exposeConnState) removeOrderLocked(k exposeForwardKey) {
	for i, cur := range st.order {
		if cur == k {
			st.order = append(st.order[:i], st.order[i+1:]...)
			return
		}
	}
}

func getExposeConnState(ctx context.Context) *exposeConnState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(exposeConnCtxKey{}).(*exposeConnState)
	return st
}

func (s *Server) getOrCreateExposeConnState(ctx ssh.Context, sshConn *gossh.ServerConn) *exposeConnState {
	ctx.Lock()
	defer ctx.Unlock()
	if st, ok := ctx.Value(exposeConnCtxKey{}).(*exposeConnState); ok && st != nil {
		return st
	}
	st := &exposeConnState{
		sshConn:       sshConn,
		connCtx:       ctx,
		limiter:       s.newExposeLimiter(),
		doneCh:        make(chan struct{}),
		forwards:      make(map[exposeForwardKey]*exposeForwardEntry),
		pendingLabels: make(map[string]struct{}),
	}
	ctx.SetValue(exposeConnCtxKey{}, st)
	go func() {
		<-ctx.Done()
		s.cleanupExposeConn(st)
	}()
	return st
}

func (s *Server) newExposeLimiter() *mesh.RateLimiter {
	if s.Mesh == nil || s.Mesh.NodeRate <= 0 {
		return nil
	}
	burst := s.Mesh.NodeBurst
	if burst <= 0 {
		burst = mesh.DefaultNodeBurst
	}
	return mesh.NewRateLimiter(s.Mesh.NodeRate, burst).WithMetrics(s.metrics)
}

// exposeBindName extracts the required route name from an OpenSSH tcpip-forward
// BindAddr. Standard loopback/wildcard addresses map to "" and are rejected
// with expose.ErrInvalidName.
func exposeBindName(bindAddr string) string {
	switch strings.ToLower(strings.TrimSpace(bindAddr)) {
	case "", "localhost", "127.0.0.1", "0.0.0.0", "::":
		return ""
	default:
		return bindAddr
	}
}

// handleExposeTCPIPForward handles virtual OpenSSH `tcpip-forward` global
// requests for `expose@tunn.sh` without opening any OS listening socket.
func (s *Server) handleExposeTCPIPForward(ctx ssh.Context, _ *ssh.Server, req *gossh.Request) (bool, []byte) {
	if s.shutdownCtx != nil && s.shutdownCtx.Err() != nil {
		return false, nil
	}
	if s.ExposeDomain == "" || s.Expose == nil {
		s.metrics.IncExposeRejected("disabled")
		return false, nil
	}
	if ctx.User() != exposeUser {
		s.metrics.IncExposeRejected("auth")
		return false, nil
	}
	key := contextKey(ctx)
	if key == "" {
		s.metrics.IncExposeRejected("auth")
		return false, nil
	}
	sshConn, ok := ctx.Value(ssh.ContextKeyConn).(*gossh.ServerConn)
	if !ok || sshConn == nil {
		return false, nil
	}

	// Claim connection state and record this in-flight forward attempt before
	// any blocking I/O (Store.Lookup / Expose.Register) so a concurrently
	// pipelined expose@ session waits instead of seeing an empty st.forwards.
	st := s.getOrCreateExposeConnState(ctx, sshConn)
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return false, nil
	}
	st.inFlightForwards++
	st.seenForwardAttempt = true
	st.notifyStateLocked()
	st.mu.Unlock()

	inFlightDone := false
	defer func() {
		if !inFlightDone {
			st.mu.Lock()
			st.inFlightForwards--
			st.notifyStateLocked()
			st.mu.Unlock()
		}
	}()

	res, ok, err := s.Mesh.Store.Lookup(key)
	if err != nil {
		slog.Warn("expose tcpip-forward store lookup failed", "err", err)
		return false, nil
	}
	if !ok {
		s.metrics.IncExposeRejected("auth")
		return false, nil
	}
	if !expose.MemberAllowed(res, ok, res.Room.ID) {
		s.metrics.IncExposeRejected("restricted")
		return false, nil
	}

	var reqPayload tcpipForwardRequest
	if err := gossh.Unmarshal(req.Payload, &reqPayload); err != nil {
		slog.Warn("expose tcpip-forward bad payload", "err", err)
		return false, nil
	}
	if reqPayload.BindPort > 65535 {
		s.metrics.IncExposeRejected("invalid_name")
		return false, nil
	}
	replyPort := reqPayload.BindPort
	if replyPort == 0 {
		replyPort = exposeDefaultBindPort
	}
	fwdKey := exposeForwardKey{bindAddr: reqPayload.BindAddr, bindPort: replyPort}
	bindName := exposeBindName(reqPayload.BindAddr)
	targetLabel, labelErr := s.Expose.BuildHostLabel(res.Room.ID, bindName)

	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return false, nil
	}
	if labelErr != nil {
		st.mu.Unlock()
		switch {
		case errors.Is(labelErr, expose.ErrInvalidName), errors.Is(labelErr, expose.ErrInvalidRoomID):
			s.metrics.IncExposeRejected("invalid_name")
		}
		slog.Info("expose tcpip-forward rejected", "room", res.Room.ID, "bind", reqPayload.BindAddr, "err", labelErr)
		return false, nil
	}
	if _, dup := st.forwards[fwdKey]; dup {
		st.mu.Unlock()
		s.metrics.IncExposeRejected("conflict")
		slog.Info("expose tcpip-forward rejected", "room", res.Room.ID, "bind", reqPayload.BindAddr, "err", expose.ErrConflict)
		return false, nil
	}
	if _, busy := st.pendingLabels[targetLabel]; busy {
		st.mu.Unlock()
		s.metrics.IncExposeRejected("conflict")
		slog.Info("expose tcpip-forward rejected", "room", res.Room.ID, "bind", reqPayload.BindAddr, "err", expose.ErrConflict)
		return false, nil
	}
	for _, entry := range st.forwards {
		if entry.route != nil && entry.route.HostLabel == targetLabel {
			st.mu.Unlock()
			s.metrics.IncExposeRejected("conflict")
			slog.Info("expose tcpip-forward rejected", "room", res.Room.ID, "bind", reqPayload.BindAddr, "err", expose.ErrConflict)
			return false, nil
		}
	}
	st.pendingLabels[targetLabel] = struct{}{}
	alreadyActivated := st.activated
	initCfg := st.routeConfigLocked()
	st.mu.Unlock()

	pendingLabelCleared := false
	defer func() {
		if !pendingLabelCleared {
			st.mu.Lock()
			delete(st.pendingLabels, targetLabel)
			st.mu.Unlock()
		}
	}()

	tr := s.newExposeTransport(ctx, sshConn, st.limiter, reqPayload.BindAddr, replyPort)
	var revoked atomic.Bool
	onClose := func() {
		revoked.Store(true)
		tr.CloseIdleConnections()
		var shouldClose bool
		st.mu.Lock()
		if cur, exists := st.forwards[fwdKey]; exists && cur.transport == tr {
			delete(st.forwards, fwdKey)
			st.removeOrderLocked(fwdKey)
			shouldClose = len(st.forwards) == 0 && len(st.pendingLabels) == 0
		}
		st.mu.Unlock()
		if shouldClose {
			// Close the SSH connection off the notifying goroutine so revocation
			// or lease eviction never stalls on a slow peer.
			go func() { _ = sshConn.Close() }()
		}
	}

	if fn := s.getExposeBeforeRegisterHook(); fn != nil {
		fn(res.Room.ID, bindName)
	}

	rt, err := s.Expose.Register(expose.RegisterParams{
		RoomID:    res.Room.ID,
		Name:      bindName,
		MemberKey: key,
		Transport: tr,
		OnClose:   onClose,
		Pending:   !alreadyActivated,
		Config:    initCfg,
	})
	if err != nil {
		tr.CloseIdleConnections()
		switch {
		case errors.Is(err, expose.ErrConflict):
			s.metrics.IncExposeRejected("conflict")
		case errors.Is(err, expose.ErrInvalidName), errors.Is(err, expose.ErrInvalidRoomID):
			s.metrics.IncExposeRejected("invalid_name")
		}
		slog.Info("expose tcpip-forward rejected", "room", res.Room.ID, "bind", reqPayload.BindAddr, "err", err)
		return false, nil
	}

	st.mu.Lock()
	delete(st.pendingLabels, targetLabel)
	pendingLabelCleared = true
	if st.closed || revoked.Load() {
		shouldClose := !st.closed && revoked.Load() && len(st.forwards) == 0 && len(st.pendingLabels) == 0
		st.mu.Unlock()
		s.Expose.UnregisterRoute(rt)
		tr.CloseIdleConnections()
		if shouldClose {
			go func() { _ = sshConn.Close() }()
		}
		return false, nil
	}
	// If the session activated concurrently while Register was acquiring a
	// Redis lease, apply the finalized session config and activate immediately.
	if !alreadyActivated && st.activated {
		cfg := st.routeConfigLocked()
		s.Expose.Activate(rt, &cfg)
	}
	entry := &exposeForwardEntry{
		key:       fwdKey,
		bindAddr:  reqPayload.BindAddr,
		bindPort:  replyPort,
		route:     rt,
		transport: tr,
	}
	st.forwards[fwdKey] = entry
	st.order = append(st.order, fwdKey)

	if !st.activated && !st.sessionSeen {
		if st.graceTimer != nil {
			st.graceTimer.Stop()
		}
		st.graceTimer = time.AfterFunc(s.getExposeGraceWindow(), func() {
			s.activateExposeDefaults(st)
		})
	}
	if st.sessionAttached && st.dynamicCh != nil {
		select {
		case st.dynamicCh <- rt.HostLabel:
		default:
		}
	}
	st.inFlightForwards--
	inFlightDone = true
	st.notifyStateLocked()
	st.mu.Unlock()

	slog.Info("expose forward registered", "host", rt.HostLabel, "room", res.Room.ID, "port", replyPort, "pending", !rt.Active())
	return true, gossh.Marshal(&tcpipForwardReply{BindPort: replyPort})
}

// handleExposeCancelTCPIPForward handles OpenSSH `cancel-tcpip-forward` global
// requests by unregistering the matching route and closing its idle transport
// connections.
func (s *Server) handleExposeCancelTCPIPForward(ctx ssh.Context, _ *ssh.Server, req *gossh.Request) (bool, []byte) {
	var reqPayload tcpipForwardRequest
	if err := gossh.Unmarshal(req.Payload, &reqPayload); err != nil {
		return false, nil
	}
	st := getExposeConnState(ctx)
	if st == nil {
		return false, nil
	}
	fwdKey := exposeForwardKey{bindAddr: reqPayload.BindAddr, bindPort: reqPayload.BindPort}

	st.mu.Lock()
	entry, ok := st.forwards[fwdKey]
	if !ok {
		st.mu.Unlock()
		return false, nil
	}
	delete(st.forwards, fwdKey)
	st.removeOrderLocked(fwdKey)
	if len(st.forwards) == 0 && st.graceTimer != nil {
		st.graceTimer.Stop()
		st.graceTimer = nil
	}
	st.mu.Unlock()

	if s.Expose != nil {
		s.Expose.UnregisterRoute(entry.route)
	}
	entry.transport.CloseIdleConnections()
	slog.Info("expose forward canceled", "host", entry.route.HostLabel, "room", entry.route.RoomID)
	return true, nil
}

// activateExposeDefaults activates pending routes with default options when no
// session channel arrives within exposeGraceWindow (e.g. `ssh -N -R ...`).
func (s *Server) activateExposeDefaults(st *exposeConnState) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || st.sessionSeen || st.activated {
		return
	}
	st.graceTimer = nil
	st.activated = true
	for _, k := range st.order {
		if entry, ok := st.forwards[k]; ok {
			s.Expose.Activate(entry.route, nil)
		}
	}
}

func (s *Server) expireExposeConn(st *exposeConnState) {
	st.ttlExpired.Store(true)
	s.cleanupExposeConn(st)
	// Ensure the underlying SSH connection closes even if the client is not
	// reading the session channel.
	time.AfterFunc(100*time.Millisecond, func() {
		if st.sshConn != nil {
			_ = st.sshConn.Close()
		}
	})
}

func (s *Server) cleanupExposeConn(st *exposeConnState) {
	if st == nil {
		return
	}
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.closed = true
	if st.graceTimer != nil {
		st.graceTimer.Stop()
		st.graceTimer = nil
	}
	if st.ttlTimer != nil {
		st.ttlTimer.Stop()
		st.ttlTimer = nil
	}
	entries := make([]*exposeForwardEntry, 0, len(st.forwards))
	for _, k := range st.order {
		if entry, ok := st.forwards[k]; ok {
			entries = append(entries, entry)
		}
	}
	st.forwards = nil
	st.order = nil
	st.notifyStateLocked()
	close(st.doneCh)
	st.mu.Unlock()

	for _, entry := range entries {
		if s.Expose != nil {
			s.Expose.UnregisterRoute(entry.route)
		}
		entry.transport.CloseIdleConnections()
	}
}

// newExposeTransport creates an http.Transport whose DialContext opens
// `forwarded-tcpip` channels over sshConn, bounded by mesh.MaxNodeDataStreams
// and shaped by the shared per-connection RateLimiter.
func (s *Server) newExposeTransport(connCtx context.Context, sshConn *gossh.ServerConn, lim *mesh.RateLimiter, bindAddr string, bindPort uint32) *http.Transport {
	return &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			if err := dialCtx.Err(); err != nil {
				return nil, err
			}
			if err := connCtx.Err(); err != nil {
				return nil, err
			}
			originPort := nextExposeOriginPort()
			payload := gossh.Marshal(&forwardedTCPIPData{
				DestAddr:   bindAddr,
				DestPort:   bindPort,
				OriginAddr: "127.0.0.1",
				OriginPort: originPort,
			})
			type openRes struct {
				ch   gossh.Channel
				reqs <-chan *gossh.Request
				err  error
			}
			resCh := make(chan openRes, 1)
			go func() {
				ch, reqs, err := sshConn.OpenChannel("forwarded-tcpip", payload)
				resCh <- openRes{ch: ch, reqs: reqs, err: err}
			}()
			var res openRes
			select {
			case res = <-resCh:
			case <-dialCtx.Done():
				go func() {
					if late := <-resCh; late.err == nil && late.ch != nil {
						if late.reqs != nil {
							go gossh.DiscardRequests(late.reqs)
						}
						_ = late.ch.Close()
					}
				}()
				return nil, dialCtx.Err()
			case <-connCtx.Done():
				go func() {
					if late := <-resCh; late.err == nil && late.ch != nil {
						if late.reqs != nil {
							go gossh.DiscardRequests(late.reqs)
						}
						_ = late.ch.Close()
					}
				}()
				return nil, connCtx.Err()
			}
			if res.err != nil {
				return nil, res.err
			}
			if err := dialCtx.Err(); err != nil {
				if res.reqs != nil {
					go gossh.DiscardRequests(res.reqs)
				}
				_ = res.ch.Close()
				return nil, err
			}
			go gossh.DiscardRequests(res.reqs)
			var conn net.Conn = &sshChannelConn{
				Channel:    res.ch,
				localAddr:  &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(originPort)},
				remoteAddr: sshConn.RemoteAddr(),
			}
			if lim != nil {
				// Use connCtx (not dialCtx) so pooled Keep-Alive connections
				// outlive the first HTTP request that dialed them.
				conn = lim.WrapConn(connCtx, conn)
			}
			return conn, nil
		},
		MaxConnsPerHost:       mesh.MaxNodeDataStreams,
		MaxIdleConns:          mesh.MaxNodeDataStreams,
		MaxIdleConnsPerHost:   mesh.MaxNodeDataStreams,
		IdleConnTimeout:       exposeIdleConnTimeout,
		ResponseHeaderTimeout: exposeResponseHeaderTimeout,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
	}
}

// sshChannelConn adapts a gossh.Channel to net.Conn for http.Transport.
type sshChannelConn struct {
	gossh.Channel
	localAddr  net.Addr
	remoteAddr net.Addr
}

func (c *sshChannelConn) LocalAddr() net.Addr {
	if c.localAddr != nil {
		return c.localAddr
	}
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}

func (c *sshChannelConn) RemoteAddr() net.Addr {
	if c.remoteAddr != nil {
		return c.remoteAddr
	}
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}

func (*sshChannelConn) SetDeadline(time.Time) error      { return nil }
func (*sshChannelConn) SetReadDeadline(time.Time) error  { return nil }
func (*sshChannelConn) SetWriteDeadline(time.Time) error { return nil }

// ── expose@ session UX ─────────────────────────────────────────────────────

func (s *Server) exposeTarget() string {
	host := s.Public.Host
	if host == "" {
		host = "tunn.sh"
	}
	return exposeUser + "@" + host
}

func (s *Server) writeExposeUsage(w io.Writer, nl string) {
	target := s.exposeTarget()
	lines := []string{
		"tunn.sh — expose a local HTTP service over ssh -R.",
		"",
		"Usage:",
		"  ssh -R <name>:80:127.0.0.1:<port> " + target + " [-- <flags>]",
		"  ssh -N -R <name>:80:127.0.0.1:<port> " + target,
		"",
		"Route <name> is required (1..54 chars of a-z, 0-9, -); assigned URLs have",
		"the form https://<name>-<suffix>.<expose-domain>.",
		"",
		"Flags:",
		"  --preserve-host      forward the public Host header instead of localhost",
		"  --auth user:pass     require HTTP Basic Auth",
		"  --ttl <duration>     automatically close the tunnel after duration (e.g. 2h, 30m)",
	}
	for _, line := range lines {
		fmt.Fprintf(w, "%s%s", line, nl)
	}
}

func parseExposeSessionArgs(args []string) (opts exposeSessionOpts, showHelp bool, err error) {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	var seenAuth, seenTTL bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "help" || arg == "-h" || arg == "--help":
			return exposeSessionOpts{}, true, nil
		case arg == "--preserve-host":
			opts.preserveHost = true
		case arg == "--auth" || strings.HasPrefix(arg, "--auth="):
			if seenAuth {
				return exposeSessionOpts{}, false, errors.New("--auth specified more than once")
			}
			var val string
			if strings.HasPrefix(arg, "--auth=") {
				val = strings.TrimPrefix(arg, "--auth=")
			} else {
				i++
				if i >= len(args) {
					return exposeSessionOpts{}, false, errors.New("--auth requires a user:pass value")
				}
				val = args[i]
			}
			user, pass, ok := strings.Cut(val, ":")
			if !ok || user == "" || pass == "" {
				return exposeSessionOpts{}, false, errors.New("--auth must be in non-empty user:pass format")
			}
			opts.authUser = user
			opts.authPass = pass
			seenAuth = true
		case arg == "--ttl" || strings.HasPrefix(arg, "--ttl="):
			if seenTTL {
				return exposeSessionOpts{}, false, errors.New("--ttl specified more than once")
			}
			var val string
			if strings.HasPrefix(arg, "--ttl=") {
				val = strings.TrimPrefix(arg, "--ttl=")
			} else {
				i++
				if i >= len(args) {
					return exposeSessionOpts{}, false, errors.New("--ttl requires a duration value")
				}
				val = args[i]
			}
			d, derr := time.ParseDuration(val)
			if derr != nil || d <= 0 {
				return exposeSessionOpts{}, false, fmt.Errorf("invalid --ttl duration %q (must be > 0)", val)
			}
			opts.ttl = d
			seenTTL = true
		default:
			return exposeSessionOpts{}, false, fmt.Errorf("unknown argument %q", arg)
		}
	}
	return opts, false, nil
}

type exposeWaitResult int

const (
	exposeWaitReady       exposeWaitResult = iota // caller holds st.mu
	exposeWaitDone                                // st.doneCh closed
	exposeWaitCtxCanceled                         // session context canceled
	exposeWaitShutdown                            // server shutting down
	exposeWaitTimeout                             // safety ceiling exceeded while waiting for in-flight forward
)

// waitExposeInitialForwards coordinates an expose@ session with concurrently
// pipelined tcpip-forward requests:
//   - While any tcpip-forward is in flight (Store.Lookup / Expose.Register),
//     wait until all in-flight forwards complete (bounded by ctx, st.doneCh,
//     server shutdown, and exposeSessionInFlightTimeout).
//   - If no forward has arrived or been attempted yet, wait up to
//     exposeSessionForwardWait in case the session goroutine was scheduled
//     ahead of handleExposeTCPIPForward; stop that timer as soon as a forward
//     arrives.
//   - If a forward attempt already finished and failed (seenForwardAttempt &&
//     inFlightForwards == 0 && len(forwards) == 0), return immediately.
//
// When exposeWaitReady is returned, st.mu is held by the caller. For all other
// results, st.mu is not held.
func (s *Server) waitExposeInitialForwards(ctx context.Context, st *exposeConnState) exposeWaitResult {
	shutdown := s.lifecycleContext()

	var (
		arrivalTimer   *time.Timer
		arrivalC       <-chan time.Time
		arrivalExpired bool

		inFlightTimer *time.Timer
		inFlightC     <-chan time.Time
	)
	stopArrival := func() {
		if arrivalTimer != nil {
			arrivalTimer.Stop()
			arrivalTimer = nil
			arrivalC = nil
		}
	}
	stopInFlight := func() {
		if inFlightTimer != nil {
			inFlightTimer.Stop()
			inFlightTimer = nil
			inFlightC = nil
		}
	}
	defer stopArrival()
	defer stopInFlight()

	for {
		st.mu.Lock()
		if st.closed {
			return exposeWaitReady
		}
		if st.inFlightForwards > 0 {
			stopArrival()
			if inFlightTimer == nil && exposeSessionInFlightTimeout > 0 {
				inFlightTimer = time.NewTimer(exposeSessionInFlightTimeout)
				inFlightC = inFlightTimer.C
			}
		} else if len(st.forwards) > 0 || st.seenForwardAttempt || arrivalExpired || s.getExposeSessionForwardWait() <= 0 {
			return exposeWaitReady
		} else if arrivalTimer == nil {
			arrivalTimer = time.NewTimer(s.getExposeSessionForwardWait())
			arrivalC = arrivalTimer.C
		}
		ch := st.stateChanLocked()
		st.mu.Unlock()

		select {
		case <-ch:
		case <-arrivalC:
			stopArrival()
			arrivalExpired = true
		case <-inFlightC:
			slog.Warn("expose session timed out waiting for in-flight tcpip-forward")
			return exposeWaitTimeout
		case <-st.doneCh:
			return exposeWaitDone
		case <-ctx.Done():
			return exposeWaitCtxCanceled
		case <-shutdown.Done():
			return exposeWaitShutdown
		}
	}
}

// handleExposeSession serves SSH sessions for `expose@tunn.sh`: parses optional
// flags, activates pending `-R` forwards immediately, prints assigned URLs, and
// streams compact access log lines until Ctrl-C, TTL expiry, or disconnect.
// Never launches the Room TUI.
func (s *Server) handleExposeSession(sess ssh.Session, res store.LookupResult, ok bool) {
	nl := sessionNewline(sess)
	_, _, isPty := sess.Pty()

	// Claim (or create) the connection state first and cancel any -N
	// auto-activation timer so invalid flags or early errors always record
	// st.closed = true even if the session arrives before tcpip-forward.
	var st *exposeConnState
	if sshConn, ok := sess.Context().Value(ssh.ContextKeyConn).(*gossh.ServerConn); ok && sshConn != nil {
		st = s.getOrCreateExposeConnState(sess.Context(), sshConn)
	} else {
		st = getExposeConnState(sess.Context())
	}
	if st != nil {
		st.mu.Lock()
		if st.sessionAttached {
			st.mu.Unlock()
			fmt.Fprintf(sess.Stderr(), "tunn.sh: an expose session is already active on this connection%s", nl)
			_ = sess.Exit(1)
			return
		}
		st.sessionSeen = true
		if st.graceTimer != nil {
			st.graceTimer.Stop()
			st.graceTimer = nil
		}
		st.mu.Unlock()
	}

	if s.ExposeDomain == "" || s.Expose == nil {
		s.cleanupExposeConn(st)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: public expose is disabled on this server%s", nl)
		_ = sess.Exit(1)
		return
	}
	if !expose.MemberAllowed(res, ok, res.Room.ID) {
		s.cleanupExposeConn(st)
		if !ok {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)%s", nl)
		} else {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: permission denied (restricted nodes cannot expose public routes)%s", nl)
		}
		_ = sess.Exit(1)
		return
	}

	opts, showHelp, err := parseExposeSessionArgs(sess.Command())
	if showHelp {
		s.cleanupExposeConn(st)
		s.writeExposeUsage(sess, nl)
		_ = sess.Exit(0)
		return
	}
	if err != nil {
		s.cleanupExposeConn(st)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v%s%s", err, nl, nl)
		s.writeExposeUsage(sess.Stderr(), nl)
		_ = sess.Exit(2)
		return
	}

	if st == nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no forwarded ports; pass -R <name>:80:127.0.0.1:<port>%s%s", nl, nl)
		s.writeExposeUsage(sess.Stderr(), nl)
		_ = sess.Exit(1)
		return
	}

	switch s.waitExposeInitialForwards(sess.Context(), st) {
	case exposeWaitReady:
		// st.mu is held by caller.
	case exposeWaitDone:
		_ = sess.Exit(0)
		return
	case exposeWaitCtxCanceled:
		return
	case exposeWaitShutdown:
		s.cleanupExposeConn(st)
		_ = sess.Exit(0)
		return
	case exposeWaitTimeout:
		s.cleanupExposeConn(st)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: timed out waiting for forwarded ports%s", nl)
		_ = sess.Exit(1)
		return
	}

	if st.closed {
		st.mu.Unlock()
		_ = sess.Exit(0)
		return
	}
	if st.sessionAttached {
		st.mu.Unlock()
		fmt.Fprintf(sess.Stderr(), "tunn.sh: an expose session is already active on this connection%s", nl)
		_ = sess.Exit(1)
		return
	}
	if len(st.forwards) == 0 {
		st.mu.Unlock()
		s.cleanupExposeConn(st)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no forwarded ports; pass -R <name>:80:127.0.0.1:<port>%s%s", nl, nl)
		s.writeExposeUsage(sess.Stderr(), nl)
		_ = sess.Exit(1)
		return
	}

	logCh := make(chan expose.AccessLogEntry, exposeAccessLogBuffer)
	dynamicCh := make(chan string, 16)
	st.opts = opts
	st.logCh = logCh
	st.dynamicCh = dynamicCh
	st.sessionAttached = true
	st.activated = true
	routeCfg := st.routeConfigLocked()

	labels := make([]string, 0, len(st.order))
	for _, k := range st.order {
		if entry, exists := st.forwards[k]; exists {
			if s.Expose.Activate(entry.route, &routeCfg) {
				labels = append(labels, entry.route.HostLabel)
			}
		}
	}
	if opts.ttl > 0 {
		if st.ttlTimer != nil {
			st.ttlTimer.Stop()
		}
		st.ttlTimer = time.AfterFunc(opts.ttl, func() {
			s.expireExposeConn(st)
		})
	}
	st.mu.Unlock()

	if len(labels) == 0 {
		_ = sess.Exit(1)
		return
	}

	// Print assigned HTTPS URL(s) and active options.
	fmt.Fprintf(sess, "tunn.sh expose active:%s", nl)
	for _, label := range labels {
		fmt.Fprintf(sess, "  https://%s.%s%s", label, s.ExposeDomain, nl)
	}
	var meta []string
	if opts.preserveHost {
		meta = append(meta, "preserve-host")
	}
	if opts.authUser != "" {
		meta = append(meta, "basic-auth")
	}
	if opts.ttl > 0 {
		meta = append(meta, "ttl="+opts.ttl.String())
	}
	if len(meta) > 0 {
		fmt.Fprintf(sess, "  options: %s%s", strings.Join(meta, ", "), nl)
	}
	fmt.Fprintf(sess, "Press Ctrl-C to stop.%s", nl)

	multiRoute := len(labels) > 1

	sigCh := make(chan ssh.Signal, 4)
	sess.Signals(sigCh)

	var ctrlCCh chan struct{}
	if isPty {
		ctrlCCh = make(chan struct{})
		go func() {
			defer close(ctrlCCh)
			var buf [64]byte
			for {
				n, rerr := sess.Read(buf[:])
				for _, b := range buf[:n] {
					if b == 0x03 || b == 0x04 { // Ctrl-C or Ctrl-D
						return
					}
				}
				if rerr != nil {
					return
				}
			}
		}()
	}

	ctx := sess.Context()
	shutdown := s.lifecycleContext()
	for {
		select {
		case entry := <-logCh:
			if _, werr := fmt.Fprintf(sess, "%s%s", formatExposeAccessLog(entry, multiRoute), nl); werr != nil {
				return
			}
		case label := <-dynamicCh:
			multiRoute = true
			if _, werr := fmt.Fprintf(sess, "  https://%s.%s%s", label, s.ExposeDomain, nl); werr != nil {
				return
			}
		case sig := <-sigCh:
			if sig == ssh.SIGINT || sig == ssh.SIGTERM {
				s.cleanupExposeConn(st)
				_ = sess.Exit(0)
				if st.sshConn != nil {
					go func() { _ = st.sshConn.Close() }()
				}
				return
			}
		case <-ctrlCCh:
			s.cleanupExposeConn(st)
			_ = sess.Exit(0)
			if st.sshConn != nil {
				go func() { _ = st.sshConn.Close() }()
			}
			return
		case <-st.doneCh:
			if st.ttlExpired.Load() {
				fmt.Fprintf(sess, "tunn.sh: expose TTL expired; closing tunnel%s", nl)
				_ = sess.Exit(0)
				if st.sshConn != nil {
					go func() { _ = st.sshConn.Close() }()
				}
				return
			}
			_ = sess.Exit(0)
			return
		case <-ctx.Done():
			return
		case <-shutdown.Done():
			s.cleanupExposeConn(st)
			_ = sess.Exit(0)
			return
		}
	}
}

func isExposeLogControlRune(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)
}

// sanitizeExposeLogField neutralizes terminal control characters (ASCII C0
// < 0x20, DEL 0x7f, C1 0x80..0x9f) and invalid UTF-8 bytes so untrusted public
// HTTP request fields cannot inject ANSI/OSC escape sequences or forged lines
// into the expose@ SSH session PTY.
func sanitizeExposeLogField(s string) string {
	clean := true
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || isExposeLogControlRune(r) {
			clean = false
			break
		}
		i += size
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, "\\x%02x", s[i])
			i++
			continue
		}
		if isExposeLogControlRune(r) {
			fmt.Fprintf(&b, "\\x%02x", r)
		} else {
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

func formatExposeAccessLog(entry expose.AccessLogEntry, includeHost bool) string {
	ts := entry.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	dur := entry.Duration
	if dur >= time.Millisecond {
		dur = dur.Round(time.Millisecond)
	} else {
		dur = dur.Round(time.Microsecond)
	}
	method := sanitizeExposeLogField(entry.Method)
	if method == "" {
		method = "-"
	}
	path := sanitizeExposeLogField(entry.Path)
	if path == "" {
		path = "/"
	}
	host := sanitizeExposeLogField(entry.Host)
	if includeHost && host != "" {
		return fmt.Sprintf("%s  %s  %d  %s %s  %s", ts.Format("15:04:05"), host, entry.Status, method, path, dur)
	}
	return fmt.Sprintf("%s  %d  %s %s  %s", ts.Format("15:04:05"), entry.Status, method, path, dur)
}
