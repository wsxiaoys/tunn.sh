package dial

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// countingStun is a STUN endpoint on loopback that answers every Binding
// Request with the request's own source address (a normal STUN reply) and counts
// the requests it received, so a test can assert "no packets were sent to this
// server". Reporting the source means two counting servers agree on the mapping
// (a cone), exactly as a public STUN pair would.
type countingStun struct {
	addr   *net.UDPAddr
	reqs   atomic.Int64
	silent bool // when true, count Binding Requests but never reply
}

// startCountingStun starts a counting STUN endpoint on 127.0.0.1:port (0 picks
// a free port).
func startCountingStun(t *testing.T, port int) *countingStun {
	t.Helper()
	return newCountingStun(t, port, false)
}

// startSilentStun starts a counting STUN endpoint that records every Binding
// Request but never replies. From the client it is indistinguishable from a
// drop-only blackhole (the probe is answered by silence), yet the request
// counter proves deterministically whether it was contacted at all — so a test
// can assert "this server was skipped" without a wall-clock bound on how long a
// stall against it would take.
func startSilentStun(t *testing.T, port int) *countingStun {
	t.Helper()
	return newCountingStun(t, port, true)
}

func newCountingStun(t *testing.T, port int, silent bool) *countingStun {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	cs := &countingStun{addr: pc.LocalAddr().(*net.UDPAddr), silent: silent}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			msg, err := stun.Decode(buf[:n])
			if err != nil || msg.Type != stun.BindingRequest {
				continue
			}
			cs.reqs.Add(1)
			if cs.silent {
				continue
			}
			mapped, err := netip.ParseAddrPort(from.String())
			if err != nil {
				continue
			}
			_, _ = pc.WriteToUDP(stun.EncodeBindingResponse(msg.TransactionID, mapped), from)
		}
	}()
	return cs
}

// natKey computes the cache key gatherStun uses for a (primary, secondary) STUN
// pair on the current host, so a test can seed the cache exactly where
// gatherStun will look. It keys on the normalized *raw* server strings (no DNS
// resolution), exactly as gatherStun does; secondary may be "" or "off" for
// "no secondary".
func natKey(t *testing.T, primary, secondary string) string {
	t.Helper()
	norm := func(s string) string {
		if s == "" || s == "off" {
			return ""
		}
		return strings.ToLower(strings.TrimSpace(s))
	}
	return natCacheKey(ifaceFingerprint(), norm(primary), norm(secondary))
}

// seedNatCache writes entries to the cache file at path.
func seedNatCache(t *testing.T, path string, entries map[string]natCacheEntry) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(natCacheFile{Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// newCacheRunner builds a runner with an explicit NAT cache path and a bound UDP
// socket wired to a quic.Transport, the non-QUIC reader running, so gatherStun
// can STUN against the given servers while consulting the cache.
func newCacheRunner(t *testing.T, cachePath, primary, secondary string) *runner {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{cfg: Config{StunPrimary: primary, StunSecondary: secondary, NATCachePath: cachePath}}
	r.pc = pc
	r.tr = &quic.Transport{Conn: pc}
	r.stunCh = make(chan stun.Datagram, 32)
	r.stunPC = stun.NewChanConn(r.tr.WriteTo, r.tr.Conn.LocalAddr, r.stunCh, closed)
	go r.readNonQUIC(ctx, r.tr, r.stunCh, &r.waiter)
	t.Cleanup(func() {
		cancel()
		close(closed)
		_ = r.tr.Close()
		_ = pc.Close()
	})
	return r
}

// gatherNow runs gatherStun with a bounded context and returns the result. The
// callers assert the contract on the STUN request counters, never on how long
// the gather took, so no duration is returned.
func gatherNow(t *testing.T, r *runner) (*proto.Candidate, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.gatherStun(ctx)
}

// A cached "symmetric" entry returns (nil, true) without a single STUN packet.
// The request counters prove that exactly, so no wall-clock bound is asserted —
// a timing budget here would only measure how loaded the host is.
func TestNATCacheSymmetricBypassesStun(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "1")
	path := filepath.Join(t.TempDir(), "nat.json")
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	seedNatCache(t, path, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), secondary.addr.String()): {Class: natCacheSymmetric, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	srflx, symmetric := gatherNow(t, r)
	if !symmetric || srflx != nil {
		t.Fatalf("gatherStun = (%+v, %v); want (nil, true) from the cache", srflx, symmetric)
	}
	if n := primary.reqs.Load(); n != 0 {
		t.Fatalf("primary STUN requests = %d; want 0 (cached)", n)
	}
	if n := secondary.reqs.Load(); n != 0 {
		t.Fatalf("secondary STUN requests = %d; want 0 (cached)", n)
	}
}

// A cached "blocked" entry likewise returns (nil, false) with no STUN packets;
// the zero request counters carry that contract without a wall-clock bound.
func TestNATCacheBlockedBypassesStun(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "1")
	path := filepath.Join(t.TempDir(), "nat.json")
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	seedNatCache(t, path, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), secondary.addr.String()): {Class: natCacheBlocked, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	srflx, symmetric := gatherNow(t, r)
	if symmetric || srflx != nil {
		t.Fatalf("gatherStun = (%+v, %v); want (nil, false) from the cache", srflx, symmetric)
	}
	if n := primary.reqs.Load() + secondary.reqs.Load(); n != 0 {
		t.Fatalf("STUN requests = %d; want 0 (cached)", n)
	}
}

