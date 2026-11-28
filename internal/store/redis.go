package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis is a Store kept in Redis, uncached: every read goes to Redis, so any
// number of instances sharing one Redis see the same rooms (PLAN-M9 §3, M9.2).
// An edge reads it through a Cache (PLAN-M11 §5).
//
// Keys:
//
//	tunn:room:<id>            the room, the same JSON as a room-<id>.json file
//	tunn:key:<normalized key> the id of the room the key belongs to
//	tunn:rooms                hash: room id → the room's revision
//	tunn:events               the pub/sub channel room.changed is published on
//
// Every mutation runs under WATCH on the room and key-index keys it reads and
// commits the room and the index together in MULTI/EXEC, retrying when
// another instance got there first. So a key belongs to at most one room and
// no room update is lost. The same MULTI/EXEC sets the room's revision to
// the revision it read plus one, mirrors it in tunn:rooms and publishes
// room.changed with it (PLAN-M11 M11-D10/D11): a change is never committed
// without its event, and a retry after a lost race re-reads the room, so one
// change advances the revision once.
type Redis struct {
	c *redis.Client
	// edgeID names the edge in the room.changed events it publishes, so the
	// edge's mesh can ignore its own.
	edgeID string
	// committed, if set, is told of every room this store commits, at its
	// new revision (closed for CloseRoom): the edge's Cache, which does not
	// hear its own edge's events.
	committed func(r Room, closed bool)
}

const (
	redisRoomPrefix = "tunn:room:"
	redisKeyPrefix  = "tunn:key:"
	redisRoomsKey   = "tunn:rooms"

	// RedisEvents is the pub/sub channel the edges share; the store publishes
	// EventRoomChanged on it, the mesh the node events.
	RedisEvents = "tunn:events"
	// EventRoomChanged is the type of the event announcing a committed
	// change to a room's membership, access or metadata.
	EventRoomChanged = "room.changed"

	// redisMaxAttempts bounds the optimistic retries of one mutation.
	redisMaxAttempts = 32
	// redisTimeout bounds one store operation, retries included. A single
	// blocked read gives up sooner, at redisSocketTimeout (see ConnectRedis).
	redisTimeout = 10 * time.Second
)

// errRedisContention means a mutation lost its optimistic race
// redisMaxAttempts times in a row.
var errRedisContention = errors.New("store: redis: too many concurrent updates, try again")

func redisRoomKey(id string) string { return redisRoomPrefix + id }
func redisKeyKey(key string) string { return redisKeyPrefix + key }

// OpenRedis connects to the Redis at url (redis:// or rediss://) and checks
// that it answers. Its room.changed events name no edge, so every edge
// applies them.
func OpenRedis(url string) (Store, error) {
	c, err := ConnectRedis(url)
	if err != nil {
		return nil, err
	}
	return NewRedis(c, ""), nil
}

// The bounds every Redis call runs under, set on the one client the store,
// the mesh and pair share. go-redis reads a zero in each of these as "use
// the default", not "none" (MaxRetries 0 means 3 retries; zero backoffs
// mean 10 ms / 1 s; a zero ReadTimeout means 5 s), so all are set here and
// nothing is inherited by accident.
const (
	// redisSocketTimeout caps one socket read or write. 5 s is go-redis's
	// own default, kept so the effective read bound does not move.
	redisSocketTimeout = 5 * time.Second
	redisMaxRetries    = 3
	redisMinBackoff    = 10 * time.Millisecond
	redisMaxBackoff    = time.Second
)

