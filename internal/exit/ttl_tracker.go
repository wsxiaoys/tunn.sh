package exit

import (
	"slices"
	"sync"
	"time"
)

// TTLTracker remembers per-target degraded entries with independent per-entry
// TTL expiration, lazy pruning on read, and deterministic sorting.
type TTLTracker[V comparable] struct {
	ttl        time.Duration
	defaultTTL time.Duration
	cmp        func(a, b V) int

	mu      sync.Mutex
	now     func() time.Time
	entries map[string]map[V]time.Time
}

// NewTTLTracker constructs a TTLTracker with the given TTL (falling back to
// defaultTTL when ttl <= 0) and sort comparator cmp.
func NewTTLTracker[V comparable](ttl, defaultTTL time.Duration, cmp func(a, b V) int) TTLTracker[V] {
	if ttl <= 0 {
		ttl = defaultTTL
	}
	return TTLTracker[V]{
		ttl:        ttl,
		defaultTTL: defaultTTL,
		cmp:        cmp,
		now:        time.Now,
		entries:    make(map[string]map[V]time.Time),
	}
}

// SetNow overrides the clock used for TTL calculations (intended for
// deterministic unit tests). Passing nil restores time.Now.
func (t *TTLTracker[V]) SetNow(fn func() time.Time) {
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

func (t *TTLTracker[V]) nowTimeLocked() time.Time {
	if t != nil && t.now != nil {
		return t.now()
	}
	return time.Now()
}

// Mark records val under targetKey until TTL elapses. Empty targetKey is ignored.
func (t *TTLTracker[V]) Mark(targetKey string, val V, fallbackTTL time.Duration) {
	if t == nil || targetKey == "" {
		return
	}
	ttl := t.ttl
	if ttl <= 0 {
		ttl = t.defaultTTL
	}
	if ttl <= 0 {
		ttl = fallbackTTL
	}
	t.mu.Lock()
	if t.entries == nil {
		t.entries = make(map[string]map[V]time.Time)
	}
	bucket := t.entries[targetKey]
	if bucket == nil {
		bucket = make(map[V]time.Time)
		t.entries[targetKey] = bucket
	}
	bucket[val] = t.nowTimeLocked().Add(ttl)
	t.mu.Unlock()
}

// Active returns all currently active (non-expired) values for targetKey,
// pruning expired entries and sorting deterministically when cmp is set.
// Returns nil when none are active.
func (t *TTLTracker[V]) Active(targetKey string, fallbackCmp func(a, b V) int) []V {
	if t == nil || targetKey == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.nowTimeLocked()
	bucket := t.entries[targetKey]
	if len(bucket) == 0 {
		return nil
	}
	var out []V
	for val, exp := range bucket {
		if !now.Before(exp) {
			delete(bucket, val)
			continue
		}
		out = append(out, val)
	}
	if len(bucket) == 0 {
		delete(t.entries, targetKey)
		return nil
	}
	cmp := t.cmp
	if cmp == nil {
		cmp = fallbackCmp
	}
	if cmp != nil {
		slices.SortFunc(out, cmp)
	}
	return out
}

// Clear drops all tracked entries across all targets.
func (t *TTLTracker[V]) Clear() {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.entries)
	t.mu.Unlock()
}

// ClearTarget drops all tracked entries for targetKey.
func (t *TTLTracker[V]) ClearTarget(targetKey string) {
	if t == nil || targetKey == "" {
		return
	}
	t.mu.Lock()
	delete(t.entries, targetKey)
	t.mu.Unlock()
}
