package exitdial

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/naming"
)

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
// (e.g. SOCKS5 reply codes) can map them without string matching.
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
}

// NodePool manages one pooled *ssh.Client per room node, serializing concurrent
// dials for the same node without holding a mutex across network I/O. Calling
// Reset, Close, or UpdateNodes immediately cancels any in-flight dials rather
// than blocking behind a stalled 15s network dial.
type NodePool struct {
	dialer      NodeDialer
	dialTimeout func() time.Duration
	dialChannel func(ctx context.Context, cl *ssh.Client, port string, timeout time.Duration) (net.Conn, error)

	mu    sync.Mutex
	nodes map[string]*nodeState
}

// NewNodePool creates an empty NodePool.
func NewNodePool(cfg NodePoolConfig) *NodePool {
	dialCh := cfg.DialChannel
	if dialCh == nil {
		dialCh = DialSSHChannel
	}
	return &NodePool{
		dialer:      cfg.Dialer,
		dialTimeout: cfg.DialTimeout,
		dialChannel: dialCh,
		nodes:       map[string]*nodeState{},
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

// DialSSHChannel opens a direct-tcpip channel to localhost:<port> on cl using
// cl.DialContext bounded by timeout (and ctx), so a half-open mobile SSH
// connection cannot wedge callers indefinitely. Using "localhost" lets the
// remote node's sshd try 127.0.0.1 first and fall back to [::1] for IPv6-only
// dev servers.
func DialSSHChannel(ctx context.Context, cl *ssh.Client, port string, timeout time.Duration) (net.Conn, error) {
	if timeout <= 0 {
		timeout = DefaultNodeDialTimeout
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return cl.DialContext(dctx, "tcp", net.JoinHostPort("localhost", port))
}

// UpdateNodes replaces the node map atomically. A node that is removed, or
// whose host key changed, has its pooled SSH client closed and any in-flight
// dial cancelled immediately without blocking; a node that keeps its host key
// keeps its pool.
func (p *NodePool) UpdateNodes(nodes []NodeEntry) {
	next := make(map[string]*nodeState, len(nodes))
	p.mu.Lock()
	prev := p.nodes
	for _, e := range nodes {
		key := NodeKey(e.Name)
		if key == "" {
			continue
		}
		if old := prev[key]; old != nil && old.hostKey == strings.TrimSpace(e.HostKey) {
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

// Close cancels all in-flight node dials, closes all pooled SSH clients, and
// clears the node map without blocking on network I/O.
func (p *NodePool) Close() {
	p.mu.Lock()
	prev := p.nodes
	p.nodes = nil
	p.mu.Unlock()
	for _, ns := range prev {
		ns.close()
	}
}

// DialNode connects to <port> on the named node. Port 22 connects directly to
// the node's inner sshd over a raw transport connection when the dialer
// implements RawNodeDialer; all other ports open a direct-tcpip stream to
// localhost:<port> over the node's pooled SSH client.
func (p *NodePool) DialNode(ctx context.Context, node, port string) (net.Conn, error) {
	key := NodeKey(node)
	p.mu.Lock()
	ns := p.nodes[key]
	p.mu.Unlock()
	if ns == nil {
		return nil, &NodeError{Kind: NodeErrUnknown, Node: node}
	}
	if ns.pub == nil {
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
	if cl := ns.current(); cl != nil {
		conn, err := p.dialChannel(ctx, cl, port, timeout)
		if err == nil {
			return conn, nil
		}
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
			ns.mu.Unlock()
			return nil, &NodeError{
				Kind: NodeErrReplaced,
				Node: ns.entry.Name,
				Err:  errors.New("node reset or replaced during dial"),
			}
		}
		if cl := ns.client; cl != nil {
			ns.mu.Unlock()
			conn, err := p.dialChannel(ctx, cl, port, timeout)
			if err == nil {
				return conn, nil
			}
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
			if ns.dialAttempt == attempt {
				ns.dialing = false
				ns.dialCancel = nil
				ns.dialAttempt = nil
			}
			ns.mu.Unlock()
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
	ns.mu.Unlock()
	if replaced {
		_ = conn.Close()
		return nil, &NodeError{
			Kind: NodeErrReplaced,
			Node: ns.entry.Name,
			Err:  errors.New("node reset or replaced during dial"),
		}
	}
	return conn, nil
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

	mu          sync.Mutex
	client      *ssh.Client
	release     func()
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

func (ns *nodeState) drop(cl *ssh.Client) {
	ns.mu.Lock()
	var rel func()
	if ns.client == cl {
		ns.client = nil
		rel = ns.release
		ns.release = nil
	} else {
		cl = nil
	}
	ns.mu.Unlock()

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
	cl, rel := ns.client, ns.release
	ns.client, ns.release = nil, nil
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
