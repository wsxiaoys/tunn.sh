package node

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/stun"
)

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
	mapped := netip.MustParseAddrPort("198.51.100.10:41000")
	primary := startControllableSTUN(t, mapped)
	secondary := startControllableSTUN(t, mapped)

	srv := newInnerServer(hostKey(t), "")
	dl := listenDirect(srv, io.Discard, StunConfig{
		Primary:     primary.addr,
		Secondaries: []string{secondary.addr},
	})
	if dl == nil {
		t.Fatal("listenDirect returned nil")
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

	srv := newInnerServer(hostKey(t), "")
	dl := listenDirect(srv, io.Discard, StunConfig{
		Primary:     primary.addr,
		Secondaries: []string{secondary.addr},
	})
	if dl == nil {
		t.Fatal("listenDirect returned nil")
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

	srv := newInnerServer(hostKey(t), "")
	dl := listenDirect(srv, io.Discard, StunConfig{
		Primary:     primary.addr,
		Secondaries: []string{secondary.addr},
	})
	if dl == nil {
		t.Fatal("listenDirect returned nil")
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

	srv := newInnerServer(hostKey(t), "")
	dl := listenDirect(srv, io.Discard, StunConfig{
		Primary:     primary.addr,
		Secondaries: []string{secondary.addr},
	})
	if dl == nil {
		t.Fatal("listenDirect returned nil")
	}
	defer dl.Close()

	dl.stun.keepaliveInterval = time.Hour // prevent timer ticks from interfering
	changes := make(chan netmon.Change, 1)
	dl.stun.subscribeNetmon = func(context.Context) (<-chan netmon.Change, func()) {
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
	changes <- netmon.Change{Reason: netmon.ReasonIface}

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

	srv := newInnerServer(hostKey(t), "")
	dl := listenDirect(srv, io.Discard, StunConfig{
		Primary:     primary.addr,
		Secondaries: []string{secondary.addr},
	})
	if dl == nil {
		t.Fatal("listenDirect returned nil")
	}
	defer dl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)

	// Install an in-memory control stream to capture TypeCandidates publishes.
	nodeConn, peerConn := net.Pipe()
	defer nodeConn.Close()
	defer peerConn.Close()
	dl.setControl(proto.NewConn(nodeConn))

	published := make(chan proto.Msg, 16)
	go func() {
		pc := proto.NewConn(peerConn)
		for {
			m, err := pc.Recv()
			if err != nil {
				return
			}
			published <- m
		}
	}()

	// Initial STUN gather learns mapped1.
	dl.refreshStun(ctx, true)
	select {
	case m := <-published:
		if m.Type != proto.TypeCandidates || m.NAT == "" {
			t.Fatalf("initial publish = %+v, want TypeCandidates with NAT", m)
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
		if m.Type != proto.TypeCandidates {
			t.Fatalf("publish type = %q, want %q", m.Type, proto.TypeCandidates)
		}
		if m.NAT != "" {
			t.Fatalf("publish after networkChanged kept stale NAT = %q, want empty", m.NAT)
		}
		for _, c := range m.Candidates {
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
		if m.Type != proto.TypeCandidates || m.NAT == "" {
			t.Fatalf("async STUN publish = %+v, want TypeCandidates with NAT", m)
		}
		foundNew := false
		for _, c := range m.Candidates {
			if c.Type == "srflx" && c.Host == "198.51.100.21" && c.Port == 42002 {
				foundNew = true
			}
		}
		if !foundNew {
			t.Fatalf("async STUN publish missing new srflx 198.51.100.21:42002: %+v", m.Candidates)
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

	srv := newInnerServer(hostKey(t), "")
	dl := listenDirect(srv, io.Discard, StunConfig{
		Primary:     primary.addr,
		Secondaries: []string{secondary.addr},
	})
	if dl == nil {
		t.Fatal("listenDirect returned nil")
	}
	defer dl.Close()

	dl.stun.keepaliveInterval = time.Hour
	changes := make(chan netmon.Change, 16)
	dl.stun.subscribeNetmon = func(context.Context) (<-chan netmon.Change, func()) {
		return changes, func() {}
	}

	nodeConn, peerConn := net.Pipe()
	defer nodeConn.Close()
	defer peerConn.Close()
	dl.setControl(proto.NewConn(nodeConn))

	var (
		mu       sync.Mutex
		lastMsg  proto.Msg
		gotFinal = make(chan struct{}, 1)
	)
	go func() {
		pc := proto.NewConn(peerConn)
		for {
			m, err := pc.Recv()
			if err != nil {
				return
			}
			mu.Lock()
			lastMsg = m
			mu.Unlock()
			for _, c := range m.Candidates {
				if c.Type == "srflx" && c.Host == "198.51.100.31" && c.Port == 43002 {
					select {
					case gotFinal <- struct{}{}:
					default:
					}
				}
			}
		}
	}()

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
		changes <- netmon.Change{Reason: netmon.ReasonIface}
	}
	time.Sleep(20 * time.Millisecond)
	primary.setMapped(mappedNew)
	secondary.setMapped(mappedNew)
	primary.setDrop(false)
	secondary.setDrop(false)
	changes <- netmon.Change{Reason: netmon.ReasonIface}

	select {
	case <-gotFinal:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for final mappedNew srflx publish")
	}

	cancel()
	<-loopDone

	mu.Lock()
	final := lastMsg
	mu.Unlock()
	for _, c := range final.Candidates {
		if c.Type == "srflx" && c.Host == "198.51.100.30" {
			t.Fatalf("final publish contained stale srflx from old network: %+v", final.Candidates)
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

	srv := newInnerServer(hostKey(t), "")
	dl := listenDirect(srv, io.Discard, StunConfig{
		Primary:     primary.addr,
		Secondaries: []string{sec1.addr, sec2.addr},
	})
	if dl == nil {
		t.Fatal("listenDirect returned nil")
	}
	defer dl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.readNonQUIC(ctx)

	dl.refreshStun(ctx, true)
	if got := dl.stun.refreshCount.Load(); got != 1 {
		t.Fatalf("stunRefreshCount after initial gather = %d, want 1", got)
	}
	nat := dl.natClass()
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
