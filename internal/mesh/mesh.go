// Package mesh tracks online nodes and keeps them consistent with the room
// store: it registers node tunnels, resolves `ssh -J` targets, blindly relays
// inner SSH connections, and pushes authorized-key changes to nodes.
//
// All access policy lives in Allowed; both enforcement points (Resolve on
// the outer hop, CallerKeys on the node's inner SSH server) derive from it.
package mesh

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/interedge"
	"tunn.sh/internal/netwin"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/store"
	"tunn.sh/internal/stun"
)

// Errors returned when resolving targets.
var (
	ErrDenied       = errors.New(proto.ErrDenied)
	ErrBadTarget    = errors.New("unknown target: use ssh -J tunn.sh <name>, or ssh tunn.sh+<name>; install the ssh config block once with `ssh tunn.sh ssh-config | sh`")
	ErrUnknownNode  = errors.New("unknown node")
	ErrOffline      = errors.New("node is offline")
	ErrNotNodeKey   = errors.New("this key is not authorized as a node")
	ErrNoLongerNode = errors.New("this key is no longer a node")
	ErrRoomClosed   = errors.New("room closed")
	ErrMemberRevoke = errors.New("key revoked")
	ErrUnsupported  = errors.New("unsupported")
)

// unreadable logs a failed store read and returns store.ErrUnavailable, the
// error a caller is told: the detail (it names the Redis address) stays in
// the log.
func unreadable(err error) error {
	log.Printf("mesh: %v", err)
	return store.ErrUnavailable
}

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

// Node is one online node.
type Node struct {
	Room     string
	Key      string // member key the tunnel authenticated with
	HostKey  string
	Platform string // "linux/amd64"
	Shell    string
	// Uploads is the node's absolute uploads root (<dataDir>/uploads), from
	// its hello; "" when the node resolved no data dir. Additive and
	// omitempty on the wire: an old node omits it.
	Uploads string
	Kinds   []string // stream kinds the node serves ("ssh", "web", "punch")
	// PublicIP is the node's observed TCP source IP at this edge, from the
	// node tunnel's RemoteAddr. It is what lets a peer-relay pick detect two
	// co-located nodes behind disjoint private subnets (a sandbox/VM and its
	// host) even when neither's srflx survives symmetric-NAT filtering. "" when
	// unknown (an old caller path, or a test).
	PublicIP string
	// cands are the node's direct-link candidates (ip:port), sanitized from
	// its hello and hot-updated when it sends a "candidates" control message.
	// Held behind a pointer so a resolve on another goroutine reads them
	// without a data race; nil until the first hello candidates are stored.
	cands atomic.Pointer[[]proto.Candidate]
	// nat is the node's NAT classification (internal/stun taxonomy), from its
	// hello and refreshed on a "candidates" control message. Behind a pointer
	// for the same reason as cands; nil until the first hello.
	nat   atomic.Pointer[string]
	Since time.Time

	sess *yamux.Session
	ctrl *proto.Conn

	bytesIn  atomic.Int64 // caller → node
	bytesOut atomic.Int64 // node → caller
	streams  atomic.Int64 // live relayed connections
}

// NodeInfo is a read-only snapshot of a Node.
//
// EdgeID and Region identify the edge that holds the node's tunnel — where
// the node is homed in the edge network, not where the machine is. Both are
// "" on a local (single-edge) mesh, and Region is "" on an edge that was
// given none; a display omits an empty one.
type NodeInfo struct {
	Name, Key, HostKey, Platform, Shell string
	Kinds                               []string // stream kinds served
	// Uploads is the node's absolute uploads root (<dataDir>/uploads), or ""
	// when it reported none (an old node, or one with no resolvable home).
	Uploads string
	// NAT is the node's NAT classification (internal/stun taxonomy), "" when it
	// reported none (an old node, or before its first gather).
	NAT               string
	Since             time.Time
	BytesIn, BytesOut int64
	Streams           int64
	EdgeID, Region    string
}

// info snapshots n.
func (n *Node) info(name string) NodeInfo {
	return NodeInfo{
		Name: name, Key: n.Key, HostKey: n.HostKey, Platform: n.Platform, Shell: n.Shell,
		Uploads: n.Uploads, Kinds: n.Kinds, NAT: n.NAT(), Since: n.Since,
		BytesIn: n.bytesIn.Load(), BytesOut: n.bytesOut.Load(), Streams: n.streams.Load(),
	}
}

