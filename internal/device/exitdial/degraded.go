package exitdial

import (
	"net/netip"
	"strings"
	"sync"
	"time"
)

// DefaultDegradedIPTTL is how long a direct exit peer IP is skipped after
// source-port hop recovery is exhausted on confirmed degradation.
const DefaultDegradedIPTTL = 3 * time.Minute

type degradedIPEntry struct {
	ip        netip.Addr
	expiresAt time.Time
}

// DegradedIPTracker remembers per-target direct exit peer IPs whose QUIC
// transport exhausted source-port hopping, so the subsequent redial skips that
// direct IP for a bounded TTL and falls back to an alternate candidate or
// external peer-relay.
type DegradedIPTracker struct {
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[string]degradedIPEntry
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
		entries: make(map[string]degradedIPEntry),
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
// IPs and empty targets are ignored.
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
		t.entries = make(map[string]degradedIPEntry)
	}
	t.entries[key] = degradedIPEntry{
		ip:        ip.Unmap(),
		expiresAt: t.nowTime().Add(ttl),
	}
	t.mu.Unlock()
}

// SkippedIP returns the currently degraded direct IP for target, or an invalid
// netip.Addr if none is active or the entry has expired.
func (t *DegradedIPTracker) SkippedIP(target string) netip.Addr {
	if t == nil {
		return netip.Addr{}
	}
	key := normalizeDegradedTarget(target)
	if key == "" {
		return netip.Addr{}
	}
	now := t.nowTime()
	t.mu.Lock()
	defer t.mu.Unlock()
	ent, ok := t.entries[key]
	if !ok {
		return netip.Addr{}
	}
	if !now.Before(ent.expiresAt) {
		delete(t.entries, key)
		return netip.Addr{}
	}
	return ent.ip
}
