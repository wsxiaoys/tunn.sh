package dial

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/netiface"
)

// natCacheTTL is how long a cached NAT classification stays valid. It is short
// on purpose: the cache key already changes with the local interfaces (so a
// Wi-Fi ↔ 5G switch or a new VPN misses it), and the TTL only bounds staleness
// from a NAT that changes on the *same* link — rare, and the next probe simply
// overwrites the stale entry.
const natCacheTTL = 60 * time.Second

// NAT classification values the cache stores. They are coarser than the
// stun.NAT* vocabulary because they exist to choose the *next* probe's shape:
//
//   - "cone" / "primary_only": a repeat dial queries the primary STUN server
//     only. The primary still yields the new socket's fresh srflx port, while
//     the secondary — the one that stalled or timed out — is skipped entirely.
//     "cone" is a proven endpoint-independent mapping; "primary_only" is a
//     primary that answered while the secondary stayed silent (the common
//     China home-Wi-Fi case where stun.cloudflare.com drops UDP).
//   - "split": a repeat dial still queries both STUN servers (a split-tunnel
//     routing rule can change independently of interfaces) while retaining the
//     primary mapping and never degrading to symmetric.
//   - "blocked": a repeat dial skips IPv4 STUN completely — no packets and no
//     wait — because no mapping is obtainable.
//   - "symmetric": a repeat dial still queries both STUN servers, because a
//     symmetric caller's port-stride pair (p1, p2) is per-socket and must be
//     re-learned for the node to predict the caller's next NAT port.
//
// Hairpinning failure is tracked orthogonally via natCacheEntry.NoHairpin so
// recording a non-hairpinning NAT never clobbers the underlying NAT class
// (e.g. "split" keeps probing secondaries while skipping same-public-IPv4 WAN
// punches).
const (
	natCacheCone        = "cone"
	natCachePrimaryOnly = "primary_only"
	natCacheSplit       = "split"
	natCacheSymmetric   = "symmetric"
	natCacheBlocked     = "blocked"
)

// hairpinProbeTimeout bounds the non-blocking UDP hairpinning self-probe. A
// hairpinning router reflects the packet in a few milliseconds; silence past
// this window records NoHairpin on the network key's cache entry.
const hairpinProbeTimeout = 300 * time.Millisecond

// natCacheEntry is one cached classification: the class, whether the NAT failed
// the hairpinning self-probe, and when it was written (Unix nanoseconds), so a
// stale entry is ignored and overwritten on the next probe.
type natCacheEntry struct {
	Class     string `json:"class"`
	NoHairpin bool   `json:"no_hairpin,omitempty"`
	UpdatedAt int64  `json:"updated_at"`
}

// natCacheFile is the on-disk shape: a map from cache key to entry, so several
// networks (interface fingerprints) coexist without clobbering each other.
type natCacheFile struct {
	Entries map[string]natCacheEntry `json:"entries"`
}

// natCache is a best-effort store of NAT classifications that outlives one
// short-lived `tunn dial` (ProxyCommand) process, keyed by (interface
// fingerprint, primary, secondary). Every operation is failure-tolerant: a
// missing, unreadable or corrupt file degrades to an empty cache, and a failed
// write is ignored, so the cache can never break `tunn dial`.
type natCache struct {
	path string
}

// natCache returns the cache this runner should consult, or nil when caching is
// disabled. It is disabled when TUNN_NAT_CACHE is false (0/false/no/off), when
// the path cannot be resolved, or when the runner uses an injected socket (a
// test) without an explicit Config.NATCachePath — so the existing unit tests
// never touch the user's real cache, while production and explicitly-configured
// tests do. Without an override the file lands under Config.CacheDir (else
// env.CacheDir()), so every client artifact shares one cache directory.
func (r *runner) natCache() *natCache {
	if !env.Bool("TUNN_NAT_CACHE", true) {
		return nil
	}
	path := r.cfg.NATCachePath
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
		path = filepath.Join(dir, "nat.json")
	}
	return &natCache{path: path}
}

// get returns the valid (unexpired, known-class) entry for key. A clock that
// moved backwards (updated_at in the future) is treated as a miss rather than a
// never-expiring hit.
func (c *natCache) get(key string, now time.Time) (natCacheEntry, bool) {
	e, ok := c.load().Entries[key]
	if !ok || !validNatCacheClass(e.Class) {
		return natCacheEntry{}, false
	}
	n := now.UnixNano()
	if e.UpdatedAt > n || n-e.UpdatedAt >= int64(natCacheTTL) {
		return natCacheEntry{}, false
	}
	return e, true
}

// put records class for key, preserving the file's other entries. It writes a
// temp file in the same directory and renames it over the target (atomic on
// every supported platform) with 0600 perms. Any error is swallowed: the cache
// is an optimization, never a dependency.
func (c *natCache) put(key, class string) {
	c.putEntry(key, natCacheEntry{Class: class})
}

