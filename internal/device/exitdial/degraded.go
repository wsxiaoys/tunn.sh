package exitdial

import (
	"net/netip"
	"strings"
	"time"

	"tunn.sh/internal/exit"
)

// DefaultDegradedIPTTL is how long a direct exit peer IP is skipped after
// source-port hop recovery is exhausted on confirmed degradation.
const DefaultDegradedIPTTL = 3 * time.Minute

// DefaultDegradedRelayTTL is how long a degraded peer/amp relay name is
// excluded after sustained degradation on an exit session.
const DefaultDegradedRelayTTL = exit.DefaultDegradedRelayTTL

// DegradedIPTracker remembers per-target direct exit peer IPs whose QUIC
// transport exhausted source-port hopping, so subsequent redials skip all
// currently degraded direct IPs (e.g. both IPv6 and IPv4 on dual-stack targets)
// for a bounded per-IP TTL and fall back to an alternate candidate or external
// peer-relay.
type DegradedIPTracker struct {
	tr exit.TTLTracker[netip.Addr]
}

// NewDegradedIPTracker constructs a DegradedIPTracker with the given TTL
// (defaults to DefaultDegradedIPTTL when ttl <= 0).
func NewDegradedIPTracker(ttl time.Duration) *DegradedIPTracker {
	return &DegradedIPTracker{
		tr: exit.NewTTLTracker(ttl, DefaultDegradedIPTTL, netip.Addr.Compare),
	}
}

func normalizeDegradedTarget(target string) string {
	return strings.ToLower(NormalizeTarget(target))
}

// SetNow overrides the clock used for TTL calculations (intended for
// deterministic unit tests). Passing nil restores time.Now.
func (t *DegradedIPTracker) SetNow(fn func() time.Time) {
	if t == nil {
		return
	}
	t.tr.SetNow(fn)
}

// Mark records ip as degraded for target until TTL elapses. Invalid or zoned
// IPs and empty targets are ignored. Multiple IPs per target are tracked
// independently with per-IP TTL expiration.
func (t *DegradedIPTracker) Mark(target string, ip netip.Addr) {
	if t == nil || !ip.IsValid() || ip.Zone() != "" {
		return
	}
	t.tr.Mark(normalizeDegradedTarget(target), ip.Unmap(), DefaultDegradedIPTTL)
}

// SkippedIPs returns all currently active (non-expired) degraded direct IPs
// for target, sorted deterministically. Returns nil when none are active.
func (t *DegradedIPTracker) SkippedIPs(target string) []netip.Addr {
	if t == nil {
		return nil
	}
	return t.tr.Active(normalizeDegradedTarget(target), netip.Addr.Compare)
}

// Clear drops all tracked degraded direct IPs across all targets (e.g. on
// network roam or transport reset).
func (t *DegradedIPTracker) Clear() {
	if t == nil {
		return
	}
	t.tr.Clear()
}

// ClearTarget drops all tracked degraded direct IPs for target.
func (t *DegradedIPTracker) ClearTarget(target string) {
	if t == nil {
		return
	}
	t.tr.ClearTarget(normalizeDegradedTarget(target))
}

// DegradedRelayTracker is an alias for exit.DegradedRelayTracker so
// exit.Client, Dialer, and AutoMigrateOnConnected share a single degraded-relay
// ledger.
type DegradedRelayTracker = exit.DegradedRelayTracker

// NewDegradedRelayTracker constructs a DegradedRelayTracker with the given TTL
// (defaults to DefaultDegradedRelayTTL when ttl <= 0).
func NewDegradedRelayTracker(ttl time.Duration) *DegradedRelayTracker {
	return exit.NewDegradedRelayTracker(ttl)
}
