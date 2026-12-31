package mesh

import (
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
)

// relayPeer is one online node of a room as a peer-relay pick sees it,
// assembled from this edge's memory (a node it holds) or the shared lease (a
// node another edge holds), so a cross-edge pick ranks the same fields a local
// one does. It is the directory's room-wide node view (see nodeDirectory.peers).
type relayPeer struct {
	Name       string // room node name (populated by PickRelays for exclude filtering)
	Key        string
	Kinds      []string
	Candidates []link.Candidate
	PublicIP   string // observed TCP source IP at the holding edge ("" = unknown)
	HostKey    string
	Platform   string
	Region     string // the holding edge's region ("" = none)
	Since      time.Time
}

// RelayPeer is an in-room node PickRelays picked as a peer relay: how to reach
// it (its full host + srflx candidates and its host key) and its room name.
type RelayPeer struct {
	Name       string
	Key        string
	HostKey    string
	Candidates []link.Candidate
}

// relayAnchors is the proximity data a pick ranks a relay against: the
// caller's and the target's addresses and observed public IPs, whether either
// side has a server-reflexive (cone NAT) candidate of its own, and both
// sides' edge regions.
type relayAnchors struct {
	aAddrs    []netip.Addr // the caller's addresses (observed IP + candidates)
	aPublic   string       // the caller's observed public IP ("" = unknown)
	aRegion   string       // the caller's edge region ("" = none)
	aHasSrflx bool         // the caller has a server-reflexive (cone NAT) candidate
	bAddrs    []netip.Addr // the target's addresses (observed IP + candidates)
	bPublic   string       // the target's observed public IP ("" = unknown)
	bRegion   string       // the target's edge region ("" = none)
	bHasSrflx bool         // the target has a server-reflexive (cone NAT) candidate
}

// RelayLegAnchor is one endpoint's sanitized public network anchor for an
// external relay (amp) lookup.
type RelayLegAnchor struct {
	PublicIP   string
	Region     string
	Candidates []link.Candidate
}

// RelayAnchorPair holds the caller and callee public network anchors for an
// external relay (amp) lookup.
type RelayAnchorPair struct {
	Caller RelayLegAnchor
	Callee RelayLegAnchor
}

// RelayAnchors returns the caller's and target node's sanitized public network
// anchors for roomID, reading the target's view from the room-wide node
// directory and stripping non-public candidates from both legs.
func (m *Mesh) RelayAnchors(roomID, targetKey, callerIP string, callerCands []link.Candidate) RelayAnchorPair {
	out := RelayAnchorPair{
		Caller: RelayLegAnchor{
			PublicIP:   cleanPublicIP(callerIP),
			Region:     m.region,
			Candidates: publicCandidates(callerCands),
		},
		Callee: RelayLegAnchor{
			Candidates: []link.Candidate{},
		},
	}
	for _, p := range m.nodes.peers(roomID) {
		if p.Key == targetKey {
			out.Callee.PublicIP = cleanPublicIP(p.PublicIP)
			out.Callee.Region = p.Region
			out.Callee.Candidates = publicCandidates(p.Candidates)
			break
		}
	}
	return out
}

// publicCandidates filters cands to host and srflx entries whose host is a
// globally routable public unicast IP (excluding private, loopback, link-local,
// unspecified, multicast, CGNAT, RFC 2544 benchmarking 198.18/15, zoned, and
// invalid addresses). Always returns a non-nil slice so JSON callers marshal []
// rather than null.
func publicCandidates(in []link.Candidate) []link.Candidate {
	out := []link.Candidate{}
	seen := make(map[link.Candidate]bool, len(in))
	for _, c := range in {
		if c.Type != "host" && c.Type != "srflx" {
			continue
		}
		if c.Port < 1 || c.Port > 65535 {
			continue
		}
		ip, err := netip.ParseAddr(c.Host)
		if err != nil || ip.Zone() != "" {
			continue
		}
		ip = ip.Unmap()
		if !netiface.IsPublic(ip) {
			continue
		}
		cand := link.Candidate{Type: c.Type, Host: ip.String(), Port: c.Port}
		if seen[cand] {
			continue
		}
		seen[cand] = true
		out = append(out, cand)
	}
	return out
}

