package dial

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

const natCacheNamespace = "nat"

// natCacheTTL is how long a cached NAT classification stays valid. It is short
// on purpose: the cache key already changes with the local interfaces (so a
// Wi-Fi ↔ 5G switch or a new VPN misses it), and the TTL only bounds staleness
// from a NAT that changes on the *same* link — rare, and the next probe simply
// overwrites the stale entry.
const (
	natCacheTTL            = 60 * time.Second
	natCacheStunTimeoutTTL = 30 * time.Second
	natCacheV6FailTTL      = 30 * time.Second
)

// NAT classification values the cache stores. They are coarser than the
// stun.NAT* vocabulary because they exist to choose the *next* probe's shape:
//
//   - "cone" / "primary_only": a repeat dial queries the primary STUN server
//     only.
//   - "split": a repeat dial still queries both STUN servers while retaining
//     the primary mapping and never degrading to symmetric.
//   - "blocked": a repeat dial skips IPv4 STUN completely and returns NATUDPBlocked.
//   - "stun_timeout": a repeat dial skips IPv4 STUN for a short bounded TTL
//     (natCacheStunTimeoutTTL, invalidated on interface fingerprint change) and
//     returns NATStunTimeout so AllowBlindWAN stays enabled.
//   - "symmetric": a repeat dial still queries both STUN servers.
//
// Hairpinning failure and IPv6 STUN blackhole are tracked orthogonally via
// natCacheEntry.NoHairpin and natCacheEntry.V6FailedAt.
const (
	natCacheCone        = "cone"
	natCachePrimaryOnly = "primary_only"
	natCacheSplit       = "split"
	natCacheSymmetric   = "symmetric"
	natCacheBlocked     = "blocked"
	natCacheStunTimeout = "stun_timeout"
)

// hairpinProbeTimeout bounds the non-blocking UDP hairpinning self-probe.
const hairpinProbeTimeout = 300 * time.Millisecond

// natCacheEntry is one cached classification: the class, whether the NAT failed
// the hairpinning self-probe, when IPv6 STUN last failed (Unix nanoseconds, 0
// when healthy or unprobed), and when the entry was written (Unix nanoseconds).
type natCacheEntry struct {
	Class      string `json:"class"`
	NoHairpin  bool   `json:"no_hairpin,omitempty"`
	V6FailedAt int64  `json:"v6_failed_at,omitempty"`
	UpdatedAt  int64  `json:"updated_at"`
}

func natCacheEntryTTL(class string) time.Duration {
	if class == natCacheStunTimeout {
		return natCacheStunTimeoutTTL
	}
	return natCacheTTL
}

// v6Failed reports whether IPv6 STUN failed recently (within natCacheV6FailTTL)
// on this network. A clock that moved backwards is treated as not failed.
func (e natCacheEntry) v6Failed(now time.Time) bool {
	if e.V6FailedAt == 0 {
		return false
	}
	n := now.UnixNano()
	return e.V6FailedAt <= n && n-e.V6FailedAt < int64(natCacheV6FailTTL)
}

// natCacheFile is the serialized shape: a map from cache key to entry, so
// several networks (interface fingerprints) coexist without clobbering each
// other.
type natCacheFile struct {
	Entries map[string]natCacheEntry `json:"entries"`
}

// natCache is a best-effort store of NAT classifications keyed by (interface
// fingerprint, primary, secondary).
type natCache struct {
	store link.CacheStore
}

// natCache returns the cache this runner should consult, or nil when caching is
// disabled or no CacheStore is configured.
func (r *runner) natCache() *natCache {
	if r.cfg.DisableNATCache || r.cfg.Cache == nil {
		return nil
	}
	return &natCache{store: r.cfg.Cache}
}

// natFingerprint returns the interface fingerprint for NAT cache keying, using
// Config.NetMonitor when configured and falling back to netiface.ListMonitor().
func (r *runner) natFingerprint() string {
	if r != nil && r.cfg.NetMonitor != nil {
		return r.cfg.NetMonitor.Fingerprint()
	}
	return ifaceFingerprint()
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
	if e.UpdatedAt > n || n-e.UpdatedAt >= int64(natCacheEntryTTL(e.Class)) {
		return natCacheEntry{}, false
	}
	return e, true
}

// put records class for key, preserving other entries.
func (c *natCache) put(key, class string) {
	c.putEntry(key, natCacheEntry{Class: class})
}

// putEntry records e for key with a fresh UpdatedAt timestamp, preserving other
// entries.
func (c *natCache) putEntry(key string, e natCacheEntry) {
	if c == nil || c.store == nil {
		return
	}
	_ = c.store.Update(natCacheNamespace, func(cur []byte) ([]byte, error) {
		f := decodeNatCacheFile(cur)
		e.UpdatedAt = time.Now().UnixNano()
		f.Entries[key] = e
		return json.Marshal(f)
	})
}

