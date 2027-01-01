package exitdial

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/naming"
)

// DefaultKeepaliveTimeout bounds a single SSH keepalive probe when
// NodePoolConfig.KeepaliveTimeout is unset.
const DefaultKeepaliveTimeout = 10 * time.Second

// DefaultResumeProbeTimeout bounds a single SSH keepalive probe in
// NodePool.ProbeAll when timeout <= 0 (matching tunn_ssh_probe responsiveness).
const DefaultResumeProbeTimeout = 2 * time.Second

// NodeEntry names one room node and pins its inner SSH host key (an
// authorized_keys line). HostKey is required: a node without a pinned key is
// not routed, since the relay's answer alone must not decide who the node is.
type NodeEntry struct {
	Name    string `json:"name"`
	HostKey string `json:"host_key"`
}

// NodeDialer reaches one node's inner sshd. Dial returns a connected SSH client
// plus a release func that tears down the dialer's own machinery (the link dial
// session feeding the client); closing the client alone would leave it alive.
type NodeDialer interface {
	Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (client *ssh.Client, release func(), err error)
}

// RawNodeDialer is an optional interface implemented by NodeDialers that can
// establish a raw transport connection directly to a node's inner sshd (port
// 22) without performing an inner SSH handshake.
type RawNodeDialer interface {
	DialRaw(ctx context.Context, node string) (net.Conn, error)
}

// NodeErrorKind categorizes failures returned by NodePool.DialNode so callers
// (e.g. SOCKS5 reply codes or 502 diagnostic pages) can map them without string
// matching.
type NodeErrorKind int

const (
	NodeErrUnknown NodeErrorKind = iota + 1
	NodeErrNoHostKey
	NodeErrDial
	NodeErrReplaced
	NodeErrChannel
)

// NodeError is a structured error returned by NodePool.DialNode.
type NodeError struct {
	Kind NodeErrorKind
	Node string
	Port string
	Err  error
}

func (e *NodeError) Error() string {
	switch e.Kind {
	case NodeErrUnknown:
		return fmt.Sprintf("unknown node %q", e.Node)
	case NodeErrNoHostKey:
		return fmt.Sprintf("node %q has no pinned host key", e.Node)
	case NodeErrReplaced:
		return fmt.Sprintf("node %s changed while dialing", e.Node)
	case NodeErrChannel:
		return fmt.Sprintf("node %s port %s: %v", e.Node, e.Port, e.Err)
	default:
		return fmt.Sprintf("node %s: %v", e.Node, e.Err)
	}
}

func (e *NodeError) Unwrap() error { return e.Err }

// NodeKey normalizes a node name (with or without a trailing ".tunn" or ".")
// into the canonical map key used by NodePool.
func NodeKey(name string) string {
	k := strings.ToLower(strings.TrimRight(strings.TrimSpace(name), "."))
	k = strings.TrimSuffix(k, naming.TargetSuffix)
	return strings.TrimSpace(k)
}

// NodePoolConfig configures a NodePool.
type NodePoolConfig struct {
	Dialer NodeDialer
	// DialTimeout returns the timeout for a single node dial and SSH channel
	// open. Optional; defaults to DefaultNodeDialTimeout (15s).
	DialTimeout func() time.Duration
	// DialChannel overrides opening a direct-tcpip channel on a pooled SSH
	// client. Optional; defaults to DialSSHChannel (cl.DialContext with a
	// bounded timeout). Exposed for unit testing.
	DialChannel func(ctx context.Context, cl *ssh.Client, port string, timeout time.Duration) (net.Conn, error)
	// AllowDynamicNodes enables lazy allocation of node entries on DialNode
	// without prior UpdateNodes registration. When true, DialNode allocates a
	// dynamic node entry for valid node names and passes hostKey == nil to
	// Dialer.Dial, leaving host-key verification and pinning to the Dialer.
	// Defaults to false so callers relying on strict UpdateNodes pinning
	// (e.g. mobile tnet.Proxy) reject unregistered nodes with NodeErrUnknown.
	AllowDynamicNodes bool
	// IdleTimeout, when > 0, periodically reaps idle pooled SSH clients (those
	// with zero active connections) whose last activity is at least IdleTimeout
	// old.
	IdleTimeout time.Duration
	// KeepaliveInterval, when > 0, periodically sends SSH keepalive probes
	// ("keepalive@openssh.com") on each pooled SSH client and drops clients
	// whose probe fails or times out.
	KeepaliveInterval time.Duration
	// KeepaliveTimeout bounds a single keepalive probe. Optional; defaults to
	// DefaultKeepaliveTimeout (10s).
	KeepaliveTimeout time.Duration
	// SendKeepalive overrides sending a single keepalive probe on a pooled SSH
	// client. Optional; defaults to sendSSHKeepalive. Exposed for unit testing.
	SendKeepalive func(ctx context.Context, cl *ssh.Client) error
	// Logf optionally receives diagnostic lines (e.g. idle reaping, keepalive
	// drops, idle flush). Nil discards them.
	Logf func(format string, args ...any)
}

