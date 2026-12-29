// Package natlab is an in-process userspace NAT and link-impairment simulator,
// in the spirit of Tailscale's tstest/natlab. It models a tiny virtual IPv4 WAN
// with endpoints that sit behind a Direct/Public link, a NAT (Cone or
// Symmetric), or a rule-based split-tunnel exit (AddSplit + ProxyRoute, where
// marked destinations exit through a distinct proxy NAT IP while everything
// else uses the direct NAT), plus per-link latency, jitter and loss. Each
// endpoint exposes a net.PacketConn, so production code (internal/x/link/dial,
// internal/x/link/listener) can be driven over a virtual network with real STUN, punch
// spray, QUIC and resume code paths — no root, no CAP_NET_ADMIN, no
// loopback-only shortcut.
//
// Everything is stdlib-only and deterministic: the loss PRNG is seeded, so a
// given seed replays the same drops and the tests never flake.
package natlab

import (
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/x/stun"
)

// NATKind selects how a router translates between an endpoint's private socket
// and the WAN-facing address.
type NATKind int

const (
	// Public is no NAT at all: the endpoint's socket is directly reachable at
	// its WAN address.
	Public NATKind = iota
	// Cone is an endpoint-independent mapping (EIM) with address/port
	// restriction: one stable public port for every destination, and inbound
	// allowed only from destinations the endpoint has previously sent to. This
	// is the shape that real simultaneous UDP hole punching can traverse.
	Cone
	// Symmetric assigns a distinct public port per (dstIP, dstPort) destination
	// (endpoint-dependent mapping), so the address a STUN server reports differs
	// from the one a peer would see: the dual-STUN test classifies it
	// symmetric and WAN punching cannot work.
	Symmetric
)

// Impairment is the per-endpoint link model applied to datagrams leaving the
// endpoint.
type Impairment struct {
	// Latency is the one-way delay added to every delivered datagram.
	Latency time.Duration
	// Jitter is the maximum extra delay added uniformly at random (0..Jitter).
	Jitter time.Duration
	// LossRate is the fraction of datagrams dropped, in [0,1). Applied from the
	// endpoint's seeded PRNG so a run is reproducible.
	LossRate float64
}

// FlowKey identifies a directed WAN flow by translated source and destination
// address:port.
type FlowKey struct {
	Src netip.AddrPort
	Dst netip.AddrPort
}

// FlowStats records delivered and dropped datagrams and bytes for a flow.
type FlowStats struct {
	DeliveredPackets uint64
	DeliveredBytes   uint64
	DroppedPackets   uint64
	DroppedBytes     uint64
}

// WAN is the virtual network: it owns the public address space, routes
// datagrams between endpoints by public address, and hosts minimal STUN
// responders so stun.DetectNAT runs for real over the virtual wire.
type WAN struct {
	mu     sync.Mutex
	routes map[netip.AddrPort]*Endpoint
	stun   map[netip.AddrPort]bool

	nextHost   uint32 // index for private/public host addressing
	nextNatIP  uint32 // index for NAT external addressing
	nextV6     uint32 // index for RFC 3849 global IPv6 addressing
	nextMapped uint16 // monotonic base for NAT mapped ports

	seed int64

	statsMu sync.Mutex
	stats   map[FlowKey]FlowStats
}

// New returns an empty virtual WAN. seed drives every endpoint's loss PRNG, so
// two runs with the same seed drop the same datagrams.
func New(seed int64) *WAN {
	return &WAN{
		routes:     map[netip.AddrPort]*Endpoint{},
		stun:       map[netip.AddrPort]bool{},
		stats:      map[FlowKey]FlowStats{},
		nextMapped: 40000,
		seed:       seed,
	}
}

func (w *WAN) recordDelivered(src, dst netip.AddrPort, n int) {
	w.statsMu.Lock()
	k := FlowKey{Src: src, Dst: dst}
	st := w.stats[k]
	st.DeliveredPackets++
	st.DeliveredBytes += uint64(n)
	w.stats[k] = st
	w.statsMu.Unlock()
}

func (w *WAN) recordDrop(src, dst netip.AddrPort, n int) {
	w.statsMu.Lock()
	k := FlowKey{Src: src, Dst: dst}
	st := w.stats[k]
	st.DroppedPackets++
	st.DroppedBytes += uint64(n)
	w.stats[k] = st
	w.statsMu.Unlock()
}

// ResetStats clears all recorded per-flow datagram statistics on the WAN.
func (w *WAN) ResetStats() {
	w.statsMu.Lock()
	clear(w.stats)
	w.statsMu.Unlock()
}

// Stats returns a snapshot copy of all recorded per-flow datagram statistics.
func (w *WAN) Stats() map[FlowKey]FlowStats {
	w.statsMu.Lock()
	defer w.statsMu.Unlock()
	out := make(map[FlowKey]FlowStats, len(w.stats))
	for k, v := range w.stats {
		out[k] = v
	}
	return out
}

// StatsTo returns aggregated flow statistics for all datagrams addressed to dst.
func (w *WAN) StatsTo(dst netip.AddrPort) FlowStats {
	if dst.IsValid() {
		dst = netip.AddrPortFrom(dst.Addr().Unmap(), dst.Port())
	}
	w.statsMu.Lock()
	defer w.statsMu.Unlock()
	var sum FlowStats
	for k, v := range w.stats {
		if k.Dst == dst {
			sum.DeliveredPackets += v.DeliveredPackets
			sum.DeliveredBytes += v.DeliveredBytes
			sum.DroppedPackets += v.DroppedPackets
			sum.DroppedBytes += v.DroppedBytes
		}
	}
	return sum
}

