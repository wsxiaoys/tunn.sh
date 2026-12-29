package exit

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
)

// DialTCP opens an outbound TCP stream through the currently selected exit node.
// If the transport was reaped due to idleness (or not yet connected), DialTCP
// lazily re-dials the selected node. When a reused cached session fails with a
// transport-fatal error before any payload is exchanged, DialTCP evicts it and
// transparently redials once within ctx. Returns ErrNoExitNode when no node is
// selected.
func (c *Client) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	return c.dialTCP(ctx, host, port, false)
}

// DialTCPEager opens an outbound TCP stream optimistically (pipelining
// [TCPRequest] without blocking on the 1-byte server status reply when the
// underlying ExitSession supports eager dialing), with the same session reuse,
// eviction, and single-retry semantics as DialTCP.
func (c *Client) DialTCPEager(ctx context.Context, host string, port uint16) (net.Conn, error) {
	return c.dialTCP(ctx, host, port, true)
}

func (c *Client) dialTCP(ctx context.Context, host string, port uint16, eager bool) (net.Conn, error) {
	retried := false
	for {
		ms, myGen, reused, err := c.acquireSession(ctx)
		if err != nil {
			return nil, err
		}
		ctxWasExpired := ctx.Err() != nil
		started := c.now()
		statsBefore, hasStats := sessionStatsSnapshot(ms.sess)

		var conn net.Conn
		if eager {
			if ed, ok := ms.sess.(eagerTCPDialer); ok {
				conn, err = ed.DialTCPEager(ctx, host, port)
			} else {
				conn, err = ms.sess.DialTCP(ctx, host, port)
			}
		} else {
			conn, err = ms.sess.DialTCP(ctx, host, port)
		}
		if err == nil {
			if ec, ok := conn.(*eagerStreamNetConn); ok {
				ec.setOnStatusError(func(stErr error, userDLSet bool, connAlive bool) {
					if isDeadlineError(stErr) {
						if userDLSet {
							return
						}
						if shouldEvictOnDeadline(ctxWasExpired, started, c.now(), statsBefore, hasStats, ms.sess) {
							c.evictActiveSession(myGen, ms, stErr)
						}
						return
					}
					if isSessionFatalErrorForConn(stErr, connAlive) {
						c.evictActiveSession(myGen, ms, stErr)
					}
				})
			}
			return &trackedConn{
				Conn: conn,
				onClose: func() {
					c.releaseStream(ms)
				},
			}, nil
		}

		deadlineErr := isDeadlineError(err)
		evict := false
		if deadlineErr {
			evict = shouldEvictOnDeadline(ctxWasExpired, started, c.now(), statsBefore, hasStats, ms.sess)
		} else {
			evict = isSessionFatalErrorForConn(err, sessionConnAlive(ms.sess))
		}
		if evict {
			c.evictSession(myGen, ms, err)
			if reused && !retried && !deadlineErr && ctx.Err() == nil {
				retried = true
				continue
			}
		} else {
			c.releaseStreamNoTouch(ms)
		}
		return nil, err
	}
}

func sessionStatsSnapshot(sess ExitSession) (SessionStats, bool) {
	if p, ok := sess.(sessionStatsProvider); ok {
		return p.Stats()
	}
	return SessionStats{}, false
}

// shouldEvictOnDeadline detects silently dead QUIC sessions when DialTCP hits
// context.DeadlineExceeded: if live QUIC stats are available and zero packets
// were received across an attempt lasting at least 1 SmoothedRTT, the session
// is evicted immediately instead of waiting for the 60s QUIC idle timeout.
func shouldEvictOnDeadline(ctxWasExpired bool, started, now time.Time, before SessionStats, hasBefore bool, sess ExitSession) bool {
	if ctxWasExpired || !hasBefore {
		return false
	}
	after, hasAfter := sessionStatsSnapshot(sess)
	if !hasAfter {
		return false
	}
	if after.PacketsReceived > before.PacketsReceived {
		return false
	}
	if before.SmoothedRTT > 0 && now.Sub(started) < before.SmoothedRTT {
		return false
	}
	return true
}

// OpenUDP allocates a logical UDP session through the currently selected exit
// node. If the transport was reaped due to idleness (or not yet connected),
// OpenUDP lazily re-dials the selected node. When a reused cached session fails
// with a transport-fatal error, OpenUDP evicts it and transparently redials
// once within ctx. Returns ErrNoExitNode when no node is selected.
func (c *Client) OpenUDP(ctx context.Context) (ExitUDPSession, error) {
	retried := false
	for {
		ms, myGen, reused, err := c.acquireSession(ctx)
		if err != nil {
			return nil, err
		}
		u, err := ms.sess.OpenUDPSession()
		if err == nil {
			return &trackedUDPSession{
				ExitUDPSession: u,
				onClose: func() {
					c.releaseStream(ms)
				},
			}, nil
		}
		if isSessionFatalError(err) {
			c.evictSession(myGen, ms, err)
			if reused && !retried && ctx.Err() == nil {
				retried = true
				continue
			}
		} else {
			c.releaseStreamNoTouch(ms)
		}
		return nil, err
	}
}

