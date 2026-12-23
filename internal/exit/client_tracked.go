package exit

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

// DialTCP opens an outbound TCP stream through the currently selected exit node.
// If the transport was reaped due to idleness (or not yet connected), DialTCP
// lazily re-dials the selected node. Returns ErrNoExitNode when no node is selected.
func (c *Client) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	ms, myGen, err := c.acquireSession(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := ms.sess.DialTCP(ctx, host, port)
	if err != nil {
		if isSessionFatalError(err) {
			c.evictSession(myGen, ms, err)
		} else {
			c.releaseStreamNoTouch(ms)
		}
		return nil, err
	}
	return &trackedConn{
		Conn: conn,
		onClose: func() {
			c.releaseStream(ms)
		},
	}, nil
}

// OpenUDP allocates a logical UDP session through the currently selected exit
// node. If the transport was reaped due to idleness (or not yet connected),
// OpenUDP lazily re-dials the selected node. Returns ErrNoExitNode when no
// node is selected.
func (c *Client) OpenUDP(ctx context.Context) (ExitUDPSession, error) {
	ms, myGen, err := c.acquireSession(ctx)
	if err != nil {
		return nil, err
	}
	u, err := ms.sess.OpenUDPSession()
	if err != nil {
		if isSessionFatalError(err) {
			c.evictSession(myGen, ms, err)
		} else {
			c.releaseStreamNoTouch(ms)
		}
		return nil, err
	}
	return &trackedUDPSession{
		ExitUDPSession: u,
		onClose: func() {
			c.releaseStream(ms)
		},
	}, nil
}

func (c *Client) acquireSession(ctx context.Context) (*managedSession, uint64, error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, 0, ErrClientClosed
		}
		if c.node.Name == "" {
			c.mu.Unlock()
			return nil, 0, ErrNoExitNode
		}
		if c.sess != nil {
			ms := c.sess
			myGen := c.gen
			ms.active++
			c.lastActive = c.now()
			c.mu.Unlock()
			return ms, myGen, nil
		}
		if c.dial != nil {
			attempt := c.dial
			c.mu.Unlock()
			select {
			case <-attempt.done:
				if attempt.stale {
					continue
				}
				if attempt.err != nil {
					return nil, 0, attempt.err
				}
				continue
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			}
		}
		if c.dialFn == nil {
			c.mu.Unlock()
			return nil, 0, errors.New("exit: nil DialFunc")
		}
		if err := ctx.Err(); err != nil {
			c.mu.Unlock()
			return nil, 0, err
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
				return nil, 0, attempt.err
			}
			continue
		case <-ctx.Done():
			return nil, 0, ctx.Err()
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

// isSessionFatalError reports whether an error from ExitSession.DialTCP
// indicates a broken underlying transport (which should evict the cached
// session) rather than an application/protocol-level rejection or caller
// context cancellation/deadline.
func isSessionFatalError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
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
