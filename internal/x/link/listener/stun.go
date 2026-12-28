package listener

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/cand"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// stunState owns the listener's STUN gather/keepalive machinery, its learned
// external (srflx) candidates and NAT classification, and its async refresh
// lifecycle.
//
// Lock ordering within stunState:
//   - mu (STUN transaction serialization & keepalive cache; held across STUN
//     network I/O) may acquire stateMu or cancelMu, never vice versa.
//   - stateMu (fast-path published srflx / NAT / generation state) is a leaf
//     lock within stunState.
//   - cancelMu (in-flight async refresh/keepalive cancellation handle) is a leaf
//     lock, never acquired while holding stateMu and never held while calling
//     cancel().
type stunState struct {
	cfg               StunConfig
	pc                *stun.ChanConn // demultiplexed STUN view (reads non-QUIC packets; writes via quicTr)
	ch                chan stun.Datagram
	subscribeNetmon   func(context.Context) (<-chan link.NetChange, func())
	keepaliveInterval time.Duration // overrides stunKeepalive for tests; zero uses stunKeepalive

	// Observable seams for tests.
	refreshCount   atomic.Int64 // counts refreshStun invocations
	keepaliveCount atomic.Int64 // counts lightweight keepaliveStun probes

	// Published external endpoint & NAT state (guarded by stateMu).
	stateMu sync.Mutex
	gen     uint64          // incremented on each networkChanged to fence superseded STUN refreshes
	srflx   *link.Candidate // IPv4 srflx; nil when absent or symmetric NAT
	srflx6  *link.Candidate // IPv6 srflx; nil when absent
	nat     string          // NAT classification (internal/x/stun taxonomy); "" until the first gather

	// Steady-state STUN keepalive cache & transaction serialization (guarded by mu).
	mu             sync.Mutex
	primaryV4      *net.UDPAddr
	primaryV6      *net.UDPAddr
	lastV4Mapped   netip.AddrPort
	lastV6Mapped   netip.AddrPort
	keepaliveFails int

	// Async STUN refresh/keepalive lifecycle (networkChanged cancels any prior
	// refresh or keepalive). activeAsync tracks pending/in-flight async tasks so
	// a periodic keepalive tick never preempts a roam refresh.
	cancelMu    sync.Mutex
	cancel      context.CancelFunc
	activeAsync atomic.Int32
	wg          sync.WaitGroup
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

func (s *stunState) srflxPair() (*link.Candidate, *link.Candidate) {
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

func (s *stunState) setSrflx(c *link.Candidate) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if sameCandidate(s.srflx, c) {
		return false
	}
	s.srflx = c
	return true
}

func (s *stunState) setSrflx6(c *link.Candidate) bool {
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

func (s *stunState) commitRefresh(gen uint64, natClass string, newSrflx, newSrflx6 *link.Candidate) (committed, changed bool) {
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

// keepaliveLoop maintains the listener's advertised candidates for its life:
// the initial STUN gather, the periodic srflx keepalive, and an immediate
// re-gather + publish whenever a userspace network change or wake is detected.
// It always runs, even with WAN STUN disabled, because a LAN switch still
// changes the host candidates advertised to callers, and it is the single
// goroutine that owns a STUN gather so the shared STUN socket never sees two
// overlapping transactions.
func (l *Listener) keepaliveLoop(ctx context.Context) {
	defer func() {
		l.stun.cancelRefresh()
		l.stun.wg.Wait()
	}()
	var changes <-chan link.NetChange
	if sub := l.stun.subscribeNetmon; sub != nil {
		var unsub func()
		changes, unsub = sub(ctx)
		if unsub != nil {
			defer unsub()
		}
	}

	var tickC <-chan time.Time
	if !l.stun.cfg.disabled() {
		l.refreshStun(ctx, true)
		interval := l.stun.keepaliveInterval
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
			l.startAsyncKeepaliveStun(ctx)
		case _, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			l.networkChanged(ctx)
		}
	}
}

func (l *Listener) startAsyncStunRefresh(ctx context.Context, gen uint64) {
	select {
	case <-l.closed:
		return
	default:
	}
	rctx, rcancel := context.WithCancel(ctx)
	l.stun.replaceCancel(rcancel)
	l.stun.activeAsync.Add(1)
	l.stun.wg.Add(1)
	go func() {
		defer l.stun.wg.Done()
		defer l.stun.activeAsync.Add(-1)
		defer rcancel()
		l.stun.mu.Lock()
		defer l.stun.mu.Unlock()
		if rctx.Err() != nil {
			return
		}
		l.stun.clearKeepaliveCacheLocked()
		l.refreshStunLocked(rctx, false, gen)
	}()
}

// startAsyncKeepaliveStun runs keepaliveStun asynchronously under
// l.stun.replaceCancel so keepaliveLoop never blocks on STUN network I/O and
// networkChanged can immediately cancel an in-flight keepalive. If an async
// refresh or keepalive is already queued or running, the tick is skipped so a
// periodic tick never preempts a roam refresh.
func (l *Listener) startAsyncKeepaliveStun(ctx context.Context) {
	select {
	case <-l.closed:
		return
	default:
	}
	if l.stun.activeAsync.Load() > 0 {
		return
	}
	if !l.stun.mu.TryLock() {
		return
	}
	rctx, rcancel := context.WithCancel(ctx)
	l.stun.replaceCancel(rcancel)
	l.stun.activeAsync.Add(1)
	l.stun.wg.Add(1)
	go func() {
		defer l.stun.wg.Done()
		defer l.stun.activeAsync.Add(-1)
		defer rcancel()
		defer l.stun.mu.Unlock()
		if rctx.Err() != nil {
			return
		}
		l.keepaliveStunLocked(rctx)
	}()
}

// networkChanged reacts to a netmon event (an interface switch or a wake from
// sleep): it immediately clears stale STUN state, publishes the fresh local
// host candidates and reloads mDNS without blocking on WAN STUN, then kicks off
// an asynchronous STUN refresh fenced by stun.gen.
func (l *Listener) networkChanged(ctx context.Context) {
	var gen uint64
	if !l.stun.cfg.disabled() {
		l.stun.cancelRefresh()
		gen = l.stun.resetForNetworkChange()
	}
	l.publish()
	l.reloadMDNS()
	l.refreshStatus()
	if !l.stun.cfg.disabled() {
		l.startAsyncStunRefresh(ctx, gen)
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
func (l *Listener) keepaliveStun(ctx context.Context) {
	if !l.stun.mu.TryLock() {
		return
	}
	defer l.stun.mu.Unlock()
	l.keepaliveStunLocked(ctx)
}

func (l *Listener) keepaliveStunLocked(ctx context.Context) {
	if l.stun.primaryV4 == nil || !l.stun.lastV4Mapped.IsValid() || l.NATClass() == "" {
		l.refreshStunLocked(ctx, false, 0)
		return
	}
	l.stun.keepaliveCount.Add(1)
	rctx, cancel := context.WithTimeout(ctx, stunRefreshTimeout)
	defer cancel()

	wantV6 := l.stun.primaryV6 != nil && l.stun.lastV6Mapped.IsValid()
	var (
		mappedV4 netip.AddrPort
		mappedV6 netip.AddrPort
		v4OK     bool
		v6OK     bool
	)
	if !wantV6 {
		m, err := stun.Bind(rctx, l.stun.pc, l.stun.primaryV4)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return
			}
		} else {
			mappedV4, v4OK = m, true
		}
	} else {
		// Probe cached IPv4 and IPv6 primaries concurrently over the shared
		// STUN ChanConn via DetectNATDual's transaction-ID demultiplexer.
		legs := []stun.Leg{{Server: l.stun.primaryV4.String(), Addr: l.stun.primaryV4}}
		res, err := stun.DetectNATDual(rctx, l.stun.pc, legs, l.stun.primaryV6, stunV6Grace)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return
			}
		} else {
			if res.V4.Mapped.IsValid() {
				mappedV4, v4OK = res.V4.Mapped, true
			}
			if res.V6.IsValid() {
				mappedV6, v6OK = res.V6, true
			}
		}
	}
	if !v4OK || (wantV6 && !v6OK) {
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		l.stun.keepaliveFails++
		if l.stun.keepaliveFails >= stunKeepaliveFailThreshold {
			l.stun.clearKeepaliveCacheLocked()
			l.refreshStunLocked(ctx, false, 0)
		}
		return
	}
	if mappedV4 != l.stun.lastV4Mapped || (wantV6 && mappedV6 != l.stun.lastV6Mapped) {
		l.stun.keepaliveFails = 0
		l.refreshStunLocked(ctx, false, 0)
		return
	}
	l.stun.keepaliveFails = 0
}

