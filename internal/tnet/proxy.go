package tnet

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"

	"tunn.sh/internal/socks"
)

// Proxy is an unauthenticated loopback-only mixed SOCKS5/HTTP proxy backed by
// a Client's scoped relay pool and node dialer.
type Proxy struct {
	srv *socks.Server

	closeOnce sync.Once
	closeErr  error

	watchMu   sync.Mutex
	stopWatch func() bool
}

// ListenProxy starts an unauthenticated loopback mixed SOCKS5/HTTP proxy
// seeded with a snapshot of the client's current node table. No relay network
// I/O is performed during ListenProxy.
//
// addr must be "" (defaulting to "127.0.0.1:0") or a loopback address
// ("127.0.0.1", "::1", or "localhost") with ephemeral port 0. Non-loopback
// hosts, non-zero ports, and malformed addresses are rejected.
//
// The proxy closes when ctx is canceled or Close is called.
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
	nodes := toNodeEntries(c.nodes)
	c.mu.RUnlock()

	var logOut io.Writer
	if c.logWriter != nil {
		logOut = c.logWriter
	}

	srv, err := socks.Start(socks.Config{
		Relay:           c.relay,
		User:            defaultSSHUser,
		Signer:          c.signer,
		RelayHostKey:    c.hostKey,
		RelayHostKeyPin: c.hostKeyPin,
		Cache:           c.cache,
		Log:             logOut,
		Nodes:           nodes,
		Dialer:          c.nodeDialer,
		ExitDial:        c.dialExitFn,
		NoAuth:          true,
	})
	if err != nil {
		return nil, err
	}

	p := &Proxy{srv: srv}
	if ctx != nil {
		p.watchMu.Lock()
		p.stopWatch = context.AfterFunc(ctx, func() {
			_ = p.Close()
		})
		p.watchMu.Unlock()
	}
	return p, nil
}

// validateProxyAddr ensures addr is either "" or a loopback host with port 0.
func validateProxyAddr(addr string) error {
	if addr == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("tnet: invalid proxy address %q: %w", addr, err)
	}
	if port != "0" {
		return fmt.Errorf("tnet: proxy address %q must use port 0", addr)
	}
	switch strings.ToLower(host) {
	case "127.0.0.1", "::1", "localhost":
		return nil
	default:
		return fmt.Errorf("tnet: proxy address %q must be loopback (127.0.0.1, ::1, or localhost)", addr)
	}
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
		p.watchMu.Unlock()
		if stop != nil {
			stop()
		}
		p.closeErr = p.srv.Close()
	})
	return p.closeErr
}
