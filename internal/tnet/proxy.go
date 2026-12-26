package tnet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/proxyutil"
	"tunn.sh/internal/socks"
	"tunn.sh/internal/x/stun"
)

// Proxy is an unauthenticated loopback-only mixed SOCKS5/HTTP proxy backed by
// a Client's scoped relay pool and node dialer.
type Proxy struct {
	srv    *socks.Server
	client *Client

	closeOnce sync.Once
	closeErr  error

	watchMu         sync.Mutex
	stopWatch       func() bool
	stopClientWatch func() bool
}

// clientNodeDialer delegates node dials to the parent Client's current
// nodeDialer under Client.mu so TOFU host-key pin updates take effect on live
// proxies and Logout/Close fail subsequent dials cleanly.
type clientNodeDialer struct {
	c *Client
}

var (
	_ exitdial.NodeDialer    = (*clientNodeDialer)(nil)
	_ exitdial.RawNodeDialer = (*clientNodeDialer)(nil)
)

func (d *clientNodeDialer) current() (exitdial.NodeDialer, error) {
	d.c.mu.RLock()
	defer d.c.mu.RUnlock()
	if d.c.closed || d.c.ctx.Err() != nil {
		return nil, ErrClosed
	}
	if !d.c.paired {
		return nil, ErrNotPaired
	}
	return d.c.nodeDialer, nil
}

func (d *clientNodeDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	nd, err := d.current()
	if err != nil {
		return nil, nil, err
	}
	return nd.Dial(ctx, node, hostKey)
}

func (d *clientNodeDialer) DialRaw(ctx context.Context, node string) (net.Conn, error) {
	nd, err := d.current()
	if err != nil {
		return nil, err
	}
	raw, ok := nd.(exitdial.RawNodeDialer)
	if !ok {
		return nil, errors.New("tnet: node dialer does not support raw port-22 dials")
	}
	return raw.DialRaw(ctx, node)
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
	if !c.paired {
		c.mu.RUnlock()
		return nil, ErrNotPaired
	}
	gen := c.authGen
	pairCtx := c.pairCtx
	relay := c.relay
	nodes := toNodeEntries(c.nodes)
	c.mu.RUnlock()

	var logOut io.Writer
	if c.logWriter != nil {
		logOut = c.logWriter
	}

	srv, err := socks.Start(socks.Config{
		Log:                logOut,
		Nodes:              nodes,
		Dialer:             &clientNodeDialer{c: c},
		ExitDial:           c.DialExit,
		ExitPeerRelayDial:  c.DialExitPeerRelay,
		ExitDirectDial:     c.DialExitDirect,
		ExitDegradedRelays: c.degradedRelays,
		OnExitReset:        c.ClearExitDegraded,
		DirectHosts:        proxyDirectHosts(relay),
		ResolveDirect:      c.proxyResolveDirect(),
		NoAuth:             true,
	})
	if err != nil {
		return nil, err
	}

	p := &Proxy{srv: srv, client: c}

	c.mu.Lock()
	if c.closed || c.ctx.Err() != nil {
		c.mu.Unlock()
		_ = srv.Close()
		return nil, ErrClosed
	}
	if !c.paired || c.authGen != gen {
		c.mu.Unlock()
		_ = srv.Close()
		return nil, ErrNotPaired
	}
	for ip := range c.bypassIPs {
		srv.AddBypassIP(ip)
	}
	c.proxies[p] = struct{}{}
	c.mu.Unlock()

	p.watchMu.Lock()
	if ctx != nil {
		p.stopWatch = context.AfterFunc(ctx, func() {
			_ = p.Close()
		})
	}
	if pairCtx != nil {
		p.stopClientWatch = context.AfterFunc(pairCtx, func() {
			_ = p.Close()
		})
	} else {
		p.stopClientWatch = context.AfterFunc(c.ctx, func() {
			_ = p.Close()
		})
	}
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

func (p *Proxy) resetExit() {
	if p != nil && p.srv != nil {
		p.srv.ResetExit()
	}
}

func (p *Proxy) addBypassIP(ip netip.Addr) {
	if p != nil && p.srv != nil {
		p.srv.AddBypassIP(ip)
	}
}

// proxyDirectHosts returns the deduplicated list of control-plane hosts (the
// configured relay plus default STUN servers) that should always route direct
// instead of entering an active exit tunnel.
func proxyDirectHosts(relay string) []string {
	capHint := len(stun.DefaultSecondaries) + 1
	hosts := make([]string, 0, capHint)
	seen := make(map[string]struct{}, capHint)
	add := func(raw string) {
		h := proxyutil.NormalizeDirectHost(raw)
		if h == "" {
			return
		}
		if _, dup := seen[h]; dup {
			return
		}
		seen[h] = struct{}{}
		hosts = append(hosts, h)
	}
	add(relay)
	for _, raw := range stun.DefaultSecondaries {
		add(raw)
	}
	return hosts
}

func (c *Client) proxyResolveDirect() func(ctx context.Context, host string) ([]netip.Addr, error) {
	if c.resolveDirect != nil {
		fn := c.resolveDirect
		return func(ctx context.Context, host string) ([]netip.Addr, error) {
			ip, err := fn(ctx, host)
			if err != nil {
				return nil, err
			}
			if !ip.IsValid() {
				return nil, nil
			}
			return []netip.Addr{ip}, nil
		}
	}
	if c.resolver != nil {
		getRes := c.resolver
		return func(ctx context.Context, host string) ([]netip.Addr, error) {
			if r := getRes(); r != nil {
				return r.LookupNetIP(ctx, "ip", host)
			}
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	return nil
}

// Close stops the proxy listener, closes active connections, and waits for the
// listener goroutine to exit. Close is safe for concurrent use and idempotent.
func (p *Proxy) Close() error {
	p.closeOnce.Do(func() {
		if p.client != nil {
			p.client.mu.Lock()
			delete(p.client.proxies, p)
			p.client.mu.Unlock()
		}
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
