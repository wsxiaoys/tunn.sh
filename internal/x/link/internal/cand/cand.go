// Package cand provides shared candidate transformations (RFC 6052 NAT64
// synthesis, srflx public-address filtering, and IPv6 routability filtering)
// used by both internal/x/link/dial and internal/x/link/listener.
package cand

import (
	"context"
	"net/netip"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
)

// SRFLXCandidate builds a server-reflexive candidate from a STUN mapping, or
// returns nil when mapped is invalid, has a zero port, or is not a globally
// routable public address (loopback, link-local, RFC 1918 private, CGNAT, ULA,
// etc.). Shared by dial and listener so IPv4 and IPv6 srflx filtering stay
// symmetric.
func SRFLXCandidate(mapped netip.AddrPort) *link.Candidate {
	if !mapped.IsValid() || mapped.Port() == 0 {
		return nil
	}
	ip := mapped.Addr().Unmap()
	if !netiface.IsPublic(ip) {
		return nil
	}
	return &link.Candidate{Type: "srflx", Host: ip.String(), Port: int(mapped.Port())}
}

// SynthesizeNAT64 appends RFC 6052 NAT64-synthesized IPv6 candidates for
// remote public IPv4 candidates when the local host has no IPv4 route and
// RFC 7050 discovered a NAT64 prefix. On dual-stack hosts (or when no NAT64
// prefix is available) it returns cands unchanged with no allocations.
//
// Only globally routable public IPv4 addresses are synthesized (loopback,
// link-local, RFC1918 private, and CGNAT 100.64/10 are skipped since NAT64
// gateways only route public IPv4). Candidate metadata (Type, Port, etc.) is
// preserved and duplicates against existing IPv6 candidates are omitted.
// HasPublicIPv4 reports whether cands contains at least one globally routable
// public IPv4 literal candidate eligible for RFC 6052 NAT64 synthesis.
func HasPublicIPv4(cands []link.Candidate) bool {
	for _, c := range cands {
		ip, err := netip.ParseAddr(c.Host)
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if ip.Is4() && netiface.IsPublic(ip) {
			return true
		}
	}
	return false
}

func SynthesizeNAT64(ctx context.Context, cands []link.Candidate) []link.Candidate {
	if !HasPublicIPv4(cands) {
		return cands
	}
	pfx, ok := netiface.NAT64(ctx)
	if !ok {
		return cands
	}
	return SynthesizeNAT64WithPrefix(cands, pfx)
}

// SynthesizeNAT64WithPrefix appends RFC 6052 NAT64-synthesized IPv6 candidates
// for remote public IPv4 candidates in cands using pfx, preserving candidate
// metadata and deduplicating against existing (Host, Port) pairs.
func SynthesizeNAT64WithPrefix(cands []link.Candidate, pfx netiface.NAT64Prefix) []link.Candidate {
	if len(cands) == 0 || !pfx.IsValid() {
		return cands
	}
	type candKey struct {
		host string
		port int
	}
	seen := make(map[candKey]struct{}, len(cands))
	for _, c := range cands {
		h := c.Host
		if ip, err := netip.ParseAddr(h); err == nil {
			h = ip.Unmap().String()
		}
		seen[candKey{host: h, port: c.Port}] = struct{}{}
	}
	var added []link.Candidate
	for _, c := range cands {
		ip, err := netip.ParseAddr(c.Host)
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if !ip.Is4() || !netiface.IsPublic(ip) {
			continue
		}
		v6, ok := pfx.Synthesize(ip)
		if !ok {
			continue
		}
		h := v6.String()
		k := candKey{host: h, port: c.Port}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		synth := c
		synth.Host = h
		added = append(added, synth)
	}
	if len(added) == 0 {
		return cands
	}
	out := make([]link.Candidate, 0, len(cands)+len(added))
	out = append(out, cands...)
	out = append(out, added...)
	return out
}

// CanRoute reports whether a host with local addresses local can plausibly
// route c. Non-IP hostnames, IPv4, and loopback IPv6 (::1) are always allowed;
// IPv6 addresses are checked with netiface.CanRoute.
func CanRoute(local []netiface.Addr, c link.Candidate) bool {
	ip, err := netip.ParseAddr(c.Host)
	if err != nil {
		return true
	}
	return netiface.CanRoute(local, ip)
}

// FilterRoutable drops candidates for which canRoute returns false, preserving
// input order and returning cands unchanged with no allocations when every
// candidate is kept.
func FilterRoutable(cands []link.Candidate, canRoute func(link.Candidate) bool) []link.Candidate {
	if len(cands) == 0 || canRoute == nil {
		return cands
	}
	var out []link.Candidate
	for i, c := range cands {
		if !canRoute(c) {
			if out == nil {
				out = make([]link.Candidate, 0, len(cands)-1)
				out = append(out, cands[:i]...)
			}
			continue
		}
		if out != nil {
			out = append(out, c)
		}
	}
	if out == nil {
		return cands
	}
	return out
}

// FilterRoutableAddrs drops candidates that a host with local addresses local
// cannot route, preserving input order.
func FilterRoutableAddrs(cands []link.Candidate, local []netiface.Addr) []link.Candidate {
	return FilterRoutable(cands, func(c link.Candidate) bool {
		return CanRoute(local, c)
	})
}

// FilterRoutableLocal drops candidates the local host cannot route according
// to netiface.List(), preserving input order. When cands contains no
// non-loopback IPv6 addresses it returns cands unchanged without enumerating
// local interfaces.
func FilterRoutableLocal(cands []link.Candidate) []link.Candidate {
	if !hasNonLoopbackIPv6(cands) {
		return cands
	}
	return FilterRoutableAddrs(cands, netiface.List())
}

func hasNonLoopbackIPv6(cands []link.Candidate) bool {
	for _, c := range cands {
		ip, err := netip.ParseAddr(c.Host)
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if ip.Is6() && !ip.IsLoopback() {
			return true
		}
	}
	return false
}
