package dial

import (
	"net/netip"
	"sync"
	"tunn.sh/internal/x/link"
)

// raceOpts selects the escalation and carryover policy for runRace.
type raceOpts struct {
	allowRelay     bool
	allowPeerRelay bool
	eagerPeerRelay bool
	relayFirst     bool
	// fastRelay, set by raceRedial, starts the central relay immediately after
	// any local-LAN head start (skipping wanWindow and peer-relay delays) so
	// disconnected sessions recover promptly and then upgrade in the background.
	fastRelay bool
	// acceptDirect, when non-nil, filters completed direct/direct-wan probes
	// in non-relayFirst races before they claim run.chosen. A rejected probe
	// closes its connection and exits without canceling other in-flight stages
	// (such as peer-relay).
	acceptDirect func(*winner) bool
	// skipPeerRelay, when non-empty, skips the named peer relay offer during
	// background upgrade races so an active peer-relay session does not re-dial
	// its own relay.
	skipPeerRelay string
	// skipPeerRelays, when non-empty, skips all named peer relay offers (active
	// peer relay plus any recently degraded peer relays in cooldown).
	skipPeerRelays map[string]bool
	// skipDirectAddr, when valid, excludes direct candidates (static LAN,
	// wanDirect, wanPunch, and dynamic prflx) matching this normalized remote
	// AddrPort. Used when probing alternate direct candidates during direct
	// path degradation so we do not re-dial the already-degraded remote.
	skipDirectAddr netip.AddrPort
	// skipDirectIPs, when non-empty, excludes all direct candidates (static LAN,
	// wanDirect, wanPunch, and dynamic prflx) matching any unmapped IP address
	// in the slice regardless of port.
	skipDirectIPs []netip.Addr
	// peerRelayOnly skips all direct candidates (LAN, WANDirect, WANPunch, and
	// dynamic prflx) and runs the peer-relay stage immediately without waiting
	// for headStart or wanWindow.
	peerRelayOnly bool
	// deferRoute, set only by the resume redial (raceRedial), parks the settled
	// winner's Config.OnRoute publication until the transport is actually
	// attached: the redial's winner is only a candidate while the link is down,
	// and publishing it then surfaces the route change as a phantom second
	// "link down" (the route still prints, but only once the link is back up).
	deferRoute bool
}

// launchedSet deduplicates candidate dial targets (by normalized AddrPort)
// across static stages and dynamic prflx PunchPing discoveries within one race.
type launchedSet struct {
	mu   sync.Mutex
	seen map[netip.AddrPort]struct{}
}

func newLaunchedSet() *launchedSet {
	return &launchedSet{seen: make(map[netip.AddrPort]struct{})}
}

func (s *launchedSet) mark(ap netip.AddrPort) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.seen[ap]; exists {
		return false
	}
	s.seen[ap] = struct{}{}
	return true
}

func (s *launchedSet) filter(cands []link.Candidate) []link.Candidate {
	out := make([]link.Candidate, 0, len(cands))
	for _, c := range cands {
		if ap, ok := candidateAddrPort(c); ok && !s.mark(ap) {
			continue
		}
		out = append(out, c)
	}
	return out
}
