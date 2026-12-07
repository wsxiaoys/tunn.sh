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
// caller-key sets. A key that is no longer a node has its tunnel closed.
func (m *Mesh) UpdateMember(roomID, name, newName string, a store.Access) (store.Member, error) {
	mem, err := m.Store.UpdateMember(roomID, name, newName, a)
	if err != nil {
		return mem, err
	}
	if n := m.node(roomID, mem.Key); n != nil && !mem.Node {
		n.kick(ErrNoLongerNode.Error())
	}
	if mem.Kind == "" {
		m.dropSeen(mem.Key)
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
		a.Node = true
		return m.UpdateMember(roomID, mem.Name, mem.Name, a)
	}
	return m.AddMember(roomID, key, "", store.Access{Node: true})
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
	m.dropSeen(mem.Key)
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
		m.dropSeen(d.Key)
	}
	for _, n := range m.nodes.inRoom(roomID) {
		n.kick(ErrRoomClosed.Error())
	}
	if obs := m.live(); obs != nil {
		obs.DropRoom(roomID)
	}
	m.changed(roomID)
	return nil
}

// HasLiveSubscriber reports whether any KindApp member of roomID has opted
// into Live Activity / Live Status updates.
func (m *Mesh) HasLiveSubscriber(roomID string) bool {
	reg, ok := m.Store.(store.PushRegistry)
	if !ok {
		return false
	}
	room, ok, err := m.Store.Room(roomID)
	if err != nil || !ok {
		return false
	}
	for _, mem := range room.Members {
		if mem.Kind != store.KindApp {
			continue
		}
		fp := mem.Fingerprint()
		if fp == "" {
			continue
		}
		ep, found, err := reg.GetPushEndpoint(fp)
		if err == nil && found && ep.LiveEnabled {
			return true
		}
	}
	return false
}

// SyncKeys pushes the room's current authorized caller keys and LiveCounts
// flag to every node of roomID held by this edge, and broadcasts a room-scoped
// live event on Redis so peer edges re-sync their nodes too.
func (m *Mesh) SyncKeys(roomID string) {
	m.syncKeys(roomID)
	m.events.liveChanged(roomID, "")
}

func (m *Mesh) syncKeys(roomID string) {
	room, ok, err := m.Store.Room(roomID)
	if err != nil || !ok {
		return
	}
	liveCounts := m.HasLiveSubscriber(roomID)
	for _, n := range m.nodes.inRoom(roomID) {
		mem, ok := room.MemberByKey(n.Key)
		if !ok || !mem.Node {
			continue // being kicked
		}
		_ = n.ctrl.Send(proto.Msg{
			Type:           proto.TypeKeys,
			AuthorizedKeys: CallerKeys(room, mem),
			LiveCounts:     liveCounts,
		})
	}
}

// JumpCmd is the command logging into node name.
func JumpCmd(name string) string { return "ssh " + TargetHost(name) }
