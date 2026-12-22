package exit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultIdleTimeout is how long an idle exit transport is kept before being
// reaped, matching webproxy.Config.IdleTimeout.
const DefaultIdleTimeout = 15 * time.Minute

// DefaultPeerRelayRTTThreshold is the minimum direct-wan RTT that triggers a
// background external peer-relay probe when ClientConfig.PeerRelayDial is set.
const DefaultPeerRelayRTTThreshold = 100 * time.Millisecond

// DefaultPeerRelayProbeTimeout bounds a single background path probe launched
// after committing an exit session.
const DefaultPeerRelayProbeTimeout = 10 * time.Second

// DefaultProbeDelay is how long the background path probe loop waits after
// committing a session before issuing its first probe.
const DefaultProbeDelay = 2 * time.Second

// DefaultMinDwell is the minimum time an exit session remains on a switched
// path before non-emergency switching is permitted, matching dial.DefaultMinDwell.
const DefaultMinDwell = 5 * time.Second

// DefaultHealthCheckInterval is how often live QUIC stats are polled on an
// active direct-wan or peer-relay exit session, matching dial.DefaultDegradeCheckInterval.
const DefaultHealthCheckInterval = 1 * time.Second

// DefaultDegradedRelayTTL is how long a degraded peer/amp relay name is
// excluded after sustained degradation.
const DefaultDegradedRelayTTL = 3 * time.Minute

// Packet-loss and degradation thresholds aligned with internal/x/link/dial.
const (
	DefaultSoftLossRate          = 0.03
	DefaultDegradeLossRate       = 0.25
	DefaultDegradeLossMinRTT     = 100 * time.Millisecond
	DefaultDegradeSevereLossRate = 0.30
	DefaultDegradeMinPackets     = 8
	DefaultDegradeConfirmWindows = 2
)

// DefaultProbeBackoff is the retry schedule after a failed or rejected
// background path probe; the last entry repeats.
var DefaultProbeBackoff = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}

const (
	pathTierBonusDirect    = -75 * time.Millisecond
	pathTierBonusDirectWAN = -45 * time.Millisecond
	pathTierBonusPeerRelay = -40 * time.Millisecond
	pathLossDegradePenalty = 300 * time.Millisecond
	pathHysteresisMinGain  = 25 * time.Millisecond
	pathLateralMinGain     = 20 * time.Millisecond
	pathDirectDegradeRTT   = 300 * time.Millisecond
	pathDirectHardRTT      = 500 * time.Millisecond
)

func statusTier(st Status) int {
	switch st {
	case StatusDirect, StatusDirectWAN:
		return 2
	case StatusPeerRelay:
		return 1
	default:
		return 0
	}
}

func statusTierBonus(st Status) time.Duration {
	switch st {
	case StatusDirect:
		return pathTierBonusDirect
	case StatusDirectWAN:
		return pathTierBonusDirectWAN
	case StatusPeerRelay:
		return pathTierBonusPeerRelay
	default:
		return 0
	}
}

type pathSnapshot struct {
	Status   Status
	RTT      time.Duration
	LossRate float64
	LossDeg  bool
}

type switchOpts struct {
	Elapsed     time.Duration
	MinDwell    time.Duration
	IgnoreDwell bool
}

func (p pathSnapshot) isLossDegraded() bool {
	if p.LossDeg {
		return true
	}
	if p.LossRate >= DefaultDegradeSevereLossRate {
		return true
	}
	return p.LossRate >= DefaultDegradeLossRate && p.RTT >= DefaultDegradeLossMinRTT
}

func effectivePathCost(p pathSnapshot) time.Duration {
	c := p.RTT + statusTierBonus(p.Status)
	if p.isLossDegraded() {
		c += pathLossDegradePenalty
	} else if p.LossRate >= DefaultSoftLossRate {
		c += min(time.Duration(p.LossRate*float64(time.Second)), pathLossDegradePenalty)
	}
	return c
}

func shouldSwitchPath(cur, cand pathSnapshot, opts switchOpts) bool {
	if cand.RTT <= 0 || cand.isLossDegraded() {
		return false
	}
	curTier := statusTier(cur.Status)
	candTier := statusTier(cand.Status)

	if cand.RTT >= pathDirectHardRTT && (cur.RTT <= 0 || cur.RTT < pathDirectHardRTT) {
		return false
	}
	if curTier == 2 && candTier == 2 {
		if cand.RTT >= pathDirectDegradeRTT {
			return false
		}
		if cur.RTT > 0 && cand.RTT > cur.RTT {
			return false
		}
	}
	if cur.RTT <= 0 {
		if cur.isLossDegraded() {
			return true
		}
		return candTier > curTier
	}
	if !opts.IgnoreDwell && !cur.isLossDegraded() && cur.RTT < pathDirectHardRTT {
		minDwell := opts.MinDwell
		if minDwell <= 0 {
			minDwell = DefaultMinDwell
		}
		if opts.Elapsed < minDwell {
			return false
		}
	}
	curCost := effectivePathCost(cur)
	candCost := effectivePathCost(cand)
	gain := curCost - candCost
	if curTier == 1 && candTier == 1 {
		if gain < pathLateralMinGain {
			return false
		}
		return gain*5 >= cur.RTT
	}
	if gain < pathHysteresisMinGain {
		return false
	}
	return gain*5 >= cur.RTT
}

