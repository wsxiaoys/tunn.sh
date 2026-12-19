package exit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

// DefaultIdleTimeout is how long an idle exit transport is kept before being
// reaped, matching webproxy.Config.IdleTimeout.
const DefaultIdleTimeout = 15 * time.Minute

// Status describes the current state of an exit.Client transport.
type Status string

const (
	StatusIdle       Status = "idle"
	StatusDirect     Status = "direct"
	StatusDirectWAN  Status = "direct-wan"
	StatusUDPBlocked Status = "UDP blocked"
)

// StatusFromPathKind maps a dial path kind string to a Status value.
func StatusFromPathKind(kind string) Status {
	switch kind {
	case "", string(StatusIdle):
		return StatusIdle
	case string(StatusDirect):
		return StatusDirect
	case string(StatusDirectWAN):
		return StatusDirectWAN
	case string(StatusUDPBlocked):
		return StatusUDPBlocked
	default:
		return Status(kind)
	}
}

// Lifecycle sentinel errors returned by Client.
var (
	ErrNoExitNode   = errors.New("exit: no exit node selected")
	ErrClientClosed = errors.New("exit: client closed")
	ErrUDPBlocked   = errors.New("exit: UDP blocked")
)

// ExitNode identifies a selected exit node.
type ExitNode struct {
	Name    string
	HostKey string
}

// ExitUDPSession is the logical UDP session interface managed by Client.
// *exit.UDPSession satisfies this interface directly.
type ExitUDPSession interface {
	ID() uint16
	SendTarget(target TargetAddr, payload []byte) error
	Receive(ctx context.Context) (TargetAddr, []byte, error)
	Close() error
}

// ExitSession is the minimal transport interface managed by Client.
// *exit.Session satisfies this interface directly (callers wrapping a
// *dial.ExitConn typically return a thin wrapper whose Close closes both the
// *exit.Session and the *dial.ExitConn).
type ExitSession interface {
	DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error)
	OpenUDPSession() (ExitUDPSession, error)
	Close() error
}

// remoteIPProvider is an optional interface implemented by ExitSession
// wrappers that can report the live remote IP of the underlying QUIC transport.
type remoteIPProvider interface {
	RemoteIP() netip.Addr
}

// DialResult is returned by DialFunc when establishing a transport to an exit node.
type DialResult struct {
	Session  ExitSession
	PathKind string
	RemoteIP netip.Addr
}

// DialFunc establishes an authenticated exit session to node.
type DialFunc func(ctx context.Context, node ExitNode) (DialResult, error)

// ClientState is a point-in-time snapshot of Client's selection and transport status.
type ClientState struct {
	Node      ExitNode
	Status    Status
	LastError string
}

// ClientConfig configures a Client.
type ClientConfig struct {
	// Dial establishes an exit session for the selected node. Required.
	Dial DialFunc
	// IdleTimeout bounds how long an idle transport is kept before reaping.
	// Defaults to DefaultIdleTimeout (15m).
	IdleTimeout time.Duration
	// ReapInterval optionally overrides the reaper polling cadence (for tests).
	ReapInterval time.Duration
	// Now optionally overrides time.Now (for tests).
	Now func() time.Time
	// Log receives optional diagnostic lines; nil discards them.
	Log io.Writer
}

// Client manages the lifecycle of the active exit node transport:
// connect-on-select reachability verification, live connection reuse,
// 15-minute idle reaping, lazy re-dial on subsequent traffic, and lock-safe
// target swapping without closing any local proxy listener.
type Client struct {
	dialFn       DialFunc
	now          func() time.Time
	logw         io.Writer
	reapInterval time.Duration

	mu            sync.Mutex
	closed        bool
	idleTimeout   time.Duration
	gen           uint64
	node          ExitNode
	sess          ExitSession
	remoteIP      netip.Addr
	status        Status
	lastErr       error
	lastActive    time.Time
	activeStreams int

	dialWait chan struct{}

	stopCh     chan struct{}
	reaperDone chan struct{}
}

