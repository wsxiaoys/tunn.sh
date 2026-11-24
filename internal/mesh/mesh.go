// Package mesh tracks online nodes and keeps them consistent with the room
// store: it registers node tunnels, resolves `ssh -J` targets, blindly relays
// inner SSH connections, and pushes authorized-key changes to nodes.
package mesh

import (
	"errors"
	"fmt"
	"io"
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
	ErrBadTarget    = errors.New("unknown target: use agent, agent+<name> or box+<name>")
	ErrOffline      = errors.New("node is offline")
	ErrAmbiguous    = errors.New("several agents online: use agent+<name>")
	ErrNotNodeKey   = errors.New("this key is not authorized as an agent or box")
	ErrRoomClosed   = errors.New("room closed")
	ErrMemberRevoke = errors.New("key revoked")
)

// Node is one online agent or box.
type Node struct {
	Room    string
	Name    string
	Role    string // proto.RoleAgent or proto.RoleBox
	Key     string // member key the tunnel authenticated with
	HostKey string
	Labels  []string
	Mux     string
	Since   time.Time

	sess *yamux.Session
	ctrl *proto.Conn

	bytesIn  atomic.Int64 // caller → node
	bytesOut atomic.Int64 // node → caller
	streams  atomic.Int64 // live relayed connections
}

// NodeInfo is a read-only snapshot of a Node.
type NodeInfo struct {
	Name, Role, HostKey, Mux string
	Labels                   []string
	Since                    time.Time
	BytesIn, BytesOut        int64
	Streams                  int64
}

