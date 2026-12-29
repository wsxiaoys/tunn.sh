package edgehttp

import (
	"container/list"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const defaultLimiterMaxEntries = 10000

type limiterEntry struct {
	key  string
	hits []time.Time
	elem *list.Element
}

func (e *limiterEntry) isExpired(cut time.Time) bool {
	return len(e.hits) == 0 || !e.hits[len(e.hits)-1].After(cut)
}

// limiter allows n events per key per window (pairing attempts per IP / IPv6 /64).
type limiter struct {
	n          int
	window     time.Duration
	maxEntries int
	now        func() time.Time

	mu        sync.Mutex
	hits      map[string]*limiterEntry
	order     *list.List // front = most recently seen, back = least recently seen
	lastSweep time.Time
}

func newLimiter(n int, window time.Duration) *limiter {
	return newLimiterWithCap(n, window, defaultLimiterMaxEntries, time.Now)
}

func newLimiterWithCap(n int, window time.Duration, maxEntries int, now func() time.Time) *limiter {
	if maxEntries <= 0 {
		maxEntries = defaultLimiterMaxEntries
	}
	if now == nil {
		now = time.Now
	}
	return &limiter{
		n:          n,
		window:     window,
		maxEntries: maxEntries,
		now:        now,
		hits:       make(map[string]*limiterEntry),
		order:      list.New(),
	}
}

// normalizeRateLimitKey normalizes an IP (or host:port) into a rate-limit
// bucket key: IPv4 addresses (including unmapped IPv4-mapped IPv6) bucket per
// address, IPv6 addresses bucket per /64 prefix with any zone stripped, and
// non-IP inputs fall back to the trimmed raw string.
func normalizeRateLimitKey(raw string) string {
	s := strings.TrimSpace(raw)
	cand := s
	if strings.HasPrefix(cand, "[") && strings.HasSuffix(cand, "]") {
		cand = cand[1 : len(cand)-1]
	}
	addr, err := netip.ParseAddr(cand)
	if err != nil {
		ap, apErr := netip.ParseAddrPort(s)
		if apErr != nil {
			return s
		}
		addr = ap.Addr()
	}
	addr = addr.WithZone("").Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

func (l *limiter) removeEntry(e *limiterEntry) {
	l.order.Remove(e.elem)
	delete(l.hits, e.key)
}

func (l *limiter) allow(rawKey string) bool {
	if l.n <= 0 {
		return false
	}
	key := normalizeRateLimitKey(rawKey)

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	cut := now.Add(-l.window)

	if e, ok := l.hits[key]; ok {
		kept := e.hits[:0]
		for _, t := range e.hits {
			if t.After(cut) {
				kept = append(kept, t)
			}
		}
		e.hits = kept
		l.order.MoveToFront(e.elem)
		if len(e.hits) >= l.n {
			return false
		}
		e.hits = append(e.hits, now)
		return true
	}

	if len(l.hits) >= l.maxEntries {
		// 1. Pop expired entries from the back of the LRU list.
		for elem := l.order.Back(); elem != nil && len(l.hits) >= l.maxEntries; {
			prev := elem.Prev()
			e := elem.Value.(*limiterEntry)
			if !e.isExpired(cut) {
				break
			}
			l.removeEntry(e)
			elem = prev
		}
		// 2. Periodically sweep the full map for any expired entries that were
		//    moved toward the front (e.g. a rejected key that later expired).
		if len(l.hits) >= l.maxEntries && (l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= l.window/4) {
			for _, e := range l.hits {
				if e.isExpired(cut) {
					l.removeEntry(e)
				}
			}
			l.lastSweep = now
		}
		// 3. Evict the least-recently-active entry if still at capacity.
		for len(l.hits) >= l.maxEntries {
			back := l.order.Back()
			if back == nil {
				break
			}
			l.removeEntry(back.Value.(*limiterEntry))
		}
	}

	e := &limiterEntry{
		key:  key,
		hits: []time.Time{now},
	}
	e.elem = l.order.PushFront(e)
	l.hits[key] = e
	return true
}
