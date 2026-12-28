package netiface

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"time"
)

// RFC 7050 well-known IPv4-only name and its two IANA-assigned IPv4 addresses
// (192.0.0.170 and 192.0.0.171).
const (
	ipv4OnlyArpa      = "ipv4only.arpa"
	nat64ProbeTimeout = 1500 * time.Millisecond
)

var (
	wkIPv4A = [4]byte{192, 0, 0, 170}
	wkIPv4B = [4]byte{192, 0, 0, 171}
)

// NAT64Prefix is a validated RFC 6052 IPv6 NAT64 prefix (/96, /64, /56, /48,
// /40, or /32) capable of synthesizing IPv4-embedded IPv6 addresses.
type NAT64Prefix struct {
	prefix netip.Prefix
}

// NewNAT64Prefix validates p as an RFC 6052 NAT64 prefix and returns it in
// masked canonical form.
func NewNAT64Prefix(p netip.Prefix) (NAT64Prefix, bool) {
	if !p.IsValid() || !p.Addr().Is6() || p.Addr().Is4In6() {
		return NAT64Prefix{}, false
	}
	if !validNAT64PrefixLen(p.Bits()) {
		return NAT64Prefix{}, false
	}
	return NAT64Prefix{prefix: p.Masked()}, true
}

func validNAT64PrefixLen(bits int) bool {
	switch bits {
	case 96, 64, 56, 48, 40, 32:
		return true
	}
	return false
}

// IsValid reports whether p holds a valid RFC 6052 NAT64 prefix.
func (p NAT64Prefix) IsValid() bool {
	return p.prefix.IsValid() && validNAT64PrefixLen(p.prefix.Bits())
}

// Prefix returns the underlying masked IPv6 prefix.
func (p NAT64Prefix) Prefix() netip.Prefix {
	return p.prefix
}

// String returns the canonical CIDR string of the prefix, or "" when invalid.
func (p NAT64Prefix) String() string {
	if !p.IsValid() {
		return ""
	}
	return p.prefix.String()
}

// Synthesize embeds an IPv4 address into p per RFC 6052 §2.2, returning the
// synthesized IPv6 address. 4-in-6 mapped addresses are unmapped first.
func (p NAT64Prefix) Synthesize(v4 netip.Addr) (netip.Addr, bool) {
	if !p.IsValid() || !v4.IsValid() {
		return netip.Addr{}, false
	}
	v4 = v4.Unmap()
	if !v4.Is4() {
		return netip.Addr{}, false
	}
	b := p.prefix.Addr().As16()
	a4 := v4.As4()
	switch p.prefix.Bits() {
	case 96:
		copy(b[12:16], a4[:])
	case 64:
		b[8] = 0
		copy(b[9:13], a4[:])
		b[13], b[14], b[15] = 0, 0, 0
	case 56:
		b[7] = a4[0]
		b[8] = 0
		b[9], b[10], b[11] = a4[1], a4[2], a4[3]
		b[12], b[13], b[14], b[15] = 0, 0, 0, 0
	case 48:
		b[6], b[7] = a4[0], a4[1]
		b[8] = 0
		b[9], b[10] = a4[2], a4[3]
		b[11], b[12], b[13], b[14], b[15] = 0, 0, 0, 0, 0
	case 40:
		b[5], b[6], b[7] = a4[0], a4[1], a4[2]
		b[8] = 0
		b[9] = a4[3]
		b[10], b[11], b[12], b[13], b[14], b[15] = 0, 0, 0, 0, 0, 0
	case 32:
		copy(b[4:8], a4[:])
		for i := 8; i < 16; i++ {
			b[i] = 0
		}
	default:
		return netip.Addr{}, false
	}
	return netip.AddrFrom16(b), true
}

// SynthesizeAddrPort synthesizes the IPv4 address of ap into p while
// preserving its port.
func (p NAT64Prefix) SynthesizeAddrPort(ap netip.AddrPort) (netip.AddrPort, bool) {
	if !ap.IsValid() {
		return netip.AddrPort{}, false
	}
	v6, ok := p.Synthesize(ap.Addr())
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(v6, ap.Port()), true
}

