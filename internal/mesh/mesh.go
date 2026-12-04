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
	"net"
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

	// Notify, when set, handles a node-opened StreamNotify stream for the
	// authenticated node (roomID, nodeKey). Mesh stays transport-only and
	// never imports APNs or HTTP; internal/server sets this seam. The handler
	// owns closing st. Nil simply closes the stream.
	Notify func(roomID, nodeKey string, st net.Conn)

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

	// reconcile dispatches a peer's room.changed (reconcileRoom +
	// notifyRoomChanged) off the event subscription's read goroutine; nil on
	// a local (single-edge) mesh, which has no cross-edge events to apply.
	reconcile *roomReconciler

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
		Devices:        roomDevices(room),
	}); err != nil {
		return err
	}
	m.register(n)
	defer m.unregister(n)

	// Accept further node-opened streams on this tunnel and dispatch them on
	// their stream header's Kind (e.g. StreamNotify for offline push).
	go func() {
		for {
			nst, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go m.serveNodeStream(n, nst)
		}
	}()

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

// serveNodeStream reads the stream header of a node-opened stream and routes
// it to the registered handler seam. Unknown kinds or unset seams are closed.
func (m *Mesh) serveNodeStream(n *Node, st net.Conn) {
	_ = st.SetReadDeadline(time.Now().Add(10 * time.Second))
	h, err := proto.ReadStreamHeader(st)
	_ = st.SetReadDeadline(time.Time{})
	if err != nil {
		_ = st.Close()
		return
	}
	switch h.Kind {
	case proto.StreamNotify:
		if m.Notify != nil {
			m.Notify(n.Room, n.Key, st)
			return
		}
	}
	_ = st.Close()
}

// roomDevices builds the room's device list (name + public key) for welcome
// and keys messages so a node can address offline push notifications.
func roomDevices(r store.Room) []proto.Device {
	devs := r.Devices()
	if len(devs) == 0 {
		return nil
	}
	out := make([]proto.Device, 0, len(devs))
	for _, d := range devs {
		out = append(out, proto.Device{Name: d.Name, Key: d.Key})
	}
	return out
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
		if (k == proto.StreamSSH || k == proto.StreamSSHResume || k == proto.StreamWeb || k == proto.StreamPunch || k == proto.StreamRelay || k == proto.StreamDiag || k == proto.StreamNotify) && !slices.Contains(out, k) {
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
