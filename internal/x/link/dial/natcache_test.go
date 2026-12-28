package dial

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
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

// lyingCountingStun is a STUN endpoint that reports every request's source as a
// fixed forged mapping (127.0.0.1:<its own listen port>) and counts the requests
// it received. Two of them report different ports on the same IP, which the
// dual-STUN probe reads as a symmetric (per-destination) NAT, while the counter
// proves whether a repeat dial actually re-contacted the server.
type lyingCountingStun struct {
	addr *net.UDPAddr
	reqs atomic.Int64
}

func startLyingCountingStun(t *testing.T) *lyingCountingStun {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	port := pc.LocalAddr().(*net.UDPAddr).Port
	ls := &lyingCountingStun{addr: pc.LocalAddr().(*net.UDPAddr)}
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
			ls.reqs.Add(1)
			mapped := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(port))
			_, _ = pc.WriteToUDP(stun.EncodeBindingResponse(msg.TransactionID, mapped), from)
		}
	}()
	return ls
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

// seedNatCache writes entries to store.
func seedNatCache(t *testing.T, store *memCacheStore, entries map[string]natCacheEntry) {
	t.Helper()
	b, err := json.Marshal(natCacheFile{Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	store.SetRaw(natCacheNamespace, b)
}

// newCacheRunner builds a runner with an explicit NAT CacheStore and a bound UDP
// socket wired to a quic.Transport, the non-QUIC reader running, so gatherStun
// can STUN against the given servers while consulting the cache.
func newCacheRunner(t *testing.T, store link.CacheStore, primary, secondary string) *runner {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{cfg: Config{StunPrimary: primary, StunSecondary: secondary, Cache: store}}
	b := wireUDP(ctx, pc, nil)
	r.installLocked(b)
	go r.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, &r.waiter)
	t.Cleanup(func() {
		cancel()
		r.shutdownUDP()
	})
	// Wait until readNonQUIC has entered ReadNonQUICPacket so STUN replies
	// arriving immediately after newCacheRunner returns are not dropped.
	la := pc.LocalAddr().(*net.UDPAddr)
	warmCh, unwatch := r.watchPunchCleanup("warmup")
	func() {
		defer unwatch()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_, _ = b.tr.WriteTo(link.EncodePunchProbe(link.PunchKindPing, "warmup"), la)
			select {
			case <-warmCh:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatal("readNonQUIC did not become ready")
	}()
	return r
}

// gatherNow runs gatherStun with a bounded context and returns the result. The
// callers assert the contract on the STUN request counters, never on how long
// the gather took, so no duration is returned.
func gatherNow(t *testing.T, r *runner) (*link.Candidate, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.gatherStun(ctx)
}

// A cached "symmetric" entry must NOT short-circuit STUN: a symmetric caller's
// port-stride pair (p1, p2) is per-socket, so a repeat dial has to re-learn the
// fresh pair or the node has nothing to predict the caller's next NAT port from
// and the session falls back to the relay. The re-probe contacts BOTH servers and
// the caller again advertises the (srflx, srflx-alt) pair. Request counters are
// the contract — no wall-clock bound.
func TestNATCacheSymmetricReprobesDualStun(t *testing.T) {
	t.Parallel()
	path := newMemCacheStore()
	primary := startLyingCountingStun(t)
	secondary := startLyingCountingStun(t)
	seedNatCache(t, path, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), secondary.addr.String()): {Class: natCacheSymmetric, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	srflx, symmetric := gatherNow(t, r)
	if !symmetric {
		t.Fatalf("gatherStun symmetric = false; want true (the cache must not mask the NAT class)")
	}
	if srflx == nil || srflx.Type != "srflx" {
		t.Fatalf("gatherStun srflx = %+v; want a fresh srflx from the re-probe", srflx)
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("primary was not queried; a symmetric hit must re-probe it")
	}
	if secondary.reqs.Load() == 0 {
		t.Fatal("secondary was not queried; a symmetric hit must re-probe it for the stride pair")
	}
	var sawAlt bool
	for _, c := range r.callerCandidates(srflx, nil) {
		if c.Type == link.CandidateSRFLXAlt && c.Host == srflx.Host && c.Port != srflx.Port {
			sawAlt = true
		}
	}
	if !sawAlt {
		t.Fatalf("callerCandidates(%+v) lacks a %q companion", srflx, link.CandidateSRFLXAlt)
	}
}

// A cached "blocked" entry likewise returns (nil, false) with no STUN packets;
// the zero request counters carry that contract without a wall-clock bound.
func TestNATCacheBlockedBypassesStun(t *testing.T) {
	t.Parallel()
	path := newMemCacheStore()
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

// A cached "cone" entry queries the primary only and never resolves or contacts
// the secondary (whether literal IP, resolvable hostname, or unresolvable
// hostname), yet still returns the new socket's fresh srflx mapping.
func TestNATCacheConeHit(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		secondary func(t *testing.T) (addr string, srv *countingStun)
	}{
		{
			name: "literal_ip",
			secondary: func(t *testing.T) (string, *countingStun) {
				s := startCountingStun(t, 0)
				return s.addr.String(), s
			},
		},
		{
			name: "hostname_localhost",
			secondary: func(t *testing.T) (string, *countingStun) {
				s := startCountingStun(t, 0)
				return net.JoinHostPort("localhost", strconv.Itoa(s.addr.Port)), s
			},
		},
		{
			name: "unresolvable_hostname",
			secondary: func(t *testing.T) (string, *countingStun) {
				return "stun-secondary.invalid:3478", nil
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := newMemCacheStore()
			primary := startCountingStun(t, 0)
			secAddr, secondary := tc.secondary(t)
			seedNatCache(t, path, map[string]natCacheEntry{
				natKey(t, primary.addr.String(), secAddr): {Class: natCacheCone, UpdatedAt: time.Now().UnixNano()},
			})
			r := newCacheRunner(t, path, primary.addr.String(), secAddr)

			srflx, symmetric := gatherNow(t, r)
			if symmetric || srflx == nil || srflx.Type != "srflx" {
				t.Fatalf("gatherStun = (%+v, %v); want a fresh srflx from the primary", srflx, symmetric)
			}
			if primary.reqs.Load() == 0 {
				t.Fatal("primary was not queried; a cone hit must still fetch the fresh mapping")
			}
			if secondary != nil {
				if n := secondary.reqs.Load(); n != 0 {
					t.Fatalf("secondary STUN requests = %d; want 0 (cone hit skips it)", n)
				}
			}
		})
	}
}

// A cached "primary_only" entry with a blackholed secondary skips the secondary
// entirely instead of stalling for stunGatherTimeout waiting on a dead server —
// the China home-Wi-Fi case. The secondary is a counting endpoint that answers
// silence (a drop-only blackhole from the client's view), so the test proves
// "never contacted" from its request counter, with no wall-clock bound.
func TestNATCachePrimaryOnlySkipsBlackholedSecondary(t *testing.T) {
	t.Parallel()
	path := newMemCacheStore()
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

// Changing the interface fingerprint misses the cache: a classification learned
// on another link never applies here, so the dial probes fresh.
func TestNATCacheInterfaceFingerprintMiss(t *testing.T) {
	t.Parallel()
	path := newMemCacheStore()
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
	path := newMemCacheStore()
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

// DisableNATCache disables reads: a seeded entry is ignored and the dial
// probes live.
func TestNATCacheEnvFalseDisablesReads(t *testing.T) {
	t.Parallel()
	store := newMemCacheStore()
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	seedNatCache(t, store, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), secondary.addr.String()): {Class: natCacheSymmetric, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, store, primary.addr.String(), secondary.addr.String())
	r.cfg.DisableNATCache = true

	_, symmetric := gatherNow(t, r)
	if symmetric {
		t.Fatal("a seeded symmetric entry was honored with DisableNATCache=true")
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("the primary was not probed with DisableNATCache=true")
	}
}

// DisableNATCache disables writes: no cache blob is written even after a probe.
func TestNATCacheEnvFalseDisablesWrites(t *testing.T) {
	t.Parallel()
	store := newMemCacheStore()
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	r := newCacheRunner(t, store, primary.addr.String(), secondary.addr.String())
	r.cfg.DisableNATCache = true

	if _, _ = gatherNow(t, r); primary.reqs.Load() == 0 {
		t.Fatal("the primary was not probed")
	}
	if b, err := store.Load(natCacheNamespace); err != nil || b != nil {
		t.Fatalf("cache blob exists after a probe with DisableNATCache=true: %q (err=%v)", b, err)
	}
}

// A corrupt cache blob degrades to an uncached probe: gatherStun never fails on
// bad cache bytes.
func TestNATCacheCorruptFileDegrades(t *testing.T) {
	t.Parallel()
	store := newMemCacheStore()
	store.SetRaw(natCacheNamespace, []byte("not json {{{"))
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	r := newCacheRunner(t, store, primary.addr.String(), secondary.addr.String())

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
// "symmetric" entry in the shared cache is ignored and the caller's NAT is
// reported from the live STUN exchange.
func TestPingIgnoresNATCache(t *testing.T) {
	t.Parallel()
	primary := startCountingStun(t, 0)
	store := newMemCacheStore()
	seedNatCache(t, store, map[string]natCacheEntry{
		natKey(t, primary.addr.String(), ""): {Class: natCacheSymmetric, UpdatedAt: time.Now().UnixNano()},
	})

	p := NewProber(ProberConfig{
		StunPrimary:   primary.addr.String(),
		StunSecondary: "off",
		Cache:         store,
		NewSocket:     func() (net.PacketConn, error) { return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}) },
	})
	if err := p.Init(context.Background()); err != nil {
		t.Fatalf("Prober.Init: %v", err)
	}
	defer p.Close()
	callerNAT, _, _ := p.GatherNAT(context.Background())
	if callerNAT == stun.NATSymmetric {
		t.Fatal("prober reported the cached symmetric NAT instead of probing live")
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("prober did not probe the STUN server live")
	}
}

// ── natcache unit tests ──────────────────────────────────────────────────────

// put/get round-trips through the file, and a stale entry is dropped.
func TestNatCachePutGetTTL(t *testing.T) {
	t.Parallel()
	c := &natCache{store: newMemCacheStore()}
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
	c := &natCache{store: newMemCacheStore()}
	c.put("a", natCacheCone)
	c.put("b", natCacheBlocked)
	if e, ok := c.get("a", time.Now()); !ok || e.Class != natCacheCone {
		t.Fatal("putting b dropped a")
	}
	if e, ok := c.get("b", time.Now()); !ok || e.Class != natCacheBlocked {
		t.Fatal("b was not stored")
	}
}

// ifaceFingerprint is stable across calls (order-independent canonical form).
func TestIfaceFingerprintStable(t *testing.T) {
	t.Parallel()
	if a, b := ifaceFingerprint(), ifaceFingerprint(); a != b {
		t.Fatalf("fingerprint flapped: %q vs %q", a, b)
	}
}

func TestNatCacheDisabled(t *testing.T) {
	t.Parallel()
	r := &runner{cfg: Config{Cache: newMemCacheStore()}}
	if r.natCache() == nil {
		t.Fatal("Cache != nil with DisableNATCache=false must enable natCache")
	}
	r.cfg.DisableNATCache = true
	if r.natCache() != nil {
		t.Fatal("DisableNATCache=true must disable natCache")
	}
	r.cfg.DisableNATCache = false
	r.cfg.Cache = nil
	if r.natCache() != nil {
		t.Fatal("Cache == nil must disable natCache")
	}
}

// ── hairpin probe & cache tests ──────────────────────────────────────────────

// TestNATCacheHairpinProbe pins the main-transport hairpinning detection
// contract through a real quic.Transport and readNonQUIC loop:
//   - when the probe sent from the main socket loops back, readNonQUIC signals
//     the watcher and NoHairpin is NOT recorded;
//   - when the probe goes to a silent blackhole and times out, NoHairpin IS
//     recorded under the network key without clobbering the underlying Class.
func TestNATCacheHairpinProbe(t *testing.T) {
	t.Parallel()
	const key = "fp\x00primary\x00secondary"

	t.Run("hairpins does not record hairpin", func(t *testing.T) {
		path := newMemCacheStore()
		cache := &natCache{store: path}
		cache.put(key, natCacheCone)
		r := newCacheRunner(t, path, "", "")

		la := r.packetConn().LocalAddr().(*net.UDPAddr)

		srflx := &link.Candidate{Type: "srflx", Host: la.IP.String(), Port: la.Port}
		r.probeAndCacheHairpin(context.Background(), r.quicTransport(), cache, key, srflx)

		e, ok := cache.get(key, time.Now())
		if !ok || e.Class != natCacheCone || e.NoHairpin {
			t.Fatalf("cache.get after hairpinned probe = (%+v, %v), want preserved class %q with NoHairpin=false", e, ok, natCacheCone)
		}
	})

	t.Run("no hairpin records NoHairpin without clobbering Class", func(t *testing.T) {
		path := newMemCacheStore()
		cache := &natCache{store: path}
		cache.put(key, natCacheCone)
		r := newCacheRunner(t, path, "", "")

		// A separate silent loopback UDP socket accepts the packet without
		// delivering it back to r's main socket, simulating a non-hairpinning
		// NAT hermetically without relying on external routing.
		bh, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatalf("listen blackhole: %v", err)
		}
		t.Cleanup(func() { _ = bh.Close() })
		ba := bh.LocalAddr().(*net.UDPAddr)
		srflx := &link.Candidate{Type: "srflx", Host: ba.IP.String(), Port: ba.Port}
		r.probeAndCacheHairpin(context.Background(), r.quicTransport(), cache, key, srflx)

		e, ok := cache.get(key, time.Now())
		if !ok || e.Class != natCacheCone || !e.NoHairpin {
			t.Fatalf("cache.get after no-hairpin probe = (%+v, %v), want class %q with NoHairpin=true", e, ok, natCacheCone)
		}
	})
}

// TestNATCacheHairpinHitAndFilter verifies that a cached cone+NoHairpin entry
// queries primary STUN only, sets r.noHairpin, preserves both Class and
// NoHairpin on re-probe, and filterHairpinCandidates drops same-public-IPv4
// srflx candidates while keeping different-public-IPv4 srflx, IPv6 srflx, and
// LAN host candidates.
func TestNATCacheHairpinHitAndFilter(t *testing.T) {
	t.Parallel()
	path := newMemCacheStore()
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	key := natKey(t, primary.addr.String(), secondary.addr.String())
	seedNatCache(t, path, map[string]natCacheEntry{
		key: {Class: natCacheCone, NoHairpin: true, UpdatedAt: time.Now().UnixNano()},
	})
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	srflx, symmetric := gatherNow(t, r)
	if symmetric || srflx == nil {
		t.Fatalf("gatherStun = (%+v, %v); want fresh srflx on cone+noHairpin cache hit", srflx, symmetric)
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("primary was not queried on cone+noHairpin cache hit")
	}
	if n := secondary.reqs.Load(); n != 0 {
		t.Fatalf("secondary STUN requests = %d; want 0 (cone hit skips secondary)", n)
	}
	if !r.noHairpin.Load() {
		t.Fatal("r.noHairpin = false; want true after NoHairpin cache hit")
	}
	if e, ok := (&natCache{store: path}).get(key, time.Now()); !ok || e.Class != natCacheCone || !e.NoHairpin {
		t.Fatalf("re-probe overwrote cone+NoHairpin entry: got (%+v, %v)", e, ok)
	}

	mySrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}
	cands := []link.Candidate{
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

// A silent primary paired with two agreeing secondaries yields NATCone with an
// invalid Mapped address (no primary substitution on NATResult.Mapped) while
// still producing a usable srflx via EffectiveMapped. That verdict must NOT be
// cached as natCacheCone, or subsequent dials would skip the secondaries and
// probe only the silent primary forever.
func TestNATCacheSkipsUnusableConeWithoutPrimaryMapping(t *testing.T) {
	t.Parallel()
	path := newMemCacheStore()
	primary := startSilentStun(t, 0)
	sec1 := startCountingStun(t, 0)
	sec2 := startCountingStun(t, 0)
	secList := sec1.addr.String() + "," + sec2.addr.String()
	r := newCacheRunner(t, path, primary.addr.String(), secList)

	// Confirm the raw dual-STUN probe produces NATCone with an invalid Mapped
	// address while still surfacing the consensus secondary mapping as srflx.
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer probeCancel()
	// 2s is a retry/deadline budget (not a wall-clock assertion) exceeding
	// defaultBindTimeout*defaultBindRetries with headroom under -race.
	dual, rawSrflx, _, err := r.detectSTUNDual(probeCtx, primary.addr.String(), []string{sec1.addr.String(), sec2.addr.String()}, 2*time.Second, 0)
	if err != nil {
		t.Fatalf("detectSTUNDual error = %v", err)
	}
	if dual.V4.Class != stun.NATCone {
		t.Fatalf("detectSTUNDual V4.Class = %q; want %q", dual.V4.Class, stun.NATCone)
	}
	if dual.V4.Mapped.IsValid() {
		t.Fatalf("detectSTUNDual V4.Mapped = %v; want invalid (silent primary)", dual.V4.Mapped)
	}
	wantMapped := dual.V4.EffectiveMapped()
	if !wantMapped.IsValid() {
		t.Fatalf("detectSTUNDual V4.EffectiveMapped() = %v; want valid consensus mapping", wantMapped)
	}
	if rawSrflx == nil || rawSrflx.Host != wantMapped.Addr().Unmap().String() || rawSrflx.Port != int(wantMapped.Port()) {
		t.Fatalf("detectSTUNDual srflx = %+v; want %v", rawSrflx, wantMapped)
	}

	// Run gatherStun through the cache path: it must return the consensus srflx
	// and must NOT cache natCacheCone (otherwise the next dial would probe only
	// the silent primary and lose its srflx).
	srflx, symmetric := gatherNow(t, r)
	if srflx == nil || symmetric {
		t.Fatalf("gatherStun = (%+v, %v); want (non-nil srflx, false)", srflx, symmetric)
	}
	key := natKey(t, primary.addr.String(), secList)
	if e, ok := (&natCache{store: path}).get(key, time.Now()); ok && e.Class == natCacheCone {
		t.Fatalf("NAT cache stored unusable %q entry for silent primary: %+v", natCacheCone, e)
	}

	// A second gather must still probe secondaries and return a valid srflx.
	srflx2, symmetric2 := gatherNow(t, r)
	if srflx2 == nil || symmetric2 {
		t.Fatalf("second gatherStun = (%+v, %v); want (non-nil srflx, false)", srflx2, symmetric2)
	}
}

// startMappedStun starts a STUN endpoint on 127.0.0.1:0 that answers every
// Binding Request with the fixed mapped address.
func startMappedStun(t *testing.T, mapped netip.AddrPort) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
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
			_, _ = pc.WriteToUDP(stun.EncodeBindingResponse(msg.TransactionID, mapped), from)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr)
}

