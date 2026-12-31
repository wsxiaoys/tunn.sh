// Package store persists rooms and their authorized public keys.
//
// Invariants: one public key belongs to at most one room. Within a room a key
// is a device (which manages the room and reaches every node), a node (a
// machine running `connect`, which reaches every other node in the room), or
// both. Entry names are unique within a room (across devices and nodes, except
// when the same key is both) and are the nodes' addresses
// (`ssh -J tunn.sh <name>`).
package store

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

	"tunn.sh/internal/atomicfile"
	"tunn.sh/internal/proto"
)

// Errors returned by Store.
var (
	ErrNoRoom           = errors.New("room not found")
	ErrNoMember         = errors.New("member not found")
	ErrKeyTaken         = errors.New("key already belongs to a room")
	ErrNameTaken        = errors.New("name already used in this room")
	ErrBadName          = errors.New("name must be 1-32 chars of a-z 0-9 -, not starting or ending with -")
	ErrLastDevice       = errors.New("cannot remove the room's last device key")
	ErrRoomCreated      = errors.New("key already has a room")
	ErrRevMismatch      = errors.New("store: room revision mismatch")
	ErrAmbiguousHostKey = errors.New("multiple nodes in this room share this host key")
	// ErrUnavailable is what Lookup and Room wrap when the store could not
	// be read (Redis down): not an answer about the key or the room. Its
	// text is what a caller is told; the wrapped detail is for the log.
	ErrUnavailable = errors.New("the room directory is unavailable; try again shortly")
)

// MaxNote is the longest node note, in runes.
const MaxNote = proto.MaxNote

// Device is one authorized device key in a room: it manages the room and
// reaches every node.
type Device struct {
	Name  string    `json:"name"`
	Key   string    `json:"key"` // authorized_keys format, no comment
	Added time.Time `json:"added"`
}

