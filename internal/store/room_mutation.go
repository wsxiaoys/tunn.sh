package store

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/naming"
)

// roomDelta is what a *Room mutation changes outside the room value: the keys
// to claim in or release from the key index, the paired-app fingerprints whose
// push endpoints to drop, and whether the room itself changed. changed is
// false only for an idempotent no-op (an app device re-added, or an already
// enrolled node re-enrolled), so the shell skips its commit and the revision
// does not advance; a real change with an otherwise empty delta (RenameNode)
// still sets it true.
type roomDelta struct {
	claim    []string
	release  []string
	dropPush []string
	changed  bool
}

func timePtrEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// mergeRoomDeltas combines a pre-mutation expiry prune delta with the
// mutation's own delta. Any key claimed by fnDelta is removed from release so
// same-room re-enrollment of an expired key never deletes its index entry.
func mergeRoomDeltas(pruneDelta, fnDelta roomDelta) roomDelta {
	if !pruneDelta.changed {
		return fnDelta
	}
	merged := roomDelta{
		claim:    slices.Clone(fnDelta.claim),
		dropPush: slices.Clone(fnDelta.dropPush),
		changed:  pruneDelta.changed || fnDelta.changed,
	}
	var release []string
	for _, k := range pruneDelta.release {
		if !slices.Contains(fnDelta.claim, k) {
			release = append(release, k)
		}
	}
	for _, k := range fnDelta.release {
		if !slices.Contains(fnDelta.claim, k) && !slices.Contains(release, k) {
			release = append(release, k)
		}
	}
	merged.release = release
	return merged
}

// pruneExpiredNodes removes all nodes with n.Expired(now) from r.Nodes and
// returns the pruned nodes plus a delta releasing each removed node's key when
// it is not also a Device in r.
func (r *Room) pruneExpiredNodes(now time.Time) ([]Node, roomDelta) {
	hasExpired := false
	for _, n := range r.Nodes {
		if n.Expired(now) {
			hasExpired = true
			break
		}
	}
	if !hasExpired {
		return nil, roomDelta{}
	}
	pruned := make([]Node, 0, len(r.Nodes))
	kept := make([]Node, 0, len(r.Nodes))
	for _, n := range r.Nodes {
		if n.Expired(now) {
			pruned = append(pruned, n.clone())
		} else {
			kept = append(kept, n)
		}
	}
	r.Nodes = kept
	var release []string
	for _, n := range pruned {
		if !r.HasKey(n.Key) {
			release = append(release, n.Key)
		}
	}
	return pruned, roomDelta{release: release, changed: true}
}

func sortDevices(ds []Device) {
	sort.Slice(ds, func(i, j int) bool { return ds[i].Name < ds[j].Name })
}

func sortNodes(ns []Node) {
	sort.Slice(ns, func(i, j int) bool { return ns[i].Name < ns[j].Name })
}

func sortOIDCRules(rules []OIDCRule) {
	sort.Slice(rules, func(i, j int) bool { return rules[i].Name < rules[j].Name })
}

func prepareOIDCRule(rule OIDCRule, now time.Time) (OIDCRule, error) {
	rule.Name = strings.TrimSpace(rule.Name)
	rule.Issuer = strings.TrimSpace(rule.Issuer)
	if rule.Name == "" {
		return OIDCRule{}, errors.New("store: oidc rule name is required")
	}
	if rule.Issuer == "" {
		return OIDCRule{}, errors.New("store: oidc rule issuer is required")
	}
	if len(rule.Claims) == 0 {
		rule.Claims = nil
	} else {
		rule.Claims = maps.Clone(rule.Claims)
	}
	if rule.Added.IsZero() {
		rule.Added = now
	}
	return rule, nil
}

// ensureOIDCRule idempotently ensures rule exists in r.OIDC. If a rule with
// the same Name already has identical Issuer and Claims, or another rule
// already has identical Issuer and Claims, it returns changed=false without
// advancing Room.Rev.
func (r *Room) ensureOIDCRule(rule OIDCRule) (roomDelta, error) {
	for i, existing := range r.OIDC {
		if existing.Name == rule.Name {
			if existing.Issuer == rule.Issuer && maps.Equal(existing.Claims, rule.Claims) {
				return roomDelta{}, nil
			}
			updated := rule
			updated.Claims = maps.Clone(rule.Claims)
			r.OIDC[i] = updated
			return roomDelta{changed: true}, nil
		}
	}
	for _, existing := range r.OIDC {
		if existing.Issuer == rule.Issuer && maps.Equal(existing.Claims, rule.Claims) {
			return roomDelta{}, nil
		}
	}
	added := rule
	added.Claims = maps.Clone(rule.Claims)
	r.OIDC = append(r.OIDC, added)
	sortOIDCRules(r.OIDC)
	return roomDelta{changed: true}, nil
}