// TestNATCacheSilentPrimaryDoesNotResurrectExpiredCone verifies that a
// silent-primary cone gather does not trigger probeAndCacheHairpin and that
// markNoHairpin never resurrects an expired natCacheCone entry on disk.
func TestNATCacheSilentPrimaryDoesNotResurrectExpiredCone(t *testing.T) {
	t.Parallel()
	path := newMemCacheStore()
	cache := &natCache{store: path}

	// Primary is silent; two secondaries agree on a silent blackhole address
	// that does not hairpin back to the runner's socket.
	bh, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen blackhole: %v", err)
	}
	t.Cleanup(func() { _ = bh.Close() })
	ba := netip.MustParseAddrPort(bh.LocalAddr().String())

	primary := startSilentStun(t, 0)
	s1 := startMappedStun(t, ba)
	s2 := startMappedStun(t, ba)
	secList := s1.String() + "," + s2.String()
	key := natKey(t, primary.addr.String(), secList)

	// Seed an expired natCacheCone entry directly on disk.
	expired := natCacheFile{
		Entries: map[string]natCacheEntry{
			key: {
				Class:     natCacheCone,
				UpdatedAt: time.Now().Add(-2 * natCacheTTL).UnixNano(),
			},
		},
	}
	b, err := json.Marshal(expired)
	if err != nil {
		t.Fatalf("marshal expired cache: %v", err)
	}
	path.SetRaw(natCacheNamespace, b)

	// Defense in depth: markNoHairpin itself must ignore expired entries.
	cache.markNoHairpin(key)
	if e, ok := cache.get(key, time.Now()); ok {
		t.Fatalf("markNoHairpin resurrected expired entry: %+v", e)
	}

	// Running gatherStun with silent primary + agreeing secondaries must return
	// srflx and must not resurrect the expired natCacheCone entry via hairpin probe.
	r := newCacheRunner(t, path, primary.addr.String(), secList)
	srflx, symmetric := gatherNow(t, r)
	if srflx == nil || symmetric {
		t.Fatalf("gatherStun = (%+v, %v); want (non-nil srflx, false)", srflx, symmetric)
	}
	time.Sleep(hairpinProbeTimeout + 150*time.Millisecond)
	if e, ok := cache.get(key, time.Now()); ok {
		t.Fatalf("silent-primary cone resurrected expired cache entry: %+v", e)
	}
}

