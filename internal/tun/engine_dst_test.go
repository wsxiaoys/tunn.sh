package tun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/netip"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
)

// TestFakeIPPoolAndRealIPCachePBT runs 100 deterministic seeds × 200 steps
// comparing fakeIPPool and realIPCache against a reference LRU model, followed
// by a concurrent multi-goroutine race-stress phase.
func TestFakeIPPoolAndRealIPCachePBT(t *testing.T) {
	t.Parallel()

	const (
		numSeeds = 100
		numSteps = 200
	)

	prefixes := []netip.Prefix{
		netip.MustParsePrefix("198.18.0.0/29"), // 6 host IPs
		netip.MustParsePrefix("198.18.1.0/28"), // 14 host IPs
		netip.MustParsePrefix("198.19.0.0/27"), // 30 host IPs
	}

	for seed := int64(0); seed < numSeeds; seed++ {
		rng := rand.New(rand.NewSource(seed))

		prefix := prefixes[rng.Intn(len(prefixes))]
		netBytes := prefix.Addr().As4()
		netU := uint32(netBytes[0])<<24 | uint32(netBytes[1])<<16 | uint32(netBytes[2])<<8 | uint32(netBytes[3])
		hostBits := uint32(32 - prefix.Bits())
		bcastU := netU | ((uint32(1) << hostBits) - 1)

		// Pick DNS and local addresses (usually inside prefix, sometimes outside).
		dnsAddr := u32ToAddr4(netU + 1)
		localAddr := u32ToAddr4(netU + 2)
		if rng.Intn(4) == 0 {
			localAddr = netip.MustParseAddr("10.0.0.2")
		}

		usable := int(bcastU - netU - 1)
		if prefix.Contains(dnsAddr) {
			usable--
		}
		if localAddr != dnsAddr && prefix.Contains(localAddr) {
			usable--
		}

		// Deliberately choose small capacities including < usable, == usable, and > usable
		// to exercise both capacity-based LRU eviction and prefix wrap-around.
		capacity := 1 + rng.Intn(usable+3)
		maxActive := capacity
		if usable < maxActive {
			maxActive = usable
		}

		pool, err := newFakeIPPool(prefix, dnsAddr, localAddr, capacity)
		if err != nil {
			t.Fatalf("seed=%d newFakeIPPool(%s, cap=%d): %v", seed, prefix, capacity, err)
		}

		realCap := 2 + rng.Intn(6)
		realCache := newRealIPCache(realCap, 10*time.Minute)

		var fakeAllocs atomic.Uint64
		var dnsQueries atomic.Uint64
		handler := &dnsHandler{
			router:     exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			fakeIPs:    pool,
			realIPs:    realCache,
			exitActive: func() bool { return true },
			queries:    &dnsQueries,
			fakeAllocs: &fakeAllocs,
		}

		// Reference LRU oracle for fakeIPPool.
		modelByDomain := make(map[string]netip.Addr)
		modelByIP := make(map[netip.Addr]string)
		var lruOrder []string // index 0 = MRU, len-1 = LRU

		touchModel := func(dom string) {
			for i, d := range lruOrder {
				if d == dom {
					copy(lruOrder[1:i+1], lruOrder[0:i])
					lruOrder[0] = dom
					return
				}
			}
			lruOrder = append([]string{dom}, lruOrder...)
		}

		// Reference model for realIPCache (non-expiring TTL within test).
		realModel := make(map[netip.Addr]string)
		var realLRU []netip.Addr
		touchRealModel := func(ip netip.Addr) {
			for i, a := range realLRU {
				if a == ip {
					copy(realLRU[1:i+1], realLRU[0:i])
					realLRU[0] = ip
					return
				}
			}
			realLRU = append([]netip.Addr{ip}, realLRU...)
		}

		domainCount := maxActive*2 + 4
		domains := make([]string, domainCount)
		for i := range domains {
			domains[i] = fmt.Sprintf("host-%d.example.com", i)
		}
		realIPUniverse := []netip.Addr{
			netip.MustParseAddr("93.184.216.34"),
			netip.MustParseAddr("1.1.1.1"),
			netip.MustParseAddr("8.8.8.8"),
			netip.MustParseAddr("203.0.113.10"),
			netip.MustParseAddr("198.51.100.20"),
			netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
			netip.MustParseAddr("::ffff:93.184.216.34"), // IPv4-mapped IPv6
			netip.MustParseAddr("::ffff:1.1.1.1"),
		}

		var prevFakeAllocs uint64

		for step := 0; step < numSteps; step++ {
			op := rng.Intn(10)
			switch {
			case op < 4:
				// Allocate domain (with random casing / trailing dot / whitespace).
				base := domains[rng.Intn(len(domains))]
				rawDom := base
				switch rng.Intn(4) {
				case 1:
					rawDom = strings.ToUpper(base)
				case 2:
					rawDom = base + "."
				case 3:
					rawDom = " " + strings.ToUpper(base) + ".. "
				}

				ip, ok := pool.Allocate(rawDom)
				if !ok || !ip.IsValid() {
					t.Fatalf("seed=%d step=%d Allocate(%q) failed", seed, step, rawDom)
				}
				if ip == dnsAddr || ip == localAddr || ip == u32ToAddr4(netU) || ip == u32ToAddr4(bcastU) {
					t.Fatalf("seed=%d step=%d Allocate(%q) returned reserved IP %v", seed, step, rawDom, ip)
				}
				if !pool.Contains(ip) {
					t.Fatalf("seed=%d step=%d pool.Contains(%v) = false", seed, step, ip)
				}

				if existingIP, exists := modelByDomain[base]; exists {
					if ip != existingIP {
						t.Fatalf("seed=%d step=%d active domain %q changed IP from %v to %v", seed, step, base, existingIP, ip)
					}
					touchModel(base)
				} else {
					if len(modelByDomain) >= maxActive {
						// Must evict LRU tail and reuse its IP.
						evictedDom := lruOrder[len(lruOrder)-1]
						evictedIP := modelByDomain[evictedDom]
						lruOrder = lruOrder[:len(lruOrder)-1]
						delete(modelByDomain, evictedDom)
						delete(modelByIP, evictedIP)

						if ip != evictedIP {
							t.Fatalf("seed=%d step=%d expected LRU eviction reuse of %v (from %q), got %v", seed, step, evictedIP, evictedDom, ip)
						}
					} else {
						// Must not collide with any active domain's IP.
						if otherDom, collided := modelByIP[ip]; collided {
							t.Fatalf("seed=%d step=%d IP collision: %v allocated to %q while active for %q", seed, step, ip, base, otherDom)
						}
					}
					modelByDomain[base] = ip
					modelByIP[ip] = base
					touchModel(base)
				}

				// Immediately verify LookupIP returns the newly bound domain, never an old evicted domain.
				gotDom, found := pool.LookupIP(ip)
				if !found || gotDom != base {
					t.Fatalf("seed=%d step=%d LookupIP(%v) = (%q, %v), want (%q, true)", seed, step, ip, gotDom, found, base)
				}

			case op < 6:
				// LookupIP on allocated, reserved, or unallocated IP.
				var queryIP netip.Addr
				switch rng.Intn(4) {
				case 0:
					queryIP = dnsAddr
				case 1:
					queryIP = localAddr
				case 2:
					queryIP = u32ToAddr4(netU + 1 + uint32(rng.Intn(int(bcastU-netU))))
				default:
					if len(lruOrder) > 0 {
						queryIP = modelByDomain[lruOrder[rng.Intn(len(lruOrder))]]
					} else {
						queryIP = u32ToAddr4(netU + 1)
					}
				}

				gotDom, gotOK := pool.LookupIP(queryIP)
				wantDom, wantOK := modelByIP[queryIP.Unmap()]
				if gotOK != wantOK || gotDom != wantDom {
					t.Fatalf("seed=%d step=%d LookupIP(%v) = (%q, %v), want (%q, %v)", seed, step, queryIP, gotDom, gotOK, wantDom, wantOK)
				}
				if gotOK {
					touchModel(gotDom)
				}

			case op < 8:
				// realIPCache Put / Lookup.
				ip := realIPUniverse[rng.Intn(len(realIPUniverse))]
				unmapped := ip.Unmap()
				if rng.Intn(2) == 0 {
					dom := domains[rng.Intn(len(domains))]
					realCache.Put(ip, dom)
					if _, exists := realModel[unmapped]; !exists && len(realModel) >= realCap {
						evicted := realLRU[len(realLRU)-1]
						realLRU = realLRU[:len(realLRU)-1]
						delete(realModel, evicted)
					}
					realModel[unmapped] = dom
					touchRealModel(unmapped)
				} else {
					gotDom, gotOK := realCache.Lookup(ip)
					wantDom, wantOK := realModel[unmapped]
					if gotOK != wantOK || gotDom != wantDom {
						t.Fatalf("seed=%d step=%d realIPCache.Lookup(%v) = (%q, %v), want (%q, %v)", seed, step, ip, gotDom, gotOK, wantDom, wantOK)
					}
					if gotOK {
						touchRealModel(unmapped)
					}
				}

			case op == 8:
				// DNS HandleQuery path to verify FakeIPAlloc monotonicity.
				dom := domains[rng.Intn(len(domains))]
				qtype := dnsmessage.TypeA
				if rng.Intn(3) == 0 {
					qtype = dnsmessage.TypeAAAA
				}
				raw := buildDNSQuery(t, dom, qtype)
				resp, err := handler.HandleQuery(context.Background(), raw, false)
				if err != nil {
					t.Fatalf("seed=%d step=%d HandleQuery(%s): %v", seed, step, dom, err)
				}
				var msg dnsmessage.Message
				if err := msg.Unpack(resp); err != nil {
					t.Fatalf("seed=%d step=%d unpack DNS response: %v", seed, step, err)
				}
				curAllocs := fakeAllocs.Load()
				if curAllocs < prevFakeAllocs {
					t.Fatalf("seed=%d step=%d FakeIPAlloc regressed: %d < %d", seed, step, curAllocs, prevFakeAllocs)
				}
				if qtype == dnsmessage.TypeA {
					if curAllocs != prevFakeAllocs+1 {
						t.Fatalf("seed=%d step=%d FakeIPAlloc = %d, want %d", seed, step, curAllocs, prevFakeAllocs+1)
					}
					if len(msg.Answers) != 1 {
						t.Fatalf("seed=%d step=%d TypeA answers = %d, want 1", seed, step, len(msg.Answers))
					}
					ar := msg.Answers[0].Body.(*dnsmessage.AResource)
					ip := netip.AddrFrom4(ar.A)
					// Sync model with HandleQuery's Allocate call.
					if existingIP, exists := modelByDomain[dom]; exists {
						if ip != existingIP {
							t.Fatalf("seed=%d step=%d HandleQuery changed active domain %q IP %v -> %v", seed, step, dom, existingIP, ip)
						}
						touchModel(dom)
					} else {
						if len(modelByDomain) >= maxActive {
							evictedDom := lruOrder[len(lruOrder)-1]
							evictedIP := modelByDomain[evictedDom]
							lruOrder = lruOrder[:len(lruOrder)-1]
							delete(modelByDomain, evictedDom)
							delete(modelByIP, evictedIP)
							if ip != evictedIP {
								t.Fatalf("seed=%d step=%d HandleQuery expected evicted IP %v, got %v", seed, step, evictedIP, ip)
							}
						}
						modelByDomain[dom] = ip
						modelByIP[ip] = dom
						touchModel(dom)
					}
				}
				prevFakeAllocs = curAllocs

			default:
				// Empty / invalid domain allocation must fail safely.
				if ip, ok := pool.Allocate(" ... "); ok || ip.IsValid() {
					t.Fatalf("seed=%d step=%d Allocate(empty) = (%v, %v), want invalid/false", seed, step, ip, ok)
				}
			}

			// Structural invariants on every step.
			pool.mu.Lock()
			byDomLen := len(pool.byDomain)
			byIPLen := len(pool.byIP)
			lruLen := pool.lru.Len()
			pool.mu.Unlock()
			if byDomLen != byIPLen || byDomLen != lruLen || byDomLen != len(modelByDomain) || byDomLen > maxActive {
				t.Fatalf("seed=%d step=%d pool invariant broken: byDomain=%d byIP=%d lru=%d model=%d max=%d",
					seed, step, byDomLen, byIPLen, lruLen, len(modelByDomain), maxActive)
			}

			realCache.mu.Lock()
			rMapLen := len(realCache.byIP)
			rLRULen := realCache.lru.Len()
			realCache.mu.Unlock()
			if rMapLen != rLRULen || rMapLen > realCap {
				t.Fatalf("seed=%d step=%d realIPCache invariant broken: byIP=%d lru=%d cap=%d",
					seed, step, rMapLen, rLRULen, realCap)
			}
		}
	}

	// Concurrent stress phase under -race (including realIPCache TTL expiry).
	concPool, err := newFakeIPPool(
		netip.MustParsePrefix("198.18.0.0/28"),
		netip.MustParseAddr("198.18.0.1"),
		netip.MustParseAddr("198.18.0.2"),
		6,
	)
	if err != nil {
		t.Fatalf("concurrent newFakeIPPool: %v", err)
	}
	concReal := newRealIPCache(6, 10*time.Millisecond)
	var concAllocs atomic.Uint64
	concHandler := &dnsHandler{
		router:     exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		fakeIPs:    concPool,
		realIPs:    concReal,
		exitActive: func() bool { return true },
		fakeAllocs: &concAllocs,
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(1000 + g)))
			var lastAlloc uint64
			for i := 0; i < 200; i++ {
				dom := fmt.Sprintf("conc-%d.example.com", rng.Intn(16))
				switch rng.Intn(5) {
				case 0:
					ip, ok := concPool.Allocate(dom)
					if ok && !concPool.Contains(ip) {
						t.Errorf("concurrent Allocate returned non-contained IP %v", ip)
					}
				case 1:
					ip := netip.AddrFrom4([4]byte{198, 18, 0, byte(1 + rng.Intn(14))})
					_, _ = concPool.LookupIP(ip)
				case 2:
					ip := netip.AddrFrom4([4]byte{203, 0, 113, byte(1 + rng.Intn(12))})
					concReal.Put(ip, dom)
				case 3:
					ip := netip.AddrFrom4([4]byte{203, 0, 113, byte(1 + rng.Intn(12))})
					_, _ = concReal.Lookup(ip)
				case 4:
					raw := buildDNSQuery(t, dom, dnsmessage.TypeA)
					_, _ = concHandler.HandleQuery(context.Background(), raw, false)
					cur := concAllocs.Load()
					if cur < lastAlloc {
						t.Errorf("concurrent FakeIPAlloc regressed: %d < %d", cur, lastAlloc)
					}
					lastAlloc = cur
				}
			}
		}()
	}
	wg.Wait()

	// Verify bijection and capacity invariants after concurrent stress.
	concPool.mu.Lock()
	if len(concPool.byDomain) != len(concPool.byIP) || len(concPool.byDomain) != concPool.lru.Len() || len(concPool.byDomain) > 6 {
		t.Fatalf("post-concurrent pool sizes inconsistent: byDomain=%d byIP=%d lru=%d",
			len(concPool.byDomain), len(concPool.byIP), concPool.lru.Len())
	}
	for dom, elem := range concPool.byDomain {
		ent := elem.Value.(*fakeIPEntry)
		if ent.domain != dom {
			t.Fatalf("byDomain[%q] points to entry with domain %q", dom, ent.domain)
		}
		if byIPElem, ok := concPool.byIP[ent.ip]; !ok || byIPElem != elem {
			t.Fatalf("byIP[%v] does not match byDomain[%q]", ent.ip, dom)
		}
	}
	concPool.mu.Unlock()

	concReal.mu.Lock()
	if len(concReal.byIP) != concReal.lru.Len() || len(concReal.byIP) > 6 {
		t.Fatalf("post-concurrent realIPCache sizes inconsistent: byIP=%d lru=%d",
			len(concReal.byIP), concReal.lru.Len())
	}
	concReal.mu.Unlock()

	// Verify realIPCache TTL expiration reclaims both map and LRU list entries.
	synctest.Test(t, func(t *testing.T) {
		expCache := newRealIPCache(4, 15*time.Millisecond)
		expIP := netip.MustParseAddr("198.51.100.77")
		expCache.Put(expIP, "expire.example.com")
		if dom, ok := expCache.Lookup(expIP); !ok || dom != "expire.example.com" {
			t.Fatalf("expected fresh realIPCache hit, got (%q, %v)", dom, ok)
		}
		time.Sleep(25 * time.Millisecond)
		if dom, ok := expCache.Lookup(expIP); ok || dom != "" {
			t.Fatalf("expected expired realIPCache miss, got (%q, %v)", dom, ok)
		}
		expCache.mu.Lock()
		if len(expCache.byIP) != 0 || expCache.lru.Len() != 0 {
			t.Fatalf("expired entry not reclaimed: byIP=%d lru=%d", len(expCache.byIP), expCache.lru.Len())
		}
		expCache.mu.Unlock()
	})
}