// refreshStun re-learns the listener's IPv4 srflx mapping, IPv4 symmetric-NAT
// verdict, and (when a global IPv6 address is present locally) IPv6 srflx
// mapping, pushing a candidates refresh whenever any of them changed. On an
// IPv4 symmetric NAT the IPv4 srflx is dropped, while any learned IPv6 srflx
// is kept.
func (l *Listener) refreshStun(ctx context.Context, initial bool) {
	l.stun.mu.Lock()
	defer l.stun.mu.Unlock()
	l.refreshStunLocked(ctx, initial, 0)
}

func (l *Listener) refreshStunLocked(ctx context.Context, initial bool, gen uint64) {
	if gen == 0 {
		gen = l.stun.currentGen()
	}
	l.stun.refreshCount.Add(1)
	rctx, cancel := context.WithTimeout(ctx, stunRefreshTimeout)
	defer cancel()
	wantV6 := netiface.HasRoutedPublicIPv6(netiface.List())
	res, err := stun.GatherDual(rctx, l.stun.pc, l.stun.cfg.Primary, l.stun.cfg.Secondaries, wantV6, stunV6Grace)
	if err != nil {
		if initial && errors.Is(err, stun.ErrResolve) {
			fmt.Fprintf(l.log, "tunn.sh: stun: %v (srflx disabled)\n", err)
		}
		return
	}
	if ctx.Err() != nil {
		return
	}

	mappedV4 := res.V4.EffectiveMapped()
	newSrflx := srflxCandidate(mappedV4, res.V4.Class == stun.NATSymmetric)
	newSrflx6 := srflxCandidate(res.V6, false)

	committed, changed := l.stun.commitRefresh(gen, res.V4.Class, newSrflx, newSrflx6)
	if !committed {
		return
	}

	if idx := res.V4.EffectiveLeg(); idx >= 0 && idx < len(res.V4.Legs) && res.V4.Legs[idx].Addr != nil {
		l.stun.primaryV4 = res.V4.Legs[idx].Addr
	} else if len(res.V4.Legs) > 0 && res.V4.Legs[0].Addr != nil {
		l.stun.primaryV4 = res.V4.Legs[0].Addr
	} else {
		l.stun.primaryV4 = nil
	}
	l.stun.primaryV6 = res.V6Server
	l.stun.lastV4Mapped = mappedV4
	l.stun.lastV6Mapped = res.V6
	l.stun.keepaliveFails = 0

	if changed {
		l.publish()
	}
	l.refreshStatus()
}

func sameCandidate(a, b *link.Candidate) bool {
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
func srflxCandidate(mapped netip.AddrPort, symmetric bool) *link.Candidate {
	if symmetric {
		return nil
	}
	return cand.SRFLXCandidate(mapped)
}