func TestNatCandidateSilentPrimaryConsensus(t *testing.T) {
	t.Parallel()
	a := netip.MustParseAddrPort("203.0.113.5:50000")
	b := netip.MustParseAddrPort("203.0.113.5:50001")
	far := netip.MustParseAddrPort("198.51.100.9:50000")

	// Silent leg 0 + disagreeing leg 1 + agreeing legs 2 & 3 -> picks consensus a.
	cone := stun.NATResult{
		Class:   stun.NATCone,
		Mapped2: far,
		Legs: []stun.LegOutcome{
			{Server: "l0", Err: stun.ErrNoResponse},
			{Server: "l1", Mapped: far},
			{Server: "l2", Mapped: a},
			{Server: "l3", Mapped: a},
		},
	}
	got := natCandidate(cone)
	if got == nil || got.Host != "203.0.113.5" || got.Port != 50000 {
		t.Fatalf("natCandidate(silent-primary cone) = %+v, want 203.0.113.5:50000", got)
	}

	// Non-cone classes with silent leg 0 must still return nil.
	for _, tc := range []stun.NATResult{
		{Class: stun.NATUnknown, Mapped2: a, Legs: []stun.LegOutcome{{Err: stun.ErrNoResponse}, {Mapped: a}}},
		{Class: stun.NATSplitExit, Mapped2: a, Legs: []stun.LegOutcome{{Err: stun.ErrNoResponse}, {Mapped: a}, {Mapped: far}}},
		{Class: stun.NATSymmetric, Mapped2: a, Legs: []stun.LegOutcome{{Err: stun.ErrNoResponse}, {Mapped: a}, {Mapped: b}}},
	} {
		if c := natCandidate(tc); c != nil {
			t.Errorf("natCandidate(%q with silent primary) = %+v, want nil", tc.Class, c)
		}
	}
}