// extractNAT64Prefix extracts a NAT64 prefix from a single AAAA record returned
// for ipv4only.arpa per RFC 7050 §3 and RFC 6052 §2.2. Standard prefix lengths
// are checked in order /96, /64, /56, /48, /40, /32, verifying that the u-octet
// (byte 8) and suffix bits are zero where required.
func extractNAT64Prefix(ip netip.Addr) (NAT64Prefix, bool) {
	if !ip.IsValid() || !ip.Is6() || ip.Is4In6() {
		return NAT64Prefix{}, false
	}
	b := ip.As16()
	for _, bits := range []int{96, 64, 56, 48, 40, 32} {
		var v4 [4]byte
		var zeroStart int
		switch bits {
		case 96:
			v4 = [4]byte{b[12], b[13], b[14], b[15]}
			zeroStart = 16
		case 64:
			if b[8] != 0 {
				continue
			}
			v4 = [4]byte{b[9], b[10], b[11], b[12]}
			zeroStart = 13
		case 56:
			if b[8] != 0 {
				continue
			}
			v4 = [4]byte{b[7], b[9], b[10], b[11]}
			zeroStart = 12
		case 48:
			if b[8] != 0 {
				continue
			}
			v4 = [4]byte{b[6], b[7], b[9], b[10]}
			zeroStart = 11
		case 40:
			if b[8] != 0 {
				continue
			}
			v4 = [4]byte{b[5], b[6], b[7], b[9]}
			zeroStart = 10
		case 32:
			if b[8] != 0 {
				continue
			}
			v4 = [4]byte{b[4], b[5], b[6], b[7]}
			zeroStart = 9
		}
		if v4 != wkIPv4A && v4 != wkIPv4B {
			continue
		}
		suffixZero := true
		for i := zeroStart; i < 16; i++ {
			if b[i] != 0 {
				suffixZero = false
				break
			}
		}
		if !suffixZero {
			continue
		}
		var pb [16]byte
		copy(pb[:bits/8], b[:bits/8])
		return NAT64Prefix{prefix: netip.PrefixFrom(netip.AddrFrom16(pb), bits)}, true
	}
	return NAT64Prefix{}, false
}

// HasLocalIPv4 reports whether addrs contains at least one IPv4 address
// (including CGNAT when addrs comes from ListMonitor).
func HasLocalIPv4(addrs []Addr) bool {
	for _, a := range addrs {
		if a.IP.IsValid() && a.IP.Unmap().Is4() {
			return true
		}
	}
	return false
}

// HasIPv4Route reports whether this host appears to have a usable IPv4 route.
// When platform interfaces are installed (e.g. Android), it inspects the
// platform snapshot (retaining CGNAT); otherwise it checks the kernel's IPv4
// UDP route table without sending any packets.
var hasIPv4RouteHook func() bool

func HasIPv4Route() bool {
	if fn := hasIPv4RouteHook; fn != nil {
		return fn()
	}
	if raw, _, ok := platformSnapshot(); ok {
		return HasLocalIPv4(buildMonitor(raw, "", ""))
	}
	ip, ok := udpRouteLocalIP("8.8.8.8:53")
	return ok && ip.IsValid() && ip.Unmap().Is4() && !ip.Unmap().IsLoopback()
}

// lookupNetIP queries DNS for IPv6 addresses. Injectable for tests.
var lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, network, host)
}

// DiscoverNAT64 performs an RFC 7050 NAT64 prefix lookup by querying
// ipv4only.arpa for AAAA records. It does not read or write the process cache.
func DiscoverNAT64(ctx context.Context) (NAT64Prefix, bool) {
	return discoverNAT64WithLookup(ctx, lookupNetIP)
}

func discoverNAT64WithLookup(ctx context.Context, lookup func(context.Context, string, string) ([]netip.Addr, error)) (NAT64Prefix, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	ips, err := lookup(ctx, "ip6", ipv4OnlyArpa)
	if err != nil {
		return NAT64Prefix{}, false
	}
	for _, ip := range ips {
		if pfx, ok := extractNAT64Prefix(ip); ok {
			return pfx, true
		}
	}
	return NAT64Prefix{}, false
}

