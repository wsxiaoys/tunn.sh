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
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// Errors returned when resolving targets.
var (
	ErrDenied       = errors.New("permission denied")
	ErrBadTarget    = errors.New("unknown target: use ssh tunn.sh+<name>; install the ssh config block once with `ssh tunn.sh ssh-config | sh`")
	ErrOffline      = errors.New("node is offline")
	ErrNotNodeKey   = errors.New("this key is not authorized as a node")
	ErrNoLongerNode = errors.New("this key is no longer a node")
	ErrRoomClosed   = errors.New("room closed")
	ErrMemberRevoke = errors.New("key revoked")
	ErrUnsupported  = errors.New("unsupported")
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

// Node is one online node.
type Node struct {
	Room     string
	Key      string // member key the tunnel authenticated with
	HostKey  string
	Platform string // "linux/amd64"
	Shell    string
	Kinds    []string // stream kinds the node serves ("ssh", "web")
	Since    time.Time

	sess *yamux.Session
	ctrl *proto.Conn

	bytesIn  atomic.Int64 // caller → node
	bytesOut atomic.Int64 // node → caller
	streams  atomic.Int64 // live relayed connections
}

// NodeInfo is a read-only snapshot of a Node.
type NodeInfo struct {
	Name, Key, HostKey, Platform, Shell string
	Kinds                               []string // stream kinds served
	Since                               time.Time
	BytesIn, BytesOut                   int64
	Streams                             int64
}

// info snapshots n; the caller holds Mesh.mu.
func (n *Node) info(name string) NodeInfo {
	return NodeInfo{
		Name: name, Key: n.Key, HostKey: n.HostKey, Platform: n.Platform, Shell: n.Shell,
		Kinds: n.Kinds, Since: n.Since,
		BytesIn: n.bytesIn.Load(), BytesOut: n.bytesOut.Load(), Streams: n.streams.Load(),
	}
}

func (n *Node) kick(reason string) {
	_ = n.ctrl.Send(proto.Msg{Type: proto.TypeError, Error: reason})
	// Give the message a moment to flush before tearing down the session.
	time.AfterFunc(200*time.Millisecond, func() { _ = n.sess.Close() })
}

// Mesh is the in-memory registry of online nodes on top of a Store.
type Mesh struct {
	Store *store.Store

	// ClientSum, when set, names the sha256 of the tunn client the server
	// serves for a platform. It is put in a node's welcome so the node can
	// replace itself when the server publishes a newer build. Nil (e.g. in
	// tests and non-server uses) simply omits Build from the welcome.
	ClientSum func(platform string) (string, bool)

	mu      sync.Mutex
	nodes   map[string]map[string]*Node     // room → member key → node
	devices map[string]map[*deviceConn]bool // device key → open relay sockets
	ssh     map[string]int                  // member key → open SSH connections
	seen    map[string]time.Time            // member key → last activity (relay or ssh)
	gen     atomic.Uint64                   // bumped on every change (for UIs)
	watch   chan struct{}                   // closed and replaced on every bump
}

type deviceConn struct{ close func() }

// New returns a Mesh backed by st.
func New(st *store.Store) *Mesh {
	return &Mesh{Store: st, nodes: map[string]map[string]*Node{},
		devices: map[string]map[*deviceConn]bool{}, ssh: map[string]int{},
		seen: map[string]time.Time{}}
}

// AttachSSH registers an open SSH connection of key; call the returned func
// when the connection ends. Presence only: revoking a key does not drop its
// live connections (their commands re-check access as they run).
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
func (m *Mesh) Generation() uint64 { return m.gen.Load() }

// Watch returns a channel closed at the next change. Take it before reading
// state, then wait on it: no change is missed.
func (m *Mesh) Watch() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.watch == nil {
		m.watch = make(chan struct{})
	}
	return m.watch
}

