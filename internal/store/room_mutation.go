package store

import (
	"slices"
	"time"

	"tunn.sh/internal/naming"
)

// roomDelta is what a *Room mutation changes outside the room value: the keys
// to claim in or release from the key index, the paired-app fingerprints whose
// push endpoints to drop, and whether the room itself changed. changed is
// false only for an idempotent no-op (an app device re-added), so the shell
// skips its commit and the revision does not advance; a real change with an
// otherwise empty delta (SetNote) still sets it true.
type roomDelta struct {
	claim    []string
	release  []string
	dropPush []string
	changed  bool
}

// newRoom builds a room whose first member is keyLine's key, a KindSSH device
// named after the key's comment (or derived from the key). The caller has
// already normalized key and checked that no room holds it and that id is free.
func newRoom(id, key, keyComment string, now time.Time) Room {
	name := DeriveName(keyComment, key, false)
	return Room{
		ID:      id,
		Created: now,
		Members: []Member{{Name: name, Key: key, Access: Access{Kind: KindSSH}, Added: now}},
	}
}

// addMemberInput is a validated AddMember request.
type addMemberInput struct {
	key        string
	keyComment string
	name       string // "" derives the name from the key comment
	access     Access
}

// prepareAddMember normalizes keyLine and validates name (when given) and
// access. It is independent of any room, so it runs before the room is loaded.
func prepareAddMember(keyLine, name string, a Access) (addMemberInput, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return addMemberInput{}, err
	}
	if name != "" && !naming.ValidName(name) {
		return addMemberInput{}, ErrBadName
	}
	a, ok := a.valid()
	if !ok {
		return addMemberInput{}, ErrNoAccess
	}
	return addMemberInput{key: key, keyComment: KeyComment(keyLine), name: name, access: a}, nil
}

// addMember adds in's key to r. keyOwner is the id of the room already holding
// the key ("" if free). An empty name is derived from the key comment and made
// unique in r.
func (r *Room) addMember(in addMemberInput, keyOwner string, now time.Time) (Member, roomDelta, error) {
	if keyOwner != "" {
		return Member{}, roomDelta{}, ErrKeyTaken
	}
	name := in.name
	if name == "" {
		name = uniqueName(*r, DeriveName(in.keyComment, in.key, in.access.Node), "")
	} else if _, taken := r.Member(name); taken {
		return Member{}, roomDelta{}, ErrNameTaken
	}
	m := Member{Name: name, Key: in.key, Access: in.access, Added: now}
	r.Members = append(r.Members, m)
	return m, roomDelta{claim: []string{in.key}, changed: true}, nil
}

// addDeviceInput is a validated AddDevice request.
type addDeviceInput struct {
	key  string
	base string // the name base: the normalized label, or "app"
}

// prepareAddDevice normalizes keyLine and the label into a name base.
func prepareAddDevice(keyLine, label string) (addDeviceInput, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return addDeviceInput{}, err
	}
	base := naming.NormalizeName(label)
	if base == "" {
		base = "app"
	}
	return addDeviceInput{key: key, base: base}, nil
}

// addDevice adds in's key as an app device of r, named after in.base and made
// unique. keyOwner is the id of the room already holding the key ("" if free).
// The key of this room's own app device is returned as is (idempotent no-op).
func (r *Room) addDevice(in addDeviceInput, keyOwner string, now time.Time) (Member, roomDelta, error) {
	if keyOwner != "" {
		if m, ok := r.MemberByKey(in.key); ok && keyOwner == r.ID && m.Kind == KindApp {
			return m, roomDelta{}, nil
		}
		return Member{}, roomDelta{}, ErrKeyTaken
	}
	m := Member{Name: uniqueName(*r, in.base, ""), Key: in.key, Access: Access{Kind: KindApp}, Added: now}
	r.Members = append(r.Members, m)
	return m, roomDelta{claim: []string{in.key}, changed: true}, nil
}

// updateMemberInput is a validated UpdateMember request.
type updateMemberInput struct {
	newName string
	access  Access
}

// prepareUpdateMember validates the new name and the new access.
func prepareUpdateMember(newName string, a Access) (updateMemberInput, error) {
	if !naming.ValidName(newName) {
		return updateMemberInput{}, ErrBadName
	}
	a, ok := a.valid()
	if !ok {
		return updateMemberInput{}, ErrNoAccess
	}
	return updateMemberInput{newName: newName, access: a}, nil
}

// updateMember renames the member called name to in.newName and sets its
// access. A member that is neither a node nor a device is refused (use
// removeMember); the room must keep at least one ssh device key.
func (r *Room) updateMember(name string, in updateMemberInput) (Member, roomDelta, error) {
	idx, sshDevices := -1, 0
	for i, m := range r.Members {
		if m.Name == name {
			idx = i
		} else if m.Name == in.newName {
			return Member{}, roomDelta{}, ErrNameTaken
		}
		if m.Kind == KindSSH {
			sshDevices++
		}
	}
	if idx < 0 {
		return Member{}, roomDelta{}, ErrNoMember
	}
	old := r.Members[idx]
	if old.Kind == KindSSH && in.access.Kind != KindSSH && sshDevices == 1 {
		return Member{}, roomDelta{}, ErrLastDevice
	}
	m := old
	if in.newName != old.Name {
		m.Name = in.newName
	}
	m.Access = in.access
	r.Members[idx] = m
	return m, roomDelta{dropPush: appPushFP(old, m.Kind == KindApp), changed: true}, nil
}

// setNote sets the free-text note of the member called name ("" clears it).
func (r *Room) setNote(name, note string) (Member, roomDelta, error) {
	idx := slices.IndexFunc(r.Members, func(m Member) bool { return m.Name == name })
	if idx < 0 {
		return Member{}, roomDelta{}, ErrNoMember
	}
	m := r.Members[idx]
	m.Note = NormalizeNote(note)
	r.Members[idx] = m
	return m, roomDelta{changed: true}, nil
}

// removeMember revokes the member called name. The last ssh device key cannot
// be removed (close the room instead).
func (r *Room) removeMember(name string) (Member, roomDelta, error) {
	idx, sshDevices := -1, 0
	for i, m := range r.Members {
		if m.Name == name {
			idx = i
		}
		if m.Kind == KindSSH {
			sshDevices++
		}
	}
	if idx < 0 {
		return Member{}, roomDelta{}, ErrNoMember
	}
	m := r.Members[idx]
	if m.Kind == KindSSH && sshDevices == 1 {
		return Member{}, roomDelta{}, ErrLastDevice
	}
	r.Members = slices.Delete(r.Members, idx, idx+1)
	return m, roomDelta{release: []string{m.Key}, dropPush: appPushFP(m, false), changed: true}, nil
}

// close returns r as closed — at the revision of its close — with the keys to
// free and the push endpoints to drop.
func (r *Room) close() (Room, roomDelta) {
	c := r.clone()
	c.Rev++
	delta := roomDelta{changed: true}
	for _, m := range r.Members {
		delta.release = append(delta.release, m.Key)
		delta.dropPush = append(delta.dropPush, appPushFP(m, false)...)
	}
	return c, delta
}