// A cached "cone" entry queries the primary only and never touches the
// secondary, yet still returns the new socket's fresh srflx mapping. The
// request counters are the contract: primary queried, secondary untouched.
// There is no wall-clock bound — the secondary here is a live server, so a
// timing budget would measure the host's load, not the short-circuit.
func TestNATCacheConeQueriesPrimaryOnly(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "1")
	path := filepath.Join(t.TempDir(), "nat.json")
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	seedNatCache(t, path, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), secondary.addr.String()): {Class: natCacheCone, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	srflx, symmetric := gatherNow(t, r)
	if symmetric || srflx == nil || srflx.Type != "srflx" {
		t.Fatalf("gatherStun = (%+v, %v); want a fresh srflx from the primary", srflx, symmetric)
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("primary was not queried; a cone hit must still fetch the fresh mapping")
	}
	if n := secondary.reqs.Load(); n != 0 {
		t.Fatalf("secondary STUN requests = %d; want 0 (cone hit skips it)", n)
	}
}

// A cached "primary_only" entry with a blackholed secondary skips the secondary
// entirely instead of stalling for stunGatherTimeout waiting on a dead server —
// the China home-Wi-Fi case. The secondary is a counting endpoint that answers
// silence (a drop-only blackhole from the client's view), so the test proves
// "never contacted" from its request counter, with no wall-clock bound.
func TestNATCachePrimaryOnlySkipsBlackholedSecondary(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "1")
	path := filepath.Join(t.TempDir(), "nat.json")
	primary := startCountingStun(t, 0)
	blackhole := startSilentStun(t, 0)
	seedNatCache(t, path, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), blackhole.addr.String()): {Class: natCachePrimaryOnly, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), blackhole.addr.String())

	srflx, symmetric := gatherNow(t, r)
	if symmetric || srflx == nil {
		t.Fatalf("gatherStun = (%+v, %v); want a srflx from the primary only", srflx, symmetric)
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("primary was not queried")
	}
	if n := blackhole.reqs.Load(); n != 0 {
		t.Fatalf("blackholed secondary STUN requests = %d; want 0 (primary_only hit skips it)", n)
	}
}