// nat64NegativeBackoffs bounds how long failed ipv4only.arpa probes are
// negatively cached before re-probing (reset on positive discovery or
// InvalidateNAT64).
var nat64NegativeBackoffs = [...]time.Duration{
	5 * time.Second,
	15 * time.Second,
	60 * time.Second,
}

// nat64Now returns the current time for negative-cache TTL checks. Injectable
// for deterministic unit tests.
var nat64Now = time.Now

type nat64Call struct {
	done   chan struct{}
	cancel context.CancelFunc
	gen    uint64
	pfx    NAT64Prefix
	ok     bool
}

var (
	nat64Mu          sync.Mutex
	nat64Cached      bool
	nat64Prefix      NAT64Prefix
	nat64NegUntil    time.Time
	nat64NegFailures int
	nat64Gen         uint64
	nat64InFlight    *nat64Call
	nat64OverrideSet bool
	nat64Override    NAT64Prefix
)

// startNAT64ProbeLocked returns the active singleflight probe for the current
// generation or launches a new detached bounded probe. Caller must hold nat64Mu.
func startNAT64ProbeLocked() *nat64Call {
	if nat64InFlight != nil && nat64InFlight.gen == nat64Gen {
		return nat64InFlight
	}
	lookup := lookupNetIP
	gen := nat64Gen
	pctx, cancel := context.WithTimeout(context.Background(), nat64ProbeTimeout)
	call := &nat64Call{
		done:   make(chan struct{}),
		cancel: cancel,
		gen:    gen,
	}
	nat64InFlight = call
	go func() {
		defer cancel()
		pfx, ok := discoverNAT64WithLookup(pctx, lookup)
		nat64Mu.Lock()
		if nat64InFlight == call {
			nat64InFlight = nil
		}
		if nat64Gen == call.gen && !nat64OverrideSet {
			if ok {
				nat64Prefix = pfx
				nat64Cached = true
				nat64NegFailures = 0
				nat64NegUntil = time.Time{}
			} else if pctx.Err() == nil || pctx.Err() == context.DeadlineExceeded {
				// Cache failed/timed-out probe with short exponential backoff TTL;
				// ignore explicit cancellations caused by InvalidateNAT64().
				idx := nat64NegFailures
				if idx >= len(nat64NegativeBackoffs) {
					idx = len(nat64NegativeBackoffs) - 1
				}
				ttl := nat64NegativeBackoffs[idx]
				nat64NegFailures++
				nat64Prefix = NAT64Prefix{}
				nat64Cached = true
				nat64NegUntil = nat64Now().Add(ttl)
			}
		}
		call.pfx = pfx
		call.ok = ok
		close(call.done)
		nat64Mu.Unlock()
	}()
	return call
}

// NAT64Cached returns the currently cached RFC 7050 NAT64 prefix without ever
// blocking on network I/O. On dual-stack hosts or when no valid prefix is
// cached, it returns (zero, false). Test overrides installed via
// SetNAT64ForTest are honored.
func NAT64Cached() (NAT64Prefix, bool) {
	nat64Mu.Lock()
	if nat64OverrideSet {
		p := nat64Override
		nat64Mu.Unlock()
		return p, p.IsValid()
	}
	nat64Mu.Unlock()

	if HasIPv4Route() {
		return NAT64Prefix{}, false
	}

	nat64Mu.Lock()
	defer nat64Mu.Unlock()
	if nat64Cached && nat64Prefix.IsValid() {
		return nat64Prefix, true
	}
	return NAT64Prefix{}, false
}

// WarmNAT64 asynchronously starts RFC 7050 NAT64 prefix discovery in the
// background on IPv6-only hosts when the cache is empty or its negative TTL
// has expired. Concurrent calls are deduplicated via singleflight, and
// dual-stack hosts return immediately without spawning a goroutine.
func WarmNAT64() {
	nat64Mu.Lock()
	if nat64OverrideSet {
		nat64Mu.Unlock()
		return
	}
	nat64Mu.Unlock()

	if HasIPv4Route() {
		return
	}

	nat64Mu.Lock()
	defer nat64Mu.Unlock()
	if nat64OverrideSet {
		return
	}
	if nat64Cached && (nat64Prefix.IsValid() || nat64Now().Before(nat64NegUntil)) {
		return
	}
	_ = startNAT64ProbeLocked()
}