// NodePool manages one pooled *ssh.Client per room node, serializing concurrent
// dials for the same node without holding a mutex across network I/O. Calling
// Reset, Close, or UpdateNodes immediately cancels any in-flight dials rather
// than blocking behind a stalled 15s network dial.
type NodePool struct {
	dialer            NodeDialer
	dialTimeout       func() time.Duration
	dialChannel       func(ctx context.Context, cl *ssh.Client, port string, timeout time.Duration) (net.Conn, error)
	allowDynamic      bool
	idleTimeout       time.Duration
	keepaliveInterval time.Duration
	keepaliveTimeout  time.Duration
	sendKeepalive     func(ctx context.Context, cl *ssh.Client) error
	logf              func(format string, args ...any)

	active atomic.Int64

	mu     sync.Mutex
	nodes  map[string]*nodeState
	closed bool
	stop   chan struct{}
}

// NewNodePool creates an empty NodePool.
func NewNodePool(cfg NodePoolConfig) *NodePool {
	dialCh := cfg.DialChannel
	if dialCh == nil {
		dialCh = DialSSHChannel
	}
	sendKA := cfg.SendKeepalive
	if sendKA == nil {
		sendKA = sendSSHKeepalive
	}
	kaTimeout := cfg.KeepaliveTimeout
	if kaTimeout <= 0 {
		kaTimeout = DefaultKeepaliveTimeout
	}
	p := &NodePool{
		dialer:            cfg.Dialer,
		dialTimeout:       cfg.DialTimeout,
		dialChannel:       dialCh,
		allowDynamic:      cfg.AllowDynamicNodes,
		idleTimeout:       cfg.IdleTimeout,
		keepaliveInterval: cfg.KeepaliveInterval,
		keepaliveTimeout:  kaTimeout,
		sendKeepalive:     sendKA,
		logf:              cfg.Logf,
		nodes:             map[string]*nodeState{},
	}
	if p.idleTimeout > 0 {
		p.stop = make(chan struct{})
		go p.reapLoop(p.stop)
	}
	return p
}

func (p *NodePool) log(format string, args ...any) {
	if p.logf != nil {
		p.logf(format, args...)
	}
}

func (p *NodePool) timeout() time.Duration {
	if p.dialTimeout != nil {
		if d := p.dialTimeout(); d > 0 {
			return d
		}
	}
	return DefaultNodeDialTimeout
}

// ActiveConns returns the number of active forwarded connections across all
// pooled nodes.
func (p *NodePool) ActiveConns() int {
	if p == nil {
		return 0
	}
	n := p.active.Load()
	if n < 0 {
		return 0
	}
	return int(n)
}

