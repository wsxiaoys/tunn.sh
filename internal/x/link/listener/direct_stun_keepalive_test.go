package listener

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/stun"
)

type publishedSnap struct {
	cands []link.Candidate
	nat   string
}

// controllableSTUN is a tiny local STUN server whose returned XOR-MAPPED-ADDRESS
// and drop behavior can be mutated dynamically during a test.
type controllableSTUN struct {
	pc   net.PacketConn
	addr string

	mu     sync.Mutex
	mapped netip.AddrPort
	drop   bool
	reqs   atomic.Int64

	done chan struct{}
}

func startControllableSTUN(t *testing.T, mapped netip.AddrPort) *controllableSTUN {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &controllableSTUN{
		pc:     pc,
		addr:   pc.LocalAddr().String(),
		mapped: mapped,
		done:   make(chan struct{}),
	}
	go func() {
		defer close(s.done)
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			msg, err := stun.Decode(buf[:n])
			if err != nil || msg.Type != stun.BindingRequest {
				continue
			}
			s.reqs.Add(1)
			s.mu.Lock()
			drop := s.drop
			m := s.mapped
			s.mu.Unlock()
			if drop {
				continue
			}
			_, _ = pc.WriteTo(stun.EncodeBindingResponse(msg.TransactionID, m), from)
		}
	}()
	t.Cleanup(func() {
		_ = pc.Close()
		<-s.done
	})
	return s
}

func (s *controllableSTUN) setMapped(m netip.AddrPort) {
	s.mu.Lock()
	s.mapped = m
	s.mu.Unlock()
}

func (s *controllableSTUN) setDrop(drop bool) {
	s.mu.Lock()
	s.drop = drop
	s.mu.Unlock()
}

