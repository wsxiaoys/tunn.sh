package exit

import (
	"cmp"
	"context"
	"strings"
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
	tr TTLTracker[string]
}

// NewDegradedRelayTracker constructs a DegradedRelayTracker with the given TTL
// (defaults to DefaultDegradedRelayTTL when ttl <= 0).
func NewDegradedRelayTracker(ttl time.Duration) *DegradedRelayTracker {
	return &DegradedRelayTracker{
		tr: NewTTLTracker(ttl, DefaultDegradedRelayTTL, cmp.Compare[string]),
	}
}

// SetNow overrides the clock used for TTL calculations (intended for
// deterministic unit tests). Passing nil restores time.Now.
func (t *DegradedRelayTracker) SetNow(fn func() time.Time) {
	if t == nil {
		return
	}
	t.tr.SetNow(fn)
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
	t.tr.Mark(key, name, DefaultDegradedRelayTTL)
}

// Excluded returns all currently active (non-expired) degraded relay names for
// target, normalized to lowercase and sorted deterministically. Returns nil
// when none are active.
func (t *DegradedRelayTracker) Excluded(target string) []string {
	if t == nil {
		return nil
	}
	return t.tr.Active(normalizeNodeKey(target), cmp.Compare[string])
}

// Clear drops all tracked degraded peer relays across all targets.
func (t *DegradedRelayTracker) Clear() {
	if t == nil {
		return
	}
	t.tr.Clear()
}

// ClearTarget drops all tracked degraded peer relays for target.
func (t *DegradedRelayTracker) ClearTarget(target string) {
	if t == nil {
		return
	}
	t.tr.ClearTarget(normalizeNodeKey(target))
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
	return t.tr.LiveSnapshot(st)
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
	ev := t.tr.Sample(st)
	return ev.RTT, ev.LossRate, ev.Trigger, ev.Healthy
}
