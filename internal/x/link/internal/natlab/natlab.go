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
}

// New returns an empty virtual WAN. seed drives every endpoint's loss PRNG, so
// two runs with the same seed drop the same datagrams.
func New(seed int64) *WAN {
	return &WAN{
		routes:     map[netip.AddrPort]*Endpoint{},
		stun:       map[netip.AddrPort]bool{},
		nextMapped: 40000,
		seed:       seed,
	}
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
	// portMaps holds explicit inbound port-forwarding rules (e.g. PCP /
	// NAT-PMP / UPnP) keyed by external UDP port; portMapPeers remembers which
	// mapped external port admitted a remote peer so outbound replies reuse
	// that exact external port.
	portMaps     map[uint16]bool
	portMapPeers map[netip.AddrPort]uint16
	// conePort is the single stable mapping port (Cone).
	conePort   uint16
	nextMapped uint16
}

// Endpoint is a virtual host's UDP socket: a net.PacketConn the driver code can
// bind, write to and read from, backed by the virtual WAN.
type Endpoint struct {
	wan  *WAN
	name string
	kind NATKind

	privateIP   netip.Addr
	privatePort uint16
	publicIP    netip.Addr

	nat *natRouter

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

	imp atomic.Pointer[Impairment]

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

	blackhole atomic.Bool
}

// dgram is one datagram queued for delivery to an endpoint.
type dgram struct {
	data []byte
	from netip.AddrPort
}

// Name returns the endpoint's diagnostic name.
func (e *Endpoint) Name() string { return e.name }

// Kind returns the endpoint's NAT kind.
func (e *Endpoint) Kind() NATKind { return e.kind }

