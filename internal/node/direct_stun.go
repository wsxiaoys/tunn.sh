package node

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// stunState owns the node's STUN gather/keepalive machinery, its learned
// external (srflx) candidates and NAT classification, and its async refresh
// lifecycle.
//
// Lock ordering within stunState:
//   - mu (STUN transaction serialization & keepalive cache; held across STUN
//     network I/O) may acquire stateMu, never vice versa.
//   - stateMu (fast-path published srflx / NAT / generation state) is a leaf
//     lock within stunState.
//   - cancelMu (in-flight async refresh cancellation handle) is a leaf lock,
//     never acquired while holding stateMu or mu and never held while calling
//     cancel().
type stunState struct {
	cfg               StunConfig
	pc                *stun.ChanConn // demultiplexed STUN view (reads non-QUIC packets; writes via quicTr)
	ch                chan stun.Datagram
	subscribeNetmon   func(context.Context) (<-chan netmon.Change, func())
	keepaliveInterval time.Duration // overrides stunKeepalive for tests; zero uses stunKeepalive

	// Observable seams for tests.
	refreshCount   atomic.Int64 // counts refreshStun invocations
	keepaliveCount atomic.Int64 // counts lightweight keepaliveStun probes

	// Published external endpoint & NAT state (guarded by stateMu).
	stateMu sync.Mutex
	gen     uint64           // incremented on each networkChanged to fence superseded STUN refreshes
	srflx   *proto.Candidate // IPv4 srflx; nil when absent or symmetric NAT
	srflx6  *proto.Candidate // IPv6 srflx; nil when absent
	nat     string           // NAT classification (internal/stun taxonomy); "" until the first gather

	// Steady-state STUN keepalive cache & transaction serialization (guarded by mu).
	mu             sync.Mutex
	primaryV4      *net.UDPAddr
	primaryV6      *net.UDPAddr
	lastV4Mapped   netip.AddrPort
	lastV6Mapped   netip.AddrPort
	keepaliveFails int

	// Async STUN refresh lifecycle (networkChanged cancels any prior refresh).
	cancelMu sync.Mutex
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func (s *stunState) init(sc StunConfig) {
	s.cfg = sc
	s.ch = make(chan stun.Datagram, 32)
	if sc.disabled() {
		s.nat = stun.NATDisabled
	}
}

// enqueue delivers a demultiplexed STUN datagram without blocking; a full
// queue drops the datagram (fine for UDP).
func (s *stunState) enqueue(p stun.Datagram) {
	select {
	case s.ch <- p:
	default:
	}
}

func (s *stunState) srflxPair() (*proto.Candidate, *proto.Candidate) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.srflx, s.srflx6
}

func (s *stunState) natClass() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.nat
}

func (s *stunState) setNAT(class string) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.nat == class {
		return false
	}
	s.nat = class
	return true
}

func (s *stunState) setSrflx(c *proto.Candidate) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if sameCandidate(s.srflx, c) {
		return false
	}
	s.srflx = c
	return true
}

func (s *stunState) setSrflx6(c *proto.Candidate) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if sameCandidate(s.srflx6, c) {
		return false
	}
	s.srflx6 = c
	return true
}

func (s *stunState) currentGen() uint64 {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.gen
}

func (s *stunState) resetForNetworkChange() uint64 {
	s.stateMu.Lock()
	s.gen++
	gen := s.gen
	s.srflx = nil
	s.srflx6 = nil
	s.nat = ""
	s.stateMu.Unlock()
	return gen
}

func (s *stunState) commitRefresh(gen uint64, natClass string, newSrflx, newSrflx6 *proto.Candidate) (committed, changed bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.gen != gen {
		return false, false
	}
	if natClass != "" && s.nat != natClass {
		s.nat = natClass
		changed = true
	}
	if !sameCandidate(s.srflx, newSrflx) {
		s.srflx = newSrflx
		changed = true
	}
	if !sameCandidate(s.srflx6, newSrflx6) {
		s.srflx6 = newSrflx6
		changed = true
	}
	return true, changed
}

func (s *stunState) clearKeepaliveCacheLocked() {
	s.primaryV4 = nil
	s.primaryV6 = nil
	s.lastV4Mapped = netip.AddrPort{}
	s.lastV6Mapped = netip.AddrPort{}
	s.keepaliveFails = 0
}