// DialSSHChannel opens a direct-tcpip channel to localhost:<port> on cl using
// cl.DialContext bounded by timeout (and ctx), so a half-open SSH connection
// cannot wedge callers indefinitely. Using "localhost" lets the remote node's
// sshd try 127.0.0.1 first and fall back to [::1] for IPv6-only dev servers.
func DialSSHChannel(ctx context.Context, cl *ssh.Client, port string, timeout time.Duration) (net.Conn, error) {
	if timeout <= 0 {
		timeout = DefaultNodeDialTimeout
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return cl.DialContext(dctx, "tcp", net.JoinHostPort("localhost", port))
}

func sendSSHKeepalive(ctx context.Context, cl *ssh.Client) error {
	errCh := make(chan error, 1)
	go func() {
		_, _, err := cl.SendRequest("keepalive@openssh.com", true, nil)
		errCh <- err
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		_ = cl.Close()
		<-errCh
		return ctx.Err()
	}
}

// UpdateNodes replaces the node map atomically. A node that is removed, or
// whose host key changed, has its pooled SSH client closed and any in-flight
// dial cancelled immediately without blocking; a node that keeps its host key
// keeps its pool.
func (p *NodePool) UpdateNodes(nodes []NodeEntry) {
	next := make(map[string]*nodeState, len(nodes))
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	prev := p.nodes
	for _, e := range nodes {
		key := NodeKey(e.Name)
		if key == "" {
			continue
		}
		if old := prev[key]; old != nil && !old.dynamic && old.hostKey == strings.TrimSpace(e.HostKey) {
			next[key] = old
			continue
		}
		next[key] = newNodeState(e)
	}
	p.nodes = next
	p.mu.Unlock()

	for key, old := range prev {
		if next[key] != old {
			old.close()
		}
	}
}

// SyncExit clears exitClient's selected exit node if it is no longer present in
// the pool, lost its pinned host key, or rotated its host key.
func (p *NodePool) SyncExit(exitClient *exit.Client) {
	if exitClient == nil {
		return
	}
	sel := exitClient.SelectedNode()
	if sel.Name == "" {
		return
	}
	entry, pub, ok := p.Lookup(sel.Name)
	if !ok || pub == nil || strings.TrimSpace(entry.HostKey) == "" || strings.TrimSpace(entry.HostKey) != strings.TrimSpace(sel.HostKey) {
		exitClient.ClearIfSelected(sel)
	}
}

// Lookup returns the current NodeEntry and parsed public key for name.
func (p *NodePool) Lookup(name string) (NodeEntry, ssh.PublicKey, bool) {
	key := NodeKey(name)
	if key == "" {
		return NodeEntry{}, nil, false
	}
	p.mu.Lock()
	ns := p.nodes[key]
	p.mu.Unlock()
	if ns == nil {
		return NodeEntry{}, nil, false
	}
	return ns.entry, ns.pub, true
}

func (p *NodePool) isCurrent(key string, ns *nodeState) bool {
	p.mu.Lock()
	cur := p.nodes[key]
	p.mu.Unlock()
	return cur == ns
}

// Reset cancels all in-flight node dials and closes all pooled SSH clients
// without blocking on network I/O, while keeping the registered node entries.
func (p *NodePool) Reset() {
	p.mu.Lock()
	states := make([]*nodeState, 0, len(p.nodes))
	for _, ns := range p.nodes {
		states = append(states, ns)
	}
	p.mu.Unlock()
	for _, ns := range states {
		ns.reset()
	}
}

// FlushIdle closes every idle pooled SSH client (those with zero active
// connections and no in-flight dial), preserving nodes with active streams
// across brief network changes.
func (p *NodePool) FlushIdle() {
	p.evictIdle(0, "network change: flushing")
}

// ProbeAll concurrently sends a bounded SSH keepalive probe
// ("keepalive@openssh.com") on every live pooled *ssh.Client without holding
// pool or node mutexes across network I/O. Healthy clients remain pooled with
// zero disruption to active direct-tcpip channels, while dead or blackholed
// clients are dropped immediately via ns.drop(cl).
func (p *NodePool) ProbeAll(timeout time.Duration) {
	if p == nil {
		return
	}
	if timeout <= 0 {
		timeout = DefaultResumeProbeTimeout
	}

	type probeTarget struct {
		ns     *nodeState
		cl     *ssh.Client
		genCtx context.Context
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	targets := make([]probeTarget, 0, len(p.nodes))
	for _, ns := range p.nodes {
		ns.mu.Lock()
		if !ns.closed && ns.client != nil {
			targets = append(targets, probeTarget{
				ns:     ns,
				cl:     ns.client,
				genCtx: ns.genCtx,
			})
		}
		ns.mu.Unlock()
	}
	p.mu.Unlock()

	if len(targets) == 0 {
		return
	}

	var wg sync.WaitGroup
	wg.Add(len(targets))
	for _, tgt := range targets {
		go func(t probeTarget) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(t.genCtx, timeout)
			err := p.sendKeepalive(probeCtx, t.cl)
			cancel()
			if err != nil && t.genCtx.Err() == nil {
				p.log("exitdial: resume probe failed for node %s (%v); dropping client", t.ns.entry.Name, err)
				t.ns.drop(t.cl)
			}
		}(tgt)
	}
	wg.Wait()
}

// Close cancels all in-flight node dials, stops idle reaping and keepalives,
// closes all pooled SSH clients, and clears the node map without blocking on
// network I/O. Close is safe to call multiple times.
func (p *NodePool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	prev := p.nodes
	p.nodes = nil
	stop := p.stop
	p.stop = nil
	p.mu.Unlock()

	if stop != nil {
		close(stop)
	}
	for _, ns := range prev {
		ns.close()
	}
}

func (p *NodePool) reapLoop(stop <-chan struct{}) {
	tick := p.idleTimeout / 4
	if tick < 10*time.Millisecond {
		tick = 10 * time.Millisecond
	}
	if tick > time.Minute {
		tick = time.Minute
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			p.evictIdle(p.idleTimeout, "reaping")
		}
	}
}

