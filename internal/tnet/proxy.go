package tnet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
)

// Proxy is an unauthenticated loopback-only mixed SOCKS5/HTTP proxy backed by
// a Client's scoped relay pool, node pool, and exit client.
const (
	proxyListenerProbeTimeout = exit.DefaultListenerProbeTimeout
	proxyResumeProbeTimeout   = exitdial.DefaultResumeProbeTimeout
)

type Proxy struct {
	nodePool           *exitdial.NodePool
	exitClient         *exit.Client
	mixed              *exit.MixedServer
	serveDone          chan struct{}
	resumeProbeTimeout time.Duration
	checkListener      func(time.Duration) (string, bool, error)

	rewriteMu    sync.Mutex
	rewriteHosts map[string]struct{}

	client *Client

	closeOnce sync.Once
	closeErr  error

	watchMu         sync.Mutex
	watchClosed     bool
	stopWatch       func() bool
	stopClientWatch func() bool
}

// beforeProxyWatchHook is an unexported test seam invoked in ListenProxy
// between registering p in c.proxies and acquiring p.watchMu.
var beforeProxyWatchHook func(*Proxy)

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
	if err := d.c.checkPairedLocked(); err != nil {
		return nil, err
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
	if err := c.checkPairedLocked(); err != nil {
		c.mu.RUnlock()
		return nil, err
	}
	gen := c.authGen
	pairCtx := c.pairCtx
	relay := c.relay
	nodes := toNodeEntries(c.nodes)
	c.mu.RUnlock()

	device.QuietStdLog()

	var logOut io.Writer = io.Discard
	if c.logWriter != nil {
		logOut = c.logWriter
	}

	exitCfg := c.ExitClientConfig(logOut, nil)
	if exitCfg.Log == nil {
		exitCfg.Log = logOut
	}

	p := &Proxy{
		nodePool: exitdial.NewNodePool(exitdial.NodePoolConfig{
			Dialer:      &clientNodeDialer{c: c},
			DialTimeout: func() time.Duration { return exitdial.DefaultNodeDialTimeout },
		}),
		exitClient:   exit.NewClient(exitCfg),
		rewriteHosts: make(map[string]struct{}),
		serveDone:    make(chan struct{}),
		client:       c,
	}

	mixed, err := exit.NewMixedServer(exit.MixedConfig{
		Addr:              "127.0.0.1:0",
		Client:            p.exitClient,
		DirectWhenNoExit:  true,
		DisableUDP:        true,
		AcceptAnyAuth:     true,
		DialTunn:          p.dialTunn,
		ShouldRewriteTunn: p.shouldRewriteTunn,
		DirectHosts:       exitdial.DirectHosts(relay),
		ResolveDirect:     c.proxyResolveDirect(),
		Log:               logOut,
		LogPrefix:         "tunn.sh: socks",
	})
	if err != nil {
		p.nodePool.Close()
		_ = p.exitClient.Close()
		return nil, err
	}
	ln, err := mixed.Listen()
	if err != nil {
		_ = mixed.Close()
		p.nodePool.Close()
		_ = p.exitClient.Close()
		return nil, err
	}
	p.mixed = mixed
	p.updateNodeEntries(nodes)

	go func() {
		defer close(p.serveDone)
		_ = mixed.Serve(ln)
	}()

	c.mu.Lock()
	err = c.checkPairedLocked()
	if err == nil && c.authGen != gen {
		err = ErrNotPaired
	}
	if err != nil {
		c.mu.Unlock()
		_ = p.closeResources()
		return nil, err
	}
	for ip := range c.bypassIPs {
		p.addBypassIP(ip)
	}
	c.proxies[p] = struct{}{}
	c.mu.Unlock()

	if hook := beforeProxyWatchHook; hook != nil {
		hook(p)
	}

	p.watchMu.Lock()
	alreadyClosed := p.watchClosed
	if !alreadyClosed && c.ctx.Err() == nil && (pairCtx == nil || pairCtx.Err() == nil) && (ctx == nil || ctx.Err() == nil) {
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
	}
	p.watchMu.Unlock()

	if alreadyClosed || c.ctx.Err() != nil || (pairCtx != nil && pairCtx.Err() != nil) || (ctx != nil && ctx.Err() != nil) {
		_ = p.Close()
		if c.ctx.Err() != nil {
			return nil, ErrClosed
		}
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrNotPaired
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
	if addr := p.mixed.Addr(); addr != nil {
		return addr.String()
	}
	return ""
}

// UpdateNodes replaces the proxy's node table without mutating the parent
// Client's node table.
func (p *Proxy) UpdateNodes(nodes []Node) {
	p.updateNodeEntries(toNodeEntries(nodes))
}

func (p *Proxy) updateNodeEntries(nodes []exitdial.NodeEntry) {
	p.nodePool.UpdateNodes(nodes)
	p.nodePool.SyncExit(p.exitClient)
}

// SetRewriteHosts replaces the set of <node>.tunn:<port> origins whose HTTP
// Host/Origin/Referer headers are rewritten to localhost, evicting any active
// *.tunn tunnels whose rewrite mode changed.
func (p *Proxy) SetRewriteHosts(origins []string) {
	next := make(map[string]struct{}, len(origins))
	for _, raw := range origins {
		if key := httprewrite.NormalizeOrigin(raw); key != "" {
			next[key] = struct{}{}
		}
	}
	p.rewriteMu.Lock()
	p.rewriteHosts = next
	p.rewriteMu.Unlock()
	p.mixed.RefreshTunnRewrite()
}

func rewriteOriginKey(host, port string) string {
	norm := httprewrite.NormalizeHost(host)
	if _, ok := naming.ParseTunnHost(norm); !ok {
		return ""
	}
	if port == "" {
		port = "80"
	}
	return norm + ":" + port
}

func (p *Proxy) shouldRewriteHost(host, port string) bool {
	key := rewriteOriginKey(host, port)
	if key == "" {
		return false
	}
	p.rewriteMu.Lock()
	_, ok := p.rewriteHosts[key]
	p.rewriteMu.Unlock()
	return ok
}

func (p *Proxy) shouldRewriteTunn(host string, port uint16) bool {
	return p.shouldRewriteHost(host, strconv.Itoa(int(port)))
}

// SetExit selects (or clears, when node is empty) the exit node used for
// outbound public traffic, returning the resulting exit status string.
func (p *Proxy) SetExit(ctx context.Context, node string) (string, error) {
	if p.exitClient == nil {
		return string(exit.StatusIdle), errors.New("tnet: exit client unavailable")
	}
	trimmed := strings.TrimSpace(node)
	if trimmed == "" {
		st, err := p.exitClient.Select(ctx, exit.ExitNode{})
		return string(st), err
	}
	entry, pub, ok := p.nodePool.Lookup(trimmed)
	if !ok {
		return string(p.exitClient.Status()), fmt.Errorf("tnet: unknown exit node %q", trimmed)
	}
	if pub == nil || strings.TrimSpace(entry.HostKey) == "" {
		return string(p.exitClient.Status()), fmt.Errorf("tnet: exit node %q has no pinned host key", entry.Name)
	}
	target := exit.ExitNode{
		Name:    entry.Name,
		HostKey: entry.HostKey,
	}
	st, err := p.exitClient.SelectOrClear(ctx, target)
	return string(st), err
}

// SelectedExitNode returns the canonical name of the currently selected exit
// node, or "" when no exit node is selected.
func (p *Proxy) SelectedExitNode() string {
	if p == nil || p.exitClient == nil {
		return ""
	}
	return p.exitClient.SelectedNode().Name
}

// SetExitRoute updates the exit routing policy and returns its canonical form.
func (p *Proxy) SetExitRoute(raw string) (string, error) {
	return p.mixed.SetExitRoute(raw)
}

// Reset drops every pooled SSH client, exit session, and active loopback
// connection, then re-binds the loopback listener, returning the address in
// effect afterwards.
func (p *Proxy) Reset() (string, error) {
	p.nodePool.Reset()
	if p.exitClient != nil {
		p.exitClient.Reset()
	}
	addr, err := p.mixed.Reset()
	if errors.Is(err, exit.ErrMixedServerClosed) {
		return "", ErrClosed
	}
	return addr, err
}

// Resume verifies the loopback listener and pooled node SSH clients after a
// mobile background -> foreground switch without tearing down healthy streams.
// If the loopback listener is still alive, pooled node SSH clients are probed
// concurrently (dropping only dead/blackholed clients) and idle/dead exit
// sessions are flushed while healthy *.tunn streams stay open. If the loopback
// listener had to be rebound, the node pool and exit client are fully reset.
func (p *Proxy) Resume() (string, error) {
	check := p.mixed.CheckAndEnsureListener
	if p.checkListener != nil {
		check = p.checkListener
	}
	addr, rebound, err := check(proxyListenerProbeTimeout)
	if err != nil {
		if errors.Is(err, exit.ErrMixedServerClosed) {
			return "", ErrClosed
		}
		return "", err
	}
	if rebound {
		p.nodePool.Reset()
		if p.exitClient != nil {
			p.exitClient.Reset()
		}
		return addr, nil
	}
	probeTimeout := p.resumeProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = proxyResumeProbeTimeout
	}
	p.nodePool.ProbeAll(probeTimeout)
	if p.exitClient != nil {
		p.exitClient.FlushIdle()
	}
	return addr, nil
}

