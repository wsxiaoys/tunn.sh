// Package store persists rooms and their authorized public keys.
//
// Invariant: one public key belongs to at most one room, holding a set of
// roles ({admin, agent, box}). Member names are unique within a room.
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

	"tunn.sh/internal/proto"
)

// Errors returned by Store.
var (
	ErrNoRoom      = errors.New("room not found")
	ErrNoMember    = errors.New("member not found")
	ErrKeyTaken    = errors.New("key already belongs to a room")
	ErrNameTaken   = errors.New("name already used in this room")
	ErrBadName     = errors.New("name must be 1-32 chars of a-z 0-9 . _ -")
	ErrBadRoles    = errors.New("roles must be a non-empty subset of admin, agent, box")
	ErrLastAdmin   = errors.New("cannot remove the room's last admin key")
	ErrRoomCreated = errors.New("key already has a room")
)

// Member is one authorized public key in a room.
type Member struct {
	Name  string    `json:"name"`
	Key   string    `json:"key"` // authorized_keys format, no comment
	Roles []string  `json:"roles"`
	Added time.Time `json:"added"`
}

// Has reports whether m holds role.
func (m Member) Has(role string) bool { return slices.Contains(m.Roles, role) }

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

// KeysWith returns the keys of members holding any of roles.
func (r Room) KeysWith(roles ...string) []string {
	var out []string
	for _, m := range r.Members {
		for _, role := range roles {
			if m.Has(role) {
				out = append(out, m.Key)
				break
			}
		}
	}
	return out
}

func (r Room) clone() Room {
	c := r
	c.Members = make([]Member, len(r.Members))
	for i, m := range r.Members {
		m.Roles = slices.Clone(m.Roles)
		c.Members[i] = m
	}
	return c
}

// Store is a room registry persisted as one JSON file per room
// (<dir>/room-<id>.json). An empty dir keeps state in memory only.
type Store struct {
	dir string

	mu    sync.Mutex
	rooms map[string]*Room
	byKey map[string]string // normalized key → room id
}

var roomIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// RoomFile is the file name of a room inside the data dir.
func RoomFile(id string) string { return "room-" + id + ".json" }

// Open loads every room-<id>.json in dir, creating dir if needed.
func Open(dir string) (*Store, error) {
	s := &Store{dir: dir, rooms: map[string]*Room{}, byKey: map[string]string{}}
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
		for j, m := range r.Members {
			k, err := NormalizeKey(m.Key)
			if err != nil {
				return nil, fmt.Errorf("room %s member %s: %w", r.ID, m.Name, err)
			}
			if other, dup := s.byKey[k]; dup {
				return nil, fmt.Errorf("room %s member %s: key also in room %s", r.ID, m.Name, other)
			}
			r.Members[j].Key = k
			s.byKey[k] = r.ID
		}
		s.rooms[r.ID] = &r
	}
	return s, nil
}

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
func (s *Store) Lookup(key string) (Room, Member, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byKey[key]
	if !ok {
		return Room{}, Member{}, false
	}
	r := s.rooms[id]
	for _, m := range r.Members {
		if m.Key == key {
			return r.clone(), m, true
		}
	}
	return Room{}, Member{}, false
}

// Room returns a snapshot of room id.
func (s *Store) Room(id string) (Room, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rooms[id]
	if !ok {
		return Room{}, false
	}
	return r.clone(), true
}

// CreateRoom creates a new room with key as its first admin.
func (s *Store) CreateRoom(key string) (Room, error) {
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
	r := &Room{ID: id, Created: now, Members: []Member{{
		Name: "admin", Key: key, Roles: []string{proto.RoleAdmin}, Added: now,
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

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// ValidName reports whether name is a valid member name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// AddMember authorizes key in room with name and roles.
func (s *Store) AddMember(roomID, keyLine, name string, roles []string) (Member, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return Member{}, err
	}
	if !ValidName(name) {
		return Member{}, ErrBadName
	}
	roles, err = normalizeRoles(roles)
	if err != nil {
		return Member{}, err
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
	if _, taken := r.Member(name); taken {
		return Member{}, ErrNameTaken
	}
	m := Member{Name: name, Key: key, Roles: roles, Added: time.Now().UTC()}
	r.Members = append(r.Members, m)
	s.byKey[key] = roomID
	if err := s.saveLocked(r); err != nil {
		r.Members = r.Members[:len(r.Members)-1]
		delete(s.byKey, key)
		return Member{}, err
	}
	return m, nil
}

// UpdateMember renames a member and/or replaces its roles. The room must
// keep at least one admin.
func (s *Store) UpdateMember(roomID, name, newName string, roles []string) (Member, error) {
	if !ValidName(newName) {
		return Member{}, ErrBadName
	}
	roles, err := normalizeRoles(roles)
	if err != nil {
		return Member{}, err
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
		if m.Has(proto.RoleAdmin) {
			admins++
		}
	}
	if idx < 0 {
		return Member{}, ErrNoMember
	}
	old := r.Members[idx]
	if old.Has(proto.RoleAdmin) && !slices.Contains(roles, proto.RoleAdmin) && admins == 1 {
		return Member{}, ErrLastAdmin
	}
	m := old
	m.Name, m.Roles = newName, roles
	r.Members[idx] = m
	if err := s.saveLocked(r); err != nil {
		r.Members[idx] = old
		return Member{}, err
	}
	return m, nil
}

// RemoveMember revokes the member called name. The last admin cannot be
// removed (close the room instead).
func (s *Store) RemoveMember(roomID, name string) (Member, error) {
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
		if m.Has(proto.RoleAdmin) {
			admins++
		}
	}
	if idx < 0 {
		return Member{}, ErrNoMember
	}
	m := r.Members[idx]
	if m.Has(proto.RoleAdmin) && admins == 1 {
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

// CloseRoom deletes a room and frees all of its keys.
func (s *Store) CloseRoom(roomID string) (Room, error) {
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
	return r.clone(), nil
}

func normalizeRoles(roles []string) ([]string, error) {
	var out []string
	for _, r := range roles {
		switch r {
		case proto.RoleAdmin, proto.RoleAgent, proto.RoleBox:
			if !slices.Contains(out, r) {
				out = append(out, r)
			}
		default:
			return nil, ErrBadRoles
		}
	}
	if len(out) == 0 {
		return nil, ErrBadRoles
	}
	sort.Strings(out)
	return out, nil
}

// saveLocked atomically writes one room's file. Caller holds s.mu.
func (s *Store) saveLocked(r *Room) error {
	if s.dir == "" {
		return nil
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".room-*.json.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.dir, RoomFile(r.ID)))
}

// removeLocked deletes a room's file. Caller holds s.mu.
func (s *Store) removeLocked(id string) error {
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