type evictedNode struct {
	name      string
	cl        *ssh.Client
	rel       func()
	kaCancel  context.CancelFunc
	genCancel context.CancelFunc
}

func (p *NodePool) evictIdle(minIdle time.Duration, reason string) {
	now := time.Now()
	var evicted []evictedNode

	p.mu.Lock()
	for key, ns := range p.nodes {
		ns.mu.Lock()
		if ns.closed || ns.dialing || ns.active > 0 {
			ns.mu.Unlock()
			continue
		}
		if minIdle > 0 && now.Sub(ns.lastUsed) < minIdle {
			ns.mu.Unlock()
			continue
		}
		if ns.client != nil {
			ev := evictedNode{
				name:     ns.entry.Name,
				cl:       ns.client,
				rel:      ns.release,
				kaCancel: ns.kaCancel,
			}
			ns.client = nil
			ns.release = nil
			ns.kaCancel = nil
			ns.gen++
			if ns.dynamic {
				ns.closed = true
				ev.genCancel = ns.genCancel
				ns.genCancel = nil
				delete(p.nodes, key)
			}
			evicted = append(evicted, ev)
		} else if ns.dynamic {
			ns.closed = true
			genCancel := ns.genCancel
			ns.genCancel = nil
			delete(p.nodes, key)
			if genCancel != nil {
				evicted = append(evicted, evictedNode{genCancel: genCancel})
			}
		}
		ns.mu.Unlock()
	}
	p.mu.Unlock()

	for _, ev := range evicted {
		if ev.cl != nil {
			p.log("exitdial: %s idle ssh client for node %s", reason, ev.name)
		}
		if ev.kaCancel != nil {
			ev.kaCancel()
		}
		if ev.genCancel != nil {
			ev.genCancel()
		}
		if ev.rel != nil {
			ev.rel()
		}
		if ev.cl != nil {
			_ = ev.cl.Close()
		}
	}
}

func (p *NodePool) keepaliveLoop(ctx context.Context, ns *nodeState, cl *ssh.Client) {
	t := time.NewTicker(p.keepaliveInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			probeCtx, cancel := context.WithTimeout(ctx, p.keepaliveTimeout)
			err := p.sendKeepalive(probeCtx, cl)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					p.log("exitdial: keepalive failed for node %s (%v); dropping client", ns.entry.Name, err)
					ns.drop(cl)
				}
				return
			}
		}
	}
}

func (p *NodePool) lookupOrCreate(key, rawNode string) (*nodeState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		if p.allowDynamic {
			return nil, &NodeError{
				Kind: NodeErrReplaced,
				Node: rawNode,
				Err:  errors.New("node pool closed"),
			}
		}
		return nil, &NodeError{Kind: NodeErrUnknown, Node: rawNode}
	}
	ns := p.nodes[key]
	if ns == nil && p.allowDynamic {
		if !naming.ValidName(key) {
			return nil, &NodeError{Kind: NodeErrUnknown, Node: rawNode}
		}
		ns = newNodeState(NodeEntry{Name: key})
		ns.dynamic = true
		ns.lastUsed = time.Now()
		p.nodes[key] = ns
	}
	if ns == nil {
		return nil, &NodeError{Kind: NodeErrUnknown, Node: rawNode}
	}
	return ns, nil
}