// bump records a membership or presence change and wakes watchers.
func (m *Mesh) bump() {
	m.gen.Add(1)
	m.mu.Lock()
	if m.watch != nil {
		close(m.watch)
		m.watch = nil
	}
	m.mu.Unlock()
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

// Serve runs a node tunnel on conn (the node's `tunn.sh` subsystem channel)
// for the caller's key. It returns when the tunnel ends.
func (m *Mesh) Serve(conn io.ReadWriteCloser, key string) error {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = 20 * time.Second
	sess, err := yamux.Server(conn, cfg)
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

	room, mem, ok := m.Store.Lookup(key)
	if !ok || !mem.Node {
		return fail(ErrNotNodeKey)
	}
	if mem.NameAuto {
		// First connect: name the node after its host (§1.4).
		if renamed, changed, err := m.Store.NameFromHost(room.ID, key, hello.Hostname); err == nil {
			mem = renamed
			if changed {
				room, _ = m.Store.Room(room.ID)
				m.bump()
			}
		}
	}

	n := &Node{
		Room: room.ID, Key: key,
		HostKey: hello.HostKey, Platform: cleanPlatform(hello.Platform), Shell: hello.Shell,
		Kinds: cleanStreams(hello.Streams),
		Since: time.Now(), sess: sess, ctrl: ctrl,
	}
	build := ""
	if m.ClientSum != nil {
		build, _ = m.ClientSum(n.Platform)
	}
	if err := ctrl.Send(proto.Msg{
		Type: proto.TypeWelcome, Version: proto.Version,
		Room: room.ID, Name: mem.Name, Reachable: mem.Reachable,
		Build:          build,
		AuthorizedKeys: CallerKeys(room, mem),
	}); err != nil {
		return err
	}
	m.register(n)
	defer m.unregister(n)

	// The control stream stays open: a node that goes away closes it.
	go func() {
		for {
			if _, err := ctrl.Recv(); err != nil {
				_ = sess.Close()
				return
			}
		}
	}()
	<-sess.CloseChan()
	return nil
}

func cleanPlatform(p string) string { return printable(p, 32) }

// cleanStreams keeps the stream kinds this server knows.
func cleanStreams(in []string) []string {
	var out []string
	for _, k := range in {
		if (k == proto.StreamSSH || k == proto.StreamWeb || k == proto.StreamMux) && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// Serves reports whether the node accepts streams of kind.
func (n NodeInfo) Serves(kind string) bool { return slices.Contains(n.Kinds, kind) }

// Serves reports whether the node accepts streams of kind.
func (n *Node) Serves(kind string) bool { return slices.Contains(n.Kinds, kind) }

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
	m.mu.Lock()
	room := m.nodes[n.Room]
	if room == nil {
		room = map[string]*Node{}
		m.nodes[n.Room] = room
	}
	old := room[n.Key]
	room[n.Key] = n
	m.mu.Unlock()
	if old != nil {
		old.kick("replaced by a newer connection with the same key")
	}
	m.bump()
}

func (m *Mesh) unregister(n *Node) {
	m.mu.Lock()
	if room := m.nodes[n.Room]; room != nil && room[n.Key] == n {
		delete(room, n.Key)
		if len(room) == 0 {
			delete(m.nodes, n.Room)
		}
	}
	m.mu.Unlock()
	m.bump()
}

func (m *Mesh) node(roomID, key string) *Node {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nodes[roomID][key]
}

// Online lists the online nodes of a room under their current names, sorted
// by name.
func (m *Mesh) Online(roomID string) []NodeInfo {
	room, _ := m.Store.Room(roomID)
	m.mu.Lock()
	var out []NodeInfo
	for key, n := range m.nodes[roomID] {
		mem, ok := room.MemberByKey(key)
		if !ok {
			continue // revoked; being kicked
		}
		out = append(out, n.info(mem.Name))
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// TargetPrefix is the explicit `-J` form of a target, immune to ssh_config
// entries for the bare name: `ssh -J` forwards to the *resolved* HostName, so
// a `Host gpu-1` block would otherwise change the target. It is silently
// accepted for `ssh -J tunn.sh node+<name>` but is not documented anywhere.
const TargetPrefix = "node+"

// ShortPrefix is the documented, one-token target `ssh tunn.sh+<name>`, which
// resolves through the managed ssh config block (`Host tunn.sh+*` →
// `ProxyJump tunn.sh`) that `connect` or `ssh tunn.sh ssh-config | sh`
// installs.
const ShortPrefix = "tunn.sh+"

// ParseTarget validates a ProxyJump host: "tunn.sh+<name>" (the documented
// short form) or "node+<name>" (the silent `-J` form). A bare name or any
// other prefix is refused.
func ParseTarget(host string) (name string, err error) {
	host = strings.ToLower(host)
	switch {
	case strings.HasPrefix(host, ShortPrefix):
		name = host[len(ShortPrefix):]
	case strings.HasPrefix(host, TargetPrefix):
		name = host[len(TargetPrefix):]
	default:
		return "", fmt.Errorf("%q: %w", host, ErrBadTarget)
	}
	if !store.ValidName(name) {
		return "", fmt.Errorf("%q: %w", host, ErrBadTarget)
	}
	return name, nil
}

// Resolve authorizes callerKey to reach host and returns the target node.
func (m *Mesh) Resolve(callerKey, host string) (*Node, error) {
	name, err := ParseTarget(host)
	if err != nil {
		return nil, err
	}
	room, caller, ok := m.Store.Lookup(callerKey)
	if !ok {
		return nil, ErrDenied
	}
	target, ok := room.Member(name)
	if !ok || !target.Node {
		if caller.Admin {
			return nil, fmt.Errorf("%s: %w", host, ErrBadTarget)
		}
		return nil, ErrDenied // don't reveal names a node can't reach
	}
	if !Allowed(caller, target) {
		return nil, ErrDenied
	}
	n := m.node(room.ID, target.Key)
	if n == nil {
		return nil, fmt.Errorf("%s: %w", host, ErrOffline)
	}
	return n, nil
}

// Relay opens a stream of kind (proto.StreamSSH / StreamWeb) to n and copies
// bytes between it and caller until both directions finish. tunn.sh never
// looks inside: the bytes are an inner SSH connection or a Noise session,
// end-to-end encrypted either way. closeWrite half-closes the caller; without
// it the caller is closed as soon as the node's side ends.
func (m *Mesh) Relay(n *Node, kind string, caller io.ReadWriteCloser, closeWrite func() error) error {
	if !n.Serves(kind) {
		return fmt.Errorf("%w: the node's tunn client is too old for %s streams; update it", ErrUnsupported, kind)
	}
	st, err := n.sess.OpenStream()
	if err != nil {
		return err
	}
	if err := proto.WriteStreamHeader(st, kind); err != nil {
		_ = st.Close()
		return err
	}
	n.streams.Add(1)
	defer n.streams.Add(-1)

	done := make(chan struct{})
	go func() {
		c, _ := io.Copy(st, caller)
		n.bytesIn.Add(c)
		_ = st.Close() // yamux Close is a half-close (FIN)
		close(done)
	}()
	c, _ := io.Copy(caller, st)
	n.bytesOut.Add(c)
	if closeWrite != nil {
		// Half-close and let the caller finish its side (SSH).
		_ = closeWrite()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	_ = caller.Close()
	_ = st.Close()
	return nil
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
	m.bump()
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
	m.bump()
	return mem, nil
}

// AddDevice authorizes a paired browser (PLAN-M4 §4) and pushes its key to
// the room's nodes so they accept its web terminals.
func (m *Mesh) AddDevice(roomID, key, label string) (store.Member, error) {
	mem, err := m.Store.AddDevice(roomID, key, label)
	if err != nil {
		return mem, err
	}
	m.syncKeys(roomID)
	m.bump()
	return mem, nil
}

// Enroll authorizes key as a node (M7): the invite flow's approve step. An
// unknown key becomes a node-only member whose empty name is derived and
// refined from the node's hostname on its first tunnel, like any node added in
// the TUI. A key already in the same room — the admin's own key, typically —
// gains node access and keeps its name and its other access.
func (m *Mesh) Enroll(roomID, key string) (store.Member, error) {
	if room, mem, ok := m.Store.Lookup(key); ok {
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
	// A joined node is shared with peer nodes by default (M7).
	return m.AddMember(roomID, key, "", store.Access{Node: true, Reachable: true})
}

// SetNote sets the node's free-text note (M5-D7) and bumps the UI. The note
// is room metadata; it does not affect access.
func (m *Mesh) SetNote(roomID, name, note string) (store.Member, error) {
	mem, err := m.Store.SetNote(roomID, name, note)
	if err != nil {
		return mem, err
	}
	m.bump()
	return mem, nil
}

// SetReachable toggles whether other nodes may reach the node called name.
func (m *Mesh) SetReachable(roomID, name string, reachable bool) (store.Member, error) {
	room, ok := m.Store.Room(roomID)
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
	m.bump()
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
	m.mu.Lock()
	var nodes []*Node
	for _, n := range m.nodes[roomID] {
		nodes = append(nodes, n)
	}
	m.mu.Unlock()
	for _, n := range nodes {
		n.kick(ErrRoomClosed.Error())
	}
	m.bump()
	return nil
}

func (m *Mesh) syncKeys(roomID string) {
	room, ok := m.Store.Room(roomID)
	if !ok {
		return
	}
	m.mu.Lock()
	var nodes []*Node
	for _, n := range m.nodes[roomID] {
		nodes = append(nodes, n)
	}
	m.mu.Unlock()
	for _, n := range nodes {
		mem, ok := room.MemberByKey(n.Key)
		if !ok || !mem.Node {
			continue // being kicked
		}
		_ = n.ctrl.Send(proto.Msg{Type: proto.TypeKeys, AuthorizedKeys: CallerKeys(room, mem)})
	}
}

// JumpCmd is the command logging into node name through the relay host.
func JumpCmd(relay, name string) string { return "ssh " + relay + "+" + name }
