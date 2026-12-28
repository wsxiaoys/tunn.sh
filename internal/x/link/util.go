package link

import (
	"net"
	"net/netip"
	"sync"
)

// SplitRelayHostPort splits a "host[:port]" relay address into host and
// optional port without performing DNS lookups. Surrounding brackets on a bare
// IPv6 literal (e.g. "[::1]") are stripped.
func SplitRelayHostPort(s string) (host, port string) {
	if h, p, err := net.SplitHostPort(s); err == nil {
		return h, p
	}
	if len(s) >= 2 && s[0] == '[' && s[len(s)-1] == ']' {
		return s[1 : len(s)-1], ""
	}
	return s, ""
}

// LaunchedSet deduplicates candidate dial targets (by normalized AddrPort)
// across static stages and dynamic prflx PunchPing discoveries within one race.
type LaunchedSet struct {
	mu   sync.Mutex
	seen map[netip.AddrPort]struct{}
}

// NewLaunchedSet returns an empty LaunchedSet.
func NewLaunchedSet() *LaunchedSet {
	return &LaunchedSet{seen: make(map[netip.AddrPort]struct{})}
}

// Mark records ap and reports whether it had not been marked yet.
func (s *LaunchedSet) Mark(ap netip.AddrPort) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.seen[ap]; exists {
		return false
	}
	s.seen[ap] = struct{}{}
	return true
}

// MarkCandidate normalizes c's Host:Port into an AddrPort and marks it.
// Candidates without a parseable IP or valid port return true (not deduped).
func (s *LaunchedSet) MarkCandidate(c Candidate) bool {
	if c.Port > 0 && c.Port <= 65535 {
		if ip, err := netip.ParseAddr(c.Host); err == nil {
			return s.Mark(netip.AddrPortFrom(ip.Unmap(), uint16(c.Port)))
		}
	}
	return true
}

// Filter returns the subset of cands not yet seen, marking each returned
// candidate in order.
func (s *LaunchedSet) Filter(cands []Candidate) []Candidate {
	out := make([]Candidate, 0, len(cands))
	for _, c := range cands {
		if !s.MarkCandidate(c) {
			continue
		}
		out = append(out, c)
	}
	return out
}
