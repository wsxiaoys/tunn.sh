package mesh

import (
	"fmt"
	"strings"

	"tunn.sh/internal/store"
)

// Allowed reports whether caller may open an inner session (SSH, or a web
// terminal for devices) on target.
func Allowed(caller, target store.Member) bool {
	switch {
	case caller.Admin, caller.Device:
		return true // admins and paired browsers reach every node
	case caller.Node && target.Reachable && caller.Key != target.Key:
		return true // nodes reach reachable nodes
	}
	return false
}

// CallerKeys returns the keys allowed to open an inner SSH session on
// target: every member m with Allowed(m, target).
func CallerKeys(r store.Room, target store.Member) []string {
	var keys []string
	for _, m := range r.Members {
		if Allowed(m, target) {
			keys = append(keys, m.Key)
		}
	}
	return keys
}

// Reachable lists the room's nodes caller may reach, by name.
func Reachable(r store.Room, caller store.Member) []store.Member {
	var out []store.Member
	for _, n := range r.Nodes() {
		if Allowed(caller, n) {
			out = append(out, n)
		}
	}
	return out
}

// TargetPrefix is the explicit `-J` form of a target: `ssh -J tunn.sh
// node+<name>`. It stays immune to ssh_config entries for the bare name —
// `ssh -J` forwards to the *resolved* HostName, so a `Host gpu-1` block would
// otherwise change the target — and remains a silent alias for callers that
// spell it out. The bare name is the documented `-J` form (see ParseTarget).
const TargetPrefix = "node+"

// ShortPrefix is the documented, one-token target `ssh tunn.sh+<name>`, which
// resolves through the managed ssh config block (`Host tunn.sh+*` →
// `ProxyJump tunn.sh`) that `connect` installs, or `ssh tunn.sh ssh-config |
// sh` on any other machine. The agent skill is served the same way, with
// `ssh tunn.sh skill | sh`.
const ShortPrefix = "tunn.sh+"

// ParseTarget validates a ProxyJump host: "tunn.sh+<name>" (the documented
// short form), "node+<name>" (the ssh_config-immune alias), or a bare <name>
// (the documented `ssh -J tunn.sh <name>` form). Anything that is not a valid
// node name is refused.
func ParseTarget(host string) (name string, err error) {
	host = strings.ToLower(host)
	switch {
	case strings.HasPrefix(host, ShortPrefix):
		name = host[len(ShortPrefix):]
	case strings.HasPrefix(host, TargetPrefix):
		name = host[len(TargetPrefix):]
	default:
		name = host // the bare `-J` form: ssh -J tunn.sh <name>
	}
	if !store.ValidName(name) {
		return "", fmt.Errorf("%q: %w", host, ErrBadTarget)
	}
	return name, nil
}

// nodeSuggestion returns the node name that name most plausibly meant when it
// is not a node of the room: an unambiguous prefix relation with a node name
// (either one prefixes the other), else a node name within a small edit
// distance. ok is false when nothing is close enough to be a plausible typo.
func nodeSuggestion(name string, nodes []store.Member) (string, bool) {
	var pref string
	npref := 0
	for _, n := range nodes {
		if strings.HasPrefix(n.Name, name) || strings.HasPrefix(name, n.Name) {
			pref, npref = n.Name, npref+1
		}
	}
	if npref == 1 {
		return pref, true
	}
	best, bestDist := "", 1<<30
	for _, n := range nodes {
		d := editDistance(name, n.Name)
		if d <= 2 && d < len(name) && d < bestDist {
			best, bestDist = n.Name, d
		}
	}
	return best, best != ""
}

// editDistance is the Levenshtein distance between a and b in bytes: node
// names are lowercase ASCII, so byte distance is rune distance.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// Resolve authorizes callerKey to reach host and returns the target: the
// node held by this edge, or, on Redis with an inter-edge address, the lease
// of the edge holding it. Open turns the target into a
// stream; the errors Resolve returns are the same either way.
func (m *Mesh) Resolve(callerKey, host string) (*Target, error) {
	name, err := ParseTarget(host)
	if err != nil {
		return nil, err
	}
	room, caller, ok, err := m.Store.Lookup(callerKey)
	if err != nil {
		return nil, unreadable(err)
	}
	if !ok {
		return nil, ErrDenied
	}
	target, ok := room.Member(name)
	if !ok || !target.Node {
		if caller.Admin {
			if cand, ok := nodeSuggestion(name, room.Nodes()); ok {
				return nil, fmt.Errorf("%w %q (did you mean %q?)", ErrUnknownNode, name, cand)
			}
			return nil, fmt.Errorf("%w %q (run 'ssh tunn.sh info' to list nodes)", ErrUnknownNode, name)
		}
		return nil, ErrDenied // don't reveal names a node can't reach
	}
	if !Allowed(caller, target) {
		return nil, ErrDenied
	}
	t := &Target{host: host, room: room.ID, key: target.Key, caller: callerKey}
	if t.node = m.node(room.ID, target.Key); t.node != nil {
		return t, nil
	}
	if m.peers == nil {
		return nil, t.offline() // no inter-edge address: a node held elsewhere is offline
	}
	l, ok := m.nodes.holder(target.Key)
	if !ok {
		return nil, t.offline()
	}
	t.lease = &l
	return t, nil
}