func prepareAddOIDCRule(rule OIDCRule, now time.Time) (OIDCRule, error) {
	if err := validateName(rule.Name); err != nil {
		return OIDCRule{}, err
	}
	rule.Issuer = strings.TrimSpace(rule.Issuer)
	if rule.Issuer == "" {
		return OIDCRule{}, errors.New("store: oidc rule issuer is required")
	}
	if len(rule.Claims) == 0 {
		rule.Claims = nil
	} else {
		rule.Claims = maps.Clone(rule.Claims)
	}
	if rule.Added.IsZero() {
		rule.Added = now
	}
	return rule, nil
}

func (r *Room) addOIDCRule(rule OIDCRule) (OIDCRule, roomDelta, error) {
	for _, existing := range r.OIDC {
		if existing.Name == rule.Name {
			return OIDCRule{}, roomDelta{}, ErrNameTaken
		}
	}
	added := rule
	added.Claims = maps.Clone(rule.Claims)
	r.OIDC = append(r.OIDC, added)
	sortOIDCRules(r.OIDC)
	ret := added
	ret.Claims = maps.Clone(added.Claims)
	return ret, roomDelta{changed: true}, nil
}

func (r *Room) removeOIDCRule(name string) (OIDCRule, roomDelta, error) {
	idx := slices.IndexFunc(r.OIDC, func(rule OIDCRule) bool { return rule.Name == name })
	if idx < 0 {
		return OIDCRule{}, roomDelta{}, ErrNoMember
	}
	removed := r.OIDC[idx]
	removed.Claims = maps.Clone(removed.Claims)
	r.OIDC = slices.Delete(r.OIDC, idx, idx+1)
	if len(r.OIDC) == 0 {
		r.OIDC = nil
	}
	return removed, roomDelta{changed: true}, nil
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

// newRoom builds a room whose first device is keyLine's key, named deviceName
// when non-empty, else after the key's comment (or derived from the key). The
// caller has already normalized key, validated deviceName (if non-empty), and
// checked that no room holds the key and that id is free.
func newRoom(id, key, keyComment, deviceName string, now time.Time) Room {
	name := deviceName
	if name == "" {
		name = DeriveName(keyComment, key, false)
	}
	return Room{
		ID:      id,
		Created: now,
		Devices: []Device{{Name: name, Key: key, Added: now}},
	}
}

// addDeviceInput is a validated AddDevice / EnrollDevice request.
type addDeviceInput struct {
	key           string
	keyComment    string
	name          string // explicit name or "" for AddDevice; normalized label base for EnrollDevice
	suffixOnClash bool
}

// prepareAddDevice normalizes keyLine and validates name when given.
func prepareAddDevice(keyLine, name string) (addDeviceInput, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return addDeviceInput{}, err
	}
	if name != "" && !naming.ValidName(name) {
		return addDeviceInput{}, ErrBadName
	}
	return addDeviceInput{key: key, keyComment: KeyComment(keyLine), name: name}, nil
}

// prepareEnrollDevice normalizes keyLine and turns label into a base name
// (defaulting to "device") that will be suffixed on collision.
func prepareEnrollDevice(keyLine, label string) (addDeviceInput, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return addDeviceInput{}, err
	}
	base := naming.NormalizeName(label)
	if base == "" {
		base = "device"
	}
	return addDeviceInput{key: key, name: base, suffixOnClash: true}, nil
}

