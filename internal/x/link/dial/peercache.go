package dial

import (
	"encoding/json"
	"time"

	"tunn.sh/internal/x/link"
)

const peerCacheNamespace = "peers"

// peerCacheTTL is how long a cached peer stays valid. It is long — a node keeps
// one UDP socket alive with a 25s STUN keepalive, so its srflx mapping and host
// key are stable for hours — and every PunchResp refreshes it, so the cache
// tracks the node's current candidates rather than trusting a stale one. The
// cache is only ever a hint: a stale srflx or host key degrades to the fresh
// PunchResp with no failure (see learnPeer).
const peerCacheTTL = 24 * time.Hour

// peerCacheEntry is one cached peer: the node's candidates and inner SSH host
// key (authorized_keys format), whether it supports resume, and when it was
// written (Unix nanoseconds). It never carries the one-time punch token: the
// token only authorizes one relay-mediated punch, so it is minted fresh on every
// dial and must never be persisted.
type peerCacheEntry struct {
	Candidates []link.Candidate `json:"candidates,omitempty"`
	HostKey    string           `json:"host_key,omitempty"`
	Resume     bool             `json:"resume,omitempty"`
	UpdatedAt  int64            `json:"updated_at"`
}

// peerCacheFile is the serialized shape: a map from cache key to entry, so
// several (relay, target) pairs coexist without clobbering each other.
type peerCacheFile struct {
	Entries map[string]peerCacheEntry `json:"entries"`
}

// peerCache is a best-effort store of a peer's direct-link candidates and host
// key, so a repeat `tunn dial` can spray its punch probes and wake on the node's
// direct PunchPing before the relay's PunchResp returns. Every operation is
// failure-tolerant: a missing, unreadable or corrupt blob degrades to an empty
// cache, and a failed write is ignored, so the cache can never break a dial.
type peerCache struct {
	store link.CacheStore
}

// peerCache returns the cache this runner should consult, or nil when caching
// is disabled or no CacheStore is configured.
func (r *runner) peerCache() *peerCache {
	if r.cfg.DisablePeerCache || r.cfg.Cache == nil {
		return nil
	}
	return &peerCache{store: r.cfg.Cache}
}

// peerCacheKey combines the relay and the target, so a hint learned for one pair
// never applies to another. A NUL separator keeps the fields unambiguous.
func peerCacheKey(relay, target string) string {
	return relay + "\x00" + target
}

// peerCacheKey is this run's cache key: the relay and the node as the user named
// it.
func (r *runner) peerCacheKey() string {
	return peerCacheKey(r.cfg.Relay, r.cfg.Target)
}

// get returns the valid (unexpired) entry for key. A clock that moved backwards
// (updated_at in the future) is treated as a miss rather than a never-expiring
// hit.
func (c *peerCache) get(key string, now time.Time) (peerCacheEntry, bool) {
	e, ok := c.load().Entries[key]
	if !ok {
		return peerCacheEntry{}, false
	}
	n := now.UnixNano()
	if e.UpdatedAt > n || n-e.UpdatedAt >= int64(peerCacheTTL) {
		return peerCacheEntry{}, false
	}
	return e, true
}

// put records e for key, preserving the cache's other entries. Any error is
// swallowed: the cache is an optimization, never a dependency.
func (c *peerCache) put(key string, e peerCacheEntry) {
	if c == nil || c.store == nil {
		return
	}
	e.UpdatedAt = time.Now().UnixNano()
	_ = c.store.Update(peerCacheNamespace, func(cur []byte) ([]byte, error) {
		f := decodePeerCacheFile(cur)
		f.Entries[key] = e
		return json.Marshal(f)
	})
}

func decodePeerCacheFile(b []byte) peerCacheFile {
	f := peerCacheFile{Entries: map[string]peerCacheEntry{}}
	if len(b) == 0 {
		return f
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return peerCacheFile{Entries: map[string]peerCacheEntry{}}
	}
	if f.Entries == nil {
		f.Entries = map[string]peerCacheEntry{}
	}
	return f
}

// load reads the cache blob, returning an empty cache when it is missing,
// unreadable or corrupt.
func (c *peerCache) load() peerCacheFile {
	if c == nil || c.store == nil {
		return peerCacheFile{Entries: map[string]peerCacheEntry{}}
	}
	b, err := c.store.Load(peerCacheNamespace)
	if err != nil {
		return peerCacheFile{Entries: map[string]peerCacheEntry{}}
	}
	return decodePeerCacheFile(b)
}

// usablePeerCacheEntry reports whether e is usable as a dial hint: it must name
// at least one candidate to dial — a host candidate (a LAN peer, reachable on
// the caller's own link regardless of its own srflx) or a srflx candidate (the
// WAN path) — and its host key must parse into a pinnable ed25519 key. A
// candidate-only or key-less entry is ignored rather than half-applied.
func usablePeerCacheEntry(e peerCacheEntry) bool {
	if !hasCandidateType(e.Candidates, "host") && !hasCandidateType(e.Candidates, "srflx") {
		return false
	}
	if _, err := link.ParseEd25519HostKey(e.HostKey); err != nil {
		return false
	}
	return true
}
