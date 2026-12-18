package dial

import (
	"context"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/cand"
	"tunn.sh/internal/x/stun"
)

// directCandidates partitions a node's routable direct candidates into the
// three stages shared by live `dial` and `dial.Ping`:
//   - LAN: non-public or same-subnet host candidates (no NAT64 synthesis)
//   - WANDirect: directly routable WAN candidates (remote public-unicast host
//     and IPv6 srflx, plus any NAT64-synthesized IPv6 for public IPv4 hosts)
//   - WANPunch: IPv4 srflx candidates that require IPv4 NAT hole-punching
//     (filtered for same-IPv4 hairpin before NAT64 synthesis)
type directCandidates struct {
	LAN       []proto.Candidate
	WANDirect []proto.Candidate
	WANPunch  []proto.Candidate
}

// prepareLANCandidates selects LAN host candidates and drops those the local
// host cannot route.
func (u *udpTransport) prepareLANCandidates(cands []proto.Candidate) []proto.Candidate {
	return u.filterRoutableCandidates(lanHostCandidates(cands))
}

// prepareDirectCandidates partitions cands into LAN, WANDirect, and WANPunch
// stages, applying hairpin filtering and NAT64 synthesis per stage before
// routability filtering. Selecting wanDirectCandidates and wanPunchCandidates
// before NAT64 synthesis guarantees a symmetric node's IPv4 srflx is never
// synthesized into an IPv6 srflx and admitted into WANDirect, and hairpin
// filtering runs on the original IPv4 addresses before NAT64 synthesis.
func (u *udpTransport) prepareDirectCandidates(ctx context.Context, cands []proto.Candidate, srflx *proto.Candidate, noHairpin bool) directCandidates {
	return directCandidates{
		LAN:       u.prepareLANCandidates(cands),
		WANDirect: u.filterRoutableCandidates(cand.SynthesizeNAT64(ctx, wanDirectCandidates(cands))),
		WANPunch:  u.filterRoutableCandidates(cand.SynthesizeNAT64(ctx, filterHairpinCandidates(wanPunchCandidates(cands), srflx, noHairpin))),
	}
}

// prepareWANCandidates returns the prepared WAN candidate list for a peer:
// WANDirect candidates, plus WANPunch candidates when ipv4PunchUsable is true,
// deduplicated by (Host, Port) with WANPunch (srflx) preferred over WANDirect
// (public host) on identical endpoints.
func (u *udpTransport) prepareWANCandidates(ctx context.Context, cands []proto.Candidate, ipv4PunchUsable bool, srflx *proto.Candidate, noHairpin bool) []proto.Candidate {
	dc := u.prepareDirectCandidates(ctx, cands, srflx, noHairpin)
	if !ipv4PunchUsable || len(dc.WANPunch) == 0 {
		return dc.WANDirect
	}
	if len(dc.WANDirect) == 0 {
		return dc.WANPunch
	}
	out := make([]proto.Candidate, 0, len(dc.WANPunch)+len(dc.WANDirect))
	out = append(out, dc.WANPunch...)
	out = append(out, dc.WANDirect...)
	return dedupeCandidates(out)
}

// preparePeerRelayCandidates applies NAT64 synthesis and local routability
// filtering to an in-room peer relay's offered candidates.
func (u *udpTransport) preparePeerRelayCandidates(ctx context.Context, cands []proto.Candidate) []proto.Candidate {
	return u.filterRoutableCandidates(cand.SynthesizeNAT64(ctx, cands))
}

// canReversePunch reports whether a caller with callerClass and learned srflx
// mappings (IPv4 and/or IPv6) can draw a reverse PunchPing from a symmetric
// node. Any non-symmetric caller with at least one srflx candidate qualifies
// (including NATUnknown and NATSplitExit), matching live dial's reverse-punch
// eligibility.
func canReversePunch(callerClass string, srflx, srflx6 *proto.Candidate) bool {
	return callerClass != stun.NATSymmetric && (srflx != nil || srflx6 != nil)
}