// ShouldSwitchPath reports whether a healthy exit session on curStatus/curRTT
// should switch to a healthy candidate on candStatus/candRTT. It mirrors
// internal/x/link/dial.ShouldSwitchPath (direct -75ms, direct-wan -45ms,
// peer-relay -40ms, gain >= 25ms and gain >= 20% of curRTT).
func ShouldSwitchPath(curStatus Status, curRTT time.Duration, candStatus Status, candRTT time.Duration) bool {
	return shouldSwitchPath(
		pathSnapshot{Status: curStatus, RTT: curRTT},
		pathSnapshot{Status: candStatus, RTT: candRTT},
		switchOpts{IgnoreDwell: true},
	)
}

// Status describes the current state of an exit.Client transport.
type Status string

const (
	StatusIdle       Status = "idle"
	StatusDirect     Status = "direct"
	StatusDirectWAN  Status = "direct-wan"
	StatusPeerRelay  Status = "peer-relay"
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
	case string(StatusPeerRelay):
		return StatusPeerRelay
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

// SessionStats is a point-in-time transport quality snapshot for an active
// ExitSession, backed by quic.ConnectionStats when available.
type SessionStats struct {
	SmoothedRTT time.Duration
	LatestRTT   time.Duration
	MinRTT      time.Duration
	PacketsSent uint64
	PacketsLost uint64
}

// sessionStatsProvider is an optional interface implemented by ExitSession
// wrappers backed by a live QUIC connection (such as *exitdial.ConnSession).
type sessionStatsProvider interface {
	Stats() (SessionStats, bool)
}

// sessionClosedProvider is an optional interface implemented by ExitSession
// wrappers that can signal when the underlying transport closes proactively
// (for example on port-hop exhaustion or roam failure).
type sessionClosedProvider interface {
	Closed() <-chan struct{}
}

type excludePeerRelaysKey struct{}

func cleanRelayNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

// WithExcludePeerRelays attaches peer/amp relay names to exclude during an
// exit dial or lateral peer-relay probe.
func WithExcludePeerRelays(ctx context.Context, names []string) context.Context {
	cleaned := cleanRelayNames(names)
	if len(cleaned) == 0 {
		return ctx
	}
	return context.WithValue(ctx, excludePeerRelaysKey{}, cleaned)
}

// ExcludePeerRelaysFromContext returns any peer/amp relay names attached via
// WithExcludePeerRelays, or nil if none were set.
func ExcludePeerRelaysFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	names, _ := ctx.Value(excludePeerRelaysKey{}).([]string)
	if len(names) == 0 {
		return nil
	}
	return append([]string(nil), names...)
}

