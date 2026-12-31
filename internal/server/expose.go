package server

import (
	"context"
	"encoding/json"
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

const maxExposeRejectedLog = 16

type exposeRejectedForward struct {
	code      string // "conflict" | "restricted" | "disabled" | "invalid_name" | "auth"
	bindAddr  string
	bindName  string
	hostLabel string
	ownerKind string
	ownerName string
	url       string
}

type exposeRevokeNotice struct {
	name  string
	by    string
	close bool
}

type exposeForwardEntry struct {
	key       exposeForwardKey
	bindAddr  string // original BindAddr from tcpip-forward (verbatim for forwarded-tcpip)
	bindPort  uint32 // effective BindPort returned to client (80 if 0 was requested)
	route     *expose.Route
	transport *http.Transport
	tracker   *exposeRouteTracker
}

func (e *exposeForwardEntry) teardown() {
	if e == nil {
		return
	}
	if e.tracker != nil {
		e.tracker.teardown()
	} else if e.transport != nil {
		e.transport.CloseIdleConnections()
	}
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
	revokeCh           chan exposeRevokeNotice
	pendingRevokes     []exposeRevokeNotice
	rejected           []exposeRejectedForward
	forwards           map[exposeForwardKey]*exposeForwardEntry
	pendingLabels      map[string]struct{}
	order              []exposeForwardKey
}

func (st *exposeConnState) recordRejectedLocked(rej exposeRejectedForward) {
	if len(st.rejected) < maxExposeRejectedLog {
		st.rejected = append(st.rejected, rej)
	}
}

func resolveExposeMember(room store.Room, memberKey string) (kind, name string) {
	if memberKey == "" {
		return "", ""
	}
	if nd, ok := room.NodeByKey(memberKey); ok {
		return "node", nd.Name
	}
	if dev, ok := room.DeviceByKey(memberKey); ok {
		return "device", dev.Name
	}
	return "", ""
}

func formatExposeActor(kind, name string) string {
	if kind != "" && name != "" {
		return fmt.Sprintf("%s %q", kind, name)
	}
	if name != "" {
		return fmt.Sprintf("%q", name)
	}
	return ""
}

func formatExposeRejected(rej exposeRejectedForward) string {
	switch rej.code {
	case "conflict":
		name := rej.bindName
		if name == "" {
			name = rej.bindAddr
		}
		actor := formatExposeActor(rej.ownerKind, rej.ownerName)
		switch {
		case actor != "" && rej.url != "":
			return fmt.Sprintf("tunn.sh: expose %q failed: already exposed by %s (%s)", name, actor, rej.url)
		case actor != "":
			return fmt.Sprintf("tunn.sh: expose %q failed: already exposed by %s", name, actor)
		case rej.url != "":
			return fmt.Sprintf("tunn.sh: expose %q failed: route name already in use (%s)", name, rej.url)
		default:
			return fmt.Sprintf("tunn.sh: expose %q failed: route name already in use", name)
		}
	case "invalid_name":
		if rej.bindName == "" {
			return fmt.Sprintf("tunn.sh: expose failed: invalid bind name %q (must be 1..54 chars of lowercase a-z, 0-9, -, no leading/trailing -)", rej.bindAddr)
		}
		return fmt.Sprintf("tunn.sh: expose %q failed: invalid bind name (must be 1..54 chars of lowercase a-z, 0-9, -, no leading/trailing -)", rej.bindName)
	case "restricted":
		return "tunn.sh: permission denied (restricted nodes cannot expose public routes)"
	case "disabled":
		return "tunn.sh: public expose is disabled on this server"
	case "auth":
		return "tunn.sh: permission denied (this key is not in a room)"
	default:
		return "tunn.sh: expose failed"
	}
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
		st.mu.Lock()
		st.recordRejectedLocked(exposeRejectedForward{code: "auth"})
		st.mu.Unlock()
		return false, nil
	}
	if !expose.MemberAllowed(res, ok, res.Room.ID) {
		s.metrics.IncExposeRejected("restricted")
		st.mu.Lock()
		st.recordRejectedLocked(exposeRejectedForward{code: "restricted"})
		st.mu.Unlock()
		return false, nil
	}

	var reqPayload tcpipForwardRequest
	if err := gossh.Unmarshal(req.Payload, &reqPayload); err != nil {
		slog.Warn("expose tcpip-forward bad payload", "err", err)
		return false, nil
	}
	if reqPayload.BindPort > 65535 {
		s.metrics.IncExposeRejected("invalid_name")
		st.mu.Lock()
		st.recordRejectedLocked(exposeRejectedForward{
			code:     "invalid_name",
			bindAddr: reqPayload.BindAddr,
			bindName: exposeBindName(reqPayload.BindAddr),
		})
		st.mu.Unlock()
		return false, nil
	}
	replyPort := reqPayload.BindPort
	if replyPort == 0 {
		replyPort = exposeDefaultBindPort
	}
	fwdKey := exposeForwardKey{bindAddr: reqPayload.BindAddr, bindPort: replyPort}
	bindName := exposeBindName(reqPayload.BindAddr)
	normBindName, _ := expose.ValidateName(bindName)
	targetLabel, labelErr := s.Expose.BuildHostLabel(res.Room.ID, bindName)
	selfKind, selfName := resolveExposeMember(res.Room, key)
	selfURL := ""
	if targetLabel != "" && s.ExposeDomain != "" {
		selfURL = "https://" + targetLabel + "." + s.ExposeDomain
	}

	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return false, nil
	}
	if labelErr != nil {
		st.recordRejectedLocked(exposeRejectedForward{
			code:     "invalid_name",
			bindAddr: reqPayload.BindAddr,
			bindName: bindName,
		})
		st.mu.Unlock()
		switch {
		case errors.Is(labelErr, expose.ErrInvalidName), errors.Is(labelErr, expose.ErrInvalidRoomID):
			s.metrics.IncExposeRejected("invalid_name")
		}
		slog.Info("expose tcpip-forward rejected", "room", res.Room.ID, "bind", reqPayload.BindAddr, "err", labelErr)
		return false, nil
	}
	sameConnConflict := false
	if _, dup := st.forwards[fwdKey]; dup {
		sameConnConflict = true
	} else if _, busy := st.pendingLabels[targetLabel]; busy {
		sameConnConflict = true
	} else {
		for _, entry := range st.forwards {
			if entry.route != nil && entry.route.HostLabel == targetLabel {
				sameConnConflict = true
				break
			}
		}
	}
	if sameConnConflict {
		st.recordRejectedLocked(exposeRejectedForward{
			code:      "conflict",
			bindAddr:  reqPayload.BindAddr,
			bindName:  normBindName,
			hostLabel: targetLabel,
			ownerKind: selfKind,
			ownerName: selfName,
			url:       selfURL,
		})
		st.mu.Unlock()
		s.metrics.IncExposeRejected("conflict")
		slog.Info("expose tcpip-forward rejected", "room", res.Room.ID, "bind", reqPayload.BindAddr, "err", expose.ErrConflict)
		return false, nil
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

	tr, tracker := s.newExposeTransport(st.connCtx, sshConn, st.limiter, reqPayload.BindAddr, replyPort)
	var revoked atomic.Bool
	onClose := func(reason expose.CloseReason) {
		revoked.Store(true)
		tracker.teardown()
		var (
			shouldClose bool
			notified    bool
		)
		st.mu.Lock()
		if cur, exists := st.forwards[fwdKey]; exists && cur.transport == tr {
			delete(st.forwards, fwdKey)
			st.removeOrderLocked(fwdKey)
			shouldClose = len(st.forwards) == 0 && len(st.pendingLabels) == 0
		}
		if reason.Revoked {
			notice := exposeRevokeNotice{
				name:  normBindName,
				by:    reason.RevokedBy,
				close: shouldClose,
			}
			if st.sessionAttached && st.revokeCh != nil {
				select {
				case st.revokeCh <- notice:
					notified = true
				default:
				}
			} else {
				st.pendingRevokes = append(st.pendingRevokes, notice)
			}
		}
		st.mu.Unlock()
		if shouldClose {
			// Close the SSH connection off the notifying goroutine so revocation
			// or lease eviction never stalls on a slow peer. When a session is
			// attached and notified, allow a brief window for the stderr notice
			// and exit status to flush cleanly before force-closing.
			if notified {
				time.AfterFunc(250*time.Millisecond, func() { _ = sshConn.Close() })
			} else {
				go func() { _ = sshConn.Close() }()
			}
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
		tracker.teardown()
		var rej *exposeRejectedForward
		var ce *expose.ConflictError
		switch {
		case errors.As(err, &ce):
			s.metrics.IncExposeRejected("conflict")
			ownerKind, ownerName := resolveExposeMember(res.Room, ce.MemberKey)
			label := ce.HostLabel
			if label == "" {
				label = targetLabel
			}
			routeURL := ""
			if label != "" && s.ExposeDomain != "" {
				routeURL = "https://" + label + "." + s.ExposeDomain
			}
			name := ce.Name
			if name == "" {
				name = normBindName
			}
			rej = &exposeRejectedForward{
				code:      "conflict",
				bindAddr:  reqPayload.BindAddr,
				bindName:  name,
				hostLabel: label,
				ownerKind: ownerKind,
				ownerName: ownerName,
				url:       routeURL,
			}
		case errors.Is(err, expose.ErrConflict):
			s.metrics.IncExposeRejected("conflict")
			rej = &exposeRejectedForward{
				code:      "conflict",
				bindAddr:  reqPayload.BindAddr,
				bindName:  normBindName,
				hostLabel: targetLabel,
				url:       selfURL,
			}
		case errors.Is(err, expose.ErrInvalidName), errors.Is(err, expose.ErrInvalidRoomID):
			s.metrics.IncExposeRejected("invalid_name")
			rej = &exposeRejectedForward{
				code:     "invalid_name",
				bindAddr: reqPayload.BindAddr,
				bindName: bindName,
			}
		}
		if rej != nil {
			st.mu.Lock()
			st.recordRejectedLocked(*rej)
			st.mu.Unlock()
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
		tracker.teardown()
		s.Expose.UnregisterRoute(rt)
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
		tracker:   tracker,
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

	entry.teardown()
	if s.Expose != nil {
		s.Expose.UnregisterRoute(entry.route)
	}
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
		entry.teardown()
		if s.Expose != nil {
			s.Expose.UnregisterRoute(entry.route)
		}
	}
}

// exposeRouteTracker tracks active forwarded-tcpip SSH channel connections for
// a single exposed route so revoking or canceling that route tears down all
// in-flight HTTP, SSE, and WebSocket channels asynchronously without closing
// sshConn or disrupting sibling routes.
type exposeRouteTracker struct {
	cancel context.CancelFunc
	tr     *http.Transport

	mu     sync.Mutex
	closed bool
	active map[*trackedExposeConn]struct{}
}

func newExposeRouteTracker(cancel context.CancelFunc) *exposeRouteTracker {
	return &exposeRouteTracker{
		cancel: cancel,
		active: make(map[*trackedExposeConn]struct{}),
	}
}

func (t *exposeRouteTracker) track(raw *sshChannelConn) (*trackedExposeConn, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, false
	}
	c := &trackedExposeConn{
		sshChannelConn: raw,
		tracker:        t,
	}
	t.active[c] = struct{}{}
	return c, true
}

func (t *exposeRouteTracker) remove(c *trackedExposeConn) {
	t.mu.Lock()
	delete(t.active, c)
	t.mu.Unlock()
}

// teardown cancels the route context, marks the tracker closed, snapshots and
// clears all active channel connections, and closes them (plus idle transport
// connections) off-goroutine so revocation/pubsub callbacks never block on a
// stalled peer TCP write buffer.
func (t *exposeRouteTracker) teardown() {
	if t == nil {
		return
	}
	if t.cancel != nil {
		t.cancel()
	}
	t.mu.Lock()
	alreadyClosed := t.closed
	var conns []*trackedExposeConn
	if !alreadyClosed {
		t.closed = true
		if len(t.active) > 0 {
			conns = make([]*trackedExposeConn, 0, len(t.active))
			for c := range t.active {
				conns = append(conns, c)
			}
			clear(t.active)
		}
	}
	tr := t.tr
	t.mu.Unlock()

	if alreadyClosed {
		return
	}
	if len(conns) > 0 {
		go func() {
			for _, c := range conns {
				_ = c.closeChannel()
			}
			if tr != nil {
				tr.CloseIdleConnections()
			}
		}()
		return
	}
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

type trackedExposeConn struct {
	*sshChannelConn
	tracker   *exposeRouteTracker
	closeOnce sync.Once
	closeErr  error
}

func (c *trackedExposeConn) Close() error {
	c.tracker.remove(c)
	return c.closeChannel()
}

func (c *trackedExposeConn) closeChannel() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.sshChannelConn.Close()
	})
	return c.closeErr
}

