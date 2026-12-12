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
	"tunn.sh/internal/stun"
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
	t.Parallel()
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

	dl.keepaliveInterval = 25 * time.Millisecond
	changes := make(chan netmon.Change, 1)
	dl.subscribeNetmon = func(context.Context) (<-chan netmon.Change, func()) {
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

	// Wait for at least 3 lightweight keepalive ticks.
	deadline := time.Now().Add(3 * time.Second)
	for dl.stunKeepaliveCount.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-loopDone

	if got := dl.stunRefreshCount.Load(); got != 1 {
		t.Fatalf("stunRefreshCount = %d, want 1 (steady-state ticks must use lightweight keepalive)", got)
	}
	if got := dl.stunKeepaliveCount.Load(); got < 3 {
		t.Fatalf("stunKeepaliveCount = %d, want >= 3", got)
	}
	if got := secondary.reqs.Load(); got != 1 {
		t.Fatalf("secondary STUN requests = %d, want 1 (only initial refreshStun should hit secondary)", got)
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
	if got := dl.stunRefreshCount.Load(); got != 1 {
		t.Fatalf("initial stunRefreshCount = %d, want 1", got)
	}

	// Steady-state tick with unchanged mapping does not trigger refreshStun.
	dl.keepaliveStun(ctx)
	if got := dl.stunRefreshCount.Load(); got != 1 {
		t.Fatalf("after unchanged keepalive stunRefreshCount = %d, want 1", got)
	}

	// Change the mapped port on both servers; next keepaliveStun must detect
	// the change and immediately run a full refreshStun.
	primary.setMapped(mapped2)
	secondary.setMapped(mapped2)
	dl.keepaliveStun(ctx)

	if got := dl.stunRefreshCount.Load(); got != 2 {
		t.Fatalf("after mapping change stunRefreshCount = %d, want 2", got)
	}
	dl.mu.Lock()
	srflx := dl.srflx
	dl.mu.Unlock()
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
	if got := dl.stunRefreshCount.Load(); got != 1 {
		t.Fatalf("initial stunRefreshCount = %d, want 1", got)
	}

	// Drop all STUN responses so lightweight keepalive binds fail.
	primary.setDrop(true)
	secondary.setDrop(true)

	// 1st failure: below threshold (2), must NOT trigger full refreshStun.
	failCtx1, c1 := context.WithTimeout(ctx, 120*time.Millisecond)
	dl.keepaliveStun(failCtx1)
	c1()
	if got := dl.stunRefreshCount.Load(); got != 1 {
		t.Fatalf("after 1st failure stunRefreshCount = %d, want 1", got)
	}
	if dl.stunKeepaliveFails != 1 {
		t.Fatalf("stunKeepaliveFails = %d, want 1", dl.stunKeepaliveFails)
	}

	// 2nd consecutive failure: reaches threshold, clears cache and falls back
	// to full refreshStun.
	failCtx2, c2 := context.WithTimeout(ctx, 120*time.Millisecond)
	dl.keepaliveStun(failCtx2)
	c2()
	if got := dl.stunRefreshCount.Load(); got != 2 {
		t.Fatalf("after 2nd failure stunRefreshCount = %d, want 2", got)
	}
	if dl.stunPrimaryV4 != nil {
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

	dl.keepaliveInterval = time.Hour // prevent timer ticks from interfering
	changes := make(chan netmon.Change, 1)
	dl.subscribeNetmon = func(context.Context) (<-chan netmon.Change, func()) {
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
	deadline := time.Now().Add(2 * time.Second)
	for dl.stunRefreshCount.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// Trigger a netmon change -> must run full refreshStun.
	changes <- netmon.Change{Reason: netmon.ReasonIface}

	deadline = time.Now().Add(2 * time.Second)
	for dl.stunRefreshCount.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-loopDone

	if got := dl.stunRefreshCount.Load(); got != 2 {
		t.Fatalf("stunRefreshCount after netmon change = %d, want 2", got)
	}
}