func TestStunKeepaliveSteadyStateLightweight(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("198.51.100.10:41000")
	primary := startControllableSTUN(t, mapped)
	secondary := startControllableSTUN(t, mapped)

	dl, err := New(Config{
		HostKey: hostKey(t),
		Stun: StunConfig{
			Primary:     primary.addr,
			Secondaries: []string{secondary.addr},
		},
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)

	// Drive the gather synchronously instead of through keepaliveLoop's
	// ticker: use an exchange that only has to answer a few loopback packets,
	// with no concurrent tests or tight timer, so the exact request counts
	// below are not a function of the CI scheduler.
	dl.refreshStun(ctx, true)
	if got := dl.stun.refreshCount.Load(); got != 1 {
		t.Fatalf("stunRefreshCount after initial gather = %d, want 1", got)
	}
	secondaryAfterGather := secondary.reqs.Load()
	if secondaryAfterGather < 1 {
		t.Fatalf("secondary STUN requests after initial gather = %d, want >= 1", secondaryAfterGather)
	}

	for i := range 3 {
		dl.keepaliveStun(ctx)
		if got := secondary.reqs.Load(); got != secondaryAfterGather {
			t.Fatalf("keepalive %d hit secondary: requests = %d, want %d (steady-state ticks must use the cached primary only)", i, got, secondaryAfterGather)
		}
	}

	if got := dl.stun.refreshCount.Load(); got != 1 {
		t.Fatalf("stunRefreshCount = %d, want 1 (steady-state ticks must use lightweight keepalive)", got)
	}
	if got := dl.stun.keepaliveCount.Load(); got != 3 {
		t.Fatalf("stunKeepaliveCount = %d, want 3", got)
	}
}

func TestStunKeepaliveMappingChangeTriggersFullRefresh(t *testing.T) {
	t.Parallel()
	mapped1 := netip.MustParseAddrPort("198.51.100.11:41001")
	mapped2 := netip.MustParseAddrPort("198.51.100.11:41002")
	primary := startControllableSTUN(t, mapped1)
	secondary := startControllableSTUN(t, mapped1)

	dl, err := New(Config{
		HostKey: hostKey(t),
		Stun: StunConfig{
			Primary:     primary.addr,
			Secondaries: []string{secondary.addr},
		},
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)

	dl.refreshStun(ctx, true)
	if got := dl.stun.refreshCount.Load(); got != 1 {
		t.Fatalf("initial stunRefreshCount = %d, want 1", got)
	}

	// Steady-state tick with unchanged mapping does not trigger refreshStun.
	dl.keepaliveStun(ctx)
	if got := dl.stun.refreshCount.Load(); got != 1 {
		t.Fatalf("after unchanged keepalive stunRefreshCount = %d, want 1", got)
	}

	// Change the mapped port on both servers; next keepaliveStun must detect
	// the change and immediately run a full refreshStun.
	primary.setMapped(mapped2)
	secondary.setMapped(mapped2)
	dl.keepaliveStun(ctx)

	if got := dl.stun.refreshCount.Load(); got != 2 {
		t.Fatalf("after mapping change stunRefreshCount = %d, want 2", got)
	}
	srflx, _ := dl.stun.srflxPair()
	if srflx == nil || srflx.Port != 41002 {
		t.Fatalf("srflx = %+v, want port 41002", srflx)
	}
}

func TestStunKeepaliveConsecutiveFailuresTriggersFullRefresh(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("198.51.100.12:41003")
	primary := startControllableSTUN(t, mapped)
	secondary := startControllableSTUN(t, mapped)

	dl, err := New(Config{
		HostKey: hostKey(t),
		Stun: StunConfig{
			Primary:     primary.addr,
			Secondaries: []string{secondary.addr},
		},
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)

	dl.refreshStun(ctx, true)
	if got := dl.stun.refreshCount.Load(); got != 1 {
		t.Fatalf("initial stunRefreshCount = %d, want 1", got)
	}

	// Drop all STUN responses so lightweight keepalive binds fail.
	primary.setDrop(true)
	secondary.setDrop(true)

	// 1st failure: below threshold (2), must NOT trigger full refreshStun.
	failCtx1, c1 := context.WithTimeout(ctx, 120*time.Millisecond)
	dl.keepaliveStun(failCtx1)
	c1()
	if got := dl.stun.refreshCount.Load(); got != 1 {
		t.Fatalf("after 1st failure stunRefreshCount = %d, want 1", got)
	}
	if dl.stun.keepaliveFails != 1 {
		t.Fatalf("stunKeepaliveFails = %d, want 1", dl.stun.keepaliveFails)
	}

	// 2nd consecutive failure: reaches threshold, clears cache and falls back
	// to full refreshStun.
	failCtx2, c2 := context.WithTimeout(ctx, 120*time.Millisecond)
	dl.keepaliveStun(failCtx2)
	c2()
	if got := dl.stun.refreshCount.Load(); got != 2 {
		t.Fatalf("after 2nd failure stunRefreshCount = %d, want 2", got)
	}
	if dl.stun.primaryV4 != nil {
		t.Fatal("expected stunPrimaryV4 cache cleared after consecutive failures")
	}
}

func TestStunKeepaliveNetmonChangeTriggersFullRefresh(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("198.51.100.13:41004")
	primary := startControllableSTUN(t, mapped)
	secondary := startControllableSTUN(t, mapped)

	dl, err := New(Config{
		HostKey: hostKey(t),
		Stun: StunConfig{
			Primary:     primary.addr,
			Secondaries: []string{secondary.addr},
		},
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	dl.stun.keepaliveInterval = time.Hour // prevent timer ticks from interfering
	changes := make(chan link.NetChange, 1)
	dl.stun.subscribeNetmon = func(context.Context) (<-chan link.NetChange, func()) {
		return changes, func() {}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		dl.keepaliveLoop(ctx)
	}()

	// Wait for initial refreshStun.
	eventually(t, 2*time.Second, "initial refreshStun", func() bool {
		return dl.stun.refreshCount.Load() >= 1
	})

	// Trigger a netmon change -> must run full refreshStun.
	changes <- link.NetChange{Reason: link.NetChangeIface}

	eventually(t, 2*time.Second, "netmon full refreshStun", func() bool {
		return dl.stun.refreshCount.Load() >= 2
	})
	cancel()
	<-loopDone

	if got := dl.stun.refreshCount.Load(); got != 2 {
		t.Fatalf("stunRefreshCount after netmon change = %d, want 2", got)
	}
}

// TestNetworkChangedPublishesImmediatelyAndRefreshesStunAsync verifies that
// networkChanged clears stale srflx/nat and publishes clean host candidates
// immediately even when WAN STUN is blackholed, and later publishes the new
// srflx/nat once STUN recovers.
func TestNetworkChangedPublishesImmediatelyAndRefreshesStunAsync(t *testing.T) {
	t.Parallel()
	mapped1 := netip.MustParseAddrPort("198.51.100.20:42001")
	mapped2 := netip.MustParseAddrPort("198.51.100.21:42002")
	primary := startControllableSTUN(t, mapped1)
	secondary := startControllableSTUN(t, mapped1)

	dl, err := New(Config{
		HostKey: hostKey(t),
		Stun: StunConfig{
			Primary:     primary.addr,
			Secondaries: []string{secondary.addr},
		},
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)

	published := make(chan publishedSnap, 16)
	dl.onUpdate = func() {
		published <- publishedSnap{cands: dl.Candidates(), nat: dl.NATClass()}
	}

	// Initial STUN gather learns mapped1.
	dl.refreshStun(ctx, true)
	select {
	case m := <-published:
		if m.nat == "" {
			t.Fatalf("initial publish = %+v, want NAT", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial publish")
	}

	// Blackhole WAN STUN so a blocking refresh would stall for stunRefreshTimeout (4s).
	primary.setDrop(true)
	secondary.setDrop(true)

	start := time.Now()
	dl.networkChanged(ctx)
	elapsed := time.Since(start)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("networkChanged blocked for %v with blackholed STUN, want <200ms", elapsed)
	}

	// First publish must have cleared stale srflx and nat.
	select {
	case m := <-published:
		if m.nat != "" {
			t.Fatalf("publish after networkChanged kept stale NAT = %q, want empty", m.nat)
		}
		for _, c := range m.cands {
			if c.Type == "srflx" {
				t.Fatalf("publish after networkChanged kept stale srflx candidate: %+v", c)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for immediate clean publish")
	}

	// Now STUN comes back with mapped2: async refresh must publish the new srflx + NAT.
	primary.setMapped(mapped2)
	secondary.setMapped(mapped2)
	primary.setDrop(false)
	secondary.setDrop(false)

	select {
	case m := <-published:
		if m.nat == "" {
			t.Fatalf("async STUN publish = %+v, want NAT", m)
		}
		foundNew := false
		for _, c := range m.cands {
			if c.Type == "srflx" && c.Host == "198.51.100.21" && c.Port == 42002 {
				foundNew = true
			}
		}
		if !foundNew {
			t.Fatalf("async STUN publish missing new srflx 198.51.100.21:42002: %+v", m.cands)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async STUN refresh publish")
	}

	dl.stun.cancelRefresh()
	dl.stun.wg.Wait()
}

// TestNetworkChangedRapidEventsCancelPriorStunRefresh verifies that rapid
// consecutive networkChanged events cancel earlier STUN refreshes cleanly under
// -race and never publish a stale mapping from an earlier network.
func TestNetworkChangedRapidEventsCancelPriorStunRefresh(t *testing.T) {
	t.Parallel()
	mappedOld := netip.MustParseAddrPort("198.51.100.30:43001")
	mappedNew := netip.MustParseAddrPort("198.51.100.31:43002")
	primary := startControllableSTUN(t, mappedOld)
	secondary := startControllableSTUN(t, mappedOld)

	dl, err := New(Config{
		HostKey: hostKey(t),
		Stun: StunConfig{
			Primary:     primary.addr,
			Secondaries: []string{secondary.addr},
		},
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	dl.stun.keepaliveInterval = time.Hour
	changes := make(chan link.NetChange, 16)
	dl.stun.subscribeNetmon = func(context.Context) (<-chan link.NetChange, func()) {
		return changes, func() {}
	}

	var (
		mu       sync.Mutex
		lastSnap publishedSnap
		gotFinal = make(chan struct{}, 1)
	)
	dl.onUpdate = func() {
		snap := publishedSnap{cands: dl.Candidates(), nat: dl.NATClass()}
		mu.Lock()
		lastSnap = snap
		mu.Unlock()
		for _, c := range snap.cands {
			if c.Type == "srflx" && c.Host == "198.51.100.31" && c.Port == 43002 {
				select {
				case gotFinal <- struct{}{}:
				default:
				}
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		dl.keepaliveLoop(ctx)
	}()

	// Wait for initial gather.
	eventually(t, 2*time.Second, "initial gather", func() bool {
		return dl.stun.refreshCount.Load() >= 1
	})

	// Blackhole STUN while firing several rapid network changes, then switch to
	// mappedNew on the final change.
	primary.setDrop(true)
	secondary.setDrop(true)
	for i := 0; i < 5; i++ {
		changes <- link.NetChange{Reason: link.NetChangeIface}
	}
	eventually(t, 2*time.Second, "blackholed netchange burst consumed", func() bool {
		return len(changes) == 0 && dl.stun.refreshCount.Load() >= 2
	})
	primary.setMapped(mappedNew)
	secondary.setMapped(mappedNew)
	primary.setDrop(false)
	secondary.setDrop(false)
	changes <- link.NetChange{Reason: link.NetChangeIface}

	select {
	case <-gotFinal:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for final mappedNew srflx publish")
	}

	cancel()
	<-loopDone

	mu.Lock()
	final := lastSnap
	mu.Unlock()
	for _, c := range final.cands {
		if c.Type == "srflx" && c.Host == "198.51.100.30" {
			t.Fatalf("final publish contained stale srflx from old network: %+v", final.cands)
		}
	}
}

func TestStunKeepaliveSilentPrimaryFallsBackToConsensusSecondary(t *testing.T) {
	t.Parallel()
	mapped := netip.MustParseAddrPort("198.51.100.40:44000")
	primary := startControllableSTUN(t, mapped)
	primary.setDrop(true)
	sec1 := startControllableSTUN(t, mapped)
	sec2 := startControllableSTUN(t, mapped)

	dl, err := New(Config{
		HostKey: hostKey(t),
		Stun: StunConfig{
			Primary:     primary.addr,
			Secondaries: []string{sec1.addr, sec2.addr},
		},
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)

	dl.refreshStun(ctx, true)
	if got := dl.stun.refreshCount.Load(); got != 1 {
		t.Fatalf("stunRefreshCount after initial gather = %d, want 1", got)
	}
	nat := dl.NATClass()
	srflx, _ := dl.stun.srflxPair()
	if nat != stun.NATCone {
		t.Fatalf("nat = %q, want %q", nat, stun.NATCone)
	}
	if srflx == nil || srflx.Host != "198.51.100.40" || srflx.Port != 44000 {
		t.Fatalf("srflx = %+v, want 198.51.100.40:44000", srflx)
	}
	if dl.stun.lastV4Mapped != mapped {
		t.Fatalf("stunLastV4Mapped = %v, want %v", dl.stun.lastV4Mapped, mapped)
	}
	if dl.stun.primaryV4 == nil || dl.stun.primaryV4.String() != sec1.addr {
		t.Fatalf("stunPrimaryV4 = %v, want consensus secondary %s", dl.stun.primaryV4, sec1.addr)
	}

	primaryAfterGather := primary.reqs.Load()
	sec1AfterGather := sec1.reqs.Load()
	sec2AfterGather := sec2.reqs.Load()

	for i := range 3 {
		dl.keepaliveStun(ctx)
		if got := primary.reqs.Load(); got != primaryAfterGather {
			t.Fatalf("keepalive %d hit silent primary: requests = %d, want %d", i, got, primaryAfterGather)
		}
		if got := sec2.reqs.Load(); got != sec2AfterGather {
			t.Fatalf("keepalive %d hit second consensus leg: requests = %d, want %d", i, got, sec2AfterGather)
		}
	}

	if got := sec1.reqs.Load(); got != sec1AfterGather+3 {
		t.Fatalf("sec1 requests after 3 keepalives = %d, want %d", got, sec1AfterGather+3)
	}
	if got := dl.stun.refreshCount.Load(); got != 1 {
		t.Fatalf("stunRefreshCount = %d, want 1 (steady-state keepalive must not re-refresh)", got)
	}
	if got := dl.stun.keepaliveCount.Load(); got != 3 {
		t.Fatalf("stunKeepaliveCount = %d, want 3", got)
	}
}

// TestKeepaliveLoopProcessesRoamImmediatelyDuringBlackholedKeepalive verifies
// that keepaliveLoop runs keepaliveStun asynchronously so a <-changes roam
// event is processed immediately (<50ms) and cancels the in-flight blackholed
// keepalive instead of blocking for stunRefreshTimeout (4s).
func TestKeepaliveLoopProcessesRoamImmediatelyDuringBlackholedKeepalive(t *testing.T) {
	t.Parallel()
	mapped1 := netip.MustParseAddrPort("198.51.100.50:45001")
	mapped2 := netip.MustParseAddrPort("198.51.100.51:45002")
	primary := startControllableSTUN(t, mapped1)
	secondary := startControllableSTUN(t, mapped1)

	dl, err := New(Config{
		HostKey: hostKey(t),
		Stun: StunConfig{
			Primary:     primary.addr,
			Secondaries: []string{secondary.addr},
		},
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	dl.stun.keepaliveInterval = 40 * time.Millisecond
	changes := make(chan link.NetChange, 4)
	dl.stun.subscribeNetmon = func(context.Context) (<-chan link.NetChange, func()) {
		return changes, func() {}
	}

	published := make(chan publishedSnap, 16)
	dl.onUpdate = func() {
		published <- publishedSnap{cands: dl.Candidates(), nat: dl.NATClass()}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		dl.keepaliveLoop(ctx)
	}()

	// Wait for initial STUN gather and its publish.
	select {
	case snap := <-published:
		if snap.nat == "" {
			t.Fatalf("initial publish missing NAT: %+v", snap)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial publish")
	}

	// Blackhole primary & secondary so the next periodic keepaliveStun blocks
	// inside stun.Bind against a silent server.
	primary.setDrop(true)
	secondary.setDrop(true)

	// Wait until keepaliveStun has actually started and is in flight.
	eventually(t, 2*time.Second, "keepaliveStun in flight", func() bool {
		return dl.stun.keepaliveCount.Load() >= 1
	})

	// Send a roam event while keepaliveStun is blocked on blackholed STUN:
	// keepaliveLoop must process <-changes and publish clean host candidates
	// immediately (<50ms), never waiting for stunRefreshTimeout (4s).
	start := time.Now()
	changes <- link.NetChange{Reason: link.NetChangeIface}

	select {
	case snap := <-published:
		elapsed := time.Since(start)
		if elapsed > 50*time.Millisecond {
			t.Fatalf("roam publish took %v while keepaliveStun was blackholed, want <50ms", elapsed)
		}
		if snap.nat != "" {
			t.Fatalf("roam publish kept stale NAT %q, want empty", snap.nat)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for immediate roam publish during blackholed keepaliveStun")
	}

	// Bring STUN back with mapped2: the async refresh spawned by networkChanged
	// must cancel the old keepalive and publish mapped2 promptly.
	primary.setMapped(mapped2)
	secondary.setMapped(mapped2)
	primary.setDrop(false)
	secondary.setDrop(false)

	eventually(t, 2*time.Second, "post-roam mapped2 srflx", func() bool {
		s4, _ := dl.stun.srflxPair()
		return s4 != nil && s4.Host == "198.51.100.51" && s4.Port == 45002
	})

	cancel()
	<-loopDone
}

// TestKeepaliveStunConcurrentV4V6 verifies that when both IPv4 and IPv6
// keepalive primaries are cached, keepaliveStun probes them concurrently in one
// round-trip rather than serially.
func TestKeepaliveStunConcurrentV4V6(t *testing.T) {
	t.Parallel()
	v6pc, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer v6pc.Close()

	v4pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer v4pc.Close()

	mappedV4 := netip.MustParseAddrPort("198.51.100.60:46001")
	mappedV6 := netip.MustParseAddrPort("[2001:db8::60]:46001")

	serveDelayed := func(pc net.PacketConn, mapped netip.AddrPort, delay time.Duration) {
		go func() {
			buf := make([]byte, 1500)
			for {
				n, from, rerr := pc.ReadFrom(buf)
				if rerr != nil {
					return
				}
				msg, derr := stun.Decode(buf[:n])
				if derr != nil || msg.Type != stun.BindingRequest {
					continue
				}
				tx := msg.TransactionID
				go func() {
					time.Sleep(delay)
					_, _ = pc.WriteTo(stun.EncodeBindingResponse(tx, mapped), from)
				}()
			}
		}()
	}
	serveDelayed(v4pc, mappedV4, 80*time.Millisecond)
	serveDelayed(v6pc, mappedV6, 80*time.Millisecond)

	dl, err := New(Config{
		HostKey:     hostKey(t),
		Stun:        StunConfig{Primary: v4pc.LocalAddr().String()},
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)

	// Seed steady-state cached v4 + v6 keepalive state.
	dl.stun.stateMu.Lock()
	dl.stun.nat = stun.NATCone
	dl.stun.stateMu.Unlock()
	dl.stun.primaryV4 = v4pc.LocalAddr().(*net.UDPAddr)
	dl.stun.primaryV6 = v6pc.LocalAddr().(*net.UDPAddr)
	dl.stun.lastV4Mapped = mappedV4
	dl.stun.lastV6Mapped = mappedV6

	start := time.Now()
	dl.keepaliveStun(ctx)
	elapsed := time.Since(start)
	if dl.stun.keepaliveFails != 0 {
		t.Fatalf("keepaliveFails = %d, want 0", dl.stun.keepaliveFails)
	}
	if dl.stun.refreshCount.Load() != 0 {
		t.Fatalf("refreshCount = %d, want 0 (unchanged mappings)", dl.stun.refreshCount.Load())
	}
	// Two 80ms probes in parallel take ~80ms; serial would take >=160ms.
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("keepaliveStun(v4+v6) took %v, want <150ms (probed concurrently)", elapsed)
	}
}
