package mesh

import (
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// ── room operations (used by the TUI) ──────────────────────────────────────

// AddDevice authorizes a device key and pushes the new caller-key sets to the
// room's nodes.
func (m *Mesh) AddDevice(roomID, key, name string) (store.Device, error) {
	dev, err := m.Store.AddDevice(roomID, key, name)
	if err != nil {
		return dev, err
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return dev, nil
}

// EnrollDevice authorizes a device key from a pairing/invite claim and pushes
// the new caller-key sets to the room's nodes.
func (m *Mesh) EnrollDevice(roomID, key, label string) (store.Device, error) {
	dev, err := m.Store.EnrollDevice(roomID, key, label)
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
	return m.AddNodeWithOptions(roomID, key, store.AddNodeOptions{Name: name})
}

// AddNodeWithOptions atomically authorizes a node key with optional name and
// restricted flag, then pushes the new caller-key sets to the room's nodes.
func (m *Mesh) AddNodeWithOptions(roomID, key string, opts store.AddNodeOptions) (store.Node, error) {
	nd, err := m.Store.AddNodeWithOptions(roomID, key, opts)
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

// EditNode atomically updates a node's name and/or restricted state.
// Caller keys are pushed when either changed, and room watchers are notified.
func (m *Mesh) EditNode(roomID, name string, opts store.EditNodeOptions) (store.EditNodeResult, error) {
	res, err := m.Store.EditNode(roomID, name, opts)
	if err != nil {
		return res, err
	}
	if res.Renamed || res.RestrictedChanged {
		m.syncKeys(roomID)
	}
	if res.Changed() {
		m.changed(roomID)
	}
	return res, nil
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
	m.nodes.delLastNote(nd.Key)
	m.nodes.delLastSeen(nd.Key)
	m.dropSeen(nd.Key)
	m.syncKeys(roomID)
	m.changed(roomID)
	return nil
}

// EnrollNode authorizes key as a node of roomID according to opts, pushes
// updated caller-key sets to online nodes, and notifies room watchers. When
// opts.RotateMatchingHostKey rotates an existing node in-place, the old live
// tunnel (if online on this edge) is disconnected and its cached note is
// migrated to the new key.
func (m *Mesh) EnrollNode(roomID, key string, opts store.EnrollNodeOptions) (store.Node, error) {
	res, err := m.Store.EnrollNode(roomID, key, opts)
	if err != nil {
		return store.Node{}, err
	}
	if oldKey := res.RotatedFrom; oldKey != "" && oldKey != res.Node.Key {
		var isDevice bool
		if room, ok, rerr := m.Store.Room(roomID); rerr == nil && ok {
			_, isDevice = room.DeviceByKey(oldKey)
		}
		var liveNote string
		oldNode := m.node(roomID, oldKey)
		if oldNode != nil {
			liveNote = oldNode.Note()
		}
		m.nodes.moveLastNote(oldKey, res.Node.Key, liveNote)
		m.nodes.delLastSeen(oldKey)
		if oldNode != nil {
			if isDevice {
				oldNode.kick(ErrNoLongerNode.Error())
			} else {
				oldNode.kick(ErrMemberRevoke.Error())
			}
		}
		if !isDevice {
			m.dropSeen(oldKey)
		}
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return res.Node, nil
}

// RotateNodeKey atomically rotates a node's room-member key from oldKey to
// newKey, pushes updated caller-key sets to peer nodes, and notifies room
// watchers.
func (m *Mesh) RotateNodeKey(roomID, oldKey, newKey string) (store.Node, error) {
	nd, _, err := m.rotateNodeKey(roomID, oldKey, newKey, "")
	return nd, err
}

func (m *Mesh) rotateNodeKey(roomID, oldKey, newKey, note string) (store.Node, bool, error) {
	normOld, err := store.NormalizeKey(oldKey)
	if err != nil {
		return store.Node{}, false, err
	}
	nd, err := m.Store.RotateNodeKey(roomID, normOld, newKey)
	if err != nil {
		return nd, false, err
	}
	var isDevice bool
	if room, ok, rerr := m.Store.Room(roomID); rerr == nil && ok {
		_, isDevice = room.DeviceByKey(normOld)
	}
	if normOld != nd.Key {
		liveNote := note
		if liveNote == "" {
			if oldNode := m.node(roomID, normOld); oldNode != nil {
				liveNote = oldNode.Note()
			}
		}
		m.nodes.moveLastNote(normOld, nd.Key, liveNote)
		m.nodes.delLastSeen(normOld)
		if !isDevice {
			m.dropSeen(normOld)
		}
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return nd, isDevice, nil
}

// PruneExpiredNodes physically removes expired nodes from roomID in the store,
// cleans up cached note/seen state for pruned non-device keys, pushes updated
// caller keys to remaining online nodes, and notifies room watchers.
func (m *Mesh) PruneExpiredNodes(roomID string) ([]store.Node, error) {
	pruned, err := m.Store.PruneExpiredNodes(roomID)
	if err != nil || len(pruned) == 0 {
		return pruned, err
	}
	room, ok, rerr := m.Store.Room(roomID)
	for _, nd := range pruned {
		if rerr == nil && ok {
			if _, isDev := room.DeviceByKey(nd.Key); isDev {
				continue
			}
		}
		m.nodes.delLastNote(nd.Key)
		m.nodes.delLastSeen(nd.Key)
		m.dropSeen(nd.Key)
	}
	m.syncKeys(roomID)
	m.changed(roomID)
	return pruned, nil
}

// EnsureOIDCRule idempotently ensures an OIDC trust rule exists on roomID.
func (m *Mesh) EnsureOIDCRule(roomID string, rule store.OIDCRule) error {
	if err := m.Store.EnsureOIDCRule(roomID, rule); err != nil {
		return err
	}
	m.changed(roomID)
	return nil
}

// AddOIDCRule strictly adds a named OIDC trust rule to roomID and notifies
// room watchers.
func (m *Mesh) AddOIDCRule(roomID string, rule store.OIDCRule) (store.OIDCRule, error) {
	added, err := m.Store.AddOIDCRule(roomID, rule)
	if err != nil {
		return store.OIDCRule{}, err
	}
	m.changed(roomID)
	return added, nil
}

// RemoveOIDCRule removes the named OIDC trust rule from roomID and notifies
// room watchers.
func (m *Mesh) RemoveOIDCRule(roomID, name string) (store.OIDCRule, error) {
	removed, err := m.Store.RemoveOIDCRule(roomID, name)
	if err != nil {
		return store.OIDCRule{}, err
	}
	m.changed(roomID)
	return removed, nil
}

// ClaimOIDCJTI atomically claims a single-use OIDC JWT jti for ttl.
func (m *Mesh) ClaimOIDCJTI(jti string, ttl time.Duration) (bool, error) {
	return m.Store.ClaimOIDCJTI(jti, ttl)
}

// ReleaseOIDCJTI releases an OIDC JWT jti claim after a transient failure.
func (m *Mesh) ReleaseOIDCJTI(jti string) error {
	return m.Store.ReleaseOIDCJTI(jti)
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
		m.nodes.delLastNote(n.Key)
		m.nodes.delLastSeen(n.Key)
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

// HasLiveSubscriber reports whether any device of roomID has opted into Live
// Activity / Live Status updates.
func (m *Mesh) HasLiveSubscriber(roomID string) bool {
	if _, ok := m.Store.(store.PushRegistry); !ok {
		return false
	}
	room, ok, err := m.Store.Room(roomID)
	if err != nil || !ok {
		return false
	}
	return m.hasLiveSubscriberInRoom(room)
}

// loadPushEndpoints fetches push endpoints for fps, issuing a single batched
// GetPushEndpoints call when reg implements store.PushBatchReader and falling
// back to per-FP GetPushEndpoint calls otherwise.
func loadPushEndpoints(reg store.PushRegistry, fps []string) map[string]store.PushEndpoint {
	if len(fps) == 0 {
		return nil
	}
	if batch, ok := reg.(store.PushBatchReader); ok {
		eps, err := batch.GetPushEndpoints(fps)
		if err != nil {
			return nil
		}
		return eps
	}
	eps := make(map[string]store.PushEndpoint, len(fps))
	for _, fp := range fps {
		ep, found, err := reg.GetPushEndpoint(fp)
		if err == nil && found {
			eps[fp] = ep
		}
	}
	return eps
}

func (m *Mesh) hasLiveSubscriberInRoom(room store.Room) bool {
	reg, ok := m.Store.(store.PushRegistry)
	if !ok || len(room.Devices) == 0 {
		return false
	}
	fps := make([]string, 0, len(room.Devices))
	for _, d := range room.Devices {
		if fp := d.Fingerprint(); fp != "" {
			fps = append(fps, fp)
		}
	}
	for _, ep := range loadPushEndpoints(reg, fps) {
		if ep.LiveEnabled {
			return true
		}
	}
	return false
}

// SyncKeys pushes the room's current authorized caller keys and LiveCounts
// flag to every node of roomID held by this edge, and broadcasts a room-scoped
// live event on Redis so peer edges re-sync their nodes too.
func (m *Mesh) SyncKeys(roomID string) {
	m.SyncKeysWithLive(roomID, "")
}

// SyncKeysWithLive pushes the room's current authorized caller keys and
// LiveCounts flag to every node of roomID held by this edge, and broadcasts a
// single room-scoped live event on Redis (when clearFP is non-empty, peer edges
// also clear cached live-dispatch state for that app fingerprint before
// re-syncing their nodes).
func (m *Mesh) SyncKeysWithLive(roomID, clearFP string) {
	if m == nil || roomID == "" {
		return
	}
	m.syncKeys(roomID)
	m.events.liveChanged(roomID, clearFP)
}

func (m *Mesh) syncKeys(roomID string) {
	nodes := m.nodes.inRoom(roomID)
	if len(nodes) == 0 {
		return
	}
	room, ok, err := m.Store.Room(roomID)
	if err != nil || !ok {
		return
	}
	liveCounts := m.hasLiveSubscriberInRoom(room)
	for _, n := range nodes {
		nd, ok := room.NodeByKey(n.Key)
		if !ok {
			continue // being kicked
		}
		_, isDevice := room.DeviceByKey(nd.Key)
		selfRestricted := nd.Restricted
		selfIsDevice := isDevice
		n.controlRev(proto.Msg{
			Type:           proto.TypeKeys,
			AuthorizedKeys: CallerKeys(room, nd),
			LiveCounts:     liveCounts,
			SelfRestricted: &selfRestricted,
			SelfIsDevice:   &selfIsDevice,
		}, room.Rev)
	}
}

// JumpCmd is the command logging into node name.
func JumpCmd(name string) string { return "ssh " + TargetHost(name) }
