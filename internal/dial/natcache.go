package dial

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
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
//   - "symmetric" / "blocked": a repeat dial skips STUN completely — no packets
//     and no wait — because neither a mapping nor a cone is obtainable.
//   - "hairpin": the NAT does not hairpin UDP sent to our own srflx (e.g.
//     public Wi-Fi with AP isolation). A repeat dial still queries the primary
//     STUN server only (like "cone") to obtain a fresh srflx for off-LAN peers,
//     while skipping futile WAN punches to peers sharing our own public IPv4.
const (
	natCacheCone        = "cone"
	natCachePrimaryOnly = "primary_only"
	natCacheSymmetric   = "symmetric"
	natCacheBlocked     = "blocked"
	natCacheHairpin     = "hairpin"
)

// hairpinProbeTimeout bounds the non-blocking UDP hairpinning self-probe. A
// hairpinning router reflects the packet in a few milliseconds; silence past
// this window records natCacheHairpin for the network key.
const hairpinProbeTimeout = 300 * time.Millisecond

// natCacheEntry is one cached classification: the class and when it was written
// (Unix nanoseconds), so a stale entry is ignored and overwritten on the next
// probe.
type natCacheEntry struct {
	Class     string `json:"class"`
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
	f := c.load()
	if f.Entries == nil {
		f.Entries = map[string]natCacheEntry{}
	}
	f.Entries[key] = natCacheEntry{Class: class, UpdatedAt: time.Now().UnixNano()}
	b, err := json.Marshal(f)
	if err != nil || os.MkdirAll(filepath.Dir(c.path), 0o700) != nil {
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
	case natCacheCone, natCachePrimaryOnly, natCacheSymmetric, natCacheBlocked, natCacheHairpin:
		return true
	}
	return false
}

// ifaceFingerprint is a canonical, order-independent digest of the host's
// usable local addresses: the sorted "ip/prefix" set (see netiface.List, which
// already reports exactly the addresses a peer could dial). Switching Wi-Fi ↔
// 5G or bringing up a VPN changes it, so the NAT cache key changes with it and
// a repeat dial probes fresh rather than trusting a classification learned on
// another link.
func ifaceFingerprint() string {
	addrs := netiface.List()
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

// newHairpinSocket opens a temporary UDP socket for the NAT hairpinning probe.
// Package var so unit tests can inject a hermetic PacketConn or simulate a
// platform without a temp UDP socket.
var newHairpinSocket = func() (net.PacketConn, error) {
	return net.ListenPacket("udp4", ":0")
}

// probeHairpin sends a small punch-probe Ping carrying tok from tmp to our own
// STUN-mapped srflx endpoint and waits up to timeout for the matching Pong
// reply (echoed by readNonQUIC when the NAT hairpins the Ping back to our main
// socket). Returns (true, true) when a reply arrives, (false, true) on a clean
// timeout (NAT does not hairpin), and (false, false) on cancellation or socket
// error so a transient failure never poisons the cache.
func probeHairpin(ctx context.Context, tmp net.PacketConn, srflx *net.UDPAddr, tok string, timeout time.Duration) (hairpins, ok bool) {
	if tmp == nil || srflx == nil || tok == "" {
		return false, false
	}
	if _, err := tmp.WriteTo(proto.EncodePunchProbe(proto.PunchKindPing, tok), srflx); err != nil {
		return false, false
	}
	deadline := time.Now().Add(timeout)
	if d, has := ctx.Deadline(); has && d.Before(deadline) {
		deadline = d
	}
	if err := tmp.SetReadDeadline(deadline); err != nil {
		return false, false
	}
	stop := context.AfterFunc(ctx, func() { _ = tmp.SetReadDeadline(time.Now()) })
	defer stop()

	buf := make([]byte, 256)
	for {
		n, _, err := tmp.ReadFrom(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				if ctx.Err() != nil {
					return false, false
				}
				return false, true
			}
			return false, false
		}
		b := buf[:n]
		if proto.IsPunchProbe(b) && proto.PunchKind(b) == proto.PunchKindPong && proto.PunchToken(b) == tok {
			return true, true
		}
	}
}

// probeAndCacheHairpin runs a bounded, best-effort hairpinning self-probe
// against our own IPv4 srflx and records natCacheHairpin under key when no
// reply arrives. A platform without a temp UDP socket, a canceled context, or
// any socket error is simply a miss and never blocks or breaks `tunn dial`.
func (r *runner) probeAndCacheHairpin(ctx context.Context, cache *natCache, key string, srflx *proto.Candidate) {
	if cache == nil || srflx == nil || srflx.Host == "" || srflx.Port <= 0 || isIPv6Candidate(*srflx) {
		return
	}
	ip := net.ParseIP(srflx.Host)
	if ip == nil || ip.To4() == nil {
		return
	}
	tmp, err := newHairpinSocket()
	if err != nil {
		return
	}
	defer tmp.Close()

	var b [16]byte
	_, _ = rand.Read(b[:])
	tok := hex.EncodeToString(b[:])

	r.watchPunch(tok)
	defer r.unwatchPunch(tok)

	if hairpins, ok := probeHairpin(ctx, tmp, &net.UDPAddr{IP: ip, Port: srflx.Port}, tok, hairpinProbeTimeout); ok && !hairpins {
		cache.put(key, natCacheHairpin)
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