// NAT returns the node's last reported NAT classification ("" when it reported
// none). Safe to call while the node hot-updates it.
func (n *Node) NAT() string {
	if p := n.nat.Load(); p != nil {
		return *p
	}
	return ""
}

// setNAT records the node's NAT classification.
func (n *Node) setNAT(class string) { n.nat.Store(&class) }

// Candidates returns the node's current direct-link candidates (ip:port),
// sanitized. It is safe to call while the node hot-updates them (a live
// "candidates" control message).
func (n *Node) Candidates() []proto.Candidate {
	if p := n.cands.Load(); p != nil {
		return *p
	}
	return nil
}

// setCandidates replaces the node's candidates with the sanitized set c.
func (n *Node) setCandidates(c []proto.Candidate) { n.cands.Store(&c) }

func (n *Node) kick(reason string) {
	_ = n.ctrl.Send(proto.Msg{Type: proto.TypeError, Error: reason})
	// Give the message a moment to flush before tearing down the session.
	time.AfterFunc(200*time.Millisecond, func() { _ = n.sess.Close() })
}

// Mesh is the in-memory registry of online nodes on top of a Store.
type Mesh struct {
	Store store.Store

	// ClientSum, when set, names the sha256 of the tunn client the server
	// serves for a platform. It is put in a node's welcome so the node can
	// replace itself when the server publishes a newer build. Nil (e.g. in
	// tests and non-server uses) simply omits Build from the welcome.
	ClientSum func(platform string) (string, bool)

	// SessionRate caps each session's node stream, both directions sharing
	// one token bucket, in bytes per second once SessionBurst bytes are
	// spent; 0 = no limit.
	SessionRate, SessionBurst int

	nodes  nodeDirectory // online node tunnels
	events eventBus      // change fanout (for UIs)
	// peers dials the edges holding the nodes this edge does not; nil without
	// an inter-edge address, and then such a node is
	// offline here.
	peers *interedge.Pool
	// splicedOut counts the live caller streams this edge relays to nodes
	// other edges hold: Stream.Relay of a spliced Stream. They count on the
	// holding edge's Node, not on any node here.
	splicedOut atomic.Int64
	// held counts the node tunnels registered here and not yet unregistered:
	// a node leaves it only once its lease is removed.
	held atomic.Int64
	// edgeID and region identify this edge on the nodes it holds (NodeInfo);
	// "" on a local mesh.
	edgeID, region string

	// roomChanged is the hook OnRoomChanged registers; nil until then.
	roomChanged atomic.Pointer[func(roomID string)]

	mu      sync.Mutex
	devices map[string]map[*deviceConn]bool // device key → open relay sockets
	ssh     map[string]int                  // member key → open SSH connections
	seen    map[string]time.Time            // member key → last activity (relay or ssh)
}

type deviceConn struct{ close func() }

// New returns a Mesh backed by st.
func New(st store.Store) *Mesh {
	return &Mesh{Store: st, nodes: newLocalDirectory(), events: &localBus{},
		devices: map[string]map[*deviceConn]bool{}, ssh: map[string]int{},
		seen: map[string]time.Time{}}
}

// AttachSSH registers an open SSH connection of key; call the returned func
// when the connection ends. Presence only: the server ends a revoked key's
// `ssh -J` sessions itself, and its commands re-check
// access as they run.
func (m *Mesh) AttachSSH(key string) (detach func()) {
	m.mu.Lock()
	m.ssh[key]++
	m.seen[key] = time.Now()
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if m.ssh[key]--; m.ssh[key] <= 0 {
				delete(m.ssh, key)
			}
			m.seen[key] = time.Now()
			m.mu.Unlock()
		})
	}
}

// SSHSeen reports whether key has open SSH connections, and when it was last
// active (zero if never since the server started).
func (m *Mesh) SSHSeen(key string) (connected bool, last time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ssh[key] > 0, m.seen[key]
}

// Generation is incremented on every membership or presence change.
func (m *Mesh) Generation() uint64 { return m.events.generation() }

// Watch returns a channel closed at the next change. Take it before reading
// state, then wait on it: no change is missed.
func (m *Mesh) Watch() <-chan struct{} { return m.events.watch() }