// PublicAddr is the endpoint's WAN-facing address as a peer would name it: for
// Public the socket's own port, for a Cone NAT the single stable mapping. A
// Symmetric NAT has no single mapping (it is per-destination), so this returns
// the external IP; query a STUN server for the mapping toward a given peer.
func (e *Endpoint) PublicAddr() netip.AddrPort {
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

// SetImpairment installs the link model applied to outbound datagrams.
func (e *Endpoint) SetImpairment(imp Impairment) { e.imp.Store(&imp) }

// Blackhole turns the endpoint's link down: every outbound and inbound
// datagram is dropped (no error), modelling an outage without ending the
// socket.
func (e *Endpoint) Blackhole(on bool) { e.blackhole.Store(on) }

// AddPortMap installs an explicit inbound UDP port-forwarding rule on the
// endpoint's NAT router (modelling PCP / NAT-PMP / UPnP IGD). Unsolicited
// inbound WAN datagrams arriving at (extIP, extPort) are admitted and routed
// to the endpoint, and outbound replies to those peers reuse extPort. When
// extPort is 0, the router allocates a fresh external port. Returns the mapped
// public AddrPort (or the endpoint's PublicAddr for a Public endpoint).
func (e *Endpoint) AddPortMap(extPort uint16) netip.AddrPort {
	if e.nat == nil {
		return netip.AddrPortFrom(e.publicIP, e.privatePort)
	}
	e.nat.mu.Lock()
	defer e.nat.mu.Unlock()
	if extPort == 0 {
		e.nat.nextMapped++
		extPort = e.nat.nextMapped
	}
	if e.nat.portMaps == nil {
		e.nat.portMaps = map[uint16]bool{}
	}
	e.nat.portMaps[extPort] = true
	ap := netip.AddrPortFrom(e.nat.extIP, extPort)
	e.wan.mu.Lock()
	e.wan.registerLocked(ap, e)
	e.wan.mu.Unlock()
	return ap
}

// RemovePortMap deletes an explicit inbound UDP port-forwarding rule installed
// by AddPortMap.
func (e *Endpoint) RemovePortMap(extPort uint16) {
	if e.nat == nil || extPort == 0 {
		return
	}
	e.nat.mu.Lock()
	defer e.nat.mu.Unlock()
	delete(e.nat.portMaps, extPort)
	for peer, p := range e.nat.portMapPeers {
		if p == extPort {
			delete(e.nat.portMapPeers, peer)
		}
	}
	e.wan.mu.Lock()
	e.wan.unregisterLocked(netip.AddrPortFrom(e.nat.extIP, extPort))
	e.wan.mu.Unlock()
}

// Rebind roams a NATed endpoint to a fresh external address: the old mapping and
// every pinhole are dropped, so peers still using the old address reach nothing
// until the endpoint sends again. A no-op for a Public endpoint.
func (e *Endpoint) Rebind() {
	if e.nat == nil {
		return
	}
	e.nat.mu.Lock()
	oldIP := e.nat.extIP
	oldPort := e.nat.conePort
	e.wan.mu.Lock()
	e.wan.unregisterLocked(netip.AddrPortFrom(oldIP, oldPort))
	for p := range e.nat.portMaps {
		e.wan.unregisterLocked(netip.AddrPortFrom(oldIP, p))
	}
	e.wan.nextNatIP++
	e.nat.extIP = netip.AddrFrom4([4]byte{203, 0, 113, byte(e.wan.nextNatIP)})
	e.publicIP = e.nat.extIP
	e.nat.pinholes = map[netip.AddrPort]bool{}
	e.nat.sym = map[netip.AddrPort]uint16{}
	e.nat.portMaps = nil
	e.nat.portMapPeers = nil
	// A cone keeps its mapped port across roaming (the address is what changes);
	// re-register the route so a peer reaching the new address is admitted once
	// a pinhole exists.
	if e.nat.kind == Cone && e.nat.conePort != 0 {
		e.wan.registerLocked(netip.AddrPortFrom(e.nat.extIP, e.nat.conePort), e)
	}
	e.wan.mu.Unlock()
	e.nat.mu.Unlock()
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
		return len(p), nil // dropped silently, like a link outage
	}

	src := e.mapOut(dst) // registers routes and opens pinholes as a side effect
	if !src.IsValid() {
		return len(p), nil // endpoint has no address in dst's family (e.g. IPv4-only → IPv6)
	}

	// Seeded loss on the outbound link.
	if e.loss() {
		return len(p), nil
	}

	body := append([]byte(nil), p...)

	if e.wan.isSTUN(dst) {
		e.answerSTUN(dst, src, body)
		return len(p), nil
	}

	peer := e.wan.lookup(dst)
	if peer == nil {
		return len(p), nil // no route: silently dropped
	}
	if peer.blackhole.Load() {
		return len(p), nil
	}
	if !peer.admitInbound(dst, src) {
		return len(p), nil // NAT inbound filter drops it (unsolicited)
	}
	e.schedule(peer, dgram{data: body, from: src})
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
	r := e.nat
	if e.isProxied(dst) {
		r = e.proxyNat
	}
	if r == nil {
		return netip.AddrPortFrom(e.publicIP, e.privatePort)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var port uint16
	if pmPort, ok := r.portMapPeers[dst]; ok && r.portMaps[pmPort] {
		port = pmPort
	} else {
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
	}
	src := netip.AddrPortFrom(r.extIP, port)
	e.wan.mu.Lock()
	e.wan.registerLocked(src, e)
	e.wan.mu.Unlock()
	return src
}

// exitNatForDst returns the NAT router that owns inbound destination dst:
// proxyNat when dst targets the split-tunnel proxy's external IP, else the
// endpoint's direct nat.
func (e *Endpoint) exitNatForDst(dst netip.AddrPort) *natRouter {
	if e.proxyNat != nil && dst.Addr() == e.proxyNat.extIP {
		return e.proxyNat
	}
	return e.nat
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
	r := e.exitNatForDst(dst)
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.portMaps[dst.Port()] {
		if r.portMapPeers == nil {
			r.portMapPeers = map[netip.AddrPort]uint16{}
		}
		r.portMapPeers[src] = dst.Port()
		return true
	}
	switch r.kind {
	case Cone:
		return r.pinholes[src]
	default: // Symmetric: only an exact destination we sent to, on its mapping.
		_, ok := r.sym[src]
		return ok
	}
}

// answerSTUN delivers a Binding Success Response to a request the endpoint just
// sent, reporting the source address the server observed (the endpoint's
// mapping toward that server).
func (e *Endpoint) answerSTUN(server, mapped netip.AddrPort, req []byte) {
	msg, err := stun.Decode(req)
	if err != nil || msg.Type != stun.BindingRequest {
		return
	}
	resp := stun.EncodeBindingResponse(msg.TransactionID, mapped)
	e.schedule(e, dgram{data: resp, from: server})
}

// schedule delivers dg to ep after the sender's latency/jitter, dropping it if
// the receiving endpoint has gone down meanwhile.
func (e *Endpoint) schedule(ep *Endpoint, dg dgram) {
	delay := e.impairment().Latency + e.jitter()
	if delay <= 0 {
		e.deliver(ep, dg)
		return
	}
	time.AfterFunc(delay, func() { e.deliver(ep, dg) })
}

func (e *Endpoint) deliver(ep *Endpoint, dg dgram) {
	if ep.blackhole.Load() {
		return
	}
	select {
	case <-ep.closed:
		return
	case ep.inbox <- dg:
	default: // buffer full: drop, like a real socket
	}
}

func (e *Endpoint) impairment() Impairment {
	if p := e.imp.Load(); p != nil {
		return *p
	}
	return Impairment{}
}

// loss draws from the seeded PRNG: true means the datagram is dropped.
func (e *Endpoint) loss() bool {
	imp := e.impairment()
	if imp.LossRate <= 0 {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rnd.Float64() < imp.LossRate
}

// jitter returns a uniform delay in [0, Jitter).
func (e *Endpoint) jitter() time.Duration {
	j := e.impairment().Jitter
	if j <= 0 {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return time.Duration(e.rnd.Int63n(int64(j)))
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