// DialResult is returned by DialFunc when establishing a transport to an exit node.
type DialResult struct {
	Session       ExitSession
	PathKind      string
	RelayName     string
	RemoteIP      netip.Addr
	RTT           time.Duration
	HandshakeLost uint64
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
	// PeerRelayDial optionally establishes a peer-relay-only exit session for
	// background high-RTT fallback when a direct-wan dial lands with RTT >=
	// PeerRelayRTTThreshold. Nil disables direct-wan -> peer-relay probing.
	PeerRelayDial DialFunc
	// DirectDial optionally establishes a direct-only exit session for
	// background recovery when riding peer-relay. Nil disables
	// peer-relay -> direct probing.
	DirectDial DialFunc
	// PeerRelayRTTThreshold is the minimum direct-wan RTT that triggers a
	// background peer-relay probe. Defaults to DefaultPeerRelayRTTThreshold (100ms).
	PeerRelayRTTThreshold time.Duration
	// PeerRelayProbeTimeout bounds a single background path probe. Defaults to
	// DefaultPeerRelayProbeTimeout (10s).
	PeerRelayProbeTimeout time.Duration
	// ProbeDelay is how long the background probe loop waits after committing a
	// session before its first probe. Defaults to DefaultProbeDelay (2s).
	ProbeDelay time.Duration
	// ProbeBackoff is the retry schedule after a failed or rejected background
	// probe; the last entry repeats. Defaults to DefaultProbeBackoff.
	ProbeBackoff []time.Duration
	// MinDwell is the minimum time a session stays on a switched path before
	// non-emergency switching is permitted. Defaults to DefaultMinDwell (5s),
	// or ProbeDelay when ProbeDelay > 0 && ProbeDelay < DefaultMinDwell.
	MinDwell time.Duration
	// HealthCheckInterval is how often live QUIC stats are polled on an active
	// direct-wan or peer-relay session. Defaults to DefaultHealthCheckInterval (1s),
	// or ProbeDelay when ProbeDelay > 0 && ProbeDelay < DefaultHealthCheckInterval.
	HealthCheckInterval time.Duration
	// DegradedRelayTTL bounds how long a degraded peer/amp relay name is
	// excluded per target. Defaults to DefaultDegradedRelayTTL (3m).
	DegradedRelayTTL time.Duration
	// OnReset is optionally invoked by Client.Reset so callers can clear
	// associated degraded IP / peer-relay caches on roam or transport reset.
	OnReset func()
	// OnPeerRelayDegraded is optionally invoked when sustained degradation is
	// confirmed on an active peer-relay session.
	OnPeerRelayDegraded func(node ExitNode, relayName string)
	// IdleTimeout bounds how long an idle transport is kept before reaping.
	// Defaults to DefaultIdleTimeout (15m).
	IdleTimeout time.Duration
	// ReapInterval optionally overrides the reaper polling cadence (for tests).
	ReapInterval time.Duration
	// Now optionally overrides time.Now (for tests).
	Now func() time.Time
	// OnStatusChange is called outside c.mu whenever (node.Name, status) changes.
	OnStatusChange func(node ExitNode, status Status)
	// Log receives optional diagnostic lines; nil discards them.
	Log io.Writer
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
	degradedRelayTTL      time.Duration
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
	degradedRelays     map[string]map[string]time.Time
	retiring           map[*managedSession]struct{}
	probeCancel        context.CancelFunc
	remoteIP           netip.Addr
	status             Status
	lastErr            error
	lastActive         time.Time
	notifyRunning      bool
	lastNotifiedNode   string
	lastNotifiedStatus Status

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
	degradedRelayTTL := cfg.DegradedRelayTTL
	if degradedRelayTTL <= 0 {
		degradedRelayTTL = DefaultDegradedRelayTTL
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
		dialFn:                cfg.Dial,
		peerRelayDialFn:       cfg.PeerRelayDial,
		directDialFn:          cfg.DirectDial,
		peerRelayRTTThreshold: rttThreshold,
		peerRelayProbeTimeout: probeTimeout,
		probeDelay:            probeDelay,
		probeBackoff:          probeBackoff,
		minDwell:              minDwell,
		healthCheckInterval:   healthInterval,
		degradedRelayTTL:      degradedRelayTTL,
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

func normalizeNodeKey(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.TrimSuffix(n, ".tunn")
	return n
}

func (c *Client) markRelayDegraded(node ExitNode, relayName string) {
	name := strings.TrimSpace(relayName)
	key := normalizeNodeKey(node.Name)
	if name == "" || key == "" {
		return
	}
	c.mu.Lock()
	if c.degradedRelays == nil {
		c.degradedRelays = make(map[string]map[string]time.Time)
	}
	relays := c.degradedRelays[key]
	if relays == nil {
		relays = make(map[string]time.Time)
		c.degradedRelays[key] = relays
	}
	relays[name] = c.now().Add(c.degradedRelayTTL)
	cb := c.onPeerRelayDegraded
	c.mu.Unlock()
	if cb != nil {
		cb(node, name)
	}
}

func (c *Client) excludedRelaysFor(nodeName, extra string) []string {
	key := normalizeNodeKey(nodeName)
	now := c.now()
	var names []string
	if extra = strings.TrimSpace(extra); extra != "" {
		names = append(names, extra)
	}
	c.mu.Lock()
	if key != "" && len(c.degradedRelays[key]) > 0 {
		relays := c.degradedRelays[key]
		for name, exp := range relays {
			if !now.Before(exp) {
				delete(relays, name)
				continue
			}
			names = append(names, name)
		}
		if len(relays) == 0 {
			delete(c.degradedRelays, key)
		}
	}
	c.mu.Unlock()
	return cleanRelayNames(names)
}

func (c *Client) contextWithExcludedRelays(ctx context.Context, nodeName, extra string) context.Context {
	names := c.excludedRelaysFor(nodeName, extra)
	if len(names) == 0 {
		return ctx
	}
	return WithExcludePeerRelays(ctx, names)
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
	c.status = StatusIdle
	c.lastErr = nil

	waitCh := make(chan struct{})
	c.dialWait = waitCh
	c.mu.Unlock()

	_ = closeSessions(toClose)

	c.logf("exit: select node=%s", node.Name)
	dialCtx := c.contextWithExcludedRelays(ctx, node.Name, "")
	res, err := c.dialFn(dialCtx, node)
	out := c.commitDial(res, err, dialCommitOpts{
		node:        node,
		myGen:       myGen,
		waitCh:      waitCh,
		clearOnFail: clearOnFail,
		logVerb:     "select",
		logDone:     "selected",
	})
	return out.st, out.err
}

type dialCommitOpts struct {
	node             ExitNode
	myGen            uint64
	waitCh           chan struct{}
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
	close(opts.waitCh)
	if c.dialWait == opts.waitCh {
		c.dialWait = nil
	}
	if c.closed || c.gen != opts.myGen {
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
	c.relayName = strings.TrimSpace(res.RelayName)
	c.switchedAt = time.Time{}
	c.lastActive = c.now()
	c.lastErr = nil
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

func (c *Client) probeBackoffFor(attempt int) time.Duration {
	if len(c.probeBackoff) == 0 {
		return DefaultProbeBackoff[0]
	}
	var d time.Duration
	if attempt >= len(c.probeBackoff) {
		d = c.probeBackoff[len(c.probeBackoff)-1]
	} else {
		d = c.probeBackoff[attempt]
	}
	if d <= 0 {
		return DefaultProbeBackoff[0]
	}
	return d
}

var (
	errSessionClosed     = errors.New("exit: transport closed")
	errPeerRelayDegraded = errors.New("exit: peer-relay degraded")
)

type sessionStatsTracker struct {
	initialRTT     time.Duration
	hasStats       bool
	prevSent       uint64
	prevLost       uint64
	lastRTT        time.Duration
	lastLossRate   float64
	baselineRTT    time.Duration
	suspectWindows int
}

func newSessionStatsTracker(initialRTT time.Duration) *sessionStatsTracker {
	t := &sessionStatsTracker{
		initialRTT: initialRTT,
		lastRTT:    initialRTT,
	}
	if initialRTT > 0 && initialRTT < pathDirectHardRTT {
		t.baselineRTT = initialRTT
	}
	return t
}

func (t *sessionStatsTracker) sample(sess ExitSession) (curRTT time.Duration, lossRate float64, degradedTrigger bool, healthyWindow bool) {
	sp, ok := sess.(sessionStatsProvider)
	if !ok {
		return t.initialRTT, 0, false, false
	}
	st, ok := sp.Stats()
	if !ok {
		return t.initialRTT, 0, false, false
	}
	liveRTT := max(st.SmoothedRTT, st.LatestRTT)
	if liveRTT <= 0 {
		liveRTT = st.MinRTT
	}
	if liveRTT > 0 {
		t.lastRTT = liveRTT
	}
	curRTT = t.lastRTT
	if curRTT <= 0 {
		curRTT = t.initialRTT
	}

	if !t.hasStats {
		t.prevSent = st.PacketsSent
		t.prevLost = st.PacketsLost
		t.hasStats = true
		if t.baselineRTT <= 0 && curRTT > 0 && curRTT < pathDirectHardRTT {
			t.baselineRTT = curRTT
		}
		return curRTT, 0, false, false
	}
	if st.PacketsSent < t.prevSent {
		t.prevSent = st.PacketsSent
		t.prevLost = st.PacketsLost
		t.lastLossRate = 0
		return curRTT, 0, false, false
	}
	deltaSent := st.PacketsSent - t.prevSent
	if deltaSent < DefaultDegradeMinPackets {
		return curRTT, t.lastLossRate, false, false
	}
	var deltaLost uint64
	if st.PacketsLost > t.prevLost {
		deltaLost = st.PacketsLost - t.prevLost
	}
	if deltaLost > deltaSent {
		deltaLost = deltaSent
	}
	t.prevSent = st.PacketsSent
	t.prevLost = st.PacketsLost

	lossRate = float64(deltaLost) / float64(deltaSent)
	t.lastLossRate = lossRate

	severeLoss := lossRate >= DefaultDegradeSevereLossRate
	moderateLoss := lossRate >= DefaultDegradeLossRate && curRTT >= DefaultDegradeLossMinRTT
	rttSuspect := curRTT >= pathDirectHardRTT ||
		(curRTT >= pathDirectDegradeRTT && (t.baselineRTT <= 0 || curRTT >= t.baselineRTT*2))
	suspect := severeLoss || moderateLoss || rttSuspect
	if !suspect {
		t.suspectWindows = 0
		if curRTT > 0 && (t.baselineRTT == 0 || curRTT < t.baselineRTT) {
			t.baselineRTT = curRTT
		}
		return curRTT, lossRate, false, true
	}
	t.suspectWindows++
	return curRTT, lossRate, t.suspectWindows >= DefaultDegradeConfirmWindows, false
}

func sessionClosedChan(sess ExitSession) <-chan struct{} {
	if cp, ok := sess.(sessionClosedProvider); ok {
		return cp.Closed()
	}
	return nil
}

func sessionHasStats(sess ExitSession) bool {
	_, ok := sess.(sessionStatsProvider)
	return ok
}

func (c *Client) prepareProbeLocked(
	node ExitNode,
	myGen uint64,
	ms *managedSession,
	st Status,
	relayName string,
	curRTT time.Duration,
	switchedAt time.Time,
) func() {
	closedCh := sessionClosedChan(ms.sess)
	hasStats := sessionHasStats(ms.sess)

	needMonitor := closedCh != nil
	switch st {
	case StatusDirectWAN:
		if c.peerRelayDialFn != nil && (curRTT >= c.peerRelayRTTThreshold || hasStats) {
			needMonitor = true
		}
	case StatusPeerRelay:
		if c.directDialFn != nil || (c.peerRelayDialFn != nil && relayName != "") || hasStats {
			needMonitor = true
		}
	}
	c.cancelProbeLocked()
	if !needMonitor {
		return nil
	}
	loopCtx, loopCancel := context.WithCancel(context.Background())
	c.probeCancel = loopCancel
	return func() {
		c.sessionMonitorLoop(loopCtx, loopCancel, node, myGen, ms, st, relayName, curRTT, switchedAt, closedCh, hasStats)
	}
}

func (c *Client) sessionMonitorLoop(
	ctx context.Context,
	cancel context.CancelFunc,
	node ExitNode,
	myGen uint64,
	curMS *managedSession,
	curStatus Status,
	curRelayName string,
	initialRTT time.Duration,
	switchedAt time.Time,
	closedCh <-chan struct{},
	hasStats bool,
) {
	defer cancel()

	// For non-probed statuses (e.g. LAN StatusDirect), only watch closedCh for
	// proactive eviction (e.g. OnPortHopExhausted / CloseOnRoamFail).
	if curStatus != StatusDirectWAN && curStatus != StatusPeerRelay {
		if closedCh == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-closedCh:
			c.evictActiveSession(myGen, curMS, errSessionClosed)
			return
		}
	}

	stats := newSessionStatsTracker(initialRTT)
	curRTT, curLoss, _, _ := stats.sample(curMS.sess)

	now := c.now()
	var (
		nextHealthAt       time.Time
		nextProbeAt        time.Time
		nextDegradeProbeAt time.Time
		probeAttempt       int
		degradeAttempt     int
	)
	if hasStats {
		nextHealthAt = now.Add(c.healthCheckInterval)
	}
	switch curStatus {
	case StatusDirectWAN:
		if c.peerRelayDialFn != nil && (curRTT >= c.peerRelayRTTThreshold || curLoss >= DefaultSoftLossRate) {
			nextProbeAt = now.Add(c.probeDelay)
		}
	case StatusPeerRelay:
		if c.directDialFn != nil || (c.peerRelayDialFn != nil && curRelayName != "") {
			nextProbeAt = now.Add(c.probeDelay)
		}
	}

	makeSwitchOpts := func(now time.Time, emergency bool) switchOpts {
		if emergency || switchedAt.IsZero() {
			return switchOpts{IgnoreDwell: true}
		}
		return switchOpts{
			Elapsed:  now.Sub(switchedAt),
			MinDwell: c.minDwell,
		}
	}

	tryProbeCandidate := func(
		probeFn DialFunc,
		wantPeerRelay bool,
		exclude []string,
		curSnap pathSnapshot,
		opts switchOpts,
	) bool {
		if probeFn == nil {
			return false
		}
		pctx, pcancel := context.WithTimeout(ctx, c.peerRelayProbeTimeout)
		if len(exclude) > 0 {
			pctx = WithExcludePeerRelays(pctx, exclude)
		}
		candRes, candErr := probeFn(pctx, node)
		pcancel()

		if candErr != nil || candRes.Session == nil {
			if candRes.Session != nil {
				_ = candRes.Session.Close()
			}
			return false
		}
		candStatus := StatusFromPathKind(candRes.PathKind)
		candRelay := strings.TrimSpace(candRes.RelayName)
		kindOK := (wantPeerRelay && candStatus == StatusPeerRelay) ||
			(!wantPeerRelay && (candStatus == StatusDirect || candStatus == StatusDirectWAN))
		if wantPeerRelay && curStatus == StatusPeerRelay && curRelayName != "" && candRelay != "" && candRelay == curRelayName {
			kindOK = false
		}
		// Refresh live metrics right before the switch gate if stats are available.
		if hasStats {
			liveRTT, liveLoss, _, _ := stats.sample(curMS.sess)
			if liveRTT > 0 {
				curSnap.RTT = liveRTT
			}
			if liveLoss > curSnap.LossRate {
				curSnap.LossRate = liveLoss
			}
		}
		candSnap := pathSnapshot{
			Status:  candStatus,
			RTT:     candRes.RTT,
			LossDeg: candRes.HandshakeLost > 0,
		}
		if kindOK && candRes.RTT > 0 && candRes.HandshakeLost == 0 && shouldSwitchPath(curSnap, candSnap, opts) {
			candRemoteIP := resolveDialRemoteIP(candRes)
			c.swapSession(myGen, curMS, candRes.Session, candStatus, candRelay, candRemoteIP, candRes.RTT, curSnap.RTT)
			return true
		}
		_ = candRes.Session.Close()
		return false
	}

	for {
		now = c.now()
		var nextWake time.Time
		if !nextHealthAt.IsZero() {
			nextWake = nextHealthAt
		}
		if !nextProbeAt.IsZero() && (nextWake.IsZero() || nextProbeAt.Before(nextWake)) {
			nextWake = nextProbeAt
		}

		if nextWake.IsZero() {
			if closedCh == nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-closedCh:
				c.evictActiveSession(myGen, curMS, errSessionClosed)
				return
			}
		}

		wait := nextWake.Sub(now)
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-closedCh:
			timer.Stop()
			c.evictActiveSession(myGen, curMS, errSessionClosed)
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}

		now = c.now()
		healthDue := !nextHealthAt.IsZero() && !now.Before(nextHealthAt)
		probeDue := !nextProbeAt.IsZero() && !now.Before(nextProbeAt)

		if healthDue {
			var (
				degradedTrigger bool
				healthyWindow   bool
			)
			curRTT, curLoss, degradedTrigger, healthyWindow = stats.sample(curMS.sess)
			nextHealthAt = now.Add(c.healthCheckInterval)

			if healthyWindow {
				degradeAttempt = 0
				nextDegradeProbeAt = time.Time{}
			}

			if curStatus == StatusDirectWAN && c.peerRelayDialFn != nil {
				if curRTT >= c.peerRelayRTTThreshold || curLoss >= DefaultSoftLossRate {
					if nextProbeAt.IsZero() {
						nextProbeAt = now.Add(c.probeDelay)
						probeDue = !now.Before(nextProbeAt)
					}
				} else {
					nextProbeAt = time.Time{}
					probeAttempt = 0
					probeDue = false
				}
			}

			if curStatus == StatusPeerRelay && degradedTrigger {
				stats.suspectWindows = 0
				if curRelayName != "" {
					c.markRelayDegraded(node, curRelayName)
				}
				if !nextDegradeProbeAt.IsZero() && now.Before(nextDegradeProbeAt) {
					continue
				}
				c.logf("exit: peer-relay degraded node=%s relay=%s rtt=%s loss=%.0f%%",
					node.Name, curRelayName, curRTT.Round(time.Millisecond), curLoss*100)

				degradedCur := pathSnapshot{
					Status:   StatusPeerRelay,
					RTT:      curRTT,
					LossRate: curLoss,
					LossDeg:  curLoss >= DefaultDegradeSevereLossRate || (curLoss >= DefaultDegradeLossRate && curRTT >= DefaultDegradeLossMinRTT),
				}
				opts := makeSwitchOpts(now, true)
				if c.directDialFn == nil && c.peerRelayDialFn == nil {
					c.evictActiveSession(myGen, curMS, errPeerRelayDegraded)
					return
				}
				if tryProbeCandidate(c.directDialFn, false, nil, degradedCur, opts) {
					return
				}
				if ctx.Err() != nil {
					return
				}
				exclude := c.excludedRelaysFor(node.Name, curRelayName)
				if tryProbeCandidate(c.peerRelayDialFn, true, exclude, degradedCur, opts) {
					return
				}
				if ctx.Err() != nil {
					return
				}
				degradeAttempt++
				backoff := c.probeBackoffFor(degradeAttempt - 1)
				nextDegradeProbeAt = c.now().Add(backoff)
				nextProbeAt = nextDegradeProbeAt
				continue
			}
		}

		if !probeDue {
			continue
		}

		if hasStats && !healthDue {
			curRTT, curLoss, _, _ = stats.sample(curMS.sess)
		}
		curSnap := pathSnapshot{
			Status:   curStatus,
			RTT:      curRTT,
			LossRate: curLoss,
		}

		// Re-check direct-wan trigger condition after refreshing live stats.
		if curStatus == StatusDirectWAN && curRTT < c.peerRelayRTTThreshold && curLoss < DefaultSoftLossRate {
			nextProbeAt = time.Time{}
			probeAttempt = 0
			continue
		}

		// Enforce minimum dwell before non-emergency switches.
		emergency := curSnap.isLossDegraded() || curSnap.RTT >= pathDirectHardRTT
		if !emergency && !switchedAt.IsZero() {
			if rem := c.minDwell - now.Sub(switchedAt); rem > 0 {
				nextProbeAt = now.Add(rem)
				continue
			}
		}

		opts := makeSwitchOpts(now, emergency)
		switch curStatus {
		case StatusDirectWAN:
			exclude := c.excludedRelaysFor(node.Name, "")
			if tryProbeCandidate(c.peerRelayDialFn, true, exclude, curSnap, opts) {
				return
			}
		case StatusPeerRelay:
			if tryProbeCandidate(c.directDialFn, false, nil, curSnap, opts) {
				return
			}
			if ctx.Err() != nil {
				return
			}
			if c.peerRelayDialFn != nil && curRelayName != "" {
				exclude := c.excludedRelaysFor(node.Name, curRelayName)
				if tryProbeCandidate(c.peerRelayDialFn, true, exclude, curSnap, opts) {
					return
				}
			}
		}

		if ctx.Err() != nil {
			return
		}
		probeAttempt++
		nextProbeAt = c.now().Add(c.probeBackoffFor(probeAttempt - 1))
	}
}

func (c *Client) swapSession(
	myGen uint64,
	expectedOld *managedSession,
	newSess ExitSession,
	newStatus Status,
	newRelayName string,
	newRemoteIP netip.Addr,
	newRTT time.Duration,
	oldRTT time.Duration,
) {
	var (
		closeOld    ExitSession
		probeLaunch func()
	)
	c.mu.Lock()
	if c.closed || c.gen != myGen || c.sess != expectedOld {
		c.mu.Unlock()
		_ = newSess.Close()
		return
	}
	oldMS := c.sess
	newMS := &managedSession{sess: newSess}
	now := c.now()
	c.sess = newMS
	c.status = newStatus
	c.relayName = strings.TrimSpace(newRelayName)
	c.switchedAt = now
	if newRemoteIP.IsValid() {
		c.remoteIP = newRemoteIP
	}
	c.lastActive = now
	node := c.node
	remoteIP := c.remoteIP
	relayName := c.relayName
	if oldMS != nil {
		oldMS.retiring = true
		if oldMS.active == 0 {
			closeOld = oldMS.sess
		} else {
			if c.retiring == nil {
				c.retiring = make(map[*managedSession]struct{})
			}
			c.retiring[oldMS] = struct{}{}
		}
	}
	probeLaunch = c.prepareProbeLocked(node, myGen, newMS, newStatus, relayName, newRTT, now)
	c.mu.Unlock()

	if closeOld != nil {
		_ = closeOld.Close()
	}
	c.drainNotify()
	if probeLaunch != nil {
		go probeLaunch()
	}
	c.logf("exit: switched node=%s path=%s remote=%s rtt=%s (was %s)",
		node.Name, newStatus, formatRemoteIP(remoteIP), newRTT.Round(time.Millisecond), oldRTT.Round(time.Millisecond))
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
	clear(c.degradedRelays)
	toClose := c.takeAllSessionsLocked()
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
	clear(c.degradedRelays)
	toClose := c.takeAllSessionsLocked()
	c.status = StatusIdle
	c.lastErr = nil
	onReset := c.onReset
	c.mu.Unlock()

	if onReset != nil {
		onReset()
	}
	if hadSess {
		c.logf("exit: reset transport node=%s", nodeName)
	}
	_ = closeSessions(toClose)
	c.drainNotify()
}

// DialTCP opens an outbound TCP stream through the currently selected exit node.
// If the transport was reaped due to idleness (or not yet connected), DialTCP
// lazily re-dials the selected node. Returns ErrNoExitNode when no node is selected.
func (c *Client) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	ms, myGen, err := c.acquireSession(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := ms.sess.DialTCP(ctx, host, port)
	if err != nil {
		if isSessionFatalError(err) {
			c.evictSession(myGen, ms, err)
		} else {
			c.releaseStreamNoTouch(ms)
		}
		return nil, err
	}
	return &trackedConn{
		Conn: conn,
		onClose: func() {
			c.releaseStream(ms)
		},
	}, nil
}

// OpenUDP allocates a logical UDP session through the currently selected exit
// node. If the transport was reaped due to idleness (or not yet connected),
// OpenUDP lazily re-dials the selected node. Returns ErrNoExitNode when no
// node is selected.
func (c *Client) OpenUDP(ctx context.Context) (ExitUDPSession, error) {
	ms, myGen, err := c.acquireSession(ctx)
	if err != nil {
		return nil, err
	}
	u, err := ms.sess.OpenUDPSession()
	if err != nil {
		if isSessionFatalError(err) {
			c.evictSession(myGen, ms, err)
		} else {
			c.releaseStreamNoTouch(ms)
		}
		return nil, err
	}
	return &trackedUDPSession{
		ExitUDPSession: u,
		onClose: func() {
			c.releaseStream(ms)
		},
	}, nil
}

func (c *Client) acquireSession(ctx context.Context) (*managedSession, uint64, error) {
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
			ms := c.sess
			myGen := c.gen
			ms.active++
			c.lastActive = c.now()
			c.mu.Unlock()
			return ms, myGen, nil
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
		dialCtx := c.contextWithExcludedRelays(ctx, node.Name, "")
		res, err := c.dialFn(dialCtx, node)
		out := c.commitDial(res, err, dialCommitOpts{
			node:             node,
			myGen:            myGen,
			waitCh:           waitCh,
			preserveRemoteIP: true,
			claimStream:      true,
			logVerb:          "redial",
			logDone:          "redialed",
		})
		if out.stale {
			// Selection changed mid-dial; loop to re-evaluate the new target.
			continue
		}
		if out.err != nil {
			return nil, 0, out.err
		}
		return out.ms, myGen, nil
	}
}