// StatsToIP returns aggregated flow statistics for all datagrams addressed to
// any port on dstIP.
func (w *WAN) StatsToIP(dstIP netip.Addr) FlowStats {
	dstIP = dstIP.Unmap()
	w.statsMu.Lock()
	defer w.statsMu.Unlock()
	var sum FlowStats
	for k, v := range w.stats {
		if k.Dst.Addr().Unmap() == dstIP {
			sum.DeliveredPackets += v.DeliveredPackets
			sum.DeliveredBytes += v.DeliveredBytes
			sum.DroppedPackets += v.DroppedPackets
			sum.DroppedBytes += v.DroppedBytes
		}
	}
	return sum
}

// SourcesTo returns the sorted list of distinct source AddrPorts that have had
// at least one datagram delivered to dst.
func (w *WAN) SourcesTo(dst netip.AddrPort) []netip.AddrPort {
	if dst.IsValid() {
		dst = netip.AddrPortFrom(dst.Addr().Unmap(), dst.Port())
	}
	w.statsMu.Lock()
	var out []netip.AddrPort
	for k, v := range w.stats {
		if k.Dst == dst && v.DeliveredPackets > 0 {
			out = append(out, k.Src)
		}
	}
	w.statsMu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].Compare(out[j]) < 0
	})
	return out
}

// Add creates an endpoint on the WAN. name is for diagnostics; kind selects the
// NAT in front of it. The endpoint is directly usable as a net.PacketConn.
func (w *WAN) Add(name string, kind NATKind) *Endpoint {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.nextHost++
	host := w.nextHost
	ep := &Endpoint{
		wan:         w,
		name:        name,
		kind:        kind,
		privateIP:   netip.AddrFrom4([4]byte{10, 0, 0, byte(host)}),
		privatePort: uint16(20000 + host),
		inbox:       make(chan dgram, 1024),
		closed:      make(chan struct{}),
		ddl:         make(chan struct{}, 1),
		rnd:         rand.New(rand.NewSource(w.seed + int64(host)*7919)),
	}
	switch kind {
	case Public:
		ep.publicIP = netip.AddrFrom4([4]byte{198, 51, 100, byte(host)})
		w.registerLocked(netip.AddrPortFrom(ep.publicIP, ep.privatePort), ep)
	case Cone, Symmetric:
		w.nextNatIP++
		ep.publicIP = netip.AddrFrom4([4]byte{203, 0, 113, byte(w.nextNatIP)})
		ep.nat = &natRouter{
			kind:       kind,
			extIP:      ep.publicIP,
			pinholes:   map[netip.AddrPort]bool{},
			sym:        map[netip.AddrPort]uint16{},
			nextMapped: w.nextMapped,
		}
		if kind == Cone {
			ep.nat.conePort = w.nextMapped
		}
		w.nextMapped += 512
	}
	return ep
}

// AddLAN creates a directly reachable RFC1918 endpoint on the virtual network
// (modelling a same-LAN host reachable without NAT at 10.0.0.x:<port>).
func (w *WAN) AddLAN(name string) *Endpoint {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.nextHost++
	host := w.nextHost
	ep := &Endpoint{
		wan:         w,
		name:        name,
		kind:        Public,
		privateIP:   netip.AddrFrom4([4]byte{10, 0, 0, byte(host)}),
		privatePort: uint16(20000 + host),
		inbox:       make(chan dgram, 1024),
		closed:      make(chan struct{}),
		ddl:         make(chan struct{}, 1),
		rnd:         rand.New(rand.NewSource(w.seed + int64(host)*7919)),
	}
	ep.publicIP = ep.privateIP
	w.registerLocked(netip.AddrPortFrom(ep.publicIP, ep.privatePort), ep)
	return ep
}

// AddSplit creates an endpoint like Add (using direct as its default exit NAT)
// and also allocates a second proxy NAT router with a distinct external IP and
// port block. Destinations marked with ProxyRoute exit through the proxy NAT
// instead of the direct NAT, modelling a rule-based split-tunnel VPN where one
// STUN server exits via a proxy while direct traffic uses the real WAN IP.
func (w *WAN) AddSplit(name string, direct NATKind) *Endpoint {
	ep := w.Add(name, direct)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.nextNatIP++
	proxyIP := netip.AddrFrom4([4]byte{203, 0, 113, byte(w.nextNatIP)})
	ep.proxyNat = &natRouter{
		kind:       Cone,
		extIP:      proxyIP,
		pinholes:   map[netip.AddrPort]bool{},
		sym:        map[netip.AddrPort]uint16{},
		conePort:   w.nextMapped,
		nextMapped: w.nextMapped,
	}
	w.nextMapped += 512
	ep.proxyRoutes = map[netip.AddrPort]bool{}
	return ep
}

// STUN registers a STUN Binding responder at ip:3478 on the WAN and returns its
// address, for a production DetectNAT to query.
func (w *WAN) STUN(ip netip.Addr) netip.AddrPort {
	ap := netip.AddrPortFrom(ip, 3478)
	w.mu.Lock()
	w.stun[ap] = true
	w.mu.Unlock()
	return ap
}

func (w *WAN) registerLocked(ap netip.AddrPort, ep *Endpoint) { w.routes[ap] = ep }

func (w *WAN) unregisterLocked(ap netip.AddrPort) { delete(w.routes, ap) }

func (w *WAN) lookup(ap netip.AddrPort) *Endpoint {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.routes[ap]
}

func (w *WAN) isSTUN(ap netip.AddrPort) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stun[ap]
}

// natRouter is the per-endpoint NAT translation state.
type natRouter struct {
	kind NATKind
	mu   sync.Mutex
	// extIP is the WAN-facing address; Rebind changes it (roaming).
	extIP netip.Addr
	// pinholes holds destinations the endpoint has sent to (Cone restriction);
	// for Symmetric it is unused and sym carries the per-destination mapping.
	pinholes map[netip.AddrPort]bool
	sym      map[netip.AddrPort]uint16
	// conePort is the single stable mapping port (Cone).
	conePort   uint16
	nextMapped uint16
}