// dstExitDialer is a controllable ExitDialer for Engine stateful DST.
// It supports dynamic SelectedNode/RemoteIP, fast echo, hanging dials that
// respect ctx.Done(), immediate errors, and target recording for bypass
// isolation assertions.
type dstExitDialer struct {
	mu           sync.Mutex
	selectedNode string
	remoteIP     netip.Addr
	tcpTargets   []string
	udpTargets   []exit.TargetAddr
	rngMu        sync.Mutex
	rng          *rand.Rand
	forceHangTCP atomic.Bool
	forceHangUDP atomic.Bool
}

func newDSTExitDialer(seed int64) *dstExitDialer {
	return &dstExitDialer{
		selectedNode: "exit-dst",
		rng:          rand.New(rand.NewSource(seed ^ 0x5a5a5a5a)),
	}
}

func (d *dstExitDialer) SelectedNode() exit.ExitNode {
	d.mu.Lock()
	name := d.selectedNode
	d.mu.Unlock()
	return exit.ExitNode{Name: name}
}

func (d *dstExitDialer) SetSelectedNode(name string) {
	d.mu.Lock()
	d.selectedNode = name
	d.mu.Unlock()
}

func (d *dstExitDialer) RemoteIP() netip.Addr {
	d.mu.Lock()
	ip := d.remoteIP
	d.mu.Unlock()
	return ip
}

