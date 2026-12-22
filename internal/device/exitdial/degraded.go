package exitdial

import (
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultDegradedIPTTL is how long a direct exit peer IP is skipped after
// source-port hop recovery is exhausted on confirmed degradation.
const DefaultDegradedIPTTL = 3 * time.Minute

// DefaultDegradedRelayTTL is how long a degraded peer/amp relay name is
// excluded after sustained degradation on an exit session.
const DefaultDegradedRelayTTL = 3 * time.Minute

// DegradedIPTracker remembers per-target direct exit peer IPs whose QUIC
// transport exhausted source-port hopping, so subsequent redials skip all
// currently degraded direct IPs (e.g. both IPv6 and IPv4 on dual-stack targets)
// for a bounded per-IP TTL and fall back to an alternate candidate or external
// peer-relay.
type DegradedIPTracker struct {
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[string]map[netip.Addr]time.Time
}

// NewDegradedIPTracker constructs a DegradedIPTracker with the given TTL
// (defaults to DefaultDegradedIPTTL when ttl <= 0).
func NewDegradedIPTracker(ttl time.Duration) *DegradedIPTracker {
	if ttl <= 0 {
		ttl = DefaultDegradedIPTTL
	}
	return &DegradedIPTracker{
		ttl:     ttl,
		now:     time.Now,
		entries: make(map[string]map[netip.Addr]time.Time),
	}
}

func normalizeDegradedTarget(target string) string {
	return strings.ToLower(NormalizeTarget(target))
}

func (t *DegradedIPTracker) nowTime() time.Time {
	if t != nil && t.now != nil {
		return t.now()
	}
	return time.Now()
}

// Mark records ip as degraded for target until TTL elapses. Invalid or zoned
// IPs and empty targets are ignored. Multiple IPs per target are tracked
// independently with per-IP TTL expiration.
func (t *DegradedIPTracker) Mark(target string, ip netip.Addr) {
	if t == nil || !ip.IsValid() || ip.Zone() != "" {
		return
	}
	key := normalizeDegradedTarget(target)
	if key == "" {
		return
	}
	ttl := t.ttl
	if ttl <= 0 {
		ttl = DefaultDegradedIPTTL
	}
	t.mu.Lock()
	if t.entries == nil {
		t.entries = make(map[string]map[netip.Addr]time.Time)
	}
	ips := t.entries[key]
	if ips == nil {
		ips = make(map[netip.Addr]time.Time)
		t.entries[key] = ips
	}
	ips[ip.Unmap()] = t.nowTime().Add(ttl)
	t.mu.Unlock()
}

// SkippedIPs returns all currently active (non-expired) degraded direct IPs
// for target, sorted deterministically. Returns nil when none are active.
func (t *DegradedIPTracker) SkippedIPs(target string) []netip.Addr {
	if t == nil {
		return nil
	}
	key := normalizeDegradedTarget(target)
	if key == "" {
		return nil
	}
	now := t.nowTime()
	t.mu.Lock()
	defer t.mu.Unlock()
	ips := t.entries[key]
	if len(ips) == 0 {
		return nil
	}
	var out []netip.Addr
	for ip, exp := range ips {
		if !now.Before(exp) {
			delete(ips, ip)
			continue
		}
		out = append(out, ip)
	}
	if len(ips) == 0 {
		delete(t.entries, key)
		return nil
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return out
}

// Clear drops all tracked degraded direct IPs across all targets (e.g. on
// network roam or transport reset).
func (t *DegradedIPTracker) Clear() {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.entries)
	t.mu.Unlock()
}

// ClearTarget drops all tracked degraded direct IPs for target.
func (t *DegradedIPTracker) ClearTarget(target string) {
	if t == nil {
		return
	}
	key := normalizeDegradedTarget(target)
	if key == "" {
		return
	}
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}

// DegradedRelayTracker remembers per-target peer/amp relay names that suffered
// sustained degradation, so subsequent lateral probes and redials pass them in
// RelayReq.Exclude for a bounded per-relay TTL.
type DegradedRelayTracker struct {
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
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

func (t *DegradedRelayTracker) nowTime() time.Time {
	if t != nil && t.now != nil {
		return t.now()
	}
	return time.Now()
}

// Mark records relayName as degraded for target until TTL elapses.
func (t *DegradedRelayTracker) Mark(target, relayName string) {
	if t == nil {
		return
	}
	key := normalizeDegradedTarget(target)
	name := strings.TrimSpace(relayName)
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
	relays[name] = t.nowTime().Add(ttl)
	t.mu.Unlock()
}

// Excluded returns all currently active (non-expired) degraded relay names for
// target, sorted deterministically. Returns nil when none are active.
func (t *DegradedRelayTracker) Excluded(target string) []string {
	if t == nil {
		return nil
	}
	key := normalizeDegradedTarget(target)
	if key == "" {
		return nil
	}
	now := t.nowTime()
	t.mu.Lock()
	defer t.mu.Unlock()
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
	key := normalizeDegradedTarget(target)
	if key == "" {
		return
	}
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}
