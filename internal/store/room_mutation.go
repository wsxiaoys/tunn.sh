package store

import (
	"slices"
	"sort"
	"time"

	"tunn.sh/internal/naming"
)

// roomDelta is what a *Room mutation changes outside the room value: the keys
// to claim in or release from the key index, the paired-app fingerprints whose
// push endpoints to drop, and whether the room itself changed. changed is
// false only for an idempotent no-op (an app device re-added, or an already
// enrolled node re-enrolled), so the shell skips its commit and the revision
// does not advance; a real change with an otherwise empty delta (SetNodeNote)
// still sets it true.
type roomDelta struct {
	claim    []string
	release  []string
	dropPush []string
	changed  bool
}

func sortDevices(ds []Device) {
	sort.Slice(ds, func(i, j int) bool { return ds[i].Name < ds[j].Name })
}

func sortNodes(ns []Node) {
	sort.Slice(ns, func(i, j int) bool { return ns[i].Name < ns[j].Name })
}

func validateName(name string) error {
	if !naming.ValidName(name) {
		return ErrBadName
	}
	return nil
}

// nameTakenByOther reports whether name is used in r by a different key.
func (r Room) nameTakenByOther(name, exceptKey string) bool {
	if d, ok := r.Device(name); ok && d.Key != exceptKey {
		return true
	}
	if n, ok := r.Node(name); ok && n.Key != exceptKey {
		return true
	}
	return false
}

// newRoom builds a room whose first device is keyLine's key, a KindSSH device
// named after the key's comment (or derived from the key). The caller has
// already normalized key and checked that no room holds it and that id is free.
func newRoom(id, key, keyComment string, now time.Time) Room {
	name := DeriveName(keyComment, key, false)
	return Room{
		ID:      id,
		Created: now,
		Devices: []Device{{Name: name, Key: key, Kind: KindSSH, Added: now}},
	}
}

// addDeviceInput is a validated AddDevice request.
type addDeviceInput struct {
	key        string
	keyComment string
	name       string // for KindSSH: explicit name or ""; for KindApp: normalized label base
	kind       string // KindSSH or KindApp
}

// prepareAddDevice normalizes keyLine and validates kind and name.
func prepareAddDevice(keyLine, name, kind string) (addDeviceInput, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return addDeviceInput{}, err
	}
	switch kind {
	case KindSSH:
		if name != "" && !naming.ValidName(name) {
			return addDeviceInput{}, ErrBadName
		}
		return addDeviceInput{key: key, keyComment: KeyComment(keyLine), name: name, kind: kind}, nil
	case KindApp:
		base := naming.NormalizeName(name)
		if base == "" {
			base = "app"
		}
		return addDeviceInput{key: key, name: base, kind: kind}, nil
	default:
		return addDeviceInput{}, ErrNoAccess
	}
}

// addDevice adds in's key as a device of r. keyOwner is the id of the room
// already holding the key ("" if free). Re-adding this room's own app device
// is an idempotent no-op. A paired app cannot be added on a key that is
// already a node of this room (ErrNoAccess); an ssh device may share a key
// with a node.
func (r *Room) addDevice(in addDeviceInput, keyOwner string, now time.Time) (Device, roomDelta, error) {
	if keyOwner != "" && keyOwner != r.ID {
		return Device{}, roomDelta{}, ErrKeyTaken
	}
	if keyOwner == r.ID {
		if d, ok := r.DeviceByKey(in.key); ok {
			if in.kind == KindApp && d.Kind == KindApp {
				return d, roomDelta{}, nil
			}
			return Device{}, roomDelta{}, ErrKeyTaken
		}
		if in.kind == KindApp {
			return Device{}, roomDelta{}, ErrNoAccess
		}
		// The key is already a node of this room: an ssh device may also hold
		// a device entry (the dual presence the key index accounts for), so
		// the add proceeds and claims nothing.
	}

	var name string
	if in.kind == KindApp {
		name = uniqueName(*r, in.name, "")
	} else {
		name = in.name
		if name == "" {
			if n, ok := r.NodeByKey(in.key); ok {
				name = n.Name
			} else {
				name = uniqueName(*r, DeriveName(in.keyComment, in.key, false), in.key)
			}
		} else if r.nameTakenByOther(name, in.key) {
			return Device{}, roomDelta{}, ErrNameTaken
		}
	}

	d := Device{Name: name, Key: in.key, Kind: in.kind, Added: now}
	r.Devices = append(r.Devices, d)
	sortDevices(r.Devices)

	var claim []string
	if keyOwner == "" {
		claim = []string{in.key}
	}
	return d, roomDelta{claim: claim, changed: true}, nil
}