// A cached cone hit keys on the *raw hostname* of the secondary: gatherStun
// never resolves (or contacts) that secondary and still returns the primary's
// fresh srflx. The old behaviour resolved both servers before the cache lookup
// and keyed on the resolved address, so a hostname/Anycast secondary whose
// resolved IP differs from the raw string would miss the cache and stall on the
// secondary's DNS — here the seeded key uses the hostname form, which only
// matches if the normalized raw string is the key.
func TestNATCacheConeHitHostnameSecondaryNotResolved(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "1")
	path := filepath.Join(t.TempDir(), "nat.json")
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	// A hostname (not a literal IP) that resolves to the counting server via
	// the hosts file: were the secondary resolved and contacted, its request
	// counter would prove it.
	secHost := net.JoinHostPort("localhost", strconv.Itoa(secondary.addr.Port))
	seedNatCache(t, path, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), secHost): {Class: natCacheCone, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), secHost)

	srflx, symmetric := gatherNow(t, r)
	if symmetric || srflx == nil || srflx.Type != "srflx" {
		t.Fatalf("gatherStun = (%+v, %v); want a fresh srflx from the primary", srflx, symmetric)
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("primary was not queried; a cone hit must still fetch the fresh mapping")
	}
	if n := secondary.reqs.Load(); n != 0 {
		t.Fatalf("secondary STUN requests = %d; want 0 (cone hit never resolves or contacts it)", n)
	}
}

// A cone hit with an unresolvable secondary hostname still yields the primary's
// srflx: the secondary's DNS is never on the critical path, so a poisoned or
// NXDOMAIN secondary cannot fail the gather.
func TestNATCacheConeHitUnresolvableSecondary(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "1")
	path := filepath.Join(t.TempDir(), "nat.json")
	primary := startCountingStun(t, 0)
	const sec = "stun-secondary.invalid:3478"
	seedNatCache(t, path, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), sec): {Class: natCacheCone, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), sec)

	srflx, symmetric := gatherNow(t, r)
	if symmetric || srflx == nil {
		t.Fatalf("gatherStun = (%+v, %v); want a srflx despite the unresolvable secondary", srflx, symmetric)
	}
	if n := primary.reqs.Load(); n == 0 {
		t.Fatal("primary was not queried")
	}
}