// Endpoint is a virtual host's UDP socket: a net.PacketConn the driver code can
// bind, write to and read from, backed by the virtual WAN.
type Endpoint struct {
	wan  *WAN
	name string

	privateIP   netip.Addr
	privatePort uint16

	// stateMu protects kind, publicIP, nat, nat64Prefix, and nat64Nat.
	// Lock ordering: stateMu -> natRouter.mu -> wan.mu.
	stateMu     sync.Mutex
	kind        NATKind
	publicIP    netip.Addr
	nat         *natRouter
	nat64Prefix netip.Prefix
	nat64Nat    *natRouter

	// proxyNat and proxyRoutes model a rule-based split-tunnel exit (AddSplit +
	// ProxyRoute): datagrams to a destination in proxyRoutes translate through
	// proxyNat instead of nat. Both are nil for endpoints created with Add.
	proxyNat    *natRouter
	proxyMu     sync.Mutex
	proxyRoutes map[netip.AddrPort]bool

	v6Mu       sync.Mutex
	v6IP       netip.Addr
	v6Firewall bool
	v6Pinholes map[netip.AddrPort]bool

	imp       atomic.Pointer[Impairment]
	peerImpMu sync.Mutex
	peerImp   map[netip.AddrPort]Impairment

	blockMu        sync.Mutex
	blockedSources map[netip.AddrPort]bool
	seenSources    map[netip.AddrPort]bool

	inbox  chan dgram
	closed chan struct{}
	// ddl wakes a blocked ReadFrom when the deadline is set or changed (the
	// net.PacketConn contract: a deadline set while a read is in flight takes
	// effect immediately).
	ddl  chan struct{}
	once sync.Once

	mu       sync.Mutex
	deadline time.Time
	rnd      *rand.Rand

	blackhole   atomic.Bool
	blackholeV4 atomic.Bool
	blackholeV6 atomic.Bool
}

// dgram is one datagram queued for delivery to an endpoint.
type dgram struct {
	data []byte
	from netip.AddrPort
	to   netip.AddrPort
}

// Name returns the endpoint's diagnostic name.
func (e *Endpoint) Name() string { return e.name }

// Kind returns the endpoint's NAT kind.
func (e *Endpoint) Kind() NATKind {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	return e.kind
}

// PublicAddr is the endpoint's WAN-facing address as a peer would name it: for
// Public the socket's own port, for a Cone NAT the single stable mapping. A
// Symmetric NAT has no single mapping (it is per-destination), so this returns
// the external IP; query a STUN server for the mapping toward a given peer.
func (e *Endpoint) PublicAddr() netip.AddrPort {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if e.nat == nil {
		return netip.AddrPortFrom(e.publicIP, e.privatePort)
	}
	e.nat.mu.Lock()
	defer e.nat.mu.Unlock()
	return netip.AddrPortFrom(e.nat.extIP, e.nat.conePort)
}

// ProxyRoute marks destination ap (for example a STUN server address) to exit
// through the endpoint's proxy NAT instead of its direct NAT. Only meaningful
// on endpoints created with WAN.AddSplit; on plain Add endpoints it is a no-op.
func (e *Endpoint) ProxyRoute(ap netip.AddrPort) {
	if e.proxyNat == nil {
		return
	}
	e.proxyMu.Lock()
	if e.proxyRoutes == nil {
		e.proxyRoutes = map[netip.AddrPort]bool{}
	}
	e.proxyRoutes[ap] = true
	e.proxyMu.Unlock()
}

// isProxied reports whether outbound datagrams to dst should exit via proxyNat.
func (e *Endpoint) isProxied(dst netip.AddrPort) bool {
	if e.proxyNat == nil {
		return false
	}
	e.proxyMu.Lock()
	ok := e.proxyRoutes[dst]
	e.proxyMu.Unlock()
	return ok
}

// PrivateAddr returns the endpoint's private IPv4 address:port (unreachable
// from other endpoints across the WAN).
func (e *Endpoint) PrivateAddr() netip.AddrPort {
	return netip.AddrPortFrom(e.privateIP, e.privatePort)
}

// EnableIPv6 gives the endpoint a global unicast IPv6 address (RFC 3849
// 2001:db8::/32) on its existing socket port, modelling a dual-stack host. When
// statefulFirewall is true, unsolicited inbound IPv6 datagrams are dropped
// until the endpoint sends to that peer (an IPv6 stateful firewall); when
// false, inbound IPv6 datagrams are admitted directly.
func (e *Endpoint) EnableIPv6(statefulFirewall bool) netip.AddrPort {
	e.wan.mu.Lock()
	e.wan.nextV6++
	id := e.wan.nextV6
	var b [16]byte
	// 2001:0db8::/32 (RFC 3849 documentation prefix).
	b[0] = 0x20
	b[1] = 0x01
	b[2] = 0x0d
	b[3] = 0xb8
	b[14] = byte(id >> 8)
	b[15] = byte(id)
	ip := netip.AddrFrom16(b)
	ap := netip.AddrPortFrom(ip, e.privatePort)
	e.v6Mu.Lock()
	e.v6IP = ip
	e.v6Firewall = statefulFirewall
	if statefulFirewall {
		e.v6Pinholes = map[netip.AddrPort]bool{}
	} else {
		e.v6Pinholes = nil
	}
	e.v6Mu.Unlock()
	e.wan.registerLocked(ap, e)
	e.wan.mu.Unlock()
	return ap
}

