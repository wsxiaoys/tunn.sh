package dial

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

// seedPeerCache writes one entry to the peer cache file at path for (relay,
// target).
func seedPeerCache(t *testing.T, path, relay, target string, e peerCacheEntry) {
	t.Helper()
	if e.UpdatedAt == 0 {
		e.UpdatedAt = time.Now().UnixNano()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(peerCacheFile{Entries: map[string]peerCacheEntry{peerCacheKey(relay, target): e}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPeerCachePutGetTTL(t *testing.T) {
	t.Parallel()
	c := &peerCache{path: filepath.Join(t.TempDir(), "pc.json")}
	e := peerCacheEntry{
		Candidates: []proto.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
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
	path := filepath.Join(t.TempDir(), "pc.json")
	b, err := json.Marshal(peerCacheFile{Entries: map[string]peerCacheEntry{"k": {
		Candidates: []proto.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    "ssh-ed25519 AAAA",
		UpdatedAt:  time.Now().Add(time.Hour).UnixNano(),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	c := &peerCache{path: path}
	if _, ok := c.get("k", time.Now()); ok {
		t.Fatal("a future-dated entry was served; want a miss")
	}
}

func TestPeerCachePutPreservesOtherEntries(t *testing.T) {
	t.Parallel()
	c := &peerCache{path: filepath.Join(t.TempDir(), "pc.json")}
	c.put("a", peerCacheEntry{Candidates: []proto.Candidate{{Type: "srflx", Host: "1.2.3.4", Port: 1}}})
	c.put("b", peerCacheEntry{Candidates: []proto.Candidate{{Type: "srflx", Host: "5.6.7.8", Port: 2}}})
	if e, ok := c.get("a", time.Now()); !ok || e.Candidates[0].Host != "1.2.3.4" {
		t.Fatal("putting b dropped a")
	}
	if _, ok := c.get("b", time.Now()); !ok {
		t.Fatal("b was not stored")
	}
}

func TestPeerCacheFilePerms(t *testing.T) {
	t.Parallel()
	c := &peerCache{path: filepath.Join(t.TempDir(), "pc.json")}
	c.put("k", peerCacheEntry{Candidates: []proto.Candidate{{Type: "srflx", Host: "1.2.3.4", Port: 1}}})
	info, err := os.Stat(c.path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("cache perms = %o; want 600", perm)
		}
	}
}

// A corrupt cache file degrades to an empty cache: a get misses and a put still
// succeeds, never failing a dial.
func TestPeerCacheCorruptFileDegrades(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "pc.json")
	if err := os.WriteFile(path, []byte("not json {{{"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &peerCache{path: path}
	if _, ok := c.get("k", time.Now()); ok {
		t.Fatal("a corrupt cache reported a hit")
	}
	c.put("k", peerCacheEntry{Candidates: []proto.Candidate{{Type: "srflx", Host: "1.2.3.4", Port: 1}}})
	if _, ok := c.get("k", time.Now()); !ok {
		t.Fatal("a put after corruption did not land")
	}
}

// The cache never stores a punch token: the on-disk JSON carries no token field,
// so a token (which authorizes exactly one relay-mediated punch) can never leak
// from disk.
func TestPeerCacheNeverStoresToken(t *testing.T) {
	t.Parallel()
	c := &peerCache{path: filepath.Join(t.TempDir(), "pc.json")}
	c.put("k", peerCacheEntry{
		Candidates: []proto.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    "ssh-ed25519 AAAAC3Nza tunn.sh",
		Resume:     true,
	})
	b, err := os.ReadFile(c.path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(b)), "token") {
		t.Fatalf("peer cache file mentions a token:\n%s", b)
	}
}

// usablePeerCacheEntry accepts an entry with a host OR srflx candidate and a
// parseable host key; it rejects a candidate-less or key-less entry.
func TestUsablePeerCacheEntry(t *testing.T) {
	t.Parallel()
	good := peerCacheEntry{
		Candidates: []proto.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    authKeyLine(t, testHostKey(t)),
	}
	if !usablePeerCacheEntry(good) {
		t.Fatal("a valid srflx entry was rejected")
	}
	// A host-only entry (a LAN node, possibly behind a stun-timeout/symmetric
	// NAT with no srflx) is now usable.
	hostOnly := good
	hostOnly.Candidates = []proto.Candidate{{Type: "host", Host: "10.0.0.1", Port: 1}}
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

// TUNN_PEER_CACHE=false (and the other false spellings) disables the cache
// entirely, even with an explicit path.
func TestPeerCacheEnvDisabled(t *testing.T) {
	for _, v := range []string{"0", "false", "no", "off", "FALSE", "Off"} {
		t.Setenv("TUNN_PEER_CACHE", v)
		r := newDefaultPeerCacheRunner(t, filepath.Join(t.TempDir(), "pc.json"))
		if got := r.peerCache(); got != nil {
			t.Errorf("TUNN_PEER_CACHE=%q enabled the cache (%+v); want disabled", v, got)
		}
	}
	for _, v := range []string{"1", "true", "yes", "on", "", "nonsense"} {
		t.Setenv("TUNN_PEER_CACHE", v)
		r := newDefaultPeerCacheRunner(t, filepath.Join(t.TempDir(), "pc.json"))
		if got := r.peerCache(); got == nil {
			t.Errorf("TUNN_PEER_CACHE=%q disabled the cache; want enabled", v)
		}
	}
}

// The default peers.json location is the shared client cache directory:
// Config.CacheDir when set, else TUNN_CACHE, else $XDG_CACHE_HOME/tunn.sh.
func TestPeerCacheDefaultPath(t *testing.T) {
	t.Setenv("TUNN_PEER_CACHE", "1")

	dir := t.TempDir()
	r := newDefaultPeerCacheRunner(t, "")
	r.cfg.CacheDir = dir
	if got := r.peerCache(); got == nil || got.path != filepath.Join(dir, "peers.json") {
		t.Fatalf("Config.CacheDir path = %+v, want %s", got, filepath.Join(dir, "peers.json"))
	}

	cache := t.TempDir()
	t.Setenv("TUNN_CACHE", cache)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	r2 := newDefaultPeerCacheRunner(t, "")
	if got := r2.peerCache(); got == nil || got.path != filepath.Join(cache, "peers.json") {
		t.Fatalf("TUNN_CACHE path = %+v, want %s", got, filepath.Join(cache, "peers.json"))
	}

	t.Setenv("TUNN_CACHE", "")
	xdg := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", xdg)
	want := filepath.Join(xdg, "tunn.sh", "peers.json")
	r3 := newDefaultPeerCacheRunner(t, "")
	if got := r3.peerCache(); got == nil || got.path != want {
		t.Fatalf("XDG path = %+v, want %s", got, want)
	}
}

// newDefaultPeerCacheRunner builds a runner with a real *net.UDPConn (so
// peerCache() resolves the default location the way production does) and the
// given explicit cache path (empty = derive the default).
func newDefaultPeerCacheRunner(t *testing.T, path string) *runner {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	return &runner{cfg: Config{PeerCachePath: path}, udpTransport: udpTransport{pc: pc}}
}