// Changing the interface fingerprint misses the cache: a classification learned
// on another link never applies here, so the dial probes fresh.
func TestNATCacheInterfaceFingerprintMiss(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nat.json")
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	p, _ := net.ResolveUDPAddr("udp", primary.addr.String())
	s, _ := net.ResolveUDPAddr("udp", secondary.addr.String())
	seedNatCache(t, path, map[string]natCacheEntry{
		natCacheKey("some-other-network-fingerprint", p.String(), s.String()): {Class: natCacheSymmetric, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	srflx, symmetric := gatherNow(t, r)
	if symmetric || srflx == nil {
		t.Fatalf("gatherStun = (%+v, %v); want a live dual-STUN result (fingerprint miss)", srflx, symmetric)
	}
	if primary.reqs.Load() == 0 || secondary.reqs.Load() == 0 {
		t.Fatalf("both servers must be probed on a fingerprint miss (primary=%d secondary=%d)",
			primary.reqs.Load(), secondary.reqs.Load())
	}
}

// An entry past the 60s TTL is ignored and overwritten by a live probe.
func TestNATCacheTTLExpiryMiss(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nat.json")
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	seedNatCache(t, path, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), secondary.addr.String()): {Class: natCacheSymmetric, UpdatedAt: time.Now().Add(-61 * time.Second).UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	srflx, symmetric := gatherNow(t, r)
	if symmetric || srflx == nil {
		t.Fatalf("gatherStun = (%+v, %v); want a live dual-STUN result (TTL miss)", srflx, symmetric)
	}
	if primary.reqs.Load() == 0 || secondary.reqs.Load() == 0 {
		t.Fatalf("both servers must be probed after TTL expiry (primary=%d secondary=%d)",
			primary.reqs.Load(), secondary.reqs.Load())
	}
}

// TUNN_NAT_CACHE=0 disables reads: a seeded entry is ignored and the dial
// probes live.
func TestNATCacheEnvFalseDisablesReads(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "0")
	path := filepath.Join(t.TempDir(), "nat.json")
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	seedNatCache(t, path, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), secondary.addr.String()): {Class: natCacheSymmetric, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	_, symmetric := gatherNow(t, r)
	if symmetric {
		t.Fatal("a seeded symmetric entry was honored with TUNN_NAT_CACHE=off")
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("the primary was not probed with TUNN_NAT_CACHE=off")
	}
}

// TUNN_NAT_CACHE=false disables writes: no cache file appears even after a probe.
func TestNATCacheEnvFalseDisablesWrites(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "false")
	path := filepath.Join(t.TempDir(), "sub", "nat.json")
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	if _, _ = gatherNow(t, r); primary.reqs.Load() == 0 {
		t.Fatal("the primary was not probed")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cache file exists after a probe with TUNN_NAT_CACHE=off (stat err = %v)", err)
	}
}

// A corrupt cache file degrades to an uncached probe: gatherStun never fails on
// bad cache bytes.
func TestNATCacheCorruptFileDegrades(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nat.json")
	if err := os.WriteFile(path, []byte("not json {{{"), 0o600); err != nil {
		t.Fatal(err)
	}
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	srflx, symmetric := gatherNow(t, r)
	if symmetric || srflx == nil {
		t.Fatalf("gatherStun = (%+v, %v); want a live result despite the corrupt cache", srflx, symmetric)
	}
	if primary.reqs.Load() == 0 || secondary.reqs.Load() == 0 {
		t.Fatalf("both servers must be probed with a corrupt cache (primary=%d secondary=%d)",
			primary.reqs.Load(), secondary.reqs.Load())
	}
}

// tunn ping must probe live ground truth, never the dial NAT cache: a seeded
// "symmetric" entry at the default cache location is ignored and the caller's
// NAT is reported from the live STUN exchange.
func TestPingIgnoresNATCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	primary := startCountingStun(t, 0)
	// Seed a symmetric entry at the default cache path for the ping's server
	// pair. If ping consulted the cache it would report symmetric with 0 packets.
	defPath := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "tunn.sh", "nat.json")
	seedNatCache(t, defPath, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), ""): {Class: natCacheSymmetric, UpdatedAt: time.Now().UnixNano()},
	})

	tr := &fakePingTransport{resolve: proto.ResolveInfo{Name: "gpu", Streams: []string{proto.StreamSSH}}}
	res, err := Ping(context.Background(), PingConfig{
		Target:        "gpu",
		Count:         1,
		Transport:     tr,
		StunPrimary:   primary.addr.String(),
		StunSecondary: "off",
		newSocket:     func() (net.PacketConn, error) { return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}) },
	})
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if res.CallerNAT == stun.NATSymmetric {
		t.Fatal("ping reported the cached symmetric NAT instead of probing live")
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("ping did not probe the STUN server live")
	}
}

// ── natcache unit tests ──────────────────────────────────────────────────────

// put/get round-trips through the file, and a stale entry is dropped.
func TestNatCachePutGetTTL(t *testing.T) {
	t.Parallel()
	c := &natCache{path: filepath.Join(t.TempDir(), "nc.json")}
	c.put("k", natCacheCone)
	now := time.Now()
	if e, ok := c.get("k", now); !ok || e.Class != natCacheCone {
		t.Fatalf("get after put = (%+v, %v); want the cone entry", e, ok)
	}
	if _, ok := c.get("k", now.Add(natCacheTTL)); ok {
		t.Fatal("entry served at exactly the TTL; want it expired")
	}
	if _, ok := c.get("missing", now); ok {
		t.Fatal("unknown key reported a hit")
	}
	// An unrecognized class is never served.
	c.put("k2", "bogus")
	if _, ok := c.get("k2", now); ok {
		t.Fatal("an unknown class was served")
	}
}