func (p *Proxy) resetExit() {
	if p != nil && p.exitClient != nil {
		p.exitClient.Reset()
	}
}

func (p *Proxy) addBypassIP(ip netip.Addr) {
	if p != nil && p.mixed != nil {
		p.mixed.AddBypassIP(ip)
	}
}

func (p *Proxy) isBypassIP(ip netip.Addr) bool {
	if p == nil || p.mixed == nil {
		return false
	}
	return p.mixed.IsBypassIP(ip)
}

func (p *Proxy) dialTunn(ctx context.Context, node string, port uint16) (net.Conn, error) {
	conn, err := p.nodePool.DialNode(ctx, node, strconv.Itoa(int(port)))
	if err == nil {
		return conn, nil
	}
	code := exit.SOCKS5RepHostUnreachable
	var ne *exitdial.NodeError
	if errors.As(err, &ne) && ne.Kind == exitdial.NodeErrChannel {
		code = exit.SOCKS5RepConnectionRefused
	}
	return nil, &exit.SOCKS5ReplyError{Code: code, Err: err}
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

func (p *Proxy) closeResources() error {
	err := p.mixed.Close()
	<-p.serveDone
	p.nodePool.Close()
	if p.exitClient != nil {
		_ = p.exitClient.Close()
	}
	return err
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
		p.watchClosed = true
		stop := p.stopWatch
		stopClient := p.stopClientWatch
		p.stopWatch = nil
		p.stopClientWatch = nil
		p.watchMu.Unlock()
		if stop != nil {
			stop()
		}
		if stopClient != nil {
			stopClient()
		}
		p.closeErr = p.closeResources()
	})
	return p.closeErr
}