// DialNode connects to <port> on the named node. Port 22 connects directly to
// the node's inner sshd over a raw transport connection when the dialer
// implements RawNodeDialer; all other ports open a direct-tcpip stream to
// localhost:<port> over the node's pooled SSH client.
func (p *NodePool) DialNode(ctx context.Context, node, port string) (net.Conn, error) {
	key := NodeKey(node)
	ns, err := p.lookupOrCreate(key, node)
	if err != nil {
		return nil, err
	}
	if !ns.dynamic && ns.pub == nil {
		return nil, &NodeError{Kind: NodeErrNoHostKey, Node: ns.entry.Name}
	}

	if err := ctx.Err(); err != nil {
		return nil, &NodeError{Kind: NodeErrDial, Node: ns.entry.Name, Err: err}
	}

	timeout := p.timeout()

	if port == "22" {
		if rawDialer, ok := p.dialer.(RawNodeDialer); ok {
			return p.dialRaw(ctx, key, ns, rawDialer, timeout)
		}
	}

	// Fast path: reuse an already-pooled SSH client concurrently.
	if cl := ns.acquireClient(p); cl != nil {
		conn, err := p.dialChannel(ctx, cl, port, timeout)
		if err == nil {
			return &trackedNodeConn{Conn: conn, ns: ns, pool: p}, nil
		}
		ns.releaseUse(p)
		if !isChannelTransportError(ctx, err) {
			return nil, &NodeError{Kind: NodeErrChannel, Node: ns.entry.Name, Port: port, Err: err}
		}
		ns.drop(cl)
	}

	// Slow path: serialize per-node SSH dials without holding ns.mu across
	// network I/O, so Reset/Close/UpdateNodes can cancel in-flight dials
	// immediately. The shared dial context is derived from the node generation
	// lifecycle context (ns.genCtx) + timeout rather than the triggering
	// caller's ctx, so one caller cancelling a speculative request never aborts
	// the shared P2P+SSH dial for concurrent waiters.
	for {
		if err := ctx.Err(); err != nil {
			return nil, &NodeError{Kind: NodeErrDial, Node: ns.entry.Name, Err: err}
		}
		ns.mu.Lock()
		if ns.closed {
			wasDynamic := ns.dynamic
			ns.mu.Unlock()
			if wasDynamic && p.allowDynamic {
				fresh, lerr := p.lookupOrCreate(key, node)
				if lerr != nil {
					return nil, lerr
				}
				ns = fresh
				continue
			}
			return nil, &NodeError{
				Kind: NodeErrReplaced,
				Node: ns.entry.Name,
				Err:  errors.New("node reset or replaced during dial"),
			}
		}
		if cl := ns.client; cl != nil {
			ns.active++
			ns.lastUsed = time.Now()
			p.active.Add(1)
			ns.mu.Unlock()
			conn, err := p.dialChannel(ctx, cl, port, timeout)
			if err == nil {
				return &trackedNodeConn{Conn: conn, ns: ns, pool: p}, nil
			}
			ns.releaseUse(p)
			if isChannelTransportError(ctx, err) {
				ns.drop(cl)
			}
			return nil, &NodeError{Kind: NodeErrChannel, Node: ns.entry.Name, Port: port, Err: err}
		}
		if ns.dialing {
			attempt := ns.dialAttempt
			ns.mu.Unlock()
			select {
			case <-attempt.done:
				if attempt.replaced {
					return nil, &NodeError{
						Kind: NodeErrReplaced,
						Node: ns.entry.Name,
						Err:  errors.New("node reset or replaced during dial"),
					}
				}
				if attempt.err != nil {
					ns.mu.Lock()
					closed := ns.closed
					ns.mu.Unlock()
					if closed {
						return nil, &NodeError{
							Kind: NodeErrReplaced,
							Node: ns.entry.Name,
							Err:  errors.New("node reset or replaced during dial"),
						}
					}
					return nil, &NodeError{Kind: NodeErrDial, Node: ns.entry.Name, Err: attempt.err}
				}
				continue
			case <-ctx.Done():
				return nil, &NodeError{Kind: NodeErrDial, Node: ns.entry.Name, Err: ctx.Err()}
			}
		}

		// We are the single in-flight dialer for this node.
		gen := ns.gen
		genCtx := ns.genCtx
		dctx, cancel := context.WithTimeout(genCtx, timeout)
		attempt := &nodeDialAttempt{done: make(chan struct{})}
		ns.dialing = true
		ns.dialAttempt = attempt
		ns.dialCancel = cancel
		ns.mu.Unlock()

		go func() {
			defer cancel()
			cl, release, err := p.dialer.Dial(dctx, ns.entry.Name, ns.pub)
			if err != nil {
				ns.mu.Lock()
				ns.lastUsed = time.Now()
				if ns.dialAttempt == attempt {
					ns.dialing = false
					ns.dialCancel = nil
					ns.dialAttempt = nil
				}
				ns.mu.Unlock()
				attempt.finish(false, err)
				return
			}

			stale := !p.isCurrent(key, ns)
			var kaCtx context.Context
			ns.mu.Lock()
			if stale || ns.closed || ns.gen != gen {
				if ns.dialAttempt == attempt {
					ns.dialing = false
					ns.dialCancel = nil
					ns.dialAttempt = nil
				}
				ns.mu.Unlock()
				_ = cl.Close()
				if release != nil {
					release()
				}
				attempt.finish(true, nil)
				return
			}
			ns.client = cl
			ns.release = release
			ns.lastUsed = time.Now()
			if p.keepaliveInterval > 0 {
				var kaCancel context.CancelFunc
				kaCtx, kaCancel = context.WithCancel(ns.genCtx)
				ns.kaCancel = kaCancel
			}
			if ns.dialAttempt == attempt {
				ns.dialing = false
				ns.dialCancel = nil
				ns.dialAttempt = nil
			}
			ns.mu.Unlock()
			if kaCtx != nil {
				go p.keepaliveLoop(kaCtx, ns, cl)
			}
			attempt.finish(false, nil)
		}()

		select {
		case <-attempt.done:
			if attempt.replaced {
				return nil, &NodeError{
					Kind: NodeErrReplaced,
					Node: ns.entry.Name,
					Err:  errors.New("node reset or replaced during dial"),
				}
			}
			if attempt.err != nil {
				return nil, &NodeError{Kind: NodeErrDial, Node: ns.entry.Name, Err: attempt.err}
			}
			continue
		case <-ctx.Done():
			return nil, &NodeError{Kind: NodeErrDial, Node: ns.entry.Name, Err: ctx.Err()}
		}
	}
}

