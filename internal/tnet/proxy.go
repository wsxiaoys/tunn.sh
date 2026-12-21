package tnet

import (
	"context"
	"fmt"
	"io"
	"sync"

	"tunn.sh/internal/socks"
)

// Proxy is an unauthenticated loopback-only mixed SOCKS5/HTTP proxy backed by
// a Client's scoped relay pool and node dialer.
type Proxy struct {
	srv *socks.Server

	closeOnce sync.Once
	closeErr  error

	watchMu         sync.Mutex
	stopWatch       func() bool
	stopClientWatch func() bool
}

// ListenProxy starts an unauthenticated loopback mixed SOCKS5/HTTP proxy
// seeded with a snapshot of the client's current node table. No relay network
// I/O is performed during ListenProxy.
//
// addr must be "" or "127.0.0.1:0" (both bind an ephemeral port on 127.0.0.1).
// Any other address is rejected.
//
// The proxy closes when ctx is canceled, the parent Client is closed, or Close
// is called.
func (c *Client) ListenProxy(ctx context.Context, addr string) (*Proxy, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := validateProxyAddr(addr); err != nil {
		return nil, err
	}

	c.mu.RLock()
	if c.closed || c.ctx.Err() != nil {
		c.mu.RUnlock()
		return nil, ErrClosed
	}
	relay := c.relay
	signer := c.signer
	hostKey := c.hostKey
	hostKeyPin := c.hostKeyPin
	nodeDialer := c.nodeDialer
	nodes := toNodeEntries(c.nodes)
	c.mu.RUnlock()

	var logOut io.Writer
	if c.logWriter != nil {
		logOut = c.logWriter
	}

	srv, err := socks.Start(socks.Config{
		Relay:           relay,
		User:            defaultSSHUser,
		Signer:          signer,
		RelayHostKey:    hostKey,
		RelayHostKeyPin: hostKeyPin,
		Cache:           c.cache,
		Log:             logOut,
		Nodes:           nodes,
		Dialer:          nodeDialer,
		ExitDial:        c.DialExit,
		NoAuth:          true,
	})
	if err != nil {
		return nil, err
	}

	p := &Proxy{srv: srv}
	p.watchMu.Lock()
	if ctx != nil {
		p.stopWatch = context.AfterFunc(ctx, func() {
			_ = p.Close()
		})
	}
	p.stopClientWatch = context.AfterFunc(c.ctx, func() {
		_ = p.Close()
	})
	p.watchMu.Unlock()

	if c.ctx.Err() != nil {
		_ = p.Close()
		return nil, ErrClosed
	}
	return p, nil
}

// validateProxyAddr ensures addr is either "" or "127.0.0.1:0".
func validateProxyAddr(addr string) error {
	if addr == "" || addr == "127.0.0.1:0" {
		return nil
	}
	return fmt.Errorf("tnet: proxy address %q must be \"\" or \"127.0.0.1:0\"", addr)
}

// Addr returns the proxy's bound loopback address ("127.0.0.1:<port>").
func (p *Proxy) Addr() string {
	return p.srv.Addr()
}

// UpdateNodes replaces the proxy's node table without mutating the parent
// Client's node table.
func (p *Proxy) UpdateNodes(nodes []Node) {
	p.srv.UpdateNodes(toNodeEntries(nodes))
}

// SetRewriteHosts replaces the set of <node>.tunn:<port> origins whose HTTP
// Host/Origin/Referer headers are rewritten to localhost.
func (p *Proxy) SetRewriteHosts(origins []string) {
	p.srv.SetRewriteHosts(origins)
}

// SetExit selects (or clears, when node is empty) the exit node used for
// outbound public traffic, returning the resulting exit status string.
func (p *Proxy) SetExit(ctx context.Context, node string) (string, error) {
	st, err := p.srv.SetExit(ctx, node)
	return string(st), err
}

// SetExitRoute updates the exit routing policy and returns its canonical form.
func (p *Proxy) SetExitRoute(raw string) (string, error) {
	return p.srv.SetExitRoute(raw)
}

// Reset drops active proxy connections and re-binds the loopback listener,
// returning the address in effect afterwards.
func (p *Proxy) Reset() (string, error) {
	return p.srv.Reset()
}

// Close stops the proxy listener, closes active connections, and waits for the
// listener goroutine to exit. Close is safe for concurrent use and idempotent.
func (p *Proxy) Close() error {
	p.closeOnce.Do(func() {
		p.watchMu.Lock()
		stop := p.stopWatch
		stopClient := p.stopClientWatch
		p.watchMu.Unlock()
		if stop != nil {
			stop()
		}
		if stopClient != nil {
			stopClient()
		}
		p.closeErr = p.srv.Close()
	})
	return p.closeErr
}