// NewClient constructs a Client with the given configuration.
func NewClient(cfg ClientConfig) *Client {
	idle := cfg.IdleTimeout
	if idle <= 0 {
		idle = DefaultIdleTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}
	return &Client{
		dialFn:       cfg.Dial,
		now:          nowFn,
		logw:         logw,
		idleTimeout:  idle,
		reapInterval: cfg.ReapInterval,
		status:       StatusIdle,
	}
}

func (c *Client) logf(format string, args ...any) {
	if c == nil || c.logw == nil || c.logw == io.Discard {
		return
	}
	_, _ = fmt.Fprintf(c.logw, format+"\n", args...)
}

func formatRemoteIP(ip netip.Addr) string {
	if !ip.IsValid() {
		return "none"
	}
	return ip.String()
}

// SetIdleTimeout updates the idle timeout used by the reaper. Safe to call
// concurrently with traffic.
func (c *Client) SetIdleTimeout(d time.Duration) {
	if d <= 0 {
		d = DefaultIdleTimeout
	}
	c.mu.Lock()
	c.idleTimeout = d
	c.mu.Unlock()
}

// Status returns the current transport status.
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// SetStatus explicitly updates the reported status (e.g. StatusUDPBlocked)
// while the client is open.
func (c *Client) SetStatus(st Status) {
	c.mu.Lock()
	if !c.closed {
		c.status = st
	}
	c.mu.Unlock()
}

// SelectedNode returns the currently selected exit node (zero value if none).
func (c *Client) SelectedNode() ExitNode {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.node
}

func normalizeRemoteIP(ip netip.Addr) netip.Addr {
	if !ip.IsValid() || ip.Zone() != "" {
		return netip.Addr{}
	}
	return ip.Unmap()
}

func resolveDialRemoteIP(res DialResult) netip.Addr {
	if res.Session != nil {
		if p, ok := res.Session.(remoteIPProvider); ok {
			if ip := normalizeRemoteIP(p.RemoteIP()); ip.IsValid() {
				return ip
			}
		}
	}
	return normalizeRemoteIP(res.RemoteIP)
}

// RemoteIP returns the active (or last known for the currently selected node)
// remote IP of the exit transport, unmapped. Returns an invalid netip.Addr
// when no node is selected or no remote IP is known.
func (c *Client) RemoteIP() netip.Addr {
	c.mu.Lock()
	if c.closed || c.node.Name == "" {
		c.mu.Unlock()
		return netip.Addr{}
	}
	sess := c.sess
	cached := c.remoteIP
	c.mu.Unlock()

	if sess != nil {
		if p, ok := sess.(remoteIPProvider); ok {
			if live := normalizeRemoteIP(p.RemoteIP()); live.IsValid() {
				c.mu.Lock()
				if !c.closed && c.sess == sess {
					c.remoteIP = live
				}
				c.mu.Unlock()
				return live
			}
		}
	}
	return cached
}

// State returns a consistent snapshot of the selected node, status, and last error.
func (c *Client) State() ClientState {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := ClientState{
		Node:   c.node,
		Status: c.status,
	}
	if c.lastErr != nil {
		st.LastError = c.lastErr.Error()
	}
	return st
}

// Select sets the active exit node and immediately dials it (connect-on-select)
// to verify reachability and populate Status. Selecting an empty node name
// clears the selection (equivalent to Clear).
//
// Swapping the selected node closes only the previous exit transport; any local
// Mixed proxy listener remains open.
func (c *Client) Select(ctx context.Context, node ExitNode) (Status, error) {
	return c.selectNode(ctx, node, false)
}

// SelectOrClear behaves like Select, except that if dialing node fails while
// this call is still the latest generation (c.gen == myGen), the failed
// selection is atomically cleared to ExitNode{} / StatusIdle so subsequent
// callers never see a wedged exit node and a stale failure can never disturb a
// newer concurrent selection for the same node.
func (c *Client) SelectOrClear(ctx context.Context, node ExitNode) (Status, error) {
	return c.selectNode(ctx, node, true)
}

