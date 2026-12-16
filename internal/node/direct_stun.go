package node

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"tunn.sh/internal/cand"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// handleProbe answers a valid ping with a pong, records the observed source
// address as a peer-reflexive (prflx) candidate at most once per token, and
// signals the punch as seen (so any previous spray stops). On the first valid
// ping for a token it also starts a single bounded spray to the learned prflx
// address so the node's path reaches back to the caller's actual NAT mapping
// even if the caller's advertised srflx came from a different (split-tunnel)
// exit or the initial pong is lost. A pong only records/signals. An
// invalid/expired token or oversized probe is ignored, so the node never
// answers a scanner or a stale peer.
func (d *directLink) handleProbe(b []byte, addr net.Addr) {
	tok := proto.PunchToken(b)
	if len(tok) == 0 || len(b) > punchProbeMax || (!d.tokens.valid(tok) && !d.relays.valid(tok) && !d.validLANToken(tok, addr)) {
		return
	}
	prflx, learned := d.learnPrflx(tok, addr)
	d.signalPunch(tok)
	if proto.PunchKind(b) == proto.PunchKindPing {
		_, _ = d.quicTr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPong, tok), addr)
		if learned {
			d.startSpray(tok, []proto.Candidate{prflx})
		}
	}
}

// learnPrflx records the observed source address of a valid-token probe as a
// prflx candidate for tok, at most once per token and bounded by punchTokenMax.
// It returns (cand, true) only when tok had no prflx recorded yet.
func (d *directLink) learnPrflx(tok string, addr net.Addr) (proto.Candidate, bool) {
	ap, ok := parseProbeAddr(addr)
	if !ok {
		return proto.Candidate{}, false
	}
	cand := proto.Candidate{Type: "prflx", Host: ap.Addr().String(), Port: int(ap.Port())}
	d.punchMu.Lock()
	defer d.punchMu.Unlock()
	if d.punchPrflx == nil {
		d.punchPrflx = map[string]proto.Candidate{}
	}
	if _, exists := d.punchPrflx[tok]; exists {
		return proto.Candidate{}, false
	}
	for k := range d.punchPrflx {
		if (d.tokens == nil || !d.tokens.valid(k)) && (d.relays == nil || !d.relays.valid(k)) {
			delete(d.punchPrflx, k)
		}
	}
	if len(d.punchPrflx) >= punchTokenMax {
		for k := range d.punchPrflx {
			delete(d.punchPrflx, k)
			break
		}
	}
	d.punchPrflx[tok] = cand
	return cand, true
}

// parseProbeAddr extracts a usable unicast IP:port from a received probe's
// source address, unmapping IPv4-in-IPv6 addresses.
func parseProbeAddr(addr net.Addr) (netip.AddrPort, bool) {
	if addr == nil {
		return netip.AddrPort{}, false
	}
	var ap netip.AddrPort
	if ua, ok := addr.(*net.UDPAddr); ok && ua.IP != nil {
		ip, ok := netip.AddrFromSlice(ua.IP)
		if !ok || ua.Port <= 0 || ua.Port > 65535 {
			return netip.AddrPort{}, false
		}
		ap = netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port))
	} else {
		parsed, err := netip.ParseAddrPort(addr.String())
		if err != nil {
			return netip.AddrPort{}, false
		}
		ap = netip.AddrPortFrom(parsed.Addr().Unmap(), parsed.Port())
	}
	if !ap.IsValid() || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() {
		return netip.AddrPort{}, false
	}
	return ap, true
}