// A second put preserves the first entry (several networks coexist).
func TestNatCachePutPreservesOtherEntries(t *testing.T) {
	t.Parallel()
	c := &natCache{path: filepath.Join(t.TempDir(), "nc.json")}
	c.put("a", natCacheCone)
	c.put("b", natCacheBlocked)
	if e, ok := c.get("a", time.Now()); !ok || e.Class != natCacheCone {
		t.Fatal("putting b dropped a")
	}
	if e, ok := c.get("b", time.Now()); !ok || e.Class != natCacheBlocked {
		t.Fatal("b was not stored")
	}
}

// The cache file is written atomically with 0600 perms.
func TestNatCacheFilePerms(t *testing.T) {
	t.Parallel()
	c := &natCache{path: filepath.Join(t.TempDir(), "nc.json")}
	c.put("k", natCacheCone)
	info, err := os.Stat(c.path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("cache perms = %o; want 600", perm)
	}
}

// ifaceFingerprint is stable across calls (order-independent canonical form).
func TestIfaceFingerprintStable(t *testing.T) {
	t.Parallel()
	if a, b := ifaceFingerprint(), ifaceFingerprint(); a != b {
		t.Fatalf("fingerprint flapped: %q vs %q", a, b)
	}
}

// newDefaultCacheRunner builds a runner with no NATCachePath override and a real
// *net.UDPConn, so natCache() resolves the default cache location the way
// production does (rather than short-circuiting on a test socket).
func newDefaultCacheRunner(t *testing.T, cacheDir string) *runner {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	return &runner{cfg: Config{CacheDir: cacheDir}, udpTransport: udpTransport{pc: pc}}
}

// The default nat.json location is the shared client cache directory —
// Config.CacheDir when set, else TUNN_CACHE, else $XDG_CACHE_HOME/tunn.sh (never
// the old os.UserCacheDir()/tunn path) — so every client artifact shares one
// directory and TUNN_CACHE isolates tests and custom installs.
func TestNatCacheDefaultPath(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "1") // the cache must stay enabled for a path to resolve

	// Config.CacheDir wins when set.
	dir := t.TempDir()
	if got := newDefaultCacheRunner(t, dir).natCache(); got == nil || got.path != filepath.Join(dir, "nat.json") {
		t.Fatalf("Config.CacheDir path = %+v, want %s", got, filepath.Join(dir, "nat.json"))
	}

	// With CacheDir empty, TUNN_CACHE drives it (and shadows XDG_CACHE_HOME).
	cache := t.TempDir()
	t.Setenv("TUNN_CACHE", cache)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if got := newDefaultCacheRunner(t, "").natCache(); got == nil || got.path != filepath.Join(cache, "nat.json") {
		t.Fatalf("TUNN_CACHE path = %+v, want %s", got, filepath.Join(cache, "nat.json"))
	}

	// Without TUNN_CACHE it falls to $XDG_CACHE_HOME/tunn.sh, not .../tunn.
	t.Setenv("TUNN_CACHE", "")
	xdg := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", xdg)
	want := filepath.Join(xdg, "tunn.sh", "nat.json")
	if got := newDefaultCacheRunner(t, "").natCache(); got == nil || got.path != want {
		t.Fatalf("XDG path = %+v, want %s", got, want)
	}
}

// TUNN_NAT_CACHE accepts every false spelling (0/false/no/off, any case) as
// "disabled" and every true spelling as "enabled"; an unrecognized or empty
// value keeps the on-by-default behavior.
func TestNatCacheEnvBoolSpellings(t *testing.T) {
	for _, v := range []string{"0", "false", "no", "off", "FALSE", "Off", " no "} {
		t.Setenv("TUNN_NAT_CACHE", v)
		if got := newDefaultCacheRunner(t, t.TempDir()).natCache(); got != nil {
			t.Errorf("TUNN_NAT_CACHE=%q enabled the cache (%+v); want disabled", v, got)
		}
	}
	for _, v := range []string{"1", "true", "yes", "on", "", "nonsense"} {
		t.Setenv("TUNN_NAT_CACHE", v)
		if got := newDefaultCacheRunner(t, t.TempDir()).natCache(); got == nil {
			t.Errorf("TUNN_NAT_CACHE=%q disabled the cache; want enabled", v)
		}
	}
}

