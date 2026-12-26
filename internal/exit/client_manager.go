package exit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"sync"
	"time"
)

const defaultLazyRedialTimeout = 10 * time.Second

type dialAttempt struct {
	done   chan struct{}
	cancel context.CancelFunc
	// err and stale are written before done is closed.
	err   error
	stale bool
}

type managedSession struct {
	sess     ExitSession
	active   int
	retiring bool
}

// Client manages the lifecycle of the active exit node transport:
// connect-on-select reachability verification, live connection reuse,
// 15-minute idle reaping, lazy re-dial on subsequent traffic, and lock-safe
// target swapping without closing any local proxy listener.
type Client struct {
	dialFn                DialFunc
	peerRelayDialFn       DialFunc
	directDialFn          DialFunc
	peerRelayRTTThreshold time.Duration
	peerRelayProbeTimeout time.Duration
	probeDelay            time.Duration
	probeBackoff          []time.Duration
	minDwell              time.Duration
	healthCheckInterval   time.Duration
	degradedRelays        *DegradedRelayTracker
	onReset               func()
	onPeerRelayDegraded   func(node ExitNode, relayName string)
	now                   func() time.Time
	logw                  io.Writer
	reapInterval          time.Duration
	onStatusChange        func(node ExitNode, status Status)

	mu                 sync.Mutex
	closed             bool
	idleTimeout        time.Duration
	gen                uint64
	node               ExitNode
	sess               *managedSession
	relayName          string
	switchedAt         time.Time
	retiring           map[*managedSession]struct{}
	probeCancel        context.CancelFunc
	remoteIP           netip.Addr
	status             Status
	lastErr            error
	lastActive         time.Time
	notifyRunning      bool
	lastNotifiedNode   string
	lastNotifiedStatus Status

	dial *dialAttempt

	stopCh     chan struct{}
	reaperDone chan struct{}
	monitorWG  sync.WaitGroup
	dialWG     sync.WaitGroup
}

// NewClient constructs a Client with the given configuration.
func NewClient(cfg ClientConfig) *Client {
	idle := cfg.IdleTimeout
	if idle <= 0 {
		idle = DefaultIdleTimeout
	}
	rttThreshold := cfg.PeerRelayRTTThreshold
	if rttThreshold <= 0 {
		rttThreshold = DefaultPeerRelayRTTThreshold
	}
	probeTimeout := cfg.PeerRelayProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = DefaultPeerRelayProbeTimeout
	}
	probeDelay := cfg.ProbeDelay
	if probeDelay <= 0 {
		probeDelay = DefaultProbeDelay
	}
	probeBackoff := DefaultProbeBackoff
	if len(cfg.ProbeBackoff) > 0 {
		probeBackoff = append([]time.Duration(nil), cfg.ProbeBackoff...)
	}
	minDwell := cfg.MinDwell
	if minDwell <= 0 {
		if cfg.ProbeDelay > 0 && cfg.ProbeDelay < DefaultMinDwell {
			minDwell = cfg.ProbeDelay
		} else {
			minDwell = DefaultMinDwell
		}
	}
	healthInterval := cfg.HealthCheckInterval
	if healthInterval <= 0 {
		if cfg.ProbeDelay > 0 && cfg.ProbeDelay < DefaultHealthCheckInterval {
			healthInterval = cfg.ProbeDelay
		} else {
			healthInterval = DefaultHealthCheckInterval
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	degradedRelays := cfg.DegradedRelays
	if degradedRelays == nil {
		degradedRelays = NewDegradedRelayTracker(cfg.DegradedRelayTTL)
		degradedRelays.SetNow(nowFn)
	}
	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}
	return &Client{
		dialFn:                cfg.Dial,
		peerRelayDialFn:       cfg.PeerRelayDial,
		directDialFn:          cfg.DirectDial,
		peerRelayRTTThreshold: rttThreshold,
		peerRelayProbeTimeout: probeTimeout,
		probeDelay:            probeDelay,
		probeBackoff:          probeBackoff,
		minDwell:              minDwell,
		healthCheckInterval:   healthInterval,
		degradedRelays:        degradedRelays,
		onReset:               cfg.OnReset,
		onPeerRelayDegraded:   cfg.OnPeerRelayDegraded,
		now:                   nowFn,
		logw:                  logw,
		idleTimeout:           idle,
		reapInterval:          cfg.ReapInterval,
		onStatusChange:        cfg.OnStatusChange,
		status:                StatusIdle,
		lastNotifiedStatus:    StatusIdle,
	}
}