func (c *Client) selectNode(ctx context.Context, node ExitNode, clearOnFail bool) (Status, error) {
	if node.Name == "" {
		c.Clear()
		return StatusIdle, nil
	}
	if c.dialFn == nil {
		return StatusIdle, errors.New("exit: nil DialFunc")
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return StatusIdle, ErrClientClosed
	}
	c.gen++
	myGen := c.gen
	if c.node != node {
		c.remoteIP = netip.Addr{}
	}
	c.node = node
	oldSess := c.sess
	c.sess = nil
	c.activeStreams = 0
	c.status = StatusIdle
	c.lastErr = nil

	waitCh := make(chan struct{})
	c.dialWait = waitCh
	c.mu.Unlock()

	if oldSess != nil {
		_ = oldSess.Close()
	}

	c.logf("exit: select node=%s", node.Name)
	res, err := c.dialFn(ctx, node)
	var dialRemoteIP netip.Addr
	if err == nil && res.Session != nil {
		dialRemoteIP = resolveDialRemoteIP(res)
	}

	c.mu.Lock()
	close(waitCh)
	if c.dialWait == waitCh {
		c.dialWait = nil
	}
	if c.closed || c.gen != myGen {
		st := c.status
		closed := c.closed
		c.mu.Unlock()
		if err == nil && res.Session != nil {
			_ = res.Session.Close()
		}
		if closed {
			return StatusIdle, ErrClientClosed
		}
		return st, err
	}
	if err != nil {
		c.lastErr = err
		st := StatusIdle
		if errors.Is(err, ErrUDPBlocked) {
			st = StatusUDPBlocked
		}
		if clearOnFail {
			c.node = ExitNode{}
			c.remoteIP = netip.Addr{}
			c.status = StatusIdle
		} else {
			c.status = st
		}
		c.mu.Unlock()
		c.logf("exit: select failed node=%s status=%s err=%v", node.Name, st, err)
		return st, err
	}
	if res.Session == nil {
		nilErr := errors.New("exit: dial returned nil session")
		c.lastErr = nilErr
		if clearOnFail {
			c.node = ExitNode{}
			c.remoteIP = netip.Addr{}
		}
		c.status = StatusIdle
		c.mu.Unlock()
		c.logf("exit: select failed node=%s status=%s err=%v", node.Name, StatusIdle, nilErr)
		return StatusIdle, nilErr
	}

	c.sess = res.Session
	c.remoteIP = dialRemoteIP
	c.status = StatusFromPathKind(res.PathKind)
	c.lastActive = c.now()
	c.lastErr = nil
	c.ensureReaperLocked()
	st := c.status
	c.mu.Unlock()
	c.logf("exit: selected node=%s path=%s remote=%s", node.Name, st, formatRemoteIP(dialRemoteIP))
	return st, nil
}

// Clear clears the exit node selection, closes any active transport, and resets
// status to StatusIdle. Subsequent traffic is rejected with ErrNoExitNode.
func (c *Client) Clear() {
	c.mu.Lock()
	c.gen++
	prevNode := c.node.Name
	c.node = ExitNode{}
	oldSess := c.sess
	c.sess = nil
	c.remoteIP = netip.Addr{}
	c.activeStreams = 0
	c.status = StatusIdle
	c.lastErr = nil
	c.mu.Unlock()

	if prevNode != "" {
		c.logf("exit: cleared node=%s", prevNode)
	}
	if oldSess != nil {
		_ = oldSess.Close()
	}
}

// ClearIfSelected clears the exit node selection and closes any active
// transport only if the currently selected node equals node.
func (c *Client) ClearIfSelected(node ExitNode) {
	c.mu.Lock()
	if c.node != node {
		c.mu.Unlock()
		return
	}
	c.gen++
	prevNode := c.node.Name
	c.node = ExitNode{}
	oldSess := c.sess
	c.sess = nil
	c.remoteIP = netip.Addr{}
	c.activeStreams = 0
	c.status = StatusIdle
	c.lastErr = nil
	c.mu.Unlock()

	if prevNode != "" {
		c.logf("exit: cleared node=%s", prevNode)
	}
	if oldSess != nil {
		_ = oldSess.Close()
	}
}

