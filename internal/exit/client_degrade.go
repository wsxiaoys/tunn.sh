package exit

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/x/link/pathscore"
)

func normalizeNodeKey(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.TrimSuffix(n, ".tunn")
	return n
}

func normalizeRelayName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// DegradedRelayTracker remembers per-target peer/amp relay names that suffered
// sustained degradation, so subsequent lateral probes and redials exclude them
// for a bounded per-relay TTL. A single tracker instance can be shared across
// exit.Client, exitdial.Dialer, and roam/auto-migrate callbacks so all mark,
// query, and clear paths operate on one source of truth.
type DegradedRelayTracker struct {
	ttl time.Duration

	mu      sync.Mutex
	now     func() time.Time
	entries map[string]map[string]time.Time
}

// NewDegradedRelayTracker constructs a DegradedRelayTracker with the given TTL
// (defaults to DefaultDegradedRelayTTL when ttl <= 0).
func NewDegradedRelayTracker(ttl time.Duration) *DegradedRelayTracker {
	if ttl <= 0 {
		ttl = DefaultDegradedRelayTTL
	}
	return &DegradedRelayTracker{
		ttl:     ttl,
		now:     time.Now,
		entries: make(map[string]map[string]time.Time),
	}
}

// SetNow overrides the clock used for TTL calculations (intended for
// deterministic unit tests). Passing nil restores time.Now.
func (t *DegradedRelayTracker) SetNow(fn func() time.Time) {
	if t == nil {
		return
	}
	if fn == nil {
		fn = time.Now
	}
	t.mu.Lock()
	t.now = fn
	t.mu.Unlock()
}

func (t *DegradedRelayTracker) nowTimeLocked() time.Time {
	if t != nil && t.now != nil {
		return t.now()
	}
	return time.Now()
}

// Mark records relayName as degraded for target until TTL elapses. Target and
// relay names are normalized case-insensitively.
func (t *DegradedRelayTracker) Mark(target, relayName string) {
	if t == nil {
		return
	}
	key := normalizeNodeKey(target)
	name := normalizeRelayName(relayName)
	if key == "" || name == "" {
		return
	}
	ttl := t.ttl
	if ttl <= 0 {
		ttl = DefaultDegradedRelayTTL
	}
	t.mu.Lock()
	if t.entries == nil {
		t.entries = make(map[string]map[string]time.Time)
	}
	relays := t.entries[key]
	if relays == nil {
		relays = make(map[string]time.Time)
		t.entries[key] = relays
	}
	relays[name] = t.nowTimeLocked().Add(ttl)
	t.mu.Unlock()
}

// Excluded returns all currently active (non-expired) degraded relay names for
// target, normalized to lowercase and sorted deterministically. Returns nil
// when none are active.
func (t *DegradedRelayTracker) Excluded(target string) []string {
	if t == nil {
		return nil
	}
	key := normalizeNodeKey(target)
	if key == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.nowTimeLocked()
	relays := t.entries[key]
	if len(relays) == 0 {
		return nil
	}
	var out []string
	for name, exp := range relays {
		if !now.Before(exp) {
			delete(relays, name)
			continue
		}
		out = append(out, name)
	}
	if len(relays) == 0 {
		delete(t.entries, key)
		return nil
	}
	sort.Strings(out)
	return out
}

// Clear drops all tracked degraded peer relays across all targets.
func (t *DegradedRelayTracker) Clear() {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.entries)
	t.mu.Unlock()
}

// ClearTarget drops all tracked degraded peer relays for target.
func (t *DegradedRelayTracker) ClearTarget(target string) {
	if t == nil {
		return
	}
	key := normalizeNodeKey(target)
	if key == "" {
		return
	}
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}

// DegradedRelays returns the degraded-relay tracker used by this Client.
func (c *Client) DegradedRelays() *DegradedRelayTracker {
	if c == nil {
		return nil
	}
	return c.degradedRelays
}

func (c *Client) markRelayDegraded(node ExitNode, relayName string) {
	name := normalizeRelayName(relayName)
	key := normalizeNodeKey(node.Name)
	if name == "" || key == "" {
		return
	}
	c.degradedRelays.Mark(node.Name, name)
	c.mu.Lock()
	cb := c.onPeerRelayDegraded
	c.mu.Unlock()
	if cb != nil {
		cb(node, name)
	}
}

func (c *Client) excludedRelaysFor(nodeName, extra string) []string {
	var names []string
	if extra = normalizeRelayName(extra); extra != "" {
		names = append(names, extra)
	}
	if c.degradedRelays != nil {
		names = append(names, c.degradedRelays.Excluded(nodeName)...)
	}
	return CleanRelayNames(names)
}

func (c *Client) contextWithExcludedRelays(ctx context.Context, nodeName, extra string) context.Context {
	names := c.excludedRelaysFor(nodeName, extra)
	if len(names) == 0 {
		return ctx
	}
	return WithExcludePeerRelays(ctx, names)
}

type sessionStatsTracker struct {
	initialRTT time.Duration
	tr         *pathscore.DegradeTracker
}

func newSessionStatsTracker(initialRTT time.Duration) *sessionStatsTracker {
	return &sessionStatsTracker{
		initialRTT: initialRTT,
		tr: pathscore.NewDegradeTracker(pathscore.DegradeConfig{
			InitialRTT:     initialRTT,
			MinPackets:     DefaultDegradeMinPackets,
			ConfirmWindows: DefaultDegradeConfirmWindows,
			LazyAnchor:     true,
		}),
	}
}

func connStatsFromSession(st SessionStats) pathscore.ConnStats {
	return pathscore.ConnStats{
		SmoothedRTT:     st.SmoothedRTT,
		LatestRTT:       st.LatestRTT,
		MinRTT:          st.MinRTT,
		PacketsSent:     st.PacketsSent,
		PacketsLost:     st.PacketsLost,
		PacketsReceived: st.PacketsReceived,
	}
}

// liveSnapshot refreshes live RTT and returns the latest confirmed loss rate
// without advancing the packet-loss/silent-blackhole evaluation window. Used on
// off-cadence probe gates (probeDue / acceptProbeOutcome) so a sub-RTT burst
// right after a health tick cannot falsely look like a silent blackhole.
func (t *sessionStatsTracker) liveSnapshot(sess ExitSession) (curRTT time.Duration, lossRate float64) {
	sp, ok := sess.(sessionStatsProvider)
	if !ok {
		return t.initialRTT, 0
	}
	st, ok := sp.Stats()
	if !ok {
		return t.initialRTT, 0
	}
	return t.tr.LiveSnapshot(connStatsFromSession(st))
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
	ev := t.tr.Sample(connStatsFromSession(st))
	return ev.RTT, ev.LossRate, ev.Trigger, ev.Healthy
}