func (n *Node) info() NodeInfo {
	return NodeInfo{
		Name: n.Name, Role: n.Role, HostKey: n.HostKey, Mux: n.Mux,
		Labels: append([]string(nil), n.Labels...), Since: n.Since,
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

	mu    sync.Mutex
	nodes map[string]map[string]*Node // room → name → node
	gen   atomic.Uint64               // bumped on every change (for UIs)
}

// New returns a Mesh backed by st.
func New(st *store.Store) *Mesh {
	return &Mesh{Store: st, nodes: map[string]map[string]*Node{}}
}

// Generation is incremented on every membership or presence change.
func (m *Mesh) Generation() uint64 { return m.gen.Load() }

// NodeRole returns the role a member's tunnel serves: agent wins over box.
func NodeRole(mem store.Member) (string, bool) {
	switch {
	case mem.Has(proto.RoleAgent):
		return proto.RoleAgent, true
	case mem.Has(proto.RoleBox):
		return proto.RoleBox, true
	}
	return "", false
}

// CallerKeys returns the keys allowed to open an inner SSH session on a node
// serving role: admins reach everything, agents reach boxes.
func CallerKeys(r store.Room, role string) []string {
	if role == proto.RoleBox {
		return r.KeysWith(proto.RoleAdmin, proto.RoleAgent)
	}
	return r.KeysWith(proto.RoleAdmin)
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
	if !ok {
		return fail(ErrNotNodeKey)
	}
	role, ok := NodeRole(mem)
	if !ok {
		return fail(ErrNotNodeKey)
	}

	n := &Node{
		Room: room.ID, Name: mem.Name, Role: role, Key: key,
		HostKey: hello.HostKey, Labels: hello.Labels, Mux: hello.Mux,
		Since: time.Now(), sess: sess, ctrl: ctrl,
	}
	if err := ctrl.Send(proto.Msg{
		Type: proto.TypeWelcome, Version: proto.Version,
		Room: room.ID, Name: mem.Name, Role: role,
		AuthorizedKeys: CallerKeys(room, role),
	}); err != nil {
		return err
	}
	m.register(n)
	defer m.unregister(n)

	// The control stream stays open; we never expect more from the node, so
	// just wait for the session to end.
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

func (m *Mesh) register(n *Node) {
	m.mu.Lock()
	room := m.nodes[n.Room]
	if room == nil {
		room = map[string]*Node{}
		m.nodes[n.Room] = room
	}
	old := room[n.Name]
	room[n.Name] = n
	m.mu.Unlock()
	if old != nil {
		old.kick("replaced by a newer connection with the same key")
	}
	m.gen.Add(1)
}

func (m *Mesh) unregister(n *Node) {
	m.mu.Lock()
	if room := m.nodes[n.Room]; room != nil && room[n.Name] == n {
		delete(room, n.Name)
		if len(room) == 0 {
			delete(m.nodes, n.Room)
		}
	}
	m.mu.Unlock()
	m.gen.Add(1)
}

// Online lists the online nodes of a room, sorted by role then name.
func (m *Mesh) Online(roomID string) []NodeInfo {
	m.mu.Lock()
	var out []NodeInfo
	for _, n := range m.nodes[roomID] {
		out = append(out, n.info())
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Role != out[j].Role {
			return out[i].Role < out[j].Role // agent < box
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// ParseTarget splits a ProxyJump host into a role and optional name:
// "agent", "agent+<name>", "box+<name>".
func ParseTarget(host string) (role, name string, err error) {
	role, name, _ = strings.Cut(strings.ToLower(host), "+")
	switch {
	case role == proto.RoleAgent:
	case role == proto.RoleBox && name != "":
	default:
		return "", "", ErrBadTarget
	}
	if name != "" && !store.ValidName(name) {
		return "", "", ErrBadTarget
	}
	return role, name, nil
}

// Resolve authorizes callerKey to reach host and returns the target node.
func (m *Mesh) Resolve(callerKey, host string) (*Node, error) {
	role, name, err := ParseTarget(host)
	if err != nil {
		return nil, err
	}
	room, mem, ok := m.Store.Lookup(callerKey)
	if !ok {
		return nil, ErrDenied
	}
	switch role {
	case proto.RoleAgent:
		if !mem.Has(proto.RoleAdmin) {
			return nil, ErrDenied
		}
	case proto.RoleBox:
		if !mem.Has(proto.RoleAdmin) && !mem.Has(proto.RoleAgent) {
			return nil, ErrDenied
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	nodes := m.nodes[room.ID]
	if name != "" {
		n := nodes[name]
		if n == nil || n.Role != role {
			return nil, fmt.Errorf("%s: %w", host, ErrOffline)
		}
		return n, nil
	}
	var found *Node
	for _, n := range nodes {
		if n.Role == role {
			if found != nil {
				return nil, ErrAmbiguous
			}
			found = n
		}
	}
	if found == nil {
		return nil, fmt.Errorf("%s: %w", host, ErrOffline)
	}
	return found, nil
}

// Relay opens a stream to n and copies bytes between it and caller until both
// directions finish. tunn.sh never looks inside: the bytes are an inner,
// end-to-end encrypted SSH connection. closeWrite half-closes the caller.
func (m *Mesh) Relay(n *Node, caller io.ReadWriteCloser, closeWrite func() error) error {
	st, err := n.sess.OpenStream()
	if err != nil {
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
		_ = closeWrite()
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	_ = caller.Close()
	_ = st.Close()
	return nil
}

// ── room operations (used by the admin TUI) ────────────────────────────────

// AddMember authorizes a key and pushes the new caller-key set to the room's
// nodes.
func (m *Mesh) AddMember(roomID, key, name string, roles []string) (store.Member, error) {
	mem, err := m.Store.AddMember(roomID, key, name, roles)
	if err != nil {
		return mem, err
	}
	m.syncKeys(roomID)
	m.gen.Add(1)
	return mem, nil
}

// UpdateMember renames a key and/or replaces its roles, then pushes the new
// caller-key set. If the key's online tunnel no longer matches (renamed, or
// it now serves a different role), the node is asked to reconnect.
func (m *Mesh) UpdateMember(roomID, name, newName string, roles []string) (store.Member, error) {
	mem, err := m.Store.UpdateMember(roomID, name, newName, roles)
	if err != nil {
		return mem, err
	}
	m.mu.Lock()
	n := m.nodes[roomID][name]
	m.mu.Unlock()
	if n != nil && n.Key == mem.Key {
		if role, ok := NodeRole(mem); !ok || role != n.Role || mem.Name != n.Name {
			n.kick("membership changed: run connect again")
		}
	}
	m.syncKeys(roomID)
	m.gen.Add(1)
	return mem, nil
}

// RemoveMember revokes a key, disconnects its node, and pushes the new
// caller-key set to the room's nodes.
func (m *Mesh) RemoveMember(roomID, name string) error {
	mem, err := m.Store.RemoveMember(roomID, name)
	if err != nil {
		return err
	}
	m.mu.Lock()
	n := m.nodes[roomID][mem.Name]
	m.mu.Unlock()
	if n != nil && n.Key == mem.Key {
		n.kick(ErrMemberRevoke.Error())
	}
	m.syncKeys(roomID)
	m.gen.Add(1)
	return nil
}

// CloseRoom deletes the room and disconnects all of its nodes.
func (m *Mesh) CloseRoom(roomID string) error {
	if _, err := m.Store.CloseRoom(roomID); err != nil {
		return err
	}
	m.mu.Lock()
	nodes := m.nodes[roomID]
	m.mu.Unlock()
	for _, n := range nodes {
		n.kick(ErrRoomClosed.Error())
	}
	m.gen.Add(1)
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
		_ = n.ctrl.Send(proto.Msg{Type: proto.TypeKeys, AuthorizedKeys: CallerKeys(room, n.Role)})
	}
}