// NAT64 returns the cached RFC 7050 NAT64 prefix when this host has no local
// IPv4 route (IPv6-only network). On dual-stack hosts with an IPv4 route it
// returns (zero, false) immediately without issuing any DNS query. When the
// cache is empty, expired (negative backoff TTL 5s -> 15s -> 60s), or
// invalidated by a network change, concurrent callers share a singleflight
// ipv4only.arpa probe bounded by nat64ProbeTimeout (1.5s).
func NAT64(ctx context.Context) (NAT64Prefix, bool) {
	nat64Mu.Lock()
	if nat64OverrideSet {
		p := nat64Override
		nat64Mu.Unlock()
		return p, p.IsValid()
	}
	nat64Mu.Unlock()

	if HasIPv4Route() {
		return NAT64Prefix{}, false
	}

	nat64Mu.Lock()
	if nat64Cached {
		if nat64Prefix.IsValid() {
			p := nat64Prefix
			nat64Mu.Unlock()
			return p, true
		}
		if nat64Now().Before(nat64NegUntil) {
			nat64Mu.Unlock()
			return NAT64Prefix{}, false
		}
	}
	if ctx != nil && ctx.Err() != nil {
		nat64Mu.Unlock()
		return NAT64Prefix{}, false
	}
	call := startNAT64ProbeLocked()
	nat64Mu.Unlock()

	if ctx == nil {
		<-call.done
		return call.pfx, call.ok
	}
	select {
	case <-call.done:
		return call.pfx, call.ok
	case <-ctx.Done():
		return NAT64Prefix{}, false
	}
}

// InvalidateNAT64 clears the cached NAT64 discovery result, resets negative
// backoff state, and cancels any in-flight probe so the next NAT64/WarmNAT64
// call re-probes ipv4only.arpa. Called by internal/netmon on network changes
// and host wakes.
func InvalidateNAT64() {
	nat64Mu.Lock()
	nat64Gen++
	nat64Cached = false
	nat64Prefix = NAT64Prefix{}
	nat64NegUntil = time.Time{}
	nat64NegFailures = 0
	old := nat64InFlight
	nat64InFlight = nil
	nat64Mu.Unlock()
	if old != nil && old.cancel != nil {
		old.cancel()
	}
}

// SetNAT64ForTest overrides NAT64() for deterministic unit tests and returns a
// restore function. Passing a valid NAT64Prefix makes NAT64() return (p, true)
// regardless of the host's IPv4 routes; passing an invalid (zero) NAT64Prefix
// forces NAT64() to return (zero, false).
func SetNAT64ForTest(p NAT64Prefix) func() {
	nat64Mu.Lock()
	prevSet := nat64OverrideSet
	prevVal := nat64Override
	nat64OverrideSet = true
	nat64Override = p
	nat64Mu.Unlock()
	return func() {
		nat64Mu.Lock()
		nat64OverrideSet = prevSet
		nat64Override = prevVal
		nat64Mu.Unlock()
	}
}

// SetNAT64DiscoveryForTest overrides IPv4-route detection and ipv4only.arpa
// DNS lookup for deterministic cross-package tests (e.g. verifying hot paths
// do not block IPv6 candidates behind slow uncached NAT64 probes). It clears
// any cached NAT64 state on install and restore.
func SetNAT64DiscoveryForTest(hasIPv4 func() bool, lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)) func() {
	InvalidateNAT64()
	nat64Mu.Lock()
	prevHasV4 := hasIPv4RouteHook
	prevLookup := lookupNetIP
	prevOverrideSet := nat64OverrideSet
	prevOverride := nat64Override
	nat64OverrideSet = false
	nat64Override = NAT64Prefix{}
	hasIPv4RouteHook = hasIPv4
	if lookup != nil {
		lookupNetIP = lookup
	}
	nat64Mu.Unlock()
	return func() {
		InvalidateNAT64()
		nat64Mu.Lock()
		hasIPv4RouteHook = prevHasV4
		lookupNetIP = prevLookup
		nat64OverrideSet = prevOverrideSet
		nat64Override = prevOverride
		nat64Mu.Unlock()
	}
}