// newExposeTransport creates an http.Transport and per-route tracker whose
// DialContext opens `forwarded-tcpip` channels over sshConn, bounded by
// mesh.MaxNodeDataStreams and shaped by the shared per-connection RateLimiter.
func (s *Server) newExposeTransport(connCtx context.Context, sshConn *gossh.ServerConn, lim *mesh.RateLimiter, bindAddr string, bindPort uint32) (*http.Transport, *exposeRouteTracker) {
	if connCtx == nil {
		connCtx = context.Background()
	}
	routeCtx, routeCancel := context.WithCancel(connCtx)
	tracker := newExposeRouteTracker(routeCancel)
	tr := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			if err := dialCtx.Err(); err != nil {
				return nil, err
			}
			if err := routeCtx.Err(); err != nil {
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
			case <-routeCtx.Done():
				go func() {
					if late := <-resCh; late.err == nil && late.ch != nil {
						if late.reqs != nil {
							go gossh.DiscardRequests(late.reqs)
						}
						_ = late.ch.Close()
					}
				}()
				return nil, routeCtx.Err()
			}
			if res.err != nil {
				return nil, res.err
			}
			if err := dialCtx.Err(); err != nil {
				if res.reqs != nil {
					go gossh.DiscardRequests(res.reqs)
				}
				go func() { _ = res.ch.Close() }()
				return nil, err
			}
			if err := routeCtx.Err(); err != nil {
				if res.reqs != nil {
					go gossh.DiscardRequests(res.reqs)
				}
				go func() { _ = res.ch.Close() }()
				return nil, err
			}
			raw := &sshChannelConn{
				Channel:    res.ch,
				localAddr:  &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(originPort)},
				remoteAddr: sshConn.RemoteAddr(),
			}
			tracked, ok := tracker.track(raw)
			if !ok {
				if res.reqs != nil {
					go gossh.DiscardRequests(res.reqs)
				}
				go func() { _ = res.ch.Close() }()
				if err := routeCtx.Err(); err != nil {
					return nil, err
				}
				return nil, net.ErrClosed
			}
			go gossh.DiscardRequests(res.reqs)
			var conn net.Conn = tracked
			if lim != nil {
				// Use routeCtx (not dialCtx) so pooled Keep-Alive connections
				// outlive the first HTTP request that dialed them, while
				// single-route teardown still cancels this route's pending
				// rate-limiter waits without disturbing sibling routes.
				conn = lim.WrapConn(routeCtx, conn)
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
	tracker.tr = tr
	return tr, tracker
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
		"  ssh " + target + "                          list active room expose routes",
		"  ssh " + target + " ls [--json]              list active room expose routes",
		"  ssh " + target + " rm <name>                revoke an active room expose route",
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

type exposeCmdMode int

const (
	exposeCmdBare exposeCmdMode = iota
	exposeCmdTunnel
	exposeCmdList
	exposeCmdRevoke
	exposeCmdHelp
)

type exposeParsedCmd struct {
	mode       exposeCmdMode
	opts       exposeSessionOpts
	jsonOut    bool
	revokeName string
}

func parseExposeCommand(args []string) (exposeParsedCmd, error) {
	if len(args) == 0 {
		return exposeParsedCmd{mode: exposeCmdBare}, nil
	}
	switch args[0] {
	case "help", "-h", "--help":
		return exposeParsedCmd{mode: exposeCmdHelp}, nil
	case "--json":
		if len(args) > 1 {
			return exposeParsedCmd{}, fmt.Errorf("unknown argument %q", args[1])
		}
		return exposeParsedCmd{mode: exposeCmdList, jsonOut: true}, nil
	case "ls", "list":
		var jsonOut bool
		for _, a := range args[1:] {
			switch a {
			case "-h", "--help":
				return exposeParsedCmd{mode: exposeCmdHelp}, nil
			case "--json":
				if jsonOut {
					return exposeParsedCmd{}, errors.New("--json specified more than once")
				}
				jsonOut = true
			default:
				return exposeParsedCmd{}, fmt.Errorf("unknown argument %q", a)
			}
		}
		return exposeParsedCmd{mode: exposeCmdList, jsonOut: jsonOut}, nil
	case "rm", "remove":
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			return exposeParsedCmd{mode: exposeCmdHelp}, nil
		}
		if len(args) != 2 {
			return exposeParsedCmd{}, errors.New("rm requires a single route <name>")
		}
		norm, err := expose.ValidateName(args[1])
		if err != nil {
			return exposeParsedCmd{}, err
		}
		return exposeParsedCmd{mode: exposeCmdRevoke, revokeName: norm}, nil
	}
	opts, showHelp, err := parseExposeSessionArgs(args)
	if err != nil {
		return exposeParsedCmd{}, err
	}
	if showHelp {
		return exposeParsedCmd{mode: exposeCmdHelp}, nil
	}
	return exposeParsedCmd{mode: exposeCmdTunnel, opts: opts}, nil
}

