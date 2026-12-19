// Package store persists rooms and their authorized public keys.
//
// Invariants: one public key belongs to at most one room. Within a room a key
// is an ssh device (kind "ssh", a key added from the TUI), which manages the
// room and reaches every node; a paired app (kind "app", the pairing link's
// client), which is access-only and reaches every node; or a node (a machine
// running `connect`), which reaches every other node in the room. An ssh
// device may also be a node. Entry names are unique within a room (across
// devices and nodes, except when the same key is both) and are the nodes'
// addresses (`ssh -J tunn.sh <name>`).
package store

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

// Errors returned by Store.
var (
	ErrNoRoom      = errors.New("room not found")
	ErrNoMember    = errors.New("member not found")
	ErrKeyTaken    = errors.New("key already belongs to a room")
	ErrNameTaken   = errors.New("name already used in this room")
	ErrBadName     = errors.New("name must be 1-32 chars of a-z 0-9 -, not starting or ending with -")
	ErrNoAccess    = errors.New("a key must be a node, a device (ssh or app), or both")
	ErrLastDevice  = errors.New("cannot remove the room's last device key")
	ErrRoomCreated = errors.New("key already has a room")
	ErrRevMismatch = errors.New("store: room revision mismatch")
	// ErrUnavailable is what Lookup and Room wrap when the store could not
	// be read (Redis down): not an answer about the key or the room. Its
	// text is what a caller is told; the wrapped detail is for the log.
	ErrUnavailable = errors.New("the room directory is unavailable; try again shortly")
)

// Device kinds: Kind names the device a key is. KindSSH is a key added from
// the TUI; KindApp is a paired app (the pairing link's client: the mobile
// app).
const (
	KindSSH = "ssh"
	KindApp = "app"
)

// MaxNote is the longest node note, in runes.
const MaxNote = 240

// Device is one authorized device key in a room: KindSSH is a key added from
// the TUI (it manages the room and reaches every node); KindApp is a paired
// app (the pairing link's client), which is access-only and reaches every
// node through the front door.
type Device struct {
	Name  string    `json:"name"`
	Key   string    `json:"key"`  // authorized_keys format, no comment
	Kind  string    `json:"kind"` // KindSSH or KindApp
	Added time.Time `json:"added"`
}

// Node is one machine running `connect` that reaches the room's other nodes
// (unless Restricted is set, in which case it only accepts inbound connections).
type Node struct {
	Name       string    `json:"name"` // the node's address: ssh -J tunn.sh <name>
	Key        string    `json:"key"`
	Note       string    `json:"note,omitempty"`
	Restricted bool      `json:"restricted,omitempty"`
	Upstream   string    `json:"upstream,omitempty"`
	Added      time.Time `json:"added"`
}

// Label describes the entry for display: "ssh", "app" (device) or "node".
func (d Device) Label() string { return d.Kind }

// Label describes the entry for display: "node".
func (n Node) Label() string { return "node" }

// Fingerprint returns the SHA256 fingerprint of the entry's key ("" when it
// does not parse).
func (d Device) Fingerprint() string { return keyFingerprint(d.Key) }

// Fingerprint returns the SHA256 fingerprint of the entry's key ("" when it
// does not parse).
func (n Node) Fingerprint() string { return keyFingerprint(n.Key) }

func keyFingerprint(key string) string {
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(key))
	if err != nil {
		return ""
	}
	return gossh.FingerprintSHA256(pk)
}

// NormalizeNote makes a note a single line: control characters and runs of
// whitespace collapse to spaces, so it cannot break the `info` table or the
// TUI, and it is capped at MaxNote runes.
func NormalizeNote(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > MaxNote {
		s = strings.TrimSpace(string(r[:MaxNote]))
	}
	return s
}

// Room is a membership and access boundary. Devices and Nodes are kept sorted
// by Name at all times.
type Room struct {
	ID       string     `json:"id"`
	Created  time.Time  `json:"created"`
	ClosedAt *time.Time `json:"closed_at,omitempty"`
	Devices  []Device   `json:"devices"`
	Nodes    []Node     `json:"nodes"`
	// Rev is the room's revision: every committed change advances it by one,
	// so a new room is at 1. A room stored without one reads as 0.
	Rev uint64 `json:"rev"`
}

