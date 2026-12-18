package dial

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
)

// seedPeerCache writes one entry to store for (relay, target).
func seedPeerCache(t *testing.T, store link.CacheStore, relay, target string, e peerCacheEntry) {
	t.Helper()
	if e.UpdatedAt == 0 {
		e.UpdatedAt = time.Now().UnixNano()
	}
	err := store.Update(peerCacheNamespace, func(cur []byte) ([]byte, error) {
		f := decodePeerCacheFile(cur)
		f.Entries[peerCacheKey(relay, target)] = e
		return json.Marshal(f)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPeerCachePutGetTTL(t *testing.T) {
	t.Parallel()
	c := &peerCache{store: newMemCacheStore()}
	e := peerCacheEntry{
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    "ssh-ed25519 AAAA test",
		Resume:     true,
	}
	c.put("k", e)
	now := time.Now()
	got, ok := c.get("k", now)
	if !ok || len(got.Candidates) != 1 || got.HostKey != e.HostKey || !got.Resume {
		t.Fatalf("get after put = (%+v, %v); want the stored entry", got, ok)
	}
	if _, ok := c.get("k", now.Add(peerCacheTTL)); ok {
		t.Fatal("entry served at exactly the TTL; want it expired")
	}
	if _, ok := c.get("missing", now); ok {
		t.Fatal("unknown key reported a hit")
	}
}

// A clock that moved backwards (updated_at in the future) is a miss, not a
// never-expiring hit.
func TestPeerCacheClockSkewMiss(t *testing.T) {
	t.Parallel()
	store := newMemCacheStore()
	b, err := json.Marshal(peerCacheFile{Entries: map[string]peerCacheEntry{"k": {
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    "ssh-ed25519 AAAA",
		UpdatedAt:  time.Now().Add(time.Hour).UnixNano(),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	store.setRaw(peerCacheNamespace, b)
	c := &peerCache{store: store}
	if _, ok := c.get("k", time.Now()); ok {
		t.Fatal("a future-dated entry was served; want a miss")
	}
}

func TestPeerCachePutPreservesOtherEntries(t *testing.T) {
	t.Parallel()
	c := &peerCache{store: newMemCacheStore()}
	c.put("a", peerCacheEntry{Candidates: []link.Candidate{{Type: "srflx", Host: "1.2.3.4", Port: 1}}})
	c.put("b", peerCacheEntry{Candidates: []link.Candidate{{Type: "srflx", Host: "5.6.7.8", Port: 2}}})
	if e, ok := c.get("a", time.Now()); !ok || e.Candidates[0].Host != "1.2.3.4" {
		t.Fatal("putting b dropped a")
	}
	if _, ok := c.get("b", time.Now()); !ok {
		t.Fatal("b was not stored")
	}
}

// A corrupt cache blob degrades to an empty cache: a get misses and a put still
// succeeds, never failing a dial.
func TestPeerCacheCorruptDataDegrades(t *testing.T) {
	t.Parallel()
	store := newMemCacheStore()
	store.setRaw(peerCacheNamespace, []byte("not json {{{"))
	c := &peerCache{store: store}
	if _, ok := c.get("k", time.Now()); ok {
		t.Fatal("a corrupt cache reported a hit")
	}
	c.put("k", peerCacheEntry{Candidates: []link.Candidate{{Type: "srflx", Host: "1.2.3.4", Port: 1}}})
	if _, ok := c.get("k", time.Now()); !ok {
		t.Fatal("a put after corruption did not land")
	}
}

// The cache never stores a punch token: the serialized JSON carries no token
// field, so a token (which authorizes exactly one relay-mediated punch) can
// never leak.
func TestPeerCacheNeverStoresToken(t *testing.T) {
	t.Parallel()
	store := newMemCacheStore()
	c := &peerCache{store: store}
	c.put("k", peerCacheEntry{
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    "ssh-ed25519 AAAAC3Nza tunn.sh",
		Resume:     true,
	})
	b, err := store.Load(peerCacheNamespace)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(b)), "token") {
		t.Fatalf("peer cache blob mentions a token:\n%s", b)
	}
}

// usablePeerCacheEntry accepts an entry with a host OR srflx candidate and a
// parseable host key; it rejects a candidate-less or key-less entry.
func TestUsablePeerCacheEntry(t *testing.T) {
	t.Parallel()
	good := peerCacheEntry{
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    authKeyLine(t, testHostKey(t)),
	}
	if !usablePeerCacheEntry(good) {
		t.Fatal("a valid srflx entry was rejected")
	}
	hostOnly := good
	hostOnly.Candidates = []link.Candidate{{Type: "host", Host: "10.0.0.1", Port: 1}}
	if !usablePeerCacheEntry(hostOnly) {
		t.Fatal("a host-only entry was rejected")
	}
	noCands := good
	noCands.Candidates = nil
	if usablePeerCacheEntry(noCands) {
		t.Fatal("an entry without any candidate was accepted")
	}
	badKey := good
	badKey.HostKey = "not-a-key"
	if usablePeerCacheEntry(badKey) {
		t.Fatal("an entry with an unparseable host key was accepted")
	}
}

func TestPeerCacheDisabled(t *testing.T) {
	t.Parallel()
	r := &runner{cfg: Config{Cache: newMemCacheStore()}}
	if r.peerCache() == nil {
		t.Fatal("Cache != nil with DisablePeerCache=false must enable peerCache")
	}
	r.cfg.DisablePeerCache = true
	if r.peerCache() != nil {
		t.Fatal("DisablePeerCache=true must disable peerCache")
	}
	r.cfg.DisablePeerCache = false
	r.cfg.Cache = nil
	if r.peerCache() != nil {
		t.Fatal("Cache == nil must disable peerCache")
	}
}