// V6Addr returns the endpoint's global IPv6 address:port, or an invalid
// AddrPort when IPv6 is not enabled.
func (e *Endpoint) V6Addr() netip.AddrPort {
	e.v6Mu.Lock()
	ip := e.v6IP
	e.v6Mu.Unlock()
	if !ip.IsValid() {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(ip, e.privatePort)
}

// DisableIPv6 unregisters the endpoint's current IPv6 route and clears its
// IPv6 address and stateful firewall pinholes.
func (e *Endpoint) DisableIPv6() {
	e.wan.mu.Lock()
	e.v6Mu.Lock()
	if e.v6IP.IsValid() {
		e.wan.unregisterLocked(netip.AddrPortFrom(e.v6IP, e.privatePort))
	}
	e.v6IP = netip.Addr{}
	e.v6Firewall = false
	e.v6Pinholes = nil
	e.v6Mu.Unlock()
	e.wan.mu.Unlock()
}

// RebindIPv6 unregisters the endpoint's previous IPv6 route (if any), allocates
// a fresh RFC 3849 global IPv6 address, resets its stateful firewall and
// pinholes, registers the new route, and returns the new AddrPort.
func (e *Endpoint) RebindIPv6(statefulFirewall bool) netip.AddrPort {
	e.wan.mu.Lock()
	e.v6Mu.Lock()
	if e.v6IP.IsValid() {
		e.wan.unregisterLocked(netip.AddrPortFrom(e.v6IP, e.privatePort))
	}
	e.wan.nextV6++
	id := e.wan.nextV6
	var b [16]byte
	// 2001:0db8::/32 (RFC 3849 documentation prefix).
	b[0] = 0x20
	b[1] = 0x01
	b[2] = 0x0d
	b[3] = 0xb8
	b[14] = byte(id >> 8)
	b[15] = byte(id)
	ip := netip.AddrFrom16(b)
	ap := netip.AddrPortFrom(ip, e.privatePort)
	e.v6IP = ip
	e.v6Firewall = statefulFirewall
	if statefulFirewall {
		e.v6Pinholes = map[netip.AddrPort]bool{}
	} else {
		e.v6Pinholes = nil
	}
	e.wan.registerLocked(ap, e)
	e.v6Mu.Unlock()
	e.wan.mu.Unlock()
	return ap
}

// EnableNAT64 configures a 96-bit NAT64 prefix (e.g. 64:ff9b::/96) and a
// dedicated IPv4 NAT router (Cone or Symmetric) on the endpoint.
func (e *Endpoint) EnableNAT64(prefix netip.Prefix, kind NATKind) {
	if !prefix.IsValid() || !prefix.Addr().Is6() || prefix.Bits() != 96 {
		return
	}
	if kind != Cone && kind != Symmetric {
		kind = Cone
	}
	e.stateMu.Lock()
	old := e.nat64Nat
	if old != nil {
		old.mu.Lock()
	}
	e.wan.mu.Lock()
	if old != nil {
		e.unregisterNatLocked(old)
	}
	e.wan.nextNatIP++
	extIP := netip.AddrFrom4([4]byte{203, 0, 113, byte(e.wan.nextNatIP)})
	r := &natRouter{
		kind:       kind,
		extIP:      extIP,
		pinholes:   map[netip.AddrPort]bool{},
		sym:        map[netip.AddrPort]uint16{},
		nextMapped: e.wan.nextMapped,
	}
	if kind == Cone {
		r.conePort = e.wan.nextMapped
	}
	e.wan.nextMapped += 512
	e.nat64Prefix = prefix.Masked()
	e.nat64Nat = r
	e.wan.mu.Unlock()
	if old != nil {
		old.mu.Unlock()
	}
	e.stateMu.Unlock()
}

// DisableNAT64 unregisters all NAT64 IPv4 routes and disables NAT64 on the
// endpoint.
func (e *Endpoint) DisableNAT64() {
	e.stateMu.Lock()
	old := e.nat64Nat
	e.nat64Nat = nil
	e.nat64Prefix = netip.Prefix{}
	if old != nil {
		old.mu.Lock()
		e.wan.mu.Lock()
		e.unregisterNatLocked(old)
		e.wan.mu.Unlock()
		old.mu.Unlock()
	}
	e.stateMu.Unlock()
}

// unregisterNatLocked removes all WAN routes owned by r. Caller must hold r.mu
// and e.wan.mu.
func (e *Endpoint) unregisterNatLocked(r *natRouter) {
	if r.conePort != 0 {
		e.wan.unregisterLocked(netip.AddrPortFrom(r.extIP, r.conePort))
	}
	for _, port := range r.sym {
		e.wan.unregisterLocked(netip.AddrPortFrom(r.extIP, port))
	}
}

// SetImpairment installs the link model applied to outbound datagrams.
func (e *Endpoint) SetImpairment(imp Impairment) { e.imp.Store(&imp) }

// SetPeerImpairment installs an outbound link model specifically for datagrams
// addressed to peer. If peer.Port() == 0, the impairment applies to any port
// on peer.Addr() when no exact AddrPort rule matches.
func (e *Endpoint) SetPeerImpairment(peer netip.AddrPort, imp Impairment) {
	if !peer.IsValid() {
		return
	}
	key := netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port())
	e.peerImpMu.Lock()
	if e.peerImp == nil {
		e.peerImp = map[netip.AddrPort]Impairment{}
	}
	e.peerImp[key] = imp
	e.peerImpMu.Unlock()
}

// ClearPeerImpairment removes a per-peer outbound impairment rule installed by
// SetPeerImpairment.
func (e *Endpoint) ClearPeerImpairment(peer netip.AddrPort) {
	if !peer.IsValid() {
		return
	}
	key := netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port())
	e.peerImpMu.Lock()
	delete(e.peerImp, key)
	e.peerImpMu.Unlock()
}