// renameDevice renames the device called name to newName, and also renames the
// same key's node entry if present.
func (r *Room) renameDevice(name, newName string) (Device, roomDelta, error) {
	idx := slices.IndexFunc(r.Devices, func(d Device) bool { return d.Name == name })
	if idx < 0 {
		return Device{}, roomDelta{}, ErrNoMember
	}
	d := r.Devices[idx]
	if r.nameTakenByOther(newName, d.Key) {
		return Device{}, roomDelta{}, ErrNameTaken
	}
	d.Name = newName
	r.Devices[idx] = d
	sortDevices(r.Devices)

	if nIdx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Key == d.Key }); nIdx >= 0 {
		r.Nodes[nIdx].Name = newName
		sortNodes(r.Nodes)
	}
	return d, roomDelta{changed: true}, nil
}

// removeDevice revokes the device called name. The last ssh device key cannot
// be removed (close the room instead).
func (r *Room) removeDevice(name string) (Device, roomDelta, error) {
	idx, sshDevices := -1, 0
	for i, d := range r.Devices {
		if d.Name == name {
			idx = i
		}
		if d.Kind == KindSSH {
			sshDevices++
		}
	}
	if idx < 0 {
		return Device{}, roomDelta{}, ErrNoMember
	}
	d := r.Devices[idx]
	if d.Kind == KindSSH && sshDevices == 1 {
		return Device{}, roomDelta{}, ErrLastDevice
	}
	r.Devices = slices.Delete(r.Devices, idx, idx+1)
	var release []string
	if !r.HasKey(d.Key) {
		release = []string{d.Key}
	}
	return d, roomDelta{release: release, dropPush: appPushFP(d), changed: true}, nil
}

// addNodeInput is a validated AddNode / EnrollNode request.
type addNodeInput struct {
	key           string
	keyComment    string
	name          string // "" derives the name (or reuses existing device name)
	restricted    bool
	upstream      string
	suffixOnClash bool
}

// prepareAddNode normalizes keyLine and validates name when given.
func prepareAddNode(keyLine, name string) (addNodeInput, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return addNodeInput{}, err
	}
	if name != "" && !naming.ValidName(name) {
		return addNodeInput{}, ErrBadName
	}
	return addNodeInput{key: key, keyComment: KeyComment(keyLine), name: name}, nil
}

// prepareEnrollNode normalizes keyLine and validates name (when non-empty) for EnrollNode.
func prepareEnrollNode(keyLine, name string, restricted bool, upstream string, suffixOnClash bool) (addNodeInput, error) {
	in, err := prepareAddNode(keyLine, name)
	if err != nil {
		return addNodeInput{}, err
	}
	in.restricted = restricted
	in.upstream = upstream
	in.suffixOnClash = suffixOnClash
	return in, nil
}

// addNode adds in's key as a node of r.
func (r *Room) addNode(in addNodeInput, keyOwner string, now time.Time) (Node, roomDelta, error) {
	if keyOwner != "" && keyOwner != r.ID {
		return Node{}, roomDelta{}, ErrKeyTaken
	}
	name := in.name
	if keyOwner == r.ID {
		if _, ok := r.NodeByKey(in.key); ok {
			return Node{}, roomDelta{}, ErrKeyTaken
		}
		if d, ok := r.DeviceByKey(in.key); ok {
			if d.Kind == KindApp {
				return Node{}, roomDelta{}, ErrNoAccess
			}
			if name == "" {
				name = d.Name
			}
		}
	}
	if name == "" {
		name = uniqueName(*r, DeriveName(in.keyComment, in.key, true), in.key)
	} else if r.nameTakenByOther(name, in.key) {
		if in.suffixOnClash {
			name = uniqueName(*r, name, in.key)
		} else {
			return Node{}, roomDelta{}, ErrNameTaken
		}
	}

	n := Node{Name: name, Key: in.key, Restricted: in.restricted, Upstream: in.upstream, Added: now}
	r.Nodes = append(r.Nodes, n)
	sortNodes(r.Nodes)

	var claim []string
	if keyOwner == "" {
		claim = []string{in.key}
	}
	return n, roomDelta{claim: claim, changed: true}, nil
}