// addDevice adds in's key as a device of r. keyOwner is the id of the room
// already holding the key ("" if free). A device may share a key with a node
// of the same room.
func (r *Room) addDevice(in addDeviceInput, keyOwner string, now time.Time) (Device, roomDelta, error) {
	if keyOwner != "" && keyOwner != r.ID {
		return Device{}, roomDelta{}, ErrKeyTaken
	}
	nIdx := -1
	if keyOwner == r.ID {
		if _, ok := r.DeviceByKey(in.key); ok {
			return Device{}, roomDelta{}, ErrKeyTaken
		}
		// The key is already a node of this room: a device may also hold
		// a node entry (the dual presence the key index accounts for), so
		// the add proceeds and claims nothing.
		nIdx = slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Key == in.key })
	}

	name := in.name
	if nIdx >= 0 && (name == "" || in.suffixOnClash) {
		name = r.Nodes[nIdx].Name
	} else if name == "" {
		name = uniqueName(*r, DeriveName(in.keyComment, in.key, false), in.key)
	} else if r.nameTakenByOther(name, in.key) {
		if in.suffixOnClash {
			name = uniqueName(*r, name, in.key)
		} else {
			return Device{}, roomDelta{}, ErrNameTaken
		}
	}

	d := Device{Name: name, Key: in.key, Added: now}
	r.Devices = append(r.Devices, d)
	sortDevices(r.Devices)
	if nIdx >= 0 && r.Nodes[nIdx].Name != name {
		r.Nodes[nIdx].Name = name
		sortNodes(r.Nodes)
	}

	var claim []string
	if keyOwner == "" {
		claim = []string{in.key}
	}
	return d, roomDelta{claim: claim, changed: true}, nil
}

// enrollDevice enrolls in's key as a device of r: idempotent no-op if already
// a device of r, ErrKeyTaken if in another room.
func (r *Room) enrollDevice(in addDeviceInput, keyOwner string, now time.Time) (Device, roomDelta, error) {
	if keyOwner != "" && keyOwner != r.ID {
		return Device{}, roomDelta{}, ErrKeyTaken
	}
	if keyOwner == r.ID {
		if d, ok := r.DeviceByKey(in.key); ok {
			return d, roomDelta{}, nil
		}
	}
	return r.addDevice(in, keyOwner, now)
}

// renameDevice renames the device called name to newName, and also renames the
// same key's node entry if present. A true no-op (name == newName and any
// paired node already matches) returns changed=false so Room.Rev does not
// advance.
func (r *Room) renameDevice(name, newName string) (Device, roomDelta, error) {
	idx := slices.IndexFunc(r.Devices, func(d Device) bool { return d.Name == name })
	if idx < 0 {
		return Device{}, roomDelta{}, ErrNoMember
	}
	d := r.Devices[idx]
	nIdx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Key == d.Key })
	if name == newName && (nIdx < 0 || r.Nodes[nIdx].Name == newName) {
		return d, roomDelta{}, nil
	}
	if r.nameTakenByOther(newName, d.Key) {
		return Device{}, roomDelta{}, ErrNameTaken
	}
	d.Name = newName
	r.Devices[idx] = d
	sortDevices(r.Devices)

	if nIdx >= 0 {
		r.Nodes[nIdx].Name = newName
		sortNodes(r.Nodes)
	}
	return d, roomDelta{changed: true}, nil
}

// removeDevice revokes the device called name. The last device key cannot
// be removed (close the room instead).
func (r *Room) removeDevice(name string) (Device, roomDelta, error) {
	idx := slices.IndexFunc(r.Devices, func(d Device) bool { return d.Name == name })
	if idx < 0 {
		return Device{}, roomDelta{}, ErrNoMember
	}
	if len(r.Devices) == 1 {
		return Device{}, roomDelta{}, ErrLastDevice
	}
	d := r.Devices[idx]
	r.Devices = slices.Delete(r.Devices, idx, idx+1)
	var release []string
	if !r.HasKey(d.Key) {
		release = []string{d.Key}
	}
	return d, roomDelta{release: release, dropPush: devicePushFP(d), changed: true}, nil
}