// TestNATCacheSplitPreservedWithNoHairpin verifies that recording NoHairpin on
// a split-exit network does not overwrite natCacheSplit: subsequent dials still
// probe secondaries AND set r.noHairpin = true, and cacheClass preserves
// NoHairpin when refreshing the split entry.
func TestNATCacheSplitPreservedWithNoHairpin(t *testing.T) {
	t.Parallel()
	path := newMemCacheStore()
	cache := &natCache{store: path}
	primary := startCountingStun(t, 0)
	secondary := startCountingStun(t, 0)
	key := natKey(t, primary.addr.String(), secondary.addr.String())

	// Seed a split-exit entry and run probeAndCacheHairpin against a silent
	// blackhole: NoHairpin must be recorded while Class stays natCacheSplit.
	cache.put(key, natCacheSplit)
	r := newCacheRunner(t, path, primary.addr.String(), secondary.addr.String())

	bh, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen blackhole: %v", err)
	}
	t.Cleanup(func() { _ = bh.Close() })
	ba := bh.LocalAddr().(*net.UDPAddr)
	r.probeAndCacheHairpin(context.Background(), r.quicTransport(), cache, key, &link.Candidate{
		Type: "srflx", Host: ba.IP.String(), Port: ba.Port,
	})

	e, ok := cache.get(key, time.Now())
	if !ok || e.Class != natCacheSplit || !e.NoHairpin {
		t.Fatalf("after hairpin probe on split entry: got (%+v, %v), want Class=%q NoHairpin=true", e, ok, natCacheSplit)
	}

	// Next dial on the same network must probe BOTH primary and secondary (not
	// downgrade to primary-only) AND set r.noHairpin = true.
	srflx, sym := gatherNow(t, r)
	if sym || srflx == nil {
		t.Fatalf("gatherStun = (%+v, %v); want (non-nil, false)", srflx, sym)
	}
	if primary.reqs.Load() == 0 {
		t.Fatal("primary STUN was not queried on split+NoHairpin hit")
	}
	if secondary.reqs.Load() == 0 {
		t.Fatal("secondary STUN was skipped on split+NoHairpin hit; want secondary probed")
	}
	if !r.noHairpin.Load() {
		t.Fatal("r.noHairpin = false; want true after split+NoHairpin cache hit")
	}

	// Refreshing via cacheClass with stun.NATSplitExit must preserve NoHairpin.
	cacheClass(cache, key, stun.NATSplitExit, true, e)
	refreshed, ok := cache.get(key, time.Now())
	if !ok || refreshed.Class != natCacheSplit || !refreshed.NoHairpin {
		t.Fatalf("cacheClass(NATSplitExit) = (%+v, %v), want Class=%q NoHairpin=true", refreshed, ok, natCacheSplit)
	}
}

// TestIfaceFingerprintIncludesCGNAT verifies that ifaceFingerprint uses
// netiface.ListMonitor so CGNAT (100.64.0.0/10) cellular/VPN interface switches
// invalidate the NAT cache key.
func TestIfaceFingerprintIncludesCGNAT(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })

	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "pdp_ip0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("100.64.1.2/10")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	fp1 := ifaceFingerprint()
	if !strings.Contains(fp1, "100.64.1.2/") {
		t.Fatalf("ifaceFingerprint() = %q, want CGNAT address 100.64.1.2 included", fp1)
	}

	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "pdp_ip0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("100.64.2.3/10")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	fp2 := ifaceFingerprint()
	if fp1 == fp2 {
		t.Fatalf("ifaceFingerprint did not change across CGNAT switch: both %q", fp1)
	}
}