// signalPunch wakes any spray waiting on tok, non-blocking.
func (d *directLink) signalPunch(tok string) {
	d.punchMu.Lock()
	ch := d.punchSeen[tok]
	d.punchMu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// startSpray begins spraying punch probes at cands for token and returns a stop
// function that ends the spray early (idempotent, safe to call after the spray
// has already stopped). It registers the token's seen channel synchronously,
// under punchMu, *before* the spray goroutine runs, so a probe answered — or a
// stop() raced — immediately after startSpray never misses the channel. The
// goroutine owns deregistration.
func (d *directLink) startSpray(token string, cands []proto.Candidate) func() {
	// When TUNN_DIRECT_ADVERTISE steers direct UDP through a test fault proxy,
	// spraying directly from the node's unproxied UDP socket would leak the raw
	// port to the caller's punchWaiter and bypass the fault proxy.
	if _, ok := parseDirectAdvertise(); ok {
		return func() {}
	}
	seen := make(chan struct{}, 1)
	stop := make(chan struct{})
	d.punchMu.Lock()
	d.punchSeen[token] = seen
	d.punchMu.Unlock()
	go d.spray(token, cands, seen, stop)
	var once sync.Once
	return func() { once.Do(func() { close(stop) }) }
}

// spray sends punch pings to cands with a capped doubling backoff —
// punchSprayInitial (25ms) → 50ms → punchSprayInterval (100ms) — for up to
// punchSprayDuration, stopping early once a probe is answered, stop is closed,
// or the QUIC session lands. It runs in its own goroutine (bounded). seen is
// registered by startSpray; this goroutine only removes it on exit.
func (d *directLink) spray(token string, cands []proto.Candidate, seen chan struct{}, stop <-chan struct{}) {
	defer func() {
		d.punchMu.Lock()
		if d.punchSeen[token] == seen {
			delete(d.punchSeen, token)
		}
		d.punchMu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), punchSprayDuration)
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-stop:
			cancel()
		case <-d.closed:
			cancel()
		case <-stopWatch:
		}
	}()
	cands = cand.FilterRoutableLocal(cand.SynthesizeNAT64(ctx, cands))
	close(stopWatch)
	cancel()

	var addrs []*net.UDPAddr
	for _, c := range cands {
		addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
		if err != nil {
			continue
		}
		addrs = append(addrs, addr)
	}
	if len(addrs) == 0 {
		return
	}
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, token)
	fire := func() {
		for _, a := range addrs {
			_, _ = d.quicTr.WriteTo(pkt, a)
		}
	}
	fire()
	delay := punchSprayInitial
	timer := time.NewTimer(delay)
	defer timer.Stop()
	deadline := time.NewTimer(punchSprayDuration)
	defer deadline.Stop()
	for {
		select {
		case <-seen:
			return
		case <-stop:
			return
		case <-deadline.C:
			return
		case <-d.closed:
			return
		case <-timer.C:
			fire()
			delay *= 2
			if delay > punchSprayInterval {
				delay = punchSprayInterval
			}
			timer.Reset(delay)
		}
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
		d.cancelStunRefresh()
		d.stunWG.Wait()
	}()
	sub := d.subscribeNetmon
	if sub == nil {
		sub = netmon.Subscribe
	}
	changes, unsub := sub(ctx)
	if unsub != nil {
		defer unsub()
	}

	var tickC <-chan time.Time
	if !d.stun.disabled() {
		d.refreshStun(ctx, true)
		interval := d.keepaliveInterval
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

func (d *directLink) cancelStunRefresh() {
	d.stunCancelMu.Lock()
	cancel := d.stunCancel
	d.stunCancel = nil
	d.stunCancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (d *directLink) startAsyncStunRefresh(ctx context.Context, gen uint64) {
	select {
	case <-d.closed:
		return
	default:
	}
	rctx, rcancel := context.WithCancel(ctx)
	d.stunCancelMu.Lock()
	prev := d.stunCancel
	d.stunCancel = rcancel
	d.stunCancelMu.Unlock()
	if prev != nil {
		prev()
	}
	d.stunWG.Add(1)
	go func() {
		defer d.stunWG.Done()
		defer rcancel()
		d.stunMu.Lock()
		defer d.stunMu.Unlock()
		if rctx.Err() != nil {
			return
		}
		d.clearStunKeepaliveCache()
		d.refreshStunLocked(rctx, false, gen)
	}()
}

// networkChanged reacts to a netmon event (an interface switch or a wake from
// sleep): it immediately clears stale STUN state, publishes the fresh local
// host candidates and reloads mDNS without blocking on WAN STUN, then kicks off
// an asynchronous STUN refresh fenced by stunGen.
func (d *directLink) networkChanged(ctx context.Context) {
	var gen uint64
	if !d.stun.disabled() {
		d.cancelStunRefresh()
		d.mu.Lock()
		d.stunGen++
		gen = d.stunGen
		d.srflx = nil
		d.srflx6 = nil
		d.nat = ""
		d.mu.Unlock()
	}
	d.publish()
	d.reloadMDNS()
	d.refreshStatus()
	if !d.stun.disabled() {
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

func (d *directLink) clearStunKeepaliveCache() {
	d.stunPrimaryV4 = nil
	d.stunPrimaryV6 = nil
	d.stunLastV4Mapped = netip.AddrPort{}
	d.stunLastV6Mapped = netip.AddrPort{}
	d.stunKeepaliveFails = 0
}

// keepaliveStun performs a lightweight steady-state STUN keepalive against the
// cached primary STUN IP(s) without DNS resolution or secondary probes. It
// falls back to a full refreshStun when no primary is cached yet, when the
// observed mapping changes, or after stunKeepaliveFailThreshold consecutive
// failures.
func (d *directLink) keepaliveStun(ctx context.Context) {
	if !d.stunMu.TryLock() {
		return
	}
	defer d.stunMu.Unlock()
	if d.stunPrimaryV4 == nil || !d.stunLastV4Mapped.IsValid() || d.natClass() == "" {
		d.refreshStunLocked(ctx, false, 0)
		return
	}
	d.stunKeepaliveCount.Add(1)
	rctx, cancel := context.WithTimeout(ctx, stunRefreshTimeout)
	defer cancel()
	mappedV4, err := stun.Bind(rctx, d.stunPC, d.stunPrimaryV4)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		d.stunKeepaliveFails++
		if d.stunKeepaliveFails >= stunKeepaliveFailThreshold {
			d.clearStunKeepaliveCache()
			d.refreshStunLocked(ctx, false, 0)
		}
		return
	}
	if mappedV4 != d.stunLastV4Mapped {
		d.stunKeepaliveFails = 0
		d.refreshStunLocked(ctx, false, 0)
		return
	}
	if d.stunPrimaryV6 != nil && d.stunLastV6Mapped.IsValid() {
		mappedV6, v6err := stun.Bind(rctx, d.stunPC, d.stunPrimaryV6)
		if v6err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return
			}
			d.stunKeepaliveFails++
			if d.stunKeepaliveFails >= stunKeepaliveFailThreshold {
				d.clearStunKeepaliveCache()
				d.refreshStunLocked(ctx, false, 0)
			}
			return
		}
		if mappedV6 != d.stunLastV6Mapped {
			d.stunKeepaliveFails = 0
			d.refreshStunLocked(ctx, false, 0)
			return
		}
	}
	d.stunKeepaliveFails = 0
}

// refreshStun re-learns the node's IPv4 srflx mapping, IPv4 symmetric-NAT
// verdict, and (when a global IPv6 address is present locally) IPv6 srflx
// mapping, pushing a candidates refresh whenever any of them changed. On an
// IPv4 symmetric NAT the IPv4 srflx is dropped, while any learned IPv6 srflx
// is kept.
func (d *directLink) refreshStun(ctx context.Context, initial bool) {
	d.stunMu.Lock()
	defer d.stunMu.Unlock()
	d.refreshStunLocked(ctx, initial, 0)
}

func (d *directLink) refreshStunLocked(ctx context.Context, initial bool, gen uint64) {
	if gen == 0 {
		d.mu.Lock()
		gen = d.stunGen
		d.mu.Unlock()
	}
	d.stunRefreshCount.Add(1)
	rctx, cancel := context.WithTimeout(ctx, stunRefreshTimeout)
	defer cancel()
	wantV6 := netiface.HasRoutedPublicIPv6(netiface.List())
	v4Legs, v6s, err := stun.ResolveDual(rctx, d.stun.Primary, d.stun.Secondaries, wantV6)
	if err != nil {
		if initial {
			fmt.Fprintf(d.log, "tunn.sh: stun: %v (srflx disabled)\n", err)
		}
		return
	}
	res, err := stun.DetectNATDual(rctx, d.stunPC, v4Legs, v6s, stunV6Grace)
	if err != nil {
		return
	}
	if ctx.Err() != nil {
		return
	}

	mappedV4 := res.V4.EffectiveMapped()
	newSrflx := srflxCandidate(mappedV4, res.V4.Class == stun.NATSymmetric)
	newSrflx6 := srflxCandidate(res.V6, false)

	d.mu.Lock()
	if d.stunGen != gen {
		d.mu.Unlock()
		return
	}
	changed := false
	if res.V4.Class != "" && d.nat != res.V4.Class {
		d.nat = res.V4.Class
		changed = true
	}
	if !sameCandidate(d.srflx, newSrflx) {
		d.srflx = newSrflx
		changed = true
	}
	if !sameCandidate(d.srflx6, newSrflx6) {
		d.srflx6 = newSrflx6
		changed = true
	}
	d.mu.Unlock()

	if idx := res.V4.EffectiveLeg(); idx >= 0 && idx < len(v4Legs) && v4Legs[idx].Addr != nil {
		d.stunPrimaryV4 = v4Legs[idx].Addr
	} else if len(v4Legs) > 0 && v4Legs[0].Addr != nil {
		d.stunPrimaryV4 = v4Legs[0].Addr
	} else {
		d.stunPrimaryV4 = nil
	}
	d.stunPrimaryV6 = v6s
	d.stunLastV4Mapped = mappedV4
	d.stunLastV6Mapped = res.V6
	d.stunKeepaliveFails = 0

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

const (
	// maxPunchCandidates caps the total candidate list a node will spray for
	// one punch token, so a hostile PunchReq cannot amplify outbound probes.
	maxPunchCandidates = 16
	// punchPredictWindow is the number of ports sprayed around a symmetric
	// caller's predicted next NAT port (p2 + (p2 - p1)). Centered on the
	// prediction (pred-5 .. pred+5), it absorbs negative strides (reversed
	// dual-STUN ordering) and a few intervening NAT allocations while staying
	// within maxPunchCandidates.
	punchPredictWindow = 11
)

// usableCandidates keeps only the caller candidates a node may dial: a literal
// IP, a real port, routable from this host's local interfaces, and not an
// address that can never be a peer (unspecified, multicast). Loopback is kept:
// a caller and node on the same host is a real case. Unroutable IPv6
// candidates are dropped before maxPunchCandidates is applied so they cannot
// crowd out routable candidates. When the filtered set contains a symmetric
// caller's ("srflx", "srflx-alt") pair on the same host with different ports,
// it expands a bounded port-stride prediction window around p2 + (p2 - p1).
// The list is capped at maxPunchCandidates both before and after expansion so
// a hostile PunchReq cannot make the node spray wide.
func usableCandidates(in []proto.Candidate) []proto.Candidate {
	in = cand.FilterRoutableLocal(in)
	out := make([]proto.Candidate, 0, min(len(in), maxPunchCandidates))
	for _, c := range in {
		if len(out) >= maxPunchCandidates {
			break
		}
		ip, err := netip.ParseAddr(c.Host)
		if err != nil || ip.IsUnspecified() || ip.IsMulticast() {
			continue
		}
		if c.Port <= 0 || c.Port > 65535 {
			continue
		}
		if c.Type != "host" && c.Type != "srflx" && c.Type != proto.CandidateSRFLXAlt {
			continue
		}
		out = append(out, c)
	}
	return expandPredictedPorts(out)
}

// expandPredictedPorts looks for a symmetric caller's ("srflx", "srflx-alt")
// pair on the same IP with distinct ports (p1, p2) and expands a bounded
// center-outward window of punchPredictWindow ports around pred = p2 + (p2 - p1)
// (clamped to 1..65535). Non-host candidates and predicted ports are placed
// ahead of host candidates so excess local interface addresses cannot crowd out
// the predicted WAN ports, and the total list is re-capped at
// maxPunchCandidates.
func expandPredictedPorts(cands []proto.Candidate) []proto.Candidate {
	var (
		hostStr string
		p1, p2  int
		found   bool
	)
	for _, c1 := range cands {
		if c1.Type != "srflx" {
			continue
		}
		ip1, err := netip.ParseAddr(c1.Host)
		if err != nil {
			continue
		}
		ip1 = ip1.Unmap()
		for _, c2 := range cands {
			if c2.Type != proto.CandidateSRFLXAlt || c2.Port == c1.Port {
				continue
			}
			ip2, err := netip.ParseAddr(c2.Host)
			if err != nil || ip2.Unmap() != ip1 {
				continue
			}
			hostStr = ip1.String()
			p1, p2 = c1.Port, c2.Port
			found = true
			break
		}
		if found {
			break
		}
	}
	if !found {
		return cands
	}

	type candKey struct {
		ip   netip.Addr
		port int
	}
	seen := make(map[candKey]struct{}, maxPunchCandidates)
	out := make([]proto.Candidate, 0, maxPunchCandidates)
	appendCand := func(c proto.Candidate) {
		if len(out) >= maxPunchCandidates {
			return
		}
		ip, err := netip.ParseAddr(c.Host)
		if err != nil {
			return
		}
		k := candKey{ip: ip.Unmap(), port: c.Port}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		out = append(out, c)
	}

	// Keep non-host candidates (srflx, srflx-alt, srflx6) first.
	for _, c := range cands {
		if c.Type != "host" {
			appendCand(c)
		}
	}

	// Expand punchPredictWindow ports centered on pred = p2 + (p2 - p1),
	// ordered center-outward (0, +1, -1, +2, -2, ...) so capping preserves the
	// closest predictions in both directions regardless of stride sign.
	pred := p2 + (p2 - p1)
	emitted := 0
	for step := 0; emitted < punchPredictWindow; step++ {
		if step == 0 {
			if pred >= 1 && pred <= 65535 {
				appendCand(proto.Candidate{Type: "srflx", Host: hostStr, Port: pred})
			}
			emitted++
			continue
		}
		if emitted < punchPredictWindow {
			if p := pred + step; p >= 1 && p <= 65535 {
				appendCand(proto.Candidate{Type: "srflx", Host: hostStr, Port: p})
			}
			emitted++
		}
		if emitted < punchPredictWindow {
			if p := pred - step; p >= 1 && p <= 65535 {
				appendCand(proto.Candidate{Type: "srflx", Host: hostStr, Port: p})
			}
			emitted++
		}
	}

	// Preserve remaining host candidates up to maxPunchCandidates.
	for _, c := range cands {
		if c.Type == "host" {
			appendCand(c)
		}
	}
	return out
}

// ── in-room peer relay (rung 3) ─────────────────────────────────────────────
