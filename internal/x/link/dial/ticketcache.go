package dial

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"

	"tunn.sh/internal/x/link"
)

const ticketCacheNamespace = "ticket"

// ticketCache is a tls.ClientSessionCache keyed by a node's stable ed25519
// host-key fingerprint instead of the crypto/tls session key (which the stdlib
// derives from the TLS ServerName). On tunn-direct/3 the ServerName carries a
// fresh one-time punch token (see link.EncodeDirectSNI), so the stdlib's own
// cache key never repeats across dials and a stock LRU cache would never
// resume. Binding the cache to the host key makes 0-RTT resume on every repeat
// dial to the same node while keeping the rotating token in the SNI.
//
// Serialization uses only the standard library: ClientSessionState.ResumptionState
// yields the ticket and its SessionState, whose Bytes() round-trips through
// tls.ParseSessionState + tls.NewResumptionState. That also preserves the QUIC
// transport parameters quic-go stows in SessionState.Extra.
//
// Every operation is best-effort: a missing, unreadable or corrupt blob
// degrades to a miss, and a failed write is ignored, so the cache can only ever
// cost a 1-RTT handshake — never a failed dial.
type ticketCache struct {
	store link.CacheStore
	key   string
}

// ticketEntry is one cached TLS session ticket in its serialized form.
type ticketEntry struct {
	Ticket []byte `json:"ticket"`
	State  []byte `json:"state"`
}

// ticketFile is the serialized shape: a map from host-key fingerprint to entry,
// so tickets for several nodes coexist without clobbering each other.
type ticketFile struct {
	Entries map[string]ticketEntry `json:"entries"`
}

// ticketCacheFor returns the session-ticket cache this runner should use when
// dialing the node whose ed25519 host key is hostPub, or nil when 0-RTT is
// disabled or no CacheStore is configured.
func (r *runner) ticketCacheFor(hostPub ed25519.PublicKey) *ticketCache {
	return newTicketCache(hostPub, r.cfg.Disable0RTT, r.cfg.Cache)
}

// ticketCacheFor is the prober's twin of runner.ticketCacheFor: `tunn ping`
// must reuse the tickets `tunn dial` minted, and vice versa.
func (p *Prober) ticketCacheFor(hostPub ed25519.PublicKey) *ticketCache {
	return newTicketCache(hostPub, p.cfg.Disable0RTT, p.cfg.Cache)
}

// newTicketCache builds the host-key-bound cache. It returns nil when caching
// is disabled or store is nil.
func newTicketCache(hostPub ed25519.PublicKey, disabled bool, store link.CacheStore) *ticketCache {
	if hostPub == nil || disabled || store == nil {
		return nil
	}
	return &ticketCache{store: store, key: ticketCacheKey(hostPub)}
}

// ticketCacheKey is the cache's identity for one node: the SHA-256 of its
// ed25519 host-key bytes, hex-encoded. Stable across dials (the host key does
// not rotate the way the punch-token SNI does) and unlinkable to anything else.
func ticketCacheKey(hostPub ed25519.PublicKey) string {
	sum := sha256.Sum256(hostPub)
	return hex.EncodeToString(sum[:])
}

// hasTicket reports whether the cache currently holds a session ticket for this
// node, without parsing the TLS resumption state.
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

// Get implements tls.ClientSessionCache. It ignores sessionKey and returns this
// cache's single host-key-bound entry instead.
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
// key; a nil cs is intentionally ignored.
func (c *ticketCache) Put(_ string, cs *tls.ClientSessionState) {
	if cs == nil {
		return
	}
	e, ok := encodeTicket(cs)
	if !ok {
		return
	}
	f := ticketFile{Entries: map[string]ticketEntry{c.key: e}}
	c.save(f)
}

// encodeTicket serializes a session state into its stored form.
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

func decodeTicketFile(b []byte) ticketFile {
	f := ticketFile{Entries: map[string]ticketEntry{}}
	if len(b) == 0 {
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

// load reads the cache blob, returning an empty cache when it is missing,
// unreadable or corrupt.
func (c *ticketCache) load() ticketFile {
	if c == nil || c.store == nil {
		return ticketFile{Entries: map[string]ticketEntry{}}
	}
	b, err := c.store.Load(ticketCacheNamespace)
	if err != nil {
		return ticketFile{Entries: map[string]ticketEntry{}}
	}
	return decodeTicketFile(b)
}

// save merges f's entry for c.key into the current stored blob and writes it
// back atomically via CacheStore.Update. Any error is swallowed: the cache is
// an optimization, never a dependency.
func (c *ticketCache) save(f ticketFile) {
	if c == nil || c.store == nil {
		return
	}
	_ = c.store.Update(ticketCacheNamespace, func(cur []byte) ([]byte, error) {
		merged := decodeTicketFile(cur)
		if e, ok := f.Entries[c.key]; ok {
			merged.Entries[c.key] = e
		} else {
			delete(merged.Entries, c.key)
		}
		return json.Marshal(merged)
	})
}