// TestIfaceFingerprintFiltersNoisyIfacesAndMasksIPv6 verifies that
// ifaceFingerprint ignores noisy Apple/virtual interfaces (awdl*, llw*, anpi*,
// ap*, ipsec*, bridge*, lo*) and masks IPv6 addresses to their network prefix
// (deduplicated per interface) so SLAAC temporary address rotations do not
// cause churn, while real interface/prefix changes (en0, pdp_ip0, utun3) still
// change the fingerprint.
func TestIfaceFingerprintFiltersNoisyIfacesAndMasksIPv6(t *testing.T) {
	t.Parallel()

	base := []netiface.Addr{
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("192.168.1.5"),
			Prefix: netip.MustParsePrefix("192.168.1.0/24"),
		},
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("2001:db8:1::aaaa"),
			Prefix: netip.MustParsePrefix("2001:db8:1::/64"),
		},
	}
	baseFP := ifaceFingerprintFor(base)

	// Noisy interfaces must not change the fingerprint.
	noisy := []netiface.Addr{
		{Iface: "awdl0", IP: netip.MustParseAddr("fd00:1::1"), Prefix: netip.MustParsePrefix("fd00:1::/64")},
		{Iface: "llw0", IP: netip.MustParseAddr("fd00:2::1"), Prefix: netip.MustParsePrefix("fd00:2::/64")},
		{Iface: "anpi0", IP: netip.MustParseAddr("169.254.10.1"), Prefix: netip.MustParsePrefix("169.254.0.0/16")},
		{Iface: "ap1", IP: netip.MustParseAddr("172.20.10.1"), Prefix: netip.MustParsePrefix("172.20.10.0/28")},
		{Iface: "ipsec0", IP: netip.MustParseAddr("100.64.9.1"), Prefix: netip.MustParsePrefix("100.64.0.0/10")},
		{Iface: "bridge0", IP: netip.MustParseAddr("192.168.64.1"), Prefix: netip.MustParsePrefix("192.168.64.0/24")},
		{Iface: "lo0", IP: netip.MustParseAddr("127.0.0.1"), Prefix: netip.MustParsePrefix("127.0.0.0/8")},
	}
	if got := ifaceFingerprintFor(append(append([]netiface.Addr(nil), base...), noisy...)); got != baseFP {
		t.Fatalf("noisy interfaces changed ifaceFingerprint: got %q, want %q", got, baseFP)
	}
	if got := ifaceFingerprintFor(noisy); got != "" {
		t.Fatalf("noisy-only ifaceFingerprint = %q, want empty", got)
	}

	// Same-/64 SLAAC privacy rotation and extra temp addresses on en0 must keep
	// the exact same fingerprint.
	rotated := []netiface.Addr{
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("192.168.1.5"),
			Prefix: netip.MustParsePrefix("192.168.1.0/24"),
		},
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("2001:db8:1::bbbb"),
			Prefix: netip.MustParsePrefix("2001:db8:1::/64"),
		},
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("2001:db8:1::cccc"),
			Prefix: netip.MustParsePrefix("2001:db8:1::/64"),
		},
	}
	if got := ifaceFingerprintFor(rotated); got != baseFP {
		t.Fatalf("same-/64 SLAAC rotation changed ifaceFingerprint: got %q, want %q", got, baseFP)
	}

	// Different /64 prefix must change the fingerprint.
	diffPrefix := []netiface.Addr{
		base[0],
		{
			Iface:  "en0",
			IP:     netip.MustParseAddr("2001:db8:2::aaaa"),
			Prefix: netip.MustParsePrefix("2001:db8:2::/64"),
		},
	}
	if got := ifaceFingerprintFor(diffPrefix); got == baseFP {
		t.Fatalf("different IPv6 /64 prefix kept same ifaceFingerprint %q", baseFP)
	}

	// Real interface additions (pdp_ip0, utun3) must change the fingerprint.
	for _, realAddr := range []netiface.Addr{
		{Iface: "pdp_ip0", IP: netip.MustParseAddr("100.64.1.2"), Prefix: netip.MustParsePrefix("100.64.0.0/10")},
		{Iface: "utun3", IP: netip.MustParseAddr("100.64.0.5"), Prefix: netip.MustParsePrefix("100.64.0.0/10")},
	} {
		if got := ifaceFingerprintFor(append(append([]netiface.Addr(nil), base...), realAddr)); got == baseFP {
			t.Fatalf("adding %s did not change ifaceFingerprint %q", realAddr.Iface, baseFP)
		}
	}

	// Unsorted input order must produce the exact same canonical fingerprint.
	reversed := []netiface.Addr{base[1], base[0]}
	if got := ifaceFingerprintFor(reversed); got != baseFP {
		t.Fatalf("reversed input order changed ifaceFingerprint: got %q, want %q", got, baseFP)
	}

	// Empty Iface entries are retained without a leading ':' and still
	// deduplicate IPv6 addresses by masked prefix.
	emptyIface := []netiface.Addr{
		{IP: netip.MustParseAddr("10.0.0.5"), Prefix: netip.MustParsePrefix("10.0.0.0/24")},
		{IP: netip.MustParseAddr("2001:db8:5::1"), Prefix: netip.MustParsePrefix("2001:db8:5::/64")},
		{IP: netip.MustParseAddr("2001:db8:5::2"), Prefix: netip.MustParsePrefix("2001:db8:5::/64")},
	}
	gotEmpty := ifaceFingerprintFor(emptyIface)
	wantEmpty := "10.0.0.5/10.0.0.0/24,2001:db8:5::/64"
	if gotEmpty != wantEmpty {
		t.Fatalf("empty-Iface ifaceFingerprintFor = %q, want %q", gotEmpty, wantEmpty)
	}
}

// TestLearnPeerOptsCancelsStunOnEarlyReturn verifies that when learnPeerOpts
// exits early (e.g. StartPunch error or warm-LAN win), the context passed to
// gatherStunDual is canceled immediately so no orphan STUN gather lingers.
func TestLearnPeerOptsCancelsStunOnEarlyReturn(t *testing.T) {
	t.Parallel()
	silent := startSilentStun(t, 0)
	r := newCacheRunner(t, nil, silent.addr.String(), silent.addr.String())
	punchErr := errors.New("punch failed")
	r.transport = &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) { return nil, punchErr },
		DialRelayFn:  func(context.Context) (duplex, error) { return nil, punchErr },
		RelayFn:      func(context.Context, link.RelayReq) (link.RelayResp, error) { return link.RelayResp{}, punchErr },
	}

	stunCtxCh := make(chan context.Context, 1)
	r.onStunGather = func(ctx context.Context) {
		select {
		case stunCtxCh <- ctx:
		default:
		}
	}

	parentCtx, parentCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer parentCancel()

	_, err := r.learnPeerOpts(parentCtx, false)
	if err == nil {
		t.Fatal("learnPeerOpts unexpectedly succeeded")
	}

	var stunCtx context.Context
	select {
	case stunCtx = <-stunCtxCh:
	case <-time.After(time.Second):
		t.Fatal("gatherStunDual was never invoked")
	}

	select {
	case <-stunCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("stunCtx was not canceled when learnPeerOpts returned early")
	}
	if !errors.Is(stunCtx.Err(), context.Canceled) {
		t.Fatalf("stunCtx.Err() = %v, want context.Canceled", stunCtx.Err())
	}
	if parentCtx.Err() != nil {
		t.Fatalf("parentCtx was unexpectedly canceled: %v", parentCtx.Err())
	}
}