// BlockSource silently blackholes a specific peer AddrPort on this endpoint
// (both inbound datagrams from src and outbound datagrams to src), modelling a
// per-5-tuple flow blackhole while allowing new source ports to pass cleanly.
func (e *Endpoint) BlockSource(src netip.AddrPort) {
	if !src.IsValid() {
		return
	}
	key := netip.AddrPortFrom(src.Addr().Unmap(), src.Port())
	e.blockMu.Lock()
	if e.blockedSources == nil {
		e.blockedSources = map[netip.AddrPort]bool{}
	}
	e.blockedSources[key] = true
	e.blockMu.Unlock()
}

// UnblockSource removes a per-source blackhole installed by BlockSource or
// BlackholeExistingFlows.
func (e *Endpoint) UnblockSource(src netip.AddrPort) {
	if !src.IsValid() {
		return
	}
	key := netip.AddrPortFrom(src.Addr().Unmap(), src.Port())
	e.blockMu.Lock()
	delete(e.blockedSources, key)
	e.blockMu.Unlock()
}

// ClearBlockedSources removes all per-source blackhole rules on this endpoint.
func (e *Endpoint) ClearBlockedSources() {
	e.blockMu.Lock()
	clear(e.blockedSources)
	e.blockMu.Unlock()
}

// BlackholeExistingFlows blocks every peer source AddrPort that has previously
// delivered a non-STUN datagram to this endpoint, returning the sorted list of
// blocked addresses. New source ports (such as a port-hopped client socket)
// continue to pass cleanly.
func (e *Endpoint) BlackholeExistingFlows() []netip.AddrPort {
	e.blockMu.Lock()
	if e.blockedSources == nil && len(e.seenSources) > 0 {
		e.blockedSources = make(map[netip.AddrPort]bool, len(e.seenSources))
	}
	out := make([]netip.AddrPort, 0, len(e.seenSources))
	for src := range e.seenSources {
		e.blockedSources[src] = true
		out = append(out, src)
	}
	e.blockMu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].Compare(out[j]) < 0
	})
	return out
}

func (e *Endpoint) isSourceBlocked(ap netip.AddrPort) bool {
	if !ap.IsValid() {
		return false
	}
	key := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	e.blockMu.Lock()
	blocked := e.blockedSources[key]
	e.blockMu.Unlock()
	return blocked
}

func (e *Endpoint) recordSeenSource(src netip.AddrPort) {
	if !src.IsValid() || e.wan.isSTUN(src) {
		return
	}
	key := netip.AddrPortFrom(src.Addr().Unmap(), src.Port())
	e.blockMu.Lock()
	if e.seenSources == nil {
		e.seenSources = map[netip.AddrPort]bool{}
	}
	e.seenSources[key] = true
	e.blockMu.Unlock()
}

// Blackhole turns the endpoint's link down: every outbound and inbound
// datagram is dropped (no error), modelling an outage without ending the
// socket.
func (e *Endpoint) Blackhole(on bool) { e.blackhole.Store(on) }

// BlackholeIPv4 drops all outbound and inbound IPv4 datagrams on this endpoint
// independently of Blackhole and BlackholeIPv6.
func (e *Endpoint) BlackholeIPv4(on bool) { e.blackholeV4.Store(on) }

// BlackholeIPv6 drops all outbound and inbound IPv6 datagrams on this endpoint
// independently of Blackhole and BlackholeIPv4.
func (e *Endpoint) BlackholeIPv6(on bool) { e.blackholeV6.Store(on) }

// SwitchNAT dynamically transitions the endpoint's IPv4 NAT between Public,
// Cone, and Symmetric, allocating a fresh external IP (modelling roaming e.g.
// from Wi-Fi Cone to Cellular Symmetric and back), unregistering all old WAN
// routes (Public/Cone and Symmetric), clearing pinholes/sym maps, and
// registering the new Public/Cone route.
func (e *Endpoint) SwitchNAT(kind NATKind) {
	e.stateMu.Lock()
	oldNat := e.nat
	if oldNat != nil {
		oldNat.mu.Lock()
	}
	e.wan.mu.Lock()

	if oldNat == nil {
		e.wan.unregisterLocked(netip.AddrPortFrom(e.publicIP, e.privatePort))
	} else {
		e.unregisterNatLocked(oldNat)
	}

	e.kind = kind
	switch kind {
	case Public:
		e.wan.nextHost++
		e.publicIP = netip.AddrFrom4([4]byte{198, 51, 100, byte(e.wan.nextHost)})
		e.nat = nil
		e.wan.registerLocked(netip.AddrPortFrom(e.publicIP, e.privatePort), e)
	case Cone, Symmetric:
		e.wan.nextNatIP++
		extIP := netip.AddrFrom4([4]byte{203, 0, 113, byte(e.wan.nextNatIP)})
		e.publicIP = extIP
		r := &natRouter{
			kind:       kind,
			extIP:      extIP,
			pinholes:   map[netip.AddrPort]bool{},
			sym:        map[netip.AddrPort]uint16{},
			nextMapped: e.wan.nextMapped,
		}
		if kind == Cone {
			r.conePort = e.wan.nextMapped
			e.wan.registerLocked(netip.AddrPortFrom(extIP, r.conePort), e)
		}
		e.wan.nextMapped += 512
		e.nat = r
	}

	e.wan.mu.Unlock()
	if oldNat != nil {
		oldNat.mu.Unlock()
	}
	e.stateMu.Unlock()
}