func (s *stunState) cancelRefresh() {
	s.cancelMu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *stunState) replaceCancel(rcancel context.CancelFunc) {
	s.cancelMu.Lock()
	prev := s.cancel
	s.cancel = rcancel
	s.cancelMu.Unlock()
	if prev != nil {
		prev()
	}
}

// ── STUN keepalive ──────────────────────────────────────────────────────────

// keepaliveLoop maintains the node's advertised candidates for the life of the
// listener: the initial STUN gather, the periodic srflx keepalive, and an
// immediate re-gather + publish whenever a userspace network change or wake is
// detected. It always runs, even with WAN STUN disabled, because a LAN switch
// still changes the host candidates the node advertises to callers, and it is
// the single goroutine that owns a STUN gather so the shared STUN socket never
// sees two overlapping transactions. The change stream comes from the
// process-wide netmon.Subscribe, so this listener shares one poll loop with
// every other consumer in the process.
func (d *directLink) keepaliveLoop(ctx context.Context) {
	defer func() {
		d.stun.cancelRefresh()
		d.stun.wg.Wait()
	}()
	sub := d.stun.subscribeNetmon
	if sub == nil {
		sub = netmon.Subscribe
	}
	changes, unsub := sub(ctx)
	if unsub != nil {
		defer unsub()
	}

	var tickC <-chan time.Time
	if !d.stun.cfg.disabled() {
		d.refreshStun(ctx, true)
		interval := d.stun.keepaliveInterval
		if interval <= 0 {
			interval = stunKeepalive
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		tickC = t.C
	}
	for {
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tickC:
			d.keepaliveStun(ctx)
		case _, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			d.networkChanged(ctx)
		}
	}
}

func (d *directLink) startAsyncStunRefresh(ctx context.Context, gen uint64) {
	select {
	case <-d.closed:
		return
	default:
	}
	rctx, rcancel := context.WithCancel(ctx)
	d.stun.replaceCancel(rcancel)
	d.stun.wg.Add(1)
	go func() {
		defer d.stun.wg.Done()
		defer rcancel()
		d.stun.mu.Lock()
		defer d.stun.mu.Unlock()
		if rctx.Err() != nil {
			return
		}
		d.stun.clearKeepaliveCacheLocked()
		d.refreshStunLocked(rctx, false, gen)
	}()
}

// networkChanged reacts to a netmon event (an interface switch or a wake from
// sleep): it immediately clears stale STUN state, publishes the fresh local
// host candidates and reloads mDNS without blocking on WAN STUN, then kicks off
// an asynchronous STUN refresh fenced by stun.gen.
func (d *directLink) networkChanged(ctx context.Context) {
	var gen uint64
	if !d.stun.cfg.disabled() {
		d.stun.cancelRefresh()
		gen = d.stun.resetForNetworkChange()
	}
	d.publish()
	d.reloadMDNS()
	d.refreshStatus()
	if !d.stun.cfg.disabled() {
		d.startAsyncStunRefresh(ctx, gen)
	}
}

// stunV6Grace bounds how long IPv6 STUN may lag behind a completed IPv4 STUN
// refresh so an IPv6 UDP blackhole cannot stall candidate refresh for the full
// STUN retry timeout.
const stunV6Grace = 150 * time.Millisecond

// stunKeepaliveFailThreshold is the number of consecutive lightweight STUN
// keepalive failures before clearing cached primary addresses and falling back
// to a full refreshStun (DNS re-resolution + multi-leg NAT classification).
const stunKeepaliveFailThreshold = 2