// markNoHairpin sets NoHairpin=true on key's existing unexpired valid cache
// entry without overwriting its NAT Class. If no unexpired valid entry exists
// for key, it is a no-op (never resurrecting an expired entry).
func (c *natCache) markNoHairpin(key string) {
	if c == nil || c.store == nil {
		return
	}
	_ = c.store.Update(natCacheNamespace, func(cur []byte) ([]byte, error) {
		f := decodeNatCacheFile(cur)
		e, ok := f.Entries[key]
		n := time.Now().UnixNano()
		if !ok || !validNatCacheClass(e.Class) || e.UpdatedAt > n || n-e.UpdatedAt >= int64(natCacheEntryTTL(e.Class)) {
			return nil, nil
		}
		e.NoHairpin = true
		e.UpdatedAt = n
		f.Entries[key] = e
		return json.Marshal(f)
	})
}

// markV6Failed records V6FailedAt on key's existing unexpired valid cache entry
// without overwriting its NAT Class or extending UpdatedAt.
func (c *natCache) markV6Failed(key string) {
	if c == nil || c.store == nil {
		return
	}
	_ = c.store.Update(natCacheNamespace, func(cur []byte) ([]byte, error) {
		f := decodeNatCacheFile(cur)
		e, ok := f.Entries[key]
		n := time.Now().UnixNano()
		if !ok || !validNatCacheClass(e.Class) || e.UpdatedAt > n || n-e.UpdatedAt >= int64(natCacheEntryTTL(e.Class)) {
			return nil, nil
		}
		e.V6FailedAt = n
		f.Entries[key] = e
		return json.Marshal(f)
	})
}

func decodeNatCacheFile(b []byte) natCacheFile {
	f := natCacheFile{Entries: map[string]natCacheEntry{}}
	if len(b) == 0 {
		return f
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return natCacheFile{Entries: map[string]natCacheEntry{}}
	}
	if f.Entries == nil {
		f.Entries = map[string]natCacheEntry{}
	}
	return f
}

// load reads the cache blob, returning an empty cache when it is missing,
// unreadable or corrupt.
func (c *natCache) load() natCacheFile {
	if c == nil || c.store == nil {
		return natCacheFile{Entries: map[string]natCacheEntry{}}
	}
	b, err := c.store.Load(natCacheNamespace)
	if err != nil {
		return natCacheFile{Entries: map[string]natCacheEntry{}}
	}
	return decodeNatCacheFile(b)
}

// validNatCacheClass reports whether s is a class the cache may serve.
func validNatCacheClass(s string) bool {
	switch s {
	case natCacheCone, natCachePrimaryOnly, natCacheSplit, natCacheSymmetric, natCacheBlocked, natCacheStunTimeout:
		return true
	}
	return false
}

// ifaceFingerprint is a canonical, order-independent digest of the host's
// local unicast addresses (see netiface.ListMonitor, which retains CGNAT
// 100.64.0.0/10 cellular/VPN interfaces). Noisy internal/peer-to-peer
// interfaces (awdl*, llw*, anpi*, ap*, ipsec*, bridge*, lo*) are excluded, and
// IPv6 addresses are fingerprinted by their masked network prefix (deduplicated
// per interface) so SLAAC temporary privacy address rotations do not cause
// churn.
func ifaceFingerprint() string {
	return ifaceFingerprintFor(netiface.ListMonitor())
}