// Reset closes any active exit transport while keeping the currently selected
// exit node intact, so the next DialTCP/OpenUDP call lazily re-dials it.
// Intended for mobile foreground resume when the OS may have reclaimed UDP
// sockets.
func (c *Client) Reset() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.gen++
	nodeName := c.node.Name
	oldSess := c.sess
	c.sess = nil
	c.activeStreams = 0
	c.status = StatusIdle
	c.lastErr = nil
	c.mu.Unlock()

	if oldSess != nil {
		c.logf("exit: reset transport node=%s", nodeName)
		_ = oldSess.Close()
	}
}

// DialTCP opens an outbound TCP stream through the currently selected exit node.
// If the transport was reaped due to idleness (or not yet connected), DialTCP
// lazily re-dials the selected node. Returns ErrNoExitNode when no node is selected.
func (c *Client) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	sess, myGen, err := c.acquireSession(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := sess.DialTCP(ctx, host, port)
	if err != nil {
		if isSessionFatalError(err) {
			c.evictSession(myGen, sess, err)
		} else {
			c.releaseStreamNoTouch(myGen)
		}
		return nil, err
	}
	return &trackedConn{
		Conn: conn,
		onClose: func() {
			c.releaseStream(myGen)
		},
	}, nil
}

// OpenUDP allocates a logical UDP session through the currently selected exit
// node. If the transport was reaped due to idleness (or not yet connected),
// OpenUDP lazily re-dials the selected node. Returns ErrNoExitNode when no
// node is selected.
func (c *Client) OpenUDP(ctx context.Context) (ExitUDPSession, error) {
	sess, myGen, err := c.acquireSession(ctx)
	if err != nil {
		return nil, err
	}
	u, err := sess.OpenUDPSession()
	if err != nil {
		if isSessionFatalError(err) {
			c.evictSession(myGen, sess, err)
		} else {
			c.releaseStreamNoTouch(myGen)
		}
		return nil, err
	}
	return &trackedUDPSession{
		ExitUDPSession: u,
		onClose: func() {
			c.releaseStream(myGen)
		},
	}, nil
}

func (c *Client) acquireSession(ctx context.Context) (ExitSession, uint64, error) {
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
			sess := c.sess
			myGen := c.gen
			c.activeStreams++
			c.lastActive = c.now()
			c.mu.Unlock()
			return sess, myGen, nil
		}
		if c.dialWait != nil {
			waitCh := c.dialWait
			c.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			}
		}
		if c.dialFn == nil {
			c.mu.Unlock()
			return nil, 0, errors.New("exit: nil DialFunc")
		}

		// Lazy re-dial for the currently selected node.
		node := c.node
		myGen := c.gen
		waitCh := make(chan struct{})
		c.dialWait = waitCh
		c.mu.Unlock()

		c.logf("exit: redialing node=%s", node.Name)
		res, err := c.dialFn(ctx, node)
		var dialRemoteIP netip.Addr
		if err == nil && res.Session != nil {
			dialRemoteIP = resolveDialRemoteIP(res)
		}

		c.mu.Lock()
		close(waitCh)
		if c.dialWait == waitCh {
			c.dialWait = nil
		}
		if c.closed || c.gen != myGen {
			closed := c.closed
			c.mu.Unlock()
			if err == nil && res.Session != nil {
				_ = res.Session.Close()
			}
			if closed {
				return nil, 0, ErrClientClosed
			}
			// Selection changed mid-dial; loop to re-evaluate the new target.
			continue
		}
		if err != nil {
			c.lastErr = err
			if errors.Is(err, ErrUDPBlocked) {
				c.status = StatusUDPBlocked
			} else {
				c.status = StatusIdle
			}
			st := c.status
			c.mu.Unlock()
			c.logf("exit: redial failed node=%s status=%s err=%v", node.Name, st, err)
			return nil, 0, err
		}
		if res.Session == nil {
			nilErr := errors.New("exit: dial returned nil session")
			c.lastErr = nilErr
			c.status = StatusIdle
			c.mu.Unlock()
			c.logf("exit: redial failed node=%s status=%s err=%v", node.Name, StatusIdle, nilErr)
			return nil, 0, nilErr
		}

		c.sess = res.Session
		if dialRemoteIP.IsValid() {
			c.remoteIP = dialRemoteIP
		}
		c.status = StatusFromPathKind(res.PathKind)
		c.lastActive = c.now()
		c.lastErr = nil
		c.activeStreams++
		c.ensureReaperLocked()
		sess := c.sess
		st := c.status
		remoteIP := c.remoteIP
		c.mu.Unlock()
		c.logf("exit: redialed node=%s path=%s remote=%s", node.Name, st, formatRemoteIP(remoteIP))
		return sess, myGen, nil
	}
}