// bump records a presence change and wakes watchers.
func (m *Mesh) bump() { m.events.publish() }

// changed records a change to roomID in the store, wakes watchers, and
// runs the OnRoomChanged hook.
func (m *Mesh) changed(roomID string) {
	m.events.roomChanged(roomID)
	m.notifyRoomChanged(roomID)
}

// OnRoomChanged registers fn to run after every change to a room this edge
// learns of: its own, once committed, and on Redis another edge's
// room.changed, once applied to the store cache. roomID is "" after a
// resync, when changes may have been missed: any room may have changed. fn
// runs on the notifying goroutine (the admin's action or the event
// subscription), so it must not block for long. It is how the server
// re-checks the caller sessions it granted; the mesh knows nothing of them.
func (m *Mesh) OnRoomChanged(fn func(roomID string)) { m.roomChanged.Store(&fn) }

func (m *Mesh) notifyRoomChanged(roomID string) {
	if fn := m.roomChanged.Load(); fn != nil {
		(*fn)(roomID)
	}
}

// AttachDevice registers an open relay socket of a device key; closeFn is
// called when the device is revoked. Call the returned func when the socket
// ends.
func (m *Mesh) AttachDevice(key string, closeFn func()) (detach func()) {
	dc := &deviceConn{close: closeFn}
	m.mu.Lock()
	if m.devices[key] == nil {
		m.devices[key] = map[*deviceConn]bool{}
	}
	m.devices[key][dc] = true
	m.seen[key] = time.Now()
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.devices[key], dc)
		if len(m.devices[key]) == 0 {
			delete(m.devices, key)
		}
		m.seen[key] = time.Now()
		m.mu.Unlock()
	}
}

// DeviceSeen reports whether a device has open relay sockets, and when it
// was last active (zero if never since the server started).
func (m *Mesh) DeviceSeen(key string) (connected bool, last time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.devices[key]) > 0, m.seen[key]
}

// kickDevice closes every relay socket of key.
func (m *Mesh) kickDevice(key string) {
	m.mu.Lock()
	var conns []*deviceConn
	for dc := range m.devices[key] {
		conns = append(conns, dc)
	}
	delete(m.seen, key)
	m.mu.Unlock()
	for _, dc := range conns {
		dc.close()
	}
}

// yamuxConfig is the edge's node tunnel yamux configuration: the defaults plus
// the raised stream window, so the node<->edge tunnel is not throttled to
// window/RTT on a high-BDP link (see netwin). The node's dial-out client uses
// the same window.
func yamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = netwin.SessionKeepAlive
	cfg.MaxStreamWindowSize = netwin.SessionStreamWindow
	return cfg
}

// Serve runs a node tunnel on conn (the node's `tunn.sh` subsystem channel)
// for the caller's key. publicIP is the node's observed TCP source IP at this
// edge ("" when unknown); it is recorded on the node and its lease so a
// peer-relay pick can detect co-located nodes. It returns when the tunnel ends.
func (m *Mesh) Serve(conn io.ReadWriteCloser, key, publicIP string) error {
	sess, err := yamux.Server(conn, yamuxConfig())
	if err != nil {
		return err
	}
	defer sess.Close()

	st, err := sess.AcceptStream()
	if err != nil {
		return fmt.Errorf("accept control stream: %w", err)
	}
	ctrl := proto.NewConn(st)
	hello, err := ctrl.Recv()
	if err != nil || hello.Type != proto.TypeHello {
		return fmt.Errorf("expected hello: %v", err)
	}
	fail := func(e error) error {
		_ = ctrl.Send(proto.Msg{Type: proto.TypeError, Error: e.Error()})
		time.Sleep(100 * time.Millisecond)
		return e
	}

	room, mem, ok, err := m.Store.Lookup(key)
	if err != nil {
		// No answer about the key: end the tunnel without an error message,
		// which the node would take as a refusal and stay down; it retries.
		return err
	}
	if !ok || !mem.Node {
		return fail(ErrNotNodeKey)
	}

	n := &Node{
		Room: room.ID, Key: key,
		HostKey: hello.HostKey, Platform: cleanPlatform(hello.Platform), Shell: hello.Shell,
		Uploads: cleanUploads(hello.Uploads), Kinds: cleanStreams(hello.Streams), PublicIP: cleanPublicIP(publicIP),
		Since: time.Now(), sess: sess, ctrl: ctrl,
	}
	n.setCandidates(cleanCandidates(hello.Candidates))
	n.setNAT(cleanNAT(hello.NAT))
	build := ""
	if m.ClientSum != nil {
		build, _ = m.ClientSum(n.Platform)
	}
	if err := ctrl.Send(proto.Msg{
		Type: proto.TypeWelcome, Version: proto.Version,
		Room: room.ID, Name: mem.Name, Reachable: mem.Reachable,
		Build:          build,
		Skill:          skill.Markdown(room.ID),
		AuthorizedKeys: CallerKeys(room, mem),
	}); err != nil {
		return err
	}
	m.register(n)
	defer m.unregister(n)

	// The control stream stays open: a node that goes away closes it, and a
	// node's live "candidates" refresh updates its candidates — and, on
	// Redis, its lease — without reconnecting.
	go func() {
		for {
			msg, err := ctrl.Recv()
			if err != nil {
				_ = sess.Close()
				return
			}
			if msg.Type == proto.TypeCandidates {
				n.setCandidates(cleanCandidates(msg.Candidates))
				n.setNAT(cleanNAT(msg.NAT))
				m.nodes.updateLease(n)
			}
		}
	}()
	<-sess.CloseChan()
	return nil
}