// TestNATCacheDoesNotPoisonBlockedOnStunTimeout verifies that stun.NATStunTimeout
// caches natCacheStunTimeout with its short TTL (never natCacheBlocked, which
// would disable AllowBlindWAN for 60s), preserves any existing positive entry
// (e.g. cone), and only an explicit stun.NATUDPBlocked writes natCacheBlocked.
func TestNATCacheDoesNotPoisonBlockedOnStunTimeout(t *testing.T) {
	t.Parallel()
	path := newMemCacheStore()
	cache := &natCache{store: path}

	// Cold cache: NATStunTimeout caches natCacheStunTimeout (short TTL), not natCacheBlocked.
	cacheClass(cache, "cold", stun.NATStunTimeout, false, natCacheEntry{})
	now := time.Now()
	e, ok := cache.get("cold", now)
	if !ok || e.Class != natCacheStunTimeout {
		t.Fatalf("cold cache after NATStunTimeout = (%+v, %v), want Class=%q", e, ok, natCacheStunTimeout)
	}
	if _, ok := cache.get("cold", now.Add(natCacheStunTimeoutTTL)); ok {
		t.Fatal("natCacheStunTimeout served past natCacheStunTimeoutTTL")
	}

	// Warm cone cache: NATStunTimeout must preserve the existing cone entry.
	cache.putEntry("warm", natCacheEntry{Class: natCacheCone, NoHairpin: true})
	existing, ok := cache.get("warm", time.Now())
	if !ok {
		t.Fatal("warm entry missing before NATStunTimeout")
	}
	cacheClass(cache, "warm", stun.NATStunTimeout, true, existing)
	after, ok := cache.get("warm", time.Now())
	if !ok || after.Class != natCacheCone || !after.NoHairpin {
		t.Fatalf("warm cache after NATStunTimeout = (%+v, %v), want Class=%q NoHairpin=true", after, ok, natCacheCone)
	}

	// Explicit NATUDPBlocked must still write natCacheBlocked.
	cacheClass(cache, "blocked", stun.NATUDPBlocked, false, natCacheEntry{})
	blocked, ok := cache.get("blocked", time.Now())
	if !ok || blocked.Class != natCacheBlocked {
		t.Fatalf("cache after NATUDPBlocked = (%+v, %v), want Class=%q", blocked, ok, natCacheBlocked)
	}
}

// TestGatherStunRecoversAfterTransientTimeout verifies end-to-end that a
// NATStunTimeout is cached under natCacheStunTimeout (short 30s TTL, never
// natCacheBlocked) and recovers cleanly once the short TTL expires or the
// interface fingerprint changes.
func TestGatherStunRecoversAfterTransientTimeout(t *testing.T) {
	t.Parallel()
	path := newMemCacheStore()

	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	var respond atomic.Bool
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, rerr := pc.ReadFromUDP(buf)
			if rerr != nil {
				return
			}
			if !respond.Load() {
				continue
			}
			msg, derr := stun.Decode(buf[:n])
			if derr != nil || msg.Type != stun.BindingRequest {
				continue
			}
			mapped, perr := netip.ParseAddrPort(from.String())
			if perr != nil {
				continue
			}
			_, _ = pc.WriteToUDP(stun.EncodeBindingResponse(msg.TransactionID, mapped), from)
		}
	}()

	addr := pc.LocalAddr().String()
	r := newCacheRunner(t, path, addr, addr)
	r.cfg.NetMonitor = staticNetMonitor{fp: "fp-timeout-1"}

	// Gather #1: silent server -> NATStunTimeout, cached as natCacheStunTimeout.
	srflx1, _, class1 := r.gatherStunClass(context.Background())
	if srflx1 != nil || class1 != stun.NATStunTimeout {
		t.Fatalf("gather #1 = (%+v, %q), want (nil, %q)", srflx1, class1, stun.NATStunTimeout)
	}

	// Server comes back online: changing interface fingerprint invalidates immediately.
	respond.Store(true)
	r.cfg.NetMonitor = staticNetMonitor{fp: "fp-timeout-2"}
	srflx2, sym2 := gatherNow(t, r)
	if srflx2 == nil || srflx2.Type != "srflx" || sym2 {
		t.Fatalf("gather #2 after interface change = (%+v, %v), want fresh srflx", srflx2, sym2)
	}

	// On the original fingerprint, backdating UpdatedAt past natCacheStunTimeoutTTL
	// (30s, well under natCacheTTL 60s) expires the timeout entry and recovers.
	origKey := natCacheKeyForLegs("fp-timeout-1", addr, []string{addr})
	seedNatCache(t, path, map[string]natCacheEntry{
		origKey: {Class: natCacheStunTimeout, UpdatedAt: time.Now().Add(-(natCacheStunTimeoutTTL + time.Second)).UnixNano()},
	})
	r.cfg.NetMonitor = staticNetMonitor{fp: "fp-timeout-1"}
	srflx3, sym3 := gatherNow(t, r)
	if srflx3 == nil || srflx3.Type != "srflx" || sym3 {
		t.Fatalf("gather #3 after short TTL expiry = (%+v, %v), want fresh srflx", srflx3, sym3)
	}
}