// addNodeInput is a validated AddNode / AddNodeWithOptions / EnrollNode request.
type addNodeInput struct {
	key                   string
	keyComment            string
	name                  string // "" derives the name (or reuses existing device name)
	hostKey               string // optional SSH host key stored at enrollment time when Node.HostKey == ""
	restricted            bool
	upstream              string
	suffixOnClash         bool
	rotateMatchingHostKey bool
	expiresAt             *time.Time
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

// prepareAddNodeWithOptions normalizes keyLine, validates opts.Name (when
// non-empty), and sets opts.Restricted.
func prepareAddNodeWithOptions(keyLine string, opts AddNodeOptions) (addNodeInput, error) {
	in, err := prepareAddNode(keyLine, opts.Name)
	if err != nil {
		return addNodeInput{}, err
	}
	in.restricted = opts.Restricted
	return in, nil
}

// prepareEnrollNode normalizes keyLine and validates opts.Name (when non-empty) for EnrollNode.
func prepareEnrollNode(keyLine string, opts EnrollNodeOptions) (addNodeInput, error) {
	in, err := prepareAddNode(keyLine, opts.Name)
	if err != nil {
		return addNodeInput{}, err
	}
	in.hostKey = strings.TrimSpace(opts.HostKey)
	if in.hostKey != "" {
		if norm, err := NormalizeKey(in.hostKey); err == nil {
			in.hostKey = norm
		}
	}
	in.restricted = opts.Restricted
	in.upstream = opts.Upstream
	in.suffixOnClash = opts.SuffixOnClash
	in.rotateMatchingHostKey = opts.RotateMatchingHostKey
	if opts.ExpiresAt != nil {
		t := opts.ExpiresAt.UTC()
		in.expiresAt = &t
	}
	return in, nil
}

func hostKeyMatches(stored, normKey string) bool {
	if stored == "" || normKey == "" {
		return false
	}
	if stored == normKey {
		return true
	}
	norm, err := NormalizeKey(stored)
	return err == nil && norm == normKey
}

// addNode adds in's key as a node of r.
func (r *Room) addNode(in addNodeInput, keyOwner string, now time.Time) (Node, roomDelta, error) {
	if keyOwner != "" && keyOwner != r.ID {
		return Node{}, roomDelta{}, ErrKeyTaken
	}
	dIdx := -1
	if keyOwner == r.ID {
		if _, ok := r.NodeByKey(in.key); ok {
			return Node{}, roomDelta{}, ErrKeyTaken
		}
		dIdx = slices.IndexFunc(r.Devices, func(d Device) bool { return d.Key == in.key })
	}
	name := in.name
	if dIdx >= 0 && (name == "" || in.suffixOnClash) {
		name = r.Devices[dIdx].Name
	} else if name == "" {
		name = uniqueName(*r, DeriveName(in.keyComment, in.key, true), in.key)
	} else if r.nameTakenByOther(name, in.key) {
		if in.suffixOnClash {
			name = uniqueName(*r, name, in.key)
		} else {
			return Node{}, roomDelta{}, ErrNameTaken
		}
	}

	upstream := in.upstream
	if upstream != "" && !strings.Contains(upstream, "/") {
		upstreamName := in.name
		if upstreamName == "" {
			upstreamName = name
		}
		upstream = upstream + "/" + upstreamName
	}

	n := Node{Name: name, Key: in.key, HostKey: in.hostKey, Restricted: in.restricted, Upstream: upstream, Added: now, ExpiresAt: cloneTimePtr(in.expiresAt)}
	r.Nodes = append(r.Nodes, n)
	sortNodes(r.Nodes)
	if dIdx >= 0 && r.Devices[dIdx].Name != name {
		r.Devices[dIdx].Name = name
		sortDevices(r.Devices)
	}

	var claim []string
	if keyOwner == "" {
		claim = []string{in.key}
	}
	return n.clone(), roomDelta{claim: claim, changed: true}, nil
}

// enrollNode enrolls in's key as a node of r: idempotent no-op if already a
// node of r (backfilling HostKey only when currently empty and in.hostKey is
// non-empty), ErrKeyTaken if in another room. When in.rotateMatchingHostKey is
// set and in.hostKey == in.key, a unique existing node in r whose HostKey
// matches in.key is rotated in-place (preserving its metadata and Restricted
// policy, and honoring an explicit in.name rename when requested); multiple
// matching nodes return ErrAmbiguousHostKey.
func (r *Room) enrollNode(in addNodeInput, keyOwner string, now time.Time) (EnrollNodeResult, roomDelta, error) {
	if keyOwner != "" && keyOwner != r.ID {
		return EnrollNodeResult{}, roomDelta{}, ErrKeyTaken
	}
	if keyOwner == r.ID {
		if idx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Key == in.key }); idx >= 0 {
			n := r.Nodes[idx]
			changed := false
			if n.HostKey == "" && in.hostKey != "" {
				n.HostKey = in.hostKey
				changed = true
			}
			if !timePtrEqual(n.ExpiresAt, in.expiresAt) {
				n.ExpiresAt = cloneTimePtr(in.expiresAt)
				changed = true
			}
			if changed {
				r.Nodes[idx] = n
				return EnrollNodeResult{Node: n.clone()}, roomDelta{changed: true}, nil
			}
			return EnrollNodeResult{Node: n.clone()}, roomDelta{}, nil
		}
	}
	if in.rotateMatchingHostKey && in.hostKey != "" && in.hostKey == in.key {
		matchIdx := -1
		for i, n := range r.Nodes {
			if hostKeyMatches(n.HostKey, in.key) {
				if matchIdx >= 0 {
					return EnrollNodeResult{}, roomDelta{}, ErrAmbiguousHostKey
				}
				matchIdx = i
			}
		}
		if matchIdx >= 0 {
			return r.rotateMatchedHostKeyNode(matchIdx, in, keyOwner)
		}
	}
	n, delta, err := r.addNode(in, keyOwner, now)
	if err != nil {
		return EnrollNodeResult{}, roomDelta{}, err
	}
	return EnrollNodeResult{Node: n}, delta, nil
}

