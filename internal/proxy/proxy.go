// Package proxy implements the direct-tcpip channel handler: the SOCKS5
// (ssh -D) data plane. Bandwidth is shaped per key, independently per
// direction, shared across every channel of that key (Plan A).
package proxy

import (
	"context"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"

	"tunn.sh/internal/registry"
)

// ContextKeyKeyState is the ssh.Context key under which the authenticated
// key's *registry.Key is stored during public-key auth.
type contextKey struct{ name string }

// KeyStateKey stores the *registry.Key for the authenticated connection.
var KeyStateKey = &contextKey{"tunn.sh/key-state"}

// Handler serves direct-tcpip channels.
type Handler struct {
	reg *registry.Registry
}

// NewHandler returns a Handler backed by reg.
func NewHandler(reg *registry.Registry) *Handler {
	return &Handler{reg: reg}
}

// forwardData matches RFC4254 section 7.2 direct-tcpip channel data.
type forwardData struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

// Handle implements ssh.ChannelHandler for "direct-tcpip".
func (h *Handler) Handle(_ *ssh.Server, _ *gossh.ServerConn, newChan gossh.NewChannel, ctx ssh.Context) {
	var d forwardData
	if err := gossh.Unmarshal(newChan.ExtraData(), &d); err != nil {
		newChan.Reject(gossh.ConnectionFailed, "error parsing forward data: "+err.Error())
		return
	}

	key, ok := ctx.Value(KeyStateKey).(*registry.Key)
	if !ok || key == nil {
		newChan.Reject(gossh.Prohibited, "no authenticated key state")
		return
	}

	destAddr := net.JoinHostPort(d.DestAddr, strconv.FormatUint(uint64(d.DestPort), 10))
	dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var dialer net.Dialer
	dconn, err := dialer.DialContext(dialCtx, "tcp", destAddr)
	if err != nil {
		newChan.Reject(gossh.ConnectionFailed, err.Error())
		return
	}

	ch, reqs, err := newChan.Accept()
	if err != nil {
		_ = dconn.Close()
		return
	}
	go gossh.DiscardRequests(reqs)

	client := &channelConn{
		Channel: ch,
		local:   ctx.LocalAddr(),
		remote:  ctx.RemoteAddr(),
	}

	dest := key.OpenDest(d.DestAddr)
	defer dest.Close()
	key.AddForward(1)
	defer key.AddForward(-1)
	h.proxy(ctx, key, dest, client, dconn)
}

// proxy pumps bytes in both directions with half-close awareness.
//
// Upload (client -> dest) is throttled by key.Up, download (dest -> client) by
// key.Down. Each direction reads through its limiter exactly once, so the two
// directions never double-count.
func (h *Handler) proxy(ctx context.Context, key *registry.Key, d *registry.Dest, client, dest net.Conn) {
	up := &throttleConn{Conn: client, ctx: ctx, read: key.Up, onBytes: func(n int) { key.AddUp(int64(n)); d.AddUp(int64(n)) }}
	down := &throttleConn{Conn: dest, ctx: ctx, read: key.Down, onBytes: func(n int) { key.AddDown(int64(n)); d.AddDown(int64(n)) }}

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			// The SSH transport went away: unblock both pumps.
			_ = client.Close()
			_ = dest.Close()
		case <-done:
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(down, up) // client -> dest
		closeWrite(down)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(up, down) // dest -> client
		closeWrite(up)
	}()
	wg.Wait()
	close(done)

	_ = client.Close()
	_ = dest.Close()
}

// closeWrite half-closes c if it supports it, else fully closes it.
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// throttleConn wraps a net.Conn and blocks reads through a token bucket. It
// preserves CloseWrite so half-close survives the wrapper.
type throttleConn struct {
	net.Conn
	ctx     context.Context
	read    *rate.Limiter
	onBytes func(int)
}

func (c *throttleConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		if c.onBytes != nil {
			c.onBytes(n)
		}
		if c.read != nil {
			if werr := waitN(c.ctx, c.read, n); werr != nil {
				return n, werr
			}
		}
	}
	return n, err
}

func (c *throttleConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

// waitN waits for n tokens, splitting requests larger than the bucket burst
// (rate.Limiter.WaitN rejects n > burst).
func waitN(ctx context.Context, l *rate.Limiter, n int) error {
	burst := l.Burst()
	if burst < 1 {
		burst = 1
	}
	for n > 0 {
		chunk := n
		if chunk > burst {
			chunk = burst
		}
		if err := l.WaitN(ctx, chunk); err != nil {
			return err
		}
		n -= chunk
	}
	return nil
}

// channelConn adapts a gossh.Channel to net.Conn for io.Copy and half-close.
type channelConn struct {
	gossh.Channel
	local  net.Addr
	remote net.Addr
}

func (c *channelConn) LocalAddr() net.Addr  { return c.local }
func (c *channelConn) RemoteAddr() net.Addr { return c.remote }

func (c *channelConn) SetDeadline(time.Time) error      { return nil }
func (c *channelConn) SetReadDeadline(time.Time) error  { return nil }
func (c *channelConn) SetWriteDeadline(time.Time) error { return nil }

func (c *channelConn) CloseWrite() error { return c.Channel.CloseWrite() }
