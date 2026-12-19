package mesh

import (
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// ── room operations (used by the TUI) ──────────────────────────────────────

// AddDevice authorizes a device key (KindSSH or KindApp) and pushes the new
// caller-key sets to the room's nodes.
func (m *Mesh) AddDevice(roomID, key, name, kind string) (store.Device, error) {
	dev, err := m.Store.AddDevice(roomID, key, name, kind)
	if err != nil {
		return dev, err
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return dev, nil
}

// RenameDevice renames a device (and the same key's node entry, if present).
func (m *Mesh) RenameDevice(roomID, name, newName string) (store.Device, error) {
	dev, err := m.Store.RenameDevice(roomID, name, newName)
	if err != nil {
		return dev, err
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return dev, nil
}

// RemoveDevice revokes a device key and pushes the new caller-key sets to the
// room's nodes. If the key is also a node, the node entry survives and its
// tunnel stays open.
func (m *Mesh) RemoveDevice(roomID, name string) error {
	dev, err := m.Store.RemoveDevice(roomID, name)
	if err != nil {
		return err
	}
	m.dropSeen(dev.Key)
	m.syncKeys(roomID)
	m.changed(roomID)
	return nil
}

// AddNode authorizes a node key and pushes the new caller-key sets to the
// room's nodes.
func (m *Mesh) AddNode(roomID, key, name string) (store.Node, error) {
	nd, err := m.Store.AddNode(roomID, key, name)
	if err != nil {
		return nd, err
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return nd, nil
}

// UpdateNode renames a node (and the same key's device entry, if present).
func (m *Mesh) UpdateNode(roomID, name, newName string) (store.Node, error) {
	nd, err := m.Store.UpdateNode(roomID, name, newName)
	if err != nil {
		return nd, err
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return nd, nil
}

// SetNodeNote sets the node's free-text note and bumps the UI. The note
// is room metadata; it does not affect access.
func (m *Mesh) SetNodeNote(roomID, name, note string) (store.Node, error) {
	nd, err := m.Store.SetNodeNote(roomID, name, note)
	if err != nil {
		return nd, err
	}
	m.changed(roomID)
	return nd, nil
}

// SetNodeRestricted sets whether node name is restricted from reaching other
// nodes in the room. When the value changes, it pushes refreshed caller keys
// to every online node so outbound revocation takes effect on live tunnels
// without a reconnect, and bumps the UI.
func (m *Mesh) SetNodeRestricted(roomID, name string, restricted bool) (store.Node, error) {
	var wasRestricted, hadNode bool
	if room, ok, err := m.Store.Room(roomID); err == nil && ok {
		if cur, found := room.Node(name); found {
			wasRestricted, hadNode = cur.Restricted, true
		}
	}
	nd, err := m.Store.SetNodeRestricted(roomID, name, restricted)
	if err != nil {
		return nd, err
	}
	if !hadNode || wasRestricted != nd.Restricted {
		m.syncKeys(roomID)
		m.changed(roomID)
	}
	return nd, nil
}

// RemoveNode revokes a node key, disconnects its live tunnel, and pushes the
// new caller-key sets to the room's nodes.
func (m *Mesh) RemoveNode(roomID, name string) error {
	nd, err := m.Store.RemoveNode(roomID, name)
	if err != nil {
		return err
	}
	if n := m.node(roomID, nd.Key); n != nil {
		n.kick(ErrMemberRevoke.Error())
	}
	m.dropSeen(nd.Key)
	m.syncKeys(roomID)
	m.changed(roomID)
	return nil
}

// Enroll authorizes key as a node: the invite flow's approve step.
func (m *Mesh) Enroll(roomID, key string) (store.Node, error) {
	return m.EnrollAtRevNamed(roomID, 0, key, "")
}

// EnrollNamed authorizes key as a node with an explicit name (or derived name
// when name is empty).
func (m *Mesh) EnrollNamed(roomID, key, name string) (store.Node, error) {
	return m.EnrollAtRevNamed(roomID, 0, key, name)
}

// EnrollAtRev authorizes key as a node when the room is at expectedRev (or
// any revision when expectedRev == 0).
func (m *Mesh) EnrollAtRev(roomID string, expectedRev uint64, key string) (store.Node, error) {
	nd, err := m.Store.EnrollNodeAtRev(roomID, expectedRev, key)
	return m.finishEnroll(roomID, nd, err)
}

// EnrollAtRevRestricted is like EnrollAtRev, setting Restricted on a newly
// enrolled node. An already-enrolled node keeps its existing Restricted value.
func (m *Mesh) EnrollAtRevRestricted(roomID string, expectedRev uint64, key string, restricted bool) (store.Node, error) {
	nd, err := m.Store.EnrollNodeAtRevRestricted(roomID, expectedRev, key, restricted)
	return m.finishEnroll(roomID, nd, err)
}

// EnrollAtRevNamed authorizes key as a node with an explicit name (or derived
// name when name is empty) when the room is at expectedRev (or any revision
// when expectedRev == 0).
func (m *Mesh) EnrollAtRevNamed(roomID string, expectedRev uint64, key, name string) (store.Node, error) {
	nd, err := m.Store.EnrollNodeAtRevNamed(roomID, expectedRev, key, name)
	return m.finishEnroll(roomID, nd, err)
}

// EnrollAtRevNamedRestricted authorizes key as a node on the ticket door:
// explicit name (suffixing on clash), Restricted flag, and optional exec
// Upstream key when the room is at expectedRev (or any revision when
// expectedRev == 0). An already-enrolled node keeps its existing record.
func (m *Mesh) EnrollAtRevNamedRestricted(roomID string, expectedRev uint64, key, name string, restricted bool, upstream string) (store.Node, error) {
	nd, err := m.Store.EnrollNodeAtRevNamedRestricted(roomID, expectedRev, key, name, restricted, upstream)
	return m.finishEnroll(roomID, nd, err)
}

func (m *Mesh) finishEnroll(roomID string, nd store.Node, err error) (store.Node, error) {
	if err != nil {
		return nd, err
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return nd, nil
}

// CloseRoom deletes the room and disconnects all of its nodes.
func (m *Mesh) CloseRoom(roomID string) error {
	room, err := m.Store.CloseRoom(roomID)
	if err != nil {
		return err
	}
	for _, d := range room.Devices {
		m.dropSeen(d.Key)
	}
	for _, n := range room.Nodes {
		m.dropSeen(n.Key)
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

// HasLiveSubscriber reports whether any KindApp device of roomID has opted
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
	for _, d := range room.Devices {
		if d.Kind != store.KindApp {
			continue
		}
		fp := d.Fingerprint()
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
		nd, ok := room.NodeByKey(n.Key)
		if !ok {
			continue // being kicked
		}
		n.control(proto.Msg{
			Type:           proto.TypeKeys,
			AuthorizedKeys: CallerKeys(room, nd),
			LiveCounts:     liveCounts,
		})
	}
}

// JumpCmd is the command logging into node name.
func JumpCmd(name string) string { return "ssh " + TargetHost(name) }