// rotateMatchedHostKeyNode atomically rotates r.Nodes[idx] to in.key via
// rotateNodeKey semantics, preserving Name (unless in.name requests a rename),
// HostKey, Restricted, Upstream, Added, and Room.Devices membership.
func (r *Room) rotateMatchedHostKeyNode(idx int, in addNodeInput, newKeyOwner string) (EnrollNodeResult, roomDelta, error) {
	oldNode := r.Nodes[idx]
	renamed := in.name != "" && in.name != oldNode.Name
	if renamed && r.nameTakenByOther(in.name, in.key) {
		return EnrollNodeResult{}, roomDelta{}, ErrNameTaken
	}
	n, delta, err := r.rotateNodeKey(rotateNodeKeyInput{
		oldKey:          oldNode.Key,
		newKey:          in.key,
		newKeyIsEd25519: true,
	}, newKeyOwner)
	if err != nil {
		return EnrollNodeResult{}, roomDelta{}, err
	}
	if n.HostKey != in.key {
		n.HostKey = in.key
		r.Nodes[idx] = n
	}
	if !timePtrEqual(n.ExpiresAt, in.expiresAt) {
		n.ExpiresAt = cloneTimePtr(in.expiresAt)
		r.Nodes[idx] = n
	}
	if renamed {
		n.Name = in.name
		r.Nodes[idx] = n
		sortNodes(r.Nodes)
		if dIdx := slices.IndexFunc(r.Devices, func(d Device) bool { return d.Key == n.Key }); dIdx >= 0 {
			r.Devices[dIdx].Name = in.name
			sortDevices(r.Devices)
		}
	}
	return EnrollNodeResult{Node: n.clone(), RotatedFrom: oldNode.Key}, delta, nil
}

// enrollNodeAtRev enforces expectedRev (when > 0) before enrolling in's key.
func (r *Room) enrollNodeAtRev(in addNodeInput, expectedRev uint64, keyOwner string, now time.Time) (EnrollNodeResult, roomDelta, error) {
	if expectedRev > 0 && r.Rev != expectedRev {
		return EnrollNodeResult{}, roomDelta{}, ErrRevMismatch
	}
	return r.enrollNode(in, keyOwner, now)
}

// updateNode renames the node called name to newName, and also renames the
// same key's device entry if present. A true no-op (name == newName and any
// paired device already matches) returns changed=false so Room.Rev does not
// advance.
func (r *Room) updateNode(name, newName string) (Node, roomDelta, error) {
	idx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Name == name })
	if idx < 0 {
		return Node{}, roomDelta{}, ErrNoMember
	}
	n := r.Nodes[idx]
	dIdx := slices.IndexFunc(r.Devices, func(d Device) bool { return d.Key == n.Key })
	if name == newName && (dIdx < 0 || r.Devices[dIdx].Name == newName) {
		return n.clone(), roomDelta{}, nil
	}
	if r.nameTakenByOther(newName, n.Key) {
		return Node{}, roomDelta{}, ErrNameTaken
	}
	n.Name = newName
	r.Nodes[idx] = n
	sortNodes(r.Nodes)

	if dIdx >= 0 {
		r.Devices[dIdx].Name = newName
		sortDevices(r.Devices)
	}
	return n.clone(), roomDelta{changed: true}, nil
}