func (c *Client) acquireSession(ctx context.Context) (*managedSession, uint64, bool, error) {
	freshlyDialed := false
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, 0, false, ErrClientClosed
		}
		if c.node.Name == "" {
			c.mu.Unlock()
			return nil, 0, false, ErrNoExitNode
		}
		if c.sess != nil {
			ms := c.sess
			myGen := c.gen
			ms.active++
			c.lastActive = c.now()
			c.mu.Unlock()
			return ms, myGen, !freshlyDialed, nil
		}
		if c.dial != nil {
			attempt := c.dial
			freshlyDialed = true
			c.mu.Unlock()
			select {
			case <-attempt.done:
				if attempt.stale {
					continue
				}
				if attempt.err != nil {
					return nil, 0, false, attempt.err
				}
				continue
			case <-ctx.Done():
				return nil, 0, false, ctx.Err()
			}
		}
		if c.dialFn == nil {
			c.mu.Unlock()
			return nil, 0, false, errors.New("exit: nil DialFunc")
		}
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return nil, 0, false, err
		}

		// Lazy re-dial for the currently selected node. Decouple the shared
		// singleflight dial context from the triggering caller's ctx so a
		// short-deadline caller (e.g. a 500ms UDP/DNS probe) cannot abort the
		// shared redial for concurrent or subsequent callers; lifecycle ops
		// (Reset/Clear/Close/Select) still cancel it immediately via c.dial.
		node := c.node
		myGen := c.gen
		dialCtx, dialCancel := context.WithTimeout(context.Background(), defaultLazyRedialTimeout)
		attempt := &dialAttempt{
			done:   make(chan struct{}),
			cancel: dialCancel,
		}
		c.dial = attempt
		c.dialWG.Add(1)
		freshlyDialed = true
		c.mu.Unlock()

		go func() {
			defer c.dialWG.Done()
			defer dialCancel()
			c.logf("exit: redialing node=%s", node.Name)
			dctx := c.contextWithExcludedRelays(dialCtx, node.Name, "")
			res, err := c.dialFn(dctx, node)
			c.commitDial(res, err, dialCommitOpts{
				node:             node,
				myGen:            myGen,
				attempt:          attempt,
				preserveRemoteIP: true,
				logVerb:          "redial",
				logDone:          "redialed",
			})
		}()

		select {
		case <-attempt.done:
			if attempt.stale {
				continue
			}
			if attempt.err != nil {
				return nil, 0, false, attempt.err
			}
			continue
		case <-ctx.Done():
			return nil, 0, false, ctx.Err()
		}
	}
}

func (c *Client) releaseStream(ms *managedSession) {
	c.releaseStreamLocked(ms, true)
}

func (c *Client) releaseStreamNoTouch(ms *managedSession) {
	c.releaseStreamLocked(ms, false)
}