// Node is one machine running `connect` that reaches the room's other nodes
// (unless Restricted is set, in which case it only accepts inbound connections).
type Node struct {
	Name       string     `json:"name"` // the node's address: ssh -J tunn.sh <name>
	Key        string     `json:"key"`
	HostKey    string     `json:"host_key,omitempty"`
	Restricted bool       `json:"restricted,omitempty"`
	Upstream   string     `json:"upstream,omitempty"` // "<upstream>/<upstream-name>" (legacy: "<upstream>")
	Added      time.Time  `json:"added"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

// Expired reports whether n has an expiration timestamp at or before now.
func (n Node) Expired(now time.Time) bool {
	return n.ExpiresAt != nil && !now.Before(*n.ExpiresAt)
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func (n Node) clone() Node {
	n.ExpiresAt = cloneTimePtr(n.ExpiresAt)
	return n
}

// UpstreamTarget splits n.Upstream into the exec upstream key and the
// upstream-side target name (e.g. "now/sb-a1b2" -> ("now", "sb-a1b2")).
// When n.Upstream is empty it returns ("", ""). For backward compatibility
// with legacy persisted nodes that stored only the upstream key (e.g. "now")
// or a trailing slash with no target name, target falls back to n.Name.
func (n Node) UpstreamTarget() (upstream, target string) {
	if n.Upstream == "" {
		return "", ""
	}
	if before, after, ok := strings.Cut(n.Upstream, "/"); ok {
		if after == "" {
			return before, n.Name
		}
		return before, after
	}
	return n.Upstream, n.Name
}

// Label describes the entry for display: "device".
func (d Device) Label() string { return "device" }

// Label describes the entry for display: "node".
func (n Node) Label() string { return "node" }

// Fingerprint returns the SHA256 fingerprint of the entry's key ("" when it
// does not parse).
func (d Device) Fingerprint() string { return KeyFingerprint(d.Key) }

// Fingerprint returns the SHA256 fingerprint of the entry's key ("" when it
// does not parse).
func (n Node) Fingerprint() string { return KeyFingerprint(n.Key) }

// KeyFingerprint returns the SHA-256 fingerprint of an authorized-key line
// ("" when key does not parse).
func KeyFingerprint(key string) string {
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(key))
	if err != nil {
		return ""
	}
	return gossh.FingerprintSHA256(pk)
}

// NormalizeNote makes a note a single line: control characters and runs of
// whitespace collapse to spaces, so it cannot break the `info` table or the
// TUI, and it is capped at MaxNote runes.
func NormalizeNote(s string) string { return proto.NormalizeNote(s) }

// OIDCRule authorizes workload JWTs from Issuer (matching every Claims entry)
// to enroll restricted nodes into a room.
type OIDCRule struct {
	Name   string            `json:"name"`
	Issuer string            `json:"issuer"`
	Claims map[string]string `json:"claims,omitempty"`
	Added  time.Time         `json:"added"`
}

// Room is a membership and access boundary. Devices, Nodes, and OIDC rules are
// kept sorted by Name at all times.
type Room struct {
	ID       string     `json:"id"`
	Created  time.Time  `json:"created"`
	ClosedAt *time.Time `json:"closed_at,omitempty"`
	Devices  []Device   `json:"devices"`
	Nodes    []Node     `json:"nodes"`
	OIDC     []OIDCRule `json:"oidc,omitempty"`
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

func (r Room) clone() Room {
	c := r
	c.Devices = slices.Clone(r.Devices)
	c.Nodes = slices.Clone(r.Nodes)
	for i := range c.Nodes {
		c.Nodes[i].ExpiresAt = cloneTimePtr(c.Nodes[i].ExpiresAt)
	}
	if r.OIDC != nil {
		c.OIDC = make([]OIDCRule, len(r.OIDC))
		for i, rule := range r.OIDC {
			rule.Claims = maps.Clone(rule.Claims)
			c.OIDC[i] = rule
		}
	}
	c.ClosedAt = cloneTimePtr(r.ClosedAt)
	return c
}

// filterExpiredNodes returns a room value with expired nodes omitted from
// Nodes without mutating the receiver slice, plus whether any node was stripped.
func (r Room) filterExpiredNodes(now time.Time) (Room, bool) {
	hasExpired := false
	for _, n := range r.Nodes {
		if n.Expired(now) {
			hasExpired = true
			break
		}
	}
	if !hasExpired {
		return r, false
	}
	filtered := make([]Node, 0, len(r.Nodes))
	for _, n := range r.Nodes {
		if !n.Expired(now) {
			filtered = append(filtered, n)
		}
	}
	r.Nodes = filtered
	return r, true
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

func lookupInRoom(r Room, key string, now time.Time) (LookupResult, bool) {
	r, _ = r.filterExpiredNodes(now)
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
	CreateRoomWithName(keyLine, deviceName string) (Room, error)

	// Device ops: keys that manage and reach the room.
	AddDevice(roomID, keyLine, name string) (Device, error)
	EnrollDevice(roomID, keyLine, label string) (Device, error)
	RenameDevice(roomID, name, newName string) (Device, error)
	RemoveDevice(roomID, name string) (Device, error)

	// Node ops: keys that run `connect`.
	AddNode(roomID, keyLine, name string) (Node, error)
	AddNodeWithOptions(roomID, keyLine string, opts AddNodeOptions) (Node, error)
	UpdateNode(roomID, name, newName string) (Node, error)
	EditNode(roomID, name string, opts EditNodeOptions) (EditNodeResult, error)
	SetNodeRestricted(roomID, name string, restricted bool) (Node, error)
	SetNodeHostKey(roomID, key, hostKey string) (Node, error)
	RotateNodeKey(roomID, oldKey, newKey string) (Node, error)
	RemoveNode(roomID, name string) (Node, error)
	EnrollNode(roomID, keyLine string, opts EnrollNodeOptions) (EnrollNodeResult, error)
	PruneExpiredNodes(roomID string) ([]Node, error)

	// OIDC trust rules and cross-edge single-use JTI replay protection.
	EnsureOIDCRule(roomID string, rule OIDCRule) error
	AddOIDCRule(roomID string, rule OIDCRule) (OIDCRule, error)
	RemoveOIDCRule(roomID, name string) (OIDCRule, error)
	ClaimOIDCJTI(jti string, ttl time.Duration) (bool, error)
	ReleaseOIDCJTI(jti string) error

	CloseRoom(roomID string) (Room, error)
	// Warnings found while loading (skipped entries, device-less rooms).
	Warnings() []string
}

// AddNodeOptions configures Store.AddNodeWithOptions.
type AddNodeOptions struct {
	Name       string // "" derives the name (or reuses existing device name)
	Restricted bool   // restricts the node from reaching other nodes
}

// EditNodeOptions configures Store.EditNode. Nil pointer fields leave the
// corresponding attribute unchanged.
type EditNodeOptions struct {
	NewName    *string
	Restricted *bool
}

// EditNodeResult reports the updated node and which attributes changed.
type EditNodeResult struct {
	Node              Node
	Renamed           bool
	RestrictedChanged bool
}

// Changed reports whether any attribute of the node changed.
func (r EditNodeResult) Changed() bool {
	return r.Renamed || r.RestrictedChanged
}

// EnrollNodeOptions configures Store.EnrollNode. The zero value enrolls a
// node at any revision with a derived name, unrestricted, no upstream, and
// failing with ErrNameTaken if an explicit Name collides.
type EnrollNodeOptions struct {
	ExpectedRev           uint64     // 0 = skip revision CAS check; > 0 requires Room.Rev == ExpectedRev
	Name                  string     // "" derives the name (or reuses existing device name)
	HostKey               string     // optional SSH host key (authorized_keys format); stored when Node.HostKey == ""
	Restricted            bool       // sets Node.Restricted for newly enrolled nodes
	Upstream              string     // optional exec upstream key (stored as "<upstream>/<upstream-name>") or pre-formatted handle for newly enrolled nodes
	SuffixOnClash         bool       // when Name is taken by another key, append a suffix instead of returning ErrNameTaken
	RotateMatchingHostKey bool       // when HostKey matches normalized keyLine and a unique node in the room has that HostKey, rotate it in-place instead of creating a duplicate
	ExpiresAt             *time.Time // optional hard expiration timestamp for ephemeral nodes
}

// EnrollNodeResult reports the enrolled or in-place rotated node. When
// RotateMatchingHostKey rotated an existing node in-place, RotatedFrom holds
// the node's previous normalized auth key (empty otherwise).
type EnrollNodeResult struct {
	Node        Node
	RotatedFrom string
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

// PushBatchReader is optionally implemented by a PushRegistry that can fetch
// multiple push endpoints in a single batched round trip (e.g. Redis MGET).
type PushBatchReader interface {
	GetPushEndpoints(fps []string) (map[string]PushEndpoint, error)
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
const localMaxOIDCJTIs = 10000

type Local struct {
	dir string

	mu       sync.Mutex
	rooms    map[string]*Room
	closed   map[string]struct{}  // tombstoned room IDs; never reused
	byKey    map[string]string    // normalized key → room id
	oidcJTIs map[string]time.Time // claimed OIDC jtis -> expiry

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
		dir:      dir,
		rooms:    map[string]*Room{},
		closed:   map[string]struct{}{},
		byKey:    map[string]string{},
		oidcJTIs: map[string]time.Time{},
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
			n.Key = k
			s.byKey[k] = r.ID
			nodes = append(nodes, n)
		}
		sortNodes(nodes)
		r.Nodes = nodes
		sortOIDCRules(r.OIDC)

		if len(r.Devices) == 0 {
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
	res, ok := lookupInRoom(r.clone(), key, time.Now())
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
	filtered, _ := r.clone().filterExpiredNodes(time.Now())
	return filtered, true, nil
}

// mutateLocal applies fn to the room roomID and persists the result: it loads
// a working clone of the room, prunes expired nodes, resolves lookupKey's owner
// in the key index, runs fn, merges deltas safely, writes the room, and only
// then swaps the in-memory room and key index. Any error leaves s.rooms,
// s.byKey, and disk untouched. lookupKey is "" for operations that do not touch
// the key index. It takes s.mu.
func mutateLocal[T any](s *Local, roomID, lookupKey string, fn func(r *Room, keyOwner string) (T, roomDelta, error)) (T, error) {
	return mutateLocalWithPrune(s, roomID, lookupKey, func(r *Room, keyOwner string, _ []Node) (T, roomDelta, error) {
		return fn(r, keyOwner)
	})
}

// prepareForeignExpiredPruneLocked checks whether ownerID holds key solely as
// an expired node (not as a device). If so, it returns owner plus a cloned room
// with expired nodes pruned and its key-release delta without mutating s.rooms
// or s.byKey yet. Caller holds s.mu.
func (s *Local) prepareForeignExpiredPruneLocked(ownerID, key string, now time.Time) (*Room, Room, roomDelta, bool) {
	owner, ok := s.rooms[ownerID]
	if !ok {
		return nil, Room{}, roomDelta{}, false
	}
	if _, isDev := owner.DeviceByKey(key); isDev {
		return nil, Room{}, roomDelta{}, false
	}
	n, isNode := owner.NodeByKey(key)
	if !isNode || !n.Expired(now) {
		return nil, Room{}, roomDelta{}, false
	}
	work := owner.clone()
	_, delta := work.pruneExpiredNodes(now)
	if !slices.Contains(delta.release, key) {
		return nil, Room{}, roomDelta{}, false
	}
	return owner, work, delta, true
}

// commitLocalLocked persists work, swaps it into r, and applies delta to
// s.byKey. If the disk write fails, r and s.byKey are left untouched. Caller
// holds s.mu.
func (s *Local) commitLocalLocked(r *Room, work Room, delta roomDelta) error {
	if err := s.saveLocked(&work); err != nil {
		return err
	}
	*r = work
	for _, k := range delta.release {
		delete(s.byKey, k)
	}
	for _, k := range delta.claim {
		s.byKey[k] = r.ID
	}
	return nil
}

func mutateLocalWithPrune[T any](s *Local, roomID, lookupKey string, fn func(r *Room, keyOwner string, pruned []Node) (T, roomDelta, error)) (T, error) {
	var zero T
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return zero, ErrNoRoom
	}
	now := time.Now()
	keyOwner := ""
	var foreignOwner *Room
	var foreignWork Room
	var foreignDelta roomDelta
	if lookupKey != "" {
		keyOwner = s.byKey[lookupKey]
		if keyOwner != "" && keyOwner != roomID {
			if owner, fWork, fDelta, canRelease := s.prepareForeignExpiredPruneLocked(keyOwner, lookupKey, now); canRelease {
				foreignOwner = owner
				foreignWork = fWork
				foreignDelta = fDelta
				keyOwner = ""
			}
		}
	}
	work := r.clone()
	pruned, pruneDelta := work.pruneExpiredNodes(now)
	if lookupKey != "" && slices.Contains(pruneDelta.release, lookupKey) {
		keyOwner = ""
	}
	out, fnDelta, err := fn(&work, keyOwner, pruned)
	if err != nil {
		return zero, err
	}
	delta := mergeRoomDeltas(pruneDelta, fnDelta)
	if !delta.changed {
		return out, nil
	}
	if foreignOwner != nil {
		if err := s.commitLocalLocked(foreignOwner, foreignWork, foreignDelta); err != nil {
			return zero, err
		}
	}
	if err := s.commitLocalLocked(r, work, delta); err != nil {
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
	return s.CreateRoomWithName(keyLine, "")
}

// CreateRoomWithName creates a new room with keyLine as its first device.
// When deviceName is non-empty, it is validated and used as the first device's
// name in the same atomic commit (Rev == 1).
func (s *Local) CreateRoomWithName(keyLine, deviceName string) (Room, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return Room{}, err
	}
	if deviceName != "" {
		if err := validateName(deviceName); err != nil {
			return Room{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var foreignOwner *Room
	var foreignWork Room
	var foreignDelta roomDelta
	if ownerID, ok := s.byKey[key]; ok {
		owner, fWork, fDelta, canRelease := s.prepareForeignExpiredPruneLocked(ownerID, key, now)
		if !canRelease {
			return Room{}, ErrRoomCreated
		}
		foreignOwner = owner
		foreignWork = fWork
		foreignDelta = fDelta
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
	if foreignOwner != nil {
		if err := s.commitLocalLocked(foreignOwner, foreignWork, foreignDelta); err != nil {
			return Room{}, err
		}
	}
	r := newRoom(id, key, KeyComment(keyLine), deviceName, now.UTC())
	if err := s.saveLocked(&r); err != nil {
		return Room{}, err
	}
	s.rooms[id] = &r
	s.byKey[key] = id
	return r.clone(), nil
}

// AddDevice authorizes a device key in room.
func (s *Local) AddDevice(roomID, keyLine, name string) (Device, error) {
	in, err := prepareAddDevice(keyLine, name)
	if err != nil {
		return Device{}, err
	}
	return mutateLocal(s, roomID, in.key, func(r *Room, keyOwner string) (Device, roomDelta, error) {
		return r.addDevice(in, keyOwner, time.Now().UTC())
	})
}

// EnrollDevice authorizes a device key from a pairing/invite claim in room.
// label is normalized as a base name (defaulting to "device") and suffixed on
// collision. Re-enrolling a key that is already a device of room is a no-op.
func (s *Local) EnrollDevice(roomID, keyLine, label string) (Device, error) {
	in, err := prepareEnrollDevice(keyLine, label)
	if err != nil {
		return Device{}, err
	}
	return mutateLocal(s, roomID, in.key, func(r *Room, keyOwner string) (Device, roomDelta, error) {
		return r.enrollDevice(in, keyOwner, time.Now().UTC())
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

// RemoveDevice revokes the device called name. The last device cannot be
// removed (close the room instead).
func (s *Local) RemoveDevice(roomID, name string) (Device, error) {
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (Device, roomDelta, error) {
		return r.removeDevice(name)
	})
}

// AddNode authorizes a node key in room.
func (s *Local) AddNode(roomID, keyLine, name string) (Node, error) {
	return s.AddNodeWithOptions(roomID, keyLine, AddNodeOptions{Name: name})
}

// AddNodeWithOptions atomically authorizes a node key in room with optional
// name and restricted flag in a single revision bump.
func (s *Local) AddNodeWithOptions(roomID, keyLine string, opts AddNodeOptions) (Node, error) {
	in, err := prepareAddNodeWithOptions(keyLine, opts)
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

// EditNode atomically applies any combination of rename and restricted toggle
// to the node called name. A true no-op does not bump Room.Rev.
func (s *Local) EditNode(roomID, name string, opts EditNodeOptions) (EditNodeResult, error) {
	if opts.NewName != nil && *opts.NewName != name {
		if err := validateName(*opts.NewName); err != nil {
			return EditNodeResult{}, err
		}
	}
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (EditNodeResult, roomDelta, error) {
		return r.editNode(name, opts)
	})
}

// SetNodeRestricted sets whether the node called name is restricted from
// reaching other nodes in the room.
func (s *Local) SetNodeRestricted(roomID, name string, restricted bool) (Node, error) {
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.setNodeRestricted(name, restricted)
	})
}

// SetNodeHostKey persists the node's SSH host key (authorized_keys format)
// keyed by its normalized auth key. Re-setting the same value is a no-op that
// does not rewrite the room file or advance Room.Rev.
func (s *Local) SetNodeHostKey(roomID, key, hostKey string) (Node, error) {
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.setNodeHostKey(key, hostKey)
	})
}

// RotateNodeKey atomically replaces a node's auth key from oldKey to newKey,
// preserving its Name, HostKey, Restricted, Upstream, and Added metadata and
// leaving Room.Devices untouched. If oldKey == newKey (after normalization),
// it returns the existing node without advancing Room.Rev.
func (s *Local) RotateNodeKey(roomID, oldKey, newKey string) (Node, error) {
	in, err := prepareRotateNodeKey(oldKey, newKey)
	if err != nil {
		return Node{}, err
	}
	return mutateLocal(s, roomID, in.newKey, func(r *Room, keyOwner string) (Node, roomDelta, error) {
		return r.rotateNodeKey(in, keyOwner)
	})
}

// RemoveNode revokes the node called name.
func (s *Local) RemoveNode(roomID, name string) (Node, error) {
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (Node, roomDelta, error) {
		return r.removeNode(name)
	})
}

// EnrollNode enrolls keyLine as a node of roomID according to opts.
// If keyLine is already a node of roomID, its existing record is returned
// unchanged. When opts.RotateMatchingHostKey is set and opts.HostKey matches
// keyLine, a unique existing node in roomID with that HostKey is rotated
// in-place to keyLine. When opts.ExpectedRev > 0, enrollment fails with
// ErrRevMismatch unless the room is at opts.ExpectedRev.
func (s *Local) EnrollNode(roomID, keyLine string, opts EnrollNodeOptions) (EnrollNodeResult, error) {
	in, err := prepareEnrollNode(keyLine, opts)
	if err != nil {
		return EnrollNodeResult{}, err
	}
	return mutateLocal(s, roomID, in.key, func(r *Room, keyOwner string) (EnrollNodeResult, roomDelta, error) {
		return r.enrollNodeAtRev(in, opts.ExpectedRev, keyOwner, time.Now().UTC())
	})
}

// PruneExpiredNodes physically removes expired nodes from roomID and releases
// their non-device keys from the key index. It is idempotent and only advances
// Room.Rev when at least one node is pruned.
func (s *Local) PruneExpiredNodes(roomID string) ([]Node, error) {
	return mutateLocalWithPrune(s, roomID, "", func(_ *Room, _ string, pruned []Node) ([]Node, roomDelta, error) {
		return pruned, roomDelta{}, nil
	})
}

// EnsureOIDCRule idempotently ensures rule exists in roomID's OIDC trust rules.
// If an identical rule (same Issuer and Claims) is already present, it is a
// no-op and does not advance Room.Rev.
func (s *Local) EnsureOIDCRule(roomID string, rule OIDCRule) error {
	in, err := prepareOIDCRule(rule, time.Now().UTC())
	if err != nil {
		return err
	}
	_, err = mutateLocal(s, roomID, "", func(r *Room, _ string) (struct{}, roomDelta, error) {
		delta, err := r.ensureOIDCRule(in)
		return struct{}{}, delta, err
	})
	return err
}

// AddOIDCRule strictly adds rule to roomID's OIDC trust rules, validating Name
// and Issuer and rejecting duplicate rule names with ErrNameTaken.
func (s *Local) AddOIDCRule(roomID string, rule OIDCRule) (OIDCRule, error) {
	in, err := prepareAddOIDCRule(rule, time.Now().UTC())
	if err != nil {
		return OIDCRule{}, err
	}
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (OIDCRule, roomDelta, error) {
		return r.addOIDCRule(in)
	})
}

// RemoveOIDCRule removes the OIDC trust rule named name from roomID, returning
// ErrNoMember if absent.
func (s *Local) RemoveOIDCRule(roomID, name string) (OIDCRule, error) {
	return mutateLocal(s, roomID, "", func(r *Room, _ string) (OIDCRule, roomDelta, error) {
		return r.removeOIDCRule(name)
	})
}

// ClaimOIDCJTI atomically claims jti for ttl to enforce single-use OIDC JWTs.
// Returns true if this caller won the claim, false if jti is already active.
func (s *Local) ClaimOIDCJTI(jti string, ttl time.Duration) (bool, error) {
	if jti == "" || ttl <= 0 {
		return false, errors.New("store: invalid oidc jti claim")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.oidcJTIs == nil {
		s.oidcJTIs = map[string]time.Time{}
	}
	now := time.Now()
	if exp, ok := s.oidcJTIs[jti]; ok && now.Before(exp) {
		return false, nil
	}
	if len(s.oidcJTIs) >= localMaxOIDCJTIs {
		for k, exp := range s.oidcJTIs {
			if !now.Before(exp) {
				delete(s.oidcJTIs, k)
			}
		}
		if len(s.oidcJTIs) >= localMaxOIDCJTIs {
			var oldestKey string
			var oldestExp time.Time
			for k, exp := range s.oidcJTIs {
				if oldestKey == "" || exp.Before(oldestExp) {
					oldestKey = k
					oldestExp = exp
				}
			}
			if oldestKey != "" {
				delete(s.oidcJTIs, oldestKey)
			}
		}
	}
	s.oidcJTIs[jti] = now.Add(ttl)
	return true, nil
}

// ReleaseOIDCJTI releases an active jti claim so a caller may retry after a
// transient enrollment failure.
func (s *Local) ReleaseOIDCJTI(jti string) error {
	if jti == "" {
		return nil
	}
	s.mu.Lock()
	delete(s.oidcJTIs, jti)
	s.mu.Unlock()
	return nil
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
	return atomicfile.Write(filepath.Join(s.dir, RoomFile(r.ID)), ".room-*.json.tmp", b, 0o600)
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