func cleanPlatform(p string) string { return printable(p, 32) }

// cleanUploads sanitizes the node's advertised uploads root: an absolute,
// printable path, capped so a buggy node cannot bloat the lease or a room
// snapshot. Anything that is not absolute is dropped.
func cleanUploads(p string) string {
	if !strings.HasPrefix(p, "/") {
		return ""
	}
	return printable(p, 4096)
}

// cleanStreams keeps the stream kinds this server knows.
func cleanStreams(in []string) []string {
	var out []string
	for _, k := range in {
		if (k == proto.StreamSSH || k == proto.StreamSSHResume || k == proto.StreamWeb || k == proto.StreamPunch || k == proto.StreamRelay || k == proto.StreamDiag) && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// Serves reports whether the node accepts streams of kind.
func (n NodeInfo) Serves(kind string) bool { return slices.Contains(n.Kinds, kind) }

// Serves reports whether the node accepts streams of kind.
func (n *Node) Serves(kind string) bool { return slices.Contains(n.Kinds, kind) }

// maxCandidates bounds the candidates kept from a node's hello or a live
// refresh, so a buggy or hostile node cannot bloat the lease or a resolve
// response.
const maxCandidates = 16

// cleanCandidates keeps the usable candidates from a node's hello or a live
// "candidates" refresh: type "host" or "srflx", a literal IP, a real port, and
// an address a peer could actually dial. It drops loopback, link-local,
// unspecified and multicast addresses plus CGNAT (100.64/10), and caps the
// count. A "srflx" (server-reflexive) candidate must moreover be globally
// routable, so a private (RFC 1918) or ULA address is dropped — only a "host"
// candidate may be a LAN address. IPv4 and IPv6 are both kept (IPv4 in IPv6
// form is unmapped), and duplicates collapse.
func cleanCandidates(in []proto.Candidate) []proto.Candidate {
	var out []proto.Candidate
	seen := map[proto.Candidate]bool{}
	for _, c := range in {
		if len(out) >= maxCandidates {
			break
		}
		if c.Type != "host" && c.Type != "srflx" {
			continue
		}
		if c.Port < 1 || c.Port > 65535 {
			continue
		}
		ip, err := netip.ParseAddr(c.Host)
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if !usableCandidate(ip) {
			continue
		}
		if c.Type == "srflx" && ip.IsPrivate() {
			continue // a server-reflexive address must be globally routable
		}
		cand := proto.Candidate{Type: c.Type, Host: ip.String(), Port: c.Port}
		if seen[cand] {
			continue
		}
		seen[cand] = true
		out = append(out, cand)
	}
	return out
}

// usableCandidate reports whether ip is an address a peer could dial: not
// loopback, link-local, unspecified or multicast, and not CGNAT.
func usableCandidate(ip netip.Addr) bool {
	if !ip.IsValid() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	return !cgNat(ip)
}

// cgNat reports whether ip is in 100.64.0.0/10, the carrier-grade NAT range no
// peer can reach.
func cgNat(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	return b[0] == 100 && b[1]&0xc0 == 0x40
}

// cleanPublicIP normalizes a node's observed TCP source IP to a bare,
// unmapped IP string, or "" when it is empty or unparseable. It keeps the
// value the server records on a node and its lease, so a peer-relay pick
// compares like with like.
func cleanPublicIP(s string) string {
	if s == "" {
		return ""
	}
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return ""
	}
	return ip.Unmap().String()
}

// cleanNAT keeps a NAT classification the server recognizes ("cone",
// "symmetric", "udp-blocked", "stun-timeout", "disabled", "unknown"),
// normalizing anything else — an old node's empty string, or a hostile value —
// to "" so it is omitted from the lease and info rather than echoed back.
func cleanNAT(s string) string {
	if stun.ValidNAT(s) {
		return s
	}
	return ""
}

// printable keeps ASCII letters, digits and . - + _ / (no control chars or
// terminal escapes reach the TUI), at most n bytes.
func printable(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".-+_/", r)) {
			return r
		}
		return -1
	}, s)
	if len(s) > n {
		s = s[:n]
	}
	return s
}