func (p *NodePool) dialRaw(ctx context.Context, key string, ns *nodeState, rawDialer RawNodeDialer, timeout time.Duration) (net.Conn, error) {
	ns.mu.Lock()
	if ns.closed {
		ns.mu.Unlock()
		return nil, &NodeError{
			Kind: NodeErrReplaced,
			Node: ns.entry.Name,
			Err:  errors.New("node reset or replaced during dial"),
		}
	}
	gen := ns.gen
	genCtx := ns.genCtx
	ns.mu.Unlock()

	dctx, cancel := context.WithTimeout(ctx, timeout)
	stop := context.AfterFunc(genCtx, cancel)
	defer stop()
	defer cancel()

	conn, err := rawDialer.DialRaw(dctx, ns.entry.Name)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &NodeError{Kind: NodeErrDial, Node: ns.entry.Name, Err: ctx.Err()}
		}
		stale := !p.isCurrent(key, ns)
		ns.mu.Lock()
		replaced := stale || ns.closed || ns.gen != gen
		ns.mu.Unlock()
		if replaced {
			return nil, &NodeError{
				Kind: NodeErrReplaced,
				Node: ns.entry.Name,
				Err:  errors.New("node reset or replaced during dial"),
			}
		}
		return nil, &NodeError{Kind: NodeErrDial, Node: ns.entry.Name, Err: err}
	}

	stale := !p.isCurrent(key, ns)
	ns.mu.Lock()
	replaced := stale || ns.closed || ns.gen != gen
	if !replaced {
		ns.active++
		ns.lastUsed = time.Now()
		p.active.Add(1)
	}
	ns.mu.Unlock()
	if replaced {
		_ = conn.Close()
		return nil, &NodeError{
			Kind: NodeErrReplaced,
			Node: ns.entry.Name,
			Err:  errors.New("node reset or replaced during dial"),
		}
	}
	return &trackedNodeConn{Conn: conn, ns: ns, pool: p}, nil
}

// isChannelTransportError reports whether an error from opening a direct-tcpip
// channel indicates a dead or wedged underlying SSH transport (which warrants
// dropping the pooled *ssh.Client), rather than a remote channel refusal
// (*ssh.OpenChannelError, proving the SSH transport is alive) or caller
// context cancellation.
func isChannelTransportError(callerCtx context.Context, err error) bool {
	if err == nil {
		return false
	}
	var openErr *ssh.OpenChannelError
	if errors.As(err, &openErr) {
		return false
	}
	if callerCtx.Err() != nil || errors.Is(err, context.Canceled) {
		return false
	}
	return true
}

type trackedNodeConn struct {
	net.Conn
	ns   *nodeState
	pool *NodePool
	once sync.Once
}