// enrollNode enrolls in's key as a node of r: idempotent no-op if already a
// node of r, ErrNoAccess if a KindApp device of r, ErrKeyTaken if in another
// room.
func (r *Room) enrollNode(in addNodeInput, keyOwner string, now time.Time) (Node, roomDelta, error) {
	if keyOwner != "" && keyOwner != r.ID {
		return Node{}, roomDelta{}, ErrKeyTaken
	}
	if keyOwner == r.ID {
		if n, ok := r.NodeByKey(in.key); ok {
			return n, roomDelta{}, nil
		}
	}
	return r.addNode(in, keyOwner, now)
}

// enrollNodeAtRev enforces expectedRev (when > 0) before enrolling in's key.
func (r *Room) enrollNodeAtRev(in addNodeInput, expectedRev uint64, keyOwner string, now time.Time) (Node, roomDelta, error) {
	if expectedRev > 0 && r.Rev != expectedRev {
		return Node{}, roomDelta{}, ErrRevMismatch
	}
	return r.enrollNode(in, keyOwner, now)
}

// updateNode renames the node called name to newName, and also renames the
// same key's device entry if present.
func (r *Room) updateNode(name, newName string) (Node, roomDelta, error) {
	idx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Name == name })
	if idx < 0 {
		return Node{}, roomDelta{}, ErrNoMember
	}
	n := r.Nodes[idx]
	if r.nameTakenByOther(newName, n.Key) {
		return Node{}, roomDelta{}, ErrNameTaken
	}
	n.Name = newName
	r.Nodes[idx] = n
	sortNodes(r.Nodes)

	if dIdx := slices.IndexFunc(r.Devices, func(d Device) bool { return d.Key == n.Key }); dIdx >= 0 {
		r.Devices[dIdx].Name = newName
		sortDevices(r.Devices)
	}
	return n, roomDelta{changed: true}, nil
}

// setNodeNote sets the free-text note of the node called name ("" clears it).
func (r *Room) setNodeNote(name, note string) (Node, roomDelta, error) {
	idx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Name == name })
	if idx < 0 {
		return Node{}, roomDelta{}, ErrNoMember
	}
	n := r.Nodes[idx]
	n.Note = NormalizeNote(note)
	r.Nodes[idx] = n
	return n, roomDelta{changed: true}, nil
}

// setNodeRestricted sets whether the node called name is restricted from
// reaching other nodes in the room. Re-setting the same value is a no-op
// that does not advance Room.Rev.
func (r *Room) setNodeRestricted(name string, restricted bool) (Node, roomDelta, error) {
	idx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Name == name })
	if idx < 0 {
		return Node{}, roomDelta{}, ErrNoMember
	}
	n := r.Nodes[idx]
	if n.Restricted == restricted {
		return n, roomDelta{}, nil
	}
	n.Restricted = restricted
	r.Nodes[idx] = n
	return n, roomDelta{changed: true}, nil
}

// removeNode revokes the node called name.
func (r *Room) removeNode(name string) (Node, roomDelta, error) {
	idx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Name == name })
	if idx < 0 {
		return Node{}, roomDelta{}, ErrNoMember
	}
	n := r.Nodes[idx]
	r.Nodes = slices.Delete(r.Nodes, idx, idx+1)
	var release []string
	if !r.HasKey(n.Key) {
		release = []string{n.Key}
	}
	return n, roomDelta{release: release, changed: true}, nil
}

// close returns r as closed — at the revision of its close, with ClosedAt set
// — plus the tombstone record to persist (members cleared so no keys or names
// remain on disk or in Redis) and the delta of keys to free and push endpoints
// to drop.
func (r *Room) close(now time.Time) (closed Room, tombstone Room, delta roomDelta) {
	closed = r.clone()
	closed.Rev++
	closed.ClosedAt = &now
	tombstone = Room{
		ID:       closed.ID,
		Created:  closed.Created,
		Rev:      closed.Rev,
		ClosedAt: &now,
	}
	delta = roomDelta{changed: true}
	seen := make(map[string]struct{}, len(r.Devices)+len(r.Nodes))
	for _, d := range r.Devices {
		if _, dup := seen[d.Key]; !dup {
			seen[d.Key] = struct{}{}
			delta.release = append(delta.release, d.Key)
		}
		delta.dropPush = append(delta.dropPush, appPushFP(d)...)
	}
	for _, n := range r.Nodes {
		if _, dup := seen[n.Key]; !dup {
			seen[n.Key] = struct{}{}
			delta.release = append(delta.release, n.Key)
		}
	}
	return closed, tombstone, delta
}