// ConnectRedis opens a client for the Redis at url (redis:// or rediss://)
// and checks that it answers, so a server sharing one client between the
// store and the live mesh fails fast on an unreachable Redis. The check is
// retried like a store read (readWithRetry), so a connection Redis does not
// answer at boot costs an attempt, not the boot.
//
// Measured envelope (TestConnectRedisSilentConns): the boot survives Redis
// staying silent on two fresh connections (~3.1 s) and exits after the
// third, ~6.6 s of silence; past that the platform's restart (Fly, ~4 s) is
// the next layer, as on nrt on 2026-11-28, which exited on two boots in a
// row. That exit read "read tcp …: i/o timeout", but the string does not
// mean the 5 s socket timeout fired: the socket deadline is the earlier of
// the context's and ReadTimeout, so an attempt budget's expiry reads the
// same.
//
// The client honours the caller's context: a blocked read or write gives
// up at the earlier of the context's deadline and redisSocketTimeout.
// Without ContextTimeoutEnabled go-redis hands the socket
// context.Background(), and only the socket timeout would bound it. These
// settings override any the URL carries.
func ConnectRedis(url string) (*redis.Client, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	opt.ContextTimeoutEnabled = true
	opt.ReadTimeout = redisSocketTimeout
	opt.WriteTimeout = redisSocketTimeout
	opt.MaxRetries = redisMaxRetries
	opt.MinRetryBackoff = redisMinBackoff
	opt.MaxRetryBackoff = redisMaxBackoff
	c := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), redisTimeout)
	defer cancel()
	if err := readWithRetry(ctx, func(ctx context.Context) error { return c.Ping(ctx).Err() }); err != nil {
		c.Close()
		return nil, fmt.Errorf("redis: %w", err)
	}
	return c, nil
}

// NewRedis returns the store kept in the Redis behind c; edgeID names this
// edge in the room.changed events it publishes.
func NewRedis(c *redis.Client, edgeID string) *Redis { return &Redis{c: c, edgeID: edgeID} }

// roomChangedEvent is the room.changed message on tunn:events.
type roomChangedEvent struct {
	Type   string `json:"type"`
	Edge   string `json:"edge"`
	Room   string `json:"room"`
	Rev    uint64 `json:"rev"`
	Closed bool   `json:"closed,omitempty"`
}

// publishRoomChanged queues room.changed for room id at rev in p.
func (s *Redis) publishRoomChanged(ctx context.Context, p redis.Pipeliner, id string, rev uint64, closed bool) {
	b, _ := json.Marshal(roomChangedEvent{Type: EventRoomChanged, Edge: s.edgeID, Room: id, Rev: rev, Closed: closed})
	p.Publish(ctx, RedisEvents, b)
}

// Warnings is always empty: rooms are validated as they are written.
func (s *Redis) Warnings() []string { return nil }

// getRoom reads room id; ErrNoRoom when it does not exist.
func getRoom(ctx context.Context, c redis.Cmdable, id string) (*Room, error) {
	b, err := c.Get(ctx, redisRoomKey(id)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, ErrNoRoom
	}
	if err != nil {
		return nil, err
	}
	return decodeRedisRoom(id, b)
}

// decodeRedisRoom decodes the tunn:room:<id> value b.
func decodeRedisRoom(id string, b []byte) (*Room, error) {
	var r Room
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("room %s: %w", id, err)
	}
	return &r, nil
}

// keyRoom returns the id of the room key belongs to, or "".
func keyRoom(ctx context.Context, c redis.Cmdable, key string) (string, error) {
	id, err := c.Get(ctx, redisKeyKey(key)).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return id, err
}

// setRoom queues writing r in a transaction.
func setRoom(ctx context.Context, p redis.Pipeliner, r *Room) error {
	b, err := encodeRoom(r)
	if err != nil {
		return err
	}
	p.Set(ctx, redisRoomKey(r.ID), b, 0)
	return nil
}

// txn runs fn under WATCH keys until its MULTI/EXEC commits, fn returns an
// error, or redisMaxAttempts is reached.
func (s *Redis) txn(ctx context.Context, fn func(*redis.Tx) error, keys ...string) error {
	for range redisMaxAttempts {
		err := s.c.Watch(ctx, fn, keys...)
		if !errors.Is(err, redis.TxFailedErr) {
			return err
		}
	}
	return errRedisContention
}

// commitRoom commits r, as read under WATCH and changed, in one MULTI/EXEC:
// r.Rev advances by one from the read revision (a new room's is 0), and the
// room, its tunn:rooms entry and its room.changed event go together;
// claim/release add and remove keys from the key index.
func (s *Redis) commitRoom(ctx context.Context, tx *redis.Tx, r *Room, claim, release []string) error {
	r.Rev++
	_, err := tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
		if err := setRoom(ctx, p, r); err != nil {
			return err
		}
		for _, k := range claim {
			p.Set(ctx, redisKeyKey(k), r.ID, 0)
		}
		for _, k := range release {
			p.Del(ctx, redisKeyKey(k))
		}
		p.HSet(ctx, redisRoomsKey, r.ID, r.Rev)
		s.publishRoomChanged(ctx, p, r.ID, r.Rev, false)
		return nil
	})
	if err == nil && s.committed != nil {
		s.committed(*r, false)
	}
	return err
}

func redisCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), redisTimeout)
}

// A store read is retried when Redis did not answer, shaped after LiveKit's
// signal relay (ConnectAttempts 3, a per-attempt budget that grows with the
// attempt): each attempt gets its own timeout, so a dead pooled connection
// costs one attempt, not the client's 5 s socket timeout, and the next
// attempt can take a fresh one. The delay between attempts is fully
// jittered (LiveKit's has none) so edges do not retry in lockstep. All
// attempts and delays fit well inside redisTimeout.
var readAttemptTimeouts = [...]time.Duration{time.Second, 2 * time.Second, 3 * time.Second}

// readRetryDelay caps the jittered delay before the second attempt; it
// doubles for each later one.
const readRetryDelay = 250 * time.Millisecond

// readWithRetry runs read, an idempotent read, until it returns an answer,
// each attempt bounded by both its readAttemptTimeouts entry and ctx. It
// retries only when Redis did not answer (retryableRead) and returns at once
// when ctx is done; the last attempt's error is returned.
func readWithRetry(ctx context.Context, read func(context.Context) error) error {
	var err error
	for i, timeout := range readAttemptTimeouts {
		if i > 0 {
			t := time.NewTimer(rand.N(readRetryDelay << (i - 1)))
			select {
			case <-ctx.Done():
				t.Stop()
				return err
			case <-t.C:
			}
		}
		attempt, cancel := context.WithTimeout(ctx, timeout)
		err = read(attempt)
		attemptExpired := attempt.Err() != nil
		cancel()
		if err == nil || ctx.Err() != nil {
			return err
		}
		if !attemptExpired && !retryableRead(err) {
			return err
		}
	}
	return err
}

// retryableRead reports whether err means Redis did not answer: a network
// error or timeout, a dropped or refused connection, or ErrUnavailable. A
// miss, a decode error or an error reply (auth, config) is an answer.
func retryableRead(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, ErrUnavailable)
}

// unavailable wraps a failed Redis read as ErrUnavailable.
func unavailable(err error) error { return fmt.Errorf("%w (%v)", ErrUnavailable, err) }

// Lookup finds the room and member for key.
func (s *Redis) Lookup(key string) (Room, Member, bool, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var r *Room
	err := readWithRetry(ctx, func(ctx context.Context) error {
		r = nil
		id, err := keyRoom(ctx, s.c, key)
		if err != nil || id == "" {
			return err
		}
		r, err = getRoom(ctx, s.c, id)
		return err
	})
	if errors.Is(err, ErrNoRoom) || (err == nil && r == nil) {
		return Room{}, Member{}, false, nil
	}
	if err != nil {
		return Room{}, Member{}, false, unavailable(err)
	}
	m, ok := r.MemberByKey(key)
	if !ok {
		return Room{}, Member{}, false, nil
	}
	return *r, m, true, nil
}

// Room returns a snapshot of room id.
func (s *Redis) Room(id string) (Room, bool, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var r *Room
	err := readWithRetry(ctx, func(ctx context.Context) (err error) {
		r, err = getRoom(ctx, s.c, id)
		return err
	})
	if errors.Is(err, ErrNoRoom) {
		return Room{}, false, nil
	}
	if err != nil {
		return Room{}, false, unavailable(err)
	}
	return *r, true, nil
}

// errRoomIDTaken asks CreateRoom to pick another random id.
var errRoomIDTaken = errors.New("room id taken")

