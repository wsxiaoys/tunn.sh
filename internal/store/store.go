// Package store persists rooms and their authorized public keys.
//
// Invariants: one public key belongs to at most one room. Within a room a key
// may be a node (a machine running `connect`, optionally reachable by other
// nodes) and, independently, an admin; or it is a device (a paired browser),
// which is neither. Member names are unique within a room and are the nodes'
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
	ErrNoAccess    = errors.New("a key must be a node, an admin, both, or a device")
	ErrLastAdmin   = errors.New("cannot remove the room's last admin key")
	ErrRoomCreated = errors.New("key already has a room")
	// ErrUnavailable is what Lookup and Room wrap when the store could not
	// be read (Redis down): not an answer about the key or the room. Its
	// text is what a caller is told; the wrapped detail is for the log.
	ErrUnavailable = errors.New("the room directory is unavailable; try again shortly")
)

// Access is what a key may do in its room. Node and Admin are independent;
// Reachable only means something for nodes. Device excludes the other three
// (PLAN-M4 §3): a paired browser reaches every node through relay.tunn.sh but
// can't manage the room or use the SSH front door.
type Access struct {
	Node      bool `json:"node,omitempty"`      // runs `connect`
	Reachable bool `json:"reachable,omitempty"` // other nodes may ssh -J into it
	Admin     bool `json:"admin,omitempty"`     // manages the room, reaches every node
	Device    bool `json:"device,omitempty"`    // a paired browser (relay only)
}

// valid normalizes a and reports whether it grants anything.
func (a Access) valid() (Access, bool) {
	if a.Device {
		return Access{Device: true}, true
	}
	if !a.Node {
		a.Reachable = false
	}
	return a, a.Node || a.Admin
}

// MaxNote is the longest node note, in runes.
const MaxNote = 240

