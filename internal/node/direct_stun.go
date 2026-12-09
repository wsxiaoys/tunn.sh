package node

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// handleProbe answers a valid ping with a pong and signals the punch as seen
// (so its spray can stop). A pong only signals. An invalid/expired token is
// ignored, so the node never answers a scanner or a stale peer.
func (d *directLink) handleProbe(b []byte, addr net.Addr) {
	tok := proto.PunchToken(b)
	if len(tok) == 0 || len(b) > punchProbeMax || (!d.tokens.valid(tok) && !d.relays.valid(tok) && !d.validLANToken(tok, addr)) {
		return
	}
	d.signalPunch(tok)
	if proto.PunchKind(b) == proto.PunchKindPing {
		_, _ = d.quicTr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPong, tok), addr)
	}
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
	sub := d.subscribeNetmon
	if sub == nil {
		sub = netmon.Subscribe
	}
	changes, unsub := sub(ctx)
	if unsub != nil {
		defer unsub()
	}

	if !d.stun.disabled() {
		d.refreshStun(ctx, true)
	}
	t := time.NewTicker(stunKeepalive)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.refreshStun(ctx, false)
		case <-changes:
			d.networkChanged(ctx)
		}
	}
}

// networkChanged reacts to a netmon event (an interface switch or a wake from
// sleep): it re-gathers the srflx when WAN STUN is on, and always pushes the
// current candidate set even if the srflx is unchanged, because the machine's
// local host addresses are exactly what a LAN move changes. Without this the
// new host candidates would not be published until the next keepalive tick
// (stunKeepalive = 25s) or a relay drop and reconnect.
func (d *directLink) networkChanged(ctx context.Context) {
	if !d.stun.disabled() {
		d.refreshStun(ctx, false)
	}
	d.publish()
	d.refreshMDNS()
	d.refreshStatus()
}

// refreshStun re-learns the node's IPv4 srflx mapping, IPv4 symmetric-NAT
// verdict, and (when a global IPv6 address is present locally) IPv6 srflx
// mapping, pushing a candidates refresh whenever any of them changed. On an
// IPv4 symmetric NAT the IPv4 srflx is dropped, while any learned IPv6 srflx
// is kept.
func (d *directLink) refreshStun(ctx context.Context, initial bool) {
	wantV6 := netiface.HasPublicIPv6(netiface.List())
	v4p, v4s, v6s, err := stun.ResolveDual(d.stun.Primary, d.stun.Secondary, wantV6)
	if err != nil {
		if initial {
			fmt.Fprintf(d.log, "tunn.sh: stun: %v (srflx disabled)\n", err)
		}
		return
	}
	rctx, cancel := context.WithTimeout(ctx, stunRefreshTimeout)
	defer cancel()
	res, err := stun.DetectNATDual(rctx, d.stunPC, v4p, v4s, v6s, 0)
	if err != nil {
		return
	}
	changed := false
	if res.V4.Class != "" && d.setNAT(res.V4.Class) {
		changed = true
	}
	if d.setSrflx(srflxCandidate(res.V4.Mapped, res.V4.Class == stun.NATSymmetric)) {
		changed = true
	}
	if d.setSrflx6(srflxCandidate(res.V6, false)) {
		changed = true
	}
	if changed {
		d.publish()
	}
	d.refreshStatus()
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

// usableCandidates keeps only the caller candidates a node may dial: a literal
// IP, a real port, and not an address that can never be a peer (unspecified,
// multicast). Loopback is kept: a caller and node on the same host is a real
// case. The list is capped so a hostile PunchReq cannot make the node spray
// wide.
func usableCandidates(in []proto.Candidate) []proto.Candidate {
	const maxPunchCandidates = 16
	out := make([]proto.Candidate, 0, len(in))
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
		if c.Type != "host" && c.Type != "srflx" {
			continue
		}
		out = append(out, c)
	}
	return out
}

// ── in-room peer relay (rung 3) ─────────────────────────────────────────────