type exposeRoomListOutput struct {
	Room   string                `json:"room"`
	Domain string                `json:"domain"`
	Routes []exposeRoomRouteJSON `json:"routes"`
}

type exposeRoomRouteJSON struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Owner     string `json:"owner,omitempty"`
	OwnerKind string `json:"owner_kind,omitempty"`
	Since     string `json:"since,omitempty"`
}

func (s *Server) writeExposeRoomList(sess ssh.Session, res store.LookupResult, jsonOut bool, nl string) int {
	routes, err := s.Expose.ListByRoom(sess.Context(), res.Room.ID)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: list expose routes failed: %v%s", store.ErrUnavailable, nl)
		return 1
	}
	out := exposeRoomListOutput{
		Room:   res.Room.ID,
		Domain: s.ExposeDomain,
		Routes: make([]exposeRoomRouteJSON, 0, len(routes)),
	}
	for _, rt := range routes {
		ownerKind, ownerName := resolveExposeMember(res.Room, rt.Lease.MemberKey)
		sinceStr := ""
		if !rt.Lease.CreatedAt.IsZero() {
			sinceStr = rt.Lease.CreatedAt.UTC().Format(time.RFC3339)
		}
		out.Routes = append(out.Routes, exposeRoomRouteJSON{
			Name:      rt.Name,
			URL:       "https://" + rt.HostLabel + "." + s.ExposeDomain,
			Owner:     ownerName,
			OwnerKind: ownerKind,
			Since:     sinceStr,
		})
	}
	if jsonOut {
		b, err := json.Marshal(out)
		if err != nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: %v%s", err, nl)
			return 1
		}
		fmt.Fprintf(sess, "%s%s", string(b), nl)
		return 0
	}
	if len(out.Routes) == 0 {
		fmt.Fprintf(sess, "no active expose routes%s", nl)
		fmt.Fprintf(sess, "usage: ssh -R <name>:80:127.0.0.1:<port> %s%s", s.exposeTarget(), nl)
		return 0
	}
	nameW, ownerW, urlW := len("NAME"), len("OWNER"), len("URL")
	type row struct {
		name, owner, url, up string
	}
	rows := make([]row, 0, len(out.Routes))
	for i, r := range out.Routes {
		owner := r.Owner
		if owner == "" {
			owner = "-"
		} else if r.OwnerKind != "" {
			owner = owner + " (" + r.OwnerKind + ")"
		}
		up := "-"
		if !routes[i].Lease.CreatedAt.IsZero() {
			up = "up " + formatUptime(time.Since(routes[i].Lease.CreatedAt))
		}
		rows = append(rows, row{name: r.Name, owner: owner, url: r.URL, up: up})
		nameW = max(nameW, utf8.RuneCountInString(r.Name))
		ownerW = max(ownerW, utf8.RuneCountInString(owner))
		urlW = max(urlW, utf8.RuneCountInString(r.URL))
	}
	fmt.Fprintf(sess, "%s   %s   %s   %s%s", padRight("NAME", nameW), padRight("OWNER", ownerW), padRight("URL", urlW), "UP", nl)
	for _, r := range rows {
		fmt.Fprintf(sess, "%s   %s   %s   %s%s", padRight(r.name, nameW), padRight(r.owner, ownerW), padRight(r.url, urlW), r.up, nl)
	}
	return 0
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

	cmd, err := parseExposeCommand(sess.Command())
	if err != nil {
		s.cleanupExposeConn(st)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v%s%s", err, nl, nl)
		s.writeExposeUsage(sess.Stderr(), nl)
		_ = sess.Exit(2)
		return
	}
	if cmd.mode == exposeCmdHelp {
		s.cleanupExposeConn(st)
		s.writeExposeUsage(sess, nl)
		_ = sess.Exit(0)
		return
	}

	// Explicit `ls` / `--json` and `rm <name>` skip waitExposeInitialForwards
	// for immediate response and reject any -R forwards on the connection.
	if cmd.mode == exposeCmdList || cmd.mode == exposeCmdRevoke {
		hasForwards := false
		if st != nil {
			st.mu.Lock()
			hasForwards = len(st.forwards) > 0 || st.inFlightForwards > 0 || st.seenForwardAttempt
			st.mu.Unlock()
		}
		s.cleanupExposeConn(st)
		if hasForwards {
			sub := "ls"
			if cmd.mode == exposeCmdRevoke {
				sub = "rm"
			}
			fmt.Fprintf(sess.Stderr(), "tunn.sh: expose %s cannot be combined with -R port forwards%s", sub, nl)
			_ = sess.Exit(1)
			return
		}
		if cmd.mode == exposeCmdList {
			code := s.writeExposeRoomList(sess, res, cmd.jsonOut, nl)
			_ = sess.Exit(code)
			return
		}
		callerKind, callerName := resolveExposeMember(res.Room, sessionKey(sess))
		callerDesc := formatExposeActor(callerKind, callerName)
		found, rerr := s.Expose.Revoke(sess.Context(), res.Room.ID, cmd.revokeName, callerDesc)
		if rerr != nil {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: expose rm failed: %v%s", rerr, nl)
			_ = sess.Exit(1)
			return
		}
		if !found {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: expose route %q not found%s", cmd.revokeName, nl)
			_ = sess.Exit(1)
			return
		}
		fmt.Fprintf(sess, "revoked expose route %s%s", cmd.revokeName, nl)
		_ = sess.Exit(0)
		return
	}

	opts := cmd.opts
	if st == nil {
		if cmd.mode == exposeCmdBare {
			code := s.writeExposeRoomList(sess, res, false, nl)
			_ = sess.Exit(code)
			return
		}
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
		rejected := append([]exposeRejectedForward(nil), st.rejected...)
		pendingRevokes := append([]exposeRevokeNotice(nil), st.pendingRevokes...)
		st.mu.Unlock()
		s.cleanupExposeConn(st)
		if len(pendingRevokes) > 0 {
			for _, n := range pendingRevokes {
				if n.by != "" {
					fmt.Fprintf(sess.Stderr(), "tunn.sh: expose %q revoked by %s%s", n.name, n.by, nl)
				} else {
					fmt.Fprintf(sess.Stderr(), "tunn.sh: expose %q revoked%s", n.name, nl)
				}
			}
			_ = sess.Exit(1)
			return
		}
		if len(rejected) > 0 {
			for _, rej := range rejected {
				fmt.Fprintf(sess.Stderr(), "%s%s", formatExposeRejected(rej), nl)
			}
			_ = sess.Exit(1)
			return
		}
		if cmd.mode == exposeCmdBare {
			code := s.writeExposeRoomList(sess, res, false, nl)
			_ = sess.Exit(code)
			return
		}
		fmt.Fprintf(sess.Stderr(), "tunn.sh: no forwarded ports; pass -R <name>:80:127.0.0.1:<port>%s%s", nl, nl)
		s.writeExposeUsage(sess.Stderr(), nl)
		_ = sess.Exit(1)
		return
	}

	rejectedWarnings := append([]exposeRejectedForward(nil), st.rejected...)
	pendingRevokes := append([]exposeRevokeNotice(nil), st.pendingRevokes...)
	st.pendingRevokes = nil

	logCh := make(chan expose.AccessLogEntry, exposeAccessLogBuffer)
	dynamicCh := make(chan string, 16)
	revokeCh := make(chan exposeRevokeNotice, 16)
	st.opts = opts
	st.logCh = logCh
	st.dynamicCh = dynamicCh
	st.revokeCh = revokeCh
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

	for _, rej := range rejectedWarnings {
		fmt.Fprintf(sess.Stderr(), "%s%s", formatExposeRejected(rej), nl)
	}
	for _, n := range pendingRevokes {
		if n.by != "" {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: expose %q revoked by %s%s", n.name, n.by, nl)
		} else {
			fmt.Fprintf(sess.Stderr(), "tunn.sh: expose %q revoked%s", n.name, nl)
		}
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
		case notice := <-revokeCh:
			if notice.by != "" {
				fmt.Fprintf(sess.Stderr(), "tunn.sh: expose %q revoked by %s%s", notice.name, notice.by, nl)
			} else {
				fmt.Fprintf(sess.Stderr(), "tunn.sh: expose %q revoked%s", notice.name, nl)
			}
			if notice.close {
				s.cleanupExposeConn(st)
				_ = sess.Exit(1)
				if st.sshConn != nil {
					go func() { _ = st.sshConn.Close() }()
				}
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