func (c *Client) drainNotify() {
	if c.onStatusChange == nil {
		return
	}
	c.mu.Lock()
	if c.notifyRunning {
		c.mu.Unlock()
		return
	}
	c.notifyRunning = true
	inCallback := false
	defer func() {
		if inCallback {
			c.mu.Lock()
			c.notifyRunning = false
			c.mu.Unlock()
		}
	}()
	for {
		if c.closed {
			c.notifyRunning = false
			c.mu.Unlock()
			return
		}
		node, st := c.node, c.status
		if node.Name == c.lastNotifiedNode && st == c.lastNotifiedStatus {
			c.notifyRunning = false
			c.mu.Unlock()
			return
		}
		c.lastNotifiedNode, c.lastNotifiedStatus = node.Name, st
		fn := c.onStatusChange
		inCallback = true
		c.mu.Unlock()
		fn(node, st)
		c.mu.Lock()
		inCallback = false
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
	c.drainNotify()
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
	ms := c.sess
	var sess ExitSession
	if ms != nil {
		sess = ms.sess
	}
	cached := c.remoteIP
	c.mu.Unlock()

	if sess != nil {
		if p, ok := sess.(remoteIPProvider); ok {
			if live := normalizeRemoteIP(p.RemoteIP()); live.IsValid() {
				c.mu.Lock()
				if !c.closed && c.sess == ms {
					c.remoteIP = live
				}
				c.mu.Unlock()
				return live
			}
		}
	}
	return cached
}

// ActiveStreams reports the number of live outbound TCP/UDP streams currently
// using the active or retiring exit sessions.
func (c *Client) ActiveStreams() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	if c.sess != nil {
		n += c.sess.active
	}
	for ms := range c.retiring {
		n += ms.active
	}
	return n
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

func (c *Client) cancelProbeLocked() {
	if c.probeCancel != nil {
		c.probeCancel()
		c.probeCancel = nil
	}
}

func (c *Client) cancelDialLocked() {
	if c.dial != nil {
		c.dial.cancel()
		c.dial.stale = true
		close(c.dial.done)
		c.dial = nil
	}
}

func (c *Client) takeAllSessionsLocked() []ExitSession {
	c.cancelProbeLocked()
	var out []ExitSession
	if c.sess != nil {
		if c.sess.sess != nil {
			out = append(out, c.sess.sess)
		}
		c.sess = nil
	}
	c.relayName = ""
	c.switchedAt = time.Time{}
	for ms := range c.retiring {
		delete(c.retiring, ms)
		if ms != nil && ms.sess != nil {
			out = append(out, ms.sess)
		}
	}
	return out
}

func closeSessions(sessions []ExitSession) error {
	var firstErr error
	for _, s := range sessions {
		if s == nil {
			continue
		}
		if err := s.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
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
	toClose := c.takeAllSessionsLocked()
	c.cancelDialLocked()
	c.status = StatusIdle
	c.lastErr = nil

	dialCtx, dialCancel := context.WithCancel(ctx)
	attempt := &dialAttempt{
		done:   make(chan struct{}),
		cancel: dialCancel,
	}
	c.dial = attempt
	c.mu.Unlock()
	defer dialCancel()

	_ = closeSessions(toClose)

	c.logf("exit: select node=%s", node.Name)
	dialCtx = c.contextWithExcludedRelays(dialCtx, node.Name, "")
	res, err := c.dialFn(dialCtx, node)
	out := c.commitDial(res, err, dialCommitOpts{
		node:        node,
		myGen:       myGen,
		attempt:     attempt,
		clearOnFail: clearOnFail,
		logVerb:     "select",
		logDone:     "selected",
	})
	return out.st, out.err
}

type dialCommitOpts struct {
	node             ExitNode
	myGen            uint64
	attempt          *dialAttempt
	clearOnFail      bool
	preserveRemoteIP bool
	claimStream      bool
	logVerb          string
	logDone          string
}

type dialCommitResult struct {
	ms    *managedSession
	st    Status
	stale bool
	err   error
}

func (c *Client) commitDial(res DialResult, dialErr error, opts dialCommitOpts) dialCommitResult {
	var dialRemoteIP netip.Addr
	if dialErr == nil && res.Session != nil {
		dialRemoteIP = resolveDialRemoteIP(res)
	}

	c.mu.Lock()
	if c.closed || c.gen != opts.myGen {
		if c.dial == opts.attempt {
			opts.attempt.stale = true
			close(opts.attempt.done)
			c.dial = nil
		}
		st := c.status
		closed := c.closed
		c.mu.Unlock()
		if dialErr == nil && res.Session != nil {
			_ = res.Session.Close()
		}
		if closed {
			return dialCommitResult{st: StatusIdle, err: ErrClientClosed}
		}
		return dialCommitResult{st: st, stale: true, err: dialErr}
	}
	if dialErr == nil && res.Session == nil {
		dialErr = errors.New("exit: dial returned nil session")
	}
	if dialErr != nil {
		c.lastErr = dialErr
		st := StatusIdle
		if errors.Is(dialErr, ErrUDPBlocked) {
			st = StatusUDPBlocked
		}
		if opts.clearOnFail {
			c.node = ExitNode{}
			c.remoteIP = netip.Addr{}
			c.status = StatusIdle
		} else {
			c.status = st
		}
		if c.dial == opts.attempt {
			opts.attempt.err = dialErr
			close(opts.attempt.done)
			c.dial = nil
		}
		c.mu.Unlock()
		c.drainNotify()
		c.logf("exit: %s failed node=%s status=%s err=%v", opts.logVerb, opts.node.Name, st, dialErr)
		return dialCommitResult{st: st, err: dialErr}
	}

	ms := &managedSession{sess: res.Session}
	if opts.claimStream {
		ms.active = 1
	}
	c.sess = ms
	if !opts.preserveRemoteIP || dialRemoteIP.IsValid() {
		c.remoteIP = dialRemoteIP
	}
	c.status = StatusFromPathKind(res.PathKind)
	c.relayName = normalizeRelayName(res.RelayName)
	c.switchedAt = time.Time{}
	c.lastActive = c.now()
	c.lastErr = nil
	if c.dial == opts.attempt {
		close(opts.attempt.done)
		c.dial = nil
	}
	c.ensureReaperLocked()
	st := c.status
	remoteIP := c.remoteIP
	relayName := c.relayName
	probeLaunch := c.prepareProbeLocked(opts.node, opts.myGen, ms, st, relayName, res.RTT, time.Time{})
	c.mu.Unlock()

	c.drainNotify()
	if probeLaunch != nil {
		go probeLaunch()
	}

	c.logf("exit: %s node=%s path=%s remote=%s", opts.logDone, opts.node.Name, st, formatRemoteIP(remoteIP))
	return dialCommitResult{ms: ms, st: st}
}

// EvictSession proactively evicts sess if it is currently the active session,
// resetting status to StatusIdle so the next DialTCP/OpenUDP call lazily
// redials immediately instead of failing on a dead transport. Returns true if
// sess was the active session and was evicted.
func (c *Client) EvictSession(sess ExitSession, err error) bool {
	if c == nil || sess == nil {
		return false
	}
	var (
		nodeName string
		evicted  bool
	)
	c.mu.Lock()
	if !c.closed && c.sess != nil && c.sess.sess == sess {
		c.gen++
		c.cancelProbeLocked()
		nodeName = c.node.Name
		c.sess = nil
		c.relayName = ""
		c.switchedAt = time.Time{}
		c.status = StatusIdle
		c.lastErr = err
		evicted = true
	}
	c.mu.Unlock()
	if evicted {
		c.logf("exit: session evicted node=%s err=%v", nodeName, err)
		_ = sess.Close()
		c.drainNotify()
	}
	return evicted
}

// Clear clears the exit node selection, closes any active transport, and resets
// status to StatusIdle. Subsequent traffic is rejected with ErrNoExitNode.
func (c *Client) Clear() {
	c.clear(nil)
}

// ClearIfSelected clears the exit node selection and closes any active
// transport only if the currently selected node equals node.
func (c *Client) ClearIfSelected(node ExitNode) {
	c.clear(&node)
}

func (c *Client) clear(onlyIf *ExitNode) {
	c.mu.Lock()
	if onlyIf != nil && c.node != *onlyIf {
		c.mu.Unlock()
		return
	}
	c.gen++
	prevNode := c.node.Name
	c.node = ExitNode{}
	c.degradedRelays.Clear()
	toClose := c.takeAllSessionsLocked()
	c.cancelDialLocked()
	c.remoteIP = netip.Addr{}
	c.status = StatusIdle
	c.lastErr = nil
	c.mu.Unlock()

	if prevNode != "" {
		c.logf("exit: cleared node=%s", prevNode)
	}
	_ = closeSessions(toClose)
	c.drainNotify()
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
	hadSess := c.sess != nil
	hadDial := c.dial != nil
	c.degradedRelays.Clear()
	toClose := c.takeAllSessionsLocked()
	c.cancelDialLocked()
	c.status = StatusIdle
	c.lastErr = nil
	onReset := c.onReset
	c.mu.Unlock()

	if onReset != nil {
		onReset()
	}
	if hadSess || hadDial {
		c.logf("exit: reset transport node=%s", nodeName)
	}
	_ = closeSessions(toClose)
	c.drainNotify()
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
	if c.closed || c.sess == nil || c.sess.active > 0 {
		c.mu.Unlock()
		return
	}
	idle := c.now().Sub(c.lastActive)
	if idle < c.idleTimeout {
		c.mu.Unlock()
		return
	}
	c.cancelProbeLocked()
	nodeName := c.node.Name
	oldSess := c.sess.sess
	c.sess = nil
	c.relayName = ""
	c.switchedAt = time.Time{}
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
		c.monitorWG.Wait()
		c.dialWG.Wait()
		return nil
	}
	c.closed = true
	c.gen++
	c.node = ExitNode{}
	c.remoteIP = netip.Addr{}
	c.status = StatusIdle
	toClose := c.takeAllSessionsLocked()
	c.cancelDialLocked()
	stopCh := c.stopCh
	doneCh := c.reaperDone
	c.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	err := closeSessions(toClose)
	if doneCh != nil {
		<-doneCh
	}
	c.monitorWG.Wait()
	c.dialWG.Wait()
	return err
}