func (d *dstExitDialer) SetRemoteIP(ip netip.Addr) {
	d.mu.Lock()
	d.remoteIP = ip
	d.mu.Unlock()
}

func (d *dstExitDialer) nextOutcome() int {
	d.rngMu.Lock()
	v := d.rng.Intn(10)
	d.rngMu.Unlock()
	return v
}

func (d *dstExitDialer) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	d.mu.Lock()
	d.tcpTargets = append(d.tcpTargets, host)
	sel := d.selectedNode
	d.mu.Unlock()

	if sel == "" {
		return nil, exit.ErrNoExitNode
	}

	// Port 9999 or forceHangTCP explicitly tests hanging dialers cancelled by Engine.Close().
	if port == 9999 || d.forceHangTCP.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	switch d.nextOutcome() {
	case 0, 1:
		// Immediate dial failure / RST.
		return nil, errors.New("dst simulated tcp dial error")
	case 2:
		// Slow dial that respects ctx.Done().
		t := time.NewTimer(15 * time.Millisecond)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	case 3:
		// Simulate race where exit node disappears mid-dial.
		return nil, exit.ErrNoExitNode
	}

	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		_, _ = io.Copy(c2, c2)
	}()
	return c1, nil
}

func (d *dstExitDialer) OpenUDP(ctx context.Context) (exit.ExitUDPSession, error) {
	if d.forceHangUDP.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	d.mu.Lock()
	sel := d.selectedNode
	d.mu.Unlock()
	if sel == "" {
		return nil, exit.ErrNoExitNode
	}
	if d.nextOutcome() == 0 {
		return nil, errors.New("dst simulated udp open error")
	}
	return &dstExitUDPSession{
		parent: d,
		ch:     make(chan udpPacket, 32),
		closed: make(chan struct{}),
	}, nil
}

