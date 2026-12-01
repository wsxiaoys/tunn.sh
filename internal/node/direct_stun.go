package node

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// handleProbe answers a valid ping with a pong and signals the punch as seen
// (so its spray can stop). A pong only signals. An invalid/expired token is
// ignored, so the node never answers a scanner or a stale peer.
func (d *directLink) handleProbe(b []byte, addr net.Addr) {
	tok := proto.PunchToken(b)
	if len(tok) == 0 || len(b) > punchProbeMax || (!d.tokens.valid(tok) && !d.relays.valid(tok)) {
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

// spray sends punch pings to cands every punchSprayInterval for up to
// punchSprayDuration, stopping early once a probe is answered or the QUIC
// session lands. It runs in its own goroutine (bounded).
func (d *directLink) spray(token string, cands []proto.Candidate) {
	seen := make(chan struct{}, 1)
	d.punchMu.Lock()
	d.punchSeen[token] = seen
	d.punchMu.Unlock()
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
	ticker := time.NewTicker(punchSprayInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(punchSprayDuration)
	defer deadline.Stop()
	for {
		select {
		case <-seen:
			return
		case <-deadline.C:
			return
		case <-d.closed:
			return
		case <-ticker.C:
			fire()
		}
	}
}

// ── STUN keepalive ──────────────────────────────────────────────────────────

// netWatch is the slice of netmon.Watcher a directLink drives, so a test can
// substitute a controllable source of change events.
type netWatch interface {
	Changes() <-chan netmon.Change
	Start(ctx context.Context)
	Stop()
}

// watch returns the change watcher for this listener: the injected one in
// tests, otherwise a real netmon watcher.
func (d *directLink) watch() netWatch {
	if d.newWatch != nil {
		return d.newWatch()
	}
	return netmon.New(netmon.Config{})
}

// keepaliveLoop maintains the node's advertised candidates for the life of the
// listener: the initial STUN gather, the periodic srflx keepalive, and an
// immediate re-gather + publish whenever a userspace network change or wake is
// detected. It always runs, even with WAN STUN disabled, because a LAN switch
// still changes the host candidates the node advertises to callers, and it is
// the single goroutine that owns a STUN gather so the shared STUN socket never
// sees two overlapping transactions.
func (d *directLink) keepaliveLoop(ctx context.Context) {
	w := d.watch()
	w.Start(ctx)
	defer w.Stop()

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
		case <-w.Changes():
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
	d.refreshStatus()
}

// resolveStunPair resolves the node's primary and secondary STUN UDP addresses
// concurrently, so a slow lookup for one does not serialize the other. primary
// must resolve; secondary is nil when it is unset, "off", or unresolvable.
func resolveStunPair(primary, secondary string) (paddr, saddr *net.UDPAddr, err error) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		paddr, err = net.ResolveUDPAddr("udp", primary)
	}()
	if secondary != "" && secondary != "off" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			saddr, _ = net.ResolveUDPAddr("udp", secondary)
		}()
	}
	wg.Wait()
	if err != nil {
		return nil, nil, err
	}
	return paddr, saddr, nil
}

// refreshStun re-learns the node's srflx mapping and symmetric-NAT verdict and,
// when the srflx candidate changed, pushes a candidates refresh. On a
// symmetric NAT the srflx is dropped (advertise host only), and the caller
// skips WAN punching at no cost.
func (d *directLink) refreshStun(ctx context.Context, initial bool) {
	paddr, secondary, err := resolveStunPair(d.stun.Primary, d.stun.Secondary)
	if err != nil {
		if initial {
			fmt.Fprintf(d.log, "tunn.sh: stun: %v (srflx disabled)\n", err)
		}
		return
	}
	rctx, cancel := context.WithTimeout(ctx, stunRefreshTimeout)
	defer cancel()
	res, err := stun.DetectNAT(rctx, d.stunPC, paddr, secondary)
	if err != nil {
		return
	}
	changed := d.setNAT(res.Class)
	if d.setSrflx(srflxCandidate(res.Mapped, res.Class == stun.NATSymmetric)) {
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
	if symmetric {
		return nil
	}
	ip := mapped.Addr()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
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

// ── demux views ─────────────────────────────────────────────────────────────

// stunConn is the STUN client's view of the shared UDP socket. The raw socket
// now belongs to quic.Transport, so reads come from the non-QUIC channel that
// readNonQUIC fills and writes go through the transport (tr.WriteTo); this lets
// the STUN client gather on the same NAT mapping QUIC uses without either
// reading the other's datagrams. It satisfies stun.PacketConn.
type stunConn struct {
	tr     *quic.Transport
	ch     chan directPacket
	closed <-chan struct{}

	mu       sync.Mutex
	deadline time.Time
}

func (c *stunConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.mu.Lock()
	dl := c.deadline
	c.mu.Unlock()
	var timeout <-chan time.Time
	if !dl.IsZero() {
		t := time.NewTimer(time.Until(dl))
		defer t.Stop()
		timeout = t.C
	}
	select {
	case pk := <-c.ch:
		n := copy(p, pk.data)
		return n, pk.addr, nil
	case <-timeout:
		return 0, nil, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, nil, net.ErrClosed
	}
}

func (c *stunConn) WriteTo(p []byte, addr net.Addr) (int, error) { return c.tr.WriteTo(p, addr) }

func (c *stunConn) Close() error { return nil } // the shared socket is closed by directLink

func (c *stunConn) LocalAddr() net.Addr { return c.tr.Conn.LocalAddr() }

func (c *stunConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

func (c *stunConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

func (c *stunConn) SetWriteDeadline(time.Time) error { return nil }

// ── in-room peer relay (rung 3) ─────────────────────────────────────────────