// CreateRoom creates a new room with keyLine as its first admin, named
// after the key comment if there is one.
func (s *Redis) CreateRoom(keyLine string) (Room, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return Room{}, err
	}
	name := DeriveName(KeyComment(keyLine), "", key, false)
	ctx, cancel := redisCtx()
	defer cancel()
	for {
		id := randomRoomID()
		var r *Room
		err := s.txn(ctx, func(tx *redis.Tx) error {
			if owner, err := keyRoom(ctx, tx, key); err != nil {
				return err
			} else if owner != "" {
				return ErrRoomCreated
			}
			if n, err := tx.Exists(ctx, redisRoomKey(id)).Result(); err != nil {
				return err
			} else if n > 0 {
				return errRoomIDTaken
			}
			now := time.Now().UTC()
			r = &Room{ID: id, Created: now, Members: []Member{{
				Name: name, NameAuto: true, Key: key, Access: Access{Admin: true}, Added: now,
			}}}
			return s.commitRoom(ctx, tx, r, []string{key}, nil)
		}, redisKeyKey(key), redisRoomKey(id))
		if errors.Is(err, errRoomIDTaken) {
			continue
		}
		if err != nil {
			return Room{}, err
		}
		return *r, nil
	}
}

// AddMember authorizes a new key in room. An empty name is derived from the
// key comment (§1.4) and stays automatic until the node's first connect.
func (s *Redis) AddMember(roomID, keyLine, name string, a Access) (Member, error) {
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
	ctx, cancel := redisCtx()
	defer cancel()
	var m Member
	err = s.txn(ctx, func(tx *redis.Tx) error {
		r, err := getRoom(ctx, tx, roomID)
		if err != nil {
			return err
		}
		if owner, err := keyRoom(ctx, tx, key); err != nil {
			return err
		} else if owner != "" {
			return ErrKeyTaken
		}
		n := name
		if auto {
			n = uniqueName(*r, DeriveName(KeyComment(keyLine), "", key, a.Node), "")
		} else if _, taken := r.Member(n); taken {
			return ErrNameTaken
		}
		m = Member{Name: n, NameAuto: auto, Key: key, Access: a, Added: time.Now().UTC()}
		r.Members = append(r.Members, m)
		return s.commitRoom(ctx, tx, r, []string{key}, nil)
	}, redisRoomKey(roomID), redisKeyKey(key))
	if err != nil {
		return Member{}, err
	}
	return m, nil
}

// AddDevice authorizes a paired browser's key as a device, named after label
// (e.g. "chrome-macos"), made unique in the room. A key that is already a
// device of this room is returned as is.
func (s *Redis) AddDevice(roomID, keyLine, label string) (Member, error) {
	key, err := NormalizeKey(keyLine)
	if err != nil {
		return Member{}, err
	}
	base := NormalizeName(label)
	if base == "" {
		base = "browser"
	}
	ctx, cancel := redisCtx()
	defer cancel()
	var m Member
	err = s.txn(ctx, func(tx *redis.Tx) error {
		r, err := getRoom(ctx, tx, roomID)
		if err != nil {
			return err
		}
		if owner, err := keyRoom(ctx, tx, key); err != nil {
			return err
		} else if owner != "" {
			if old, ok := r.MemberByKey(key); ok && owner == roomID && old.Device {
				m = old
				return nil
			}
			return ErrKeyTaken
		}
		m = Member{Name: uniqueName(*r, base, ""), Key: key, Access: Access{Device: true}, Added: time.Now().UTC()}
		r.Members = append(r.Members, m)
		return s.commitRoom(ctx, tx, r, []string{key}, nil)
	}, redisRoomKey(roomID), redisKeyKey(key))
	if err != nil {
		return Member{}, err
	}
	return m, nil
}

// UpdateMember renames a member and sets its access. A member with neither
// node nor admin is refused (use RemoveMember); the room must keep at least
// one admin. A changed name is no longer automatic.
func (s *Redis) UpdateMember(roomID, name, newName string, a Access) (Member, error) {
	if !ValidName(newName) {
		return Member{}, ErrBadName
	}
	a, ok := a.valid()
	if !ok {
		return Member{}, ErrNoAccess
	}
	ctx, cancel := redisCtx()
	defer cancel()
	var m Member
	err := s.txn(ctx, func(tx *redis.Tx) error {
		r, err := getRoom(ctx, tx, roomID)
		if err != nil {
			return err
		}
		idx, admins := -1, 0
		for i, m := range r.Members {
			if m.Name == name {
				idx = i
			} else if m.Name == newName {
				return ErrNameTaken
			}
			if m.Admin {
				admins++
			}
		}
		if idx < 0 {
			return ErrNoMember
		}
		old := r.Members[idx]
		if old.Admin && !a.Admin && admins == 1 {
			return ErrLastAdmin
		}
		m = old
		if newName != old.Name {
			m.Name, m.NameAuto = newName, false
		}
		m.Access = a
		r.Members[idx] = m
		return s.commitRoom(ctx, tx, r, nil, nil)
	}, redisRoomKey(roomID))
	if err != nil {
		return Member{}, err
	}
	return m, nil
}