// ── hairpin probe & cache tests ──────────────────────────────────────────────

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// fakeHairpinConn is an in-memory net.PacketConn seam for testing probeHairpin
// hermetically without touching the network. When reply is true, WriteTo of a
// PunchKindPing enqueues the matching PunchKindPong for ReadFrom; when reply
// is false, WriteTo drops the packet and ReadFrom times out at the read deadline.
type fakeHairpinConn struct {
	reply    bool
	writes   atomic.Int64
	mu       sync.Mutex
	deadline time.Time
	inbox    chan []byte
	closed   chan struct{}
	once     sync.Once
}

func newFakeHairpinConn(reply bool) *fakeHairpinConn {
	return &fakeHairpinConn{
		reply:  reply,
		inbox:  make(chan []byte, 4),
		closed: make(chan struct{}),
	}
}

func (f *fakeHairpinConn) ReadFrom(p []byte) (int, net.Addr, error) {
	f.mu.Lock()
	dl := f.deadline
	f.mu.Unlock()

	var timer *time.Timer
	var timerCh <-chan time.Time
	if !dl.IsZero() {
		d := time.Until(dl)
		if d <= 0 {
			return 0, nil, timeoutErr{}
		}
		timer = time.NewTimer(d)
		defer timer.Stop()
		timerCh = timer.C
	}
	select {
	case msg := <-f.inbox:
		n := copy(p, msg)
		return n, &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 40000}, nil
	case <-timerCh:
		return 0, nil, timeoutErr{}
	case <-f.closed:
		return 0, nil, net.ErrClosed
	}
}

func (f *fakeHairpinConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	f.writes.Add(1)
	if f.reply && proto.IsPunchProbe(p) && proto.PunchKind(p) == proto.PunchKindPing {
		pong := proto.EncodePunchProbe(proto.PunchKindPong, proto.PunchToken(p))
		select {
		case f.inbox <- pong:
		default:
		}
	}
	return len(p), nil
}

func (f *fakeHairpinConn) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

func (f *fakeHairpinConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
}
func (f *fakeHairpinConn) SetDeadline(t time.Time) error      { return f.SetReadDeadline(t) }
func (f *fakeHairpinConn) SetWriteDeadline(_ time.Time) error { return nil }
func (f *fakeHairpinConn) SetReadDeadline(t time.Time) error {
	f.mu.Lock()
	f.deadline = t
	f.mu.Unlock()
	return nil
}

// TestNATCacheHairpinProbe pins the hairpinning detection contract with an
// injected PacketConn seam:
//   - no reply records natCacheHairpin under the network key;
//   - a matching reply does NOT record natCacheHairpin;
//   - a platform without a temp UDP socket is a silent miss.
func TestNATCacheHairpinProbe(t *testing.T) {
	const key = "fp\x00primary\x00secondary"
	srflx := &proto.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}

	t.Run("no reply records hairpin", func(t *testing.T) {
		fc := newFakeHairpinConn(false)
		prev := newHairpinSocket
		newHairpinSocket = func() (net.PacketConn, error) { return fc, nil }
		t.Cleanup(func() { newHairpinSocket = prev })

		cache := &natCache{path: filepath.Join(t.TempDir(), "nat.json")}
		cache.put(key, natCacheCone)
		r := &runner{}
		r.probeAndCacheHairpin(context.Background(), cache, key, srflx)

		if fc.writes.Load() == 0 {
			t.Fatal("hairpin probe did not send any packet")
		}
		e, ok := cache.get(key, time.Now())
		if !ok || e.Class != natCacheHairpin {
			t.Fatalf("cache.get after no-reply hairpin probe = (%+v, %v), want class %q", e, ok, natCacheHairpin)
		}
	})

	t.Run("reply does not record hairpin", func(t *testing.T) {
		fc := newFakeHairpinConn(true)
		prev := newHairpinSocket
		newHairpinSocket = func() (net.PacketConn, error) { return fc, nil }
		t.Cleanup(func() { newHairpinSocket = prev })

		cache := &natCache{path: filepath.Join(t.TempDir(), "nat.json")}
		cache.put(key, natCacheCone)
		r := &runner{}
		r.probeAndCacheHairpin(context.Background(), cache, key, srflx)

		if fc.writes.Load() == 0 {
			t.Fatal("hairpin probe did not send any packet")
		}
		e, ok := cache.get(key, time.Now())
		if !ok || e.Class != natCacheCone {
			t.Fatalf("cache.get after replied hairpin probe = (%+v, %v), want preserved class %q", e, ok, natCacheCone)
		}
	})

	t.Run("unavailable temp socket is a miss", func(t *testing.T) {
		prev := newHairpinSocket
		newHairpinSocket = func() (net.PacketConn, error) { return nil, errors.New("socket unavailable") }
		t.Cleanup(func() { newHairpinSocket = prev })

		cache := &natCache{path: filepath.Join(t.TempDir(), "nat.json")}
		cache.put(key, natCacheCone)
		r := &runner{}
		r.probeAndCacheHairpin(context.Background(), cache, key, srflx)

		e, ok := cache.get(key, time.Now())
		if !ok || e.Class != natCacheCone {
			t.Fatalf("cache.get after socket error = (%+v, %v), want preserved class %q", e, ok, natCacheCone)
		}
	})
}