type dstExitUDPSession struct {
	parent    *dstExitDialer
	ch        chan udpPacket
	closed    chan struct{}
	closeOnce sync.Once
}

func (s *dstExitUDPSession) ID() uint16 { return 1 }

func (s *dstExitUDPSession) SendTarget(target exit.TargetAddr, payload []byte) error {
	s.parent.mu.Lock()
	s.parent.udpTargets = append(s.parent.udpTargets, target)
	s.parent.mu.Unlock()

	reply := append([]byte("ex:"), payload...)
	select {
	case <-s.closed:
		return io.ErrClosedPipe
	case s.ch <- udpPacket{target: target, payload: reply}:
		return nil
	default:
		return nil
	}
}

func (s *dstExitUDPSession) Receive(ctx context.Context) (exit.TargetAddr, []byte, error) {
	select {
	case <-ctx.Done():
		return exit.TargetAddr{}, nil, ctx.Err()
	case <-s.closed:
		return exit.TargetAddr{}, nil, io.EOF
	case pkt := <-s.ch:
		return pkt.target, pkt.payload, nil
	}
}

func (s *dstExitUDPSession) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

// findLeakedTUNGoroutines inspects runtime.Stack for any goroutines still
// executing inside internal/tun's Engine, tunLinkEndpoint, or dnsHandler.
func findLeakedTUNGoroutines() []string {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	stacks := strings.Split(string(buf[:n]), "\n\n")
	var leaked []string
	for _, st := range stacks {
		if strings.Contains(st, "TestEngineStatefulDST") || strings.Contains(st, "findLeakedTUNGoroutines") {
			continue
		}
		if strings.Contains(st, "internal/tun.(*Engine).") ||
			strings.Contains(st, "internal/tun.(*tunLinkEndpoint).") ||
			strings.Contains(st, "internal/tun.(*dnsHandler).") {
			leaked = append(leaked, st)
		}
	}
	return leaked
}