func (c *trackedNodeConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { c.ns.releaseUse(c.pool) })
	return err
}

// CloseWrite forwards a half-close to the underlying SSH channel or transport
// so splice helpers deliver a clean EOF without hard-closing the stream.
func (c *trackedNodeConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

func (c *trackedNodeConn) Unwrap() net.Conn { return c.Conn }

type nodeDialAttempt struct {
	done     chan struct{}
	once     sync.Once
	replaced bool
	err      error
}

func (a *nodeDialAttempt) finish(replaced bool, err error) {
	a.once.Do(func() {
		a.replaced = replaced
		a.err = err
		close(a.done)
	})
}

type nodeState struct {
	entry   NodeEntry
	hostKey string
	pub     ssh.PublicKey
	dynamic bool

	mu          sync.Mutex
	client      *ssh.Client
	release     func()
	kaCancel    context.CancelFunc
	active      int
	lastUsed    time.Time
	gen         uint64
	genCtx      context.Context
	genCancel   context.CancelFunc
	closed      bool
	dialing     bool
	dialAttempt *nodeDialAttempt
	dialCancel  context.CancelFunc
}

func newNodeState(e NodeEntry) *nodeState {
	genCtx, genCancel := context.WithCancel(context.Background())
	ns := &nodeState{
		entry:     e,
		hostKey:   strings.TrimSpace(e.HostKey),
		genCtx:    genCtx,
		genCancel: genCancel,
		lastUsed:  time.Now(),
	}
	if strings.TrimSpace(e.HostKey) != "" {
		if pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(e.HostKey)); err == nil {
			ns.pub = pub
		}
	}
	return ns
}

func (ns *nodeState) current() *ssh.Client {
	ns.mu.Lock()
	cl := ns.client
	ns.mu.Unlock()
	return cl
}

func (ns *nodeState) acquireClient(p *NodePool) *ssh.Client {
	ns.mu.Lock()
	if ns.closed || ns.client == nil {
		ns.mu.Unlock()
		return nil
	}
	cl := ns.client
	ns.active++
	ns.lastUsed = time.Now()
	p.active.Add(1)
	ns.mu.Unlock()
	return cl
}

func (ns *nodeState) releaseUse(p *NodePool) {
	ns.mu.Lock()
	if ns.active > 0 {
		ns.active--
	}
	ns.lastUsed = time.Now()
	ns.mu.Unlock()
	p.active.Add(-1)
}

func (ns *nodeState) drop(cl *ssh.Client) {
	ns.mu.Lock()
	var (
		rel      func()
		kaCancel context.CancelFunc
	)
	if ns.client == cl {
		ns.client = nil
		rel = ns.release
		ns.release = nil
		kaCancel = ns.kaCancel
		ns.kaCancel = nil
	} else {
		cl = nil
	}
	ns.mu.Unlock()

	if kaCancel != nil {
		kaCancel()
	}
	if rel != nil {
		rel()
	}
	if cl != nil {
		_ = cl.Close()
	}
}

// reset bumps the generation, immediately cancels any in-flight dial, and
// closes any pooled SSH client without holding ns.mu across I/O. Subsequent
// dials on this nodeState remain allowed (e.g. after a network roam).
func (ns *nodeState) reset() {
	ns.teardown(false)
}

// close permanently tombstones this nodeState (used on eviction by UpdateNodes
// or pool Close) in addition to cancelling any in-flight dial and closing any
// pooled SSH client.
func (ns *nodeState) close() {
	ns.teardown(true)
}

func (ns *nodeState) teardown(markClosed bool) {
	ns.mu.Lock()
	if markClosed {
		ns.closed = true
	}
	ns.gen++
	cl, rel, kaCancel := ns.client, ns.release, ns.kaCancel
	ns.client, ns.release, ns.kaCancel = nil, nil, nil
	cancel := ns.dialCancel
	ns.dialing = false
	ns.dialAttempt = nil
	ns.dialCancel = nil
	genCancel := ns.genCancel
	if !markClosed {
		ns.genCtx, ns.genCancel = context.WithCancel(context.Background())
	} else {
		ns.genCancel = nil
	}
	ns.mu.Unlock()

	if kaCancel != nil {
		kaCancel()
	}
	if cancel != nil {
		cancel()
	}
	if genCancel != nil {
		genCancel()
	}
	if rel != nil {
		rel()
	}
	if cl != nil {
		_ = cl.Close()
	}
}
