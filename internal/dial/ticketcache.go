package dial

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"time"

	"tunn.sh/internal/env"
)

// ticketCache is a tls.ClientSessionCache keyed by a node's stable ed25519
// host-key fingerprint instead of the crypto/tls session key (which the stdlib
// derives from the TLS ServerName). On tunn-direct/3 the ServerName carries a
// fresh one-time punch token (see proto.EncodeDirectSNI), so the stdlib's own
// cache key never repeats across dials and a stock LRU cache would never
// resume. Binding the cache to the host key makes 0-RTT resume on every repeat
// dial to the same node while keeping the rotating token in the SNI.
//
// Serialization uses only the standard library: ClientSessionState.ResumptionState
// yields the ticket and its SessionState, whose Bytes() round-trips through
// tls.ParseSessionState + tls.NewResumptionState. That also preserves the QUIC
// transport parameters quic-go stows in SessionState.Extra.
//
// Every operation is best-effort: a missing, unreadable or corrupt file
// degrades to a miss, and a failed write is ignored, so the cache can only ever
// cost a 1-RTT handshake — never a failed dial.
type ticketCache struct {
	path string
	key  string
}

// ticketEntry is one cached TLS session ticket in its serialized form.
type ticketEntry struct {
	Ticket []byte `json:"ticket"`
	State  []byte `json:"state"`
}

// ticketFile is the on-disk shape: a map from host-key fingerprint to entry, so
// tickets for several nodes coexist without clobbering each other.
type ticketFile struct {
	Entries map[string]ticketEntry `json:"entries"`
}

// ticketCacheFor returns the session-ticket cache this runner should use when
// dialing the node whose ed25519 host key is hostPub, or nil when 0-RTT is
// disabled. It is disabled when TUNN_0RTT is false (0/false/no/off), and when
// the runner uses an injected socket (a test) or a non-*net.UDPConn socket
// without an explicit Config.TicketCachePath — so existing unit tests never
// read or pollute the user's real cache, while production and explicitly
// configured tests do. Without an override the file lands under Config.CacheDir
// (else env.CacheDir()), so every client artifact shares one cache directory.
//
// file is "ticket.json": the same name in both the runner and the pinger
// accessors, so a machine's two entry points share one ticket store.
func (r *runner) ticketCacheFor(hostPub ed25519.PublicKey) *ticketCache {
	return newTicketCache(hostPub,
		!env.Bool("TUNN_0RTT", true), r.cfg.TicketCachePath, r.cfg.newSocket, r.packetConn(), r.cfg.CacheDir)
}

// ticketCacheFor is the prober's twin of runner.ticketCacheFor: `tunn ping`
// must reuse the tickets `tunn dial` minted, and vice versa.
func (p *Prober) ticketCacheFor(hostPub ed25519.PublicKey) *ticketCache {
	return newTicketCache(hostPub,
		!env.Bool("TUNN_0RTT", true), p.cfg.TicketCachePath, p.cfg.NewSocket, p.udp.packetConn(), p.cfg.CacheDir)
}

// newTicketCache builds the host-key-bound cache from the shared path-resolution
// rules (see ticketCacheFor). It returns nil when caching is off or the path
// cannot be resolved.
func newTicketCache(hostPub ed25519.PublicKey, disabled bool, override string, injected func() (net.PacketConn, error), pc net.PacketConn, cacheDir string) *ticketCache {
	if hostPub == nil || disabled {
		return nil
	}
	path := override
	if path == "" {
		if injected != nil {
			return nil
		}
		if _, ok := pc.(*net.UDPConn); !ok {
			return nil
		}
		dir := cacheDir
		if dir == "" {
			dir = env.CacheDir()
		}
		path = filepath.Join(dir, "ticket.json")
	}
	return &ticketCache{path: path, key: ticketCacheKey(hostPub)}
}

// ticketCacheKey is the cache's identity for one node: the SHA-256 of its
// ed25519 host-key bytes, hex-encoded. Stable across dials (the host key does
// not rotate the way the punch-token SNI does) and unlinkable to anything else.
func ticketCacheKey(hostPub ed25519.PublicKey) string {
	sum := sha256.Sum256(hostPub)
	return hex.EncodeToString(sum[:])
}