func (c *Client) releaseStream(gen uint64) {
	c.mu.Lock()
	if c.gen == gen {
		if c.activeStreams > 0 {
			c.activeStreams--
		}
		c.lastActive = c.now()
	}
	c.mu.Unlock()
}

func (c *Client) releaseStreamNoTouch(gen uint64) {
	c.mu.Lock()
	if c.gen == gen && c.activeStreams > 0 {
		c.activeStreams--
	}
	c.mu.Unlock()
}

func (c *Client) evictSession(gen uint64, sess ExitSession, err error) {
	var oldSess ExitSession
	var nodeName string
	c.mu.Lock()
	if c.gen == gen && c.sess == sess {
		c.gen++
		nodeName = c.node.Name
		oldSess = c.sess
		c.sess = nil
		c.activeStreams = 0
		c.status = StatusIdle
		c.lastErr = err
	} else if c.gen == gen && c.activeStreams > 0 {
		c.activeStreams--
	}
	c.mu.Unlock()

	if oldSess != nil {
		c.logf("exit: session evicted node=%s err=%v", nodeName, err)
		_ = oldSess.Close()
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

func (c *Client) ensureReaperLocked() {
	if c.reaperDone != nil || c.closed {
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	c.stopCh = stopCh
	c.reaperDone = doneCh

	interval := c.reapInterval
	if interval <= 0 {
		interval = c.idleTimeout / 4
		if interval > 30*time.Second {
			interval = 30 * time.Second
		}
		if interval < 5*time.Millisecond {
			interval = 5 * time.Millisecond
		}
	}
	go c.reapLoop(stopCh, doneCh, interval)
}

func (c *Client) reapLoop(stopCh <-chan struct{}, doneCh chan<- struct{}, interval time.Duration) {
	defer close(doneCh)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			c.reapOnce()
		}
	}
}

func (c *Client) reapOnce() {
	c.mu.Lock()
	if c.closed || c.sess == nil || c.activeStreams > 0 {
		c.mu.Unlock()
		return
	}
	idle := c.now().Sub(c.lastActive)
	if idle < c.idleTimeout {
		c.mu.Unlock()
		return
	}
	nodeName := c.node.Name
	oldSess := c.sess
	c.sess = nil
	c.status = StatusIdle
	c.mu.Unlock()

	if oldSess != nil {
		c.logf("exit: idle session reaped node=%s idle=%s", nodeName, idle)
		_ = oldSess.Close()
	}
}

// Close stops the idle reaper goroutine, closes any active transport, and
// prevents further dials. Safe to call multiple times.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		doneCh := c.reaperDone
		c.mu.Unlock()
		if doneCh != nil {
			<-doneCh
		}
		return nil
	}
	c.closed = true
	c.gen++
	c.node = ExitNode{}
	c.remoteIP = netip.Addr{}
	c.status = StatusIdle
	c.activeStreams = 0
	oldSess := c.sess
	c.sess = nil
	stopCh := c.stopCh
	doneCh := c.reaperDone
	c.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	var err error
	if oldSess != nil {
		err = oldSess.Close()
	}
	if doneCh != nil {
		<-doneCh
	}
	return err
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