// Device returns the device called name.
func (r Room) Device(name string) (Device, bool) {
	for _, d := range r.Devices {
		if d.Name == name {
			return d, true
		}
	}
	return Device{}, false
}

// Node returns the node called name.
func (r Room) Node(name string) (Node, bool) {
	for _, n := range r.Nodes {
		if n.Name == name {
			return n, true
		}
	}
	return Node{}, false
}

// DeviceByKey returns the device with key.
func (r Room) DeviceByKey(key string) (Device, bool) {
	for _, d := range r.Devices {
		if d.Key == key {
			return d, true
		}
	}
	return Device{}, false
}

// NodeByKey returns the node with key.
func (r Room) NodeByKey(key string) (Node, bool) {
	for _, n := range r.Nodes {
		if n.Key == key {
			return n, true
		}
	}
	return Node{}, false
}

// HasKey reports whether the key is in either list of the room.
func (r Room) HasKey(key string) bool {
	_, isDev := r.DeviceByKey(key)
	if isDev {
		return true
	}
	_, isNode := r.NodeByKey(key)
	return isNode
}

// DeviceKeys returns the keys of the room's devices (ssh and app).
func (r Room) DeviceKeys() []string {
	var out []string
	for _, d := range r.Devices {
		out = append(out, d.Key)
	}
	return out
}

func (r Room) clone() Room {
	c := r
	c.Devices = slices.Clone(r.Devices)
	c.Nodes = slices.Clone(r.Nodes)
	if r.ClosedAt != nil {
		t := *r.ClosedAt
		c.ClosedAt = &t
	}
	return c
}

// LookupResult is a key's membership in one room: the room itself plus the
// key's device entry and node entry. Device is nil when the key is not a
// device of the room, Node is nil when it is not a node; with ok true from
// Lookup at least one is non-nil.
type LookupResult struct {
	Room   Room
	Device *Device
	Node   *Node
}

// Name returns the key's name in the room (Device.Name, else Node.Name).
func (l LookupResult) Name() string {
	if l.Device != nil {
		return l.Device.Name
	}
	if l.Node != nil {
		return l.Node.Name
	}
	return ""
}

// Fingerprint returns the key's SHA256 fingerprint (Device fp, else Node fp).
func (l LookupResult) Fingerprint() string {
	if l.Device != nil {
		return l.Device.Fingerprint()
	}
	if l.Node != nil {
		return l.Node.Fingerprint()
	}
	return ""
}

// IsDevice reports whether the key is a device of the room.
func (l LookupResult) IsDevice() bool { return l.Device != nil }

// IsNode reports whether the key is a node of the room.
func (l LookupResult) IsNode() bool { return l.Node != nil }

// IsApp reports whether the key is a paired app device of the room.
func (l LookupResult) IsApp() bool { return l.Device != nil && l.Device.Kind == KindApp }

func lookupInRoom(r Room, key string) (LookupResult, bool) {
	res := LookupResult{Room: r}
	if d, ok := r.DeviceByKey(key); ok {
		res.Device = &d
	}
	if n, ok := r.NodeByKey(key); ok {
		res.Node = &n
	}
	if res.Device == nil && res.Node == nil {
		return LookupResult{}, false
	}
	return res, true
}