// TestNATCacheHairpinHitAndFilter verifies that a cached natCacheHairpin entry
// queries primary STUN only, sets r.noHairpin, preserves the hairpin class on
// re-probe, and filterHairpinCandidates drops same-public-IPv4 srflx candidates
// while keeping different-public-IPv4 srflx, IPv6 srflx, and LAN host candidates.
func TestNATCacheHairpinHitAndFilter(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "1")
	path := filepath.Join(t.TempDir(), "nat.json")
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	key := natKey(t, primary.addr.String(), secondary.addr.String())
	seedNatCache(t, path, map[string]natCacheEntry{
		key: {Class: natCacheHairpin, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	srflx, symmetric := gatherNow(t, r)
	if symmetric || srflx == nil {
		t.Fatalf("gatherStun = (%+v, %v); want fresh srflx on hairpin cache hit", srflx, symmetric)
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("primary was not queried on hairpin cache hit")
	}
	if n := secondary.reqs.Load(); n != 0 {
		t.Fatalf("secondary STUN requests = %d; want 0 (hairpin hit skips secondary)", n)
	}
	if !r.noHairpin.Load() {
		t.Fatal("r.noHairpin = false; want true after hairpin cache hit")
	}
	if e, ok := (&natCache{path: path}).get(key, time.Now()); !ok || e.Class != natCacheHairpin {
		t.Fatalf("re-probe overwrote hairpin class: got (%+v, %v)", e, ok)
	}

	mySrflx := &proto.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}
	cands := []proto.Candidate{
		{Type: "host", Host: "192.168.1.50", Port: 50000},
		{Type: "srflx", Host: "203.0.113.7", Port: 50001},  // same public IPv4 -> drop
		{Type: "srflx", Host: "198.51.100.9", Port: 50002}, // different public IPv4 -> keep
		{Type: "srflx", Host: "2001:db8::9", Port: 50003},  // IPv6 -> keep
	}
	filtered := filterHairpinCandidates(cands, mySrflx, true)
	if len(filtered) != 3 {
		t.Fatalf("filterHairpinCandidates(noHairpin=true) = %+v, want 3 candidates", filtered)
	}
	for _, c := range filtered {
		if c.Type == "srflx" && c.Host == "203.0.113.7" {
			t.Fatalf("same-public-IP srflx was not dropped: %+v", filtered)
		}
	}
	// When noHairpin is false, nothing is dropped.
	if all := filterHairpinCandidates(cands, mySrflx, false); len(all) != len(cands) {
		t.Fatalf("filterHairpinCandidates(noHairpin=false) = %d, want %d", len(all), len(cands))
	}
}
