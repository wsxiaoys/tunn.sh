// Package store persists rooms and their authorized public keys.
//
// Invariants: one public key belongs to at most one room. Within a room a key
// is a device (kind "ssh", a key added from the TUI, or "app", a paired app
// — the pairing link's client), which manages the room and reaches every
// node; or a node (a machine running `connect`), which reaches every other
// node in the room; or both. Member names are unique within a room and are the
// nodes' addresses (`ssh -J tunn.sh <name>`).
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

	"tunn.sh/internal/naming"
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
	// ErrUnavailable is what Lookup and Room wrap when the store could not
	// be read (Redis down): not an answer about the key or the room. Its
	// text is what a caller is told; the wrapped detail is for the log.
	ErrUnavailable = errors.New("the room directory is unavailable; try again shortly")
)

// Device kinds: Kind names the device a key is. KindSSH is a key added from
// the TUI; KindApp is a paired app (the pairing link's client: the mobile
// app). A node-only key has none.
const (
	KindSSH = "ssh"
	KindApp = "app"
)

// Access is what a key may do in its room. Kind names the device ("ssh" or
// "app"); a node-only key has none. A device manages the room and reaches
// every node — through tunn.sh, or through the SSH front door's client
// commands and ssh -J. Node means the key runs `connect` and reaches every
// other node in the room; an app is not a machine, so it is never a node.
type Access struct {
	Kind string `json:"kind,omitempty"` // "ssh" (a TUI ssh key) or "app" (a paired app); "" for a node-only key
	Node bool   `json:"node,omitempty"` // runs `connect`
}

// valid normalizes a and reports whether it grants anything. An app is never a
// node; an unknown kind grants nothing.
func (a Access) valid() (Access, bool) {
	switch a.Kind {
	case KindApp:
		return Access{Kind: KindApp}, true
	case KindSSH, "":
	default:
		return Access{}, false
	}
	return a, a.Kind != "" || a.Node
}

// MaxNote is the longest node note, in runes.
const MaxNote = 240

// Member is one authorized public key in a room.
type Member struct {
	Name string `json:"name"`
	Key  string `json:"key"`            // authorized_keys format, no comment
	Note string `json:"note,omitempty"` // free text: what the node is for
	Access
	Added time.Time `json:"added"`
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

// Label describes the member's access, e.g. "node", "ssh", "app", or
// "ssh, node" for a key that is both a device and a node.
func (m Member) Label() string {
	var parts []string
	if m.Kind != "" {
		parts = append(parts, m.Kind)
	}
	if m.Node {
		parts = append(parts, "node")
	}
	return strings.Join(parts, ", ")
}

// Fingerprint returns the SHA256 fingerprint of the member's key.
func (m Member) Fingerprint() string {
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(m.Key))
	if err != nil {
		return ""
	}
	return gossh.FingerprintSHA256(pk)
}

// Room is a membership and access boundary.
type Room struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	Members []Member  `json:"members"`
	// Rev is the room's revision: every committed change advances it by one,
	// so a new room is at 1. A room stored without one reads as 0.
	Rev uint64 `json:"rev"`
}

// Member returns the member called name.
func (r Room) Member(name string) (Member, bool) {
	for _, m := range r.Members {
		if m.Name == name {
			return m, true
		}
	}
	return Member{}, false
}

// MemberByKey returns the member with key.
func (r Room) MemberByKey(key string) (Member, bool) {
	for _, m := range r.Members {
		if m.Key == key {
			return m, true
		}
	}
	return Member{}, false
}

// DeviceKeys returns the keys of the room's devices: the members that may
// manage it.
func (r Room) DeviceKeys() []string {
	var out []string
	for _, m := range r.Members {
		if m.Kind != "" {
			out = append(out, m.Key)
		}
	}
	return out
}