// putEntry records e for key with a fresh UpdatedAt timestamp, preserving the
// file's other entries.
func (c *natCache) putEntry(key string, e natCacheEntry) {
	withCacheLock(c.path, func() {
		f := c.load()
		if f.Entries == nil {
			f.Entries = map[string]natCacheEntry{}
		}
		e.UpdatedAt = time.Now().UnixNano()
		f.Entries[key] = e
		c.writeLocked(f)
	})
}

// markNoHairpin sets NoHairpin=true on key's existing unexpired valid cache
// entry without overwriting its NAT Class. If no unexpired valid entry exists
// for key, it is a no-op (never resurrecting an expired entry).
func (c *natCache) markNoHairpin(key string) {
	withCacheLock(c.path, func() {
		f := c.load()
		e, ok := f.Entries[key]
		n := time.Now().UnixNano()
		if !ok || !validNatCacheClass(e.Class) || e.UpdatedAt > n || n-e.UpdatedAt >= int64(natCacheTTL) {
			return
		}
		e.NoHairpin = true
		e.UpdatedAt = n
		f.Entries[key] = e
		c.writeLocked(f)
	})
}

func (c *natCache) writeLocked(f natCacheFile) {
	b, err := json.Marshal(f)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.path), "nat-*.tmp")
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
}

// load reads the cache file, returning an empty cache when it is missing,
// unreadable or corrupt.
func (c *natCache) load() natCacheFile {
	b, err := os.ReadFile(c.path)
	if err != nil {
		return natCacheFile{}
	}
	var f natCacheFile
	if err := json.Unmarshal(b, &f); err != nil {
		return natCacheFile{}
	}
	if f.Entries == nil {
		f.Entries = map[string]natCacheEntry{}
	}
	return f
}

// validNatCacheClass reports whether s is a class the cache may serve.
func validNatCacheClass(s string) bool {
	switch s {
	case natCacheCone, natCachePrimaryOnly, natCacheSplit, natCacheSymmetric, natCacheBlocked:
		return true
	}
	return false
}

// ifaceFingerprint is a canonical, order-independent digest of the host's
// local unicast addresses: the sorted "ip/prefix" set (see netiface.ListMonitor,
// which retains CGNAT 100.64.0.0/10 cellular/VPN interfaces). Switching Wi-Fi ↔
// 5G or bringing up a VPN changes it, so the NAT cache key changes with it and
// a repeat dial probes fresh rather than trusting a classification learned on
// another link.
func ifaceFingerprint() string {
	addrs := netiface.ListMonitor()
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		parts = append(parts, a.IP.String()+"/"+a.Prefix.String())
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// natCacheKey combines the interface fingerprint with the two STUN endpoints,
// so a classification learned for one network + server pair never applies to
// another. A NUL separator keeps the fields unambiguous.
func natCacheKey(fp, primary, secondary string) string {
	return fp + "\x00" + primary + "\x00" + secondary
}

// probeAndCacheHairpin runs a bounded, best-effort hairpinning self-probe from
// the main UDP transport against our own IPv4 srflx and marks NoHairpin on
// key's cache entry when no reply arrives. A canceled context or socket error
// is simply a miss and never blocks or breaks `tunn dial`.
func (r *runner) probeAndCacheHairpin(ctx context.Context, cache *natCache, key string, srflx *proto.Candidate) {
	if cache == nil || srflx == nil || srflx.Host == "" || srflx.Port <= 0 || isIPv6Candidate(*srflx) {
		return
	}
	ip := net.ParseIP(srflx.Host)
	if ip == nil || ip.To4() == nil {
		return
	}
	tr := r.quicTransport()
	if tr == nil {
		return
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	tok := hex.EncodeToString(b[:])

	ch := r.watchPunch(tok)
	defer r.unwatchPunch(tok)

	// Send the Ping from the MAIN socket to its own srflx. If the NAT hairpins,
	// readNonQUIC sees our own watched Ping and signals ch.
	if _, err := tr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPing, tok), &net.UDPAddr{IP: ip, Port: srflx.Port}); err != nil {
		return
	}
	timer := time.NewTimer(hairpinProbeTimeout)
	defer timer.Stop()
	select {
	case <-ch:
		// Our own Ping looped back: the NAT hairpins. Do NOT cache.
	case <-timer.C:
		// Silence: the NAT does not hairpin; skip same-public-IP WAN punches.
		cache.markNoHairpin(key)
	case <-ctx.Done():
	}
}

// filterHairpinCandidates drops IPv4 srflx candidates that share the caller's
// own public IPv4 address when the NAT is known not to hairpin. Same-public-IP
// WAN punches cannot loop back through a non-hairpinning NAT, so skipping them
// avoids burning wanWindow on futile probes when AP isolation blocks the LAN.
func filterHairpinCandidates(cands []proto.Candidate, srflx *proto.Candidate, noHairpin bool) []proto.Candidate {
	if !noHairpin || srflx == nil || srflx.Host == "" {
		return cands
	}
	out := make([]proto.Candidate, 0, len(cands))
	for _, c := range cands {
		if c.Type == "srflx" && !isIPv6Candidate(c) && c.Host == srflx.Host {
			continue
		}
		out = append(out, c)
	}
	return out
}