// hasTicket reports whether the cache currently holds a session ticket for this
// node, without parsing the TLS resumption state. It is the warm-start gate: a
// caller with a cached ticket may dial ticket-only (no punch) and resume in
// 0-RTT, while a caller without one must cold-start. A stale ticket (the node
// rotated its key) still reports true and fails at the node, which is the
// expected fast-miss path.
func (c *ticketCache) hasTicket() bool {
	if c == nil {
		return false
	}
	e, ok := c.load().Entries[c.key]
	if !ok {
		return false
	}
	return len(e.Ticket) > 0 && len(e.State) > 0
}

// Get implements tls.ClientSessionCache. It ignores sessionKey — the stdlib
// derives it from the ServerName, which carries a fresh punch token every dial —
// and returns this cache's single host-key-bound entry instead. The interface
// is deliberately violated in that one respect: the cache is bound to one node
// at construction, so there is exactly one key it can serve.
func (c *ticketCache) Get(string) (*tls.ClientSessionState, bool) {
	e, ok := c.load().Entries[c.key]
	if !ok {
		return nil, false
	}
	state, err := tls.ParseSessionState(e.State)
	if err != nil {
		return nil, false
	}
	cs, err := tls.NewResumptionState(e.Ticket, state)
	if err != nil {
		return nil, false
	}
	return cs, true
}

// Put implements tls.ClientSessionCache. A non-nil cs is serialized over this
// key; a nil cs is intentionally ignored. Go's crypto/tls calls Put(key, nil)
// optimistically before sending a TLS 1.3 ClientHello (single-use ticket
// eviction), which in tunn.sh would let an unreachable racing candidate (such
// as a remote node's private LAN IP) or a fast-closing 0-RTT ping wipe the
// on-disk ticket and force every other run back to 1-RTT. If a node restarts
// and rotates its ticket key, 0-RTT is rejected, earlyLink falls back to 1-RTT,
// and the server's fresh NewSessionTicket immediately overwrites the stale
// entry via Put(key, newCS). The sessionKey argument is ignored, like Get.
func (c *ticketCache) Put(_ string, cs *tls.ClientSessionState) {
	if cs == nil {
		return
	}
	e, ok := encodeTicket(cs)
	if !ok {
		return
	}
	f := c.load()
	f.Entries[c.key] = e
	c.save(f)
}

// encodeTicket serializes a session state into its on-disk form.
func encodeTicket(cs *tls.ClientSessionState) (ticketEntry, bool) {
	if cs == nil {
		return ticketEntry{}, false
	}
	ticket, state, err := cs.ResumptionState()
	if err != nil || state == nil {
		return ticketEntry{}, false
	}
	raw, err := state.Bytes()
	if err != nil {
		return ticketEntry{}, false
	}
	return ticketEntry{Ticket: ticket, State: raw}, true
}

// load reads the cache file, returning an empty cache when it is missing,
// unreadable or corrupt.
func (c *ticketCache) load() ticketFile {
	f := ticketFile{Entries: map[string]ticketEntry{}}
	b, err := os.ReadFile(c.path)
	if err != nil {
		return f
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return ticketFile{Entries: map[string]ticketEntry{}}
	}
	if f.Entries == nil {
		f.Entries = map[string]ticketEntry{}
	}
	return f
}

// save writes f, preserving the entries other nodes cached: it merges the
// current on-disk file with f's entry for this key so two caches that share one
// file never clobber each other's node. It writes a temp file in the same
// directory and renames it over the target (atomic on every supported platform)
// with 0600 perms. Any error is swallowed: the cache is an optimization, never
// a dependency.
func (c *ticketCache) save(f ticketFile) {
	withCacheLock(c.path, func() {
		merged := c.load()
		if merged.Entries == nil {
			merged.Entries = map[string]ticketEntry{}
		}
		if e, ok := f.Entries[c.key]; ok {
			merged.Entries[c.key] = e
		} else {
			delete(merged.Entries, c.key)
		}
		b, err := json.Marshal(merged)
		if err != nil {
			return
		}
		tmp, err := os.CreateTemp(filepath.Dir(c.path), "ticket-*.tmp")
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
		// On Windows, os.Open opens without FILE_SHARE_DELETE, so a concurrent
		// reader (e.g. waitTicket polling) can briefly cause MoveFileEx to fail
		// with sharing/access errors. Retry briefly before giving up.
		const renameAttempts = 10
		var renamed bool
		for attempt := range renameAttempts {
			if attempt > 0 {
				time.Sleep(5 * time.Millisecond)
			}
			if err := os.Rename(name, c.path); err == nil {
				renamed = true
				break
			}
		}
		if !renamed {
			_ = os.Remove(name)
		}
	})
}