// Devices returns the room's devices, sorted by name.
func (r Room) Devices() []Member {
	var out []Member
	for _, m := range r.Members {
		if m.Kind != "" {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Nodes returns the room's nodes, sorted by name.
func (r Room) Nodes() []Member {
	var out []Member
	for _, m := range r.Members {
		if m.Node {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (r Room) clone() Room {
	c := r
	c.Members = slices.Clone(r.Members)
	return c
}

// Store is the room registry.
//
// Lookup and Room tell "not found" (ok false, err nil) from "could not
// read" (err wrapping ErrUnavailable): an outage is never reported as an
// answer about a key or a room, and never grants either.
type Store interface {
	Lookup(key string) (Room, Member, bool, error)
	Room(id string) (Room, bool, error)
	CreateRoom(keyLine string) (Room, error)
	AddMember(roomID, keyLine, name string, a Access) (Member, error)
	AddDevice(roomID, keyLine, label string) (Member, error)
	UpdateMember(roomID, name, newName string, a Access) (Member, error)
	SetNote(roomID, name, note string) (Member, error)
	RemoveMember(roomID, name string) (Member, error)
	CloseRoom(roomID string) (Room, error)
	// Warnings found while loading (skipped members, device-less rooms).
	Warnings() []string
}

// PushEndpoint is a paired app's registered push notification endpoint.
type PushEndpoint struct {
	FP              string    `json:"fp"`
	RoomID          string    `json:"room_id"`
	Platform        string    `json:"platform"`
	Env             string    `json:"env"`
	Token           string    `json:"token"`
	LiveEnabled     bool      `json:"live_enabled,omitempty"`
	LiveStartToken  string    `json:"live_start_token,omitempty"`
	LiveUpdateToken string    `json:"live_update_token,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// PushRegistry is the durable push-endpoint registry. Only the Redis store
// implements it (the in-memory Local store has no push registry).
type PushRegistry interface {
	PutPushEndpoint(PushEndpoint) error
	GetPushEndpoint(fp string) (PushEndpoint, bool, error)
	DeletePushEndpoint(fp string) error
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

	mu    sync.Mutex
	rooms map[string]*Room
	byKey map[string]string // normalized key → room id

	warnings []string
}

var roomIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// RoomFile is the file name of a room inside the data dir.
func RoomFile(id string) string { return "room-" + id + ".json" }

// Open loads every room-<id>.json in dir, creating dir if needed.
func Open(dir string) (Store, error) {
	s := &Local{dir: dir, rooms: map[string]*Room{}, byKey: map[string]string{}}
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
		members := r.Members[:0]
		for _, m := range r.Members {
			a, ok := m.Access.valid()
			if !ok {
				s.warnings = append(s.warnings, fmt.Sprintf(
					"%s: skipping member %q: neither node nor device (old format?); re-authorize its key in the TUI",
					filepath.Base(path), m.Name))
				continue
			}
			k, err := NormalizeKey(m.Key)
			if err != nil {
				return nil, fmt.Errorf("room %s member %s: %w", r.ID, m.Name, err)
			}
			if other, dup := s.byKey[k]; dup {
				return nil, fmt.Errorf("room %s member %s: key also in room %s", r.ID, m.Name, other)
			}
			m.Key, m.Access, m.Note = k, a, NormalizeNote(m.Note)
			s.byKey[k] = r.ID
			members = append(members, m)
		}
		r.Members = members
		if len(r.DeviceKeys()) == 0 {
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

// Lookup finds the room and member for key.
func (s *Local) Lookup(key string) (Room, Member, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byKey[key]
	if !ok {
		return Room{}, Member{}, false, nil
	}
	r := s.rooms[id]
	for _, m := range r.Members {
		if m.Key == key {
			return r.clone(), m, true, nil
		}
	}
	return Room{}, Member{}, false, nil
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
	for {
		id = randomRoomID()
		if _, taken := s.rooms[id]; !taken {
			break
		}
	}
	now := time.Now().UTC()
	name := DeriveName(KeyComment(keyLine), key, false)
	r := &Room{ID: id, Created: now, Members: []Member{{
		Name: name, Key: key, Access: Access{Kind: KindSSH}, Added: now,
	}}}
	s.rooms[id] = r
	s.byKey[key] = id
	if err := s.saveLocked(r); err != nil {
		delete(s.rooms, id)
		delete(s.byKey, key)
		return Room{}, err
	}
	return r.clone(), nil
}

// AddMember authorizes a new key in room. An empty name is derived from the
// key comment (§1.4) when the key is added and then stays fixed.
func (s *Local) AddMember(roomID, keyLine, name string, a Access) (Member, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return Member{}, err
	}
	auto := name == ""
	if !auto && !naming.ValidName(name) {
		return Member{}, ErrBadName
	}
	a, ok := a.valid()
	if !ok {
		return Member{}, ErrNoAccess
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return Member{}, ErrNoRoom
	}
	if _, taken := s.byKey[key]; taken {
		return Member{}, ErrKeyTaken
	}
	if auto {
		name = uniqueName(*r, DeriveName(KeyComment(keyLine), key, a.Node), "")
	} else if _, taken := r.Member(name); taken {
		return Member{}, ErrNameTaken
	}
	m := Member{Name: name, Key: key, Access: a, Added: time.Now().UTC()}
	r.Members = append(r.Members, m)
	s.byKey[key] = roomID
	if err := s.saveLocked(r); err != nil {
		r.Members = r.Members[:len(r.Members)-1]
		delete(s.byKey, key)
		return Member{}, err
	}
	return m, nil
}

// AddDevice authorizes a paired app's key as an app device, named after
// label (e.g. "chrome-macos"), made unique in the room. A key that is already
// an app of this room is returned as is.
func (s *Local) AddDevice(roomID, keyLine, label string) (Member, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return Member{}, err
	}
	base := naming.NormalizeName(label)
	if base == "" {
		base = "app"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return Member{}, ErrNoRoom
	}
	if id, taken := s.byKey[key]; taken {
		if m, ok := r.MemberByKey(key); ok && id == roomID && m.Kind == KindApp {
			return m, nil
		}
		return Member{}, ErrKeyTaken
	}
	m := Member{Name: uniqueName(*r, base, ""), Key: key, Access: Access{Kind: KindApp}, Added: time.Now().UTC()}
	r.Members = append(r.Members, m)
	s.byKey[key] = roomID
	if err := s.saveLocked(r); err != nil {
		r.Members = r.Members[:len(r.Members)-1]
		delete(s.byKey, key)
		return Member{}, err
	}
	return m, nil
}

// UpdateMember renames a member and sets its access. A member that is neither
// a node nor a device is refused (use RemoveMember); the room must keep at
// least one device. A changed name is no longer automatic.
func (s *Local) UpdateMember(roomID, name, newName string, a Access) (Member, error) {
	if !naming.ValidName(newName) {
		return Member{}, ErrBadName
	}
	a, ok := a.valid()
	if !ok {
		return Member{}, ErrNoAccess
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return Member{}, ErrNoRoom
	}
	idx, devices := -1, 0
	for i, m := range r.Members {
		if m.Name == name {
			idx = i
		} else if m.Name == newName {
			return Member{}, ErrNameTaken
		}
		if m.Kind != "" {
			devices++
		}
	}
	if idx < 0 {
		return Member{}, ErrNoMember
	}
	old := r.Members[idx]
	if old.Kind != "" && a.Kind == "" && devices == 1 {
		return Member{}, ErrLastDevice
	}
	m := old
	if newName != old.Name {
		m.Name = newName
	}
	m.Access = a
	r.Members[idx] = m
	if err := s.saveLocked(r); err != nil {
		r.Members[idx] = old
		return Member{}, err
	}
	return m, nil
}

// SetNote sets the free-text note of the member called name ("" clears it).
func (s *Local) SetNote(roomID, name, note string) (Member, error) {
	note = NormalizeNote(note)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return Member{}, ErrNoRoom
	}
	idx := slices.IndexFunc(r.Members, func(m Member) bool { return m.Name == name })
	if idx < 0 {
		return Member{}, ErrNoMember
	}
	old := r.Members[idx]
	m := old
	m.Note = note
	r.Members[idx] = m
	if err := s.saveLocked(r); err != nil {
		r.Members[idx] = old
		return Member{}, err
	}
	return m, nil
}

// RemoveMember revokes the member called name. The last device cannot be
// removed (close the room instead).
func (s *Local) RemoveMember(roomID, name string) (Member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return Member{}, ErrNoRoom
	}
	idx, devices := -1, 0
	for i, m := range r.Members {
		if m.Name == name {
			idx = i
		}
		if m.Kind != "" {
			devices++
		}
	}
	if idx < 0 {
		return Member{}, ErrNoMember
	}
	m := r.Members[idx]
	if m.Kind != "" && devices == 1 {
		return Member{}, ErrLastDevice
	}
	old := r.Members
	r.Members = slices.Delete(slices.Clone(old), idx, idx+1)
	delete(s.byKey, m.Key)
	if err := s.saveLocked(r); err != nil {
		r.Members = old
		s.byKey[m.Key] = roomID
		return Member{}, err
	}
	// The in-memory store has no push registry, so there is nothing to clean up.
	return m, nil
}

// CloseRoom deletes a room and frees all of its keys; the closed room is
// returned at the revision of its close.
func (s *Local) CloseRoom(roomID string) (Room, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return Room{}, ErrNoRoom
	}
	delete(s.rooms, roomID)
	for _, m := range r.Members {
		delete(s.byKey, m.Key)
	}
	if err := s.removeLocked(roomID); err != nil {
		s.rooms[roomID] = r
		for _, m := range r.Members {
			s.byKey[m.Key] = roomID
		}
		return Room{}, err
	}
	closed := r.clone()
	closed.Rev++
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

// removeLocked deletes a room's file. Caller holds s.mu.
func (s *Local) removeLocked(id string) error {
	if s.dir == "" {
		return nil
	}
	err := os.Remove(filepath.Join(s.dir, RoomFile(id)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

var (
	adjectives = []string{"amber", "brisk", "calm", "dusky", "eager", "fuzzy", "gentle", "hazy", "icy", "jolly", "keen", "lucky", "misty", "nimble", "olive", "plucky", "quiet", "rusty", "sunny", "tidy", "witty"}
	animals    = []string{"otter", "badger", "crane", "dingo", "egret", "ferret", "gecko", "heron", "ibis", "koala", "lemur", "marmot", "newt", "ocelot", "panda", "quokka", "raven", "stoat", "tapir", "walrus", "yak"}
)

func randomRoomID() string {
	pick := func(xs []string) string {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(xs))))
		return xs[n.Int64()]
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(100))
	return fmt.Sprintf("%s-%s-%02d", pick(adjectives), pick(animals), n.Int64())
}