// TestEngineStatefulDST runs 20 deterministic seeds × ~60 randomized steps
// against a live Engine + in-memory pipeTUN stack under -race, verifying clean
// shutdown, zero counter/session/goroutine leaks, and bypass/routing isolation.
func TestEngineStatefulDST(t *testing.T) {
	// Not t.Parallel() so runtime.Stack goroutine leak checks only observe
	// this test's Engine instances without cross-test interference.

	const (
		numSeeds = 20
		numSteps = 60
	)

	// Shared local direct TCP echo server for direct-IP TCP actions.
	tcpLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen direct TCP echo: %v", err)
	}
	defer tcpLn.Close()
	directTCPPort := uint16(tcpLn.Addr().(*net.TCPAddr).Port)
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()

	// Shared local direct UDP echo server for direct-IP UDP actions.
	udpPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen direct UDP echo: %v", err)
	}
	defer udpPC.Close()
	directUDPPort := uint16(udpPC.LocalAddr().(*net.UDPAddr).Port)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := udpPC.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = udpPC.WriteTo(buf[:n], addr)
		}
	}()

	// Shared mock upstream DNS server for ActionDirect DNS queries.
	upstreamAddr, _ := startMockUpstreamDNS(t, [4]byte{127, 0, 0, 1})

	// Dedicated bypass IP (public TEST-NET-2 address that ModeAll would
	// otherwise route via ActionExit).
	alwaysBypassIP := netip.MustParseAddr("198.51.100.200")
	remoteBypassIP := netip.MustParseAddr("198.51.100.201")

	exitDomains := []string{
		"a.example.com", "b.example.com", "c.example.com", "d.example.com",
		"e.example.com", "f.example.com", "g.example.com", "h.example.com",
		"i.example.com", "j.example.com", "k.example.com", "l.example.com",
	}
	nodeDomains := []string{
		"alpha.tunn", "beta.tunn", "gamma.tunn",
	}
	directDomains := []string{
		"stun.cloudflare.com", "stun.l.google.com",
	}

	for seed := int64(0); seed < numSeeds; seed++ {
		rng := rand.New(rand.NewSource(seed))
		exitMock := newDSTExitDialer(seed)
		exitMock.SetRemoteIP(remoteBypassIP)

		nodeRNGMu := sync.Mutex{}
		nodeRNG := rand.New(rand.NewSource(seed ^ 0x1337))

		h := newTestHarness(t, Config{
			UpstreamDNS:    upstreamAddr,
			Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:           exitMock,
			FakeIPPoolSize: 8, // Small pool to force LRU eviction & reuse
			MaxInFlightTCP: 16,
			MaxInFlightUDP: 8,
			UDPIdleTimeout: 80 * time.Millisecond, // Fast idle expiry
			DialNode: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
				if port == 9999 {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				nodeRNGMu.Lock()
				r := nodeRNG.Intn(8)
				nodeRNGMu.Unlock()
				if r == 0 {
					return nil, errors.New("dst simulated node dial error")
				}
				c1, c2 := net.Pipe()
				go func() {
					defer c2.Close()
					_, _ = io.Copy(c2, c2)
				}()
				return c1, nil
			},
		})
		// Detach the engine from harness cleanup before any client goroutine
		// starts: this seed closes and inspects the engine explicitly, and if
		// Close() wedges the timeout branch below must fail at the budget
		// instead of unwinding into t.Cleanup(h.Close) and blocking forever
		// on e.closeOnce.Do.
		eng := h.engine
		h.engine = nil

		// Register alwaysBypassIP before sending any traffic to it.
		eng.AddBypassIP(alwaysBypassIP)
		if !eng.IsBypassIP(alwaysBypassIP) {
			t.Fatalf("seed=%d IsBypassIP(%v) = false", seed, alwaysBypassIP)
		}
		if !eng.IsBypassIP(remoteBypassIP) {
			t.Fatalf("seed=%d IsBypassIP(remoteBypassIP %v) = false", seed, remoteBypassIP)
		}

		var (
			mu           sync.Mutex
			knownFakeIPs []netip.Addr
			openTCP      []io.Closer
			udpSockets   []io.Closer
			coneSockets  []net.PacketConn
			clientWG     sync.WaitGroup
		)

		// Create 2 shared unconnected UDP sockets to stress Cone NAT session
		// reuse across multiple destinations (Fake-IPs, direct IPs, exit IPs).
		for i := 0; i < 2; i++ {
			cs := h.listenClientUDP4(t)
			coneSockets = append(coneSockets, cs)
		}

		recordFakeIP := func(ip netip.Addr) {
			mu.Lock()
			knownFakeIPs = append(knownFakeIPs, ip)
			if len(knownFakeIPs) > 24 {
				knownFakeIPs = knownFakeIPs[len(knownFakeIPs)-24:]
			}
			mu.Unlock()
		}
		pickFakeIP := func() (netip.Addr, bool) {
			mu.Lock()
			defer mu.Unlock()
			if len(knownFakeIPs) == 0 {
				return netip.Addr{}, false
			}
			return knownFakeIPs[rng.Intn(len(knownFakeIPs))], true
		}

		// Pre-seed a couple of Fake-IPs so early TCP/UDP steps have targets.
		for _, dom := range []string{exitDomains[0], nodeDomains[0]} {
			msg := h.queryDNSUDP(t, dom, dnsmessage.TypeA)
			if len(msg.Answers) == 1 {
				if ar, ok := msg.Answers[0].Body.(*dnsmessage.AResource); ok {
					recordFakeIP(netip.AddrFrom4(ar.A))
				}
			}
		}

		var prevStats Stats

		for step := 0; step < numSteps; step++ {
			// Check counter monotonicity.
			st := eng.Stats()
			if st.TotalTCP < prevStats.TotalTCP ||
				st.TotalUDP < prevStats.TotalUDP ||
				st.DNSQueries < prevStats.DNSQueries ||
				st.FakeIPAlloc < prevStats.FakeIPAlloc {
				t.Fatalf("seed=%d step=%d stats regressed: prev=%+v cur=%+v", seed, step, prevStats, st)
			}
			prevStats = st

			action := rng.Intn(100)
			switch {
			case action < 25:
				// DNS query (UDP or TCP) for exit, node, or direct domain.
				var dom string
				switch rng.Intn(3) {
				case 0:
					dom = exitDomains[rng.Intn(len(exitDomains))]
				case 1:
					dom = nodeDomains[rng.Intn(len(nodeDomains))]
				default:
					dom = directDomains[rng.Intn(len(directDomains))]
				}
				qtype := dnsmessage.TypeA
				if rng.Intn(5) == 0 {
					qtype = dnsmessage.TypeAAAA
				}
				overTCP := rng.Intn(4) == 0
				runAsync := rng.Intn(2) == 0
				doDNS := func(dom string, qtype dnsmessage.Type, overTCP bool) {
					if overTCP {
						ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
						defer cancel()
						conn, err := h.dialTCP(ctx, DefaultDNSAddr, 53)
						if err != nil {
							return
						}
						defer conn.Close()
						_ = conn.SetDeadline(time.Now().Add(300 * time.Millisecond))
						raw := buildDNSQuery(t, dom, qtype)
						if err := writeDNSMessageTCP(conn, raw); err != nil {
							return
						}
						resp, err := readDNSMessageTCP(conn)
						if err != nil {
							return
						}
						var msg dnsmessage.Message
						if err := msg.Unpack(resp); err == nil && len(msg.Answers) == 1 {
							if ar, ok := msg.Answers[0].Body.(*dnsmessage.AResource); ok {
								ip := netip.AddrFrom4(ar.A)
								if eng.fakeIPs.Contains(ip) {
									recordFakeIP(ip)
								}
							}
						}
						return
					}

					conn, err := h.dialUDP(DefaultDNSAddr, 53)
					if err != nil {
						return
					}
					defer conn.Close()
					_ = conn.SetDeadline(time.Now().Add(300 * time.Millisecond))
					raw := buildDNSQuery(t, dom, qtype)
					if _, err := conn.Write(raw); err != nil {
						return
					}
					buf := make([]byte, 2048)
					n, err := conn.Read(buf)
					if err != nil {
						return
					}
					var msg dnsmessage.Message
					if err := msg.Unpack(buf[:n]); err == nil && len(msg.Answers) == 1 {
						if ar, ok := msg.Answers[0].Body.(*dnsmessage.AResource); ok {
							ip := netip.AddrFrom4(ar.A)
							if eng.fakeIPs.Contains(ip) {
								recordFakeIP(ip)
							}
						}
					}
				}
				if runAsync {
					clientWG.Add(1)
					go func() {
						defer clientWG.Done()
						doDNS(dom, qtype, overTCP)
					}()
				} else {
					doDNS(dom, qtype, overTCP)
				}

			case action < 55:
				// TCP connection to Fake-IP, direct loopback IP, or bypass IP.
				var dstIP netip.Addr
				var dstPort uint16
				keepOpen := rng.Intn(3) == 0

				switch rng.Intn(5) {
				case 0, 1:
					if fip, ok := pickFakeIP(); ok {
						dstIP = fip
						dstPort = 8080
						if rng.Intn(6) == 0 {
							dstPort = 9999 // hanging dialer
						}
					} else {
						dstIP = netip.MustParseAddr("127.0.0.1")
						dstPort = directTCPPort
					}
				case 2:
					dstIP = netip.MustParseAddr("127.0.0.1")
					dstPort = directTCPPort
				case 3:
					// Bypass IP: must never route through exitMock.
					dstIP = alwaysBypassIP
					dstPort = 443
				default:
					// Unmapped Fake-IP or public exit IP.
					dstIP = netip.MustParseAddr("203.0.113.50")
					dstPort = 443
				}

				runAsync := dstPort == 9999 || dstIP == alwaysBypassIP || rng.Intn(2) == 0
				doTCP := func(dstIP netip.Addr, dstPort uint16, keepOpen bool) {
					ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
					defer cancel()
					c, err := h.dialTCP(ctx, dstIP, dstPort)
					if err != nil {
						return
					}
					_ = c.SetDeadline(time.Now().Add(150 * time.Millisecond))
					if dstPort == 8080 {
						_, _ = c.Write([]byte("GET / HTTP/1.1\r\nHost: alpha.tunn:8080\r\nConnection: keep-alive\r\n\r\n"))
					} else {
						_, _ = c.Write([]byte("ping-tcp"))
					}
					buf := make([]byte, 64)
					_, _ = c.Read(buf)
					if keepOpen {
						mu.Lock()
						openTCP = append(openTCP, c)
						mu.Unlock()
						return
					}
					_ = c.Close()
				}
				if runAsync {
					clientWG.Add(1)
					go func() {
						defer clientWG.Done()
						doTCP(dstIP, dstPort, keepOpen)
					}()
				} else {
					doTCP(dstIP, dstPort, keepOpen)
				}

			case action < 80:
				// UDP flow to Fake-IP, direct loopback IP, bypass IP, or public exit IP.
				var dstIP netip.Addr
				var dstPort uint16
				switch rng.Intn(5) {
				case 0, 1:
					if fip, ok := pickFakeIP(); ok {
						dstIP = fip
						dstPort = 443
					} else {
						dstIP = netip.MustParseAddr("127.0.0.1")
						dstPort = directUDPPort
					}
				case 2:
					dstIP = netip.MustParseAddr("127.0.0.1")
					dstPort = directUDPPort
				case 3:
					// Bypass IP: must never route through exitMock.
					dstIP = alwaysBypassIP
					dstPort = 5000
				default:
					dstIP = netip.MustParseAddr("203.0.113.60")
					dstPort = 5000
				}

				useCone := rng.Intn(2) == 0 && len(coneSockets) > 0
				coneIdx := rng.Intn(len(coneSockets))
				clientWG.Add(1)
				go func(dstIP netip.Addr, dstPort uint16, useCone bool, coneIdx int) {
					defer clientWG.Done()
					if useCone {
						cs := coneSockets[coneIdx]
						_ = cs.SetWriteDeadline(time.Now().Add(80 * time.Millisecond))
						_, _ = cs.WriteTo([]byte("cone-udp"), net.UDPAddrFromAddrPort(netip.AddrPortFrom(dstIP, dstPort)))
						return
					}
					u, err := h.dialUDP(dstIP, dstPort)
					if err != nil {
						return
					}
					mu.Lock()
					udpSockets = append(udpSockets, u)
					mu.Unlock()
					_ = u.SetDeadline(time.Now().Add(80 * time.Millisecond))
					_, _ = u.Write([]byte("ping-udp"))
					buf := make([]byte, 64)
					_, _ = u.Read(buf)
				}(dstIP, dstPort, useCone, coneIdx)

			case action < 90:
				// Mid-flight dynamic control-plane mutations.
				switch rng.Intn(4) {
				case 0:
					// Toggle route policy.
					policies := []exitroute.Policy{
						{Mode: exitroute.ModeAll},
						{Mode: exitroute.ModeBypass, Code: 86},
						{Mode: exitroute.ModeOnly, Code: 86},
					}
					eng.SetRoutePolicy(policies[rng.Intn(len(policies))])
				case 1:
					// Mutate rewrite hosts while ActionNode flows may be active.
					sets := [][]string{
						{"alpha.tunn:8080"},
						{"alpha.tunn:8080", "beta.tunn:8080"},
						{"gamma.tunn:8080"},
						nil,
					}
					eng.SetRewriteHosts(sets[rng.Intn(len(sets))])
				case 2:
					// Dynamically add another bypass IP.
					dynIP := netip.AddrFrom4([4]byte{198, 51, 100, byte(210 + rng.Intn(10))})
					eng.AddBypassIP(dynIP)
				case 3:
					// Toggle exit node active/inactive to test ErrNoExitNode downgrade.
					if rng.Intn(2) == 0 {
						exitMock.SetSelectedNode("")
					} else {
						exitMock.SetSelectedNode("exit-dst")
					}
				}

			default:
				// Close a subset of open client sockets or pause briefly for UDP idle expiry.
				if rng.Intn(3) == 0 {
					runtime.Gosched()
				}
				mu.Lock()
				if len(openTCP) > 0 {
					idx := rng.Intn(len(openTCP))
					cl := openTCP[idx]
					openTCP = append(openTCP[:idx], openTCP[idx+1:]...)
					mu.Unlock()
					_ = cl.Close()
				} else {
					mu.Unlock()
				}
			}
		}

		// Explicitly kick off a hanging exit TCP dial AND a hanging exit OpenUDP
		// right before Engine.Close() to prove Engine.Close() never deadlocks on
		// hanging dialers or UDP session openers.
		exitMock.SetSelectedNode("exit-dst")
		eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeAll})
		exitMock.forceHangTCP.Store(true)
		exitMock.forceHangUDP.Store(true)
		clientWG.Add(2)
		go func() {
			defer clientWG.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			c, err := h.dialTCP(ctx, netip.MustParseAddr("203.0.113.99"), 9999)
			if err == nil {
				_ = c.Close()
			}
		}()
		go func() {
			defer clientWG.Done()
			u, err := h.dialUDP(netip.MustParseAddr("203.0.113.98"), 9998)
			if err == nil {
				_, _ = u.Write([]byte("hang-udp"))
				mu.Lock()
				udpSockets = append(udpSockets, u)
				mu.Unlock()
			}
		}()
		// Yield so packets can enter serveTCP / runExitUDPSession.
		runtime.Gosched()

		// Invariant 1: Engine.Close() MUST return promptly even with hanging
		// dialers and active client TCP/UDP flows. Allow enough headroom for
		// -race overhead and contended CI runners, while still failing fast
		// with a full goroutine dump if teardown actually deadlocks. eng was
		// detached from harness cleanup above, so a wedged Close() fails
		// here at the budget instead of hanging t.Cleanup.
		const closeBudget = 15 * time.Second
		closeDone := make(chan struct{})
		go func() {
			_ = eng.Close()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(closeBudget):
			var buf strings.Builder
			_ = pprof.Lookup("goroutine").WriteTo(&buf, 2)
			t.Fatalf("seed=%d Engine.Close() deadlocked / timed out after %v\n%s", seed, closeBudget, buf.String())
		}

		// Close client-side resources so client goroutines finish cleanly.
		mu.Lock()
		for _, c := range openTCP {
			_ = c.Close()
		}
		for _, u := range udpSockets {
			_ = u.Close()
		}
		mu.Unlock()
		h.Close()
		clientWG.Wait()

		// Invariant 2: Zero counter & internal map/semaphore leaks.
		finalStats := eng.Stats()
		if finalStats.ActiveTCP != 0 {
			t.Fatalf("seed=%d ActiveTCP = %d after Close, want 0", seed, finalStats.ActiveTCP)
		}
		if finalStats.ActiveUDP != 0 {
			t.Fatalf("seed=%d ActiveUDP = %d after Close, want 0", seed, finalStats.ActiveUDP)
		}
		eng.udpMu.Lock()
		directLen := len(eng.directUDPSessions)
		exitLen := len(eng.exitUDPSessions)
		eng.udpMu.Unlock()
		if directLen != 0 || exitLen != 0 {
			t.Fatalf("seed=%d UDP session maps not empty after Close: direct=%d exit=%d", seed, directLen, exitLen)
		}
		eng.rewriteMu.Lock()
		nodeConnsLen := len(eng.nodeConns)
		eng.rewriteMu.Unlock()
		if nodeConnsLen != 0 {
			t.Fatalf("seed=%d nodeConns not empty after Close: %d", seed, nodeConnsLen)
		}
		if len(eng.tcpSem) != 0 || len(eng.udpSem) != 0 || len(eng.dnsSem) != 0 {
			t.Fatalf("seed=%d semaphore leak after Close: tcp=%d udp=%d dns=%d",
				seed, len(eng.tcpSem), len(eng.udpSem), len(eng.dnsSem))
		}

		// Invariant 3: Zero leaked internal/tun goroutines. Engine.Close
		// cancels the session context, which can spawn context.AfterFunc
		// cleanup goroutines (e.g. runDirectUDPSession's conn close) that
		// finish in microseconds; poll briefly so that benign teardown window
		// is not reported as a leak.
		var leaked []string
		deadline := time.NewTimer(2 * time.Second)
		ticker := time.NewTicker(5 * time.Millisecond)
		for {
			leaked = findLeakedTUNGoroutines()
			if len(leaked) == 0 {
				break
			}
			select {
			case <-ticker.C:
			case <-deadline.C:
				leaked = findLeakedTUNGoroutines()
				goto checkedLeaks
			}
		}
	checkedLeaks:
		ticker.Stop()
		deadline.Stop()
		if len(leaked) > 0 {
			t.Fatalf("seed=%d leaked %d internal/tun goroutine(s) after Close:\n%s",
				seed, len(leaked), strings.Join(leaked, "\n---\n"))
		}

		// Invariant 4: Bypass isolation — alwaysBypassIP must NEVER have routed through exitMock.
		bypassStr := alwaysBypassIP.String()
		exitMock.mu.Lock()
		for _, tgt := range exitMock.tcpTargets {
			if tgt == bypassStr {
				exitMock.mu.Unlock()
				t.Fatalf("seed=%d bypass isolation violated: exit DialTCP received bypass IP %s", seed, bypassStr)
			}
		}
		for _, tgt := range exitMock.udpTargets {
			if tgt.IP.Unmap() == alwaysBypassIP || tgt.Domain == bypassStr {
				exitMock.mu.Unlock()
				t.Fatalf("seed=%d bypass isolation violated: exit UDP received bypass target %+v", seed, tgt)
			}
		}
		exitMock.mu.Unlock()

		// Sanity check that the seed actually exercised the engine.
		if finalStats.DNSQueries == 0 || finalStats.TotalTCP == 0 || finalStats.TotalUDP == 0 {
			t.Fatalf("seed=%d insufficient activity: stats=%+v", seed, finalStats)
		}
	}
}