// editNode atomically applies any combination of rename and restricted toggle
// to the node called name. A true no-op returns delta.changed == false so
// Room.Rev is not bumped.
func (r *Room) editNode(name string, opts EditNodeOptions) (EditNodeResult, roomDelta, error) {
	idx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Name == name })
	if idx < 0 {
		return EditNodeResult{}, roomDelta{}, ErrNoMember
	}
	n := r.Nodes[idx]
	var res EditNodeResult

	if opts.NewName != nil && *opts.NewName != n.Name {
		if err := validateName(*opts.NewName); err != nil {
			return EditNodeResult{}, roomDelta{}, err
		}
		if r.nameTakenByOther(*opts.NewName, n.Key) {
			return EditNodeResult{}, roomDelta{}, ErrNameTaken
		}
		n.Name = *opts.NewName
		res.Renamed = true
	}

	if opts.Restricted != nil && *opts.Restricted != n.Restricted {
		n.Restricted = *opts.Restricted
		res.RestrictedChanged = true
	}

	res.Node = n.clone()
	if !res.Changed() {
		return res, roomDelta{}, nil
	}

	r.Nodes[idx] = n
	if res.Renamed {
		sortNodes(r.Nodes)
		if dIdx := slices.IndexFunc(r.Devices, func(d Device) bool { return d.Key == n.Key }); dIdx >= 0 {
			r.Devices[dIdx].Name = n.Name
			sortDevices(r.Devices)
		}
	}
	return res, roomDelta{changed: true}, nil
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
		return n.clone(), roomDelta{}, nil
	}
	n.Restricted = restricted
	r.Nodes[idx] = n
	return n.clone(), roomDelta{changed: true}, nil
}

// setNodeHostKey persists the SSH host key for the node with auth key key.
// Re-setting the same value is a no-op that does not advance Room.Rev or
// trigger a write.
func (r *Room) setNodeHostKey(key, hostKey string) (Node, roomDelta, error) {
	idx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Key == key })
	if idx < 0 {
		return Node{}, roomDelta{}, ErrNoMember
	}
	hostKey = strings.TrimSpace(hostKey)
	n := r.Nodes[idx]
	if n.HostKey == hostKey {
		return n.clone(), roomDelta{}, nil
	}
	n.HostKey = hostKey
	r.Nodes[idx] = n
	return n.clone(), roomDelta{changed: true}, nil
}

// rotateNodeKeyInput is a validated RotateNodeKey request.
type rotateNodeKeyInput struct {
	oldKey          string
	newKey          string
	newKeyIsEd25519 bool
}

// prepareRotateNodeKey normalizes oldKey and newKey (accepting any valid
// OpenSSH public key algorithm) and records whether newKey is ssh-ed25519.
func prepareRotateNodeKey(oldKey, newKey string) (rotateNodeKeyInput, error) {
	normOld, err := NormalizeKey(oldKey)
	if err != nil {
		return rotateNodeKeyInput{}, err
	}
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(strings.TrimSpace(newKey)))
	if err != nil {
		return rotateNodeKeyInput{}, fmt.Errorf("invalid public key: %w", err)
	}
	return rotateNodeKeyInput{
		oldKey:          normOld,
		newKey:          KeyString(pk),
		newKeyIsEd25519: pk.Type() == gossh.KeyAlgoED25519,
	}, nil
}

// rotateNodeKey replaces the node identified by in.oldKey with in.newKey,
// preserving Name, HostKey, Restricted, Upstream, and Added and leaving
// Room.Devices untouched. HostKey is backfilled to in.newKey only when empty
// and in.newKey is ssh-ed25519.
func (r *Room) rotateNodeKey(in rotateNodeKeyInput, newKeyOwner string) (Node, roomDelta, error) {
	idx := slices.IndexFunc(r.Nodes, func(n Node) bool { return n.Key == in.oldKey })
	if idx < 0 {
		return Node{}, roomDelta{}, ErrNoMember
	}
	n := r.Nodes[idx]
	if in.oldKey == in.newKey {
		return n.clone(), roomDelta{}, nil
	}
	if newKeyOwner != "" && newKeyOwner != r.ID {
		return Node{}, roomDelta{}, ErrKeyTaken
	}
	if _, dup := r.NodeByKey(in.newKey); dup {
		return Node{}, roomDelta{}, ErrKeyTaken
	}
	n.Key = in.newKey
	if n.HostKey == "" && in.newKeyIsEd25519 {
		n.HostKey = in.newKey
	}
	r.Nodes[idx] = n

	var claim []string
	if newKeyOwner == "" {
		claim = []string{in.newKey}
	}
	var release []string
	if !r.HasKey(in.oldKey) {
		release = []string{in.oldKey}
	}
	return n.clone(), roomDelta{claim: claim, release: release, changed: true}, nil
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
		delta.dropPush = append(delta.dropPush, devicePushFP(d)...)
	}
	for _, n := range r.Nodes {
		if _, dup := seen[n.Key]; !dup {
			seen[n.Key] = struct{}{}
			delta.release = append(delta.release, n.Key)
		}
	}
	return closed, tombstone, delta
}