// TestNATCacheV6FailureCachedShortTTL verifies that when IPv6 STUN is
// blackholed on a dual-stack host, V6FailedAt is recorded on the natCacheEntry
// so repeat dials skip IPv6 STUN (avoiding v6StunGrace/v6CacheStunTimeout
// stalls) until natCacheV6FailTTL expires.
func TestNATCacheV6FailureCachedShortTTL(t *testing.T) {
	t.Parallel()
	// Listen on dual-stack/IPv6 loopback to simulate a blackholed IPv6 STUN server.
	v6Sink, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	t.Cleanup(func() { _ = v6Sink.Close() })
	var v6Reqs atomic.Int64
	go func() {
		buf := make([]byte, 1500)
		for {
			n, _, rerr := v6Sink.ReadFromUDP(buf)
			if rerr != nil {
				return
			}
			if msg, derr := stun.Decode(buf[:n]); derr == nil && msg.Type == stun.BindingRequest {
				v6Reqs.Add(1)
			}
		}
	}()

	primaryV4 := startMappedStun(t, netip.MustParseAddrPort("203.0.113.10:40000"))
	secV4 := startMappedStun(t, netip.MustParseAddrPort("198.51.100.10:40000"))
	store := newMemCacheStore()
	secV6 := v6Sink.LocalAddr().String()
	secList := secV4.String() + "," + secV6

	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("listen dual-stack: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{
		cfg: Config{
			StunPrimary:   primaryV4.String(),
			StunSecondary: secList,
			Cache:         store,
			NetMonitor:    staticNetMonitor{fp: "fp-v6-fail"},
		},
		udpTransport: udpTransport{
			hasPublicV6: func() bool { return true },
		},
	}
	b := wireUDP(ctx, pc, nil)
	r.installLocked(b)
	go r.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, &r.waiter)
	t.Cleanup(func() {
		cancel()
		r.shutdownUDP()
	})

	// Gather #1: IPv4 succeeds (split-exit so secondaries stay probed), IPv6
	// blackhole times out after v6StunGrace -> caches V6FailedAt.
	s4, s6, _ := r.gatherStunClass(ctx)
	if s4 == nil || s6 != nil {
		t.Fatalf("gather #1 = (s4=%+v, s6=%+v), want (non-nil, nil)", s4, s6)
	}
	if v6Reqs.Load() == 0 {
		t.Fatal("gather #1 did not probe IPv6 STUN")
	}
	key := natCacheKeyForLegs("fp-v6-fail", primaryV4.String(), []string{secV4.String(), secV6})
	cache := &natCache{store: store}
	e, ok := cache.get(key, time.Now())
	if !ok || !e.v6Failed(time.Now()) {
		t.Fatalf("natCache after IPv6 failure = (%+v, %v), want active V6FailedAt", e, ok)
	}

	// Gather #2 within natCacheV6FailTTL: skips IPv6 STUN completely (0 new v6 requests, <v6StunGrace).
	v6Before := v6Reqs.Load()
	start := time.Now()
	s4_2, s6_2, _ := r.gatherStunClass(ctx)
	elapsed := time.Since(start)
	if s4_2 == nil || s6_2 != nil {
		t.Fatalf("gather #2 = (s4=%+v, s6=%+v), want (non-nil, nil)", s4_2, s6_2)
	}
	if got := v6Reqs.Load(); got != v6Before {
		t.Fatalf("gather #2 sent %d IPv6 STUN requests despite cached V6FailedAt, want 0", got-v6Before)
	}
	if elapsed >= v6StunGrace {
		t.Fatalf("gather #2 took %v, want <%v (cached IPv6 failure must skip v6StunGrace)", elapsed, v6StunGrace)
	}

	// Backdate V6FailedAt past natCacheV6FailTTL (30s): Gather #3 re-probes IPv6 STUN.
	seedNatCache(t, store, map[string]natCacheEntry{
		key: {
			Class:      e.Class,
			V6FailedAt: time.Now().Add(-(natCacheV6FailTTL + time.Second)).UnixNano(),
			UpdatedAt:  time.Now().UnixNano(),
		},
	})
	_, _, _ = r.gatherStunClass(ctx)
	if got := v6Reqs.Load(); got == v6Before {
		t.Fatal("gather #3 did not re-probe IPv6 STUN after natCacheV6FailTTL expired")
	}

	// Also verify cached natCacheStunTimeout + V6FailedAt skips BOTH IPv4 and IPv6
	// (0ms stall), and re-probes IPv6 via detectSTUNV6 once V6FailedAt expires.
	seedNatCache(t, store, map[string]natCacheEntry{
		key: {
			Class:      natCacheStunTimeout,
			V6FailedAt: time.Now().UnixNano(),
			UpdatedAt:  time.Now().UnixNano(),
		},
	})
	v6Before = v6Reqs.Load()
	start = time.Now()
	s4_3, s6_3, class3 := r.gatherStunClass(ctx)
	elapsed = time.Since(start)
	if s4_3 != nil || s6_3 != nil || class3 != stun.NATStunTimeout {
		t.Fatalf("gather #4 = (%+v, %+v, %q), want (nil, nil, %q)", s4_3, s6_3, class3, stun.NATStunTimeout)
	}
	if got := v6Reqs.Load(); got != v6Before {
		t.Fatalf("gather #4 sent %d IPv6 requests on cached stun_timeout+V6FailedAt, want 0", got-v6Before)
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("gather #4 took %v, want <50ms", elapsed)
	}

	// Expire only V6FailedAt while natCacheStunTimeout stays valid -> re-probes IPv6 and marks V6FailedAt again.
	seedNatCache(t, store, map[string]natCacheEntry{
		key: {
			Class:      natCacheStunTimeout,
			V6FailedAt: time.Now().Add(-(natCacheV6FailTTL + time.Second)).UnixNano(),
			UpdatedAt:  time.Now().UnixNano(),
		},
	})
	_, _, class4 := r.gatherStunClass(ctx)
	if class4 != stun.NATStunTimeout {
		t.Fatalf("gather #5 class = %q, want %q", class4, stun.NATStunTimeout)
	}
	if got := v6Reqs.Load(); got == v6Before {
		t.Fatal("gather #5 did not re-probe IPv6 STUN after V6FailedAt expired on stun_timeout entry")
	}
	if e2, ok := cache.get(key, time.Now()); !ok || !e2.v6Failed(time.Now()) {
		t.Fatalf("gather #5 did not re-mark V6FailedAt: (%+v, %v)", e2, ok)
	}
}

type staticNetMonitor struct {
	fp string
}

func (m staticNetMonitor) Subscribe(context.Context) (<-chan link.NetChange, func()) {
	return nil, func() {}
}

func (m staticNetMonitor) Fingerprint() string {
	return m.fp
}