// NormalizeRelayExclude trims whitespace, drops empty or oversized names (when
// maxNameLen > 0), deduplicates case-insensitively, and caps the result at
// maxCount (when maxCount > 0). It returns the cleaned slice (preserving first
// trimmed casing) alongside its lowercase lookup set so callers can share one
// normalized exclusion set across in-room picking and external AMP filtering.
func NormalizeRelayExclude(in []string, maxCount, maxNameLen int) ([]string, map[string]struct{}) {
	if len(in) == 0 {
		return nil, nil
	}
	capHint := len(in)
	if maxCount > 0 && capHint > maxCount {
		capHint = maxCount
	}
	seen := make(map[string]struct{}, capHint)
	out := make([]string, 0, capHint)
	for _, name := range in {
		name = strings.TrimSpace(name)
		if name == "" || (maxNameLen > 0 && len(name) > maxNameLen) {
			continue
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, name)
		if maxCount > 0 && len(out) >= maxCount {
			break
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, seen
}

// PickRelays returns up to max in-room nodes that can serve as a peer relay
// for callerKey reaching targetKey: best first, for parallel racing. It reads
// the room's online nodes room-wide (held here and, on Redis, held elsewhere),
// excludes the caller, the target, and any node whose lowercase name appears in
// exclude (normalized via NormalizeRelayExclude), and requires a node to
// advertise the relay capability. The caller's observed TCP source IP and
// candidates anchor the ranking; the target's are read from its own node view.
//
// It returns nil when the room cannot be read or holds no eligible relay, so a
// caller can report "no peer relay available" after one round trip.
func (m *Mesh) PickRelays(roomID, callerKey, targetKey, callerIP string, callerCands []link.Candidate, max int, exclude map[string]struct{}) []RelayPeer {
	if max <= 0 {
		return nil
	}
	room, ok, err := m.Store.Room(roomID)
	if err != nil || !ok {
		return nil
	}
	peers := m.nodes.peers(roomID)
	an := relayAnchors{
		aPublic:   cleanPublicIP(callerIP),
		aAddrs:    hostAddrs(callerIP, callerCands),
		aRegion:   m.region,
		aHasSrflx: hasSrflx(callerCands),
	}
	for i := range peers {
		if nd, ok := room.NodeByKey(peers[i].Key); ok {
			peers[i].Name = nd.Name
		}
		if peers[i].Key == targetKey {
			an.bPublic = peers[i].PublicIP
			an.bRegion = peers[i].Region
			an.bAddrs = hostAddrs(peers[i].PublicIP, peers[i].Candidates)
			an.bHasSrflx = hasSrflx(peers[i].Candidates)
		}
	}
	picked := pickRelays(peers, callerKey, targetKey, an, max, exclude)
	var out []RelayPeer
	for _, p := range picked {
		if p.Name == "" {
			continue // revoked while the pick ran
		}
		out = append(out, RelayPeer{Name: p.Name, Key: p.Key, HostKey: p.HostKey, Candidates: p.Candidates})
	}
	return out
}

// pickRelays filters and ranks the room's peers into a peer-relay pick. It is
// pure (no I/O), so the policy is unit-tested directly.
//
// Filter: has the relay kind, is neither the caller nor the target, and both
// legs can reach it — the caller -> R leg and the target -> R leg each need R
// reachable: R has an srflx candidate AND that leg has a srflx candidate of its
// own (cone NAT punches through R's NAT), or R is on that leg's private LAN
// subnet (or the same host via loopback), or R sits on a direct public IP. A
// shared observed public IP is NOT enough: hosts behind one NAT (sandboxes,
// CGNAT, cloud NAT gateways) share an egress IP without being mutually
// reachable or hairpinning, so a symmetric-NAT leg (no srflx) can only reach R
// over the LAN/loopback or at a direct public IP — never on bare PublicIP
// equality, which is a Tier-1 ranking signal only. A relay either side cannot
// reach is never offered: the caller then reports "no peer relay available" in
// one round trip instead of stalling on an unreachable relay.
//
// Rank (priority tiers, not hard filters):
//  1. co-located with the caller or target (same LAN subnet or public IP)
//  2. a direct public IP node (no NAT: a host candidate IP equals an srflx IP)
//  3. same edge region as the caller or the target
//  4. everything else eligible
//
// Ties break by region affinity (a relay matching both the caller's and the
// target's edge region, then one matching either, then the rest), then by
// platform (linux/* before others), then by earlier Since (longer uptime). At
// most max are returned.
func pickRelays(peers []relayPeer, callerKey, targetKey string, an relayAnchors, max int, exclude map[string]struct{}) []relayPeer {
	type ranked struct {
		p     relayPeer
		tier  int
		score int
		plat  int
	}
	var rs []ranked
	for _, p := range peers {
		if p.Key == callerKey || p.Key == targetKey {
			continue
		}
		if len(exclude) > 0 && p.Name != "" {
			if _, skip := exclude[strings.ToLower(strings.TrimSpace(p.Name))]; skip {
				continue
			}
		}
		if !slices.Contains(p.Kinds, proto.StreamRelay) {
			continue
		}
		if len(p.Candidates) == 0 {
			continue
		}
		addrs := hostAddrs(p.PublicIP, p.Candidates)
		samePubA := an.aPublic != "" && p.PublicIP == an.aPublic
		samePubB := an.bPublic != "" && p.PublicIP == an.bPublic
		lanA := lanAny(addrs, an.aAddrs)
		lanB := lanAny(addrs, an.bAddrs)
		coLocated := lanA || lanB || samePubA || samePubB
		pub := directPublic(p)
		rHasSrflx := hasSrflx(p.Candidates)
		aReaches := lanA || pub || (an.aHasSrflx && rHasSrflx)
		bReaches := lanB || pub || (an.bHasSrflx && rHasSrflx)
		if !aReaches || !bReaches {
			continue
		}
		var tier int
		switch {
		case coLocated:
			tier = 1
		case directPublic(p):
			tier = 2
		case p.Region != "" && (p.Region == an.aRegion || p.Region == an.bRegion):
			tier = 3
		default:
			tier = 4
		}
		rs = append(rs, ranked{p: p, tier: tier, score: regionScore(p.Region, an.aRegion, an.bRegion), plat: platformRank(p.Platform)})
	}
	sort.SliceStable(rs, func(i, j int) bool {
		if rs[i].tier != rs[j].tier {
			return rs[i].tier < rs[j].tier
		}
		if rs[i].score != rs[j].score {
			return rs[i].score < rs[j].score
		}
		if rs[i].plat != rs[j].plat {
			return rs[i].plat < rs[j].plat
		}
		return rs[i].p.Since.Before(rs[j].p.Since)
	})
	if max > 0 && len(rs) > max {
		rs = rs[:max]
	}
	out := make([]relayPeer, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.p)
	}
	return out
}

// regionScore ranks a relay's region against the caller's and the target's
// edge regions for a tie inside one tier: 0 when the relay is in both (both
// known and equal to it), 1 when it is in either, 2 otherwise (including a
// relay with no region). Lower is better.
func regionScore(region, aRegion, bRegion string) int {
	if region == "" {
		return 2
	}
	both := aRegion != "" && bRegion != "" && region == aRegion && region == bRegion
	if both {
		return 0
	}
	if region == aRegion || region == bRegion {
		return 1
	}
	return 2
}

// hostAddrs parses a public IP and the host addresses of a candidate set into
// unmapped IPs, skipping anything unparseable.
func hostAddrs(publicIP string, cands []link.Candidate) []netip.Addr {
	var out []netip.Addr
	if publicIP != "" {
		if ip, err := netip.ParseAddr(publicIP); err == nil {
			out = append(out, ip.Unmap())
		}
	}
	for _, c := range cands {
		if ip, err := netip.ParseAddr(c.Host); err == nil {
			out = append(out, ip.Unmap())
		}
	}
	return out
}

// hasSrflx reports whether a candidate set has a server-reflexive candidate.
func hasSrflx(cands []link.Candidate) bool {
	return slices.ContainsFunc(cands, func(c link.Candidate) bool { return c.Type == "srflx" })
}

// directPublic reports whether a node sits on a public IP with no NAT: one of
// its host candidates has the same IP as one of its srflx candidates.
func directPublic(p relayPeer) bool {
	host := map[string]bool{}
	for _, c := range p.Candidates {
		if c.Type == "host" {
			host[c.Host] = true
		}
	}
	for _, c := range p.Candidates {
		if c.Type == "srflx" && host[c.Host] {
			return true
		}
	}
	return false
}

// lanAny reports whether any address in addrs shares a private LAN subnet with
// any address in others.
func lanAny(addrs, others []netip.Addr) bool {
	for _, a := range addrs {
		for _, o := range others {
			if lanMatch(a, o) {
				return true
			}
		}
	}
	return false
}

// lanMatch reports whether two addresses are on the same reachable local
// segment: both loopback (the same host's stack, e.g. 127.0.0.1 / ::1), or both
// private, the same family, and equal under a /24 (IPv4) or /64 (IPv6) mask.
// PrefixFrom keeps the interface address (Masked derives the subnet), so it
// never collapses a host onto a masked network.
func lanMatch(a, b netip.Addr) bool {
	if !a.IsValid() || !b.IsValid() || a.Is4() != b.Is4() {
		return false
	}
	if a.IsLoopback() && b.IsLoopback() {
		return true // same host: loopback is not "private" but is reachable
	}
	if !a.IsPrivate() || !b.IsPrivate() {
		return false
	}
	bits := 64
	if a.Is4() {
		bits = 24
	}
	return netip.PrefixFrom(a, bits).Masked() == netip.PrefixFrom(b, bits).Masked()
}

// platformRank prefers a server platform (linux/*) over a desktop one for a
// relay, which must stay awake to forward: 0 for linux, 1 otherwise.
func platformRank(p string) int {
	if strings.HasPrefix(p, "linux/") {
		return 0
	}
	return 1
}
