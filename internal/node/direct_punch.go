package node

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/cand"
)

// punchTable tracks active punch sprays (signalled when a probe or QUIC
// session arrives for a token) and learned peer-reflexive (prflx) source
// addresses (at most one per token, bounded by punchTokenMax).
//
// Lock ordering: punchTable.mu may call out to isLive (which acquires
// tokenTable.mu and relayTable.mu) during prflx pruning; neither tokenTable
// nor relayTable ever acquires punchTable.mu.
type punchTable struct {
	mu    sync.Mutex
	seen  map[string]chan struct{}
	prflx map[string]proto.Candidate
}

// register installs a fresh seen channel for token before the spray goroutine
// starts so a probe answered immediately after startSpray never misses it.
func (p *punchTable) register(token string) chan struct{} {
	seen := make(chan struct{}, 1)
	p.mu.Lock()
	if p.seen == nil {
		p.seen = map[string]chan struct{}{}
	}
	p.seen[token] = seen
	p.mu.Unlock()
	return seen
}

// unregister removes seen for token if it is still the registered channel.
func (p *punchTable) unregister(token string, seen chan struct{}) {
	p.mu.Lock()
	if p.seen[token] == seen {
		delete(p.seen, token)
	}
	p.mu.Unlock()
}

// signal wakes any spray waiting on tok, non-blocking.
func (p *punchTable) signal(tok string) {
	p.mu.Lock()
	ch := p.seen[tok]
	p.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// hasSpray reports whether a spray for token is currently registered.
func (p *punchTable) hasSpray(token string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.seen[token]
	return ok
}

// learnPrflx records the observed source address of a valid-token probe as a
// prflx candidate for tok, at most once per token and bounded by punchTokenMax.
// It returns (cand, true) only when tok had no prflx recorded yet.
func (p *punchTable) learnPrflx(tok string, addr net.Addr, isLive func(string) bool) (proto.Candidate, bool) {
	ap, ok := parseProbeAddr(addr)
	if !ok {
		return proto.Candidate{}, false
	}
	c := proto.Candidate{Type: "prflx", Host: ap.Addr().String(), Port: int(ap.Port())}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.prflx == nil {
		p.prflx = map[string]proto.Candidate{}
	}
	if _, exists := p.prflx[tok]; exists {
		return proto.Candidate{}, false
	}
	for k := range p.prflx {
		if !isLive(k) {
			delete(p.prflx, k)
		}
	}
	if len(p.prflx) >= punchTokenMax {
		for k := range p.prflx {
			delete(p.prflx, k)
			break
		}
	}
	p.prflx[tok] = c
	return c, true
}

// getPrflx returns the learned prflx candidate for tok, if any.
func (p *punchTable) getPrflx(tok string) (proto.Candidate, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.prflx[tok]
	return c, ok
}

// prflxLen returns the number of recorded prflx entries.
func (p *punchTable) prflxLen() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.prflx)
}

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
	return d.punch.learnPrflx(tok, addr, func(k string) bool {
		return (d.tokens != nil && d.tokens.valid(k)) || (d.relays != nil && d.relays.valid(k))
	})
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
	d.punch.signal(tok)
}

// startSpray begins spraying punch probes at cands for token and returns a stop
// function that ends the spray early (idempotent, safe to call after the spray
// has already stopped). It registers the token's seen channel synchronously,
// under punch.mu, *before* the spray goroutine runs, so a probe answered — or a
// stop() raced — immediately after startSpray never misses the channel. The
// goroutine owns deregistration.
func (d *directLink) startSpray(token string, cands []proto.Candidate) func() {
	// When TUNN_DIRECT_ADVERTISE steers direct UDP through a test fault proxy,
	// spraying directly from the node's unproxied UDP socket would leak the raw
	// port to the caller's punchWaiter and bypass the fault proxy.
	if _, ok := parseDirectAdvertise(); ok {
		return func() {}
	}
	seen := d.punch.register(token)
	stop := make(chan struct{})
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
	defer d.punch.unregister(token, seen)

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