// Store is the room registry.
//
// Lookup and Room tell "not found" (ok false, err nil) from "could not
// read" (err wrapping ErrUnavailable): an outage is never reported as an
// answer about a key or a room, and never grants either.
type Store interface {
	Lookup(key string) (LookupResult, bool, error)
	Room(id string) (Room, bool, error)
	CreateRoom(keyLine string) (Room, error)

	// Device ops: keys that reach the room (ssh device or paired app).
	AddDevice(roomID, keyLine, name, kind string) (Device, error)
	RenameDevice(roomID, name, newName string) (Device, error)
	RemoveDevice(roomID, name string) (Device, error)

	// Node ops: keys that run `connect`.
	AddNode(roomID, keyLine, name string) (Node, error)
	UpdateNode(roomID, name, newName string) (Node, error)
	SetNodeNote(roomID, name, note string) (Node, error)
	SetNodeRestricted(roomID, name string, restricted bool) (Node, error)
	RemoveNode(roomID, name string) (Node, error)
	EnrollNode(roomID, key string) (Node, error)
	EnrollNodeNamed(roomID, key, name string) (Node, error)
	EnrollNodeAtRev(roomID string, expectedRev uint64, keyLine string) (Node, error)
	EnrollNodeAtRevRestricted(roomID string, expectedRev uint64, keyLine string, restricted bool) (Node, error)
	EnrollNodeAtRevNamed(roomID string, expectedRev uint64, keyLine, name string) (Node, error)
	EnrollNodeAtRevNamedRestricted(roomID string, expectedRev uint64, keyLine, name string, restricted bool, upstream string) (Node, error)

	CloseRoom(roomID string) (Room, error)
	// Warnings found while loading (skipped entries, device-less rooms).
	Warnings() []string
}