// Rebind roams a NATed endpoint to a fresh external address: the old mapping and
// every pinhole are dropped, so peers still using the old address reach nothing
// until the endpoint sends again. A no-op for a Public endpoint (unless NAT64
// is active, in which case its NAT64 mapping is rebound).
func (e *Endpoint) Rebind() {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()

	if e.nat != nil {
		e.nat.mu.Lock()
		e.wan.mu.Lock()
		e.unregisterNatLocked(e.nat)
		e.wan.nextNatIP++
		e.nat.extIP = netip.AddrFrom4([4]byte{203, 0, 113, byte(e.wan.nextNatIP)})
		e.publicIP = e.nat.extIP
		e.nat.pinholes = map[netip.AddrPort]bool{}
		e.nat.sym = map[netip.AddrPort]uint16{}
		// A cone keeps its mapped port across roaming (the address is what changes);
		// re-register the route so a peer reaching the new address is admitted once
		// a pinhole exists.
		if e.nat.kind == Cone && e.nat.conePort != 0 {
			e.wan.registerLocked(netip.AddrPortFrom(e.nat.extIP, e.nat.conePort), e)
		}
		e.wan.mu.Unlock()
		e.nat.mu.Unlock()
	}

	if e.nat64Nat != nil {
		e.nat64Nat.mu.Lock()
		e.wan.mu.Lock()
		e.unregisterNatLocked(e.nat64Nat)
		e.wan.nextNatIP++
		e.nat64Nat.extIP = netip.AddrFrom4([4]byte{203, 0, 113, byte(e.wan.nextNatIP)})
		e.nat64Nat.pinholes = map[netip.AddrPort]bool{}
		e.nat64Nat.sym = map[netip.AddrPort]uint16{}
		if e.nat64Nat.kind == Cone && e.nat64Nat.conePort != 0 {
			e.wan.registerLocked(netip.AddrPortFrom(e.nat64Nat.extIP, e.nat64Nat.conePort), e)
		}
		e.wan.mu.Unlock()
		e.nat64Nat.mu.Unlock()
	}
}

// ── net.PacketConn ──────────────────────────────────────────────────────────

// LocalAddr returns the endpoint's private bind address (never nil).
func (e *Endpoint) LocalAddr() net.Addr {
	return net.UDPAddrFromAddrPort(netip.AddrPortFrom(e.privateIP, e.privatePort))
}

func (e *Endpoint) SetDeadline(t time.Time) error {
	e.mu.Lock()
	e.deadline = t
	e.mu.Unlock()
	e.wake()
	return nil
}

func (e *Endpoint) SetReadDeadline(t time.Time) error {
	e.mu.Lock()
	e.deadline = t
	e.mu.Unlock()
	e.wake()
	return nil
}

// wake nudges a blocked ReadFrom so it re-evaluates the deadline.
func (e *Endpoint) wake() {
	select {
	case e.ddl <- struct{}{}:
	default:
	}
}

func (e *Endpoint) SetWriteDeadline(time.Time) error { return nil }

// WriteTo sends one datagram toward addr (a WAN-facing peer, STUN server or
// candidate). The endpoint's NAT applies its translation, the WAN routes to the
// destination (applying that endpoint's inbound filter), and the endpoint's
// impairment may drop or delay it.
func (e *Endpoint) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-e.closed:
		return 0, net.ErrClosed
	default:
	}
	dst, ok := parseAddr(addr)
	if !ok {
		return 0, fmt.Errorf("natlab: bad address %q", addr)
	}

	if e.blackhole.Load() {
		e.wan.recordDrop(e.PublicAddr(), dst, len(p))
		return len(p), nil // dropped silently, like a link outage
	}
	if dst.Addr().Is4() && e.blackholeV4.Load() {
		e.wan.recordDrop(e.PublicAddr(), dst, len(p))
		return len(p), nil
	}
	if dst.Addr().Is6() && e.blackholeV6.Load() {
		e.wan.recordDrop(e.V6Addr(), dst, len(p))
		return len(p), nil
	}

	// NAT64 outbound path: IPv6 destination matching the endpoint's NAT64 prefix.
	if dst.Addr().Is6() {
		if dst4, src4, pfx, v6Src, ok := e.mapOutNAT64(dst); ok {
			if e.isSourceBlocked(dst) || e.isSourceBlocked(dst4) {
				e.wan.recordDrop(src4, dst4, len(p))
				return len(p), nil
			}
			imp := e.impairmentFor(dst)
			if e.lossFor(imp) {
				e.wan.recordDrop(src4, dst4, len(p))
				return len(p), nil
			}
			body := append([]byte(nil), p...)
			if e.wan.isSTUN(dst4) {
				e.answerSTUNWithReply(synth64(pfx, dst4), v6Src, src4, body, imp)
				return len(p), nil
			}
			peer := e.wan.lookup(dst4)
			if peer == nil {
				e.wan.recordDrop(src4, dst4, len(p))
				return len(p), nil
			}
			if peer.blackhole.Load() || peer.blackholeV4.Load() || peer.isSourceBlocked(src4) {
				e.wan.recordDrop(src4, dst4, len(p))
				return len(p), nil
			}
			if !peer.admitInbound(dst4, src4) {
				e.wan.recordDrop(src4, dst4, len(p))
				return len(p), nil
			}
			e.schedule(peer, dgram{data: body, from: src4, to: dst4}, imp)
			return len(p), nil
		}
	}

	src := e.mapOut(dst) // registers routes and opens pinholes as a side effect
	if !src.IsValid() {
		return len(p), nil // endpoint has no address in dst's family (e.g. IPv4-only → IPv6)
	}

	if e.isSourceBlocked(dst) {
		e.wan.recordDrop(src, dst, len(p))
		return len(p), nil
	}

	imp := e.impairmentFor(dst)

	// Seeded loss on the outbound link.
	if e.lossFor(imp) {
		e.wan.recordDrop(src, dst, len(p))
		return len(p), nil
	}

	body := append([]byte(nil), p...)

	if e.wan.isSTUN(dst) {
		e.answerSTUN(dst, src, body, imp)
		return len(p), nil
	}

	peer := e.wan.lookup(dst)
	if peer == nil {
		e.wan.recordDrop(src, dst, len(p))
		return len(p), nil // no route: silently dropped
	}
	if dst.Addr().Is4() {
		if isNAT64, admitted, v6From, v6To := peer.nat64Inbound(dst, src); isNAT64 {
			if !admitted {
				e.wan.recordDrop(src, dst, len(p))
				return len(p), nil
			}
			e.schedule(peer, dgram{data: body, from: v6From, to: v6To}, imp)
			return len(p), nil
		}
	}
	if peer.blackhole.Load() || peer.isFamilyBlackholed(dst.Addr()) || peer.isSourceBlocked(src) {
		e.wan.recordDrop(src, dst, len(p))
		return len(p), nil
	}
	if !peer.admitInbound(dst, src) {
		e.wan.recordDrop(src, dst, len(p))
		return len(p), nil // NAT inbound filter drops it (unsolicited)
	}
	e.schedule(peer, dgram{data: body, from: src, to: dst}, imp)
	return len(p), nil
}