func ifaceFingerprintFor(addrs []netiface.Addr) string {
	parts := make([]string, 0, len(addrs))
	var seenV6 map[string]struct{}
	for _, a := range addrs {
		if netiface.IsNoisyRoamIface(a.Iface) {
			continue
		}
		ip := a.IP.Unmap()
		if ip.Is6() {
			var pfxStr string
			if a.Prefix.IsValid() {
				pfxStr = a.Prefix.Masked().String()
			} else {
				pfxStr = ip.String() + "/0"
			}
			entry := pfxStr
			if a.Iface != "" {
				entry = a.Iface + ":" + pfxStr
			}
			if seenV6 == nil {
				seenV6 = make(map[string]struct{})
			}
			if _, dup := seenV6[entry]; dup {
				continue
			}
			seenV6[entry] = struct{}{}
			parts = append(parts, entry)
			continue
		}
		entry := ip.String() + "/" + a.Prefix.String()
		if a.Iface != "" {
			entry = a.Iface + ":" + entry
		}
		parts = append(parts, entry)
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

// natCacheKeyForLegs derives the NAT cache key from the interface fingerprint
// and the resolved raw STUN legs (before DNS resolution), normalizing primary
// and secondary strings identically for both dial and ping.
func natCacheKeyForLegs(fp, primary string, secondaries []string) string {
	normPrimary := strings.ToLower(strings.TrimSpace(primary))
	normSecParts := make([]string, 0, len(secondaries))
	for _, s := range secondaries {
		if t := strings.ToLower(strings.TrimSpace(s)); t != "" {
			normSecParts = append(normSecParts, t)
		}
	}
	return natCacheKey(fp, normPrimary, strings.Join(normSecParts, ","))
}

// canCacheNATClass reports whether v4 carries a NAT classification safe to
// record in the NAT cache. A cone without a valid primary mapping was inferred
// from secondary legs, not the primary, so caching "cone => probe the primary
// only" would lock every later dial onto a silent primary and lose the srflx.
func canCacheNATClass(v4 stun.NATResult) bool {
	return v4.Class != "" && (v4.Mapped.IsValid() || v4.Class != stun.NATCone)
}

// cacheClass records the classification of a fresh dual-STUN probe under key.
// It never overwrites a "cone" entry with the weaker "primary_only" one while
// the primary is still answering: a primary-only hit re-probes with the same
// single-server shape and comes back NATUnknown, which must not erase the fact
// that the mapping was proven endpoint-independent. It also preserves NoHairpin
// when refreshing a valid entry for the same key.
func cacheClass(cache *natCache, key, class string, hit bool, cached natCacheEntry) {
	var v6FailedAt int64
	if hit && cached.v6Failed(time.Now()) {
		v6FailedAt = cached.V6FailedAt
	}
	cacheClassWithV6(cache, key, class, hit, cached, v6FailedAt)
}

func cacheClassWithV6(cache *natCache, key, class string, hit bool, cached natCacheEntry, v6FailedAt int64) {
	noHairpin := hit && cached.NoHairpin
	switch class {
	case stun.NATCone:
		cache.putEntry(key, natCacheEntry{Class: natCacheCone, NoHairpin: noHairpin, V6FailedAt: v6FailedAt})
	case stun.NATSplitExit:
		cache.putEntry(key, natCacheEntry{Class: natCacheSplit, NoHairpin: noHairpin, V6FailedAt: v6FailedAt})
	case stun.NATSymmetric:
		cache.putEntry(key, natCacheEntry{Class: natCacheSymmetric, NoHairpin: noHairpin, V6FailedAt: v6FailedAt})
	case stun.NATUDPBlocked:
		cache.putEntry(key, natCacheEntry{Class: natCacheBlocked, NoHairpin: noHairpin, V6FailedAt: v6FailedAt})
	case stun.NATStunTimeout:
		// Preserve an existing positive classification (e.g. cone) across a
		// single transient timeout while updating V6FailedAt if IPv6 failed.
		// Otherwise cache natCacheStunTimeout with a short bounded TTL
		// (natCacheStunTimeoutTTL) so UDP/3478-blocked networks do not stall
		// every dial while keeping AllowBlindWAN enabled.
		if hit && cached.Class != natCacheStunTimeout && cached.Class != natCacheBlocked {
			if v6FailedAt != 0 && v6FailedAt != cached.V6FailedAt {
				cache.markV6Failed(key)
			}
			return
		}
		cache.putEntry(key, natCacheEntry{Class: natCacheStunTimeout, NoHairpin: noHairpin, V6FailedAt: v6FailedAt})
	case stun.NATUnknown:
		if hit && cached.Class == natCacheCone {
			cache.putEntry(key, natCacheEntry{Class: natCacheCone, NoHairpin: noHairpin, V6FailedAt: v6FailedAt})
			return
		}
		cache.putEntry(key, natCacheEntry{Class: natCachePrimaryOnly, NoHairpin: noHairpin, V6FailedAt: v6FailedAt})
	}
}

// probeAndCacheHairpin runs a bounded, best-effort hairpinning self-probe from
// tr against our own IPv4 srflx and marks NoHairpin on key's cache entry when
// no reply arrives.
func (r *runner) probeAndCacheHairpin(ctx context.Context, tr *quic.Transport, cache *natCache, key string, srflx *link.Candidate) {
	if cache == nil || tr == nil || srflx == nil || srflx.Host == "" || srflx.Port <= 0 || isIPv6Candidate(*srflx) {
		return
	}
	ip := net.ParseIP(srflx.Host)
	if ip == nil || ip.To4() == nil {
		return
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	tok := hex.EncodeToString(b[:])

	ch := r.watchPunch(tok)
	defer r.unwatchPunch(tok)

	if _, err := tr.WriteTo(link.EncodePunchProbe(link.PunchKindPing, tok), &net.UDPAddr{IP: ip, Port: srflx.Port}); err != nil {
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
// own public IPv4 address when the NAT is known not to hairpin.
func filterHairpinCandidates(cands []link.Candidate, srflx *link.Candidate, noHairpin bool) []link.Candidate {
	if !noHairpin || srflx == nil || srflx.Host == "" {
		return cands
	}
	out := make([]link.Candidate, 0, len(cands))
	for _, c := range cands {
		if c.Type == "srflx" && !isIPv6Candidate(c) && c.Host == srflx.Host {
			continue
		}
		out = append(out, c)
	}
	return out
}