func (c *Client) releaseStreamLocked(ms *managedSession, touch bool) {
	var toClose ExitSession
	c.mu.Lock()
	if ms != nil {
		if ms.active > 0 {
			ms.active--
		}
		if c.sess == ms {
			if touch {
				c.lastActive = c.now()
			}
		} else if _, ok := c.retiring[ms]; ok && ms.active == 0 {
			delete(c.retiring, ms)
			toClose = ms.sess
		}
	}
	c.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

// EvictNodeSession proactively evicts the currently active session if the
// selected exit node matches nodeName (case-insensitively) and a live session
// exists. Unlike Clear, the selected node remains intact so subsequent traffic
// lazily redials once the node recovers; unlike Reset, any in-flight dial is
// left undisturbed. Returns true if an active session was evicted.
func (c *Client) EvictNodeSession(nodeName string, reason error) bool {
	if c == nil {
		return false
	}
	want := normalizeNodeKey(nodeName)
	if want == "" {
		return false
	}
	var (
		oldSess ExitSession
		curName string
	)
	c.mu.Lock()
	if !c.closed && c.sess != nil && normalizeNodeKey(c.node.Name) == want {
		c.gen++
		c.cancelProbeLocked()
		curName = c.node.Name
		oldSess = c.sess.sess
		c.sess = nil
		c.relayName = ""
		c.switchedAt = time.Time{}
		c.status = StatusIdle
		c.lastErr = reason
	}
	c.mu.Unlock()

	if oldSess != nil {
		c.logf("exit: session evicted node=%s err=%v", curName, reason)
		_ = oldSess.Close()
		c.drainNotify()
		return true
	}
	return false
}

// evictActiveSession evicts ms only if it is still the active session for gen.
// Unlike evictSession (used by stream holders on DialTCP/OpenUDP failure), it
// never decrements ms.active or touches c.retiring when ms has already been
// superseded, so background monitors cannot steal a live stream's refcount.
func (c *Client) evictActiveSession(gen uint64, ms *managedSession, err error) bool {
	if c == nil || ms == nil {
		return false
	}
	var (
		oldSess  ExitSession
		nodeName string
	)
	c.mu.Lock()
	if !c.closed && c.gen == gen && c.sess == ms {
		c.gen++
		c.cancelProbeLocked()
		nodeName = c.node.Name
		oldSess = ms.sess
		c.sess = nil
		c.relayName = ""
		c.switchedAt = time.Time{}
		c.status = StatusIdle
		c.lastErr = err
	}
	c.mu.Unlock()

	if oldSess != nil {
		c.logf("exit: session evicted node=%s err=%v", nodeName, err)
		_ = oldSess.Close()
		c.drainNotify()
		return true
	}
	return false
}

func (c *Client) evictSession(gen uint64, ms *managedSession, err error) {
	var oldSess ExitSession
	var nodeName string
	var evicted bool
	c.mu.Lock()
	if c.gen == gen && c.sess == ms {
		c.gen++
		c.cancelProbeLocked()
		nodeName = c.node.Name
		oldSess = ms.sess
		c.sess = nil
		c.relayName = ""
		c.switchedAt = time.Time{}
		c.status = StatusIdle
		c.lastErr = err
		evicted = true
	} else if ms != nil {
		if ms.active > 0 {
			ms.active--
		}
		if _, ok := c.retiring[ms]; ok && ms.active == 0 {
			delete(c.retiring, ms)
			oldSess = ms.sess
		}
	}
	c.mu.Unlock()

	if oldSess != nil {
		if evicted {
			c.logf("exit: session evicted node=%s err=%v", nodeName, err)
		}
		_ = oldSess.Close()
	}
	if evicted {
		c.drainNotify()
	}
}

func sessionConnAlive(sess ExitSession) bool {
	if cp, ok := sess.(sessionClosedProvider); ok {
		if ch := cp.Closed(); ch != nil {
			select {
			case <-ch:
				return false
			default:
				return true
			}
		}
	}
	return false
}

// isDeadlineError reports whether err is a caller/stream deadline timeout
// (context.DeadlineExceeded, os.ErrDeadlineExceeded, or a non-closed
// net.Error timeout such as quic-go's stream deadlineError) rather than a
// QUIC connection-level idle/handshake timeout that closed the transport.
func isDeadlineError(err error) bool {
	if err == nil {
		return false
	}
	var idleErr *quic.IdleTimeoutError
	var hsErr *quic.HandshakeTimeoutError
	if errors.As(err, &idleErr) || errors.As(err, &hsErr) || errors.Is(err, net.ErrClosed) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// isSessionFatalError reports whether an error from ExitSession.DialTCP or
// OpenUDPSession indicates a broken underlying transport (which should evict
// the cached session) rather than an application/protocol-level rejection,
// caller context cancellation, or stream/caller deadline timeout.
func isSessionFatalError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || isDeadlineError(err) {
		return false
	}
	if errors.Is(err, ErrAddrNotAllowed) ||
		errors.Is(err, ErrDialFailed) ||
		errors.Is(err, ErrTooManyStreams) ||
		errors.Is(err, ErrUnsupported) ||
		errors.Is(err, ErrAuth) ||
		errors.Is(err, ErrDatagramsUnsupported) ||
		errors.Is(err, ErrDatagramTooLarge) {
		return false
	}
	return true
}

// isSessionFatalErrorForConn refines isSessionFatalError with live QUIC
// connection state so a local CancelRead or single-stream reset
// (*quic.StreamError) does not evict a healthy underlying QUIC session.
func isSessionFatalErrorForConn(err error, connAlive bool) bool {
	if !isSessionFatalError(err) {
		return false
	}
	if connAlive {
		var se *quic.StreamError
		if errors.As(err, &se) {
			return false
		}
	}
	return true
}

// trackedConn wraps a proxied net.Conn so Client tracks active streams and
// updates lastActive on close, while preserving CloseWrite support.
type trackedConn struct {
	net.Conn
	once    sync.Once
	onClose func()
}

func (t *trackedConn) Close() error {
	t.once.Do(func() {
		if t.onClose != nil {
			t.onClose()
		}
	})
	return t.Conn.Close()
}

func (t *trackedConn) CloseWrite() error {
	type closeWriter interface {
		CloseWrite() error
	}
	if cw, ok := t.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return nil
}

// trackedUDPSession wraps an ExitUDPSession so Client tracks active UDP
// associations and updates lastActive on close.
type trackedUDPSession struct {
	ExitUDPSession
	once    sync.Once
	onClose func()
}

func (t *trackedUDPSession) Close() error {
	t.once.Do(func() {
		if t.onClose != nil {
			t.onClose()
		}
	})
	return t.ExitUDPSession.Close()
}
