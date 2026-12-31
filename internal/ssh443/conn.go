package ssh443

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// maxFramePayload bounds the maximum incoming WebSocket message size on the
// :443 SSH tunnel, matching edgehttp.sshWSReadLimit (1 MiB). coder/websocket
// defaults to 32 KiB, which breaks bulk SSH writes (e.g. 96 KiB single Write).
const maxFramePayload = 1 << 20 // 1 MiB

// pingIdleInterval is how long a wsConn may sit idle before sending a WebSocket
// Ping keepalive frame so stateful middleboxes / corporate proxies do not reap
// quiet SSH sessions. It is a var so tests can shorten it; <= 0 disables pings.
var pingIdleInterval = 45 * time.Second

// pingTimeout bounds each idle keepalive Ping/Pong round trip.
const pingTimeout = 10 * time.Second

// wsConn adapts a dialed *websocket.Conn (wrapped via websocket.NetConn) to
// net.Conn while preserving ssh443 production invariants: non-blocking Close()
// via CloseNow(), idle 45s Ping keepalive, >= 1 MiB read limit, real dialed
// LocalAddr/RemoteAddr, and clean io.EOF on close.
type wsConn struct {
	net.Conn
	ws         *websocket.Conn
	localAddr  net.Addr
	remoteAddr net.Addr

	cancel    context.CancelFunc
	closeOnce sync.Once
	closed    atomic.Bool

	lastActivity  atomic.Int64 // UnixNano of last Read, Write, or Ping
	keepaliveCtx  context.Context
	stopKeepalive context.CancelFunc
	pingDone      chan struct{}
}

func newWSConn(ws *websocket.Conn, localAddr, remoteAddr net.Addr) *wsConn {
	netCtx, netCancel := context.WithCancel(context.Background())
	nc := websocket.NetConn(netCtx, ws, websocket.MessageBinary)
	// websocket.NetConn resets the read limit to -1; enforce maxFramePayload after.
	ws.SetReadLimit(maxFramePayload)

	keepaliveCtx, stopKeepalive := context.WithCancel(context.Background())
	c := &wsConn{
		Conn:          nc,
		ws:            ws,
		localAddr:     localAddr,
		remoteAddr:    remoteAddr,
		cancel:        netCancel,
		keepaliveCtx:  keepaliveCtx,
		stopKeepalive: stopKeepalive,
		pingDone:      make(chan struct{}),
	}
	c.lastActivity.Store(time.Now().UnixNano())
	if interval := pingIdleInterval; interval > 0 {
		go c.keepaliveLoop(interval)
	} else {
		close(c.pingDone)
	}
	return c
}

func (c *wsConn) keepaliveLoop(interval time.Duration) {
	defer close(c.pingDone)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-c.keepaliveCtx.Done():
			return
		case <-timer.C:
			if c.closed.Load() {
				return
			}
			idle := time.Since(time.Unix(0, c.lastActivity.Load()))
			if idle < interval {
				timer.Reset(interval - idle)
				continue
			}
			pingCtx, pingCancel := context.WithTimeout(c.keepaliveCtx, pingTimeout)
			err := c.ws.Ping(pingCtx)
			pingCancel()
			if err != nil {
				return
			}
			c.lastActivity.Store(time.Now().UnixNano())
			timer.Reset(interval)
		}
	}
}

func (c *wsConn) Read(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, io.EOF
	}
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.lastActivity.Store(time.Now().UnixNano())
	}
	if err != nil {
		if c.closed.Load() {
			if n > 0 {
				return n, nil
			}
			return 0, io.EOF
		}
		if errors.Is(err, io.EOF) {
			c.stopKeepalive()
			// coder/websocket's NetConn wraps a raw peer TCP EOF (without a WS
			// Close frame, e.g. from CloseNow or NetConn.Close canceling its
			// readCtx) as "failed to get reader: failed to read frame header: EOF".
			// Normalize to bare io.EOF so io.Copy and SSH callers see clean EOF.
			return n, io.EOF
		}
		if errors.Is(err, net.ErrClosed) || websocket.CloseStatus(err) != -1 {
			c.stopKeepalive()
		}
	}
	return n, err
}

func (c *wsConn) Write(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Write(p)
	if err == nil {
		c.lastActivity.Store(time.Now().UnixNano())
	} else if c.closed.Load() {
		return n, net.ErrClosed
	}
	return n, err
}

// Close tears down the WebSocket transport immediately via CloseNow() so it
// never stalls behind a half-open or backpressured TCP send buffer.
func (c *wsConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		c.stopKeepalive()
		c.cancel()
		_ = c.Conn.SetDeadline(time.Time{})
		err = c.ws.CloseNow()
		if errors.Is(err, net.ErrClosed) {
			err = nil
		}
	})
	return err
}

func (c *wsConn) LocalAddr() net.Addr {
	if c.localAddr != nil {
		return c.localAddr
	}
	return c.Conn.LocalAddr()
}

func (c *wsConn) RemoteAddr() net.Addr {
	if c.remoteAddr != nil {
		return c.remoteAddr
	}
	return c.Conn.RemoteAddr()
}

var _ net.Conn = (*wsConn)(nil)