func (m *Mesh) register(n *Node) {
	m.held.Add(1)
	if old := m.nodes.put(n); old != nil {
		old.kick("replaced by a newer connection with the same key")
	}
	m.bump()
}

func (m *Mesh) unregister(n *Node) {
	m.nodes.remove(n)
	m.held.Add(-1)
	m.bump()
}

func (m *Mesh) node(roomID, key string) *Node { return m.nodes.get(roomID, key) }

// LiveStreams is the live relayed work of this edge, by where the node is.
type LiveStreams struct {
	Local      int64 // streams on the nodes this edge holds: callers here, and splices other edges opened here
	SplicedOut int64 // caller streams this edge relays to nodes other edges hold
}

// Total is every live stream of the edge.
func (l LiveStreams) Total() int64 { return l.Local + l.SplicedOut }

// LiveStreams counts this edge's live streams: what a graceful drain waits
// for. A caller session (SSH or web) is one stream, counted on the edge
// that holds its node and, when spliced, also as spliced out on the edge
// the caller reached; so every edge with a live session in it counts it.
func (m *Mesh) LiveStreams() LiveStreams {
	var l LiveStreams
	for _, n := range m.nodes.all() {
		l.Local += n.streams.Load()
	}
	l.SplicedOut = m.splicedOut.Load()
	return l
}

// HeldNodes counts the node tunnels this edge holds. A closed tunnel is
// still counted until its unregistration, lease removal included, is done.
func (m *Mesh) HeldNodes() int { return int(m.held.Load()) }