// TestNATCacheProberSelectWANCandidatesNoHairpin verifies that
// Prober.SelectWANCandidates consults the shared NAT cache entry keyed by
// (NetMonitor.Fingerprint() or ifaceFingerprint fallback, normalized primary,
// normalized secondaries) and filters same-public-IPv4 srflx candidates when an
// unexpired entry has NoHairpin=true, while keeping them when NoHairpin=false,
// missing, nil cache, expired, or DisableNATCache=true.
func TestNATCacheProberSelectWANCandidatesNoHairpin(t *testing.T) {
	t.Parallel()

	const (
		primaryCfg   = "  STUN.Example.Test:3478 "
		secondaryCfg = " STUN-A.Example.Test:3478 , STUN-B.Example.Test:3478 "
	)

	callerSrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}
	hairpinCand := link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 50001}
	otherV4Cand := link.Candidate{Type: "srflx", Host: "198.51.100.9", Port: 50002}
	v6Cand := link.Candidate{Type: "srflx", Host: "2001:db8::9", Port: 50003}
	nodeCands := []link.Candidate{hairpinCand, otherV4Cand, v6Cand}

	containsCand := func(cands []link.Candidate, target link.Candidate) bool {
		for _, c := range cands {
			if c.Type == target.Type && c.Host == target.Host && c.Port == target.Port {
				return true
			}
		}
		return false
	}

	resolvedPrimary, resolvedSecondaries := stun.ResolveLegs(stun.LegsConfig{
		Primary:   primaryCfg,
		Secondary: secondaryCfg,
	})
	fallbackKey := natCacheKeyForLegs(ifaceFingerprint(), resolvedPrimary, resolvedSecondaries)
	monitor := staticNetMonitor{fp: "eth0:172.16.0.6/30;def4=eth0/172.16.0.5;"}
	monitorKey := natCacheKeyForLegs(monitor.Fingerprint(), resolvedPrimary, resolvedSecondaries)

	cases := []struct {
		name            string
		netMonitor      link.NetMonitor
		disableNATCache bool
		setupStore      func() link.CacheStore
		wantHairpin     bool
	}{
		{
			name:       "netmon_no_hairpin_true_filters_same_ip_srflx",
			netMonitor: monitor,
			setupStore: func() link.CacheStore {
				store := newMemCacheStore()
				seedNatCache(t, store, map[string]natCacheEntry{
					monitorKey: {Class: natCacheCone, NoHairpin: true, UpdatedAt: time.Now().UnixNano()},
				})
				return store
			},
			wantHairpin: false,
		},
		{
			name:       "netmon_no_hairpin_false_keeps_same_ip_srflx",
			netMonitor: monitor,
			setupStore: func() link.CacheStore {
				store := newMemCacheStore()
				seedNatCache(t, store, map[string]natCacheEntry{
					monitorKey: {Class: natCacheCone, NoHairpin: false, UpdatedAt: time.Now().UnixNano()},
				})
				return store
			},
			wantHairpin: true,
		},
		{
			name:       "netmon_missing_entry_keeps_same_ip_srflx",
			netMonitor: monitor,
			setupStore: func() link.CacheStore {
				return newMemCacheStore()
			},
			wantHairpin: true,
		},
		{
			name:       "netmon_expired_entry_keeps_same_ip_srflx",
			netMonitor: monitor,
			setupStore: func() link.CacheStore {
				store := newMemCacheStore()
				seedNatCache(t, store, map[string]natCacheEntry{
					monitorKey: {Class: natCacheCone, NoHairpin: true, UpdatedAt: time.Now().Add(-(natCacheTTL + time.Second)).UnixNano()},
				})
				return store
			},
			wantHairpin: true,
		},
		{
			name:            "disable_nat_cache_ignores_no_hairpin_entry",
			netMonitor:      monitor,
			disableNATCache: true,
			setupStore: func() link.CacheStore {
				store := newMemCacheStore()
				seedNatCache(t, store, map[string]natCacheEntry{
					monitorKey: {Class: natCacheCone, NoHairpin: true, UpdatedAt: time.Now().UnixNano()},
				})
				return store
			},
			wantHairpin: true,
		},
		{
			name: "no_hairpin_true_filters_same_ip_srflx",
			setupStore: func() link.CacheStore {
				store := newMemCacheStore()
				seedNatCache(t, store, map[string]natCacheEntry{
					fallbackKey: {Class: natCacheCone, NoHairpin: true, UpdatedAt: time.Now().UnixNano()},
				})
				return store
			},
			wantHairpin: false,
		},
		{
			name: "no_hairpin_false_keeps_same_ip_srflx",
			setupStore: func() link.CacheStore {
				store := newMemCacheStore()
				seedNatCache(t, store, map[string]natCacheEntry{
					fallbackKey: {Class: natCacheCone, NoHairpin: false, UpdatedAt: time.Now().UnixNano()},
				})
				return store
			},
			wantHairpin: true,
		},
		{
			name: "missing_entry_keeps_same_ip_srflx",
			setupStore: func() link.CacheStore {
				return newMemCacheStore()
			},
			wantHairpin: true,
		},
		{
			name: "nil_cache_keeps_same_ip_srflx",
			setupStore: func() link.CacheStore {
				return nil
			},
			wantHairpin: true,
		},
		{
			name: "expired_entry_keeps_same_ip_srflx",
			setupStore: func() link.CacheStore {
				store := newMemCacheStore()
				seedNatCache(t, store, map[string]natCacheEntry{
					fallbackKey: {Class: natCacheCone, NoHairpin: true, UpdatedAt: time.Now().Add(-(natCacheTTL + time.Second)).UnixNano()},
				})
				return store
			},
			wantHairpin: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := NewProber(ProberConfig{
				StunPrimary:     primaryCfg,
				StunSecondary:   secondaryCfg,
				Cache:           tc.setupStore(),
				NetMonitor:      tc.netMonitor,
				DisableNATCache: tc.disableNATCache,
				HasPublicV6:     func() bool { return true },
			})
			got := p.SelectWANCandidates(context.Background(), nodeCands, true, callerSrflx)
			if containsCand(got, hairpinCand) != tc.wantHairpin {
				t.Fatalf("SelectWANCandidates hairpin present = %v, want %v (got=%+v)", !tc.wantHairpin, tc.wantHairpin, got)
			}
			if !containsCand(got, otherV4Cand) {
				t.Fatalf("SelectWANCandidates dropped non-hairpin IPv4 srflx: got=%+v", got)
			}
			if !containsCand(got, v6Cand) {
				t.Fatalf("SelectWANCandidates dropped IPv6 srflx: got=%+v", got)
			}
		})
	}
}

// TestNATCacheProberGatherNATPreservesNoHairpin verifies that Prober.GatherNAT
// probes live STUN servers (never skipping legs from the cache) and preserves
// an existing valid NoHairpin=true hint while refreshing the entry's timestamp,
// using NetMonitor.Fingerprint() when configured and falling back to
// ifaceFingerprint() when nil.
func TestNATCacheProberGatherNATPreservesNoHairpin(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		netMonitor link.NetMonitor
	}{
		{
			name:       "with_netmonitor",
			netMonitor: staticNetMonitor{fp: "eth0:172.16.0.6/30;def4=eth0/172.16.0.5;"},
		},
		{
			name:       "nil_netmonitor_fallback",
			netMonitor: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			primary := startCountingStun(t, 0)
			secondary := startCountingStun(t, 0)
			store := newMemCacheStore()
			fp := ifaceFingerprint()
			if tc.netMonitor != nil {
				fp = tc.netMonitor.Fingerprint()
			}
			resolvedPrimary, resolvedSecondaries := stun.ResolveLegs(stun.LegsConfig{
				Primary:   primary.addr.String(),
				Secondary: secondary.addr.String(),
			})
			key := natCacheKeyForLegs(fp, resolvedPrimary, resolvedSecondaries)
			oldTS := time.Now().Add(-30 * time.Second).UnixNano()
			seedNatCache(t, store, map[string]natCacheEntry{
				key: {Class: natCacheCone, NoHairpin: true, UpdatedAt: oldTS},
			})

			p := NewProber(ProberConfig{
				StunPrimary:   primary.addr.String(),
				StunSecondary: secondary.addr.String(),
				Cache:         store,
				NetMonitor:    tc.netMonitor,
				NewSocket:     func() (net.PacketConn, error) { return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}) },
			})
			if err := p.Init(context.Background()); err != nil {
				t.Fatalf("Prober.Init: %v", err)
			}
			defer p.Close()

			class, srflx, _ := p.GatherNAT(context.Background())
			if class != stun.NATCone || srflx == nil {
				t.Fatalf("GatherNAT = (%q, %+v); want (%q, non-nil)", class, srflx, stun.NATCone)
			}
			if primary.reqs.Load() == 0 || secondary.reqs.Load() == 0 {
				t.Fatalf("GatherNAT must probe both STUN legs live (primary=%d secondary=%d)",
					primary.reqs.Load(), secondary.reqs.Load())
			}

			e, ok := (&natCache{store: store}).get(key, time.Now())
			if !ok || e.Class != natCacheCone || !e.NoHairpin {
				t.Fatalf("natCache entry after GatherNAT = (%+v, %v); want Class=%q NoHairpin=true", e, ok, natCacheCone)
			}
			if e.UpdatedAt <= oldTS {
				t.Fatalf("natCache UpdatedAt = %d; want refreshed (> %d)", e.UpdatedAt, oldTS)
			}

			hairpinCand := link.Candidate{Type: "srflx", Host: srflx.Host, Port: srflx.Port + 1}
			otherCand := link.Candidate{Type: "srflx", Host: "198.51.100.9", Port: 50002}
			selected := p.SelectWANCandidates(context.Background(), []link.Candidate{hairpinCand, otherCand}, true, srflx)
			if len(selected) != 1 || selected[0].Host != otherCand.Host || selected[0].Port != otherCand.Port {
				t.Fatalf("SelectWANCandidates after GatherNAT = %+v; want only [%+v]", selected, otherCand)
			}
		})
	}
}