// PushEndpoint is a paired app's registered push notification endpoint.
type PushEndpoint struct {
	FP               string    `json:"fp"`
	RoomID           string    `json:"room_id"`
	Platform         string    `json:"platform"`
	Env              string    `json:"env"`
	Token            string    `json:"token"`
	LiveEnabled      bool      `json:"live_enabled,omitempty"`
	PushToStartArmed bool      `json:"push_to_start_armed,omitempty"`
	LiveStartToken   string    `json:"live_start_token,omitempty"`
	LiveUpdateToken  string    `json:"live_update_token,omitempty"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// PushUpdateAction tells PushRegistry.UpdatePushEndpoint what to persist after
// running its transform callback.
type PushUpdateAction uint8

const (
	// PushUpdateAbort leaves the stored push endpoint untouched.
	PushUpdateAbort PushUpdateAction = iota
	// PushUpdatePut writes the returned PushEndpoint to the registry.
	PushUpdatePut
	// PushUpdateDelete removes the push endpoint and any live-start claim.
	PushUpdateDelete
)

// PushRegistry is the durable push-endpoint registry. Only the Redis store
// implements it (the in-memory Local store has no push registry).
type PushRegistry interface {
	PutPushEndpoint(PushEndpoint) error
	GetPushEndpoint(fp string) (PushEndpoint, bool, error)
	DeletePushEndpoint(fp string) error
	// UpdatePushEndpoint atomically reads, transforms, and persists the push
	// endpoint for fp. fn receives the current endpoint (zero value when found
	// is false) and returns the updated endpoint, the action to perform, and an
	// optional error. Returning PushUpdateAbort or a non-nil error commits
	// nothing. fn may be invoked more than once under concurrent writes.
	UpdatePushEndpoint(fp string, fn func(cur PushEndpoint, found bool) (PushEndpoint, PushUpdateAction, error)) error
}

// LiveStartClaimer provides cross-edge deduplication for iOS ActivityKit
// push-to-start dispatches while waiting for the device to upload its
// LiveUpdateToken.
type LiveStartClaimer interface {
	ClaimLiveStart(fp, startToken string, ttl time.Duration) (bool, error)
	ReleaseLiveStart(fp string) error
}

// Local is the Store's default implementation: one JSON file per room (the
// `--rooms DIR` path, <dir>/room-<id>.json). An empty dir keeps state in
// memory only.
type Local struct {
	dir string

	mu     sync.Mutex
	rooms  map[string]*Room
	closed map[string]struct{} // tombstoned room IDs; never reused
	byKey  map[string]string   // normalized key → room id

	// roomIDGen overrides randomRoomID in tests.
	roomIDGen func() string

	warnings []string
}

var roomIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// RoomFile is the file name of a room inside the data dir.
func RoomFile(id string) string { return "room-" + id + ".json" }

// Open loads every room-<id>.json in dir, creating dir if needed.
func Open(dir string) (Store, error) {
	s := &Local{
		dir:    dir,
		rooms:  map[string]*Room{},
		closed: map[string]struct{}{},
		byKey:  map[string]string{},
	}
	if dir == "" {
		return s, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "room-*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var r Room
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if !roomIDRE.MatchString(r.ID) || filepath.Base(path) != RoomFile(r.ID) {
			return nil, fmt.Errorf("%s: room id %q does not match the file name", path, r.ID)
		}
		if r.ClosedAt != nil {
			s.closed[r.ID] = struct{}{}
			continue
		}
		devices := r.Devices[:0]
		for _, d := range r.Devices {
			if d.Kind != KindSSH && d.Kind != KindApp {
				s.warnings = append(s.warnings, fmt.Sprintf(
					"%s: skipping device %q: unknown kind %q",
					filepath.Base(path), d.Name, d.Kind))
				continue
			}
			k, err := NormalizeKey(d.Key)
			if err != nil {
				return nil, fmt.Errorf("room %s device %s: %w", r.ID, d.Name, err)
			}
			if other, dup := s.byKey[k]; dup && other != r.ID {
				return nil, fmt.Errorf("room %s device %s: key also in room %s", r.ID, d.Name, other)
			}
			d.Key = k
			s.byKey[k] = r.ID
			devices = append(devices, d)
		}
		sortDevices(devices)
		r.Devices = devices

		nodes := r.Nodes[:0]
		for _, n := range r.Nodes {
			k, err := NormalizeKey(n.Key)
			if err != nil {
				return nil, fmt.Errorf("room %s node %s: %w", r.ID, n.Name, err)
			}
			if other, dup := s.byKey[k]; dup && other != r.ID {
				return nil, fmt.Errorf("room %s node %s: key also in room %s", r.ID, n.Name, other)
			}
			n.Key, n.Note = k, NormalizeNote(n.Note)
			s.byKey[k] = r.ID
			nodes = append(nodes, n)
		}
		sortNodes(nodes)
		r.Nodes = nodes

		hasSSH := false
		for _, d := range r.Devices {
			if d.Kind == KindSSH {
				hasSSH = true
				break
			}
		}
		if !hasSSH {
			s.warnings = append(s.warnings, fmt.Sprintf(
				"%s: room has no device; nobody can manage it (delete the file to free its keys)", filepath.Base(path)))
		}
		s.rooms[r.ID] = &r
	}
	return s, nil
}

// Warnings returns the problems found while loading.
func (s *Local) Warnings() []string { return s.warnings }

// NormalizeKey parses an authorized_keys line (comment optional) and returns
// "type base64" with no comment.
func NormalizeKey(line string) (string, error) {
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(strings.TrimSpace(line)))
	if err != nil {
		return "", fmt.Errorf("invalid public key: %w", err)
	}
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pk))), nil
}

// KeyString formats pk as a normalized key.
func KeyString(pk gossh.PublicKey) string {
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pk)))
}

// Lookup finds the room and membership for key.
func (s *Local) Lookup(key string) (LookupResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byKey[key]
	if !ok {
		return LookupResult{}, false, nil
	}
	r := s.rooms[id]
	res, ok := lookupInRoom(r.clone(), key)
	return res, ok, nil
}

// Room returns a snapshot of room id.
func (s *Local) Room(id string) (Room, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[id]
	if !ok {
		return Room{}, false, nil
	}
	return r.clone(), true, nil
}

// mutateLocal applies fn to the room roomID and persists the result: it loads
// the room, resolves lookupKey's owner in the key index, runs fn, applies the
// delta to the index, and writes the room. A failed write restores the room
// and the index. lookupKey is "" for operations that do not touch the key
// index. It takes s.mu.
func mutateLocal[T any](s *Local, roomID, lookupKey string, fn func(r *Room, keyOwner string) (T, roomDelta, error)) (T, error) {
	var zero T
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return zero, ErrNoRoom
	}
	keyOwner := ""
	if lookupKey != "" {
		keyOwner = s.byKey[lookupKey]
	}
	before := r.clone()
	out, delta, err := fn(r, keyOwner)
	if err != nil {
		return zero, err
	}
	if !delta.changed {
		return out, nil
	}
	for _, k := range delta.claim {
		s.byKey[k] = r.ID
	}
	for _, k := range delta.release {
		delete(s.byKey, k)
	}
	if err := s.saveLocked(r); err != nil {
		*r = before
		for _, k := range delta.claim {
			delete(s.byKey, k)
		}
		for _, k := range delta.release {
			s.byKey[k] = r.ID
		}
		return zero, err
	}
	return out, nil
}

func (s *Local) nextRoomID() string {
	if s.roomIDGen != nil {
		return s.roomIDGen()
	}
	return randomRoomID()
}

// CreateRoom creates a new room with keyLine as its first device, named
// after the key comment if there is one.
func (s *Local) CreateRoom(keyLine string) (Room, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return Room{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byKey[key]; ok {
		return Room{}, ErrRoomCreated
	}
	var id string
	for range maxRoomIDAttempts {
		cand := s.nextRoomID()
		if _, taken := s.rooms[cand]; taken {
			continue
		}
		if _, closed := s.closed[cand]; closed {
			continue
		}
		id = cand
		break
	}
	if id == "" {
		return Room{}, fmt.Errorf("store: could not allocate unique room id after %d attempts", maxRoomIDAttempts)
	}
	r := newRoom(id, key, KeyComment(keyLine), time.Now().UTC())
	s.rooms[id] = &r
	s.byKey[key] = id
	if err := s.saveLocked(&r); err != nil {
		delete(s.rooms, id)
		delete(s.byKey, key)
		return Room{}, err
	}
	return r.clone(), nil
}

// AddDevice authorizes a device key (KindSSH or KindApp) in room.
func (s *Local) AddDevice(roomID, keyLine, name, kind string) (Device, error) {
	in, err := prepareAddDevice(keyLine, name, kind)
	if err != nil {
		return Device{}, err
	}
	return mutateLocal(s, roomID, in.key, func(r *Room, keyOwner string) (Device, roomDelta, error) {
		return r.addDevice(in, keyOwner, time.Now().UTC())
	})
}

// RenameDevice renames the device called name (and the same key's node entry,
// if present) to newName.
func (s *Local) RenameDevice(roomID, name, newName string) (Device, error) {
	if err := validateName(newName); err != nil {
		return Device{}, err
	}
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (Device, roomDelta, error) {
		return r.renameDevice(name, newName)
	})
}

// RemoveDevice revokes the device called name. The last ssh device cannot be
// removed (close the room instead).
func (s *Local) RemoveDevice(roomID, name string) (Device, error) {
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (Device, roomDelta, error) {
		return r.removeDevice(name)
	})
}

// AddNode authorizes a node key in room.
func (s *Local) AddNode(roomID, keyLine, name string) (Node, error) {
	in, err := prepareAddNode(keyLine, name)
	if err != nil {
		return Node{}, err
	}
	return mutateLocal(s, roomID, in.key, func(r *Room, keyOwner string) (Node, roomDelta, error) {
		return r.addNode(in, keyOwner, time.Now().UTC())
	})
}

// UpdateNode renames the node called name (and the same key's device entry,
// if present) to newName.
func (s *Local) UpdateNode(roomID, name, newName string) (Node, error) {
	if err := validateName(newName); err != nil {
		return Node{}, err
	}
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.updateNode(name, newName)
	})
}

// SetNodeNote sets the free-text note of the node called name ("" clears it).
func (s *Local) SetNodeNote(roomID, name, note string) (Node, error) {
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.setNodeNote(name, note)
	})
}

// SetNodeRestricted sets whether the node called name is restricted from
// reaching other nodes in the room.
func (s *Local) SetNodeRestricted(roomID, name string, restricted bool) (Node, error) {
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.setNodeRestricted(name, restricted)
	})
}

// RemoveNode revokes the node called name.
func (s *Local) RemoveNode(roomID, name string) (Node, error) {
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.removeNode(name)
	})
}

// EnrollNode enrolls key as a node of roomID (the invite approve step).
func (s *Local) EnrollNode(roomID, keyLine string) (Node, error) {
	return s.EnrollNodeAtRevNamed(roomID, 0, keyLine, "")
}

// EnrollNodeNamed enrolls key as a node of roomID with an explicit name (or
// derived name when name is empty).
func (s *Local) EnrollNodeNamed(roomID, keyLine, name string) (Node, error) {
	return s.EnrollNodeAtRevNamed(roomID, 0, keyLine, name)
}

// EnrollNodeAtRev enrolls key as a node of roomID when the room is at
// expectedRev (or any revision when expectedRev == 0), failing with
// ErrRevMismatch otherwise.
func (s *Local) EnrollNodeAtRev(roomID string, expectedRev uint64, keyLine string) (Node, error) {
	return s.enrollNodeAtRev(roomID, expectedRev, keyLine, "", false, "", false)
}

// EnrollNodeAtRevRestricted is like EnrollNodeAtRev, setting Restricted on a
// newly enrolled node. If keyLine is already a node of roomID, its existing
// Restricted value is left unchanged.
func (s *Local) EnrollNodeAtRevRestricted(roomID string, expectedRev uint64, keyLine string, restricted bool) (Node, error) {
	return s.enrollNodeAtRev(roomID, expectedRev, keyLine, "", restricted, "", false)
}

// EnrollNodeAtRevNamed enrolls key as a node of roomID with an explicit name
// (or derived name when name is empty) when the room is at expectedRev (or any
// revision when expectedRev == 0), failing with ErrRevMismatch otherwise.
func (s *Local) EnrollNodeAtRevNamed(roomID string, expectedRev uint64, keyLine, name string) (Node, error) {
	return s.enrollNodeAtRev(roomID, expectedRev, keyLine, name, false, "", false)
}

// EnrollNodeAtRevNamedRestricted enrolls key as a node of roomID on the ticket
// door: explicit name (suffixing on clash with another key instead of failing
// with ErrNameTaken), Restricted flag, and optional exec Upstream key when the
// room is at expectedRev (or any revision when expectedRev == 0). If keyLine is
// already a node of roomID, its existing record is returned unchanged.
func (s *Local) EnrollNodeAtRevNamedRestricted(roomID string, expectedRev uint64, keyLine, name string, restricted bool, upstream string) (Node, error) {
	return s.enrollNodeAtRev(roomID, expectedRev, keyLine, name, restricted, upstream, true)
}

func (s *Local) enrollNodeAtRev(roomID string, expectedRev uint64, keyLine, name string, restricted bool, upstream string, suffixOnClash bool) (Node, error) {
	in, err := prepareEnrollNode(keyLine, name, restricted, upstream, suffixOnClash)
	if err != nil {
		return Node{}, err
	}
	return mutateLocal(s, roomID, in.key, func(r *Room, keyOwner string) (Node, roomDelta, error) {
		return r.enrollNodeAtRev(in, expectedRev, keyOwner, time.Now().UTC())
	})
}

// CloseRoom tombstones a room and frees all of its keys; the closed room is
// returned at the revision of its close. Its ID is permanently reserved and
// will not be reused by CreateRoom.
func (s *Local) CloseRoom(roomID string) (Room, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return Room{}, ErrNoRoom
	}
	closed, tombstone, delta := r.close(time.Now().UTC())
	if err := s.writeLocked(&tombstone); err != nil {
		return Room{}, err
	}
	delete(s.rooms, roomID)
	s.closed[roomID] = struct{}{}
	for _, k := range delta.release {
		delete(s.byKey, k)
	}
	return closed, nil
}

// saveLocked commits a change to r: it advances r.Rev and atomically writes
// the room's file, restoring r.Rev if the write fails. Caller holds s.mu.
func (s *Local) saveLocked(r *Room) error {
	r.Rev++
	if err := s.writeLocked(r); err != nil {
		r.Rev--
		return err
	}
	return nil
}

// writeLocked atomically writes one room's file. Caller holds s.mu.
func (s *Local) writeLocked(r *Room) error {
	if s.dir == "" {
		return nil
	}
	b, err := encodeRoom(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".room-*.json.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.dir, RoomFile(r.ID)))
}

// encodeRoom is the stored form of a room, shared by every provider: a
// room-<id>.json file and a redis room value hold the same bytes.
func encodeRoom(r *Room) ([]byte, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

const (
	// roomIDBase32 is the 32-character lowercase Crockford base32 alphabet
	// (excludes i, l, o, u) used for the 6-character suffix of Room.ID.
	roomIDBase32 = "0123456789abcdefghjkmnpqrstvwxyz"
	// maxRoomIDAttempts bounds CreateRoom's retries when a generated ID
	// collides with an existing or tombstoned room.
	maxRoomIDAttempts = 32
)

var (
	// 128 adjectives × 128 animals × 32^6 base32 = 2^44 possible room IDs.
	adjectives = []string{
		// Original 21
		"amber", "brisk", "calm", "dusky", "eager", "fuzzy", "gentle", "hazy",
		"icy", "jolly", "keen", "lucky", "misty", "nimble", "olive", "plucky",
		"quiet", "rusty", "sunny", "tidy", "witty",
		// Added 107
		"agile", "airy", "alert", "alpine", "ample", "apt", "arctic", "arid",
		"ashen", "astute", "auburn", "azure", "balmy", "bold", "bouncy", "brave",
		"breezy", "bright", "broad", "bronze", "bubbly", "candid", "cheery", "chilly",
		"civic", "clean", "clear", "clever", "cloudy", "cobalt", "cool", "copper",
		"coral", "cosmic", "cozy", "crisp", "dapper", "daring", "deft", "dense",
		"dewy", "direct", "droll", "dry", "earthy", "easy", "even", "fair",
		"fancy", "fast", "festive", "fierce", "fine", "firm", "fleet", "floral",
		"fluent", "fond", "frank", "fresh", "frosty", "genial", "gilded", "glad",
		"gleaming", "glossy", "golden", "good", "grand", "green", "gusty", "hale",
		"handy", "happy", "hardy", "hearty", "honest", "humble", "indigo", "ivory",
		"jade", "jaunty", "jovial", "joyful", "kind", "kindly", "lavish", "leafy",
		"light", "lilac", "limber", "lively", "lofty", "loyal", "lucid", "lush",
		"mellow", "merry", "mild", "minty", "modest", "mossy", "neat", "noble",
		"peppy", "perky", "swift",
	}
	animals = []string{
		// Original 21
		"otter", "badger", "crane", "dingo", "egret", "ferret", "gecko", "heron",
		"ibis", "koala", "lemur", "marmot", "newt", "ocelot", "panda", "quokka",
		"raven", "stoat", "tapir", "walrus", "yak",
		// Added 107
		"alpaca", "ant", "ape", "avocet", "bat", "bear", "beaver", "bee",
		"beetle", "bison", "bobcat", "bongo", "camel", "canary", "caribou", "cat",
		"cheetah", "cicada", "civet", "clam", "cobra", "cod", "condor", "cougar",
		"coyote", "crab", "cricket", "crow", "cuckoo", "curlew", "deer", "dolphin",
		"donkey", "dove", "duck", "dugong", "eagle", "eel", "eland", "elk",
		"emu", "ermine", "falcon", "finch", "fox", "frog", "gannet", "gazelle",
		"gerbil", "gibbon", "giraffe", "gnat", "gnu", "goat", "goose", "gopher",
		"grouse", "gull", "hamster", "hare", "hawk", "hornet", "horse", "hound",
		"hyena", "hyrax", "ibex", "iguana", "impala", "jackal", "jaguar", "jay",
		"jerboa", "kestrel", "kiwi", "kudu", "lapwing", "lark", "leopard", "lion",
		"lizard", "llama", "lobster", "locust", "loon", "loris", "lynx", "macaw",
		"magpie", "mallard", "manatee", "mantis", "marten", "meerkat", "mink", "minnow",
		"mole", "moose", "moth", "mouse", "mule", "muskrat", "narwhal", "osprey",
		"owl", "puffin", "zebra",
	}
)

func randomRoomID() string {
	pick := func(xs []string) string {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(xs))))
		return xs[n.Int64()]
	}
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	for i, b := range suffix {
		suffix[i] = roomIDBase32[b&31]
	}
	return fmt.Sprintf("%s-%s-%s", pick(adjectives), pick(animals), suffix)
}