// Online lists the online nodes of a room under their current names, sorted
// by name: the nodes this edge holds and, on Redis, those its presence view
// shows held by other edges (counters zero, they count where held).
// It is the display path (`info`, the browser snapshot, the TUI), so it reads
// the room with Room, from RAM; a key no longer a member is left out.
func (m *Mesh) Online(roomID string) []NodeInfo {
	room, _, _ := m.Store.Room(roomID) // unreadable: no member, so no node shows online
	var out []NodeInfo
	held := map[string]bool{}
	for _, n := range m.nodes.inRoom(roomID) {
		held[n.Key] = true
		mem, ok := room.MemberByKey(n.Key)
		if !ok {
			continue // revoked; being kicked
		}
		info := n.info(mem.Name)
		info.EdgeID, info.Region = m.edgeID, m.region
		out = append(out, info)
	}
	for _, n := range m.nodes.elsewhere(roomID) {
		mem, ok := room.MemberByKey(n.Key)
		if held[n.Key] || !ok {
			continue // held here after all, or revoked (its edge kicks it)
		}
		n.Name = mem.Name
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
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

// ── room operations (used by the admin TUI) ────────────────────────────────

// AddMember authorizes a key and pushes the new caller-key sets to the
// room's nodes. An empty name is derived (§1.4).
func (m *Mesh) AddMember(roomID, key, name string, a store.Access) (store.Member, error) {
	mem, err := m.Store.AddMember(roomID, key, name, a)
	if err != nil {
		return mem, err
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return mem, nil
}

// UpdateMember renames a key and sets its access, then pushes the new
// caller-key sets (a reachable change takes effect immediately). A key that
// is no longer a node has its tunnel closed.
func (m *Mesh) UpdateMember(roomID, name, newName string, a store.Access) (store.Member, error) {
	mem, err := m.Store.UpdateMember(roomID, name, newName, a)
	if err != nil {
		return mem, err
	}
	if n := m.node(roomID, mem.Key); n != nil && !mem.Node {
		n.kick(ErrNoLongerNode.Error())
	}
	if !mem.Device {
		m.kickDevice(mem.Key)
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return mem, nil
}

// AddDevice authorizes a paired browser and pushes its key to
// the room's nodes so they accept its web terminals.
func (m *Mesh) AddDevice(roomID, key, label string) (store.Member, error) {
	mem, err := m.Store.AddDevice(roomID, key, label)
	if err != nil {
		return mem, err
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return mem, nil
}

// Enroll authorizes key as a node: the invite flow's approve step. An
// unknown key becomes a node-only member whose empty name is derived and
// refined from the node's hostname on its first tunnel, like any node added in
// the TUI. A key already in the same room — the admin's own key, typically —
// gains node access and keeps its name and its other access.
func (m *Mesh) Enroll(roomID, key string) (store.Member, error) {
	room, mem, ok, err := m.Store.Lookup(key)
	if err != nil {
		return store.Member{}, unreadable(err)
	}
	if ok {
		if room.ID != roomID {
			return store.Member{}, store.ErrKeyTaken
		}
		// An existing same-room member (an admin, typically) gains node
		// access while keeping its other access. A device key cannot become
		// a node: Access.valid drops Node when Device is set, so the caller's
		// post-check in cmdInvite still fails cleanly.
		a := mem.Access
		a.Node, a.Reachable = true, true
		return m.UpdateMember(roomID, mem.Name, mem.Name, a)
	}
	// A joined node is shared with peer nodes by default.
	return m.AddMember(roomID, key, "", store.Access{Node: true, Reachable: true})
}

// SetNote sets the node's free-text note and bumps the UI. The note
// is room metadata; it does not affect access.
func (m *Mesh) SetNote(roomID, name, note string) (store.Member, error) {
	mem, err := m.Store.SetNote(roomID, name, note)
	if err != nil {
		return mem, err
	}
	m.changed(roomID)
	return mem, nil
}

// SetReachable toggles whether other nodes may reach the node called name.
func (m *Mesh) SetReachable(roomID, name string, reachable bool) (store.Member, error) {
	room, ok, err := m.Store.Room(roomID)
	if err != nil {
		return store.Member{}, unreadable(err)
	}
	if !ok {
		return store.Member{}, store.ErrNoRoom
	}
	mem, ok := room.Member(name)
	if !ok {
		return store.Member{}, store.ErrNoMember
	}
	a := mem.Access
	a.Reachable = reachable
	return m.UpdateMember(roomID, name, name, a)
}

// RemoveMember revokes a key, disconnects its node, and pushes the new
// caller-key sets to the room's nodes.
func (m *Mesh) RemoveMember(roomID, name string) error {
	mem, err := m.Store.RemoveMember(roomID, name)
	if err != nil {
		return err
	}
	if n := m.node(roomID, mem.Key); n != nil {
		n.kick(ErrMemberRevoke.Error())
	}
	m.kickDevice(mem.Key)
	m.syncKeys(roomID)
	m.changed(roomID)
	return nil
}

// CloseRoom deletes the room and disconnects all of its nodes.
func (m *Mesh) CloseRoom(roomID string) error {
	room, err := m.Store.CloseRoom(roomID)
	if err != nil {
		return err
	}
	for _, d := range room.Devices() {
		m.kickDevice(d.Key)
	}
	for _, n := range m.nodes.inRoom(roomID) {
		n.kick(ErrRoomClosed.Error())
	}
	m.changed(roomID)
	return nil
}

func (m *Mesh) syncKeys(roomID string) {
	room, ok, err := m.Store.Room(roomID)
	if err != nil || !ok {
		return
	}
	for _, n := range m.nodes.inRoom(roomID) {
		mem, ok := room.MemberByKey(n.Key)
		if !ok || !mem.Node {
			continue // being kicked
		}
		_ = n.ctrl.Send(proto.Msg{Type: proto.TypeKeys, AuthorizedKeys: CallerKeys(room, mem)})
	}
}

// JumpCmd is the command logging into node name through the relay host.
func JumpCmd(relay, name string) string { return "ssh " + relay + "+" + name }