func (c *Client) releaseStream(ms *managedSession) {
	c.releaseStreamLocked(ms, true)
}

func (c *Client) releaseStreamNoTouch(ms *managedSession) {
	c.releaseStreamLocked(ms, false)
}

func (c *Client) releaseStreamLocked(ms *managedSession, touch bool) {
	var toClose ExitSession
	c.mu.Lock()
	if ms != nil {
		if ms.active > 0 {
			ms.active--
		}
		if c.sess == ms {
			if touch {
				c.lastActive = c.now()
			}
		} else if _, ok := c.retiring[ms]; ok && ms.active == 0 {
			delete(c.retiring, ms)
			toClose = ms.sess
		}
	}
	c.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

// evictActiveSession evicts ms only if it is still the active session for gen.
// Unlike evictSession (used by stream holders on DialTCP/OpenUDP failure), it
// never decrements ms.active or touches c.retiring when ms has already been
// superseded, so background monitors cannot steal a live stream's refcount.
func (c *Client) evictActiveSession(gen uint64, ms *managedSession, err error) bool {
	if c == nil || ms == nil {
		return false
	}
	var (
		oldSess  ExitSession
		nodeName string
	)
	c.mu.Lock()
	if !c.closed && c.gen == gen && c.sess == ms {
		c.gen++
		c.cancelProbeLocked()
		nodeName = c.node.Name
		oldSess = ms.sess
		c.sess = nil
		c.relayName = ""
		c.switchedAt = time.Time{}
		c.status = StatusIdle
		c.lastErr = err
	}
	c.mu.Unlock()

	if oldSess != nil {
		c.logf("exit: session evicted node=%s err=%v", nodeName, err)
		_ = oldSess.Close()
		c.drainNotify()
		return true
	}
	return false
}

func (c *Client) evictSession(gen uint64, ms *managedSession, err error) {
	var oldSess ExitSession
	var nodeName string
	var evicted bool
	c.mu.Lock()
	if c.gen == gen && c.sess == ms {
		c.gen++
		c.cancelProbeLocked()
		nodeName = c.node.Name
		oldSess = ms.sess
		c.sess = nil
		c.relayName = ""
		c.switchedAt = time.Time{}
		c.status = StatusIdle
		c.lastErr = err
		evicted = true
	} else if ms != nil {
		if ms.active > 0 {
			ms.active--
		}
		if _, ok := c.retiring[ms]; ok && ms.active == 0 {
			delete(c.retiring, ms)
			oldSess = ms.sess
		}
	}
	c.mu.Unlock()

	if oldSess != nil {
		if evicted {
			c.logf("exit: session evicted node=%s err=%v", nodeName, err)
		}
		_ = oldSess.Close()
	}
	if evicted {
		c.drainNotify()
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
		return nil
	}
	c.closed = true
	c.gen++
	c.node = ExitNode{}
	c.remoteIP = netip.Addr{}
	c.status = StatusIdle
	toClose := c.takeAllSessionsLocked()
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
