package mesh

import (
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// ── room operations (used by the TUI) ──────────────────────────────────────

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
	if mem.Kind == "" {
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
// the TUI. A key already in the same room — a device key, typically — gains
// node access and keeps its name and its other access.
func (m *Mesh) Enroll(roomID, key string) (store.Member, error) {
	room, mem, ok, err := m.Store.Lookup(key)
	if err != nil {
		return store.Member{}, unreadable(err)
	}
	if ok {
		if room.ID != roomID {
			return store.Member{}, store.ErrKeyTaken
		}
		// An existing same-room member (a device, typically) gains node
		// access while keeping its other access. An app cannot become a
		// node: Access.valid drops Node when Kind is "app", so the caller's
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
		_ = n.ctrl.Send(proto.Msg{
			Type:           proto.TypeKeys,
			AuthorizedKeys: CallerKeys(room, mem),
			Devices:        roomDevices(room),
		})
	}
}

// JumpCmd is the command logging into node name through the relay host.
func JumpCmd(relay, name string) string { return "ssh " + relay + "+" + name }
