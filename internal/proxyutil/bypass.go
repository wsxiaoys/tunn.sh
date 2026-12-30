package proxyutil

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const defaultSeedResolveTimeout = 3 * time.Second

// maybeIPLiteral quickly rejects obvious hostnames without calling
// netip.ParseAddr (which allocates a parseAddrError on failure).
// Every valid IPv4 literal has 7 <= len <= 15, starts/ends with an ASCII digit,
// and contains '.'; every valid IPv6 literal (including zoned addresses) has
// len >= 2 and contains ':'.
func maybeIPLiteral(s string) bool {
	n := len(s)
	if n < 2 {
		return false
	}
	if n >= 7 && n <= 15 && s[0] >= '0' && s[0] <= '9' && s[n-1] >= '0' && s[n-1] <= '9' && strings.IndexByte(s, '.') >= 0 {
		return true
	}
	return strings.IndexByte(s, ':') >= 0
}

// ParseAddrFast parses s as an IPv4 or IPv6 literal (including zoned IPv6),
// matching netip.ParseAddr(s) while avoiding heap-allocated parseAddrError
// values on obvious hostnames.
func ParseAddrFast(s string) (netip.Addr, bool) {
	if !maybeIPLiteral(s) {
		return netip.Addr{}, false
	}
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return ip, true
}

// NormalizeDirectHost strips an optional port, surrounding IPv6 brackets,
// whitespace, and trailing root dots, and lowercases raw.
func NormalizeDirectHost(raw string) string {
	h := strings.TrimSpace(raw)
	if hostOnly, _, err := net.SplitHostPort(h); err == nil {
		h = hostOnly
	}
	return NormalizeHost(h)
}

// BypassIPSet is a thread-safe registry of always-direct IPs, CIDR prefixes,
// and direct hostnames with an asynchronous DirectHosts DNS seeder.
type BypassIPSet struct {
	mu       sync.RWMutex
	ips      map[netip.Addr]struct{}
	prefixes map[netip.Prefix]struct{}
	hosts    map[string]struct{}

	resolve func(ctx context.Context, host string) ([]netip.Addr, error)
}

// NewBypassIPSet creates a BypassIPSet using resolve for asynchronous hostname
// resolution. When resolve is nil, net.DefaultResolver.LookupNetIP is used.
func NewBypassIPSet(resolve func(ctx context.Context, host string) ([]netip.Addr, error)) *BypassIPSet {
	return &BypassIPSet{
		ips:      make(map[netip.Addr]struct{}),
		prefixes: make(map[netip.Prefix]struct{}),
		hosts:    make(map[string]struct{}),
		resolve:  resolve,
	}
}

// AddIP adds ip (unmapped if IPv4-in-IPv6; invalid or zoned IPs are ignored)
// to the bypass set.
func (b *BypassIPSet) AddIP(ip netip.Addr) {
	if b == nil || !ip.IsValid() || ip.Zone() != "" {
		return
	}
	u := ip.Unmap()
	b.mu.Lock()
	if b.ips == nil {
		b.ips = make(map[netip.Addr]struct{})
	}
	b.ips[u] = struct{}{}
	b.mu.Unlock()
}

// AddPrefix adds a CIDR prefix (masked and unmapped if IPv4-in-IPv6; invalid
// or zoned prefixes are ignored) to the bypass set.
func (b *BypassIPSet) AddPrefix(p netip.Prefix) {
	if b == nil || !p.IsValid() || p.Addr().Zone() != "" {
		return
	}
	if p.Addr().Is4In6() && p.Bits() >= 96 {
		p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
	}
	p = p.Masked()
	b.mu.Lock()
	if b.prefixes == nil {
		b.prefixes = make(map[netip.Prefix]struct{})
	}
	b.prefixes[p] = struct{}{}
	b.mu.Unlock()
}

// AddHost normalizes raw (stripping optional port, brackets, and trailing root
// dots) and records it in the set: literal IPs are added via AddIP, CIDR
// strings via AddPrefix, and hostnames in the direct-host set. It returns the
// normalized entry (or "" if raw is empty).
func (b *BypassIPSet) AddHost(raw string) string {
	if b == nil {
		return ""
	}
	h := NormalizeDirectHost(raw)
	if h == "" {
		return ""
	}
	if ip, ok := ParseAddrFast(h); ok {
		b.AddIP(ip)
		return h
	}
	if p, err := netip.ParsePrefix(h); err == nil {
		b.AddPrefix(p)
		return h
	}
	b.mu.Lock()
	if b.hosts == nil {
		b.hosts = make(map[string]struct{})
	}
	b.hosts[h] = struct{}{}
	b.mu.Unlock()
	return h
}

// Contains reports whether ip (unmapped if IPv4-in-IPv6) matches any IP or
// CIDR prefix in the bypass set.
func (b *BypassIPSet) Contains(ip netip.Addr) bool {
	if b == nil || !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	u := ip.Unmap()
	b.mu.RLock()
	defer b.mu.RUnlock()
	if _, ok := b.ips[u]; ok {
		return true
	}
	for p := range b.prefixes {
		if p.Contains(u) {
			return true
		}
	}
	return false
}

// ContainsHost reports whether host (literal IP or hostname, with optional
// brackets or trailing root dots) matches the bypass set.
func (b *BypassIPSet) ContainsHost(host string) bool {
	if b == nil {
		return false
	}
	h := NormalizeHost(host)
	if h == "" {
		return false
	}
	if ip, ok := ParseAddrFast(h); ok {
		return b.Contains(ip)
	}
	b.mu.RLock()
	_, ok := b.hosts[h]
	b.mu.RUnlock()
	return ok
}

// SeedHosts synchronously records every literal IP, CIDR prefix, and hostname
// in hosts via AddHost, and asynchronously resolves any hostnames in the
// background under ctx, adding their resolved IPs to the set. The returned
// channel closes when all asynchronous resolution finishes (and is already
// closed when there are no hostnames to resolve or ctx is already canceled).
func (b *BypassIPSet) SeedHosts(ctx context.Context, hosts []string) <-chan struct{} {
	done := make(chan struct{})
	if b == nil || len(hosts) == 0 {
		close(done)
		return done
	}
	var toResolve []string
	seen := make(map[string]struct{}, len(hosts))
	for _, raw := range hosts {
		h := b.AddHost(raw)
		if h == "" {
			continue
		}
		if _, ok := ParseAddrFast(h); ok {
			continue
		}
		if _, err := netip.ParsePrefix(h); err == nil {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		toResolve = append(toResolve, h)
	}
	if len(toResolve) == 0 {
		close(done)
		return done
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		close(done)
		return done
	}
	resolve := b.resolve
	if resolve == nil {
		resolve = func(rctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(rctx, "ip", host)
		}
	}
	go func() {
		defer close(done)
		for _, host := range toResolve {
			if ctx.Err() != nil {
				return
			}
			rctx, cancel := context.WithTimeout(ctx, defaultSeedResolveTimeout)
			addrs, err := resolve(rctx, host)
			cancel()
			if err != nil {
				continue
			}
			for _, ip := range addrs {
				b.AddIP(ip)
			}
		}
	}()
	return done
}