// Member is one authorized public key in a room.
type Member struct {
	Name     string `json:"name"`
	NameAuto bool   `json:"name_auto,omitempty"` // derived; may still change on first connect
	Key      string `json:"key"`                 // authorized_keys format, no comment
	Note     string `json:"note,omitempty"`      // free text: what the node is for (M5-D7)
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

// Label describes the member's access, e.g. "node", "node, reachable, admin".
func (m Member) Label() string {
	if m.Device {
		return "device"
	}
	var parts []string
	if m.Node {
		parts = append(parts, "node")
		if m.Reachable {
			parts = append(parts, "reachable")
		}
	}
	if m.Admin {
		parts = append(parts, "admin")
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

// AdminKeys returns the keys of the room's admins.
func (r Room) AdminKeys() []string {
	var out []string
	for _, m := range r.Members {
		if m.Admin {
			out = append(out, m.Key)
		}
	}
	return out
}

// Devices returns the room's paired browsers, sorted by name.
func (r Room) Devices() []Member {
	var out []Member
	for _, m := range r.Members {
		if m.Device {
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
	NameFromHost(roomID, key, hostname string) (m Member, changed bool, err error)
	RemoveMember(roomID, name string) (Member, error)
	CloseRoom(roomID string) (Room, error)
	// Warnings found while loading (skipped members, admin-less rooms).
	Warnings() []string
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
					"%s: skipping member %q: neither node nor admin (old format?); re-authorize its key in the TUI",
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
		if len(r.AdminKeys()) == 0 {
			s.warnings = append(s.warnings, fmt.Sprintf(
				"%s: room has no admin; nobody can manage it (delete the file to free its keys)", filepath.Base(path)))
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

// CreateRoom creates a new room with keyLine as its first admin, named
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
	name := DeriveName(KeyComment(keyLine), "", key, false)
	r := &Room{ID: id, Created: now, Members: []Member{{
		Name: name, NameAuto: true, Key: key, Access: Access{Admin: true}, Added: now,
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
// key comment (§1.4) and stays automatic until the node's first connect.
func (s *Local) AddMember(roomID, keyLine, name string, a Access) (Member, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return Member{}, err
	}
	auto := name == ""
	if !auto && !ValidName(name) {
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
		name = uniqueName(*r, DeriveName(KeyComment(keyLine), "", key, a.Node), "")
	} else if _, taken := r.Member(name); taken {
		return Member{}, ErrNameTaken
	}
	m := Member{Name: name, NameAuto: auto, Key: key, Access: a, Added: time.Now().UTC()}
	r.Members = append(r.Members, m)
	s.byKey[key] = roomID
	if err := s.saveLocked(r); err != nil {
		r.Members = r.Members[:len(r.Members)-1]
		delete(s.byKey, key)
		return Member{}, err
	}
	return m, nil
}

// AddDevice authorizes a paired browser's key as a device, named after label
// (e.g. "chrome-macos"), made unique in the room. A key that is already a
// device of this room is returned as is.
func (s *Local) AddDevice(roomID, keyLine, label string) (Member, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return Member{}, err
	}
	base := NormalizeName(label)
	if base == "" {
		base = "browser"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return Member{}, ErrNoRoom
	}
	if id, taken := s.byKey[key]; taken {
		if m, ok := r.MemberByKey(key); ok && id == roomID && m.Device {
			return m, nil
		}
		return Member{}, ErrKeyTaken
	}
	m := Member{Name: uniqueName(*r, base, ""), Key: key, Access: Access{Device: true}, Added: time.Now().UTC()}
	r.Members = append(r.Members, m)
	s.byKey[key] = roomID
	if err := s.saveLocked(r); err != nil {
		r.Members = r.Members[:len(r.Members)-1]
		delete(s.byKey, key)
		return Member{}, err
	}
	return m, nil
}

// UpdateMember renames a member and sets its access. A member with neither
// node nor admin is refused (use RemoveMember); the room must keep at least
// one admin. A changed name is no longer automatic.
func (s *Local) UpdateMember(roomID, name, newName string, a Access) (Member, error) {
	if !ValidName(newName) {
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
	idx, admins := -1, 0
	for i, m := range r.Members {
		if m.Name == name {
			idx = i
		} else if m.Name == newName {
			return Member{}, ErrNameTaken
		}
		if m.Admin {
			admins++
		}
	}
	if idx < 0 {
		return Member{}, ErrNoMember
	}
	old := r.Members[idx]
	if old.Admin && !a.Admin && admins == 1 {
		return Member{}, ErrLastAdmin
	}
	m := old
	if newName != old.Name {
		m.Name, m.NameAuto = newName, false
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

// NameFromHost is the first-connect rename (§1.4): a node whose name is
// still automatic is renamed after its hostname (made unique), and its name
// is frozen from then on. changed reports whether the name changed.
func (s *Local) NameFromHost(roomID, key, hostname string) (m Member, changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return Member{}, false, ErrNoRoom
	}
	idx := slices.IndexFunc(r.Members, func(m Member) bool { return m.Key == key })
	if idx < 0 {
		return Member{}, false, ErrNoMember
	}
	old := r.Members[idx]
	if !old.NameAuto || !old.Node {
		return old, false, nil
	}
	m = old
	m.NameAuto = false
	if base := NormalizeName(hostname); base != "" {
		m.Name = uniqueName(*r, base, key)
	}
	r.Members[idx] = m
	if err := s.saveLocked(r); err != nil {
		r.Members[idx] = old
		return old, false, err
	}
	return m, m.Name != old.Name, nil
}

// RemoveMember revokes the member called name. The last admin cannot be
// removed (close the room instead).
func (s *Local) RemoveMember(roomID, name string) (Member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[roomID]
	if !ok {
		return Member{}, ErrNoRoom
	}
	idx, admins := -1, 0
	for i, m := range r.Members {
		if m.Name == name {
			idx = i
		}
		if m.Admin {
			admins++
		}
	}
	if idx < 0 {
		return Member{}, ErrNoMember
	}
	m := r.Members[idx]
	if m.Admin && admins == 1 {
		return Member{}, ErrLastAdmin
	}
	old := r.Members
	r.Members = slices.Delete(slices.Clone(old), idx, idx+1)
	delete(s.byKey, m.Key)
	if err := s.saveLocked(r); err != nil {
		r.Members = old
		s.byKey[m.Key] = roomID
		return Member{}, err
	}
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