// ReadFrom blocks for one inbound datagram, returning its payload and the
// sender's WAN-facing address (what a real NAT presents to the receiver). A
// read deadline set while a read is in flight takes effect immediately.
func (e *Endpoint) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		e.mu.Lock()
		dl := e.deadline
		e.mu.Unlock()

		var timer *time.Timer
		var timeout <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, nil, timeoutErr{}
			}
			timer = time.NewTimer(d)
			timeout = timer.C
		}

		select {
		case <-e.closed:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-e.ddl:
			if timer != nil {
				timer.Stop()
			}
			continue // a new deadline was set; re-evaluate
		case <-timeout:
			return 0, nil, timeoutErr{}
		case dg := <-e.inbox:
			if timer != nil {
				timer.Stop()
			}
			n := copy(p, dg.data)
			return n, net.UDPAddrFromAddrPort(dg.from), nil
		}
	}
}

// Close ends the socket: pending reads unblock with net.ErrClosed.
func (e *Endpoint) Close() error {
	e.once.Do(func() { close(e.closed) })
	return nil
}

// ── internals ───────────────────────────────────────────────────────────────

// mapOut translates the endpoint's private source to its WAN-facing source for
// destination dst, registering the routing entry and opening a pinhole.
func (e *Endpoint) mapOut(dst netip.AddrPort) netip.AddrPort {
	if dst.Addr().Is6() {
		e.v6Mu.Lock()
		defer e.v6Mu.Unlock()
		if !e.v6IP.IsValid() {
			return netip.AddrPort{}
		}
		if e.v6Firewall {
			e.v6Pinholes[dst] = true
		}
		return netip.AddrPortFrom(e.v6IP, e.privatePort)
	}
	if e.isProxied(dst) {
		return e.mapOutRouter(e.proxyNat, dst)
	}
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if e.nat == nil {
		return netip.AddrPortFrom(e.publicIP, e.privatePort)
	}
	return e.mapOutRouter(e.nat, dst)
}

func (e *Endpoint) mapOutRouter(r *natRouter, dst netip.AddrPort) netip.AddrPort {
	r.mu.Lock()
	defer r.mu.Unlock()
	var port uint16
	switch r.kind {
	case Cone:
		if r.conePort == 0 {
			r.conePort = r.nextMapped
		}
		port = r.conePort
		r.pinholes[dst] = true // restricted cone: sending opens the pinhole
	default: // Symmetric
		port = r.sym[dst]
		if port == 0 {
			r.nextMapped++
			port = r.nextMapped
			r.sym[dst] = port
		}
	}
	src := netip.AddrPortFrom(r.extIP, port)
	e.wan.mu.Lock()
	e.wan.registerLocked(src, e)
	e.wan.mu.Unlock()
	return src
}

func (e *Endpoint) mapOutNAT64(dst6 netip.AddrPort) (dst4, src4 netip.AddrPort, pfx netip.Prefix, v6Src netip.AddrPort, ok bool) {
	v6Src = e.V6Addr()
	if !v6Src.IsValid() {
		return netip.AddrPort{}, netip.AddrPort{}, netip.Prefix{}, netip.AddrPort{}, false
	}
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if e.nat64Nat == nil || !e.nat64Prefix.IsValid() || !e.nat64Prefix.Contains(dst6.Addr()) {
		return netip.AddrPort{}, netip.AddrPort{}, netip.Prefix{}, netip.AddrPort{}, false
	}
	a16 := dst6.Addr().As16()
	v4 := netip.AddrFrom4([4]byte{a16[12], a16[13], a16[14], a16[15]})
	dst4 = netip.AddrPortFrom(v4, dst6.Port())
	src4 = e.mapOutRouter(e.nat64Nat, dst4)
	return dst4, src4, e.nat64Prefix, v6Src, true
}

func (e *Endpoint) nat64Inbound(dst4, src4 netip.AddrPort) (isNAT64, admitted bool, v6From, v6To netip.AddrPort) {
	e.stateMu.Lock()
	r := e.nat64Nat
	pfx := e.nat64Prefix
	if r == nil || dst4.Addr() != r.extIP {
		e.stateMu.Unlock()
		return false, false, netip.AddrPort{}, netip.AddrPort{}
	}
	r.mu.Lock()
	switch r.kind {
	case Cone:
		admitted = r.pinholes[src4]
	default: // Symmetric
		port, ok := r.sym[src4]
		admitted = ok && port == dst4.Port()
	}
	r.mu.Unlock()
	e.stateMu.Unlock()

	if !admitted {
		return true, false, netip.AddrPort{}, netip.AddrPort{}
	}
	v6To = e.V6Addr()
	if !v6To.IsValid() || e.blackhole.Load() || e.blackholeV6.Load() {
		return true, false, netip.AddrPort{}, netip.AddrPort{}
	}
	v6From = synth64(pfx, src4)
	if e.isSourceBlocked(v6From) || e.isSourceBlocked(src4) {
		return true, false, netip.AddrPort{}, netip.AddrPort{}
	}
	return true, true, v6From, v6To
}

