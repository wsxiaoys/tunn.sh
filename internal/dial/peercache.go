package dial

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/proto"
)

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
	Candidates []proto.Candidate `json:"candidates,omitempty"`
	HostKey    string            `json:"host_key,omitempty"`
	Resume     bool              `json:"resume,omitempty"`
	UpdatedAt  int64             `json:"updated_at"`
}

// peerCacheFile is the on-disk shape: a map from cache key to entry, so several
// (relay, target) pairs coexist without clobbering each other.
type peerCacheFile struct {
	Entries map[string]peerCacheEntry `json:"entries"`
}

// peerCache is a best-effort store of a peer's direct-link candidates and host
// key, so a repeat `tunn dial` can spray its punch probes and wake on the node's
// direct PunchPing before the relay's PunchResp returns. Every operation is
// failure-tolerant: a missing, unreadable or corrupt file degrades to an empty
// cache, and a failed write is ignored, so the cache can never break a dial.
type peerCache struct {
	path string
}

// peerCache returns the cache this runner should consult, or nil when caching is
// disabled. It is disabled when TUNN_PEER_CACHE is false (0/false/no/off), when
// the path cannot be resolved, or when the runner uses an injected socket (a
// test) without an explicit Config.PeerCachePath — so the existing unit tests
// never touch the user's real cache, while production and explicitly-configured
// tests do. Without an override the file lands under Config.CacheDir (else
// env.CacheDir()), so every client artifact shares one cache directory.
func (r *runner) peerCache() *peerCache {
	if !env.Bool("TUNN_PEER_CACHE", true) {
		return nil
	}
	path := r.cfg.PeerCachePath
	if path == "" {
		if r.cfg.newSocket != nil {
			return nil
		}
		if _, ok := r.packetConn().(*net.UDPConn); !ok {
			return nil
		}
		dir := r.cfg.CacheDir
		if dir == "" {
			dir = env.CacheDir()
		}
		path = filepath.Join(dir, "peers.json")
	}
	return &peerCache{path: path}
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

// put records e for key, preserving the file's other entries. It writes a temp
// file in the same directory and renames it over the target (atomic on every
// supported platform) with 0600 perms. Any error is swallowed: the cache is an
// optimization, never a dependency.
func (c *peerCache) put(key string, e peerCacheEntry) {
	e.UpdatedAt = time.Now().UnixNano()
	withCacheLock(c.path, func() {
		f := c.load()
		if f.Entries == nil {
			f.Entries = map[string]peerCacheEntry{}
		}
		f.Entries[key] = e
		b, err := json.Marshal(f)
		if err != nil {
			return
		}
		tmp, err := os.CreateTemp(filepath.Dir(c.path), "peers-*.tmp")
		if err != nil {
			return
		}
		name := tmp.Name()
		if _, err := tmp.Write(b); err != nil {
			_ = tmp.Close()
			_ = os.Remove(name)
			return
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(name)
			return
		}
		_ = os.Chmod(name, 0o600)
		if err := os.Rename(name, c.path); err != nil {
			_ = os.Remove(name)
		}
	})
}

// load reads the cache file, returning an empty cache when it is missing,
// unreadable or corrupt.
func (c *peerCache) load() peerCacheFile {
	b, err := os.ReadFile(c.path)
	if err != nil {
		return peerCacheFile{}
	}
	var f peerCacheFile
	if err := json.Unmarshal(b, &f); err != nil {
		return peerCacheFile{}
	}
	if f.Entries == nil {
		f.Entries = map[string]peerCacheEntry{}
	}
	return f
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
	if _, err := parseHostKey(e.HostKey); err != nil {
		return false
	}
	return true
}