// keepaliveStun performs a lightweight steady-state STUN keepalive against the
// cached primary STUN IP(s) without DNS resolution or secondary probes. It
// falls back to a full refreshStun when no primary is cached yet, when the
// observed mapping changes, or after stunKeepaliveFailThreshold consecutive
// failures.
func (d *directLink) keepaliveStun(ctx context.Context) {
	if !d.stun.mu.TryLock() {
		return
	}
	defer d.stun.mu.Unlock()
	if d.stun.primaryV4 == nil || !d.stun.lastV4Mapped.IsValid() || d.natClass() == "" {
		d.refreshStunLocked(ctx, false, 0)
		return
	}
	d.stun.keepaliveCount.Add(1)
	rctx, cancel := context.WithTimeout(ctx, stunRefreshTimeout)
	defer cancel()
	mappedV4, err := stun.Bind(rctx, d.stun.pc, d.stun.primaryV4)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		d.stun.keepaliveFails++
		if d.stun.keepaliveFails >= stunKeepaliveFailThreshold {
			d.stun.clearKeepaliveCacheLocked()
			d.refreshStunLocked(ctx, false, 0)
		}
		return
	}
	if mappedV4 != d.stun.lastV4Mapped {
		d.stun.keepaliveFails = 0
		d.refreshStunLocked(ctx, false, 0)
		return
	}
	if d.stun.primaryV6 != nil && d.stun.lastV6Mapped.IsValid() {
		mappedV6, v6err := stun.Bind(rctx, d.stun.pc, d.stun.primaryV6)
		if v6err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return
			}
			d.stun.keepaliveFails++
			if d.stun.keepaliveFails >= stunKeepaliveFailThreshold {
				d.stun.clearKeepaliveCacheLocked()
				d.refreshStunLocked(ctx, false, 0)
			}
			return
		}
		if mappedV6 != d.stun.lastV6Mapped {
			d.stun.keepaliveFails = 0
			d.refreshStunLocked(ctx, false, 0)
			return
		}
	}
	d.stun.keepaliveFails = 0
}

// refreshStun re-learns the node's IPv4 srflx mapping, IPv4 symmetric-NAT
// verdict, and (when a global IPv6 address is present locally) IPv6 srflx
// mapping, pushing a candidates refresh whenever any of them changed. On an
// IPv4 symmetric NAT the IPv4 srflx is dropped, while any learned IPv6 srflx
// is kept.
func (d *directLink) refreshStun(ctx context.Context, initial bool) {
	d.stun.mu.Lock()
	defer d.stun.mu.Unlock()
	d.refreshStunLocked(ctx, initial, 0)
}

func (d *directLink) refreshStunLocked(ctx context.Context, initial bool, gen uint64) {
	if gen == 0 {
		gen = d.stun.currentGen()
	}
	d.stun.refreshCount.Add(1)
	rctx, cancel := context.WithTimeout(ctx, stunRefreshTimeout)
	defer cancel()
	wantV6 := netiface.HasRoutedPublicIPv6(netiface.List())
	v4Legs, v6s, err := stun.ResolveDual(rctx, d.stun.cfg.Primary, d.stun.cfg.Secondaries, wantV6)
	if err != nil {
		if initial {
			fmt.Fprintf(d.log, "tunn.sh: stun: %v (srflx disabled)\n", err)
		}
		return
	}
	res, err := stun.DetectNATDual(rctx, d.stun.pc, v4Legs, v6s, stunV6Grace)
	if err != nil {
		return
	}
	if ctx.Err() != nil {
		return
	}

	mappedV4 := res.V4.EffectiveMapped()
	newSrflx := srflxCandidate(mappedV4, res.V4.Class == stun.NATSymmetric)
	newSrflx6 := srflxCandidate(res.V6, false)

	committed, changed := d.stun.commitRefresh(gen, res.V4.Class, newSrflx, newSrflx6)
	if !committed {
		return
	}

	if idx := res.V4.EffectiveLeg(); idx >= 0 && idx < len(v4Legs) && v4Legs[idx].Addr != nil {
		d.stun.primaryV4 = v4Legs[idx].Addr
	} else if len(v4Legs) > 0 && v4Legs[0].Addr != nil {
		d.stun.primaryV4 = v4Legs[0].Addr
	} else {
		d.stun.primaryV4 = nil
	}
	d.stun.primaryV6 = v6s
	d.stun.lastV4Mapped = mappedV4
	d.stun.lastV6Mapped = res.V6
	d.stun.keepaliveFails = 0

	if changed {
		d.publish()
	}
	d.refreshStatus()
}

func sameCandidate(a, b *proto.Candidate) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// srflxCandidate is the server-reflexive candidate for a STUN mapping, or nil
// when there is none to advertise: a symmetric NAT (the mapping is
// per-destination, so punching cannot work) or a mapping that is not a
// globally-routable public address. Pure, so the policy is unit-testable
// without a live STUN server.
func srflxCandidate(mapped netip.AddrPort, symmetric bool) *proto.Candidate {
	if symmetric || !mapped.IsValid() {
		return nil
	}
	ip := mapped.Addr().Unmap()
	if !netiface.IsPublic(ip) {
		return nil
	}
	return &proto.Candidate{Type: "srflx", Host: ip.String(), Port: int(mapped.Port())}
}