func synth64(pfx netip.Prefix, ap4 netip.AddrPort) netip.AddrPort {
	p16 := pfx.Addr().As16()
	v4 := ap4.Addr().Unmap().As4()
	copy(p16[12:16], v4[:])
	return netip.AddrPortFrom(netip.AddrFrom16(p16), ap4.Port())
}

func (e *Endpoint) isFamilyBlackholed(addr netip.Addr) bool {
	if addr.Is4() {
		return e.blackholeV4.Load()
	}
	if addr.Is6() {
		return e.blackholeV6.Load()
	}
	return false
}

// admitInbound reports whether the endpoint's NAT filter accepts a datagram
// addressed to dst arriving from src.
func (e *Endpoint) admitInbound(dst, src netip.AddrPort) bool {
	if src.Addr().Is6() {
		e.v6Mu.Lock()
		defer e.v6Mu.Unlock()
		if !e.v6IP.IsValid() {
			return false
		}
		if !e.v6Firewall {
			return true
		}
		return e.v6Pinholes[src]
	}
	var r *natRouter
	if e.proxyNat != nil && dst.Addr() == e.proxyNat.extIP {
		r = e.proxyNat
	} else {
		e.stateMu.Lock()
		r = e.nat
		e.stateMu.Unlock()
	}
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch r.kind {
	case Cone:
		return r.pinholes[src]
	default: // Symmetric: only an exact destination we sent to, on its mapping.
		port, ok := r.sym[src]
		return ok && port == dst.Port()
	}
}

// answerSTUN delivers a Binding Success Response to a request the endpoint just
// sent, reporting the source address the server observed (the endpoint's
// mapping toward that server).
func (e *Endpoint) answerSTUN(server, mapped netip.AddrPort, req []byte, imp Impairment) {
	e.answerSTUNWithReply(server, mapped, mapped, req, imp)
}

func (e *Endpoint) answerSTUNWithReply(replyFrom, replyTo, mapped netip.AddrPort, req []byte, imp Impairment) {
	msg, err := stun.Decode(req)
	if err != nil || msg.Type != stun.BindingRequest {
		return
	}
	resp := stun.EncodeBindingResponse(msg.TransactionID, mapped)
	e.schedule(e, dgram{data: resp, from: replyFrom, to: replyTo}, imp)
}

// schedule delivers dg to ep after the sender's latency/jitter, dropping it if
// the receiving endpoint has gone down meanwhile.
func (e *Endpoint) schedule(ep *Endpoint, dg dgram, imp Impairment) {
	delay := imp.Latency + e.jitterFor(imp)
	if delay <= 0 {
		e.deliver(ep, dg)
		return
	}
	time.AfterFunc(delay, func() { e.deliver(ep, dg) })
}

func (e *Endpoint) deliver(ep *Endpoint, dg dgram) {
	if ep.blackhole.Load() || ep.isFamilyBlackholed(dg.to.Addr()) || ep.isSourceBlocked(dg.from) {
		e.wan.recordDrop(dg.from, dg.to, len(dg.data))
		return
	}
	select {
	case <-ep.closed:
		e.wan.recordDrop(dg.from, dg.to, len(dg.data))
		return
	case ep.inbox <- dg:
		ep.recordSeenSource(dg.from)
		e.wan.recordDelivered(dg.from, dg.to, len(dg.data))
	default: // buffer full: drop, like a real socket
		e.wan.recordDrop(dg.from, dg.to, len(dg.data))
	}
}

func (e *Endpoint) impairment() Impairment {
	if p := e.imp.Load(); p != nil {
		return *p
	}
	return Impairment{}
}

func (e *Endpoint) impairmentFor(dst netip.AddrPort) Impairment {
	e.peerImpMu.Lock()
	if len(e.peerImp) > 0 {
		unmapped := netip.AddrPortFrom(dst.Addr().Unmap(), dst.Port())
		if imp, ok := e.peerImp[unmapped]; ok {
			e.peerImpMu.Unlock()
			return imp
		}
		if imp, ok := e.peerImp[netip.AddrPortFrom(unmapped.Addr(), 0)]; ok {
			e.peerImpMu.Unlock()
			return imp
		}
	}
	e.peerImpMu.Unlock()
	return e.impairment()
}

// lossFor draws from the seeded PRNG: true means the datagram is dropped.
func (e *Endpoint) lossFor(imp Impairment) bool {
	if imp.LossRate <= 0 {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rnd.Float64() < imp.LossRate
}

// jitterFor returns a uniform delay in [0, imp.Jitter).
func (e *Endpoint) jitterFor(imp Impairment) time.Duration {
	if imp.Jitter <= 0 {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return time.Duration(e.rnd.Int63n(int64(imp.Jitter)))
}

// parseAddr converts a net.Addr (a *net.UDPAddr from production code, or one of
// ours) to a netip.AddrPort.
func parseAddr(a net.Addr) (netip.AddrPort, bool) {
	if ua, ok := a.(*net.UDPAddr); ok && ua.IP != nil {
		ip, ok := netip.AddrFromSlice(ua.IP)
		if !ok {
			return netip.AddrPort{}, false
		}
		return netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port)), true
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.AddrPort{}, false
	}
	return ap, true
}

// timeoutErr is a net.Error whose Timeout reports true, matching the semantics
// stun's client relies on to resend a Binding Request.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "natlab: i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

var _ net.Error = timeoutErr{}