// SetNote sets the free-text note of the member called name ("" clears it).
func (s *Redis) SetNote(roomID, name, note string) (Member, error) {
	note = NormalizeNote(note)
	ctx, cancel := redisCtx()
	defer cancel()
	var m Member
	err := s.txn(ctx, func(tx *redis.Tx) error {
		r, err := getRoom(ctx, tx, roomID)
		if err != nil {
			return err
		}
		idx := slices.IndexFunc(r.Members, func(m Member) bool { return m.Name == name })
		if idx < 0 {
			return ErrNoMember
		}
		m = r.Members[idx]
		m.Note = note
		r.Members[idx] = m
		return s.commitRoom(ctx, tx, r, nil, nil)
	}, redisRoomKey(roomID))
	if err != nil {
		return Member{}, err
	}
	return m, nil
}

// NameFromHost is the first-connect rename (§1.4): a node whose name is
// still automatic is renamed after its hostname (made unique), and its name
// is frozen from then on. changed reports whether the name changed.
func (s *Redis) NameFromHost(roomID, key, hostname string) (m Member, changed bool, err error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var old Member
	err = s.txn(ctx, func(tx *redis.Tx) error {
		r, err := getRoom(ctx, tx, roomID)
		if err != nil {
			return err
		}
		idx := slices.IndexFunc(r.Members, func(m Member) bool { return m.Key == key })
		if idx < 0 {
			return ErrNoMember
		}
		old = r.Members[idx]
		m = old
		if !old.NameAuto || !old.Node {
			return nil
		}
		m.NameAuto = false
		if base := NormalizeName(hostname); base != "" {
			m.Name = uniqueName(*r, base, key)
		}
		r.Members[idx] = m
		return s.commitRoom(ctx, tx, r, nil, nil)
	}, redisRoomKey(roomID))
	switch {
	case errors.Is(err, ErrNoRoom), errors.Is(err, ErrNoMember):
		return Member{}, false, err
	case err != nil:
		return old, false, err
	}
	return m, m.Name != old.Name, nil
}

// RemoveMember revokes the member called name. The last admin cannot be
// removed (close the room instead).
func (s *Redis) RemoveMember(roomID, name string) (Member, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var m Member
	err := s.txn(ctx, func(tx *redis.Tx) error {
		r, err := getRoom(ctx, tx, roomID)
		if err != nil {
			return err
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
			return ErrNoMember
		}
		m = r.Members[idx]
		if m.Admin && admins == 1 {
			return ErrLastAdmin
		}
		r.Members = slices.Delete(r.Members, idx, idx+1)
		return s.commitRoom(ctx, tx, r, nil, []string{m.Key})
	}, redisRoomKey(roomID))
	if err != nil {
		return Member{}, err
	}
	return m, nil
}

// CloseRoom deletes a room and frees all of its keys; the closed room is
// returned at the revision of its close.
func (s *Redis) CloseRoom(roomID string) (Room, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var r *Room
	err := s.txn(ctx, func(tx *redis.Tx) error {
		var err error
		r, err = getRoom(ctx, tx, roomID)
		if err != nil {
			return err
		}
		r.Rev++
		_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
			p.Del(ctx, redisRoomKey(roomID))
			for _, m := range r.Members {
				p.Del(ctx, redisKeyKey(m.Key))
			}
			p.HDel(ctx, redisRoomsKey, roomID)
			s.publishRoomChanged(ctx, p, roomID, r.Rev, true)
			return nil
		})
		if err == nil && s.committed != nil {
			s.committed(*r, true)
		}
		return err
	}, redisRoomKey(roomID))
	if err != nil {
		return Room{}, err
	}
	return *r, nil
}
