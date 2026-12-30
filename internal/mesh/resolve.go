package mesh

import (
	"fmt"
	"strings"
	"time"

	"tunn.sh/internal/naming"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// Allowed reports whether caller may open an inner session (SSH, or a web
// terminal for devices) on target.
func Allowed(dev *store.Device, nd *store.Node, target store.Node) bool {
	return dev != nil || (nd != nil && !nd.Restricted && nd.Key != target.Key)
}

// CallerKeys returns the keys allowed to open an inner SSH session on
// target: every device key and every other unrestricted node key in r,
// deduplicated and annotated with a url.Values-encoded caller identity comment.
// When the same key is registered as both a device and a node, both names are
// merged into its comment.
func CallerKeys(r store.Room, target store.Node) []string {
	var order []string
	byKey := make(map[string]proto.PeerIdentity, len(r.Devices)+len(r.Nodes))
	for i := range r.Devices {
		d := &r.Devices[i]
		if Allowed(d, nil, target) {
			if _, ok := byKey[d.Key]; !ok {
				order = append(order, d.Key)
			}
			id := byKey[d.Key]
			if id.Device == "" {
				id.Device = d.Name
			}
			byKey[d.Key] = id
		}
	}
	now := time.Now()
	for i := range r.Nodes {
		n := &r.Nodes[i]
		if n.Key == target.Key || n.Expired(now) {
			continue
		}
		_, alreadyAllowed := byKey[n.Key]
		if Allowed(nil, n, target) || alreadyAllowed {
			if !alreadyAllowed {
				order = append(order, n.Key)
			}
			id := byKey[n.Key]
			if id.Node == "" {
				id.Node = n.Name
			}
			byKey[n.Key] = id
		}
	}
	keys := make([]string, 0, len(order))
	for _, k := range order {
		keys = append(keys, proto.FormatAuthorizedKey(k, byKey[k]))
	}
	return keys
}

// Reachable lists the room's nodes caller may reach, by name.
func Reachable(r store.Room, caller store.LookupResult) []store.Node {
	var out []store.Node
	now := time.Now()
	for _, n := range r.Nodes {
		if n.Expired(now) {
			continue
		}
		if Allowed(caller.Device, caller.Node, n) {
			out = append(out, n)
		}
	}
	return out
}

// TargetSuffix is the documented, one-token target suffix `ssh <name>.tunn`,
// which resolves through the managed ssh config block (`Host *.tunn` →
// `ProxyCommand` / `ProxyJump tunn.sh`) that `connect` installs, or
// `ssh tunn.sh install | sh` on any other machine. The agent skill is
// served by the room over `skills@tunn.sh` via SFTP/SCP.
const TargetSuffix = naming.TargetSuffix

// TargetHost returns the canonical one-token target host for node name
// ("<name>.tunn").
func TargetHost(name string) string { return name + TargetSuffix }

// ParseTarget validates a ProxyJump / ProxyCommand target host: "<name>.tunn"
// (the documented one-token form) or a bare <name> (the documented
// `ssh -J tunn.sh <name>` form). Anything that is not a valid node name is
// refused.
func ParseTarget(host string) (name string, err error) {
	host = strings.ToLower(host)
	name = strings.TrimSuffix(host, TargetSuffix)
	if !naming.ValidName(name) {
		return "", fmt.Errorf("%q: %w", host, ErrBadTarget)
	}
	return name, nil
}

// nodeSuggestion returns the node name that name most plausibly meant when it
// is not a node of the room: an unambiguous prefix relation with a node name
// (either one prefixes the other), else a node name within a small edit
// distance. ok is false when nothing is close enough to be a plausible typo.
func nodeSuggestion(name string, nodes []store.Node) (string, bool) {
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
	res, ok, err := m.Store.Lookup(callerKey)
	if err != nil {
		return nil, unreadable(err)
	}
	if !ok {
		return nil, ErrDenied
	}
	room := res.Room
	// A restricted node-only caller cannot reach peers at all: decide before looking the
	// name up, so an existing peer and a nonexistent name yield the SAME error and no
	// name-enumeration oracle exists.
	if res.Device == nil && res.Node != nil && res.Node.Restricted {
		if name == res.Node.Name {
			return nil, ErrDenied // self-dial stays a plain denial
		}
		return nil, ErrRestricted
	}
	target, ok := room.Node(name)
	if !ok {
		if res.IsDevice() {
			if cand, ok := nodeSuggestion(name, room.Nodes); ok {
				return nil, fmt.Errorf("%w %q (did you mean %q?)", ErrUnknownNode, name, cand)
			}
			return nil, fmt.Errorf("%w %q (run 'ssh tunn.sh info' to list nodes)", ErrUnknownNode, name)
		}
		return nil, ErrDenied // don't reveal names a node can't reach
	}
	if !Allowed(res.Device, res.Node, target) {
		return nil, ErrDenied
	}
	t := &Target{host: host, room: room.ID, key: target.Key, caller: callerKey}
	if t.node = m.node(room.ID, target.Key); t.node != nil {
		t.region = m.region
		return t, nil
	}
	if m.peers == nil {
		return nil, m.offline(t) // no inter-edge address: a node held elsewhere is offline
	}
	l, ok := m.nodes.holder(target.Key)
	if !ok {
		return nil, m.offline(t)
	}
	t.lease = &l
	return t, nil
}
